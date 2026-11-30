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
	"slices"
	"strconv"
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
	// Page bounds for the paged checks protocol. Agents reject responses
	// over 16 MiB; a single check is bounded well below that by validation.
	maxPageChecks = 500
	maxPageBytes  = 4 << 20
)

// assignmentFormat is part of the snapshot (and ETag): bump it whenever the
// spec payload changes for unchanged checks (e.g. a new field), so agents
// refetch instead of reusing a cached assignment. v2: Spec.Revision.
const assignmentFormat = "v2"

// ChecksResponse is the body of GET /api/agent/v1/checks.
type ChecksResponse struct {
	PollIntervalSeconds int `json:"poll_interval_seconds"`
	// Snapshot identifies the full assignment this page belongs to.
	Snapshot string `json:"snapshot,omitempty"`
	// NextCursor is the cursor for the next page; 0 on the last page.
	NextCursor int64        `json:"next_cursor,omitempty"`
	Checks     []check.Spec `json:"checks"`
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

// parseCapabilities returns the known capabilities in an agent's
// X-Signal-Agent-Capabilities header (comma-separated), sorted.
func parseCapabilities(h string) []string {
	var out []string
	for c := range strings.SplitSeq(h, ",") {
		c = strings.ToLower(strings.TrimSpace(c))
		if c == check.CapabilityBrowser && !slices.Contains(out, c) {
			out = append(out, c)
		}
	}
	slices.Sort(out)
	return out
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
	if b := r.Browser; b != nil {
		for _, v := range []float64{b.DOMContentLoadedMS, b.LoadMS, deref(b.FCPMS), deref(b.LCPMS)} {
			if math.IsNaN(v) || v < 0 || v > maxMS {
				return false
			}
		}
		if cls := deref(b.CLS); math.IsNaN(cls) || cls < 0 || cls > 1000 {
			return false
		}
		if b.Requests < 0 || b.TransferBytes < 0 || b.TextLength < 0 ||
			b.JSErrorCount < 0 || b.ConsoleErrorCount < 0 || b.FailedRequestCount < 0 {
			return false
		}
	}
	return true
}

func deref(v *float64) float64 {
	if v == nil {
		return 0
	}
	return *v
}

// sanitizeBrowser bounds what a browser result stores.
func sanitizeBrowser(b *check.BrowserResult) {
	// Screenshots must be small JPEGs (served back as image/jpeg).
	if len(b.Screenshot) > check.MaxScreenshot || !bytes.HasPrefix(b.Screenshot, []byte{0xFF, 0xD8, 0xFF}) {
		b.Screenshot = nil
	}
	if len(b.RequestLog) > check.MaxRequestLog {
		b.RequestLog = b.RequestLog[:check.MaxRequestLog]
	}
	for i := range b.RequestLog {
		e := &b.RequestLog[i]
		e.URL, e.Method, e.Type, e.Error = clip(e.URL, 1000), clip(e.Method, 16), clip(e.Type, 32), clip(e.Error, 200)
		if e.Status < 0 || e.Status > 999 {
			e.Status = 0
		}
		const maxMS = 24 * 60 * 60 * 1000
		if !(e.StartMS >= 0 && e.StartMS <= maxMS) {
			e.StartMS = 0
		}
		if !(e.DurationMS >= 0 && e.DurationMS <= maxMS) {
			e.DurationMS = 0
		}
		e.Bytes = max(e.Bytes, 0)
	}
	if len(b.RequestLog) == 0 {
		b.RequestLog = nil
	}
	b.FinalURL = clip(b.FinalURL, 1000)
	b.Title = clip(b.Title, 500)
	b.JSErrors = sanitizeMessages(b.JSErrors)
	b.ConsoleErrors = sanitizeMessages(b.ConsoleErrors)
	if len(b.FailedRequests) > check.MaxPageMessages {
		b.FailedRequests = b.FailedRequests[:check.MaxPageMessages]
	}
	for i := range b.FailedRequests {
		f := &b.FailedRequests[i]
		f.URL, f.Method, f.Type, f.Error = clip(f.URL, 1000), clip(f.Method, 16), clip(f.Type, 32), clip(f.Error, 200)
		if f.Status < 0 || f.Status > 999 {
			f.Status = 0
		}
	}
}

func sanitizeMessages(ms []check.PageMessage) []check.PageMessage {
	if len(ms) > check.MaxPageMessages {
		ms = ms[:check.MaxPageMessages]
	}
	for i := range ms {
		ms[i].Text, ms[i].URL = clip(ms[i].Text, 1000), clip(ms[i].URL, 1000)
	}
	return ms
}

// handleAgentChecks serves an agent's assigned checks.
//
// Paged protocol (agents send ?limit=): pages are ordered by check ID and
// tied to a snapshot of the whole assignment. The agent passes the snapshot
// and next_cursor back for following pages; if the assignment changed in
// between, the server answers 409 and the agent restarts from the first
// page. Agents only reconcile after receiving a complete snapshot. Without
// ?limit= the full list is returned in one response (protocol v1).
func (s *Server) handleAgentChecks(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	a := agentFrom(ctx)
	// Assign by what the agent says it can run now: an agent restarted
	// without a working browser drops its browser checks on the next poll.
	a.Capabilities = parseCapabilities(r.Header.Get("X-Signal-Agent-Capabilities"))
	if err := s.store.TouchAgent(ctx, a.ID, clip(r.Header.Get("X-Signal-Agent-Version"), 64), clip(r.Header.Get("X-Signal-Agent-Hostname"), 255), a.Capabilities); err != nil {
		s.serverError(w, r, err)
		return
	}
	q := r.URL.Query()
	paged := q.Has("limit")
	limit, cursor := 0, int64(0)
	if paged {
		var err1, err2 error
		limit, err1 = strconv.Atoi(q.Get("limit"))
		if c := q.Get("cursor"); c != "" {
			cursor, err2 = strconv.ParseInt(c, 10, 64)
		}
		if err1 != nil || err2 != nil || limit < 1 || cursor < 0 {
			http.Error(w, "invalid limit or cursor", http.StatusBadRequest)
			return
		}
		limit = min(limit, maxPageChecks)
	}

	fetch := 0
	if paged {
		fetch = limit + 1 // one extra row tells us whether more remain
	}
	resp := ChecksResponse{PollIntervalSeconds: PollIntervalSeconds, Checks: []check.Spec{}}
	var status int // non-zero: answer with this status and no body
	var lastID int64
	size, n, seen := 0, 0, 0 // bytes and checks included, rows read
	err := s.store.AssignmentPage(ctx, a, cursor, fetch,
		func(dbSnapshot string) bool {
			// The key fingerprint is part of the snapshot: fixing a wrong
			// SIGNAL_SECRET_KEY changes it, so agents refetch the checks
			// that could not be decrypted before.
			sum := sha256.Sum256([]byte(dbSnapshot + "|" + s.box.KeyID() + "|" + assignmentFormat))
			resp.Snapshot = hex.EncodeToString(sum[:16])
			etag := `"` + resp.Snapshot + `"`
			w.Header().Set("ETag", etag)
			w.Header().Set("Cache-Control", "no-store")
			switch {
			case cursor == 0 && r.Header.Get("If-None-Match") == etag:
				status = http.StatusNotModified
			case q.Get("snapshot") != "" && q.Get("snapshot") != resp.Snapshot:
				status = http.StatusConflict
			}
			return status == 0
		},
		func(c store.Check) bool {
			// Every row read counts toward the limit (including skipped
			// ones), so the limit+1 probe row reliably signals "more".
			if paged && seen == limit {
				resp.NextCursor = lastID
				return false
			}
			seen++
			spec := c.Spec()
			var err error
			switch {
			case spec.HTTP != nil:
				cfg := *spec.HTTP
				if cfg.Headers, err = s.decryptHeaders(cfg.Headers); err == nil {
					spec.HTTP = &cfg
				}
			case spec.Browser != nil:
				cfg := *spec.Browser
				if cfg.Headers, err = s.decryptHeaders(cfg.Headers); err == nil {
					spec.Browser = &cfg
				}
			}
			if err != nil {
				slog.Error("skipping check with undecryptable secret", "check_id", c.ID, "err", err)
				lastID = c.ID
				return true
			}
			if paged {
				b, _ := json.Marshal(spec)
				// Check the budget before adding, so a page never exceeds
				// it except for a single oversized check on its own.
				if n > 0 && size+len(b) > maxPageBytes {
					resp.NextCursor = lastID
					return false
				}
				size += len(b)
			}
			resp.Checks = append(resp.Checks, spec)
			lastID = c.ID
			n++
			return true
		})
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	switch status {
	case http.StatusNotModified:
		w.WriteHeader(status)
		return
	case http.StatusConflict:
		http.Error(w, "assignment changed; restart from the first page", status)
		return
	}
	body, err := json.Marshal(resp)
	if err != nil {
		s.serverError(w, r, err)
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
		// (older than the retained raw window could never be rolled up)
		if res.StartedAt.After(now.Add(5*time.Minute)) || res.StartedAt.Before(now.Add(-s.maxResultAge())) {
			continue
		}
		if !plausibleNumbers(&res) {
			continue
		}
		res.Error = clip(res.Error, maxErrorLen)
		if res.Browser != nil {
			sanitizeBrowser(res.Browser)
			if res.OK {
				// Artifacts are kept for failed runs only.
				res.Browser.Screenshot, res.Browser.RequestLog = nil, nil
			}
		}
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
