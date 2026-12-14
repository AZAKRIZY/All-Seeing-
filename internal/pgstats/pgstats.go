// Package pgstats samples Postgres load: connections, activity, transaction
// rate, cache hit ratio, locks and database sizes.
//
// It connects as a monitoring role (pg_monitor) in a read-only session with a
// short statement timeout, and only ever reads statistics views: no query text
// and no table data leave the database.
package pgstats

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"all-seeing/internal/config"
)

type Database struct {
	Name        string  `json:"name"`
	SizeBytes   int64   `json:"size_bytes"`
	Connections int     `json:"connections"`
	TPS         float64 `json:"tps"`
}

type Sample struct {
	Time              time.Time  `json:"time"`
	Up                bool       `json:"up"`
	Error             string     `json:"error,omitempty"`
	Version           string     `json:"version,omitempty"`
	MaxConnections    int        `json:"max_connections"`
	Connections       int        `json:"connections"`
	Active            int        `json:"active"`
	IdleInTransaction int        `json:"idle_in_transaction"`
	WaitingOnLocks    int        `json:"waiting_on_locks"`
	LongRunning       int        `json:"long_running"` // active for over a minute
	OldestXactSeconds float64    `json:"oldest_transaction_seconds"`
	TPS               float64    `json:"tps"`
	RollbacksPerSec   float64    `json:"rollbacks_per_sec"`
	CacheHitPercent   float64    `json:"cache_hit_percent"`
	DeadlocksPerSec   float64    `json:"deadlocks_per_sec"`
	TempBytesPerSec   float64    `json:"temp_bytes_per_sec"`
	TotalSizeBytes    int64      `json:"total_size_bytes"`
	Databases         []Database `json:"databases"`
}

// HistoryFields and HistoryValues define the "db" history series.
var HistoryFields = []string{"up", "connections", "active", "idle_in_transaction", "waiting_on_locks",
	"long_running", "tps", "rollbacks_per_sec", "cache_hit_percent", "deadlocks_per_sec", "total_size_bytes"}

func (s Sample) HistoryValues() []float64 {
	up := 0.0
	if s.Up {
		up = 1
	}
	return []float64{up, float64(s.Connections), float64(s.Active), float64(s.IdleInTransaction),
		float64(s.WaitingOnLocks), float64(s.LongRunning), s.TPS, s.RollbacksPerSec, s.CacheHitPercent,
		s.DeadlocksPerSec, float64(s.TotalSizeBytes)}
}

// HostResolver returns the address of the Postgres container.
type HostResolver func(ctx context.Context, container string) (string, error)

type counters struct {
	commit, rollback, blksRead, blksHit, deadlocks, tempBytes int64
}

type Collector struct {
	cfg     config.Postgres
	resolve HostResolver
	log     *slog.Logger

	conn     *pgx.Conn
	version  string
	prevTime time.Time
	prev     counters
	prevDB   map[string]int64 // commits+rollbacks per database
	lastErr  string
}

func NewCollector(cfg config.Postgres, resolve HostResolver, log *slog.Logger) *Collector {
	return &Collector{cfg: cfg, resolve: resolve, log: log}
}

func (c *Collector) Close() {
	if c.conn != nil {
		c.conn.Close(context.Background())
		c.conn = nil
	}
}

// Collect takes one sample. Failures are reported in the sample (Up=false),
// not as an error, so the UI can show the database as down.
func (c *Collector) Collect(ctx context.Context) Sample {
	now := time.Now()
	s, err := c.collect(ctx, now)
	s.Time = now.UTC()
	if err != nil {
		s = Sample{Time: now.UTC(), Error: publicError(err)}
		if msg := err.Error(); msg != c.lastErr {
			c.log.Warn("postgres sample failed", "err", msg)
			c.lastErr = msg
		}
		c.Close()
		c.prevTime = time.Time{}
		return s
	}
	if c.lastErr != "" {
		c.log.Info("postgres reachable again")
		c.lastErr = ""
	}
	return s
}

