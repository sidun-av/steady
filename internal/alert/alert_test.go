package alert

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sidun-av/steady/internal/check"
	"github.com/sidun-av/steady/internal/config"
)

type fakeTG struct {
	calls  []string
	bodies []map[string]any
	fail   bool
	noRich bool
}

func (f *fakeTG) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var in map[string]any
	_ = json.NewDecoder(r.Body).Decode(&in)
	if f.fail {
		w.WriteHeader(500)
		return
	}
	if _, rich := in["rich_message"]; rich && f.noRich {
		fmt.Fprint(w, `{"ok":false,"error_code":400,"description":"Bad Request: no"}`)
		return
	}
	f.calls = append(f.calls, r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:])
	f.bodies = append(f.bodies, in)
	fmt.Fprintf(w, `{"ok":true,"result":{"message_id":%d}}`, 100+len(f.calls))
}

func (f *fakeTG) html(i int) string {
	return f.bodies[i]["rich_message"].(map[string]any)["html"].(string)
}

type world struct {
	list      []check.Status
	refreshed []string
}

func (w *world) List() []check.Status                 { return w.list }
func (w *world) Refresh(n ...string)                  { w.refreshed = n }
func (w *world) Ask(_ context.Context, n string) bool { return n == "b" }

var names = []string{"a", "b", "c", "d", "e", "f"}

func (w *world) down(which string) {
	w.list = nil
	for _, n := range names {
		s := check.Status{Name: n, Group: "Sites", Kind: "http", Known: true, Up: !strings.Contains(which, n)}
		if n == "a" {
			s.Action = "go"
		}
		w.list = append(w.list, s)
	}
}

type rig struct {
	*Engine
	f     *fakeTG
	w     *world
	clock time.Time
}

func setup(t *testing.T, lang string) *rig {
	r := &rig{f: &fakeTG{}, w: &world{}, clock: time.Date(2026, 12, 21, 20, 36, 0, 0, time.UTC)}
	srv := httptest.NewServer(r.f)
	t.Cleanup(srv.Close)
	r.Engine = New(&config.Config{DataDir: t.TempDir(), Language: lang, URL: "https://s.example",
		Actions: config.Actions{"go": {Label: "Restart A", Method: "POST", URL: srv.URL + "/act"}}}, r.w)
	r.tg = &Telegram{API: srv.URL, Token: "T", Chat: 7, Client: srv.Client()}
	r.now = func() time.Time { return r.clock }
	return r
}

func (r *rig) run(d time.Duration, down string) {
	r.w.down(down)
	for i := time.Duration(0); i < d; i += lookEvery {
		r.clock = r.clock.Add(lookEvery)
		r.look(context.Background())
	}
}

func TestManyFailuresAreOneMessage(t *testing.T) {
	r := setup(t, "en")
	r.run(20*time.Second, "a")
	r.run(10*time.Second, "abc")
	if len(r.f.calls) != 0 {
		t.Fatalf("too early: %v", r.f.calls)
	}
	r.run(time.Minute, "abcde")
	if len(r.f.calls) != 1 || r.f.calls[0] != "sendRichMessage" || r.f.bodies[0]["disable_notification"] != false {
		t.Fatalf("one message with sound: %v", r.f.calls)
	}
	if h := r.f.html(0); !strings.Contains(h, "5 services are not responding") || !strings.Contains(h, "<details><summary>Full list") {
		t.Error(h)
	}
	r.run(20*time.Second, "d")
	if len(r.f.calls) != 2 || r.f.calls[1] != "editMessageText" || !strings.Contains(r.f.html(1), "d is not responding") || !strings.Contains(r.f.html(1), "4 back") {
		t.Fatalf("an edit: %v", r.f.calls)
	}
	r.run(2*time.Minute, "")
	if len(r.f.calls) != 3 || !strings.Contains(r.f.html(2), "Everything works again") || r.st.Event != nil || len(r.st.Old) != 0 {
		t.Fatalf("over, by an edit: %v", r.f.calls)
	}
	if ev := r.Events(); len(ev) != 1 || !ev[0].Ended || len(ev[0].Hits) != 5 {
		t.Errorf("%+v", ev)
	}
}

func TestBlipIsNotTold(t *testing.T) {
	r := setup(t, "en")
	r.run(20*time.Second, "b")
	r.run(3*time.Minute, "")
	if len(r.f.calls) != 0 || len(r.Events()) != 0 {
		t.Fatalf("%v", r.f.calls)
	}
}

func TestFlappingStaysOneMessage(t *testing.T) {
	r := setup(t, "en")
	for i := 0; i < 5; i++ {
		r.run(time.Minute, "b")
		r.run(40*time.Second, "")
	}
	sent := 0
	for _, c := range r.f.calls {
		if c == "sendRichMessage" {
			sent++
		}
	}
	if sent != 1 {
		t.Errorf("%v", r.f.calls)
	}
}

