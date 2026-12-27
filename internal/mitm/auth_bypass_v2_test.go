package mitm

import (
	"database/sql"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestProtobufPayloadsEncodeDecode(t *testing.T) {
	b64, err := BuildOAuthTokenPayload(OAuthTokenPayloadParams{
		RefreshToken: "1//test-refresh-token",
		AccessToken:  "ya29.test-access-token",
		ProjectID:    "proj-123",
		IsGCPTOS:     true,
		Email:        "corp@company.com",
	})
	if err != nil {
		t.Fatalf("BuildOAuthTokenPayload: %v", err)
	}
	refresh, access, err := DecodeOAuthTokenPayload(b64)
	if err != nil {
		t.Fatalf("DecodeOAuthTokenPayload: %v", err)
	}
	if refresh != "1//test-refresh-token" || access != "ya29.test-access-token" {
		t.Fatalf("unexpected decoded tokens: refresh=%q access=%q", refresh, access)
	}

	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "authStateWithContextSentinelKey") || !strings.Contains(string(raw), "oauthTokenInfoSentinelKey") {
		t.Fatalf("expected sentinel keys in protobuf payload")
	}

	// Personal email must force isGcpTos=false.
	personalB64, err := BuildOAuthTokenPayload(OAuthTokenPayloadParams{
		RefreshToken: "1//personal-refresh",
		IsGCPTOS:     true,
		Email:        "user@gmail.com",
	})
	if err != nil {
		t.Fatal(err)
	}
	personalRaw, _ := base64.StdEncoding.DecodeString(personalB64)
	if !strings.Contains(string(personalRaw), `"isGcpTos":false`) {
		t.Fatalf("expected personal email to force isGcpTos=false")
	}

	if BuildUserStatusPayload("") != "" {
		t.Fatalf("expected empty user status for empty email")
	}
	if us := BuildUserStatusPayload("user@example.com"); us == "" {
		t.Fatalf("expected non-empty user status payload")
	}
	if ep := BuildEnterprisePreferencesPayload("proj-xyz"); ep == "" {
		t.Fatalf("expected non-empty enterprise preferences payload")
	}
}

func TestStateDBInjectCheckAndBackup(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "state.vscdb")

	// Seed an initial DB to verify backup creation.
	db, err := sql.Open("sqlite3", filepath.ToSlash(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE ItemTable (key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB); INSERT INTO ItemTable VALUES ('existing', 'val');`); err != nil {
		db.Close()
		t.Fatal(err)
	}
	db.Close()

	if CheckStateDB(dbPath) {
		t.Fatalf("expected CheckStateDB=false before injection")
	}

	err = InjectStateDB(dbPath, OAuthTokenPayloadParams{
		RefreshToken: "1//db-refresh",
		AccessToken:  "ya29.db-access",
		Email:        "dev@example.com",
		ProjectID:    "proj-1",
	})
	if err != nil {
		t.Fatalf("InjectStateDB: %v", err)
	}

	if _, statErr := os.Stat(dbPath + ".backup"); statErr != nil {
		t.Fatalf("expected .backup file to be created: %v", statErr)
	}
	if !CheckStateDB(dbPath) {
		t.Fatalf("expected CheckStateDB=true after injection")
	}

	// Verify existing unrelated row is preserved.
	db2, err := sql.Open("sqlite3", filepath.ToSlash(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	var existing string
	if err := db2.QueryRow(`SELECT value FROM ItemTable WHERE key = 'existing'`).Scan(&existing); err != nil || existing != "val" {
		t.Fatalf("expected existing row preserved, got %q err=%v", existing, err)
	}
}

func TestStateDBRollbackOnInvalidParams(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "state.vscdb")
	orig := []byte("original-db-placeholder")
	if err := os.WriteFile(dbPath, orig, 0o600); err != nil {
		t.Fatal(err)
	}

	// Missing RefreshToken triggers error after backup, restoring original file.
	err := InjectStateDB(dbPath, OAuthTokenPayloadParams{Email: "fail@example.com"})
	if err == nil {
		t.Fatalf("expected error for missing refresh token")
	}
	got, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(orig) {
		t.Fatalf("expected rollback to restore original bytes")
	}
}
