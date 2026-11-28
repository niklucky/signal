package server

import (
	"context"
	"log/slog"
	"time"
)

// RunJobs runs periodic maintenance until ctx is cancelled.
func (s *Server) RunJobs(ctx context.Context) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		s.cleanup(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (s *Server) cleanup(ctx context.Context) {
	if s.cfg.RetentionDays > 0 {
		before := time.Now().AddDate(0, 0, -s.cfg.RetentionDays)
		n, err := s.store.DeleteResultsBefore(ctx, before)
		if err != nil {
			slog.Error("retention cleanup failed", "err", err)
		} else if n > 0 {
			slog.Info("deleted old results", "count", n, "before", before)
		}
	}
	if _, err := s.store.DeleteExpiredSessions(ctx); err != nil {
		slog.Error("session cleanup failed", "err", err)
	}
	if err := s.store.DeleteExpiredEnrollmentTokens(ctx); err != nil {
		slog.Error("enrollment token cleanup failed", "err", err)
	}
}
