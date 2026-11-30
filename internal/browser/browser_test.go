package browser

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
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
		if r.URL.Path == "/moved.png" {
			http.Redirect(w, r, "/missing.png", http.StatusFound)
			return
		}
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
	tlsSrv := httptest.NewTLSServer(srv.Config.Handler)
	defer tlsSrv.Close()
	for _, u := range []string{srv.URL + "/", "http://localhost:" + port + "/", tlsSrv.URL + "/"} {
		spec := browserSpec(u)
		spec.Browser.WaitForSelector = "#never" // must not wait on the proxy's error page
		start := time.Now()
		res := r.Run(context.Background(), spec)
		if res.OK || res.Error != "blocked: target address is not public" || res.StatusCode != 0 {
			t.Errorf("%s: expected blocked, got ok=%v status=%d %q", u, res.OK, res.StatusCode, res.Error)
		}
		if d := time.Since(start); d > 8*time.Second {
			t.Errorf("%s: blocked run took %s", u, d)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("private server was reached %d times", hits.Load())
	}
}

func TestRunNetworkIdleWaitsForLateFrames(t *testing.T) {
	r := testRunner(t, true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/frame" {
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, "<p>start")
			w.(http.Flusher).Flush()
			time.Sleep(1500 * time.Millisecond) // the frame's document keeps streaming
			fmt.Fprint(w, " end</p>")
			return
		}
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<!doctype html><p>main</p><script>
addEventListener("load", () => { const f = document.createElement("iframe"); f.src = "/frame"; document.body.appendChild(f); });
</script>`)
	}))
	defer srv.Close()
	s := browserSpec(srv.URL + "/")
	s.Browser.WaitUntil = check.WaitNetworkIdle
	res := r.Run(context.Background(), s)
	if !res.OK || res.Timings.TotalMS < 1500 {
		t.Fatalf("network idle did not wait for the late frame: ok=%v %q total=%.0f ms", res.OK, res.Error, res.Timings.TotalMS)
	}
}

func TestRunReportsTheFinalDocument(t *testing.T) {
	r := testRunner(t, true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		if r.URL.Path == "/broken" {
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, "<title>Error</title><h1>Internal error</h1>")
			return
		}
		fmt.Fprint(w, `<!doctype html><title>Loading</title><script>location.replace("/broken")</script>`)
	}))
	defer srv.Close()
	s := browserSpec(srv.URL + "/")
	s.Browser.WaitUntil = check.WaitNetworkIdle
	res := r.Run(context.Background(), s)
	if res.OK || res.StatusCode != 500 || res.Browser.Title != "Error" || !strings.HasSuffix(res.Browser.FinalURL, "/broken") {
		t.Fatalf("client-side redirect to a 500: ok=%v status=%d title=%q url=%q", res.OK, res.StatusCode, res.Browser.Title, res.Browser.FinalURL)
	}
}

func TestRunCountsFilteredMessagesExactly(t *testing.T) {
	r := testRunner(t, true)
	var srvURL string
	srv := serve(t, map[string]string{
		// More third-party noise than any sample keeps, then one
		// first-party error from /app.js.
		"/": `<!doctype html><p>x</p><script>for (let i = 0; i < 600; i++) console.error("noise " + i);
