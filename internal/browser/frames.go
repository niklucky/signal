package browser

import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"

	"github.com/chromedp/cdproto"
	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/target"
	"github.com/chromedp/chromedp"
	jsonv2 "github.com/go-json-experiment/json"
)

// frames follows the page's out-of-process iframes. Site isolation stays
// on, so a cross-site iframe runs in its own renderer and reports to its own
// DevTools session; without following it, its requests, errors and loading
// state would be invisible to the run.
//
// Child targets are auto-attached paused (waitForDebuggerOnStart) over
// non-flat sessions: their messages arrive as Target.receivedMessageFromTarget
// events on the parent session, and commands go back with
// Target.sendMessageToTarget. That lets the runner enable the domains it
// listens to before a frame starts, so no early event is missed, without
// chromedp having to manage the child sessions. A frame that cannot be
// followed stays paused: network idle then times out instead of passing
// while the frame is unobserved.
type frames struct {
	tab    context.Context
	handle func(ev any)
	nextID atomic.Int64
	// out queues raw commands for the tab session. Listeners run on
	// chromedp's event loop and must not wait for a command's response, so
	// a single worker sends them, in order.
	out chan string

	mu       sync.Mutex
	sessions map[target.SessionID][]target.SessionID // session -> path from the tab
}

// maxFrames bounds how many child frames a run follows.
const maxFrames = 256

func newFrames(tab context.Context, handle func(ev any)) *frames {
	return &frames{tab: tab, handle: handle, out: make(chan string, 1024), sessions: map[target.SessionID][]target.SessionID{}}
}

// start listens on the tab and makes its child frames wait for us.
func (f *frames) start() error {
	go f.sender()
	chromedp.ListenTarget(f.tab, func(ev any) { f.dispatch(nil, ev) })
	return chromedp.Run(f.tab, target.SetAutoAttach(true, true).WithFlatten(false))
}

// dispatch handles an event from the tab (path nil) or from the child
// session at path.
func (f *frames) dispatch(path []target.SessionID, ev any) {
	switch e := ev.(type) {
	case *page.EventJavascriptDialogOpening:
		// alert()/confirm() would block the frame; dismiss them.
		if path == nil {
			go chromedp.Run(f.tab, page.HandleJavaScriptDialog(false))
		} else {
			f.send(path, "Page.handleJavaScriptDialog", map[string]any{"accept": false})
		}
	case *target.EventAttachedToTarget:
		if e.TargetInfo != nil && e.TargetInfo.Type == "iframe" {
			f.follow(append(append([]target.SessionID(nil), path...), e.SessionID))
		} else {
			// Not followed (e.g. workers): let it run unobserved.
			f.send(append(append([]target.SessionID(nil), path...), e.SessionID), "Runtime.runIfWaitingForDebugger", nil)
		}
	case *target.EventDetachedFromTarget:
		f.mu.Lock()
		delete(f.sessions, e.SessionID)
		f.mu.Unlock()
	case *target.EventReceivedMessageFromTarget:
		f.mu.Lock()
		child, ok := f.sessions[e.SessionID]
		f.mu.Unlock()
		if ok {
			f.receive(child, e.Message)
		}
	default:
		f.handle(ev)
	}
}

// follow enables the domains the collector listens to on a new child frame,
// asks for its own children paused too, then lets it run.
func (f *frames) follow(path []target.SessionID) {
	f.mu.Lock()
	if len(f.sessions) >= maxFrames {
		f.mu.Unlock()
		return // left paused: the run fails rather than miss the frame
	}
	f.sessions[path[len(path)-1]] = path
	f.mu.Unlock()
	f.send(path, "Network.enable", nil)
	f.send(path, "Runtime.enable", nil)
	f.send(path, "Log.enable", nil)
	f.send(path, "Page.enable", nil)
	f.send(path, "Target.setAutoAttach", map[string]any{"autoAttach": true, "waitForDebuggerOnStart": true, "flatten": false})
	f.send(path, "Runtime.runIfWaitingForDebugger", nil)
}

// receive decodes a message from the child session at path. Responses to
// our commands are ignored; events go through dispatch.
func (f *frames) receive(path []target.SessionID, raw string) {
	var msg cdproto.Message
	if err := jsonv2.Unmarshal([]byte(raw), &msg, chromedp.DefaultUnmarshalOptions); err != nil || msg.Method == "" {
		return
	}
	ev, err := cdproto.UnmarshalMessage(&msg, chromedp.DefaultUnmarshalOptions)
	if err != nil {
		return
	}
	f.dispatch(path, ev)
}

// send queues a command for the child session at path, wrapped once per
// level: each session is reached through Target.sendMessageToTarget on its
// parent, the outermost on the tab.
func (f *frames) send(path []target.SessionID, method string, params any) {
	if params == nil {
		params = map[string]any{}
	}
	b, err := json.Marshal(map[string]any{"id": f.nextID.Add(1), "method": method, "params": params})
	if err != nil {
		return
	}
	msg := string(b)
	for i := len(path) - 1; i >= 0; i-- {
		b, err = json.Marshal(map[string]any{"id": f.nextID.Add(1), "method": "Target.sendMessageToTarget",
			"params": map[string]any{"sessionId": path[i], "message": msg}})
		if err != nil {
			return
		}
		msg = string(b)
	}
	select {
	case f.out <- msg:
	default:
		// Queue full (a page creating frames without end): drop; the frame
		// stays paused and the run fails rather than pass unobserved.
	}
}

// sender sends queued commands on the tab session until the run ends.
func (f *frames) sender() {
	for {
		select {
		case <-f.tab.Done():
			return
		case raw := <-f.out:
			var cmd struct {
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
			if json.Unmarshal([]byte(raw), &cmd) != nil {
				continue
			}
			// Errors mean the frame or browser went away; nothing to do.
			_ = chromedp.Run(f.tab, chromedp.ActionFunc(func(ctx context.Context) error {
				return cdp.Execute(ctx, cmd.Method, cmd.Params, nil)
			}))
		}
	}
}
