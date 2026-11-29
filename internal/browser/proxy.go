package browser

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/niklucky/signal/internal/check"
)

// proxy is a forward proxy on 127.0.0.1 that Chromium sends all of a run's
// traffic through. It resolves and dials targets itself, so the agent's
// private-address guard applies to every request the page makes: the
// document, subresources, redirects, XHR/fetch, WebSockets and service
// workers. One proxy serves one run, which lets it attribute blocked dials
// and dial timings to that run.
type proxy struct {
	// allowed reports whether an address may be dialed; nil allows all.
	allowed func(netip.Addr) bool
	timeout time.Duration
	lookup  func(ctx context.Context, host string) ([]netip.Addr, error)
	// slots bounds proxied requests and tunnels in flight, taken before
	// any DNS lookup or dial; ctx ends when the run's proxy closes.
	slots chan struct{}
	dials chan struct{} // lookups and dials in progress (the HTTP transport dials detached from requests)
	// dialWaiters counts dials waiting for a permit; beyond maxInflight
	// they fail at once instead of queueing.
	dialWaiters atomic.Int32
	ctx         context.Context
	cancel      context.CancelFunc

	ln  net.Listener
	srv *http.Server
	rp  *httputil.ReverseProxy
	tr  *http.Transport

	mu      sync.Mutex
	closed  bool
	conns   map[net.Conn]struct{} // hijacked client and target connections
	blocked map[string]bool       // hostnames refused by the guard
	timings map[string]dialTiming // first dial per host:port
}

type dialTiming struct {
	dns, connect time.Duration
}

// errBlocked marks a dial refused because the target is not public.
var errBlocked = check.ErrPrivateTarget

// maxInflight bounds concurrent proxied requests and tunnels per run
// (a variable so tests can lower it).
var maxInflight = 128

// maxDials bounds lookups and dials in progress per run.
const maxDials = 32

// publicAddr is the guard applied without AllowPrivate (a variable so tests
// can allow one loopback address and block another).
var publicAddr = check.AllowedTarget

// guardedDial connects and refuses locally delivered connections (a
// variable for the same reason: test targets are all on loopback).
var guardedDial = check.GuardedDial

func newProxy(allowPrivate bool, timeout time.Duration) (*proxy, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	p := &proxy{
		timeout: timeout,
		lookup: func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		},
		slots:   make(chan struct{}, maxInflight),
		dials:   make(chan struct{}, maxDials),
		ln:      ln,
		conns:   map[net.Conn]struct{}{},
		blocked: map[string]bool{},
		timings: map[string]dialTiming{},
	}
	p.ctx, p.cancel = context.WithCancel(context.Background())
	if !allowPrivate {
		p.allowed = publicAddr
	}
	p.tr = &http.Transport{
		Proxy:                  nil,
		DialContext:            p.dial,
		ResponseHeaderTimeout:  timeout,
		MaxResponseHeaderBytes: 1 << 20,
		ForceAttemptHTTP2:      false, // plain-HTTP forwarding only; HTTPS is tunnelled
		MaxIdleConns:           16,
		MaxIdleConnsPerHost:    4,
		IdleConnTimeout:        10 * time.Second,
	}
	p.rp = &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL = pr.In.URL // absolute-form request from the browser
			pr.Out.Host = pr.In.Host
			pr.Out.Header.Del("Proxy-Authorization")
			pr.Out.Header.Del("Proxy-Connection")
		},
		Transport:    p.tr,
		ErrorHandler: p.forwardError,
	}
	p.srv = &http.Server{
		Handler:           p,
		ReadHeaderTimeout: 10 * time.Second,
		ErrorLog:          nil,
	}
	go p.srv.Serve(ln)
	return p, nil
}

// addr is the proxy's host:port.
func (p *proxy) addr() string { return p.ln.Addr().String() }

// close stops the proxy and cuts every connection of the run.
func (p *proxy) close() {
	p.cancel()
	p.mu.Lock()
	p.closed = true
	conns := p.conns
	p.conns = map[net.Conn]struct{}{}
	p.mu.Unlock()
	p.srv.Close()
	p.tr.CloseIdleConnections()
	for c := range conns {
		c.Close()
	}
}

func (p *proxy) track(c net.Conn) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return false
	}
	p.conns[c] = struct{}{}
	return true
}

func (p *proxy) untrack(c net.Conn) {
	p.mu.Lock()
	delete(p.conns, c)
	p.mu.Unlock()
	c.Close()
}

// wasBlocked reports whether the guard refused a dial to host.
func (p *proxy) wasBlocked(host string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.blocked[strings.ToLower(host)]
}

// timing returns the first dial timing for host:port.
func (p *proxy) timing(hostport string) (dialTiming, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	t, ok := p.timings[strings.ToLower(hostport)]
	return t, ok
}

func (p *proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Take a slot before resolving or dialing anything, so a hostile page
	// cannot pile up lookups and sockets; waiting ends with the run.
	select {
	case p.slots <- struct{}{}:
		defer func() { <-p.slots }()
	case <-r.Context().Done():
		return
	case <-p.ctx.Done():
		return
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	stop := context.AfterFunc(p.ctx, cancel)
	defer stop()
	r = r.WithContext(ctx)
	switch {
	case r.Method == http.MethodConnect:
		p.tunnel(w, r)
	case r.URL.IsAbs() && r.URL.Scheme == "http":
		p.rp.ServeHTTP(w, r)
	default:
		http.Error(w, "unsupported proxy request", http.StatusBadRequest)
	}
}

func (p *proxy) forwardError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, errBlocked) {
		http.Error(w, "blocked: "+errBlocked.Error(), http.StatusForbidden)
		return
	}
	http.Error(w, "proxy error", http.StatusBadGateway)
}

