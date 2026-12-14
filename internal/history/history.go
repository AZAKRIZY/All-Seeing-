// Package history keeps recent samples in memory for a fixed retention window
// and snapshots them to disk so a restart doesn't lose them.
//
// A series is a name ("host", "db", "container/<name>") with a fixed list of
// fields; each point holds one value per field.
package history

import (
	"encoding/gob"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"sync"
	"time"
)

type Point struct {
	T int64 // unix seconds
	V []float64
}

type series struct {
	Fields []string
	Points []Point // ordered by T
}

type Store struct {
	mu        sync.RWMutex
	retention time.Duration
	maxPoints int
	series    map[string]*series
}

// New returns a store that keeps points for retention, with at most
// retention/interval (+ slack) points per series.
func New(retention, interval time.Duration) *Store {
	return &Store{
		retention: retention,
		maxPoints: int(retention/interval) + 16,
		series:    map[string]*series{},
	}
}

// Add appends a point. If the field list of an existing series changed, its
// old points are dropped. Non-finite values are stored as 0.
func (s *Store) Add(name string, t time.Time, fields []string, values []float64) {
	if len(fields) != len(values) {
		panic(fmt.Sprintf("history: %d fields, %d values", len(fields), len(values)))
	}
	v := make([]float64, len(values))
	for i, x := range values {
		if !math.IsNaN(x) && !math.IsInf(x, 0) {
			v[i] = x
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sr := s.series[name]
	if sr == nil || !slices.Equal(sr.Fields, fields) {
		sr = &series{Fields: slices.Clone(fields)}
		s.series[name] = sr
	}
	ts := t.Unix()
	if n := len(sr.Points); n > 0 && sr.Points[n-1].T >= ts {
		return // keep points strictly ordered
	}
	sr.Points = append(sr.Points, Point{T: ts, V: v})
	if over := len(sr.Points) - s.maxPoints; over > 0 {
		sr.Points = slices.Delete(sr.Points, 0, over)
	}
}

// Prune drops points older than the retention window, and series left empty.
func (s *Store) Prune(now time.Time) {
	cutoff := now.Add(-s.retention).Unix()
	s.mu.Lock()
	defer s.mu.Unlock()
	for name, sr := range s.series {
		i := sort.Search(len(sr.Points), func(i int) bool { return sr.Points[i].T >= cutoff })
		if i > 0 {
			sr.Points = slices.Delete(sr.Points, 0, i)
		}
		if len(sr.Points) == 0 {
			delete(s.series, name)
		}
	}
}

// SeriesInfo describes one stored series.
type SeriesInfo struct {
	Name   string   `json:"name"`
	Fields []string `json:"fields"`
	From   int64    `json:"from"`
	To     int64    `json:"to"`
	Points int      `json:"points"`
}

func (s *Store) List() []SeriesInfo {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]SeriesInfo, 0, len(s.series))
	for name, sr := range s.series {
		info := SeriesInfo{Name: name, Fields: slices.Clone(sr.Fields), Points: len(sr.Points)}
		if n := len(sr.Points); n > 0 {
			info.From, info.To = sr.Points[0].T, sr.Points[n-1].T
		}
		out = append(out, info)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Result is a downsampled slice of one series. Each point is [t, v1, v2, ...].
type Result struct {
	Series string      `json:"series"`
	Fields []string    `json:"fields"`
	Step   int64       `json:"step"` // seconds per bucket; 0 if not downsampled
	Points [][]float64 `json:"points"`
}

// ErrNoSeries is returned by Query for an unknown series.
var ErrNoSeries = errors.New("history: no such series")

// Query returns the points of name with from <= t <= to, averaged into at most
// maxPoints buckets. Each bucket's timestamp is the start of the bucket.
func (s *Store) Query(name string, from, to int64, maxPoints int) (Result, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	sr := s.series[name]
	if sr == nil {
		return Result{}, ErrNoSeries
	}
	res := Result{Series: name, Fields: slices.Clone(sr.Fields), Points: [][]float64{}}
	lo := sort.Search(len(sr.Points), func(i int) bool { return sr.Points[i].T >= from })
	hi := sort.Search(len(sr.Points), func(i int) bool { return sr.Points[i].T > to })
	pts := sr.Points[lo:hi]
	if len(pts) == 0 {
		return res, nil
	}
	if len(pts) <= maxPoints {
		for _, p := range pts {
			res.Points = append(res.Points, append([]float64{float64(p.T)}, p.V...))
		}
		return res, nil
	}
	// Bucket over the data actually present (also keeps the span from overflowing).
	from = max(from, pts[0].T)
	to = min(to, pts[len(pts)-1].T)
	span := to - from + 1
	step := (span + int64(maxPoints) - 1) / int64(maxPoints)
	res.Step = step
	nf := len(sr.Fields)
	var (
		cur   int64 = -1
		sum         = make([]float64, nf)
		count int
		flush = func() {
			if count == 0 {
				return
			}
			row := make([]float64, nf+1)
			row[0] = float64(from + cur*step)
			for i := range sum {
				row[i+1] = sum[i] / float64(count)
				sum[i] = 0
			}
			res.Points = append(res.Points, row)
			count = 0
		}
	)
	for _, p := range pts {
		b := (p.T - from) / step
		if b != cur {
			flush()
			cur = b
		}
		for i, v := range p.V {
			sum[i] += v
		}
		count++
	}
	flush()
	return res, nil
}

type snapshot struct {
	Version int
	Series  map[string]*series
}

// Save writes the store to path atomically (temp file, fsync, rename), mode 0600.
func (s *Store) Save(path string) error {
	s.mu.RLock()
	snap := snapshot{Version: 1, Series: make(map[string]*series, len(s.series))}
	for k, v := range s.series {
		snap.Series[k] = &series{Fields: v.Fields, Points: slices.Clone(v.Points)}
	}
	s.mu.RUnlock()

	tmp, err := os.CreateTemp(filepath.Dir(path), ".history-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // no-op after a successful rename
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if err := gob.NewEncoder(tmp).Encode(&snap); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// Load replaces the store's content with the snapshot at path, then prunes.
// A missing file is not an error.
func (s *Store) Load(path string, now time.Time) error {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	var snap snapshot
	if err := gob.NewDecoder(f).Decode(&snap); err != nil {
		return fmt.Errorf("history snapshot %s: %w", path, err)
	}
	if snap.Version != 1 {
		return fmt.Errorf("history snapshot %s: unknown version %d", path, snap.Version)
	}
	s.mu.Lock()
	s.series = map[string]*series{}
	for name, sr := range snap.Series {
		if sr == nil || !validSeries(sr) {
			continue
		}
		if over := len(sr.Points) - s.maxPoints; over > 0 {
			sr.Points = sr.Points[over:]
		}
		s.series[name] = sr
	}
	s.mu.Unlock()
	s.Prune(now)
	return nil
}

func validSeries(sr *series) bool {
	var last int64 = math.MinInt64
	for _, p := range sr.Points {
		if len(p.V) != len(sr.Fields) || p.T <= last {
			return false
		}
		last = p.T
	}
	return true
}
