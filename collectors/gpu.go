package collectors

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// nvidiaSmiTimeout bounds a single nvidia-smi call so a wedged driver cannot
// stall the whole scrape.
const nvidiaSmiTimeout = 5 * time.Second

// GPUCollector collects GPU metrics via nvidia-smi.
type GPUCollector struct {
	utilizationDesc *prometheus.Desc
	tempDesc        *prometheus.Desc
	freqDesc        *prometheus.Desc
	powerDesc       *prometheus.Desc

	mu          sync.Mutex
	errorLogged bool
}

// NewGPUCollector creates a new GPUCollector.
func NewGPUCollector() *GPUCollector {
	return &GPUCollector{
		utilizationDesc: prometheus.NewDesc(
			"gpu_utilization_percent",
			"GPU (GB10) utilization percentage (0-100)",
			nil, nil,
		),
		tempDesc: prometheus.NewDesc(
			"gpu_temperature_celsius",
			"GPU temperature in degrees Celsius",
			nil, nil,
		),
		freqDesc: prometheus.NewDesc(
			"gpu_frequency_mhz",
			"GPU graphics clock frequency in MHz",
			nil, nil,
		),
		powerDesc: prometheus.NewDesc(
			"gpu_power_watts",
			"GPU power consumption in Watts",
			nil, nil,
		),
	}
}

// Describe sends metric descriptors to the channel.
func (c *GPUCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.utilizationDesc
	ch <- c.tempDesc
	ch <- c.freqDesc
	ch <- c.powerDesc
}

// Collect runs nvidia-smi and sends GPU metrics to the channel.
// If nvidia-smi is not available or fails, no metrics are emitted and the
// failure is logged once until it recovers.
func (c *GPUCollector) Collect(ch chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), nvidiaSmiTimeout)
	defer cancel()

	out, err := exec.CommandContext(
		ctx,
		"nvidia-smi",
		"--query-gpu=utilization.gpu,temperature.gpu,power.draw,clocks.current.graphics",
		"--format=csv,noheader,nounits",
	).Output()
	if err != nil {
		c.reportError(fmt.Errorf("nvidia-smi failed: %w", err))
		return
	}

	// One line per GPU; DGX Spark has a single GPU.
	line := strings.TrimSpace(string(out))
	if i := strings.IndexByte(line, '\n'); i >= 0 {
		line = line[:i]
	}
	if line == "" {
		c.reportError(errors.New("nvidia-smi returned no output"))
		return
	}

	fields := strings.Split(line, ",")
	if len(fields) < 4 {
		c.reportError(fmt.Errorf("nvidia-smi: unexpected output format: %q", line))
		return
	}

	c.clearError()
	c.emit(ch, c.utilizationDesc, fields[0])
	c.emit(ch, c.tempDesc, fields[1])
	c.emit(ch, c.powerDesc, fields[2])
	c.emit(ch, c.freqDesc, fields[3])
}

// emit sends one gauge, skipping values nvidia-smi reports as N/A so the
// dashboard does not show unsupported sensors as real zeros.
func (c *GPUCollector) emit(ch chan<- prometheus.Metric, desc *prometheus.Desc, raw string) {
	v, ok := parseNvidiaSmiFloat(raw)
	if !ok {
		return
	}
	ch <- prometheus.MustNewConstMetric(desc, prometheus.GaugeValue, v)
}

// reportError logs the first failure of a run of failures.
func (c *GPUCollector) reportError(err error) {
	c.mu.Lock()
	alreadyLogged := c.errorLogged
	c.errorLogged = true
	c.mu.Unlock()

	if !alreadyLogged {
		log.Printf("%v (further errors suppressed until it recovers)", err)
	}
}

// clearError re-arms logging after a successful call.
func (c *GPUCollector) clearError() {
	c.mu.Lock()
	c.errorLogged = false
	c.mu.Unlock()
}

// parseNvidiaSmiFloat parses a float from nvidia-smi output.
// It reports false for empty and N/A values.
func parseNvidiaSmiFloat(s string) (float64, bool) {
	s = strings.TrimSpace(s)
	if s == "" || s == "[N/A]" || s == "N/A" {
		return 0, false
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}
