package check

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// TypeBrowser checks load a page in headless Chromium on the agent.
const TypeBrowser = "browser"

// CapabilityBrowser is advertised by agents that can run browser checks.
const CapabilityBrowser = "browser"

// Browser check limits.
const (
	MinBrowserIntervalSeconds = 60
	MaxSelector               = 1 << 10
	// MaxPageMessages caps the JS errors, console errors and failed requests
	// an agent reports per run (the counts stay exact).
	MaxPageMessages = 20
	// MaxScreenshot bounds a failure screenshot (JPEG).
	MaxScreenshot = 300 << 10
	// MaxRequestLog bounds the request log kept with a failed run.
	MaxRequestLog = 300
)

// Wait conditions: when a page counts as loaded.
const (
	WaitLoad        = "load"        // the load event fired
	WaitNetworkIdle = "networkidle" // load, then no requests for 500 ms
)

// Browser assertion sources.
const (
	SourceTitle          = "title"
	SourceText           = "text"     // visible text of the page
	SourceSelector       = "selector" // Path is a CSS selector; compares the element's text
	SourceFinalURL       = "final_url"
	SourcePage           = "page" // OpNotBlank
	SourceJSErrors       = "js_errors"
	SourceConsoleErrors  = "console_errors"
	SourceFailedRequests = "failed_requests"
	SourceLCP            = "lcp" // Largest Contentful Paint, ms
	SourceFCP            = "fcp" // First Contentful Paint, ms
	SourceCLS            = "cls" // Cumulative Layout Shift, unitless
)

// OpNotBlank passes when the page shows text or visible media.
const OpNotBlank = "not_blank"

// BrowserConfig configures a browser check.
type BrowserConfig struct {
	URL string `json:"url"`
	// WaitUntil is WaitLoad (default) or WaitNetworkIdle.
	WaitUntil string `json:"wait_until,omitempty"`
	// WaitForSelector, if set, must become visible before the page counts
	// as loaded.
	WaitForSelector string      `json:"wait_for_selector,omitempty"`
	Assertions      []Assertion `json:"assertions,omitempty"`
	// Headers are sent only with requests to the page's own origin
	// (scheme, host and port of URL), never to third parties.
	Headers []Header `json:"headers,omitempty"`
}

// PageMessage is a JavaScript error or console error seen on the page.
type PageMessage struct {
	Text string `json:"text"`
	URL  string `json:"url,omitempty"`
}

// FailedRequest is a request that failed or got an HTTP error status.
type FailedRequest struct {
	URL    string `json:"url"`
	Method string `json:"method,omitempty"`
	Type   string `json:"type,omitempty"` // Document, Script, XHR, Fetch, Image, ...
	Status int    `json:"status,omitempty"`
	Error  string `json:"error,omitempty"`
}

// RequestEntry is one request in the log kept with a failed run.
type RequestEntry struct {
	URL        string  `json:"url"`
	Method     string  `json:"method,omitempty"`
	Type       string  `json:"type,omitempty"`
	Status     int     `json:"status,omitempty"`
	StartMS    float64 `json:"start_ms"`              // since navigation start
	DurationMS float64 `json:"duration_ms,omitempty"` // 0 if it never finished
	Bytes      int64   `json:"bytes,omitempty"`
	Error      string  `json:"error,omitempty"`
}

// BrowserResult holds what a browser check observed. Timings of the main
// document are in Result.Timings; TotalMS is the time until the page counted
// as loaded.
type BrowserResult struct {
	FinalURL           string  `json:"final_url,omitempty"`
	Title              string  `json:"title,omitempty"`
	DOMContentLoadedMS float64 `json:"dom_content_loaded_ms"`
	LoadMS             float64 `json:"load_ms"`
	// Web Vitals; nil when the browser did not report them.
	FCPMS *float64 `json:"fcp_ms,omitempty"`
	LCPMS *float64 `json:"lcp_ms,omitempty"`
	CLS   *float64 `json:"cls,omitempty"`

	Requests      int   `json:"requests"`
	TransferBytes int64 `json:"transfer_bytes"`
	TextLength    int   `json:"text_length"`
	Blank         bool  `json:"blank"`

	JSErrorCount       int             `json:"js_error_count"`
	JSErrors           []PageMessage   `json:"js_errors,omitempty"`
	ConsoleErrorCount  int             `json:"console_error_count"`
	ConsoleErrors      []PageMessage   `json:"console_errors,omitempty"`
	FailedRequestCount int             `json:"failed_request_count"`
	FailedRequests     []FailedRequest `json:"failed_requests,omitempty"`

	// Kept only for failed runs: a JPEG of the viewport and the requests
	// the page made.
	Screenshot []byte         `json:"screenshot,omitempty"`
	RequestLog []RequestEntry `json:"request_log,omitempty"`
}

// browserRefusesHeader reports headers Chromium does not let a check set
// (connection-level and proxy headers, and the browser's own Sec-*).
func browserRefusesHeader(name string) bool {
	n := strings.ToLower(name)
	switch n {
	case "connection", "content-length", "host", "keep-alive", "te", "trailer",
		"transfer-encoding", "upgrade", "cookie2", "expect", "via", "set-cookie":
		return true
	}
	return strings.HasPrefix(n, "proxy-") || strings.HasPrefix(n, "sec-")
}

