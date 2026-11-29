// Package browser runs browser checks in headless Chromium on the agent.
//
// Each run starts a fresh browser with a throwaway profile, so runs share
// no cookies, cache or service workers, and a crash affects one run only.
// All browser traffic goes through a per-run proxy that applies the agent's
// private-address guard (see proxy.go).
package browser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os/exec"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/chromedp/cdproto/browser"
	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/log"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/page"
	cdpruntime "github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/chromedp"

	"github.com/niklucky/signal/internal/check"
)

// Options configure the runner.
type Options struct {
	// ExecPath is the Chromium/Chrome binary.
	ExecPath string
	// NoSandbox disables Chromium's sandbox. Needed when running as root or
	// in containers without user namespaces; avoid it on shared agents.
	NoSandbox bool
	// AllowPrivate permits targets on non-public networks.
	AllowPrivate bool
}

// Runner executes browser checks.
type Runner struct {
	opts Options
}

// Tunables (variables so tests can shorten them).
var (
	launchTimeout = 20 * time.Second
	// collectTimeout bounds reading the page state after it loaded.
	collectTimeout = 5 * time.Second
	// idleQuiet is how long the network must be quiet for WaitNetworkIdle.
	idleQuiet = 500 * time.Millisecond
)

const (
	maxText    = 256 << 10 // visible text kept for text assertions
	maxMsgText = 500
	maxURLLen  = 500
	viewportW  = 1366
	viewportH  = 768
)

// New returns a runner.
func New(opts Options) *Runner { return &Runner{opts: opts} }

// Find returns the browser binary to use: path if given, otherwise the first
// Chromium or Chrome found on the system.
func Find(path string) (string, error) {
	if path != "" {
		return exec.LookPath(path)
	}
	candidates := []string{"chromium", "chromium-browser", "google-chrome", "google-chrome-stable", "chrome", "headless-shell", "headless_shell"}
	if runtime.GOOS == "darwin" {
		candidates = append(candidates,
			"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
			"/Applications/Chromium.app/Contents/MacOS/Chromium")
	}
	for _, c := range candidates {
		if p, err := exec.LookPath(c); err == nil {
			return p, nil
		}
	}
	return "", errors.New("no Chromium or Chrome binary found")
}

// SelfTest starts the browser once and loads a blank page, so an agent only
// advertises browser checks when the browser actually works here.
func (r *Runner) SelfTest(ctx context.Context) error {
	p, err := newProxy(r.opts.AllowPrivate, 10*time.Second)
	if err != nil {
		return err
	}
	defer p.close()
	ctx, cancel := context.WithTimeout(ctx, launchTimeout+10*time.Second)
	defer cancel()
	allocCtx, cancelAlloc := chromedp.NewExecAllocator(ctx, r.allocatorOptions(p.addr())...)
	defer cancelAlloc()
	tab, cancelTab := chromedp.NewContext(allocCtx)
	defer cancelTab()
	var two int
	if err := chromedp.Run(tab, chromedp.Navigate("about:blank"), chromedp.Evaluate("1+1", &two)); err != nil {
		return err
	}
	if two != 2 {
		return errors.New("browser returned an unexpected result")
	}
	return nil
}

func (r *Runner) allocatorOptions(proxyAddr string) []chromedp.ExecAllocatorOption {
	opts := append(chromedp.DefaultExecAllocatorOptions[:],
		chromedp.ExecPath(r.opts.ExecPath),
		chromedp.WindowSize(viewportW, viewportH),
		// Every request goes through the guarded proxy. "<-loopback>"
		// removes Chromium's implicit loopback bypass, so localhost is
		// proxied (and refused) too.
		chromedp.Flag("proxy-server", "http://"+proxyAddr),
		chromedp.Flag("proxy-bypass-list", "<-loopback>"),
		// Chromium never resolves names itself: anything that would bypass
		// the proxy fails instead of reaching the agent's network.
		chromedp.Flag("host-resolver-rules", "MAP * ~NOTFOUND , EXCLUDE 127.0.0.1"),
		// WebRTC may only use proxied UDP, i.e. none: no direct UDP to
		// private addresses.
		chromedp.Flag("force-webrtc-ip-handling-policy", "disable_non_proxied_udp"),
		chromedp.Flag("webrtc-ip-handling-policy", "disable_non_proxied_udp"),
		chromedp.Flag("disable-quic", true),
		chromedp.Flag("disable-component-update", true),
		chromedp.Flag("no-pings", true),
		// chromedp's defaults allow popups; a page could open endless
		// windows that nothing here watches.
		chromedp.Flag("disable-popup-blocking", false),
		// Always explicit: without it chromedp silently adds --no-sandbox
		// when the agent runs as root.
		chromedp.Flag("no-sandbox", r.opts.NoSandbox),
	)
	return opts
}

