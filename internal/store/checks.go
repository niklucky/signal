package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/niklucky/signal/internal/alert"
	"github.com/niklucky/signal/internal/check"
)

// Check is a stored check definition. Secret header values in Config are
// encrypted; callers decrypt before handing specs to agents.
type Check struct {
	ID              int64
	OrgID           int64
	Name            string
	Type            string
	Enabled         bool
	IntervalSeconds int
	TimeoutMS       int
	// Config is the HTTP configuration (Type http); Browser the browser
	// configuration (Type browser). The other one is unused.
	Config  check.HTTPConfig
	Browser *check.BrowserConfig
	// Regions the check runs from; empty means all agents.
	Regions   []string
	CreatedAt time.Time
	UpdatedAt time.Time
	// Revision changes on every update (database trigger).
	Revision int64
}

const checkCols = `id, org_id, name, type, enabled, interval_seconds, timeout_ms, config, regions, created_at, updated_at, revision`

func scanCheck(row interface{ Scan(...any) error }) (Check, error) {
	var c Check
	var cfg []byte
	if err := row.Scan(&c.ID, &c.OrgID, &c.Name, &c.Type, &c.Enabled, &c.IntervalSeconds, &c.TimeoutMS, &cfg, &c.Regions, &c.CreatedAt, &c.UpdatedAt, &c.Revision); err != nil {
		return c, err
	}
	if c.Type == check.TypeBrowser {
		c.Browser = &check.BrowserConfig{}
		return c, json.Unmarshal(cfg, c.Browser)
	}
	return c, json.Unmarshal(cfg, &c.Config)
}

// configJSON encodes the configuration of the check's type.
func (c Check) configJSON() ([]byte, error) {
	if c.Type == check.TypeBrowser {
		if c.Browser == nil {
			return nil, errors.New("browser check without browser configuration")
		}
		return json.Marshal(c.Browser)
	}
	return json.Marshal(c.Config)
}

// Spec returns the agent spec of the check, with its configuration as
// stored (secret header values still encrypted).
func (c Check) Spec() check.Spec {
	s := check.Spec{ID: c.ID, Type: c.Type, IntervalSeconds: c.IntervalSeconds, TimeoutMS: c.TimeoutMS, Revision: c.Revision}
	if c.Type == check.TypeBrowser {
		s.Browser = c.Browser
	} else {
		cfg := c.Config
		s.HTTP = &cfg
	}
	return s
}

// Headers are the check's custom headers (secret values encrypted).
func (c Check) Headers() []check.Header {
	if c.Browser != nil {
		return c.Browser.Headers
	}
	return c.Config.Headers
}

// URL is the URL the check targets.
func (c Check) URL() string {
	if c.Browser != nil {
		return c.Browser.URL
	}
	return c.Config.URL
}

// CreateCheck inserts a check and returns it with ID set.
func (s *Store) CreateCheck(ctx context.Context, c Check) (Check, error) {
	return createCheck(ctx, s.pool, c)
}

func createCheck(ctx context.Context, q querier, c Check) (Check, error) {
	cfg, err := c.configJSON()
	if err != nil {
		return c, err
	}
	return scanCheck(q.QueryRow(ctx, `
		INSERT INTO checks (org_id, name, type, enabled, interval_seconds, timeout_ms, config, regions)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8) RETURNING `+checkCols,
		c.OrgID, c.Name, c.Type, c.Enabled, c.IntervalSeconds, c.TimeoutMS, cfg, nonNil(c.Regions)))
}

// UpdateCheck saves a check owned by c.OrgID. A check's type never changes.
func (s *Store) UpdateCheck(ctx context.Context, c Check) error {
	return updateCheck(ctx, s.pool, c)
}

func updateCheck(ctx context.Context, q querier, c Check) error {
	cfg, err := c.configJSON()
	if err != nil {
		return err
	}
	tag, err := q.Exec(ctx, `
		UPDATE checks SET name = $3, enabled = $4, interval_seconds = $5, timeout_ms = $6, config = $7, regions = $8, updated_at = now()
		WHERE id = $1 AND org_id = $2 AND type = $9`,
		c.ID, c.OrgID, c.Name, c.Enabled, c.IntervalSeconds, c.TimeoutMS, cfg, nonNil(c.Regions), c.Type)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}

// SetCheckEnabled pauses or resumes a check.
func (s *Store) SetCheckEnabled(ctx context.Context, orgID, id int64, enabled bool) error {
	tag, err := s.pool.Exec(ctx,
		`UPDATE checks SET enabled = $3, updated_at = now() WHERE id = $1 AND org_id = $2`, id, orgID, enabled)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}

