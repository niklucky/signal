package store_test

import (
	"context"
	"math"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/niklucky/signal/internal/check"
	"github.com/niklucky/signal/internal/store"
	"github.com/niklucky/signal/internal/testdb"
)

type fixture struct {
	st     *store.Store
	org    store.Org
	check  store.Check
	eu, us store.Agent
}

func newFixture(t *testing.T) fixture {
	st := testdb.Open(t)
	ctx := context.Background()
	_, org, err := st.CreateUserWithOrg(ctx, "r@example.com", "x", "r")
	if err != nil {
		t.Fatal(err)
	}
	c, err := st.CreateCheck(ctx, store.Check{OrgID: org.ID, Name: "c", Type: check.TypeHTTP, Enabled: true,
		IntervalSeconds: 60, TimeoutMS: 5000, Config: check.HTTPConfig{Method: "GET", URL: "https://example.com"}})
	if err != nil {
		t.Fatal(err)
	}
	eu, _ := st.CreateAgent(ctx, &org.ID, "fra", "eu-central", []byte("eu-token-hash"))
	us, _ := st.CreateAgent(ctx, &org.ID, "nyc", "us-east", []byte("us-token-hash"))
	return fixture{st, org, c, eu, us}
}

func (f fixture) res(at time.Time, ok bool, ms float64) check.Result {
	return check.Result{CheckID: f.check.ID, StartedAt: at, OK: ok, StatusCode: 200,
		Timings: check.Timings{TotalMS: ms, DNSMS: 10, ConnectMS: 20, TLSMS: 30, TTFBMS: ms - 5}}
}

func TestRollups(t *testing.T) {
	f := newFixture(t)
	st, ctx := f.st, context.Background()
	hour := store.HourStart(time.Now()).Add(-3 * time.Hour)
	// EU: 3 runs in the hour (one failed) + 1 the next hour; US: 2 runs.
	st.InsertResults(ctx, f.eu, []check.Result{f.res(hour.Add(time.Minute), true, 100), f.res(hour.Add(2*time.Minute), true, 200),
		f.res(hour.Add(3*time.Minute), false, 0), f.res(hour.Add(61*time.Minute), true, 300)})
	st.InsertResults(ctx, f.us, []check.Result{f.res(hour.Add(time.Minute), true, 400), f.res(hour.Add(2*time.Minute), true, 600)})

	// These results are "late" (3h old), so they marked their hours dirty;
	// consuming the marks rolls them up.
	if n, err := st.RollupDirty(ctx, 100, time.Time{}); err != nil || n != 3 {
		t.Fatalf("dirty rollup consumed %d marks, %v (want 3)", n, err)
	}
	if n, _ := st.RollupDirty(ctx, 100, time.Time{}); n != 0 {
		t.Fatalf("marks not consumed: %d left", n)
	}
	// A full window re-roll changes nothing: unchanged rows are not rewritten.
	if n, err := st.RollupWindow(ctx, hour.Add(-time.Hour), time.Now(), time.Time{}); err != nil || n != 0 {
		t.Fatalf("re-roll rewrote %d unchanged rows, %v", n, err)
	}

	since := hour.Add(-time.Hour)
	regions, err := st.CheckRegionStats(ctx, f.org.ID, f.check.ID, since, true)
	if err != nil || len(regions) != 2 {
		t.Fatalf("region stats: %v %v", regions, err)
	}
	eu := regions[0]
	if eu.Region != "eu-central" || eu.Runs != 4 || math.Abs(eu.Uptime-75) > 0.01 || math.Abs(eu.AvgMS-200) > 0.01 {
		t.Fatalf("eu rollup stats: %+v", eu)
	}
	raw, _ := st.CheckRegionStats(ctx, f.org.ID, f.check.ID, since, false)
	if raw[0].Runs != eu.Runs || math.Abs(raw[0].Uptime-eu.Uptime) > 0.01 || math.Abs(raw[0].AvgMS-eu.AvgMS) > 0.01 {
		t.Fatalf("raw and rollup disagree: raw %+v rollup %+v", raw[0], eu)
	}
	if rel := math.Abs(eu.P50ms-raw[0].P50ms) / raw[0].P50ms; rel > 0.1 {
		t.Fatalf("histogram p50 %.1f too far from exact %.1f", eu.P50ms, raw[0].P50ms)
	}

	// Another late result for the US hour marks it dirty again.
	st.InsertResults(ctx, f.us, []check.Result{f.res(hour.Add(30*time.Minute), false, 0)})
	st.RollupDirty(ctx, 100, time.Time{})
	regions, _ = st.CheckRegionStats(ctx, f.org.ID, f.check.ID, since, true)
	if regions[1].Runs != 3 || math.Abs(regions[1].Uptime-66.67) > 0.01 {
		t.Fatalf("late result not rolled up: %+v", regions[1])
	}

	if b, err := st.SeriesHourly(ctx, f.org.ID, f.check.ID, since, 3600); err != nil || len(b) != 3 {
		t.Fatalf("hourly series: %v %v", b, err)
	}
	agents, err := st.CheckStatsHourly(ctx, f.org.ID, f.check.ID, since)
	if err != nil || len(agents) != 2 || agents[0].Count != 4 {
		t.Fatalf("hourly agent stats: %+v %v", agents, err)
	}
	// Status comes from the latest raw result (EU's last run passed).
	if !agents[0].LastOK || agents[1].LastOK {
		t.Fatalf("status should follow the latest run: eu=%v us=%v", agents[0].LastOK, agents[1].LastOK)
	}

	_, other, _ := st.CreateUserWithOrg(ctx, "o@example.com", "x", "o")
	if s, _ := st.SeriesHourly(ctx, other.ID, f.check.ID, since, 3600); len(s) != 0 {
		t.Fatal("rollups leaked across orgs")
	}
	if n, _ := st.DeleteRollupsBefore(ctx, time.Now().Add(time.Hour)); n != 3 {
		t.Fatalf("rollup retention deleted %d, want 3", n)
	}
}

