package proxmox

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sidun-av/steady/internal/config"
	"github.com/sidun-av/steady/internal/store"
)

type fake struct {
	mu     sync.Mutex
	data   map[string]string // path → what is under "data"
	status int
	asked  map[string]int
}

func (f *fake) set(path, data string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.data[path] = data
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := strings.TrimPrefix(r.URL.Path, "/api2/json")
	f.asked[p]++
	d, ok := f.data[p]
	switch {
	case r.Method != http.MethodGet:
		w.WriteHeader(http.StatusMethodNotAllowed)
	case r.Header.Get("Authorization") != "PVEAPIToken=a@pve!b=c":
		w.WriteHeader(http.StatusUnauthorized)
	case f.status != 0:
		w.WriteHeader(f.status)
	case !ok:
		w.WriteHeader(http.StatusForbidden)
	default:
		_, _ = w.Write([]byte(`{"data":` + d + `}`))
	}
}

const node = `{"type":"node","node":"n1","status":"online","uptime":90000}`

func setup(t *testing.T, optional ...string) (*Server, *fake, *time.Time) {
	t.Helper()
	f := &fake{data: map[string]string{}, asked: map[string]int{}}
	web := httptest.NewServer(f)
	t.Cleanup(web.Close)
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	s := New(config.Proxmox{Name: "P", URL: web.URL + "/", Token: "a@pve!b=c", Optional: optional}, st)
	s.now = func() time.Time { return now }
	s.started = now
	return s, f, &now
}

func TestGuests(t *testing.T) {
	s, f, _ := setup(t)
	f.set("/cluster/resources", `[`+node+`,{"type":"storage","node":"n1","status":"available"},
		{"type":"lxc","vmid":102,"name":"box","node":"n1","status":"running","cpu":0.25,"mem":100,"maxmem":400,"disk":50,"maxdisk":200,"uptime":60},
		{"type":"qemu","vmid":100,"name":"vm","node":"n1","status":"stopped","disk":0,"maxdisk":200},
		{"type":"qemu","vmid":900,"name":"tpl","node":"n1","status":"stopped","template":1}]`)
	f.set("/nodes/n1/lxc/102/config", `{"onboot":1}`)
	f.set("/nodes/n1/qemu/100/config", `{"name":"vm"}`)
	if _, known, _, _ := s.Ask(102); known {
		t.Error("known before the first answer")
	}
	s.read(context.Background())
	if _, known, _, _ := s.Ask(100); known {
		t.Error("whether it may be off is not known yet")
	}
	s.readBoots(context.Background())
	st := s.Get()
	if len(st.Guests) != 2 || !st.Up || st.Guests[0].ID != 100 {
		t.Fatalf("%+v", st)
	}
	g := st.Guests[1]
	if g.CPU != 25 || g.Kind != "LXC" || !g.Up() || s.MayBeOff(g) || !s.MayBeOff(st.Guests[0]) {
		t.Errorf("%+v", g)
	}
	if g.Disk != 50 || st.Guests[0].Disk != 0 {
		t.Error(g.Disk)
	}
	if ok, known, _, _ := s.Ask(102); !ok || !known {
		t.Error("it runs")
	}
	if ok, known, _, why := s.Ask(100); ok || !known || why != "stopped" {
		t.Error(ok, known, why)
	}
	if _, _, gone, _ := s.Ask(5); !gone {
		t.Error("there is no 5")
	}
	if ps, err := s.History(102, "cpu", s.now().Add(-time.Hour), s.now().Add(time.Minute), 60); err != nil || len(ps) == 0 {
		t.Error(ps, err)
	}
}

