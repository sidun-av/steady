package speed

import (
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sidun-av/steady/internal/config"
	"github.com/sidun-av/steady/internal/store"
)

// pacer lets so many bytes per second through, for all connections together.
type pacer struct {
	mu   sync.Mutex
	rate float64
	free time.Time
}

func (p *pacer) wait(n int) {
	p.mu.Lock()
	if now := time.Now(); p.free.Before(now) {
		p.free = now
	}
	p.free = p.free.Add(time.Duration(float64(n) / p.rate * float64(time.Second)))
	until := p.free
	p.mu.Unlock()
	time.Sleep(time.Until(until))
}

func giveBytes(p *pacer) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		b := make([]byte, 64<<10)
		for range 16 {
			p.wait(len(b))
			if _, err := w.Write(b); err != nil {
				return
			}
		}
	}
}

func takeBytes(p *pacer) http.HandlerFunc {
	return func(_ http.ResponseWriter, r *http.Request) {
		b := make([]byte, 64<<10)
		for {
			n, err := r.Body.Read(b)
			p.wait(n)
			if err != nil {
				return
			}
		}
	}
}

func server(t *testing.T, down, up http.HandlerFunc) config.Speedtest {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle("GET /down", down)
	mux.Handle("POST /up", up)
	s := httptest.NewServer(mux)
	t.Cleanup(func() { s.CloseClientConnections(); s.Close() })
	return config.Speedtest{Every: config.Duration(time.Hour), Duration: config.Duration(1200 * time.Millisecond), Connections: 3,
		Download: s.URL + "/down", Upload: s.URL + "/up"}
}

func fine() (http.HandlerFunc, http.HandlerFunc) {
	return giveBytes(&pacer{rate: 40e6}), takeBytes(&pacer{rate: 40e6})
}

func TestTheSpeedOfTheLineIsFound(t *testing.T) {
	down, up := fine()
	c := server(t, down, up)
	c.Duration = config.Duration(2 * time.Second)
	r, _, err := measure(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	// the server lets 320 Mbit/s through each way
	t.Log("down", num(r.Down), "up", num(r.Up), "ping", num(r.Ping))
	for name, v := range map[string]*float64{"down": r.Down, "up": r.Up} {
		if v == nil || math.Abs(*v-320e6) > 80e6 {
			t.Errorf("%s: %v", name, num(v))
		}
	}
	if r.Ping == nil || r.Jitter == nil || *r.Ping < 0 || *r.Ping > 1000 {
		t.Errorf("ping %v jitter %v", num(r.Ping), num(r.Jitter))
	}
}

func num(v *float64) any {
	if v == nil {
		return "unknown"
	}
	return *v
}

func TestARefusalIsNotASpeedOfZero(t *testing.T) {
	_, up := fine()
	c := server(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "7200")
		w.WriteHeader(http.StatusTooManyRequests)
	}, up)
	r, until, err := measure(context.Background(), c)
	if d := time.Until(until); r.Down != nil || err == nil || !strings.Contains(err.Error(), "download: refused with status 429") || d < 119*time.Minute || d > 2*time.Hour {
		t.Errorf("down %v, wait %v, %v", num(r.Down), d, err)
	}
	if r.Up == nil || r.Ping == nil {
		t.Error("the rest can be measured", err)
	}

	down, _ := fine()
	c = server(t, down, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) })
	r, _, err = measure(context.Background(), c)
	if r.Down == nil || r.Up != nil || err == nil || !strings.Contains(err.Error(), "upload: refused with status 403") {
		t.Errorf("up %v, %v", num(r.Up), err)
	}
}

