package store

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/niklucky/signal/internal/alert"
)

// Channel kinds.
const (
	ChannelTelegram = "telegram"
	ChannelWebhook  = "webhook"
)

// Channel is a notification channel of an org. Secrets in Config are
// encrypted.
type Channel struct {
	ID        int64
	OrgID     int64
	Name      string
	Kind      string
	Telegram  alert.TelegramConfig
	Webhook   alert.WebhookConfig
	CreatedAt time.Time
}

func (c Channel) configJSON() ([]byte, error) {
	switch c.Kind {
	case ChannelTelegram:
		return json.Marshal(c.Telegram)
	case ChannelWebhook:
		return json.Marshal(c.Webhook)
	}
	return nil, errors.New("unknown channel kind")
}

const channelCols = `id, org_id, name, kind, config, created_at`

func scanChannel(row interface{ Scan(...any) error }) (Channel, error) {
	var c Channel
	var cfg []byte
	if err := row.Scan(&c.ID, &c.OrgID, &c.Name, &c.Kind, &cfg, &c.CreatedAt); err != nil {
		return c, err
	}
	switch c.Kind {
	case ChannelTelegram:
		return c, json.Unmarshal(cfg, &c.Telegram)
	case ChannelWebhook:
		return c, json.Unmarshal(cfg, &c.Webhook)
	}
	return c, nil
}

// MaxChannels bounds channels per org.
const MaxChannels = 50

// CreateChannel adds a channel to c.OrgID.
func (s *Store) CreateChannel(ctx context.Context, c Channel) (Channel, error) {
	cfg, err := c.configJSON()
	if err != nil {
		return c, err
	}
	created, err := scanChannel(s.pool.QueryRow(ctx, `
		INSERT INTO notification_channels (org_id, name, kind, config)
		SELECT $1, $2, $3, $4
		WHERE (SELECT count(*) FROM notification_channels WHERE org_id = $1) < $5
		RETURNING `+channelCols, c.OrgID, c.Name, c.Kind, cfg, MaxChannels))
	if errors.Is(err, pgx.ErrNoRows) {
		return c, errors.New("too many channels")
	}
	return created, err
}

// UpdateChannel saves a channel of c.OrgID (its kind never changes).
func (s *Store) UpdateChannel(ctx context.Context, c Channel) error {
	cfg, err := c.configJSON()
	if err != nil {
		return err
	}
	tag, err := s.pool.Exec(ctx, `UPDATE notification_channels SET name = $3, config = $4
		WHERE id = $1 AND org_id = $2 AND kind = $5`, c.ID, c.OrgID, c.Name, cfg, c.Kind)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}

// GetChannel returns a channel of orgID.
func (s *Store) GetChannel(ctx context.Context, orgID, id int64) (Channel, error) {
	c, err := scanChannel(s.pool.QueryRow(ctx, `SELECT `+channelCols+` FROM notification_channels WHERE id = $1 AND org_id = $2`, id, orgID))
	return c, notFound(err)
}

