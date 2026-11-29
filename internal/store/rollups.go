package store

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"sort"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
)

// Hours are keyed with date_bin from a fixed UTC origin, so bucket identity
// never depends on the session time zone.
const hourOf = `date_bin('1 hour', %s, timestamptz '2000-01-01 00:00:00+00')`

func hourExpr(col string) string { return fmtSQL(hourOf, col) }

// Histogram layout: HistBuckets log-scale buckets over [1 ms, HistMaxMS];
// bucket 0 is below 1 ms and HistBuckets+1 at or above HistMaxMS. Each
// bucket spans ~16% (relative error of a reported percentile ≈ ±8%).
const (
	HistBuckets = 64
	HistMaxMS   = 120_000.0
)

var histWidth = math.Log(HistMaxMS) / HistBuckets

// rollupInsert aggregates the rows of a "src" CTE (columns check_id,
// agent_id, hour, ok, total_ms, dns_ms, connect_ms, tls_ms, ttfb_ms) into
// results_hourly. Unchanged rows are not rewritten.
const rollupInsert = `,
agg AS (
	SELECT check_id, agent_id, hour, count(*) AS runs, count(*) FILTER (WHERE ok) AS ok_runs,
	       avg(total_ms) FILTER (WHERE ok) AS avg_ms,
	       avg(dns_ms) FILTER (WHERE ok) AS dns_ms, avg(connect_ms) FILTER (WHERE ok) AS connect_ms,
	       avg(tls_ms) FILTER (WHERE ok) AS tls_ms, avg(ttfb_ms) FILTER (WHERE ok) AS ttfb_ms
	FROM src GROUP BY 1, 2, 3
), hist AS (
	SELECT check_id, agent_id, hour, jsonb_object_agg(b, n) AS hist
	FROM (
		SELECT check_id, agent_id, hour,
		       width_bucket(ln(greatest(total_ms, 0.001)), 0, ln(120000), 64) AS b, count(*) AS n
		FROM src WHERE ok GROUP BY 1, 2, 3, 4
	) x GROUP BY 1, 2, 3
)
INSERT INTO results_hourly AS h (check_id, hour, agent_id, runs, ok_runs, avg_ms, dns_ms, connect_ms, tls_ms, ttfb_ms, hist)
SELECT a.check_id, a.hour, a.agent_id, a.runs, a.ok_runs, a.avg_ms, a.dns_ms, a.connect_ms, a.tls_ms, a.ttfb_ms, hi.hist
FROM agg a LEFT JOIN hist hi USING (check_id, agent_id, hour)
ON CONFLICT (check_id, hour, agent_id) DO UPDATE SET
	runs = EXCLUDED.runs, ok_runs = EXCLUDED.ok_runs, avg_ms = EXCLUDED.avg_ms,
	dns_ms = EXCLUDED.dns_ms, connect_ms = EXCLUDED.connect_ms, tls_ms = EXCLUDED.tls_ms,
	ttfb_ms = EXCLUDED.ttfb_ms, hist = EXCLUDED.hist
WHERE (h.runs, h.ok_runs, h.avg_ms, h.dns_ms, h.connect_ms, h.tls_ms, h.ttfb_ms, h.hist)
	IS DISTINCT FROM (EXCLUDED.runs, EXCLUDED.ok_runs, EXCLUDED.avg_ms, EXCLUDED.dns_ms,
	                  EXCLUDED.connect_ms, EXCLUDED.tls_ms, EXCLUDED.ttfb_ms, EXCLUDED.hist)`

// RollupWindow (re)computes rollups for the whole hours overlapping
// [from, to), never earlier than notBefore (the raw-retention boundary:
// older hours are pruned and must keep the rollups computed before).
func (s *Store) RollupWindow(ctx context.Context, from, to, notBefore time.Time) (int64, error) {
	notBefore, err := s.floor(ctx, notBefore)
	if err != nil {
		return 0, err
	}
	if from.Before(notBefore) {
		from = notBefore
	}
	// Whole hours only: a mid-hour upper bound would replace a complete
	// rollup with a partial one.
	if h := HourStart(to); !h.Equal(to) {
		to = h.Add(time.Hour)
	}
	if !from.Before(to) {
		return 0, nil
	}
	tag, err := s.pool.Exec(ctx, `WITH src AS (
		SELECT check_id, agent_id, `+hourExpr("started_at")+` AS hour, ok, total_ms, dns_ms, connect_ms, tls_ms, ttfb_ms
		FROM results
		WHERE started_at >= `+hourExpr("$1::timestamptz")+` AND started_at < $2
	)`+rollupInsert, from, to)
	return tag.RowsAffected(), err
}

