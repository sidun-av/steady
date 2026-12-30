// Steady watches a home server: what works, how loaded the machines are, and
// one message when something breaks.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/sidun-av/steady/internal/alert"
	"github.com/sidun-av/steady/internal/check"
	"github.com/sidun-av/steady/internal/collect"
	"github.com/sidun-av/steady/internal/config"
	"github.com/sidun-av/steady/internal/proxmox"
	"github.com/sidun-av/steady/internal/speed"
	"github.com/sidun-av/steady/internal/store"
	"github.com/sidun-av/steady/internal/web"
)

var version = "dev"

func main() {
	def := os.Getenv("STEADY_CONFIG")
	if def == "" {
		def = "/steady.yml"
	}
	path := flag.String("config", def, "config file")
	flag.Parse()
	switch flag.Arg(0) {
	case "version":
		fmt.Println(version)
		return
	case "":
	case "check-config", "healthcheck", "test-messages":
	case "import-speedtest":
		if flag.NArg() != 2 {
			log.Fatal("usage: steady import-speedtest FILE.csv (stop steady first)")
		}
	default:
		log.Fatalf("unknown command %q: check-config, healthcheck, test-messages, import-speedtest, version or nothing", flag.Arg(0))
	}
	c, err := config.Load(*path)
	if os.IsNotExist(err) && flag.Arg(0) != "check-config" {
		log.Printf("no %s: watching this machine only", *path)
		c, err = config.Parse([]byte("hosts: [{name: Server}]"))
	}
	if err != nil {
		log.Fatal(err)
	}
	switch flag.Arg(0) {
	case "check-config":
		fmt.Printf("%d machines, %d checks\n", len(c.Hosts), len(c.Checks))
	case "healthcheck":
		if !healthy(c.Listen) {
			os.Exit(1)
		}
	case "test-messages":
		if err := alert.New(c, nil).Test(context.Background()); err != nil {
			log.Fatal(err)
		}
	case "import-speedtest":
		if err := importSpeed(c, flag.Arg(1)); err != nil {
			log.Fatal(err)
		}
	default:
		if err := run(c); err != nil {
			log.Fatal(err)
		}
	}
}

func run(c *config.Config) error {
	st, err := store.Open(filepath.Join(c.DataDir, "series"))
	if err != nil {
		return fmt.Errorf("%w (the data directory must be writable for uid %d)", err, os.Getuid())
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	var hosts []*collect.Host
	for _, h := range c.Hosts {
		x := collect.NewHost(h, st)
		hosts = append(hosts, x)
		go x.Run(ctx)
	}
	tests := speed.New(c, st)
	var own []check.Own
	if tests != nil && c.Alerts.Speed > 0 {
		own = append(own, check.Own{Name: config.SpeedCheck, Kind: "speed", Ask: tests.Check})
	}
	var pve []*proxmox.Server
	for _, p := range c.Proxmox {
		x := proxmox.New(p, st)
		pve = append(pve, x)
		go x.Run(ctx)
		own = append(own, check.Own{Name: x.Name, Kind: "proxmox", Ask: x.Check}, check.Own{Name: p.Backup(), Kind: "backup", Ask: x.Backups})
	}
	checks := check.New(c, hosts, st, own...)
	checks.Guests(pve)
	alerts := alert.New(c, checks)
	var tested sync.WaitGroup
	if tests != nil {
		tested.Add(1)
		go func() { defer tested.Done(); tests.Run(ctx) }()
	}
	done := make(chan struct{})
	go func() { checks.Run(ctx, hosts, *c.Alerts.Disk); close(done) }()
	go alerts.Run(ctx)
	if c.Heartbeat != "" {
		go heartbeat(ctx, c.Heartbeat, alerts.Alive)
	}
	log.Printf("steady %s: %d machines, %d checks, listening on %s", version, len(hosts), len(c.Checks), c.Listen)
	err = (&web.Server{Config: c, Hosts: hosts, Proxmox: pve, Checks: checks, Alerts: alerts, Speed: tests, Store: st, Version: version}).Serve(ctx)
	stop()
	<-done
	tested.Wait()
	if e := st.Close(); err == nil {
		err = e
	}
	return err
}

// healthy asks the page of the steady that runs here.
func healthy(listen string) bool {
	host, port, _ := net.SplitHostPort(listen)
	if ip := net.ParseIP(host); host == "" || ip != nil && ip.IsUnspecified() {
		host = "127.0.0.1"
	}
	res, err := (&http.Client{Timeout: 3 * time.Second}).Get("http://" + net.JoinHostPort(host, port) + "/healthz")
	if err != nil {
		return false
	}
	res.Body.Close()
	return res.StatusCode == http.StatusOK
}

func importSpeed(c *config.Config, path string) error {
	if healthy(c.Listen) {
		return errors.New("steady is running here: stop it first, it would write over what is imported")
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := store.Open(filepath.Join(c.DataDir, "series"))
	if err != nil {
		return err
	}
	res, err := speed.Import(f, c.DataDir, st, time.Now())
	if e := st.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	fmt.Printf("%d results read, %d entered", res.Rows, res.Taken)
	if res.Taken < res.Rows {
		fmt.Print(" (the rest are older than 400 days, in the future, empty or there already)")
	}
	fmt.Println()
	return nil
}

// heartbeat tells somebody outside every minute that this machine lives and
// that steady still looks after it.
func heartbeat(ctx context.Context, url string, alive func() bool) {
	client := &http.Client{Timeout: 20 * time.Second}
	ok := true
	wait := func() {
		select {
		case <-ctx.Done():
		case <-time.After(time.Minute):
		}
	}
	hangs := false
	time.Sleep(5 * time.Second) // the first look
	for ; ctx.Err() == nil; wait() {
		if now := !alive(); now != hangs {
			hangs = now
			log.Printf("heartbeat: %v", map[bool]string{true: "stopped, the checks hang", false: "goes on"}[hangs])
		}
		if hangs {
			continue // the silence is the message
		}
		res, err := client.Get(url)
		if err == nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 1<<16))
			res.Body.Close()
		}
		if good := err == nil && res.StatusCode < 300; good != ok {
			ok = good
			log.Printf("heartbeat: %v", map[bool]string{true: "answers again", false: "no answer"}[ok])
		}
	}
}
