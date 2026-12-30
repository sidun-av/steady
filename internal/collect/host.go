package collect

import (
	"context"
	"log"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/sidun-av/steady/internal/config"
	"github.com/sidun-av/steady/internal/store"
)

const (
	every      = 5 * time.Second
	watched    = time.Second // while somebody looks at a live graph
	containers = 30 * time.Second
	recent     = 150 // samples kept in memory for the live graph
	hotFor     = 5 * time.Minute
)

// Host watches one machine.
type Host struct {
	Name string
	cfg  config.Host
	src  interface {
		read(context.Context) (*reading, error)
	}
	docker *docker
	store  *store.Store

	mu         sync.Mutex
	dev        string
	last       *Sample
	recent     []Sample
	lastOK     time.Time
	started    time.Time
	err        error
	list       []Container
	listErr    error
	listAt     time.Time
	watchUntil time.Time
	hotSince   time.Time
	fullSince  time.Time
	wake       chan struct{}
}

// NewHost prepares a machine; Run does the work.
func NewHost(c config.Host, st *store.Store) *Host {
	h := &Host{Name: c.Name, cfg: c, store: st, dev: c.Network, started: time.Now(), wake: make(chan struct{}, 1)}
	if c.NodeExporter != "" {
		h.src = &exporter{url: c.NodeExporter, client: &http.Client{Timeout: 4 * time.Second}}
	} else {
		h.src = newLocal()
	}
	if c.Docker != "" {
		h.docker = newDocker(c.Docker)
	}
	return h
}

// Run reads the machine until ctx ends.
func (h *Host) Run(ctx context.Context) {
	if h.docker != nil {
		go h.runDocker(ctx)
	}
	var prev *reading
	for ctx.Err() == nil {
		r, err := h.src.read(ctx)
		h.mu.Lock()
		if err != nil {
			if h.err == nil {
				log.Printf("%s: %v", h.Name, err)
			}
			h.err = err
		} else {
			if _, there := r.net[h.dev]; !there && h.cfg.Network == "" { // at first, or a cable instead of Wi-Fi
				h.dev = busiest(r.net)
			}
			s := sample(r, prev, h.dev, h.cfg.Disks)
			prev = r
			if h.err != nil {
				log.Printf("%s: answers again", h.Name)
			}
			h.err, h.lastOK, h.last = nil, r.at, &s
			h.recent = append(h.recent, s)
			if n := len(h.recent) - recent; n > 0 {
				h.recent = append(h.recent[:0], h.recent[n:]...)
			}
		}
		wait := every
		if time.Now().Before(h.watchUntil) {
			wait = watched
		}
		last := h.last
		h.mu.Unlock()
		if err == nil {
			h.record(r.at, *last)
		}
		select {
		case <-ctx.Done():
		case <-h.wake:
		case <-time.After(wait):
		}
	}
}

func (h *Host) key(k string) string { return "host." + h.Name + "." + k }

func (h *Host) add(k string, tiers []store.Tier, at time.Time, v float64) {
	if err := h.store.Add(k, tiers, at, v); err != nil {
		log.Printf("store: %v", err)
	}
}

func (h *Host) record(at time.Time, s Sample) {
	for k, v := range map[string]*float64{"cpu": s.CPU, "temp": s.Temp, "nvme": s.NVMe, "rx": s.Rx, "tx": s.Tx} {
		if v != nil {
			h.add(h.key(k), store.Fine, at, *v)
		}
	}
	h.add(h.key("mem"), store.Fine, at, s.Mem())
	for _, d := range s.Disks {
		h.add(h.key("disk."+d.Mount), store.Light, at, d.Pct)
	}
}

