package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// ErrEmailTaken is returned when creating a user with an existing email.
var ErrEmailTaken = errors.New("email already registered")

// User is an account that can sign in.
type User struct {
	ID           int64
	Email        string
	PasswordHash string
}

// Org is a tenant. Every check and private agent belongs to one.
type Org struct {
	ID   int64
	Name string
}

// CreateUserWithOrg creates a user, a new org, and makes the user its owner.
func (s *Store) CreateUserWithOrg(ctx context.Context, email, passwordHash, orgName string) (User, Org, error) {
	var u User
	var o Org
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx,
			`INSERT INTO users (email, password_hash) VALUES ($1, $2) RETURNING id, email, password_hash`,
			email, passwordHash).Scan(&u.ID, &u.Email, &u.PasswordHash)
		if err != nil {
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == "23505" {
				return ErrEmailTaken
			}
			return err
		}
		if err := tx.QueryRow(ctx, `INSERT INTO orgs (name) VALUES ($1) RETURNING id, name`, orgName).Scan(&o.ID, &o.Name); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO memberships (org_id, user_id, role) VALUES ($1, $2, 'owner')`, o.ID, u.ID)
		return err
	})
	return u, o, err
}

// UserByEmail looks up a user case-insensitively.
func (s *Store) UserByEmail(ctx context.Context, email string) (User, error) {
	var u User
	err := s.pool.QueryRow(ctx,
		`SELECT id, email, password_hash FROM users WHERE lower(email) = lower($1)`, email).
		Scan(&u.ID, &u.Email, &u.PasswordHash)
	return u, notFound(err)
}

// DefaultOrg returns the first org the user belongs to.
func (s *Store) DefaultOrg(ctx context.Context, userID int64) (Org, error) {
	var o Org
	err := s.pool.QueryRow(ctx, `
		SELECT o.id, o.name FROM orgs o JOIN memberships m ON m.org_id = o.id
		WHERE m.user_id = $1 ORDER BY m.created_at, o.id LIMIT 1`, userID).Scan(&o.ID, &o.Name)
	return o, notFound(err)
}

// SetPassword replaces a user's password hash and signs out all sessions.
func (s *Store) SetPassword(ctx context.Context, userID int64, passwordHash string) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE users SET password_hash = $2 WHERE id = $1`, userID, passwordHash); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `DELETE FROM sessions WHERE user_id = $1`, userID)
		return err
	})
}

// Session is an authenticated browser session.
type Session struct {
	User User
	Org  Org
	Role string // the user's role in Org
}

// Owner reports whether the session's user owns its org.
func (s *Session) Owner() bool { return s.Role == RoleOwner }

// CreateSession stores a session by token hash.
func (s *Store) CreateSession(ctx context.Context, tokenHash []byte, userID, orgID int64, expires time.Time) error {
	_, err := s.pool.Exec(ctx,
		`INSERT INTO sessions (token_hash, user_id, org_id, expires_at) VALUES ($1, $2, $3, $4)`,
		tokenHash, userID, orgID, expires)
	return err
}

// SessionByToken returns the live session for a token hash. Membership is
// re-checked so removing a user from an org takes effect immediately.
func (s *Store) SessionByToken(ctx context.Context, tokenHash []byte) (Session, error) {
	var ss Session
	err := s.pool.QueryRow(ctx, `
		SELECT u.id, u.email, o.id, o.name, m.role
		FROM sessions s
		JOIN users u ON u.id = s.user_id
		JOIN orgs o ON o.id = s.org_id
		JOIN memberships m ON m.org_id = s.org_id AND m.user_id = s.user_id
		WHERE s.token_hash = $1 AND s.expires_at > now()`, tokenHash).
		Scan(&ss.User.ID, &ss.User.Email, &ss.Org.ID, &ss.Org.Name, &ss.Role)
	return ss, notFound(err)
}

// DeleteSession removes a session.
func (s *Store) DeleteSession(ctx context.Context, tokenHash []byte) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM sessions WHERE token_hash = $1`, tokenHash)
	return err
}

// DeleteExpiredSessions removes expired sessions.
func (s *Store) DeleteExpiredSessions(ctx context.Context) (int64, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM sessions WHERE expires_at <= now()`)
	return tag.RowsAffected(), err
}
