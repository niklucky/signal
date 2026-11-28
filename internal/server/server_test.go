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
	"testing"

	"github.com/niklucky/signal/internal/check"
	"github.com/niklucky/signal/internal/secret"
	"github.com/niklucky/signal/internal/server"
	"github.com/niklucky/signal/internal/store"
	"github.com/niklucky/signal/internal/testdb"
)

type env struct {
	st  *store.Store
	srv *httptest.Server
}

func setup(t *testing.T) *env {
	st := testdb.Open(t)
	key := make([]byte, 32)
	rand.Read(key)
	box, err := secret.NewBox(base64.StdEncoding.EncodeToString(key))
	if err != nil {
		t.Fatal(err)
	}
	s, err := server.New(server.Config{BaseURL: "http://test", Version: "test", RetentionDays: 30}, st, box)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return &env{st: st, srv: ts}
}

// user creates an account and returns a logged-in client.
func (e *env) user(t *testing.T, email string) (*http.Client, store.Org) {
	t.Helper()
	hash, err := server.HashPassword("correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	_, org, err := e.st.CreateUserWithOrg(context.Background(), email, hash, email)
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

	resp = agentReq(t, "POST", e.srv.URL+"/api/agent/v1/results", aliceToken, strings.NewReader(string(payload)), nil)
	json.NewDecoder(resp.Body).Decode(&rr)
	resp.Body.Close()
	if rr.Accepted != 1 {
		t.Fatalf("expected 1 accepted result, got %d", rr.Accepted)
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
	_, series := get(t, alice, e.srv.URL+"/checks/"+strconv.FormatInt(checkID, 10)+"/series.json?range=1h")
	if !strings.Contains(series, `"label":"alice-1 (eu)"`) {
		t.Fatalf("unexpected series: %s", series)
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
	var last int
	for range 11 {
		resp, _ := http.PostForm(e.srv.URL+"/login", url.Values{"email": {"carol@example.com"}, "password": {"wrong password!"}})
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		last = resp.StatusCode
		if strings.Contains(string(b), "Too many") {
			return
		}
	}
	t.Fatalf("no rate limit after 11 failures (last status %d)", last)
}
