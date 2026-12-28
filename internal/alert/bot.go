package alert

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/url"
	"strings"
	"sync"
	"time"
)

// bare drops the address from a network error: it may hold a secret.
func bare(err error) string {
	var u *url.Error
	if errors.As(err, &u) {
		err = u.Err
	}
	return err.Error()
}

// offered are the actions of the checks that are down.
func (b *Engine) offered(e *Event) []string {
	var out []string
	seen := map[string]bool{}
	for _, m := range b.list {
		h := e.Hits[m.Name]
		if h != nil && h.Up.IsZero() && m.Action != "" && !seen[m.Action] {
			seen[m.Action] = true
			out = append(out, m.Action)
		}
	}
	return out
}

func (b *Engine) open() []Key {
	if b.url == "" {
		return nil
	}
	return []Key{{Text: b.w.panel, URL: b.url}}
}

func (b *Engine) keys(e *Event) [][]Key {
	if e.down() == 0 {
		return nil
	}
	mute := Key{Text: b.w.mute, Data: "mute"}
	if b.quiet() {
		mute = Key{Text: b.w.unmute, Data: "unmute"}
	}
	keys := [][]Key{{{Text: b.w.check, Data: "check", Style: "primary"}, mute}}
	// many at once is not about one of them: a restart would not help
	if a := b.offered(e); len(a) > 0 && len(a) <= 2 {
		var row []Key
		for _, x := range a {
			row = append(row, Key{Text: b.actions[x].Label, Data: "ask:" + x})
		}
		keys = append(keys, row)
	}
	if o := b.open(); o != nil {
		keys = append(keys, o)
	}
	return keys
}

type update struct {
	ID      int `json:"update_id"`
	Message *struct {
		Text string `json:"text"`
		Chat struct {
			ID int64 `json:"id"`
		} `json:"chat"`
	} `json:"message"`
	Callback *struct {
		ID      string `json:"id"`
		Data    string `json:"data"`
		Message *struct {
			ID   int `json:"message_id"`
			Chat struct {
				ID int64 `json:"id"`
			} `json:"chat"`
		} `json:"message"`
	} `json:"callback_query"`
}

// listen takes commands and button presses from the one chat it knows.
func (b *Engine) listen(ctx context.Context) {
	set, offset := false, 0
	for ctx.Err() == nil {
		if !set {
			set = b.tg.call(ctx, "setMyCommands", map[string]any{"commands": []map[string]string{
				{"command": "status", "description": b.w.cmdStatus},
				{"command": "mute", "description": b.w.cmdMute},
				{"command": "unmute", "description": b.w.unmute},
			}}, nil) == nil
		}
		var ups []update
		err := b.tg.call(ctx, "getUpdates", map[string]any{"offset": offset, "timeout": 50, "allowed_updates": []string{"message", "callback_query"}}, &ups)
		if err != nil {
			if ctx.Err() == nil {
				log.Printf("telegram: %v", err)
			}
			select {
			case <-ctx.Done():
			case <-time.After(10 * time.Second):
			}
			continue
		}
		for _, u := range ups {
			offset = u.ID + 1
			b.handle(ctx, u)
		}
	}
}

func (b *Engine) handle(ctx context.Context, u update) {
	switch {
	case u.Message != nil && u.Message.Chat.ID == b.tg.Chat:
		b.command(ctx, strings.TrimSpace(u.Message.Text))
	case u.Callback != nil && u.Callback.Message != nil && u.Callback.Message.Chat.ID == b.tg.Chat:
		text, alert := b.press(ctx, u.Callback.Data, u.Callback.Message.ID)
		b.tg.toast(ctx, u.Callback.ID, text, alert)
	}
}

func (b *Engine) mute(ctx context.Context, d time.Duration) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.st.Muted = b.now().Add(d)
	b.sync(ctx)
	b.save()
	if d <= 0 {
		return b.w.sound
	}
	return b.w.muted
}

