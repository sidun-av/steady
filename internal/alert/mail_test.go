package alert

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/http/httptest"
	"net/mail"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sidun-av/steady/internal/config"
)

// mailbox is a small mail server.
type mailbox struct {
	mu     sync.Mutex
	plain  bool // offers no encryption
	refuse bool
	gone   string // this address is refused
	got    []string
	auth   string
}

func (m *mailbox) serve(c net.Conn, cert *tls.Config) {
	defer c.Close()
	r := bufio.NewReader(c)
	say := func(s string) { fmt.Fprintf(c, "%s\r\n", s) }
	say("220 ready")
	safe := false
	for {
		l, err := r.ReadString('\n')
		if err != nil {
			return
		}
		switch cmd := strings.ToUpper(strings.Fields(l + " ?")[0]); cmd {
		case "EHLO":
			switch {
			case safe:
				say("250-hello\r\n250 AUTH PLAIN")
			case m.plain:
				say("250 hello")
			default:
				say("250-hello\r\n250 STARTTLS")
			}
		case "STARTTLS":
			say("220 go")
			t := tls.Server(c, cert)
			c, r, safe = t, bufio.NewReader(t), true
		case "AUTH":
			b, _ := base64.StdEncoding.DecodeString(strings.Fields(l)[2])
			m.mu.Lock()
			m.auth = string(b)
			no := m.refuse
			m.mu.Unlock()
			if no {
				say("535 not accepted")
				continue
			}
			say("235 ok")
		case "DATA":
			say("354 go")
			var b strings.Builder
			for {
				l, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if l == ".\r\n" {
					break
				}
				b.WriteString(strings.TrimPrefix(l, "."))
			}
			m.mu.Lock()
			m.got = append(m.got, b.String())
			m.mu.Unlock()
			say("250 taken")
		case "RCPT":
			if m.gone != "" && strings.Contains(l, m.gone) {
				say("550 no such user")
				continue
			}
			say("250 ok")
		case "QUIT":
			say("221 bye")
			return
		default:
			say("250 ok")
		}
	}
}

func startMail(t *testing.T, m *mailbox) *Mail {
	s := httptest.NewTLSServer(nil) // only for its certificate
	t.Cleanup(s.Close)
	pool := x509.NewCertPool()
	pool.AddCert(s.Certificate())
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go m.serve(c, &tls.Config{Certificates: s.TLS.Certificates})
		}
	}()
	x := newMail(config.Email{Server: l.Addr().String(), User: "me@example.com", Password: "p", From: "Steady <me@example.com>", To: "a@example.com, b@example.com"})
	x.tls = &tls.Config{RootCAs: pool, ServerName: "example.com"}
	return x
}

