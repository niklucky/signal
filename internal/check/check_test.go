package check

import (
	"context"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

func spec(url string, assertions ...Assertion) *Spec {
	return &Spec{
		ID: 1, Type: TypeHTTP, IntervalSeconds: 60, TimeoutMS: 2000,
		HTTP: &HTTPConfig{Method: http.MethodGet, URL: url, Assertions: assertions},
	}
}

var allowLocal = RunOptions{AllowPrivate: true, UserAgent: "signal-test"}

func TestRunHTTPAssertions(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != "secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"status":"ok","items":[{"id":1},{"id":2}],"count":2,"version":"1.4.2"}`))
	}))
	defer srv.Close()

	s := spec(srv.URL,
		Assertion{Source: SourceStatusCode, Op: OpEq, Value: "200"},
		Assertion{Source: SourceHeader, Path: "content-type", Op: OpContains, Value: "json"},
		Assertion{Source: SourceJSON, Path: "status", Op: OpEq, Value: "ok"},
		Assertion{Source: SourceJSON, Path: "items.#", Op: OpGte, Value: "2"},
		Assertion{Source: SourceJSON, Path: "count", Op: OpEq, Value: "2.0"},
		Assertion{Source: SourceJSON, Path: "version", Op: OpMatches, Value: `^1\.\d+`},
		Assertion{Source: SourceJSON, Path: "error", Op: OpNotExists},
		Assertion{Source: SourceResponseTime, Op: OpLt, Value: "2000"},
		Assertion{Source: SourceJSONSchema, Op: OpValid, Value: `{"type":"object","required":["status","items"],"properties":{"items":{"type":"array","minItems":1}}}`},
	)
	s.HTTP.Headers = []Header{{Name: "X-Api-Key", Value: "secret", Secret: true}}
	if err := s.Validate(); err != nil {
		t.Fatalf("validate: %v", err)
	}
	res := Run(context.Background(), s, allowLocal)
	if !res.OK {
		t.Fatalf("expected ok, got error %q; assertions %+v", res.Error, res.Assertions)
	}
	if res.StatusCode != 200 || res.Timings.TotalMS <= 0 || res.Timings.TTFBMS <= 0 {
		t.Fatalf("unexpected result %+v", res)
	}
	if len(res.Assertions) != 9 {
		t.Fatalf("want 9 assertion results, got %d", len(res.Assertions))
	}
	if res.Assertions[8].Value != "" {
		t.Fatalf("schema should not be echoed into results")
	}

	// Without the key the implicit status check fails.
	s.HTTP.Headers = nil
	s.HTTP.Assertions = nil
	res = Run(context.Background(), s, allowLocal)
	if res.OK || res.StatusCode != 401 || !strings.Contains(res.Error, "status_code") {
		t.Fatalf("expected implicit status failure, got %+v", res)
	}
}

func TestRunHTTPFailures(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/slow":
			time.Sleep(1500 * time.Millisecond)
		case "/html":
			w.Write([]byte("<html>Something went wrong</html>"))
		case "/redirect":
			http.Redirect(w, r, "/html", http.StatusFound)
		}
	}))
	defer srv.Close()

	s := spec(srv.URL + "/slow")
	s.TimeoutMS = 500
	if res := Run(context.Background(), s, allowLocal); res.OK || !strings.Contains(res.Error, "timeout") {
		t.Fatalf("expected timeout, got %+v", res)
	}

	s = spec(srv.URL+"/html", Assertion{Source: SourceJSON, Path: "a", Op: OpExists})
	if res := Run(context.Background(), s, allowLocal); res.OK || !strings.Contains(res.Error, "not valid JSON") {
		t.Fatalf("expected JSON failure, got %+v", res)
	}

	s = spec(srv.URL+"/html", Assertion{Source: SourceBody, Op: OpNotContains, Value: "went wrong"})
	if res := Run(context.Background(), s, allowLocal); res.OK {
		t.Fatalf("expected body assertion failure, got %+v", res)
	}

	s = spec(srv.URL + "/redirect")
	if res := Run(context.Background(), s, allowLocal); res.StatusCode != 302 {
		t.Fatalf("expected 302 without following, got %d", res.StatusCode)
	}
	s.HTTP.FollowRedirects = true
	if res := Run(context.Background(), s, allowLocal); res.StatusCode != 200 {
		t.Fatalf("expected 200 after following, got %d", res.StatusCode)
	}
}

