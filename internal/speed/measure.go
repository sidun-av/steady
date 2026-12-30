package speed

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/sidun-av/steady/internal/config"
)

const (
	upload   = 25_000_000 // bytes in one upload request
	least    = 100_000    // an answer smaller than this is not a test file
	pings    = 10
	rampPart = 0.3         // of the time: TCP is still finding its speed, not counted
	enough   = 600_000_000 // bytes of one direction: a fast line is known by then, and Cloudflare refuses soon after
	shortest = time.Second // that is counted, however fast the line is
)

// noise is what is uploaded, over and over: random, so that nothing on the way
// can make it smaller.
var noise = func() []byte {
	b := make([]byte, 64<<10)
	_, _ = rand.Read(b)
	return b
}()

// refusal is a server that will not measure, or no more.
type refusal struct {
	code  int
	until time.Time // by Retry-After, when the server said
}

func (r refusal) Error() string { return "refused with status " + strconv.Itoa(r.code) }

func refused(res *http.Response) refusal {
	r := refusal{code: res.StatusCode}
	var wait time.Duration
	if s, err := strconv.Atoi(res.Header.Get("Retry-After")); err == nil {
		wait = time.Duration(min(s, 86400)) * time.Second
	} else if t, err := http.ParseTime(res.Header.Get("Retry-After")); err == nil {
		wait = min(time.Until(t), 24*time.Hour)
	}
	if wait > 0 {
		r.until = time.Now().Add(wait)
	}
	return r
}

// measure runs one test. A number that could not be measured stays nil, and
// the error says why; it is never zero. The time is the one until which the
// server does not want to be asked again, when it said one.
func measure(ctx context.Context, c config.Speedtest) (Result, time.Time, error) {
	var r Result
	var errs []error
	var until time.Time
	fail := func(what string, err error) {
		var no refusal
		if errors.As(err, &no) && no.until.After(until) {
			until = no.until
		}
		errs = append(errs, fmt.Errorf("%s: %s", what, short(err)))
	}

	if p, j, err := ping(ctx, c.Download); err != nil {
		fail("ping", err)
	} else {
		r.Ping, r.Jitter = &p, &j
	}

	// HTTP/1.1 on purpose: HTTP/2 would put everything into one connection
	tr := &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		DialContext:         (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
		TLSHandshakeTimeout: 5 * time.Second,
		TLSNextProto:        map[string]func(string, *tls.Conn) http.RoundTripper{},
		DisableCompression:  true,
		MaxIdleConnsPerHost: c.Connections,
		ReadBufferSize:      64 << 10,
		WriteBufferSize:     64 << 10,
	}
	defer tr.CloseIdleConnections()
	get := &http.Client{Transport: tr}
	post := &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	run := func(what string, one func(context.Context, *atomic.Int64) error) *float64 {
		v, err := flood(ctx, c.Connections, time.Duration(c.Duration), one)
		if err != nil && v > 0 { // refused, but only after enough was measured
			var no refusal
			if errors.As(err, &no) && no.until.After(until) {
				until = no.until
			}
			log.Printf("speed test: %s: %v", what, err)
		} else if err != nil {
			fail(what, err)
		}
		if v == 0 {
			return nil
		}
		return &v
	}
	r.Down = run("download", func(ctx context.Context, n *atomic.Int64) error { return down(ctx, get, c.Download, n) })
	r.Up = run("upload", func(ctx context.Context, n *atomic.Int64) error { return up(ctx, post, c.Upload, n) })
	return r, until, errors.Join(errs...)
}

func request(ctx context.Context, method, url string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err == nil {
		req.Header.Set("User-Agent", "steady (speed test)")
	}
	return req, err
}

// down fetches one test file and throws it away.
func down(ctx context.Context, c *http.Client, url string, n *atomic.Int64) error {
	req, err := request(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	res, err := c.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return refused(res)
	}
	buf, got := make([]byte, 64<<10), 0
	for {
		k, err := res.Body.Read(buf)
		n.Add(int64(k))
		got += k
		switch {
		case err == io.EOF && got < least:
			return errors.New("the answer is too small to be a test file")
		case err == io.EOF:
			return nil
		case err != nil:
			return err
		}
	}
}

// source makes the bytes of an upload as they are asked for.
type source struct {
	left atomic.Int64
	sent *atomic.Int64
}

func (s *source) Read(p []byte) (int, error) {
	left := s.left.Load()
	if left <= 0 {
		return 0, io.EOF
	}
	k := copy(p[:min(int64(len(p)), left)], noise)
	s.left.Add(int64(-k))
	s.sent.Add(int64(k))
	return k, nil
}

func up(ctx context.Context, c *http.Client, url string, n *atomic.Int64) error {
	body := &source{sent: n}
	body.left.Store(upload)
	req, err := request(ctx, http.MethodPost, url, body)
	if err != nil {
		return err
	}
	req.ContentLength = upload
	req.Header.Set("Content-Type", "application/octet-stream")
	res, err := c.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode/100 != 2 {
		return refused(res)
	}
	if body.left.Load() > 0 {
		return errors.New("the server answered before it had the data")
	}
	_, err = io.Copy(io.Discard, io.LimitReader(res.Body, 1<<16)) // keeps the connection
	return err
}