// RollupDirty re-rolls up to limit hours that received late results, and
// returns how many marks it consumed. Marks for hours before notBefore are
// dropped without rolling up (see RollupWindow).
func (s *Store) RollupDirty(ctx context.Context, limit int, notBefore time.Time) (int64, error) {
	notBefore, err := s.floor(ctx, notBefore)
	if err != nil {
		return 0, err
	}
	var consumed int64
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			DELETE FROM rollup_dirty WHERE (check_id, agent_id, hour) IN (
				SELECT check_id, agent_id, hour FROM rollup_dirty ORDER BY hour LIMIT $1 FOR UPDATE SKIP LOCKED)
			RETURNING check_id, agent_id, hour`, limit)
		if err != nil {
			return err
		}
		var checks, agents []int64
		var hours []time.Time
		for rows.Next() {
			var c, a int64
			var h time.Time
			if err := rows.Scan(&c, &a, &h); err != nil {
				return err
			}
			consumed++
			if h.Before(notBefore) {
				continue
			}
			checks, agents, hours = append(checks, c), append(agents, a), append(hours, h)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if len(checks) == 0 {
			return nil
		}
		_, err = tx.Exec(ctx, `WITH d AS (
			SELECT * FROM unnest($1::bigint[], $2::bigint[], $3::timestamptz[]) AS d(check_id, agent_id, hour)
		), src AS (
			SELECT r.check_id, r.agent_id, d.hour, r.ok, r.total_ms, r.dns_ms, r.connect_ms, r.tls_ms, r.ttfb_ms
			FROM d JOIN results r ON r.check_id = d.check_id AND r.agent_id = d.agent_id
			 AND r.started_at >= d.hour AND r.started_at < d.hour + interval '1 hour'
		)`+rollupInsert, checks, agents, hours)
		return err
	})
	return consumed, err
}

// rollup_state keys.
const (
	backfillKey     = "backfill_cursor"
	backfillDoneKey = "backfill_done"
	// prunedKey is the persisted raw-pruning boundary: raw hours before it
	// may be partially or fully deleted, so they are never re-rolled and new
	// results for them are not accepted. It only moves forward.
	prunedKey = "pruned_before"
)

// prunedBeforeSQL evaluates to the pruning boundary (or -infinity).
const prunedBeforeSQL = `coalesce((SELECT value FROM rollup_state WHERE key = 'pruned_before'), '-infinity'::timestamptz)`

// floor returns the later of notBefore and the persisted pruning boundary.
func (s *Store) floor(ctx context.Context, notBefore time.Time) (time.Time, error) {
	var pruned time.Time
	err := s.pool.QueryRow(ctx, `SELECT value FROM rollup_state WHERE key = $1`, prunedKey).Scan(&pruned)
	if errors.Is(err, pgx.ErrNoRows) {
		return notBefore, nil
	}
	if err != nil {
		return notBefore, err
	}
	if pruned.After(notBefore) {
		return pruned, nil
	}
	return notBefore, nil
}

// BackfillStep rolls up one more slice of raw history that predates the
// recent window (e.g. results stored before rollups existed), oldest first,
// and records progress. It returns false once caught up with until.
func (s *Store) BackfillStep(ctx context.Context, step time.Duration, notBefore, until time.Time) (bool, error) {
	notBefore, err := s.floor(ctx, notBefore)
	if err != nil {
		return false, err
	}
	var cursor time.Time
	err = s.pool.QueryRow(ctx, `SELECT value FROM rollup_state WHERE key = $1`, backfillKey).Scan(&cursor)
	if errors.Is(err, pgx.ErrNoRows) {
		// Start at the oldest raw result actually present.
		var oldest *time.Time
		if err := s.pool.QueryRow(ctx, `SELECT min(started_at) FROM results`).Scan(&oldest); err != nil {
			return false, err
		}
		if oldest == nil {
			cursor = until // nothing to backfill
		} else {
			cursor = HourStart(*oldest)
		}
	} else if err != nil {
		return false, err
	}
	if cursor.Before(notBefore) {
		cursor = notBefore
	}
	if !cursor.Before(until) {
		// Caught up: record the cursor (first run) and that the initial
		// backfill completed, which long-range views wait for once.
		_, err = s.pool.Exec(ctx, `
			INSERT INTO rollup_state (key, value) VALUES ($1, $2), ($3, now())
			ON CONFLICT (key) DO NOTHING`, backfillKey, until, backfillDoneKey)
		return false, err
	}
	end := cursor.Add(step)
	if end.After(until) {
		end = until
	}
	if _, err := s.RollupWindow(ctx, cursor, end, notBefore); err != nil {
		return false, err
	}
	_, err = s.pool.Exec(ctx, `
		INSERT INTO rollup_state (key, value) VALUES ($1, $2)
		ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`, backfillKey, end)
	return true, err
}

// BackfillComplete reports whether the initial backfill of raw history has
// completed. It stays true afterwards: if the worker later falls behind, it
// catches up within a few ticks, and switching long ranges back to raw
// would hide history older than raw retention.
func (s *Store) BackfillComplete(ctx context.Context) (bool, error) {
	var exists bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM rollup_state WHERE key = $1)`, backfillDoneKey).Scan(&exists)
	return exists, err
}

