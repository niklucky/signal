package server

import (
	"net/http"
	"strconv"

	"github.com/niklucky/signal/internal/check"
	"github.com/niklucky/signal/internal/store"
)

func pathIDs(r *http.Request) (checkID, resultID int64, ok bool) {
	checkID, ok = pathID(r)
	if !ok {
		return 0, 0, false
	}
	resultID, err := strconv.ParseInt(r.PathValue("rid"), 10, 64)
	return checkID, resultID, err == nil && resultID > 0
}

type artifactsPage struct {
	Check     store.Check
	Artifacts store.Artifacts
	Rows      []requestRow
}

// requestRow is a request log entry with its bar in the waterfall, as
// percentages of the run's span.
type requestRow struct {
	check.RequestEntry
	LeftPct, WidthPct float64
	Failed            bool
}

func waterfall(log []check.RequestEntry) []requestRow {
	end := 0.0
	for _, e := range log {
		end = max(end, e.StartMS+e.DurationMS)
	}
	rows := make([]requestRow, len(log))
	for i, e := range log {
		rows[i] = requestRow{RequestEntry: e, Failed: e.Error != "" || e.Status >= 400}
		if end > 0 {
			rows[i].LeftPct = e.StartMS / end * 100
			rows[i].WidthPct = max(e.DurationMS/end*100, 0.5)
		}
	}
	return rows
}

// handleResultArtifacts shows the screenshot and request log of a failed
// browser run.
func (s *Server) handleResultArtifacts(w http.ResponseWriter, r *http.Request) {
	checkID, resultID, ok := pathIDs(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	orgID := sessionFrom(r.Context()).Org.ID
	c, err := s.store.GetCheck(r.Context(), orgID, checkID)
	if err != nil {
		s.storeErr(w, r, err)
		return
	}
	a, err := s.store.GetArtifacts(r.Context(), orgID, checkID, resultID)
	if err != nil {
		s.storeErr(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	s.render(w, r, http.StatusOK, "result", c.Name+": failed run", "checks", artifactsPage{Check: c, Artifacts: a, Rows: waterfall(a.RequestLog)})
}

func (s *Server) handleScreenshot(w http.ResponseWriter, r *http.Request) {
	checkID, resultID, ok := pathIDs(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	a, err := s.store.GetArtifacts(r.Context(), sessionFrom(r.Context()).Org.ID, checkID, resultID)
	if err == nil && len(a.Screenshot) == 0 {
		err = store.ErrNotFound
	}
	if err != nil {
		s.storeErr(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	// Never cached: the browser would serve it again after logout or to
	// another account on the same profile, without the org check.
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Disposition", "inline")
	w.Write(a.Screenshot)
}
