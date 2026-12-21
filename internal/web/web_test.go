package web

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sidun-av/steady/internal/alert"
	"github.com/sidun-av/steady/internal/check"
	"github.com/sidun-av/steady/internal/collect"
	"github.com/sidun-av/steady/internal/config"
	"github.com/sidun-av/steady/internal/store"
)

func server(t *testing.T, more string) *httptest.Server {
	t.Helper()
	c, err := config.Parse([]byte("data_dir: " + t.TempDir() + "\nhosts: [{name: Box}]\nchecks: [{name: 'a \"b\"', group: G, push: token1234}]\n" + more))
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(c.DataDir + "/s")
	if err != nil {
		t.Fatal(err)
	}
	hosts := []*collect.Host{collect.NewHost(c.Hosts[0], st)}
	k := check.New(c, hosts, st)
	s := httptest.NewServer((&Server{Config: c, Hosts: hosts, Checks: k, Alerts: alert.New(c, k), Store: st, Version: "t"}).Handler())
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
		"/": "<title>Steady</title>", "/assets/app.js": "use strict", "/assets/app.css": ":root", "/healthz": "ok",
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
