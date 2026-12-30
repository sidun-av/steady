// Package proxmox reads the virtual machines and containers of a Proxmox VE
// server, or of a whole cluster, with a token that may only read.
package proxmox

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sidun-av/steady/internal/config"
	"github.com/sidun-av/steady/internal/store"
)

const (
	every       = 15 * time.Second // Proxmox itself looks every 10 s
	slowEvery   = 30 * time.Second // for what is new
	configEvery = 10 * time.Minute // for what is known
	backupEvery = 5 * time.Minute
	stale       = 2 * time.Minute
	tasksRead   = 100             // the newest backup tasks of a node
	lockedFor   = 12 * time.Hour  // a longer lock is one that was left behind
	booting     = 5 * time.Minute // guests start one after the other
)

// Guest is a virtual machine or a container.
type Guest struct {
	ID        int     `json:"id"`
	Name      string  `json:"name"`
	Kind      string  `json:"kind"` // VM or LXC
	Node      string  `json:"node"`
	State     string  `json:"state"`     // running, stopped, paused, unknown
	Boots     *bool   `json:"boots"`     // it starts with the machine; nil: not read yet
	CPU       float64 `json:"cpu"`       // % of its own processors
	Mem       float64 `json:"mem"`       // bytes
	MemTotal  float64 `json:"memTotal"`  //
	Disk      float64 `json:"disk"`      // bytes; 0: not known, as with every VM
	DiskTotal float64 `json:"diskTotal"` //
	Boot      int64   `json:"boot"`      // unix s; 0: it does not run
	Backup    *Backup `json:"backup"`    // the last one; nil: none is known

	lock    string
	ha      string // what high availability wants of it; empty: nothing
	nodeOff bool
	young   bool // its node has only just started
}

// Up says whether the guest runs.
func (g Guest) Up() bool { return g.State == "running" }

// Backup is how the last backup of a guest went.
type Backup struct {
	At    int64  `json:"at"` // unix ms, the end of the task
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

// State is everything the page shows.
type State struct {
	Name   string  `json:"name"`
	Up     bool    `json:"up"`
	Error  string  `json:"error,omitempty"`
	Guests []Guest `json:"guests"`
}

// Server is one Proxmox server or cluster.
type Server struct {
	Name   string
	cfg    config.Proxmox
	client *http.Client
	store  *store.Store
	now    func() time.Time

	mu       sync.Mutex
	guests   []Guest  // sorted by number
	nodes    []string // those that answer
	lastOK   time.Time
	started  time.Time
	err      error
	boots    map[int]boots
	mute     map[int]bool // whose settings cannot be read: said once
	locked   map[int]time.Time
	last     map[int]Backup
	jobs     map[string]Backup // node → its last job, when that failed before the first guest
	partial  bool              // some node did not tell
	backupAt time.Time         // when all the nodes have told of their backups
	logs     map[string]map[int]Backup
	silent   bool // the backups cannot be read: said once
}

type boots struct {
	yes bool
	at  time.Time
}

// New prepares a server; Run does the work.
func New(c config.Proxmox, st *store.Store) *Server {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: c.Insecure} //nolint:gosec // asked for in the config
	return &Server{Name: c.Name, cfg: c, store: st, now: time.Now, started: time.Now(),
		client: &http.Client{Transport: tr, Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		boots:  map[int]boots{}, mute: map[int]bool{}, locked: map[int]time.Time{}, last: map[int]Backup{}, jobs: map[string]Backup{}, logs: map[string]map[int]Backup{}}
}

// Run reads the server until ctx ends.
func (s *Server) Run(ctx context.Context) {
	go func() { // the settings and the backups take many requests: they must not hold up the rest
		for wait := time.Second; ctx.Err() == nil; wait = slowEvery {
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
			s.readBoots(ctx)
			err := s.readBackups(ctx)
			if err != nil && ctx.Err() == nil && !s.silent {
				log.Printf("%s: backups: %v", s.Name, err)
			}
			s.silent = err != nil
		}
	}()
	for ctx.Err() == nil {
		s.read(ctx)
		select {
		case <-ctx.Done():
		case <-time.After(every):
		}
	}
}

var errRights = errors.New("the token sees no machines: it needs the role PVEAuditor on /")

func (s *Server) get(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(s.cfg.URL, "/")+"/api2/json"+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "PVEAPIToken="+s.cfg.Token)
	res, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized:
		return errors.New("the token is refused")
	case http.StatusForbidden:
		return errors.New("the token may not read this: it needs the role PVEAuditor on /")
	default:
		return fmt.Errorf("status %d", res.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(res.Body, 32<<20)).Decode(&struct {
		Data any `json:"data"`
	}{out})
}

