package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/niklucky/signal/internal/alert"
	"github.com/niklucky/signal/internal/check"
	"github.com/niklucky/signal/internal/secret"
	"github.com/niklucky/signal/internal/server"
	"github.com/niklucky/signal/internal/store"
)

// fakeTelegram records sendMessage calls.
type fakeTelegram struct {
	mu       sync.Mutex
	messages []map[string]any
}

func (f *fakeTelegram) handler(token string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/bot"+token+"/") {
			w.WriteHeader(http.StatusUnauthorized)
			io.WriteString(w, `{"ok":false,"description":"Unauthorized"}`)
			return
		}
		switch strings.TrimPrefix(r.URL.Path, "/bot"+token+"/") {
		case "getMe":
			io.WriteString(w, `{"ok":true,"result":{"username":"shop_alerts_bot"}}`)
		case "getUpdates":
			io.WriteString(w, `{"ok":true,"result":[{"message":{"chat":{"id":4242,"type":"private","first_name":"Alice"}}}]}`)
		case "sendMessage":
			var m map[string]any
			json.NewDecoder(r.Body).Decode(&m)
			f.mu.Lock()
			f.messages = append(f.messages, m)
			f.mu.Unlock()
			io.WriteString(w, `{"ok":true,"result":{}}`)
		}
	})
}

func (f *fakeTelegram) texts() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, m := range f.messages {
		s, _ := m["text"].(string)
		out = append(out, s)
	}
	return out
}

func postForm(t *testing.T, c *http.Client, u string, v url.Values) (*http.Response, string) {
	t.Helper()
	resp, err := c.PostForm(u, v)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp, string(b)
}

func lastID(t *testing.T, resp *http.Response) int64 {
	t.Helper()
	parts := strings.Split(resp.Request.URL.Path, "/")
	id, err := strconv.ParseInt(parts[len(parts)-1], 10, 64)
	if err != nil {
		t.Fatalf("expected a redirect to an object page, got %s", resp.Request.URL)
	}
	return id
}

