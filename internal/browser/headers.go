package browser

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"

	"github.com/chromedp/cdproto/fetch"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/chromedp"

	"github.com/niklucky/signal/internal/check"
)

// enableHeaders pauses every request so continueRequest can add the
// check's headers. Network.setExtraHTTPHeaders is not used: it would send
// them (including secrets) to every third party the page loads.
func enableHeaders(tab context.Context) error {
	return chromedp.Run(tab, fetch.Enable().WithPatterns([]*fetch.RequestPattern{{URLPattern: "*", RequestStage: fetch.RequestStageRequest}}))
}

// continueRequest resumes a paused request, with the check's headers if
// add (see collector.mayAddHeaders). Redirects pause again with their new
// URL and are decided again. If Chromium refuses the headers, the request is
// failed at once (never left paused) and onReject is told why.
func continueRequest(tab context.Context, e *fetch.EventRequestPaused, add bool, headers []check.Header, onReject func(error)) {
	if !add {
		// Errors mean the page or browser went away; nothing to resume.
		_ = chromedp.Run(tab, fetch.ContinueRequest(e.RequestID))
		return
	}
	err := chromedp.Run(tab, fetch.ContinueRequest(e.RequestID).WithHeaders(mergeHeaders(e.Request.Headers, headers)))
	if err == nil || tab.Err() != nil {
		return
	}
	if !strings.Contains(strings.ToLower(err.Error()), "header") {
		return // e.g. the request was canceled while paused
	}
	onReject(err)
	_ = chromedp.Run(tab, fetch.FailRequest(e.RequestID, network.ErrorReasonFailed))
}

// canonicalOrigin returns the origin of raw as Chromium serializes it, so
// it compares exactly with the URLs and frame origins Chromium reports
// (ports, IPv6 literals and internationalized hosts are canonicalized by
// the same parser).
func canonicalOrigin(tab context.Context, raw string) (string, error) {
	arg, err := json.Marshal(raw)
	if err != nil {
		return "", err
	}
	var origin string
	if err := chromedp.Run(tab, chromedp.Evaluate("new URL("+string(arg)+").origin", &origin)); err != nil {
		return "", fmt.Errorf("parsing the check URL: %w", err)
	}
	if origin == "" || origin == "null" {
		return "", fmt.Errorf("the check URL has no origin")
	}
	return origin, nil
}

// requestOrigin returns the origin of a URL reported by Chromium. Those
// URLs are already canonical (lowercase ASCII host, no default port), so
// scheme and host serialize the origin exactly like Chromium does.
func requestOrigin(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https" && u.Scheme != "ws" && u.Scheme != "wss") {
		return ""
	}
	return u.Scheme + "://" + u.Host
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
