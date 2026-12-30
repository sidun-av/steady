// Package web is the page, the API behind it and /metrics.
package web

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io/fs"
	"log"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sidun-av/steady/internal/alert"
	"github.com/sidun-av/steady/internal/check"
	"github.com/sidun-av/steady/internal/collect"
	"github.com/sidun-av/steady/internal/config"
	"github.com/sidun-av/steady/internal/proxmox"
	"github.com/sidun-av/steady/internal/speed"
	"github.com/sidun-av/steady/internal/store"
)

//go:embed assets
var assets embed.FS

// Server answers all requests.
type Server struct {
	Config  *config.Config
	Hosts   []*collect.Host
	Proxmox []*proxmox.Server
	Checks  *check.Runner
	Alerts  *alert.Engine
	Speed   *speed.Tester // nil: no speed tests
	Store   *store.Store
	Version string
}

// Handler routes the requests.
func (s *Server) Handler() http.Handler {
	files, _ := fs.Sub(assets, "assets")
	static := http.FileServerFS(files)
	in := http.NewServeMux() // behind the password
	in.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		http.ServeFileFS(w, r, files, "index.html")
	})
	in.HandleFunc("GET /assets/{file}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		if strings.HasSuffix(r.URL.Path, ".webmanifest") { // not every system knows it
			w.Header().Set("Content-Type", "application/manifest+json")
		}
		http.StripPrefix("/assets", static).ServeHTTP(w, r)
	})
	in.HandleFunc("GET /api/state", s.state)
	in.HandleFunc("GET /api/live", s.live)
	in.HandleFunc("GET /api/history", s.history)
	in.HandleFunc("POST /api/check", ours(func(w http.ResponseWriter, r *http.Request) {
		s.Checks.Refresh(r.URL.Query()["name"]...) // without a name: all
		w.WriteHeader(http.StatusNoContent)
	}))
	in.HandleFunc("POST /api/speedtest", ours(s.speedtest))
	in.HandleFunc("GET /metrics", s.metrics)

	out := http.NewServeMux()
	out.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, "ok") })
	push := func(w http.ResponseWriter, r *http.Request) {
		if !s.Checks.Push(r.PathValue("token"), r.FormValue("status") != "down", r.FormValue("msg")) {
			http.NotFound(w, r)
			return
		}
		reply(w, map[string]bool{"ok": true})
	}
	for _, p := range []string{"GET /push/{token}", "POST /push/{token}", "GET /api/push/{token}", "POST /api/push/{token}"} {
		out.HandleFunc(p, push) // /api/push: the address Uptime Kuma has
	}
	out.Handle("/", s.password(in))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self'; connect-src 'self'; manifest-src 'self'; base-uri 'none'; form-action 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		out.ServeHTTP(w, r)
	})
}

func (s *Server) password(next http.Handler) http.Handler {
	if s.Config.Password == "" {
		return next
	}
	want := sha256.Sum256([]byte(s.Config.Password))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, p, _ := r.BasicAuth()
		got := sha256.Sum256([]byte(p))
		if subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
			time.Sleep(300 * time.Millisecond)
			w.Header().Set("WWW-Authenticate", `Basic realm="Steady"`)
			http.Error(w, "password needed (any user name)", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// ours takes a request only from steady's own page or a program: another site
// cannot set the header.
func ours(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Steady") == "" {
			http.Error(w, "X-Steady header is missing", http.StatusForbidden)
			return
		}
		next(w, r)
	}
}

func (s *Server) speedtest(w http.ResponseWriter, r *http.Request) {
	if s.Speed == nil {
		http.NotFound(w, r)
		return
	}
	wait, err := s.Speed.Start()
	switch {
	case errors.Is(err, speed.ErrRunning):
		http.Error(w, err.Error(), http.StatusConflict)
	case errors.Is(err, speed.ErrSoon):
		w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(wait.Seconds()))))
		http.Error(w, err.Error(), http.StatusTooManyRequests)
	default:
		w.WriteHeader(http.StatusAccepted)
	}
}