func TestAlerting(t *testing.T) {
	const token = "777:BOT-SECRET"
	tg := &fakeTelegram{}
	tgAPI := httptest.NewServer(tg.handler(token))
	defer tgAPI.Close()
	var hookMu sync.Mutex
	var hooks []alert.Event
	var hookSigOK bool
	fail := true
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hookMu.Lock()
		defer hookMu.Unlock()
		b, _ := io.ReadAll(r.Body)
		if fail { // first attempt fails: the notification is retried
			fail = false
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		var ev alert.Event
		json.Unmarshal(b, &ev)
		hooks = append(hooks, ev)
		hookSigOK = r.Header.Get("X-Signal-Signature") == "sha256="+alert.Sign("hook-secret", r.Header.Get("X-Signal-Timestamp"), b)
	}))
	defer hook.Close()

	// A failed delivery is retried at once (in the same pass) here.
	defer server.SetRetryDelays([]time.Duration{0})()
	e := setupWith(t, func(c *server.Config) {
		c.TelegramAPI = tgAPI.URL
		c.AllowPrivateWebhooks = true // the test receiver is on loopback
	})
	ctx := context.Background()
	alice, org := e.user(t, "alice@example.com")
	bob, bobOrg := e.user(t, "bob@example.com")

	// A wrong bot token is rejected when saving.
	resp, body := postForm(t, alice, e.srv.URL+"/alerts/channels", url.Values{"kind": {"telegram"}, "name": {"Team"}, "bot_token": {"wrong"}})
	if resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(body, "did not work") {
		t.Fatalf("bad token accepted: %d", resp.StatusCode)
	}
	// Telegram: token verified, chat picked from the bot's updates.
	resp, _ = postForm(t, alice, e.srv.URL+"/alerts/channels", url.Values{"kind": {"telegram"}, "name": {"Team"}, "bot_token": {token}})
	tgID := lastID(t, resp)
	_, body = postForm(t, alice, e.srv.URL+"/alerts/channels/"+itoa(tgID)+"/chats", nil)
	if !strings.Contains(body, `value="4242"`) || strings.Contains(body, "BOT-SECRET") {
		t.Fatalf("chat list: %v", strings.Contains(body, "BOT-SECRET"))
	}
	postForm(t, alice, e.srv.URL+"/alerts/channels/"+itoa(tgID), url.Values{"name": {"Team"}, "chat_id": {"4242"}})
	ch, _ := e.st.GetChannel(ctx, org.ID, tgID)
	if ch.Telegram.ChatID != "4242" || ch.Telegram.BotName != "shop_alerts_bot" || !secret.IsEncrypted(ch.Telegram.BotToken) {
		t.Fatalf("stored telegram channel: %+v", ch.Telegram)
	}
	if _, page := get(t, alice, e.srv.URL+"/alerts/channels/"+itoa(tgID)); strings.Contains(page, "BOT-SECRET") || strings.Contains(page, "enc:v1:") {
		t.Fatal("channel page leaks the bot token")
	}
	// Test notification.
	postForm(t, alice, e.srv.URL+"/alerts/channels/"+itoa(tgID)+"/test", nil)
	if texts := tg.texts(); len(texts) != 1 || !strings.Contains(texts[0], "Test notification") {
		t.Fatalf("test notification: %v", texts)
	}

	// Webhook with a signing secret.
	resp, _ = postForm(t, alice, e.srv.URL+"/alerts/channels", url.Values{"kind": {"webhook"}, "name": {"Ops"}, "url": {hook.URL + "/signal"}, "secret": {"hook-secret"}})
	hookID := lastID(t, resp)

	// Tenancy: bob cannot see alice's channel or route his check to it.
	if code, _ := get(t, bob, e.srv.URL+"/alerts/channels/"+itoa(tgID)); code != http.StatusNotFound {
		t.Fatalf("bob sees alice's channel: %d", code)
	}
	resp, _ = postForm(t, bob, e.srv.URL+"/checks", url.Values{"name": {"bob"}, "method": {"GET"}, "url": {"https://bob.example.com"},
		"interval_seconds": {"60"}, "timeout_ms": {"5000"}, "enabled": {"1"}, "alert_channel": {itoa(tgID)}})
	bobCheck := lastID(t, resp)
	if r, _ := e.st.GetAlertRule(ctx, bobOrg.ID, bobCheck); len(r.ChannelIDs) != 0 {
		t.Fatalf("bob's check routed to alice's channel: %v", r.ChannelIDs)
	}

	// A check alerting both channels once two locations fail twice in a row.
	_, form := get(t, alice, e.srv.URL+"/checks/new")
	if !strings.Contains(form, `name="alert_channel" value="`+itoa(tgID)+`" checked`) {
		t.Fatal("new checks should preselect the org's channels")
	}
	resp, _ = postForm(t, alice, e.srv.URL+"/checks", url.Values{"name": {"Shop"}, "method": {"GET"}, "url": {"https://shop.example.com/"},
		"interval_seconds": {"60"}, "timeout_ms": {"5000"}, "enabled": {"1"},
		"alert_channel": {itoa(tgID), itoa(hookID)}, "alert_failures": {"2"}, "alert_locations": {"2"}})
	checkID := lastID(t, resp)

	agents := map[string]string{}
	for _, reg := range []string{"eu", "us"} {
		tok := secret.NewToken(server.AgentTokenPrefix)
		if _, err := e.st.CreateAgent(ctx, &org.ID, reg+"-1", reg, secret.HashToken(tok)); err != nil {
			t.Fatal(err)
		}
		agents[reg] = tok
	}
	// Runs count only after the check (and its rule) last changed: report
	// them with increasing start times after that.
	base := time.Now()
	seq := 0
	report := func(reg string, ok bool) {
		t.Helper()
		seq++
		res := check.Result{RunID: reg + strconv.Itoa(seq), CheckID: checkID,
			StartedAt: base.Add(time.Duration(seq) * time.Second).UTC(), OK: ok, StatusCode: 200}
		if !ok {
			res.StatusCode, res.Error = 503, "assertion failed: status 503"
		}
		b, _ := json.Marshal(server.ResultsRequest{Results: []check.Result{res}})
		r := agentReq(t, "POST", e.srv.URL+"/api/agent/v1/results", agents[reg], bytes.NewReader(b), nil)
		r.Body.Close()
	}
	now := base.Add(2 * time.Minute)
	// One failure each: not yet.
	report("eu", false)
	report("us", false)
	e.server.EvaluateAlerts(ctx, now)
	if inc, _ := e.st.ListIncidents(ctx, org.ID, checkID, 5); len(inc) != 0 {
		t.Fatalf("incident after one failure: %+v", inc)
	}
	// Only one location fails twice: still not confirmed.
	report("eu", false)
	report("us", true)
	e.server.EvaluateAlerts(ctx, now)
	if inc, _ := e.st.ListIncidents(ctx, org.ID, checkID, 5); len(inc) != 0 {
		t.Fatalf("incident from one location: %+v", inc)
	}
	// Both locations fail twice in a row: down.
	report("us", false)
	report("us", false)
	report("eu", false)
	e.server.EvaluateAlerts(ctx, now)
	e.server.EvaluateAlerts(ctx, now) // idempotent
	inc, _ := e.st.ListIncidents(ctx, org.ID, checkID, 5)
	if len(inc) != 1 || inc[0].ResolvedAt != nil || strings.Join(inc[0].Locations, ",") != "eu,us" || inc[0].Cause != "assertion failed: status 503" {
		t.Fatalf("incident: %+v", inc)
	}
	e.server.DeliverNotifications(ctx)
	texts := tg.texts()
	if len(texts) != 2 || !strings.Contains(texts[1], "DOWN</b>: Shop") || !strings.Contains(texts[1], "eu, us") {
		t.Fatalf("telegram: %v", texts)
	}
	// The webhook failed once and was retried.
	deliveries, _ := e.st.IncidentDeliveries(ctx, org.ID, inc[0].ID)
	var hookDelivery store.DeliveryStatus
	for _, d := range deliveries {
		if d.ChannelName == "Ops" {
			hookDelivery = d
		}
	}
	if hookDelivery.Status != "sent" || hookDelivery.Attempts != 2 {
		t.Fatalf("webhook delivery: %+v", hookDelivery)
	}
	if _, page := get(t, alice, e.srv.URL+"/checks/"+itoa(checkID)); !strings.Contains(page, "Down since") {
		t.Error("check page lacks the incident banner")
	}

	// One passing run is not recovery; one location recovering while the
	// other fails resolves nothing...
	report("eu", true)
	report("us", true)
	e.server.EvaluateAlerts(ctx, now)
	report("eu", true)
	e.server.EvaluateAlerts(ctx, now)
	if inc, _ := e.st.ListIncidents(ctx, org.ID, checkID, 5); inc[0].ResolvedAt != nil {
		t.Fatal("resolved before every failing location recovered")
	}
	// ...both pass twice in a row: recovered and notified.
	report("us", true)
	e.server.EvaluateAlerts(ctx, now)
	inc, _ = e.st.ListIncidents(ctx, org.ID, checkID, 5)
	if inc[0].ResolvedAt == nil || inc[0].CloseReason != "recovered" {
		t.Fatalf("incident not recovered: %+v", inc[0])
	}
	e.server.DeliverNotifications(ctx)
	if texts := tg.texts(); len(texts) != 3 || !strings.Contains(texts[2], "RECOVERED") {
		t.Fatalf("telegram after recovery: %v", texts)
	}
	// The same failures cannot reopen it: evidence starts after the close.
	e.server.EvaluateAlerts(ctx, now)
	if inc, _ := e.st.ListIncidents(ctx, org.ID, checkID, 5); len(inc) != 1 {
		t.Fatalf("reopened from old runs: %+v", inc)
	}
	hookMu.Lock()
	n, sigOK := len(hooks), hookSigOK
	first := alert.Event{}
	if n > 0 {
		first = hooks[0]
	}
	hookMu.Unlock()
	if n != 2 || !sigOK || first.Kind != "opened" || first.CheckID != checkID || first.Link != "https://signal.test/checks/"+itoa(checkID) {
		t.Fatalf("webhook deliveries: %d, signature ok %v, first %+v", n, sigOK, first)
	}
	if _, page := get(t, alice, e.srv.URL+"/alerts"); !strings.Contains(page, "recovered") || !strings.Contains(page, "Shop") {
		t.Error("alerts page lacks the incident")
	}
}