// ListChannels returns the org's channels.
func (s *Store) ListChannels(ctx context.Context, orgID int64) ([]Channel, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+channelCols+` FROM notification_channels WHERE org_id = $1 ORDER BY name, id`, orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Channel
	for rows.Next() {
		c, err := scanChannel(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// DeleteChannel deletes a channel of orgID (and its pending notifications).
func (s *Store) DeleteChannel(ctx context.Context, orgID, id int64) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM notification_channels WHERE id = $1 AND org_id = $2`, id, orgID)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}

// AlertRule is a check's alert rule. No channels means no alerts.
type AlertRule struct {
	CheckID    int64
	ChannelIDs []int64
	Failures   int
	Locations  int
}

// DefaultAlertRule is used for checks without a saved rule.
func DefaultAlertRule(checkID int64) AlertRule {
	return AlertRule{CheckID: checkID, Failures: 2, Locations: 2}
}

// GetAlertRule returns the rule of a check of orgID (the default if none).
func (s *Store) GetAlertRule(ctx context.Context, orgID, checkID int64) (AlertRule, error) {
	r := DefaultAlertRule(checkID)
	err := s.pool.QueryRow(ctx, `
		SELECT ar.channel_ids, ar.failures, ar.locations FROM alert_rules ar JOIN checks c ON c.id = ar.check_id
		WHERE ar.check_id = $1 AND c.org_id = $2`, checkID, orgID).Scan(&r.ChannelIDs, &r.Failures, &r.Locations)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, nil
	}
	return r, err
}

// SetAlertRule saves the rule of a check of orgID. Channel IDs that are not
// the org's are dropped.
func (s *Store) SetAlertRule(ctx context.Context, orgID int64, r AlertRule) error {
	return setAlertRule(ctx, s.pool, orgID, r)
}

// querier is a pool or a transaction.
type querier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func setAlertRule(ctx context.Context, q querier, orgID int64, r AlertRule) error {
	tag, err := q.Exec(ctx, `
		INSERT INTO alert_rules (check_id, channel_ids, failures, locations)
		SELECT c.id,
		       coalesce((SELECT array_agg(n.id ORDER BY n.id) FROM notification_channels n WHERE n.org_id = $2 AND n.id = ANY ($3)), '{}'),
		       $4, $5
		FROM checks c WHERE c.id = $1 AND c.org_id = $2
		ON CONFLICT (check_id) DO UPDATE
		SET channel_ids = EXCLUDED.channel_ids, failures = EXCLUDED.failures, locations = EXCLUDED.locations, updated_at = now()`,
		r.CheckID, orgID, nonNilInt(r.ChannelIDs), r.Failures, r.Locations)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}

func nonNilInt(s []int64) []int64 {
	if s == nil {
		return []int64{}
	}
	return s
}

// Incident is a period a check was confirmed down.
type Incident struct {
	ID          int64
	CheckID     int64
	CheckName   string
	OpenedAt    time.Time
	ResolvedAt  *time.Time
	CloseReason string
	Cause       string
	Locations   []string
}

// AlertTarget is a check with an alert rule, for the evaluator.
type AlertTarget struct {
	CheckID         int64
	OrgID           int64
	Enabled         bool
	IntervalSeconds int
	Rule            AlertRule
	Open            *Incident
	// EvidenceSince: only runs after this count. It is the latest of the
	// check's last change (edit, pause/resume), the rule's last change and
	// the last incident's close, so old failures cannot reopen an incident
	// or page for a changed target.
	EvidenceSince time.Time
}

// AlertTargets returns enabled checks whose rule has channels, and checks
// with an open incident (so it can be resolved or closed).
func (s *Store) AlertTargets(ctx context.Context) ([]AlertTarget, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT c.id, c.org_id, c.enabled, c.interval_seconds, ar.channel_ids, ar.failures, ar.locations,
		       greatest(c.updated_at, ar.updated_at,
		                coalesce((SELECT max(p.resolved_at) FROM incidents p WHERE p.check_id = c.id), '-infinity')),
		       i.id, i.opened_at, i.cause, i.locations
		FROM checks c
		JOIN alert_rules ar ON ar.check_id = c.id
		LEFT JOIN incidents i ON i.check_id = c.id AND i.resolved_at IS NULL
		WHERE (c.enabled AND cardinality(ar.channel_ids) > 0) OR i.id IS NOT NULL
		ORDER BY c.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AlertTarget
	for rows.Next() {
		var t AlertTarget
		var iid *int64
		var opened *time.Time
		var cause *string
		var locs []string
		if err := rows.Scan(&t.CheckID, &t.OrgID, &t.Enabled, &t.IntervalSeconds, &t.Rule.ChannelIDs, &t.Rule.Failures, &t.Rule.Locations,
			&t.EvidenceSince, &iid, &opened, &cause, &locs); err != nil {
			return nil, err
		}
		t.Rule.CheckID = t.CheckID
		if iid != nil {
			t.Open = &Incident{ID: *iid, CheckID: t.CheckID, OpenedAt: *opened, Cause: *cause, Locations: locs}
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// onlineWithin is how recently an agent must have checked in to count as
// expected to run its checks.
const onlineWithin = 3 * time.Minute

// ExpectedLocations returns how many locations are expected to run a
// check: those of online agents assigned to it (by org, region and, for
// browser checks, capability).
func (s *Store) ExpectedLocations(ctx context.Context, checkID int64) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx, `
		SELECT count(DISTINCT CASE WHEN a.region <> '' THEN a.region ELSE 'agent ' || a.name END)
		FROM checks c JOIN agents a ON (a.org_id = c.org_id OR a.org_id IS NULL)
		WHERE c.id = $1 AND a.last_seen_at > now() - $2::interval
		  AND (cardinality(c.regions) = 0 OR a.region = ANY (c.regions))
		  AND (c.type <> 'browser' OR 'browser' = ANY (a.capabilities))`, checkID, onlineWithin.String()).Scan(&n)
	return n, err
}

// RecentRuns returns each agent's newest runs of a check (at most perAgent
// per agent) since a time, grouped by agent and newest first. Location is
// the agent's region, or "agent <name>" when it has none.
func (s *Store) RecentRuns(ctx context.Context, checkID int64, since time.Time, perAgent int) ([]alert.Run, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT agent_id, location, ok, error FROM (
			SELECT r.agent_id, CASE WHEN a.region <> '' THEN a.region ELSE 'agent ' || a.name END AS location,
			       r.ok, r.error, r.started_at,
			       row_number() OVER (PARTITION BY r.agent_id ORDER BY r.started_at DESC) AS n
			FROM results r JOIN agents a ON a.id = r.agent_id
			WHERE r.check_id = $1 AND r.started_at > $2
		) x WHERE n <= $3
		ORDER BY agent_id, started_at DESC`, checkID, since, perAgent)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []alert.Run
	for rows.Next() {
		var r alert.Run
		if err := rows.Scan(&r.AgentID, &r.Location, &r.OK, &r.Error); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// lockCheckIncidents serializes incident changes of one check across
// evaluators and requests.
func lockCheckIncidents(ctx context.Context, tx pgx.Tx, checkID int64) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('signal.incidents'), ($1 % 2147483647)::int)`, checkID)
	return err
}

// OpenIncident opens an incident for a check and queues an "opened"
// notification for each channel of its rule. Nothing happens if an
// incident is open, or if one closed after evidenceSince: the verdict was
// made from runs that a newer decision already superseded.
func (s *Store) OpenIncident(ctx context.Context, checkID int64, cause string, locations []string, evidenceSince time.Time) (*Incident, error) {
	var inc *Incident
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := lockCheckIncidents(ctx, tx, checkID); err != nil {
			return err
		}
		var stale bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM incidents WHERE check_id = $1 AND (resolved_at IS NULL OR resolved_at > $2))`,
			checkID, evidenceSince).Scan(&stale); err != nil || stale {
			return err
		}
		var i Incident
		var channels []int64
		var checkURL string
		err := tx.QueryRow(ctx, `
			INSERT INTO incidents (check_id, cause, locations, channel_ids)
			SELECT c.id, $2, $3,
			       coalesce((SELECT array_agg(n.id ORDER BY n.id) FROM notification_channels n
			                 WHERE n.org_id = c.org_id AND n.id = ANY (ar.channel_ids)), '{}')
			FROM checks c JOIN alert_rules ar ON ar.check_id = c.id WHERE c.id = $1
			RETURNING id, check_id, opened_at, cause, locations, channel_ids,
			          (SELECT name FROM checks WHERE id = $1), (SELECT coalesce(config->>'url', '') FROM checks WHERE id = $1)`,
			checkID, cause, nonNil(locations)).
			Scan(&i.ID, &i.CheckID, &i.OpenedAt, &i.Cause, &i.Locations, &channels, &i.CheckName, &checkURL)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil // the check or its rule is gone
		}
		if err != nil {
			return err
		}
		inc = &i
		ev := alert.Event{Kind: alert.EventOpened, CheckID: checkID, CheckName: i.CheckName, CheckURL: checkURL,
			IncidentID: i.ID, OpenedAt: i.OpenedAt, Cause: i.Cause, Locations: i.Locations}
		return queueNotifications(ctx, tx, i.ID, channels, ev)
	})
	return inc, err
}

