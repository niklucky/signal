package server

import (
	"math"
	"testing"

	"github.com/niklucky/signal/internal/store"
)

func TestAlignSeriesGrouping(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	agents := []store.Agent{{ID: 1, Name: "fra-1", Region: "eu"}, {ID: 2, Name: "fra-2", Region: "eu"}, {ID: 3, Name: "nyc", Region: "us"}}
	points := []store.SeriesBucket{
		{AgentID: 1, Bucket: 100, AvgMS: f(100), OKRuns: 1},
		{AgentID: 2, Bucket: 100, AvgMS: f(400), OKRuns: 3, Failures: 1},
		{AgentID: 3, Bucket: 200, AvgMS: f(50), OKRuns: 2},
	}
	byRegion := alignSeries(points, agents, "region")
	if len(byRegion.Series) != 2 || byRegion.Series[0].Label != "eu" {
		t.Fatalf("region series: %+v", byRegion.Series)
	}
	// Weighted by successful runs: (100*1 + 400*3) / 4 = 325.
	if got := *byRegion.Series[0].Data[0]; math.Abs(got-325) > 0.001 {
		t.Fatalf("weighted eu mean = %v, want 325", got)
	}
	if byRegion.Series[0].Data[1] != nil || *byRegion.Failures[0] != 1 {
		t.Fatal("gaps and failures not aligned")
	}
	if byAgent := alignSeries(points, agents, "agent"); len(byAgent.Series) != 3 || byAgent.Series[0].Label != "fra-1 (eu)" {
		t.Fatalf("agent series: %+v", byAgent.Series)
	}
}

func TestRegionRowsPhases(t *testing.T) {
	rows := regionRows([]store.RegionStats{
		{Region: "eu", AvgMS: 200, DNSms: 10, Connectms: 20, TLSms: 30, TTFBms: 150},
		{Region: "", AvgMS: 100, DNSms: 5, Connectms: 5, TLSms: 5, TTFBms: 200}, // TTFB > total: clamp
	})
	eu := rows[0]
	if eu.ServerMS != 90 || eu.XferMS != 50 || eu.DNSPct != 5 {
		t.Fatalf("eu phases: %+v", eu)
	}
	if total := eu.DNSPct + eu.ConnectPct + eu.TLSPct + eu.ServerPct + eu.XferPct; math.Abs(total-100) > 0.001 {
		t.Fatalf("widest region should fill the bar, got %v%%", total)
	}
	if rows[1].Name != "no region" || rows[1].XferMS != 0 {
		t.Fatalf("clamping / naming: %+v", rows[1])
	}
}
