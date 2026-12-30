// Package config reads steady.yml.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"net/mail"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Config is the whole file. ${NAME} in any value is taken from the
// environment.
type Config struct {
	Listen   string    `yaml:"listen"`
	URL      string    `yaml:"url"`      // public address of the page, for links in messages
	Password string    `yaml:"password"` // empty: no sign-in (put a proxy in front)
	Language string    `yaml:"language"` // of messages: en, ru
	DataDir  string    `yaml:"data_dir"`
	Hosts    []Host    `yaml:"hosts"`
	Proxmox  []Proxmox `yaml:"proxmox"`
	Limits   Limits    `yaml:"limits"`
	Alerts   Alerts    `yaml:"alerts"`
	Checks   []Check   `yaml:"checks"`
	Actions  Actions   `yaml:"actions"`
	Telegram Telegram  `yaml:"telegram"`
	Email    Email     `yaml:"email"`
	// Speedtest measures the internet connection; nil: never.
	Speedtest *Speedtest `yaml:"speedtest"`
	Webhook   string     `yaml:"webhook"`
	// Heartbeat is asked every minute: a service outside notices the silence
	// when this whole machine is off.
	Heartbeat string `yaml:"heartbeat"`
}

// Host is one machine.
type Host struct {
	Name         string   `yaml:"name"`
	NodeExporter string   `yaml:"node_exporter"` // or windows_exporter; empty: this machine, from /proc
	Network      string   `yaml:"network"`       // interface; empty: the busiest one
	Disks        []string `yaml:"disks"`         // mount points; empty: all real ones
	Docker       string   `yaml:"docker"`        // unix:///var/run/docker.sock or http://proxy:2375
	Optional     bool     `yaml:"optional"`      // it may be off: a laptop, a desktop
}

// Proxmox is one Proxmox VE server, or any one of a cluster.
type Proxmox struct {
	Name     string   `yaml:"name"`
	URL      string   `yaml:"url"`      // https://pve:8006
	Token    string   `yaml:"token"`    // user@realm!name=secret, with the role PVEAuditor
	Insecure bool     `yaml:"insecure"` // accept any certificate: Proxmox makes its own
	Optional []string `yaml:"optional"` // names or numbers of guests that may be off although they start with the machine
}

// Backup is the name of the check of the backups.
func (p Proxmox) Backup() string { return p.Name + " backup" }

// Limit is where a graph turns yellow and red.
type Limit struct {
	High float64 `yaml:"high" json:"high"`
	Crit float64 `yaml:"crit" json:"crit"`
}

// Limits are the colours of the graphs, nothing else.
type Limits struct {
	CPU     Limit `yaml:"cpu" json:"cpu"`
	Memory  Limit `yaml:"memory" json:"mem"`
	Temp    Limit `yaml:"temperature" json:"temp"`
	Network Limit `yaml:"network" json:"net"` // Mbit/s
	Disk    Limit `yaml:"disk" json:"disk"`
}

// Alerts are the machine's own checks; 0 switches one off.
type Alerts struct {
	Disk   *float64 `yaml:"disk"`
	Memory *float64 `yaml:"memory"`
	Temp   *float64 `yaml:"temperature"`
	Speed  float64  `yaml:"speed"` // download, Mbit/s
}

// Speedtest is how the internet connection is measured.
type Speedtest struct {
	Every       Duration `yaml:"every"`
	Duration    Duration `yaml:"duration"`    // of each direction
	Connections int      `yaml:"connections"` // at the same time
	Download    string   `yaml:"download"`    // answers GET with many bytes
	Upload      string   `yaml:"upload"`      // takes a POST of 25 MB
}

// SpeedCheck is the name of the check that alerts.speed makes.
const SpeedCheck = "Internet speed"

// Check is one thing that has to answer. Exactly one of HTTP, TCP, Ping,
// DNS, Container and Push says how.
type Check struct {
	Name      string   `yaml:"name"`
	Group     string   `yaml:"group"`
	HTTP      string   `yaml:"http"`
	TCP       string   `yaml:"tcp"`
	Ping      string   `yaml:"ping"`   // name or address of a device without an open port
	DNS       string   `yaml:"dns"`    // name to look up
	Server    string   `yaml:"server"` // DNS server; empty: the system's
	Container string   `yaml:"container"`
	Push      string   `yaml:"push"` // token: something calls /push/<token>
	Every     Duration `yaml:"every"`
	Timeout   Duration `yaml:"timeout"`
	Retries   *int     `yaml:"retries"`
	Status    string   `yaml:"status"`   // "200-399" or "200,204"
	Contains  string   `yaml:"contains"` // text the answer must have
	Insecure  bool     `yaml:"insecure"` // accept any certificate
	Follow    *bool    `yaml:"follow"`   // redirects; default yes
	Optional  bool     `yaml:"optional"` // it may be off: no message, no outage
	Action    string   `yaml:"action"`   // offered in Telegram while it is down
}

