package alert

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/niklucky/signal/internal/check"
)

// Events.
const (
	EventOpened   = "opened"
	EventResolved = "resolved"
	EventTest     = "test"
)

// Why an incident closed.
const (
	ReasonRecovered = "recovered"
	ReasonPaused    = "paused"  // the check was paused
	ReasonManual    = "manual"  // closed by a user
	ReasonDeleted   = "deleted" // the check was deleted
)

// Event is what a notification reports.
type Event struct {
	Kind       string     `json:"event"`
	CheckID    int64      `json:"check_id"`
	CheckName  string     `json:"check_name"`
	CheckURL   string     `json:"target_url"`
	IncidentID int64      `json:"incident_id,omitempty"`
	OpenedAt   time.Time  `json:"opened_at,omitzero"`
	ResolvedAt *time.Time `json:"resolved_at,omitempty"`
	// Reason is why a resolved incident closed (Reason* constants).
	Reason    string   `json:"reason,omitempty"`
	Cause     string   `json:"cause,omitempty"`
	Locations []string `json:"locations,omitempty"`
	// Link is the check's page in the Signal UI.
	Link string `json:"link,omitempty"`
}

// TelegramConfig is a Telegram channel: the org's own bot and a chat.
type TelegramConfig struct {
	BotToken string `json:"bot_token"` // encrypted at rest
	ChatID   string `json:"chat_id"`
	// BotName is the bot's @username, shown in the UI.
	BotName string `json:"bot_name,omitempty"`
}

// WebhookConfig is a webhook channel.
type WebhookConfig struct {
	URL string `json:"url"`
	// Secret signs requests (X-Signal-Signature); encrypted at rest.
	Secret string `json:"secret,omitempty"`
}

// Sender delivers notifications.
type Sender struct {
	// TelegramAPI is the Bot API base URL (tests point it elsewhere).
	TelegramAPI string
	telegram    *http.Client
	webhook     *http.Client
}

// Timeouts for deliveries.
const sendTimeout = 10 * time.Second

// NewSender builds a sender. Webhooks may only reach public addresses
// unless allowPrivate: they run on the server, next to its database and
// cloud metadata.
func NewSender(allowPrivate bool) *Sender {
	dialer := &net.Dialer{Timeout: sendTimeout}
	dial := dialer.DialContext
	if !allowPrivate {
		dialer.Control = publicOnly
		dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
			return check.GuardedDial(ctx, dialer, network, addr)
		}
	}
	noRedirect := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Sender{
		TelegramAPI: "https://api.telegram.org",
		telegram:    &http.Client{Timeout: sendTimeout, CheckRedirect: noRedirect},
		webhook: &http.Client{
			Timeout:       sendTimeout,
			CheckRedirect: noRedirect, // a redirect could point anywhere
			Transport: &http.Transport{
				Proxy:                  nil,
				DialContext:            dial,
				TLSHandshakeTimeout:    sendTimeout,
				ResponseHeaderTimeout:  sendTimeout,
				MaxResponseHeaderBytes: 64 << 10,
				DisableKeepAlives:      true,
			},
		},
	}
}

func publicOnly(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return fmt.Errorf("unexpected dial address %q", address)
	}
	if !check.AllowedTarget(ip) {
		return check.ErrPrivateTarget
	}
	return nil
}

// Telegram sends ev to a chat. token is the decrypted bot token.
func (s *Sender) Telegram(ctx context.Context, token, chatID string, ev Event) error {
	body, _ := json.Marshal(map[string]any{
		"chat_id":                  chatID,
		"text":                     telegramText(ev),
		"parse_mode":               "HTML",
		"disable_web_page_preview": true,
	})
	var out struct {
		OK          bool   `json:"ok"`
		Description string `json:"description"`
	}
	return s.telegramCall(ctx, token, "sendMessage", body, &out)
}

// TelegramBot returns the bot's @username, verifying the token.
func (s *Sender) TelegramBot(ctx context.Context, token string) (string, error) {
	var out struct {
		OK     bool `json:"ok"`
		Result struct {
			Username string `json:"username"`
		} `json:"result"`
	}
	if err := s.telegramCall(ctx, token, "getMe", nil, &out); err != nil {
		return "", err
	}
	return out.Result.Username, nil
}

// TelegramChat is a chat that recently messaged the bot.
type TelegramChat struct {
	ID    string
	Title string
}

// TelegramChats lists chats from the bot's recent updates, so a user can
// pick the chat after messaging the bot (or adding it to a group).
func (s *Sender) TelegramChats(ctx context.Context, token string) ([]TelegramChat, error) {
	var out struct {
		OK     bool `json:"ok"`
		Result []struct {
			Message *struct {
				Chat telegramChat `json:"chat"`
			} `json:"message"`
			ChannelPost *struct {
				Chat telegramChat `json:"chat"`
			} `json:"channel_post"`
			MyChatMember *struct {
				Chat telegramChat `json:"chat"`
			} `json:"my_chat_member"`
		} `json:"result"`
	}
	if err := s.telegramCall(ctx, token, "getUpdates", []byte(`{"limit":100,"timeout":0}`), &out); err != nil {
		return nil, err
	}
	seen := map[int64]bool{}
	var chats []TelegramChat
	for _, u := range out.Result {
		var c *telegramChat
		switch {
		case u.Message != nil:
			c = &u.Message.Chat
		case u.ChannelPost != nil:
			c = &u.ChannelPost.Chat
		case u.MyChatMember != nil:
			c = &u.MyChatMember.Chat
		}
		if c == nil || seen[c.ID] {
			continue
		}
		seen[c.ID] = true
		chats = append(chats, TelegramChat{ID: strconv.FormatInt(c.ID, 10), Title: c.title()})
	}
	return chats, nil
}

