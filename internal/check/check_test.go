package check

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/sidun-av/steady/internal/config"
	"github.com/sidun-av/steady/internal/store"
)

func parse(t *testing.T, text string) *config.Config {
	t.Helper()
	c, err := config.Parse([]byte("data_dir: " + t.TempDir() + "\n" + text))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func runner(t *testing.T, c *config.Config, now *time.Time) *Runner {
	t.Helper()
	st, err := store.Open(c.DataDir + "/s")
	if err != nil {
		t.Fatal(err)
	}
	r := New(c, nil, st)
	r.now = func() time.Time { return *now }
	return r
}

func TestProbes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/go":
			http.Redirect(w, r, "/500", http.StatusFound)
		case "/500":
			w.WriteHeader(500)
		default:
			_, _ = w.Write([]byte("pong"))
		}
	}))
	defer srv.Close()
	tlsSrv := httptest.NewTLSServer(srv.Config.Handler)
	defer tlsSrv.Close()
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	closed := l.Addr().String()
	l.Close()
	c := parse(t, `checks:
- {name: ok, http: `+srv.URL+`, contains: pong}
- {name: text, http: `+srv.URL+`, contains: other}
- {name: code, http: `+srv.URL+`/500}
- {name: redirect, http: `+srv.URL+`/go}
- {name: noredirect, http: `+srv.URL+`/go, follow: false}
- {name: cert, http: `+tlsSrv.URL+`}
- {name: anycert, http: `+tlsSrv.URL+`, insecure: true}
- {name: port, tcp: "`+srv.Listener.Addr().String()+`"}
- {name: closed, tcp: "`+closed+`"}`)
	want := map[string]string{"ok": "", "text": `the answer has no "other"`, "code": "status 500", "redirect": "status 500", "noredirect": "",
		"cert": "bad certificate", "anycert": "", "port": "", "closed": "connection refused"}
	for _, k := range c.Checks {
		if r := ask(context.Background(), k); r.err != want[k.Name] || r.ok != (r.err == "") {
			t.Errorf("%s: %q, want %q", k.Name, r.err, want[k.Name])
		}
	}
}

func TestOneFailureIsNotAnOutage(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	c := parse(t, `checks: [{name: a, tcp: "x:1"}]`)
	r := runner(t, c, &now)
	it := r.items[0]
	step := func(ok bool) time.Duration {
		d := r.take(it, result{ok: ok, ms: 5, err: "x", cert: noCert})
		now = now.Add(d)
		return d
	}
	step(true)
	if d := step(false); d != retryAfter || !r.List()[0].Up {
		t.Errorf("after one failure: %v, up %v", d, r.List()[0].Up)
	}
	step(true)
	step(false)
	if d := step(false); d != downEvery || r.List()[0].Up {
		t.Errorf("after two failures: %v, up %v", d, r.List()[0].Up)
	}
	step(true)
	s := r.List()[0]
	if !s.Up || s.Uptime1 >= 1 || s.Uptime1 < 0.5 {
		t.Errorf("%+v", s)
	}
	// and all of it is there after a restart
	r.Save()
	again := runner(t, c, &now)
	if g := again.List()[0]; !g.Known || !g.Up || g.Uptime1 != s.Uptime1 {
		t.Errorf("%+v", g)
	}
}

func TestPush(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	r := runner(t, parse(t, `checks: [{name: b, push: token1234, every: 1h}]`), &now)
	it := r.items[0]
	look := func() bool { r.take(it, r.pushed(it)); return r.List()[0].Up }
	if !look() {
		t.Error("down before the first report is due")
	}
	now = now.Add(61 * time.Minute)
	if look() {
		t.Error("up without a report")
	}
	if r.Push("nope", true) || !r.Push("token1234", true) || !look() {
		t.Error("the report did not count")
	}
	r.Push("token1234", false)
	if look() {
		t.Error("a reported failure is up")
	}
}

func TestUnknownIsNeitherUpNorDown(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	r := runner(t, parse(t, `checks: [{name: a, tcp: "x:1"}]`), &now)
	r.take(r.items[0], result{unknown: true})
	if s := r.List()[0]; s.Known || s.Uptime1 != -1 {
		t.Errorf("%+v", s)
	}
}

func TestRunAsksAll(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	c := parse(t, `checks: [{name: a, http: `+srv.URL+`, status: "404"}]`)
	st, _ := store.Open(c.DataDir + "/s")
	r := New(c, nil, st)
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.Run(ctx, nil, 90); close(done) }()
	defer func() { stop(); <-done }() // it saves as it leaves
	for i := 0; i < 100; i++ {
		if s := r.List()[0]; s.Known {
			if !s.Up {
				t.Error("down")
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Error("never asked")
}