// Actions are requests a button in Telegram may send.
type Actions map[string]Action

// Action is one HTTP request.
type Action struct {
	Label   string            `yaml:"label"`
	Method  string            `yaml:"method"`
	URL     string            `yaml:"url"`
	Headers map[string]string `yaml:"headers"`
	Body    string            `yaml:"body"`
}

// Telegram is the bot and the one chat it talks to.
type Telegram struct {
	Token string `yaml:"token"`
	Chat  string `yaml:"chat"`
}

// Email is a mail server to send through and who gets the letters.
type Email struct {
	Server   string `yaml:"server"` // host:port; 465 is encrypted at once, any other port asks for STARTTLS
	User     string `yaml:"user"`
	Password string `yaml:"password"`
	From     string `yaml:"from"` // default: user
	To       string `yaml:"to"`   // one address or several with commas
}

// Duration reads "30s", "5m", "1h".
type Duration time.Duration

// UnmarshalYAML implements yaml.Unmarshaler.
func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	v, err := time.ParseDuration(n.Value)
	if err != nil {
		return fmt.Errorf("line %d: %q is not a duration like 30s or 5m", n.Line, n.Value)
	}
	*d = Duration(v)
	return nil
}

var ref = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

func expand(n *yaml.Node, missing *[]string) {
	if n.Kind == yaml.ScalarNode && strings.Contains(n.Value, "${") {
		n.Value = ref.ReplaceAllStringFunc(n.Value, func(m string) string {
			v, ok := os.LookupEnv(m[2 : len(m)-1])
			if !ok {
				*missing = append(*missing, m[2:len(m)-1])
			}
			return v
		})
	}
	for _, c := range n.Content {
		expand(c, missing)
	}
}

// Load reads and checks a file.
func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	c, err := Parse(b)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return c, nil
}

// Parse reads and checks the text of a config.
func Parse(b []byte) (*Config, error) {
	var root yaml.Node
	if err := yaml.Unmarshal(b, &root); err != nil {
		return nil, err
	}
	var missing []string
	expand(&root, &missing)
	if len(missing) > 0 {
		return nil, fmt.Errorf("not in the environment: %s", strings.Join(missing, ", "))
	}
	// the strict decoder reads text, so the expanded tree goes through it
	// once more: a typo in a key must not pass silently
	c := &Config{}
	if len(root.Content) > 0 {
		text, err := yaml.Marshal(&root)
		if err != nil {
			return nil, err
		}
		d := yaml.NewDecoder(bytes.NewReader(text))
		d.KnownFields(true)
		if err := d.Decode(c); err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}
	}
	// "speedtest:" with nothing under it turns it on as well
	if c.Speedtest == nil && has(&root, "speedtest") {
		c.Speedtest = &Speedtest{}
	}
	c.defaults()
	return c, c.validate()
}

// has says whether the file names a key at its top.
func has(root *yaml.Node, key string) bool {
	if len(root.Content) == 0 {
		return false
	}
	m := root.Content[0].Content
	for i := 0; i+1 < len(m); i += 2 {
		if m[i].Value == key {
			return true
		}
	}
	return false
}

func (l *Limit) or(high, crit float64) {
	if l.High == 0 && l.Crit == 0 {
		l.High, l.Crit = high, crit
	}
}