// Cloudflare gives so much to one network and then says no, in the middle of a
// test on a fast line.
func TestARefusalInTheMiddle(t *testing.T) {
	quota := func(d time.Duration) http.HandlerFunc {
		var mu sync.Mutex
		var first time.Time
		give := giveBytes(&pacer{rate: 40e6})
		return func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			if first.IsZero() {
				first = time.Now()
			}
			over := time.Since(first) > d
			mu.Unlock()
			if over {
				w.Header().Set("Retry-After", "3600")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			give(w, r)
		}
	}
	_, up := fine()
	// after two thirds of the time: enough to know the speed
	c := server(t, quota(1300*time.Millisecond), up)
	c.Duration = config.Duration(2 * time.Second)
	r, until, err := measure(context.Background(), c)
	if r.Down == nil || math.Abs(*r.Down-320e6) > 80e6 {
		t.Error("down", num(r.Down), err)
	}
	if err != nil || time.Until(until) < 59*time.Minute { // a good number is no error, but the server is left alone
		t.Error(err, until)
	}
	// while the connections were still finding their speed: nothing is known
	c = server(t, quota(200*time.Millisecond), up)
	c.Duration = config.Duration(2 * time.Second)
	if r, _, err := measure(context.Background(), c); r.Down != nil || err == nil {
		t.Error("down", num(r.Down), err)
	}
}

// both runs a test against a server that does the same for both directions and
// expects neither to be measured.
func both(t *testing.T, h http.HandlerFunc, want ...string) {
	t.Helper()
	start := time.Now()
	r, _, err := measure(context.Background(), server(t, h, h))
	if r.Down != nil || r.Up != nil || err == nil {
		t.Fatalf("down %v, up %v, %v", num(r.Down), num(r.Up), err)
	}
	for _, w := range want {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("%v: want %q", err, w)
		}
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Error("it took", d)
	}
}

func TestAServerThatStalls(t *testing.T) {
	// stalls answers with h and then says nothing more until the test is over
	stalls := func(t *testing.T, h func(http.ResponseWriter, *http.Request)) {
		stop := make(chan struct{})
		defer close(stop) // before the server is closed: it waits for its handlers
		both(t, func(w http.ResponseWriter, r *http.Request) {
			h(w, r)
			select {
			case <-r.Context().Done():
			case <-stop:
			}
		}, "download: the transfer stalled", "upload: the transfer stalled")
	}
	t.Run("never answers", func(t *testing.T) {
		stalls(t, func(http.ResponseWriter, *http.Request) {})
	})
	t.Run("stops half way", func(t *testing.T) {
		stalls(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				_, _ = w.Write(make([]byte, 1<<20))
				w.(http.Flusher).Flush()
			} else {
				_, _ = io.CopyN(io.Discard, r.Body, 1<<20)
			}
		})
	})
}

func TestAConnectionThatIsCut(t *testing.T) {
	both(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.Header().Set("Content-Length", "10000000")
			_, _ = w.Write(make([]byte, 200<<10))
		} else {
			_, _ = io.CopyN(io.Discard, r.Body, 200<<10)
		}
		panic(http.ErrAbortHandler)
	}, "download: connection cut", "upload: ")
}

func TestAPageInTheWay(t *testing.T) {
	// a sign-in page of a hotel: answers everything at once with a few bytes
	both(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("<html>sign in</html>")) },
		"download: the answer is too small", "upload: ")
}

func TestNobodyThere(t *testing.T) {
	c := server(t, nil2, nil2)
	c.Download, c.Upload = "http://127.0.0.1:1/d", "http://127.0.0.1:1/u"
	r, _, err := measure(context.Background(), c)
	if r != (Result{}) || err == nil || !strings.Contains(err.Error(), "connection refused") {
		t.Errorf("%+v %v", r, err)
	}
}

func nil2(http.ResponseWriter, *http.Request) {}

func tester(t *testing.T, c config.Speedtest, limit float64, dir string) *Tester {
	t.Helper()
	st, err := store.Open(dir + "/series")
	if err != nil {
		t.Fatal(err)
	}
	return New(&config.Config{DataDir: dir, Speedtest: &c, Alerts: config.Alerts{Speed: limit}}, st)
}

