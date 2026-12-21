package collect

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

// Container is one container, running or not.
type Container struct {
	Name   string  `json:"name"`
	Image  string  `json:"image"`
	State  string  `json:"state"`  // running, exited, restarting, …
	Health string  `json:"health"` // healthy, unhealthy, starting or empty
	Since  string  `json:"since"`  // "Up 3 days"
	CPU    float64 `json:"cpu"`    // % of the whole machine
	Mem    float64 `json:"mem"`    // bytes, without the file cache
	Known  bool    `json:"known"`  // CPU and Mem are measured
}

// Up says whether the container does its work.
func (c Container) Up() bool { return c.State == "running" && c.Health != "unhealthy" }

type docker struct {
	base   string
	client *http.Client
	prev   map[string]cpuAt
}

type cpuAt struct {
	ns float64
	at time.Time
}

func newDocker(addr string) *docker {
	d := &docker{base: strings.TrimRight(addr, "/"), prev: map[string]cpuAt{}}
	tr := &http.Transport{MaxIdleConnsPerHost: 4, IdleConnTimeout: time.Minute}
	if p, ok := strings.CutPrefix(addr, "unix://"); ok {
		d.base = "http://docker"
		tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", p)
		}
	}
	d.client = &http.Client{Transport: tr, Timeout: 20 * time.Second}
	return d
}

func (d *docker) get(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.base+path, nil)
	if err != nil {
		return err
	}
	res, err := d.client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("docker: status %d", res.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(res.Body, 16<<20)).Decode(out)
}

type dockerStats struct {
	Read time.Time `json:"read"`
	CPU  struct {
		Usage struct {
			Total float64 `json:"total_usage"`
		} `json:"cpu_usage"`
		Online float64 `json:"online_cpus"`
	} `json:"cpu_stats"`
	Mem struct {
		Usage float64            `json:"usage"`
		Stats map[string]float64 `json:"stats"`
	} `json:"memory_stats"`
}

func (d *docker) list(ctx context.Context) ([]Container, error) {
	var raw []struct {
		ID     string   `json:"Id"`
		Names  []string `json:"Names"`
		Image  string   `json:"Image"`
		State  string   `json:"State"`
		Status string   `json:"Status"`
	}
	if err := d.get(ctx, "/containers/json?all=1", &raw); err != nil {
		return nil, err
	}
	out := make([]Container, len(raw))
	stats := make([]*dockerStats, len(raw))
	var wg sync.WaitGroup
	slots := make(chan struct{}, 4)
	for i, r := range raw {
		c := Container{Image: r.Image, State: r.State, Since: r.Status}
		if len(r.Names) > 0 {
			c.Name = strings.TrimPrefix(r.Names[0], "/")
		}
		if at, h, ok := strings.Cut(r.Status, " ("); ok && r.State == "running" {
			c.Since = at
			c.Health = strings.TrimPrefix(strings.TrimSuffix(h, ")"), "health: ")
			if c.Health == "Paused" {
				c.Health = ""
			}
		}
		out[i] = c
		if r.State != "running" {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			var s dockerStats
			if d.get(ctx, "/containers/"+url.PathEscape(r.ID)+"/stats?stream=false&one-shot=true", &s) == nil {
				stats[i] = &s
			}
		}()
	}
	wg.Wait()
	next := map[string]cpuAt{}
	for i, s := range stats {
		if s == nil {
			continue
		}
		now := cpuAt{s.CPU.Usage.Total, s.Read}
		next[raw[i].ID] = now
		cache := s.Mem.Stats["inactive_file"]
		if v, ok := s.Mem.Stats["total_inactive_file"]; ok {
			cache = v
		}
		out[i].Mem = max(0, s.Mem.Usage-cache)
		if p, ok := d.prev[raw[i].ID]; ok && now.at.After(p.at) && now.ns >= p.ns {
			out[i].CPU = 100 * (now.ns - p.ns) / float64(now.at.Sub(p.at).Nanoseconds()) / max(1, s.CPU.Online)
			out[i].Known = true
		}
	}
	d.prev = next
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}
