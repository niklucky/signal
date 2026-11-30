package server_test

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/niklucky/signal/internal/check"
	"github.com/niklucky/signal/internal/secret"
	"github.com/niklucky/signal/internal/server"
	"github.com/niklucky/signal/internal/store"
	"github.com/niklucky/signal/internal/testdb"
)

type env struct {
	st     *store.Store
	srv    *httptest.Server
	server *server.Server
}

func setup(t *testing.T) *env { return setupWith(t, nil) }

// setupWith starts a server whose config tweak may change.
func setupWith(t *testing.T, tweak func(*server.Config)) *env {
	st := testdb.Open(t)
	key := make([]byte, 32)
	rand.Read(key)
	box, err := secret.NewBox(base64.StdEncoding.EncodeToString(key))
	if err != nil {
		t.Fatal(err)
	}
	cfg := server.Config{BaseURL: "https://signal.test", Version: "test", RetentionDays: 30}
	if tweak != nil {
		tweak(&cfg)
	}
	s, err := server.New(cfg, st, box)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return &env{st: st, srv: ts, server: s}
}

// user creates an account and returns a logged-in client.
func (e *env) user(t *testing.T, email string) (*http.Client, store.Org) {
	t.Helper()
	hash, err := server.HashPassword("correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.st.CreateUserWithOrg(context.Background(), email, hash, email); err != nil {
		t.Fatal(err)
	}
	return e.loginClient(t, email)
}

