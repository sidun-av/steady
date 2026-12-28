// Package check asks services whether they work and remembers the answers.
package check

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/sidun-av/steady/internal/collect"
	"github.com/sidun-av/steady/internal/config"
	"github.com/sidun-av/steady/internal/store"
)

const (
	retryAfter = 20 * time.Second // from a failure to the next try
	downEvery  = 30 * time.Second // a service that is down is asked this often
	selfEvery  = 10 * time.Second // machines, disks, containers: no request needed
	kickEvery  = time.Minute
	days       = 90
	hours      = 25
)

// Slot is how long a check was up and down within an hour or a day.
type Slot struct {
	T    int64   `json:"t"` // number of the hour or day since 1970, UTC
	Up   float64 `json:"up"`
	Down float64 `json:"down"`
}

// record is what outlives a restart.
type record struct {
	Known bool      `json:"known"`
	Up    bool      `json:"up"`
	Since time.Time `json:"since"` // of the present state
	Last  time.Time `json:"last"`  // look
	Push  time.Time `json:"push"`  // last report of a push check; at first: when it was added
	Bad   bool      `json:"bad"`   // the last report said "down"
	Hours []Slot    `json:"hours"`
	Days  []Slot    `json:"days"`
}

type item struct {
	cfg   config.Check
	kind  string
	key   string // of the store
	ask   func(context.Context) result
	every time.Duration
	retry int
	kick  chan struct{}

	rec   record
	fails int
	ms    float64
	err   string
	cert  int
}

// Status is a check as others see it.
type Status struct {
	Name     string  `json:"name"`
	Group    string  `json:"group"`
	Kind     string  `json:"kind"`
	Target   string  `json:"target,omitempty"`
	URL      string  `json:"url,omitempty"`
	Host     string  `json:"-"` // of an https address with a certificate to watch
	Action   string  `json:"-"`
	Known    bool    `json:"known"`
	Up       bool    `json:"up"`
	Since    int64   `json:"since"`
	Last     int64   `json:"last"`
	Ms       float64 `json:"ms"`
	Error    string  `json:"error,omitempty"`
	Cert     *int    `json:"cert,omitempty"`
	Uptime1  float64 `json:"uptime1"`  // of the last 24 hours, 0…1; -1 unknown
	Uptime30 float64 `json:"uptime30"` // of the last 30 days
	Days     []Slot  `json:"days"`
}

// Runner runs all the checks.
type Runner struct {
	mu     sync.Mutex
	items  []*item
	store  *store.Store
	file   string
	now    func() time.Time
	kicked time.Time
	slots  chan struct{}
	gone   map[string]record // checks no longer in the config, kept for a while
}

// Own is a check that another part of steady answers, such as the speed of the
// internet. It is believed at once.
type Own struct {
	Name, Kind string
	Ask        func() (ok, known bool, why string)
}

// New prepares the checks of the config and those the machines bring along.
func New(c *config.Config, hosts []*collect.Host, st *store.Store, own ...Own) *Runner {
	r := &Runner{store: st, file: filepath.Join(c.DataDir, "checks.json"), now: time.Now, slots: make(chan struct{}, 8), gone: map[string]record{}}
	for _, k := range c.Checks {
		it := &item{cfg: k, kind: k.Kind(), every: time.Duration(k.Every), retry: *k.Retries}
		switch it.kind {
		case "container":
			it.every, it.ask = selfEvery, func(context.Context) result { return container(hosts, k.Container) }
		case "push":
			it.every, it.retry = selfEvery, 0
		default:
			it.ask = func(ctx context.Context) result { return ask(ctx, k) }
		}
		r.add(it)
	}
	for _, h := range hosts {
		r.add(&item{cfg: config.Check{Name: h.Name, Group: "Machines"}, kind: "host", every: selfEvery, ask: func(context.Context) result {
			s := h.Get()
			return result{ok: s.Up, err: s.Error, cert: noCert}
		}})
		if v := c.Alerts.Temp; v != nil && *v > 0 {
			r.add(&item{cfg: config.Check{Name: h.Name + " temperature", Group: "Machines"}, kind: "temperature", every: selfEvery, ask: func(context.Context) result {
				return result{ok: !h.TooHot(*v), unknown: !h.Get().Up, err: fmt.Sprintf("over %.0f °C", *v), cert: noCert}
			}})
		}
		if v := c.Alerts.Memory; v != nil && *v > 0 {
			r.add(&item{cfg: config.Check{Name: h.Name + " memory", Group: "Machines"}, kind: "memory", every: selfEvery, ask: func(context.Context) result {
				return result{ok: !h.TooFull(*v), unknown: !h.Get().Up, err: fmt.Sprintf("over %.0f %%", *v), cert: noCert}
			}})
		}
	}
	for _, o := range own {
		r.add(&item{cfg: config.Check{Name: o.Name, Group: "Machines"}, kind: o.Kind, every: selfEvery, ask: func(context.Context) result {
			ok, known, why := o.Ask()
			return result{ok: ok, unknown: !known, err: why, cert: noCert}
		}})
	}
	r.load()
	return r
}

