// Package web is the page, the API behind it and /metrics.
package web

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io/fs"
	"log"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/sidun-av/steady/internal/alert"
	"github.com/sidun-av/steady/internal/check"
	"github.com/sidun-av/steady/internal/collect"
	"github.com/sidun-av/steady/internal/config"
	"github.com/sidun-av/steady/internal/store"
)

//go:embed assets
var assets embed.FS

// Server answers all requests.
type Server struct {
	Config  *config.Config
	Hosts   []*collect.Host
	Checks  *check.Runner
	Alerts  *alert.Engine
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
		http.StripPrefix("/assets", static).ServeHTTP(w, r)
	})
	in.HandleFunc("GET /api/state", s.state)
	in.HandleFunc("GET /api/live", s.live)
	in.HandleFunc("GET /api/history", s.history)
	in.HandleFunc("POST /api/check", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Steady") == "" { // another site cannot set it
			http.Error(w, "X-Steady header is missing", http.StatusForbidden)
			return
		}
		s.Checks.Refresh()
		w.WriteHeader(http.StatusNoContent)
	})
	in.HandleFunc("GET /metrics", s.metrics)

	out := http.NewServeMux()
	out.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, "ok") })
	push := func(w http.ResponseWriter, r *http.Request) {
		if !s.Checks.Push(r.PathValue("token"), r.FormValue("status") != "down") {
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
}

func (s *Server) state(w http.ResponseWriter, _ *http.Request) {
	hosts := []collect.State{}
	for _, h := range s.Hosts {
		hosts = append(hosts, h.Get())
	}
	events := []event{}
	for _, e := range s.Alerts.Events() {
		x := event{Start: e.Start.UnixMilli(), Services: []string{}}
		if !e.LastUp.IsZero() {
			x.End = e.LastUp.UnixMilli()
		}
		for _, h := range e.Sorted() {
			x.Services = append(x.Services, h.Name)
		}
		events = append(events, x)
	}
	reply(w, map[string]any{"now": time.Now().UnixMilli(), "version": s.Version, "limits": s.Config.Limits,
		"hosts": hosts, "checks": s.Checks.List(), "events": events})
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
			l[i].T = p.T * 1000
			if !math.IsNaN(p.Avg) {
				a, m := round(p.Avg), round(p.Max)
				l[i].Avg, l[i].Max = &a, &m
			}
		}
		out[k] = l
	}
	if c := r.FormValue("check"); c != "" {
		ps, err := s.Checks.History(c, from, to, n)
		add("ms", ps, err)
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