func TestStoppedForAMoment(t *testing.T) {
	s, f, now := setup(t, "100")
	look := func(node, more string) (ok, known bool, why string) {
		f.set("/cluster/resources", `[`+node+`,{"type":"lxc","vmid":7,"name":"a","node":"n1","status":"stopped"`+more+`}]`)
		s.read(context.Background())
		s.readBoots(context.Background())
		ok, known, _, why = s.Ask(7)
		return
	}
	f.set("/nodes/n1/lxc/7/config", `{"onboot":1}`)
	if _, known, _ := look(node, `,"lock":"backup"`); known {
		t.Error("its own backup has stopped it")
	}
	*now = now.Add(13 * time.Hour)
	if _, known, _ := look(node, `,"lock":"backup"`); !known {
		t.Error("a lock left behind hides it")
	}
	if ok, known, _ := look(node, ""); ok || !known {
		t.Error("stopped")
	}
	if _, known, _ := look(strings.Replace(node, "90000", "100", 1), ""); known {
		t.Error("the node is still starting")
	}
	if _, known, why := look(strings.Replace(node, "online", "offline", 1), ""); !known || why != "n1 is off" {
		t.Error(known, why)
	}
}

func TestWhyItDoesNotAnswer(t *testing.T) {
	s, f, now := setup(t)
	s.read(context.Background()) // 403
	if ok, known, _ := s.Check(); known || ok {
		t.Error("one failure at the start says nothing yet", ok, known)
	}
	*now = now.Add(2 * time.Minute)
	if ok, known, why := s.Check(); ok || !known || !strings.Contains(why, "PVEAuditor") {
		t.Error(ok, known, why)
	}
	f.set("/cluster/resources", `[`+node+`]`)
	f.set("/access/permissions", `{"/nodes":{"Sys.Audit":1}}`)
	s.read(context.Background())
	if s.Get().Error != errRights.Error() {
		t.Error("a token without rights looks like a server without guests", s.Get().Error)
	}
	f.set("/access/permissions", `{"/":{"VM.Audit":1}}`)
	s.read(context.Background())
	if ok, known, why := s.Check(); !ok || !known || why != "" {
		t.Error(ok, known, why)
	}
	f.status = 500
	s.read(context.Background())
	*now = now.Add(5 * time.Minute)
	if ok, _, why := s.Check(); ok || why != "status 500" || s.Known() {
		t.Error(ok, why)
	}
}

func lines(l ...string) string {
	var out []map[string]string
	for _, x := range l {
		out = append(out, map[string]string{"t": x})
	}
	b, _ := json.Marshal(out)
	return string(b)
}

