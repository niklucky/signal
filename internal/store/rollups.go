package store

import (
	"context"
	"time"
)

// RollupResults (re)computes hourly rollups for every hour overlapping
// [from, to). It upserts, so re-running a window is safe and picks up
// results that arrived late (agents buffer results while offline).
func (s *Store) RollupResults(ctx context.Context, from, to time.Time) (int64, error) {
	tag, err := s.pool.Exec(ctx, `
		INSERT INTO results_hourly (check_id, agent_id, hour, runs, ok_runs, avg_ms, p50_ms, p95_ms, dns_ms, connect_ms, tls_ms, ttfb_ms)
		SELECT check_id, agent_id, date_trunc('hour', started_at), count(*), count(*) FILTER (WHERE ok),
		       avg(total_ms) FILTER (WHERE ok),
		       percentile_cont(0.5) WITHIN GROUP (ORDER BY total_ms) FILTER (WHERE ok),
		       percentile_cont(0.95) WITHIN GROUP (ORDER BY total_ms) FILTER (WHERE ok),
		       avg(dns_ms) FILTER (WHERE ok), avg(connect_ms) FILTER (WHERE ok),
		       avg(tls_ms) FILTER (WHERE ok), avg(ttfb_ms) FILTER (WHERE ok)
		FROM results
		WHERE started_at >= date_trunc('hour', $1::timestamptz) AND started_at < $2
		GROUP BY 1, 2, 3
		ON CONFLICT (check_id, agent_id, hour) DO UPDATE SET
			runs = EXCLUDED.runs, ok_runs = EXCLUDED.ok_runs, avg_ms = EXCLUDED.avg_ms,
			p50_ms = EXCLUDED.p50_ms, p95_ms = EXCLUDED.p95_ms, dns_ms = EXCLUDED.dns_ms,
			connect_ms = EXCLUDED.connect_ms, tls_ms = EXCLUDED.tls_ms, ttfb_ms = EXCLUDED.ttfb_ms`,
		from, to)
	return tag.RowsAffected(), err
}

// DeleteRollupsBefore removes hourly rollups older than a time.
func (s *Store) DeleteRollupsBefore(ctx context.Context, before time.Time) (int64, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM results_hourly WHERE hour < $1`, before)
	return tag.RowsAffected(), err
}

// SeriesHourly is Series over hourly rollups, for long ranges. bucketSec
// should be a multiple of 3600.
func (s *Store) SeriesHourly(ctx context.Context, orgID, checkID int64, since time.Time, bucketSec int64) ([]SeriesBucket, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT h.agent_id,
		       (floor(extract(epoch FROM h.hour) / $4) * $4)::bigint AS bucket,
		       sum(h.avg_ms * h.ok_runs) / nullif(sum(h.ok_runs) FILTER (WHERE h.avg_ms IS NOT NULL), 0),
		       sum(h.ok_runs), sum(h.runs - h.ok_runs)
		FROM results_hourly h JOIN checks c ON c.id = h.check_id
		WHERE h.check_id = $1 AND c.org_id = $2 AND h.hour >= date_trunc('hour', $3::timestamptz)
		GROUP BY 1, 2
		ORDER BY 2`, checkID, orgID, since, bucketSec)
	if err != nil {
		return nil, err
	}
	return scanBuckets(rows)
}

// RegionStats aggregates a check's results per agent region since a time.
// From raw results percentiles are exact; from hourly rollups (fromRollups)
// p50/p95 are run-weighted means of the hourly values (an approximation).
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

