package alert

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sidun-av/steady/internal/check"
	"github.com/sidun-av/steady/internal/config"
)

const (
	lookEvery  = 2 * time.Second
	settle     = 40 * time.Second // from the first failure to the message: what falls together is told together
	calm       = 70 * time.Second // everything must stay up this long for the event to be over
	longEvent  = 5 * time.Minute  // the end of a longer one is a message of its own
	keep       = 200              // events remembered
	retryAfter = 15 * time.Second // after a message that did not go out
	late       = 5 * time.Minute  // what fails so long after the last message is news: a message of its own
	stuck      = 5 * time.Minute  // without a look: something hangs
	appear     = time.Minute      // after a start some checks are not there yet: a disk waits for its machine
)

// Hit is one check of an event.
type Hit struct {
	Name string    `json:"name"`
	Kind string    `json:"kind"`
	Down time.Time `json:"down"`
	Up   time.Time `json:"up"` // zero while it is down
	Why  string    `json:"why,omitempty"`
	Gone bool      `json:"gone,omitempty"` // it did not come back: nobody watches it any more
}

// Event is one outage, from the first failure to the last recovery.
type Event struct {
	Start  time.Time       `json:"start"`
	LastUp time.Time       `json:"last_up"` // when the last one came back; zero while any is down
	Hits   map[string]*Hit `json:"hits"`
	Told   bool            `json:"told"`
	Hook   bool            `json:"hook"`              // the webhook knows of the beginning
	HookUp bool            `json:"hook_up,omitempty"` // and of the end
	MsgID  int             `json:"msg_id,omitempty"`
	Shown  string          `json:"shown,omitempty"` // what the message shows now
	Late   bool            `json:"late,omitempty"`  // everything was back before the first message could go out
	Ended  bool            `json:"ended"`
	News   time.Time       `json:"news,omitzero"`  // when a message last made a sound
	Again  time.Time       `json:"again,omitzero"` // since when something that failed late is down: it waits for a message of its own

	MailID   string `json:"mail_id,omitempty"` // of the first letter: the others belong to it
	Mailed   bool   `json:"mailed,omitempty"`  // the beginning is in the queue, or told
	MailedUp bool   `json:"mailed_up,omitempty"`
}

func (e *Event) down() int {
	n := 0
	for _, h := range e.Hits {
		if h.Up.IsZero() {
			n++
		}
	}
	return n
}

type state struct {
	Event *Event         `json:"event"`
	Old   []*Event       `json:"old"` // ended, the last message still has to go out
	Log   []*Event       `json:"log"` // ended, newest last
	Muted time.Time      `json:"muted"`
	Certs map[string]int `json:"certs"` // host → the threshold already told

	Mail      []letter       `json:"mail,omitempty"` // still has to go out, oldest first
	MailCerts map[string]int `json:"mail_certs,omitempty"`
}

// Checks is what the engine needs from the checks.
type Checks interface {
	List() []check.Status
	Ask(ctx context.Context, name string) bool
	Refresh(names ...string)
}

// Engine follows the checks and tells about outages.
type Engine struct {
	mu      sync.Mutex
	st      state
	file    string
	saved   []byte
	list    []check.Status
	checks  Checks
	tg      *Telegram // nil: none
	mail    *Mail     // nil: none
	sending string    // the letter on its way
	webhook string
	url     string
	actions config.Actions
	w       words
	now     func() time.Time
	client  *http.Client
	retry   time.Time    // nothing is sent before: the last try failed
	started time.Time    // the first look
	expires [2]time.Time // since when Telegram and the mail have certificates to tell of
	looked  atomic.Int64 // unix seconds of the last look that came to its end

	viewMu sync.Mutex // the page must not wait for Telegram
	view   []*Event
}