// TestRollupTailLatency: 90 hours at 100 ms and 10 hours at 10 s must report
// a p95 near 10 s (averaging hourly p95s would report ~1.1 s).
func TestRollupTailLatency(t *testing.T) {
	f := newFixture(t)
	st, ctx := f.st, context.Background()
	start := store.HourStart(time.Now()).Add(-100 * time.Hour)
	var rs []check.Result
	for h := range 100 {
		ms := 100.0
		if h%10 == 0 {
			ms = 10_000
		}
		for i := range 3 {
			rs = append(rs, f.res(start.Add(time.Duration(h)*time.Hour+time.Duration(i)*time.Minute), true, ms))
		}
	}
	st.InsertResults(ctx, f.eu, rs)
	if _, err := st.RollupWindow(ctx, start, time.Now(), time.Time{}); err != nil {
		t.Fatal(err)
	}
	regions, _ := st.CheckRegionStats(ctx, f.org.ID, f.check.ID, start, true)
	if p95 := regions[0].P95ms; p95 < 9000 || p95 > 11000 {
		t.Fatalf("p95 = %.0f ms, want ~10000", p95)
	}
	if p50 := regions[0].P50ms; p50 < 90 || p50 > 110 {
		t.Fatalf("p50 = %.0f ms, want ~100", p50)
	}
}

