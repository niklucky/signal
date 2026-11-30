package alert

import (
	"slices"
	"strings"
	"testing"
	"time"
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
		name     string
		rule     Rule
		runs     []Run
		expected int
		down     bool
		failing  []string
	}{
		{"all healthy", rule, join(runs(1, "eu", true, true), runs(2, "us", true, true)), 2, false, nil},
		{"one location down is not enough", rule, join(runs(1, "eu", false, false), runs(2, "us", true, true)), 2, false, []string{"eu"}},
		{"two locations down", rule, join(runs(1, "eu", false, false), runs(2, "us", false, false), runs(3, "ap", true)), 3, true, []string{"eu", "us"}},
		{"a single failure is undecided", rule, join(runs(1, "eu", false, true), runs(2, "us", false, false)), 2, false, []string{"us"}},
		{"too few runs yet", rule, join(runs(1, "eu", false), runs(2, "us", false)), 2, false, nil},
		{"only one location is expected: it is enough", rule, runs(1, "eu", false, false), 1, true, []string{"eu"}},
		// A second expected location that is silent keeps the bar at two.
		{"a silent expected location does not lower the bar", rule, runs(1, "eu", false, false), 2, false, []string{"eu"}},
		{"a location with a recovered agent is not failing", rule, join(runs(1, "eu", false, false), runs(2, "eu", true, true), runs(3, "us", false, false)), 2, false, []string{"us"}},
		{"failures=1 opens on the first failure", Rule{Failures: 1, Locations: 1}, runs(1, "eu", false), 1, true, []string{"eu"}},
		{"no runs", rule, nil, 2, false, nil},
	}
	for _, c := range cases {
		v := Evaluate(c.rule, c.runs, c.expected)
		if v.Down != c.down || !slices.Equal(v.Failing, c.failing) {
			t.Errorf("%s: down=%v failing=%v", c.name, v.Down, v.Failing)
		}
	}
	v := Evaluate(rule, join(runs(1, "eu", false, false), runs(2, "us", false, false)), 2)
	if v.Cause != "timeout from eu" {
		t.Errorf("cause %q", v.Cause)
	}
}

func TestRecoveredFrom(t *testing.T) {
	rule := Rule{Failures: 2, Locations: 2}
	open := []string{"eu", "us"}
	cases := []struct {
		name string
		runs []Run
		want bool
	}{
		// One passing run is not recovery (no flapping).
		{"single pass", join(runs(1, "eu", true, false), runs(2, "us", true, false)), false},
		{"both recovered", join(runs(1, "eu", true, true), runs(2, "us", true, true)), true},
		{"one still failing", join(runs(1, "eu", true, true), runs(2, "us", false, false)), false},
		// A location that went silent has no evidence of recovery.
		{"silent location", runs(1, "eu", true, true), false},
		{"another location failing now", join(runs(1, "eu", true, true), runs(2, "us", true, true), runs(3, "ap", false, false)), false},
	}
	for _, c := range cases {
		if got := Evaluate(rule, c.runs, 3).RecoveredFrom(open); got != c.want {
			t.Errorf("%s: recovered=%v", c.name, got)
		}
	}
}

func TestTelegramTextIsBounded(t *testing.T) {
	long := strings.Repeat("&<>", 5000)
	locs := []string{strings.Repeat("&", 3000)}
	for _, ev := range []Event{
		{Kind: EventOpened, CheckName: long, CheckURL: long, Cause: long, Locations: locs, Link: "https://signal.example.com/checks/1"},
		{Kind: EventResolved, Reason: ReasonPaused, CheckName: long, CheckURL: long, OpenedAt: time.Now()},
	} {
		if n := len([]rune(telegramText(ev))); n > 4096 {
			t.Errorf("%s message is %d characters", ev.Kind, n)
		}
	}
	if txt := telegramText(Event{Kind: EventResolved, Reason: ReasonDeleted, CheckName: "Shop"}); !strings.Contains(txt, "CLOSED") || strings.Contains(txt, "RECOVERED") {
		t.Errorf("deleted check message: %q", txt)
	}
}