func (r *Runner) add(it *item) {
	it.key, it.cert = "check."+it.cfg.Name, noCert
	it.kick = make(chan struct{}, 1)
	r.items = append(r.items, it)
}

func container(hosts []*collect.Host, name string) result {
	r := result{cert: noCert, unknown: true}
	for _, h := range hosts {
		c, found, known := h.Container(name)
		if !known {
			continue
		}
		r.unknown = false
		if found {
			r.ok = c.Up()
			if !r.ok {
				r.err = c.State
				if c.State == "running" {
					r.err = c.Health
				}
			}
			return r
		}
	}
	r.err = "no such container"
	return r
}

// AddDisk is called when a machine shows a disk not seen before.
func (r *Runner) addDisk(ctx context.Context, h *collect.Host, mount string, limit float64) {
	name := h.Name + " " + mount
	r.mu.Lock()
	for _, it := range r.items {
		if it.cfg.Name == name {
			r.mu.Unlock()
			return
		}
	}
	it := &item{cfg: config.Check{Name: name, Group: "Machines"}, kind: "disk", every: selfEvery, ask: func(context.Context) result {
		s := h.Get()
		if s.Up && s.Now != nil {
			for _, d := range s.Now.Disks {
				if d.Mount == mount {
					return result{ok: d.Pct < limit, err: fmt.Sprintf("%.0f %% full", d.Pct), cert: noCert}
				}
			}
		}
		return result{unknown: true, cert: noCert}
	}}
	r.add(it)
	if rec, ok := r.gone[name]; ok {
		it.rec = rec
		delete(r.gone, name)
	}
	r.mu.Unlock()
	go r.run(ctx, it, 0)
}

// Run looks at everything until ctx ends.
func (r *Runner) Run(ctx context.Context, hosts []*collect.Host, diskLimit float64) {
	r.mu.Lock()
	items := append([]*item(nil), r.items...)
	r.mu.Unlock()
	for i, it := range items {
		go r.run(ctx, it, time.Duration(i%50)*200*time.Millisecond)
	}
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	for {
		if diskLimit > 0 {
			for _, h := range hosts {
				if s := h.Get(); s.Now != nil {
					for _, d := range s.Now.Disks {
						r.addDisk(ctx, h, d.Mount, diskLimit)
					}
				}
			}
		}
		select {
		case <-ctx.Done():
			r.Save()
			return
		case <-t.C:
			r.Save()
		}
	}
}

func (r *Runner) run(ctx context.Context, it *item, wait time.Duration) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-it.kick:
		case <-time.After(wait):
		}
		var res result
		if it.kind == "push" {
			res = r.pushed(it)
		} else {
			r.slots <- struct{}{}
			res = it.ask(ctx)
			<-r.slots
		}
		if ctx.Err() != nil {
			return
		}
		wait = r.take(it, res)
	}
}

func (r *Runner) pushed(it *item) result {
	r.mu.Lock()
	defer r.mu.Unlock()
	if it.rec.Push.IsZero() {
		it.rec.Push = r.now()
	}
	res := result{cert: noCert, ok: !it.rec.Bad && r.now().Sub(it.rec.Push) <= time.Duration(it.cfg.Every)}
	if !res.ok {
		res.err = "no report in time"
		if it.rec.Bad {
			res.err = "reported a failure"
		}
	}
	return res
}

// take enters an answer and says when to ask again.
func (r *Runner) take(it *item, res result) time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	if res.unknown {
		it.rec.Last = time.Time{}
		return it.every
	}
	it.err, it.cert = res.err, res.cert
	next := it.every
	if res.ok {
		it.fails, it.err, it.ms = 0, "", res.ms
	} else {
		it.fails++
		if it.fails <= it.retry && (it.rec.Up || !it.rec.Known) {
			// not believed yet; what else has stopped is asked right away,
			// so that one message can name it all
			r.kickAll(it, now)
			return min(next, retryAfter)
		}
		next = min(next, downEvery)
	}
	if !it.rec.Known || it.rec.Up != res.ok {
		if it.rec.Known || !res.ok {
			log.Printf("%s: %s", it.cfg.Name, map[bool]string{true: "up", false: "down: " + res.err}[res.ok])
		}
		if !res.ok {
			r.kickAll(it, now)
		}
		it.rec.Known, it.rec.Up, it.rec.Since = true, res.ok, now
	}
	if gone := now.Sub(it.rec.Last); !it.rec.Last.IsZero() && gone > 0 {
		sec := min(gone, 2*it.every+time.Minute).Seconds() // steady itself was off: not known
		it.rec.Hours = count(it.rec.Hours, now.Unix()/3600, hours, res.ok, sec)
		it.rec.Days = count(it.rec.Days, now.Unix()/86400, days, res.ok, sec)
	}
	it.rec.Last = now
	if res.ok && res.ms > 0 {
		if err := r.store.Add(it.key, store.Light, now, res.ms); err != nil {
			log.Printf("store: %v", err)
		}
	}
	return next
}

