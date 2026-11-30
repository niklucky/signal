package store

import (
	"context"
	"encoding/json"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/niklucky/signal/internal/check"
)

// LateResultAge is how old a result must be to fall outside the recent
// rollup window (which re-rolls the last two hours every few minutes);
// older results mark their hour dirty instead.
const LateResultAge = 90 * time.Minute

// InsertResults stores results reported by an agent and returns how many
// were stored. Each insert selects from checks with the agent's org filter,
// so results for checks the agent may not run (or that were just deleted)
// are skipped, and retried runs are deduplicated by run_id.
func (s *Store) InsertResults(ctx context.Context, a Agent, results []check.Result) (int, error) {
	if len(results) == 0 {
		return 0, nil
	}
	batch := &pgx.Batch{}
	lateBefore := time.Now().Add(-LateResultAge)
	for _, r := range results {
		var assertions []byte
		if len(r.Assertions) > 0 {
			var err error
			if assertions, err = json.Marshal(r.Assertions); err != nil {
				return 0, err
			}
		}
		var runID *string
		if r.RunID != "" {
			runID = &r.RunID
		}
		// Artifacts go to their own table; results keep the summary.
		var browser, requestLog []byte
		var screenshot []byte
		if r.Browser != nil {
			b := *r.Browser
			screenshot = b.Screenshot
			if len(b.RequestLog) > 0 {
				var err error
				if requestLog, err = json.Marshal(b.RequestLog); err != nil {
					return 0, err
				}
			}
			b.Screenshot, b.RequestLog = nil, nil
			var err error
			if browser, err = json.Marshal(b); err != nil {
				return 0, err
			}
		}
		// One statement per result: the dirty mark is written only for a row
		// that was actually stored, and upserting it locks an existing mark
		// until this transaction commits, so the rollup worker (SKIP LOCKED)
		// cannot consume it before the new row is visible.
		batch.Queue(`WITH ins AS (
			INSERT INTO results
				(check_id, agent_id, started_at, ok, status_code, error, total_ms, dns_ms, connect_ms, tls_ms, ttfb_ms, body_size, tls_expires_at, assertions, run_id, browser, check_revision)
			SELECT c.id, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $19, $22
			FROM checks c WHERE c.id = $1 AND ($16::bigint IS NULL OR c.org_id = $16)
			  AND (cardinality(c.regions) = 0 OR $17::text = ANY (c.regions))
			  AND $3 >= `+prunedBeforeSQL+` -- hours already pruned keep their archived rollups
			FOR KEY SHARE OF c -- skip checks being deleted instead of failing the FK and the batch
			ON CONFLICT (agent_id, run_id) DO NOTHING
			RETURNING id, check_id, agent_id, started_at
		), artifacts AS (
			INSERT INTO result_artifacts (result_id, check_id, screenshot, request_log)
			SELECT ins.id, ins.check_id, $20, $21 FROM ins JOIN checks c ON c.id = ins.check_id
			WHERE ($20::bytea IS NOT NULL OR $21::jsonb IS NOT NULL) AND NOT $4 AND c.type = 'browser'
		), dirty AS (
			INSERT INTO rollup_dirty (check_id, agent_id, hour)
			SELECT check_id, agent_id, `+hourExpr("started_at")+` FROM ins WHERE started_at < $18
			ON CONFLICT (check_id, agent_id, hour) DO UPDATE SET hour = EXCLUDED.hour
		)
		SELECT count(*) FROM ins`,
			r.CheckID, a.ID, r.StartedAt, r.OK, r.StatusCode, r.Error,
			r.Timings.TotalMS, r.Timings.DNSMS, r.Timings.ConnectMS, r.Timings.TLSMS, r.Timings.TTFBMS,
			r.BodySize, r.TLSExpiresAt, assertions, runID, a.OrgID, a.Region, lateBefore, browser, screenshot, requestLog, max(r.CheckRevision, 0))
	}
	stored := 0
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		br := tx.SendBatch(ctx, batch)
		for range results {
			var n int
			if err := br.QueryRow().Scan(&n); err != nil {
				br.Close()
				return err
			}
			stored += n
		}
		return br.Close()
	})
	if err != nil {
		return 0, err
	}
	return stored, nil
}

// StoredResult is a result row with its agent.
type StoredResult struct {
	ID           int64
	AgentID      int64
	AgentName    string
	AgentRegion  string
	StartedAt    time.Time
	OK           bool
	StatusCode   int
	Error        string
	Timings      check.Timings
	BodySize     int64
	TLSExpiresAt *time.Time
	Assertions   []check.AssertionResult
	Browser      *check.BrowserResult
	// HasArtifacts is set when a screenshot or request log was kept.
	HasArtifacts bool
}