// browserSourceOps lists which operators each browser source supports.
var browserSourceOps = map[string][]string{
	SourceStatusCode:     {OpEq, OpNeq, OpIn, OpLt, OpLte, OpGt, OpGte},
	SourceResponseTime:   {OpLt, OpLte, OpGt, OpGte},
	SourceTitle:          {OpEq, OpNeq, OpContains, OpNotContains, OpMatches},
	SourceText:           {OpContains, OpNotContains, OpMatches},
	SourceSelector:       {OpExists, OpNotExists, OpEq, OpNeq, OpContains, OpNotContains, OpMatches},
	SourceFinalURL:       {OpEq, OpNeq, OpContains, OpNotContains, OpMatches},
	SourcePage:           {OpNotBlank},
	SourceJSErrors:       {OpEq, OpLt, OpLte, OpGt, OpGte},
	SourceConsoleErrors:  {OpEq, OpLt, OpLte, OpGt, OpGte},
	SourceFailedRequests: {OpEq, OpLt, OpLte, OpGt, OpGte},
	SourceLCP:            {OpLt, OpLte, OpGt, OpGte},
	SourceFCP:            {OpLt, OpLte, OpGt, OpGte},
	SourceCLS:            {OpLt, OpLte, OpGt, OpGte},
}

// BrowserSources lists browser assertion sources in display order, for forms.
func BrowserSources() []string {
	return []string{SourceStatusCode, SourceResponseTime, SourcePage, SourceTitle, SourceText, SourceSelector,
		SourceFinalURL, SourceJSErrors, SourceConsoleErrors, SourceFailedRequests, SourceLCP, SourceFCP, SourceCLS}
}

// BrowserOpsFor returns the operators valid for a browser assertion source.
func BrowserOpsFor(source string) []string { return slices.Clone(browserSourceOps[source]) }

// CountKey identifies the count of a source's messages matching filter.
func CountKey(source, filter string) string { return source + "\n" + filter }

// IsCountSource reports whether a source counts page messages; their Path
// is an optional regular expression selecting which messages count (it
// matches a message's text or its URL).
func IsCountSource(source string) bool { return countSource(source) }

func countSource(source string) bool {
	return source == SourceJSErrors || source == SourceConsoleErrors || source == SourceFailedRequests
}

// WaitConditions lists wait conditions, for forms.
func WaitConditions() []string { return []string{WaitLoad, WaitNetworkIdle} }

func (c *BrowserConfig) problems() []string {
	var p []string
	if err := validateURL(c.URL); err != nil {
		p = append(p, err.Error())
	}
	if c.WaitUntil != "" && !slices.Contains(WaitConditions(), c.WaitUntil) {
		p = append(p, fmt.Sprintf("unsupported wait condition %q", c.WaitUntil))
	}
	if len(c.Headers) > MaxHeaders {
		p = append(p, fmt.Sprintf("at most %d headers are allowed", MaxHeaders))
	}
	p = append(p, headerProblems(c.Headers)...)
	for _, h := range c.Headers {
		if browserRefusesHeader(h.Name) {
			p = append(p, fmt.Sprintf("header %q cannot be set in a browser check", h.Name))
		}
	}
	if len(c.WaitForSelector) > MaxSelector {
		p = append(p, fmt.Sprintf("wait-for selector exceeds %d bytes", MaxSelector))
	}
	if len(c.Assertions) > MaxAssertions {
		p = append(p, fmt.Sprintf("at most %d assertions are allowed", MaxAssertions))
	}
	for i, a := range c.Assertions {
		if err := validateBrowserAssertion(a); err != nil {
			p = append(p, fmt.Sprintf("assertion %d: %v", i+1, err))
		}
	}
	return p
}

func validateBrowserAssertion(a Assertion) error {
	ops, ok := browserSourceOps[a.Source]
	if !ok {
		return fmt.Errorf("unknown source %q", a.Source)
	}
	if !slices.Contains(ops, a.Op) {
		return fmt.Errorf("operator %q is not supported for %s", a.Op, a.Source)
	}
	switch {
	case a.Source == SourceSelector:
		if strings.TrimSpace(a.Path) == "" {
			return errors.New("CSS selector is required")
		}
		if len(a.Path) > MaxSelector {
			return fmt.Errorf("selector exceeds %d bytes", MaxSelector)
		}
	case countSource(a.Source):
		if a.Path != "" {
			if _, err := regexp.Compile(a.Path); err != nil {
				return fmt.Errorf("invalid filter regular expression: %v", err)
			}
		}
	}
	switch a.Op {
	case OpMatches:
		if _, err := regexp.Compile(a.Value); err != nil {
			return fmt.Errorf("invalid regular expression: %v", err)
		}
	case OpIn:
		if _, err := parseCodeRanges(a.Value); err != nil {
			return err
		}
	case OpLt, OpLte, OpGt, OpGte:
		if _, err := compare(a.Source, a.Op, "0", true, a.Value, true); err != nil {
			return err
		}
	case OpEq:
		if countSource(a.Source) {
			if _, err := strconv.Atoi(strings.TrimSpace(a.Value)); err != nil {
				return fmt.Errorf("expected value %q is not a whole number", a.Value)
			}
		}
	}
	return nil
}

