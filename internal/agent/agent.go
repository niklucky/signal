// Package agent runs checks assigned by the server and reports results.
//
// The agent only makes outbound requests: it polls the server for its checks,
// schedules them locally and posts results in batches, buffering in memory
// while the server is unreachable.
package agent

import (
	"bytes"
	"context"
	crand "crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/niklucky/signal/internal/browser"
	"github.com/niklucky/signal/internal/check"
)

// Config configures an agent.
type Config struct {
	ServerURL    string
	Token        string
	AllowPrivate bool
	Version      string
	Hostname     string
	// Concurrency caps simultaneously running checks.
	Concurrency int
	// Browser runs browser checks; nil means this agent cannot run them
	// (the server then assigns it none).
	Browser *browser.Runner
	// BrowserConcurrency caps simultaneously running browser checks.
	BrowserConcurrency int
}

// Tunables (variables so tests can shorten them).
var (
	defaultPollInterval = 30 * time.Second
	flushInterval       = 5 * time.Second
	flushSize           = 200
	maxBuffered         = 10_000
	maxPerPost          = 1000
	maxPostBytes        = 4 << 20
	maxBufferedBytes    = 32 << 20
	// initialDelay spreads check start times across their interval.
	initialDelay = func(interval time.Duration) time.Duration { return rand.N(interval) }
)

// Agent executes checks.
type Agent struct {
	cfg     Config
	base    *url.URL
	client  *http.Client
	runOpts check.RunOptions
	sem     chan struct{}
	bsem    chan struct{}
	results chan check.Result

	etag      string
	pollEvery time.Duration

	// pendingArtifacts counts artifact bytes in the results channel.
	pendingArtifacts atomic.Int64

	mu   sync.Mutex
	jobs map[int64]*job
	wg   sync.WaitGroup
}

type job struct {
	key    string // serialized spec, to detect changes
	cancel context.CancelFunc
}

// New validates the config and builds an agent.
func New(cfg Config) (*Agent, error) {
	if cfg.Token == "" {
		return nil, errors.New("agent token is required (SIGNAL_AGENT_TOKEN)")
	}
	u, err := url.Parse(strings.TrimRight(cfg.ServerURL, "/"))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("invalid server URL %q (SIGNAL_SERVER_URL)", cfg.ServerURL)
	}
	if u.Scheme == "http" {
		slog.Warn("server URL uses plain HTTP; the agent token and secret headers travel unencrypted", "url", u.String())
	}
	if cfg.Concurrency <= 0 {
		cfg.Concurrency = 32
	}
	if cfg.BrowserConcurrency <= 0 {
		cfg.BrowserConcurrency = 2
	}
	ua := "signal-agent/" + cfg.Version + " (+https://github.com/niklucky/signal)"
	return &Agent{
		cfg:       cfg,
		base:      u,
		client:    &http.Client{Timeout: 30 * time.Second},
		runOpts:   check.RunOptions{AllowPrivate: cfg.AllowPrivate, UserAgent: ua},
		sem:       make(chan struct{}, cfg.Concurrency),
		bsem:      make(chan struct{}, cfg.BrowserConcurrency),
		results:   make(chan check.Result, 1000),
		pollEvery: defaultPollInterval,
		jobs:      map[int64]*job{},
	}, nil
}

// Run polls and executes checks until ctx is cancelled, then flushes pending
// results and returns.
func (a *Agent) Run(ctx context.Context) error {
	senderDone := make(chan struct{})
	go func() {
		defer close(senderDone)
		a.sender()
	}()

	slog.Info("agent started", "server", a.base.String(), "allow_private_targets", a.cfg.AllowPrivate,
		"browser_checks", a.cfg.Browser != nil)
	backoff := time.Duration(0)
	for {
		if err := a.poll(ctx); err != nil {
			if ctx.Err() != nil {
				break
			}
			backoff = min(max(backoff*2, 5*time.Second), 5*time.Minute)
			slog.Error("fetching checks failed; running last known checks", "err", err, "retry_in", backoff)
		} else {
			backoff = 0
		}
		wait := a.pollEvery
		if backoff > 0 {
			wait = backoff
		}
		select {
		case <-ctx.Done():
		case <-time.After(wait):
			continue
		}
		break
	}

	slog.Info("agent stopping")
	a.mu.Lock()
	for id, j := range a.jobs {
		j.cancel()
		delete(a.jobs, id)
	}
	a.mu.Unlock()
	a.wg.Wait()
	close(a.results)
	<-senderDone
	return nil
}