// ResolveIncident closes an open incident for a reason and queues a
// "resolved" notification for the channels told it opened. It reports
// whether the incident was open.
func (s *Store) ResolveIncident(ctx context.Context, incidentID int64, reason string) (bool, error) {
	closed := false
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var checkID int64
		if err := tx.QueryRow(ctx, `SELECT check_id FROM incidents WHERE id = $1`, incidentID).Scan(&checkID); err != nil {
			return notFound(err)
		}
		if err := lockCheckIncidents(ctx, tx, checkID); err != nil {
			return err
		}
		var err error
		closed, err = closeIncident(ctx, tx, incidentID, reason)
		return err
	})
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	return closed, err
}

// closeIncident closes an open incident and queues its notifications;
// callers hold the check's incident lock.
func closeIncident(ctx context.Context, tx pgx.Tx, incidentID int64, reason string) (bool, error) {
	var i Incident
	var channels []int64
	var checkURL string
	err := tx.QueryRow(ctx, `
		UPDATE incidents i SET resolved_at = now(), close_reason = $2
		FROM checks c WHERE i.id = $1 AND i.resolved_at IS NULL AND c.id = i.check_id
		RETURNING i.id, i.check_id, c.name, coalesce(c.config->>'url', ''), i.opened_at, i.resolved_at, i.cause, i.locations, i.channel_ids`,
		incidentID, reason).Scan(&i.ID, &i.CheckID, &i.CheckName, &checkURL, &i.OpenedAt, &i.ResolvedAt, &i.Cause, &i.Locations, &channels)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	ev := alert.Event{Kind: alert.EventResolved, CheckID: i.CheckID, CheckName: i.CheckName, CheckURL: checkURL,
		IncidentID: i.ID, OpenedAt: i.OpenedAt, ResolvedAt: i.ResolvedAt, Reason: reason, Cause: i.Cause, Locations: i.Locations}
	return true, queueNotifications(ctx, tx, i.ID, channels, ev)
}