type resource struct {
	Type     string  `json:"type"`
	Node     string  `json:"node"`
	ID       int     `json:"vmid"`
	Name     string  `json:"name"`
	Status   string  `json:"status"`
	Lock     string  `json:"lock"`
	HA       string  `json:"hastate"`
	CPU      float64 `json:"cpu"` // 0…1
	Mem      float64 `json:"mem"`
	MaxMem   float64 `json:"maxmem"`
	Disk     float64 `json:"disk"`
	MaxDisk  float64 `json:"maxdisk"`
	Uptime   float64 `json:"uptime"`
	Template int     `json:"template"`
}

func (s *Server) read(ctx context.Context) {
	guests, nodes, err := s.resources(ctx)
	if ctx.Err() != nil {
		return
	}
	now := s.now()
	s.mu.Lock()
	if (err == nil) != (s.err == nil) {
		if err != nil {
			log.Printf("%s: %v", s.Name, err)
		} else {
			log.Printf("%s: answers again", s.Name)
		}
	}
	s.err = err
	if err != nil {
		s.mu.Unlock()
		return
	}
	s.guests, s.nodes, s.lastOK = guests, nodes, now
	s.mu.Unlock()
	for _, g := range guests {
		if !g.Up() {
			continue
		}
		for k, v := range map[string]float64{"cpu": g.CPU, "mem": g.Mem} {
			if err := s.store.Add(s.key(g.ID, k), store.Light, now, v); err != nil {
				log.Printf("store: %v", err)
			}
		}
	}
}

func (s *Server) resources(ctx context.Context) ([]Guest, []string, error) {
	var l []resource
	if err := s.get(ctx, "/cluster/resources", &l); err != nil {
		return nil, nil, err
	}
	var guests []Guest
	var nodes []string
	off, young := map[string]bool{}, map[string]bool{}
	for _, x := range l {
		switch x.Type {
		case "node":
			if x.Status == "online" {
				nodes = append(nodes, x.Node)
			}
			off[x.Node] = x.Status == "offline" // the third is unknown
			young[x.Node] = x.Uptime > 0 && x.Uptime < booting.Seconds()
		case "qemu", "lxc":
			if x.Template != 0 {
				continue
			}
			g := Guest{ID: x.ID, Name: x.Name, Kind: "VM", Node: x.Node, State: x.Status, CPU: 100 * x.CPU, Mem: x.Mem, MemTotal: x.MaxMem, DiskTotal: x.MaxDisk, lock: x.Lock, ha: x.HA}
			if x.Type == "lxc" {
				g.Kind, g.Disk = "LXC", x.Disk
			}
			if g.Name == "" {
				g.Name = fmt.Sprintf("%s %d", g.Kind, g.ID)
			}
			if x.Uptime > 0 && g.Up() {
				g.Boot = s.now().Unix() - int64(x.Uptime)
			}
			guests = append(guests, g)
		}
	}
	for i, g := range guests {
		guests[i].nodeOff, guests[i].young = off[g.Node], young[g.Node]
	}
	if len(guests) == 0 { // none there, or none to be seen?
		var may map[string]map[string]int
		if err := s.get(ctx, "/access/permissions", &may); err != nil {
			return nil, nil, err
		}
		if !slices.ContainsFunc(slices.Collect(maps.Values(may)), func(m map[string]int) bool { return m["VM.Audit"] != 0 }) {
			return nil, nil, errRights
		}
	}
	sort.Slice(guests, func(i, j int) bool { return guests[i].ID < guests[j].ID })
	return guests, nodes, nil
}

// readBoots asks which guests start with the machine.
func (s *Server) readBoots(ctx context.Context) {
	s.mu.Lock()
	guests := s.guests
	s.mu.Unlock()
	for _, g := range guests {
		s.mu.Lock()
		b, known := s.boots[g.ID]
		s.mu.Unlock()
		// one that is stopped is looked at again soon: maybe on purpose, for good
		if g.State == "unknown" || known && g.Up() && s.now().Sub(b.at) < configEvery { // unknown: its node is off
			continue
		}
		var c map[string]any
		kind := map[string]string{"VM": "qemu", "LXC": "lxc"}[g.Kind]
		if err := s.get(ctx, fmt.Sprintf("/nodes/%s/%s/%d/config", url.PathEscape(g.Node), kind, g.ID), &c); err != nil {
			if ctx.Err() == nil && !known && !s.mute[g.ID] {
				s.mute[g.ID] = true
				log.Printf("%s: %s: %v", s.Name, g.Name, err)
			}
			continue
		}
		v := fmt.Sprint(c["onboot"])
		s.mu.Lock()
		s.boots[g.ID] = boots{yes: v == "1" || v == "true", at: s.now()}
		s.mu.Unlock()
	}
}

