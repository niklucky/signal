package store

import (
	"context"
	"slices"
	"time"
)

// Agent is a probe that runs checks. OrgID nil means shared: it runs checks
// for every org and can only be managed from the server CLI.
type Agent struct {
	ID         int64
	OrgID      *int64
	Name       string
	Region     string
	Version    string
	Hostname   string
	LastSeenAt *time.Time
	CreatedAt  time.Time
	// Capabilities the agent advertised on its last check-in, e.g.
	// check.CapabilityBrowser.
	Capabilities []string
}

// Can reports whether the agent advertised a capability.
func (a Agent) Can(capability string) bool { return slices.Contains(a.Capabilities, capability) }

// Shared reports whether the agent belongs to the shared pool.
func (a Agent) Shared() bool { return a.OrgID == nil }

const agentCols = `id, org_id, name, region, version, hostname, last_seen_at, created_at, capabilities`

func scanAgent(row interface{ Scan(...any) error }) (Agent, error) {
	var a Agent
	err := row.Scan(&a.ID, &a.OrgID, &a.Name, &a.Region, &a.Version, &a.Hostname, &a.LastSeenAt, &a.CreatedAt, &a.Capabilities)
	return a, err
}

// CreateAgent registers an agent. orgID nil creates a shared agent.
func (s *Store) CreateAgent(ctx context.Context, orgID *int64, name, region string, tokenHash []byte) (Agent, error) {
	return scanAgent(s.pool.QueryRow(ctx,
		`INSERT INTO agents (org_id, name, region, token_hash) VALUES ($1, $2, $3, $4) RETURNING `+agentCols,
		orgID, name, region, tokenHash))
}

// AgentByToken authenticates an agent.
func (s *Store) AgentByToken(ctx context.Context, tokenHash []byte) (Agent, error) {
	a, err := scanAgent(s.pool.QueryRow(ctx, `SELECT `+agentCols+` FROM agents WHERE token_hash = $1`, tokenHash))
	return a, notFound(err)
}

// TouchAgent records that an agent checked in, with what it can run.
func (s *Store) TouchAgent(ctx context.Context, id int64, version, hostname string, capabilities []string) error {
	_, err := s.pool.Exec(ctx,
		`UPDATE agents SET last_seen_at = now(), version = $2, hostname = $3, capabilities = $4 WHERE id = $1`,
		id, version, hostname, nonNil(capabilities))
	return err
}

// ListAgents returns the org's own agents followed by shared agents.
func (s *Store) ListAgents(ctx context.Context, orgID int64) ([]Agent, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+agentCols+` FROM agents
		WHERE org_id = $1 OR org_id IS NULL
		ORDER BY org_id NULLS LAST, region, name`, orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Agent
	for rows.Next() {
		a, err := scanAgent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// ListAllAgents returns every agent, for the server CLI.
func (s *Store) ListAllAgents(ctx context.Context) ([]Agent, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+agentCols+` FROM agents ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Agent
	for rows.Next() {
		a, err := scanAgent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// DeleteAgent deletes one of the org's own agents (never a shared one).
func (s *Store) DeleteAgent(ctx context.Context, orgID, id int64) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM agents WHERE id = $1 AND org_id = $2`, id, orgID)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}

// DeleteAgentByID deletes any agent, for the server CLI.
func (s *Store) DeleteAgentByID(ctx context.Context, id int64) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM agents WHERE id = $1`, id)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}
