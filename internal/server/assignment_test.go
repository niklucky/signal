package server_test

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/niklucky/signal/internal/check"
	"github.com/niklucky/signal/internal/secret"
	"github.com/niklucky/signal/internal/server"
	"github.com/niklucky/signal/internal/store"
	"github.com/niklucky/signal/internal/testdb"
)

func getChecks(t *testing.T, e *env, token, query string) (server.ChecksResponse, int) {
	t.Helper()
	resp := agentReq(t, "GET", e.srv.URL+"/api/agent/v1/checks"+query, token, nil, nil)
	defer resp.Body.Close()
	var cr server.ChecksResponse
	if resp.StatusCode == http.StatusOK {
		if err := json.NewDecoder(resp.Body).Decode(&cr); err != nil {
			t.Fatal(err)
		}
	}
	return cr, resp.StatusCode
}

func TestRegionsAndPaging(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	dana, org := e.user(t, "dana@example.com")

	newCheck := func(name string, regions ...string) store.Check {
		c, err := e.st.CreateCheck(ctx, store.Check{OrgID: org.ID, Name: name, Type: check.TypeHTTP, Enabled: true,
			IntervalSeconds: 60, TimeoutMS: 5000, Regions: regions,
			Config: check.HTTPConfig{Method: "GET", URL: "https://example.com/" + name}})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	agent := func(name, region string) string {
		tok := secret.NewToken(server.AgentTokenPrefix)
		if _, err := e.st.CreateAgent(ctx, &org.ID, name, region, secret.HashToken(tok)); err != nil {
			t.Fatal(err)
		}
		return tok
	}

	everywhere := newCheck("all")
	euOnly := newCheck("eu", "eu-central")
	for i := range 4 {
		newCheck("bulk" + strconv.Itoa(i))
	}
	eu, us := agent("fra", "eu-central"), agent("nyc", "us-east")

	// Region assignment: the EU-only check goes to the EU agent only.
	euAll, _ := getChecks(t, e, eu, "")
	usAll, _ := getChecks(t, e, us, "")
	if len(euAll.Checks) != 6 || len(usAll.Checks) != 5 {
		t.Fatalf("region assignment: eu=%d us=%d, want 6 and 5", len(euAll.Checks), len(usAll.Checks))
	}
	for _, c := range usAll.Checks {
		if c.ID == euOnly.ID {
			t.Fatal("us agent received an eu-only check")
		}
	}

	// Results from an agent outside the check's regions are not stored.
	res := check.Result{CheckID: euOnly.ID, StartedAt: time.Now().UTC(), OK: true, StatusCode: 200, RunID: "x"}
	body, _ := json.Marshal(server.ResultsRequest{Results: []check.Result{res}})
	var rr server.ResultsResponse
	resp := agentReq(t, "POST", e.srv.URL+"/api/agent/v1/results", us, strings.NewReader(string(body)), nil)
	json.NewDecoder(resp.Body).Decode(&rr)
	resp.Body.Close()
	if rr.Accepted != 0 {
		t.Fatal("us agent stored a result for an eu-only check")
	}

	// Paging: 6 checks in pages of 4 (limit), complete and in order.
	p1, _ := getChecks(t, e, eu, "?limit=4")
	if len(p1.Checks) != 4 || p1.NextCursor == 0 || p1.Snapshot == "" {
		t.Fatalf("page 1: %d checks, cursor %d, snapshot %q", len(p1.Checks), p1.NextCursor, p1.Snapshot)
	}
	p2, _ := getChecks(t, e, eu, "?limit=4&cursor="+strconv.FormatInt(p1.NextCursor, 10)+"&snapshot="+p1.Snapshot)
	if len(p2.Checks) != 2 || p2.NextCursor != 0 {
		t.Fatalf("page 2: %d checks, cursor %d", len(p2.Checks), p2.NextCursor)
	}
	seen := map[int64]bool{}
	for _, c := range append(p1.Checks, p2.Checks...) {
		seen[c.ID] = true
	}
	if len(seen) != 6 {
		t.Fatalf("paging lost or duplicated checks: %d unique", len(seen))
	}

	// Unchanged assignment: 304 on the first page.
	r304 := agentReq(t, "GET", e.srv.URL+"/api/agent/v1/checks?limit=4", eu, nil, map[string]string{"If-None-Match": `"` + p1.Snapshot + `"`})
	r304.Body.Close()
	if r304.StatusCode != http.StatusNotModified {
		t.Fatalf("expected 304, got %d", r304.StatusCode)
	}

	// Editing a check mid-paging invalidates the snapshot (no sleep needed:
	// snapshots use a per-check revision, not timestamps).
	everywhere.Name = "renamed"
	if err := e.st.UpdateCheck(ctx, everywhere); err != nil {
		t.Fatal(err)
	}
	if _, code := getChecks(t, e, eu, "?limit=4&cursor="+strconv.FormatInt(p1.NextCursor, 10)+"&snapshot="+p1.Snapshot); code != http.StatusConflict {
		t.Fatalf("expected 409 after edit, got %d", code)
	}
	p1b, _ := getChecks(t, e, eu, "?limit=4")
	if p1b.Snapshot == p1.Snapshot {
		t.Fatal("snapshot did not change after an edit")
	}
	everywhere.Name = "renamed again" // second edit within the same instant
	e.st.UpdateCheck(ctx, everywhere)
	p1c, _ := getChecks(t, e, eu, "?limit=4")
	if p1c.Snapshot == p1b.Snapshot {
		t.Fatal("snapshot did not change after a rapid second edit")
	}

	// A different encryption key yields a different snapshot, so fixing a
	// wrong SIGNAL_SECRET_KEY makes agents refetch.
	key := make([]byte, 32)
	rand.Read(key)
	box2, _ := secret.NewBox(base64.StdEncoding.EncodeToString(key))
	s2, _ := server.New(server.Config{Version: "test"}, e.st, box2)
	ts2 := httptest.NewServer(s2.Handler())
	defer ts2.Close()
	e2 := &env{st: e.st, srv: ts2}
	// Same database state as p1c, different key.
	if other, _ := getChecks(t, e2, eu, "?limit=4"); other.Snapshot == "" || other.Snapshot == p1c.Snapshot {
		t.Fatal("snapshot does not depend on the encryption key")
	}

	// Pausing removes the check from the assignment.
	if err := e.st.SetCheckEnabled(ctx, org.ID, euOnly.ID, false); err != nil {
		t.Fatal(err)
	}
	if after, _ := getChecks(t, e, eu, ""); len(after.Checks) != 5 {
		t.Fatalf("paused check still assigned: %d", len(after.Checks))
	}

	// The form normalizes region labels and rejects invalid ones.
	form := url.Values{"name": {"form"}, "method": {"GET"}, "url": {"https://example.com"},
		"interval_seconds": {"60"}, "timeout_ms": {"5000"}, "enabled": {"1"}, "regions": {"EU-Central", "us-east"}}
	resp, _ = dana.PostForm(e.srv.URL+"/checks", form)
	resp.Body.Close()
	id, _ := strconv.ParseInt(resp.Request.URL.Path[len("/checks/"):], 10, 64)
	saved, err := e.st.GetCheck(ctx, org.ID, id)
	if err != nil || strings.Join(saved.Regions, ",") != "eu-central,us-east" {
		t.Fatalf("regions not saved normalized: %v %v", saved.Regions, err)
	}
	form.Set("regions", "not a region!")
	resp, _ = dana.PostForm(e.srv.URL+"/checks", form)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("invalid region accepted: %d", resp.StatusCode)
	}

	// Bad paging parameters are rejected.
	if _, code := getChecks(t, e, eu, "?limit=0"); code != http.StatusBadRequest {
		t.Fatalf("limit=0: got %d", code)
	}
}

