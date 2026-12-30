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
	"strings"
	"sync"
	"time"

	"github.com/sidun-av/steady/internal/collect"
	"github.com/sidun-av/steady/internal/config"
	"github.com/sidun-av/steady/internal/proxmox"
	"github.com/sidun-av/steady/internal/store"
)

const (
	retryAfter = 20 * time.Second // from a failure to the next try
	downEvery  = 30 * time.Second // a service that is down is asked this often
	selfEvery  = 10 * time.Second // machines, disks, containers: no request needed
	kickEvery  = time.Minute
	days       = 90
	forget     = 7 * 24 * time.Hour // a disk gone for so long was taken out on purpose
	settled    = 24 * time.Hour     // a disk seen so long belongs to the machine: it is missed when it is gone
	grace      = 5 * time.Minute    // after a start: the reports of the meantime were not heard
	hours      = 25
)

// What the alerts tell apart by the text of an error.
const (
	Reported = "reported a failure"
	Full     = "full"
	ReadOnly = "can only be read"
	Mbit     = "Mbit/s"
)

const notMounted = "not mounted"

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
	Since time.Time `json:"since"`         // of the present state
	Last  time.Time `json:"last"`          // look
	Push  time.Time `json:"push"`          // last report of a push check; at first: when it was added
	Bad   bool      `json:"bad,omitempty"` // of version 0.2: the last report said "down"
	Bads  int       `json:"bads"`          // so many reports in a row said "down"
	Why   string    `json:"why,omitempty"` // what the last of them said
	Disk  *mount    `json:"disk,omitempty"`
	Guest *guest    `json:"guest,omitempty"`
	May   bool      `json:"may,omitempty"` // the guest may be off
	Hours []Slot    `json:"hours"`
	Days  []Slot    `json:"days"`
}

// mount is the disk a check watches, remembered to notice that it is gone.
type mount struct {
	Host     string    `json:"host"`
	Path     string    `json:"path"`
	First    time.Time `json:"first"`
	Writable bool      `json:"writable"`
	Forgot   bool      `json:"forgot,omitempty"`
}

// guest is the machine of a Proxmox server that a check watches.
type guest struct {
	Server string `json:"server"`
	ID     int    `json:"id"`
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
	away  bool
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
	Optional bool    `json:"optional,omitempty"` // it may be off
	Away     bool    `json:"-"`                  // it belongs to a machine that is off
	Since    int64   `json:"since"`
	Last     int64   `json:"last"`
	Ms       float64 `json:"ms"`
	Error    string  `json:"error,omitempty"`
	Cert     *int    `json:"cert,omitempty"`
	Uptime1  float64 `json:"uptime1"`  // of the last 24 hours, 0…1; -1 unknown
	Uptime30 float64 `json:"uptime30"` // of the last 30 days
	Days     []Slot  `json:"days"`
}

// Off says that it does not answer and that this is all right.
func (s Status) Off() bool { return s.Away || s.Optional && s.Known && !s.Up }