type telegramChat struct {
	ID        int64  `json:"id"`
	Type      string `json:"type"`
	Title     string `json:"title"`
	Username  string `json:"username"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name"`
}

func (c telegramChat) title() string {
	switch {
	case c.Title != "":
		return c.Title + " (" + c.Type + ")"
	case c.Username != "":
		return "@" + c.Username
	}
	return strings.TrimSpace(c.FirstName + " " + c.LastName)
}

// telegramCall calls a Bot API method. Errors never contain the token (it
// is part of the request URL).
func (s *Sender) telegramCall(ctx context.Context, token, method string, body []byte, out any) error {
	if token == "" || strings.ContainsAny(token, "/?#% ") {
		return errors.New("invalid bot token")
	}
	if body == nil {
		body = []byte("{}")
	}
	ctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.TelegramAPI+"/bot"+token+"/"+method, bytes.NewReader(body))
	if err != nil {
		return errors.New("invalid bot token")
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.telegram.Do(req)
	if err != nil {
		return fmt.Errorf("telegram: %s", strings.ReplaceAll(err.Error(), token, "<token>"))
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("telegram: reading response: %v", err)
	}
	var status struct {
		OK          bool   `json:"ok"`
		Description string `json:"description"`
	}
	if err := json.Unmarshal(raw, &status); err != nil {
		return fmt.Errorf("telegram: unexpected response (HTTP %d)", resp.StatusCode)
	}
	if !status.OK {
		return fmt.Errorf("telegram: %s", strings.ReplaceAll(status.Description, token, "<token>"))
	}
	return json.Unmarshal(raw, out)
}

// telegramText renders a message. Every variable part is bounded before
// escaping, so the text stays under Telegram's 4096-character limit (an
// escaped character is at most 5 long).
func telegramText(ev Event) string {
	e := func(s string, n int) string { return html.EscapeString(truncate(s, n)) }
	name := e(ev.CheckName, 100)
	var b strings.Builder
	switch {
	case ev.Kind == EventOpened:
		fmt.Fprintf(&b, "🔴 <b>DOWN</b>: %s\n", name)
	case ev.Kind == EventResolved && (ev.Reason == "" || ev.Reason == ReasonRecovered):
		fmt.Fprintf(&b, "✅ <b>RECOVERED</b>: %s\n", name)
	case ev.Kind == EventResolved:
		why := map[string]string{ReasonPaused: "the check was paused", ReasonManual: "closed by hand", ReasonDeleted: "the check was deleted"}[ev.Reason]
		fmt.Fprintf(&b, "⚪ <b>CLOSED</b>: %s (%s; it may still be down)\n", name, why)
	default:
		fmt.Fprintf(&b, "🔔 Test notification from Signal for %s\n", name)
	}
	if ev.CheckURL != "" {
		fmt.Fprintf(&b, "%s\n", e(ev.CheckURL, 150))
	}
	switch ev.Kind {
	case EventOpened:
		fmt.Fprintf(&b, "Failing from: %s\n", e(LocationsText(ev.Locations), 150))
		if ev.Cause != "" {
			fmt.Fprintf(&b, "Error: %s\n", e(ev.Cause, 300))
		}
	case EventResolved:
		if ev.ResolvedAt != nil && !ev.OpenedAt.IsZero() {
			fmt.Fprintf(&b, "Down for %s\n", ev.ResolvedAt.Sub(ev.OpenedAt).Round(time.Second))
		}
	}
	if ev.Link != "" && len(ev.Link) <= 300 {
		fmt.Fprintf(&b, `<a href="%s">Open in Signal</a>`, html.EscapeString(ev.Link))
	}
	return b.String()
}

// Webhook posts ev as JSON. With a secret, the request carries
// X-Signal-Timestamp and X-Signal-Signature: sha256=HMAC(secret,
// timestamp + "." + body), so the receiver can verify and reject replays.
func (s *Sender) Webhook(ctx context.Context, url, secret string, ev Event) error {
	body, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("invalid webhook URL: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "signal-webhook")
	req.Header.Set("X-Signal-Event", ev.Kind)
	if secret != "" {
		ts := strconv.FormatInt(time.Now().Unix(), 10)
		req.Header.Set("X-Signal-Timestamp", ts)
		req.Header.Set("X-Signal-Signature", "sha256="+Sign(secret, ts, body))
	}
	resp, err := s.webhook.Do(req)
	if err != nil {
		if errors.Is(err, check.ErrPrivateTarget) {
			return errors.New("blocked: webhook address is not public")
		}
		return fmt.Errorf("webhook: %v", err)
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("webhook: HTTP %d", resp.StatusCode)
	}
	return nil
}

// Sign returns the hex HMAC-SHA256 of timestamp + "." + body.
func Sign(secret, timestamp string, body []byte) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(timestamp + "."))
	m.Write(body)
	return hex.EncodeToString(m.Sum(nil))
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "") + "…"
}
