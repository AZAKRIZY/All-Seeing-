// Package docker is a minimal client for the Docker Engine API over its Unix
// socket. It covers only what the agent needs (list, inspect, stats, logs,
// start/stop/restart) so there is no general-purpose Docker access in the code.
package docker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

var (
	ErrNotFound    = errors.New("docker: no such container")
	ErrUnavailable = errors.New("docker: engine unavailable")
)

// Response size caps: a misbehaving engine can't make the agent buffer without bound.
const (
	maxListBytes    = 8 << 20
	maxInspectBytes = 4 << 20
	maxStatsBytes   = 1 << 20
)

type Client struct {
	hc *http.Client
}

func New(socket string) *Client {
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", socket)
		},
		MaxIdleConns:          8,
		IdleConnTimeout:       30 * time.Second,
		ResponseHeaderTimeout: 90 * time.Second, // stop/restart wait for the container
		DisableCompression:    true,
	}
	return &Client{hc: &http.Client{Transport: tr}}
}

// fullIDRe matches a full 64-hex container ID: the only kind of ID that is
// ever placed in a request path.
var fullIDRe = regexp.MustCompile(`^[a-f0-9]{64}$`)

func (c *Client) do(ctx context.Context, method, path string, q url.Values) (*http.Response, error) {
	u := url.URL{Scheme: "http", Host: "docker", Path: path, RawQuery: q.Encode()}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	return resp, nil
}

func (c *Client) getJSON(ctx context.Context, path string, q url.Values, limit int64, dst any) error {
	resp, err := c.do(ctx, http.MethodGet, path, q)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if err := statusErr(resp); err != nil {
		return err
	}
	return json.NewDecoder(io.LimitReader(resp.Body, limit)).Decode(dst)
}

func statusErr(resp *http.Response) error {
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return ErrNotFound
	case resp.StatusCode >= 400:
		var body struct {
			Message string `json:"message"`
		}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&body)
		return fmt.Errorf("docker: HTTP %d: %s", resp.StatusCode, body.Message)
	}
	return nil
}

func pathFor(id, suffix string) (string, error) {
	if !fullIDRe.MatchString(id) {
		return "", fmt.Errorf("docker: refusing non-canonical container id")
	}
	return "/containers/" + id + suffix, nil
}

// Container is what the agent exposes about a container. Environment,
// mounts and command lines are left out on purpose: they often hold secrets.
type Container struct {
	ID             string            `json:"id"`
	Name           string            `json:"name"`
	Image          string            `json:"image"`
	State          string            `json:"state"`  // created, running, paused, restarting, removing, exited, dead
	Status         string            `json:"status"` // human text, e.g. "Up 3 hours (healthy)"
	Health         string            `json:"health,omitempty"`
	Created        int64             `json:"created"`
	ComposeProject string            `json:"compose_project,omitempty"`
	ComposeService string            `json:"compose_service,omitempty"`
	Labels         map[string]string `json:"-"`
}

