package store

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

var ErrProjectNameTaken = errors.New("project name already in use")

type Project struct {
	ID   int64
	Name string
}

func (s *Store) ListProjects(ctx context.Context, orgID int64) ([]Project, error) {
	rows, err := s.pool.Query(ctx, `SELECT id, name FROM projects WHERE org_id = $1 ORDER BY lower(name), id`, orgID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Project])
}

func (s *Store) GetProject(ctx context.Context, orgID, id int64) (Project, error) {
	p := Project{ID: id}
	err := s.pool.QueryRow(ctx, `SELECT name FROM projects WHERE org_id = $1 AND id = $2`, orgID, id).Scan(&p.Name)
	return p, notFound(err)
}

// SaveProject creates a project when p.ID is zero and renames it otherwise.
func (s *Store) SaveProject(ctx context.Context, orgID int64, p Project) (int64, error) {
	var id int64
	var err error
	if p.ID == 0 {
		err = s.pool.QueryRow(ctx, `INSERT INTO projects (org_id, name) VALUES ($1, $2) RETURNING id`, orgID, p.Name).Scan(&id)
	} else {
		err = s.pool.QueryRow(ctx, `UPDATE projects SET name = $3 WHERE org_id = $1 AND id = $2 RETURNING id`, orgID, p.ID, p.Name).Scan(&id)
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.ConstraintName == "projects_org_name_key" {
		return 0, ErrProjectNameTaken
	}
	return id, notFound(err)
}

func (s *Store) DeleteProject(ctx context.Context, orgID, id int64) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM projects WHERE org_id = $1 AND id = $2`, orgID, id)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}

// CheckProjectID returns zero for an ungrouped check.
func (s *Store) CheckProjectID(ctx context.Context, orgID, checkID int64) (int64, error) {
	var id int64
	err := s.pool.QueryRow(ctx, `SELECT coalesce(cp.project_id, 0) FROM checks c
		LEFT JOIN check_projects cp ON cp.check_id = c.id AND cp.org_id = c.org_id
		WHERE c.org_id = $1 AND c.id = $2`, orgID, checkID).Scan(&id)
	return id, notFound(err)
}

// SetCheckProject moves a check to a project of the same org. Zero clears
// its membership.
func (s *Store) SetCheckProject(ctx context.Context, orgID, checkID, projectID int64) error {
	if projectID == 0 {
		// Return the check even if it was already ungrouped.
		var id int64
		err := s.pool.QueryRow(ctx, `WITH removed AS (
			DELETE FROM check_projects WHERE org_id = $1 AND check_id = $2
		) SELECT id FROM checks WHERE org_id = $1 AND id = $2`, orgID, checkID).Scan(&id)
		return notFound(err)
	}
	return assignCheckProject(ctx, s.pool, orgID, checkID, projectID)
}

func assignCheckProject(ctx context.Context, q querier, orgID, checkID, projectID int64) error {
	tag, err := q.Exec(ctx, `INSERT INTO check_projects (org_id, check_id, project_id)
		SELECT c.org_id, c.id, p.id FROM checks c JOIN projects p ON p.org_id = c.org_id
		WHERE c.org_id = $1 AND c.id = $2 AND p.id = $3
		ON CONFLICT (check_id) DO UPDATE SET project_id = EXCLUDED.project_id`, orgID, checkID, projectID)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23503" {
		// The project or check was deleted concurrently.
		return ErrNotFound
	}
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}
