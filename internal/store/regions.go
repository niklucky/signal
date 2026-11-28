package store

import (
	"context"
	"errors"
	"regexp"
	"strings"
)

// MaxRegionsPerCheck bounds a check's region list.
const MaxRegionsPerCheck = 20

var regionRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,48}[a-z0-9])?$`)

// NormalizeRegion lowercases and validates a region label such as
// "eu-central". The empty string is allowed for agents without a region.
func NormalizeRegion(s string) (string, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" || regionRe.MatchString(s) {
		return s, nil
	}
	return "", errors.New("region must be 1-50 characters of a-z, 0-9 and '-', e.g. eu-central")
}

// ListRegions returns the distinct, non-empty regions of agents available to
// an org (its own agents plus the shared pool).
func (s *Store) ListRegions(ctx context.Context, orgID int64) ([]string, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT DISTINCT region FROM agents
		WHERE (org_id = $1 OR org_id IS NULL) AND region <> ''
		ORDER BY region`, orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var r string
		if err := rows.Scan(&r); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// fmtSQL substitutes a single %s in a SQL template (identifiers only,
// never user input).
func fmtSQL(tmpl, arg string) string { return strings.Replace(tmpl, "%s", arg, 1) }
