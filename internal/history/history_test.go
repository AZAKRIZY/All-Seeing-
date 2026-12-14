package history

import (
	"math"
	"path/filepath"
	"testing"
	"time"
)

var fields = []string{"a", "b"}

func TestAddQueryDownsample(t *testing.T) {
	s := New(time.Hour, 10*time.Second)
	base := time.Unix(1_000_000, 0)
	for i := 0; i < 100; i++ {
		s.Add("host", base.Add(time.Duration(i)*10*time.Second), fields, []float64{float64(i), 1})
	}

	all, err := s.Query("host", 0, math.MaxInt64, 1000)
	if err != nil || len(all.Points) != 100 || all.Step != 0 {
		t.Fatalf("full query: %d points, step %d, err %v", len(all.Points), all.Step, err)
	}

	from, to := base.Unix(), base.Unix()+999
	ds, _ := s.Query("host", from, to, 10)
	if len(ds.Points) != 10 || ds.Step != 100 {
		t.Fatalf("downsampled: %d points, step %d", len(ds.Points), ds.Step)
	}
	// bucket 0 holds i = 0..9, mean 4.5
	if ds.Points[0][0] != float64(from) || ds.Points[0][1] != 4.5 || ds.Points[0][2] != 1 {
		t.Fatalf("bucket 0 = %v", ds.Points[0])
	}

	if _, err := s.Query("nope", 0, 1, 10); err != ErrNoSeries {
		t.Fatalf("err = %v, want ErrNoSeries", err)
	}
}

func TestAddKeepsOrderAndCapsPoints(t *testing.T) {
	s := New(time.Minute, 10*time.Second) // maxPoints = 6 + 16
	base := time.Unix(1_000_000, 0)
	s.Add("x", base, fields, []float64{1, 1})
	s.Add("x", base, fields, []float64{2, 2})                   // same timestamp: dropped
	s.Add("x", base.Add(-time.Second), fields, []float64{3, 3}) // older: dropped
	if got := s.List()[0].Points; got != 1 {
		t.Fatalf("points = %d, want 1", got)
	}
	for i := 1; i < 100; i++ {
		s.Add("x", base.Add(time.Duration(i)*time.Second), fields, []float64{0, math.NaN()})
	}
	if got := s.List()[0].Points; got != s.maxPoints {
		t.Fatalf("points = %d, want cap %d", got, s.maxPoints)
	}
	r, _ := s.Query("x", 0, math.MaxInt64, 1000)
	if v := r.Points[len(r.Points)-1][2]; v != 0 {
		t.Fatalf("NaN stored as %v, want 0", v)
	}
}

func TestPruneAndSnapshot(t *testing.T) {
	s := New(time.Hour, 10*time.Second)
	now := time.Unix(10_000_000, 0)
	s.Add("old", now.Add(-2*time.Hour), fields, []float64{1, 2})
	s.Add("new", now.Add(-time.Minute), fields, []float64{3, 4})

	path := filepath.Join(t.TempDir(), "history.gob")
	if err := s.Save(path); err != nil {
		t.Fatal(err)
	}
	s2 := New(time.Hour, 10*time.Second)
	if err := s2.Load(path, now); err != nil {
		t.Fatal(err)
	}
	list := s2.List()
	if len(list) != 1 || list[0].Name != "new" {
		t.Fatalf("after load+prune: %+v", list)
	}
	if err := s2.Load(filepath.Join(t.TempDir(), "missing"), now); err != nil {
		t.Fatalf("missing snapshot should not fail: %v", err)
	}
}