// maxTracked bounds the per-request bookkeeping of a run; a page making
// more requests than this is not tracked further.
const maxTracked = 10_000

// reqInfo is what the collector keeps about a request until it ends.
type reqInfo struct {
	url, method string
}

// countFilter counts page messages matching an assertion's filter, exactly,
// as events arrive (the kept messages are only a sample).
type countFilter struct {
	key    string
	source string
	re     *regexp.Regexp
	n      int
}

// collector gathers page events during a run.
type collector struct {
	mu           sync.Mutex
	mainFrame    cdp.FrameID
	inflight     map[network.RequestID]network.ResourceType
	frameDocs    map[cdp.FrameID]network.RequestID // subframe documents in flight
	lastActivity time.Time
	requests     int
	transfer     int64
	reqs         map[network.RequestID]reqInfo
	failedSeen   map[network.RequestID]bool
	filters      []*countFilter

	jsErrors      []check.PageMessage
	jsCount       int
	consoleErrors []check.PageMessage
	consoleCount  int
	failed        []check.FailedRequest
	failedCount   int

	// The latest main-frame document: client-side navigations replace it.
	docStatus int
	docURL    string
}

func newCollector(assertions []check.Assertion) *collector {
	c := &collector{
		inflight:     map[network.RequestID]network.ResourceType{},
		frameDocs:    map[cdp.FrameID]network.RequestID{},
		reqs:         map[network.RequestID]reqInfo{},
		failedSeen:   map[network.RequestID]bool{},
		lastActivity: time.Now(),
	}
	seen := map[string]bool{}
	for _, a := range assertions {
		key := check.CountKey(a.Source, a.Path)
		if a.Path == "" || seen[key] || !check.IsCountSource(a.Source) {
			continue
		}
		if re, err := regexp.Compile(a.Path); err == nil {
			seen[key] = true
			c.filters = append(c.filters, &countFilter{key: key, source: a.Source, re: re})
		}
	}
	return c
}

func (c *collector) setMainFrame(id cdp.FrameID) {
	c.mu.Lock()
	c.mainFrame = id
	c.mu.Unlock()
}

// count records a message for the filters of source: a filter matches when
// its expression matches any of the given texts (message text or URL).
func (c *collector) count(source string, texts ...string) {
	for _, f := range c.filters {
		if f.source != source {
			continue
		}
		for _, t := range texts {
			if t != "" && f.re.MatchString(t) {
				f.n++
				break
			}
		}
	}
}

func (c *collector) addFailed(id network.RequestID, f check.FailedRequest) {
	if c.failedSeen[id] {
		return // e.g. a 404 whose body then failed to load
	}
	if len(c.failedSeen) < maxTracked {
		c.failedSeen[id] = true
	}
	c.failedCount++
	c.count(check.SourceFailedRequests, f.URL)
	if len(c.failed) < check.MaxPageMessages {
		c.failed = append(c.failed, f)
	}
}

func (c *collector) addMessage(list *[]check.PageMessage, count *int, source string, m check.PageMessage) {
	*count++
	c.count(source, m.Text, m.URL)
	if len(*list) < check.MaxPageMessages {
		*list = append(*list, m)
	}
}

// done forgets a request that ended.
func (c *collector) done(id network.RequestID) {
	delete(c.inflight, id)
	delete(c.reqs, id)
	delete(c.failedSeen, id)
}

