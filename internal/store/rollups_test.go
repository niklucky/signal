package store_test

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/niklucky/signal/internal/check"
	"github.com/niklucky/signal/internal/store"
	"github.com/niklucky/signal/internal/testdb"
)

func TestRollups(t *testing.T) {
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

	hour := time.Now().UTC().Truncate(time.Hour).Add(-3 * time.Hour)
	res := func(at time.Time, ok bool, ms float64) check.Result {
		return check.Result{CheckID: c.ID, StartedAt: at, OK: ok, StatusCode: 200,
			Timings: check.Timings{TotalMS: ms, DNSMS: 10, ConnectMS: 20, TLSMS: 30, TTFBMS: ms - 5}}
	}
	// EU: 3 runs in the hour (one failed), US: 2 runs; plus one EU run next hour.
	st.InsertResults(ctx, eu, []check.Result{res(hour.Add(time.Minute), true, 100), res(hour.Add(2*time.Minute), true, 200),
		res(hour.Add(3*time.Minute), false, 0), res(hour.Add(61*time.Minute), true, 300)})
	st.InsertResults(ctx, us, []check.Result{res(hour.Add(time.Minute), true, 400), res(hour.Add(2*time.Minute), true, 600)})

	from, to := hour.Add(-time.Hour), time.Now()
	n, err := st.RollupResults(ctx, from, to)
	if err != nil || n != 3 {
		t.Fatalf("rollup: %d rows, %v (want 3)", n, err)
	}
	if n, _ := st.RollupResults(ctx, from, to); n != 3 {
		t.Fatalf("re-running should upsert the same 3 rows, got %d", n)
	}

	since := hour.Add(-time.Hour)
	regions, err := st.CheckRegionStats(ctx, org.ID, c.ID, since, true)
	if err != nil || len(regions) != 2 {
		t.Fatalf("region stats: %v %v", regions, err)
	}
	euStats := regions[0]
	if euStats.Region != "eu-central" || euStats.Runs != 4 || math.Abs(euStats.Uptime-75) > 0.01 || math.Abs(euStats.AvgMS-200) > 0.01 {
		t.Fatalf("eu rollup stats: %+v", euStats)
	}
	raw, _ := st.CheckRegionStats(ctx, org.ID, c.ID, since, false)
	if raw[0].Runs != euStats.Runs || math.Abs(raw[0].Uptime-euStats.Uptime) > 0.01 || math.Abs(raw[0].AvgMS-euStats.AvgMS) > 0.01 {
		t.Fatalf("raw and rollup disagree: raw %+v rollup %+v", raw[0], euStats)
	}

	// A late result (agent was offline) is picked up by re-rolling.
	st.InsertResults(ctx, us, []check.Result{res(hour.Add(30*time.Minute), false, 0)})
	st.RollupResults(ctx, from, to)
	regions, _ = st.CheckRegionStats(ctx, org.ID, c.ID, since, true)
	if regions[1].Runs != 3 || math.Abs(regions[1].Uptime-66.67) > 0.01 {
		t.Fatalf("late result not rolled up: %+v", regions[1])
	}

	buckets, err := st.SeriesHourly(ctx, org.ID, c.ID, since, 3600)
	if err != nil || len(buckets) != 3 {
		t.Fatalf("hourly series: %v %v", buckets, err)
	}
	agents, err := st.CheckStatsHourly(ctx, org.ID, c.ID, since)
	if err != nil || len(agents) != 2 || agents[0].Count != 4 {
		t.Fatalf("hourly agent stats: %+v %v", agents, err)
	}

	// Other orgs see nothing.
	_, other, _ := st.CreateUserWithOrg(ctx, "o@example.com", "x", "o")
	if s, _ := st.SeriesHourly(ctx, other.ID, c.ID, since, 3600); len(s) != 0 {
		t.Fatal("rollups leaked across orgs")
	}

	if n, _ := st.DeleteRollupsBefore(ctx, time.Now().Add(time.Hour)); n != 3 {
		t.Fatalf("rollup retention deleted %d, want 3", n)
	}
}