fetch("/missing/" + "a".repeat(600) + "TAIL").catch(() => {});</script><script src="/app.js"></script>`,
		"/app.js": `console.error("cart failed");`,
	})
	srvURL = srv.URL
	appFilter := "^" + regexp.QuoteMeta(srvURL+"/app.js")
	spec := browserSpec(srv.URL+"/",
		check.Assertion{Source: check.SourceConsoleErrors, Path: "cart failed", Op: check.OpEq, Value: "1"},
		check.Assertion{Source: check.SourceConsoleErrors, Path: appFilter, Op: check.OpEq, Value: "1"},
		check.Assertion{Source: check.SourceConsoleErrors, Op: check.OpEq, Value: "601"},
		// Filters see the full URL, not the clipped one kept for display.
		check.Assertion{Source: check.SourceFailedRequests, Path: "TAIL$", Op: check.OpEq, Value: "1"},
	)
	spec.Browser.WaitUntil = check.WaitNetworkIdle
	res := r.Run(context.Background(), spec)
	if !res.OK {
		t.Fatalf("filtered counts: %q %+v", res.Error, res.Assertions)
	}
	if len(res.Browser.ConsoleErrors) != check.MaxPageMessages || res.Browser.ConsoleErrorCount != 601 {
		t.Errorf("sample %d, count %d", len(res.Browser.ConsoleErrors), res.Browser.ConsoleErrorCount)
	}
}

func TestRunBlocksPopups(t *testing.T) {
	r := testRunner(t, true)
	srv := serve(t, map[string]string{
		"/": `<!doctype html><p id="r"></p><script>document.getElementById("r").textContent = window.open("about:blank") ? "opened" : "blocked";</script>`,
	})
	res := r.Run(context.Background(), browserSpec(srv.URL+"/", check.Assertion{Source: check.SourceSelector, Path: "#r", Op: check.OpEq, Value: "blocked"}))
	if !res.OK {
		t.Fatalf("popup was not blocked: %q %+v", res.Error, res.Assertions)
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

	allowOnlyIPv4Loopback(t)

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

// TestRunClientSideRedirectToFailures: a page that navigates itself to a
// refused or unreachable target must not pass on the first document.
func TestRunClientSideRedirectToFailures(t *testing.T) {
	r := testRunner(t, false)
	ln6, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		t.Skip("no IPv6 loopback")
	}
	internal := &httptest.Server{Listener: ln6, Config: &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})}}
	internal.StartTLS()
	defer internal.Close()
	closed, _ := net.Listen("tcp", "127.0.0.1:0")
	closedAddr := closed.Addr().String()
	closed.Close()

	allowOnlyIPv4Loopback(t)

	var target string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprintf(w, `<!doctype html><title>start</title><p>start</p><script>setTimeout(() => location.href = %q, 50)</script>`, target)
	}))
	defer srv.Close()
	cases := map[string]string{
		internal.URL + "/admin":        "blocked: target address is not public",
		"https://" + closedAddr + "/x": "navigation to https://" + closedAddr + "/x failed: net::ERR_TUNNEL_CONNECTION_FAILED",
	}
	for tgt, want := range cases {
		target = tgt
		s := browserSpec(srv.URL + "/")
		s.Browser.WaitUntil = check.WaitNetworkIdle
		res := r.Run(context.Background(), s)
		if res.OK {
			t.Errorf("%s: passed on the first document", tgt)
			continue
		}
		if want != "" && res.Error != want {
			t.Errorf("%s: error %q, want %q", tgt, res.Error, want)
		}
		t.Logf("%s: %q status=%d", tgt, res.Error, res.StatusCode)
	}
}

// TestRunWaitsAgainAfterNavigation: the wait-for selector must hold on the
// document that is read, not on one the page navigated away from.
func TestRunWaitsAgainAfterNavigation(t *testing.T) {
	r := testRunner(t, true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		if r.URL.Path == "/next" {
			time.Sleep(300 * time.Millisecond)
			fmt.Fprint(w, `<!doctype html><title>next</title><p>no ready marker here</p>`)
			return
		}
		fmt.Fprint(w, `<!doctype html><title>first</title><p id="ready">ready</p><script>setTimeout(() => location.href = "/next", 100)</script>`)
	}))
	defer srv.Close()
	s := browserSpec(srv.URL + "/")
	s.TimeoutMS = 3000
	s.Browser.WaitForSelector = "#ready"
	s.Browser.WaitUntil = check.WaitNetworkIdle
	res := r.Run(context.Background(), s)
	if res.OK || !strings.Contains(res.Error, `waiting for selector "#ready"`) {
		t.Fatalf("passed on the previous document's readiness: ok=%v %q title=%q", res.OK, res.Error, res.Browser.Title)
	}
}

// TestRunFollowsCrossSiteFrames: with site isolation on, a cross-site
// iframe runs in its own process; its errors, failed requests and loading
// must still count.
func TestRunFollowsCrossSiteFrames(t *testing.T) {
	r := testRunner(t, true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		switch r.URL.Path {
		case "/frame":
			fmt.Fprint(w, `<!doctype html><p>frame</p><script>fetch("/frame-missing"); setTimeout(() => { throw new Error("boom in frame") }, 0); console.error("frame console")</script>`)
			w.(http.Flusher).Flush()
			time.Sleep(1200 * time.Millisecond) // still loading
			fmt.Fprint(w, `<p>end</p>`)
		case "/":
			_, port, _ := net.SplitHostPort(r.Host)
			// localhost is a different site from 127.0.0.1.
			fmt.Fprintf(w, `<!doctype html><p>main</p><iframe src="http://localhost:%s/frame"></iframe>`, port)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	s := browserSpec(srv.URL + "/")
	s.Browser.WaitUntil = check.WaitNetworkIdle
	res := r.Run(context.Background(), s)
	if !res.OK {
		t.Fatalf("run failed: %q", res.Error)
	}
	b := res.Browser
	if b.JSErrorCount != 1 || b.ConsoleErrorCount < 1 || b.FailedRequestCount != 1 {
		t.Errorf("frame events not collected: js=%d console=%d failed=%d %+v", b.JSErrorCount, b.ConsoleErrorCount, b.FailedRequestCount, b.FailedRequests)
	}
	if res.Timings.TotalMS < 1200 {
		t.Errorf("network idle did not wait for the cross-site frame: %.0f ms", res.Timings.TotalMS)
	}
}

func TestRunSendsHeadersOnlyToOwnOrigin(t *testing.T) {
	r := testRunner(t, true)
	var thirdPartySaw atomic.Value
	thirdPartySaw.Store("")
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if v := r.Header.Get("X-Token"); v != "" {
			thirdPartySaw.Store(r.URL.Path + "=" + v)
		}
		w.Header().Set("Content-Type", "application/javascript")
		fmt.Fprint(w, "window.loaded = (window.loaded || 0) + 1;")
	}))
	defer other.Close()
	var ownSaw atomic.Int32
	own := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Token") == "s3cret" && r.Header.Get("Accept-Language") == "de" {
			ownSaw.Add(1)
		}
		switch r.URL.Path {
		case "/redirect.js":
			http.Redirect(w, r, other.URL+"/after-redirect.js", http.StatusFound)
		case "/app.js":
			w.Header().Set("Content-Type", "application/javascript")
			fmt.Fprint(w, "1;")
		default:
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, `<!doctype html><title>t</title><p>hi</p>
<script src="/app.js"></script><script src="/redirect.js"></script><script src="`+other.URL+`/third.js"></script>`)
		}
	}))
	defer own.Close()
	s := browserSpec(own.URL + "/")
	s.Browser.Headers = []check.Header{{Name: "X-Token", Value: "s3cret", Secret: true}, {Name: "Accept-Language", Value: "de"}}
	s.Browser.WaitUntil = check.WaitNetworkIdle
	res := r.Run(context.Background(), s)
	if !res.OK {
		t.Fatalf("run failed: %q", res.Error)
	}
	if ownSaw.Load() < 3 { // document, /app.js, /redirect.js
		t.Errorf("own origin got the headers %d times, want 3", ownSaw.Load())
	}
	if v := thirdPartySaw.Load().(string); v != "" {
		t.Fatalf("header leaked to another origin: %s", v)
	}
}

func TestRunKeepsArtifactsOfFailedRuns(t *testing.T) {
	r := testRunner(t, true)
	srv := serve(t, map[string]string{
		"/": `<!doctype html><html><body style="background:#fff"><h1>Store</h1><img src="/missing.png"><img src="/moved.png"></body></html>`,
	})
	res := r.Run(context.Background(), browserSpec(srv.URL+"/", check.Assertion{Source: check.SourceSelector, Path: "#buy", Op: check.OpExists}))
	if res.OK {
		t.Fatal("expected failure")
	}
	b := res.Browser
	if len(b.Screenshot) < 100 || b.Screenshot[0] != 0xFF || b.Screenshot[1] != 0xD8 || len(b.Screenshot) > check.MaxScreenshot {
		t.Fatalf("screenshot: %d bytes", len(b.Screenshot))
	}
	if len(b.RequestLog) < 2 || b.RequestLog[0].Status != 200 || b.RequestLog[0].Type != "Document" {
		t.Fatalf("request log: %+v", b.RequestLog)
	}
	var missing *check.RequestEntry
	for i := range b.RequestLog {
		if strings.HasSuffix(b.RequestLog[i].URL, "/missing.png") {
			missing = &b.RequestLog[i]
		}
	}
	if missing == nil || missing.Status != 404 || missing.DurationMS <= 0 {
		t.Fatalf("missing.png entry: %+v", missing)
	}
	var redirected bool
	for _, e := range b.RequestLog {
		if strings.HasSuffix(e.URL, "/moved.png") && e.Status == http.StatusFound {
			redirected = true
		}
	}
	if !redirected {
		t.Errorf("redirect hop without its status: %+v", b.RequestLog)
	}

	// Passing runs carry no artifacts.
	res = r.Run(context.Background(), browserSpec(srv.URL+"/", check.Assertion{Source: check.SourceText, Op: check.OpContains, Value: "Store"}))
	if !res.OK || res.Browser.Screenshot != nil || res.Browser.RequestLog != nil {
		t.Fatalf("passing run: ok=%v screenshot=%d log=%d", res.OK, len(res.Browser.Screenshot), len(res.Browser.RequestLog))
	}

	// A timed-out page still gets a screenshot.
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow.js" {
			select {
			case <-r.Context().Done():
			case <-time.After(10 * time.Second):
			}
			return
		}
		fmt.Fprint(w, `<!doctype html><h1>Half loaded</h1><script src="/slow.js"></script>`)
	}))
	defer slow.Close()
	s := browserSpec(slow.URL + "/")
	s.TimeoutMS = 1500
	res = r.Run(context.Background(), s)
	if res.OK || !strings.HasPrefix(res.Error, "timeout") || len(res.Browser.Screenshot) == 0 {
		t.Fatalf("timeout: %q, screenshot %d bytes", res.Error, len(res.Browser.Screenshot))
	}
}

func TestRunFailsFastWhenHeadersAreRefused(t *testing.T) {
	r := testRunner(t, true)
	srv := serve(t, map[string]string{"/": `<!doctype html><p>x</p>`})
	s := browserSpec(srv.URL + "/")
	// Validation refuses this header; an older agent spec could still
	// carry one, and the run must fail clearly rather than hang.
	s.Browser.Headers = []check.Header{{Name: "Keep-Alive", Value: "timeout=5"}}
	start := time.Now()
	res := r.Run(context.Background(), s)
	if res.OK || !strings.HasPrefix(res.Error, "the browser refused the check's headers") {
		t.Fatalf("got ok=%v %q", res.OK, res.Error)
	}
	if d := time.Since(start); d > 8*time.Second {
		t.Fatalf("took %s", d)
	}
}

func TestRequestOrigin(t *testing.T) {
	for raw, want := range map[string]string{
		"https://example.com/x?y":   "https://example.com",
		"https://example.com:8443/": "https://example.com:8443",
		"http://[::1]:8080/":        "http://[::1]:8080",
		"https://example.com./":     "https://example.com.",
		"data:text/html,x":          "",
		"blob:https://example.com/": "",
	} {
		if got := requestOrigin(raw); got != want {
			t.Errorf("requestOrigin(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestRunKeepsHeadersFromOtherOriginsPages(t *testing.T) {
	r := testRunner(t, true)
	var ownFetch, foreignFetch atomic.Value
	ownFetch.Store("")
	foreignFetch.Store("")
	var ownURL string
	foreign := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprintf(w, `<!doctype html><title>foreign</title><script>fetch(%q, {mode: "cors"}).then(r => r.text()).then(t => document.title = "read:" + t)</script>`, ownURL+"/api?from=foreign")
	}))
	defer foreign.Close()
	own := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api":
			w.Header().Set("Access-Control-Allow-Origin", "*")
			if r.URL.Query().Get("from") == "foreign" {
				foreignFetch.Store(r.Header.Get("X-Token"))
			} else {
				ownFetch.Store(r.Header.Get("X-Token"))
			}
			fmt.Fprint(w, "ok")
		default:
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprintf(w, `<!doctype html><title>own</title><script>fetch("/api").then(() => location.href = %q)</script>`, foreign.URL+"/")
		}
	}))
	defer own.Close()
	ownURL = own.URL
	s := browserSpec(own.URL + "/")
	s.Browser.Headers = []check.Header{{Name: "X-Token", Value: "s3cret", Secret: true}}
	s.Browser.WaitUntil = check.WaitNetworkIdle
	res := r.Run(context.Background(), s)
	if res.Browser == nil || res.Browser.Title != "read:ok" {
		t.Fatalf("scenario did not run: %q", res.Error)
	}
	if v := ownFetch.Load().(string); v != "s3cret" {
		t.Errorf("own page's fetch lacked the header: %q", v)
	}
	if v := foreignFetch.Load().(string); v != "" {
		t.Fatalf("a page of another origin fetched with the secret header: %q", v)
	}
}

// TestRunKeepsHeadersFromForeignNavigations: a foreign page must not be able
// to submit a form (a navigation) to the check's origin with its headers;
// the check's own navigation, written with a non-canonical port, still gets
// them (origins come from Chromium's parser).
func TestRunKeepsHeadersFromForeignNavigations(t *testing.T) {
	r := testRunner(t, true)
	var first, submitted atomic.Value
	first.Store("")
	submitted.Store("none")
	var ownURL string
	foreign := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprintf(w, `<!doctype html><form method="post" action=%q><input name="a" value="1"></form><script>document.forms[0].submit()</script>`, ownURL+"/submit")
	}))
	defer foreign.Close()
	own := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		switch r.URL.Path {
		case "/submit":
			submitted.Store(r.Header.Get("X-Token"))
			fmt.Fprint(w, `<!doctype html><title>submitted</title>`)
		default:
			first.Store(r.Header.Get("X-Token"))
			fmt.Fprintf(w, `<!doctype html><title>own</title><script>location.href = %q</script>`, foreign.URL+"/")
		}
	}))
	defer own.Close()
	ownURL = own.URL
	// A leading zero in the port: Chromium canonicalizes it away.
	s := browserSpec(strings.Replace(own.URL, "127.0.0.1:", "127.0.0.1:0", 1) + "/")
	s.Browser.Headers = []check.Header{{Name: "X-Token", Value: "s3cret", Secret: true}}
	s.Browser.WaitUntil = check.WaitNetworkIdle
	res := r.Run(context.Background(), s)
	if res.Browser == nil || res.Browser.Title != "submitted" {
		t.Fatalf("scenario did not run: %q", res.Error)
	}
	if v := first.Load().(string); v != "s3cret" {
		t.Errorf("the check's own navigation lacked the header: %q", v)
	}
	if v := submitted.Load().(string); v != "" {
		t.Fatalf("a foreign page's form submission carried the secret header: %q", v)
	}
}
