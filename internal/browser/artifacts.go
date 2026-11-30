package browser

import (
	"context"
	"time"

	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/chromedp"

	"github.com/niklucky/signal/internal/check"
)

// artifactTimeout bounds taking the screenshot of a failed run.
var artifactTimeout = 3 * time.Second

// requestLog records the requests of a run in the order they started.
// Callers hold the collector's lock.
type requestLog struct {
	start   time.Time
	entries []check.RequestEntry
	index   map[network.RequestID]int
	began   map[network.RequestID]time.Time
}

func (l *requestLog) begin(id network.RequestID, r *network.Request, typ network.ResourceType) {
	if l.index == nil {
		l.index, l.began = map[network.RequestID]int{}, map[network.RequestID]time.Time{}
	}
	now := time.Now()
	if i, ok := l.index[id]; ok {
		// A redirect reuses the request ID: finish the previous hop.
		l.entries[i].DurationMS = round(ms(now.Sub(l.began[id])))
		delete(l.index, id)
	}
	if len(l.entries) >= check.MaxRequestLog || r == nil {
		return
	}
	var since float64
	if !l.start.IsZero() {
		since = round(ms(now.Sub(l.start)))
	}
	l.index[id] = len(l.entries)
	l.began[id] = now
	l.entries = append(l.entries, check.RequestEntry{URL: clipURL(r.URL), Method: clip(r.Method, 16), Type: clip(string(typ), 32), StartMS: since})
}

func (l *requestLog) response(id network.RequestID, status int64) {
	if i, ok := l.index[id]; ok {
		l.entries[i].Status = int(status)
	}
}

func (l *requestLog) finish(id network.RequestID, bytes int64, errText string) {
	i, ok := l.index[id]
	if !ok {
		return
	}
	e := &l.entries[i]
	e.DurationMS = round(ms(time.Since(l.began[id])))
	e.Bytes, e.Error = bytes, clipText(errText)
	delete(l.index, id)
}

// attachArtifacts adds a screenshot and the request log to a failed run.
func (r *Runner) attachArtifacts(tab context.Context, col *collector, res *check.Result) {
	if res.Browser == nil {
		res.Browser = &check.BrowserResult{}
	}
	col.mu.Lock()
	res.Browser.RequestLog = append([]check.RequestEntry(nil), col.log.entries...)
	col.mu.Unlock()

	ctx, cancel := context.WithTimeout(tab, artifactTimeout)
	defer cancel()
	for _, quality := range []int64{60, 30} {
		var shot []byte
		err := chromedp.Run(ctx, chromedp.ActionFunc(func(ctx context.Context) error {
			var err error
			shot, err = page.CaptureScreenshot().WithFormat(page.CaptureScreenshotFormatJpeg).WithQuality(quality).Do(ctx)
			return err
		}))
		if err != nil {
			return // no page to show (e.g. the browser is gone)
		}
		if len(shot) <= check.MaxScreenshot {
			res.Browser.Screenshot = shot
			return
		}
	}
}