// TestAssignmentEdgeCases covers the revision trigger, batch boundaries in
// paging, and blank secret rows.
func TestAssignmentEdgeCases(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	gina, org := e.user(t, "gina@example.com")
	tok := secret.NewToken(server.AgentTokenPrefix)
	if _, err := e.st.CreateAgent(ctx, &org.ID, "a", "", secret.HashToken(tok)); err != nil {
		t.Fatal(err)
	}
	var first store.Check
	for i := range 30 { // more than one internal batch (25)
		c, err := e.st.CreateCheck(ctx, store.Check{OrgID: org.ID, Name: "c" + strconv.Itoa(i), Type: check.TypeHTTP, Enabled: true,
			IntervalSeconds: 60, TimeoutMS: 5000, Config: check.HTTPConfig{Method: "GET", URL: "https://example.com"}})
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			first = c
		}
	}
	all, _ := getChecks(t, e, tok, "?limit=500")
	if len(all.Checks) != 30 || all.NextCursor != 0 {
		t.Fatalf("limit=500: %d checks, cursor %d", len(all.Checks), all.NextCursor)
	}
	p1, _ := getChecks(t, e, tok, "?limit=27")
	p2, _ := getChecks(t, e, tok, "?limit=27&cursor="+strconv.FormatInt(p1.NextCursor, 10)+"&snapshot="+p1.Snapshot)
	if len(p1.Checks) != 27 || len(p2.Checks) != 3 || p2.NextCursor != 0 {
		t.Fatalf("pages across batches: %d + %d (cursor %d)", len(p1.Checks), len(p2.Checks), p2.NextCursor)
	}

	// Any writer bumps the revision, even raw SQL that doesn't know about it.
	testdb.Exec(t, `UPDATE checks SET config = jsonb_set(config, '{url}', '"https://changed.example.com"') WHERE id = $1`, first.ID)
	if after, _ := getChecks(t, e, tok, "?limit=500"); after.Snapshot == all.Snapshot {
		t.Fatal("snapshot unchanged after an update that did not bump revision itself")
	}

	// Saved secrets are kept per row identity (header_ref), never by name.
	form := url.Values{"name": {"s"}, "method": {"GET"}, "url": {"https://example.com"}, "interval_seconds": {"60"},
		"timeout_ms": {"5000"}, "enabled": {"1"},
		"header_name": {"X-Key", "X-Key"}, "header_value": {"old-first", "old-second"}, "header_secret": {"1", "1"}}
	resp, _ := gina.PostForm(e.srv.URL+"/checks", form)
	resp.Body.Close()
	id := resp.Request.URL.Path[len("/checks/"):]
	checkID, _ := strconv.ParseInt(id, 10, 64)
	values := func() []string {
		t.Helper()
		all, _ := getChecks(t, e, tok, "")
		for _, c := range all.Checks {
			if c.ID == checkID {
				var out []string
				for _, h := range c.HTTP.Headers {
					out = append(out, h.Value)
				}
				return out
			}
		}
		t.Fatal("check not assigned")
		return nil
	}
	post := func(names, vals, refs []string) int {
		t.Helper()
		form["header_name"], form["header_value"], form["header_ref"] = names, vals, refs
		form["header_secret"] = make([]string, len(names))
		for i := range names {
			form["header_secret"][i] = "1"
		}
		resp, _ := gina.PostForm(e.srv.URL+"/checks/"+id, form)
		resp.Body.Close()
		return resp.StatusCode
	}
	key := []string{"X-Key", "X-Key"}

	// Replace the first, keep the second.
	post(key, []string{"new-first", ""}, []string{"0", "1"})
	if got := strings.Join(values(), ","); got != "new-first,old-second" {
		t.Fatalf("partial replacement: got %s", got)
	}
	// Remove the first row, keep the second (now saved at index 1).
	post(key[:1], []string{""}, []string{"1"})
	if got := strings.Join(values(), ","); got != "old-second" {
		t.Fatalf("removal: got %s", got)
	}
	// A ref can be used once, must exist, and must match the header name.
	if code := post(key, []string{"", ""}, []string{"0", "0"}); code != http.StatusUnprocessableEntity {
		t.Fatalf("reused ref accepted: %d", code)
	}
	if code := post(key[:1], []string{""}, []string{"7"}); code != http.StatusUnprocessableEntity {
		t.Fatalf("unknown ref accepted: %d", code)
	}
	if code := post([]string{"X-Other"}, []string{""}, []string{"0"}); code != http.StatusUnprocessableEntity {
		t.Fatalf("ref with a different header name accepted: %d", code)
	}
	if code := post(key[:1], []string{""}, []string{""}); code != http.StatusUnprocessableEntity {
		t.Fatalf("blank secret without a ref accepted: %d", code)
	}
	if got := strings.Join(values(), ","); got != "old-second" {
		t.Fatalf("rejected edits must not change secrets: got %s", got)
	}
}
