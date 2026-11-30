package check

import (
	"strings"
	"testing"
)

func bspec(assertions ...Assertion) *Spec {
	return &Spec{ID: 1, Type: TypeBrowser, IntervalSeconds: 60, TimeoutMS: 30000,
		Browser: &BrowserConfig{URL: "https://shop.example.com/", Assertions: assertions}}
}

func TestValidateBrowser(t *testing.T) {
	ok := bspec(
		Assertion{Source: SourcePage, Op: OpNotBlank},
		Assertion{Source: SourceSelector, Path: "#cart .total", Op: OpMatches, Value: `\d+`},
		Assertion{Source: SourceFailedRequests, Path: `^https://shop\.example\.com/`, Op: OpEq, Value: "0"},
		Assertion{Source: SourceLCP, Op: OpLt, Value: "2500"},
		Assertion{Source: SourceStatusCode, Op: OpIn, Value: "200-299"},
	)
	ok.Browser.WaitUntil = WaitNetworkIdle
	if err := ok.Validate(); err != nil {
		t.Fatalf("valid spec rejected: %v", err)
	}
	bad := []*Spec{
		bspec(Assertion{Source: SourceJSON, Path: "x", Op: OpExists}),             // HTTP-only source
		bspec(Assertion{Source: SourceSelector, Op: OpExists}),                    // selector required
		bspec(Assertion{Source: SourceJSErrors, Path: "(", Op: OpEq, Value: "0"}), // bad filter
		bspec(Assertion{Source: SourceJSErrors, Op: OpEq, Value: "none"}),         // not a count
		bspec(Assertion{Source: SourceCLS, Op: OpContains, Value: "1"}),           // op not allowed
		bspec(Assertion{Source: SourceTitle, Op: OpMatches, Value: "("}),          // bad regex
		bspec(Assertion{Source: SourceSelector, Path: strings.Repeat("a", MaxSelector+1), Op: OpExists}),
	}
	for i, s := range bad {
		if err := s.Validate(); err == nil {
			t.Errorf("case %d: expected validation error", i)
		}
	}
	s := bspec()
	s.IntervalSeconds = 30
	if err := s.Validate(); err == nil || !strings.Contains(err.Error(), "between 60") {
		t.Errorf("30 s browser interval: %v", err)
	}
	for _, name := range []string{"Set-Cookie", "Keep-Alive", "Proxy-Authorization", "Sec-Fetch-Site"} {
		s = bspec()
		s.Browser.Headers = []Header{{Name: name, Value: "x"}}
		if err := s.Validate(); err == nil {
			t.Errorf("header %s accepted on a browser check", name)
		}
	}
	s = bspec()
	s.Browser.WaitUntil = "domcontentloaded"
	if err := s.Validate(); err == nil {
		t.Error("unknown wait condition accepted")
	}
	s = bspec()
	s.Browser.URL = "file:///etc/passwd"
	if err := s.Validate(); err == nil {
		t.Error("file URL accepted")
	}
	s = bspec()
	s.Browser = nil
	if err := s.Validate(); err == nil {
		t.Error("browser spec without config accepted")
	}
	// HTTP sources stay HTTP-only.
	if err := spec("https://example.com", Assertion{Source: SourceTitle, Op: OpEq, Value: "x"}).Validate(); err == nil {
		t.Error("browser source accepted on an HTTP check")
	}
}