func TestByHandNeverTwoAtOnceAndKept(t *testing.T) {
	down, up := fine()
	c := server(t, down, up)
	dir := t.TempDir()
	x := tester(t, c, 0, dir)
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { x.Run(ctx); close(done) }()
	if _, err := x.Start(); err != nil {
		t.Fatal(err)
	}
	if _, err := x.Start(); !errors.Is(err, ErrRunning) || !x.State().Running {
		t.Error("two at once", err)
	}
	for i := 0; x.State().Running && i < 1000; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	s := x.State()
	if s.Running || s.Last == nil || s.Last.Down == nil || s.Error != "" || s.Tried != s.Last.At {
		t.Fatalf("%+v", s)
	}
	if wait, err := x.Start(); !errors.Is(err, ErrSoon) || wait <= 0 || wait > apart {
		t.Error("no rate limit", wait, err)
	}
	// the next one is an hour on, not right away
	for i := 0; x.State().Next <= s.Tried && i < 100; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if n := time.UnixMilli(x.State().Next); n.Sub(time.UnixMilli(s.Tried)) < 30*time.Minute {
		t.Error("next", n)
	}
	stop()
	<-done

	again := tester(t, c, 0, dir)
	if g := again.State(); g.Last == nil || *g.Last.Down != *s.Last.Down || g.Tried != s.Tried {
		t.Errorf("after a restart: %+v", g)
	}
	// on the disk already, not only when the slot is over
	st, _ := store.Open(dir + "/series")
	for _, k := range Series {
		ps, err := st.Range("speed."+k, store.Sparse, time.Now().Add(-time.Hour), time.Now(), 1000)
		found := false
		for _, p := range ps {
			found = found || !math.IsNaN(p.Avg)
		}
		if err != nil || !found {
			t.Error(k, "is not on the disk", err)
		}
	}
}

func TestATestCutByShutdownSaysNothing(t *testing.T) {
	down, up := fine()
	x := tester(t, server(t, down, up), 0, t.TempDir())
	ctx, stop := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer stop()
	x.test(ctx)
	if s := x.State(); s.Last != nil || s.Error != "" || s.Running || s.Tried == 0 {
		t.Errorf("%+v", s)
	}
}

func TestThePlan(t *testing.T) {
	now := time.Date(2026, 12, 28, 14, 58, 0, 0, time.UTC)
	x := &Tester{now: func() time.Time { return now }, cfg: config.Speedtest{Every: config.Duration(time.Hour)}}
	minute := func(at time.Time) int { return at.Minute() }
	for range 300 {
		x.st = saved{}
		if at := x.plan(); at.Sub(now) < time.Minute || at.Sub(now) > 20*time.Minute || minute(at) < 5 || minute(at) > 55 {
			t.Fatalf("the first: %v", at)
		}
		// a fresh result: a restart does not test again
		x.st.Tried = now.Add(-10 * time.Minute)
		at := x.plan()
		if at.Sub(x.st.Tried) < 30*time.Minute || at.Sub(x.st.Tried) > 90*time.Minute || minute(at) < 5 || minute(at) > 55 {
			t.Fatalf("after a fresh one: %v", at)
		}
		// and then every hour at the same minute
		x.st.Tried = at
		now2 := now
		now = at.Add(20 * time.Second)
		if next := x.plan(); next.Sub(at) != time.Hour {
			t.Fatalf("%v then %v", at, next)
		}
		now = now2
		// an old result: soon, but not at once
		x.st.Tried = now.Add(-5 * time.Hour)
		if at := x.plan(); at.Sub(now) < time.Minute || at.Sub(now) > 20*time.Minute {
			t.Fatalf("after an old one: %v", at)
		}
		// the server asked to stay away
		x.st.Tried, x.st.Wait = now.Add(-time.Minute), now.Add(3*time.Hour)
		if at := x.plan(); at.Before(x.st.Wait) || at.Sub(x.st.Wait) > 2*time.Minute {
			t.Fatalf("after a refusal: %v", at)
		}
		// an hour of it, from a moment after the test began
		x.st.Tried = now.Add(-20 * time.Second)
		x.st.Wait = x.st.Tried.Add(time.Hour + 6*time.Second)
		if at := x.plan(); at.Before(x.st.Wait) || at.Sub(x.st.Tried) > 90*time.Minute {
			t.Fatalf("an hour was lost: %v", at.Sub(x.st.Tried))
		}
		x.st.Wait = time.Time{}
	}
	for _, every := range []time.Duration{5 * time.Minute, 15 * time.Minute, 90 * time.Minute, 6 * time.Hour} {
		x.cfg.Every, x.st = config.Duration(every), saved{Tried: now.Add(-time.Second)}
		for range 20 {
			at := x.plan()
			if d := at.Sub(x.st.Tried); d < every/2 || d > every*3/2 {
				t.Fatalf("every %v: %v", every, d)
			}
		}
	}
}

