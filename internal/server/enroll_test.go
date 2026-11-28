package server_test

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/niklucky/signal/internal/secret"
	"github.com/niklucky/signal/internal/server"
)

func enroll(t *testing.T, e *env, token, name string) (server.EnrollResponse, int) {
	t.Helper()
	body, _ := json.Marshal(server.EnrollRequest{Token: token, Name: name, Hostname: "host-1", Version: "1.2.3"})
	resp, err := http.Post(e.srv.URL+"/api/agent/v1/enroll", "application/json", strings.NewReader(string(body)))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var er server.EnrollResponse
	if resp.StatusCode == http.StatusOK {
		json.NewDecoder(resp.Body).Decode(&er)
	}
	return er, resp.StatusCode
}

func TestEnrollment(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	erin, org := e.user(t, "erin@example.com")
	_, otherOrg := e.user(t, "frank@example.com")

	// Creating a token from the UI shows the install command exactly once.
	resp, err := erin.PostForm(e.srv.URL+"/agents/enroll-tokens", url.Values{"region": {"EU-Central"}, "uses": {"2"}, "ttl": {"1h"}})
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	token := regexp.MustCompile(`sig_enroll_[A-Za-z0-9_-]+`).FindString(string(page))
	if token == "" || !strings.Contains(string(page), "/install-agent.sh") || !strings.Contains(string(page), "| sudo sh -s -- --server https://signal.test") {
		t.Fatalf("install command not shown (status %d)", resp.StatusCode)
	}
	if cmd := page[:strings.Index(string(page), token)]; strings.Contains(string(cmd), "--token "+token) {
		t.Fatal("the token must not be part of the install command")
	}
	if resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatal("page with token must not be cached")
	}
	if _, page2 := get(t, erin, e.srv.URL+"/agents"); strings.Contains(page2, token) {
		t.Fatal("enrollment token shown again")
	}

	// Two uses, then the token is spent.
	a1, code := enroll(t, e, token, "fra-1")
	if code != http.StatusOK || !strings.HasPrefix(a1.AgentToken, server.AgentTokenPrefix) || a1.Region != "eu-central" || a1.Name != "fra-1" {
		t.Fatalf("enroll 1: %d %+v", code, a1)
	}
	a2, code := enroll(t, e, token, "")
	if code != http.StatusOK || a2.Name != "host-1" {
		t.Fatalf("enroll 2 should default the name to the hostname: %d %+v", code, a2)
	}
	if _, code := enroll(t, e, token, "x"); code != http.StatusUnauthorized {
		t.Fatalf("spent token accepted: %d", code)
	}

	// The enrolled agent belongs to the token's org and can poll.
	agents, _ := e.st.ListAgents(ctx, org.ID)
	if len(agents) != 2 || agents[0].OrgID == nil || *agents[0].OrgID != org.ID || agents[0].Version != "1.2.3" {
		t.Fatalf("unexpected agents: %+v", agents)
	}
	if others, _ := e.st.ListAgents(ctx, otherOrg.ID); len(others) != 0 {
		t.Fatal("enrolled agent visible to another org")
	}
	if _, code := getChecks(t, e, a1.AgentToken, "?limit=10"); code != http.StatusOK {
		t.Fatalf("enrolled agent cannot poll: %d", code)
	}

	// An agent token is not an enrollment token, and vice versa.
	if _, code := enroll(t, e, a1.AgentToken, "x"); code != http.StatusUnauthorized {
		t.Fatalf("agent token accepted for enrollment: %d", code)
	}
	if _, code := getChecks(t, e, token, ""); code != http.StatusUnauthorized {
		t.Fatalf("enrollment token accepted as agent token: %d", code)
	}

	// Expired tokens are rejected.
	expired := secret.NewToken(server.EnrollTokenPrefix)
	if _, err := e.st.CreateEnrollmentToken(ctx, &org.ID, secret.HashToken(expired), "", 5, time.Now().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, code := enroll(t, e, expired, "x"); code != http.StatusUnauthorized {
		t.Fatalf("expired token accepted: %d", code)
	}

	// Shared-pool tokens (CLI) enroll shared agents.
	shared := secret.NewToken(server.EnrollTokenPrefix)
	if _, err := e.st.CreateEnrollmentToken(ctx, nil, secret.HashToken(shared), "us-east", 1, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if a, code := enroll(t, e, shared, "nyc"); code != http.StatusOK || a.Region != "us-east" {
		t.Fatalf("shared enroll: %d %+v", code, a)
	}
	if all, _ := e.st.ListAgents(ctx, otherOrg.ID); len(all) != 1 || !all[0].Shared() {
		t.Fatalf("shared agent should be visible to every org: %+v", all)
	}

	// Revoking: another org cannot revoke erin's token; erin can.
	live := secret.NewToken(server.EnrollTokenPrefix)
	tok, _ := e.st.CreateEnrollmentToken(ctx, &org.ID, secret.HashToken(live), "", 1, time.Now().Add(time.Hour))
	frank, _ := e.loginClient(t, "frank@example.com")
	resp, _ = frank.PostForm(e.srv.URL+"/agents/enroll-tokens/"+itoa(tok.ID)+"/delete", nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("other org revoked token: %d", resp.StatusCode)
	}
	resp, _ = erin.PostForm(e.srv.URL+"/agents/enroll-tokens/"+itoa(tok.ID)+"/delete", nil)
	resp.Body.Close()
	if _, code := enroll(t, e, live, "x"); code != http.StatusUnauthorized {
		t.Fatalf("revoked token accepted: %d", code)
	}

	// The installer is served as a shell script.
	resp, _ = http.Get(e.srv.URL + "/install-agent.sh")
	script, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.HasPrefix(string(script), "#!/bin/sh") || !strings.Contains(resp.Header.Get("Content-Type"), "shellscript") {
		t.Fatalf("install script not served correctly: %s", resp.Header.Get("Content-Type"))
	}
}

func TestInstallRequiresHTTPS(t *testing.T) {
	e := setup(t)
	key := make([]byte, 32)
	rand.Read(key)
	box, _ := secret.NewBox(base64.StdEncoding.EncodeToString(key))
	plain, _ := server.New(server.Config{BaseURL: "http://signal.test", Version: "test"}, e.st, box)
	ts := httptest.NewServer(plain.Handler())
	defer ts.Close()
	e2 := &env{st: e.st, srv: ts}
	c, _ := e2.user(t, "hal@example.com")
	resp, err := c.PostForm(ts.URL+"/agents/enroll-tokens", url.Values{"uses": {"1"}, "ttl": {"1h"}})
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if strings.Contains(string(page), "sig_enroll_") || !strings.Contains(string(page), "needs an https://") {
		t.Fatal("install command must not be generated for a plain-http base URL")
	}
}

func TestEnrollRateLimit(t *testing.T) {
	e := setup(t)
	limited := false
	for range 25 {
		if _, code := enroll(t, e, "sig_enroll_bogus", "x"); code == http.StatusTooManyRequests {
			limited = true
			break
		}
	}
	if !limited {
		t.Fatal("enrollment attempts are not rate limited")
	}
}
