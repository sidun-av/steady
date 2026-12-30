package check

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sidun-av/steady/internal/config"
	"github.com/sidun-av/steady/internal/proxmox"
	"github.com/sidun-av/steady/internal/store"
)

func TestGuestsComeAndGo(t *testing.T) {
	var list atomic.Value
	list.Store("")
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data := "[]"
		switch {
		case strings.HasSuffix(r.URL.Path, "/resources"):
			data = `[{"type":"node","node":"n","status":"online","uptime":90000}` + list.Load().(string) + `]`
		case strings.HasSuffix(r.URL.Path, "/config"):
			data = `{"onboot":1}`
		case strings.HasSuffix(r.URL.Path, "/permissions"):
			data = `{"/":{"VM.Audit":1}}`
		}
		fmt.Fprintf(w, `{"data":%s}`, data)
	}))
	defer web.Close()
	guest := func(id int, name, status string) string {
		return fmt.Sprintf(`,{"type":"lxc","vmid":%d,"name":%q,"node":"n","status":%q}`, id, name, status)
	}
	c := parse(t, `checks: [{name: docker, tcp: "x:1"}]`)
	st, err := store.Open(c.DataDir + "/s")
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	start := func(ctx context.Context) (*Runner, *proxmox.Server) {
		p := proxmox.New(config.Proxmox{Name: "P", URL: web.URL, Token: "a@pve!b=c"}, st)
		r := New(c, nil, st)
		r.Guests([]*proxmox.Server{p})
		go p.Run(ctx)
		for end := time.Now().Add(5 * time.Second); !p.Known() && time.Now().Before(end); {
			time.Sleep(5 * time.Millisecond)
		}
		return r, p
	}
	names := func(r *Runner) string {
		var l []string
		for _, s := range r.List() {
			if s.Kind == "guest" {
				l = append(l, s.Name+"="+s.Target)
			}
		}
		return strings.Join(l, " ")
	}
	list.Store(guest(1, "docker", "running") + guest(2, "dns", "running"))
	r, _ := start(ctx)
	r.syncGuests(ctx)
	r.syncGuests(ctx)
	if got := names(r); got != "docker (P 1)=P/1 dns=P/2" {
		t.Fatal(got)
	}
	for _, it := range r.items[1:] {
		r.take(it, it.ask(ctx))
	}
	r.Save()

	// after a restart one has another name, and one is deleted
	list.Store(guest(2, "dns2", "running"))
	again, _ := start(ctx)
	if got := names(again); got != "docker (P 1)=P/1 dns=P/2" {
		t.Fatal(got)
	}
	again.syncGuests(ctx)
	if got := names(again); got != "docker (P 1)=P/1 dns2=P/2" {
		t.Error(got)
	}
	for _, it := range again.items[1:] {
		again.take(it, it.ask(ctx))
	}
	if got := names(again); got != "dns2=P/2" {
		t.Error("a deleted guest is still there", got)
	}
	again.Save()
	third, _ := start(ctx)
	if got := names(third); got != "dns2=P/2" {
		t.Error(got)
	}
}

func TestARememberedGuest(t *testing.T) {
	c := parse(t, `checks: [{name: box, tcp: "x:1"}]`)
	st, err := store.Open(c.DataDir + "/s")
	if err != nil {
		t.Fatal(err)
	}
	long := time.Now().Add(-200 * 24 * time.Hour).Format(time.RFC3339)
	old := `{"box":{"known":true,"up":false,"since":"` + long + `","guest":{"server":"P","id":1},"may":true},
		"web":{"known":true,"up":true,"since":"` + long + `","guest":{"server":"P","id":2}}}`
	if err := WriteFile(c.DataDir+"/checks.json", []byte(old)); err != nil {
		t.Fatal(err)
	}
	r := New(c, nil, st)
	r.Guests([]*proxmox.Server{proxmox.New(config.Proxmox{Name: "P", URL: "http://127.0.0.1:1"}, st)})
	l := r.List()
	if len(l) != 3 || l[0].Kind != "tcp" || l[0].Known || l[0].Optional {
		t.Fatalf("a check took the memory of a guest: %+v", l)
	}
	if g := l[1]; g.Name != "box (P 1)" || !g.Off() {
		t.Errorf("it may be off, also before Proxmox answers: %+v", g)
	}
	if g := l[2]; g.Name != "web" || !g.Known || !g.Up {
		t.Errorf("%+v", g)
	}
}