// Runner runs all the checks.
type Runner struct {
	mu     sync.Mutex
	items  []*item
	store  *store.Store
	file   string
	now    func() time.Time
	began  time.Time
	kicked time.Time
	slots  chan struct{}
	pve    []*proxmox.Server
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
			it.every = selfEvery
		default:
			it.ask = func(ctx context.Context) result { return ask(ctx, k) }
		}
		r.add(it)
	}
	for _, h := range hosts {
		r.add(&item{cfg: config.Check{Name: h.Name, Group: "Machines", Optional: h.Get().Optional}, kind: "host", every: selfEvery, ask: func(context.Context) result {
			s := h.Get()
			return result{ok: s.Up, unknown: s.Up && s.Now == nil, err: s.Error, cert: noCert}
		}})
		if v := c.Alerts.Temp; v != nil && *v > 0 {
			r.add(&item{cfg: config.Check{Name: h.Name + " temperature", Group: "Machines"}, kind: "temperature", every: selfEvery, ask: func(context.Context) result {
				hot, known := h.TooHot(*v)
				return result{ok: !hot, unknown: !known || !h.Get().Up, away: h.Get().Off(), err: fmt.Sprintf("over %.0f °C", *v), cert: noCert}
			}})
		}
		if v := c.Alerts.Memory; v != nil && *v > 0 {
			r.add(&item{cfg: config.Check{Name: h.Name + " memory", Group: "Machines"}, kind: "memory", every: selfEvery, ask: func(context.Context) result {
				full, known := h.TooFull(*v)
				return result{ok: !full, unknown: !known || !h.Get().Up, away: h.Get().Off(), err: fmt.Sprintf("over %.0f %%", *v), cert: noCert}
			}})
		}
	}
	for _, o := range own {
		r.add(&item{cfg: config.Check{Name: o.Name, Group: "Machines"}, kind: o.Kind, every: selfEvery, ask: func(context.Context) result {
			ok, known, why := o.Ask()
			return result{ok: ok, unknown: !known, err: why, cert: noCert}
		}})
	}
	r.began = r.now()
	r.load()
	if v := c.Alerts.Disk; v != nil && *v > 0 {
		r.expectDisks(hosts, *v)
	}
	return r
}

func (r *Runner) add(it *item) {
	it.key, it.cert = "check."+it.cfg.Name, noCert
	it.kick = make(chan struct{}, 1)
	r.items = append(r.items, it)
}

