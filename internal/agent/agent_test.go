package agent

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/niklucky/signal/internal/browser"
	"github.com/niklucky/signal/internal/check"
	"github.com/niklucky/signal/internal/secret"
	"github.com/niklucky/signal/internal/server"
	"github.com/niklucky/signal/internal/store"
	"github.com/niklucky/signal/internal/testdb"
)

// TestAgentRunsChecks runs the real agent loop against a real server and
// database and waits for results to land.
func TestAgentRunsChecks(t *testing.T) {
	st := testdb.Open(t)
	ctx := context.Background()

	initialDelay = func(time.Duration) time.Duration { return 0 }
	flushInterval = 100 * time.Millisecond

	key := make([]byte, 32)
	rand.Read(key)
	box, _ := secret.NewBox(base64.StdEncoding.EncodeToString(key))
	srv, err := server.New(server.Config{Version: "test"}, st, box)
	if err != nil {
		t.Fatal(err)
	}
	api := httptest.NewServer(srv.Handler())
	defer api.Close()

	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Key") != "k" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Write([]byte(`{"ok":true}`))
	}))
	defer target.Close()

	_, org, err := st.CreateUserWithOrg(ctx, "a@example.com", "x", "a")
	if err != nil {
		t.Fatal(err)
	}
	enc, _ := box.Encrypt("k")
	c, err := st.CreateCheck(ctx, store.Check{
		OrgID: org.ID, Name: "t", Type: check.TypeHTTP, Enabled: true, IntervalSeconds: 30, TimeoutMS: 2000,
		Config: check.HTTPConfig{Method: "GET", URL: target.URL, Headers: []check.Header{{Name: "X-Key", Value: enc, Secret: true}},
			Assertions: []check.Assertion{{Source: check.SourceJSON, Path: "ok", Op: check.OpEq, Value: "true"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Shared agent: runs checks for every org.
	token := secret.NewToken(server.AgentTokenPrefix)
	if _, err := st.CreateAgent(ctx, nil, "shared-1", "eu", secret.HashToken(token)); err != nil {
		t.Fatal(err)
	}

	a, err := New(Config{ServerURL: api.URL, Token: token, AllowPrivate: true, Version: "test", Hostname: "h"})
	if err != nil {
		t.Fatal(err)
	}
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { a.Run(runCtx); close(done) }()

	deadline := time.Now().Add(10 * time.Second)
	var results []store.StoredResult
	for time.Now().Before(deadline) {
		results, err = st.RecentResults(ctx, org.ID, c.ID, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(results) > 0 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	cancel()
	<-done
	if len(results) == 0 {
		t.Fatal("no results reported within 10s")
	}
	if r := results[0]; !r.OK || r.AgentName != "shared-1" || r.StatusCode != 200 {
		t.Fatalf("unexpected result: %+v", r)
	}
	agents, _ := st.ListAllAgents(ctx)
	if agents[0].LastSeenAt == nil || agents[0].Version != "test" {
		t.Fatalf("agent check-in not recorded: %+v", agents[0])
	}
}

// TestAgentRunsBrowserChecks runs a browser check end to end: the agent
// advertises the capability, gets the check, runs it in Chromium and
// reports page details.
func TestAgentRunsBrowserChecks(t *testing.T) {
	path, err := browser.Find(os.Getenv("SIGNAL_TEST_BROWSER_PATH"))
	if err != nil {
		if os.Getenv("SIGNAL_TEST_BROWSER") == "1" {
			t.Fatalf("browser required: %v", err)
		}
		t.Skipf("no browser: %v", err)
	}
	st := testdb.Open(t)
	ctx := context.Background()
	initialDelay = func(time.Duration) time.Duration { return 0 }
	flushInterval = 100 * time.Millisecond

	key := make([]byte, 32)
	rand.Read(key)
	box, _ := secret.NewBox(base64.StdEncoding.EncodeToString(key))
	srv, err := server.New(server.Config{Version: "test"}, st, box)
	if err != nil {
		t.Fatal(err)
	}
	api := httptest.NewServer(srv.Handler())
	defer api.Close()
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte(`<!doctype html><title>Landing</title><h1>Hello</h1><script>console.error("oops")</script>`))
	}))
	defer page.Close()

	_, org, err := st.CreateUserWithOrg(ctx, "b@example.com", "x", "b")
	if err != nil {
		t.Fatal(err)
	}
	httpCheck, _ := st.CreateCheck(ctx, store.Check{OrgID: org.ID, Name: "api", Type: check.TypeHTTP, Enabled: true,
		IntervalSeconds: 30, TimeoutMS: 2000, Config: check.HTTPConfig{Method: "GET", URL: page.URL}})
	c, err := st.CreateCheck(ctx, store.Check{OrgID: org.ID, Name: "landing", Type: check.TypeBrowser, Enabled: true,
		IntervalSeconds: 60, TimeoutMS: 15000, Browser: &check.BrowserConfig{URL: page.URL,
			Assertions: []check.Assertion{{Source: check.SourceTitle, Op: check.OpEq, Value: "Landing"}}}})
	if err != nil {
		t.Fatal(err)
	}
	token := secret.NewToken(server.AgentTokenPrefix)
	if _, err := st.CreateAgent(ctx, &org.ID, "b-1", "", secret.HashToken(token)); err != nil {
		t.Fatal(err)
	}
	br := browser.New(browser.Options{ExecPath: path, AllowPrivate: true, NoSandbox: os.Getenv("SIGNAL_TEST_BROWSER_NO_SANDBOX") == "1"})
	// Like cmd/agent: the self-test at startup also absorbs Chromium's cold
	// first launch (font and profile caches), which on a fresh CI runner can
	// take longer than a run's launch timeout.
	if err := br.SelfTest(ctx); err != nil {
		t.Fatalf("browser self-test: %v", err)
	}
	a, err := New(Config{ServerURL: api.URL, Token: token, AllowPrivate: true, Version: "test", Hostname: "h", Browser: br})
	if err != nil {
		t.Fatal(err)
	}
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { a.Run(runCtx); close(done) }()
	var results []store.StoredResult
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		if results, err = st.RecentResults(ctx, org.ID, c.ID, 10); err != nil || len(results) > 0 {
			break
		}
	}
	cancel()
	<-done
	if len(results) == 0 {
		t.Fatal("no browser result within 30s")
	}
	r := results[0]
	if !r.OK || r.Browser == nil || r.Browser.Title != "Landing" || r.Browser.ConsoleErrorCount != 1 {
		t.Fatalf("unexpected browser result: %+v / %+v", r, r.Browser)
	}
	if hr, _ := st.RecentResults(ctx, org.ID, httpCheck.ID, 1); len(hr) == 0 || hr[0].Browser != nil {
		t.Fatalf("HTTP check alongside: %+v", hr)
	}
}
