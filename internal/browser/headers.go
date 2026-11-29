package browser

import (
	"context"
	"net/url"
	"strings"

	"github.com/chromedp/cdproto/fetch"
	"github.com/chromedp/chromedp"

	"github.com/niklucky/signal/internal/check"
)

// enableHeaders pauses every request so continueRequest can add the
// check's headers. Network.setExtraHTTPHeaders is not used: it would send
// them (including secrets) to every third party the page loads.
func enableHeaders(tab context.Context) error {
	return chromedp.Run(tab, fetch.Enable().WithPatterns([]*fetch.RequestPattern{{URLPattern: "*", RequestStage: fetch.RequestStageRequest}}))
}

// continueRequest resumes a paused request, adding the configured headers
// only when it goes to the page's own origin. Redirects pause again with
// their new URL, so a redirect to another origin gets no headers.
func continueRequest(tab context.Context, e *fetch.EventRequestPaused, cfg *check.BrowserConfig) {
	cont := fetch.ContinueRequest(e.RequestID)
	if e.Request != nil && sameOrigin(e.Request.URL, cfg.URL) {
		cont = cont.WithHeaders(mergeHeaders(e.Request.Headers, cfg.Headers))
	}
	// Errors mean the page or browser went away; nothing to resume.
	_ = chromedp.Run(tab, cont)
}

// mergeHeaders returns the request's headers with the configured ones
// replacing any of the same name.
func mergeHeaders(have map[string]any, add []check.Header) []*fetch.HeaderEntry {
	out := make([]*fetch.HeaderEntry, 0, len(have)+len(add))
	for name, v := range have {
		replaced := false
		for _, h := range add {
			if strings.EqualFold(h.Name, name) {
				replaced = true
				break
			}
		}
		if s, ok := v.(string); ok && !replaced {
			out = append(out, &fetch.HeaderEntry{Name: name, Value: s})
		}
	}
	for _, h := range add {
		out = append(out, &fetch.HeaderEntry{Name: h.Name, Value: h.Value})
	}
	return out
}

// sameOrigin compares scheme, host and port, with default ports explicit.
func sameOrigin(a, b string) bool {
	ua, err1 := url.Parse(a)
	ub, err2 := url.Parse(b)
	if err1 != nil || err2 != nil {
		return false
	}
	return strings.EqualFold(ua.Scheme, ub.Scheme) && hostPort(a) == hostPort(b)
}
