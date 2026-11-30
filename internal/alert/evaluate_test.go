package alert

import (
	"slices"
	"testing"
)

func runs(agent int64, loc string, oks ...bool) []Run {
	var out []Run
	for _, ok := range oks { // newest first
		r := Run{AgentID: agent, Location: loc, OK: ok}
		if !ok {
			r.Error = "timeout from " + loc
		}
		out = append(out, r)
	}
	return out
}

func join(rs ...[]Run) []Run { return slices.Concat(rs...) }

func TestEvaluate(t *testing.T) {
	rule := Rule{Failures: 2, Locations: 2}
	cases := []struct {
		name            string
		rule            Rule
		runs            []Run
		down, recovered bool
		failing         []string
	}{
		{"all healthy", rule, join(runs(1, "eu", true, true), runs(2, "us", true, false)), false, true, nil},
		{"one location down is not enough", rule, join(runs(1, "eu", false, false), runs(2, "us", true, true)), false, false, []string{"eu"}},
		{"two locations down", rule, join(runs(1, "eu", false, false), runs(2, "us", false, false), runs(3, "ap", true)), true, false, []string{"eu", "us"}},
		{"a single failure is undecided", rule, join(runs(1, "eu", false, true), runs(2, "us", false, false)), false, false, []string{"us"}},
		{"too few runs yet", rule, join(runs(1, "eu", false), runs(2, "us", false)), false, false, nil},
		{"only one location reports: it is enough", rule, runs(1, "eu", false, false), true, false, []string{"eu"}},
		{"location with a healthy agent is healthy", rule, join(runs(1, "eu", false, false), runs(2, "eu", true), runs(3, "us", false, false)), false, false, []string{"us"}},
		{"failures=1 opens on first failure", Rule{Failures: 1, Locations: 1}, runs(1, "eu", false), true, false, []string{"eu"}},
		{"no runs", rule, nil, false, false, nil},
	}
	for _, c := range cases {
		v := Evaluate(c.rule, c.runs)
		if v.Down != c.down || v.Recovered != c.recovered || !slices.Equal(v.Failing, c.failing) {
			t.Errorf("%s: down=%v recovered=%v failing=%v", c.name, v.Down, v.Recovered, v.Failing)
		}
	}
	v := Evaluate(rule, join(runs(1, "eu", false, false), runs(2, "us", false, false)))
	if v.Cause != "timeout from eu" || v.Reporting != 2 {
		t.Errorf("cause %q reporting %d", v.Cause, v.Reporting)
	}
}
