package check

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/sidun-av/steady/internal/config"
)

// result is one answer. unknown means that nothing can be said, for example
// about a container while docker itself is silent.
type result struct {
	ok, unknown bool
	away        bool // unknown because the machine is off, and may be: no alarm about it stays
	ms          float64
	err         string
	cert        int // days the certificate is still good for; noCert: none
}

const noCert = -100000

func ask(ctx context.Context, k config.Check) result {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(k.Timeout))
	defer cancel()
	start := time.Now()
	r := result{cert: noCert}
	var err error
	switch k.Kind() {
	case "http":
		r.cert, err = askHTTP(ctx, k)
	case "tcp":
		var c net.Conn
		if c, err = (&net.Dialer{}).DialContext(ctx, "tcp", k.TCP); err == nil {
			c.Close()
		}
	case "dns":
		err = askDNS(ctx, k)
	case "ping":
		var took time.Duration
		took, err = ping(ctx, k.Ping)
		start = time.Now().Add(-took) // of the answer, not of the tries before it
	}
	r.ms = float64(time.Since(start).Microseconds()) / 1000
	r.ok = err == nil
	r.err = short(err)
	return r
}

func askHTTP(ctx context.Context, k config.Check) (int, error) {
	cert := noCert
	c := &http.Client{Transport: &http.Transport{
		Proxy:             http.ProxyFromEnvironment,
		TLSClientConfig:   &tls.Config{InsecureSkipVerify: k.Insecure},
		DisableKeepAlives: true, // every look is a new connection, as a visitor makes it
		ForceAttemptHTTP2: true,
	}}
	if !*k.Follow {
		c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, k.HTTP, nil)
	if err != nil {
		return cert, err
	}
	req.Header.Set("User-Agent", "steady (uptime check)")
	res, err := c.Do(req)
	if err != nil {
		return cert, err
	}
	defer res.Body.Close()
	if res.TLS != nil && !k.Insecure {
		for i, x := range res.TLS.PeerCertificates {
			if d := int(time.Until(x.NotAfter).Hours() / 24); i == 0 || d < cert {
				cert = d
			}
		}
	}
	if !k.Accepts(res.StatusCode) {
		return cert, fmt.Errorf("status %d", res.StatusCode)
	}
	if k.Contains != "" {
		b, err := io.ReadAll(io.LimitReader(res.Body, 2<<20))
		if err != nil {
			return cert, err
		}
		if !strings.Contains(string(b), k.Contains) {
			return cert, fmt.Errorf("the answer has no %q", k.Contains)
		}
	}
	return cert, nil
}

func askDNS(ctx context.Context, k config.Check) error {
	r := net.DefaultResolver
	if k.Server != "" {
		addr := k.Server
		if _, _, err := net.SplitHostPort(addr); err != nil {
			addr = net.JoinHostPort(addr, "53")
		}
		r = &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		}}
	}
	name := k.DNS
	if !strings.HasSuffix(name, ".") {
		name += "." // no search domains
	}
	_, err := r.LookupHost(ctx, name)
	return err
}

// short makes an error fit for a line in a list.
func short(err error) string {
	if err == nil {
		return ""
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	var de *net.DNSError
	var ce *tls.CertificateVerificationError
	switch {
	case errors.Is(err, context.DeadlineExceeded), os.IsTimeout(err):
		return "no answer in time"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "connection refused"
	case errors.Is(err, syscall.ECONNRESET), errors.Is(err, io.EOF):
		return "connection closed"
	case errors.Is(err, syscall.EHOSTUNREACH), errors.Is(err, syscall.ENETUNREACH):
		return "no route"
	case errors.As(err, &ce):
		return "bad certificate"
	case errors.As(err, &de):
		return "name not found"
	}
	return cut(err.Error())
}

func cut(s string) string {
	if r := []rune(s); len(r) > 120 {
		return string(r[:119]) + "…"
	}
	return s
}
