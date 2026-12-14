// Package agent ties the collectors, the history store and the RPC methods
// together, and serves them on the Unix socket.
package agent

import (
	"context"
	"log/slog"
	"path/filepath"
	"sync"
	"time"

	"all-seeing/internal/audit"
	"all-seeing/internal/config"
	"all-seeing/internal/docker"
	"all-seeing/internal/history"
	"all-seeing/internal/host"
	"all-seeing/internal/pgstats"
	"all-seeing/internal/rpc"
)

// ContainerStats are rates computed between two samples of one container.
type ContainerStats struct {
	Time          time.Time `json:"time"`
	CPUPercent    float64   `json:"cpu_percent"` // 100 = one full core, like `docker stats`
	MemBytes      uint64    `json:"mem_bytes"`
	MemLimitBytes uint64    `json:"mem_limit_bytes"`
	MemPercent    float64   `json:"mem_percent"`
	NetRxBps      float64   `json:"net_rx_bytes_per_sec"`
	NetTxBps      float64   `json:"net_tx_bytes_per_sec"`
	BlkReadBps    float64   `json:"blk_read_bytes_per_sec"`
	BlkWriteBps   float64   `json:"blk_write_bytes_per_sec"`
	PIDs          uint64    `json:"pids"`
}

var containerFields = []string{"running", "cpu_percent", "mem_bytes", "mem_percent",
	"net_rx_bytes_per_sec", "net_tx_bytes_per_sec", "blk_read_bytes_per_sec", "blk_write_bytes_per_sec"}

type rawSample struct {
	t time.Time
	s docker.RawStats
}

type Agent struct {
	cfg     config.Config
	version string
	log     *slog.Logger
	docker  *docker.Client
	hist    *history.Store
	hostC   *host.Collector
	pgC     *pgstats.Collector // nil when Postgres monitoring is off
	audit   *audit.Logger
	limiter *limiter
	mux     *rpc.Mux
	started time.Time

	mu       sync.RWMutex
	lastHost *host.Sample
	lastDB   *pgstats.Sample
	stats    map[string]ContainerStats // by container ID
	prevRaw  map[string]rawSample      // by container ID
}

func New(cfg config.Config, version string, log *slog.Logger, auditLog *audit.Logger) *Agent {
	a := &Agent{
		cfg:     cfg,
		version: version,
		log:     log,
		docker:  docker.New(cfg.DockerSocket),
		hist:    history.New(cfg.Retention.D(), cfg.Interval.D()),
		hostC:   host.NewCollector(cfg.Disks),
		audit:   auditLog,
		limiter: newLimiter(cfg.Control.MaxActionsPerMinute, time.Minute),
		started: time.Now().UTC(),
		stats:   map[string]ContainerStats{},
		prevRaw: map[string]rawSample{},
	}
	if cfg.Postgres.Enabled {
		a.pgC = pgstats.NewCollector(cfg.Postgres, a.containerIP, log)
	}
	a.mux = a.routes()
	return a
}

func (a *Agent) historyPath() string { return filepath.Join(a.cfg.StateDir, "history.gob") }

// Run collects samples every interval until ctx is cancelled, snapshotting
// history to disk every 5 minutes and on exit.
func (a *Agent) Run(ctx context.Context) {
	if err := a.hist.Load(a.historyPath(), time.Now()); err != nil {
		a.log.Warn("could not load history snapshot, starting empty", "err", err)
	}
	save := func() {
		a.hist.Prune(time.Now())
		if err := a.hist.Save(a.historyPath()); err != nil {
			a.log.Error("could not save history snapshot", "err", err)
		}
	}
	defer func() {
		save()
		if a.pgC != nil {
			a.pgC.Close()
		}
	}()

	tick := time.NewTicker(a.cfg.Interval.D())
	defer tick.Stop()
	snap := time.NewTicker(5 * time.Minute)
	defer snap.Stop()

	a.collect(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			a.collect(ctx)
		case <-snap.C:
			save()
		}
	}
}

func (a *Agent) collect(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, a.cfg.Interval.D())
	defer cancel()
	var wg sync.WaitGroup
	wg.Go(func() { a.collectHost() })
	wg.Go(func() { a.collectContainers(ctx) })
	if a.pgC != nil {
		wg.Go(func() { a.collectDB(ctx) })
	}
	wg.Wait()
}

func (a *Agent) collectHost() {
	s, err := a.hostC.Collect()
	if err != nil {
		a.log.Debug("host sample failed", "err", err)
		return
	}
	a.hist.Add("host", s.Time, host.HistoryFields(a.cfg.Disks), s.HistoryValues())
	a.mu.Lock()
	a.lastHost = &s
	a.mu.Unlock()
}

