package browser

import (
	"context"
	"net/url"
	"strings"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/fetch"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/chromedp"
	"golang.org/x/net/idna"

	"github.com/niklucky/signal/internal/check"
)

// enableHeaders pauses every request so continueRequest can add the
// check's headers. Network.setExtraHTTPHeaders is not used: it would send
// them (including secrets) to every third party the page loads.
func enableHeaders(tab context.Context) error {
	return chromedp.Run(tab, fetch.Enable().WithPatterns([]*fetch.RequestPattern{{URLPattern: "*", RequestStage: fetch.RequestStageRequest}}))
}

// continueRequest resumes a paused request, adding the configured headers
// only when it goes to the page's own origin and was made by it:
//
//   - a navigation (a document request) to the own origin, as browsers send
//     cookies: whoever started it cannot read the result;
//   - any other request only from a frame whose current document is of the
//     own origin. A page of another origin (e.g. after the check's page
//     navigated away) could otherwise fetch the own origin with the secret
//     headers attached and, with permissive CORS, read the response.
//
// Redirects pause again with their new URL, so a redirect to another origin
// gets no headers. If Chromium refuses the headers, the request is failed at
// once (never left paused) and onReject is told why.
func continueRequest(tab context.Context, e *fetch.EventRequestPaused, cfg *check.BrowserConfig,
	frameOrigin func(cdp.FrameID) (string, bool), onReject func(error)) {
	if !mayAddHeaders(e, cfg, frameOrigin) {
		// Errors mean the page or browser went away; nothing to resume.
		_ = chromedp.Run(tab, fetch.ContinueRequest(e.RequestID))
		return
	}
	err := chromedp.Run(tab, fetch.ContinueRequest(e.RequestID).WithHeaders(mergeHeaders(e.Request.Headers, cfg.Headers)))
	if err == nil || tab.Err() != nil {
		return
	}
	if !strings.Contains(strings.ToLower(err.Error()), "header") {
		return // e.g. the request was canceled while paused
	}
	onReject(err)
	_ = chromedp.Run(tab, fetch.FailRequest(e.RequestID, network.ErrorReasonFailed))
}

func mayAddHeaders(e *fetch.EventRequestPaused, cfg *check.BrowserConfig, frameOrigin func(cdp.FrameID) (string, bool)) bool {
	if e.Request == nil || !sameOrigin(e.Request.URL, cfg.URL) {
		return false
	}
	if e.ResourceType == network.ResourceTypeDocument {
		return true
	}
	own, ok1 := browserOrigin(cfg.URL)
	have, ok2 := frameOrigin(e.FrameID)
	return ok1 && ok2 && have == own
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

// sameOrigin compares URLs the way the browser does: scheme, host and port
// (default ports explicit). Hosts compare case-insensitively but otherwise
// exactly, so "example.com." is a different origin from "example.com".
func sameOrigin(a, b string) bool {
	oa, ok1 := browserOrigin(a)
	ob, ok2 := browserOrigin(b)
	return ok1 && ok2 && oa == ob
}

func browserOrigin(raw string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "", false
	}
	scheme := asciiLower(u.Scheme)
	port := u.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443", "ws": "80", "wss": "443"}[scheme]
	}
	host, ok := asciiHost(u.Hostname())
	if !ok {
		return "", false
	}
	return scheme + "://" + host + ":" + port, true
}

// asciiHost converts a host to the ASCII (punycode) form the browser uses
// and lowercases ASCII letters only. Unicode case folding is not used: it
// can map distinct hosts to the same string (e.g. "İ" and "i"). A host
// that cannot be converted matches nothing.
func asciiHost(h string) (string, bool) {
	for i := 0; i < len(h); i++ {
		if h[i] >= 0x80 {
			a, err := idna.Lookup.ToASCII(h)
			if err != nil {
				return "", false
			}
			h = a
			break
		}
	}
	return asciiLower(h), true
}

func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + ('a' - 'A')
		}
	}
	return string(b)
}
