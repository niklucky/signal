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
	report := func(reg string, ok bool, ago time.Duration) {
		t.Helper()
		res := check.Result{RunID: reg + strconv.FormatInt(time.Now().UnixNano(), 10), CheckID: checkID,
			StartedAt: time.Now().Add(-ago).UTC(), OK: ok, StatusCode: 200}
		if !ok {
			res.StatusCode, res.Error = 503, "assertion failed: status 503"
		}
		b, _ := json.Marshal(server.ResultsRequest{Results: []check.Result{res}})
		r := agentReq(t, "POST", e.srv.URL+"/api/agent/v1/results", agents[reg], bytes.NewReader(b), nil)
		r.Body.Close()
	}
	now := time.Now()
	// One failure each: not yet.
	report("eu", false, 90*time.Second)
	report("us", false, 90*time.Second)
	e.server.EvaluateAlerts(ctx, now)
	if inc, _ := e.st.ListIncidents(ctx, org.ID, checkID, 5); len(inc) != 0 {
		t.Fatalf("incident after one failure: %+v", inc)
	}
	// Only one location fails twice: still not confirmed.
	report("eu", false, 30*time.Second)
	report("us", true, 30*time.Second)
	e.server.EvaluateAlerts(ctx, now)
	if inc, _ := e.st.ListIncidents(ctx, org.ID, checkID, 5); len(inc) != 0 {
		t.Fatalf("incident from one location: %+v", inc)
	}
	// Both locations fail twice in a row: down.
	report("us", false, 20*time.Second)
	report("us", false, 10*time.Second)
	report("eu", false, 10*time.Second)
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

	// Recovery in one location resolves nothing while the other fails...
	report("eu", true, 5*time.Second)
	e.server.EvaluateAlerts(ctx, now)
	if inc, _ := e.st.ListIncidents(ctx, org.ID, checkID, 5); inc[0].ResolvedAt != nil {
		t.Fatal("resolved while a location still fails")
	}
	// ...both healthy: resolved and notified.
	report("us", true, 4*time.Second)
	e.server.EvaluateAlerts(ctx, now)
	inc, _ = e.st.ListIncidents(ctx, org.ID, checkID, 5)
	if inc[0].ResolvedAt == nil {
		t.Fatal("incident not resolved")
	}
	e.server.DeliverNotifications(ctx)
	if texts := tg.texts(); len(texts) != 3 || !strings.Contains(texts[2], "RECOVERED") {
		t.Fatalf("telegram after recovery: %v", texts)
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
	if _, page := get(t, alice, e.srv.URL+"/alerts"); !strings.Contains(page, "resolved") || !strings.Contains(page, "Shop") {
		t.Error("alerts page lacks the incident")
	}
}
