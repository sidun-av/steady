package check

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sidun-av/steady/internal/collect"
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
	if r.Push("nope", true, "") || !r.Push("token1234", true, "") || !look() {
		t.Error("the report did not count")
	}
	r.Push("token1234", false, "no\n handshake")
	if look() {
		t.Error("a reported failure is up")
	}
	if e := r.List()[0].Error; e != "reported a failure: no handshake" {
		t.Error(e)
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

func TestAPushCheckCountsReports(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	r := runner(t, parse(t, `checks: [{name: b, push: token1234, every: 1h, retries: 1}]`), &now)
	it := r.items[0]
	look := func() bool { r.take(it, r.pushed(it)); return r.List()[0].Up }
	r.Push("token1234", true, "")
	for i, want := range []bool{true, false, false} {
		r.Push("token1234", false, "")
		if look() != want || look() != want { // looking twice is not a second report
			t.Errorf("report %d: up is not %v", i, want)
		}
	}
	r.Push("token1234", true, "")
	if !look() {
		t.Error("down after a good report")
	}
	// after a restart there is time to report before it counts as silent
	now = now.Add(2 * time.Hour)
	r.began = now
	if !look() {
		t.Error("down at once after a restart")
	}
	if r.pushed(it).unknown == false {
		t.Error("nothing is known before a report")
	}
	if now = now.Add(6 * time.Minute); look() {
		t.Error("still up without a report")
	}
}

const machine = `node_cpu_seconds_total{mode="idle"} 1
node_memory_MemTotal_bytes 1000
node_memory_MemAvailable_bytes 500
node_filesystem_size_bytes{device="/dev/a",fstype="ext4",mountpoint="/"} 100
node_filesystem_free_bytes{device="/dev/a",fstype="ext4",mountpoint="/"} 50
node_filesystem_avail_bytes{device="/dev/a",fstype="ext4",mountpoint="/"} 50
`

func TestADiskThatIsGone(t *testing.T) {
	const data = `node_filesystem_size_bytes{device="/dev/b",fstype="ext4",mountpoint="/data"} 100
node_filesystem_free_bytes{device="/dev/b",fstype="ext4",mountpoint="/data"} 50
node_filesystem_avail_bytes{device="/dev/b",fstype="ext4",mountpoint="/data"} 50
node_filesystem_readonly{device="/dev/b",fstype="ext4",mountpoint="/data"} `
	var body atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body.Load().(string))) }))
	defer srv.Close()
	for _, disks := range []string{"", ", disks: [/data]"} {
		now := time.Unix(1_800_000_000, 0)
		c := parse(t, `hosts: [{name: NAS, node_exporter: "`+srv.URL+`"`+disks+`}]`)
		// state starts steady anew and reads the machine once
		state := func(metrics string) (*Runner, *item) {
			body.Store(metrics)
			st, err := store.Open(c.DataDir + "/s")
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			h := collect.NewHost(c.Hosts[0], st)
			ctx, stop := context.WithCancel(context.Background())
			defer stop()
			go h.Run(ctx)
			for i := 0; h.Get().Now == nil; i++ {
				if i > 200 {
					t.Fatal("the machine was not read")
				}
				time.Sleep(10 * time.Millisecond)
			}
			r := New(c, []*collect.Host{h}, st)
			r.now = func() time.Time { return now }
			off, cancel := context.WithCancel(context.Background())
			cancel() // the checks are asked by hand here
			for _, d := range h.Get().Now.Disks {
				r.addDisk(off, h, d.Mount, 90)
			}
			for _, it := range r.items {
				if it.cfg.Name == "NAS /data" {
					return r, it
				}
			}
			return r, nil
		}
		last := func(r *Runner, it *item) Status {
			for range 3 {
				r.take(it, it.ask(context.Background()))
			}
			r.Save()
			for _, s := range r.List() {
				if s.Name == it.cfg.Name {
					return s
				}
			}
			return Status{}
		}
		if s := last(state(machine + data + "0\n")); !s.Known || !s.Up {
			t.Fatalf("%q: %+v", disks, s)
		}
		if disks == "" { // a stick that was there for a moment is not missed
			if r, it := state(machine); it == nil {
				t.Error("forgotten")
			} else if s := last(r, it); !s.Up {
				t.Errorf("%+v", s)
			}
		}
		now = now.Add(25 * time.Hour)
		if r, it := state(machine); it == nil {
			t.Errorf("%q: a disk missing at the start has no check", disks)
		} else if s := last(r, it); s.Up || s.Error != "not mounted" {
			t.Errorf("%q: %+v", disks, s)
		}
		if s := last(state(machine + data + "0\n")); !s.Up {
			t.Errorf("%q: it is back: %+v", disks, s)
		}
		if s := last(state(machine + data + "1\n")); s.Up || s.Error != "can only be read" {
			t.Errorf("%q: %+v", disks, s)
		}
	}
}

