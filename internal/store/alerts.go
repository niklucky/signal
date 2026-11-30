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
	// EvidenceSince: only runs received after this count. It is the latest
	// of the check's last change (edit, pause/resume), the rule's last
	// change and the last incident's close, so old failures cannot reopen
	// an incident or page for a changed target.
	EvidenceSince time.Time
	// CheckUpdated and RuleUpdated identify the configuration a verdict
	// was made for; transitions are refused if either changed since.
	CheckUpdated, RuleUpdated time.Time
}

// AlertTargets returns enabled checks whose rule has channels, and checks
// with an open incident (so it can be resolved or closed).
func (s *Store) AlertTargets(ctx context.Context) ([]AlertTarget, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT c.id, c.org_id, c.enabled, c.interval_seconds, ar.channel_ids, ar.failures, ar.locations,
		       c.updated_at, ar.updated_at,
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
			&t.CheckUpdated, &t.RuleUpdated, &t.EvidenceSince, &iid, &opened, &cause, &locs); err != nil {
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

// locationSQL names an agent's location: its region, or the agent itself
// (by ID, as names are not unique) when it has none.
const locationSQL = `CASE WHEN a.region <> '' THEN a.region ELSE 'agent ' || a.name || ' #' || a.id END`

// eligibleSQL: agent a may run check c (org, regions, browser capability).
const eligibleSQL = `(a.org_id = c.org_id OR a.org_id IS NULL)
	AND (cardinality(c.regions) = 0 OR a.region = ANY (c.regions))
	AND (c.type <> 'browser' OR 'browser' = ANY (a.capabilities))`

// ExpectedLocations returns how many locations are expected to run a
// check: those of online agents eligible to run it.
func (s *Store) ExpectedLocations(ctx context.Context, checkID int64) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx, `
		SELECT count(DISTINCT `+locationSQL+`)
		FROM checks c JOIN agents a ON `+eligibleSQL+`
		WHERE c.id = $1 AND a.last_seen_at > now() - $2::interval`, checkID, onlineWithin.String()).Scan(&n)
	return n, err
}

// RecentRuns returns, per eligible agent, its newest runs of the check's
// current version (at most perAgent per agent) received within window and
// after since, grouped by agent and newest first, with when the newest of
// them arrived. Times are the server's (received_at), so agent clock skew
// does not move the window.
//
// After an incident closed, a run also has to have started after the close:
// a run that started before it but arrived late (buffered by its agent)
// must not undo it. Start times are the agent's, so they are compared via
// the agent's clock offset, estimated from its promptest recent result.
func (s *Store) RecentRuns(ctx context.Context, checkID int64, since time.Time, window time.Duration, perAgent int) ([]alert.Run, time.Time, error) {
	rows, err := s.pool.Query(ctx, `
		WITH last_close AS (
			SELECT max(resolved_at) AS at FROM incidents WHERE check_id = $1
		)
		SELECT agent_id, location, ok, error, received_at FROM (
			SELECT r.agent_id, `+locationSQL+` AS location, r.ok, r.error, r.started_at, r.received_at,
			       row_number() OVER (PARTITION BY r.agent_id ORDER BY r.started_at DESC) AS n
			FROM results r JOIN checks c ON c.id = r.check_id JOIN agents a ON a.id = r.agent_id AND `+eligibleSQL+`
			CROSS JOIN last_close lc
			WHERE r.check_id = $1 AND r.received_at > greatest($2, now() - $3::interval)
			  AND (r.check_revision = c.revision OR r.check_revision = 0)
			  AND (lc.at IS NULL OR r.started_at + coalesce((
			        SELECT min(r2.received_at - r2.started_at) FROM results r2
			        WHERE r2.agent_id = r.agent_id AND r2.received_at > now() - interval '1 hour'), interval '0') > lc.at)
		) x WHERE n <= $4
		ORDER BY agent_id, started_at DESC`, checkID, since, window.String(), perAgent)
	if err != nil {
		return nil, time.Time{}, err
	}
	defer rows.Close()
	var out []alert.Run
	var last time.Time
	for rows.Next() {
		var r alert.Run
		var received time.Time
		if err := rows.Scan(&r.AgentID, &r.Location, &r.OK, &r.Error, &received); err != nil {
			return nil, last, err
		}
		if received.After(last) {
			last = received
		}
		out = append(out, r)
	}
	return out, last, rows.Err()
}

// Verdict identifies what an evaluator saw: the configuration and the
// newest result. Transitions made for it are refused if the check or its
// rule changed, or a newer result arrived, in the meantime.
type Verdict struct {
	CheckUpdated, RuleUpdated time.Time
	EvidenceSince             time.Time
	LastReceived              time.Time
}