func (b *Engine) command(ctx context.Context, text string) {
	cmd, _, _ := strings.Cut(strings.Fields(text + " ?")[0], "@")
	var err error
	switch cmd {
	case "/mute":
		t := b.mute(ctx, time.Hour)
		_, err = b.tg.send(ctx, "<p>"+t+"</p>", t, nil, true)
	case "/unmute":
		t := b.mute(ctx, 0)
		_, err = b.tg.send(ctx, "<p>"+t+"</p>", t, nil, true)
	case "/status", "/start":
		err = b.status(ctx)
	default:
		if b.tg.Chat > 0 { // a private chat: whatever is asked, this is the answer
			err = b.status(ctx)
		}
	}
	if err != nil {
		log.Printf("telegram: %v", err)
	}
}

// status answers with everything that is watched.
func (b *Engine) status(ctx context.Context) error {
	b.mu.Lock()
	rich, plain := b.w.status(b.list, b.st.Muted, b.now())
	b.mu.Unlock()
	var keys [][]Key
	if o := b.open(); o != nil {
		keys = [][]Key{o}
	}
	_, err := b.tg.send(ctx, rich, plain, keys, true)
	return err
}

// press answers a button with a short text; true shows it as a window.
func (b *Engine) press(ctx context.Context, data string, msg int) (string, bool) {
	what, arg, _ := strings.Cut(data, ":")
	switch what {
	case "mute":
		return b.mute(ctx, time.Hour), false
	case "unmute":
		return b.mute(ctx, 0), false
	case "check":
		return b.check(ctx), true
	case "ask":
		a, ok := b.actions[arg]
		if !ok {
			return b.w.stale, false
		}
		// the same message asks, so a slip of the finger starts nothing
		return b.swapKeys(ctx, msg, [][]Key{{{Text: a.Label, Data: "do:" + arg, Style: "danger"}, {Text: b.w.cancel, Data: "back"}}}), false
	case "back":
		return b.back(ctx, msg), false
	case "do":
		return b.act(ctx, arg, msg), false
	}
	return b.w.stale, false
}

func (b *Engine) swapKeys(ctx context.Context, msg int, keys [][]Key) string {
	if err := b.tg.call(ctx, "editMessageReplyMarkup", map[string]any{"chat_id": b.tg.Chat, "message_id": msg, "reply_markup": markup(keys)}, nil); err != nil {
		log.Printf("telegram: %v", err)
		return b.w.retry
	}
	return ""
}

// back puts the usual buttons under the message again.
func (b *Engine) back(ctx context.Context, msg int) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if e := b.st.Event; e != nil && e.MsgID == msg {
		return b.swapKeys(ctx, msg, b.keys(e))
	}
	return b.swapKeys(ctx, msg, nil)
}

func (b *Engine) act(ctx context.Context, name string, msg int) string {
	b.back(ctx, msg)
	b.mu.Lock()
	ok := false
	if e := b.st.Event; e != nil {
		for _, x := range b.offered(e) { // only for what is down now
			ok = ok || x == name
		}
	}
	b.mu.Unlock()
	if !ok {
		return b.w.working
	}
	a := b.actions[name]
	log.Printf("action %s asked in Telegram", name)
	if err := b.request(ctx, a.Method, a.URL, a.Headers, []byte(a.Body)); err != nil {
		log.Printf("action %s: %v", name, err)
		return fmt.Sprintf(b.w.refused, err)
	}
	return fmt.Sprintf(b.w.sent, a.Label)
}

// check asks what is down directly, now.
func (b *Engine) check(ctx context.Context) string {
	b.mu.Lock()
	var names []string
	if e := b.st.Event; e != nil {
		for _, h := range e.Sorted() {
			if h.Up.IsZero() {
				names = append(names, h.Name)
			}
		}
	}
	b.mu.Unlock()
	if len(names) == 0 {
		return b.w.allWork
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	ok := make([]bool, len(names))
	var wg sync.WaitGroup
	for i, n := range names {
		wg.Add(1)
		go func() { defer wg.Done(); ok[i] = b.checks.Ask(ctx, n) }()
	}
	wg.Wait()
	b.checks.Refresh(names...)
	var still []string
	for i, n := range names {
		if !ok[i] {
			still = append(still, n)
		}
	}
	if len(still) == 0 {
		return b.w.soon
	}
	s := fmt.Sprintf(b.w.still, strings.Join(still, ", "))
	if up := len(names) - len(still); up > 0 {
		s = fmt.Sprintf(b.w.someUp, up) + s
	}
	if r := []rune(s); len(r) > 195 { // a window holds 200 characters
		s = string(r[:194]) + "…"
	}
	return s
}
