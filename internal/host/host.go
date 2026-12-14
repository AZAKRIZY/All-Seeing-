// Package host collects machine-level health: CPU, memory, swap, load, disk
// and network throughput, read from /proc and statfs.
package host

import (
	"bufio"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
)

type Disk struct {
	Mount       string  `json:"mount"`
	TotalBytes  uint64  `json:"total_bytes"`
	UsedBytes   uint64  `json:"used_bytes"`
	AvailBytes  uint64  `json:"avail_bytes"`
	UsedPercent float64 `json:"used_percent"`
	Error       string  `json:"error,omitempty"`
}

type Sample struct {
	Time           time.Time `json:"time"`
	Hostname       string    `json:"hostname"`
	UptimeSeconds  float64   `json:"uptime_seconds"`
	CPUCount       int       `json:"cpu_count"`
	CPUPercent     float64   `json:"cpu_percent"`
	IOWaitPercent  float64   `json:"iowait_percent"`
	Load1          float64   `json:"load1"`
	Load5          float64   `json:"load5"`
	Load15         float64   `json:"load15"`
	MemTotalBytes  uint64    `json:"mem_total_bytes"`
	MemUsedBytes   uint64    `json:"mem_used_bytes"`
	MemUsedPercent float64   `json:"mem_used_percent"`
	SwapTotalBytes uint64    `json:"swap_total_bytes"`
	SwapUsedBytes  uint64    `json:"swap_used_bytes"`
	Disks          []Disk    `json:"disks"`
	NetRxBps       float64   `json:"net_rx_bytes_per_sec"`
	NetTxBps       float64   `json:"net_tx_bytes_per_sec"`
}

// HistoryFields and HistoryValues define the "host" history series.
func HistoryFields(disks []string) []string {
	f := []string{"cpu_percent", "iowait_percent", "load1", "mem_used_percent", "swap_used_bytes",
		"net_rx_bytes_per_sec", "net_tx_bytes_per_sec"}
	for _, d := range disks {
		f = append(f, "disk_used_percent:"+d)
	}
	return f
}

func (s Sample) HistoryValues() []float64 {
	v := []float64{s.CPUPercent, s.IOWaitPercent, s.Load1, s.MemUsedPercent, float64(s.SwapUsedBytes),
		s.NetRxBps, s.NetTxBps}
	for _, d := range s.Disks {
		v = append(v, d.UsedPercent)
	}
	return v
}

type cpuTimes struct {
	total, idle, iowait uint64
}

// parseStat reads /proc/stat: aggregate CPU times and the number of CPUs.
func parseStat(r io.Reader) (cpuTimes, int, error) {
	var (
		t     cpuTimes
		n     int
		found bool
	)
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) == 0 || !strings.HasPrefix(f[0], "cpu") {
			continue
		}
		if f[0] != "cpu" {
			n++
			continue
		}
		if len(f) < 6 {
			return t, 0, fmt.Errorf("short cpu line")
		}
		// user nice system idle iowait irq softirq steal [guest guest_nice]
		// guest time is already counted in user, so stop at steal.
		for i := 1; i < len(f) && i <= 8; i++ {
			v, err := strconv.ParseUint(f[i], 10, 64)
			if err != nil {
				return t, 0, err
			}
			t.total += v
			switch i {
			case 4:
				t.idle += v
			case 5:
				t.idle += v
				t.iowait = v
			}
		}
		found = true
	}
	if err := sc.Err(); err != nil {
		return t, 0, err
	}
	if !found {
		return t, 0, fmt.Errorf("no cpu line in /proc/stat")
	}
	return t, n, nil
}

// parseMeminfo returns /proc/meminfo values in bytes.
func parseMeminfo(r io.Reader) (map[string]uint64, error) {
	m := map[string]uint64{}
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		key, rest, ok := strings.Cut(sc.Text(), ":")
		if !ok {
			continue
		}
		f := strings.Fields(rest)
		if len(f) == 0 {
			continue
		}
		v, err := strconv.ParseUint(f[0], 10, 64)
		if err != nil {
			continue
		}
		if len(f) > 1 && f[1] == "kB" {
			v *= 1024
		}
		m[key] = v
	}
	return m, sc.Err()
}

func parseLoadavg(s string) (l1, l5, l15 float64, err error) {
	f := strings.Fields(s)
	if len(f) < 3 {
		return 0, 0, 0, fmt.Errorf("bad loadavg %q", s)
	}
	vals := make([]float64, 3)
	for i := range vals {
		if vals[i], err = strconv.ParseFloat(f[i], 64); err != nil {
			return 0, 0, 0, err
		}
	}
	return vals[0], vals[1], vals[2], nil
}

// virtualIface reports interfaces whose traffic would double-count or isn't
// external: loopback, Docker bridges and container veth pairs.
func virtualIface(name string) bool {
	return name == "lo" || strings.HasPrefix(name, "veth") || strings.HasPrefix(name, "docker") ||
		strings.HasPrefix(name, "br-")
}

// parseNetDev sums received and sent bytes over non-virtual interfaces.
func parseNetDev(r io.Reader) (rx, tx uint64, err error) {
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		name, rest, ok := strings.Cut(sc.Text(), ":")
		if !ok {
			continue // header lines
		}
		name = strings.TrimSpace(name)
		if virtualIface(name) {
			continue
		}
		f := strings.Fields(rest)
		if len(f) < 9 {
			continue
		}
		r, err1 := strconv.ParseUint(f[0], 10, 64)
		t, err2 := strconv.ParseUint(f[8], 10, 64)
		if err1 != nil || err2 != nil {
			continue
		}
		rx += r
		tx += t
	}
	return rx, tx, sc.Err()
}

// rate returns the per-second rate of a counter, or 0 if it went backwards
// (counter reset) or no time passed.
func rate(prev, cur uint64, dt time.Duration) float64 {
	if cur < prev || dt <= 0 {
		return 0
	}
	return float64(cur-prev) / dt.Seconds()
}

func percent(part, whole float64) float64 {
	if whole <= 0 {
		return 0
	}
	return part / whole * 100
}