// stillCurrent reports whether v still describes the check (callers hold
// its incident lock): same configuration, and no counted result (current
// version, eligible agent) arrived since LastReceived with outcome ok,
// which would argue against the transition. It locks the check and rule
// rows, so edits and result ingestion wait until the transition commits
// (the transition then writes against exactly what was validated).
func stillCurrent(ctx context.Context, tx pgx.Tx, checkID int64, v Verdict, newerOK bool) (bool, error) {
	var current bool
	err := tx.QueryRow(ctx, `
		SELECT c.enabled AND c.updated_at = $2 AND ar.updated_at = $3
		       AND NOT EXISTS (
		           SELECT 1 FROM results r JOIN agents a ON a.id = r.agent_id AND `+eligibleSQL+`
		           WHERE r.check_id = c.id AND r.received_at > $4 AND r.ok = $5
		             AND (r.check_revision = c.revision OR r.check_revision = 0))
		FROM checks c JOIN alert_rules ar ON ar.check_id = c.id WHERE c.id = $1
		FOR UPDATE OF c, ar`,
		checkID, v.CheckUpdated, v.RuleUpdated, v.LastReceived, newerOK).Scan(&current)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return current, err
}

// lockCheckIncidents serializes incident changes of one check across
// evaluators and requests.
func lockCheckIncidents(ctx context.Context, tx pgx.Tx, checkID int64) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('signal.incidents'), ($1::bigint % 2147483647)::int)`, checkID)
	return err
}

// OpenIncident opens an incident for a check and queues an "opened"
// notification for each channel of its rule. Nothing happens if an
// incident is open, one closed after the verdict's evidence, or the
// verdict is no longer current (configuration changed, or a passing
// result arrived since).
func (s *Store) OpenIncident(ctx context.Context, checkID int64, cause string, locations []string, v Verdict) (*Incident, error) {
	var inc *Incident
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := lockCheckIncidents(ctx, tx, checkID); err != nil {
			return err
		}
		var stale bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM incidents WHERE check_id = $1 AND (resolved_at IS NULL OR resolved_at > $2))`,
			checkID, v.EvidenceSince).Scan(&stale); err != nil || stale {
			return err
		}
		if ok, err := stillCurrent(ctx, tx, checkID, v, true); err != nil || !ok {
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
			FROM checks c JOIN alert_rules ar ON ar.check_id = c.id WHERE c.id = $1 AND cardinality(ar.channel_ids) > 0
			RETURNING id, check_id, opened_at, cause, locations, channel_ids,
			          (SELECT name FROM checks WHERE id = $1), (SELECT coalesce(config->>'url', '') FROM checks WHERE id = $1)`,
			checkID, cause, nonNil(locations)).
			Scan(&i.ID, &i.CheckID, &i.OpenedAt, &i.Cause, &i.Locations, &channels, &i.CheckName, &checkURL)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil // the check or its rule (channels) is gone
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
// "resolved" notification for the channels told it opened. For a recovery
// verdict v (non-nil), it is refused if the verdict is no longer current
// (configuration changed, or a failing result arrived since); a pause
// close is refused if the check runs again. It reports whether the
// incident was open and is now closed.
func (s *Store) ResolveIncident(ctx context.Context, incidentID int64, reason string, v *Verdict) (bool, error) {
	closed := false
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var checkID int64
		if err := tx.QueryRow(ctx, `SELECT check_id FROM incidents WHERE id = $1`, incidentID).Scan(&checkID); err != nil {
			return notFound(err)
		}
		if err := lockCheckIncidents(ctx, tx, checkID); err != nil {
			return err
		}
		switch {
		case v != nil:
			if ok, err := stillCurrent(ctx, tx, checkID, *v, false); err != nil || !ok {
				return err
			}
		case reason == alert.ReasonPaused:
			var enabled bool
			if err := tx.QueryRow(ctx, `SELECT enabled FROM checks WHERE id = $1`, checkID).Scan(&enabled); err != nil || enabled {
				return notFound(err)
			}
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
	_, err = s.ResolveIncident(ctx, incidentID, alert.ReasonManual, nil)
	return err
}

// queueNotifications adds one notification per channel that still exists
// in the event's check org, each carrying its message and destination. A
// close goes to the destination its incident's "opened" went to, even if
// the channel was edited since.
func queueNotifications(ctx context.Context, tx pgx.Tx, incidentID int64, channels []int64, ev alert.Event) error {
	if len(channels) == 0 {
		return nil
	}
	payload, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO notifications (org_id, channel_id, incident_key, check_key, event, payload, destination)
		SELECT n.org_id, n.id, $1, $2, $3, $4,
		       coalesce((SELECT o.destination FROM notifications o
		                 WHERE o.incident_key = $1 AND o.channel_id = n.id AND o.event = 'opened' ORDER BY o.id LIMIT 1),
		                n.config)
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

// MaxInFlightPerOrg bounds an org's notifications being sent at once, so
// one org's slow destinations cannot take every delivery worker.
const MaxInFlightPerOrg = 4

// ClaimNotification leases the next due notification, or returns nil.
//
// Fairness: the org with the fewest sends in flight goes first (then each
// org's oldest due notification), an org with MaxInFlightPerOrg sends in
// flight waits, and a channel with a send in flight waits. Order: a notification waits while an older one for
// the same check and channel is pending (in flight, backing off, or not
// yet due), so a channel cannot hear RECOVERED before DOWN, nor an old
// incident's RECOVERED after a new incident's DOWN.
func (s *Store) ClaimNotification(ctx context.Context) (*Notification, error) {
	var n *Notification
	// Claims are serialized: the caps count other claims, which are only
	// visible once committed.
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('signal.notification-claim'))`); err != nil {
			return err
		}
		var err error
		n, err = claimNotification(ctx, tx)
		return err
	})
	return n, err
}

