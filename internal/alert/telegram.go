// Package alert turns outages into messages: one per event, kept current.
package alert

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Key is one button under a message.
type Key struct {
	Text  string `json:"text"`
	Data  string `json:"callback_data,omitempty"`
	URL   string `json:"url,omitempty"`
	Style string `json:"style,omitempty"`
}

// Telegram is the Bot API for one chat.
type Telegram struct {
	API, Token string
	Chat       int64
	Client     *http.Client
}

type apiError struct {
	Code int
	Text string
}

func (e apiError) Error() string { return fmt.Sprintf("%d %s", e.Code, e.Text) }

func (t *Telegram) call(ctx context.Context, method string, in, out any) error {
	b, err := json.Marshal(in)
	if err != nil {
		return err
	}
	if method != "getUpdates" { // that one waits for news on purpose
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.API+"/bot"+t.Token+"/"+method, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := t.Client.Do(req)
	if err != nil {
		var u *url.Error
		if errors.As(err, &u) {
			err = u.Err // the address in it has the token
		}
		return fmt.Errorf("%s: %w", method, err)
	}
	defer res.Body.Close()
	var r struct {
		OK          bool            `json:"ok"`
		Code        int             `json:"error_code"`
		Description string          `json:"description"`
		Result      json.RawMessage `json:"result"`
	}
	if err := json.NewDecoder(res.Body).Decode(&r); err != nil {
		return fmt.Errorf("%s: %w", method, err)
	}
	if !r.OK {
		return apiError{r.Code, method + ": " + r.Description}
	}
	if out != nil {
		return json.Unmarshal(r.Result, out)
	}
	return nil
}

func markup(keys [][]Key) any {
	if keys == nil {
		keys = [][]Key{}
	}
	return map[string]any{"inline_keyboard": keys}
}

func refused(err error) bool {
	var a apiError
	return errors.As(err, &a) && a.Code == http.StatusBadRequest
}

// send posts a rich message, or the plain one when Telegram refuses it.
func (t *Telegram) send(ctx context.Context, rich, plain string, keys [][]Key, quiet bool) (int, error) {
	var m struct {
		ID int `json:"message_id"`
	}
	in := map[string]any{"chat_id": t.Chat, "rich_message": map[string]any{"html": rich}, "reply_markup": markup(keys), "disable_notification": quiet}
	err := t.call(ctx, "sendRichMessage", in, &m)
	if refused(err) {
		log.Printf("telegram: %v; sending it plain", err)
		delete(in, "rich_message")
		in["text"], in["parse_mode"] = plain, "HTML"
		err = t.call(ctx, "sendMessage", in, &m)
	}
	return m.ID, err
}

func (t *Telegram) edit(ctx context.Context, id int, rich, plain string, keys [][]Key) error {
	in := map[string]any{"chat_id": t.Chat, "message_id": id, "rich_message": map[string]any{"html": rich}, "reply_markup": markup(keys)}
	err := t.call(ctx, "editMessageText", in, nil)
	if refused(err) && !strings.Contains(err.Error(), "not modified") {
		log.Printf("telegram: %v; editing it plain", err)
		delete(in, "rich_message")
		in["text"], in["parse_mode"] = plain, "HTML"
		err = t.call(ctx, "editMessageText", in, nil)
	}
	if refused(err) { // the same text, or the owner deleted the message: nothing to retry
		log.Printf("telegram: %v", err)
		return nil
	}
	return err
}

func (t *Telegram) reply(ctx context.Context, to int, text string, quiet bool) error {
	return t.call(ctx, "sendMessage", map[string]any{"chat_id": t.Chat, "text": text, "disable_notification": quiet,
		"reply_parameters": map[string]any{"message_id": to, "allow_sending_without_reply": true}}, nil)
}

func (t *Telegram) toast(ctx context.Context, id, text string, alert bool) {
	if err := t.call(ctx, "answerCallbackQuery", map[string]any{"callback_query_id": id, "text": text, "show_alert": alert}, nil); err != nil {
		log.Printf("telegram: %v", err)
	}
}
