package server

import (
	"context"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"github.com/niklucky/signal/internal/alert"
	"github.com/niklucky/signal/internal/secret"
	"github.com/niklucky/signal/internal/store"
)

// Alerting schedule (variables so tests can shorten them).
var (
	evaluateEvery = 15 * time.Second
	deliverEvery  = time.Second // how soon an idle delivery worker looks again
	// retryDelays are the waits after each failed delivery attempt; after
	// the last one the notification is given up on.
	retryDelays = []time.Duration{30 * time.Second, 2 * time.Minute, 10 * time.Minute, 30 * time.Minute, time.Hour, 3 * time.Hour}
)

// deliverWorkers sends notifications concurrently; each claims the next
// one as soon as it is free (store.ClaimNotification takes turns between
// orgs and caps each org's sends in flight).
const deliverWorkers = 8

// RunAlerts evaluates alert rules and delivers notifications until ctx is
// cancelled. Evaluation and delivery run independently, so slow or hanging
// destinations cannot hold up incident decisions.
func (s *Server) RunAlerts(ctx context.Context) {
	for range deliverWorkers {
		go s.deliveryWorker(ctx)
	}
	s.every(ctx, evaluateEvery, func() { s.EvaluateAlerts(ctx, time.Now()) })
}

func (s *Server) every(ctx context.Context, d time.Duration, f func()) {
	t := time.NewTicker(d)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			f()
		}
	}
}

// EvaluateAlerts opens and closes incidents from recent runs. Transitions
// are serialized per check in the database and verdicts based on runs that
// a newer decision superseded are dropped, so concurrent evaluators (e.g.
// two replicas) cannot notify twice.
func (s *Server) EvaluateAlerts(ctx context.Context, now time.Time) {
	targets, err := s.store.AlertTargets(ctx)
	if err != nil {
		slog.Error("alert evaluation failed", "err", err)
		return
	}
	for _, t := range targets {
		if !t.Enabled {
			// A paused check reports nothing: close its incident, saying why.
			if t.Open != nil {
				s.closeIncident(ctx, t, alert.ReasonPaused, nil)
			}
			continue
		}
		// Look back far enough for Failures runs per agent (plus slack for
		// agents that report late), but never before EvidenceSince. Both
		// are server times (when results arrived).
		window := max(time.Duration(t.IntervalSeconds*(t.Rule.Failures+2))*time.Second, 3*time.Minute)
		runs, last, err := s.store.RecentRuns(ctx, t.CheckID, t.EvidenceSince, window, t.Rule.Failures)
		if err != nil {
			slog.Error("alert evaluation failed", "check_id", t.CheckID, "err", err)
			continue
		}
		expected, err := s.store.ExpectedLocations(ctx, t.CheckID)
		if err != nil {
			slog.Error("alert evaluation failed", "check_id", t.CheckID, "err", err)
			continue
		}
		verdict := store.Verdict{CheckUpdated: t.CheckUpdated, RuleUpdated: t.RuleUpdated, EvidenceSince: t.EvidenceSince, LastReceived: last}
		v := alert.Evaluate(alert.Rule{Failures: t.Rule.Failures, Locations: t.Rule.Locations}, runs, expected)
		switch {
		case t.Open == nil && v.Down && len(t.Rule.ChannelIDs) > 0:
			inc, err := s.store.OpenIncident(ctx, t.CheckID, clip(v.Cause, maxErrorLen), v.Failing, verdict)
			if err != nil {
				slog.Error("opening incident failed", "check_id", t.CheckID, "err", err)
			} else if inc != nil {
				slog.Info("incident opened", "check_id", t.CheckID, "incident_id", inc.ID, "locations", v.Failing)
			}
		case t.Open != nil && v.RecoveredFrom(t.Open.Locations):
			s.closeIncident(ctx, t, alert.ReasonRecovered, &verdict)
		}
	}
}

func (s *Server) closeIncident(ctx context.Context, t store.AlertTarget, reason string, v *store.Verdict) {
	if ok, err := s.store.ResolveIncident(ctx, t.Open.ID, reason, v); err != nil {
		slog.Error("closing incident failed", "check_id", t.CheckID, "err", err)
	} else if ok {
		slog.Info("incident closed", "check_id", t.CheckID, "incident_id", t.Open.ID, "reason", reason)
	}
}

// DeliverNotifications sends due notifications with a pool of workers and
// returns when none is left to claim. Failures are retried with backoff.
// (Tests drive it directly; RunAlerts keeps workers running instead.)
func (s *Server) DeliverNotifications(ctx context.Context) {
	var wg sync.WaitGroup
	for range deliverWorkers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil && s.deliverOne(ctx) {
			}
		}()
	}
	wg.Wait()
}

// deliverOne claims and sends one notification, reporting whether there
// was one.
func (s *Server) deliverOne(ctx context.Context) bool {
	n, err := s.store.ClaimNotification(ctx)
	if err != nil {
		slog.Error("claiming notifications failed", "err", err)
		return false
	}
	if n == nil {
		return false
	}
	s.deliver(ctx, *n)
	return true
}

// deliveryWorker runs until ctx ends: it sends while there is work and
// looks again shortly when there is none, so a slow send occupies only its
// own worker and never holds up the others.
func (s *Server) deliveryWorker(ctx context.Context) {
	for ctx.Err() == nil {
		if s.deliverOne(ctx) {
			continue
		}
		select {
		case <-ctx.Done():
		case <-time.After(deliverEvery):
		}
	}
}

func (s *Server) deliver(ctx context.Context, n store.Notification) {
	// Sends time out well within the lease (see store.NotificationLease).
	sendCtx, cancel := context.WithTimeout(ctx, store.NotificationLease/2)
	defer cancel()
	err := s.send(sendCtx, n.Channel, s.withLink(n.Event))
	if err == nil {
		if err := s.store.NotificationSent(ctx, n.ID, n.Attempt); err != nil {
			slog.Error("recording notification failed", "err", err)
		}
		return
	}
	giveUp := n.Attempt > len(retryDelays)
	var retryIn time.Duration
	if !giveUp {
		retryIn = retryDelays[n.Attempt-1]
	}
	slog.Warn("notification failed", "notification_id", n.ID, "channel_id", n.Channel.ID, "attempt", n.Attempt, "err", err)
	if err := s.store.NotificationFailed(ctx, n.ID, n.Attempt, clip(err.Error(), 500), retryIn, giveUp); err != nil {
		slog.Error("recording notification failed", "err", err)
	}
}

// withLink adds the check's page to an event.
func (s *Server) withLink(ev alert.Event) alert.Event {
	if ev.Kind != alert.EventTest && ev.Reason != alert.ReasonDeleted {
		ev.Link = s.cfg.BaseURL + "/checks/" + strconv.FormatInt(ev.CheckID, 10)
	}
	return ev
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