func claimNotification(ctx context.Context, tx pgx.Tx) (*Notification, error) {
	// Each org's next few eligible notifications (by index), so a claim
	// costs per org rather than per queued row.
	row := tx.QueryRow(ctx, `
		WITH in_flight AS (
			SELECT org_id, count(*) AS sending FROM notifications
			WHERE status = 'pending' AND claimed_until > now()
			GROUP BY org_id
		), orgs AS (
			SELECT DISTINCT org_id FROM notifications WHERE status = 'pending' AND next_attempt_at <= now()
		), candidates AS (
			SELECT c.id, c.next_attempt_at, coalesce(f.sending, 0) AS sending
			FROM orgs o LEFT JOIN in_flight f ON f.org_id = o.org_id
			CROSS JOIN LATERAL (
				SELECT n.id, n.next_attempt_at FROM notifications n
				WHERE n.org_id = o.org_id AND n.status = 'pending' AND n.next_attempt_at <= now()
				  AND (n.claimed_until IS NULL OR n.claimed_until <= now())
				  AND NOT EXISTS (SELECT 1 FROM notifications p
				        WHERE p.status = 'pending' AND p.check_key = n.check_key AND p.channel_id = n.channel_id AND p.id < n.id)
				  AND NOT EXISTS (SELECT 1 FROM notifications p
				        WHERE p.status = 'pending' AND p.channel_id = n.channel_id AND p.claimed_until > now())
				ORDER BY n.next_attempt_at, n.id
				LIMIT 1
			) c
			WHERE coalesce(f.sending, 0) < $2
		), pick AS (
			SELECT id FROM candidates ORDER BY sending, next_attempt_at, id LIMIT 1
		)
		UPDATE notifications n SET attempts = n.attempts + 1,
		       claimed_until = now() + $1::interval, next_attempt_at = now() + $1::interval
		FROM pick, notification_channels ch
		WHERE n.id = pick.id AND ch.id = n.channel_id
		RETURNING n.id, n.attempts, n.payload, n.destination, ch.id, ch.org_id, ch.name, ch.kind, ch.created_at`,
		NotificationLease.String(), MaxInFlightPerOrg)
	var n Notification
	var payload, dest []byte
	err := row.Scan(&n.ID, &n.Attempt, &payload, &dest, &n.Channel.ID, &n.Channel.OrgID, &n.Channel.Name, &n.Channel.Kind, &n.Channel.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(payload, &n.Event); err != nil {
		return nil, err
	}
	switch n.Channel.Kind {
	case ChannelTelegram:
		err = json.Unmarshal(dest, &n.Channel.Telegram)
	case ChannelWebhook:
		err = json.Unmarshal(dest, &n.Channel.Webhook)
	}
	if err != nil {
		return nil, err
	}
	return &n, nil
}

// NotificationSent marks a delivery done, if attempt still owns it.
func (s *Store) NotificationSent(ctx context.Context, id int64, attempt int) error {
	_, err := s.pool.Exec(ctx, `UPDATE notifications SET status = 'sent', sent_at = now(), last_error = '', claimed_until = NULL
		WHERE id = $1 AND attempts = $2 AND status = 'pending'`, id, attempt)
	return err
}

// NotificationFailed records a failed attempt (if it still owns the row):
// retried after retryIn (by the database clock, like claiming), or given
// up on when giveUp.
func (s *Store) NotificationFailed(ctx context.Context, id int64, attempt int, msg string, retryIn time.Duration, giveUp bool) error {
	if giveUp {
		_, err := s.pool.Exec(ctx, `UPDATE notifications SET status = 'failed', last_error = $3, claimed_until = NULL
			WHERE id = $1 AND attempts = $2 AND status = 'pending'`, id, attempt, msg)
		return err
	}
	_, err := s.pool.Exec(ctx, `UPDATE notifications SET next_attempt_at = now() + $4::interval, last_error = $3, claimed_until = NULL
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
	tag, err := s.pool.Exec(ctx, `DELETE FROM notifications n WHERE n.status <> 'pending' AND n.created_at < $1
		AND NOT EXISTS (SELECT 1 FROM incidents i WHERE i.id = n.incident_key AND i.resolved_at IS NULL)`, before)
	return tag.RowsAffected(), err
}
