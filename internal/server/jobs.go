package server

import (
	"context"
	"log/slog"
	"time"
)

// Rollup windows: the recent window catches the current and previous hour;
// the late window absorbs results that agents buffered while offline.
const (
	rollupEvery      = 5 * time.Minute
	rollupRecent     = 2 * time.Hour
	rollupLateWindow = 48 * time.Hour
)

// RunJobs runs periodic maintenance until ctx is cancelled.
func (s *Server) RunJobs(ctx context.Context) {
	t := time.NewTicker(rollupEvery)
	defer t.Stop()
	var lastHourly time.Time
	for {
		now := time.Now()
		window := rollupRecent
		if now.Sub(lastHourly) >= time.Hour {
			window = rollupLateWindow
			lastHourly = now
			s.cleanup(ctx)
		}
		s.rollup(ctx, now.Add(-window), now)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (s *Server) rollup(ctx context.Context, from, to time.Time) {
	start := time.Now()
	n, err := s.store.RollupResults(ctx, from, to)
	if err != nil {
		slog.Error("rollup failed", "err", err)
		return
	}
	slog.Debug("rolled up results", "rows", n, "from", from, "dur", time.Since(start))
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
	if s.cfg.RollupRetentionDays > 0 {
		if _, err := s.store.DeleteRollupsBefore(ctx, time.Now().AddDate(0, 0, -s.cfg.RollupRetentionDays)); err != nil {
			slog.Error("rollup retention cleanup failed", "err", err)
		}
	}
	if _, err := s.store.DeleteExpiredSessions(ctx); err != nil {
		slog.Error("session cleanup failed", "err", err)
	}
	if err := s.store.DeleteExpiredEnrollmentTokens(ctx); err != nil {
		slog.Error("enrollment token cleanup failed", "err", err)
	}
}
