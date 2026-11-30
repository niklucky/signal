package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Roles in an org. Owners manage members, invites and the org; members
// manage checks, agents and alerts.
const (
	RoleOwner  = "owner"
	RoleMember = "member"
)

// ErrLastOwner is returned when a change would leave an org without owners.
var ErrLastOwner = errors.New("an org needs at least one owner")

// ErrNotOwner is returned when the acting user is (no longer) an owner.
var ErrNotOwner = errors.New("only owners of this org can do that")

// ErrStaleCredentials is returned when a password changed after it was
// verified (a concurrent change won).
var ErrStaleCredentials = errors.New("the password changed meanwhile")

// ErrInviteInvalid is returned for unknown, used, revoked or expired invites.
var ErrInviteInvalid = errors.New("this invite link is invalid or has expired")

// Member is a user's membership in an org.
type Member struct {
	UserID   int64
	Email    string
	Role     string
	JoinedAt time.Time
}

// ListMembers returns an org's members, owners first.
func (s *Store) ListMembers(ctx context.Context, orgID int64) ([]Member, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT u.id, u.email, m.role, m.created_at FROM memberships m JOIN users u ON u.id = m.user_id
		WHERE m.org_id = $1 ORDER BY m.role = 'owner' DESC, lower(u.email)`, orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Member
	for rows.Next() {
		var m Member
		if err := rows.Scan(&m.UserID, &m.Email, &m.Role, &m.JoinedAt); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// lockOrg serializes membership and invite changes of one org. Every
// transaction that changes them takes it first, so they cannot deadlock
// on rows locked in different orders.
func lockOrg(ctx context.Context, tx pgx.Tx, orgID int64) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('signal.org-members'), ($1::bigint % 2147483647)::int)`, orgID)
	return err
}

// revokeInvitesBy deletes the open invites a user created in an org (when
// they lose the owner role there, their invites must not let anyone in).
func revokeInvitesBy(ctx context.Context, tx pgx.Tx, orgID, userID int64) error {
	_, err := tx.Exec(ctx, `DELETE FROM invites WHERE org_id = $1 AND created_by = $2 AND accepted_at IS NULL`, orgID, userID)
	return err
}

// lockOwners locks an org's owner memberships (serializing changes that
// could remove the last owner) and returns how many there are.
func lockOwners(ctx context.Context, tx pgx.Tx, orgID int64) (int, error) {
	rows, err := tx.Query(ctx, `SELECT user_id FROM memberships WHERE org_id = $1 AND role = 'owner' FOR UPDATE`, orgID)
	if err != nil {
		return 0, err
	}
	n := 0
	for rows.Next() {
		n++
	}
	rows.Close()
	return n, rows.Err()
}

// requireActingOwner checks, inside a write transaction, that the acting
// user is still an owner of the org, and locks that membership until the
// transaction ends (a concurrent demotion or removal waits for it).
func requireActingOwner(ctx context.Context, tx pgx.Tx, orgID, actorID int64) error {
	var role string
	err := tx.QueryRow(ctx, `SELECT role FROM memberships WHERE org_id = $1 AND user_id = $2 FOR SHARE`, orgID, actorID).Scan(&role)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && role != RoleOwner) {
		return ErrNotOwner
	}
	return err
}

func memberRole(ctx context.Context, tx pgx.Tx, orgID, userID int64) (string, error) {
	var role string
	err := tx.QueryRow(ctx, `SELECT role FROM memberships WHERE org_id = $1 AND user_id = $2 FOR UPDATE`, orgID, userID).Scan(&role)
	return role, notFound(err)
}