// alertFixture: an org with a webhook channel (receiver controlled by the
// test) and a check alerting it with failures=1, locations=1.
type alertFixture struct {
	e        *env
	org      store.Org
	checkID  int64
	channel  int64
	hookMu   sync.Mutex
	status   int // what the receiver answers
	received []alert.Event
}

func newAlertFixture(t *testing.T) *alertFixture {
	f := &alertFixture{status: http.StatusOK}
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.hookMu.Lock()
		defer f.hookMu.Unlock()
		var ev alert.Event
		json.NewDecoder(r.Body).Decode(&ev)
		if f.status == http.StatusOK {
			f.received = append(f.received, ev)
		}
		w.WriteHeader(f.status)
	}))
	t.Cleanup(hook.Close)
	f.e = setupWith(t, func(c *server.Config) { c.AllowPrivateWebhooks = true })
	ctx := context.Background()
	alice, org := f.e.user(t, "alice@example.com")
	f.org = org
	resp, _ := postForm(t, alice, f.e.srv.URL+"/alerts/channels", url.Values{"kind": {"webhook"}, "name": {"Ops"}, "url": {hook.URL}})
	f.channel = lastID(t, resp)
	c, err := f.e.st.CreateCheckWithRule(ctx, store.Check{OrgID: org.ID, Name: "Shop", Type: check.TypeHTTP, Enabled: true,
		IntervalSeconds: 60, TimeoutMS: 5000, Config: check.HTTPConfig{Method: "GET", URL: "https://shop.example.com"}},
		store.AlertRule{ChannelIDs: []int64{f.channel}, Failures: 1, Locations: 1})
	if err != nil {
		t.Fatal(err)
	}
	f.checkID = c.ID
	return f
}

