package server

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/niklucky/signal/internal/alert"
	"github.com/niklucky/signal/internal/store"
)

type alertsData struct {
	Channels  []store.Channel
	Incidents []store.Incident
}

func (s *Server) handleAlerts(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	orgID := sessionFrom(ctx).Org.ID
	channels, err := s.store.ListChannels(ctx, orgID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	incidents, err := s.store.ListIncidents(ctx, orgID, 0, 50)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, "alerts", "Alerts", "alerts", alertsData{Channels: channels, Incidents: incidents})
}

// channelForm is the add/edit form of a channel. Secrets are never sent
// back: HasSecret says one is stored and is kept when left empty.
type channelForm struct {
	ID        int64
	Kind      string
	Name      string
	ChatID    string
	BotName   string
	URL       string
	HasToken  bool
	HasSecret bool
	Chats     []alert.TelegramChat
	Errors    []string
}

func formFromChannel(c store.Channel) channelForm {
	return channelForm{ID: c.ID, Kind: c.Kind, Name: c.Name, ChatID: c.Telegram.ChatID, BotName: c.Telegram.BotName,
		URL: c.Webhook.URL, HasToken: c.Telegram.BotToken != "", HasSecret: c.Webhook.Secret != ""}
}

func (s *Server) renderChannel(w http.ResponseWriter, r *http.Request, status int, f channelForm) {
	title := "New channel"
	if f.ID != 0 {
		title = f.Name
	}
	w.Header().Set("Cache-Control", "no-store")
	s.render(w, r, status, "channel", title, "alerts", f)
}

func (s *Server) handleNewChannel(w http.ResponseWriter, r *http.Request) {
	kind := r.URL.Query().Get("kind")
	if kind != store.ChannelWebhook {
		kind = store.ChannelTelegram
	}
	s.renderChannel(w, r, http.StatusOK, channelForm{Kind: kind})
}

func (s *Server) channelFromPath(w http.ResponseWriter, r *http.Request) (store.Channel, bool) {
	id, ok := pathID(r)
	if !ok {
		s.notFound(w, r)
		return store.Channel{}, false
	}
	c, err := s.store.GetChannel(r.Context(), sessionFrom(r.Context()).Org.ID, id)
	if err != nil {
		s.storeErr(w, r, err)
		return c, false
	}
	return c, true
}

func (s *Server) handleEditChannel(w http.ResponseWriter, r *http.Request) {
	c, ok := s.channelFromPath(w, r)
	if !ok {
		return
	}
	s.renderChannel(w, r, http.StatusOK, formFromChannel(c))
}

