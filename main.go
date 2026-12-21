// Steady watches a home server: what works, how loaded the machines are, and
// one message when something breaks.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/sidun-av/steady/internal/alert"
	"github.com/sidun-av/steady/internal/check"
	"github.com/sidun-av/steady/internal/collect"
	"github.com/sidun-av/steady/internal/config"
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
	case "check-config", "healthcheck":
	default:
		log.Fatalf("unknown command %q: check-config, healthcheck, version or nothing", flag.Arg(0))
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
		_, port, _ := net.SplitHostPort(c.Listen)
		res, err := (&http.Client{Timeout: 3 * time.Second}).Get("http://127.0.0.1:" + port + "/healthz")
		if err != nil || res.StatusCode != http.StatusOK {
			os.Exit(1)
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
	checks := check.New(c, hosts, st)
	alerts := alert.New(c, checks)
	done := make(chan struct{})
	go func() { checks.Run(ctx, hosts, *c.Alerts.Disk); close(done) }()
	go alerts.Run(ctx)
	if c.Heartbeat != "" {
		go heartbeat(ctx, c.Heartbeat)
	}
	log.Printf("steady %s: %d machines, %d checks, listening on %s", version, len(hosts), len(c.Checks), c.Listen)
	err = (&web.Server{Config: c, Hosts: hosts, Checks: checks, Alerts: alerts, Store: st, Version: version}).Serve(ctx)
	stop()
	<-done
	if e := st.Close(); err == nil {
		err = e
	}
	return err
}

// heartbeat tells somebody outside every minute that this machine lives.
func heartbeat(ctx context.Context, url string) {
	client := &http.Client{Timeout: 20 * time.Second}
	ok := true
	for ctx.Err() == nil {
		res, err := client.Get(url)
		if err == nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 1<<16))
			res.Body.Close()
		}
		if good := err == nil && res.StatusCode < 300; good != ok {
			ok = good
			log.Printf("heartbeat: %v", map[bool]string{true: "answers again", false: "no answer"}[ok])
		}
		select {
		case <-ctx.Done():
		case <-time.After(time.Minute):
		}
	}
}