// An alarm of before a restart is not over because nothing has been read yet.
func TestARestartDoesNotEndAnAlarm(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(machine + "node_hwmon_temp_celsius{chip=\"coretemp\"} 99\n"))
	}))
	defer srv.Close()
	c := parse(t, "alerts: {temperature: 95}\nhosts: [{name: Hot, node_exporter: '"+srv.URL+"'}, {name: Dead, node_exporter: 'http://127.0.0.1:1'}]")
	if err := WriteFile(c.DataDir+"/checks.json", []byte(`{"Hot temperature": {"known": true}, "Dead": {"known": true}}`)); err != nil {
		t.Fatal(err)
	}
	st, _ := store.Open(c.DataDir + "/s")
	var hosts []*collect.Host
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	for _, h := range c.Hosts {
		x := collect.NewHost(h, st)
		hosts = append(hosts, x)
	}
	r := New(c, hosts, st)
	look := func(when string) {
		for _, it := range r.items {
			r.take(it, it.ask(ctx))
		}
		for _, s := range r.List() {
			if s.Up && strings.Contains("Hot temperature Dead", s.Name) && s.Name != "Hot" {
				t.Errorf("%s: %s is up", when, s.Name)
			}
		}
	}
	look("before the first reading")
	go hosts[0].Run(ctx)
	for i := 0; hosts[0].Get().Now == nil && i < 200; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	look("after it")
}

// Two tries at one moment are one.
func TestTheSecondTryWaits(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	r := runner(t, parse(t, `checks: [{name: a, tcp: "x:1"}]`), &now)
	it := r.items[0]
	r.take(it, result{ok: true, cert: noCert})
	if r.doubted(it) {
		t.Error("nothing has failed")
	}
	r.take(it, result{cert: noCert})
	if !r.doubted(it) {
		t.Error("one failure is not certain")
	}
	r.take(it, result{cert: noCert})
	if r.doubted(it) || r.List()[0].Up {
		t.Error("two failures are")
	}
}

func TestPing(t *testing.T) {
	ctx, stop := context.WithTimeout(context.Background(), 2*time.Second)
	defer stop()
	d, err := ping(ctx, "127.0.0.1")
	if errors.Is(err, errNoPing) {
		t.Skip(err)
	}
	if err != nil || d <= 0 || d > time.Second {
		t.Error(d, err)
	}
	c := parse(t, `checks: [{name: a, ping: 192.0.2.1, timeout: 300ms}]`)
	if r := ask(context.Background(), c.Checks[0]); r.ok || r.err == "" {
		t.Errorf("%+v", r)
	}
	mark := []byte("0123456789abcdef")
	b := echoRequest(7, mark)
	if checksum(b) != 0 {
		t.Error("the checksum of a whole packet must be 0")
	}
	if answered(b, mark) != 0 {
		t.Error("a request is not an answer")
	}
	b[0] = echoReply
	if answered(b, mark) != 7 || answered(append(append([]byte{0x45}, make([]byte, 19)...), b...), mark) != 7 || answered(b, []byte("another mark 123")) != 0 || answered(b[:9], mark) != 0 {
		t.Error("not read")
	}
}

