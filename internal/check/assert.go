package check

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/tidwall/gjson"
)

// response is what assertions are evaluated against.
type response struct {
	statusCode int
	header     http.Header
	body       []byte
	totalMS    float64
}

// Bounds on what assertion results echo back, keeping each result small.
const (
	maxActualLen  = 200
	maxMessageLen = 1000
)

func evaluate(a Assertion, r *response) (res AssertionResult) {
	res = AssertionResult{Assertion: a}
	// Keep results small: schemas are dropped, other values truncated.
	if a.Source == SourceJSONSchema {
		res.Value = ""
	}
	res.Value = truncate(res.Value, maxActualLen)
	res.Path = truncate(res.Path, maxActualLen)
	// Named result so the deferred cap applies to every return path.
	defer func() { res.Message = truncate(res.Message, maxMessageLen) }()
	actual, present, err := extract(a, r)
	if err != nil {
		res.Message = err.Error()
		return res
	}
	res.Actual = truncate(actual, maxActualLen)

	if a.Source == SourceJSONSchema {
		if err := validateSchema(a.Value, r.body); err != nil {
			res.Message = truncate(err.Error(), 1000)
			return res
		}
		res.OK = true
		return res
	}

	ok, err := compare(a.Source, a.Op, actual, present, a.Value, isNumeric(a, r))
	if err != nil {
		res.Message = err.Error()
		return res
	}
	res.OK = ok
	if !ok {
		res.Message = describeFailure(a, actual, present)
	}
	return res
}

// extract returns the actual value an assertion looks at and whether it exists.
func extract(a Assertion, r *response) (actual string, present bool, err error) {
	switch a.Source {
	case SourceStatusCode:
		return strconv.Itoa(r.statusCode), true, nil
	case SourceResponseTime:
		return strconv.FormatFloat(r.totalMS, 'f', 1, 64), true, nil
	case SourceHeader:
		vals, ok := r.header[http.CanonicalHeaderKey(a.Path)]
		return strings.Join(vals, ", "), ok, nil
	case SourceBody:
		return string(r.body), true, nil
	case SourceJSON:
		if !gjson.ValidBytes(r.body) {
			return "", false, errors.New("response body is not valid JSON")
		}
		v := gjson.GetBytes(r.body, a.Path)
		if !v.Exists() {
			return "", false, nil
		}
		if v.Type == gjson.String {
			return v.Str, true, nil
		}
		return v.Raw, true, nil
	case SourceJSONSchema:
		return "", true, nil
	}
	return "", false, fmt.Errorf("unknown assertion source %q", a.Source)
}

// isNumeric reports whether eq/neq should compare as numbers: always for
// status code and response time, and for JSON only when the value is a JSON
// number. Text sources compare exactly, so "00123" != "123".
func isNumeric(a Assertion, r *response) bool {
	switch a.Source {
	case SourceStatusCode, SourceResponseTime:
		return true
	case SourceJSON:
		return gjson.GetBytes(r.body, a.Path).Type == gjson.Number
	}
	return false
}