// TestRollupCutoffAndBackfill: hours before the raw-retention cutoff are
// never rewritten (they may be partially pruned), and history that predates
// rollups is backfilled step by step.
func TestRollupCutoffAndBackfill(t *testing.T) {
	f := newFixture(t)
	st, ctx := f.st, context.Background()
	old := store.HourStart(time.Now()).Add(-30 * time.Hour)
	recent := store.HourStart(time.Now()).Add(-2 * time.Hour)
	for h := range 3 {
		testdb.Exec(t, `INSERT INTO results (check_id, agent_id, started_at, ok, total_ms) VALUES ($1, $2, $3, true, 100), ($1, $2, $4, true, 300)`,
			f.check.ID, f.eu.ID, old.Add(time.Duration(h)*time.Hour+time.Minute), old.Add(time.Duration(h)*time.Hour+2*time.Minute))
	}
	// Backfill rolls up history before the recent window, one step at a time.
	steps := 0
	for {
		more, err := st.BackfillStep(ctx, 12*time.Hour, old, recent)
		if err != nil {
			t.Fatal(err)
		}
		if !more {
			break
		}
		steps++
	}
	if steps != 3 { // 28h in 12h steps
		t.Fatalf("backfill took %d steps, want 3", steps)
	}
	agents, _ := st.CheckStatsHourly(ctx, f.org.ID, f.check.ID, old)
	if len(agents) != 1 || agents[0].Count != 6 {
		t.Fatalf("backfill rolled up %+v, want 6 runs", agents)
	}
	if more, _ := st.BackfillStep(ctx, 12*time.Hour, old, recent); more {
		t.Fatal("backfill should be done")
	}

	// Prune the first half of the oldest hour, as a mid-hour retention job
	// would; with the cutoff after that hour, re-rolling must not replace its
	// complete rollup with the surviving half.
	testdb.Exec(t, `DELETE FROM results WHERE started_at < $1`, old.Add(90*time.Second))
	cutoff := old.Add(time.Hour)
	st.RollupWindow(ctx, old, time.Now(), cutoff)
	testdb.Exec(t, `INSERT INTO rollup_dirty (check_id, agent_id, hour) VALUES ($1, $2, $3)`, f.check.ID, f.eu.ID, old)
	if n, _ := st.RollupDirty(ctx, 10, cutoff); n != 1 {
		t.Fatalf("dirty mark before the cutoff should be consumed, got %d", n)
	}
	agents, _ = st.CheckStatsHourly(ctx, f.org.ID, f.check.ID, old)
	if agents[0].Count != 6 {
		t.Fatalf("pre-cutoff rollup was overwritten: %d runs, want 6", agents[0].Count)
	}
}

// TestRollupTimeZone: hour keys are UTC-aligned even if the database
// default time zone has a fractional offset (a fresh pool picks it up).
func TestRollupTimeZone(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	testdb.Exec(t, `ALTER DATABASE `+testdb.Name(t)+` SET timezone = 'Asia/Kolkata'`)
	defer testdb.Exec(t, `ALTER DATABASE `+testdb.Name(t)+` RESET timezone`)
	st, err := store.Open(ctx, os.Getenv("SIGNAL_TEST_DATABASE_URL")) // new connections
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	hour := store.HourStart(time.Now()).Add(-time.Hour)
	st.InsertResults(ctx, f.eu, []check.Result{f.res(hour.Add(10*time.Minute), true, 100)})
	st.RollupWindow(ctx, hour, time.Now(), time.Time{})
	b, err := st.SeriesHourly(ctx, f.org.ID, f.check.ID, hour, 3600)
	if err != nil || len(b) != 1 || b[0].Bucket%3600 != 0 || b[0].Bucket != hour.Unix() {
		t.Fatalf("bucket not UTC-hour aligned: %+v %v", b, err)
	}
}

