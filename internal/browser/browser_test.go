package browser

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/niklucky/signal/internal/check"
)

// testRunner returns a runner for the local browser. Tests skip without
// one, unless SIGNAL_TEST_BROWSER=1 (CI) makes a missing browser fatal.
func testRunner(t *testing.T, allowPrivate bool) *Runner {
	t.Helper()
	path, err := Find(os.Getenv("SIGNAL_TEST_BROWSER_PATH"))
	if err != nil {
		if os.Getenv("SIGNAL_TEST_BROWSER") == "1" {
			t.Fatalf("browser required: %v", err)
		}
		t.Skipf("no browser: %v", err)
	}
	return New(Options{ExecPath: path, AllowPrivate: allowPrivate, NoSandbox: os.Getenv("SIGNAL_TEST_BROWSER_NO_SANDBOX") == "1"})
}

func browserSpec(url string, assertions ...check.Assertion) *check.Spec {
	return &check.Spec{
		ID: 7, Type: check.TypeBrowser, IntervalSeconds: 60, TimeoutMS: 15000,
		Browser: &check.BrowserConfig{URL: url, Assertions: assertions},
	}
}

func serve(t *testing.T, pages map[string]string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := pages[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		if strings.HasSuffix(r.URL.Path, ".js") {
			w.Header().Set("Content-Type", "application/javascript")
		} else {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
		}
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestRunCollectsPageHealth(t *testing.T) {
	r := testRunner(t, true)
	srv := serve(t, map[string]string{
		"/": `<!doctype html><html><head><title>Shop – Home</title></head><body>
<h1 id="hero">Welcome to the shop</h1>
<p class="price">Price: 42 EUR</p>
<script src="/app.js"></script>
<script>console.error("cart widget failed"); fetch("/api/missing");</script>
</body></html>`,
		"/app.js": `setTimeout(() => { throw new Error("boom in app.js"); }, 0);`,
	})
	s := browserSpec(srv.URL+"/",
		check.Assertion{Source: check.SourceTitle, Op: check.OpContains, Value: "Shop"},
		check.Assertion{Source: check.SourceText, Op: check.OpContains, Value: "Welcome"},
		check.Assertion{Source: check.SourceSelector, Path: ".price", Op: check.OpMatches, Value: `\d+ EUR`},
		check.Assertion{Source: check.SourceSelector, Path: "#nope", Op: check.OpNotExists},
		check.Assertion{Source: check.SourcePage, Op: check.OpNotBlank},
		check.Assertion{Source: check.SourceFailedRequests, Path: "/api/", Op: check.OpEq, Value: "1"},
		check.Assertion{Source: check.SourceConsoleErrors, Op: check.OpGte, Value: "1"},
		check.Assertion{Source: check.SourceFCP, Op: check.OpLt, Value: "15000"},
		check.Assertion{Source: check.SourceCLS, Op: check.OpLt, Value: "0.5"},
	)
	s.Browser.WaitUntil = check.WaitNetworkIdle
	if err := s.Validate(); err != nil {
		t.Fatal(err)
	}
	res := r.Run(context.Background(), s)
	if !res.OK {
		t.Fatalf("expected ok, got %q; assertions %+v; browser %+v", res.Error, res.Assertions, res.Browser)
	}
	b := res.Browser
	if res.StatusCode != 200 || b.Title != "Shop – Home" || b.Blank || b.TextLength == 0 {
		t.Fatalf("unexpected result %+v / %+v", res, b)
	}
	if b.JSErrorCount != 1 || len(b.JSErrors) != 1 || !strings.Contains(b.JSErrors[0].Text, "boom in app.js") {
		t.Errorf("js errors: %d %+v", b.JSErrorCount, b.JSErrors)
	}
	if b.FailedRequestCount != 1 || b.FailedRequests[0].Status != 404 || !strings.HasSuffix(b.FailedRequests[0].URL, "/api/missing") {
		t.Errorf("failed requests: %d %+v", b.FailedRequestCount, b.FailedRequests)
	}
	if b.ConsoleErrorCount < 1 || !strings.Contains(b.ConsoleErrors[0].Text, "cart widget failed") {
		t.Errorf("console errors: %d %+v", b.ConsoleErrorCount, b.ConsoleErrors)
	}
	if b.Requests < 3 || b.LoadMS <= 0 || b.FCPMS == nil || res.Timings.TotalMS <= 0 || res.Timings.TTFBMS <= 0 {
		t.Errorf("timings/requests: %+v %+v", res.Timings, b)
	}
	if res.Timings.ConnectMS <= 0 {
		t.Errorf("connect timing from proxy missing: %+v", res.Timings)
	}
}

func TestRunFailsOnBlankPageAndJSErrors(t *testing.T) {
	r := testRunner(t, true)
	srv := serve(t, map[string]string{
		"/": `<!doctype html><html><body><div id="root"></div><script>undefinedFunction();</script></body></html>`,
	})
	res := r.Run(context.Background(), browserSpec(srv.URL+"/",
		check.Assertion{Source: check.SourcePage, Op: check.OpNotBlank},
		check.Assertion{Source: check.SourceJSErrors, Op: check.OpEq, Value: "0"},
	))
	if res.OK || !res.Browser.Blank || res.Browser.JSErrorCount != 1 {
		t.Fatalf("expected blank page with a JS error, got %+v / %+v", res, res.Browser)
	}
	if res.Error != "assertion failed: page is blank" {
		t.Errorf("error = %q", res.Error)
	}
	if len(res.Assertions) != 3 || res.Assertions[2].OK || res.Assertions[2].Actual != "1" {
		t.Errorf("assertions: %+v", res.Assertions)
	}
}

func TestRunWaitsForSelectorAndDismissesDialogs(t *testing.T) {
	r := testRunner(t, true)
	srv := serve(t, map[string]string{
		"/": `<!doctype html><html><body><script>
alert("hello");
setTimeout(() => { const d = document.createElement("div"); d.id = "late"; d.textContent = "rendered late"; document.body.appendChild(d); }, 400);
</script></body></html>`,
	})
	s := browserSpec(srv.URL+"/", check.Assertion{Source: check.SourceSelector, Path: "#late", Op: check.OpEq, Value: "rendered late"})
	s.Browser.WaitForSelector = "#late"
	res := r.Run(context.Background(), s)
	if !res.OK {
		t.Fatalf("expected ok, got %q %+v", res.Error, res.Assertions)
	}
}

func TestRunTimesOut(t *testing.T) {
	r := testRunner(t, true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
		}
	}))
	defer srv.Close()
	s := browserSpec(srv.URL + "/")
	s.TimeoutMS = 1500
	start := time.Now()
	res := r.Run(context.Background(), s)
	if res.OK || !strings.HasPrefix(res.Error, "timeout after 1.5s") {
		t.Fatalf("expected timeout, got %q", res.Error)
	}
	if time.Since(start) > 8*time.Second {
		t.Errorf("run took %s", time.Since(start))
	}
}