// SetMemberRole changes a member's role on behalf of actorID (who must be
// an owner when it happens); the last owner cannot be demoted.
func (s *Store) SetMemberRole(ctx context.Context, orgID, actorID, userID int64, role string) error {
	if role != RoleOwner && role != RoleMember {
		return errors.New("unknown role")
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := lockOrg(ctx, tx, orgID); err != nil {
			return err
		}
		owners, err := lockOwners(ctx, tx, orgID)
		if err != nil {
			return err
		}
		if err := requireActingOwner(ctx, tx, orgID, actorID); err != nil {
			return err
		}
		cur, err := memberRole(ctx, tx, orgID, userID)
		if err != nil {
			return err
		}
		if cur == RoleOwner && role != RoleOwner && owners <= 1 {
			return ErrLastOwner
		}
		if cur == RoleOwner && role != RoleOwner {
			if err := revokeInvitesBy(ctx, tx, orgID, userID); err != nil {
				return err
			}
		}
		_, err = tx.Exec(ctx, `UPDATE memberships SET role = $3 WHERE org_id = $1 AND user_id = $2`, orgID, userID, role)
		return err
	})
}

// RemoveMember removes a user from an org on behalf of actorID (an owner,
// or the user themself leaving) and ends their sessions in it; the last
// owner cannot be removed.
func (s *Store) RemoveMember(ctx context.Context, orgID, actorID, userID int64) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := lockOrg(ctx, tx, orgID); err != nil {
			return err
		}
		owners, err := lockOwners(ctx, tx, orgID)
		if err != nil {
			return err
		}
		if actorID != userID {
			if err := requireActingOwner(ctx, tx, orgID, actorID); err != nil {
				return err
			}
		}
		cur, err := memberRole(ctx, tx, orgID, userID)
		if err != nil {
			return err
		}
		if cur == RoleOwner && owners <= 1 {
			return ErrLastOwner
		}
		if err := revokeInvitesBy(ctx, tx, orgID, userID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM memberships WHERE org_id = $1 AND user_id = $2`, orgID, userID); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `DELETE FROM sessions WHERE org_id = $1 AND user_id = $2`, orgID, userID)
		return err
	})
}

// UserOrg is an org a user belongs to.
type UserOrg struct {
	Org  Org
	Role string
}

// ListUserOrgs returns the orgs a user belongs to.
func (s *Store) ListUserOrgs(ctx context.Context, userID int64) ([]UserOrg, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT o.id, o.name, m.role FROM memberships m JOIN orgs o ON o.id = m.org_id
		WHERE m.user_id = $1 ORDER BY m.created_at, o.id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UserOrg
	for rows.Next() {
		var u UserOrg
		if err := rows.Scan(&u.Org.ID, &u.Org.Name, &u.Role); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// SwitchSessionOrg moves a session to another org of its user.
func (s *Store) SwitchSessionOrg(ctx context.Context, tokenHash []byte, userID, orgID int64) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE sessions SET org_id = $3 WHERE token_hash = $1 AND user_id = $2
		AND EXISTS (SELECT 1 FROM memberships WHERE org_id = $3 AND user_id = $2)`, tokenHash, userID, orgID)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}

// RenameOrg renames an org on behalf of actorID (an owner).
func (s *Store) RenameOrg(ctx context.Context, orgID, actorID int64, name string) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := lockOrg(ctx, tx, orgID); err != nil {
			return err
		}
		if err := requireActingOwner(ctx, tx, orgID, actorID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE orgs SET name = $2 WHERE id = $1`, orgID, name)
		return err
	})
}

// lockCredentials locks a user's row and checks that its password hash is
// still the one that was verified.
func lockCredentials(ctx context.Context, tx pgx.Tx, userID int64, verifiedHash string, exclusive bool) error {
	mode := "FOR SHARE"
	if exclusive {
		mode = "FOR UPDATE"
	}
	var current string
	if err := tx.QueryRow(ctx, `SELECT password_hash FROM users WHERE id = $1 `+mode, userID).Scan(&current); err != nil {
		return notFound(err)
	}
	if current != verifiedHash {
		return ErrStaleCredentials
	}
	return nil
}

// ChangePassword replaces a user's password, if it is still verifiedHash,
// and ends their other sessions. Session creation locks the same row, so a
// sign-in verified against the old password cannot slip in afterwards.
func (s *Store) ChangePassword(ctx context.Context, userID int64, verifiedHash, passwordHash string, keepTokenHash []byte) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := lockCredentials(ctx, tx, userID, verifiedHash, true); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE users SET password_hash = $2 WHERE id = $1`, userID, passwordHash); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `DELETE FROM sessions WHERE user_id = $1 AND token_hash <> $2`, userID, keepTokenHash)
		return err
	})
}

