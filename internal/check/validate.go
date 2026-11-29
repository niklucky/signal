package check

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"golang.org/x/net/http/httpguts"
)

// Limits shared by the server (validation) and agents (enforcement).
const (
	MinIntervalSeconds = 30
	MaxIntervalSeconds = 24 * 60 * 60
	MinTimeoutMS       = 500
	MaxTimeoutMS       = 60_000
	MaxRequestBody     = 64 << 10
	MaxHeaders         = 50
	MaxAssertions      = 50
	MaxSchemaSize      = 64 << 10
	MaxAssertionValue  = 4 << 10
	MaxAssertionPath   = 1 << 10
	MaxHeaderValue     = 8 << 10
)

var allowedMethods = []string{
	http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut,
	http.MethodPatch, http.MethodDelete, http.MethodOptions,
}

// Methods lists supported HTTP methods, for forms.
func Methods() []string { return slices.Clone(allowedMethods) }

// sourceOps lists which operators each source supports.
var sourceOps = map[string][]string{
	SourceStatusCode:   {OpEq, OpNeq, OpIn, OpLt, OpLte, OpGt, OpGte},
	SourceResponseTime: {OpLt, OpLte, OpGt, OpGte},
	SourceHeader:       {OpExists, OpNotExists, OpEq, OpNeq, OpContains, OpNotContains, OpMatches},
	SourceBody:         {OpContains, OpNotContains, OpMatches, OpEq},
	SourceJSON:         {OpExists, OpNotExists, OpEq, OpNeq, OpContains, OpNotContains, OpMatches, OpLt, OpLte, OpGt, OpGte},
	SourceJSONSchema:   {OpValid},
}

// Sources lists assertion sources in display order, for forms.
func Sources() []string {
	return []string{SourceStatusCode, SourceResponseTime, SourceHeader, SourceBody, SourceJSON, SourceJSONSchema}
}

// OpsFor returns the operators valid for an assertion source.
func OpsFor(source string) []string { return slices.Clone(sourceOps[source]) }

// AllOps returns every operator, for forms.
func AllOps() []string {
	return []string{OpEq, OpNeq, OpLt, OpLte, OpGt, OpGte, OpIn, OpContains, OpNotContains, OpMatches, OpExists, OpNotExists, OpValid}
}

// ValidationError collects user-facing problems with a check definition.
type ValidationError struct{ Problems []string }

func (e *ValidationError) Error() string { return strings.Join(e.Problems, "; ") }

// Validate checks a spec for problems a user can fix.
func (s *Spec) Validate() error {
	var p []string
	minInterval := MinIntervalSeconds
	switch s.Type {
	case TypeHTTP:
		if s.HTTP == nil {
			p = append(p, "missing HTTP configuration")
		} else {
			p = append(p, s.HTTP.problems()...)
		}
	case TypeBrowser:
		minInterval = MinBrowserIntervalSeconds
		if s.Browser == nil {
			p = append(p, "missing browser configuration")
		} else {
			p = append(p, s.Browser.problems()...)
		}
	default:
		p = append(p, fmt.Sprintf("unsupported check type %q", s.Type))
	}
	if s.IntervalSeconds < minInterval || s.IntervalSeconds > MaxIntervalSeconds {
		p = append(p, fmt.Sprintf("interval must be between %d and %d seconds", minInterval, MaxIntervalSeconds))
	}
	if s.TimeoutMS < MinTimeoutMS || s.TimeoutMS > MaxTimeoutMS {
		p = append(p, fmt.Sprintf("timeout must be between %d and %d ms", MinTimeoutMS, MaxTimeoutMS))
	}
	if len(p) > 0 {
		return &ValidationError{Problems: p}
	}
	return nil
}

