package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/niklucky/signal/internal/check"
)

func TestUnauthorizedStopsJobs(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	a, err := New(Config{ServerURL: srv.URL, Token: "sig_agent_x", Version: "test"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a.reconcile(ctx, []check.Spec{{ID: 1, Type: check.TypeHTTP, IntervalSeconds: 60, TimeoutMS: 1000,
		HTTP: &check.HTTPConfig{Method: "GET", URL: "https://example.com"}}})
	a.etag = `"x"`
	if len(a.jobs) != 1 {
		t.Fatalf("want 1 job, got %d", len(a.jobs))
	}
	if err := a.poll(ctx); err == nil || !strings.Contains(err.Error(), "stopped") {
		t.Fatalf("expected token error, got %v", err)
	}
	if len(a.jobs) != 0 || a.etag != "" {
		t.Fatalf("jobs not cleared after 401: %d jobs, etag %q", len(a.jobs), a.etag)
	}
	cancel()
	a.wg.Wait()
}

func TestResultQueueBounds(t *testing.T) {
	var q resultQueue
	big := check.Result{Error: strings.Repeat("x", 1<<20)}
	for range 10 {
		q.push(big)
	}
	if n := q.batchLen(); n < 1 || n > 4 {
		t.Fatalf("expected a byte-bounded batch of 1-4, got %d", n)
	}
	// The byte budget evicts the oldest results.
	for range 40 {
		q.push(big)
	}
	if q.bytes > maxBufferedBytes || q.len() >= 50 {
		t.Fatalf("buffer not byte-bounded: %d results, %d bytes", q.len(), q.bytes)
	}
	q.pop(q.len())
	if q.bytes != 0 {
		t.Fatalf("bytes not reset: %d", q.bytes)
	}
	for range 1500 {
		q.push(check.Result{})
	}
	if n := q.batchLen(); n != maxPerPost {
		t.Fatalf("expected %d, got %d", maxPerPost, n)
	}
}

// TestPagedAssignmentRestartsOnConflict serves two pages; the first attempt
// gets a 409 on page 2, the retry succeeds, and only then are jobs started.
func TestPagedAssignmentRestartsOnConflict(t *testing.T) {
	mk := func(id int64) check.Spec {
		return check.Spec{ID: id, Type: check.TypeHTTP, IntervalSeconds: 3600, TimeoutMS: 1000,
			HTTP: &check.HTTPConfig{Method: "GET", URL: "https://example.com"}}
	}
	conflicts := 1
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("limit") == "" {
			t.Error("agent must use the paged protocol")
		}
		w.Header().Set("ETag", `"snap"`)
		if q.Get("cursor") == "" {
			json.NewEncoder(w).Encode(checksResponse{Snapshot: "snap", NextCursor: 2, Checks: []check.Spec{mk(1), mk(2)}})
			return
		}
		if q.Get("snapshot") != "snap" || q.Get("cursor") != "2" {
			t.Errorf("unexpected page request %s", r.URL.RawQuery)
		}
		if conflicts > 0 {
			conflicts--
			w.WriteHeader(http.StatusConflict)
			return
		}
		json.NewEncoder(w).Encode(checksResponse{Snapshot: "snap", Checks: []check.Spec{mk(3)}})
	}))
	defer srv.Close()
	a, err := New(Config{ServerURL: srv.URL, Token: "sig_agent_x", Version: "test"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer func() { cancel(); a.wg.Wait() }()
	if err := a.poll(ctx); err != nil {
		t.Fatal(err)
	}
	if len(a.jobs) != 3 || a.etag != `"snap"` {
		t.Fatalf("want 3 jobs and etag set, got %d jobs, etag %q", len(a.jobs), a.etag)
	}
}

// TestContinuationMustMatchSnapshot: a follow-up page without the original
// snapshot (e.g. a v1 server mid-rollout) must not be merged.
func TestContinuationMustMatchSnapshot(t *testing.T) {
	mk := func(id int64) check.Spec {
		return check.Spec{ID: id, Type: check.TypeHTTP, IntervalSeconds: 3600, TimeoutMS: 1000,
			HTTP: &check.HTTPConfig{Method: "GET", URL: "https://example.com"}}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("cursor") == "" {
			json.NewEncoder(w).Encode(checksResponse{Snapshot: "snap", NextCursor: 1, Checks: []check.Spec{mk(1)}})
			return
		}
		// v1-style full list: no snapshot, no cursor.
		json.NewEncoder(w).Encode(checksResponse{Checks: []check.Spec{mk(1), mk(2), mk(3)}})
	}))
	defer srv.Close()
	a, _ := New(Config{ServerURL: srv.URL, Token: "sig_agent_x", Version: "test"})
	ctx, cancel := context.WithCancel(context.Background())
	defer func() { cancel(); a.wg.Wait() }()
	if err := a.poll(ctx); err == nil {
		t.Fatal("expected an error for a mismatched continuation")
	}
	if len(a.jobs) != 0 {
		t.Fatalf("jobs started from a mixed assignment: %d", len(a.jobs))
	}
}

func TestResultQueueStripsArtifactsFirst(t *testing.T) {
	old := maxBufferedBytes
	maxBufferedBytes = 2 << 20
	defer func() { maxBufferedBytes = old }()
	var q resultQueue
	shot := make([]byte, 250<<10) // ~333 KiB as base64
	for i := range 12 {
		q.push(check.Result{CheckID: int64(i + 1), Browser: &check.BrowserResult{Screenshot: shot, RequestLog: []check.RequestEntry{{URL: "https://x"}}}})
	}
	if q.len() != 12 {
		t.Fatalf("results were dropped while artifacts could be stripped: %d left", q.len())
	}
	if q.bytes > maxBufferedBytes {
		t.Fatalf("over budget: %d", q.bytes)
	}
	if q.items[0].Browser.Screenshot != nil || q.items[11].Browser.Screenshot == nil {
		t.Fatal("expected the oldest artifacts stripped and the newest kept")
	}
	sum := 0
	for _, s := range q.sizes {
		sum += s
	}
	if sum != q.bytes {
		t.Fatalf("size accounting off: %d != %d", sum, q.bytes)
	}
}

func TestArtifactsWaitingForTheSenderAreBounded(t *testing.T) {
	old := maxPendingArtifacts
	maxPendingArtifacts = 1 << 20
	defer func() { maxPendingArtifacts = old }()
	a := &Agent{}
	shot := make([]byte, 300<<10)
	kept := 0
	for range 10 {
		r := a.admitArtifacts(check.Result{Browser: &check.BrowserResult{Screenshot: shot}})
		if r.Browser.Screenshot != nil {
			kept++
		}
	}
	if kept != 3 || a.pendingArtifacts.Load() > maxPendingArtifacts {
		t.Fatalf("kept %d screenshots, %d bytes pending", kept, a.pendingArtifacts.Load())
	}
}
