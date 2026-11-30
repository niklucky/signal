package check

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

// ErrPrivateTarget is returned when a check targets a non-public address on an
// agent that does not allow private targets.
var ErrPrivateTarget = errors.New("target address is not public")

// DefaultMaxBody is how much of a response body is read and kept for
// assertions. Anything beyond is discarded (and counted in BodySize).
const DefaultMaxBody = 1 << 20

// maxDrain bounds how much is read past MaxBody.
const maxDrain = 32 << 20

// maxRedirects caps redirect chains when FollowRedirects is set.
const maxRedirects = 10

// RunOptions control how an agent executes checks.
type RunOptions struct {
	// AllowPrivate permits targets on loopback, private and link-local
	// networks. Leave false on shared agents to prevent SSRF into the agent
	// host's network.
	AllowPrivate bool
	UserAgent    string
	MaxBody      int64
	// RootCAs overrides the system roots (tests, private CAs). Nil uses the
	// system pool.
	RootCAs *x509.CertPool
}

// Run executes a spec and returns its result. It never panics on bad input;
// problems are reported in Result.Error.
func Run(ctx context.Context, s *Spec, opts RunOptions) Result {
	switch {
	case s.Type == TypeHTTP && s.HTTP != nil:
		return runHTTP(ctx, s, opts)
	default:
		return Result{CheckID: s.ID, StartedAt: time.Now().UTC(), Error: fmt.Sprintf("unsupported check type %q", s.Type)}
	}
}

func runHTTP(ctx context.Context, s *Spec, opts RunOptions) Result {
	cfg := s.HTTP
	res := Result{CheckID: s.ID, StartedAt: time.Now().UTC()}
	if opts.MaxBody <= 0 {
		opts.MaxBody = DefaultMaxBody
	}
	timeout := time.Duration(s.TimeoutMS) * time.Millisecond
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var body io.Reader
	if cfg.Body != "" {
		body = strings.NewReader(cfg.Body)
	}
	req, err := http.NewRequestWithContext(ctx, cfg.Method, cfg.URL, body)
	if err != nil {
		res.Error = err.Error()
		return res
	}
	if opts.UserAgent != "" {
		req.Header.Set("User-Agent", opts.UserAgent)
	}
	for _, h := range cfg.Headers {
		req.Header.Add(h.Name, h.Value)
	}

	dialer := &net.Dialer{Timeout: timeout}
	dial := dialer.DialContext
	if !opts.AllowPrivate {
		dialer.Control = publicOnlyControl
		dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
			return GuardedDial(ctx, dialer, network, addr)
		}
	}
	var t phaseTimer
	transport := &http.Transport{
		Proxy:                  nil, // never route through an env proxy: the guard must see the real target
		DialContext:            t.dial(dial),
		TLSHandshakeTimeout:    timeout,
		ResponseHeaderTimeout:  timeout,
		DisableKeepAlives:      true, // fresh connection each run so timings include DNS/TCP/TLS
		ForceAttemptHTTP2:      true,
		MaxResponseHeaderBytes: 1 << 20,
		TLSClientConfig:        &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: opts.RootCAs},
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Transport: transport,
		CheckRedirect: func(next *http.Request, via []*http.Request) error {
			if !cfg.FollowRedirects {
				return http.ErrUseLastResponse
			}
			if len(via) >= maxRedirects {
				return fmt.Errorf("stopped after %d redirects", maxRedirects)
			}
			// Go forwards custom headers on redirects, and Authorization/
			// Cookie to subdomains and across https→http downgrades. Never
			// send credentials to another origin (scheme, host or port).
			if origin(next.URL) != origin(via[0].URL) {
				for _, h := range cfg.Headers {
					if h.Secret {
						next.Header.Del(h.Name)
					}
				}
				for _, h := range []string{"Authorization", "Proxy-Authorization", "Cookie"} {
					next.Header.Del(h)
				}
			}
			return nil
		},
	}

	req = req.WithContext(httptrace.WithClientTrace(ctx, t.trace()))

	start := time.Now()
	t.start = start
	resp, err := client.Do(req)
	if err != nil {
		res.Timings = t.timings(time.Since(start))
		res.Error = describeError(err, timeout)
		return res
	}
	defer resp.Body.Close()

	buf, readErr := io.ReadAll(io.LimitReader(resp.Body, opts.MaxBody))
	var extra int64
	if readErr == nil {
		// Read the rest (bounded, to defuse gzip bombs and endless streams)
		// so a response that stalls, breaks or never ends after the kept
		// prefix is reported as a failure, not as healthy.
		// One byte past the cap distinguishes "ends exactly at the cap"
		// from "longer than the cap".
		extra, readErr = io.CopyN(io.Discard, resp.Body, maxDrain+1)
		switch {
		case errors.Is(readErr, io.EOF):
			readErr = nil
		case readErr == nil: // more than maxDrain bytes remained
			extra = maxDrain
			readErr = fmt.Errorf("response exceeds %d MiB; not read to the end", (opts.MaxBody+maxDrain)>>20)
		}
	}
	total := time.Since(start)
	res.Timings = t.timings(total)
	res.StatusCode = resp.StatusCode
	res.BodySize = int64(len(buf)) + extra
	if resp.TLS != nil && len(resp.TLS.PeerCertificates) > 0 {
		exp := resp.TLS.PeerCertificates[0].NotAfter.UTC()
		res.TLSExpiresAt = &exp
	}
	if readErr != nil {
		res.Error = "reading body: " + describeError(readErr, timeout)
		return res
	}

	r := &response{statusCode: resp.StatusCode, header: resp.Header, body: buf, totalMS: res.Timings.TotalMS}
	res.OK = true
	assertions := cfg.Assertions
	if !slices.ContainsFunc(assertions, func(a Assertion) bool { return a.Source == SourceStatusCode }) {
		// Without an explicit status assertion, anything below 400 passes.
		assertions = append([]Assertion{{Source: SourceStatusCode, Op: OpIn, Value: "100-399"}}, assertions...)
	}
	for _, a := range assertions {
		ar := evaluate(a, r)
		if !ar.OK {
			res.OK = false
		}
		res.Assertions = append(res.Assertions, ar)
	}
	if !res.OK {
		for _, ar := range res.Assertions {
			if !ar.OK {
				res.Error = "assertion failed: " + truncate(ar.Message, maxMessageLen)
				break
			}
		}
	}
	return res
}

