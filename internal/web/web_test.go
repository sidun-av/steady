package web

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sidun-av/steady/internal/alert"
	"github.com/sidun-av/steady/internal/check"
	"github.com/sidun-av/steady/internal/collect"
	"github.com/sidun-av/steady/internal/config"
	"github.com/sidun-av/steady/internal/proxmox"
	"github.com/sidun-av/steady/internal/speed"
	"github.com/sidun-av/steady/internal/store"
)

func server(t *testing.T, more string) *httptest.Server {
	t.Helper()
	if !strings.HasPrefix(more, "data_dir: ") {
		more = "data_dir: " + t.TempDir() + "\n" + more
	}
	c, err := config.Parse([]byte("hosts: [{name: Box}]\nchecks: [{name: 'a \"b\"', group: G, push: token1234}]\n" + more))
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(c.DataDir + "/series")
	if err != nil {
		t.Fatal(err)
	}
	hosts := []*collect.Host{collect.NewHost(c.Hosts[0], st)}
	k := check.New(c, hosts, st)
	s := httptest.NewServer((&Server{Config: c, Hosts: hosts, Checks: k, Alerts: alert.New(c, k), Speed: speed.New(c, st), Store: st, Version: "t"}).Handler())
	t.Cleanup(s.Close)
	return s
}

func ask(t *testing.T, method, url, pass string, head ...string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(method, url, nil)
	if pass != "" {
		req.SetBasicAuth("me", pass)
	}
	for i := 0; i+1 < len(head); i += 2 {
		req.Header.Set(head[i], head[i+1])
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

func TestRoutes(t *testing.T) {
	s := server(t, "")
	for path, want := range map[string]string{
		"/": "<title>Steady</title>", "/assets/app.js": "use strict", "/assets/app.css": ":root", "/assets/manifest.webmanifest": `"standalone"`, "/assets/icon-180.png": "PNG", "/assets/icon-512.png": "PNG", "/healthz": "ok",
		"/api/state": `"name":"Box"`, "/api/live?host=Box": "[]", "/api/history?host=Box&keys=cpu,nope&range=1h": `{"cpu":[]}`,
		"/api/history?check=x&range=1h": `{"ms":[]}`, "/push/token1234": "true", "/api/push/token1234?status=up&msg=OK&ping=": "true",
	} {
		if code, body := ask(t, "GET", s.URL+path, ""); code != 200 || !strings.Contains(body, want) {
			t.Errorf("%s: %d %.80s", path, code, body)
		}
	}
	for path, want := range map[string]int{"/nope": 404, "/push/wrong": 404, "/api/live?host=x": 404, "/api/history?host=Box&keys=cpu&range=2h": 400, "/assets/": 404} {
		if code, _ := ask(t, "GET", s.URL+path, ""); code != want {
			t.Errorf("%s: %d, want %d", path, code, want)
		}
	}
	if code, _ := ask(t, "POST", s.URL+"/api/check", ""); code != 403 {
		t.Error("a request of another site is taken", code)
	}
	if code, _ := ask(t, "POST", s.URL+"/api/check", "", "X-Steady", "1"); code != 204 {
		t.Error(code)
	}
}

func TestPassword(t *testing.T) {
	s := server(t, "password: secret")
	for _, p := range []string{"/", "/api/state", "/metrics", "/assets/app.js"} {
		if code, _ := ask(t, "GET", s.URL+p, ""); code != 401 {
			t.Errorf("%s is open: %d", p, code)
		}
		if code, _ := ask(t, "GET", s.URL+p, "secret"); code != 200 {
			t.Errorf("%s: %d", p, code)
		}
	}
	for _, p := range []string{"/healthz", "/push/token1234"} {
		if code, _ := ask(t, "GET", s.URL+p, ""); code != 200 {
			t.Errorf("%s: %d", p, code)
		}
	}
	if _, body := ask(t, "GET", s.URL+"/api/state", "secret"); strings.Contains(body, "token1234") || strings.Contains(body, "secret") {
		t.Error("a secret is in the state")
	}
}

func TestWithoutSpeedTestsThereIsNothingOfThem(t *testing.T) {
	s := server(t, "")
	if code, _ := ask(t, "POST", s.URL+"/api/speedtest", "", "X-Steady", "1"); code != 404 {
		t.Error(code)
	}
	if code, _ := ask(t, "GET", s.URL+"/api/history?speed=1&range=24h", ""); code != 404 {
		t.Error(code)
	}
	for _, p := range []string{"/api/state", "/metrics"} {
		if _, body := ask(t, "GET", s.URL+p, ""); strings.Contains(body, "speed") {
			t.Error(p, body)
		}
	}
}

func TestSpeed(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	st, err := store.Open(dir + "/series")
	if err != nil {
		t.Fatal(err)
	}
	// hourly results of two days, one of them missing
	csv := ""
	for h := 48; h >= 1; h-- {
		if h != 10 {
			csv += fmt.Sprintf("%d,9.3e8,1e8,12\n", now.Add(-time.Duration(h)*time.Hour+10*time.Minute).Unix())
		}
	}
	if _, err := speed.Import(strings.NewReader(csv), dir, st, now); err != nil {
		t.Fatal(err)
	}
	s := server(t, "data_dir: "+dir+"\nspeedtest: {every: 1h}\n")

	var state struct {
		Speed speed.State `json:"speed"`
	}
	_, body := ask(t, "GET", s.URL+"/api/state", "")
	if err := json.Unmarshal([]byte(body), &state); err != nil {
		t.Fatal(err)
	}
	if x := state.Speed; x.Every != 3600 || x.Running || x.Last == nil || *x.Last.Down != 9.3e8 || *x.Last.Up != 1e8 || *x.Last.Ping != 12 || x.Last.Jitter != nil {
		t.Errorf("%+v %s", x, body)
	}
	// a week and less show every result, more joins them
	for r, want := range map[string]int{"24h": 23, "7d": 46, "30d": 30, "1y": 1} {
		var h map[string][]point
		_, body := ask(t, "GET", s.URL+"/api/history?speed=1&range="+r, "")
		if err := json.Unmarshal([]byte(body), &h); err != nil {
			t.Fatal(err)
		}
		known, holes := 0, 0
		for _, p := range h["down"] {
			if p.Avg == nil {
				holes++
			} else if known++; *p.Avg != 9.3e8 {
				t.Error(r, *p.Avg)
			}
		}
		// one result is missing: one hole, and every other one is joined
		if wantHoles := map[string]int{"24h": 1, "7d": 1, "30d": 1, "1y": 0}[r]; known < want-1 || r != "24h" && known > 47 || holes != wantHoles {
			t.Errorf("%s: %d known, %d holes: %s", r, known, holes, body)
		}
		if h["jitter"] == nil || len(h["jitter"]) != 0 {
			t.Error(r, "jitter", h["jitter"])
		}
	}
	_, body = ask(t, "GET", s.URL+"/metrics", "")
	for _, want := range []string{"steady_speedtest_download_bits_per_second 930000000\n", "steady_speedtest_upload_bits_per_second 100000000\n",
		"steady_speedtest_ping_seconds 0.012\n", "steady_speedtest_timestamp_seconds "} {
		if !strings.Contains(body, want) {
			t.Errorf("no %q in %s", want, body)
		}
	}
	if code, _ := ask(t, "POST", s.URL+"/api/speedtest", ""); code != 403 {
		t.Error("a request of another site is taken", code)
	}
	// the last one is 50 minutes old
	if code, _ := ask(t, "POST", s.URL+"/api/speedtest", "", "X-Steady", "1"); code != 202 {
		t.Error(code)
	}
	if code, _ := ask(t, "POST", s.URL+"/api/speedtest", "", "X-Steady", "1"); code != 409 {
		t.Error("two at once", code)
	}
}

func TestSpeedTestIsRateLimited(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir + "/series")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if _, err := speed.Import(strings.NewReader(fmt.Sprintf("%d,1e6,1e6,1\n", now.Unix()-10)), dir, st, now); err != nil {
		t.Fatal(err)
	}
	s := server(t, "data_dir: "+dir+"\nspeedtest: {}")
	req, _ := http.NewRequest("POST", s.URL+"/api/speedtest", nil)
	req.Header.Set("X-Steady", "1")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if wait, _ := strconv.Atoi(res.Header.Get("Retry-After")); res.StatusCode != 429 || wait < 60 || wait > 120 {
		t.Error(res.StatusCode, wait)
	}
}

func TestProxmoxGuests(t *testing.T) {
	pve := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "PVEAPIToken=a@pve!b=hush" {
			w.WriteHeader(401)
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"type":"lxc","vmid":7,"name":"box","node":"n","status":"running","cpu":0.5,"mem":10,"maxmem":20,"uptime":9}]}`))
	}))
	defer pve.Close()
	dir := t.TempDir()
	c, err := config.Parse([]byte("data_dir: " + dir + "\nproxmox: [{url: \"" + pve.URL + "\", token: \"a@pve!b=hush\"}]"))
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(dir + "/series")
	if err != nil {
		t.Fatal(err)
	}
	p := proxmox.New(c.Proxmox[0], st)
	go p.Run(t.Context())
	for end := time.Now().Add(5 * time.Second); !p.Known() && time.Now().Before(end); {
		time.Sleep(5 * time.Millisecond)
	}
	k := check.New(c, nil, st)
	s := httptest.NewServer((&Server{Config: c, Proxmox: []*proxmox.Server{p}, Checks: k, Alerts: alert.New(c, k), Store: st}).Handler())
	defer s.Close()
	for path, want := range map[string]string{
		"/api/state": `"proxmox":[{"name":"Proxmox","up":true,"guests":[{"id":7,"name":"box","kind":"LXC"`,
		"/metrics":   `steady_guest_cpu_percent{proxmox="Proxmox",id="7",name="box"} 50`,
		"/api/history?proxmox=Proxmox&guest=7&keys=cpu,mem,nope&range=1h": `"a":50`,
	} {
		code, body := ask(t, "GET", s.URL+path, "")
		if code != 200 || !strings.Contains(body, want) || strings.Contains(body, "nope") {
			t.Errorf("%s: %d %.300s", path, code, body)
		}
		if strings.Contains(body, "hush") {
			t.Errorf("%s shows the token", path)
		}
	}
	for _, path := range []string{"/api/history?proxmox=x&guest=7&keys=cpu&range=1h", "/api/history?proxmox=Proxmox&guest=x&keys=cpu&range=1h"} {
		if code, _ := ask(t, "GET", s.URL+path, ""); code != 404 {
			t.Error(path, code)
		}
	}
}
