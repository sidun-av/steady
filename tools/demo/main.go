// Demo fills a data directory with a made-up month and plays a machine, a
// docker, a few services and a speed test server, to look at the page without
// any of them:
//
//	go run ./tools/demo        (then open http://localhost:8099)
package main

import (
	"encoding/json"
	"fmt"
	"log"
	"math"
	"math/rand/v2"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/sidun-av/steady/internal/store"
)

type box struct {
	name string
	cpu  float64 // usual load, %
	mem  float64
}

var boxes = []box{{"jellyfin", 9, 612}, {"immich-server", 3.2, 890}, {"postgres", 1.4, 340}, {"home-assistant", 1.1, 420}, {"nextcloud", 0.8, 510},
	{"paperless", 0.4, 380}, {"adguard", 0.3, 88}, {"caddy", 0.1, 42}, {"vaultwarden", 0.05, 36}, {"backup", 0, 0}}

var guests = []struct {
	name, kind   string
	cpu, mem, of float64 // %, GB, GB
}{{"home-assistant", "qemu", 6, 3.1, 4}, {"docker", "lxc", 14, 9.4, 16}, {"dns", "lxc", 0.6, 0.2, 0.5}, {"files", "lxc", 1.8, 1.1, 2}, {"windows", "qemu", 0, 0, 0}}

var sites = []string{"Photos", "Media", "Files", "Passwords", "Documents", "Home Assistant", "Router", "DNS"}

const day = 24 * time.Hour

func load(t time.Time) float64 {
	h := float64(t.Hour()) + float64(t.Minute())/60
	v := 9 + 22*math.Exp(-math.Pow(h-20.5, 2)/5) + rand.Float64()*4
	if h > 3 && h < 3.7 {
		v = 88 + rand.Float64()*8 // the nightly backup
	}
	return v
}

// speeds is a made-up year of hourly speed tests, a little slower in the
// evenings, with one failed now and then. It returns the last one.
func speeds(st *store.Store, now time.Time) map[string]any {
	var last map[string]any
	n := 0
	for t := now.Add(-365 * day).Truncate(time.Hour).Add(17 * time.Minute); t.Before(now); t = t.Add(time.Hour) {
		if n++; n%67 == 0 {
			continue
		}
		evening := math.Exp(-math.Pow(float64(t.Hour())-20.5, 2) / 4)
		down := 935e6 - evening*190e6 - rand.Float64()*40e6
		up := 97e6 - evening*9e6 - rand.Float64()*5e6
		ping, jitter := 11+evening*5+rand.Float64()*2, 0.6+evening+rand.Float64()*0.7
		for k, v := range map[string]float64{"down": down, "up": up, "ping": ping, "jitter": jitter} {
			must(st.Add("speed."+k, store.Sparse, t, v))
		}
		last = map[string]any{"at": t.UnixMilli(), "down": down, "up": up, "ping": ping, "jitter": jitter}
	}
	return last
}

// pacer lets so many bytes per second through, for all connections together,
// so that "Test now" finds a believable line.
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

func must(err error) {
	if err != nil {
		log.Fatal(err)
	}
}