func TestOutageWithoutInternetIsToldLater(t *testing.T) {
	r := setup(t, "ru")
	r.f.fail = true
	r.run(10*time.Minute, "abc")
	r.f.fail = false
	r.run(3*time.Minute, "")
	if len(r.f.calls) != 1 || r.f.bodies[0]["disable_notification"] != true {
		t.Fatalf("%v", r.f.calls)
	}
	last := r.f.html(len(r.f.bodies) - 1)
	if !strings.Contains(last, "Всё снова работает") || !strings.Contains(last, "10 мин") {
		t.Error(last)
	}
}

func TestLongOutageEndsWithAReply(t *testing.T) {
	r := setup(t, "ru")
	r.run(7*time.Minute, "a")
	r.run(2*time.Minute, "")
	if n := len(r.f.calls); r.f.calls[n-1] != "sendMessage" || !strings.Contains(r.f.bodies[n-1]["text"].(string), "Простой 7 мин") {
		t.Errorf("%v %v", r.f.calls, r.f.bodies[n-1])
	}
}

func TestPlainWhenRichIsRefused(t *testing.T) {
	r := setup(t, "en")
	r.f.noRich = true
	r.run(time.Minute, "a")
	if len(r.f.calls) != 1 || r.f.calls[0] != "sendMessage" || !strings.Contains(r.f.bodies[0]["text"].(string), "<b>🔴 a is not responding</b>") {
		t.Errorf("%v %v", r.f.calls, r.f.bodies)
	}
}

func TestActionNeedsASecondPressAndAnOutage(t *testing.T) {
	r := setup(t, "en")
	r.run(time.Minute, "a")
	if k, _ := json.Marshal(r.f.bodies[0]["reply_markup"]); !strings.Contains(string(k), "ask:go") {
		t.Fatal(string(k))
	}
	r.press(context.Background(), "ask:go", 101)
	if r.f.calls[len(r.f.calls)-1] != "editMessageReplyMarkup" {
		t.Fatal(r.f.calls)
	}
	if s, _ := r.press(context.Background(), "do:go", 101); s != "Sent: Restart A" || r.f.calls[len(r.f.calls)-1] != "act" {
		t.Error(s, r.f.calls)
	}
	r.run(2*time.Minute, "")
	n := len(r.f.calls)
	if s, _ := r.press(context.Background(), "do:go", 101); s != "It works already" || r.f.calls[len(r.f.calls)-1] == "act" {
		t.Error(s, r.f.calls[n:])
	}
}

func TestCheckNow(t *testing.T) {
	r := setup(t, "en")
	r.run(time.Minute, "ab")
	if s, win := r.press(context.Background(), "check", 101); s != "Back: 1. Not answering: a" || !win || len(r.w.refreshed) != 2 {
		t.Error(s, r.w.refreshed)
	}
}

func TestStrangersAreIgnored(t *testing.T) {
	r := setup(t, "en")
	var u update
	_ = json.Unmarshal([]byte(`{"message":{"text":"/status","chat":{"id":8}}}`), &u)
	r.handle(context.Background(), u)
	_ = json.Unmarshal([]byte(`{"callback_query":{"id":"1","data":"mute","message":{"message_id":1,"chat":{"id":8}}}}`), &u)
	r.handle(context.Background(), u)
	if len(r.f.calls) != 0 || r.quiet() {
		t.Error(r.f.calls)
	}
}

func TestCertificateIsToldOncePerThreshold(t *testing.T) {
	r := setup(t, "en")
	day := func(d int) {
		r.w.down("")
		r.w.list[0].Cert, r.w.list[0].Host = &d, "x.com"
		for range 2 { // seen, and told once every host had its turn
			r.clock = r.clock.Add(time.Hour)
			r.look(context.Background())
		}
	}
	for d := 30; d > 0; d-- {
		day(d)
	}
	if len(r.f.calls) != 3 || !strings.Contains(r.f.html(0), "expires in 21 days") {
		t.Errorf("%v", r.f.calls)
	}
}

func TestStateSurvivesARestart(t *testing.T) {
	r := setup(t, "en")
	r.run(time.Minute, "a")
	again := New(&config.Config{DataDir: strings.TrimSuffix(r.file, "/events.json"), Language: "en"}, r.w)
	if again.st.Event == nil || again.st.Event.MsgID != 101 || len(again.Events()) != 1 {
		t.Errorf("%+v", again.st.Event)
	}
}

func TestWebhookHearsTheBeginningAndTheEnd(t *testing.T) {
	r := setup(t, "en")
	r.webhook, r.tg = r.tg.API+"/hook", nil
	r.run(3*time.Minute, "ab")
	r.run(3*time.Minute, "")
	if len(r.f.calls) != 2 || r.f.bodies[0]["event"] != "down" || r.f.bodies[1]["event"] != "up" {
		t.Errorf("%v %v", r.f.calls, r.f.bodies)
	}
}