func (h *Host) runDocker(ctx context.Context) {
	for ctx.Err() == nil {
		l, err := h.docker.list(ctx)
		now := time.Now()
		h.mu.Lock()
		if (err == nil) != (h.listErr == nil) {
			if err != nil {
				log.Printf("%s: docker: %v", h.Name, err)
			} else {
				log.Printf("%s: docker answers again", h.Name)
			}
		}
		h.listErr = err
		first := h.listAt.IsZero()
		if err == nil {
			h.list, h.listAt = l, now
		}
		h.mu.Unlock()
		for _, c := range l {
			if c.Known {
				h.add(h.key("ct."+c.Name+".cpu"), store.Light, now, c.CPU)
				h.add(h.key("ct."+c.Name+".mem"), store.Light, now, c.Mem)
			}
		}
		wait := containers
		if first {
			wait = 5 * time.Second // the CPU share needs two readings
		}
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
	}
}

// State is what is known about the machine now.
type State struct {
	Name       string      `json:"name"`
	Up         bool        `json:"up"`
	Optional   bool        `json:"optional,omitempty"` // it may be off
	Error      string      `json:"error,omitempty"`
	Now        *Sample     `json:"now"`
	Docker     bool        `json:"docker"`
	DockerUp   bool        `json:"dockerUp"`
	Containers []Container `json:"containers"`
}

// Off says that the machine does not answer and that this is all right.
func (s State) Off() bool { return s.Optional && !s.Up }

// Get returns the state. A minute of silence is needed to call the machine
// down.
func (h *Host) Get() State {
	h.mu.Lock()
	defer h.mu.Unlock()
	from := h.lastOK
	if from.IsZero() {
		from = h.started
	}
	s := State{Name: h.Name, Optional: h.cfg.Optional, Up: time.Since(from) < time.Minute, Now: h.last, Docker: h.docker != nil,
		DockerUp: h.docker != nil && time.Since(h.listAt) < 2*time.Minute, Containers: h.list}
	if h.err != nil {
		s.Error = h.err.Error()
	}
	return s
}

// Watch makes the machine be read every second for a while and returns the
// samples after since (unix ms).
func (h *Host) Watch(since int64) []Sample {
	h.mu.Lock()
	idle := time.Now().After(h.watchUntil)
	h.watchUntil = time.Now().Add(4 * time.Second)
	var out []Sample
	for _, s := range h.recent {
		if s.At > since {
			out = append(out, s)
		}
	}
	h.mu.Unlock()
	if idle {
		select {
		case h.wake <- struct{}{}:
		default:
		}
	}
	return out
}

// Container finds a container by name; known is false while docker itself
// has not answered.
func (h *Host) Container(name string) (c Container, found, known bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.docker == nil || time.Since(h.listAt) > 2*time.Minute {
		return Container{}, false, false
	}
	for _, c := range h.list {
		if c.Name == name {
			return c, true, true
		}
	}
	return Container{}, false, true
}

// HasDocker says whether containers of this machine are read.
func (h *Host) HasDocker() bool { return h.docker != nil }

// WantsDisk says whether the config names this disk, and Disks which ones.
func (h *Host) WantsDisk(mount string) bool { return slices.Contains(h.cfg.Disks, mount) }

// Disks are the mount points the config names.
func (h *Host) Disks() []string { return h.cfg.Disks }

// TooHot and TooFull tell whether a limit has been exceeded for 5 minutes on
// end. They are asked regularly and remember since when. Nothing is known
// before the first reading, and in the first of those minutes: after a restart
// an old alarm must not look as if it were over.
func (h *Host) TooHot(limit float64) (hot, known bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.last == nil || h.last.Temp == nil {
		return false, false
	}
	return over(&h.hotSince, *h.last.Temp >= limit)
}

// TooFull is TooHot for the memory.
func (h *Host) TooFull(limit float64) (full, known bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.last == nil {
		return false, false
	}
	return over(&h.fullSince, h.last.Mem() >= limit)
}

func over(since *time.Time, now bool) (over, known bool) {
	if !now {
		*since = time.Time{}
		return false, true
	}
	if since.IsZero() {
		*since = time.Now()
	}
	over = time.Since(*since) >= hotFor
	return over, over
}