func (c *Config) defaults() {
	if c.Listen == "" {
		c.Listen = ":8099"
	}
	if c.DataDir == "" {
		c.DataDir = "/data"
	}
	if c.Language == "" {
		c.Language = "en"
	}
	c.URL = strings.TrimRight(c.URL, "/")
	c.Limits.CPU.or(60, 90)
	c.Limits.Memory.or(80, 95)
	c.Limits.Temp.or(70, 90)
	c.Limits.Network.or(500, 900)
	c.Limits.Disk.or(80, 90)
	if c.Alerts.Disk == nil {
		v := 90.0
		c.Alerts.Disk = &v
	}
	if s := c.Speedtest; s != nil {
		if s.Every == 0 {
			s.Every = Duration(6 * time.Hour)
		}
		if s.Duration == 0 {
			s.Duration = Duration(8 * time.Second)
		}
		if s.Connections == 0 {
			s.Connections = 6
		}
		if s.Download == "" {
			// the service takes no request of 100 MB or more, and refuses some sizes below 20 MB
			s.Download = "https://speed.cloudflare.com/__down?bytes=25000000"
		}
		if s.Upload == "" {
			s.Upload = "https://speed.cloudflare.com/__up"
		}
	}
	for i := range c.Hosts {
		if c.Hosts[i].Name == "" {
			c.Hosts[i].Name = "Server"
		}
	}
	for i := range c.Proxmox {
		if c.Proxmox[i].Name == "" {
			c.Proxmox[i].Name = "Proxmox"
		}
	}
	for i := range c.Checks {
		k := &c.Checks[i]
		if k.Every == 0 {
			k.Every = Duration(time.Minute)
		}
		if k.Timeout == 0 {
			k.Timeout = Duration(10 * time.Second)
		}
		if k.Retries == nil {
			v := 1
			if k.Push != "" {
				v = 0 // a job that runs once a day must not need two days
			}
			k.Retries = &v
		}
		if k.Status == "" {
			k.Status = "200-399"
		}
		if k.Follow == nil {
			v := true
			k.Follow = &v
		}
	}
	for n, a := range c.Actions {
		if a.Label == "" {
			a.Label = n
		}
		if a.Method == "" {
			a.Method = "POST"
		}
		c.Actions[n] = a
	}
}

// Kind says how the check asks.
func (k Check) Kind() string {
	for _, x := range [][2]string{{"http", k.HTTP}, {"tcp", k.TCP}, {"ping", k.Ping}, {"dns", k.DNS}, {"container", k.Container}, {"push", k.Push}} {
		if x[1] != "" {
			return x[0]
		}
	}
	return ""
}

// Accepts says whether an HTTP status is a good one.
func (k Check) Accepts(code int) bool {
	for _, p := range strings.Split(k.Status, ",") {
		lo, hi, isRange := strings.Cut(strings.TrimSpace(p), "-")
		a, err := strconv.Atoi(lo)
		b := a
		if isRange {
			var e2 error
			if b, e2 = strconv.Atoi(hi); e2 != nil {
				err = e2
			}
		}
		if err == nil && code >= a && code <= b {
			return true
		}
	}
	return false
}

var (
	token   = regexp.MustCompile(`^[A-Za-z0-9_-]{8,}$`)
	pveKey  = regexp.MustCompile(`^[^\s:/]+@[^@!=\s]+![^@!=\s]+=\S+$`)
	statusR = regexp.MustCompile(`^\s*\d{3}(-\d{3})?(\s*,\s*\d{3}(-\d{3})?)*\s*$`)
)

func isURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