func (r *Runner) kickAll(but *item, now time.Time) {
	if now.Sub(r.kicked) < kickEvery {
		return
	}
	r.kicked = now
	for _, it := range r.items {
		if it != but {
			select {
			case it.kick <- struct{}{}:
			default:
			}
		}
	}
}

func count(s []Slot, t int64, keep int, up bool, sec float64) []Slot {
	if len(s) == 0 || s[len(s)-1].T != t {
		s = append(s, Slot{T: t})
	}
	if up {
		s[len(s)-1].Up += sec
	} else {
		s[len(s)-1].Down += sec
	}
	if len(s) > keep {
		s = append(s[:0], s[len(s)-keep:]...)
	}
	return s
}

func share(s []Slot, from int64) float64 {
	var up, all float64
	for _, x := range s {
		if x.T >= from {
			up += x.Up
			all += x.Up + x.Down
		}
	}
	if all == 0 {
		return -1
	}
	return up / all
}

// Push takes a report for a push check; false: there is no such token.
func (r *Runner) Push(token string, ok bool) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, it := range r.items {
		if it.cfg.Push != "" && it.cfg.Push == token {
			it.rec.Push, it.rec.Bad = r.now(), !ok
			select {
			case it.kick <- struct{}{}:
			default:
			}
			return true
		}
	}
	return false
}

// Refresh asks the named checks (all without names) at once.
func (r *Runner) Refresh(names ...string) {
	want := map[string]bool{}
	for _, n := range names {
		want[n] = true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, it := range r.items {
		if len(names) == 0 || want[it.cfg.Name] {
			select {
			case it.kick <- struct{}{}:
			default:
			}
		}
	}
}

// Ask asks one check now, past the schedule.
func (r *Runner) Ask(ctx context.Context, name string) bool {
	r.mu.Lock()
	var it *item
	for _, x := range r.items {
		if x.cfg.Name == name {
			it = x
		}
	}
	r.mu.Unlock()
	if it == nil {
		return true
	}
	if it.kind == "push" {
		return r.pushed(it).ok
	}
	return it.ask(ctx).ok
}

// List returns every check in the order of the config.
func (r *Runner) List() []Status {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	out := make([]Status, 0, len(r.items))
	for _, it := range r.items {
		k := it.cfg
		s := Status{Name: k.Name, Group: k.Group, Kind: it.kind, Action: k.Action, Known: it.rec.Known, Up: it.rec.Up, Ms: it.ms, Error: it.err,
			Uptime1: share(it.rec.Hours, now.Unix()/3600-23), Uptime30: share(it.rec.Days, now.Unix()/86400-29),
			Days: append([]Slot{}, it.rec.Days...)}
		if it.rec.Known {
			s.Since = it.rec.Since.UnixMilli()
		}
		if !it.rec.Last.IsZero() {
			s.Last = it.rec.Last.UnixMilli()
		}
		if it.kind == "push" && !it.rec.Push.IsZero() {
			s.Last = it.rec.Push.UnixMilli()
		}
		switch it.kind {
		case "http":
			s.Target, s.URL = k.HTTP, k.HTTP
			if u, err := url.Parse(k.HTTP); err == nil && it.cert != noCert {
				s.Host = u.Hostname()
				c := it.cert
				s.Cert = &c
			}
		case "tcp":
			s.Target = k.TCP
		case "dns":
			s.Target = k.DNS
			if k.Server != "" {
				s.Target += " @ " + k.Server
			}
		case "container":
			s.Target = k.Container
		}
		out = append(out, s)
	}
	// the machines' own disks turn up in any order
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		return a.Kind == "disk" && b.Kind == "disk" && a.Name < b.Name
	})
	return out
}

// History is the response time of a check.
func (r *Runner) History(name string, from, to time.Time, n int) ([]store.Point, error) {
	return r.store.Range("check."+name, store.Light, from, to, n)
}

func (r *Runner) load() {
	b, err := os.ReadFile(r.file)
	if err != nil {
		return
	}
	var m map[string]record
	if err := json.Unmarshal(b, &m); err != nil {
		log.Printf("%s: %v", r.file, err)
		return
	}
	for _, it := range r.items {
		if rec, ok := m[it.cfg.Name]; ok {
			it.rec = rec
			delete(m, it.cfg.Name)
		}
	}
	for n, rec := range m {
		if r.now().Sub(rec.Last) < days*24*time.Hour {
			r.gone[n] = rec
		}
	}
}

// Save writes the memory of the checks to the disk.
func (r *Runner) Save() {
	r.mu.Lock()
	m := map[string]record{}
	for n, rec := range r.gone {
		m[n] = rec
	}
	for _, it := range r.items {
		m[it.cfg.Name] = it.rec
	}
	b, err := json.Marshal(m)
	r.mu.Unlock()
	if err == nil {
		err = WriteFile(r.file, b)
	}
	if err != nil {
		log.Printf("state: %v", err)
	}
}

// WriteFile replaces a file in one step.
func WriteFile(path string, b []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
