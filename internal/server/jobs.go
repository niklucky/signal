package server

import (
	"context"
	"log/slog"
	"time"

	"github.com/niklucky/signal/internal/store"
)

// Rollup schedule. Every tick re-rolls the recent window (current and
// previous hour), consumes hours marked dirty by late results, and advances
// the backfill of older raw history by one day.
const (
	rollupEvery  = 5 * time.Minute
	rollupRecent = 2 * time.Hour
	dirtyBatch   = 1000
	backfillStep = 24 * time.Hour
)

// RunJobs runs periodic maintenance until ctx is cancelled.
func (s *Server) RunJobs(ctx context.Context) {
	t := time.NewTicker(rollupEvery)
	defer t.Stop()
	var lastCleanup time.Time
	for {
		now := time.Now()
		// Roll up before pruning, so hours are complete when rolled.
		s.rollup(ctx, now)
		if now.Sub(lastCleanup) >= time.Hour {
			lastCleanup = now
			s.cleanup(ctx, now)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// rawCutoff is the hour-aligned start of retained raw results. Hours before
// it may be pruned (partially, at the boundary) and are never re-rolled.
func (s *Server) rawCutoff(now time.Time) time.Time {
	if s.cfg.RetentionDays <= 0 {
		return time.Time{}
	}
	return store.HourStart(now.AddDate(0, 0, -s.cfg.RetentionDays)).Add(time.Hour)
}

func (s *Server) rollup(ctx context.Context, now time.Time) {
	cutoff := s.rawCutoff(now)
	recentFrom := store.HourStart(now.Add(-rollupRecent))
	if _, err := s.store.RollupWindow(ctx, recentFrom, now, cutoff); err != nil {
		slog.Error("rollup failed", "err", err)
		return
	}
	if n, err := s.store.RollupDirty(ctx, dirtyBatch, cutoff); err != nil {
		slog.Error("dirty rollup failed", "err", err)
	} else if n > 0 {
		slog.Debug("rolled up late results", "hours", n)
	}
	if more, err := s.store.BackfillStep(ctx, backfillStep, cutoff, recentFrom); err != nil {
		slog.Error("rollup backfill failed", "err", err)
	} else if more {
		slog.Info("backfilling rollups from raw history")
	}
}

func (s *Server) cleanup(ctx context.Context, now time.Time) {
	if s.cfg.RetentionDays > 0 {
		// Prune strictly before the cutoff hour; that hour stays complete.
		before := s.rawCutoff(now).Add(-time.Hour)
		n, err := s.store.DeleteResultsBefore(ctx, before)
		if err != nil {
			slog.Error("retention cleanup failed", "err", err)
		} else if n > 0 {
			slog.Info("deleted old results", "count", n, "before", before)
		}
	}
	if s.cfg.RollupRetentionDays > 0 {
		if _, err := s.store.DeleteRollupsBefore(ctx, now.AddDate(0, 0, -s.cfg.RollupRetentionDays)); err != nil {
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