func main() {
	dir, err := os.MkdirTemp("", "steady-demo")
	must(err)
	defer os.RemoveAll(dir)
	st, err := store.Open(filepath.Join(dir, "series"))
	must(err)
	now := time.Now()
	add := func(k string, tiers []store.Tier, t time.Time, v float64) { must(st.Add(k, tiers, t, v)) }
	for t := now.Add(-30 * day); t.Before(now); {
		c := load(t)
		add("host.Server.cpu", store.Fine, t, c)
		add("host.Server.mem", store.Fine, t, 52+6*math.Sin(float64(t.Unix())/40000)+rand.Float64())
		add("host.Server.temp", store.Fine, t, 38+c*0.42+rand.Float64()*2)
		add("host.Server.rx", store.Fine, t, 2e5+c*c*9000*rand.Float64())
		add("host.Server.tx", store.Fine, t, 1e5+c*c*2500*rand.Float64())
		add("host.Server.disk./mnt/media", store.Light, t, 83-float64(now.Sub(t)/day)*0.3)
		for _, b := range boxes[:9] {
			add("host.Server.ct."+b.name+".cpu", store.Light, t, b.cpu*(0.6+rand.Float64()*0.8))
			add("host.Server.ct."+b.name+".mem", store.Light, t, b.mem*(0.97+rand.Float64()*0.06)*1024*1024)
		}
		for i, g := range guests[:4] {
			add(fmt.Sprintf("pve.Proxmox.%d.cpu", 100+i), store.Light, t, g.cpu*(0.6+rand.Float64()*0.8))
			add(fmt.Sprintf("pve.Proxmox.%d.mem", 100+i), store.Light, t, g.mem*(0.97+rand.Float64()*0.06)*1e9)
		}
		for i, s := range sites {
			add("check."+s, store.Light, t, float64(8+i*9)*(0.8+rand.Float64()*0.6))
		}
		if now.Sub(t) > day {
			t = t.Add(5 * time.Minute)
		} else {
			t = t.Add(20 * time.Second)
		}
	}
	last := speeds(st, now)
	must(st.Close())

	type m = map[string]any
	checks, start := m{}, now.Add(-9*day)
	for i, s := range sites {
		var days []m
		for d := int64(89); d >= 0; d-- {
			down := 0.0
			if (d*7+int64(i)*13)%41 == 3 {
				down = 900 + float64(i)*1500
			}
			days = append(days, m{"t": now.Unix()/86400 - d, "up": 86400 - down, "down": down})
		}
		checks[s] = m{"known": true, "up": true, "since": start, "last": now, "days": days, "hours": []m{{"t": now.Unix() / 3600, "up": 3000, "down": 0}}}
	}
	event := func(ago, length time.Duration, names ...string) m {
		s := now.Add(-ago)
		hits := m{}
		for _, n := range names {
			hits[n] = m{"name": n, "kind": "http", "down": s, "up": s.Add(length)}
		}
		return m{"start": s, "last_up": s.Add(length), "hits": hits, "told": true, "ended": true}
	}
	write := func(name string, v any) {
		b, err := json.Marshal(v)
		must(err)
		must(os.WriteFile(filepath.Join(dir, name), b, 0o600))
	}
	tests := []m{}
	for i := range 6 {
		t := m{}
		for k, v := range last {
			t[k] = v
		}
		t["at"] = last["at"].(int64) - int64(5-i)*3600_000
		if i == 2 {
			t = m{"at": t["at"], "error": "download: no answer in time"}
		} else {
			t["down"] = last["down"].(float64) - float64(i*7%5)*9e6
		}
		tests = append(tests, t)
	}
	write("speed.json", m{"phase": 17 * time.Minute, "tried": time.UnixMilli(last["at"].(int64)), "last": last, "tests": tests})
	checks["Laptop"] = m{"known": true, "up": false, "since": now.Add(-5 * time.Hour)}
	write("checks.json", checks)
	write("events.json", m{"log": []m{event(16*day, 47*time.Minute, sites[:6]...), event(9*day, 4*time.Minute, "Documents"), event(31*time.Hour, 11*time.Minute, "Photos", "Media")}})

	var idle, busy, rx, tx float64
	read := now.Add(-time.Minute)
	mux := http.NewServeMux()
	var mu sync.Mutex
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		t := time.Now()
		sec, l := t.Sub(read).Seconds(), 21+7*math.Sin(float64(t.Unix())/9)+rand.Float64()*5
		read = t
		busy, idle = busy+sec*l/100, idle+sec*(1-l/100)
		rx, tx = rx+sec*3e6*(0.7+rand.Float64()), tx+sec*6e5*(0.7+rand.Float64())
		fmt.Fprintf(w, "node_cpu_seconds_total{mode=\"idle\"} %f\nnode_cpu_seconds_total{mode=\"user\"} %f\nnode_load1 0.8\n", idle, busy)
		fmt.Fprintf(w, "node_memory_MemTotal_bytes 3.4e10\nnode_memory_MemAvailable_bytes 1.5e10\nnode_boot_time_seconds %d\n", now.Add(-23*day).Unix())
		fmt.Fprintf(w, "node_network_receive_bytes_total{device=\"eth0\"} %f\nnode_network_transmit_bytes_total{device=\"eth0\"} %f\n", rx, tx)
		fmt.Fprintf(w, "node_hwmon_temp_celsius{chip=\"platform_coretemp_0\"} %f\n", 38+l*0.42)
		for mount, d := range map[string][2]float64{"/": {2.5e11, 0.34}, "/mnt/media": {8e12, 0.83}, "/mnt/backup": {4e12, 0.51}} {
			for k, v := range map[string]float64{"size": d[0], "free": d[0] * (1 - d[1]), "avail": d[0] * (1 - d[1])} {
				fmt.Fprintf(w, "node_filesystem_%s_bytes{device=%q,fstype=\"ext4\",mountpoint=%q} %f\n", k, mount, mount, v)
			}
		}
	})
	mux.HandleFunc("/containers/json", func(w http.ResponseWriter, _ *http.Request) {
		var l []m
		for _, b := range boxes {
			x := m{"Id": b.name, "Names": []string{"/" + b.name}, "Image": b.name + ":latest", "State": "running", "Status": "Up 9 days (healthy)"}
			if b.mem == 0 {
				x["State"], x["Status"] = "exited", "Exited (0) 18 hours ago"
			}
			l = append(l, x)
		}
		must(json.NewEncoder(w).Encode(l))
	})
	mux.HandleFunc("/containers/{id}/stats", func(w http.ResponseWriter, r *http.Request) {
		for _, b := range boxes {
			if b.name == r.PathValue("id") {
				t := time.Now()
				total := b.cpu / 100 * float64(t.Sub(now).Nanoseconds()) * 8
				must(json.NewEncoder(w).Encode(m{"read": t, "cpu_stats": m{"online_cpus": 8, "cpu_usage": m{"total_usage": total}}, "memory_stats": m{"usage": b.mem * 1024 * 1024}}))
			}
		}
	})
	mux.HandleFunc("/api2/json/", func(w http.ResponseWriter, r *http.Request) {
		var data any = []m{}
		switch p := strings.TrimPrefix(r.URL.Path, "/api2/json"); {
		case p == "/cluster/resources":
			l := []m{{"type": "node", "node": "pve", "status": "online", "uptime": 2e6}}
			for i, g := range guests {
				x := m{"type": g.kind, "vmid": 100 + i, "name": g.name, "node": "pve", "status": "running", "cpu": g.cpu / 100 * (0.7 + rand.Float64()*0.6), "mem": g.mem * 1e9, "maxmem": g.of * 1e9, "maxdisk": 3.2e10, "disk": 1.1e10, "uptime": 86400 * (3 + i*4)}
				if g.of == 0 {
					x["status"], x["uptime"], x["maxmem"] = "stopped", 0, 4e9
				}
				l = append(l, x)
			}
			data = l
		case strings.HasSuffix(p, "/config"):
			data = m{"onboot": map[bool]int{true: 0, false: 1}[strings.Contains(p, "/104/")]}
		case strings.HasSuffix(p, "/tasks"):
			var l []m
			for i := range guests[:4] {
				l = append(l, m{"upid": fmt.Sprint(i), "id": fmt.Sprint(100 + i), "endtime": now.Add(-20*time.Hour).Unix() + int64(i)*400, "status": "OK"})
			}
			data = l
		}
		must(json.NewEncoder(w).Encode(m{"data": data}))
	})
	down, up := &pacer{rate: 930e6 / 8}, &pacer{rate: 97e6 / 8}
	mux.HandleFunc("GET /down", func(w http.ResponseWriter, _ *http.Request) {
		b := make([]byte, 64<<10)
		for range 400 {
			down.wait(len(b))
			if _, err := w.Write(b); err != nil {
				return
			}
		}
	})
	mux.HandleFunc("POST /up", func(_ http.ResponseWriter, r *http.Request) {
		b := make([]byte, 64<<10)
		for {
			n, err := r.Body.Read(b)
			up.wait(n)
			if err != nil {
				return
			}
		}
	})
	mux.HandleFunc("/ok/{ms}", func(_ http.ResponseWriter, r *http.Request) {
		d, _ := time.ParseDuration(r.PathValue("ms") + "ms")
		time.Sleep(d)
	})
	go func() { log.Fatal(http.ListenAndServe("127.0.0.1:8098", mux)) }()

	var c strings.Builder
	fmt.Fprintf(&c, "speedtest: {download: 'http://127.0.0.1:8098/down', upload: 'http://127.0.0.1:8098/up'}\n")
	fmt.Fprintf(&c, "data_dir: %s\nhosts: [{name: Server, node_exporter: 'http://127.0.0.1:8098', docker: 'http://127.0.0.1:8098'}, {name: Laptop, node_exporter: 'http://127.0.0.1:1', optional: true}]\nproxmox: [{url: 'http://127.0.0.1:8098', token: 'steady@pve!steady=demo'}]\nchecks:\n", dir)
	for i, s := range sites {
		g := "Apps"
		if i > 5 {
			g = "Network"
		}
		fmt.Fprintf(&c, "- {name: %s, group: %s, http: 'http://127.0.0.1:8098/ok/%d'}\n", s, g, 8+i*9)
	}
	fmt.Fprintf(&c, "- {name: Speaker, group: Network, ping: 127.0.0.1}\n")
	must(os.WriteFile(filepath.Join(dir, "steady.yml"), []byte(c.String()), 0o600))
	cmd := exec.Command("go", "run", ".", "-config", filepath.Join(dir, "steady.yml"))
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	_ = cmd.Run()
}
