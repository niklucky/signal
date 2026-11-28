package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/niklucky/signal/internal/check"
	"github.com/niklucky/signal/internal/secret"
	"github.com/niklucky/signal/internal/store"
)

// Agent protocol limits.
const (
	// PollIntervalSeconds tells agents how often to fetch their checks.
	PollIntervalSeconds = 30
	maxResultsPerPost   = 1000
	maxResultsBody      = 8 << 20
	maxErrorLen         = 2000
	maxAssertionResults = check.MaxAssertions + 1
	assignmentWarnBytes = 8 << 20
)

// ChecksResponse is the body of GET /api/agent/v1/checks.
type ChecksResponse struct {
	PollIntervalSeconds int          `json:"poll_interval_seconds"`
	Checks              []check.Spec `json:"checks"`
}

// ResultsRequest is the body of POST /api/agent/v1/results.
type ResultsRequest struct {
	Results []check.Result `json:"results"`
}

// ResultsResponse acknowledges stored results.
type ResultsResponse struct {
	Accepted int `json:"accepted"`
}

func (s *Server) agentAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || !strings.HasPrefix(token, AgentTokenPrefix) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		a, err := s.store.AgentByToken(r.Context(), secret.HashToken(token))
		if errors.Is(err, store.ErrNotFound) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), agentKey, a)))
	}
}

// clip makes an agent-supplied string safe to store: valid UTF-8, no NUL
// bytes (Postgres rejects them in text and jsonb) and at most n bytes.
func clip(s string, n int) string {
	s = strings.ToValidUTF8(s, "\uFFFD")
	s = strings.ReplaceAll(s, "\x00", "")
	if len(s) > n {
		s = strings.ToValidUTF8(s[:n], "")
	}
	return s
}

// plausibleNumbers rejects results whose numbers would fail to encode
// (int4 status code) or turn into Infinity in real columns and charts.
func plausibleNumbers(r *check.Result) bool {
	if r.StatusCode < 0 || r.StatusCode > 999 || r.BodySize < 0 || r.CheckID <= 0 {
		return false
	}
	const maxMS = 24 * 60 * 60 * 1000 // a day; checks time out after a minute
	for _, v := range []float64{r.Timings.TotalMS, r.Timings.DNSMS, r.Timings.ConnectMS, r.Timings.TLSMS, r.Timings.TTFBMS} {
		if math.IsNaN(v) || v < 0 || v > maxMS {
			return false
		}
	}
	return true
}

func (s *Server) handleAgentChecks(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	a := agentFrom(ctx)
	if err := s.store.TouchAgent(ctx, a.ID, clip(r.Header.Get("X-Signal-Agent-Version"), 64), clip(r.Header.Get("X-Signal-Agent-Hostname"), 255)); err != nil {
		s.serverError(w, r, err)
		return
	}
	checks, err := s.store.ChecksForAgent(ctx, a)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	resp := ChecksResponse{PollIntervalSeconds: PollIntervalSeconds, Checks: make([]check.Spec, 0, len(checks))}
	for _, c := range checks {
		cfg, err := s.decryptHeaders(c.Config)
		if err != nil {
			slog.Error("skipping check with undecryptable secret", "check_id", c.ID, "err", err)
			continue
		}
		resp.Checks = append(resp.Checks, check.Spec{
			ID: c.ID, Type: c.Type, IntervalSeconds: c.IntervalSeconds, TimeoutMS: c.TimeoutMS, HTTP: &cfg,
		})
	}
	body, err := json.Marshal(resp)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	// Agents reject check lists over 16 MiB. Pagination is planned for M2;
	// until then, warn well before the limit.
	if len(body) > assignmentWarnBytes {
		slog.Warn("agent check list is approaching the 16 MiB agent limit", "agent_id", a.ID, "bytes", len(body), "checks", len(resp.Checks))
	}
	sum := sha256.Sum256(body)
	etag := `"` + hex.EncodeToString(sum[:16]) + `"`
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", "no-store")
	if r.Header.Get("If-None-Match") == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(body)
}

func (s *Server) handleAgentResults(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	a := agentFrom(ctx)
	// Decode the envelope first and each result separately, so one result
	// that fails to decode (e.g. a number out of float64 range) is dropped
	// on its own instead of rejecting the batch.
	var envelope struct {
		Results []json.RawMessage `json:"results"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxResultsBody))
	if err := dec.Decode(&envelope); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}
	if len(envelope.Results) > maxResultsPerPost {
		http.Error(w, "too many results in one request", http.StatusRequestEntityTooLarge)
		return
	}
	now := time.Now()
	valid := make([]check.Result, 0, len(envelope.Results))
	for _, raw := range envelope.Results {
		var res check.Result
		if err := json.Unmarshal(raw, &res); err != nil {
			continue
		}
		// Drop results with implausible timestamps (clock skew, replay).
		if res.StartedAt.After(now.Add(5*time.Minute)) || res.StartedAt.Before(now.Add(-7*24*time.Hour)) {
			continue
		}
		if !plausibleNumbers(&res) {
			continue
		}
		res.Error = clip(res.Error, maxErrorLen)
		res.RunID = clip(res.RunID, 64)
		if len(res.Assertions) > maxAssertionResults {
			res.Assertions = res.Assertions[:maxAssertionResults]
		}
		for i := range res.Assertions {
			ar := &res.Assertions[i]
			ar.Value = clip(ar.Value, 500)
			ar.Actual = clip(ar.Actual, 500)
			ar.Message = clip(ar.Message, 1000)
			ar.Path = clip(ar.Path, 200)
			ar.Source = clip(ar.Source, 32)
			ar.Op = clip(ar.Op, 32)
		}
		valid = append(valid, res)
	}
	n, err := s.store.InsertResults(ctx, a, valid)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	var buf bytes.Buffer
	json.NewEncoder(&buf).Encode(ResultsResponse{Accepted: n})
	w.Write(buf.Bytes())
}