func TestRunBlocksPrivateTargets(t *testing.T) {
	r := testRunner(t, false)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		fmt.Fprint(w, "<title>internal</title>")
	}))
	defer srv.Close()
	_, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	// Chromium bypasses proxies for loopback by default; both forms must
	// still go through the guard.
	for _, u := range []string{srv.URL + "/", "http://localhost:" + port + "/"} {
		res := r.Run(context.Background(), browserSpec(u))
		if res.OK || res.Error != "blocked: target address is not public" {
			t.Errorf("%s: expected blocked, got ok=%v %q", u, res.OK, res.Error)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("private server was reached %d times", hits.Load())
	}
}

// TestRunBlocksPrivateSubresources allows only 127.0.0.1 and checks that a
// page there cannot load anything from [::1] (standing in for an internal
// address), whether as a script, a fetch, an iframe or a redirect target.
func TestRunBlocksPrivateSubresources(t *testing.T) {
	r := testRunner(t, false)
	ln6, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		t.Skip("no IPv6 loopback")
	}
	var internalHits atomic.Int32
	internal := &httptest.Server{Listener: ln6, Config: &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		internalHits.Add(1)
		fmt.Fprint(w, "secret")
	})}}
	internal.Start()
	defer internal.Close()
	ln6tls, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		t.Fatal(err)
	}
	internalTLS := &httptest.Server{Listener: ln6tls, Config: &http.Server{Handler: internal.Config.Handler}}
	internalTLS.StartTLS()
	defer internalTLS.Close()

	old := publicAddr
	publicAddr = func(ip netip.Addr) bool { return ip == netip.MustParseAddr("127.0.0.1") }
	defer func() { publicAddr = old }()

	srv := serve(t, map[string]string{
		"/": `<!doctype html><html><body><p>public page</p>
<script src="` + internal.URL + `/x.js"></script>
<iframe src="` + internal.URL + `/frame"></iframe>
<script src="` + internalTLS.URL + `/tls.js"></script>
<script>
fetch("` + internal.URL + `/api").catch(() => {});
fetch("/redirect").catch(() => {});
try { new WebSocket("` + strings.Replace(internal.URL, "http", "ws", 1) + `/ws"); } catch (e) {}
try { new WebSocket("` + strings.Replace(internalTLS.URL, "https", "wss", 1) + `/ws"); } catch (e) {}
</script>
</body></html>`,
	})
	mux := srv.Config.Handler
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, internal.URL+"/redirected", http.StatusFound)
			return
		}
		mux.ServeHTTP(w, r)
	})
	s := browserSpec(srv.URL+"/", check.Assertion{Source: check.SourceText, Op: check.OpContains, Value: "public page"})
	s.Browser.WaitUntil = check.WaitNetworkIdle
	res := r.Run(context.Background(), s)
	if !res.OK {
		t.Fatalf("public page should load: %q", res.Error)
	}
	if internalHits.Load() != 0 {
		t.Fatalf("internal server was reached %d times", internalHits.Load())
	}
	if res.Browser.FailedRequestCount < 4 {
		t.Errorf("expected blocked subresources as failed requests, got %+v", res.Browser.FailedRequests)
	}

	// A page that redirects to an internal address is reported as blocked.
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		target := internal.URL
		if r.URL.Path == "/tls" {
			target = internalTLS.URL
		}
		http.Redirect(w, r, target+"/admin", http.StatusFound)
	})
	for _, path := range []string{"/plain", "/tls"} {
		res = r.Run(context.Background(), browserSpec(srv.URL+path))
		if res.OK || res.Error != "blocked: target address is not public" {
			t.Errorf("redirect %s to internal: ok=%v %q", path, res.OK, res.Error)
		}
	}
	if internalHits.Load() != 0 {
		t.Fatalf("internal server was reached %d times", internalHits.Load())
	}
}

func TestSelfTest(t *testing.T) {
	r := testRunner(t, false)
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	if err := r.SelfTest(ctx); err != nil {
		t.Fatal(err)
	}
}
