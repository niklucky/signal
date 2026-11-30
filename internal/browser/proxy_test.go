package browser

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"
)

func TestProxyGuard(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "internal") }))
	defer target.Close()
	host := target.Listener.Addr().String()

	p, err := newProxy(false, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer p.close()

	// CONNECT to a loopback address is refused.
	c, err := net.Dial("tcp", p.addr())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", host, host)
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("CONNECT to loopback: %s", resp.Status)
	}

	// So is plain-HTTP forwarding, including via a name.
	_, port, _ := net.SplitHostPort(host)
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(&url.URL{Scheme: "http", Host: p.addr()})}}
	for _, u := range []string{target.URL, "http://localhost:" + port} {
		resp, err := client.Get(u)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("GET %s via proxy: %s", u, resp.Status)
		}
	}
	if !p.wasBlocked("127.0.0.1") || !p.wasBlocked("localhost") {
		t.Fatal("blocked hosts not recorded")
	}
}

func TestProxyForwardsWhenPrivateAllowed(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "hello") }))
	defer target.Close()
	p, err := newProxy(true, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer p.close()
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(&url.URL{Scheme: "http", Host: p.addr()})}}
	resp, err := client.Get(target.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("forward: %s", resp.Status)
	}
	if _, ok := p.timing(target.Listener.Addr().String()); !ok {
		t.Error("dial timing not recorded")
	}

	// The proxy never dials itself (a request loop).
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := p.dial(ctx, "tcp", p.addr()); err == nil || !strings.Contains(err.Error(), "proxy itself") {
		t.Fatalf("dial to the proxy itself: %v", err)
	}
}

func connect(t *testing.T, proxyAddr, target string) (*http.Response, net.Conn) {
	t.Helper()
	c, err := net.Dial("tcp", proxyAddr)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target)
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		c.Close()
		t.Fatal(err)
	}
	return resp, c
}

func TestProxyRefusesMappedAndMixedAddresses(t *testing.T) {
	var hits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	defer target.Close()
	_, port, _ := net.SplitHostPort(target.Listener.Addr().String())

	p, err := newProxy(false, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer p.close()
	// IPv4-mapped IPv6 loopback is loopback.
	resp, c := connect(t, p.addr(), "[::ffff:127.0.0.1]:"+port)
	c.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("mapped loopback: %s", resp.Status)
	}

	// A name resolving to both a refused and an allowed address only ever
	// dials the allowed one.
	allowOnlyIPv4Loopback(t)
	p2, err := newProxy(false, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer p2.close()
	var internalHits atomic.Int32
	ln6, err := net.Listen("tcp", "[::1]:"+port)
	if err == nil {
		go func() {
			for {
				c, err := ln6.Accept()
				if err != nil {
					return
				}
				internalHits.Add(1)
				c.Close()
			}
		}()
		defer ln6.Close()
	}
	p2.lookup = func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("::1"), netip.MustParseAddr("127.0.0.1")}, nil
	}
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(&url.URL{Scheme: "http", Host: p2.addr()})}}
	r2, err := client.Get("http://mixed.test:" + port + "/")
	if err != nil {
		t.Fatal(err)
	}
	r2.Body.Close()
	if r2.StatusCode != http.StatusOK || hits.Load() != 1 || internalHits.Load() != 0 {
		t.Fatalf("mixed answers: %s, allowed hits %d, refused hits %d", r2.Status, hits.Load(), internalHits.Load())
	}
}

func TestProxyBoundsWorkInFlight(t *testing.T) {
	old := maxInflight
	maxInflight = 1
	defer func() { maxInflight = old }()
	target, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	go func() {
		for {
			c, err := target.Accept()
			if err != nil {
				return
			}
			go func() { io.Copy(io.Discard, c) }()
		}
	}()
	p, err := newProxy(true, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer p.close()

	first, c1 := connect(t, p.addr(), target.Addr().String())
	if first.StatusCode != http.StatusOK {
		t.Fatalf("first tunnel: %s", first.Status)
	}
	// The second CONNECT waits for the slot the open tunnel holds.
	got := make(chan int, 1)
	go func() {
		resp, c2 := connect(t, p.addr(), target.Addr().String())
		c2.Close()
		got <- resp.StatusCode
	}()
	select {
	case code := <-got:
		t.Fatalf("second tunnel did not wait: %d", code)
	case <-time.After(300 * time.Millisecond):
	}
	c1.Close()
	select {
	case code := <-got:
		if code != http.StatusOK {
			t.Fatalf("second tunnel: %d", code)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("second tunnel never got the slot")
	}
}

// allowOnlyIPv4Loopback makes the guard treat 127.0.0.1 as the only allowed
// address (standing in for the public internet) and [::1] as internal.
func allowOnlyIPv4Loopback(t *testing.T) {
	oldAddr, oldDial := publicAddr, guardedDial
	publicAddr = func(ip netip.Addr) bool { return ip == netip.MustParseAddr("127.0.0.1") }
	guardedDial = func(ctx context.Context, d *net.Dialer, network, addr string) (net.Conn, error) {
		return d.DialContext(ctx, network, addr)
	}
	t.Cleanup(func() { publicAddr, guardedDial = oldAddr, oldDial })
}

func TestClipCopies(t *testing.T) {
	long := strings.Repeat("a", 10_000)
	c := clip(long, 500)
	if len(c) != 500 || unsafe.StringData(c) == unsafe.StringData(long) {
		t.Fatal("clipped string shares the original allocation")
	}
	short := long[:100] // a short slice of a larger string, e.g. a first line
	if unsafe.StringData(clip(short, 500)) == unsafe.StringData(long) {
		t.Fatal("short clipped string shares the original allocation")
	}
	if clip("é", 1) != "" || clip("ok", 10) != "ok" {
		t.Fatal("clip boundaries")
	}
}