func (c *collector) handle(ev any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch e := ev.(type) {
	case *network.EventRequestWillBeSent:
		c.lastActivity = time.Now()
		c.requests++
		if len(c.inflight) < maxTracked {
			c.inflight[e.RequestID] = e.Type
		}
		if e.Request != nil && len(c.reqs) < maxTracked {
			c.reqs[e.RequestID] = reqInfo{url: clipURL(e.Request.URL), method: clip(e.Request.Method, 16)}
		}
		if e.Type == network.ResourceTypeDocument && e.FrameID != c.mainFrame && len(c.frameDocs) < maxTracked {
			c.frameDocs[e.FrameID] = e.RequestID
		}
	case *network.EventResponseReceived:
		c.lastActivity = time.Now()
		if e.Type == network.ResourceTypeDocument && e.FrameID == c.mainFrame && e.Response != nil {
			// Main-frame documents count as loaded by the load event (or a
			// later navigation); their status and URL describe the page.
			delete(c.inflight, e.RequestID)
			c.docStatus, c.docURL = int(e.Response.Status), e.Response.URL
		}
		if e.Response != nil && e.Response.Status >= 400 && !isFavicon(e.Type, e.Response.URL) {
			f := check.FailedRequest{URL: clipURL(e.Response.URL), Type: string(e.Type), Status: int(e.Response.Status)}
			if r, ok := c.reqs[e.RequestID]; ok {
				f.Method = r.method
			}
			c.addFailed(e.RequestID, f)
		}
	case *network.EventLoadingFinished:
		c.lastActivity = time.Now()
		c.transfer += int64(e.EncodedDataLength)
		c.done(e.RequestID)
	case *network.EventLoadingFailed:
		c.lastActivity = time.Now()
		r, known := c.reqs[e.RequestID]
		if !e.Canceled && !(known && isFavicon(e.Type, r.url)) {
			// Canceled: aborted by the page or by navigation, not a failure.
			c.addFailed(e.RequestID, check.FailedRequest{URL: r.url, Method: r.method, Type: string(e.Type), Error: e.ErrorText})
		}
		c.done(e.RequestID)
	case *page.EventFrameStoppedLoading:
		// A subframe's document may never report LoadingFinished to this
		// session; the frame finishing (or going away) ends it.
		c.frameDone(e.FrameID)
	case *page.EventFrameDetached:
		c.frameDone(e.FrameID)
	case *cdpruntime.EventExceptionThrown:
		if d := e.ExceptionDetails; d != nil {
			text := d.Text
			if d.Exception != nil && d.Exception.Description != "" {
				text = d.Exception.Description
			}
			c.addMessage(&c.jsErrors, &c.jsCount, check.SourceJSErrors, check.PageMessage{Text: clipText(firstLine(text)), URL: clipURL(d.URL)})
		} else {
			c.jsCount++
		}
	case *cdpruntime.EventConsoleAPICalled:
		if e.Type != cdpruntime.APITypeError && e.Type != cdpruntime.APITypeAssert {
			break
		}
		m := check.PageMessage{Text: clipText(consoleText(e.Args))}
		if e.StackTrace != nil && len(e.StackTrace.CallFrames) > 0 {
			m.URL = clipURL(e.StackTrace.CallFrames[0].URL)
		}
		c.addMessage(&c.consoleErrors, &c.consoleCount, check.SourceConsoleErrors, m)
	case *log.EventEntryAdded:
		// Network errors are already failed requests; violations and
		// interventions are noise.
		if e.Entry == nil || e.Entry.Level != log.LevelError || e.Entry.Source == log.SourceNetwork {
			break
		}
		c.addMessage(&c.consoleErrors, &c.consoleCount, check.SourceConsoleErrors, check.PageMessage{Text: clipText(e.Entry.Text), URL: clipURL(e.Entry.URL)})
	}
}

func (c *collector) frameDone(id cdp.FrameID) {
	if rid, ok := c.frameDocs[id]; ok {
		c.lastActivity = time.Now()
		delete(c.inflight, rid)
		delete(c.frameDocs, id)
	}
}