func TestEvaluateBrowser(t *testing.T) {
	lcp := 3100.0
	st := &PageState{
		StatusCode: 200, TotalMS: 1800,
		Result: &BrowserResult{Title: "Shop – Home", FinalURL: "https://shop.example.com/en/", LCPMS: &lcp,
			TextLength: 120, JSErrorCount: 2, FailedRequestCount: 3},
		Text: "Welcome to the shop. Free shipping.",
		Counts: map[string]int{
			CountKey(SourceJSErrors, `shop\.example\.com`):                 1,
			CountKey(SourceFailedRequests, `^https://shop\.example\.com/`): 1,
		},
		Selectors: map[string]SelectorMatch{
			".price": {Found: true, Text: "42 EUR"},
			"#gone":  {},
			"a[":     {Error: "invalid CSS selector"},
		},
	}
	cases := []struct {
		a  Assertion
		ok bool
	}{
		{Assertion{Source: SourceTitle, Op: OpContains, Value: "Shop"}, true},
		{Assertion{Source: SourceText, Op: OpContains, Value: "Free shipping"}, true},
		{Assertion{Source: SourceText, Op: OpNotContains, Value: "Error"}, true},
		{Assertion{Source: SourceFinalURL, Op: OpMatches, Value: `/en/$`}, true},
		{Assertion{Source: SourceSelector, Path: ".price", Op: OpEq, Value: "42 EUR"}, true},
		{Assertion{Source: SourceSelector, Path: "#gone", Op: OpNotExists}, true},
		{Assertion{Source: SourceSelector, Path: "#gone", Op: OpNeq, Value: "x"}, false}, // missing fails value checks
		{Assertion{Source: SourceSelector, Path: "a[", Op: OpExists}, false},
		{Assertion{Source: SourcePage, Op: OpNotBlank}, true},
		{Assertion{Source: SourceJSErrors, Op: OpEq, Value: "0"}, false},
		{Assertion{Source: SourceJSErrors, Path: `shop\.example\.com`, Op: OpEq, Value: "1"}, true},
		{Assertion{Source: SourceFailedRequests, Path: `^https://shop\.example\.com/`, Op: OpLte, Value: "1"}, true},
		{Assertion{Source: SourceFailedRequests, Op: OpLt, Value: "3"}, false},
		{Assertion{Source: SourceLCP, Op: OpLt, Value: "2500"}, false},
		{Assertion{Source: SourceFCP, Op: OpLt, Value: "2500"}, false}, // not reported
		{Assertion{Source: SourceResponseTime, Op: OpLt, Value: "2000"}, true},
	}
	for i, c := range cases {
		ok, res := EvaluateBrowser([]Assertion{c.a}, st)
		if ok != c.ok {
			t.Errorf("case %d (%s %s %s %s): ok=%v, want %v: %+v", i, c.a.Source, c.a.Path, c.a.Op, c.a.Value, ok, c.ok, res)
		}
		if len(res) != 2 || res[0].Source != SourceStatusCode {
			t.Errorf("case %d: implicit status assertion missing: %+v", i, res)
		}
	}
	if ok, res := EvaluateBrowser([]Assertion{{Source: SourceJSErrors, Path: "unknown", Op: OpEq, Value: "0"}}, st); ok || res[1].Message != "filter was not evaluated" {
		t.Errorf("unevaluated filter: %+v", res)
	}
	_, res := EvaluateBrowser([]Assertion{{Source: SourceFCP, Op: OpLt, Value: "1"}}, st)
	if res[1].Message != "fcp was not reported by the browser" {
		t.Errorf("message = %q", res[1].Message)
	}
	_, res = EvaluateBrowser([]Assertion{{Source: SourceText, Op: OpContains, Value: "nope"}}, st)
	if res[1].Actual != "" || !strings.Contains(res[1].Message, "page text") {
		t.Errorf("text failure should not echo the page: %+v", res[1])
	}

	st.StatusCode = 503
	if ok, _ := EvaluateBrowser(nil, st); ok {
		t.Error("503 passed without a status assertion")
	}
	if ok, _ := EvaluateBrowser([]Assertion{{Source: SourceStatusCode, Op: OpEq, Value: "503"}}, st); !ok {
		t.Error("explicit status assertion ignored")
	}
	st.Result.Blank = true
	if ok, _ := EvaluateBrowser([]Assertion{{Source: SourceStatusCode, Op: OpEq, Value: "503"}, {Source: SourcePage, Op: OpNotBlank}}, st); ok {
		t.Error("blank page passed")
	}
}

func TestValidateForSaveBrowser(t *testing.T) {
	long := Assertion{Source: SourceText, Op: OpContains, Value: strings.Repeat("x", MaxAssertionValue+1)}
	s := bspec(long)
	if err := s.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := s.ValidateForSave(nil); err == nil {
		t.Error("oversized assertion value accepted on save")
	}
	if err := s.ValidateForSave(s); err != nil {
		t.Errorf("unchanged oversized assertion rejected: %v", err)
	}
}