func (a *Agent) newRequest(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, a.base.String()+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+a.cfg.Token)
	req.Header.Set("User-Agent", a.runOpts.UserAgent)
	req.Header.Set("X-Signal-Agent-Version", a.cfg.Version)
	req.Header.Set("X-Signal-Agent-Hostname", a.cfg.Hostname)
	if a.cfg.Browser != nil {
		req.Header.Set("X-Signal-Agent-Capabilities", check.CapabilityBrowser)
	}
	return req, nil
}

type checksResponse struct {
	PollIntervalSeconds int          `json:"poll_interval_seconds"`
	Snapshot            string       `json:"snapshot"`
	NextCursor          int64        `json:"next_cursor"`
	Checks              []check.Spec `json:"checks"`
}

// Paging bounds for fetching assignments.
const (
	pageLimit = 200
	maxPages  = 10_000
)

var errSnapshotChanged = errors.New("assignment changed while paging")

// poll fetches the complete assignment and reconciles jobs with it. On any
// failure the previous assignment keeps running (except on 401, see
// fetchAssignment), so a transient outage does not stop monitoring.
func (a *Agent) poll(ctx context.Context) error {
	for range 3 {
		err := a.fetchAssignment(ctx)
		if !errors.Is(err, errSnapshotChanged) {
			return err
		}
	}
	return errors.New("assignment kept changing while paging; will retry on the next poll")
}

func (a *Agent) fetchAssignment(ctx context.Context) error {
	var all []check.Spec
	var snapshot, etag string
	var cursor int64
	for page := 0; ; page++ {
		if page >= maxPages {
			return errors.New("too many assignment pages")
		}
		cr, status, respETag, err := a.fetchPage(ctx, cursor, snapshot, page == 0)
		if err != nil {
			return err
		}
		switch status {
		case http.StatusNotModified:
			return nil // only possible on the first page
		case http.StatusConflict:
			return errSnapshotChanged
		case http.StatusUnauthorized:
			// The agent was deleted or its token revoked: stop running checks
			// (and using their secret headers) instead of serving a stale set.
			a.reconcile(ctx, nil)
			a.etag = ""
			return errors.New("server rejected the agent token (deleted agent or wrong SIGNAL_AGENT_TOKEN?); all checks stopped")
		}
		if page == 0 {
			snapshot, etag = cr.Snapshot, respETag
			if cr.PollIntervalSeconds > 0 {
				a.pollEvery = time.Duration(min(max(cr.PollIntervalSeconds, 10), 300)) * time.Second
			}
		} else if cr.Snapshot != snapshot {
			// A continuation must belong to the same snapshot. Anything else
			// (e.g. a v1 server behind a load balancer mid-rollout returning
			// its full list) would mix two assignments.
			return errSnapshotChanged
		}
		all = append(all, cr.Checks...)
		if cr.NextCursor == 0 {
			break
		}
		if cr.NextCursor <= cursor || snapshot == "" {
			return errors.New("server returned an invalid page cursor")
		}
		cursor = cr.NextCursor
	}
	a.reconcile(ctx, all)
	a.etag = etag
	return nil
}

// fetchPage requests one page. It returns the HTTP status for 304, 401 and
// 409 (with no error), and an error for anything else unexpected.
func (a *Agent) fetchPage(ctx context.Context, cursor int64, snapshot string, first bool) (checksResponse, int, string, error) {
	var cr checksResponse
	q := url.Values{"limit": {strconv.Itoa(pageLimit)}}
	if cursor > 0 {
		q.Set("cursor", strconv.FormatInt(cursor, 10))
	}
	if snapshot != "" {
		q.Set("snapshot", snapshot)
	}
	req, err := a.newRequest(ctx, http.MethodGet, "/api/agent/v1/checks?"+q.Encode(), nil)
	if err != nil {
		return cr, 0, "", err
	}
	if first && a.etag != "" {
		req.Header.Set("If-None-Match", a.etag)
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return cr, 0, "", err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotModified, http.StatusConflict, http.StatusUnauthorized:
		return cr, resp.StatusCode, "", nil
	default:
		return cr, resp.StatusCode, "", fmt.Errorf("server returned %s", resp.Status)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&cr); err != nil {
		return cr, 0, "", fmt.Errorf("decoding checks: %w", err)
	}
	return cr, http.StatusOK, resp.Header.Get("ETag"), nil
}