func reply(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Printf("web: %v", err)
	}
}

type event struct {
	Start    int64    `json:"start"`
	End      int64    `json:"end"` // 0: still going on
	Services []string `json:"services"`
	// Why names the reason for those that gave one.
	Why map[string]string `json:"why,omitempty"`
	// Times has the beginning and the end of each: one may come later and be
	// back sooner than the rest. No end: it is still down.
	Times map[string][2]int64 `json:"times"`
}

func (s *Server) state(w http.ResponseWriter, _ *http.Request) {
	hosts := []collect.State{}
	for _, h := range s.Hosts {
		if x := h.Get(); !x.Off() { // one that is off is among the checks
			hosts = append(hosts, x)
		}
	}
	events := []event{}
	for _, e := range s.Alerts.Events() {
		x := event{Start: e.Start.UnixMilli(), Services: []string{}, Times: map[string][2]int64{}}
		if !e.LastUp.IsZero() {
			x.End = e.LastUp.UnixMilli()
		}
		for _, h := range e.Sorted() {
			x.Services = append(x.Services, h.Name)
			t := [2]int64{h.Down.UnixMilli()}
			if !h.Up.IsZero() {
				t[1] = h.Up.UnixMilli()
			}
			x.Times[h.Name] = t
			if h.Why != "" {
				if x.Why == nil {
					x.Why = map[string]string{}
				}
				x.Why[h.Name] = h.Why
			}
		}
		events = append(events, x)
	}
	all := map[string]any{"now": time.Now().UnixMilli(), "version": s.Version, "limits": s.Config.Limits,
		"hosts": hosts, "checks": s.Checks.List(), "events": events}
	if len(s.Proxmox) > 0 {
		l := []proxmox.State{}
		for _, p := range s.Proxmox {
			l = append(l, p.Get())
		}
		all["proxmox"] = l
	}
	if s.Speed != nil {
		all["speed"] = s.Speed.State()
	}
	reply(w, all)
}

func (s *Server) host(name string) *collect.Host {
	for _, h := range s.Hosts {
		if h.Name == name {
			return h
		}
	}
	return nil
}

func (s *Server) live(w http.ResponseWriter, r *http.Request) {
	h := s.host(r.FormValue("host"))
	if h == nil {
		http.NotFound(w, r)
		return
	}
	since, _ := strconv.ParseInt(r.FormValue("since"), 10, 64)
	l := h.Watch(since)
	if l == nil {
		l = []collect.Sample{}
	}
	reply(w, l)
}

// spans are the ranges a graph can show.
var spans = map[string]time.Duration{"1h": time.Hour, "24h": 24 * time.Hour, "7d": 7 * 24 * time.Hour, "30d": 30 * 24 * time.Hour, "1y": 365 * 24 * time.Hour}

type point struct {
	T   int64    `json:"t"` // unix ms
	Avg *float64 `json:"a"`
	Max *float64 `json:"m"`
}