func TestPrivateTargetsBlocked(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()

	res := Run(context.Background(), spec(srv.URL), RunOptions{})
	if res.OK || !strings.HasPrefix(res.Error, "blocked:") {
		t.Fatalf("expected loopback to be blocked, got %+v", res)
	}
	// "localhost" resolves to loopback; the guard runs on the resolved address.
	res = Run(context.Background(), spec(strings.Replace(srv.URL, "127.0.0.1", "localhost", 1)), RunOptions{})
	if res.OK || !strings.HasPrefix(res.Error, "blocked:") {
		t.Fatalf("expected localhost to be blocked, got %+v", res)
	}
}

func TestIsPublicAddr(t *testing.T) {
	cases := map[string]bool{
		"8.8.8.8": true, "1.1.1.1": true, "2606:4700:4700::1111": true,
		"127.0.0.1": false, "10.1.2.3": false, "172.16.0.1": false, "192.168.1.1": false,
		"169.254.169.254": false, "100.64.0.1": false, "0.0.0.0": false, "::1": false,
		"fe80::1": false, "fd00::1": false, "::ffff:127.0.0.1": false, "64:ff9b::a00:1": false,
		"224.0.0.1": false, "255.255.255.255": false, "168.63.129.16": false,
		"fe80::1%eth0": false, "2606:4700::1111%eth0": false, "64:ff9b::a00:1%eth0": false,
	}
	for addr, want := range cases {
		if got := IsPublicAddr(netip.MustParseAddr(addr)); got != want {
			t.Errorf("IsPublicAddr(%s) = %v, want %v", addr, got, want)
		}
	}
}

func TestStatusCodeIn(t *testing.T) {
	for _, tc := range []struct {
		code, expr string
		want       bool
	}{
		{"200", "200-299", true}, {"304", "200-299,304", true}, {"404", "200-299,304", false}, {"201", "201", true},
	} {
		got, err := compare(SourceStatusCode, OpIn, tc.code, true, tc.expr, true)
		if err != nil || got != tc.want {
			t.Errorf("in(%s, %s) = %v, %v", tc.code, tc.expr, got, err)
		}
	}
}

func TestValidate(t *testing.T) {
	bad := []*Spec{
		spec("ftp://example.com"),
		spec("https://user:pass@example.com"),
		spec("https://example.com", Assertion{Source: SourceJSON, Op: OpEq, Value: "x"}),
		spec("https://example.com", Assertion{Source: SourceBody, Op: OpMatches, Value: "("}),
		spec("https://example.com", Assertion{Source: SourceResponseTime, Op: OpContains, Value: "1"}),
		spec("https://example.com", Assertion{Source: SourceJSONSchema, Op: OpValid, Value: `{"$ref":"https://evil.example/schema.json"}`}),
		spec("https://example.com", Assertion{Source: SourceJSONSchema, Op: OpValid, Value: `{"$ref":"file:///etc/passwd"}`}),
	}
	for i, s := range bad {
		if err := s.Validate(); err == nil {
			t.Errorf("case %d: expected validation error", i)
		}
	}
	s := spec("https://example.com")
	s.IntervalSeconds = 5
	if err := s.Validate(); err == nil {
		t.Error("expected interval error")
	}
	s = spec("https://example.com")
	s.HTTP.Headers = []Header{{Name: "Bad Header", Value: "x"}}
	if err := s.Validate(); err == nil {
		t.Error("expected header error")
	}
	if err := spec("https://example.com/api?x=1").Validate(); err != nil {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestRedirectStripsSecretsCrossOrigin(t *testing.T) {
	var gotSecret, gotPlain, gotAuth string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotSecret, gotPlain, gotAuth = r.Header.Get("X-Api-Key"), r.Header.Get("X-Trace"), r.Header.Get("Authorization")
	}))
	defer other.Close()
	sameSecret := ""
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/same":
			http.Redirect(w, r, "/landing", http.StatusFound)
		case "/landing":
			sameSecret = r.Header.Get("X-Api-Key")
		default:
			http.Redirect(w, r, other.URL, http.StatusFound)
		}
	}))
	defer origin.Close()

	s := spec(origin.URL + "/away")
	s.HTTP.FollowRedirects = true
	// Same host, different port: Go itself would forward Authorization here.
	s.HTTP.Headers = []Header{{Name: "X-Api-Key", Value: "k", Secret: true}, {Name: "X-Trace", Value: "t"}, {Name: "Authorization", Value: "Bearer plain"}}
	if res := Run(context.Background(), s, allowLocal); !res.OK {
		t.Fatalf("unexpected failure: %s", res.Error)
	}
	if gotSecret != "" || gotAuth != "" || gotPlain != "t" {
		t.Fatalf("cross-origin redirect: secret=%q plain=%q", gotSecret, gotPlain)
	}
	s.HTTP.URL = origin.URL + "/same"
	Run(context.Background(), s, allowLocal)
	if sameSecret != "k" {
		t.Fatalf("same-origin redirect should keep secret, got %q", sameSecret)
	}
}

func TestTruncatedBodyFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "1000")
		w.WriteHeader(200)
		w.Write([]byte(strings.Repeat("a", 100)))
		conn, _, _ := w.(http.Hijacker).Hijack()
		conn.Close()
	}))
	defer srv.Close()
	opts := allowLocal
	opts.MaxBody = 10
	if res := Run(context.Background(), spec(srv.URL), opts); res.OK || !strings.Contains(res.Error, "reading body") {
		t.Fatalf("expected body read failure, got %+v", res)
	}
}

func TestEqualitySemantics(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Id", "00123")
		w.Write([]byte(`{"n":2,"s":"00123"}`))
	}))
	defer srv.Close()
	for _, tc := range []struct {
		a    Assertion
		want bool
	}{
		{Assertion{Source: SourceHeader, Path: "X-Id", Op: OpEq, Value: "123"}, false},
		{Assertion{Source: SourceHeader, Path: "X-Id", Op: OpEq, Value: "00123"}, true},
		{Assertion{Source: SourceJSON, Path: "s", Op: OpEq, Value: "123"}, false},
		{Assertion{Source: SourceJSON, Path: "n", Op: OpEq, Value: "2.0"}, true},
		{Assertion{Source: SourceStatusCode, Op: OpEq, Value: "200.0"}, true},
	} {
		res := Run(context.Background(), spec(srv.URL, tc.a), allowLocal)
		if res.OK != tc.want {
			t.Errorf("%+v: ok=%v, want %v (%s)", tc.a, res.OK, tc.want, res.Error)
		}
	}
}

func TestOriginFolding(t *testing.T) {
	parse := func(s string) *url.URL { u, _ := url.Parse(s); return u }
	if origin(parse("https://API.example.com/x")) != origin(parse("https://api.example.com:443/y")) {
		t.Error("ASCII case and default port should not change the origin")
	}
	// KELVIN SIGN (U+212A) lowercases to ASCII "k" under Unicode folding.
	if origin(parse("https://key.example.com")) == origin(parse("https://Key.example.com")) {
		t.Error("non-ASCII hostnames must not fold onto ASCII ones")
	}
	if origin(parse("https://example.com")) == origin(parse("http://example.com")) {
		t.Error("scheme change is an origin change")
	}
	if origin(parse("http://[fe80::1%25eth0]:8080")) == origin(parse("http://[fe80::1%25ETH0]:8080")) {
		t.Error("IPv6 zone identifiers are case-sensitive")
	}
}

func TestDrainCapFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		chunk := make([]byte, 1<<20)
		for range 40 {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	}))
	defer srv.Close()
	s := spec(srv.URL)
	s.TimeoutMS = 10_000
	if res := Run(context.Background(), s, allowLocal); res.OK || !strings.Contains(res.Error, "not read to the end") {
		t.Fatalf("expected oversized response to fail, got ok=%v err=%q", res.OK, res.Error)
	}
}