// reconcile starts, restarts and stops jobs to match the assigned specs.
func (a *Agent) reconcile(ctx context.Context, specs []check.Spec) {
	want := map[int64]check.Spec{}
	keys := map[int64]string{}
	for _, s := range specs {
		if err := s.Validate(); err != nil {
			slog.Warn("ignoring invalid check", "check_id", s.ID, "err", err)
			continue
		}
		if s.Type == check.TypeBrowser && a.cfg.Browser == nil {
			slog.Warn("ignoring browser check: browser checks are disabled on this agent", "check_id", s.ID)
			continue
		}
		b, _ := json.Marshal(s)
		want[s.ID] = s
		keys[s.ID] = string(b)
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	started, stopped := 0, 0
	for id, j := range a.jobs {
		if keys[id] != j.key {
			j.cancel()
			delete(a.jobs, id)
			stopped++
		}
	}
	for id, s := range want {
		if _, ok := a.jobs[id]; ok {
			continue
		}
		jctx, cancel := context.WithCancel(ctx)
		a.jobs[id] = &job{key: keys[id], cancel: cancel}
		a.wg.Add(1)
		go a.runJob(jctx, s)
		started++
	}
	if started > 0 || stopped > 0 {
		slog.Info("checks updated", "running", len(a.jobs), "started", started, "stopped", stopped)
	}
}

func (a *Agent) runJob(ctx context.Context, s check.Spec) {
	defer a.wg.Done()
	interval := time.Duration(s.IntervalSeconds) * time.Second
	timer := time.NewTimer(initialDelay(interval))
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		timer.Reset(interval)

		sem := a.sem
		if s.Type == check.TypeBrowser {
			sem = a.bsem
		}
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			return
		}
		var res check.Result
		if s.Type == check.TypeBrowser {
			res = a.cfg.Browser.Run(ctx, &s)
		} else {
			res = check.Run(ctx, &s, a.runOpts)
		}
		res.RunID = newRunID()
		res.CheckRevision = s.Revision
		<-sem
		if ctx.Err() != nil {
			return // check removed or agent stopping: the result is meaningless
		}
		if !res.OK {
			slog.Debug("check failed", "check_id", s.ID, "err", res.Error)
		}
		res = a.admitArtifacts(res)
		select {
		case a.results <- res:
		case <-ctx.Done():
			a.pendingArtifacts.Add(-artifactBytes(res))
			return
		}
	}
}

// maxPendingArtifacts bounds screenshot and request-log bytes waiting in the
// results channel (the sender's queue has its own budget).
var maxPendingArtifacts int64 = 16 << 20

func artifactBytes(r check.Result) int64 {
	if r.Browser == nil {
		return 0
	}
	n := int64(len(r.Browser.Screenshot))
	for _, e := range r.Browser.RequestLog {
		n += int64(len(e.URL)+len(e.Method)+len(e.Type)+len(e.Error)) + 64
	}
	return n
}

// admitArtifacts reserves room for a result's artifacts in the channel
// budget, or drops them (keeping the result) when the budget is used up,
// e.g. while the sender waits on an unreachable server.
func (a *Agent) admitArtifacts(r check.Result) check.Result {
	n := artifactBytes(r)
	if n == 0 {
		return r
	}
	if a.pendingArtifacts.Add(n) > maxPendingArtifacts {
		a.pendingArtifacts.Add(-n)
		b := *r.Browser
		b.Screenshot, b.RequestLog = nil, nil
		r.Browser = &b
	}
	return r
}