// document returns the latest main-frame document's status and URL.
func (c *collector) document() (int, string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.docStatus, c.docURL
}

// isFavicon reports the browser's own favicon request, which pages do not
// control and which commonly 404s.
func isFavicon(t network.ResourceType, raw string) bool {
	if t != network.ResourceTypeOther {
		return false
	}
	u, err := url.Parse(raw)
	return err == nil && u.Path == "/favicon.ico"
}

// idle reports whether no request (other than long-lived streams) has been
// in flight for idleQuiet.
func (c *collector) idle() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, t := range c.inflight {
		if t != network.ResourceTypeEventSource && t != network.ResourceTypeWebSocket {
			return false
		}
	}
	return time.Since(c.lastActivity) >= idleQuiet
}

// pageState is what the page reports at the end of a run.
type pageState struct {
	Title      string  `json:"title"`
	URL        string  `json:"url"`
	Text       string  `json:"text"`
	TextLength int     `json:"textLength"`
	Media      int     `json:"media"`
	TTFB       float64 `json:"ttfb"`
	DCL        float64 `json:"dcl"`
	Load       float64 `json:"load"`
	TLSStart   float64 `json:"tlsStart"`
	ConnectEnd float64 `json:"connectEnd"`
	FCP        *float64
	LCP        *float64
	CLS        *float64
	Selectors  []struct {
		Found bool   `json:"found"`
		Text  string `json:"text"`
		Error string `json:"error"`
	} `json:"selectors"`
}

// stateScript reads the page state. It runs in an isolated world, so the
// page's scripts can neither see it nor tamper with the globals it uses.
const stateScript = `async (selectors, maxText) => {
  const out = {title: '', url: location.href, text: '', textLength: 0, media: 0,
    ttfb: 0, dcl: 0, load: 0, tlsStart: 0, connectEnd: 0, FCP: null, LCP: null, CLS: null, selectors: []};
  try { out.title = document.title || ''; } catch (e) {}
  try {
    const t = document.body ? (document.body.innerText || '').trim() : '';
    out.textLength = t.length;
    out.text = t.slice(0, maxText);
    for (const el of document.querySelectorAll('img,svg,canvas,video,iframe,object,embed,input,button')) {
      const r = el.getBoundingClientRect();
      if (r.width > 1 && r.height > 1 && ++out.media >= 10) break;
    }
  } catch (e) {}
  try {
    const n = performance.getEntriesByType('navigation')[0];
    if (n) {
      out.ttfb = n.responseStart; out.dcl = n.domContentLoadedEventEnd; out.load = n.loadEventEnd;
      out.tlsStart = n.secureConnectionStart; out.connectEnd = n.connectEnd;
    }
    const fcp = performance.getEntriesByName('first-contentful-paint')[0];
    if (fcp) out.FCP = fcp.startTime;
  } catch (e) {}
  const buffered = (type) => new Promise((resolve) => {
    const seen = [];
    try {
      const po = new PerformanceObserver((list) => seen.push(...list.getEntries()));
      po.observe({type, buffered: true});
      setTimeout(() => { seen.push(...po.takeRecords()); po.disconnect(); resolve(seen); }, 50);
    } catch (e) { resolve(null); }
  });
  const [lcp, shifts] = await Promise.all([buffered('largest-contentful-paint'), buffered('layout-shift')]);
  if (lcp && lcp.length) { const l = lcp[lcp.length - 1]; out.LCP = l.renderTime || l.loadTime || l.startTime; }
  if (shifts) {
    // CLS: the largest session window (gaps under 1 s, at most 5 s long).
    let max = 0, cur = 0, first = 0, prev = 0;
    for (const s of shifts) {
      if (s.hadRecentInput) continue;
      if (cur && (s.startTime - prev < 1000) && (s.startTime - first < 5000)) { cur += s.value; }
      else { cur = s.value; first = s.startTime; }
      prev = s.startTime;
      max = Math.max(max, cur);
    }
    out.CLS = max;
  }
  for (const sel of selectors) {
    try {
      const el = document.querySelector(sel);
      out.selectors.push(el ? {found: true, text: (el.innerText ?? el.textContent ?? '').trim().slice(0, 4096), error: ''}
                            : {found: false, text: '', error: ''});
    } catch (e) { out.selectors.push({found: false, text: '', error: 'invalid CSS selector'}); }
  }
  return out;
}`

