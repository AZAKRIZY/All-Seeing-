//go:build linux

package host

import (
	"bytes"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Collector keeps the previous counters so CPU and network can be reported as
// rates between two calls.
type Collector struct {
	disks    []string
	prevTime time.Time
	prevCPU  cpuTimes
	prevRx   uint64
	prevTx   uint64
}

func NewCollector(disks []string) *Collector { return &Collector{disks: disks} }

// Collect reads one sample. The first call reports 0 for CPU and network rates.
func (c *Collector) Collect() (Sample, error) {
	now := time.Now()
	s := Sample{Time: now.UTC()}
	s.Hostname, _ = os.Hostname()

	f, err := os.Open("/proc/stat")
	if err != nil {
		return s, err
	}
	cpu, n, err := parseStat(f)
	f.Close()
	if err != nil {
		return s, err
	}
	s.CPUCount = n
	if !c.prevTime.IsZero() && cpu.total > c.prevCPU.total {
		dt := float64(cpu.total - c.prevCPU.total)
		busy := dt - float64(cpu.idle-c.prevCPU.idle)
		s.CPUPercent = percent(busy, dt)
		s.IOWaitPercent = percent(float64(cpu.iowait-c.prevCPU.iowait), dt)
	}

	f, err = os.Open("/proc/meminfo")
	if err != nil {
		return s, err
	}
	mem, err := parseMeminfo(f)
	f.Close()
	if err != nil {
		return s, err
	}
	s.MemTotalBytes = mem["MemTotal"]
	if avail := mem["MemAvailable"]; avail <= s.MemTotalBytes {
		s.MemUsedBytes = s.MemTotalBytes - avail
	}
	s.MemUsedPercent = percent(float64(s.MemUsedBytes), float64(s.MemTotalBytes))
	s.SwapTotalBytes = mem["SwapTotal"]
	if free := mem["SwapFree"]; free <= s.SwapTotalBytes {
		s.SwapUsedBytes = s.SwapTotalBytes - free
	}

	if b, err := os.ReadFile("/proc/loadavg"); err == nil {
		s.Load1, s.Load5, s.Load15, _ = parseLoadavg(string(b))
	}
	if b, err := os.ReadFile("/proc/uptime"); err == nil {
		if f := strings.Fields(string(b)); len(f) > 0 {
			s.UptimeSeconds, _ = strconv.ParseFloat(f[0], 64)
		}
	}

	var rx, tx uint64
	if b, err := os.ReadFile("/proc/net/dev"); err == nil {
		rx, tx, _ = parseNetDev(bytes.NewReader(b))
		if !c.prevTime.IsZero() {
			dt := now.Sub(c.prevTime)
			s.NetRxBps = rate(c.prevRx, rx, dt)
			s.NetTxBps = rate(c.prevTx, tx, dt)
		}
	}

	for _, mount := range c.disks {
		s.Disks = append(s.Disks, statDisk(mount))
	}

	c.prevTime, c.prevCPU, c.prevRx, c.prevTx = now, cpu, rx, tx
	return s, nil
}

func statDisk(mount string) Disk {
	d := Disk{Mount: mount}
	var st syscall.Statfs_t
	if err := syscall.Statfs(mount, &st); err != nil {
		d.Error = "statfs failed"
		return d
	}
	bs := uint64(st.Bsize)
	d.TotalBytes = st.Blocks * bs
	d.AvailBytes = st.Bavail * bs
	free := st.Bfree * bs
	if free <= d.TotalBytes {
		d.UsedBytes = d.TotalBytes - free
	}
	// Same formula as df: used / (used + available to unprivileged users).
	d.UsedPercent = percent(float64(d.UsedBytes), float64(d.UsedBytes+d.AvailBytes))
	return d
}