// loginClient signs in an existing user.
func (e *env) loginClient(t *testing.T, email string) (*http.Client, store.Org) {
	t.Helper()
	u, err := e.st.UserByEmail(context.Background(), email)
	if err != nil {
		t.Fatal(err)
	}
	org, err := e.st.DefaultOrg(context.Background(), u.ID)
	if err != nil {
		t.Fatal(err)
	}
	jar, _ := cookiejar.New(nil)
	c := &http.Client{Jar: jar}
	resp, err := c.PostForm(e.srv.URL+"/login", url.Values{"email": {email}, "password": {"correct horse battery"}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.Request.URL.Path != "/" {
		t.Fatalf("login did not land on dashboard: %s (%d)", resp.Request.URL, resp.StatusCode)
	}
	return c, org
}

func get(t *testing.T, c *http.Client, u string) (int, string) {
	t.Helper()
	resp, err := c.Get(u)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func agentReq(t *testing.T, method, u, token string, body io.Reader, hdr map[string]string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(method, u, body)
	req.Header.Set("Authorization", "Bearer "+token)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestEndToEnd(t *testing.T) {
	e := setup(t)
	ctx := context.Background()

	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer s3cret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"status":"ok","items":[1,2,3]}`))
	}))
	defer target.Close()

	alice, aliceOrg := e.user(t, "alice@example.com")
	bob, bobOrg := e.user(t, "bob@example.com")

	// Unauthenticated access redirects to login.
	resp, _ := http.Get(e.srv.URL + "/")
	if resp.Request.URL.Path != "/login" {
		t.Fatalf("expected redirect to login, got %s", resp.Request.URL)
	}

	// A secret with a newline is rejected before encryption, and typed
	// secrets are not echoed back on the error page.
	resp, _ = alice.PostForm(e.srv.URL+"/checks", url.Values{"name": {"x"}, "method": {"GET"}, "url": {"https://example.com"},
		"interval_seconds": {"60"}, "timeout_ms": {"5000"},
		"header_name": {"X-Key"}, "header_value": {"line1\nline2-TOPSECRET"}, "header_secret": {"1"}})
	b0, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnprocessableEntity || strings.Contains(string(b0), "TOPSECRET") {
		t.Fatalf("secret header with newline: status %d, echoed=%v", resp.StatusCode, strings.Contains(string(b0), "TOPSECRET"))
	}

	// Validation errors re-render the form.
	resp, _ = alice.PostForm(e.srv.URL+"/checks", url.Values{"name": {"x"}, "method": {"GET"}, "url": {"ftp://nope"}, "interval_seconds": {"60"}, "timeout_ms": {"5000"}})
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(string(b), "http://") {
		t.Fatalf("expected validation error, got %d", resp.StatusCode)
	}

	form := url.Values{
		"name": {"API"}, "method": {"GET"}, "url": {target.URL}, "interval_seconds": {"30"}, "timeout_ms": {"5000"},
		"enabled": {"1"}, "follow_redirects": {"1"},
		"header_name": {"Authorization", "X-Plain"}, "header_value": {"Bearer s3cret", "visible"}, "header_secret": {"1", "0"},
		"assert_source": {"status_code", "json"}, "assert_path": {"", "items.#"}, "assert_op": {"eq", "gte"}, "assert_value": {"200", "3"},
	}
	resp, err := alice.PostForm(e.srv.URL+"/checks", form)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	parts := strings.Split(resp.Request.URL.Path, "/")
	checkID, err := strconv.ParseInt(parts[len(parts)-1], 10, 64)
	if err != nil {
		t.Fatalf("expected redirect to check page, got %s", resp.Request.URL)
	}

	// Secret is encrypted at rest and never rendered.
	stored, err := e.st.GetCheck(ctx, aliceOrg.ID, checkID)
	if err != nil {
		t.Fatal(err)
	}
	if !secret.IsEncrypted(stored.Config.Headers[0].Value) || stored.Config.Headers[1].Value != "visible" {
		t.Fatalf("unexpected stored headers: %+v", stored.Config.Headers)
	}
	_, page := get(t, alice, e.srv.URL+"/checks/"+strconv.FormatInt(checkID, 10)+"/edit")
	if strings.Contains(page, "s3cret") || strings.Contains(page, "enc:v1:") {
		t.Fatal("edit form leaks secret header value")
	}

	// Saving the form with the secret left blank keeps the stored value.
	form.Set("name", "API renamed")
	form["header_value"] = []string{"", "visible"}
	form["header_ref"] = []string{"0", "1"} // rows rendered from the saved check
	resp, _ = alice.PostForm(e.srv.URL+"/checks/"+strconv.FormatInt(checkID, 10), form)
	resp.Body.Close()
	stored2, _ := e.st.GetCheck(ctx, aliceOrg.ID, checkID)
	if stored2.Name != "API renamed" || stored2.Config.Headers[0].Value != stored.Config.Headers[0].Value {
		t.Fatalf("secret not preserved on edit: %+v", stored2.Config.Headers)
	}

	// Tenancy: bob cannot see, edit or delete alice's check.
	if code, _ := get(t, bob, e.srv.URL+"/checks/"+strconv.FormatInt(checkID, 10)); code != http.StatusNotFound {
		t.Fatalf("bob can view alice's check: %d", code)
	}
	resp, _ = bob.PostForm(e.srv.URL+"/checks/"+strconv.FormatInt(checkID, 10)+"/delete", nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("bob can delete alice's check: %d", resp.StatusCode)
	}

	// Agents: alice's private agent receives the decrypted spec.
	aliceToken := secret.NewToken(server.AgentTokenPrefix)
	if _, err := e.st.CreateAgent(ctx, &aliceOrg.ID, "alice-1", "eu", secret.HashToken(aliceToken)); err != nil {
		t.Fatal(err)
	}
	bobToken := secret.NewToken(server.AgentTokenPrefix)
	if _, err := e.st.CreateAgent(ctx, &bobOrg.ID, "bob-1", "us", secret.HashToken(bobToken)); err != nil {
		t.Fatal(err)
	}

	resp = agentReq(t, "GET", e.srv.URL+"/api/agent/v1/checks", "sig_agent_wrong", nil, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bad token accepted: %d", resp.StatusCode)
	}

	resp = agentReq(t, "GET", e.srv.URL+"/api/agent/v1/checks", aliceToken, nil, map[string]string{"X-Signal-Agent-Version": "1.0"})
	var cr server.ChecksResponse
	json.NewDecoder(resp.Body).Decode(&cr)
	resp.Body.Close()
	etag := resp.Header.Get("ETag")
	if len(cr.Checks) != 1 || cr.Checks[0].HTTP.Headers[0].Value != "Bearer s3cret" {
		t.Fatalf("unexpected checks for alice's agent: %+v", cr)
	}
	resp = agentReq(t, "GET", e.srv.URL+"/api/agent/v1/checks", aliceToken, nil, map[string]string{"If-None-Match": etag})
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotModified {
		t.Fatalf("expected 304, got %d", resp.StatusCode)
	}

	resp = agentReq(t, "GET", e.srv.URL+"/api/agent/v1/checks", bobToken, nil, nil)
	var bobChecks server.ChecksResponse
	json.NewDecoder(resp.Body).Decode(&bobChecks)
	resp.Body.Close()
	if len(bobChecks.Checks) != 0 {
		t.Fatalf("bob's agent received alice's check")
	}

	// Run the check like an agent would and report it.
	res := check.Run(ctx, &cr.Checks[0], check.RunOptions{AllowPrivate: true})
	if !res.OK {
		t.Fatalf("check failed: %s", res.Error)
	}
	payload, _ := json.Marshal(server.ResultsRequest{Results: []check.Result{res}})

	// Bob's agent cannot report results for alice's check.
	resp = agentReq(t, "POST", e.srv.URL+"/api/agent/v1/results", bobToken, strings.NewReader(string(payload)), nil)
	var rr server.ResultsResponse
	json.NewDecoder(resp.Body).Decode(&rr)
	resp.Body.Close()
	if rr.Accepted != 0 {
		t.Fatalf("bob's agent wrote alice's results")
	}

	// NUL bytes and invalid UTF-8 from a binary body must not break the batch.
	res.RunID = "run-1"
	res.Assertions = append(res.Assertions, check.AssertionResult{
		Assertion: check.Assertion{Source: check.SourceBody, Op: check.OpContains, Value: "x"},
		OK:        true, Actual: "bin\x00ary\xff",
	})
	payload, _ = json.Marshal(server.ResultsRequest{Results: []check.Result{res}})
	for i, want := range []int{1, 0} { // the retry of the same run is not stored twice
		resp = agentReq(t, "POST", e.srv.URL+"/api/agent/v1/results", aliceToken, strings.NewReader(string(payload)), nil)
		json.NewDecoder(resp.Body).Decode(&rr)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || rr.Accepted != want {
			t.Fatalf("post %d: got status %d, accepted %d, want %d", i, resp.StatusCode, rr.Accepted, want)
		}
	}
	if stored, _ := e.st.RecentResults(ctx, aliceOrg.ID, checkID, 10); len(stored) != 1 {
		t.Fatalf("expected 1 stored result after retry, got %d", len(stored))
	}

	// Implausible numbers are dropped without rejecting the rest of the batch.
	bad := res
	bad.RunID, bad.StatusCode = "run-bad", 99999
	inf := res
	inf.RunID, inf.Timings.TotalMS = "run-inf", 1e300
	good := res
	good.RunID = "run-2"
	payload, _ = json.Marshal(server.ResultsRequest{Results: []check.Result{bad, inf, good}})
	resp = agentReq(t, "POST", e.srv.URL+"/api/agent/v1/results", aliceToken, strings.NewReader(string(payload)), nil)
	json.NewDecoder(resp.Body).Decode(&rr)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || rr.Accepted != 1 {
		t.Fatalf("mixed batch: status %d, accepted %d, want 1", resp.StatusCode, rr.Accepted)
	}

	// A number outside float64 range fails to decode; only that result is dropped.
	good.RunID = "run-3"
	goodJSON, _ := json.Marshal(good)
	raw := `{"results":[{"check_id":1,"started_at":"` + good.StartedAt.Format(time.RFC3339Nano) + `","ok":true,"timings":{"total_ms":1e400}},` + string(goodJSON) + `]}`
	resp = agentReq(t, "POST", e.srv.URL+"/api/agent/v1/results", aliceToken, strings.NewReader(raw), nil)
	json.NewDecoder(resp.Body).Decode(&rr)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || rr.Accepted != 1 {
		t.Fatalf("out-of-range number: status %d, accepted %d, want 1", resp.StatusCode, rr.Accepted)
	}

	// The result shows on the dashboard and detail page; the chart has data.
	_, page = get(t, alice, e.srv.URL+"/")
	if !strings.Contains(page, "API renamed") || !strings.Contains(page, `badge up`) {
		t.Fatalf("dashboard does not show the check as up:\n%s", page)
	}
	code, page := get(t, alice, e.srv.URL+"/checks/"+strconv.FormatInt(checkID, 10))
	if code != 200 || !strings.Contains(page, "alice-1") {
		t.Fatalf("detail page missing agent stats (%d)", code)
	}
	_, series := get(t, alice, e.srv.URL+"/checks/"+strconv.FormatInt(checkID, 10)+"/series.json?range=1h&group=agent")
	if !strings.Contains(series, `"label":"alice-1 (eu)"`) {
		t.Fatalf("unexpected series: %s", series)
	}
	_, series = get(t, alice, e.srv.URL+"/checks/"+strconv.FormatInt(checkID, 10)+"/series.json?range=1h")
	if !strings.Contains(series, `"label":"eu"`) {
		t.Fatalf("series should group by region by default: %s", series)
	}
	// Long ranges come from hourly rollups.
	if _, err := e.st.RollupWindow(ctx, time.Now().Add(-2*time.Hour), time.Now(), time.Time{}); err != nil {
		t.Fatal(err)
	}
	// Before the backfill has covered history, long ranges use raw results.
	if _, page = get(t, alice, e.srv.URL+"/checks/"+strconv.FormatInt(checkID, 10)+"?range=7d"); strings.Contains(page, "hourly rollups") {
		t.Fatal("long range served from rollups before the backfill completed")
	}
	for {
		more, err := e.st.BackfillStep(ctx, 24*time.Hour, time.Time{}, store.HourStart(time.Now().Add(-2*time.Hour)))
		if err != nil {
			t.Fatal(err)
		}
		if !more {
			break
		}
	}
	code, page = get(t, alice, e.srv.URL+"/checks/"+strconv.FormatInt(checkID, 10)+"?range=7d")
	if code != 200 || !strings.Contains(page, "hourly rollups") || !strings.Contains(page, `class="phases"`) {
		t.Fatalf("7d detail page should use rollups and show region phases (%d)", code)
	}
	_, series = get(t, alice, e.srv.URL+"/checks/"+strconv.FormatInt(checkID, 10)+"/series.json?range=7d")
	if !strings.Contains(series, `"label":"eu"`) {
		t.Fatalf("rollup series: %s", series)
	}

	// Bob cannot delete alice's agent; the shared pool is not deletable from the UI.
	agents, _ := e.st.ListAgents(ctx, aliceOrg.ID)
	resp, _ = bob.PostForm(e.srv.URL+"/agents/"+strconv.FormatInt(agents[0].ID, 10)+"/delete", nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("bob deleted alice's agent: %d", resp.StatusCode)
	}

	// Cross-origin form posts are rejected (CSRF).
	req, _ := http.NewRequest("POST", e.srv.URL+"/checks/"+strconv.FormatInt(checkID, 10)+"/delete", nil)
	req.Header.Set("Origin", "https://evil.example")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	resp, _ = alice.Do(req)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin delete not blocked: %d", resp.StatusCode)
	}

	// Logout invalidates the session.
	resp, _ = alice.PostForm(e.srv.URL+"/logout", nil)
	resp.Body.Close()
	resp, _ = alice.Get(e.srv.URL + "/")
	resp.Body.Close()
	if resp.Request.URL.Path != "/login" {
		t.Fatal("session still valid after logout")
	}
}

func TestLoginRateLimit(t *testing.T) {
	e := setup(t)
	e.user(t, "carol@example.com")
	// A parallel burst must not get more than 10 password comparisons.
	var mu sync.Mutex
	var wg sync.WaitGroup
	invalid, limited := 0, 0
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := http.PostForm(e.srv.URL+"/login", url.Values{"email": {"carol@example.com"}, "password": {"wrong password!"}})
			if err != nil {
				t.Error(err)
				return
			}
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			mu.Lock()
			defer mu.Unlock()
			switch {
			case strings.Contains(string(b), "Too many"):
				limited++
			case strings.Contains(string(b), "Invalid email"):
				invalid++
			}
		}()
	}
	wg.Wait()
	if invalid > 10 || limited < 10 {
		t.Fatalf("burst not limited: %d compared, %d limited", invalid, limited)
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
