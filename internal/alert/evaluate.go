// Package alert decides when a check is down across locations and delivers
// notifications to Telegram and webhooks.
package alert

import (
	"slices"
	"sort"
	"strings"
)

// Rule is a check's alert rule.
type Rule struct {
	// Failures is how many runs in a row decide an agent's state: that
	// many failures make it failing, that many passes make it recovered.
	Failures int
	// Locations is how many failing locations confirm an incident (or all
	// expected locations, if fewer are expected to run the check).
	Locations int
}

// Run is one recent result of an agent, newest first within an agent.
type Run struct {
	AgentID  int64
	Location string // the agent's region, or "agent <name>" when it has none
	OK       bool
	Error    string
}

// Verdict is the state of a check across locations.
type Verdict struct {
	// Down: enough locations are failing to open an incident.
	Down bool
	// Failing lists the failing locations, sorted.
	Failing []string
	// Recovered lists locations with Failures passing runs in a row.
	Recovered []string
	// Cause is the newest error from a failing location.
	Cause string
}

// Evaluate judges recent runs (grouped by agent, newest first per agent).
// expected is how many locations are expected to run the check (online
// agents assigned to it); a location that is expected but silent keeps the
// bar where it is rather than lowering it.
//
// An agent is failing when its last Failures runs all failed, and recovered
// when they all passed. A location is failing when every agent in it that
// reported is failing, and recovered when any of them recovered.
func Evaluate(rule Rule, runs []Run, expected int) Verdict {
	n := max(rule.Failures, 1)
	type agentState struct {
		location string
		runs     []Run
	}
	agents := map[int64]*agentState{}
	var order []int64
	for _, r := range runs {
		a := agents[r.AgentID]
		if a == nil {
			a = &agentState{location: r.Location}
			agents[r.AgentID] = a
			order = append(order, r.AgentID)
		}
		a.runs = append(a.runs, r)
	}
	type locState struct {
		agents, failing, recovered int
		cause                      string
	}
	locs := map[string]*locState{}
	for _, id := range order {
		a := agents[id]
		l := locs[a.location]
		if l == nil {
			l = &locState{}
			locs[a.location] = l
		}
		l.agents++
		if len(a.runs) < n {
			continue
		}
		allFailed, allPassed := true, true
		for _, r := range a.runs[:n] {
			allFailed = allFailed && !r.OK
			allPassed = allPassed && r.OK
		}
		switch {
		case allFailed:
			l.failing++
			if l.cause == "" {
				l.cause = a.runs[0].Error
			}
		case allPassed:
			l.recovered++
		}
	}
	var v Verdict
	for name, l := range locs {
		switch {
		case l.recovered > 0:
			v.Recovered = append(v.Recovered, name)
		case l.failing == l.agents:
			v.Failing = append(v.Failing, name)
		}
	}
	sort.Strings(v.Failing)
	sort.Strings(v.Recovered)
	for _, name := range v.Failing {
		if c := locs[name].cause; c != "" {
			v.Cause = c
			break
		}
	}
	need := min(max(rule.Locations, 1), max(expected, len(locs)))
	v.Down = len(v.Failing) > 0 && len(v.Failing) >= need
	return v
}

// RecoveredFrom reports whether an incident that failed in locations is
// over: none is failing now, and each of them has recovered (passed
// Failures runs in a row). A location that stopped reporting has no such
// evidence, so the incident stays open (it can be closed by hand).
func (v Verdict) RecoveredFrom(locations []string) bool {
	if len(v.Failing) > 0 || len(locations) == 0 {
		return false
	}
	for _, l := range locations {
		if !slices.Contains(v.Recovered, l) {
			return false
		}
	}
	return true
}

// LocationsText joins locations for messages.
func LocationsText(locs []string) string {
	if len(locs) == 0 {
		return "unknown"
	}
	return strings.Join(locs, ", ")
}