func (s *Server) history(w http.ResponseWriter, r *http.Request) {
	span, ok := spans[r.FormValue("range")]
	if !ok {
		http.Error(w, "range must be 1h, 24h, 7d, 30d or 1y", http.StatusBadRequest)
		return
	}
	n, _ := strconv.Atoi(r.FormValue("n"))
	if n == 0 && r.FormValue("speed") != "" {
		n = 600 // every result, unless there are very many
	}
	n = max(20, min(n, 600))
	to := time.Now()
	from := to.Add(-span)
	out := map[string][]point{}
	add := func(k string, ps []store.Point, err error) {
		if err != nil {
			log.Printf("history: %v", err)
		}
		l := make([]point, len(ps))
		for i, p := range ps {
			l[i] = shown(p)
		}
		out[k] = l
	}
	if r.FormValue("speed") != "" {
		if s.Speed == nil {
			http.NotFound(w, r)
			return
		}
		every := time.Duration(s.Config.Speedtest.Every)
		for _, k := range speed.Series {
			// every slot of the ring: the few that have a result are picked out
			ps, err := s.Store.Range("speed."+k, store.Sparse, from, to, math.MaxInt32)
			if err != nil {
				log.Printf("history: %v", err)
			}
			out[k] = sparse(ps, from, to, n, every)
		}
		reply(w, out)
		return
	}
	if c := r.FormValue("check"); c != "" {
		ps, err := s.Checks.History(c, from, to, n)
		add("ms", ps, err)
		reply(w, out)
		return
	}
	if name := r.FormValue("proxmox"); name != "" {
		i := slices.IndexFunc(s.Proxmox, func(p *proxmox.Server) bool { return p.Name == name })
		id, err := strconv.Atoi(r.FormValue("guest"))
		if i < 0 || err != nil {
			http.NotFound(w, r)
			return
		}
		for _, k := range strings.Split(r.FormValue("keys"), ",") {
			if k == "cpu" || k == "mem" {
				ps, err := s.Proxmox[i].History(id, k, from, to, n)
				add(k, ps, err)
			}
		}
		reply(w, out)
		return
	}
	h := s.host(r.FormValue("host"))
	if h == nil {
		http.NotFound(w, r)
		return
	}
	for _, k := range strings.Split(r.FormValue("keys"), ",") {
		tiers := store.Fine
		if strings.HasPrefix(k, "disk.") || strings.HasPrefix(k, "ct.") {
			tiers = store.Light
		} else if !fine[k] {
			continue
		}
		ps, err := s.Store.Range("host."+h.Name+"."+k, tiers, from, to, n)
		add(k, ps, err)
	}
	reply(w, out)
}

func shown(p store.Point) point {
	x := point{T: p.T * 1000}
	if !math.IsNaN(p.Avg) {
		a, m := round(p.Avg), round(p.Max)
		x.Avg, x.Max = &a, &m
	}
	return x
}

// sparse makes a graph of numbers that come now and then: only the moments that
// have one, joined into at most n, and a hole only where some are missing.
func sparse(ps []store.Point, from, to time.Time, n int, every time.Duration) []point {
	step := max(1, int64(to.Sub(from).Seconds())/int64(n))
	var known []store.Point
	var sum, count, last int64
	join := func(p store.Point) {
		k := &known[len(known)-1]
		sum, count = sum+p.T, count+1
		k.T, k.Avg, k.Max = sum/count, k.Avg+(p.Avg-k.Avg)/float64(count), math.Max(k.Max, p.Max)
	}
	for _, p := range ps {
		if math.IsNaN(p.Avg) || p.T < from.Unix() {
			continue
		}
		if at := (p.T - from.Unix()) / step; len(known) > 0 && at == last {
			join(p)
		} else {
			known, sum, count, last = append(known, p), p.T, 1, at
		}
	}
	// what counts as missing follows from how often there are results
	var gaps []int64
	for i := 1; i < len(known); i++ {
		gaps = append(gaps, known[i].T-known[i-1].T)
	}
	usual := max(step, int64(every.Seconds()))
	if len(gaps) > 0 {
		slices.Sort(gaps)
		usual = max(usual, gaps[len(gaps)/2])
	}
	out := []point{}
	for i, p := range known {
		if i > 0 && 2*(p.T-known[i-1].T) > 3*usual {
			out = append(out, point{T: (p.T + known[i-1].T) * 500})
		}
		out = append(out, shown(p))
	}
	return out
}

var fine = map[string]bool{"cpu": true, "mem": true, "temp": true, "nvme": true, "rx": true, "tx": true}

func round(v float64) float64 {
	if math.Abs(v) >= 1000 {
		return math.Round(v)
	}
	return math.Round(v*100) / 100
}

var escape = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)