type task struct {
	UPID   string `json:"upid"`
	ID     string `json:"id"` // of the guest; empty for a job over several
	End    int64  `json:"endtime"`
	Status string `json:"status"`
}

// readBackups finds the last backup of every guest in the tasks of the nodes.
// What was known stays: Proxmox lists only the newest tasks, and a node that is
// off or silent tells nothing.
func (s *Server) readBackups(ctx context.Context) error {
	s.mu.Lock()
	nodes, guests, at := s.nodes, s.guests, s.backupAt
	last, jobs := map[int]Backup{}, maps.Clone(s.jobs)
	for _, g := range guests {
		if b, ok := s.last[g.ID]; ok {
			last[g.ID] = b
		}
	}
	s.mu.Unlock()
	if len(nodes) == 0 || s.now().Sub(at) < backupEvery {
		return nil
	}
	seen := map[string]bool{}
	var failure error
	silent := 0
	for _, n := range nodes {
		if err := s.nodeBackups(ctx, n, guests, last, jobs, seen); err != nil {
			failure = fmt.Errorf("%s: %w", n, err)
			silent++
		}
	}
	if silent == len(nodes) || ctx.Err() != nil {
		return failure
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.last, s.jobs, s.partial, s.backupAt = last, jobs, silent > 0, s.now()
	if silent == 0 {
		maps.DeleteFunc(s.logs, func(k string, _ map[int]Backup) bool { return !seen[k] })
	}
	return failure
}

func (s *Server) nodeBackups(ctx context.Context, node string, guests []Guest, last map[int]Backup, jobs map[string]Backup, seen map[string]bool) error {
	var tasks []task
	if err := s.get(ctx, fmt.Sprintf("/nodes/%s/tasks?typefilter=vzdump&limit=%d", url.PathEscape(node), tasksRead), &tasks); err != nil {
		return err
	}
	sort.Slice(tasks, func(i, j int) bool { return tasks[i].End > tasks[j].End })
	job, told := Backup{}, false // the newest job over several guests
	for _, t := range tasks {
		if t.End == 0 { // still running
			continue
		}
		if !slices.ContainsFunc(guests, func(g Guest) bool { return last[g.ID].At < t.End*1000 }) {
			break // everything older is told already
		}
		res, err := s.outcome(ctx, node, t)
		if err != nil {
			return err
		}
		seen[t.UPID] = true
		for id, b := range res {
			if b.At > last[id].At {
				last[id] = b
			}
		}
		if t.ID == "" && !told {
			told = true
			if len(res) == 0 && t.failed() { // it did not get as far as the first guest
				job = Backup{At: t.End * 1000, Error: t.Status}
			}
		}
	}
	if job.At > 0 {
		jobs[node] = job
	} else {
		delete(jobs, node)
	}
	return nil
}

func (t task) failed() bool { return t.Status != "OK" && !strings.HasPrefix(t.Status, "WARNINGS") }

var (
	begun  = regexp.MustCompile(`Starting Backup of VM (\d+) `)
	done   = regexp.MustCompile(`Finished Backup of VM (\d+) `)
	failed = regexp.MustCompile(`ERROR: Backup of VM (\d+) failed - (.*)`)
)

// outcome says how a task went for each of its guests. A task that has ended
// does not change: its log is read once.
func (s *Server) outcome(ctx context.Context, node string, t task) (map[int]Backup, error) {
	if id, err := strconv.Atoi(t.ID); err == nil && t.Status == "OK" {
		return map[int]Backup{id: {At: t.End * 1000, OK: true}}, nil
	}
	s.mu.Lock()
	out, known := s.logs[t.UPID]
	s.mu.Unlock()
	if known {
		return out, nil
	}
	var lines []struct {
		T string `json:"t"`
	}
	if err := s.get(ctx, fmt.Sprintf("/nodes/%s/tasks/%s/log?limit=50000", url.PathEscape(node), url.PathEscape(t.UPID)), &lines); err != nil {
		return nil, err
	}
	out = map[int]Backup{}
	for _, l := range lines {
		if m := begun.FindStringSubmatch(l.T); m != nil {
			id, _ := strconv.Atoi(m[1])
			out[id] = Backup{At: t.End * 1000, Error: t.Status} // until the log says how it went
		} else if m := done.FindStringSubmatch(l.T); m != nil {
			id, _ := strconv.Atoi(m[1])
			out[id] = Backup{At: t.End * 1000, OK: true}
		} else if m := failed.FindStringSubmatch(l.T); m != nil {
			id, _ := strconv.Atoi(m[1])
			out[id] = Backup{At: t.End * 1000, Error: strings.TrimSpace(m[2])}
		}
	}
	if id, err := strconv.Atoi(t.ID); err == nil && len(out) == 0 && t.failed() {
		out[id] = Backup{At: t.End * 1000, Error: t.Status}
	}
	s.mu.Lock()
	s.logs[t.UPID] = out
	s.mu.Unlock()
	return out, nil
}

// Get returns the state. The guests are those of the last answer.
func (s *Server) Get() State {
	s.mu.Lock()
	defer s.mu.Unlock()
	from := s.lastOK
	if from.IsZero() {
		from = s.started
	}
	out := State{Name: s.Name, Up: s.now().Sub(from) < time.Minute, Guests: make([]Guest, len(s.guests))}
	if s.err != nil {
		out.Error = s.err.Error()
		var ue *url.Error // its text has the address
		if errors.As(s.err, &ue) {
			out.Error = ue.Err.Error()
		}
	}
	for i, g := range s.guests {
		if b, ok := s.boots[g.ID]; ok {
			g.Boots = &b.yes
		}
		if b, ok := s.last[g.ID]; ok {
			g.Backup = &b
		}
		out.Guests[i] = g
	}
	return out
}

// Known says whether the server has answered at all, and lately.
func (s *Server) Known() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.lastOK.IsZero() && s.now().Sub(s.lastOK) < stale
}

