package alert

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"slices"
	"strings"
	"time"

	"github.com/sidun-av/steady/internal/config"
)

const (
	mailTime  = 30 * time.Second // for one letter, from the connection to the end
	mailRetry = time.Minute      // after the first failure, then twice as long every time
	mailPause = 30 * time.Minute // but not longer: a server locks out who knocks too often
	mailKeep  = 3 * 24 * time.Hour
	mailQueue = 50
)

// letter is one e-mail that has to go out.
type letter struct {
	ID      string    `json:"id"`
	Ref     string    `json:"ref,omitempty"` // the letter it belongs to: both are shown as one thread
	Subject string    `json:"subject"`
	HTML    string    `json:"html"`
	Text    string    `json:"text"`
	At      time.Time `json:"at"`
}

// Mail sends letters through a mail server.
type Mail struct {
	Server, User, Password string
	From                   *mail.Address
	To                     []*mail.Address
	tls                    *tls.Config // in tests
}

func newMail(c config.Email) *Mail {
	if c.Server == "" {
		return nil
	}
	m := &Mail{Server: c.Server, User: c.User, Password: c.Password}
	m.From, _ = mail.ParseAddress(c.From) // both checked by config
	m.To, _ = mail.ParseAddressList(c.To)
	return m
}

func (m *Mail) domain() string { return m.From.Address[strings.LastIndex(m.From.Address, "@")+1:] }

func (m *Mail) id() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return "<steady." + hex.EncodeToString(b) + "@" + m.domain() + ">"
}

func (m *Mail) send(ctx context.Context, l letter) error {
	host, port, err := net.SplitHostPort(m.Server)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, mailTime)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", m.Server)
	if err != nil {
		return err
	}
	defer conn.Close()
	end, _ := ctx.Deadline()
	_ = conn.SetDeadline(end)
	defer context.AfterFunc(ctx, func() { conn.Close() })()
	safe := &tls.Config{ServerName: host}
	if m.tls != nil {
		safe = m.tls
	}
	if port == "465" { // encrypted from the first byte
		conn = tls.Client(conn, safe)
	}
	c, err := smtp.NewClient(conn, host)
	if err != nil {
		return err
	}
	defer c.Close()
	if err := c.Hello(m.domain()); err != nil {
		return err
	}
	if port != "465" {
		if ok, _ := c.Extension("STARTTLS"); ok {
			if err := c.StartTLS(safe); err != nil {
				return err
			}
		} else if m.Password != "" {
			return errors.New("the server offers no encryption: the password is not sent")
		}
	}
	if m.Password != "" {
		if err := c.Auth(smtp.PlainAuth("", m.User, m.Password, host)); err != nil {
			return err
		}
	}
	if err := c.Mail(m.From.Address); err != nil {
		return err
	}
	var refused error
	taken := 0
	for _, t := range m.To {
		err := c.Rcpt(t.Address)
		var no *textproto.Error
		switch {
		case err == nil:
			taken++
		case errors.As(err, &no) && no.Code >= 500: // for good: the others still get theirs
			refused = fmt.Errorf("%s is refused: %w", t.Address, err)
			log.Printf("email: %v", refused)
		default:
			return err
		}
	}
	if taken == 0 {
		return refused
	}
	w, err := c.Data()
	if err != nil {
		return err
	}
	if _, err := w.Write(m.message(l)); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	_ = c.Quit() // the letter is taken already
	return nil
}