func (f *alertFixture) answer(status int) {
	f.hookMu.Lock()
	f.status = status
	f.hookMu.Unlock()
}

func (f *alertFixture) events() []alert.Event {
	f.hookMu.Lock()
	defer f.hookMu.Unlock()
	return append([]alert.Event(nil), f.received...)
}

// verdict returns a current verdict for the fixture's check.
func (f *alertFixture) verdict(t *testing.T) store.Verdict {
	t.Helper()
	targets, err := f.e.st.AlertTargets(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, tg := range targets {
		if tg.CheckID == f.checkID {
			return store.Verdict{CheckUpdated: tg.CheckUpdated, RuleUpdated: tg.RuleUpdated, EvidenceSince: tg.EvidenceSince, LastReceived: time.Now()}
		}
	}
	t.Fatal("check is not an alert target")
	return store.Verdict{}
}

func (f *alertFixture) open(t *testing.T) *store.Incident {
	t.Helper()
	inc, err := f.e.st.OpenIncident(context.Background(), f.checkID, "boom", []string{"eu"}, f.verdict(t))
	if err != nil || inc == nil {
		t.Fatalf("open: %v %v", inc, err)
	}
	return inc
}

func TestAlertDeliveryOrderingAndFencing(t *testing.T) {
	f := newAlertFixture(t)
	ctx := context.Background()
	// "opened" fails and backs off (an hour here); "resolved" must wait.
	defer server.SetRetryDelays([]time.Duration{time.Hour})()
	f.answer(http.StatusBadGateway)
	inc := f.open(t)
	f.e.server.DeliverNotifications(ctx)
	if _, err := f.e.st.ResolveIncident(ctx, inc.ID, alert.ReasonRecovered, nil); err != nil {
		t.Fatal(err)
	}
	f.answer(http.StatusOK)
	f.e.server.DeliverNotifications(ctx)
	if ev := f.events(); len(ev) != 0 {
		t.Fatalf("RECOVERED delivered before DOWN: %+v", ev)
	}

	// Completions are fenced by attempt: a stale worker cannot overwrite.
	g := newAlertFixture(t)
	g.open(t)
	n, err := g.e.st.ClaimNotification(ctx)
	if err != nil || n == nil || n.Attempt != 1 {
		t.Fatalf("claim: %+v %v", n, err)
	}
	if err := g.e.st.NotificationFailed(ctx, n.ID, n.Attempt+1, "stale", 0, true); err != nil {
		t.Fatal(err)
	}
	// A leased notification is not claimed again.
	if again, _ := g.e.st.ClaimNotification(ctx); again != nil {
		t.Fatalf("claimed twice: %+v", again)
	}
	if err := g.e.st.NotificationSent(ctx, n.ID, n.Attempt); err != nil {
		t.Fatal(err)
	}
	d, _ := g.e.st.IncidentDeliveries(ctx, g.org.ID, n.Event.IncidentID)
	if len(d) != 1 || d[0].Status != "sent" {
		t.Fatalf("fencing: %+v", d)
	}
}

func TestAlertDeliveryGivesUp(t *testing.T) {
	f := newAlertFixture(t)
	ctx := context.Background()
	defer server.SetRetryDelays(nil)() // no retries
	f.answer(http.StatusInternalServerError)
	inc := f.open(t)
	f.e.server.DeliverNotifications(ctx)
	d, _ := f.e.st.IncidentDeliveries(ctx, f.org.ID, inc.ID)
	if len(d) != 1 || d[0].Status != "failed" || !strings.Contains(d[0].LastError, "500") {
		t.Fatalf("give up: %+v", d)
	}
	// Once "opened" gave up, "resolved" is no longer held back.
	f.answer(http.StatusOK)
	f.e.st.ResolveIncident(ctx, inc.ID, alert.ReasonRecovered, nil)
	f.e.server.DeliverNotifications(ctx)
	if ev := f.events(); len(ev) != 1 || ev[0].Kind != "resolved" {
		t.Fatalf("resolved after give-up: %+v", ev)
	}
}

func TestAlertLifecycleCloses(t *testing.T) {
	ctx := context.Background()

	// Pausing closes the incident as "paused", not as a recovery.
	f := newAlertFixture(t)
	inc := f.open(t)
	f.e.server.DeliverNotifications(ctx)
	if err := f.e.st.SetCheckEnabled(ctx, f.org.ID, f.checkID, false); err != nil {
		t.Fatal(err)
	}
	f.e.server.EvaluateAlerts(ctx, time.Now())
	f.e.server.DeliverNotifications(ctx)
	ev := f.events()
	if len(ev) != 2 || ev[1].Kind != "resolved" || ev[1].Reason != alert.ReasonPaused || ev[1].IncidentID != inc.ID {
		t.Fatalf("pause: %+v", ev)
	}

	// Deleting a check mid-incident still tells its channels.
	g := newAlertFixture(t)
	g.open(t)
	g.e.server.DeliverNotifications(ctx)
	if err := g.e.st.DeleteCheck(ctx, g.org.ID, g.checkID); err != nil {
		t.Fatal(err)
	}
	g.e.server.DeliverNotifications(ctx)
	ev = g.events()
	if len(ev) != 2 || ev[1].Reason != alert.ReasonDeleted || ev[1].CheckName != "Shop" {
		t.Fatalf("delete: %+v", ev)
	}

	// A verdict from runs older than a newer close opens nothing.
	h := newAlertFixture(t)
	inc = h.open(t)
	before := time.Now().Add(-time.Minute)
	stale := h.verdict(t)
	stale.EvidenceSince = before
	h.e.st.ResolveIncident(ctx, inc.ID, alert.ReasonRecovered, nil)
	if again, err := h.e.st.OpenIncident(ctx, h.checkID, "stale", []string{"eu"}, stale); err != nil || again != nil {
		t.Fatalf("stale verdict opened an incident: %+v %v", again, err)
	}
	// A verdict for an older configuration opens nothing either.
	old := h.verdict(t)
	if err := h.e.st.SetCheckEnabled(ctx, h.org.ID, h.checkID, true); err != nil { // bumps updated_at
		t.Fatal(err)
	}
	if again, err := h.e.st.OpenIncident(ctx, h.checkID, "old config", []string{"eu"}, old); err != nil || again != nil {
		t.Fatalf("verdict for an old configuration opened an incident: %+v %v", again, err)
	}
	// Closing by hand is org-scoped. (A current verdict opens a new one.)
	inc, err := h.e.st.OpenIncident(ctx, h.checkID, "fresh", []string{"eu"}, h.verdict(t))
	if err != nil || inc == nil {
		t.Fatalf("fresh verdict: %v %v", inc, err)
	}
	if err := h.e.st.CloseIncident(ctx, h.org.ID+1000, inc.ID); err != store.ErrNotFound {
		t.Fatalf("closed another org's incident: %v", err)
	}
	if err := h.e.st.CloseIncident(ctx, h.org.ID, inc.ID); err != nil {
		t.Fatal(err)
	}
}

func TestExpectedLocationsKeepTheBar(t *testing.T) {
	f := newAlertFixture(t)
	ctx := context.Background()
	if err := f.e.st.SetAlertRule(ctx, f.org.ID, store.AlertRule{CheckID: f.checkID, ChannelIDs: []int64{f.channel}, Failures: 1, Locations: 2}); err != nil {
		t.Fatal(err)
	}
	// Two online agents in two regions; only eu reports (and fails).
	tokens := map[string]string{}
	for _, reg := range []string{"eu", "us"} {
		tok := secret.NewToken(server.AgentTokenPrefix)
		a, err := f.e.st.CreateAgent(ctx, &f.org.ID, reg, reg, secret.HashToken(tok))
		if err != nil {
			t.Fatal(err)
		}
		f.e.st.TouchAgent(ctx, a.ID, "test", "h", nil)
		tokens[reg] = tok
	}
	res := check.Result{RunID: "x1", CheckID: f.checkID, StartedAt: time.Now().UTC(), Error: "down"}
	b, _ := json.Marshal(server.ResultsRequest{Results: []check.Result{res}})
	agentReq(t, "POST", f.e.srv.URL+"/api/agent/v1/results", tokens["eu"], bytes.NewReader(b), nil).Body.Close()
	f.e.server.EvaluateAlerts(ctx, time.Now().Add(time.Minute))
	if inc, _ := f.e.st.ListIncidents(ctx, f.org.ID, f.checkID, 5); len(inc) != 0 {
		t.Fatalf("one failing location opened an incident while two are expected: %+v", inc)
	}
}

func TestAlertDeliveryOrderAcrossIncidentsAndFairness(t *testing.T) {
	ctx := context.Background()

	// An old incident's RECOVERED that is still retrying holds back a new
	// incident's DOWN on the same channel.
	f := newAlertFixture(t)
	defer server.SetRetryDelays([]time.Duration{time.Hour})()
	first := f.open(t)
	f.e.server.DeliverNotifications(ctx) // DOWN #1 sent
	f.answer(http.StatusBadGateway)
	f.e.st.ResolveIncident(ctx, first.ID, alert.ReasonRecovered, nil)
	f.e.server.DeliverNotifications(ctx) // RECOVERED #1 fails, retries in an hour
	f.answer(http.StatusOK)
	f.open(t)
	f.e.server.DeliverNotifications(ctx)
	if ev := f.events(); len(ev) != 1 {
		t.Fatalf("a new DOWN overtook an old RECOVERED: %+v", ev)
	}

	// Fairness: an org with many channels does not take every turn.
	e := setup(t)
	_, orgA := e.user(t, "a@example.com")
	_, orgB := e.user(t, "b@example.com")
	openWith := func(org store.Org, channels int) {
		var ids []int64
		for i := range channels {
			ch, err := e.st.CreateChannel(ctx, store.Channel{OrgID: org.ID, Name: "c" + strconv.Itoa(i), Kind: store.ChannelWebhook,
				Webhook: alert.WebhookConfig{URL: "https://hooks.example.com/" + strconv.Itoa(i)}})
			if err != nil {
				t.Fatal(err)
			}
			ids = append(ids, ch.ID)
		}
		c, err := e.st.CreateCheckWithRule(ctx, store.Check{OrgID: org.ID, Name: "x", Type: check.TypeHTTP, Enabled: true,
			IntervalSeconds: 60, TimeoutMS: 5000, Config: check.HTTPConfig{Method: "GET", URL: "https://x.example.com"}},
			store.AlertRule{ChannelIDs: ids, Failures: 1, Locations: 1})
		if err != nil {
			t.Fatal(err)
		}
		targets, _ := e.st.AlertTargets(ctx)
		for _, tg := range targets {
			if tg.CheckID == c.ID {
				v := store.Verdict{CheckUpdated: tg.CheckUpdated, RuleUpdated: tg.RuleUpdated, EvidenceSince: tg.EvidenceSince, LastReceived: time.Now()}
				if inc, err := e.st.OpenIncident(ctx, c.ID, "down", []string{"eu"}, v); err != nil || inc == nil {
					t.Fatalf("open: %v %v", inc, err)
				}
			}
		}
	}
	openWith(orgA, 6) // queued first
	openWith(orgB, 1)
	var orgs []int64
	for range 6 { // claim without completing: sends in flight
		n, err := e.st.ClaimNotification(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if n == nil {
			break
		}
		orgs = append(orgs, n.Channel.OrgID)
	}
	if len(orgs) < 2 || orgs[1] != orgB.ID {
		t.Fatalf("org B did not get the second turn: %v", orgs)
	}
	countA := 0
	for _, o := range orgs {
		if o == orgA.ID {
			countA++
		}
	}
	if countA != store.MaxInFlightPerOrg || len(orgs) != store.MaxInFlightPerOrg+1 {
		t.Fatalf("in-flight cap: %d from A, %d claimed", countA, len(orgs))
	}
}

func TestAlertEvidenceAndDestinations(t *testing.T) {
	ctx := context.Background()

	// The close goes where the DOWN went, even after the channel changed.
	f := newAlertFixture(t)
	inc := f.open(t)
	f.e.server.DeliverNotifications(ctx)
	ch, _ := f.e.st.GetChannel(ctx, f.org.ID, f.channel)
	ch.Webhook.URL = "https://elsewhere.example.com/hook"
	if err := f.e.st.UpdateChannel(ctx, ch); err != nil {
		t.Fatal(err)
	}
	f.e.st.ResolveIncident(ctx, inc.ID, alert.ReasonRecovered, nil)
	f.e.server.DeliverNotifications(ctx)
	if ev := f.events(); len(ev) != 2 || ev[1].Kind != "resolved" {
		t.Fatalf("close did not reach the original destination: %+v", ev)
	}

	// Two regionless agents with the same name are two locations, and
	// results of an older check version do not count.
	g := newAlertFixture(t)
	if err := g.e.st.SetAlertRule(ctx, g.org.ID, store.AlertRule{CheckID: g.checkID, ChannelIDs: []int64{g.channel}, Failures: 1, Locations: 2}); err != nil {
		t.Fatal(err)
	}
	before, _ := g.e.st.GetCheck(ctx, g.org.ID, g.checkID)
	g.e.st.SetCheckEnabled(ctx, g.org.ID, g.checkID, true) // a new version
	c, _ := g.e.st.GetCheck(ctx, g.org.ID, g.checkID)
	if c.Revision == before.Revision {
		t.Fatal("revision did not change")
	}
	var toks []string
	for range 2 {
		tok := secret.NewToken(server.AgentTokenPrefix)
		a, err := g.e.st.CreateAgent(ctx, &g.org.ID, "probe", "", secret.HashToken(tok))
		if err != nil {
			t.Fatal(err)
		}
		g.e.st.TouchAgent(ctx, a.ID, "test", "h", nil)
		toks = append(toks, tok)
	}
	post := func(tok string, rev int64, run string) {
		res := check.Result{RunID: run, CheckID: g.checkID, CheckRevision: rev, StartedAt: time.Now().UTC(), Error: "down"}
		b, _ := json.Marshal(server.ResultsRequest{Results: []check.Result{res}})
		agentReq(t, "POST", g.e.srv.URL+"/api/agent/v1/results", tok, bytes.NewReader(b), nil).Body.Close()
	}
	post(toks[0], c.Revision, "r1")
	g.e.server.EvaluateAlerts(ctx, time.Now())
	if incs, _ := g.e.st.ListIncidents(ctx, g.org.ID, g.checkID, 5); len(incs) != 0 {
		t.Fatalf("one of two same-named regionless agents opened an incident: %+v", incs)
	}
	post(toks[1], before.Revision, "r2") // ran an older version of the check
	g.e.server.EvaluateAlerts(ctx, time.Now())
	if incs, _ := g.e.st.ListIncidents(ctx, g.org.ID, g.checkID, 5); len(incs) != 0 {
		t.Fatalf("a result of an older check version counted: %+v", incs)
	}
	post(toks[1], c.Revision, "r3")
	g.e.server.EvaluateAlerts(ctx, time.Now())
	incs, _ := g.e.st.ListIncidents(ctx, g.org.ID, g.checkID, 5)
	if len(incs) != 1 || len(incs[0].Locations) != 2 || !strings.HasPrefix(incs[0].Locations[0], "agent probe #") {
		t.Fatalf("two failing agents: %+v", incs)
	}
}

func TestAlertRound3Fences(t *testing.T) {
	ctx := context.Background()

	// Concurrent claimers respect the per-channel cap: two notifications
	// for different checks on one channel are never in flight together.
	e := setup(t)
	_, org := e.user(t, "a@example.com")
	ch, err := e.st.CreateChannel(ctx, store.Channel{OrgID: org.ID, Name: "c", Kind: store.ChannelWebhook,
		Webhook: alert.WebhookConfig{URL: "https://hooks.example.com/x"}})
	if err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		c, err := e.st.CreateCheckWithRule(ctx, store.Check{OrgID: org.ID, Name: "x" + strconv.Itoa(i), Type: check.TypeHTTP, Enabled: true,
			IntervalSeconds: 60, TimeoutMS: 5000, Config: check.HTTPConfig{Method: "GET", URL: "https://x.example.com"}},
			store.AlertRule{ChannelIDs: []int64{ch.ID}, Failures: 1, Locations: 1})
		if err != nil {
			t.Fatal(err)
		}
		targets, _ := e.st.AlertTargets(ctx)
		for _, tg := range targets {
			if tg.CheckID == c.ID {
				v := store.Verdict{CheckUpdated: tg.CheckUpdated, RuleUpdated: tg.RuleUpdated, EvidenceSince: tg.EvidenceSince, LastReceived: time.Now()}
				if _, err := e.st.OpenIncident(ctx, c.ID, "down", []string{"eu"}, v); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	var mu sync.Mutex
	claimed := 0
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if n, err := e.st.ClaimNotification(ctx); err == nil && n != nil {
				mu.Lock()
				claimed++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if claimed != 1 {
		t.Fatalf("%d sends in flight on one channel", claimed)
	}

	// A run that started before a close but arrived after it does not
	// reopen the incident; runs that started after the close do.
	f := newAlertFixture(t)
	tok := secret.NewToken(server.AgentTokenPrefix)
	a, _ := f.e.st.CreateAgent(ctx, &f.org.ID, "eu-1", "eu", secret.HashToken(tok))
	f.e.st.TouchAgent(ctx, a.ID, "test", "h", nil)
	c, _ := f.e.st.GetCheck(ctx, f.org.ID, f.checkID)
	post := func(run string, started time.Time, ok bool) {
		res := check.Result{RunID: run, CheckID: f.checkID, CheckRevision: c.Revision, StartedAt: started.UTC(), OK: ok}
		if !ok {
			res.Error = "down"
		}
		b, _ := json.Marshal(server.ResultsRequest{Results: []check.Result{res}})
		agentReq(t, "POST", f.e.srv.URL+"/api/agent/v1/results", tok, bytes.NewReader(b), nil).Body.Close()
	}
	post("prompt", time.Now(), true) // establishes the agent's clock offset
	inc := f.open(t)
	if err := f.e.st.CloseIncident(ctx, f.org.ID, inc.ID); err != nil {
		t.Fatal(err)
	}
	post("buffered", time.Now().Add(-30*time.Second), false)
	f.e.server.EvaluateAlerts(ctx, time.Now())
	if incs, _ := f.e.st.ListIncidents(ctx, f.org.ID, f.checkID, 5); len(incs) != 1 {
		t.Fatalf("a buffered pre-close failure reopened the incident: %+v", incs)
	}
	post("fresh", time.Now().Add(time.Second), false)
	f.e.server.EvaluateAlerts(ctx, time.Now())
	if incs, _ := f.e.st.ListIncidents(ctx, f.org.ID, f.checkID, 5); len(incs) != 2 {
		t.Fatalf("a fresh failure after the close did not open an incident: %+v", incs)
	}

	// A passing result of an older check version does not veto a verdict.
	g := newAlertFixture(t)
	gtok := secret.NewToken(server.AgentTokenPrefix)
	ga, _ := g.e.st.CreateAgent(ctx, &g.org.ID, "eu-1", "eu", secret.HashToken(gtok))
	g.e.st.TouchAgent(ctx, ga.ID, "test", "h", nil)
	before, _ := g.e.st.GetCheck(ctx, g.org.ID, g.checkID)
	g.e.st.SetCheckEnabled(ctx, g.org.ID, g.checkID, true)
	cur, _ := g.e.st.GetCheck(ctx, g.org.ID, g.checkID)
	v := g.verdict(t)
	res := check.Result{RunID: "old-pass", CheckID: g.checkID, CheckRevision: before.Revision, StartedAt: time.Now().UTC(), OK: true}
	b, _ := json.Marshal(server.ResultsRequest{Results: []check.Result{res}})
	agentReq(t, "POST", g.e.srv.URL+"/api/agent/v1/results", gtok, bytes.NewReader(b), nil).Body.Close()
	v.LastReceived = time.Now().Add(-time.Minute)
	if inc, err := g.e.st.OpenIncident(ctx, g.checkID, "down", []string{"eu"}, v); err != nil || inc == nil {
		t.Fatalf("an old-version pass vetoed the verdict (current revision %d): %v %v", cur.Revision, inc, err)
	}
}