// CreateSessionVerified stores a session for a user whose password was
// verified against verifiedHash, refusing if it changed since.
func (s *Store) CreateSessionVerified(ctx context.Context, tokenHash []byte, userID, orgID int64, verifiedHash string, expires time.Time) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := lockCredentials(ctx, tx, userID, verifiedHash, false); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO sessions (token_hash, user_id, org_id, expires_at) VALUES ($1, $2, $3, $4)`,
			tokenHash, userID, orgID, expires)
		return err
	})
}

// Invite is a pending invite link.
type Invite struct {
	ID        int64
	OrgID     int64
	OrgName   string
	Note      string
	Role      string
	ExpiresAt time.Time
	CreatedAt time.Time
}

// MaxPendingInvites bounds open invites per org.
const MaxPendingInvites = 50

// CreateInvite stores an invite by token hash on behalf of createdBy (an
// owner; 0: the operator's CLI).
func (s *Store) CreateInvite(ctx context.Context, orgID, createdBy int64, note, role string, tokenHash []byte, expires time.Time) (Invite, error) {
	var inv Invite
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := lockOrg(ctx, tx, orgID); err != nil {
			return err
		}
		if createdBy != 0 {
			if err := requireActingOwner(ctx, tx, orgID, createdBy); err != nil {
				return err
			}
		}
		return tx.QueryRow(ctx, `
		INSERT INTO invites (org_id, token_hash, note, role, created_by, expires_at)
		SELECT $1, $2, $3, $4, nullif($5, 0), $6
		WHERE (SELECT count(*) FROM invites WHERE org_id = $1 AND accepted_at IS NULL AND expires_at > now()) < $7
		RETURNING id, org_id, note, role, expires_at, created_at`,
			orgID, tokenHash, note, role, createdBy, expires, MaxPendingInvites).
			Scan(&inv.ID, &inv.OrgID, &inv.Note, &inv.Role, &inv.ExpiresAt, &inv.CreatedAt)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return inv, errors.New("too many open invites; revoke some first")
	}
	return inv, err
}

// ListInvites returns an org's open invites.
func (s *Store) ListInvites(ctx context.Context, orgID int64) ([]Invite, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, org_id, note, role, expires_at, created_at FROM invites
		WHERE org_id = $1 AND accepted_at IS NULL AND expires_at > now() ORDER BY created_at DESC`, orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Invite
	for rows.Next() {
		var i Invite
		if err := rows.Scan(&i.ID, &i.OrgID, &i.Note, &i.Role, &i.ExpiresAt, &i.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, i)
	}
	return out, rows.Err()
}

// RevokeInvite deletes an open invite of orgID on behalf of actorID.
func (s *Store) RevokeInvite(ctx context.Context, orgID, actorID, id int64) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := lockOrg(ctx, tx, orgID); err != nil {
			return err
		}
		if err := requireActingOwner(ctx, tx, orgID, actorID); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `DELETE FROM invites WHERE id = $1 AND org_id = $2 AND accepted_at IS NULL`, id, orgID)
		if err == nil && tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return err
	})
}

// InviteByToken returns an open invite for its link token.
func (s *Store) InviteByToken(ctx context.Context, tokenHash []byte) (Invite, error) {
	var i Invite
	err := s.pool.QueryRow(ctx, `
		SELECT i.id, i.org_id, o.name, i.note, i.role, i.expires_at, i.created_at
		FROM invites i JOIN orgs o ON o.id = i.org_id
		WHERE i.token_hash = $1 AND i.accepted_at IS NULL AND i.expires_at > now()
		  AND (i.created_by IS NULL OR EXISTS (SELECT 1 FROM memberships m
		        WHERE m.org_id = i.org_id AND m.user_id = i.created_by AND m.role = 'owner'))`, tokenHash).
		Scan(&i.ID, &i.OrgID, &i.OrgName, &i.Note, &i.Role, &i.ExpiresAt, &i.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return i, ErrInviteInvalid
	}
	return i, err
}

