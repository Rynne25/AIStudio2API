package requestdb

import (
	"testing"
	"time"
)

func TestBucketStartsNilLocationAndZeroSize(t *testing.T) {
	now := time.Now()
	if got := bucketStarts(now.Add(-15*time.Minute), now, 0, nil); got != nil {
		t.Fatalf("expected nil for zero bucket size, got %v", got)
	}
	if got := bucketStarts(now.Add(-48*time.Hour), now, 24*time.Hour, nil); len(got) == 0 {
		t.Fatalf("expected daily buckets with nil location fallback")
	}
	if got := bucketStarts(now.Add(-15*time.Minute), now, 15*time.Minute, nil); len(got) == 0 {
		t.Fatalf("expected non-empty buckets for 15m window")
	}
}