// GetCheck returns a check owned by orgID.
func (s *Store) GetCheck(ctx context.Context, orgID, id int64) (Check, error) {
	c, err := scanCheck(s.pool.QueryRow(ctx, `SELECT `+checkCols+` FROM checks WHERE id = $1 AND org_id = $2`, id, orgID))
	return c, notFound(err)
}

// DeleteCheck deletes a check and its results.
// An open incident is closed first (reason "deleted"), so the channels
// told it opened hear that it closed.
func (s *Store) DeleteCheck(ctx context.Context, orgID, id int64) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := lockCheckIncidents(ctx, tx, id); err != nil {
			return err
		}
		var open *int64
		if err := tx.QueryRow(ctx, `SELECT i.id FROM checks c LEFT JOIN incidents i ON i.check_id = c.id AND i.resolved_at IS NULL
			WHERE c.id = $1 AND c.org_id = $2`, id, orgID).Scan(&open); err != nil {
			return notFound(err)
		}
		if open != nil {
			if _, err := closeIncident(ctx, tx, *open, alert.ReasonDeleted); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, `DELETE FROM checks WHERE id = $1 AND org_id = $2`, id, orgID)
		return err
	})
}

// CreateCheckWithRule creates a check and its alert rule together.
func (s *Store) CreateCheckWithRule(ctx context.Context, c Check, r AlertRule) (Check, error) {
	return s.CreateCheckWithRuleInProject(ctx, c, r, 0)
}

// CreateCheckWithRuleInProject creates the check, its alert rule, and its
// membership in a project together. Zero creates an ungrouped check.
func (s *Store) CreateCheckWithRuleInProject(ctx context.Context, c Check, r AlertRule, projectID int64) (Check, error) {
	var created Check
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var err error
		if created, err = createCheck(ctx, tx, c); err != nil {
			return err
		}
		if projectID != 0 {
			if err := assignCheckProject(ctx, tx, created.OrgID, created.ID, projectID); err != nil {
				return err
			}
		}
		r.CheckID = created.ID
		return setAlertRule(ctx, tx, created.OrgID, r)
	})
	return created, err
}

// UpdateCheckWithRule saves a check and its alert rule together.
func (s *Store) UpdateCheckWithRule(ctx context.Context, c Check, r AlertRule) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := updateCheck(ctx, tx, c); err != nil {
			return err
		}
		r.CheckID = c.ID
		return setAlertRule(ctx, tx, c.OrgID, r)
	})
}

// assignedFilter selects the enabled checks an agent runs: its org's checks
// (every org's for a shared agent) whose region list is empty or contains
// the agent's region, and only check types the agent can run. $1 is the
// agent's org (NULL if shared), $2 its region, $3 its capabilities.
const assignedFilter = `c.enabled AND ($1::bigint IS NULL OR c.org_id = $1)
	AND (cardinality(c.regions) = 0 OR $2::text = ANY (c.regions))
	AND (c.type <> 'browser' OR 'browser' = ANY ($3::text[]))`

// AssignmentPage reads one page of an agent's assignment consistently.
//
// Inside a single read-only REPEATABLE READ transaction it computes the
// snapshot (a hash over id:revision of every assigned check) and passes it
// to onSnapshot; if that returns false nothing else is read. Otherwise it
// streams assigned checks with id > afterID in id order to onCheck until
// onCheck returns false, reading at most limit rows (limit <= 0: no limit).
// Rows are fetched in small batches, so stopping early bounds both memory
// and what is read from the database.
func (s *Store) AssignmentPage(ctx context.Context, a Agent, afterID int64, limit int,
	onSnapshot func(snapshot string) bool, onCheck func(Check) (more bool)) error {
	return pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		var snapshot string
		err := tx.QueryRow(ctx, `
			SELECT coalesce(md5(string_agg(c.id::text || ':' || c.revision::text, ',' ORDER BY c.id)), '')
			FROM checks c WHERE `+assignedFilter, a.OrgID, a.Region, nonNil(a.Capabilities)).Scan(&snapshot)
		if err != nil {
			return err
		}
		if !onSnapshot(snapshot) {
			return nil
		}
		// Read in small keyset batches: closing a pgx result drains it, so
		// one big query would still transfer every row after an early stop.
		const batch = 25
		read := 0
		for {
			n := batch
			if limit > 0 {
				n = min(batch, limit-read)
			}
			if n <= 0 {
				return nil
			}
			checks, err := assignedBatch(ctx, tx, a, afterID, n)
			if err != nil {
				return err
			}
			for _, c := range checks {
				read++
				afterID = c.ID
				if !onCheck(c) {
					return nil
				}
			}
			if len(checks) < n {
				return nil
			}
		}
	})
}

