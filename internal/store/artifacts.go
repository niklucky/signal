package store

import (
	"context"
	"encoding/json"

	"github.com/niklucky/signal/internal/check"
)

// ArtifactsPerCheck is how many failed runs per check keep their artifacts.
const ArtifactsPerCheck = 20

// Artifacts are the screenshot and request log of a failed browser run.
type Artifacts struct {
	ResultID   int64
	Screenshot []byte
	RequestLog []check.RequestEntry
}

// GetArtifacts returns the artifacts of a result of a check owned by orgID.
func (s *Store) GetArtifacts(ctx context.Context, orgID, checkID, resultID int64) (Artifacts, error) {
	a := Artifacts{ResultID: resultID}
	var log []byte
	err := s.pool.QueryRow(ctx, `
		SELECT a.screenshot, a.request_log FROM result_artifacts a JOIN checks c ON c.id = a.check_id
		WHERE a.result_id = $1 AND a.check_id = $2 AND c.org_id = $3`, resultID, checkID, orgID).Scan(&a.Screenshot, &log)
	if err != nil {
		return a, notFound(err)
	}
	if len(log) > 0 {
		if err := json.Unmarshal(log, &a.RequestLog); err != nil {
			return a, err
		}
	}
	return a, nil
}

// PruneArtifacts keeps the artifacts of the newest keep failed runs per
// check (by when they ran, so a late upload cannot evict newer runs) and
// deletes older ones.
func (s *Store) PruneArtifacts(ctx context.Context, keep int) (int64, error) {
	tag, err := s.pool.Exec(ctx, `
		DELETE FROM result_artifacts a
		USING (
			SELECT ra.result_id,
			       row_number() OVER (PARTITION BY ra.check_id ORDER BY r.started_at DESC, ra.result_id DESC) AS n
			FROM result_artifacts ra JOIN results r ON r.id = ra.result_id
		) ranked
		WHERE a.result_id = ranked.result_id AND ranked.n > $1`, keep)
	return tag.RowsAffected(), err
}