func TestThreeSlowResultsInARow(t *testing.T) {
	x := tester(t, config.Speedtest{Every: config.Duration(time.Hour)}, 500, t.TempDir())
	at := time.Now()
	result := func(mbit float64) (bool, bool) {
		at = at.Add(time.Hour)
		r := Result{}
		var err error
		if mbit > 0 {
			v := mbit * 1e6
			r.Down = &v
		} else {
			err = errors.New("download: refused")
		}
		x.take(at, r, time.Time{}, err)
		ok, known, _ := x.Check()
		return ok, known
	}
	if _, known, _ := x.Check(); known {
		t.Error("known without a result")
	}
	for i, step := range []struct {
		mbit float64
		ok   bool
	}{{100, true}, {100, true}, {900, true}, {100, true}, {100, true}, {0, true}, {100, false}, {0, false}, {400, false}, {600, true}, {100, true}} {
		if ok, _ := result(step.mbit); ok != step.ok {
			t.Errorf("step %d: ok %v", i, ok)
		}
	}
	// a failed test leaves the last good one in place
	result(0)
	if s := x.State(); s.Last == nil || *s.Last.Down != 100e6 || s.Error == "" {
		t.Errorf("%+v", s)
	}
}

func known(t *testing.T, st *store.Store, name string, from, to time.Time) map[int64]float64 {
	t.Helper()
	ps, err := st.Range(name, store.Sparse, from, to, math.MaxInt32)
	if err != nil {
		t.Fatal(err)
	}
	out := map[int64]float64{}
	for _, p := range ps {
		if !math.IsNaN(p.Avg) {
			out[p.T] = p.Avg
		}
	}
	return out
}

func TestImport(t *testing.T) {
	dir := t.TempDir()
	st, _ := store.Open(dir + "/series")
	now := time.Unix(1_800_000_000, 0).Truncate(time.Hour).Add(30 * time.Minute)
	ago := func(d time.Duration) int64 { return now.Add(-d).Unix() }
	// steady measured this itself
	if err := st.Add("speed.down", store.Sparse, now.Add(-2*time.Hour), 7e6); err != nil {
		t.Fatal(err)
	}
	if err := st.Flush("speed.down"); err != nil {
		t.Fatal(err)
	}
	csv := "unix_seconds,down_bits,up_bits,ping_ms\n"
	line := func(at int64, rest string) { csv += itoa(at) + "," + rest + "\n" }
	line(ago(500*24*time.Hour), "1,1,1") // older than anything is kept
	line(ago(100*24*time.Hour), "900000000,100000000,12.5")
	line(ago(3*time.Hour), "800000000,0,") // no upload, no ping
	line(ago(2*time.Hour), "5000000,1,1")  // the same time as steady's own
	line(ago(-time.Hour), "1,1,1")         // in the future

	res, err := Import(strings.NewReader(csv), dir, st, now)
	if err != nil || res != (Imported{Rows: 5, Taken: 3}) {
		t.Fatalf("%+v %v", res, err)
	}
	all := known(t, st, "speed.down", now.Add(-399*24*time.Hour), now)
	recent := known(t, st, "speed.down", now.Add(-24*time.Hour), now)
	if len(all) != 3 || len(recent) != 2 {
		t.Fatalf("hourly %v, 5 min %v", all, recent)
	}
	slot := func(d time.Duration, step int64) int64 { return ago(d) / step * step }
	if recent[slot(2*time.Hour, 300)] != 7e6 || all[slot(2*time.Hour, 3600)] != 7e6 {
		t.Errorf("what steady measured was written over: %v %v", recent, all)
	}
	if recent[slot(3*time.Hour, 300)] != 800e6 || all[slot(100*24*time.Hour, 3600)] != 900e6 {
		t.Errorf("%v %v", recent, all)
	}
	if up := known(t, st, "speed.up", now.Add(-24*time.Hour), now); len(up) != 1 { // only the 2 h one
		t.Errorf("an unknown upload was entered: %v", up)
	}
	// twice is the same
	if res, err := Import(strings.NewReader(csv), dir, st, now); err != nil || res.Taken != 0 {
		t.Errorf("%+v %v", res, err)
	}
	// the newest is what the page calls the last one, and an older file does not take that away
	s := load(stateFile(dir))
	if s.Last == nil || s.Last.At != ago(2*time.Hour)*1000 || !s.Tried.Equal(now.Add(-2*time.Hour)) {
		t.Errorf("%+v", s)
	}
	if _, err := Import(strings.NewReader(itoa(ago(9*time.Hour))+",1000000,,\n"), dir, st, now); err != nil {
		t.Fatal(err)
	}
	if g := load(stateFile(dir)); g.Last.At != s.Last.At {
		t.Errorf("%+v", g.Last)
	}
	for _, bad := range []string{"", "a,b,c,d\n", "1800000000,x,1,1\n", "a,b,c,d\n2026-01-01,1,1,1\n", "1800000000,1,1\n"} {
		if _, err := Import(strings.NewReader(bad), dir, st, now); err == nil {
			t.Errorf("%q is taken", bad)
		}
	}
}