func assignedBatch(ctx context.Context, tx pgx.Tx, a Agent, afterID int64, n int) ([]Check, error) {
	rows, err := tx.Query(ctx, `SELECT `+prefixed("c", checkCols)+` FROM checks c WHERE `+assignedFilter+`
		AND c.id > $4 ORDER BY c.id LIMIT $5`, a.OrgID, a.Region, nonNil(a.Capabilities), afterID, n)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Check
	for rows.Next() {
		c, err := scanCheck(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// prefixed qualifies a comma-separated column list with a table alias.
func prefixed(alias, cols string) string {
	parts := strings.Split(cols, ",")
	for i, p := range parts {
		parts[i] = alias + "." + strings.TrimSpace(p)
	}
	return strings.Join(parts, ", ")
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// CheckSummary is a dashboard row.
type CheckSummary struct {
	ID              int64
	ProjectID       int64
	Name            string
	Type            string
	URL             string
	Method          string
	Enabled         bool
	IntervalSeconds int
	// Status is "up", "down", "degraded" (some agents failing) or "pending".
	Status      string
	LastAt      *time.Time
	LastError   string
	Uptime24h   *float64
	P95ms24h    *float64
	Checks24h   int64
	AgentsUp    int
	AgentsTotal int
}

// ListCheckSummaries returns every check of an org with its current status.
// Status considers each agent's latest result within 3 intervals.
func (s *Store) ListCheckSummaries(ctx context.Context, orgID int64) ([]CheckSummary, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT c.id, coalesce(cp.project_id, 0), c.name, c.type, coalesce(c.config->>'url', ''), coalesce(c.config->>'method', ''), c.enabled, c.interval_seconds,
		       latest.agents_up, latest.agents_total, latest.last_at, coalesce(latest.last_error, ''),
		       stats.uptime, stats.p95, stats.n
		FROM checks c
		LEFT JOIN check_projects cp ON cp.check_id = c.id AND cp.org_id = c.org_id
		LEFT JOIN LATERAL (
			SELECT count(*) FILTER (WHERE l.ok) AS agents_up, count(*) AS agents_total,
			       max(l.started_at) AS last_at,
			       (array_agg(l.error ORDER BY l.started_at DESC) FILTER (WHERE NOT l.ok))[1] AS last_error
			FROM (
				SELECT DISTINCT ON (r.agent_id) r.ok, r.started_at, r.error
				FROM results r
				WHERE r.check_id = c.id AND r.started_at > now() - make_interval(secs => c.interval_seconds * 3)
				ORDER BY r.agent_id, r.started_at DESC
			) l
		) latest ON true
		LEFT JOIN LATERAL (
			SELECT avg(r.ok::int) * 100 AS uptime,
			       percentile_cont(0.95) WITHIN GROUP (ORDER BY r.total_ms) FILTER (WHERE r.ok) AS p95,
			       count(*) AS n
			FROM results r
			WHERE r.check_id = c.id AND r.started_at > now() - interval '24 hours'
		) stats ON true
		WHERE c.org_id = $1
		ORDER BY c.name, c.id`, orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CheckSummary
	for rows.Next() {
		var cs CheckSummary
		var up, total int64
		if err := rows.Scan(&cs.ID, &cs.ProjectID, &cs.Name, &cs.Type, &cs.URL, &cs.Method, &cs.Enabled, &cs.IntervalSeconds,
			&up, &total, &cs.LastAt, &cs.LastError, &cs.Uptime24h, &cs.P95ms24h, &cs.Checks24h); err != nil {
			return nil, err
		}
		cs.AgentsUp, cs.AgentsTotal = int(up), int(total)
		cs.Status = status(cs.Enabled, cs.AgentsUp, cs.AgentsTotal)
		out = append(out, cs)
	}
	return out, rows.Err()
}

func status(enabled bool, up, total int) string {
	switch {
	case !enabled:
		return "paused"
	case total == 0:
		return "pending"
	case up == total:
		return "up"
	case up == 0:
		return "down"
	default:
		return "degraded"
	}
}
