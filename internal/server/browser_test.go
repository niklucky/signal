package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/niklucky/signal/internal/check"
	"github.com/niklucky/signal/internal/secret"
	"github.com/niklucky/signal/internal/server"
)

func TestBrowserChecks(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	alice, org := e.user(t, "alice@example.com")

	// The browser form warns while no agent can run browser checks.
	code, page := get(t, alice, e.srv.URL+"/checks/new?type=browser")
	if code != http.StatusOK || !strings.Contains(page, "No agent can run browser checks") || !strings.Contains(page, `name="wait_until"`) {
		t.Fatalf("browser form: %d", code)
	}

	// Browser intervals start at 60 s.
	form := url.Values{
		"type": {"browser"}, "name": {"Shop"}, "url": {"https://shop.example.com/"},
		"interval_seconds": {"30"}, "timeout_ms": {"20000"}, "enabled": {"1"},
		"wait_until": {"networkidle"}, "wait_for_selector": {"#app"},
		// Fields of HTTP checks are ignored.
		"method": {"POST"}, "header_name": {"X-Key"}, "header_value": {"v"}, "header_secret": {"0"},
		"assert_source": {"page", "selector", "failed_requests"}, "assert_path": {"ignored", ".price", "^https://shop"},
		"assert_op": {"not_blank", "contains", "eq"}, "assert_value": {"ignored", "EUR", "0"},
	}
	resp, _ := alice.PostForm(e.srv.URL+"/checks", form)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("30 s browser interval accepted: %d", resp.StatusCode)
	}
	form.Set("interval_seconds", "60")
	resp, _ = alice.PostForm(e.srv.URL+"/checks", form)
	resp.Body.Close()
	parts := strings.Split(resp.Request.URL.Path, "/")
	id, err := strconv.ParseInt(parts[len(parts)-1], 10, 64)
	if err != nil {
		t.Fatalf("expected redirect to the check, got %s", resp.Request.URL)
	}
	c, err := e.st.GetCheck(ctx, org.ID, id)
	if err != nil {
		t.Fatal(err)
	}
	want := check.BrowserConfig{URL: "https://shop.example.com/", WaitUntil: "networkidle", WaitForSelector: "#app",
		Assertions: []check.Assertion{
			{Source: "page", Op: "not_blank"},
			{Source: "selector", Path: ".price", Op: "contains", Value: "EUR"},
			{Source: "failed_requests", Path: "^https://shop", Op: "eq", Value: "0"},
		}}
	got, _ := json.Marshal(c.Browser)
	wantJSON, _ := json.Marshal(want)
	if c.Type != check.TypeBrowser || string(got) != string(wantJSON) || len(c.Config.Headers) != 0 {
		t.Fatalf("stored check: type %s browser %s headers %+v", c.Type, got, c.Config.Headers)
	}

	// Editing keeps the type, whatever the form says.
	_, page = get(t, alice, e.srv.URL+"/checks/"+itoa(id)+"/edit")
	if !strings.Contains(page, `value="#app"`) || strings.Contains(page, `name="method"`) {
		t.Fatal("edit form does not show browser fields")
	}
	form.Set("type", "http")
	form.Set("name", "Shop renamed")
	resp, _ = alice.PostForm(e.srv.URL+"/checks/"+itoa(id), form)
	resp.Body.Close()
	c, _ = e.st.GetCheck(ctx, org.ID, id)
	if c.Type != check.TypeBrowser || c.Name != "Shop renamed" || c.Browser == nil {
		t.Fatalf("edit changed the type: %+v", c)
	}

	// Only agents that advertise the browser capability get browser checks.
	tok := secret.NewToken(server.AgentTokenPrefix)
	if _, err := e.st.CreateAgent(ctx, &org.ID, "fra", "", secret.HashToken(tok)); err != nil {
		t.Fatal(err)
	}
	plain, _ := getChecks(t, e, tok, "?limit=50")
	if len(plain.Checks) != 0 {
		t.Fatalf("agent without a browser got %d checks", len(plain.Checks))
	}
	capable := getChecksWith(t, e, tok, "?limit=50", map[string]string{"X-Signal-Agent-Capabilities": "browser, future-thing"})
	if len(capable.Checks) != 1 || capable.Checks[0].Browser == nil || capable.Checks[0].Browser.WaitForSelector != "#app" || capable.Checks[0].HTTP != nil {
		t.Fatalf("capable agent got %+v", capable.Checks)
	}
	if capable.Snapshot == plain.Snapshot {
		t.Fatal("snapshot does not change with capabilities")
	}
	agents, _ := e.st.ListAgents(ctx, org.ID)
	if len(agents) != 1 || !agents[0].Can(check.CapabilityBrowser) || len(agents[0].Capabilities) != 1 {
		t.Fatalf("capabilities not stored: %+v", agents)
	}
	if _, page = get(t, alice, e.srv.URL+"/checks/"+itoa(id)); strings.Contains(page, "No agent can run browser checks") {
		t.Fatal("warning shown although an agent can run browser checks")
	}

	// Browser results are stored, bounded, and shown.
	many := make([]check.PageMessage, 30)
	for i := range many {
		many[i] = check.PageMessage{Text: "<b>TypeError " + strconv.Itoa(i) + "</b>", URL: strings.Repeat("u", 3000)}
	}
	lcp, cls := 1234.5, 0.02
	res := check.Result{RunID: "b1", CheckID: id, StartedAt: time.Now().UTC(), OK: false, StatusCode: 200,
		Error: "assertion failed: js_errors", Timings: check.Timings{TotalMS: 2100, TTFBMS: 120},
		Browser: &check.BrowserResult{FinalURL: "https://shop.example.com/", Title: "Shop", LCPMS: &lcp, CLS: &cls,
			Requests: 42, TransferBytes: 900_000, JSErrorCount: 30, JSErrors: many,
			FailedRequestCount: 1, FailedRequests: []check.FailedRequest{{URL: "https://cdn.example.com/x.js", Status: 404, Type: "Script"}}}}
	negative := -5.0
	bad := res
	bad.RunID = "b2"
	bad.Browser = &check.BrowserResult{LCPMS: &negative}
	body, _ := json.Marshal(server.ResultsRequest{Results: []check.Result{res, bad}})
	r2 := agentReq(t, "POST", e.srv.URL+"/api/agent/v1/results", tok, bytes.NewReader(body), nil)
	var rr server.ResultsResponse
	json.NewDecoder(r2.Body).Decode(&rr)
	r2.Body.Close()
	if rr.Accepted != 1 {
		t.Fatalf("accepted %d results, want 1 (negative LCP dropped)", rr.Accepted)
	}
	stored, err := e.st.RecentResults(ctx, org.ID, id, 5)
	if err != nil || len(stored) != 1 || stored[0].Browser == nil {
		t.Fatalf("stored: %+v %v", stored, err)
	}
	if b := stored[0].Browser; len(b.JSErrors) != check.MaxPageMessages || b.JSErrorCount != 30 || len(b.JSErrors[0].URL) != 1000 {
		t.Fatalf("browser result not bounded: %d errors, count %d, url %d", len(b.JSErrors), b.JSErrorCount, len(b.JSErrors[0].URL))
	}
	_, page = get(t, alice, e.srv.URL+"/checks/"+itoa(id))
	for _, s := range []string{"Page health", "1.23 s", "0.020", "JS errors (30)", "&lt;b&gt;TypeError 0&lt;/b&gt;", "cdn.example.com/x.js"} {
		if !strings.Contains(page, s) {
			t.Errorf("detail page lacks %q", s)
		}
	}
	if strings.Contains(page, "<b>TypeError") {
		t.Error("page message rendered unescaped")
	}
	_, page = get(t, alice, e.srv.URL+"/")
	if !strings.Contains(page, "PAGE https://shop.example.com/") {
		t.Error("dashboard does not list the browser check")
	}
}

func getChecksWith(t *testing.T, e *env, token, query string, hdr map[string]string) server.ChecksResponse {
	t.Helper()
	resp := agentReq(t, "GET", e.srv.URL+"/api/agent/v1/checks"+query, token, nil, hdr)
	defer resp.Body.Close()
	var cr server.ChecksResponse
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("checks: %s", resp.Status)
	}
	if err := json.NewDecoder(resp.Body).Decode(&cr); err != nil {
		t.Fatal(err)
	}
	return cr
}
