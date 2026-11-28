package collectors

import (
	"bufio"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

const (
	// cpuSampleInterval is how often /proc/stat is sampled in the background.
	cpuSampleInterval = time.Second
	// cpuSampleWindow is the number of samples averaged into cpu_usage_percent,
	// i.e. the metric covers a fixed 5 second window regardless of how often
	// (or from how many places) /metrics is scraped.
	cpuSampleWindow = 5
)

// dgxSparkZoneLabels maps ACPI thermal zone index to the GB10 sensor it reports.
// Confirmed on NVIDIA's developer forum and on hardware: zone0 is \_TZ_.TSOC,
// zones 1-4 are the CPU clusters, zone5 the GPU and zone6 the uncore.
// (https://forums.developer.nvidia.com/t/348760/68, /t/386805/34)
var dgxSparkZoneLabels = []string{
	"soc",
	"cpu0-4",
	"cpu5-9",
	"cpu10-14",
	"cpu15-19",
	"gpu",
	"uncore",
}

// CPUCollector collects CPU usage, temperature, and frequency metrics.
type CPUCollector struct {
	usageDesc     *prometheus.Desc
	coreUsageDesc *prometheus.Desc
	tempDesc      *prometheus.Desc
	zoneTempDesc  *prometheus.Desc
	freqDesc      *prometheus.Desc
	coreFreqDesc  *prometheus.Desc

	mu        sync.Mutex
	prevIdle  uint64
	prevTotal uint64
	samples   []float64

	prevCores   map[int]cpuTimes
	coreSamples map[int][]float64
}

// cpuTimes is one /proc/stat sample for the aggregate line or a single core.
type cpuTimes struct {
	total uint64
	idle  uint64
}

// NewCPUCollector creates a new CPUCollector and starts its background sampler.
func NewCPUCollector() *CPUCollector {
	c := &CPUCollector{
		usageDesc: prometheus.NewDesc(
			"cpu_usage_percent",
			"CPU usage percentage (0-100), averaged over the last 5 seconds",
			nil, nil,
		),
		coreUsageDesc: prometheus.NewDesc(
			"cpu_core_usage_percent",
			"Per core CPU usage percentage (0-100), averaged over the last 5 seconds",
			[]string{"core"}, nil,
		),
		tempDesc: prometheus.NewDesc(
			"cpu_temperature_celsius",
			"CPU temperature in degrees Celsius (hottest CPU cluster on DGX Spark)",
			nil, nil,
		),
		zoneTempDesc: prometheus.NewDesc(
			"thermal_zone_temperature_celsius",
			"ACPI thermal zone temperature in degrees Celsius (sensor is the DGX Spark zone name)",
			[]string{"zone", "type", "sensor"}, nil,
		),
		freqDesc: prometheus.NewDesc(
			"cpu_frequency_mhz",
			"Average CPU core frequency in MHz",
			nil, nil,
		),
		coreFreqDesc: prometheus.NewDesc(
			"cpu_core_frequency_mhz",
			"Per core CPU frequency in MHz (scaling_cur_freq)",
			[]string{"core"}, nil,
		),
		prevCores:   make(map[int]cpuTimes),
		coreSamples: make(map[int][]float64),
	}
	go c.run()
	return c
}

// Describe sends metric descriptors to the channel.
func (c *CPUCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.usageDesc
	ch <- c.coreUsageDesc
	ch <- c.tempDesc
	ch <- c.zoneTempDesc
	ch <- c.freqDesc
	ch <- c.coreFreqDesc
}

// Collect reads current CPU metrics and sends them to the channel.
func (c *CPUCollector) Collect(ch chan<- prometheus.Metric) {
	if usage, ok := c.currentUsage(); ok {
		ch <- prometheus.MustNewConstMetric(c.usageDesc, prometheus.GaugeValue, usage)
	}

	for core, usage := range c.currentCoreUsage() {
		ch <- prometheus.MustNewConstMetric(c.coreUsageDesc, prometheus.GaugeValue, usage, strconv.Itoa(core))
	}

	zones := readThermalZones()
	for _, z := range zones {
		ch <- prometheus.MustNewConstMetric(c.zoneTempDesc, prometheus.GaugeValue, z.celsius, z.name, z.typ, z.sensor)
	}
	if temp, ok := cpuTemperature(zones); ok {
		ch <- prometheus.MustNewConstMetric(c.tempDesc, prometheus.GaugeValue, temp)
	}

	freqs, avg, ok := readCPUFrequency()
	if ok {
		ch <- prometheus.MustNewConstMetric(c.freqDesc, prometheus.GaugeValue, avg)
	}
	for core, freq := range freqs {
		ch <- prometheus.MustNewConstMetric(c.coreFreqDesc, prometheus.GaugeValue, freq, strconv.Itoa(core))
	}
}

// run samples CPU usage on a fixed interval so the exposed value does not
// depend on who scrapes /metrics or how often.
func (c *CPUCollector) run() {
	ticker := time.NewTicker(cpuSampleInterval)
	defer ticker.Stop()

	for range ticker.C {
		c.sample()
	}
}

// sample updates the rolling CPU usage window from /proc/stat.
func (c *CPUCollector) sample() {
	stat, ok := readProcStat()
	if !ok {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	prev := cpuTimes{total: c.prevTotal, idle: c.prevIdle}
	c.prevTotal, c.prevIdle = stat.aggregate.total, stat.aggregate.idle
	if usage, ok := deltaPercent(prev, stat.aggregate); ok {
		c.samples = appendWindow(c.samples, usage)
	}

	for core, cur := range stat.cores {
		prevCore, seen := c.prevCores[core]
		c.prevCores[core] = cur
		if !seen {
			continue
		}
		if usage, ok := deltaPercent(prevCore, cur); ok {
			c.coreSamples[core] = appendWindow(c.coreSamples[core], usage)
		}
	}
}

// deltaPercent returns the busy share between two /proc/stat samples.
// It reports false for the first sample and for counters that went backwards.
func deltaPercent(prev, cur cpuTimes) (float64, bool) {
	if prev.total == 0 || cur.total <= prev.total || cur.idle < prev.idle {
		return 0, false
	}
	totalDelta := cur.total - prev.total
	idleDelta := cur.idle - prev.idle
	if idleDelta > totalDelta {
		return 0, false
	}
	return float64(totalDelta-idleDelta) / float64(totalDelta) * 100.0, true
}

// appendWindow appends a sample and keeps at most cpuSampleWindow of them.
func appendWindow(samples []float64, v float64) []float64 {
	samples = append(samples, v)
	if len(samples) > cpuSampleWindow {
		samples = samples[len(samples)-cpuSampleWindow:]
	}
	return samples
}

// mean returns the average of the samples.
func mean(samples []float64) float64 {
	var sum float64
	for _, s := range samples {
		sum += s
	}
	return sum / float64(len(samples))
}

// currentUsage returns the mean of the recent aggregate samples.
func (c *CPUCollector) currentUsage() (float64, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if len(c.samples) == 0 {
		return 0, false
	}
	return mean(c.samples), true
}

// currentCoreUsage returns the mean of the recent per core samples.
func (c *CPUCollector) currentCoreUsage() map[int]float64 {
	c.mu.Lock()
	defer c.mu.Unlock()

	usage := make(map[int]float64, len(c.coreSamples))
	for core, samples := range c.coreSamples {
		if len(samples) == 0 {
			continue
		}
		usage[core] = mean(samples)
	}
	return usage
}

// procStat is one parse of /proc/stat.
type procStat struct {
	aggregate cpuTimes
	cores     map[int]cpuTimes
}

// readProcStat parses the aggregate cpu line and every per core cpuN line.
func readProcStat() (procStat, bool) {
	f, err := os.Open("/proc/stat")
	if err != nil {
		return procStat{}, false
	}
	defer f.Close()

	stat := procStat{cores: make(map[int]cpuTimes)}
	foundAggregate := false

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "cpu") {
			continue
		}

		fields := strings.Fields(line)
		times, ok := parseCPULine(fields)

		if fields[0] == "cpu" {
			if !ok {
				return procStat{}, false
			}
			stat.aggregate = times
			foundAggregate = true
			continue
		}

		if !ok {
			continue
		}
		core, err := strconv.Atoi(strings.TrimPrefix(fields[0], "cpu"))
		if err != nil {
			continue
		}
		stat.cores[core] = times
	}

	if !foundAggregate {
		return procStat{}, false
	}
	return stat, true
}