// metrics is for Prometheus and whatever else reads its format. The names of
// the monitor_* series are the ones Uptime Kuma has.
func (s *Server) metrics(w http.ResponseWriter, _ *http.Request) {
	var b strings.Builder
	for _, m := range s.Checks.List() {
		if !m.Known {
			continue
		}
		h := fnv.New32a()
		_, _ = h.Write([]byte(m.Name))
		name := m.Name
		if m.Group != "" {
			name = "[" + m.Group + "] " + name
		}
		l := fmt.Sprintf(`monitor_id="%d",monitor_name="%s",monitor_type="%s",monitor_url="%s"`, h.Sum32()>>1, escape.Replace(name), m.Kind, escape.Replace(m.URL))
		up := 0
		if m.Up {
			up = 1
		} else if m.Off() {
			up = 3 // Uptime Kuma's number for maintenance: not up, and nobody has to do anything
		}
		fmt.Fprintf(&b, "monitor_status{%s} %d\n", l, up)
		if m.Up && m.Ms > 0 {
			fmt.Fprintf(&b, "monitor_response_time{%s} %g\n", l, m.Ms)
		}
		if m.Uptime1 >= 0 {
			fmt.Fprintf(&b, "monitor_uptime_ratio{%s,window=\"1d\"} %g\nmonitor_uptime_ratio{%s,window=\"30d\"} %g\n", l, m.Uptime1, l, m.Uptime30)
		}
		if m.Cert != nil {
			fmt.Fprintf(&b, "monitor_cert_days_remaining{%s} %d\n", l, *m.Cert)
		}
	}
	for _, x := range s.Hosts {
		h := x.Get()
		l := `host="` + escape.Replace(h.Name) + `"`
		gauge := func(name, more string, v *float64) {
			if v != nil {
				fmt.Fprintf(&b, "steady_%s{%s%s} %g\n", name, l, more, *v)
			}
		}
		if n := h.Now; n != nil && h.Up {
			mem := n.Mem()
			gauge("cpu_percent", "", n.CPU)
			gauge("memory_percent", "", &mem)
			gauge("temperature_celsius", "", n.Temp)
			gauge("receive_bytes_per_second", "", n.Rx)
			gauge("transmit_bytes_per_second", "", n.Tx)
			for _, d := range n.Disks {
				gauge("disk_percent", `,mount="`+escape.Replace(d.Mount)+`"`, &d.Pct)
			}
		}
		for _, c := range h.Containers {
			if c.Known {
				gauge("container_cpu_percent", `,name="`+escape.Replace(c.Name)+`"`, &c.CPU)
				gauge("container_memory_bytes", `,name="`+escape.Replace(c.Name)+`"`, &c.Mem)
			}
		}
	}
	for _, p := range s.Proxmox {
		st := p.Get()
		if !st.Up {
			continue
		}
		for _, g := range st.Guests {
			if g.Up() {
				l := fmt.Sprintf(`proxmox="%s",id="%d",name="%s"`, escape.Replace(p.Name), g.ID, escape.Replace(g.Name))
				fmt.Fprintf(&b, "steady_guest_cpu_percent{%s} %g\nsteady_guest_memory_bytes{%s} %g\n", l, g.CPU, l, g.Mem)
			}
		}
	}
	if s.Speed != nil {
		if l := s.Speed.State().Last; l != nil {
			gauge := func(name string, v *float64, scale float64) {
				if v != nil {
					fmt.Fprintf(&b, "steady_speedtest_%s %s\n", name, strconv.FormatFloat(*v*scale, 'f', -1, 64))
				}
			}
			gauge("download_bits_per_second", l.Down, 1)
			gauge("upload_bits_per_second", l.Up, 1)
			gauge("ping_seconds", l.Ping, 0.001)
			fmt.Fprintf(&b, "steady_speedtest_timestamp_seconds %d\n", l.At/1000)
		}
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	_, _ = w.Write([]byte(b.String()))
}

// Serve answers until ctx ends.
func (s *Server) Serve(ctx context.Context) error {
	srv := &http.Server{Addr: s.Config.Listen, Handler: s.Handler(), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}
	go func() {
		<-ctx.Done()
		c, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(c)
	}()
	if err := srv.ListenAndServe(); err != http.ErrServerClosed {
		return err
	}
	return nil
}