func (a *Agent) collectDB(ctx context.Context) {
	s := a.pgC.Collect(ctx)
	a.hist.Add("db", s.Time, pgstats.HistoryFields, s.HistoryValues())
	a.mu.Lock()
	a.lastDB = &s
	a.mu.Unlock()
}

func (a *Agent) collectContainers(ctx context.Context) {
	list, err := a.docker.List(ctx)
	if err != nil {
		a.log.Warn("docker list failed", "err", err)
		return
	}
	type result struct {
		id  string
		raw docker.RawStats
		t   time.Time
	}
	var (
		results = make(chan result, len(list))
		sem     = make(chan struct{}, 4)
		wg      sync.WaitGroup
	)
	for _, c := range list {
		if c.State != "running" {
			continue
		}
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			raw, err := a.docker.Stats(ctx, c.ID)
			if err != nil {
				a.log.Debug("container stats failed", "container", c.Name, "err", err)
				return
			}
			results <- result{id: c.ID, raw: raw, t: time.Now()}
		})
	}
	wg.Wait()
	close(results)

	now := time.Now()
	a.mu.Lock()
	defer a.mu.Unlock()
	fresh := map[string]rawSample{}
	for r := range results {
		fresh[r.id] = rawSample{t: r.t, s: r.raw}
	}
	newStats := map[string]ContainerStats{}
	for _, c := range list {
		series := "container/" + c.Name
		cur, ok := fresh[c.ID]
		if !ok {
			a.hist.Add(series, now, containerFields, make([]float64, len(containerFields)))
			continue
		}
		st := ContainerStats{
			Time: cur.t.UTC(), MemBytes: cur.s.MemUsage, MemLimitBytes: cur.s.MemLimit, PIDs: cur.s.PIDs,
		}
		if cur.s.MemLimit > 0 {
			st.MemPercent = float64(cur.s.MemUsage) / float64(cur.s.MemLimit) * 100
		}
		if prev, ok := a.prevRaw[c.ID]; ok {
			dt := cur.t.Sub(prev.t)
			if dSys := diff(prev.s.SystemTotal, cur.s.SystemTotal); dSys > 0 {
				st.CPUPercent = float64(diff(prev.s.CPUTotal, cur.s.CPUTotal)) / float64(dSys) *
					float64(cur.s.OnlineCPUs) * 100
			}
			st.NetRxBps = rate(prev.s.NetRx, cur.s.NetRx, dt)
			st.NetTxBps = rate(prev.s.NetTx, cur.s.NetTx, dt)
			st.BlkReadBps = rate(prev.s.BlkRead, cur.s.BlkRead, dt)
			st.BlkWriteBps = rate(prev.s.BlkWrite, cur.s.BlkWrite, dt)
		}
		newStats[c.ID] = st
		a.hist.Add(series, now, containerFields, []float64{1, st.CPUPercent, float64(st.MemBytes), st.MemPercent,
			st.NetRxBps, st.NetTxBps, st.BlkReadBps, st.BlkWriteBps})
	}
	a.prevRaw, a.stats = fresh, newStats
}

// diff returns cur-prev, or 0 if the counter went backwards (container restarted).
func diff(prev, cur uint64) uint64 {
	if cur < prev {
		return 0
	}
	return cur - prev
}

func rate(prev, cur uint64, dt time.Duration) float64 {
	if dt <= 0 {
		return 0
	}
	return float64(diff(prev, cur)) / dt.Seconds()
}

// containerIP resolves a container name to its first network IP; used to reach Postgres.
func (a *Agent) containerIP(ctx context.Context, name string) (string, error) {
	c, err := a.findContainer(ctx, name)
	if err != nil {
		return "", err
	}
	in, err := a.docker.Inspect(ctx, c.ID)
	if err != nil {
		return "", err
	}
	if len(in.IPs) == 0 {
		return "", docker.ErrNotFound
	}
	return in.IPs[0], nil
}

// limiter is a token bucket: up to n actions, refilled at n per period.
type limiter struct {
	mu     sync.Mutex
	tokens float64
	max    float64
	perSec float64
	last   time.Time
}

func newLimiter(n int, period time.Duration) *limiter {
	return &limiter{tokens: float64(n), max: float64(n), perSec: float64(n) / period.Seconds()}
}

func (l *limiter) allow(now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.last.IsZero() {
		l.tokens = min(l.max, l.tokens+now.Sub(l.last).Seconds()*l.perSec)
	}
	l.last = now
	if l.tokens < 1 {
		return false
	}
	l.tokens--
	return true
}
