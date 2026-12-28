package alert

import (
	"fmt"
	"html"
	"sort"
	"strings"
	"time"

	"github.com/sidun-av/steady/internal/check"
)

const inline = 3 // so many services are named in the message itself

var esc = html.EscapeString

// words are the messages in one language.
type words struct {
	services, problems      func(n int) string
	notAnswering            func(n int) string // "3 services are not responding"
	down, up                map[string]string  // by kind of check; "" is any other
	allUp, allWork          string
	since, already          string
	list, other             string
	recovered               string
	minute, min, hour, day  string
	certs                   func(days int) string
	check, mute, unmute     string
	panel, cancel           string
	muted, sound, mutedTill string
	cmdStatus, cmdMute      string
	stale, retry, working   string
	soon, still, someUp     string
	sent, refused           string
}

func plural(n int, one, few, many string) string {
	switch {
	case n%10 == 1 && n%100 != 11:
		return one
	case n%10 >= 2 && n%10 <= 4 && (n%100 < 12 || n%100 > 14):
		return few
	}
	return many
}

func s(n int, one string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %ss", n, one)
}

var languages = map[string]words{
	"en": {
		services: func(n int) string { return s(n, "service") },
		problems: func(n int) string { return s(n, "problem") },
		notAnswering: func(n int) string {
			if n == 1 {
				return "1 service is not responding"
			}
			return s(n, "service") + " are not responding"
		},
		down:  map[string]string{"": "%s is not responding", "disk": "%s is almost full", "temperature": "%s is too high", "memory": "%s is almost used up", "push": "%s: no report", "container": "%s is not running", "speed": "%s is low"},
		up:    map[string]string{"": "%s works again", "disk": "%s has room again", "temperature": "%s is normal again", "memory": "%s is normal again", "push": "%s reported again", "container": "%s is running again", "speed": "%s is normal again"},
		allUp: "Everything works again", allWork: "Everything works", since: "Since %s", already: "%d back", list: "Full list", other: "Other",
		recovered: "Everything works again. It took %s.", minute: "less than a minute", min: "%d min", hour: "%d h", day: "%d d",
		certs: func(d int) string { return "Certificate expires in " + s(d, "day") },
		check: "Check now", mute: "Mute for 1 h", unmute: "Unmute", panel: "Open", cancel: "Cancel",
		muted: "Muted for an hour. Messages will still arrive.", sound: "Sound is on", mutedTill: "muted until %s",
		cmdStatus: "What works now", cmdMute: "No sound for an hour",
		stale: "This button is out of date", retry: "That did not work, try again", working: "It works already",
		soon: "All of them answer again. The message will follow in a moment.", still: "Not answering: %s", someUp: "Back: %d. ",
		sent: "Sent: %s", refused: "The request was refused: %s",
	},
	"ru": {
		services: func(n int) string {
			return fmt.Sprintf("%d %s", n, plural(n, "сервис", "сервиса", "сервисов"))
		},
		problems: func(n int) string {
			return fmt.Sprintf("%d %s", n, plural(n, "проблема", "проблемы", "проблем"))
		},
		notAnswering: func(n int) string {
			return "Не " + plural(n, "отвечает", "отвечают", "отвечают") + fmt.Sprintf(" %d %s", n, plural(n, "сервис", "сервиса", "сервисов"))
		},
		down:  map[string]string{"": "%s не отвечает", "disk": "%s: диск почти заполнен", "temperature": "%s: слишком высокая", "memory": "%s: почти закончилась", "push": "%s: нет отчёта", "container": "%s не запущен", "speed": "%s: ниже нормы"},
		up:    map[string]string{"": "%s снова работает", "disk": "%s: место снова есть", "temperature": "%s: снова в норме", "memory": "%s: снова в норме", "push": "%s: отчёт пришёл", "container": "%s снова запущен", "speed": "%s: снова в норме"},
		allUp: "Всё снова работает", allWork: "Всё работает", since: "С %s", already: "%d уже в порядке", list: "Полный список", other: "Прочее",
		recovered: "Всё снова работает. Простой %s.", minute: "меньше минуты", min: "%d мин", hour: "%d ч", day: "%d дн",
		certs: func(d int) string {
			return fmt.Sprintf("Сертификат истекает через %d %s", d, plural(d, "день", "дня", "дней"))
		},
		check: "Проверить сейчас", mute: "Без звука 1 ч", unmute: "Включить звук", panel: "Открыть", cancel: "Отмена",
		muted: "Час без звука. Сообщения приходить будут.", sound: "Звук включён", mutedTill: "без звука до %s",
		cmdStatus: "Что сейчас работает", cmdMute: "Без звука на час",
		stale: "Кнопка устарела", retry: "Не получилось, попробуйте ещё раз", working: "Уже работает",
		soon: "Уже отвечают все. Сообщение сейчас обновится.", still: "Не отвечают: %s", someUp: "Уже отвечают: %d. ",
		sent: "Отправлено: %s", refused: "Запрос не принят: %s",
	},
}

func (w words) span(d time.Duration) string {
	m := int(d.Round(time.Minute).Minutes())
	switch {
	case m < 1:
		return w.minute
	case m < 60:
		return fmt.Sprintf(w.min, m)
	case m < 24*60 && m%60 == 0:
		return fmt.Sprintf(w.hour, m/60)
	case m < 24*60:
		return fmt.Sprintf(w.hour+" "+w.min, m/60, m%60)
	}
	return fmt.Sprintf(w.day+" "+w.hour, m/1440, m%1440/60)
}