// parseCPULine turns "cpu[N] user nice system idle iowait irq softirq ..."
// into total and idle jiffies.
func parseCPULine(fields []string) (cpuTimes, bool) {
	// Fields: cpu[N] user nice system idle iowait irq softirq [steal guest guest_nice]
	if len(fields) < 8 {
		return cpuTimes{}, false
	}

	var vals [7]uint64
	for i := range vals {
		v, err := strconv.ParseUint(fields[i+1], 10, 64)
		if err != nil {
			return cpuTimes{}, false
		}
		vals[i] = v
	}

	var total uint64
	for _, v := range vals {
		total += v
	}
	return cpuTimes{total: total, idle: vals[3] + vals[4]}, true
}

// thermalZone is one ACPI thermal zone reading.
type thermalZone struct {
	name    string
	typ     string
	sensor  string
	celsius float64
}

// readThermalZones reads every /sys/class/thermal/thermal_zoneN.
// On DGX Spark the zones are named after the GB10 sensor they report.
func readThermalZones() []thermalZone {
	paths, err := filepath.Glob("/sys/class/thermal/thermal_zone*")
	if err != nil {
		return nil
	}

	zones := make([]thermalZone, 0, len(paths))

	// The index -> sensor mapping is only applied when the zone layout matches
	// GB10: seven acpitz zones.
	applyMapping := len(paths) == len(dgxSparkZoneLabels)

	for _, path := range paths {
		name := filepath.Base(path)

		typeBytes, err := os.ReadFile(filepath.Join(path, "type"))
		if err != nil {
			applyMapping = false
			continue
		}
		typ := strings.TrimSpace(string(typeBytes))
		if !strings.EqualFold(typ, "acpitz") {
			applyMapping = false
		}

		tempC, ok := readThermalTemp(filepath.Join(path, "temp"))
		if !ok {
			applyMapping = false
			continue
		}

		zones = append(zones, thermalZone{name: name, typ: typ, celsius: tempC})
	}

	if len(zones) != len(paths) {
		applyMapping = false
	}

	for i := range zones {
		idx, ok := zoneIndex(zones[i].name)
		if applyMapping && ok && idx < len(dgxSparkZoneLabels) {
			zones[i].sensor = dgxSparkZoneLabels[idx]
		} else {
			zones[i].sensor = "unknown"
		}
	}

	return zones
}

