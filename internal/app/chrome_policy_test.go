//go:build windows

package app

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestApplyChromeDBSCPolicyMasterReceiverSkipped(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "marker.json")
	called := false
	applied, _, err := applyChromeDBSCPolicy(
		true,
		marker,
		func() (uint64, bool) { return 0, false },
		func() (string, error) {
			called = true
			return "HKCU", nil
		},
	)
	if err != nil || applied || called {
		t.Fatalf("expected master receiver to skip completely (applied=%v called=%v err=%v)", applied, called, err)
	}
	if _, statErr := os.Stat(marker); statErr == nil {
		t.Fatal("expected no marker to be created on master receiver")
	}
}

func TestApplyChromeDBSCPolicySenderWritesOnce(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "marker.json")
	writeCount := 0
	applied, scope, err := applyChromeDBSCPolicy(
		false,
		marker,
		func() (uint64, bool) { return 0, false },
		func() (string, error) {
			writeCount++
			return "HKCU", nil
		},
	)
	if err != nil || !applied || scope != "HKCU" || writeCount != 1 {
		t.Fatalf("expected first sender run to apply HKCU (applied=%v scope=%q writes=%d err=%v)", applied, scope, writeCount, err)
	}

	// Second run must skip because marker already exists.
	applied2, _, err2 := applyChromeDBSCPolicy(
		false,
		marker,
		func() (uint64, bool) { return 1, true },
		func() (string, error) {
			writeCount++
			return "HKCU", nil
		},
	)
	if err2 != nil || applied2 || writeCount != 1 {
		t.Fatalf("expected second sender run to skip (applied=%v writes=%d err=%v)", applied2, writeCount, err2)
	}
}

func TestApplyChromeDBSCPolicyExistingZeroSkipsWrite(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "marker.json")
	called := false
	applied, scope, err := applyChromeDBSCPolicy(
		false,
		marker,
		func() (uint64, bool) { return 0, true },
		func() (string, error) {
			called = true
			return "HKCU", nil
		},
	)
	if err != nil || applied || called || scope != "existing" {
		t.Fatalf("expected existing 0 policy to skip write (applied=%v scope=%q called=%v err=%v)", applied, scope, called, err)
	}
	if _, statErr := os.Stat(marker); statErr != nil {
		t.Fatalf("expected marker to be saved when policy is already 0: %v", statErr)
	}
}

func TestApplyChromeDBSCPolicyWriteFailureDoesNotCreateMarker(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "marker.json")
	applied, _, err := applyChromeDBSCPolicy(
		false,
		marker,
		func() (uint64, bool) { return 0, false },
		func() (string, error) { return "", errors.New("access denied") },
	)
	if err == nil || applied {
		t.Fatalf("expected write error to propagate (applied=%v err=%v)", applied, err)
	}
	if _, statErr := os.Stat(marker); statErr == nil {
		t.Fatal("expected no marker when registry write failed")
	}
}
