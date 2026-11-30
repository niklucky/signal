package store

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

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
	tag, err := s.pool.Exec(ctx, `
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
	ID         int64
	CheckID    int64
	CheckName  string
	OpenedAt   time.Time
	ResolvedAt *time.Time
	Cause      string
	Locations  []string
}

// AlertTarget is a check with an alert rule, for the evaluator.
type AlertTarget struct {
	CheckID         int64
	OrgID           int64
	Enabled         bool
	IntervalSeconds int
	Rule            AlertRule
	Open            *Incident
}

// AlertTargets returns enabled checks whose rule has channels, with any
// open incident. Checks with an open incident are included even when they
// lost their channels or were paused, so the incident can be resolved.
func (s *Store) AlertTargets(ctx context.Context) ([]AlertTarget, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT c.id, c.org_id, c.enabled, c.interval_seconds, ar.channel_ids, ar.failures, ar.locations,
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
			&iid, &opened, &cause, &locs); err != nil {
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

// RecentRuns returns each agent's newest runs of a check (at most perAgent
// per agent) since a time, grouped by agent and newest first. Location is
// the agent's region, or its name when it has none.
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

// OpenIncident opens an incident for a check (unless one is open) and
// queues an "opened" notification for each of the rule's channels.
func (s *Store) OpenIncident(ctx context.Context, checkID int64, cause string, locations []string) (*Incident, error) {
	var inc *Incident
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var i Incident
		err := tx.QueryRow(ctx, `
			INSERT INTO incidents (check_id, cause, locations) VALUES ($1, $2, $3)
			ON CONFLICT (check_id) WHERE resolved_at IS NULL DO NOTHING
			RETURNING id, check_id, opened_at, cause, locations`, checkID, cause, nonNil(locations)).
			Scan(&i.ID, &i.CheckID, &i.OpenedAt, &i.Cause, &i.Locations)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil // already open
		}
		if err != nil {
			return err
		}
		inc = &i
		return queueNotifications(ctx, tx, i.ID, checkID, alert.EventOpened)
	})
	return inc, err
}

// ResolveIncident resolves an open incident and queues "resolved"
// notifications. It reports whether the incident was open.
func (s *Store) ResolveIncident(ctx context.Context, incidentID int64) (bool, error) {
	resolved := false
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var checkID int64
		err := tx.QueryRow(ctx, `UPDATE incidents SET resolved_at = now() WHERE id = $1 AND resolved_at IS NULL RETURNING check_id`,
			incidentID).Scan(&checkID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		resolved = true
		return queueNotifications(ctx, tx, incidentID, checkID, alert.EventResolved)
	})
	return resolved, err
}

// queueNotifications adds one notification per channel of the check's
// rule that still belongs to the check's org.
func queueNotifications(ctx context.Context, tx pgx.Tx, incidentID, checkID int64, event string) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO notifications (org_id, channel_id, incident_id, event)
		SELECT c.org_id, n.id, $1, $3
		FROM checks c JOIN alert_rules ar ON ar.check_id = c.id
		JOIN notification_channels n ON n.org_id = c.org_id AND n.id = ANY (ar.channel_ids)
		WHERE c.id = $2`, incidentID, checkID, event)
	return err
}

// ListIncidents returns the org's newest incidents (of one check if
// checkID > 0), open ones first.
func (s *Store) ListIncidents(ctx context.Context, orgID, checkID int64, limit int) ([]Incident, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT i.id, i.check_id, c.name, i.opened_at, i.resolved_at, i.cause, i.locations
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
		if err := rows.Scan(&i.ID, &i.CheckID, &i.CheckName, &i.OpenedAt, &i.ResolvedAt, &i.Cause, &i.Locations); err != nil {
			return nil, err
		}
		out = append(out, i)
	}
	return out, rows.Err()
}

// Notification is a queued delivery, with what is needed to send it.
type Notification struct {
	ID        int64
	Attempts  int
	Event     string
	Channel   Channel
	Incident  Incident
	CheckID   int64
	CheckName string
	CheckURL  string
}

// notificationLease is how long a claimed notification is hidden from
// other workers while it is being sent.
const notificationLease = 2 * time.Minute

// ClaimNotifications takes up to limit due notifications for sending,
// leasing them so that concurrent workers skip them.
func (s *Store) ClaimNotifications(ctx context.Context, limit int) ([]Notification, error) {
	rows, err := s.pool.Query(ctx, `
		WITH due AS (
			SELECT id FROM notifications
			WHERE status = 'pending' AND next_attempt_at <= now()
			ORDER BY next_attempt_at
			LIMIT $1
			FOR UPDATE SKIP LOCKED
		), claimed AS (
			UPDATE notifications n SET attempts = n.attempts + 1, next_attempt_at = now() + $2::interval
			FROM due WHERE n.id = due.id
			RETURNING n.id, n.attempts, n.event, n.channel_id, n.incident_id
		)
		SELECT cl.id, cl.attempts, cl.event,
		       ch.id, ch.org_id, ch.name, ch.kind, ch.config, ch.created_at,
		       i.id, i.check_id, i.opened_at, i.resolved_at, i.cause, i.locations,
		       c.name, coalesce(c.config->>'url', '')
		FROM claimed cl
		JOIN notification_channels ch ON ch.id = cl.channel_id
		JOIN incidents i ON i.id = cl.incident_id
		JOIN checks c ON c.id = i.check_id`, limit, notificationLease.String())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Notification
	for rows.Next() {
		var n Notification
		var cfg []byte
		if err := rows.Scan(&n.ID, &n.Attempts, &n.Event,
			&n.Channel.ID, &n.Channel.OrgID, &n.Channel.Name, &n.Channel.Kind, &cfg, &n.Channel.CreatedAt,
			&n.Incident.ID, &n.Incident.CheckID, &n.Incident.OpenedAt, &n.Incident.ResolvedAt, &n.Incident.Cause, &n.Incident.Locations,
			&n.CheckName, &n.CheckURL); err != nil {
			return nil, err
		}
		n.CheckID = n.Incident.CheckID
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

// NotificationSent marks a delivery done.
func (s *Store) NotificationSent(ctx context.Context, id int64) error {
	_, err := s.pool.Exec(ctx, `UPDATE notifications SET status = 'sent', sent_at = now(), last_error = '' WHERE id = $1`, id)
	return err
}

// NotificationFailed records a failed attempt: retried after retryIn (by
// the database clock, like claiming), or given up on when giveUp.
func (s *Store) NotificationFailed(ctx context.Context, id int64, msg string, retryIn time.Duration, giveUp bool) error {
	if giveUp {
		_, err := s.pool.Exec(ctx, `UPDATE notifications SET status = 'failed', last_error = $2 WHERE id = $1`, id, msg)
		return err
	}
	_, err := s.pool.Exec(ctx, `UPDATE notifications SET next_attempt_at = now() + $3::interval, last_error = $2 WHERE id = $1`,
		id, msg, retryIn.String())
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
		WHERE n.incident_id = $1 AND n.org_id = $2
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