func container(hosts []*collect.Host, name string) result {
	r := result{cert: noCert}
	for _, h := range hosts {
		c, found, known := h.Container(name)
		if !known {
			r.unknown = r.unknown || h.HasDocker() // it may be there
			continue
		}
		if found {
			r.unknown, r.ok = false, c.Up()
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
func (r *Runner) addDisk(ctx context.Context, h *collect.Host, path string, limit float64) {
	name := h.Name + " " + path
	r.mu.Lock()
	for _, it := range r.items {
		if it.cfg.Name == name {
			r.mu.Unlock()
			return
		}
	}
	it := r.disk(h, path, limit)
	r.mu.Unlock()
	go r.run(ctx, it, 0)
}

// disk makes the check of a disk; the lock is held, or nothing runs yet.
func (r *Runner) disk(h *collect.Host, path string, limit float64) *item {
	name := h.Name + " " + path
	it := &item{cfg: config.Check{Name: name, Group: "Machines"}, kind: "disk", every: selfEvery, retry: 2}
	if rec, ok := r.gone[name]; ok {
		it.rec = rec
		delete(r.gone, name)
	}
	if it.rec.Disk == nil {
		it.rec.Disk = &mount{Host: h.Name, Path: path, First: r.now()}
	}
	wanted := h.WantsDisk(path)
	it.ask = func(context.Context) result {
		s := h.Get()
		if !s.Up || s.Now == nil {
			return result{unknown: true, away: s.Off(), cert: noCert}
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		m := *it.rec.Disk // a copy: Save may be writing the old one
		for _, d := range s.Now.Disks {
			if d.Mount != path {
				continue
			}
			if d.ReadOnly && m.Writable {
				return result{err: ReadOnly, cert: noCert}
			}
			m.Writable = !d.ReadOnly
			if m.Forgot {
				m.Forgot, m.First = false, r.now()
			}
			it.rec.Disk = &m
			return result{ok: d.Pct < limit, err: fmt.Sprintf("%.0f %% %s", d.Pct, Full), cert: noCert}
		}
		if !wanted && (m.Forgot || it.rec.Known && !it.rec.Up && it.err == notMounted && r.now().Sub(it.rec.Since) > forget) {
			m.Forgot = true
			it.rec.Disk = &m
			return result{unknown: true, away: true, cert: noCert}
		}
		return result{unknown: !wanted && r.now().Sub(m.First) < settled, err: notMounted, cert: noCert}
	}
	r.add(it)
	return it
}

// expectDisks makes the checks of the disks that must be there, so that one
// missing already at the start is noticed: those the config names, or those
// seen before.
func (r *Runner) expectDisks(hosts []*collect.Host, limit float64) {
	for _, h := range hosts {
		want := h.Disks()
		if len(want) == 0 {
			for _, rec := range r.gone {
				if rec.Disk != nil && rec.Disk.Host == h.Name {
					want = append(want, rec.Disk.Path)
				}
			}
			sort.Strings(want)
		}
		for _, path := range want {
			r.disk(h, path, limit)
		}
	}
}

// Guests adds the checks of Proxmox servers and of the guests seen before. It
// is called once, before Run.
func (r *Runner) Guests(servers []*proxmox.Server) {
	r.pve = servers
	for _, s := range servers {
		var ids []int
		for _, rec := range r.gone {
			if rec.Guest != nil && rec.Guest.Server == s.Name {
				ids = append(ids, rec.Guest.ID)
			}
		}
		sort.Ints(ids)
		for _, id := range ids {
			r.guest(s, id, "")
		}
	}
}

// guest makes the check of a guest, with what was remembered of it; without a
// name it keeps the one it had. The lock is held, or nothing runs yet.
func (r *Runner) guest(s *proxmox.Server, id int, name string) *item {
	it := &item{kind: "guest", every: selfEvery, retry: 2}
	for n, rec := range r.gone {
		if rec.Guest != nil && *rec.Guest == (guest{s.Name, id}) {
			it.rec = rec
			delete(r.gone, n)
			if name == "" {
				name = n
			}
			break
		}
	}
	it.rec.Guest = &guest{s.Name, id}
	it.cfg = config.Check{Name: r.free(name, s, id), Group: s.Name, Optional: it.rec.May}
	it.ask = func(context.Context) result {
		ok, known, gone, why := s.Ask(id)
		return result{ok: ok, unknown: !known, away: gone, err: why, cert: noCert}
	}
	r.add(it)
	return it
}

// free makes the name of a guest one that no other check has.
func (r *Runner) free(name string, s *proxmox.Server, id int) string {
	for _, x := range r.items {
		mine := x.rec.Guest != nil && *x.rec.Guest == (guest{s.Name, id})
		if x.cfg.Name == name && !mine && !x.deleted() {
			return fmt.Sprintf("%s (%s %d)", name, s.Name, id)
		}
	}
	return name
}

// deleted says that this was a guest that is there no more.
func (it *item) deleted() bool { return it.kind == "guest" && it.away }

// syncGuests follows the guests: new ones, new names, and whether they may be off.
func (r *Runner) syncGuests(ctx context.Context) {
	for _, s := range r.pve {
		if !s.Known() {
			continue
		}
		for _, g := range s.Get().Guests {
			r.mu.Lock()
			var it *item
			for _, x := range r.items {
				if x.rec.Guest != nil && *x.rec.Guest == (guest{s.Name, g.ID}) {
					it = x
				}
			}
			name := r.free(g.Name, s, g.ID)
			isNew := it == nil
			if isNew {
				it = r.guest(s, g.ID, name)
			} else if it.cfg.Name != name && !(it.rec.Known && !it.rec.Up) { // an alarm keeps its name
				it.cfg.Name = name
			}
			if may := s.MayBeOff(g); may || g.Boots != nil { // else it is not read yet: what was known holds
				it.cfg.Optional, it.rec.May = may, may
			}
			r.mu.Unlock()
			if isNew {
				go r.run(ctx, it, 0)
			}
		}
	}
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
		r.syncGuests(ctx)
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
		// between a failure and the second try nobody can hurry it: two tries
		// at one moment are one
		kick := it.kick
		if r.doubted(it) {
			kick = nil
		}
		select {
		case <-ctx.Done():
			return
		case <-kick:
		case <-time.After(wait):
		}
		if kick == nil {
			select {
			case <-it.kick:
			default:
			}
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
	every := time.Duration(it.cfg.Every)
	switch now := r.now(); {
	case it.rec.Bads > *it.cfg.Retries, it.rec.Bads > 0 && it.rec.Known && !it.rec.Up:
		res := result{cert: noCert, err: Reported}
		if it.rec.Why != "" {
			res.err += ": " + it.rec.Why
		}
		return res
	case now.Sub(it.rec.Push) > every:
		if now.Sub(r.began) <= min(every, grace) {
			return result{cert: noCert, unknown: true}
		}
		return result{cert: noCert, err: "no report in time"}
	}
	return result{cert: noCert, ok: true}
}

// doubted says that a check has failed, but not often enough to believe it.
func (r *Runner) doubted(it *item) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return it.kind != "push" && it.fails > 0 && it.fails <= it.retry && (it.rec.Up || !it.rec.Known)
}

// take enters an answer and says when to ask again.
func (r *Runner) take(it *item, res result) time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	if res.unknown {
		it.rec.Last = time.Time{}
		if it.away = res.away; it.away {
			it.rec.Known, it.fails, it.err = false, 0, ""
		}
		return it.every
	}
	it.err, it.cert, it.away = res.err, res.cert, false
	next := it.every
	if res.ok {
		it.fails, it.err, it.ms = 0, "", res.ms
	} else {
		it.fails++
		if it.kind != "push" && it.fails <= it.retry && (it.rec.Up || !it.rec.Known) { // a push check counts reports, not looks
			// not believed yet; what else has stopped is asked right away,
			// so that one message can name it all
			if !it.cfg.Optional {
				r.kickAll(it, now)
			}
			return min(next, retryAfter)
		}
		if !it.cfg.Optional {
			next = min(next, downEvery)
		}
	}
	if !it.rec.Known || it.rec.Up != res.ok {
		if it.rec.Known || !res.ok {
			log.Printf("%s: %s", it.cfg.Name, map[bool]string{true: "up", false: map[bool]string{true: "off: ", false: "down: "}[it.cfg.Optional] + res.err}[res.ok])
		}
		if !res.ok && !it.cfg.Optional {
			r.kickAll(it, now)
		}
		it.rec.Known, it.rec.Up, it.rec.Since = true, res.ok, now
	}
	if gone := now.Sub(it.rec.Last); !it.rec.Last.IsZero() && gone > 0 && (res.ok || !it.cfg.Optional) {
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

// Push takes a report for a push check; false: there is no such token. why is
// what the job says about a failure.
func (r *Runner) Push(token string, ok bool, why string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, it := range r.items {
		if it.cfg.Push != "" && it.cfg.Push == token {
			it.rec.Push, it.rec.Why = r.now(), ""
			if ok {
				it.rec.Bads = 0
			} else {
				it.rec.Bads++
				it.rec.Why = cut(strings.ToValidUTF8(strings.Join(strings.Fields(why), " "), ""))
			}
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
		if it.deleted() {
			continue
		}
		k := it.cfg
		s := Status{Name: k.Name, Group: k.Group, Kind: it.kind, Action: k.Action, Known: it.rec.Known, Up: it.rec.Up, Optional: k.Optional, Away: it.away, Ms: it.ms, Error: it.err,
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
		case "ping":
			s.Target = k.Ping
		case "dns":
			s.Target = k.DNS
			if k.Server != "" {
				s.Target += " @ " + k.Server
			}
		case "container":
			s.Target = k.Container
		case "guest":
			s.Target = fmt.Sprintf("%s/%d", it.rec.Guest.Server, it.rec.Guest.ID)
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
		if rec, ok := m[it.cfg.Name]; ok && rec.Guest == nil { // a guest may have had this name
			if rec.Bad && it.cfg.Retries != nil {
				rec.Bads = *it.cfg.Retries + 1
			}
			rec.Bad = false
			it.rec = rec
			delete(m, it.cfg.Name)
		}
	}
	for n, rec := range m {
		last := rec.Last // zero when nothing was known at the end
		if last.IsZero() {
			last = rec.Since
		}
		if rec.Disk != nil && last.Before(rec.Disk.First) {
			last = rec.Disk.First
		}
		if rec.Guest != nil || r.now().Sub(last) < days*24*time.Hour {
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
		if it.deleted() {
			continue
		}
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