// zoneIndex extracts N from a "thermal_zoneN" name.
func zoneIndex(name string) (int, bool) {
	idx, err := strconv.Atoi(strings.TrimPrefix(name, "thermal_zone"))
	if err != nil {
		return 0, false
	}
	return idx, true
}

// cpuTemperature picks the CPU temperature. On DGX Spark that is the hottest
// CPU cluster zone; on other machines the first zone labelled cpu/soc.
func cpuTemperature(zones []thermalZone) (float64, bool) {
	var (
		best    float64
		have    bool
		zone0   float64
		haveZo0 bool
	)

	for _, z := range zones {
		if z.sensor == "soc" {
			zone0, haveZo0 = z.celsius, true
		}

		isCPU := strings.HasPrefix(z.sensor, "cpu")
		if !isCPU && z.sensor == "unknown" {
			lower := strings.ToLower(z.typ)
			isCPU = strings.Contains(lower, "cpu") || strings.Contains(lower, "soc")
		}
		if !isCPU {
			continue
		}
		if !have || z.celsius > best {
			best, have = z.celsius, true
		}
	}

	if have {
		return best, true
	}
	if haveZo0 {
		return zone0, true
	}
	if len(zones) > 0 {
		return zones[0].celsius, true
	}
	return 0, false
}

// readThermalTemp reads a thermal zone temp file (millidegrees) and returns Celsius.
func readThermalTemp(path string) (float64, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	millideg, err := strconv.ParseFloat(strings.TrimSpace(string(data)), 64)
	if err != nil {
		return 0, false
	}
	return millideg / 1000.0, true
}

// readCPUFrequency returns the per core frequency in MHz and their average.
// It reads scaling_cur_freq (in kHz) for every core that exposes it.
func readCPUFrequency() (map[int]float64, float64, bool) {
	entries, err := os.ReadDir("/sys/devices/system/cpu")
	if err != nil {
		return nil, 0, false
	}

	freqs := make(map[int]float64, len(entries))
	var totalFreq float64

	for _, entry := range entries {
		// Only cpu<digits>: skips cpufreq, cpuidle, isolation, ...
		name := entry.Name()
		core, err := strconv.Atoi(strings.TrimPrefix(name, "cpu"))
		if err != nil || !strings.HasPrefix(name, "cpu") {
			continue
		}

		path := filepath.Join("/sys/devices/system/cpu", name, "cpufreq/scaling_cur_freq")
		data, err := os.ReadFile(path)
		if err != nil {
			// Offline core or no cpufreq support for this core.
			continue
		}
		freqKHz, err := strconv.ParseFloat(strings.TrimSpace(string(data)), 64)
		if err != nil {
			continue
		}

		freqMHz := freqKHz / 1000.0
		freqs[core] = freqMHz
		totalFreq += freqMHz
	}

	if len(freqs) == 0 {
		return nil, 0, false
	}

	return freqs, totalFreq / float64(len(freqs)), true
}
