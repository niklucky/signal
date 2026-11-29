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
	"assertionRow": func(a check.Assertion) assertionRowData {
		return assertionRowData{A: a, Sources: check.Sources(), Ops: check.OpsFor(a.Source)}
	},
	"ms":   formatMS,
	"join": strings.Join,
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
	"datetime":  func(t time.Time) string { return t.UTC().Format("2006-01-02 15:04:05 UTC") },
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