func itoa(v int64) string { return strconv.FormatInt(v, 10) }

func TestImportNeverOverwritesANewerSlot(t *testing.T) {
	st, _ := store.Open(t.TempDir())
	now := time.Unix(1_800_000_000, 0)
	turn := 1200 * 24 * time.Hour // the same cell in both rings: a multiple of 30 and of 400 days
	newer := now.Add(-time.Hour)
	if _, err := st.Import("x", store.Sparse, []store.Value{{At: newer, V: 2}}, now); err != nil {
		t.Fatal(err)
	}
	// seen from long ago, the old value would have been inside the ring
	old := newer.Add(-turn)
	if ok, err := st.Import("x", store.Sparse, []store.Value{{At: old, V: 1}}, old.Add(time.Hour)); err != nil || ok[0] {
		t.Fatal(ok, err)
	}
	if got := known(t, st, "x", now.Add(-2*time.Hour), now); len(got) != 1 {
		t.Error(got)
	}
}

// A fast line is known long before the time is over, and a server that counts
// what it gives must not be made to refuse.
func TestAFastLineIsNotAskedForMoreThanItTakes(t *testing.T) {
	one := func(ctx context.Context, n *atomic.Int64) error {
		for ctx.Err() == nil {
			time.Sleep(5 * time.Millisecond)
			n.Add(2_500_000) // six of them: 3 GB/s
		}
		return nil
	}
	start := time.Now()
	v, err := flood(context.Background(), 6, 30*time.Second, one)
	if d := time.Since(start); err != nil || v < 5e9 || d > 4*time.Second {
		t.Errorf("%.0f bit/s in %v, %v", v, d, err)
	}
}

func TestFailedTestsAreRemembered(t *testing.T) {
	c := &config.Config{DataDir: t.TempDir(), Speedtest: &config.Speedtest{Every: config.Duration(time.Hour), Download: "https://speed.example/x"}}
	c.Alerts.Speed = 100
	st, err := store.Open(c.DataDir + "/s")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Unix(1_800_000_000, 0)
	x := New(c, st)
	x.now = func() time.Time { return now }
	v := 500e6
	x.take(now, Result{Down: &v}, time.Time{}, nil)
	for range kept + 5 {
		now = now.Add(time.Hour)
		x.take(now, Result{}, time.Time{}, errors.New("no way"))
		if _, _, why := x.Check(); (why != "") != (now.Unix() > 1_800_000_000+24*3600) {
			t.Fatalf("after %v: %q", now.Sub(time.Unix(1_800_000_000, 0)), why)
		}
	}
	x.take(now, Result{Down: &v}, time.Time{}, nil)
	s := New(c, st).State() // after a restart
	if ok, _, _ := x.Check(); !ok || len(s.Tests) != kept || s.Tests[0].Down == nil || s.Tests[1].Error != "no way" || s.Server != "speed.example" {
		t.Errorf("%+v", s)
	}
}
