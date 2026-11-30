package server

import (
	"fmt"
	"html/template"
	"strings"
	"time"

	"github.com/niklucky/signal/internal/check"
)

var opLabels = map[string]string{
	check.OpEq: "equals", check.OpNeq: "not equals", check.OpLt: "<", check.OpLte: "≤",
	check.OpGt: ">", check.OpGte: "≥", check.OpIn: "in", check.OpContains: "contains",
	check.OpNotContains: "not contains", check.OpMatches: "matches regex", check.OpExists: "exists",
	check.OpNotExists: "not exists", check.OpValid: "is valid",
	check.SourceStatusCode: "status code", check.SourceResponseTime: "response time (ms)",
	check.SourceHeader: "header", check.SourceBody: "body", check.SourceJSON: "JSON path",
	check.SourceJSONSchema: "JSON schema",
	check.OpNotBlank:       "is not blank",
	check.SourceTitle:      "page title", check.SourceText: "page text", check.SourceSelector: "element (CSS)",
	check.SourceFinalURL: "final URL", check.SourcePage: "page", check.SourceJSErrors: "JS errors",
	check.SourceConsoleErrors: "console errors", check.SourceFailedRequests: "failed requests",
	check.SourceLCP: "LCP (ms)", check.SourceFCP: "FCP (ms)", check.SourceCLS: "CLS",
	check.WaitLoad: "load event", check.WaitNetworkIdle: "network idle (no requests for 500 ms)",
}

type assertionRowData struct {
	A       check.Assertion
	Sources []string
	Ops     []string
}

var templateFuncs = template.FuncMap{
	"label": func(s string) string {
		if l, ok := opLabels[s]; ok {
			return l
		}
		return s
	},
	"assertionRow": func(a check.Assertion, typ string) assertionRowData {
		if typ == check.TypeBrowser {
			return assertionRowData{A: a, Sources: check.BrowserSources(), Ops: check.BrowserOpsFor(a.Source)}
		}
		return assertionRowData{A: a, Sources: check.Sources(), Ops: check.OpsFor(a.Source)}
	},
	"cls": func(v *float64) string {
		if v == nil {
			return "–"
		}
		return fmt.Sprintf("%.3f", *v)
	},
	"ms":   formatMS,
	"join": strings.Join,
	"hasID": func(ids []int64, id int64) bool {
		for _, v := range ids {
			if v == id {
				return true
			}
		}
		return false
	},
	"msp": func(v *float64) string {
		if v == nil {
			return "–"
		}
		return formatMS(*v)
	},
	"pct": func(v *float64) string {
		if v == nil {
			return "–"
		}
		return fmt.Sprintf("%.2f%%", *v)
	},
	"ago": ago,
	"until": func(t time.Time) string {
		d := time.Until(t)
		switch {
		case d <= 0:
			return "expired"
		case d < time.Hour:
			return fmt.Sprintf("in %dm", int(d.Minutes()))
		case d < 48*time.Hour:
			return fmt.Sprintf("in %dh", int(d.Hours()))
		default:
			return fmt.Sprintf("in %dd", int(d.Hours()/24))
		}
	},
	"agop": func(t *time.Time) string {
		if t == nil {
			return "never"
		}
		return ago(*t)
	},
	"online": func(t *time.Time) bool {
		return t != nil && time.Since(*t) < 2*time.Minute
	},
	"datetime": func(t time.Time) string { return t.UTC().Format("2006-01-02 15:04:05 UTC") },
	// duration of an incident (ongoing when end is nil).
	"duration": func(start time.Time, end *time.Time) string {
		stop := time.Now()
		if end != nil {
			stop = *end
		}
		d := stop.Sub(start).Round(time.Second)
		if d > time.Hour {
			d = d.Round(time.Minute)
		}
		s := d.String()
		if end == nil {
			s += " so far"
		}
		return s
	},
	"date":      func(t time.Time) string { return t.UTC().Format("2006-01-02") },
	"daysUntil": func(t time.Time) int { return int(time.Until(t).Hours() / 24) },
	"bytes": func(n int64) string {
		switch {
		case n < 1024:
			return fmt.Sprintf("%d B", n)
		case n < 1<<20:
			return fmt.Sprintf("%.1f KB", float64(n)/1024)
		default:
			return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
		}
	},
}

func formatMS(v float64) string {
	switch {
	case v <= 0:
		return "–"
	case v < 10:
		return fmt.Sprintf("%.1f ms", v)
	case v < 1000:
		return fmt.Sprintf("%.0f ms", v)
	default:
		return fmt.Sprintf("%.2f s", v/1000)
	}
}

func ago(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < 0:
		return "just now"
	case d < time.Minute:
		return fmt.Sprintf("%ds ago", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
}