// New prepares the engine from the config.
func New(c *config.Config, checks Checks) *Engine {
	e := &Engine{file: filepath.Join(c.DataDir, "events.json"), checks: checks, webhook: c.Webhook, url: c.URL, actions: c.Actions,
		mail: newMail(c.Email), w: languages[c.Language], now: time.Now, client: &http.Client{Timeout: 20 * time.Second}}
	if c.Telegram.Token != "" {
		chat, _ := strconv.ParseInt(c.Telegram.Chat, 10, 64) // checked by config
		e.tg = &Telegram{API: "https://api.telegram.org", Token: c.Telegram.Token, Chat: chat, Client: &http.Client{Timeout: 70 * time.Second}}
	}
	if b, err := os.ReadFile(e.file); err == nil {
		if err := json.Unmarshal(b, &e.st); err != nil {
			log.Printf("%s: %v", e.file, err)
		}
	}
	e.publish()
	return e
}

// Run follows the checks until ctx ends.
func (b *Engine) Run(ctx context.Context) {
	if b.tg != nil {
		go b.listen(ctx)
	}
	if b.mail != nil {
		go b.post(ctx)
	}
	t := time.NewTicker(lookEvery)
	defer t.Stop()
	for {
		b.look(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (b *Engine) look(ctx context.Context) {
	// what may be off and is off is not there: nobody has to hear of it
	list := slices.DeleteFunc(b.checks.List(), check.Status.Off)
	b.mu.Lock()
	defer b.mu.Unlock()
	defer func() { b.looked.Store(time.Now().Unix()) }()
	b.list = list
	b.step(list)
	b.letters()
	b.publish()
	if b.now().After(b.retry) {
		b.sync(ctx)
	}
	b.save()
}

// Alive says that the checks are still being looked at.
func (b *Engine) Alive() bool { return time.Since(time.Unix(b.looked.Load(), 0)) < stuck }

// step moves the event on. It only changes the state; sync tells the world.
func (b *Engine) step(list []check.Status) {
	now := b.now()
	if b.started.IsZero() {
		b.started = now
	}
	e := b.st.Event
	seen := map[string]bool{}
	for _, m := range list {
		seen[m.Name] = true
		if !m.Known {
			continue
		}
		if !m.Up {
			if e == nil {
				e = &Event{Start: now, Hits: map[string]*Hit{}}
				b.st.Event = e
			}
			h := e.Hits[m.Name]
			if h == nil || !h.Up.IsZero() && now.Sub(h.Up) > late { // not one that comes and goes
				h = &Hit{Name: m.Name, Kind: m.Kind, Down: now}
				e.Hits[m.Name] = h
			}
			h.Up, h.Gone = time.Time{}, false
			if m.Error != "" { // after a restart it is not known at once
				h.Why = m.Error
			}
		} else if e != nil {
			if h := e.Hits[m.Name]; h != nil && h.Up.IsZero() {
				h.Up = now
			}
		}
	}
	if e == nil {
		return
	}
	for name, h := range e.Hits {
		if !seen[name] && h.Up.IsZero() && now.Sub(b.started) >= appear {
			h.Up, h.Gone = now, true // taken out of the config: it cannot come back
		}
	}
	if e.down() > 0 {
		e.LastUp = time.Time{}
	} else if e.LastUp.IsZero() {
		e.LastUp = now
	}
	if !e.Told {
		if !e.LastUp.IsZero() && e.LastUp.Sub(e.Start) < settle {
			b.st.Event = nil // a blip
			return
		}
		e.Told = now.Sub(e.Start) >= settle
	}
	if e.Told && e.News.IsZero() {
		e.News = now
	}
	// an edit makes no sound: something that has been down for days must not
	// hide the next failure
	fresh := false
	for _, h := range e.Hits {
		fresh = fresh || e.Told && h.Up.IsZero() && h.Down.Sub(e.News) > late
	}
	switch {
	case !fresh:
		e.Again = time.Time{} // nothing, or a blip
	case e.Again.IsZero():
		e.Again = now
	case now.Sub(e.Again) >= settle:
		e.MsgID, e.Shown, e.Hook, e.Mailed = 0, "", false, false
		e.News, e.Again = now, time.Time{}
	}
	if !e.LastUp.IsZero() && now.Sub(e.LastUp) >= calm {
		e.Ended = true
		b.st.Event = nil
		b.st.Old = append(b.st.Old, e)
		b.st.Log = append(b.st.Log, e)
		if n := len(b.st.Log) - keep; n > 0 {
			b.st.Log = b.st.Log[n:]
		}
	}
}

// sync brings the messages to the state. What fails is tried again on the
// next round, so an outage of the internet is told once it is back.
func (b *Engine) sync(ctx context.Context) {
	if e := b.st.Event; e != nil && e.Told {
		b.show(ctx, e)
	}
	var left []*Event
	for _, e := range b.st.Old {
		if !b.show(ctx, e) {
			left = append(left, e)
			continue
		}
		if d := e.LastUp.Sub(e.Start); b.tg != nil && !e.Late && d >= longEvent && slices.ContainsFunc(e.Sorted(), func(h *Hit) bool { return !h.Gone }) {
			if err := b.tg.reply(ctx, e.MsgID, fmt.Sprintf(b.w.recovered, b.w.span(d)), b.quiet()); err != nil {
				log.Printf("telegram: %v", err)
			}
		}
		e.Shown = ""
	}
	b.st.Old = left
	if b.tg != nil {
		b.certs(ctx)
	}
}

func (b *Engine) quiet() bool { return b.now().Before(b.st.Muted) }

func (b *Engine) show(ctx context.Context, e *Event) bool {
	ok := true
	if b.webhook != "" && (!e.Hook || e.Ended && !e.HookUp) {
		if err := b.hook(ctx, e); err != nil {
			log.Printf("webhook: %v", err)
			b.retry = b.now().Add(retryAfter)
			// a hook that is gone must not hold the event forever
			ok = b.now().Sub(e.Start) > 24*time.Hour
		} else {
			e.Hook, e.HookUp = true, e.Ended
		}
	}
	if b.tg == nil {
		return ok
	}
	rich, plain := b.w.event(e)
	keys := b.keys(e)
	k, _ := json.Marshal(keys)
	want := rich + string(k)
	if e.MsgID != 0 && e.Shown == want {
		return ok
	}
	if e.MsgID == 0 {
		// one that is over before it could be told makes no sound
		id, err := b.tg.send(ctx, rich, plain, keys, b.quiet() || e.down() == 0)
		if err != nil {
			log.Printf("telegram: %v", err)
			b.retry = b.now().Add(retryAfter)
			return false
		}
		e.MsgID, e.Late = id, e.down() == 0
	} else if err := b.tg.edit(ctx, e.MsgID, rich, plain, keys); err != nil {
		log.Printf("telegram: %v", err)
		b.retry = b.now().Add(retryAfter)
		return false
	}
	log.Printf("message %d: %s", e.MsgID, b.w.title(e))
	e.Shown = want
	return ok
}

// hook tells the webhook about the beginning and the end.
func (b *Engine) hook(ctx context.Context, e *Event) error {
	type svc struct {
		Name string     `json:"name"`
		Why  string     `json:"why,omitempty"`
		Down time.Time  `json:"down"`
		Up   *time.Time `json:"up,omitempty"`
	}
	msg := struct {
		Event    string    `json:"event"` // "down", "up"
		Title    string    `json:"title"`
		Start    time.Time `json:"start"`
		Services []svc     `json:"services"`
	}{Event: "down", Title: b.w.title(e), Start: e.Start}
	if e.Ended {
		msg.Event = "up"
	}
	for _, h := range e.Sorted() {
		x := svc{Name: h.Name, Why: h.Why, Down: h.Down}
		if !h.Up.IsZero() {
			x.Up = &h.Up
		}
		msg.Services = append(msg.Services, x)
	}
	j, _ := json.Marshal(msg)
	return b.request(ctx, http.MethodPost, b.webhook, map[string]string{"Content-Type": "application/json"}, j)
}

func (b *Engine) request(ctx context.Context, method, url string, head map[string]string, body []byte) error {
	req, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	for k, v := range head {
		req.Header.Set(k, v)
	}
	res, err := b.client.Do(req)
	if err != nil {
		return fmt.Errorf("%s", bare(err))
	}
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 1<<20))
	if res.StatusCode >= 300 {
		return fmt.Errorf("status %d", res.StatusCode)
	}
	return nil
}

// expiring are the certificates to warn about, by the days they are still good
// for: three times, 21, 14 and 7 days before. told is what was said already;
// the answer has the new threshold of every host.
func (b *Engine) expiring(told map[string]int) map[int]map[string]int {
	lowest := map[string]int{}
	for _, m := range b.list {
		if m.Cert == nil {
			continue
		}
		if d, ok := lowest[m.Host]; !ok || *m.Cert < d {
			lowest[m.Host] = *m.Cert
		}
	}
	at := map[int]map[string]int{} // often one certificate for many hosts
	for h, d := range lowest {
		l := 0
		for _, t := range []int{21, 14, 7} {
			if d <= t {
				l = t
			}
		}
		if l == 0 {
			delete(told, h)
			continue
		}
		if x := told[h]; x == 0 || l < x {
			if at[d] == nil {
				at[d] = map[string]int{}
			}
			at[d][h] = l
		}
	}
	return at
}

// together waits until every host had its turn: they are asked one by one, and
// one certificate for all of them is one message.
func (b *Engine) together(at map[int]map[string]int, since *time.Time) map[int]map[string]int {
	switch now := b.now(); {
	case len(at) == 0:
		*since = time.Time{}
	case since.IsZero():
		*since = now
	case now.Sub(*since) >= late:
		return at
	}
	return nil
}

func hostsOf(m map[string]int) []string { return slices.Sorted(maps.Keys(m)) }

func (b *Engine) certs(ctx context.Context) {
	if b.st.Certs == nil {
		b.st.Certs = map[string]int{}
	}
	for d, hosts := range b.together(b.expiring(b.st.Certs), &b.expires[0]) {
		rich, plain := b.w.cert(d, hostsOf(hosts))
		if _, err := b.tg.send(ctx, rich, plain, nil, b.quiet()); err != nil {
			log.Printf("telegram: %v", err)
			b.retry = b.now().Add(retryAfter)
			continue
		}
		for h, l := range hosts {
			b.st.Certs[h] = l
		}
	}
}

// Test sends one message through everything that is set up and says how it
// went.
func (b *Engine) Test(ctx context.Context) error {
	var errs []error
	tell := func(what string, err error) {
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", what, err))
			return
		}
		fmt.Printf("%s: sent\n", what)
	}
	if b.tg != nil {
		_, err := b.tg.send(ctx, "<h3>"+b.w.test+"</h3><p>"+b.w.testSub+"</p>", "<b>"+b.w.test+"</b>\n"+b.w.testSub, nil, false)
		tell("telegram", err)
	}
	if b.mail != nil {
		tell("email", b.mail.send(ctx, letter{ID: b.mail.id(), At: b.now(), Subject: b.w.test, HTML: page(b.w.test, "", b.w.testSub, "", b.w.panel, b.url), Text: b.w.testSub}))
	}
	if b.tg == nil && b.mail == nil {
		return errors.New("neither telegram nor email is set up")
	}
	return errors.Join(errs...)
}

// publish copies the events for the page.
func (b *Engine) publish() {
	var out []*Event
	if e := b.st.Event; e != nil {
		c := *e
		c.Hits = map[string]*Hit{}
		for k, h := range e.Hits {
			x := *h
			c.Hits[k] = &x
		}
		out = append(out, &c)
	}
	for i := len(b.st.Log) - 1; i >= 0; i-- {
		c := *b.st.Log[i] // ended: its hits do not change any more
		out = append(out, &c)
	}
	b.viewMu.Lock()
	b.view = out
	b.viewMu.Unlock()
}

// Events returns the outages, newest first; a present one has no end.
func (b *Engine) Events() []*Event {
	b.viewMu.Lock()
	defer b.viewMu.Unlock()
	return b.view
}

func (b *Engine) save() {
	j, err := json.Marshal(b.st)
	if err != nil || bytes.Equal(j, b.saved) {
		return
	}
	if err := check.WriteFile(b.file, j); err != nil {
		log.Printf("state: %v", err)
		return
	}
	b.saved = j
}
