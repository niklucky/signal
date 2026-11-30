package server

import (
	"context"
	"log/slog"
	"strconv"
	"time"

	"github.com/niklucky/signal/internal/alert"
	"github.com/niklucky/signal/internal/secret"
	"github.com/niklucky/signal/internal/store"
)

// Alerting schedule (variables so tests can shorten them).
var (
	evaluateEvery = 15 * time.Second
	deliverEvery  = 5 * time.Second
	// retryDelays are the waits after each failed delivery attempt; after
	// the last one the notification is given up on.
	retryDelays = []time.Duration{30 * time.Second, 2 * time.Minute, 10 * time.Minute, 30 * time.Minute, time.Hour, 3 * time.Hour}
)

// RunAlerts evaluates alert rules and delivers notifications until ctx is
// cancelled.
func (s *Server) RunAlerts(ctx context.Context) {
	eval := time.NewTicker(evaluateEvery)
	defer eval.Stop()
	deliver := time.NewTicker(deliverEvery)
	defer deliver.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-eval.C:
			s.EvaluateAlerts(ctx, time.Now())
		case <-deliver.C:
			s.DeliverNotifications(ctx)
		}
	}
}

// EvaluateAlerts opens and resolves incidents from recent results.
// Opening and resolving are idempotent, so running it concurrently (e.g.
// two server replicas) cannot notify twice.
func (s *Server) EvaluateAlerts(ctx context.Context, now time.Time) {
	targets, err := s.store.AlertTargets(ctx)
	if err != nil {
		slog.Error("alert evaluation failed", "err", err)
		return
	}
	for _, t := range targets {
		if !t.Enabled {
			// A paused check reports nothing; close its incident.
			if t.Open != nil {
				s.resolve(ctx, t)
			}
			continue
		}
		// Look back far enough for Failures runs per agent, plus slack for
		// agents that report late.
		window := time.Duration(t.IntervalSeconds*(t.Rule.Failures+2)) * time.Second
		window = max(window, 3*time.Minute)
		runs, err := s.store.RecentRuns(ctx, t.CheckID, now.Add(-window), t.Rule.Failures)
		if err != nil {
			slog.Error("alert evaluation failed", "check_id", t.CheckID, "err", err)
			continue
		}
		v := alert.Evaluate(alert.Rule{Failures: t.Rule.Failures, Locations: t.Rule.Locations}, runs)
		switch {
		case t.Open == nil && v.Down && len(t.Rule.ChannelIDs) > 0:
			inc, err := s.store.OpenIncident(ctx, t.CheckID, clip(v.Cause, maxErrorLen), v.Failing)
			if err != nil {
				slog.Error("opening incident failed", "check_id", t.CheckID, "err", err)
			} else if inc != nil {
				slog.Info("incident opened", "check_id", t.CheckID, "incident_id", inc.ID, "locations", v.Failing)
			}
		case t.Open != nil && v.Recovered:
			s.resolve(ctx, t)
		}
	}
}

func (s *Server) resolve(ctx context.Context, t store.AlertTarget) {
	if ok, err := s.store.ResolveIncident(ctx, t.Open.ID); err != nil {
		slog.Error("resolving incident failed", "check_id", t.CheckID, "err", err)
	} else if ok {
		slog.Info("incident resolved", "check_id", t.CheckID, "incident_id", t.Open.ID)
	}
}

// DeliverNotifications sends due notifications, retrying failures with
// backoff.
func (s *Server) DeliverNotifications(ctx context.Context) {
	for {
		batch, err := s.store.ClaimNotifications(ctx, 20)
		if err != nil {
			slog.Error("claiming notifications failed", "err", err)
			return
		}
		if len(batch) == 0 {
			return
		}
		for _, n := range batch {
			err := s.send(ctx, n.Channel, s.event(n))
			if err == nil {
				if err := s.store.NotificationSent(ctx, n.ID); err != nil {
					slog.Error("recording notification failed", "err", err)
				}
				continue
			}
			giveUp := n.Attempts > len(retryDelays)
			var retryIn time.Duration
			if !giveUp {
				retryIn = retryDelays[n.Attempts-1]
			}
			slog.Warn("notification failed", "notification_id", n.ID, "channel_id", n.Channel.ID, "attempt", n.Attempts, "err", err)
			if err := s.store.NotificationFailed(ctx, n.ID, clip(err.Error(), 500), retryIn, giveUp); err != nil {
				slog.Error("recording notification failed", "err", err)
			}
		}
		if ctx.Err() != nil {
			return
		}
	}
}

func (s *Server) event(n store.Notification) alert.Event {
	return alert.Event{
		Kind: n.Event, CheckID: n.CheckID, CheckName: n.CheckName, CheckURL: n.CheckURL,
		IncidentID: n.Incident.ID, OpenedAt: n.Incident.OpenedAt, ResolvedAt: n.Incident.ResolvedAt,
		Cause: n.Incident.Cause, Locations: n.Incident.Locations,
		Link: s.cfg.BaseURL + "/checks/" + strconv.FormatInt(n.CheckID, 10),
	}
}

// send delivers an event through a channel, decrypting its secrets.
func (s *Server) send(ctx context.Context, ch store.Channel, ev alert.Event) error {
	switch ch.Kind {
	case store.ChannelTelegram:
		token, err := s.reveal(ch.Telegram.BotToken)
		if err != nil {
			return err
		}
		return s.sender.Telegram(ctx, token, ch.Telegram.ChatID, ev)
	case store.ChannelWebhook:
		key, err := s.reveal(ch.Webhook.Secret)
		if err != nil {
			return err
		}
		return s.sender.Webhook(ctx, ch.Webhook.URL, key, ev)
	}
	return nil
}

// reveal decrypts a stored secret ("" stays "").
func (s *Server) reveal(v string) (string, error) {
	if v == "" || !secret.IsEncrypted(v) {
		return v, nil
	}
	return s.box.Decrypt(v)
}