// ValidateForSave applies Validate plus limits that only apply when a check
// is created or edited. Agents use Validate alone, so tightening these limits
// later never stops already-saved checks from running. Headers and
// assertions identical to ones in previous (the saved spec, may be nil)
// are exempt, so unrelated edits to an older check still save. Secret header
// values are not measured here: they are encrypted at this point, and the
// caller checks the plaintext length before encrypting.
func (s *Spec) ValidateForSave(previous *Spec) error {
	err := s.Validate()
	var p []string
	var ve *ValidationError
	if errors.As(err, &ve) {
		p = ve.Problems
	} else if err != nil {
		return err
	}
	var prev Spec
	if previous != nil {
		prev = *previous
	}
	var headers, prevHeaders []Header
	var assertions, prevAssertions []Assertion
	if prev.HTTP != nil {
		prevHeaders, prevAssertions = prev.HTTP.Headers, prev.HTTP.Assertions
	} else if prev.Browser != nil {
		prevHeaders, prevAssertions = prev.Browser.Headers, prev.Browser.Assertions
	}
	if s.HTTP != nil {
		headers, assertions = s.HTTP.Headers, s.HTTP.Assertions
	} else if s.Browser != nil {
		headers, assertions = s.Browser.Headers, s.Browser.Assertions
	}
	for _, h := range headers {
		if h.Secret || slices.Contains(prevHeaders, h) {
			continue
		}
		if len(h.Value) > MaxHeaderValue {
			p = append(p, fmt.Sprintf("value of header %s exceeds %d bytes", h.Name, MaxHeaderValue))
		}
	}
	for i, a := range assertions {
		if slices.Contains(prevAssertions, a) {
			continue
		}
		if a.Source != SourceJSONSchema && len(a.Value) > MaxAssertionValue {
			p = append(p, fmt.Sprintf("assertion %d: value exceeds %d bytes", i+1, MaxAssertionValue))
		}
		if len(a.Path) > MaxAssertionPath {
			p = append(p, fmt.Sprintf("assertion %d: path exceeds %d bytes", i+1, MaxAssertionPath))
		}
	}
	if len(p) > 0 {
		return &ValidationError{Problems: p}
	}
	return nil
}

func (c *HTTPConfig) problems() []string {
	var p []string
	if !slices.Contains(allowedMethods, c.Method) {
		p = append(p, fmt.Sprintf("unsupported method %q", c.Method))
	}
	if err := validateURL(c.URL); err != nil {
		p = append(p, err.Error())
	}
	if len(c.Body) > MaxRequestBody {
		p = append(p, fmt.Sprintf("request body exceeds %d bytes", MaxRequestBody))
	}
	if len(c.Headers) > MaxHeaders {
		p = append(p, fmt.Sprintf("at most %d headers are allowed", MaxHeaders))
	}
	p = append(p, headerProblems(c.Headers)...)
	if len(c.Assertions) > MaxAssertions {
		p = append(p, fmt.Sprintf("at most %d assertions are allowed", MaxAssertions))
	}
	for i, a := range c.Assertions {
		if err := validateAssertion(a); err != nil {
			p = append(p, fmt.Sprintf("assertion %d: %v", i+1, err))
		}
	}
	return p
}

func headerProblems(headers []Header) []string {
	var p []string
	for _, h := range headers {
		if !httpguts.ValidHeaderFieldName(h.Name) {
			p = append(p, fmt.Sprintf("invalid header name %q", h.Name))
		}
		if !httpguts.ValidHeaderFieldValue(h.Value) {
			p = append(p, fmt.Sprintf("invalid value for header %q", h.Name))
		}
		if strings.EqualFold(h.Name, "Host") || strings.EqualFold(h.Name, "Content-Length") {
			p = append(p, fmt.Sprintf("header %q cannot be set", h.Name))
		}
	}
	return p
}

func validateURL(raw string) error {
	if raw == "" {
		return errors.New("URL is required")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid URL: %v", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return errors.New("URL must start with http:// or https://")
	}
	if u.Hostname() == "" {
		return errors.New("URL must include a host")
	}
	if u.User != nil {
		return errors.New("credentials in the URL are not allowed; use an Authorization header marked secret")
	}
	return nil
}

func validateAssertion(a Assertion) error {
	ops, ok := sourceOps[a.Source]
	if !ok {
		return fmt.Errorf("unknown source %q", a.Source)
	}
	if !slices.Contains(ops, a.Op) {
		return fmt.Errorf("operator %q is not supported for %s", a.Op, a.Source)
	}
	switch a.Source {
	case SourceHeader:
		if !httpguts.ValidHeaderFieldName(a.Path) {
			return fmt.Errorf("invalid header name %q", a.Path)
		}
	case SourceJSON:
		if a.Path == "" {
			return errors.New("JSON path is required")
		}
	case SourceJSONSchema:
		if len(a.Value) > MaxSchemaSize {
			return fmt.Errorf("schema exceeds %d bytes", MaxSchemaSize)
		}
		if !isJSON(a.Value) {
			return errors.New("schema is not valid JSON")
		}
		if _, err := compileSchema(a.Value); err != nil {
			return fmt.Errorf("invalid schema: %v", err)
		}
		return nil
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
	}
	return nil
}