// clock is a moment the reader's own device formats.
func clock(t time.Time) string {
	return fmt.Sprintf(`<tg-time unix="%d" format="t">%s</tg-time>`, t.Unix(), t.Format("15:04"))
}

// Sorted returns the hits, those still down first.
func (e *Event) Sorted() []*Hit {
	var out []*Hit
	for _, h := range e.Hits {
		out = append(out, h)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Up.IsZero() != b.Up.IsZero() {
			return a.Up.IsZero() // still down first
		}
		return a.Name < b.Name
	})
	return out
}

func phrase(m map[string]string, kind, name string) string {
	f := m[kind]
	if f == "" {
		f = m[""]
	}
	return fmt.Sprintf(f, name)
}

func answers(kind string) bool {
	return kind == "http" || kind == "tcp" || kind == "dns" || kind == "host"
}

// title says it all in one line.
func (w words) title(e *Event) string {
	hits, down := e.Sorted(), e.down()
	switch {
	case down == 0 && len(hits) == 1:
		return phrase(w.up, hits[0].Kind, hits[0].Name)
	case down == 0:
		return w.allUp
	case down == 1:
		return phrase(w.down, hits[0].Kind, hits[0].Name)
	}
	for _, h := range hits {
		if h.Up.IsZero() && !answers(h.Kind) {
			return w.problems(down)
		}
	}
	return w.notAnswering(down)
}

func mark(down int) string {
	if down > 0 {
		return "🔴 "
	}
	return "✅ "
}

// event is the message: rich HTML, and the same in the simple HTML an old
// client can show.
func (w words) event(e *Event) (rich, plain string) {
	hits, down := e.Sorted(), e.down()
	t := esc(mark(down) + w.title(e))
	var sub string
	if down > 0 {
		sub = fmt.Sprintf(w.since, clock(e.Start))
		if back := len(hits) - down; back > 0 {
			sub += " · " + fmt.Sprintf(w.already, back)
		}
	} else {
		sub = clock(e.Start) + " – " + clock(e.LastUp) + " · " + w.span(e.LastUp.Sub(e.Start))
		if len(hits) > 1 {
			sub += " · " + w.services(len(hits))
		}
	}
	rich = "<h3>" + t + "</h3><p>" + sub + "</p>"
	plain = "<b>" + t + "</b>\n" + sub
	if len(hits) == 1 {
		return rich, plain
	}
	var table, list strings.Builder
	table.WriteString("<table compact>")
	for _, h := range hits {
		m, when := "🔴", clock(h.Down)
		if !h.Up.IsZero() {
			m, when = "🟢", clock(h.Up)
		}
		fmt.Fprintf(&table, `<tr><td>%s %s</td><td align="right">%s</td></tr>`, m, esc(h.Name), when)
		fmt.Fprintf(&list, "\n%s %s", m, esc(h.Name))
	}
	table.WriteString("</table>")
	if len(hits) <= inline {
		return rich + table.String(), plain + "\n" + list.String()
	}
	rich += "<details><summary>" + w.list + "</summary>" + table.String() + "</details>"
	return rich, plain + "\n<blockquote expandable>" + strings.TrimPrefix(list.String(), "\n") + "</blockquote>"
}

func (w words) cert(days int, hosts []string) (rich, plain string) {
	sort.Strings(hosts)
	t := "🟠 " + w.certs(days)
	names := esc(strings.Join(hosts, ", "))
	return "<h3>" + t + "</h3><p>" + names + "</p>", "<b>" + t + "</b>\n" + names
}

// status answers /status: everything, by group.
func (w words) status(all []check.Status, muted, now time.Time) (rich, plain string) {
	down, known := 0, 0
	groups := map[string][]check.Status{}
	var order []string
	for _, m := range all {
		if !m.Known {
			continue
		}
		known++
		if !m.Up {
			down++
		}
		g := m.Group
		if g == "" {
			g = w.other
		}
		if groups[g] == nil {
			order = append(order, g)
		}
		groups[g] = append(groups[g], m)
	}
	t := mark(down) + w.allWork
	if down > 0 {
		t = mark(down) + w.problems(down)
	}
	sub := w.services(known) + " · " + clock(now)
	if now.Before(muted) {
		sub += " · " + fmt.Sprintf(w.mutedTill, clock(muted))
	}
	rich = "<h3>" + t + "</h3><p>" + sub + "</p>"
	plain = "<b>" + t + "</b>\n" + sub
	for _, g := range order {
		ms := groups[g]
		sort.SliceStable(ms, func(i, j int) bool { return !ms[i].Up && ms[j].Up })
		up, items, list := 0, "", ""
		for _, m := range ms {
			d := "🟢 "
			if m.Up {
				up++
			} else {
				d = "🔴 "
			}
			items += "<tr><td>" + d + esc(m.Name) + "</td></tr>"
			list += "\n" + d + esc(m.Name)
		}
		open := ""
		if up < len(ms) {
			open = " open"
		}
		rich += fmt.Sprintf("<details%s><summary>%s · %d/%d</summary><table compact>%s</table></details>", open, esc(g), up, len(ms), items)
		plain += fmt.Sprintf("\n\n%s · %d/%d\n<blockquote expandable>%s</blockquote>", esc(g), up, len(ms), strings.TrimPrefix(list, "\n"))
	}
	return rich, plain
}
