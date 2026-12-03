package collectors

import (
	"os"
	"strconv"
	"strings"

	"github.com/prometheus/client_golang/prometheus"
)

// LoadCollector exposes the kernel load average and the process counts from
// /proc/loadavg: the same three numbers `top` prints in its header.
type LoadCollector struct {
	load1Desc    *prometheus.Desc
	load5Desc    *prometheus.Desc
	load15Desc   *prometheus.Desc
	runnableDesc *prometheus.Desc
	totalDesc    *prometheus.Desc
}

// NewLoadCollector creates a new LoadCollector.
func NewLoadCollector() *LoadCollector {
	return &LoadCollector{
		load1Desc: prometheus.NewDesc(
			"load1",
			"1 minute load average (runnable + uninterruptible tasks)",
			nil, nil,
		),
		load5Desc: prometheus.NewDesc(
			"load5",
			"5 minute load average (runnable + uninterruptible tasks)",
			nil, nil,
		),
		load15Desc: prometheus.NewDesc(
			"load15",
			"15 minute load average (runnable + uninterruptible tasks)",
			nil, nil,
		),
		runnableDesc: prometheus.NewDesc(
			"processes_runnable",
			"Number of currently runnable processes",
			nil, nil,
		),
		totalDesc: prometheus.NewDesc(
			"processes_total",
			"Total number of processes and threads",
			nil, nil,
		),
	}
}

// Describe sends metric descriptors to the channel.
func (c *LoadCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.load1Desc
	ch <- c.load5Desc
	ch <- c.load15Desc
	ch <- c.runnableDesc
	ch <- c.totalDesc
}

// Collect reads /proc/loadavg and sends the metrics to the channel.
func (c *LoadCollector) Collect(ch chan<- prometheus.Metric) {
	data, err := os.ReadFile("/proc/loadavg")
	if err != nil {
		return
	}

	// Format: "0.52 0.58 0.55 2/1234 5678"
	fields := strings.Fields(string(data))
	if len(fields) < 5 {
		return
	}

	loads := make([]float64, 3)
	for i := range loads {
		v, err := strconv.ParseFloat(fields[i], 64)
		if err != nil {
			return
		}
		loads[i] = v
	}

	runnable, total, ok := parseProcessCounts(fields[3])

	ch <- prometheus.MustNewConstMetric(c.load1Desc, prometheus.GaugeValue, loads[0])
	ch <- prometheus.MustNewConstMetric(c.load5Desc, prometheus.GaugeValue, loads[1])
	ch <- prometheus.MustNewConstMetric(c.load15Desc, prometheus.GaugeValue, loads[2])

	if ok {
		ch <- prometheus.MustNewConstMetric(c.runnableDesc, prometheus.GaugeValue, runnable)
		ch <- prometheus.MustNewConstMetric(c.totalDesc, prometheus.GaugeValue, total)
	}
}

// parseProcessCounts splits the "runnable/total" field of /proc/loadavg.
func parseProcessCounts(s string) (runnable float64, total float64, ok bool) {
	parts := strings.SplitN(s, "/", 2)
	if len(parts) != 2 {
		return 0, 0, false
	}
	r, err := strconv.ParseFloat(parts[0], 64)
	if err != nil {
		return 0, 0, false
	}
	t, err := strconv.ParseFloat(parts[1], 64)
	if err != nil {
		return 0, 0, false
	}
	return r, t, true
}