func TestDiskIsNotCalledSilent(t *testing.T) {
	w := languages["en"]
	e := &Event{Hits: map[string]*Hit{"NAS /data": {Name: "NAS /data", Kind: "disk"}, "a": {Name: "a", Kind: "http"}}}
	if s := w.title(e); s != "2 problems" {
		t.Error(s)
	}
	delete(e.Hits, "a")
	if s := w.title(e); s != "NAS /data is almost full" {
		t.Error(s)
	}
	for l, x := range languages { // every language has every phrase
		for k := range w.down {
			if x.down[k] == "" || x.up[k] == "" {
				t.Errorf("%s: %q", l, k)
			}
		}
	}
}

func TestWebhookHearsTheEndOnceWhileTelegramIsUnreachable(t *testing.T) {
	r := setup(t, "en")
	var heard []string
	hook := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
		var in map[string]any
		_ = json.NewDecoder(req.Body).Decode(&in)
		heard = append(heard, in["event"].(string))
	}))
	defer hook.Close()
	r.webhook = hook.URL
	r.run(2*time.Minute, "a")
	r.f.fail = true
	r.run(5*time.Minute, "")
	if len(heard) != 2 || heard[0] != "down" || heard[1] != "up" {
		t.Fatalf("%d: %v", len(heard), heard)
	}
	r.f.fail = false
	r.run(time.Minute, "")
	if len(heard) != 2 || len(r.st.Old) != 0 {
		t.Errorf("%v, %d left", heard, len(r.st.Old))
	}
}

// The checks of the disks appear only once a machine has been read.
func TestARestartDoesNotCallWhatIsNotThereYetBack(t *testing.T) {
	r := setup(t, "en")
	disk := check.Status{Name: "NAS /data", Kind: "disk", Known: true}
	look := func(d time.Duration, list ...check.Status) {
		r.w.list = list
		for i := time.Duration(0); i < d; i += lookEvery {
			r.clock = r.clock.Add(lookEvery)
			r.look(context.Background())
		}
	}
	look(time.Minute, disk)
	again := New(&config.Config{DataDir: strings.TrimSuffix(r.file, "/events.json"), Language: "en"}, r.w)
	again.tg, again.now, again.url, again.actions = r.tg, r.now, r.url, r.actions
	r.Engine = again
	sent := len(r.f.calls)
	look(20 * time.Second)
	if len(r.f.calls) != sent || r.st.Event == nil || r.st.Event.down() != 1 {
		t.Fatalf("%v, %+v", r.f.calls[sent:], r.st.Event)
	}
	look(10*time.Second, disk)
	// one that really is gone from the config cannot come back
	look(2 * time.Minute)
	if r.st.Event != nil {
		t.Errorf("still going on: %+v", r.st.Event.Hits)
	}
}

func TestStatusCountsWhatItLists(t *testing.T) {
	rich, _ := languages["en"].status([]check.Status{{Name: "a", Known: true, Up: true}, {Name: "new"}}, time.Time{}, time.Now())
	if !strings.Contains(rich, "1 service ·") {
		t.Error(rich)
	}
}

func TestAnyWordInAPrivateChatAsksForTheStatus(t *testing.T) {
	r := setup(t, "en")
	r.w.down("")
	r.look(context.Background())
	var u update
	_ = json.Unmarshal([]byte(`{"message":{"text":"how is it","chat":{"id":7}}}`), &u)
	r.handle(context.Background(), u)
	if len(r.f.calls) != 1 || !strings.Contains(r.f.html(0), "Everything works") {
		t.Fatal(r.f.calls)
	}
	// a group talks about other things
	r.tg.Chat = -100
	u.Message.Chat.ID = -100
	r.handle(context.Background(), u)
	if len(r.f.calls) != 1 {
		t.Error(r.f.calls)
	}
}

func TestSlowInternetIsNamed(t *testing.T) {
	e := &Event{Hits: map[string]*Hit{"Internet speed": {Name: "Internet speed", Kind: "speed"}}}
	for lang, want := range map[string][2]string{"en": {"Internet speed is low", "Internet speed is normal again"}, "ru": {"Internet speed: ниже нормы", "Internet speed: снова в норме"}} {
		w := languages[lang]
		e.Hits["Internet speed"].Up = time.Time{}
		if s := w.title(e); s != want[0] {
			t.Error(s)
		}
		e.Hits["Internet speed"].Up = time.Now()
		if s := w.title(e); s != want[1] {
			t.Error(s)
		}
	}
}

func (f *fakeTG) sent() (n int) {
	for _, c := range f.calls {
		if c == "sendRichMessage" {
			n++
		}
	}
	return
}