func TestBackups(t *testing.T) {
	s, f, now := setup(t)
	f.set("/cluster/resources", `[`+node+`,{"type":"lxc","vmid":1,"name":"one","node":"n1","status":"running"},{"type":"lxc","vmid":2,"name":"two","node":"n1","status":"running"},{"type":"lxc","vmid":3,"name":"three","node":"n1","status":"running"}]`)
	s.read(context.Background())
	if _, known, _ := s.Backups(); known {
		t.Error("nothing is read yet")
	}
	end := now.Unix()
	at := func(ago int64) string { b, _ := json.Marshal(end - ago); return string(b) }
	job := `{"upid":"UPID:n1:job","id":"","endtime":` + at(1000) + `,"status":"job errors"}`
	f.set("/nodes/n1/tasks", `[{"upid":"r","id":""},`+job+`,{"upid":"UPID:old","id":"2","endtime":`+at(9000)+`,"status":"OK"}]`)
	f.set("/nodes/n1/tasks/UPID:n1:job/log", lines("INFO: Starting Backup of VM 1 (lxc)", "INFO: Finished Backup of VM 1 (00:01:00)", "INFO: Starting Backup of VM 2 (lxc)", "ERROR: Backup of VM 2 failed - no space left"))
	read := func() {
		t.Helper()
		*now = now.Add(6 * time.Minute)
		s.read(context.Background())
		if err := s.readBackups(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	read()
	if ok, known, why := s.Backups(); ok || !known || why != "two: no space left" {
		t.Error(ok, known, why)
	}
	if b := s.Get().Guests; !b[0].Backup.OK || b[1].Backup.OK || b[2].Backup != nil {
		t.Errorf("%+v", b)
	}
	read()
	if n := f.asked["/nodes/n1/tasks/UPID:n1:job/log"]; n != 1 {
		t.Error("the log is read again", n)
	}
	// done again by hand
	f.set("/nodes/n1/tasks", `[{"upid":"UPID:new","id":"2","endtime":`+at(10)+`,"status":"OK"},`+job+`]`)
	read()
	if ok, known, why := s.Backups(); !ok || !known || why != "" {
		t.Error(ok, known, why)
	}
	// its node is off: what is known of it stays
	f.set("/cluster/resources", strings.Replace(f.data["/cluster/resources"], "online", "offline", 1))
	*now = now.Add(6 * time.Minute)
	s.read(context.Background())
	_ = s.readBackups(context.Background())
	if s.Get().Guests[0].Backup == nil {
		t.Error("forgotten")
	}
}

func TestBackupsThatNeverReachAGuest(t *testing.T) {
	s, f, now := setup(t)
	two := `{"type":"node","node":"n2","status":"online","uptime":90000}`
	f.set("/cluster/resources", `[`+node+`,`+two+`,{"type":"lxc","vmid":1,"name":"one","node":"n1","status":"running"},{"type":"lxc","vmid":2,"name":"two","node":"n2","status":"running"}]`)
	s.read(context.Background())
	end := now.Unix()
	task := func(upid, id string, ago int64, status string) string {
		b, _ := json.Marshal(map[string]any{"upid": upid, "id": id, "endtime": end - ago, "status": status})
		return string(b)
	}
	read := func() error {
		*now = now.Add(6 * time.Minute)
		s.read(context.Background())
		return s.readBackups(context.Background())
	}
	f.set("/nodes/n1/tasks/job/log", lines("INFO: starting new backup job", "TASK ERROR: could not activate storage"))
	f.set("/nodes/n1/tasks/single/log", lines("TASK ERROR: could not activate storage"))
	f.set("/nodes/n1/tasks", `[`+task("job", "", 100, "no storage")+`,`+task("old", "1", 90000, "OK")+`]`)
	f.set("/nodes/n2/tasks", `[`+task("x", "2", 90000, "OK")+`]`)
	if err := read(); err != nil {
		t.Fatal(err)
	}
	if ok, known, why := s.Backups(); ok || !known || why != "n1: no storage" {
		t.Error("a job that failed at once is not told", ok, known, why)
	}
	f.set("/nodes/n1/tasks", `[`+task("single", "1", 50, "no storage")+`,`+task("good", "", 60, "OK")+`]`)
	f.set("/nodes/n1/tasks/good/log", lines("INFO: Starting Backup of VM 1 (lxc)", "INFO: Finished Backup of VM 1 (00:01:00)"))
	_ = read()
	if ok, _, why := s.Backups(); ok || why != "one: no storage" {
		t.Error(ok, why)
	}
	// the failure is no longer among the newest tasks, and time goes by
	f.set("/nodes/n1/tasks", `[]`)
	*now = now.Add(60 * 24 * time.Hour)
	_ = read()
	if ok, known, _ := s.Backups(); ok || !known {
		t.Error("forgotten, not repaired")
	}
	// one node is silent: the other still counts, but nobody says that all is well
	f.mu.Lock()
	delete(f.data, "/nodes/n2/tasks")
	f.mu.Unlock()
	if err := read(); err == nil {
		t.Error("no error")
	}
	if ok, known, _ := s.Backups(); ok || !known {
		t.Error("the failure of n1 is lost")
	}
	f.set("/nodes/n1/tasks", `[`+task("again", "1", 0, "OK")+`]`)
	_ = read()
	if _, known, _ := s.Backups(); known {
		t.Error("n2 did not tell")
	}
}

func TestHighAvailability(t *testing.T) {
	s, _, _ := setup(t, "9")
	no := false
	for ha, want := range map[string]bool{"": true, "started": false, "error": false, "stopped": true, "disabled": true} {
		if got := s.MayBeOff(Guest{ID: 1, Boots: &no, ha: ha}); got != want {
			t.Error(ha, got)
		}
	}
	if !s.MayBeOff(Guest{ID: 9, ha: "started"}) {
		t.Error("the config says it may")
	}
}