// Run executes a browser check. Like check.Run it reports problems in
// Result.Error and never panics on bad input.
//
// Status, timings and page state all describe the final main-frame
// document: when the page navigates on its own (a client-side redirect),
// the later document counts.
func (r *Runner) Run(ctx context.Context, s *check.Spec) check.Result {
	res := check.Result{CheckID: s.ID, StartedAt: time.Now().UTC()}
	cfg := s.Browser
	if s.Type != check.TypeBrowser || cfg == nil {
		res.Error = fmt.Sprintf("unsupported check type %q", s.Type)
		return res
	}
	timeout := time.Duration(s.TimeoutMS) * time.Millisecond
	p, err := newProxy(r.opts.AllowPrivate, timeout)
	if err != nil {
		res.Error = "starting browser proxy: " + err.Error()
		return res
	}
	defer p.close()

	runCtx, cancelRun := context.WithTimeout(ctx, launchTimeout+timeout+collectTimeout)
	defer cancelRun()
	allocCtx, cancelAlloc := chromedp.NewExecAllocator(runCtx, r.allocatorOptions(p.addr())...)
	defer cancelAlloc()
	col := newCollector(cfg.Assertions)
	tab, cancelTab := chromedp.NewContext(allocCtx)
	defer cancelTab()

	// Start the browser; the launch has its own budget so a slow start
	// does not eat into the page's timeout.
	launched := make(chan error, 1)
	go func() {
		launched <- chromedp.Run(tab,
			browser.SetDownloadBehavior(browser.SetDownloadBehaviorBehaviorDeny),
			chromedp.ActionFunc(func(ctx context.Context) error {
				tree, err := page.GetFrameTree().Do(ctx)
				if err == nil {
					col.setMainFrame(tree.Frame.ID)
				}
				return err
			}))
	}()
	select {
	case err = <-launched:
	case <-time.After(launchTimeout):
		err = errors.New("timed out")
	}
	if err != nil {
		res.StartedAt = time.Now().UTC()
		res.Error = "browser failed to start: " + err.Error()
		return res
	}
	chromedp.ListenTarget(tab, func(ev any) {
		if _, ok := ev.(*page.EventJavascriptDialogOpening); ok {
			// alert()/confirm() would block the page; dismiss them.
			go chromedp.Run(tab, page.HandleJavaScriptDialog(false))
			return
		}
		col.handle(ev)
	})

	br := &check.BrowserResult{}
	res.Browser = br
	filled := false
	defer func() {
		if !filled {
			col.fill(br)
		}
	}()
	// blocked reports whether the page (or a redirect of it) went to a
	// refused address. Don't reveal the resolved address in the error (see
	// check.describeError).
	blocked := func(navErr error, urls ...string) bool {
		for _, u := range urls {
			if u != "" && p.wasBlocked(hostOf(u)) {
				return true
			}
		}
		// With HTTPS the browser does not say which redirect target the
		// refused tunnel was for.
		return navErr != nil && strings.Contains(navErr.Error(), "ERR_TUNNEL_CONNECTION_FAILED") && p.anyBlocked()
	}
	setBlocked := func() check.Result {
		res.StatusCode = 0
		res.Error = "blocked: " + check.ErrPrivateTarget.Error()
		return res
	}

	navCtx, cancelNav := context.WithTimeout(tab, timeout)
	defer cancelNav()
	res.StartedAt = time.Now().UTC()
	start := time.Now()
	resp, navErr := chromedp.RunResponse(navCtx, chromedp.Navigate(cfg.URL))
	firstURL := cfg.URL
	if resp != nil {
		firstURL = resp.URL
	}
	// Check before waiting: a refused plain-HTTP target loads the proxy's
	// error page, which must not be waited on or reported as the page.
	if blocked(navErr, firstURL) {
		res.Timings.TotalMS = ms(time.Since(start))
		return setBlocked()
	}
	if navErr == nil {
		navErr = r.waitLoaded(navCtx, cfg, col)
	}
	res.Timings.TotalMS = ms(time.Since(start))

	status, docURL := col.document()
	if docURL == "" && resp != nil {
		status, docURL = int(resp.Status), resp.URL
	}
	res.StatusCode = status
	if blocked(navErr, docURL) {
		return setBlocked()
	}
	if navErr != nil {
		res.Error = describeNavError(navErr, navCtx, timeout)
		return res
	}
	if t, ok := p.timing(hostPort(docURL)); ok {
		res.Timings.DNSMS, res.Timings.ConnectMS = ms(t.dns), ms(t.connect)
	}

	selectors := selectorsOf(cfg.Assertions)
	collectCtx, cancelCollect := context.WithTimeout(tab, collectTimeout)
	defer cancelCollect()
	st, err := readState(collectCtx, selectors)
	if err != nil {
		res.Error = "reading page state: " + err.Error()
		return res
	}
	if blocked(nil, st.URL) {
		return setBlocked()
	}
	br.FinalURL, br.Title = clipURL(st.URL), clipText(st.Title)
	br.DOMContentLoadedMS, br.LoadMS = round(st.DCL), round(st.Load)
	br.FCPMS, br.LCPMS, br.CLS = roundPtr(st.FCP), roundPtr(st.LCP), st.CLS
	br.TextLength = st.TextLength
	br.Blank = st.TextLength == 0 && st.Media == 0
	res.Timings.TTFBMS = round(st.TTFB)
	if st.TLSStart > 0 && st.ConnectEnd > st.TLSStart {
		res.Timings.TLSMS = round(st.ConnectEnd - st.TLSStart)
	}

	// One snapshot of the events: the stored result and the assertions
	// see the same counts even if the page keeps going.
	counts := col.fill(br)
	filled = true
	ps := &check.PageState{
		StatusCode: res.StatusCode, TotalMS: res.Timings.TotalMS, Result: br, Text: st.Text,
		Counts: counts, Selectors: map[string]check.SelectorMatch{},
	}
	for i, sel := range selectors {
		if i < len(st.Selectors) {
			m := st.Selectors[i]
			ps.Selectors[sel] = check.SelectorMatch{Found: m.Found, Text: m.Text, Error: m.Error}
		}
	}
	res.OK, res.Assertions = check.EvaluateBrowser(cfg.Assertions, ps)
	if !res.OK {
		for _, ar := range res.Assertions {
			if !ar.OK {
				res.Error = "assertion failed: " + ar.Message
				break
			}
		}
	}
	return res
}