func (m *Mail) message(l letter) []byte {
	var b bytes.Buffer
	mw := multipart.NewWriter(&b)
	var to []string
	for _, t := range m.To {
		to = append(to, t.String())
	}
	head := [][2]string{{"From", m.From.String()}, {"To", strings.Join(to, ", ")}, {"Subject", mime.BEncoding.Encode("utf-8", l.Subject)},
		{"Date", l.At.Format(time.RFC1123Z)}, {"Message-ID", l.ID}, {"Auto-Submitted", "auto-generated"}, {"MIME-Version", "1.0"}}
	if l.Ref != "" {
		head = append(head, [2]string{"In-Reply-To", l.Ref}, [2]string{"References", l.Ref})
	}
	for _, h := range head {
		fmt.Fprintf(&b, "%s: %s\r\n", h[0], h[1])
	}
	fmt.Fprintf(&b, "Content-Type: multipart/alternative; boundary=%s\r\n\r\n", mw.Boundary())
	for _, p := range [][2]string{{"text/plain", l.Text}, {"text/html", l.HTML}} {
		w, _ := mw.CreatePart(textproto.MIMEHeader{"Content-Type": {p[0] + "; charset=utf-8"}, "Content-Transfer-Encoding": {"quoted-printable"}})
		q := quotedprintable.NewWriter(w)
		_, _ = q.Write([]byte(p[1]))
		_ = q.Close()
	}
	_ = mw.Close()
	return b.Bytes()
}

// letters puts what has to be told into the queue. It only changes the state,
// so nothing is lost by a restart or while the internet is gone.
func (b *Engine) letters() {
	if b.mail == nil {
		return
	}
	if e := b.st.Event; e != nil && e.Told && !e.Mailed && e.down() > 0 {
		b.write(e)
	}
	for _, e := range b.st.Old { // what has just ended comes through here
		if e.MailedUp {
			continue
		}
		e.MailedUp = true
		if e.MailID != "" { // still waiting: one letter tells of the beginning and of the end
			b.st.Mail = slices.DeleteFunc(b.st.Mail, func(l letter) bool {
				return (l.ID == e.MailID || l.Ref == e.MailID) && l.ID != b.sending
			})
		}
		b.write(e)
	}
	if b.st.MailCerts == nil {
		b.st.MailCerts = map[string]int{}
	}
	for d, hosts := range b.together(b.expiring(b.st.MailCerts), &b.expires[1]) {
		subject, html, text := b.w.certLetter(d, hostsOf(hosts), b.url)
		b.queue(letter{ID: b.mail.id(), Subject: subject, HTML: html, Text: text})
		for h, l := range hosts {
			b.st.MailCerts[h] = l
		}
	}
	now := b.now()
	b.st.Mail = slices.DeleteFunc(b.st.Mail, func(l letter) bool { return now.Sub(l.At) > mailKeep })
}

func (b *Engine) write(e *Event) {
	l := letter{ID: b.mail.id(), Ref: e.MailID}
	l.Subject, l.HTML, l.Text = b.w.letter(e, b.url)
	b.queue(l)
	e.Mailed = true
	if e.MailID == "" {
		e.MailID = l.ID
	}
}

func (b *Engine) queue(l letter) {
	l.At = b.now()
	b.st.Mail = append(b.st.Mail, l)
	if n := len(b.st.Mail) - mailQueue; n > 0 {
		b.st.Mail = b.st.Mail[n:]
	}
}

// post sends the queue. It works beside the rest: a mail server that hangs
// must not hold up the checks or Telegram.
func (b *Engine) post(ctx context.Context) {
	wait := time.Duration(0)
	for {
		pause := lookEvery
		if wait > 0 {
			pause = wait
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(pause):
		}
		sent, err := b.postOne(ctx)
		switch {
		case ctx.Err() != nil:
			return
		case err != nil:
			wait = min(max(2*wait, mailRetry), mailPause)
			log.Printf("email: %v (next try in %s)", err, wait)
		case sent:
			wait = 0
		}
	}
}

func (b *Engine) postOne(ctx context.Context) (bool, error) {
	b.mu.Lock()
	if len(b.st.Mail) == 0 {
		b.mu.Unlock()
		return true, nil
	}
	l := b.st.Mail[0]
	b.sending = l.ID
	b.mu.Unlock()
	err := b.mail.send(ctx, l)
	b.mu.Lock()
	defer b.mu.Unlock()
	b.sending = ""
	if err != nil {
		return false, err
	}
	log.Printf("email: %s", l.Subject)
	b.st.Mail = slices.DeleteFunc(b.st.Mail, func(x letter) bool { return x.ID == l.ID })
	b.save()
	return true, nil
}