// List returns every container (running or not), sorted by name.
func (c *Client) List(ctx context.Context) ([]Container, error) {
	var raw []struct {
		ID      string            `json:"Id"`
		Names   []string          `json:"Names"`
		Image   string            `json:"Image"`
		State   string            `json:"State"`
		Status  string            `json:"Status"`
		Created int64             `json:"Created"`
		Labels  map[string]string `json:"Labels"`
	}
	if err := c.getJSON(ctx, "/containers/json", url.Values{"all": {"1"}}, maxListBytes, &raw); err != nil {
		return nil, err
	}
	out := make([]Container, 0, len(raw))
	for _, r := range raw {
		if !fullIDRe.MatchString(r.ID) {
			continue
		}
		name := r.ID[:12]
		if len(r.Names) > 0 {
			name = strings.TrimPrefix(r.Names[0], "/")
		}
		out = append(out, Container{
			ID: r.ID, Name: name, Image: r.Image, State: r.State, Status: r.Status,
			Health: healthFromStatus(r.Status), Created: r.Created,
			ComposeProject: r.Labels["com.docker.compose.project"],
			ComposeService: r.Labels["com.docker.compose.service"],
			Labels:         r.Labels,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func healthFromStatus(s string) string {
	switch {
	case strings.Contains(s, "(healthy)"):
		return "healthy"
	case strings.Contains(s, "(unhealthy)"):
		return "unhealthy"
	case strings.Contains(s, "(health: starting)"):
		return "starting"
	}
	return ""
}

// Inspect holds the few inspect fields the agent uses.
type Inspect struct {
	Tty          bool
	RestartCount int
	StartedAt    string
	IPs          []string
}

func (c *Client) Inspect(ctx context.Context, id string) (Inspect, error) {
	p, err := pathFor(id, "/json")
	if err != nil {
		return Inspect{}, err
	}
	var raw struct {
		RestartCount int `json:"RestartCount"`
		Config       struct {
			Tty bool `json:"Tty"`
		} `json:"Config"`
		State struct {
			StartedAt string `json:"StartedAt"`
		} `json:"State"`
		NetworkSettings struct {
			Networks map[string]struct {
				IPAddress string `json:"IPAddress"`
			} `json:"Networks"`
		} `json:"NetworkSettings"`
	}
	if err := c.getJSON(ctx, p, nil, maxInspectBytes, &raw); err != nil {
		return Inspect{}, err
	}
	in := Inspect{Tty: raw.Config.Tty, RestartCount: raw.RestartCount, StartedAt: raw.State.StartedAt}
	names := make([]string, 0, len(raw.NetworkSettings.Networks))
	for n := range raw.NetworkSettings.Networks {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if ip := raw.NetworkSettings.Networks[n].IPAddress; net.ParseIP(ip) != nil {
			in.IPs = append(in.IPs, ip)
		}
	}
	return in, nil
}

// RawStats are the cumulative counters of one stats read.
type RawStats struct {
	CPUTotal    uint64 // container CPU time, ns
	SystemTotal uint64 // host CPU time, ns
	OnlineCPUs  int
	MemUsage    uint64 // excluding reclaimable page cache
	MemLimit    uint64
	NetRx       uint64
	NetTx       uint64
	BlkRead     uint64
	BlkWrite    uint64
	PIDs        uint64
}

// Stats reads one stats snapshot (one-shot: it doesn't wait a second for a
// second sample, the agent computes rates between its own samples).
func (c *Client) Stats(ctx context.Context, id string) (RawStats, error) {
	p, err := pathFor(id, "/stats")
	if err != nil {
		return RawStats{}, err
	}
	var raw struct {
		CPUStats struct {
			CPUUsage struct {
				TotalUsage  uint64   `json:"total_usage"`
				PercpuUsage []uint64 `json:"percpu_usage"`
			} `json:"cpu_usage"`
			SystemCPUUsage uint64 `json:"system_cpu_usage"`
			OnlineCPUs     int    `json:"online_cpus"`
		} `json:"cpu_stats"`
		MemoryStats struct {
			Usage uint64            `json:"usage"`
			Limit uint64            `json:"limit"`
			Stats map[string]uint64 `json:"stats"`
		} `json:"memory_stats"`
		Networks map[string]struct {
			RxBytes uint64 `json:"rx_bytes"`
			TxBytes uint64 `json:"tx_bytes"`
		} `json:"networks"`
		BlkioStats struct {
			IOServiceBytesRecursive []struct {
				Op    string `json:"op"`
				Value uint64 `json:"value"`
			} `json:"io_service_bytes_recursive"`
		} `json:"blkio_stats"`
		PidsStats struct {
			Current uint64 `json:"current"`
		} `json:"pids_stats"`
	}
	q := url.Values{"stream": {"false"}, "one-shot": {"true"}}
	if err := c.getJSON(ctx, p, q, maxStatsBytes, &raw); err != nil {
		return RawStats{}, err
	}
	s := RawStats{
		CPUTotal:    raw.CPUStats.CPUUsage.TotalUsage,
		SystemTotal: raw.CPUStats.SystemCPUUsage,
		OnlineCPUs:  raw.CPUStats.OnlineCPUs,
		MemLimit:    raw.MemoryStats.Limit,
		PIDs:        raw.PidsStats.Current,
	}
	if s.OnlineCPUs == 0 {
		s.OnlineCPUs = len(raw.CPUStats.CPUUsage.PercpuUsage)
	}
	// Same as `docker stats`: usage minus inactive page cache (cgroup v2, then v1).
	cache, ok := raw.MemoryStats.Stats["inactive_file"]
	if !ok {
		cache = raw.MemoryStats.Stats["total_inactive_file"]
	}
	s.MemUsage = raw.MemoryStats.Usage
	if cache < s.MemUsage {
		s.MemUsage -= cache
	}
	for _, n := range raw.Networks {
		s.NetRx += n.RxBytes
		s.NetTx += n.TxBytes
	}
	for _, b := range raw.BlkioStats.IOServiceBytesRecursive {
		switch strings.ToLower(b.Op) {
		case "read":
			s.BlkRead += b.Value
		case "write":
			s.BlkWrite += b.Value
		}
	}
	return s, nil
}

// Action is one of the lifecycle operations the agent allows.
type Action string

const (
	Start   Action = "start"
	Stop    Action = "stop"
	Restart Action = "restart"
)

// Do runs a lifecycle action. timeout is how long Docker waits for the
// container to stop before killing it (stop and restart only).
// It reports changed=false when the container was already in that state.
func (c *Client) Do(ctx context.Context, id string, a Action, timeout time.Duration) (changed bool, err error) {
	switch a {
	case Start, Stop, Restart:
	default:
		return false, fmt.Errorf("docker: unknown action %q", a)
	}
	p, err := pathFor(id, "/"+string(a))
	if err != nil {
		return false, err
	}
	q := url.Values{}
	if a != Start {
		q.Set("t", strconv.Itoa(int(timeout.Seconds())))
	}
	resp, err := c.do(ctx, http.MethodPost, p, q)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotModified {
		return false, nil
	}
	if err := statusErr(resp); err != nil {
		return false, err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	return true, nil
}

// Logs returns the last tail lines of a container's logs, at most maxBytes
// of log data. since (unix seconds) limits it to newer lines when > 0.
func (c *Client) Logs(ctx context.Context, id string, tty bool, tail int, since int64, maxBytes int64) ([]LogLine, bool, error) {
	p, err := pathFor(id, "/logs")
	if err != nil {
		return nil, false, err
	}
	q := url.Values{
		"stdout": {"1"}, "stderr": {"1"}, "timestamps": {"1"},
		"tail": {strconv.Itoa(tail)},
	}
	if since > 0 {
		q.Set("since", strconv.FormatInt(since, 10))
	}
	resp, err := c.do(ctx, http.MethodGet, p, q)
	if err != nil {
		return nil, false, err
	}
	defer resp.Body.Close()
	if err := statusErr(resp); err != nil {
		return nil, false, err
	}
	lines, truncated, err := readLogs(resp.Body, tty, maxBytes)
	return lines, truncated, err
}
