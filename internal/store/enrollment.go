package store

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

// EnrollmentToken lets agents register themselves. Only its hash is stored.
type EnrollmentToken struct {
	ID        int64
	OrgID     *int64
	Region    string
	UsesLeft  int
	ExpiresAt time.Time
	CreatedAt time.Time
}

// CreateEnrollmentToken stores a new token. orgID nil enrolls into the
// shared pool.
func (s *Store) CreateEnrollmentToken(ctx context.Context, orgID *int64, tokenHash []byte, region string, uses int, expires time.Time) (EnrollmentToken, error) {
	var t EnrollmentToken
	err := s.pool.QueryRow(ctx, `
		INSERT INTO enrollment_tokens (org_id, token_hash, region, uses_left, expires_at)
		VALUES ($1, $2, $3, $4, $5)
		RETURNING id, org_id, region, uses_left, expires_at, created_at`,
		orgID, tokenHash, region, uses, expires).
		Scan(&t.ID, &t.OrgID, &t.Region, &t.UsesLeft, &t.ExpiresAt, &t.CreatedAt)
	return t, err
}

// ListEnrollmentTokens returns an org's usable tokens.
func (s *Store) ListEnrollmentTokens(ctx context.Context, orgID int64) ([]EnrollmentToken, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, org_id, region, uses_left, expires_at, created_at FROM enrollment_tokens
		WHERE org_id = $1 AND uses_left > 0 AND expires_at > now()
		ORDER BY created_at DESC`, orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []EnrollmentToken
	for rows.Next() {
		var t EnrollmentToken
		if err := rows.Scan(&t.ID, &t.OrgID, &t.Region, &t.UsesLeft, &t.ExpiresAt, &t.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// DeleteEnrollmentToken revokes one of the org's tokens.
func (s *Store) DeleteEnrollmentToken(ctx context.Context, orgID, id int64) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM enrollment_tokens WHERE id = $1 AND org_id = $2`, id, orgID)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}

// EnrollAgent consumes one use of an enrollment token and creates an agent
// in the token's org and region, atomically. It returns ErrNotFound for an
// unknown, expired or used-up token.
func (s *Store) EnrollAgent(ctx context.Context, enrollHash []byte, name, hostname, version string, agentTokenHash []byte) (Agent, error) {
	var a Agent
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var orgID *int64
		var region string
		err := tx.QueryRow(ctx, `
			UPDATE enrollment_tokens SET uses_left = uses_left - 1
			WHERE token_hash = $1 AND uses_left > 0 AND expires_at > now()
			RETURNING org_id, region`, enrollHash).Scan(&orgID, &region)
		if err != nil {
			return notFound(err)
		}
		a, err = scanAgent(tx.QueryRow(ctx, `
			INSERT INTO agents (org_id, name, region, token_hash, hostname, version)
			VALUES ($1, $2, $3, $4, $5, $6) RETURNING `+agentCols,
			orgID, name, region, agentTokenHash, hostname, version))
		return err
	})
	return a, err
}

// DeleteExpiredEnrollmentTokens removes tokens that can no longer be used.
func (s *Store) DeleteExpiredEnrollmentTokens(ctx context.Context) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM enrollment_tokens WHERE uses_left = 0 OR expires_at <= now()`)
	return err
}

// ListAllEnrollmentTokens returns every usable token, for the server CLI.
func (s *Store) ListAllEnrollmentTokens(ctx context.Context) ([]EnrollmentToken, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, org_id, region, uses_left, expires_at, created_at FROM enrollment_tokens
		WHERE uses_left > 0 AND expires_at > now() ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []EnrollmentToken
	for rows.Next() {
		var t EnrollmentToken
		if err := rows.Scan(&t.ID, &t.OrgID, &t.Region, &t.UsesLeft, &t.ExpiresAt, &t.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// DeleteEnrollmentTokenByID revokes any token, for the server CLI.
func (s *Store) DeleteEnrollmentTokenByID(ctx context.Context, id int64) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM enrollment_tokens WHERE id = $1`, id)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}