// sender batches results and posts them until the results channel closes.
func (a *Agent) sender() {
	var q resultQueue
	var retryAt time.Time
	var backoff time.Duration
	t := time.NewTicker(flushInterval)
	defer t.Stop()
	flush := func() {
		if time.Now().Before(retryAt) {
			return // still backing off after a failed post
		}
		for q.len() > 0 {
			n := q.batchLen()
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			err := a.post(ctx, q.items[:n])
			cancel()
			if err != nil {
				backoff = min(max(backoff*2, flushInterval), 2*time.Minute)
				retryAt = time.Now().Add(backoff)
				slog.Error("sending results failed; will retry", "err", err, "buffered", q.len(), "retry_in", backoff)
				return
			}
			backoff, retryAt = 0, time.Time{}
			q.pop(n)
		}
	}
	for {
		select {
		case res, ok := <-a.results:
			if !ok {
				retryAt = time.Time{} // one last attempt on shutdown
				flush()
				return
			}
			a.pendingArtifacts.Add(-artifactBytes(res))
			if dropped := q.push(res); dropped > 0 {
				slog.Warn("result buffer full, dropping oldest results", "dropped", dropped)
			}
			if q.len() >= flushSize {
				flush()
			}
		case <-t.C:
			flush()
		}
	}
}

// resultQueue buffers results with their encoded sizes, bounded both by
// count and by bytes so an outage cannot exhaust agent memory.
type resultQueue struct {
	items []check.Result
	sizes []int
	bytes int
}

func (q *resultQueue) len() int { return len(q.items) }

func encodedSize(r check.Result) int {
	size := 1
	if b, err := json.Marshal(r); err == nil {
		size += len(b)
	}
	return size
}

// push appends a result and keeps the queue within budget, returning how
// many results were dropped. Over the byte budget, failure artifacts
// (screenshots, request logs) of the oldest results go first, so an outage
// loses pictures before it loses results.
func (q *resultQueue) push(r check.Result) int {
	size := encodedSize(r)
	q.items = append(q.items, r)
	q.sizes = append(q.sizes, size)
	q.bytes += size
	for i := 0; i < len(q.items)-1 && q.bytes > maxBufferedBytes; i++ {
		b := q.items[i].Browser
		if b == nil || (b.Screenshot == nil && b.RequestLog == nil) {
			continue
		}
		stripped := *b
		stripped.Screenshot, stripped.RequestLog = nil, nil
		q.items[i].Browser = &stripped
		n := encodedSize(q.items[i])
		q.bytes += n - q.sizes[i]
		q.sizes[i] = n
	}
	dropped := 0
	for len(q.items) > 1 && (len(q.items) > maxBuffered || q.bytes > maxBufferedBytes) {
		q.pop(1)
		dropped++
	}
	return dropped
}

func (q *resultQueue) pop(n int) {
	for _, s := range q.sizes[:n] {
		q.bytes -= s
	}
	clear(q.items[:n]) // release sent/evicted results to the GC
	q.items = q.items[n:]
	q.sizes = q.sizes[n:]
	if len(q.items) == 0 {
		q.items, q.sizes, q.bytes = nil, nil, 0
	}
}

// batchLen returns how many leading results fit in one request: at most
// maxPerPost and maxPostBytes of JSON (the server rejects bodies over 8 MiB).
// A single oversized result is sent alone and dropped by the server.
func (q *resultQueue) batchLen() int {
	size := 0
	for i, s := range q.sizes {
		if i >= maxPerPost {
			return i
		}
		size += s
		if size > maxPostBytes && i > 0 {
			return i
		}
	}
	return len(q.sizes)
}

func newRunID() string {
	var b [16]byte
	crand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func (a *Agent) post(ctx context.Context, results []check.Result) error {
	body, err := json.Marshal(map[string]any{"results": results})
	if err != nil {
		return err
	}
	req, err := a.newRequest(ctx, http.MethodPost, "/api/agent/v1/results", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusRequestEntityTooLarge {
		// Retrying a rejected payload would block the queue forever.
		slog.Error("server rejected results; dropping batch", "status", resp.Status, "count", len(results))
		return nil
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("server returned %s", resp.Status)
	}
	return nil
}