func TestSaveOnlyLimits(t *testing.T) {
	s := spec("https://example.com", Assertion{Source: SourceBody, Op: OpContains, Value: strings.Repeat("a", MaxAssertionValue+1)})
	if err := s.Validate(); err != nil {
		t.Fatalf("agents must keep running saved checks: %v", err)
	}
	if err := s.ValidateForSave(nil); err == nil {
		t.Fatal("expected save-time value limit")
	}
	// Unchanged assertions from the saved version are exempt.
	if err := s.ValidateForSave(s); err != nil {
		t.Fatalf("unchanged legacy assertion should not block saving: %v", err)
	}
	big := strings.Repeat("v", MaxHeaderValue+1)
	h := spec("https://example.com")
	h.HTTP.Headers = []Header{{Name: "X-Big", Value: big}}
	if err := h.ValidateForSave(nil); err == nil {
		t.Fatal("expected header value limit")
	}
	if err := h.ValidateForSave(h); err != nil {
		t.Fatalf("unchanged header should be exempt: %v", err)
	}
	h.HTTP.Headers[0].Secret = true // ciphertext: measured by the caller instead
	if err := h.ValidateForSave(nil); err != nil {
		t.Fatalf("secret header ciphertext must not be measured: %v", err)
	}
}

func TestDiagnosticsBounded(t *testing.T) {
	long := strings.Repeat("p", 5000)
	r := &response{statusCode: 200, body: []byte(`{}`)}
	res := evaluate(Assertion{Source: SourceJSON, Path: long, Op: OpExists}, r)
	if res.OK || len(res.Path) > 300 || len(res.Message) > maxMessageLen+5 {
		t.Fatalf("diagnostics not bounded: path %d, message %d", len(res.Path), len(res.Message))
	}
}

func TestDrainExactlyAtCap(t *testing.T) {
	const keep = 10
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(keep+maxDrain))
		chunk := make([]byte, 1<<20)
		w.Write(chunk[:keep])
		for range maxDrain >> 20 {
			w.Write(chunk)
		}
	}))
	defer srv.Close()
	s := spec(srv.URL)
	s.TimeoutMS = 10_000
	opts := allowLocal
	opts.MaxBody = keep
	res := Run(context.Background(), s, opts)
	if !res.OK || res.BodySize != keep+maxDrain {
		t.Fatalf("complete response at the cap should pass: ok=%v size=%d err=%q", res.OK, res.BodySize, res.Error)
	}
}

// TestRedirectPhasesConsistent: with redirects, summed phases never exceed
// TTFB, and TTFB never exceeds the total.
func TestRedirectPhasesConsistent(t *testing.T) {
	final := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(20 * time.Millisecond)
		w.Write([]byte("ok"))
	}))
	defer final.Close()
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, final.URL, http.StatusFound)
	}))
	defer first.Close()
	s := spec(first.URL)
	s.HTTP.FollowRedirects = true
	opts := allowLocal
	opts.RootCAs = x509.NewCertPool()
	opts.RootCAs.AddCert(final.Certificate())
	res := Run(context.Background(), s, opts)
	tm := res.Timings
	if tm.TLSMS <= 0 || tm.ConnectMS <= 0 {
		t.Fatalf("expected connect and TLS phases: %+v", tm)
	}
	if phases := tm.DNSMS + tm.ConnectMS + tm.TLSMS; phases > tm.TTFBMS+0.5 || tm.TTFBMS > tm.TotalMS+0.5 {
		t.Fatalf("inconsistent phases: %+v", tm)
	}
}

func TestAllowedTargetRefusesHostAddresses(t *testing.T) {
	as, err := net.InterfaceAddrs()
	if err != nil || len(as) == 0 {
		t.Skip("no interface addresses")
	}
	for _, a := range as {
		p, err := netip.ParsePrefix(a.String())
		if err != nil {
			continue
		}
		if !isHostAddr(p.Addr()) || AllowedTarget(p.Addr()) {
			t.Errorf("own address %s allowed", p.Addr())
		}
	}
	if isHostAddr(netip.MustParseAddr("8.8.8.8")) {
		t.Error("8.8.8.8 reported as a host address")
	}
	if !AllowedTarget(netip.MustParseAddr("8.8.8.8")) {
		t.Error("public address refused")
	}
}

func TestGuardedDialRefusesLocalDelivery(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	_, err = GuardedDial(context.Background(), &net.Dialer{}, "tcp", ln.Addr().String())
	if !errors.Is(err, ErrPrivateTarget) {
		t.Fatalf("locally delivered connection allowed: %v", err)
	}
}