// CloseIncident closes an open incident of orgID by hand.
func (s *Store) CloseIncident(ctx context.Context, orgID, incidentID int64) error {
	var ok bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM incidents i JOIN checks c ON c.id = i.check_id
		WHERE i.id = $1 AND c.org_id = $2 AND i.resolved_at IS NULL)`, incidentID, orgID).Scan(&ok)
	if err != nil {
		return err
	}
	if !ok {
		return ErrNotFound
	}
	_, err = s.ResolveIncident(ctx, incidentID, alert.ReasonManual)
	return err
}

// queueNotifications adds one notification per channel that still exists
// in the event's check org, each carrying its message.
func queueNotifications(ctx context.Context, tx pgx.Tx, incidentID int64, channels []int64, ev alert.Event) error {
	if len(channels) == 0 {
		return nil
	}
	payload, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO notifications (org_id, channel_id, incident_key, event, payload)
		SELECT n.org_id, n.id, $1, $3, $4
		FROM notification_channels n JOIN checks c ON c.org_id = n.org_id
		WHERE c.id = $2 AND n.id = ANY ($5)`, incidentID, ev.CheckID, ev.Kind, payload, channels)
	return err
}

// ListIncidents returns the org's newest incidents (of one check if
// checkID > 0), open ones first.
func (s *Store) ListIncidents(ctx context.Context, orgID, checkID int64, limit int) ([]Incident, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT i.id, i.check_id, c.name, i.opened_at, i.resolved_at, i.close_reason, i.cause, i.locations
		FROM incidents i JOIN checks c ON c.id = i.check_id
		WHERE c.org_id = $1 AND ($2 = 0 OR i.check_id = $2)
		ORDER BY i.resolved_at IS NOT NULL, i.opened_at DESC
		LIMIT $3`, orgID, checkID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Incident
	for rows.Next() {
		var i Incident
		if err := rows.Scan(&i.ID, &i.CheckID, &i.CheckName, &i.OpenedAt, &i.ResolvedAt, &i.CloseReason, &i.Cause, &i.Locations); err != nil {
			return nil, err
		}
		out = append(out, i)
	}
	return out, rows.Err()
}

// Notification is a claimed delivery.
type Notification struct {
	ID int64
	// Attempt is this claim's attempt number; completions must quote it.
	Attempt int
	Event   alert.Event
	Channel Channel
}

// NotificationLease hides a claimed notification from other workers. It
// must exceed the longest send (sends time out well before).
const NotificationLease = time.Minute

// ClaimNotifications leases up to limit due notifications, at most one per
// channel (a slow channel cannot hold up others), and never a "resolved"
// while that incident's "opened" to the same channel is still pending, so
// a channel cannot hear RECOVERED before DOWN.
func (s *Store) ClaimNotifications(ctx context.Context, limit int) ([]Notification, error) {
	rows, err := s.pool.Query(ctx, `
		WITH candidates AS (
			SELECT id FROM (
				SELECT n.id, n.next_attempt_at,
				       row_number() OVER (PARTITION BY n.channel_id ORDER BY n.next_attempt_at, n.id) AS rn
				FROM notifications n
				WHERE n.status = 'pending' AND n.next_attempt_at <= now()
				  AND NOT (n.event = 'resolved' AND EXISTS (
				        SELECT 1 FROM notifications o
				        WHERE o.incident_key = n.incident_key AND o.channel_id = n.channel_id
				          AND o.event = 'opened' AND o.status = 'pending'))
			) x WHERE rn = 1
			ORDER BY next_attempt_at
			LIMIT $1
		), due AS (
			SELECT n.id FROM notifications n JOIN candidates USING (id)
			WHERE n.status = 'pending' AND n.next_attempt_at <= now()
			FOR UPDATE OF n SKIP LOCKED
		), claimed AS (
			UPDATE notifications n SET attempts = n.attempts + 1, next_attempt_at = now() + $2::interval
			FROM due WHERE n.id = due.id
			RETURNING n.id, n.attempts, n.payload, n.channel_id
		)
		SELECT cl.id, cl.attempts, cl.payload, ch.id, ch.org_id, ch.name, ch.kind, ch.config, ch.created_at
		FROM claimed cl JOIN notification_channels ch ON ch.id = cl.channel_id`, limit, NotificationLease.String())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Notification
	for rows.Next() {
		var n Notification
		var payload, cfg []byte
		if err := rows.Scan(&n.ID, &n.Attempt, &payload,
			&n.Channel.ID, &n.Channel.OrgID, &n.Channel.Name, &n.Channel.Kind, &cfg, &n.Channel.CreatedAt); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(payload, &n.Event); err != nil {
			return nil, err
		}
		switch n.Channel.Kind {
		case ChannelTelegram:
			err = json.Unmarshal(cfg, &n.Channel.Telegram)
		case ChannelWebhook:
			err = json.Unmarshal(cfg, &n.Channel.Webhook)
		}
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// NotificationSent marks a delivery done, if attempt still owns it.
func (s *Store) NotificationSent(ctx context.Context, id int64, attempt int) error {
	_, err := s.pool.Exec(ctx, `UPDATE notifications SET status = 'sent', sent_at = now(), last_error = ''
		WHERE id = $1 AND attempts = $2 AND status = 'pending'`, id, attempt)
	return err
}

// NotificationFailed records a failed attempt (if it still owns the row):
// retried after retryIn (by the database clock, like claiming), or given
// up on when giveUp.
func (s *Store) NotificationFailed(ctx context.Context, id int64, attempt int, msg string, retryIn time.Duration, giveUp bool) error {
	if giveUp {
		_, err := s.pool.Exec(ctx, `UPDATE notifications SET status = 'failed', last_error = $3
			WHERE id = $1 AND attempts = $2 AND status = 'pending'`, id, attempt, msg)
		return err
	}
	_, err := s.pool.Exec(ctx, `UPDATE notifications SET next_attempt_at = now() + $4::interval, last_error = $3
		WHERE id = $1 AND attempts = $2 AND status = 'pending'`, id, attempt, msg, retryIn.String())
	return err
}

// DeliveryStatus summarizes an incident's notifications for the UI.
type DeliveryStatus struct {
	ChannelName string
	Event       string
	Status      string
	Attempts    int
	LastError   string
}

// IncidentDeliveries returns the notifications of an incident of orgID.
func (s *Store) IncidentDeliveries(ctx context.Context, orgID, incidentID int64) ([]DeliveryStatus, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT ch.name, n.event, n.status, n.attempts, n.last_error
		FROM notifications n JOIN notification_channels ch ON ch.id = n.channel_id
		WHERE n.incident_key = $1 AND n.org_id = $2
		ORDER BY n.id`, incidentID, orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DeliveryStatus
	for rows.Next() {
		var d DeliveryStatus
		if err := rows.Scan(&d.ChannelName, &d.Event, &d.Status, &d.Attempts, &d.LastError); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// DeleteOldNotifications removes delivered or failed notifications older
// than a time.
func (s *Store) DeleteOldNotifications(ctx context.Context, before time.Time) (int64, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM notifications WHERE status <> 'pending' AND created_at < $1`, before)
	return tag.RowsAffected(), err
}