// CheckRegionStats returns per-region statistics, from raw results or from
// hourly rollups.
func (s *Store) CheckRegionStats(ctx context.Context, orgID, checkID int64, since time.Time, fromRollups bool) ([]RegionStats, error) {
	raw := `
		SELECT a.region, count(DISTINCT a.id), count(*), avg(r.ok::int) * 100,
		       coalesce(percentile_cont(0.5) WITHIN GROUP (ORDER BY r.total_ms) FILTER (WHERE r.ok), 0),
		       coalesce(percentile_cont(0.95) WITHIN GROUP (ORDER BY r.total_ms) FILTER (WHERE r.ok), 0),
		       coalesce(avg(r.total_ms) FILTER (WHERE r.ok), 0),
		       coalesce(avg(r.dns_ms) FILTER (WHERE r.ok), 0), coalesce(avg(r.connect_ms) FILTER (WHERE r.ok), 0),
		       coalesce(avg(r.tls_ms) FILTER (WHERE r.ok), 0), coalesce(avg(r.ttfb_ms) FILTER (WHERE r.ok), 0)
		FROM results r JOIN checks c ON c.id = r.check_id JOIN agents a ON a.id = r.agent_id
		WHERE r.check_id = $1 AND c.org_id = $2 AND r.started_at > $3
		GROUP BY a.region ORDER BY a.region`
	rolled := `
		SELECT a.region, count(DISTINCT a.id), sum(h.runs), sum(h.ok_runs)::float8 * 100 / nullif(sum(h.runs), 0),
		       coalesce(sum(h.p50_ms * h.ok_runs) / nullif(sum(h.ok_runs) FILTER (WHERE h.p50_ms IS NOT NULL), 0), 0),
		       coalesce(sum(h.p95_ms * h.ok_runs) / nullif(sum(h.ok_runs) FILTER (WHERE h.p95_ms IS NOT NULL), 0), 0),
		       coalesce(sum(h.avg_ms * h.ok_runs) / nullif(sum(h.ok_runs) FILTER (WHERE h.avg_ms IS NOT NULL), 0), 0),
		       coalesce(sum(h.dns_ms * h.ok_runs) / nullif(sum(h.ok_runs) FILTER (WHERE h.dns_ms IS NOT NULL), 0), 0),
		       coalesce(sum(h.connect_ms * h.ok_runs) / nullif(sum(h.ok_runs) FILTER (WHERE h.connect_ms IS NOT NULL), 0), 0),
		       coalesce(sum(h.tls_ms * h.ok_runs) / nullif(sum(h.ok_runs) FILTER (WHERE h.tls_ms IS NOT NULL), 0), 0),
		       coalesce(sum(h.ttfb_ms * h.ok_runs) / nullif(sum(h.ok_runs) FILTER (WHERE h.ttfb_ms IS NOT NULL), 0), 0)
		FROM results_hourly h JOIN checks c ON c.id = h.check_id JOIN agents a ON a.id = h.agent_id
		WHERE h.check_id = $1 AND c.org_id = $2 AND h.hour >= date_trunc('hour', $3::timestamptz)
		GROUP BY a.region ORDER BY a.region`
	q := raw
	if fromRollups {
		q = rolled
	}
	rows, err := s.pool.Query(ctx, q, checkID, orgID, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RegionStats
	for rows.Next() {
		var st RegionStats
		var uptime *float64
		if err := rows.Scan(&st.Region, &st.Agents, &st.Runs, &uptime, &st.P50ms, &st.P95ms, &st.AvgMS,
			&st.DNSms, &st.Connectms, &st.TLSms, &st.TTFBms); err != nil {
			return nil, err
		}
		if uptime != nil {
			st.Uptime = *uptime
		}
		out = append(out, st)
	}
	return out, rows.Err()
}

// CheckStatsHourly is CheckStats over hourly rollups (p50/p95 approximated
// as run-weighted means of hourly values).
func (s *Store) CheckStatsHourly(ctx context.Context, orgID, checkID int64, since time.Time) ([]AgentStats, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT a.id, a.name, a.region, sum(h.runs),
		       coalesce(sum(h.ok_runs)::float8 * 100 / nullif(sum(h.runs), 0), 0),
		       coalesce(sum(h.p50_ms * h.ok_runs) / nullif(sum(h.ok_runs) FILTER (WHERE h.p50_ms IS NOT NULL), 0), 0),
		       coalesce(sum(h.p95_ms * h.ok_runs) / nullif(sum(h.ok_runs) FILTER (WHERE h.p95_ms IS NOT NULL), 0), 0),
		       coalesce(sum(h.dns_ms * h.ok_runs) / nullif(sum(h.ok_runs) FILTER (WHERE h.dns_ms IS NOT NULL), 0), 0),
		       coalesce(sum(h.connect_ms * h.ok_runs) / nullif(sum(h.ok_runs) FILTER (WHERE h.connect_ms IS NOT NULL), 0), 0),
		       coalesce(sum(h.tls_ms * h.ok_runs) / nullif(sum(h.ok_runs) FILTER (WHERE h.tls_ms IS NOT NULL), 0), 0),
		       coalesce(sum(h.ttfb_ms * h.ok_runs) / nullif(sum(h.ok_runs) FILTER (WHERE h.ttfb_ms IS NOT NULL), 0), 0),
		       (array_agg(h.ok_runs = h.runs ORDER BY h.hour DESC))[1],
		       max(h.hour)
		FROM results_hourly h JOIN checks c ON c.id = h.check_id JOIN agents a ON a.id = h.agent_id
		WHERE h.check_id = $1 AND c.org_id = $2 AND h.hour >= date_trunc('hour', $3::timestamptz)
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
		out = append(out, st)
	}
	return out, rows.Err()
}