// flood keeps conns transfers going for d and returns the speed of the steady
// part in bit/s; 0 and why when there is none. A server may refuse in the
// middle: what was measured until then stands if it is long enough, and comes
// together with the refusal.
func flood(parent context.Context, conns int, d time.Duration, one func(context.Context, *atomic.Int64) error) (float64, error) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	var bytes atomic.Int64
	var mu sync.Mutex
	var fatal error
	broken := 0
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel() // before the wait
	for range conns {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				err := one(ctx, &bytes)
				if err == nil || ctx.Err() != nil {
					continue
				}
				// a lost connection is opened again; a refusal, or a line
				// that keeps breaking, ends the test
				mu.Lock()
				broken++
				var no refusal
				if fatal == nil && (errors.As(err, &no) || broken > conns) {
					fatal = err
					cancel()
				}
				mu.Unlock()
				select {
				case <-ctx.Done():
				case <-time.After(100 * time.Millisecond):
				}
			}
		}()
	}

	ramp := time.Duration(float64(d) * rampPart)
	first := max(d/2, time.Second)                    // for the first byte
	patience := max((d-ramp)/3, 250*time.Millisecond) // later, without a single one
	tick := time.NewTicker(min(100*time.Millisecond, d/20))
	defer tick.Stop()
	var from, seen int64
	var begun, fromAt time.Time // the first byte, and the start of what is counted
	moved := time.Now()
	speed := func(n int64, now time.Time) float64 { return float64(n-from) * 8 / now.Sub(fromAt).Seconds() }
	for {
		select {
		case <-ctx.Done():
			if parent.Err() != nil {
				return 0, parent.Err()
			}
			mu.Lock()
			defer mu.Unlock()
			var no refusal
			// moved is the last look that saw bytes come in
			if counted := moved.Sub(fromAt); errors.As(fatal, &no) && !fromAt.IsZero() && counted >= (d-ramp)/4 && seen > from {
				return speed(seen, moved), fmt.Errorf("measured for %.0f s, then %w", math.Ceil(counted.Seconds()), fatal)
			}
			return 0, fatal
		case <-tick.C:
		}
		now, n := time.Now(), bytes.Load()
		limit := patience
		if seen == 0 {
			limit = first
		}
		if n > seen {
			seen, moved = n, now
			if begun.IsZero() {
				begun = now
			}
		} else if now.Sub(moved) > limit {
			return 0, errors.New("the transfer stalled")
		}
		switch {
		case begun.IsZero():
		case fromAt.IsZero():
			if b := now.Sub(begun); b >= ramp || n >= enough/3 && b >= min(ramp, shortest) {
				from, fromAt = n, now
			}
		case now.Sub(begun) >= d, n >= enough && now.Sub(fromAt) >= shortest:
			if n == from {
				return 0, errors.New("the transfer stalled")
			}
			return speed(n, now), nil
		}
	}
}

// ping is the time it takes to open a TCP connection to the server, in ms:
// the median of several, and how much one differs from the next.
func ping(ctx context.Context, rawURL string) (median, jitter float64, err error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return 0, 0, err
	}
	port := u.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443"}[u.Scheme]
	}
	d := &net.Dialer{Timeout: 3 * time.Second}
	// the first one finds the address, so that looking up the name is not measured
	c, err := d.DialContext(ctx, "tcp", net.JoinHostPort(u.Hostname(), port))
	if err != nil {
		return 0, 0, err
	}
	addr := c.RemoteAddr().String()
	c.Close()
	var all []float64
	for range pings {
		start := time.Now()
		c, e := d.DialContext(ctx, "tcp", addr)
		if e != nil {
			err = e
			continue
		}
		all = append(all, float64(time.Since(start).Microseconds())/1000)
		c.Close()
	}
	if len(all) < pings/2 {
		return 0, 0, err
	}
	for i := 1; i < len(all); i++ {
		jitter += math.Abs(all[i] - all[i-1])
	}
	jitter /= float64(len(all) - 1)
	slices.Sort(all)
	return (all[(len(all)-1)/2] + all[len(all)/2]) / 2, jitter, nil
}

// short makes an error fit for a line on the page.
func short(err error) string {
	var u *url.Error
	if errors.As(err, &u) {
		err = u.Err
	}
	var dns *net.DNSError
	switch {
	case errors.Is(err, context.DeadlineExceeded), os.IsTimeout(err):
		return "no answer in time"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "connection refused"
	case errors.Is(err, syscall.ECONNRESET), errors.Is(err, syscall.EPIPE), errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return "connection cut"
	case errors.Is(err, syscall.EHOSTUNREACH), errors.Is(err, syscall.ENETUNREACH):
		return "no route"
	case errors.As(err, &dns):
		return "name not found"
	}
	s := err.Error()
	if r := []rune(s); len(r) > 80 {
		s = string(r[:79]) + "…"
	}
	return s
}
