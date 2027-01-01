//go:build windows

package app

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"

	_ "github.com/mattn/go-sqlite3"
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

func TestResetBoundChromeSessionsOnce(t *testing.T) {
	tmp := t.TempDir()
	chromeRoot := filepath.Join(tmp, "User Data")
	profDir := filepath.Join(chromeRoot, "Default")
	netDir := filepath.Join(profDir, "Network")
	if err := os.MkdirAll(netDir, 0o755); err != nil {
		t.Fatal(err)
	}

	webDataDB, err := sql.Open("sqlite3", filepath.Join(profDir, "Web Data"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := webDataDB.Exec(`
		CREATE TABLE token_service (service TEXT PRIMARY KEY, encrypted_token BLOB, binding_key BLOB);
		INSERT INTO token_service VALUES ('AccountId-bound1', X'0102', X'aabbcc');
		INSERT INTO token_service VALUES ('AccountId-clean1', X'0304', X'');
	`); err != nil {
		webDataDB.Close()
		t.Fatal(err)
	}
	webDataDB.Close()

	cookiesDB, err := sql.Open("sqlite3", filepath.Join(netDir, "Cookies"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cookiesDB.Exec(`
		CREATE TABLE cookies (host_key TEXT, name TEXT, value TEXT);
		INSERT INTO cookies VALUES ('.google.com', '__Secure-1PSIDRTS', 'rts_val');
		INSERT INTO cookies VALUES ('.google.com', 'SID', 'sid_val');
		INSERT INTO cookies VALUES ('.github.com', 'user_session', 'keep_me');
	`); err != nil {
		cookiesDB.Close()
		t.Fatal(err)
	}
	cookiesDB.Close()

	marker := filepath.Join(tmp, "runtime", "chrome-dbsc-reset-done.json")
	backupRoot := filepath.Join(tmp, "runtime", "backups")

	// Master receiver must skip without touching Chrome or creating marker.
	masterRes, err := resetBoundChromeSessionsOnce(true, marker, backupRoot, chromeRoot, func() bool { return true }, func() error {
		t.Fatal("stopChrome must not run on master receiver")
		return nil
	})
	if err != nil || masterRes.SkippedReason != "master_receiver" {
		t.Fatalf("unexpected master result: %+v err=%v", masterRes, err)
	}

	stopCount := 0
	res, err := resetBoundChromeSessionsOnce(
		false,
		marker,
		backupRoot,
		chromeRoot,
		func() bool { return true },
		func() error {
			stopCount++
			return nil
		},
	)
	if err != nil {
		t.Fatalf("resetBoundChromeSessionsOnce failed: %v", err)
	}
	if stopCount != 1 || !res.ChromeKilled || res.ClearedTokens != 1 || res.ClearedCookies != 2 {
		t.Fatalf("unexpected reset result: %+v stopCount=%d", res, stopCount)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("expected reset marker to exist: %v", err)
	}

	// Verify bound token & google cookies were removed while unbound token & github cookie stayed intact.
	checkWD, err := sql.Open("sqlite3", filepath.Join(profDir, "Web Data"))
	if err != nil {
		t.Fatal(err)
	}
	defer checkWD.Close()
	var remainingService string
	if err := checkWD.QueryRow(`SELECT service FROM token_service`).Scan(&remainingService); err != nil || remainingService != "AccountId-clean1" {
		t.Fatalf("expected only AccountId-clean1 to remain, got %q err=%v", remainingService, err)
	}

	checkCK, err := sql.Open("sqlite3", filepath.Join(netDir, "Cookies"))
	if err != nil {
		t.Fatal(err)
	}
	defer checkCK.Close()
	var remainingHost string
	if err := checkCK.QueryRow(`SELECT host_key FROM cookies`).Scan(&remainingHost); err != nil || remainingHost != ".github.com" {
		t.Fatalf("expected only .github.com cookie to remain, got %q err=%v", remainingHost, err)
	}

	// Second run must skip immediately via marker.
	res2, err := resetBoundChromeSessionsOnce(false, marker, backupRoot, chromeRoot, func() bool { return true }, func() error {
		t.Fatal("stopChrome must not run on second boot")
		return nil
	})
	if err != nil || res2.SkippedReason != "already_done" {
		t.Fatalf("expected second run to skip, got %+v err=%v", res2, err)
	}
}