func (c *Collector) collect(ctx context.Context, now time.Time) (Sample, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if c.conn == nil {
		if err := c.connect(ctx); err != nil {
			return Sample{}, err
		}
	}
	s := Sample{Up: true, Version: c.version}

	err := c.conn.QueryRow(ctx, `
SELECT
  current_setting('max_connections')::int,
  count(*) FILTER (WHERE backend_type = 'client backend'),
  count(*) FILTER (WHERE backend_type = 'client backend' AND state = 'active'),
  count(*) FILTER (WHERE backend_type = 'client backend' AND state LIKE 'idle in transaction%'),
  count(*) FILTER (WHERE wait_event_type = 'Lock'),
  count(*) FILTER (WHERE backend_type = 'client backend' AND state = 'active' AND now() - query_start > interval '1 minute'),
  coalesce(extract(epoch FROM max(now() - xact_start) FILTER (WHERE backend_type = 'client backend')), 0)::float8
FROM pg_stat_activity
WHERE pid <> pg_backend_pid()`).Scan(&s.MaxConnections, &s.Connections, &s.Active, &s.IdleInTransaction,
		&s.WaitingOnLocks, &s.LongRunning, &s.OldestXactSeconds)
	if err != nil {
		return s, fmt.Errorf("activity query: %w", err)
	}

	rows, err := c.conn.Query(ctx, `
SELECT d.datname, s.numbackends, s.xact_commit, s.xact_rollback, s.blks_read, s.blks_hit,
       s.deadlocks, s.temp_bytes, pg_database_size(d.oid)
FROM pg_database d JOIN pg_stat_database s ON s.datid = d.oid
WHERE d.datallowconn AND NOT d.datistemplate
ORDER BY d.datname`)
	if err != nil {
		return s, fmt.Errorf("database query: %w", err)
	}
	var (
		cur   counters
		perDB = map[string]int64{}
	)
	for rows.Next() {
		var (
			d        Database
			backends int32
			k        counters
		)
		if err := rows.Scan(&d.Name, &backends, &k.commit, &k.rollback, &k.blksRead, &k.blksHit,
			&k.deadlocks, &k.tempBytes, &d.SizeBytes); err != nil {
			rows.Close()
			return s, fmt.Errorf("database row: %w", err)
		}
		d.Connections = int(backends)
		cur.commit += k.commit
		cur.rollback += k.rollback
		cur.blksRead += k.blksRead
		cur.blksHit += k.blksHit
		cur.deadlocks += k.deadlocks
		cur.tempBytes += k.tempBytes
		perDB[d.Name] = k.commit + k.rollback
		s.TotalSizeBytes += d.SizeBytes
		s.Databases = append(s.Databases, d)
	}
	if err := rows.Err(); err != nil {
		return s, fmt.Errorf("database rows: %w", err)
	}

	if !c.prevTime.IsZero() {
		dt := now.Sub(c.prevTime).Seconds()
		rate := func(prev, cur int64) float64 {
			if cur < prev || dt <= 0 { // stats reset
				return 0
			}
			return float64(cur-prev) / dt
		}
		s.TPS = rate(c.prev.commit+c.prev.rollback, cur.commit+cur.rollback)
		s.RollbacksPerSec = rate(c.prev.rollback, cur.rollback)
		s.DeadlocksPerSec = rate(c.prev.deadlocks, cur.deadlocks)
		s.TempBytesPerSec = rate(c.prev.tempBytes, cur.tempBytes)
		hit, read := cur.blksHit-c.prev.blksHit, cur.blksRead-c.prev.blksRead
		if hit >= 0 && read >= 0 && hit+read > 0 {
			s.CacheHitPercent = float64(hit) / float64(hit+read) * 100
		} else {
			s.CacheHitPercent = 100 // no reads in the interval
		}
		for i := range s.Databases {
			if p, ok := c.prevDB[s.Databases[i].Name]; ok {
				s.Databases[i].TPS = rate(p, perDB[s.Databases[i].Name])
			}
		}
	}
	c.prevTime, c.prev, c.prevDB = now, cur, perDB
	return s, nil
}

func (c *Collector) connect(ctx context.Context) error {
	host := c.cfg.Host
	if c.cfg.Container != "" {
		h, err := c.resolve(ctx, c.cfg.Container)
		if err != nil {
			return fmt.Errorf("resolve container %q: %w", c.cfg.Container, err)
		}
		host = h
	}
	if err := checkLocalHost(ctx, host); err != nil {
		return err
	}
	password, err := readSecret(os.ExpandEnv(c.cfg.PasswordFile))
	if err != nil {
		return fmt.Errorf("read password file: %w", err)
	}

	// Start from an empty config and set every field ourselves, so PG*
	// environment variables, service files and .pgpass have no say.
	pc, err := pgx.ParseConfig("")
	if err != nil {
		return err
	}
	pc.Host = host
	pc.Port = c.cfg.Port
	pc.User = c.cfg.User
	pc.Password = password
	pc.Database = c.cfg.Database
	pc.TLSConfig = nil
	pc.Fallbacks = nil
	pc.ConnectTimeout = 5 * time.Second
	pc.RuntimeParams = map[string]string{
		"application_name":              "allseeing",
		"statement_timeout":             "5000",
		"lock_timeout":                  "1000",
		"default_transaction_read_only": "on",
	}
	pc.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol

	conn, err := pgx.ConnectConfig(ctx, pc)
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	c.conn = conn
	c.version = conn.PgConn().ParameterStatus("server_version")
	return nil
}

// checkLocalHost refuses to send the password anywhere but a loopback or
// private address: the connection is not encrypted.
func checkLocalHost(ctx context.Context, host string) error {
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return fmt.Errorf("resolve %q: %w", host, err)
	}
	for _, ip := range ips {
		if !ip.IP.IsLoopback() && !ip.IP.IsPrivate() {
			return fmt.Errorf("postgres host %q resolves to non-local address %s: refusing to connect unencrypted", host, ip.IP)
		}
	}
	return nil
}

func readSecret(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 4096))
	if err != nil {
		return "", err
	}
	return strings.TrimRight(string(b), "\r\n"), nil
}

// publicError is the error text sent to clients: short and without addresses.
func publicError(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case strings.Contains(err.Error(), "password authentication failed"):
		return "authentication failed"
	case strings.Contains(err.Error(), "read password file"):
		return "password file unreadable"
	case strings.Contains(err.Error(), "resolve container"):
		return "postgres container not found or not running"
	case strings.Contains(err.Error(), "non-local address"):
		return "refused: postgres host is not local"
	case strings.Contains(err.Error(), "connect"):
		return "connection failed"
	}
	return "query failed"
}
