// Package speed measures the internet connection now and then and remembers
// what it found.
package speed

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/sidun-av/steady/internal/check"
	"github.com/sidun-av/steady/internal/config"
	"github.com/sidun-av/steady/internal/store"
)

const (
	apart = 2 * time.Minute // between a test and one asked by hand
	kept  = 30              // tests in the list on the page
	quiet = 24 * time.Hour  // without a single good test, before it is told
	inRow = 3               // results below alerts.speed before it is told
)

// Result is one test. A nil number could not be measured.
type Result struct {
	At     int64    `json:"at"`   // unix ms
	Down   *float64 `json:"down"` // bit/s
	Up     *float64 `json:"up"`
	Ping   *float64 `json:"ping"` // ms
	Jitter *float64 `json:"jitter"`
}

// Test is a test in the list: the failed ones are there too.
type Test struct {
	Result
	Error string `json:"error,omitempty"`
}

// Series are the names of the numbers in the store, after "speed.".
var Series = []string{"down", "up", "ping", "jitter"}

func (r Result) values() map[string]*float64 {
	return map[string]*float64{"down": r.Down, "up": r.Up, "ping": r.Ping, "jitter": r.Jitter}
}

// saved is what outlives a restart.
type saved struct {
	Phase  time.Duration `json:"phase"` // where in every the tests are
	Tried  time.Time     `json:"tried"` // start of the last test
	Wait   time.Time     `json:"wait"`  // the server asked to stay away until then
	Last   *Result       `json:"last"`  // the last one with a speed
	Error  string        `json:"error"` // of the last test
	Recent []float64     `json:"recent"`
	Good   time.Time     `json:"good"`  // the last download that was measured; without one: the first try
	Tests  []Test        `json:"tests"` // the newest at the end
}

// State is what the page and other programs see.
type State struct {
	Every   int64   `json:"every"` // seconds
	Running bool    `json:"running"`
	Next    int64   `json:"next"`  // unix ms; 0: not planned yet
	Tried   int64   `json:"tried"` // unix ms of the last test; 0: none
	Error   string  `json:"error"` // of the last test
	Last    *Result `json:"last"`  // of the last test that measured a speed
	Tests   []Test  `json:"tests"` // the newest first
	Server  string  `json:"server"`
}

// Tester runs the tests, never two at once.
type Tester struct {
	cfg   config.Speedtest
	limit float64 // alerts.speed in bit/s; 0: none
	store *store.Store
	file  string
	now   func() time.Time
	kick  chan struct{}

	mu      sync.Mutex
	st      saved
	running bool
	next    time.Time
}

func stateFile(dir string) string { return filepath.Join(dir, "speed.json") }

func load(file string) (st saved) {
	b, err := os.ReadFile(file)
	if err != nil {
		return
	}
	if err := json.Unmarshal(b, &st); err != nil {
		log.Printf("%s: %v", file, err)
	}
	return
}

func (st saved) write(file string) error {
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return check.WriteFile(file, b)
}

// New prepares the tests; nil when the config has none.
func New(c *config.Config, st *store.Store) *Tester {
	if c.Speedtest == nil {
		return nil
	}
	t := &Tester{cfg: *c.Speedtest, limit: c.Alerts.Speed * 1e6, store: st, file: stateFile(c.DataDir), now: time.Now, kick: make(chan struct{}, 1)}
	t.st = load(t.file)
	return t
}

// plan says when the next test is due. Tests sit at a place of their own in
// every period, away from the full hour, where everybody else measures.
func (t *Tester) plan() time.Time {
	now, every := t.now(), time.Duration(t.cfg.Every)
	margin := min(5*time.Minute, every/4)
	if t.st.Phase < margin || t.st.Phase > every-margin {
		p := margin + rand.N(every-2*margin)
		if every >= time.Hour {
			p = p.Truncate(time.Hour) + 5*time.Minute + rand.N(50*time.Minute)
			p = min(p, every-margin)
		}
		t.st.Phase = p
	}
	tried := t.st.Tried
	if tried.After(now) {
		tried = now // the clock went back
	}
	free := now // not before the server wants us back
	if t.st.Wait.After(free) {
		free = t.st.Wait
	}
	if tried.IsZero() || now.Sub(tried) > every+time.Minute {
		// overdue, or the first ever: soon, but not at the very start
		at := free.Add(time.Minute + rand.N(time.Minute))
		if m := at.Sub(at.Truncate(time.Hour)); every >= 30*time.Minute && (m < 5*time.Minute || m > 55*time.Minute) {
			at = at.Add(30 * time.Minute).Truncate(time.Hour).Add(5*time.Minute + rand.N(5*time.Minute))
		}
		return at
	}
	after := tried.Add(every / 2)
	if after.Before(now) {
		after = now
	}
	at := after.Truncate(every).Add(t.st.Phase)
	for !at.After(after) {
		at = at.Add(every)
	}
	if at.Before(t.st.Wait) {
		// as soon as the server allows: an hour of Retry-After ends a moment
		// after the next hourly place, which must not cost that hour
		at = t.st.Wait.Add(10*time.Second + rand.N(time.Minute))
	}
	return at
}

