// Package store keeps numbers over time in files of a fixed size: every
// series has three rings (fine, medium, coarse), and a new value overwrites
// the oldest one. The disk use is known from the first day and nothing ever
// has to be cleaned up.
package store

import (
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"time"
)

// Tier is one resolution: slots of Step seconds, N of them.
type Tier struct {
	Step int64
	N    int64
}

var (
	// Fine is for the machine itself: 5 s for a day, 1 min for 8 days,
	// 15 min for 400 days.
	Fine = []Tier{{5, 17280}, {60, 11520}, {900, 38400}}
	// Light is for the many small series (containers, response times).
	Light = []Tier{{60, 11520}, {900, 38400}}
	// Sparse is for what is measured now and then, such as the speed of the
	// internet: 5 min for 30 days, 1 h for 400 days.
	Sparse = []Tier{{300, 8640}, {3600, 9600}}
)

const cell = 12 // slot number uint32, average float32, peak float32

// Point is one step of a range. Avg is NaN where nothing is known.
type Point struct {
	T        int64
	Avg, Max float64
}

type acc struct {
	slot int64
	sum  float64
	n    int64
	max  float64
}

type series struct {
	f     *os.File
	tiers []Tier
	cur   []acc
}

// Store is a directory of series.
type Store struct {
	dir string
	mu  sync.Mutex
	m   map[string]*series
}

// Open uses dir, making it if needed.
func Open(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return &Store{dir: dir, m: map[string]*series{}}, nil
}

var unsafe = regexp.MustCompile(`[^A-Za-z0-9._-]`)

func (s *Store) path(name string) string {
	return filepath.Join(s.dir, unsafe.ReplaceAllStringFunc(name, func(c string) string {
		return fmt.Sprintf("%%%x", c)
	})+".ring")
}