// tunnel handles CONNECT (HTTPS and secure WebSockets).
func (p *proxy) tunnel(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), p.timeout)
	target, err := p.dial(ctx, "tcp", r.Host)
	cancel()
	if err != nil {
		status := http.StatusBadGateway
		if errors.Is(err, errBlocked) {
			status = http.StatusForbidden
		}
		http.Error(w, http.StatusText(status), status)
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		target.Close()
		http.Error(w, "hijacking not supported", http.StatusInternalServerError)
		return
	}
	client, buf, err := hj.Hijack()
	if err != nil {
		target.Close()
		return
	}
	if !p.track(client) {
		client.Close()
		target.Close()
		return
	}
	if !p.track(target) {
		p.untrack(client)
		target.Close()
		return
	}
	defer p.untrack(client)
	defer p.untrack(target)
	if _, err := io.WriteString(client, "HTTP/1.1 200 Connection established\r\n\r\n"); err != nil {
		return
	}
	const fromClient, fromTarget = 1, 2
	done := make(chan int, 2)
	go func() {
		// Bytes the browser sent after the CONNECT line (e.g. TLS
		// ClientHello) may already sit in the server's read buffer.
		if n := buf.Reader.Buffered(); n > 0 {
			b, _ := buf.Reader.Peek(n)
			target.Write(b)
		}
		io.Copy(target, client)
		done <- fromClient
	}()
	go func() {
		io.Copy(client, target)
		done <- fromTarget
	}()
	// When the browser's side ends, end both. When the target's side ends
	// first, pass the close on and give the browser a moment to read the
	// rest and finish its side, so the tail of a response is not reset.
	// Either way a half-open tunnel cannot hold its slot.
	if first := <-done; first == fromClient {
		client.Close()
		target.Close()
	} else {
		if cw, ok := client.(interface{ CloseWrite() error }); ok {
			cw.CloseWrite()
		}
		// The drain ends after 2 s whatever the other copy is doing (it may
		// be blocked writing to the target, not reading).
		drain := time.AfterFunc(2*time.Second, func() { client.Close(); target.Close() })
		defer drain.Stop()
		<-done
		client.Close()
		target.Close()
		return
	}
	<-done
}

// dial resolves and connects to addr, refusing non-public addresses unless
// private targets are allowed. The dialer's Control hook checks the exact
// address again at connect time.
func (p *proxy) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	// The run ends every dial, including ones the HTTP transport keeps
	// going after their request was canceled.
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	stop := context.AfterFunc(p.ctx, cancel)
	defer stop()
	if p.dialWaiters.Add(1) > int32(maxInflight) {
		p.dialWaiters.Add(-1)
		return nil, errors.New("too many connections in progress")
	}
	select {
	case p.dials <- struct{}{}:
		p.dialWaiters.Add(-1)
		defer func() { <-p.dials }()
	case <-ctx.Done():
		p.dialWaiters.Add(-1)
		return nil, ctx.Err()
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	start := time.Now()
	var ips []netip.Addr
	if ip, err := netip.ParseAddr(host); err == nil {
		ips = []netip.Addr{ip}
	} else {
		ips, err = p.lookup(ctx, host)
		if err != nil {
			return nil, err
		}
	}
	dnsDone := time.Now()
	dialer := &net.Dialer{Timeout: p.timeout}
	if p.allowed != nil {
		dialer.Control = p.control
		var public []netip.Addr
		for _, ip := range ips {
			if p.allowed(ip) {
				public = append(public, ip)
			}
		}
		if len(public) == 0 {
			p.mu.Lock()
			p.blocked[host] = true
			p.mu.Unlock()
			return nil, fmt.Errorf("%w", errBlocked)
		}
		ips = public
	}
	var lastErr error
	self := p.ln.Addr().(*net.TCPAddr).AddrPort()
	for _, ip := range ips {
		if ap, err := netip.ParseAddrPort(net.JoinHostPort(ip.String(), port)); err == nil && ap.Addr().Unmap() == self.Addr().Unmap() && ap.Port() == self.Port() {
			lastErr = errors.New("refusing to proxy to the proxy itself")
			continue
		}
		var c net.Conn
		var err error
		if p.allowed != nil {
			c, err = guardedDial(ctx, dialer, network, net.JoinHostPort(ip.String(), port))
		} else {
			c, err = dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		}
		if err == nil {
			key := net.JoinHostPort(host, port)
			p.mu.Lock()
			if _, ok := p.timings[key]; !ok {
				p.timings[key] = dialTiming{dns: dnsDone.Sub(start), connect: time.Since(dnsDone)}
			}
			p.mu.Unlock()
			return c, nil
		}
		if errors.Is(err, errBlocked) {
			p.mu.Lock()
			p.blocked[host] = true
			p.mu.Unlock()
		}
		lastErr = err
		if ctx.Err() != nil {
			break
		}
	}
	return nil, lastErr
}

// control re-checks the exact address being connected to.
func (p *proxy) control(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return fmt.Errorf("unexpected dial address %q", address)
	}
	if !p.allowed(ip) {
		return errBlocked
	}
	return nil
}