// Run tests by the schedule, and when asked, until ctx ends.
func (t *Tester) Run(ctx context.Context) {
	t.schedule()
	for {
		t.mu.Lock()
		wait := min(t.next.Sub(t.now()), time.Minute) // a clock that jumps is noticed
		t.mu.Unlock()
		asked := false
		select {
		case <-ctx.Done():
			return
		case <-t.kick:
			asked = true
		case <-time.After(wait):
		}
		t.mu.Lock()
		due := !t.now().Before(t.next)
		t.mu.Unlock()
		if asked || due {
			t.test(ctx)
			t.schedule()
		}
	}
}

func (t *Tester) schedule() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.next = t.plan()
	if err := t.st.write(t.file); err != nil {
		log.Printf("state: %v", err)
	}
}

// The errors of Start.
var (
	ErrRunning = errors.New("a test is running")
	ErrSoon    = errors.New("too soon after the last test")
)

// Start asks for a test now; with ErrSoon it says how long to wait.
func (t *Tester) Start() (time.Duration, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.running {
		return 0, ErrRunning
	}
	from := t.st.Tried.Add(apart)
	if t.st.Wait.After(from) {
		from = t.st.Wait
	}
	if wait := from.Sub(t.now()); wait > 0 && t.st.Tried.Before(t.now()) {
		return wait, ErrSoon
	}
	t.running = true
	t.kick <- struct{}{} // there is room: a test empties it, and only one Start gets here
	return 0, nil
}

func (t *Tester) test(ctx context.Context) {
	start := t.now()
	t.mu.Lock()
	t.running = true
	select { // this test is the one that was asked for
	case <-t.kick:
	default:
	}
	t.st.Tried = start
	if err := t.st.write(t.file); err != nil { // a restart now must not test again
		log.Printf("state: %v", err)
	}
	t.mu.Unlock()

	r, until, err := measure(ctx, t.cfg)

	t.mu.Lock()
	defer t.mu.Unlock()
	t.running = false
	if ctx.Err() != nil {
		return // steady is stopping: nothing is known
	}
	t.take(start, r, until, err)
}

// take enters the result of a test; the lock is held.
func (t *Tester) take(start time.Time, r Result, until time.Time, err error) {
	r.At = start.UnixMilli()
	t.st.Error = ""
	if err != nil {
		t.st.Error = strings.ReplaceAll(err.Error(), "\n", "; ")
		log.Printf("speed test: %s", t.st.Error)
	}
	t.st.Wait = until
	t.st.Tests = append(t.st.Tests, Test{r, t.st.Error})
	if n := len(t.st.Tests) - kept; n > 0 {
		t.st.Tests = t.st.Tests[n:]
	}
	for k, v := range r.values() {
		if v == nil {
			continue
		}
		e := t.store.Add("speed."+k, store.Sparse, start, *v)
		if e == nil {
			e = t.store.Flush("speed." + k)
		}
		if e != nil {
			log.Printf("store: %v", e)
		}
	}
	if r.Down != nil || r.Up != nil {
		t.st.Last = &r
	}
	if t.st.Good.IsZero() {
		t.st.Good = start
		if l := t.st.Last; l != nil && l.Down != nil {
			t.st.Good = time.UnixMilli(l.At)
		}
	}
	if r.Down != nil {
		t.st.Good = start
		t.st.Recent = append(t.st.Recent, *r.Down)
		if n := len(t.st.Recent) - inRow; n > 0 {
			t.st.Recent = t.st.Recent[n:]
		}
	}
	if e := t.st.write(t.file); e != nil {
		log.Printf("state: %v", e)
	}
}

// State returns what is known now.
func (t *Tester) State() State {
	t.mu.Lock()
	defer t.mu.Unlock()
	s := State{Every: int64(time.Duration(t.cfg.Every) / time.Second), Running: t.running, Error: t.st.Error, Tests: slices.Clone(t.st.Tests)}
	slices.Reverse(s.Tests)
	if u, err := url.Parse(t.cfg.Download); err == nil {
		s.Server = u.Hostname()
	}
	if !t.next.IsZero() {
		s.Next = t.next.UnixMilli()
	}
	if !t.st.Tried.IsZero() {
		s.Tried = t.st.Tried.UnixMilli()
	}
	if t.st.Last != nil {
		l := *t.st.Last
		s.Last = &l
	}
	return s
}

// Check is the check of alerts.speed: down after three downloads in a row below
// it, up with the first one that is not. A test that failed says nothing, but
// a day of nothing else does.
func (t *Tester) Check() (ok, known bool, why string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if g := t.st.Good; !g.IsZero() && t.st.Error != "" && t.now().Sub(g) > max(quiet, 3*time.Duration(t.cfg.Every)) {
		return false, true, t.st.Error
	}
	n := len(t.st.Recent)
	if n == 0 {
		return false, false, ""
	}
	if n < inRow || slices.Max(t.st.Recent) >= t.limit {
		return true, true, ""
	}
	return false, true, fmt.Sprintf("%.0f "+check.Mbit, t.st.Recent[n-1]/1e6)
}
