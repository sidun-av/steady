package store

import (
	"math"
	"os"
	"testing"
	"time"
)

var t0 = time.Unix(1_800_000_000, 0)

func TestAverageAndPeakSurviveARestart(t *testing.T) {
	dir := t.TempDir()
	s, _ := Open(dir)
	for i := 0; i < 720; i++ { // an hour, every 5 s; one short peak
		v := 10.0
		if i == 100 {
			v = 90
		}
		if err := s.Add("cpu", Fine, t0.Add(time.Duration(i)*5*time.Second), v); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, _ = Open(dir)
	end := t0.Add(time.Hour)
	for _, n := range []int{720, 60, 4} {
		ps, err := s.Range("cpu", Fine, t0, end, n)
		if err != nil {
			t.Fatal(err)
		}
		peak, known := 0.0, 0
		for _, p := range ps {
			if !math.IsNaN(p.Avg) {
				known++
				peak = math.Max(peak, p.Max)
			}
		}
		if peak != 90 || known < n*9/10 {
			t.Errorf("n=%d: peak %v, %d known of %d", n, peak, known, len(ps))
		}
	}
}

func TestOldValuesAreNotShownAsNew(t *testing.T) {
	s, _ := Open(t.TempDir())
	_ = s.Add("x", Fine, t0, 5)
	// a day and a half later the ring has turned: same cell, another time
	later := t0.Add(time.Duration(Fine[0].Step*Fine[0].N) * time.Second)
	ps, _ := s.Range("x", Fine, later.Add(-time.Minute), later.Add(time.Minute), 24)
	for _, p := range ps {
		if !math.IsNaN(p.Avg) {
			t.Fatalf("an old value came back at %d", p.T)
		}
	}
}

func TestTheFileDoesNotGrow(t *testing.T) {
	s, _ := Open(t.TempDir())
	for i := 0; i < 3000; i++ { // three years of it
		_ = s.Add("x", Light, t0.Add(time.Duration(i)*9*time.Hour), 1)
	}
	st, err := os.Stat(s.path("x"))
	if err != nil {
		t.Fatal(err)
	}
	if limit := (Light[0].N + Light[1].N) * cell; st.Size() > limit {
		t.Errorf("%d bytes, limit %d", st.Size(), limit)
	}
}

func TestUnknownSeriesMakesNoFile(t *testing.T) {
	s, _ := Open(t.TempDir())
	if ps, err := s.Range("../../etc/x", Light, t0, t0.Add(time.Hour), 10); ps != nil || err != nil {
		t.Error(ps, err)
	}
	if e, _ := os.ReadDir(s.dir); len(e) != 0 {
		t.Error("a file was made")
	}
}

func TestLongRangeUsesTheCoarseRing(t *testing.T) {
	s, _ := Open(t.TempDir())
	for i := 0; i < 24*60; i++ {
		_ = s.Add("x", Fine, t0.Add(time.Duration(i)*time.Hour/4), float64(i))
	}
	ps, _ := s.Range("x", Fine, t0, t0.Add(15*24*time.Hour), 300)
	known := 0
	for _, p := range ps {
		if !math.IsNaN(p.Avg) {
			known++
		}
	}
	if known < 280 {
		t.Errorf("%d of %d known", known, len(ps))
	}
}

func TestFlushWritesBeforeTheSlotIsOver(t *testing.T) {
	dir := t.TempDir()
	s, _ := Open(dir)
	_ = s.Add("x", Sparse, t0, 5)
	if err := s.Flush("x"); err != nil {
		t.Fatal(err)
	}
	other, _ := Open(dir) // as after a crash: the first was never closed
	ps, _ := other.Range("x", Sparse, t0.Add(-time.Hour), t0.Add(time.Hour), 1000)
	for _, p := range ps {
		if p.Avg == 5 {
			return
		}
	}
	t.Error("not on the disk")
}
