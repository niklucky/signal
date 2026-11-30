// Package check defines check specifications, results and the runners that
// execute them. It is shared by the server (validation, storage) and the agent
// (execution), so the types here are also the agent wire protocol.
package check

import "time"

// Check types.
const (
	TypeHTTP = "http"
)

// Header is a request header sent with an HTTP check. Secret headers are
// encrypted at rest on the server and masked in the UI; agents receive the
// plaintext value.
type Header struct {
	Name   string `json:"name"`
	Value  string `json:"value"`
	Secret bool   `json:"secret,omitempty"`
}

// Assertion sources.
const (
	SourceStatusCode   = "status_code"
	SourceResponseTime = "response_time"
	SourceHeader       = "header"
	SourceBody         = "body"
	SourceJSON         = "json"
	SourceJSONSchema   = "json_schema"
)

// Assertion operators.
const (
	OpEq          = "eq"
	OpNeq         = "neq"
	OpLt          = "lt"
	OpLte         = "lte"
	OpGt          = "gt"
	OpGte         = "gte"
	OpIn          = "in" // status codes: "200-299,304"
	OpContains    = "contains"
	OpNotContains = "not_contains"
	OpMatches     = "matches" // RE2 regular expression
	OpExists      = "exists"
	OpNotExists   = "not_exists"
	OpValid       = "valid" // json_schema
)

// Assertion is a single condition evaluated against a response.
//
// Path is the header name for SourceHeader and a gjson path
// (https://github.com/tidwall/gjson#path-syntax) for SourceJSON. Value is the
// expected value; for SourceJSONSchema it is the JSON Schema document.
type Assertion struct {
	Source string `json:"source"`
	Path   string `json:"path,omitempty"`
	Op     string `json:"op"`
	Value  string `json:"value,omitempty"`
}

// HTTPConfig configures an HTTP/API check.
type HTTPConfig struct {
	Method          string      `json:"method"`
	URL             string      `json:"url"`
	Headers         []Header    `json:"headers,omitempty"`
	Body            string      `json:"body,omitempty"`
	FollowRedirects bool        `json:"follow_redirects"`
	Assertions      []Assertion `json:"assertions,omitempty"`
}

// Spec is a check as delivered to an agent.
type Spec struct {
	ID              int64          `json:"id"`
	Type            string         `json:"type"`
	IntervalSeconds int            `json:"interval_seconds"`
	TimeoutMS       int            `json:"timeout_ms"`
	HTTP            *HTTPConfig    `json:"http,omitempty"`
	Browser         *BrowserConfig `json:"browser,omitempty"`
	// Revision is the check's version; agents echo it in results so that
	// results of an older version (e.g. a previous URL) are told apart.
	Revision int64 `json:"revision,omitempty"`
}

// Timings are phase durations of a request in milliseconds. Phases that did
// not happen (e.g. DNS for an IP literal, TLS for plain HTTP) are zero.
type Timings struct {
	DNSMS     float64 `json:"dns_ms"`
	ConnectMS float64 `json:"connect_ms"`
	TLSMS     float64 `json:"tls_ms"`
	TTFBMS    float64 `json:"ttfb_ms"`
	TotalMS   float64 `json:"total_ms"`
}

// AssertionResult is the outcome of one assertion.
type AssertionResult struct {
	Assertion
	OK      bool   `json:"ok"`
	Actual  string `json:"actual,omitempty"`
	Message string `json:"message,omitempty"`
}

// Result is the outcome of one check execution, reported by an agent.
type Result struct {
	// RunID uniquely identifies one execution so a batch retried after a
	// lost acknowledgement is not stored twice. Optional for old agents.
	RunID   string `json:"run_id,omitempty"`
	CheckID int64  `json:"check_id"`
	// CheckRevision is the Spec.Revision the run used (0: unknown).
	CheckRevision int64             `json:"check_revision,omitempty"`
	StartedAt     time.Time         `json:"started_at"`
	OK            bool              `json:"ok"`
	Error         string            `json:"error,omitempty"`
	StatusCode    int               `json:"status_code,omitempty"`
	Timings       Timings           `json:"timings"`
	BodySize      int64             `json:"body_size"`
	TLSExpiresAt  *time.Time        `json:"tls_expires_at,omitempty"`
	Assertions    []AssertionResult `json:"assertions,omitempty"`
	Browser       *BrowserResult    `json:"browser,omitempty"`
}
