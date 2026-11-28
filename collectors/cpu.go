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
	usageDesc    *prometheus.Desc
	tempDesc     *prometheus.Desc
	zoneTempDesc *prometheus.Desc
	freqDesc     *prometheus.Desc

	mu        sync.Mutex
	prevIdle  uint64
	prevTotal uint64
	samples   []float64
}

// NewCPUCollector creates a new CPUCollector and starts its background sampler.
func NewCPUCollector() *CPUCollector {
	c := &CPUCollector{
		usageDesc: prometheus.NewDesc(
			"cpu_usage_percent",
			"CPU usage percentage (0-100), averaged over the last 5 seconds",
			nil, nil,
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
	}
	go c.run()
	return c
}

// Describe sends metric descriptors to the channel.
func (c *CPUCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.usageDesc
	ch <- c.tempDesc
	ch <- c.zoneTempDesc
	ch <- c.freqDesc
}

// Collect reads current CPU metrics and sends them to the channel.
func (c *CPUCollector) Collect(ch chan<- prometheus.Metric) {
	if usage, ok := c.currentUsage(); ok {
		ch <- prometheus.MustNewConstMetric(c.usageDesc, prometheus.GaugeValue, usage)
	}

	zones := readThermalZones()
	for _, z := range zones {
		ch <- prometheus.MustNewConstMetric(c.zoneTempDesc, prometheus.GaugeValue, z.celsius, z.name, z.typ, z.sensor)
	}
	if temp, ok := cpuTemperature(zones); ok {
		ch <- prometheus.MustNewConstMetric(c.tempDesc, prometheus.GaugeValue, temp)
	}

	if freq, ok := readCPUFrequency(); ok {
		ch <- prometheus.MustNewConstMetric(c.freqDesc, prometheus.GaugeValue, freq)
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
	total, idle, ok := readCPUTimes()
	if !ok {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	prevTotal, prevIdle := c.prevTotal, c.prevIdle
	c.prevTotal, c.prevIdle = total, idle

	// First sample, or counters went backwards (reboot, /proc/stat reset).
	if prevTotal == 0 || total < prevTotal || idle < prevIdle {
		return
	}

	totalDelta := total - prevTotal
	idleDelta := idle - prevIdle
	if totalDelta == 0 {
		return
	}

	usage := float64(totalDelta-idleDelta) / float64(totalDelta) * 100.0
	c.samples = append(c.samples, usage)
	if len(c.samples) > cpuSampleWindow {
		c.samples = c.samples[len(c.samples)-cpuSampleWindow:]
	}
}

// currentUsage returns the mean of the recent samples.
func (c *CPUCollector) currentUsage() (float64, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if len(c.samples) == 0 {
		return 0, false
	}
	var sum float64
	for _, s := range c.samples {
		sum += s
	}
	return sum / float64(len(c.samples)), true
}

// readCPUTimes returns the total and idle jiffies from the aggregate cpu line
// of /proc/stat.
func readCPUTimes() (total uint64, idle uint64, ok bool) {
	f, err := os.Open("/proc/stat")
	if err != nil {
		return 0, 0, false
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "cpu ") {
			continue
		}

		fields := strings.Fields(line)
		if len(fields) < 8 {
			return 0, 0, false
		}

		// Fields: cpu user nice system idle iowait irq softirq [steal guest guest_nice]
		var vals [7]uint64
		for i := range vals {
			v, err := strconv.ParseUint(fields[i+1], 10, 64)
			if err != nil {
				return 0, 0, false
			}
			vals[i] = v
		}

		user, nice, system, idleJiffies := vals[0], vals[1], vals[2], vals[3]
		iowait, irq, softirq := vals[4], vals[5], vals[6]

		total = user + nice + system + idleJiffies + iowait + irq + softirq
		return total, idleJiffies + iowait, true
	}

	return 0, 0, false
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

// readCPUFrequency returns the average CPU frequency in MHz across all cores
// that expose scaling_cur_freq (in kHz).
func readCPUFrequency() (float64, bool) {
	entries, err := os.ReadDir("/sys/devices/system/cpu")
	if err != nil {
		return 0, false
	}

	var totalFreq float64
	count := 0

	for _, entry := range entries {
		// Only cpu<digits>: skips cpufreq, cpuidle, isolation, ...
		name := entry.Name()
		if !strings.HasPrefix(name, "cpu") || !isDigits(name[len("cpu"):]) {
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
		totalFreq += freqKHz
		count++
	}

	if count == 0 {
		return 0, false
	}

	// Convert kHz to MHz
	return totalFreq / float64(count) / 1000.0, true
}

// isDigits reports whether s is a non-empty run of ASCII digits.
func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