// parseChannel reads the posted channel form over existing (nil when new).
func (s *Server) parseChannel(ctx context.Context, r *http.Request, existing *store.Channel) (channelForm, store.Channel, error) {
	r.Body = http.MaxBytesReader(nil, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil {
		return channelForm{}, store.Channel{}, err
	}
	pf := r.PostForm
	c := store.Channel{Name: strings.TrimSpace(pf.Get("name")), Kind: pf.Get("kind")}
	if existing != nil {
		c.ID, c.Kind, c.Telegram, c.Webhook = existing.ID, existing.Kind, existing.Telegram, existing.Webhook
	}
	f := channelForm{ID: c.ID, Kind: c.Kind, Name: c.Name}
	var problems []string
	if c.Name == "" || len(c.Name) > 100 {
		problems = append(problems, "name is required (max 100 characters)")
	}
	switch c.Kind {
	case store.ChannelTelegram:
		c.Telegram.ChatID = strings.TrimSpace(pf.Get("chat_id"))
		f.ChatID = c.Telegram.ChatID
		if c.Telegram.ChatID != "" && !validChatID(c.Telegram.ChatID) {
			problems = append(problems, "chat ID must be a number (or @channelname)")
		}
		if token := strings.TrimSpace(pf.Get("bot_token")); token != "" {
			// Verify the token with Telegram before keeping it.
			name, err := s.sender.TelegramBot(ctx, token)
			if err != nil {
				problems = append(problems, "the bot token did not work: "+err.Error())
			} else if enc, err := s.box.Encrypt(token); err != nil {
				return f, c, err
			} else {
				c.Telegram.BotToken, c.Telegram.BotName = enc, name
			}
		}
		if c.Telegram.BotToken == "" {
			problems = append(problems, "bot token is required")
		}
		f.HasToken, f.BotName = c.Telegram.BotToken != "", c.Telegram.BotName
	case store.ChannelWebhook:
		c.Webhook.URL = strings.TrimSpace(pf.Get("url"))
		f.URL = c.Webhook.URL
		if err := validateWebhookURL(c.Webhook.URL); err != nil {
			problems = append(problems, err.Error())
		}
		switch {
		case pf.Get("clear_secret") == "1":
			c.Webhook.Secret = ""
		case pf.Get("secret") != "":
			if len(pf.Get("secret")) > 256 {
				problems = append(problems, "signing secret is too long (max 256)")
			} else if enc, err := s.box.Encrypt(pf.Get("secret")); err != nil {
				return f, c, err
			} else {
				c.Webhook.Secret = enc
			}
		}
		f.HasSecret = c.Webhook.Secret != ""
	default:
		problems = append(problems, "unknown channel type")
	}
	f.Errors = problems
	return f, c, nil
}

func validChatID(id string) bool {
	if strings.HasPrefix(id, "@") {
		return len(id) > 1 && len(id) <= 64 && !strings.ContainsAny(id, " /?#")
	}
	_, err := strconv.ParseInt(id, 10, 64)
	return err == nil
}

func validateWebhookURL(raw string) error {
	if raw == "" {
		return errors.New("webhook URL is required")
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return errors.New("webhook URL must be an http(s) URL")
	}
	if u.User != nil {
		return errors.New("credentials in the webhook URL are not allowed; use the signing secret")
	}
	if len(raw) > 2000 {
		return errors.New("webhook URL is too long")
	}
	return nil
}

func (s *Server) handleCreateChannel(w http.ResponseWriter, r *http.Request) {
	f, c, err := s.parseChannel(r.Context(), r, nil)
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if len(f.Errors) > 0 {
		s.renderChannel(w, r, http.StatusUnprocessableEntity, f)
		return
	}
	c.OrgID = sessionFrom(r.Context()).Org.ID
	created, err := s.store.CreateChannel(r.Context(), c)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if created.Kind == store.ChannelTelegram && created.Telegram.ChatID == "" {
		s.setFlash(w, "Bot connected. Send it a message (or add it to a group), then pick the chat below.")
	} else {
		s.setFlash(w, "Channel added. Send a test notification to check it.")
	}
	http.Redirect(w, r, "/alerts/channels/"+strconv.FormatInt(created.ID, 10), http.StatusSeeOther)
}

func (s *Server) handleUpdateChannel(w http.ResponseWriter, r *http.Request) {
	existing, ok := s.channelFromPath(w, r)
	if !ok {
		return
	}
	f, c, err := s.parseChannel(r.Context(), r, &existing)
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if len(f.Errors) > 0 {
		s.renderChannel(w, r, http.StatusUnprocessableEntity, f)
		return
	}
	c.OrgID = existing.OrgID
	if err := s.store.UpdateChannel(r.Context(), c); err != nil {
		s.storeErr(w, r, err)
		return
	}
	s.setFlash(w, "Channel saved.")
	http.Redirect(w, r, "/alerts/channels/"+strconv.FormatInt(c.ID, 10), http.StatusSeeOther)
}

func (s *Server) handleDeleteChannel(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	if err := s.store.DeleteChannel(r.Context(), sessionFrom(r.Context()).Org.ID, id); err != nil {
		s.storeErr(w, r, err)
		return
	}
	s.setFlash(w, "Channel deleted.")
	http.Redirect(w, r, "/alerts", http.StatusSeeOther)
}

// handleTestChannel sends a test notification right away and reports the
// outcome.
func (s *Server) handleTestChannel(w http.ResponseWriter, r *http.Request) {
	c, ok := s.channelFromPath(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	if c.Kind == store.ChannelTelegram && c.Telegram.ChatID == "" {
		s.setFlash(w, "Pick a chat first.")
	} else if err := s.send(ctx, c, alert.Event{Kind: alert.EventTest, CheckName: c.Name, Link: s.cfg.BaseURL + "/alerts"}); err != nil {
		s.setFlash(w, "Test failed: "+clip(err.Error(), 300))
	} else {
		s.setFlash(w, "Test notification sent.")
	}
	http.Redirect(w, r, "/alerts/channels/"+strconv.FormatInt(c.ID, 10), http.StatusSeeOther)
}

// handleFindChats lists chats that recently messaged the channel's bot.
func (s *Server) handleFindChats(w http.ResponseWriter, r *http.Request) {
	c, ok := s.channelFromPath(w, r)
	if !ok {
		return
	}
	f := formFromChannel(c)
	if c.Kind != store.ChannelTelegram {
		s.notFound(w, r)
		return
	}
	token, err := s.reveal(c.Telegram.BotToken)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	f.Chats, err = s.sender.TelegramChats(ctx, token)
	switch {
	case err != nil:
		f.Errors = []string{"Could not list chats: " + clip(err.Error(), 300)}
	case len(f.Chats) == 0:
		f.Errors = []string{"No chats yet. Send your bot a message (or add it to a group and post there), then try again."}
	}
	s.renderChannel(w, r, http.StatusOK, f)
}

// handleCloseIncident closes an open incident by hand (e.g. a location
// that failed stopped reporting, so it cannot show recovery).
func (s *Server) handleCloseIncident(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	if err := s.store.CloseIncident(r.Context(), sessionFrom(r.Context()).Org.ID, id); err != nil {
		s.storeErr(w, r, err)
		return
	}
	s.setFlash(w, "Incident closed.")
	back := r.PostFormValue("back")
	if !strings.HasPrefix(back, "/") || strings.HasPrefix(back, "//") {
		back = "/alerts"
	}
	http.Redirect(w, r, back, http.StatusSeeOther)
}