// FinalizeBefore prepares pruning raw results before boundary: it rolls up
// the not-yet-pruned hours below boundary from raw, then persists boundary
// as the pruning boundary (before anything is deleted) and drops dirty
// marks below it. Hours below the previous boundary are never re-rolled, so
// retrying after an interrupted delete cannot overwrite complete rollups
// with partial ones. Callers prune only if it returns nil.
func (s *Store) FinalizeBefore(ctx context.Context, boundary time.Time) error {
	floor, err := s.floor(ctx, time.Time{})
	if err != nil {
		return err
	}
	if floor.Before(boundary) {
		var oldest *time.Time
		if err := s.pool.QueryRow(ctx, `SELECT min(started_at) FROM results WHERE started_at >= $1 AND started_at < $2`,
			floor, boundary).Scan(&oldest); err != nil {
			return err
		}
		if oldest != nil {
			if _, err := s.RollupWindow(ctx, *oldest, boundary, floor); err != nil {
				return err
			}
		}
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO rollup_state (key, value) VALUES ($1, $2)
			ON CONFLICT (key) DO UPDATE SET value = greatest(rollup_state.value, EXCLUDED.value)`, prunedKey, boundary); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `DELETE FROM rollup_dirty WHERE hour < $1`, boundary)
		return err
	})
}

// DeleteRollupsBefore removes hourly rollups older than a time.
func (s *Store) DeleteRollupsBefore(ctx context.Context, before time.Time) (int64, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM results_hourly WHERE hour < $1`, before)
	return tag.RowsAffected(), err
}

// HourStart aligns t down to the hour (UTC), matching rollup keys.
func HourStart(t time.Time) time.Time { return t.UTC().Truncate(time.Hour) }

