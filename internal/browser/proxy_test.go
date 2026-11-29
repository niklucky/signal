package browser

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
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