// RecentResults returns the newest results for a check, newest first.
func (s *Store) RecentResults(ctx context.Context, orgID, checkID int64, limit int) ([]StoredResult, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT r.id, r.agent_id, a.name, a.region, r.started_at, r.ok, r.status_code, r.error,
		       r.total_ms, r.dns_ms, r.connect_ms, r.tls_ms, r.ttfb_ms, r.body_size, r.tls_expires_at, r.assertions, r.browser,
		       EXISTS (SELECT 1 FROM result_artifacts ra WHERE ra.result_id = r.id)
		FROM results r
		JOIN checks c ON c.id = r.check_id
		JOIN agents a ON a.id = r.agent_id
		WHERE r.check_id = $1 AND c.org_id = $2
		ORDER BY r.started_at DESC
		LIMIT $3`, checkID, orgID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []StoredResult
	for rows.Next() {
		var r StoredResult
		var t [5]float32
		var assertions, browser []byte
		if err := rows.Scan(&r.ID, &r.AgentID, &r.AgentName, &r.AgentRegion, &r.StartedAt, &r.OK, &r.StatusCode, &r.Error,
			&t[0], &t[1], &t[2], &t[3], &t[4], &r.BodySize, &r.TLSExpiresAt, &assertions, &browser, &r.HasArtifacts); err != nil {
			return nil, err
		}
		if len(browser) > 0 {
			r.Browser = &check.BrowserResult{}
			if err := json.Unmarshal(browser, r.Browser); err != nil {
				return nil, err
			}
		}
		r.Timings = check.Timings{TotalMS: float64(t[0]), DNSMS: float64(t[1]), ConnectMS: float64(t[2]), TLSMS: float64(t[3]), TTFBMS: float64(t[4])}
		if len(assertions) > 0 {
			if err := json.Unmarshal(assertions, &r.Assertions); err != nil {
				return nil, err
			}
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// SeriesBucket aggregates one agent's results in one time bucket.
type SeriesBucket struct {
	AgentID  int64
	Bucket   int64    // unix seconds, start of bucket
	AvgMS    *float64 // mean total time of successful runs; nil if none
	OKRuns   int      // successful runs behind AvgMS (for weighted merging)
	Failures int
}

// Series returns per-agent buckets of bucketSec seconds since a time,
// aggregated in Postgres so only a few hundred rows reach the server.
func (s *Store) Series(ctx context.Context, orgID, checkID int64, since time.Time, bucketSec int64) ([]SeriesBucket, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT r.agent_id,
		       (floor(extract(epoch FROM r.started_at) / $4) * $4)::bigint AS bucket,
		       avg(r.total_ms) FILTER (WHERE r.ok),
		       count(*) FILTER (WHERE r.ok),
		       count(*) FILTER (WHERE NOT r.ok)
		FROM results r JOIN checks c ON c.id = r.check_id
		WHERE r.check_id = $1 AND c.org_id = $2 AND r.started_at > $3
		GROUP BY 1, 2
		ORDER BY 2`, checkID, orgID, since, bucketSec)
	if err != nil {
		return nil, err
	}
	return scanBuckets(rows)
}

func scanBuckets(rows pgx.Rows) ([]SeriesBucket, error) {
	defer rows.Close()
	var out []SeriesBucket
	for rows.Next() {
		var b SeriesBucket
		var ok, fails int64
		if err := rows.Scan(&b.AgentID, &b.Bucket, &b.AvgMS, &ok, &fails); err != nil {
			return nil, err
		}
		b.OKRuns, b.Failures = int(ok), int(fails)
		out = append(out, b)
	}
	return out, rows.Err()
}

// AgentStats aggregates one agent's results for a check over a window.
type AgentStats struct {
	AgentID     int64
	AgentName   string
	AgentRegion string
	Count       int64
	Uptime      float64
	P50ms       float64
	P95ms       float64
	AvgDNSms    float64
	AvgConnms   float64
	AvgTLSms    float64
	AvgTTFBms   float64
	LastOK      bool
	LastAt      time.Time
	// HasLast is false when no raw result remains to report a status.
	HasLast bool
}

// CheckStats returns per-agent statistics for a check since a time.
func (s *Store) CheckStats(ctx context.Context, orgID, checkID int64, since time.Time) ([]AgentStats, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT a.id, a.name, a.region, count(*),
		       avg(r.ok::int) * 100,
		       coalesce(percentile_cont(0.5) WITHIN GROUP (ORDER BY r.total_ms) FILTER (WHERE r.ok), 0),
		       coalesce(percentile_cont(0.95) WITHIN GROUP (ORDER BY r.total_ms) FILTER (WHERE r.ok), 0),
		       coalesce(avg(r.dns_ms) FILTER (WHERE r.ok), 0),
		       coalesce(avg(r.connect_ms) FILTER (WHERE r.ok), 0),
		       coalesce(avg(r.tls_ms) FILTER (WHERE r.ok), 0),
		       coalesce(avg(r.ttfb_ms) FILTER (WHERE r.ok), 0),
		       (array_agg(r.ok ORDER BY r.started_at DESC))[1],
		       max(r.started_at)
		FROM results r
		JOIN checks c ON c.id = r.check_id
		JOIN agents a ON a.id = r.agent_id
		WHERE r.check_id = $1 AND c.org_id = $2 AND r.started_at > $3
		GROUP BY a.id, a.name, a.region
		ORDER BY a.region, a.name`, checkID, orgID, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AgentStats
	for rows.Next() {
		var st AgentStats
		if err := rows.Scan(&st.AgentID, &st.AgentName, &st.AgentRegion, &st.Count, &st.Uptime, &st.P50ms, &st.P95ms,
			&st.AvgDNSms, &st.AvgConnms, &st.AvgTLSms, &st.AvgTTFBms, &st.LastOK, &st.LastAt); err != nil {
			return nil, err
		}
		st.HasLast = true
		out = append(out, st)
	}
	return out, rows.Err()
}

// DeleteResultsBefore removes old results in batches to keep locks short.
func (s *Store) DeleteResultsBefore(ctx context.Context, before time.Time) (int64, error) {
	var total int64
	for {
		tag, err := s.pool.Exec(ctx, `
			DELETE FROM results WHERE id IN (
				SELECT id FROM results WHERE started_at < $1 LIMIT 10000)`, before)
		if err != nil {
			return total, err
		}
		total += tag.RowsAffected()
		if tag.RowsAffected() < 10000 {
			return total, nil
		}
	}
}