// waitLoaded applies the configured wait conditions after the load event.
func (r *Runner) waitLoaded(ctx context.Context, cfg *check.BrowserConfig, col *collector) error {
	if cfg.WaitForSelector != "" {
		if err := chromedp.Run(ctx, chromedp.WaitVisible(cfg.WaitForSelector, chromedp.ByQuery)); err != nil {
			if ctx.Err() != nil {
				return fmt.Errorf("waiting for selector %q: %w", cfg.WaitForSelector, ctx.Err())
			}
			return fmt.Errorf("waiting for selector %q: %v", cfg.WaitForSelector, err)
		}
	}
	if cfg.WaitUntil == check.WaitNetworkIdle {
		t := time.NewTicker(50 * time.Millisecond)
		defer t.Stop()
		for !col.idle() {
			select {
			case <-ctx.Done():
				return fmt.Errorf("waiting for network idle: %w", ctx.Err())
			case <-t.C:
			}
		}
	}
	return nil
}

// fill copies counts and the first few messages into the result, and
// returns the filtered counts (by check.CountKey) at the same moment.
func (c *collector) fill(br *check.BrowserResult) map[string]int {
	c.mu.Lock()
	defer c.mu.Unlock()
	br.Requests, br.TransferBytes = c.requests, c.transfer
	br.JSErrorCount, br.ConsoleErrorCount, br.FailedRequestCount = c.jsCount, c.consoleCount, c.failedCount
	br.JSErrors = head(c.jsErrors, check.MaxPageMessages)
	br.ConsoleErrors = head(c.consoleErrors, check.MaxPageMessages)
	br.FailedRequests = head(c.failed, check.MaxPageMessages)
	counts := make(map[string]int, len(c.filters))
	for _, f := range c.filters {
		counts[f.key] = f.n
	}
	return counts
}