func (s *Store) open(name string, tiers []Tier) (*series, error) {
	if x := s.m[name]; x != nil {
		return x, nil
	}
	f, err := os.OpenFile(s.path(name), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	x := &series{f: f, tiers: tiers, cur: make([]acc, len(tiers))}
	for i, t := range tiers {
		x.cur[i].slot = -1
		_ = t
	}
	s.m[name] = x
	return x, nil
}

func (x *series) offset(tier int) int64 {
	var o int64
	for _, t := range x.tiers[:tier] {
		o += t.N * cell
	}
	return o
}

// Add records a value. tiers is the shape of the series and must not change
// between runs.
func (s *Store) Add(name string, tiers []Tier, at time.Time, v float64) error {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	x, err := s.open(name, tiers)
	if err != nil {
		return err
	}
	for i, t := range tiers {
		c := &x.cur[i]
		slot := at.Unix() / t.Step
		if slot != c.slot {
			if err := x.flush(i); err != nil {
				return err
			}
			// after a restart the slot may be half full already
			*c = acc{slot: slot, max: math.Inf(-1)}
			if p, ok, _ := x.read(i, slot, 1); ok && !math.IsNaN(p[0].Avg) {
				c.sum, c.n, c.max = p[0].Avg, 1, p[0].Max
			}
		}
		c.sum += v
		c.n++
		c.max = math.Max(c.max, v)
	}
	return nil
}

func (x *series) flush(i int) error {
	c := x.cur[i]
	if c.slot < 0 || c.n == 0 {
		return nil
	}
	var b [cell]byte
	binary.LittleEndian.PutUint32(b[0:], uint32(c.slot))
	binary.LittleEndian.PutUint32(b[4:], math.Float32bits(float32(c.sum/float64(c.n))))
	binary.LittleEndian.PutUint32(b[8:], math.Float32bits(float32(c.max)))
	_, err := x.f.WriteAt(b[:], x.offset(i)+c.slot%x.tiers[i].N*cell)
	return err
}

// read returns n slots from slot on; the bool is false when none is known.
func (x *series) read(i int, slot, n int64) ([]Point, bool, error) {
	t := x.tiers[i]
	if n > t.N {
		slot, n = slot+n-t.N, t.N
	}
	buf := make([]byte, n*cell)
	first := slot % t.N
	part := min(n, t.N-first)
	// past the end of a young file there are simply no values yet
	_, _ = x.f.ReadAt(buf[:part*cell], x.offset(i)+first*cell)
	if part < n {
		_, _ = x.f.ReadAt(buf[part*cell:], x.offset(i))
	}
	out := make([]Point, n)
	any := false
	for k := range out {
		b := buf[k*cell:]
		at := slot + int64(k)
		p := Point{T: at * t.Step, Avg: math.NaN(), Max: math.NaN()}
		if at > 0 && int64(binary.LittleEndian.Uint32(b)) == at {
			p.Avg = float64(math.Float32frombits(binary.LittleEndian.Uint32(b[4:])))
			p.Max = float64(math.Float32frombits(binary.LittleEndian.Uint32(b[8:])))
			any = true
		}
		out[k] = p
	}
	return out, any, nil
}

// Range returns about n points between from and to.
func (s *Store) Range(name string, tiers []Tier, from, to time.Time, n int) ([]Point, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m[name] == nil {
		if _, err := os.Stat(s.path(name)); err != nil {
			return nil, nil // not a series: do not make a file for it
		}
	}
	x, err := s.open(name, tiers)
	if err != nil || n < 1 || !to.After(from) {
		return nil, err
	}
	step := max(1, (to.Unix()-from.Unix())/int64(n))
	// the finest ring that reaches back far enough and is not finer than
	// needed by so much that reading it is wasted
	i := len(tiers) - 1
	for k, t := range tiers {
		if to.Unix()-from.Unix() <= t.Step*(t.N-1) && (k == len(tiers)-1 || tiers[k+1].Step > step) {
			i = k
			break
		}
	}
	t := tiers[i]
	if err := x.flush(i); err != nil {
		return nil, err
	}
	per := max(1, (step+t.Step/2)/t.Step)
	first := from.Unix() / t.Step / per * per // a fixed grid: the points do not jump between two calls
	last := to.Unix() / t.Step
	raw, _, err := x.read(i, first, last-first+1)
	if err != nil {
		return nil, err
	}
	var out []Point
	for k := 0; k < len(raw); k += int(per) {
		p := Point{T: raw[k].T, Avg: math.NaN(), Max: math.NaN()}
		var sum, cnt float64
		for _, r := range raw[k:min(len(raw), k+int(per))] {
			if math.IsNaN(r.Avg) {
				continue
			}
			sum += r.Avg
			cnt++
			if math.IsNaN(p.Max) || r.Max > p.Max {
				p.Max = r.Max
			}
		}
		if cnt > 0 {
			p.Avg = sum / cnt
		}
		out = append(out, p)
	}
	return out, nil
}

// Flush writes a series to the disk now, instead of when its present slot is
// over: for values that come so seldom that a crash would take one along.
func (s *Store) Flush(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	x := s.m[name]
	if x == nil {
		return nil
	}
	for i := range x.tiers {
		if err := x.flush(i); err != nil {
			return err
		}
	}
	return nil
}

// Value is a number at a moment, for Import.
type Value struct {
	At time.Time
	V  float64
}

// Import enters values of the past, in any order, and says which of them were
// taken. A ring gets only what it can still hold, and a slot that
// already has this time or a newer one is left alone: nothing that is there is
// overwritten, and importing the same file twice changes nothing.
func (s *Store) Import(name string, tiers []Tier, values []Value, now time.Time) ([]bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	x, err := s.open(name, tiers)
	if err != nil {
		return nil, err
	}
	taken := make([]bool, len(values))
	for i, t := range tiers {
		if err := x.flush(i); err != nil {
			return nil, err
		}
		slots := map[int64]*acc{}
		from := map[int64][]int{} // slot → which values are in it
		for k, v := range values {
			slot := v.At.Unix() / t.Step
			if slot <= 0 || v.At.After(now) || now.Unix()/t.Step-slot >= t.N || math.IsNaN(v.V) || math.IsInf(v.V, 0) {
				continue
			}
			a := slots[slot]
			if a == nil {
				a = &acc{slot: slot, max: math.Inf(-1)}
				slots[slot] = a
			}
			a.sum, a.n, a.max = a.sum+v.V, a.n+1, math.Max(a.max, v.V)
			from[slot] = append(from[slot], k)
		}
		for slot, a := range slots {
			var b [4]byte
			_, _ = x.f.ReadAt(b[:], x.offset(i)+slot%t.N*cell) // past the end: zero
			if int64(binary.LittleEndian.Uint32(b[:])) >= slot {
				continue
			}
			x.cur[i] = *a
			if err := x.flush(i); err != nil {
				return nil, err
			}
			for _, k := range from[slot] {
				taken[k] = true
			}
		}
		x.cur[i] = acc{slot: -1} // the next Add reads the slot again
	}
	return taken, nil
}

// Close writes what is still in memory.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var first error
	for _, x := range s.m {
		for i := range x.tiers {
			if err := x.flush(i); err != nil && first == nil {
				first = err
			}
		}
		if err := x.f.Close(); err != nil && first == nil {
			first = err
		}
	}
	s.m = map[string]*series{}
	return first
}