// Check says whether the server itself answers.
func (s *Server) Check() (ok, known bool, why string) {
	st := s.Get()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lastOK.IsZero() && st.Up { // not asked yet
		return false, false, ""
	}
	return st.Up, true, st.Error
}

// Ask says whether a guest runs. known is false where nobody can tell, or where
// it is stopped for a moment; gone: there is no such guest any more.
func (s *Server) Ask(id int) (ok, known, gone bool, why string) {
	if !s.Known() {
		return false, false, false, ""
	}
	st := s.Get()
	i := slices.IndexFunc(st.Guests, func(g Guest) bool { return g.ID == id })
	if i < 0 {
		return false, false, true, ""
	}
	g := st.Guests[i]
	busy := s.Busy(g)
	switch {
	case g.Up():
		return true, true, false, ""
	case g.nodeOff:
		return false, true, false, g.Node + " is off"
	case busy, g.young, g.State == "unknown", g.Boots == nil && !s.MayBeOff(g):
		return false, false, false, ""
	}
	return false, true, false, g.State
}

// MayBeOff says that nobody has to hear of this guest when it is off: it does
// not start with the machine, or the config says so. High availability starts
// its guests whatever their own setting is.
func (s *Server) MayBeOff(g Guest) bool {
	if slices.Contains(s.cfg.Optional, strconv.Itoa(g.ID)) || slices.Contains(s.cfg.Optional, g.Name) {
		return true
	}
	switch g.ha {
	case "", "ignored", "unmanaged":
		return g.Boots != nil && !*g.Boots
	case "stopped", "disabled", "request_stop":
		return true
	}
	return false
}

// Busy says that Proxmox itself works on the guest and may have stopped it for
// that: a backup, a snapshot, a move to another node.
func (s *Server) Busy(g Guest) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !slices.Contains([]string{"backup", "snapshot", "snapshot-delete", "rollback", "migrate", "clone", "create", "disk"}, g.lock) {
		delete(s.locked, g.ID)
		return false
	}
	if s.locked[g.ID].IsZero() {
		s.locked[g.ID] = s.now()
	}
	return s.now().Sub(s.locked[g.ID]) < lockedFor
}

// Backups says whether the last backup of every guest is a good one: a failed
// one counts until there is a better. known is false as long as nothing is
// known of any, or not of all.
func (s *Server) Backups() (ok, known bool, why string) {
	st := s.Get()
	s.mu.Lock()
	fresh := !s.backupAt.IsZero() && s.now().Sub(s.backupAt) < 6*backupEvery
	jobs, partial := maps.Clone(s.jobs), s.partial
	s.mu.Unlock()
	if !fresh || !st.Up {
		return false, false, ""
	}
	var bad []string
	for _, n := range slices.Sorted(maps.Keys(jobs)) {
		known, bad, why = true, append(bad, n), jobs[n].Error
	}
	for _, g := range st.Guests {
		if g.Backup == nil {
			continue
		}
		known = true
		if !g.Backup.OK {
			bad = append(bad, g.Name)
			why = g.Backup.Error
		}
	}
	switch len(bad) {
	case 0:
		return !partial, known && !partial, ""
	case 1:
		return false, true, bad[0] + ": " + why
	}
	return false, true, strings.Join(bad, ", ")
}

func (s *Server) key(id int, k string) string { return fmt.Sprintf("pve.%s.%d.%s", s.Name, id, k) }

// History is one of the series of a guest: cpu (%) or mem (bytes).
func (s *Server) History(id int, k string, from, to time.Time, n int) ([]store.Point, error) {
	return s.store.Range(s.key(id, k), store.Light, from, to, n)
}