func head[T any](s []T, n int) []T {
	if len(s) > n {
		s = s[:n]
	}
	return append([]T(nil), s...)
}

// readState evaluates stateScript in an isolated world of the main frame.
func readState(ctx context.Context, selectors []string) (*pageState, error) {
	args, err := json.Marshal([]any{selectors, maxText})
	if err != nil {
		return nil, err
	}
	expr := "(" + stateScript + ")(..." + string(args) + ")"
	var st pageState
	err = chromedp.Run(ctx, chromedp.ActionFunc(func(ctx context.Context) error {
		tree, err := page.GetFrameTree().Do(ctx)
		if err != nil {
			return err
		}
		world, err := page.CreateIsolatedWorld(tree.Frame.ID).WithWorldName("signal").Do(ctx)
		if err != nil {
			return err
		}
		obj, exc, err := cdpruntime.Evaluate(expr).WithContextID(world).
			WithAwaitPromise(true).WithReturnByValue(true).Do(ctx)
		if err != nil {
			return err
		}
		if exc != nil {
			return fmt.Errorf("script error: %s", exc.Text)
		}
		return json.Unmarshal(obj.Value, &st)
	}))
	if err != nil {
		return nil, err
	}
	return &st, nil
}

// selectorsOf returns the distinct CSS selectors used by assertions.
func selectorsOf(assertions []check.Assertion) []string {
	out := []string{}
	seen := map[string]bool{}
	for _, a := range assertions {
		if a.Source == check.SourceSelector && !seen[a.Path] {
			seen[a.Path] = true
			out = append(out, a.Path)
		}
	}
	return out
}

func describeNavError(err error, ctx context.Context, timeout time.Duration) string {
	msg := err.Error()
	if ctx.Err() != nil && (errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded)) {
		if strings.HasPrefix(msg, "waiting for") {
			what, _, _ := strings.Cut(msg, ":")
			return fmt.Sprintf("timeout after %s %s", timeout, what)
		}
		return fmt.Sprintf("timeout after %s", timeout)
	}
	msg = strings.TrimPrefix(msg, "page load error ")
	if strings.Contains(msg, "ERR_TUNNEL_CONNECTION_FAILED") || strings.Contains(msg, "ERR_PROXY_CONNECTION_FAILED") {
		return "connection failed: " + msg
	}
	return msg
}

func consoleText(args []*cdpruntime.RemoteObject) string {
	var parts []string
	for _, a := range args {
		switch {
		case a == nil:
		case len(a.Value) > 0:
			var s string
			if json.Unmarshal(a.Value, &s) == nil {
				parts = append(parts, s)
			} else {
				parts = append(parts, string(a.Value))
			}
		case a.Description != "":
			parts = append(parts, firstLine(a.Description))
		default:
			parts = append(parts, string(a.Type))
		}
	}
	return strings.Join(parts, " ")
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}

func clipText(s string) string { return clip(s, maxMsgText) }
func clipURL(s string) string  { return clip(s, maxURLLen) }

func clip(s string, n int) string {
	s = strings.ToValidUTF8(s, "�")
	if len(s) > n {
		s = strings.ToValidUTF8(s[:n], "")
	}
	return s
}

func hostOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
}

func hostPort(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	port := u.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443"}[u.Scheme]
	}
	return net.JoinHostPort(strings.ToLower(strings.TrimSuffix(u.Hostname(), ".")), port)
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

func round(v float64) float64 { return float64(int64(v*1000+0.5)) / 1000 }

func roundPtr(v *float64) *float64 {
	if v == nil {
		return nil
	}
	r := round(*v)
	return &r
}