// TestDirtyMarkInterleaving: a late result whose transaction is still open
// holds its dirty mark, so the worker skips it and picks it up after commit.
func TestDirtyMarkInterleaving(t *testing.T) {
	f := newFixture(t)
	st, ctx := f.st, context.Background()
	hour := store.HourStart(time.Now()).Add(-5 * time.Hour)
	st.InsertResults(ctx, f.eu, []check.Result{f.res(hour.Add(time.Minute), true, 100)}) // mark exists
	conn, err := pgx.Connect(ctx, os.Getenv("SIGNAL_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Same statements InsertResults runs for a late result, left uncommitted.
	if _, err := tx.Exec(ctx, `INSERT INTO results (check_id, agent_id, started_at, ok, total_ms) VALUES ($1, $2, $3, true, 300)`,
		f.check.ID, f.eu.ID, hour.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO rollup_dirty (check_id, agent_id, hour) VALUES ($1, $2, $3)
		ON CONFLICT (check_id, agent_id, hour) DO UPDATE SET hour = EXCLUDED.hour`, f.check.ID, f.eu.ID, hour); err != nil {
		t.Fatal(err)
	}
	if n, err := st.RollupDirty(ctx, 10, time.Time{}); err != nil || n != 0 {
		t.Fatalf("worker consumed a mark held by an open ingest (%d, %v)", n, err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if n, _ := st.RollupDirty(ctx, 10, time.Time{}); n != 1 {
		t.Fatalf("mark not processed after commit: %d", n)
	}
	agents, _ := st.CheckStatsHourly(ctx, f.org.ID, f.check.ID, hour)
	if len(agents) != 1 || agents[0].Count != 2 {
		t.Fatalf("late result missing from rollup: %+v", agents)
	}

	// A rejected result (unknown check) leaves no mark behind.
	st.InsertResults(ctx, f.eu, []check.Result{{CheckID: 999999, StartedAt: hour, OK: true}})
	if n, _ := st.RollupDirty(ctx, 10, time.Time{}); n != 0 {
		t.Fatalf("rejected result created a dirty mark (%d consumed)", n)
	}
}

// TestRollupEdgeCases: percentile interpolation, whole-hour windows,
// finalize-before-prune and unknown status after pruning.
func TestRollupEdgeCases(t *testing.T) {
	f := newFixture(t)
	st, ctx := f.st, context.Background()
	hour := store.HourStart(time.Now()).Add(-6 * time.Hour)
	var rs []check.Result
	for i := range 19 {
		rs = append(rs, f.res(hour.Add(time.Duration(i)*time.Minute), true, 100))
	}
	rs = append(rs, f.res(hour.Add(30*time.Minute), true, 10_000))
	st.InsertResults(ctx, f.eu, rs)
	st.RollupWindow(ctx, hour, hour.Add(time.Hour), time.Time{})
	// Raw stats use started_at > since; start just before the hour so both
	// paths see the same 20 runs.
	roll, _ := st.CheckRegionStats(ctx, f.org.ID, f.check.ID, hour, true)
	raw, _ := st.CheckRegionStats(ctx, f.org.ID, f.check.ID, hour.Add(-time.Minute), false)
	if raw[0].Runs != 20 || roll[0].Runs != 20 {
		t.Fatalf("runs: raw %d rollup %d, want 20", raw[0].Runs, roll[0].Runs)
	}
	if rel := math.Abs(roll[0].P95ms-raw[0].P95ms) / raw[0].P95ms; rel > 0.08 {
		t.Fatalf("p95 rollup %.0f vs raw %.0f (want within 8%%)", roll[0].P95ms, raw[0].P95ms)
	}

	// A mid-hour upper bound still re-rolls the whole hour.
	st.RollupWindow(ctx, hour, hour.Add(10*time.Minute), time.Time{})
	if a, _ := st.CheckStatsHourly(ctx, f.org.ID, f.check.ID, hour); a[0].Count != 20 {
		t.Fatalf("partial window replaced a complete rollup: %d runs", a[0].Count)
	}

	// Finalize rolls up hours about to be pruned, even if never rolled.
	older := hour.Add(-2 * time.Hour)
	testdb.Exec(t, `INSERT INTO results (check_id, agent_id, started_at, ok, total_ms) VALUES ($1, $2, $3, true, 50)`, f.check.ID, f.eu.ID, older.Add(time.Minute))
	testdb.Exec(t, `INSERT INTO rollup_dirty (check_id, agent_id, hour) VALUES ($1, $2, $3)`, f.check.ID, f.eu.ID, older)
	if err := st.FinalizeBefore(ctx, hour.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if n, _ := st.RollupDirty(ctx, 10, time.Time{}); n != 0 {
		t.Fatal("finalize should drop marks for finalized hours")
	}
	st.DeleteResultsBefore(ctx, hour.Add(2*time.Hour))
	a, _ := st.CheckStatsHourly(ctx, f.org.ID, f.check.ID, older)
	if len(a) != 1 || a[0].Count != 21 {
		t.Fatalf("finalized rollups: %+v", a)
	}
	// With its raw results pruned, the agent's status is unknown, not down.
	if a[0].HasLast {
		t.Fatal("status should be unknown after raw retention removed every result")
	}
}

// TestPruningBoundary: once an hour is finalized for pruning it is never
// re-rolled (an interrupted delete cannot lower its counts), and uploads for
// it are refused even if retention is raised later.
func TestPruningBoundary(t *testing.T) {
	f := newFixture(t)
	st, ctx := f.st, context.Background()
	hour := store.HourStart(time.Now()).Add(-10 * time.Hour)
	for i := range 4 {
		testdb.Exec(t, `INSERT INTO results (check_id, agent_id, started_at, ok, total_ms) VALUES ($1, $2, $3, true, 100)`,
			f.check.ID, f.eu.ID, hour.Add(time.Duration(i)*time.Minute))
	}
	boundary := hour.Add(time.Hour)
	if err := st.FinalizeBefore(ctx, boundary); err != nil {
		t.Fatal(err)
	}
	count := func() int64 {
		a, _ := st.CheckStatsHourly(ctx, f.org.ID, f.check.ID, hour)
		if len(a) == 0 {
			return 0
		}
		return a[0].Count
	}
	if count() != 4 {
		t.Fatalf("finalized rollup has %d runs, want 4", count())
	}
	// Interrupted delete: half the hour is gone, then cleanup retries.
	testdb.Exec(t, `DELETE FROM results WHERE started_at < $1`, hour.Add(2*time.Minute))
	if err := st.FinalizeBefore(ctx, boundary); err != nil {
		t.Fatal(err)
	}
	st.RollupWindow(ctx, hour, time.Now(), time.Time{})
	if count() != 4 {
		t.Fatalf("retry overwrote the archived rollup: %d runs", count())
	}
	// A late upload for a pruned hour is refused (e.g. after raising retention).
	if n, _ := st.InsertResults(ctx, f.eu, []check.Result{f.res(hour.Add(30*time.Minute), true, 100)}); n != 0 {
		t.Fatalf("upload for a pruned hour stored %d rows", n)
	}
	st.RollupDirty(ctx, 10, time.Time{})
	if count() != 4 {
		t.Fatalf("archived rollup changed: %d runs", count())
	}
}

// TestBackfillCompleteIsSticky: once the initial backfill has completed,
// long ranges stay on rollups even if the cursor falls behind later.
func TestBackfillCompleteIsSticky(t *testing.T) {
	f := newFixture(t)
	st, ctx := f.st, context.Background()
	recent := store.HourStart(time.Now()).Add(-2 * time.Hour)
	if done, _ := st.BackfillComplete(ctx); done {
		t.Fatal("fresh database should not report a completed backfill")
	}
	for {
		more, err := st.BackfillStep(ctx, 24*time.Hour, time.Time{}, recent)
		if err != nil {
			t.Fatal(err)
		}
		if !more {
			break
		}
	}
	if done, _ := st.BackfillComplete(ctx); !done {
		t.Fatal("backfill should be complete")
	}
	// Days later, the cursor lags (e.g. after downtime): still complete.
	if more, _ := st.BackfillStep(ctx, time.Hour, time.Time{}, recent.Add(72*time.Hour)); !more {
		t.Fatal("cursor should have work to catch up")
	}
	if done, _ := st.BackfillComplete(ctx); !done {
		t.Fatal("completed backfill must stay complete while catching up")
	}
}