func TestWhatMayBeOffIsNoOutage(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	r := runner(t, parse(t, `checks: [{name: tv, ping: x, optional: true}, {name: b, tcp: "x:1"}]`), &now)
	it := r.items[0]
	for _, ok := range []bool{true, true, false, false, false, false, true} {
		now = now.Add(r.take(it, result{ok: ok, cert: noCert, err: "no answer in time"}))
		if len(r.items[1].kick) != 0 {
			t.Error("the others were asked because of it")
		}
	}
	s := r.List()[0]
	if !s.Up || s.Uptime1 != 1 || s.Off() {
		t.Errorf("%+v", s)
	}
	r.take(it, result{cert: noCert})
	r.take(it, result{cert: noCert})
	if s := r.List()[0]; !s.Off() || s.Uptime1 != 1 {
		t.Errorf("%+v", s)
	}
}

func TestAPushCheckThatIsDownStaysDown(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	c := parse(t, `checks: [{name: b, push: token1234, every: 10m, retries: 1}, {name: old, push: token5678, every: 1h}]`)
	// version 0.2 wrote "bad"
	if err := WriteFile(c.DataDir+"/checks.json", []byte(`{"b": {"known": true, "push": "2027-01-14T00:00:00Z"}, "old": {"known": true, "bad": true, "push": "2027-01-15T07:59:00Z"}}`)); err != nil {
		t.Fatal(err)
	}
	r := runner(t, c, &now)
	look := func(i int) bool { r.take(r.items[i], r.pushed(r.items[i])); return r.List()[i].Up }
	if look(0) || look(1) {
		t.Error("a restart ended an outage")
	}
	if r.Push("token1234", false, ""); look(0) {
		t.Error("the report of a failure ended an outage")
	}
	if r.Push("token1234", true, ""); !look(0) {
		t.Error("still down after a good report")
	}
}

func TestADiskTakenOutIsForgotten(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	var body atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body.Load().(string))) }))
	defer srv.Close()
	body.Store(machine)
	c := parse(t, `hosts: [{name: NAS, node_exporter: "`+srv.URL+`"}]`)
	st, _ := store.Open(c.DataDir + "/s")
	defer st.Close()
	h := collect.NewHost(c.Hosts[0], st)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go h.Run(ctx)
	for i := 0; h.Get().Now == nil && i < 200; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	r := New(c, []*collect.Host{h}, st)
	r.now = func() time.Time { return now }
	it := r.disk(h, "/data", 90) // seen once, and not there any more
	look := func() Status {
		for range 3 {
			r.take(it, it.ask(ctx))
		}
		for _, s := range r.List() {
			if s.Kind == "disk" {
				return s
			}
		}
		return Status{}
	}
	now = now.Add(25 * time.Hour)
	if s := look(); !s.Known || s.Up || s.Off() {
		t.Fatalf("%+v", s)
	}
	now = now.Add(8 * 24 * time.Hour)
	for range 2 {
		if s := look(); s.Known || !s.Off() {
			t.Errorf("still missed: %+v", s)
		}
	}
}

func TestAMachineThatIsOffHasNoFullDisk(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	r := runner(t, parse(t, `checks: [{name: a, tcp: "x:1"}]`), &now)
	it := r.items[0]
	for range 3 {
		r.take(it, result{err: "95 % full", cert: noCert})
	}
	r.take(it, result{unknown: true, away: true})
	if s := r.List()[0]; s.Known || !s.Off() || s.Error != "" {
		t.Errorf("%+v", s)
	}
	r.take(it, result{ok: true, cert: noCert})
	if s := r.List()[0]; !s.Known || !s.Up || s.Off() {
		t.Errorf("%+v", s)
	}
}
