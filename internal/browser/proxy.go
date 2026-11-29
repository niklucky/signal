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
	allowed  func(netip.Addr) bool
	timeout  time.Duration
	resolver *net.Resolver

	ln  net.Listener
	srv *http.Server
	rp  *httputil.ReverseProxy
	tr  *http.Transport

	mu      sync.Mutex
	closed  bool
	conns   map[net.Conn]struct{} // hijacked client and target connections
	blocked map[string]bool       // hostnames refused by the guard
	dials   map[string]dialTiming // first dial per host:port
}

type dialTiming struct {
	dns, connect time.Duration
}

// errBlocked marks a dial refused because the target is not public.
var errBlocked = check.ErrPrivateTarget

// maxTunnels bounds concurrent CONNECT tunnels per run.
const maxTunnels = 256

// publicAddr is the guard applied without AllowPrivate (a variable so tests
// can allow one loopback address and block another).
var publicAddr = check.IsPublicAddr

func newProxy(allowPrivate bool, timeout time.Duration) (*proxy, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	p := &proxy{
		timeout:  timeout,
		resolver: net.DefaultResolver,
		ln:       ln,
		conns:    map[net.Conn]struct{}{},
		blocked:  map[string]bool{},
		dials:    map[string]dialTiming{},
	}
	if !allowPrivate {
		p.allowed = publicAddr
	}
	p.tr = &http.Transport{
		Proxy:                  nil,
		DialContext:            p.dial,
		ResponseHeaderTimeout:  timeout,
		MaxResponseHeaderBytes: 1 << 20,
		ForceAttemptHTTP2:      false, // plain-HTTP forwarding only; HTTPS is tunnelled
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
	if p.closed || len(p.conns) >= 2*maxTunnels {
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

// anyBlocked reports whether the guard refused any dial in this run.
func (p *proxy) anyBlocked() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.blocked) > 0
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
	t, ok := p.dials[strings.ToLower(hostport)]
	return t, ok
}

func (p *proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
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
	done := make(chan struct{}, 2)
	go func() {
		// Bytes the browser sent after the CONNECT line (e.g. TLS
		// ClientHello) may already sit in the server's read buffer.
		if n := buf.Reader.Buffered(); n > 0 {
			b, _ := buf.Reader.Peek(n)
			target.Write(b)
		}
		io.Copy(target, client)
		closeWrite(target)
		done <- struct{}{}
	}()
	go func() {
		io.Copy(client, target)
		closeWrite(client)
		done <- struct{}{}
	}()
	<-done
	<-done
}

func closeWrite(c net.Conn) {
	if tc, ok := c.(interface{ CloseWrite() error }); ok {
		tc.CloseWrite()
	} else {
		c.Close()
	}
}

// dial resolves and connects to addr, refusing non-public addresses unless
// private targets are allowed. The dialer's Control hook checks the exact
// address again at connect time.
func (p *proxy) dial(ctx context.Context, network, addr string) (net.Conn, error) {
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
		ips, err = p.resolver.LookupNetIP(ctx, "ip", host)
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
		c, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if err == nil {
			key := net.JoinHostPort(host, port)
			p.mu.Lock()
			if _, ok := p.dials[key]; !ok {
				p.dials[key] = dialTiming{dns: dnsDone.Sub(start), connect: time.Since(dnsDone)}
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