func (c *Config) validate() error {
	var errs []error
	bad := func(f string, a ...any) { errs = append(errs, fmt.Errorf(f, a...)) }
	if c.Language != "en" && c.Language != "ru" {
		bad("language: %q is not en or ru", c.Language)
	}
	hosts := map[string]bool{}
	docker := false
	for _, h := range c.Hosts {
		if hosts[h.Name] {
			bad("hosts: %q is there twice", h.Name)
		}
		hosts[h.Name] = true
		docker = docker || h.Docker != ""
		if h.NodeExporter != "" && !isURL(h.NodeExporter) {
			bad("host %s: node_exporter must be an http address", h.Name)
		}
		if h.Docker != "" && !strings.HasPrefix(h.Docker, "unix://") && !isURL(h.Docker) {
			bad("host %s: docker must be unix:///path or an http address", h.Name)
		}
	}
	names, tokens := map[string]bool{}, map[string]bool{}
	for i, k := range c.Checks {
		if k.Name == "" {
			bad("check %d: no name", i+1)
			continue
		}
		if names[k.Name] {
			bad("check %s: the name is used twice", k.Name)
		}
		names[k.Name] = true
		n := 0
		for _, v := range []string{k.HTTP, k.TCP, k.Ping, k.DNS, k.Container, k.Push} {
			if v != "" {
				n++
			}
		}
		if n != 1 {
			bad("check %s: needs exactly one of http, tcp, ping, dns, container, push", k.Name)
		}
		if k.HTTP != "" && !isURL(k.HTTP) {
			bad("check %s: http must be a full address", k.Name)
		}
		if k.TCP != "" {
			if _, _, err := net.SplitHostPort(k.TCP); err != nil {
				bad("check %s: tcp must be host:port", k.Name)
			}
		}
		if k.Container != "" && !docker {
			bad("check %s: no host has docker", k.Name)
		}
		if k.Push != "" {
			if !token.MatchString(k.Push) {
				bad("check %s: push must be a token of at least 8 letters and digits", k.Name)
			}
			if tokens[k.Push] {
				bad("check %s: the push token is used twice", k.Name)
			}
			tokens[k.Push] = true
		}
		if time.Duration(k.Every) < 5*time.Second {
			bad("check %s: every must be at least 5s", k.Name)
		}
		if *k.Retries < 0 {
			bad("check %s: retries must not be negative", k.Name)
		}
		if !statusR.MatchString(k.Status) {
			bad("check %s: status must look like 200-399 or 200,204", k.Name)
		}
		if k.Action != "" {
			if _, ok := c.Actions[k.Action]; !ok {
				bad("check %s: there is no action %q", k.Name, k.Action)
			}
		}
	}
	for _, p := range c.Proxmox {
		for _, n := range []string{p.Name, p.Backup()} {
			if names[n] || hosts[n] {
				bad("proxmox %s: the name %q is used twice", p.Name, n)
			}
			names[n] = true
		}
		if !isURL(p.URL) {
			bad("proxmox %s: url must be a full address, such as https://pve:8006", p.Name)
		}
		if !pveKey.MatchString(p.Token) {
			bad("proxmox %s: token must look like user@realm!name=secret", p.Name)
		}
	}
	for n, a := range c.Actions {
		if !isURL(a.URL) {
			bad("action %s: url must be a full address", n)
		}
		if len(n) > 40 {
			bad("action %s: the name is too long", n)
		}
	}
	if s := c.Speedtest; s != nil {
		if time.Duration(s.Every) < 5*time.Minute {
			bad("speedtest: every must be at least 5m")
		}
		if d := time.Duration(s.Duration); d < 2*time.Second || d > time.Minute {
			bad("speedtest: duration must be between 2s and 1m")
		}
		if s.Connections < 1 || s.Connections > 32 {
			bad("speedtest: connections must be between 1 and 32")
		}
		if !isURL(s.Download) || !isURL(s.Upload) {
			bad("speedtest: download and upload must be full addresses")
		}
	}
	if c.Alerts.Speed < 0 {
		bad("alerts.speed: must not be negative")
	}
	if c.Alerts.Speed > 0 {
		if c.Speedtest == nil {
			bad("alerts.speed: there is no speedtest")
		}
		if names[SpeedCheck] {
			bad("check %s: alerts.speed uses this name", SpeedCheck)
		}
	}
	for _, l := range []struct {
		n string
		l Limit
	}{{"cpu", c.Limits.CPU}, {"memory", c.Limits.Memory}, {"temperature", c.Limits.Temp}, {"network", c.Limits.Network}, {"disk", c.Limits.Disk}} {
		if l.l.High >= l.l.Crit {
			bad("limits.%s: high must be below crit", l.n)
		}
	}
	if (c.Telegram.Token == "") != (c.Telegram.Chat == "") {
		bad("telegram: needs both token and chat")
	}
	if c.Telegram.Chat != "" {
		if _, err := strconv.ParseInt(c.Telegram.Chat, 10, 64); err != nil {
			bad("telegram: chat must be a number")
		}
	}
	if m := &c.Email; *m != (Email{}) {
		if m.From == "" {
			m.From = m.User
		}
		if h, p, err := net.SplitHostPort(m.Server); err != nil || h == "" || p == "" {
			bad("email: server must be host:port, such as smtp.example.com:587")
		}
		if (m.User == "") != (m.Password == "") {
			bad("email: needs both user and password, or none of them")
		}
		if _, err := mail.ParseAddress(m.From); err != nil {
			bad("email: from must be an address")
		}
		if _, err := mail.ParseAddressList(m.To); err != nil {
			bad("email: to must be an address, or several with commas")
		}
	}
	for n, v := range map[string]string{"webhook": c.Webhook, "heartbeat": c.Heartbeat, "url": c.URL} {
		if v != "" && !isURL(v) {
			bad("%s: must be a full address", n)
		}
	}
	return errors.Join(errs...)
}