func parts(t *testing.T, raw string) (*mail.Message, []string) {
	t.Helper()
	m, err := mail.ReadMessage(strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	_, p, err := mime.ParseMediaType(m.Header.Get("Content-Type"))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for r := multipart.NewReader(m.Body, p["boundary"]); ; {
		x, err := r.NextPart()
		if err != nil {
			return m, out
		}
		b, _ := io.ReadAll(x) // the reader undoes quoted-printable
		out = append(out, string(b))
	}
}

func (r *rig) subjects() (out []string) {
	for _, l := range r.st.Mail {
		out = append(out, l.Subject)
	}
	return out
}

func (r *rig) wait(ctx context.Context, d time.Duration) {
	for end := r.clock.Add(d); r.clock.Before(end); {
		r.clock = r.clock.Add(10 * time.Second)
		r.look(ctx)
	}
}

func TestLetters(t *testing.T) {
	r, box, ctx := setup(t, "en"), &mailbox{}, context.Background()
	r.mail = startMail(t, box)
	r.w.down("ab")
	r.w.list[0].Error = "status 502 <b>"
	r.look(ctx)
	r.wait(ctx, 20*time.Second)
	if len(r.st.Mail) != 0 {
		t.Fatal("a letter before it is told")
	}
	r.wait(ctx, 40*time.Second)
	if got := r.subjects(); !slices.Equal(got, []string{"🔴 2 services are not responding"}) {
		t.Fatal(got)
	}
	if ok, err := r.postOne(ctx); !ok || err != nil {
		t.Fatal(err)
	}
	r.wait(ctx, 6*time.Minute)
	r.w.down("abc") // much later: a letter of its own
	r.look(ctx)
	r.wait(ctx, time.Minute)
	if len(r.st.Mail) != 1 {
		t.Fatal(r.subjects())
	}
	if _, err := r.postOne(ctx); err != nil {
		t.Fatal(err)
	}
	r.w.down("")
	r.look(ctx)
	r.wait(ctx, 5*time.Minute)
	if got := r.subjects(); !slices.Equal(got, []string{"✅ Everything works again"}) {
		t.Fatal(got)
	}
	if _, err := r.postOne(ctx); err != nil {
		t.Fatal(err)
	}
	r.wait(ctx, time.Minute)
	if len(r.st.Mail) != 0 || len(box.got) != 3 {
		t.Fatal(len(box.got), r.subjects())
	}
	if box.auth != "\x00me@example.com\x00p" {
		t.Errorf("auth %q", box.auth)
	}
	first, body := parts(t, box.got[0])
	last, _ := parts(t, box.got[2])
	if s, _ := new(mime.WordDecoder).DecodeHeader(first.Header.Get("Subject")); s != "🔴 2 services are not responding" {
		t.Error(s)
	}
	if last.Header.Get("In-Reply-To") != first.Header.Get("Message-ID") || first.Header.Get("In-Reply-To") != "" {
		t.Error("the letters are not one thread")
	}
	if len(body) != 2 || !strings.Contains(body[0], "status 502 <b>") || !strings.Contains(body[1], "status 502 &lt;b&gt;") || !strings.Contains(body[1], "https://s.example") {
		t.Errorf("%q", body)
	}
}

// Without the internet nothing can be told until it is back; then one letter
// is enough.
func TestLetterAfterTheOutage(t *testing.T) {
	r, ctx := setup(t, "en"), context.Background()
	r.mail = newMail(config.Email{Server: "127.0.0.1:1", From: "a@example.com", To: "a@example.com"})
	r.w.down("a")
	r.look(ctx)
	r.wait(ctx, 10*time.Minute)
	if _, err := r.postOne(ctx); err == nil {
		t.Fatal("sent to nobody")
	}
	r.w.down("")
	r.look(ctx)
	r.wait(ctx, 3*time.Minute)
	if got := r.subjects(); !slices.Equal(got, []string{"✅ a works again"}) {
		t.Fatal(got)
	}
	// a restart keeps what waits, and does not write it twice
	b, err := os.ReadFile(r.file)
	if err != nil || !strings.Contains(string(b), "a works again") {
		t.Fatal(err, string(b))
	}
	r.wait(ctx, 4*24*time.Hour)
	if len(r.st.Mail) != 0 {
		t.Error("an old letter still waits")
	}
}

func TestMailNeedsEncryption(t *testing.T) {
	box := &mailbox{plain: true}
	m := startMail(t, box)
	l := letter{ID: m.id(), Subject: "x", At: time.Now()}
	if err := m.send(context.Background(), l); err == nil || box.auth != "" {
		t.Error("the password went out in the clear")
	}
	m.User, m.Password = "", ""
	if err := m.send(context.Background(), l); err != nil {
		t.Error("a server at home without a password:", err)
	}
	box = &mailbox{refuse: true}
	m = startMail(t, box)
	if err := m.send(context.Background(), l); err == nil || !strings.Contains(err.Error(), "535") {
		t.Error(err)
	}
}

func TestOneRefusedAddress(t *testing.T) {
	box := &mailbox{gone: "a@example.com"}
	m := startMail(t, box)
	l := letter{ID: m.id(), Subject: "x", At: time.Now()}
	if err := m.send(context.Background(), l); err != nil || len(box.got) != 1 {
		t.Error("the other address got nothing:", err)
	}
	box.gone = "example.com"
	if err := m.send(context.Background(), l); err == nil || len(box.got) != 1 {
		t.Error("nobody took it:", err)
	}
}

func TestCertLetter(t *testing.T) {
	r, ctx := setup(t, "ru"), context.Background()
	r.mail = newMail(config.Email{Server: "127.0.0.1:1", From: "a@example.com", To: "a@example.com"})
	r.w.down("")
	d := 13
	r.w.list[0].Cert, r.w.list[0].Host = &d, "s.example"
	r.wait(ctx, 2*time.Minute)
	r.w.list[1].Cert, r.w.list[1].Host = &d, "t.example" // the same certificate, asked a bit later
	r.wait(ctx, 2*time.Minute)
	if len(r.st.Mail)+len(r.f.calls) != 0 {
		t.Fatal("not every host had its turn", r.subjects())
	}
	r.wait(ctx, 2*time.Minute)
	if got := r.subjects(); !slices.Equal(got, []string{"🟠 Сертификат истекает через 13 дней"}) {
		t.Fatal(got)
	}
	if len(r.f.calls) != 1 {
		t.Error("Telegram has its own list:", r.f.calls)
	}
}
