// Package alert decides when a check is down across locations and delivers
// notifications to Telegram and webhooks.
package alert

import (
	"sort"
	"strings"
)

// Rule is a check's alert rule.
type Rule struct {
	// Failures is how many failed runs in a row make an agent fail.
	Failures int
	// Locations is how many failing locations confirm an incident (or all
	// reporting locations, if fewer report).
	Locations int
}

// Run is one recent result of an agent, newest first within an agent.
type Run struct {
	AgentID  int64
	Location string // the agent's region, or its name when it has none
	OK       bool
	Error    string
}

// Verdict is the state of a check across locations.
type Verdict struct {
	// Down: enough locations are failing to open an incident.
	Down bool
	// Recovered: no location is failing and at least one is healthy.
	Recovered bool
	// Failing lists the failing locations, sorted.
	Failing []string
	// Reporting is how many locations reported recently.
	Reporting int
	// Cause is the newest error from a failing location.
	Cause string
}

// Evaluate judges recent runs (grouped by agent, newest first per agent).
//
// An agent is failing when its last Failures runs all failed, and healthy
// when its newest run passed. A location is failing when every agent in it
// that reported is failing, and healthy when any of them is healthy;
// otherwise (e.g. one failure of the two needed) it is undecided.
func Evaluate(rule Rule, runs []Run) Verdict {
	failures := max(rule.Failures, 1)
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
		agents, failing, healthy int
		cause                    string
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
		if a.runs[0].OK {
			l.healthy++
			continue
		}
		if len(a.runs) >= failures {
			allFailed := true
			for _, r := range a.runs[:failures] {
				if r.OK {
					allFailed = false
					break
				}
			}
			if allFailed {
				l.failing++
				if l.cause == "" {
					l.cause = a.runs[0].Error
				}
			}
		}
	}
	v := Verdict{Reporting: len(locs)}
	healthy := 0
	for name, l := range locs {
		switch {
		case l.healthy > 0:
			healthy++
		case l.failing == l.agents:
			v.Failing = append(v.Failing, name)
		}
	}
	sort.Strings(v.Failing)
	for _, name := range v.Failing {
		if c := locs[name].cause; c != "" {
			v.Cause = c
			break
		}
	}
	need := min(max(rule.Locations, 1), v.Reporting)
	v.Down = len(v.Failing) > 0 && len(v.Failing) >= need
	v.Recovered = len(v.Failing) == 0 && healthy > 0
	return v
}

// LocationsText joins locations for messages.
func LocationsText(locs []string) string {
	if len(locs) == 0 {
		return "unknown"
	}
	return strings.Join(locs, ", ")
}
