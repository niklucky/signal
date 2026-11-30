package alert

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestTelegram(t *testing.T) {
	var got map[string]any
	var path string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		switch {
		case strings.HasSuffix(r.URL.Path, "/sendMessage"):
			json.NewDecoder(r.Body).Decode(&got)
			if got["chat_id"] == "404" {
				w.WriteHeader(http.StatusBadRequest)
				io.WriteString(w, `{"ok":false,"description":"Bad Request: chat not found"}`)
				return
			}
			io.WriteString(w, `{"ok":true,"result":{}}`)
		case strings.HasSuffix(r.URL.Path, "/getMe"):
			io.WriteString(w, `{"ok":true,"result":{"username":"signal_test_bot"}}`)
		case strings.HasSuffix(r.URL.Path, "/getUpdates"):
			io.WriteString(w, `{"ok":true,"result":[{"message":{"chat":{"id":42,"type":"private","first_name":"Ann"}}},{"message":{"chat":{"id":42,"type":"private"}}},{"my_chat_member":{"chat":{"id":-100,"type":"group","title":"Ops"}}}]}`)
		}
	}))
	defer api.Close()
	s := NewSender(false)
	s.TelegramAPI = api.URL
	ctx := context.Background()
	token := "123:SECRET"

	opened := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	ev := Event{Kind: EventOpened, CheckName: "Shop <prod>", CheckURL: "https://shop.example.com/", OpenedAt: opened,
		Cause: "timeout & reset", Locations: []string{"eu", "us"}, Link: "https://signal.example.com/checks/7"}
	if err := s.Telegram(ctx, token, "42", ev); err != nil {
		t.Fatal(err)
	}
	text, _ := got["text"].(string)
	if path != "/bot"+token+"/sendMessage" || got["parse_mode"] != "HTML" ||
		!strings.Contains(text, "DOWN</b>: Shop &lt;prod&gt;") || !strings.Contains(text, "timeout &amp; reset") ||
		!strings.Contains(text, "Failing from: eu, us") {
		t.Fatalf("unexpected message %q at %s", text, path)
	}

	err := s.Telegram(ctx, token, "404", ev)
	if err == nil || !strings.Contains(err.Error(), "chat not found") || strings.Contains(err.Error(), "SECRET") {
		t.Fatalf("error = %v", err)
	}
	if name, err := s.TelegramBot(ctx, token); err != nil || name != "signal_test_bot" {
		t.Fatalf("getMe: %q %v", name, err)
	}
	chats, err := s.TelegramChats(ctx, token)
	if err != nil || len(chats) != 2 || chats[0].ID != "42" || chats[1].Title != "Ops (group)" {
		t.Fatalf("chats: %+v %v", chats, err)
	}

	// Network errors never echo the token (it is in the URL).
	s.TelegramAPI = "http://127.0.0.1:1"
	if err := s.Telegram(ctx, token, "42", ev); err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Fatalf("network error leaks the token: %v", err)
	}
}

func TestWebhook(t *testing.T) {
	var body []byte
	var hdr http.Header
	recv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hdr = r.Header
		body, _ = io.ReadAll(r.Body)
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "/elsewhere", http.StatusFound)
		}
		if r.URL.Path == "/fail" {
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer recv.Close()
	ctx := context.Background()
	ev := Event{Kind: EventResolved, CheckID: 7, CheckName: "Shop", IncidentID: 3}

	// Private addresses are refused unless allowed.
	if err := NewSender(false).Webhook(ctx, recv.URL+"/hook", "", ev); err == nil || !strings.Contains(err.Error(), "not public") {
		t.Fatalf("private webhook allowed: %v", err)
	}
	s := NewSender(true)
	if err := s.Webhook(ctx, recv.URL+"/hook", "k3y", ev); err != nil {
		t.Fatal(err)
	}
	var got Event
	if err := json.Unmarshal(body, &got); err != nil || got.Kind != EventResolved || got.IncidentID != 3 {
		t.Fatalf("payload %s: %v", body, err)
	}
	ts := hdr.Get("X-Signal-Timestamp")
	if hdr.Get("X-Signal-Event") != "resolved" || hdr.Get("X-Signal-Signature") != "sha256="+Sign("k3y", ts, body) {
		t.Fatalf("signature headers: %v", hdr)
	}
	if err := s.Webhook(ctx, recv.URL+"/fail", "", ev); err == nil || !strings.Contains(err.Error(), "HTTP 500") {
		t.Fatalf("5xx accepted: %v", err)
	}
	// Redirects are not followed (they could point anywhere).
	if err := s.Webhook(ctx, recv.URL+"/redirect", "", ev); err == nil || !strings.Contains(err.Error(), "HTTP 302") {
		t.Fatalf("redirect followed: %v", err)
	}
}