// An edit makes no sound: one forgotten service must not hide all that fails
// after it.
func TestALaterFailureIsAMessageOfItsOwn(t *testing.T) {
	r := setup(t, "en")
	r.run(time.Hour, "f")
	r.run(20*time.Second, "af")
	r.run(time.Minute, "abf")
	if n := len(r.f.calls); r.f.sent() != 2 || r.f.calls[n-1] != "sendRichMessage" || r.f.bodies[n-1]["disable_notification"] != false || !strings.Contains(r.f.html(n-1), "3 services are not responding") {
		t.Fatalf("%v", r.f.calls)
	}
	// a blip meanwhile is not told
	r.run(10*time.Minute, "abf")
	r.run(20*time.Second, "abcf")
	r.run(10*time.Minute, "abf")
	if r.f.sent() != 2 {
		t.Errorf("a blip: %v", r.f.calls)
	}
	// but it must not hide what comes right after it, the same service or another
	r.run(20*time.Second, "abcf")
	r.run(90*time.Second, "abf")
	r.run(time.Minute, "abcf")
	if r.f.sent() != 3 {
		t.Errorf("after a blip: %v", r.f.calls)
	}
	r.run(6*time.Minute, "abcf")
	r.run(20*time.Second, "abcdf")
	r.run(90*time.Second, "abcf")
	r.run(time.Minute, "abcef")
	if r.f.sent() != 4 {
		t.Errorf("another after a blip: %v", r.f.calls)
	}
	r.run(10*time.Minute, "abf")
	// what worked for a while and fails again is news too
	r.run(10*time.Minute, "bf")
	r.run(time.Minute, "abf")
	if r.f.sent() != 5 {
		t.Errorf("again: %v", r.f.calls)
	}
	r.run(3*time.Minute, "")
	if r.st.Event != nil || r.f.sent() != 5 {
		t.Errorf("the end: %v", r.f.calls)
	}
}

func TestTheReasonIsTold(t *testing.T) {
	for _, x := range []struct{ kind, why, down, up string }{
		{"push", "reported a failure: no handshake", "x: сообщает о сбое", "x: снова в порядке"},
		{"push", "no report in time", "x: нет отчёта", "x: отчёт пришёл"},
		{"disk", "91 % full", "x: диск почти заполнен", "x: место снова есть"},
		{"disk", "can only be read", "x: диск только для чтения", "x: на диск снова можно писать"},
		{"disk", "not mounted", "x: диск пропал", "x: диск снова на месте"},
		{"speed", "120 Mbit/s", "x: ниже нормы", "x: снова в норме"},
		{"speed", "download: no answer in time", "x: не измеряется", "x: снова измеряется"},
		{"http", "status <502>", "x не отвечает", "x снова работает"},
	} {
		h := &Hit{Name: "x", Kind: x.kind, Why: x.why}
		e, w := &Event{Hits: map[string]*Hit{"x": h}}, languages["ru"]
		rich, _ := w.event(e)
		if s := w.title(e); s != x.down || !strings.Contains(rich, " · "+strings.NewReplacer("<", "&lt;", ">", "&gt;").Replace(x.why)) {
			t.Error(s, rich)
		}
		h.Up = time.Now()
		if s := w.title(e); s != x.up {
			t.Error(s)
		}
	}
}

func TestWhatMayBeOffIsNotTold(t *testing.T) {
	r := setup(t, "en")
	r.w.down("b")
	r.w.list[1].Optional = true
	for range 60 {
		r.clock = r.clock.Add(lookEvery)
		r.look(context.Background())
	}
	if len(r.f.calls) != 0 || len(r.Events()) != 0 || !r.Alive() {
		t.Error(r.f.calls)
	}
}

func TestARestartKeepsTheReason(t *testing.T) {
	r := setup(t, "en")
	r.w.down("a")
	for _, why := range []string{"status 502", ""} {
		r.w.list[0].Error = why
		r.clock = r.clock.Add(time.Minute)
		r.look(context.Background())
	}
	if h := r.st.Event.Hits["a"]; h.Why != "status 502" {
		t.Errorf("%+v", h)
	}
}

func TestWhatIsNoLongerWatchedDidNotComeBack(t *testing.T) {
	r := setup(t, "en")
	r.run(7*time.Minute, "a")
	r.w.down("")
	r.w.list = slices.DeleteFunc(r.w.list, func(s check.Status) bool { return s.Name == "a" })
	for range 60 {
		r.clock = r.clock.Add(lookEvery)
		r.look(context.Background())
	}
	n := len(r.f.calls)
	if r.f.calls[n-1] != "editMessageText" || !strings.Contains(r.f.html(n-1), "a is no longer watched") {
		t.Errorf("%v %v", r.f.calls, r.f.bodies[n-1])
	}
}
