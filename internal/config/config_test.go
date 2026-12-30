package config

import (
	"os"
	"strings"
	"testing"
	"time"
)

func TestExampleIsValid(t *testing.T) {
	for _, k := range []string{"TELEGRAM_TOKEN", "RESTART_KEY"} {
		t.Setenv(k, "x")
	}
	t.Setenv("TELEGRAM_CHAT", "42")
	b, err := os.ReadFile("../../steady.example.yml")
	if err != nil {
		t.Fatal(err)
	}
	c, err := Parse(b)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Checks) < 4 || c.Telegram.Chat != "42" {
		t.Errorf("%+v", c)
	}
}

func TestMistakesAreNamed(t *testing.T) {
	for text, want := range map[string]string{
		"chekcs: []": "chekcs",
		"telegram: {token: \"${NOT_SET_ANYWHERE}\", chat: \"1\"}": "NOT_SET_ANYWHERE",
		"checks: [{name: a}]":                                        "exactly one",
		"checks: [{name: a, http: \"x.com\"}]":                       "full address",
		"checks: [{name: a, tcp: \"b:1\"}, {name: a, tcp: \"b:1\"}]": "twice",
		"checks: [{name: a, tcp: \"b:1\", every: 1}]":                "duration",
		"checks: [{name: a, tcp: \"b:1\", action: go}]":              "no action",
		"checks: [{name: a, push: abc}]":                             "at least 8",
		"limits: {cpu: {high: 90, crit: 50}}":                        "below crit",
		"telegram: {token: a}":                                       "both",
		"speedtest: {every: 1m}":                                     "at least 5m",
		"speedtest: {duration: 1s}":                                  "between 2s and 1m",
		"speedtest: {connections: 100}":                              "between 1 and 32",
		"speedtest: {upload: x}":                                     "full addresses",
		"proxmox: [{url: \"https://p:8006\"}]":                       "user@realm!name=secret",
		"proxmox: [{url: p, token: \"a@pve!b=c\"}]":                  "https://pve:8006",
		"proxmox: [{url: \"https://p:8006\", token: \"a@pve!b=c\"}]\nchecks: [{name: Proxmox, tcp: \"b:1\"}]": "used twice",
		"speedtest: {evry: 1h}":              "evry",
		"alerts: {speed: 100}":               "no speedtest",
		"speedtest: {}\nalerts: {speed: -1}": "negative",
		"speedtest: {}\nalerts: {speed: 1}\nchecks: [{name: Internet speed, tcp: \"b:1\"}]": "uses this name",
	} {
		if _, err := Parse([]byte(text)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", text, err, want)
		}
	}
}

func TestProxmoxTokens(t *testing.T) {
	for _, k := range []string{"steady@pve!steady=0-1", "me@example.com@oidc!a=b"} {
		c, err := Parse([]byte("proxmox: [{url: \"https://p:8006\", token: \"" + k + "\"}]"))
		if err != nil || c.Proxmox[0].Name != "Proxmox" {
			t.Error(k, err)
		}
	}
}

func TestASecretWithYAMLSignsStaysWhole(t *testing.T) {
	t.Setenv("P", `a: "b" #c`)
	c, err := Parse([]byte("password: ${P}"))
	if err != nil || c.Password != `a: "b" #c` {
		t.Errorf("%q %v", c.Password, err)
	}
}

func TestStatus(t *testing.T) {
	k := Check{Status: "200-299, 401"}
	for code, want := range map[int]bool{200: true, 299: true, 300: false, 401: true, 500: false} {
		if k.Accepts(code) != want {
			t.Error(code)
		}
	}
}

func TestEmptyFileIsFine(t *testing.T) {
	if _, err := Parse(nil); err != nil {
		t.Error(err)
	}
}

func TestSpeedtestIsOffUnlessNamed(t *testing.T) {
	c, err := Parse([]byte("password: x"))
	if err != nil || c.Speedtest != nil {
		t.Fatal(c.Speedtest, err)
	}
	for _, text := range []string{"speedtest:", "speedtest: {}", "speedtest:\n  # every: 2h\n"} {
		c, err := Parse([]byte(text))
		if err != nil || c.Speedtest == nil {
			t.Fatalf("%q: %v", text, err)
		}
		if s := c.Speedtest; time.Duration(s.Every) != 6*time.Hour || time.Duration(s.Duration) != 8*time.Second || s.Connections != 6 ||
			!strings.HasPrefix(s.Download, "https://speed.cloudflare.com/__down?bytes=") || s.Upload != "https://speed.cloudflare.com/__up" {
			t.Errorf("%q: %+v", text, s)
		}
	}
}
