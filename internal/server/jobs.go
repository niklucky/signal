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
	rollupEvery          = 5 * time.Minute
	rollupRecent         = 2 * time.Hour
	dirtyBatch           = 1000
	backfillStep         = 24 * time.Hour
	backfillStepsPerTick = 7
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

// rawCutoff is the hour-aligned retention boundary: raw results before it
// are pruned (whole hours only) and never re-rolled; every retained hour is
// complete and may be re-rolled.
func (s *Server) rawCutoff(now time.Time) time.Time {
	if s.cfg.RetentionDays <= 0 {
		return time.Time{}
	}
	return store.HourStart(now.AddDate(0, 0, -s.cfg.RetentionDays))
}

// maxResultAge is how old an uploaded result may be: at most a week, and
// young enough that its hour is still retained (so it can be rolled up).
func (s *Server) maxResultAge() time.Duration {
	age := 7 * 24 * time.Hour
	if s.cfg.RetentionDays > 0 {
		age = min(age, time.Duration(s.cfg.RetentionDays)*24*time.Hour-2*time.Hour)
	}
	return max(age, time.Hour)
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
	// Up to a week per tick: the initial backfill finishes within hours, and
	// a gap after downtime is closed on the next tick.
	for range backfillStepsPerTick {
		more, err := s.store.BackfillStep(ctx, backfillStep, cutoff, recentFrom)
		if err != nil {
			slog.Error("rollup backfill failed", "err", err)
			break
		}
		if !more {
			break
		}
		slog.Debug("backfilled rollups", "step", backfillStep)
	}
}

func (s *Server) cleanup(ctx context.Context, now time.Time) {
	if s.cfg.RetentionDays > 0 {
		boundary := s.rawCutoff(now)
		// Roll up the hours about to be pruned from raw first; if that
		// fails, keep the raw data so a later run can retry.
		if err := s.store.FinalizeBefore(ctx, boundary); err != nil {
			slog.Error("finalizing rollups failed; not pruning raw results", "err", err)
		} else if n, err := s.store.DeleteResultsBefore(ctx, boundary); err != nil {
			slog.Error("retention cleanup failed", "err", err)
		} else if n > 0 {
			slog.Info("deleted old results", "count", n, "before", boundary)
		}
	}
	if s.cfg.RollupRetentionDays > 0 {
		if _, err := s.store.DeleteRollupsBefore(ctx, now.AddDate(0, 0, -s.cfg.RollupRetentionDays)); err != nil {
			slog.Error("rollup retention cleanup failed", "err", err)
		}
	}
	if _, err := s.store.PruneArtifacts(ctx, store.ArtifactsPerCheck); err != nil {
		slog.Error("artifact cleanup failed", "err", err)
	}
	if _, err := s.store.DeleteOldNotifications(ctx, now.AddDate(0, 0, -30)); err != nil {
		slog.Error("notification cleanup failed", "err", err)
	}
	if _, err := s.store.DeleteStaleInvites(ctx, now.AddDate(0, 0, -30)); err != nil {
		slog.Error("invite cleanup failed", "err", err)
	}
	if _, err := s.store.DeleteExpiredSessions(ctx); err != nil {
		slog.Error("session cleanup failed", "err", err)
	}
	if err := s.store.DeleteExpiredEnrollmentTokens(ctx); err != nil {
		slog.Error("enrollment token cleanup failed", "err", err)
	}
}
