package server

import (
	"testing"
	"time"
)

func TestRetentionWindows(t *testing.T) {
	s := &Server{cfg: Config{RetentionDays: 1}}
	if got := s.maxResultAge(); got != 22*time.Hour {
		t.Fatalf("1-day retention: accepted age %v, want 22h", got)
	}
	now := time.Date(2026, 11, 28, 12, 34, 0, 0, time.UTC)
	if got := s.rawCutoff(now); !got.Equal(time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)) {
		t.Fatalf("cutoff %v", got)
	}
	s.cfg.RetentionDays = 30
	if got := s.maxResultAge(); got != 7*24*time.Hour {
		t.Fatalf("30-day retention: accepted age %v, want 7d", got)
	}
	s.cfg.RetentionDays = 0
	if got := s.rawCutoff(now); !got.IsZero() || s.maxResultAge() != 7*24*time.Hour {
		t.Fatalf("retention disabled: cutoff %v age %v", got, s.maxResultAge())
	}
}