// origin returns scheme://host:port with the default port made explicit.
// Only ASCII letters are case-folded: Unicode folding can make distinct
// internationalized hosts compare equal, so any non-ASCII difference counts
// as a different origin.
func origin(u *url.URL) string {
	port := u.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443"}[u.Scheme]
	}
	host := u.Hostname()
	if !strings.Contains(host, "%") {
		// IPv6 zone identifiers (fe80::1%eth0) are case-sensitive interface
		// names, so hosts with a zone are compared byte for byte.
		host = asciiLower(host)
	}
	return u.Scheme + "://" + host + ":" + port
}

func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + ('a' - 'A')
		}
	}
	return string(b)
}

func describeError(err error, timeout time.Duration) string {
	if errors.Is(err, ErrPrivateTarget) {
		// Don't reveal the resolved address: tenants on shared agents could
		// otherwise map internal DNS names.
		return "blocked: " + ErrPrivateTarget.Error()
	}
	if errors.Is(err, context.DeadlineExceeded) || isTimeout(err) {
		return fmt.Sprintf("timeout after %s", timeout)
	}
	return err.Error()
}

func isTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// phaseTimer records request phases via httptrace. With redirects, DNS,
// connect and TLS are summed over all hops and TTFB is the last hop's first
// byte measured from the start, so phases stay within TTFB and the total.
// Hooks may fire from concurrent dial goroutines (Happy Eyeballs): only
// successful connects count, hence the mutex.
type phaseTimer struct {
	mu                      sync.Mutex
	start                   time.Time
	dnsStart                time.Time
	tlsStart, firstByte     time.Time
	dnsSum, connSum, tlsSum time.Duration
}

func (t *phaseTimer) trace() *httptrace.ClientTrace {
	now := time.Now
	return &httptrace.ClientTrace{
		DNSStart: func(httptrace.DNSStartInfo) { t.mu.Lock(); t.dnsStart = now(); t.mu.Unlock() },
		DNSDone: func(httptrace.DNSDoneInfo) {
			t.mu.Lock()
			if !t.dnsStart.IsZero() {
				t.dnsSum += now().Sub(t.dnsStart)
			}
			t.mu.Unlock()
		},
		// Happy Eyeballs may race several dials: the dial phase runs from
		// the first attempt to the winning connection.

		TLSHandshakeStart: func() { t.mu.Lock(); t.tlsStart = now(); t.mu.Unlock() },
		TLSHandshakeDone: func(_ tls.ConnectionState, err error) {
			t.mu.Lock()
			if err == nil && !t.tlsStart.IsZero() {
				t.tlsSum += now().Sub(t.tlsStart)
			}
			t.mu.Unlock()
		},
		GotFirstResponseByte: func() { t.mu.Lock(); t.firstByte = now(); t.mu.Unlock() },
	}
}

// dial wraps a DialContext so that connect time is measured per dial call:
// from the call to the winning connection, minus the DNS time inside it.
// Scoping it to the call means late Happy Eyeballs callbacks from a losing
// attempt cannot leak into another hop.
func (t *phaseTimer) dial(d func(ctx context.Context, network, addr string) (net.Conn, error)) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		t.mu.Lock()
		dnsBefore := t.dnsSum
		t.mu.Unlock()
		start := time.Now()
		conn, err := d(ctx, network, addr)
		if err == nil {
			elapsed := time.Since(start)
			t.mu.Lock()
			t.connSum += max(0, elapsed-(t.dnsSum-dnsBefore))
			t.mu.Unlock()
		}
		return conn, err
	}
}

func (t *phaseTimer) timings(total time.Duration) Timings {
	t.mu.Lock()
	defer t.mu.Unlock()
	return Timings{
		DNSMS:     ms(t.dnsSum),
		ConnectMS: ms(t.connSum),
		TLSMS:     ms(t.tlsSum),
		TTFBMS:    span(t.start, t.firstByte),
		TotalMS:   ms(total),
	}
}

func span(a, b time.Time) float64 {
	if a.IsZero() || b.IsZero() || b.Before(a) {
		return 0
	}
	return ms(b.Sub(a))
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }
