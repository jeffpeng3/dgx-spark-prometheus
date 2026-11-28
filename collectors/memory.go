package collectors

import (
	"bufio"
	"os"
	"strconv"
	"strings"

	"github.com/prometheus/client_golang/prometheus"
)

// MemoryCollector collects RAM metrics from /proc/meminfo.
// The exported components add up to memory_total_bytes, so they can be drawn
// as a stacked area chart.
type MemoryCollector struct {
	totalDesc   *prometheus.Desc
	usedDesc    *prometheus.Desc
	freeDesc    *prometheus.Desc
	buffersDesc *prometheus.Desc
	cachedDesc  *prometheus.Desc
}

// NewMemoryCollector creates a new MemoryCollector.
func NewMemoryCollector() *MemoryCollector {
	return &MemoryCollector{
		totalDesc: prometheus.NewDesc(
			"memory_total_bytes",
			"Total physical RAM in bytes",
			nil, nil,
		),
		usedDesc: prometheus.NewDesc(
			"memory_used_bytes",
			"Used RAM in bytes (MemTotal - free - buffers - cached)",
			nil, nil,
		),
		freeDesc: prometheus.NewDesc(
			"memory_free_bytes",
			"Unused RAM in bytes (MemFree)",
			nil, nil,
		),
		buffersDesc: prometheus.NewDesc(
			"memory_buffers_bytes",
			"RAM used for block device buffers in bytes (Buffers)",
			nil, nil,
		),
		cachedDesc: prometheus.NewDesc(
			"memory_cached_bytes",
			"RAM used for page cache and reclaimable slab in bytes (Cached + SReclaimable)",
			nil, nil,
		),
	}
}

// Describe sends metric descriptors to the channel.
func (c *MemoryCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.totalDesc
	ch <- c.usedDesc
	ch <- c.freeDesc
	ch <- c.buffersDesc
	ch <- c.cachedDesc
}

// Collect reads /proc/meminfo and sends memory metrics to the channel.
func (c *MemoryCollector) Collect(ch chan<- prometheus.Metric) {
	memInfo, err := readMemInfo()
	if err != nil {
		return
	}

	totalKB := memInfo["MemTotal"]
	freeKB := memInfo["MemFree"]
	buffersKB := memInfo["Buffers"]
	// Reclaimable slab behaves like page cache, keep it out of "used" so the
	// stacked components still add up to the total.
	cachedKB := memInfo["Cached"] + memInfo["SReclaimable"]

	usedKB, ok := subKB(totalKB, freeKB, buffersKB, cachedKB)
	if !ok {
		return
	}

	ch <- prometheus.MustNewConstMetric(c.totalDesc, prometheus.GaugeValue, kbToBytes(totalKB))
	ch <- prometheus.MustNewConstMetric(c.usedDesc, prometheus.GaugeValue, kbToBytes(usedKB))
	ch <- prometheus.MustNewConstMetric(c.freeDesc, prometheus.GaugeValue, kbToBytes(freeKB))
	ch <- prometheus.MustNewConstMetric(c.buffersDesc, prometheus.GaugeValue, kbToBytes(buffersKB))
	ch <- prometheus.MustNewConstMetric(c.cachedDesc, prometheus.GaugeValue, kbToBytes(cachedKB))
}

// subKB returns minuend minus the subtrahends, or false if the sample is
// inconsistent (an unsigned subtraction would otherwise wrap around).
func subKB(minuend uint64, subtrahends ...uint64) (uint64, bool) {
	var sum uint64
	for _, s := range subtrahends {
		sum += s
	}
	if sum > minuend {
		return 0, false
	}
	return minuend - sum, true
}

func kbToBytes(kb uint64) float64 {
	return float64(kb) * 1024
}

// readMemInfo parses /proc/meminfo into a map of key -> value in kB.
func readMemInfo() (map[string]uint64, error) {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return nil, err
	}
	defer f.Close()

	info := make(map[string]uint64)
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		parts := strings.SplitN(line, ":", 2)
		if len(parts) != 2 {
			continue
		}

		key := strings.TrimSpace(parts[0])
		valStr := strings.TrimSpace(parts[1])
		valStr = strings.TrimSuffix(valStr, " kB")
		valStr = strings.TrimSpace(valStr)

		val, err := strconv.ParseUint(valStr, 10, 64)
		if err != nil {
			continue
		}
		info[key] = val
	}

	return info, scanner.Err()
}