// useInvite locks and consumes an open invite, adding userID to its org
// (an existing membership keeps its role, unless the invite makes it an
// owner).
func useInvite(ctx context.Context, tx pgx.Tx, tokenHash []byte, userID int64) (Org, error) {
	// Find the org without locking, take the org lock (the same order as
	// every other membership change), then lock and re-check the invite.
	var orgID int64
	err := tx.QueryRow(ctx, `SELECT org_id FROM invites WHERE token_hash = $1`, tokenHash).Scan(&orgID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Org{}, ErrInviteInvalid
	}
	if err != nil {
		return Org{}, err
	}
	if err := lockOrg(ctx, tx, orgID); err != nil {
		return Org{}, err
	}
	var inv Invite
	// An invite works only while its creator is still an owner (invites
	// from the operator's CLI have no creator).
	err = tx.QueryRow(ctx, `
		SELECT i.id, i.org_id, o.name, i.role FROM invites i JOIN orgs o ON o.id = i.org_id
		WHERE i.token_hash = $1 AND i.accepted_at IS NULL
		  AND i.expires_at > clock_timestamp() -- now() is when the transaction began, before waiting for the lock
		  AND (i.created_by IS NULL OR EXISTS (SELECT 1 FROM memberships m
		        WHERE m.org_id = i.org_id AND m.user_id = i.created_by AND m.role = 'owner'))
		FOR UPDATE OF i`, tokenHash).Scan(&inv.ID, &inv.OrgID, &inv.OrgName, &inv.Role)
	if errors.Is(err, pgx.ErrNoRows) {
		return Org{}, ErrInviteInvalid
	}
	if err != nil {
		return Org{}, err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO memberships (org_id, user_id, role) VALUES ($1, $2, $3)
		ON CONFLICT (org_id, user_id) DO UPDATE SET role = 'owner' WHERE EXCLUDED.role = 'owner'`,
		inv.OrgID, userID, inv.Role); err != nil {
		return Org{}, err
	}
	if _, err := tx.Exec(ctx, `UPDATE invites SET accepted_at = now(), accepted_by = $2 WHERE id = $1`, inv.ID, userID); err != nil {
		return Org{}, err
	}
	return Org{ID: inv.OrgID, Name: inv.OrgName}, nil
}

// AcceptInviteVerified adds a user, whose password was just verified
// against verifiedHash, to the invite's org and starts a session there, in
// one transaction (for accounts signing in on the invite page, including
// ones that belong to no org any more).
func (s *Store) AcceptInviteVerified(ctx context.Context, inviteHash []byte, userID int64, verifiedHash string, sessionHash []byte, expires time.Time) (Org, error) {
	var org Org
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := lockCredentials(ctx, tx, userID, verifiedHash, false); err != nil {
			return err
		}
		var err error
		if org, err = useInvite(ctx, tx, inviteHash, userID); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO sessions (token_hash, user_id, org_id, expires_at) VALUES ($1, $2, $3, $4)`,
			sessionHash, userID, org.ID, expires)
		return err
	})
	return org, err
}

// AcceptInvite adds an existing user to the invite's org.
func (s *Store) AcceptInvite(ctx context.Context, tokenHash []byte, userID int64) (Org, error) {
	var org Org
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var err error
		org, err = useInvite(ctx, tx, tokenHash, userID)
		return err
	})
	return org, err
}

// SignUpWithInvite creates an account and adds it to the invite's org, in
// one transaction (a used or expired invite creates no account).
func (s *Store) SignUpWithInvite(ctx context.Context, tokenHash []byte, email, passwordHash string) (User, Org, error) {
	var u User
	var org Org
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
		org, err = useInvite(ctx, tx, tokenHash, u.ID)
		return err
	})
	return u, org, err
}

// DeleteStaleInvites removes invites that expired or were used before a
// time.
func (s *Store) DeleteStaleInvites(ctx context.Context, before time.Time) (int64, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM invites WHERE (expires_at < $1) OR (accepted_at < $1)`, before)
	return tag.RowsAffected(), err
}
