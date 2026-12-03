# DGX Spark Prometheus Exporter

A [Prometheus](https://prometheus.io) metrics exporter for [NVIDIA DGX Spark](https://www.nvidia.com/en-us/products/workstations/dgx-spark/) systems.
It exposes hardware and system metrics via an HTTP endpoint that Prometheus can scrape.

![screenshot](https://github.com/user-attachments/assets/75137a87-da9d-4482-b908-b96e4d8d4489)


## Metrics

| Metric | Type | Description |
|--------|------|-------------|
| `cpu_usage_percent` | Gauge | CPU usage percentage (0-100), averaged over a fixed 5 s window |
| `cpu_core_usage_percent` | Gauge | Per core CPU usage percentage (label: `core`) |
| `cpu_temperature_celsius` | Gauge | Hottest CPU cluster temperature in °C |
| `thermal_zone_temperature_celsius` | Gauge | Per ACPI zone temperature in °C (labels: `zone`, `type`, `sensor`) |
| `cpu_frequency_mhz` | Gauge | Average CPU core frequency in MHz |
| `cpu_core_frequency_mhz` | Gauge | Per core CPU frequency in MHz (label: `core`) |
| `gpu_utilization_percent` | Gauge | GPU (GB10) utilization percentage |
| `gpu_temperature_celsius` | Gauge | GPU temperature in °C |
| `gpu_frequency_mhz` | Gauge | GPU graphics clock in MHz |
| `gpu_power_watts` | Gauge | GPU power consumption in Watts |
| `memory_total_bytes` | Gauge | Total RAM in bytes |
| `memory_used_bytes` | Gauge | Used RAM in bytes (`total - free - buffers - cached`) |
| `memory_free_bytes` | Gauge | Unused RAM in bytes (`MemFree`) |
| `memory_buffers_bytes` | Gauge | Block device buffers in bytes (`Buffers`) |
| `memory_cached_bytes` | Gauge | Page cache and reclaimable slab in bytes (`Cached + SReclaimable`) |
| `load1` | Gauge | 1 minute load average |
| `load5` | Gauge | 5 minute load average |
| `load15` | Gauge | 15 minute load average |
| `processes_runnable` | Gauge | Currently runnable processes (`/proc/loadavg` field 4) |
| `processes_total` | Gauge | Total processes and threads (`/proc/loadavg` field 4) |
| `diskio_reads_completed_total` | Counter | Disk read operations (label: `device`) |
| `diskio_writes_completed_total` | Counter | Disk write operations (label: `device`) |
| `storage_used_percent` | Gauge | Used capacity of `/` in percent |
| `network_receive_bytes_total` | Counter | Bytes received (label: `interface`) |
| `network_transmit_bytes_total` | Counter | Bytes transmitted (label: `interface`) |
| `network_receive_packets_total` | Counter | Packets received (label: `interface`) |
| `network_transmit_packets_total` | Counter | Packets transmitted (label: `interface`) |


### Monitored Network Interfaces

Only the following interfaces are monitored (when they are up):

- `enP7s7`
- `enp1s0f1np1`
- `enP2p1s0f1np1`
- `enp1s0f0np0`
- `enP2p1s0f0np0`
- `wlP9s9`


### ACPI thermal zones

On GB10 the seven `acpitz` zones are not named in sysfs, so the exporter maps them by index. The mapping comes from NVIDIA's developer forum ([zone0 is `\_TZ_.TSOC`](https://forums.developer.nvidia.com/t/386805/34), [zone labels](https://forums.developer.nvidia.com/t/348760/68)) and was verified on hardware under load:

| Zone | `sensor` label | Covers |
|------|----------------|--------|
| `thermal_zone0` | `soc` | SoC (trip driver, hottest of the seven) |
| `thermal_zone1` | `cpu0-4` | CPU cluster 0 |
| `thermal_zone2` | `cpu5-9` | CPU cluster 1 |
| `thermal_zone3` | `cpu10-14` | CPU cluster 2 |
| `thermal_zone4` | `cpu15-19` | CPU cluster 3 |
| `thermal_zone5` | `gpu` | GPU proximity |
| `thermal_zone6` | `uncore` | Uncore |

The mapping is only applied when the machine exposes exactly seven `acpitz` zones; other layouts get `sensor="unknown"` and `cpu_temperature_celsius` falls back to the first zone labelled `cpu`/`soc`.


## Building and installing

Run on the DGX Spark, with the Go language installed, in the root directory of this repository:

```bash
go build .
```

```bash
sudo cp ./dgx-spark-prometheus /usr/local/bin/
sudo cp ./dgx-spark-prometheus.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now dgx-spark-prometheus
sudo systemctl start dgx-spark-prometheus
```

### How to transfer build to another DGX Spark

On the originating DGX Spark `spark1`:

```
tladmin@spark1:~/dgx-spark-prometheus$ scp dgx-spark-prometheus dgx-spark-prometheus.service spark2:~
```

On the receiveing DGX Spark `spark2`:

```
tladmin@spark2:~ sudo mv ./dgx-spark-prometheus /usr/local/bin/
tladmin@spark2:~ sudo mv ./dgx-spark-prometheus.service /etc/systemd/system/
tladmin@spark2:~ sudo systemctl daemon-reload
tladmin@spark2:~ sudo systemctl enable --now dgx-spark-prometheus
tladmin@spark2:~ sudo systemctl start dgx-spark-prometheus
```

## Docker

CI builds `linux/arm64` images and pushes them to GHCR on every push to `main` and on `v*` tags.

```bash
docker compose up -d
curl -s localhost:9835/metrics | grep gpu_
```

The image is distroless (`gcr.io/distroless/base-debian12`, ~40 MB) and ships no metric dependencies: `nvidia-smi` and `libnvidia-ml` are injected by the NVIDIA container runtime at start. `compose.yml` publishes port `9835`, mounts host `/sys` read-only so the network metrics keep the real DGX Spark interface names (`enP7s7`, `wlP9s9`, ...), and uses `uts: host` so the `host` label matches the machine name.

## Prometheus configuration

```
scrape_configs:
  - job_name: 'dgx_spark'
    scrape_interval: 5s
    static_configs:
      - targets: ['spark1:9835', 'spark2:9835', ...]
    metrics_path: /metrics
    scheme: http
```


## Data Sources

| Metric | Source |
|--------|--------|
| CPU usage | `/proc/stat` (sampled every second in the background, 5 s rolling average) |
| CPU temperature | `/sys/class/thermal/thermal_zone*/` |
| CPU frequency | `/sys/devices/system/cpu/cpu*/cpufreq/scaling_cur_freq` |
| GPU metrics | `nvidia-smi --query-gpu=...` |
| Memory | `/proc/meminfo` |
| Disk I/O | `/proc/diskstats` |
| Disk capacity | `statfs("/")` |
| Network I/O | `/sys/class/net/<iface>/statistics/` |