// SeriesHourly is Series over hourly rollups, for long ranges. bucketSec
// should be a multiple of 3600.
func (s *Store) SeriesHourly(ctx context.Context, orgID, checkID int64, since time.Time, bucketSec int64) ([]SeriesBucket, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT h.agent_id,
		       (floor(extract(epoch FROM h.hour) / $4) * $4)::bigint AS bucket,
		       sum(h.avg_ms * h.ok_runs) / nullif(sum(h.ok_runs) FILTER (WHERE h.avg_ms IS NOT NULL), 0),
		       sum(h.ok_runs), sum(h.runs - h.ok_runs)
		FROM results_hourly h JOIN checks c ON c.id = h.check_id
		WHERE h.check_id = $1 AND c.org_id = $2 AND h.hour >= $3
		GROUP BY 1, 2
		ORDER BY 2`, checkID, orgID, HourStart(since), bucketSec)
	if err != nil {
		return nil, err
	}
	return scanBuckets(rows)
}

// RegionStats aggregates a check's results per agent region. Percentiles
// are exact from raw results and histogram-based (≈±8%) from rollups.
type RegionStats struct {
	Region    string
	Agents    int64
	Runs      int64
	Uptime    float64
	P50ms     float64
	P95ms     float64
	AvgMS     float64
	DNSms     float64
	Connectms float64
	TLSms     float64
	TTFBms    float64
}

// weighted is a run-weighted mean of an hourly column over successful runs.
func weighted(col string) string {
	return `coalesce(sum(h.` + col + ` * h.ok_runs) / nullif(sum(h.ok_runs) FILTER (WHERE h.` + col + ` IS NOT NULL), 0), 0)`
}

// CheckRegionStats returns per-region statistics, from raw results or from
// hourly rollups.
func (s *Store) CheckRegionStats(ctx context.Context, orgID, checkID int64, since time.Time, fromRollups bool) ([]RegionStats, error) {
	if !fromRollups {
		rows, err := s.pool.Query(ctx, `
			SELECT a.region, count(DISTINCT a.id), count(*), avg(r.ok::int) * 100,
			       coalesce(percentile_cont(0.5) WITHIN GROUP (ORDER BY r.total_ms) FILTER (WHERE r.ok), 0),
			       coalesce(percentile_cont(0.95) WITHIN GROUP (ORDER BY r.total_ms) FILTER (WHERE r.ok), 0),
			       coalesce(avg(r.total_ms) FILTER (WHERE r.ok), 0),
			       coalesce(avg(r.dns_ms) FILTER (WHERE r.ok), 0), coalesce(avg(r.connect_ms) FILTER (WHERE r.ok), 0),
			       coalesce(avg(r.tls_ms) FILTER (WHERE r.ok), 0), coalesce(avg(r.ttfb_ms) FILTER (WHERE r.ok), 0)
			FROM results r JOIN checks c ON c.id = r.check_id JOIN agents a ON a.id = r.agent_id
			WHERE r.check_id = $1 AND c.org_id = $2 AND r.started_at > $3
			GROUP BY a.region ORDER BY a.region`, checkID, orgID, since)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []RegionStats
		for rows.Next() {
			var st RegionStats
			if err := rows.Scan(&st.Region, &st.Agents, &st.Runs, &st.Uptime, &st.P50ms, &st.P95ms, &st.AvgMS,
				&st.DNSms, &st.Connectms, &st.TLSms, &st.TTFBms); err != nil {
				return nil, err
			}
			out = append(out, st)
		}
		return out, rows.Err()
	}
	rows, err := s.pool.Query(ctx, `
		SELECT a.region, count(DISTINCT a.id), sum(h.runs),
		       coalesce(sum(h.ok_runs)::float8 * 100 / nullif(sum(h.runs), 0), 0),
		       `+weighted("avg_ms")+`, `+weighted("dns_ms")+`, `+weighted("connect_ms")+`,
		       `+weighted("tls_ms")+`, `+weighted("ttfb_ms")+`,
		       coalesce(jsonb_agg(h.hist) FILTER (WHERE h.hist IS NOT NULL), '[]')
		FROM results_hourly h JOIN checks c ON c.id = h.check_id JOIN agents a ON a.id = h.agent_id
		WHERE h.check_id = $1 AND c.org_id = $2 AND h.hour >= $3
		GROUP BY a.region ORDER BY a.region`, checkID, orgID, HourStart(since))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RegionStats
	for rows.Next() {
		var st RegionStats
		var hists []byte
		if err := rows.Scan(&st.Region, &st.Agents, &st.Runs, &st.Uptime, &st.AvgMS,
			&st.DNSms, &st.Connectms, &st.TLSms, &st.TTFBms, &hists); err != nil {
			return nil, err
		}
		h, err := mergeHists(hists)
		if err != nil {
			return nil, err
		}
		st.P50ms, st.P95ms = h.quantile(0.5), h.quantile(0.95)
		out = append(out, st)
	}
	return out, rows.Err()
}

// CheckStatsHourly is CheckStats over hourly rollups. The status columns
// come from each agent's latest raw result (looked up once per agent);
// HasLast is false when raw retention has removed it.
func (s *Store) CheckStatsHourly(ctx context.Context, orgID, checkID int64, since time.Time) ([]AgentStats, error) {
	rows, err := s.pool.Query(ctx, `
		WITH agg AS (
			SELECT h.agent_id, sum(h.runs) AS runs,
			       coalesce(sum(h.ok_runs)::float8 * 100 / nullif(sum(h.runs), 0), 0) AS uptime,
			       `+weighted("dns_ms")+` AS dns, `+weighted("connect_ms")+` AS conn,
			       `+weighted("tls_ms")+` AS tls, `+weighted("ttfb_ms")+` AS ttfb,
			       coalesce(jsonb_agg(h.hist) FILTER (WHERE h.hist IS NOT NULL), '[]') AS hists
			FROM results_hourly h JOIN checks c ON c.id = h.check_id
			WHERE h.check_id = $1 AND c.org_id = $2 AND h.hour >= $3
			GROUP BY h.agent_id
		)
		SELECT a.id, a.name, a.region, agg.runs, agg.uptime, agg.dns, agg.conn, agg.tls, agg.ttfb, agg.hists,
		       latest.ok, latest.started_at
		FROM agg
		JOIN agents a ON a.id = agg.agent_id
		LEFT JOIN LATERAL (
			SELECT r.ok, r.started_at FROM results r
			WHERE r.check_id = $1 AND r.agent_id = agg.agent_id
			ORDER BY r.started_at DESC LIMIT 1
		) latest ON true
		ORDER BY a.region, a.name`, checkID, orgID, HourStart(since))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AgentStats
	for rows.Next() {
		var st AgentStats
		var hists []byte
		var lastOK *bool
		var lastAt *time.Time
		if err := rows.Scan(&st.AgentID, &st.AgentName, &st.AgentRegion, &st.Count, &st.Uptime,
			&st.AvgDNSms, &st.AvgConnms, &st.AvgTLSms, &st.AvgTTFBms, &hists, &lastOK, &lastAt); err != nil {
			return nil, err
		}
		h, err := mergeHists(hists)
		if err != nil {
			return nil, err
		}
		st.P50ms, st.P95ms = h.quantile(0.5), h.quantile(0.95)
		if lastOK != nil && lastAt != nil {
			st.LastOK, st.LastAt, st.HasLast = *lastOK, *lastAt, true
		}
		out = append(out, st)
	}
	return out, rows.Err()
}

// histogram is a merged latency histogram (bucket -> count).
type histogram map[int]int64

// mergeHists sums a JSON array of {bucket: count} objects.
func mergeHists(raw []byte) (histogram, error) {
	var parts []map[string]int64
	if err := json.Unmarshal(raw, &parts); err != nil {
		return nil, err
	}
	h := histogram{}
	for _, p := range parts {
		for k, n := range p {
			b, err := strconv.Atoi(k)
			if err != nil {
				return nil, err
			}
			h[b] += n
		}
	}
	return h, nil
}

// quantile estimates the value at q (0..1) the way percentile_cont does:
// linear interpolation between the values at ranks floor and ceil of
// q*(N-1), each value taken as its bucket's geometric midpoint. Zero when
// empty.
func (h histogram) quantile(q float64) float64 {
	var total int64
	keys := make([]int, 0, len(h))
	for b, n := range h {
		total += n
		keys = append(keys, b)
	}
	if total == 0 {
		return 0
	}
	sort.Ints(keys)
	at := func(rank int64) float64 { // value of the rank-th smallest (0-based)
		var cum int64
		for _, b := range keys {
			cum += h[b]
			if rank < cum {
				return bucketValue(b)
			}
		}
		return bucketValue(keys[len(keys)-1])
	}
	pos := q * float64(total-1)
	lo := int64(math.Floor(pos))
	hi := int64(math.Ceil(pos))
	vlo, vhi := at(lo), at(hi)
	return vlo + (pos-float64(lo))*(vhi-vlo)
}

func bucketValue(b int) float64 {
	switch {
	case b <= 0:
		return 0.5
	case b > HistBuckets:
		return HistMaxMS
	}
	return math.Exp((float64(b) - 0.5) * histWidth)
}