func compare(source, op, actual string, present bool, expected string, numeric bool) (bool, error) {
	switch op {
	case OpExists:
		return present, nil
	case OpNotExists:
		return !present, nil
	}
	if !present {
		// Any value comparison against a missing value fails, including
		// negative ones like neq: "assert x != 5" implies x exists.
		return false, nil
	}
	switch op {
	case OpEq, OpNeq:
		eq := actual == expected
		if !eq && numeric {
			// 1 == 1.0 for numeric sources and JSON numbers.
			if a, err1 := strconv.ParseFloat(actual, 64); err1 == nil {
				if e, err2 := strconv.ParseFloat(expected, 64); err2 == nil {
					eq = a == e
				}
			}
		}
		return eq == (op == OpEq), nil
	case OpLt, OpLte, OpGt, OpGte:
		a, err := strconv.ParseFloat(strings.TrimSpace(actual), 64)
		if err != nil {
			return false, fmt.Errorf("actual value %q is not a number", truncate(actual, 40))
		}
		e, err := strconv.ParseFloat(strings.TrimSpace(expected), 64)
		if err != nil {
			return false, fmt.Errorf("expected value %q is not a number", expected)
		}
		switch op {
		case OpLt:
			return a < e, nil
		case OpLte:
			return a <= e, nil
		case OpGt:
			return a > e, nil
		default:
			return a >= e, nil
		}
	case OpIn:
		code, err := strconv.Atoi(actual)
		if err != nil {
			return false, fmt.Errorf("actual value %q is not an integer", actual)
		}
		ranges, err := parseCodeRanges(expected)
		if err != nil {
			return false, err
		}
		for _, rg := range ranges {
			if code >= rg[0] && code <= rg[1] {
				return true, nil
			}
		}
		return false, nil
	case OpContains:
		return strings.Contains(actual, expected), nil
	case OpNotContains:
		return !strings.Contains(actual, expected), nil
	case OpMatches:
		re, err := regexp.Compile(expected)
		if err != nil {
			return false, fmt.Errorf("invalid regular expression: %v", err)
		}
		return re.MatchString(actual), nil
	}
	return false, fmt.Errorf("operator %q is not supported for %s", op, source)
}

// parseCodeRanges parses "200-299,304" into inclusive ranges.
func parseCodeRanges(s string) ([][2]int, error) {
	var out [][2]int
	for part := range strings.SplitSeq(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		lo, hi, isRange := strings.Cut(part, "-")
		a, err := strconv.Atoi(strings.TrimSpace(lo))
		if err != nil {
			return nil, fmt.Errorf("invalid status code %q", part)
		}
		b := a
		if isRange {
			if b, err = strconv.Atoi(strings.TrimSpace(hi)); err != nil {
				return nil, fmt.Errorf("invalid status code range %q", part)
			}
		}
		if a > b {
			return nil, fmt.Errorf("invalid status code range %q", part)
		}
		out = append(out, [2]int{a, b})
	}
	if len(out) == 0 {
		return nil, errors.New("empty status code list")
	}
	return out, nil
}

func describeFailure(a Assertion, actual string, present bool) string {
	subject := a.Source
	if a.Path != "" {
		subject += " " + truncate(a.Path, 80)
	}
	switch {
	case a.Op == OpExists:
		return subject + " is missing"
	case a.Op == OpNotExists:
		return subject + " is present"
	case !present:
		return subject + " is missing"
	case a.Source == SourceBody:
		return fmt.Sprintf("body does not satisfy %s %q", a.Op, truncate(a.Value, 80))
	}
	return fmt.Sprintf("%s = %q, expected %s %q", subject, truncate(actual, 80), a.Op, truncate(a.Value, 80))
}

// denyLoader stops JSON Schema $refs from fetching URLs or reading local files
// on the agent host.
type denyLoader struct{}

func (denyLoader) Load(url string) (any, error) {
	return nil, fmt.Errorf("external schema references are not allowed: %s", url)
}

func compileSchema(schema string) (*jsonschema.Schema, error) {
	doc, err := jsonschema.UnmarshalJSON(strings.NewReader(schema))
	if err != nil {
		return nil, fmt.Errorf("schema is not valid JSON: %w", err)
	}
	c := jsonschema.NewCompiler()
	c.UseLoader(denyLoader{})
	const loc = "inline://schema.json"
	if err := c.AddResource(loc, doc); err != nil {
		return nil, err
	}
	return c.Compile(loc)
}

func validateSchema(schema string, body []byte) error {
	sch, err := compileSchema(schema)
	if err != nil {
		return fmt.Errorf("invalid schema: %w", err)
	}
	inst, err := jsonschema.UnmarshalJSON(bytes.NewReader(body))
	if err != nil {
		return errors.New("response body is not valid JSON")
	}
	return sch.Validate(inst)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	// Avoid cutting a UTF-8 sequence in half.
	for n > 0 && n < len(s) && !utf8Start(s[n]) {
		n--
	}
	return s[:n] + "…"
}

func utf8Start(b byte) bool { return b&0xC0 != 0x80 }

// isJSON is used by validation to give an early error for schemas.
func isJSON(s string) bool { return json.Valid([]byte(s)) }