// SelectorMatch is what the page reported for one CSS selector.
type SelectorMatch struct {
	Found bool
	Text  string
	Error string // e.g. an invalid selector
}

// PageState is what browser assertions are evaluated against. The agent's
// browser runner fills it in.
type PageState struct {
	StatusCode int
	TotalMS    float64
	Result     *BrowserResult
	Text       string // visible text, possibly cut short
	// Counts of messages matching each filter used by an assertion, by
	// CountKey; counted as events arrived, so they are exact.
	Counts    map[string]int
	Selectors map[string]SelectorMatch
}

// EvaluateBrowser evaluates browser assertions. Without an explicit status
// assertion, a main document status below 400 is required.
func EvaluateBrowser(assertions []Assertion, st *PageState) (bool, []AssertionResult) {
	if !slices.ContainsFunc(assertions, func(a Assertion) bool { return a.Source == SourceStatusCode }) {
		assertions = append([]Assertion{{Source: SourceStatusCode, Op: OpIn, Value: "100-399"}}, assertions...)
	}
	ok := true
	out := make([]AssertionResult, 0, len(assertions))
	for _, a := range assertions {
		ar := evaluateBrowser(a, st)
		ok = ok && ar.OK
		out = append(out, ar)
	}
	return ok, out
}

func evaluateBrowser(a Assertion, st *PageState) (res AssertionResult) {
	res = AssertionResult{Assertion: a}
	res.Value = truncate(res.Value, maxActualLen)
	res.Path = truncate(res.Path, maxActualLen)
	defer func() { res.Message = truncate(res.Message, maxMessageLen) }()

	if a.Op == OpNotBlank {
		res.Actual = "text " + strconv.Itoa(st.Result.TextLength) + " chars"
		res.OK = !st.Result.Blank
		if !res.OK {
			res.Message = "page is blank"
		}
		return res
	}
	actual, present, numeric, err := extractBrowser(a, st)
	if err != nil {
		res.Message = err.Error()
		return res
	}
	res.Actual = truncate(actual, maxActualLen)
	ok, err := compare(a.Source, a.Op, actual, present, a.Value, numeric)
	if err != nil {
		res.Message = err.Error()
		return res
	}
	res.OK = ok
	if !ok {
		switch {
		case a.Source == SourceText:
			res.Actual = ""
			res.Message = fmt.Sprintf("page text does not satisfy %s %q", a.Op, truncate(a.Value, 80))
		case !present && (a.Source == SourceLCP || a.Source == SourceFCP || a.Source == SourceCLS):
			res.Message = a.Source + " was not reported by the browser"
		default:
			res.Message = describeFailure(a, actual, present)
		}
	}
	return res
}

func extractBrowser(a Assertion, st *PageState) (actual string, present, numeric bool, err error) {
	r := st.Result
	num := func(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }
	opt := func(v *float64) (string, bool, bool, error) {
		if v == nil {
			return "", false, true, nil
		}
		return num(*v), true, true, nil
	}
	switch a.Source {
	case SourceStatusCode:
		return strconv.Itoa(st.StatusCode), true, true, nil
	case SourceResponseTime:
		return strconv.FormatFloat(st.TotalMS, 'f', 1, 64), true, true, nil
	case SourceTitle:
		return r.Title, true, false, nil
	case SourceText:
		return st.Text, true, false, nil
	case SourceFinalURL:
		return r.FinalURL, true, false, nil
	case SourceSelector:
		m, ok := st.Selectors[a.Path]
		if !ok {
			return "", false, false, errors.New("selector was not evaluated")
		}
		if m.Error != "" {
			return "", false, false, errors.New(m.Error)
		}
		return m.Text, m.Found, false, nil
	case SourceLCP:
		return opt(r.LCPMS)
	case SourceFCP:
		return opt(r.FCPMS)
	case SourceCLS:
		return opt(r.CLS)
	case SourceJSErrors:
		return countOf(a, r.JSErrorCount, st)
	case SourceConsoleErrors:
		return countOf(a, r.ConsoleErrorCount, st)
	case SourceFailedRequests:
		return countOf(a, r.FailedRequestCount, st)
	}
	return "", false, false, fmt.Errorf("unknown assertion source %q", a.Source)
}

// countOf returns the total for an unfiltered assertion, or the exact count
// of messages matching its filter.
func countOf(a Assertion, total int, st *PageState) (string, bool, bool, error) {
	if a.Path == "" {
		return strconv.Itoa(total), true, true, nil
	}
	n, ok := st.Counts[CountKey(a.Source, a.Path)]
	if !ok {
		return "", false, false, errors.New("filter was not evaluated")
	}
	return strconv.Itoa(n), true, true, nil
}
