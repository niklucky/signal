package agent

import (
	"context"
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

func TestBatchLenBytes(t *testing.T) {
	big := check.Result{Error: strings.Repeat("x", 1<<20)}
	results := make([]check.Result, 10)
	for i := range results {
		results[i] = big
	}
	if n := batchLen(results); n < 1 || n > 4 {
		t.Fatalf("expected a byte-bounded batch of 1-4, got %d", n)
	}
	small := make([]check.Result, 1500)
	if n := batchLen(small); n != maxPerPost {
		t.Fatalf("expected %d, got %d", maxPerPost, n)
	}
}
