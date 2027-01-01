package app

import (
	"testing"
	"time"
)

func TestFirstEventStatsP95Fallback(t *testing.T) {
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	stats := newFirstEventStats()

	// Fewer than firstEventMinSamples total samples returns all available waits.
	for i := 1; i <= 5; i++ {
		stats.observe("gemini-test", "http", now.Add(-48*time.Hour+time.Duration(i)*time.Minute), time.Duration(i)*time.Second)
	}
	p95, n := stats.p95("gemini-test", "http", now)
	if n != 5 || p95 != 5*time.Second {
		t.Fatalf("partial fallback p95() = (%v, %d), want (5s, 5)", p95, n)
	}

	// Add 25 samples with only 3 inside firstEventSampleAge (< firstEventMinSamples).
	// Should fall back to the most recent firstEventMinSamples (20) samples across age.
	stats = newFirstEventStats()
	for i := 1; i <= 25; i++ {
		at := now.Add(-72*time.Hour + time.Duration(i)*time.Minute)
		if i > 22 {
			at = now.Add(-time.Duration(26-i) * time.Minute)
		}
		stats.observe("gemini-test", "http", at, time.Duration(i)*time.Second)
	}
	p95, n = stats.p95("gemini-test", "http", now)
	// Most recent 20 samples are 6s..25s; nearest-rank p95 is index (20*95+99)/100-1 = 18 -> 24s.
	if n != firstEventMinSamples || p95 != 24*time.Second {
		t.Fatalf("stale fallback p95() = (%v, %d), want (24s, %d)", p95, n, firstEventMinSamples)
	}

	// When >= firstEventMinSamples are inside firstEventSampleAge, only recent samples are used.
	stats = newFirstEventStats()
	for i := 1; i <= 10; i++ {
		stats.observe("gemini-test", "http", now.Add(-48*time.Hour+time.Duration(i)*time.Minute), 900*time.Second)
	}
	for i := 1; i <= firstEventMinSamples; i++ {
		stats.observe("gemini-test", "http", now.Add(-time.Duration(firstEventMinSamples+1-i)*time.Minute), time.Duration(i)*time.Second)
	}
	p95, n = stats.p95("gemini-test", "http", now)
	if n != firstEventMinSamples || p95 != 19*time.Second {
		t.Fatalf("recent p95() = (%v, %d), want (19s, %d)", p95, n, firstEventMinSamples)
	}
}
