package mitm

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	_ "github.com/mattn/go-sqlite3"
)

const (
	KeyringTarget        = "gemini:antigravity"
	KeyringUnifiedTarget = "gemini:antigravity-unified"
	KeyringAltTarget     = "Antigravity"
	KeyringUser          = "antigravity"
	KeyringUnifiedUser   = "antigravity-unified"

	MockBypassTokenPrefix = "mock-antigravity-bypass-token-"
)

// WriteSystemKeyring stores the OAuth payload in the OS credential store.
func WriteSystemKeyring(payload oauthTokenPayload) error {
	return writeSystemKeyringPlatform(payload)
}

// ReadSystemKeyring reads the OAuth payload from the OS credential store, if present.
func ReadSystemKeyring() (*oauthTokenPayload, error) {
	return readSystemKeyringPlatform()
}

// DeleteSystemKeyring removes the OAuth payload from the OS credential store.
func DeleteSystemKeyring() error {
	return deleteSystemKeyringPlatform(false)
}

// DeleteMockSystemKeyring removes only mock bypass entries from the OS credential store,
// leaving any real user credentials in other slots untouched.
func DeleteMockSystemKeyring() error {
	return deleteSystemKeyringPlatform(true)
}

func isMockBypassAccessToken(tok string) bool {
	return strings.HasPrefix(strings.TrimSpace(tok), MockBypassTokenPrefix)
}

func prepareKeyringPayloads(payload oauthTokenPayload) (legacyRaw, unifiedRaw []byte, err error) {
	legacyPayload := payload
	legacyPayload.Unified = false
	legacyPayload.WriterID = ""
	legacyRaw, err = json.Marshal(legacyPayload)
	if err != nil {
		return nil, nil, err
	}

	unifiedPayload := payload
	unifiedPayload.Unified = true
	if strings.TrimSpace(unifiedPayload.WriterID) == "" {
		unifiedPayload.WriterID = newRandomUUID()
	}
	unifiedRaw, err = json.Marshal(unifiedPayload)
	if err != nil {
		return nil, nil, err
	}
	return legacyRaw, unifiedRaw, nil
}

// DefaultAntigravityStateDBPaths returns candidate SQLite state.vscdb paths for Antigravity clients.
func DefaultAntigravityStateDBPaths() []string {
	var roots []string
	if runtime.GOOS == "windows" {
		if appData := strings.TrimSpace(os.Getenv("APPDATA")); appData != "" {
			roots = append(roots,
				filepath.Join(appData, "Antigravity", "User", "globalStorage", "state.vscdb"),
				filepath.Join(appData, "Antigravity IDE", "User", "globalStorage", "state.vscdb"),
			)
		}
		return roots
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return nil
	}
	if runtime.GOOS == "darwin" {
		return []string{
			filepath.Join(home, "Library", "Application Support", "Antigravity", "User", "globalStorage", "state.vscdb"),
			filepath.Join(home, "Library", "Application Support", "Antigravity IDE", "User", "globalStorage", "state.vscdb"),
		}
	}
	return []string{
		filepath.Join(home, ".config", "Antigravity", "User", "globalStorage", "state.vscdb"),
		filepath.Join(home, ".config", "Antigravity IDE", "User", "globalStorage", "state.vscdb"),
	}
}

// InjectStateDB writes protobuf-encoded Antigravity auth state into state.vscdb with backup/rollback.
func InjectStateDB(dbPath string, params OAuthTokenPayloadParams) error {
	if strings.TrimSpace(dbPath) == "" {
		return fmt.Errorf("mitm: state.vscdb path is empty")
	}
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		return fmt.Errorf("mitm: create state.vscdb dir: %w", err)
	}

	backupPath := dbPath + ".backup"
	hadOriginal := false
	if raw, err := os.ReadFile(dbPath); err == nil {
		hadOriginal = true
		_ = writeFileAtomic(backupPath, raw, 0o600)
	}

	err := writeStateDBRows(dbPath, params)
	if err != nil && hadOriginal {
		if backupRaw, readErr := os.ReadFile(backupPath); readErr == nil {
			_ = writeFileAtomic(dbPath, backupRaw, 0o600)
		}
	}
	return err
}

func writeStateDBRows(dbPath string, params OAuthTokenPayloadParams) error {
	dsn := fmt.Sprintf("file:%s?_busy_timeout=2500", filepath.ToSlash(dbPath))
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return fmt.Errorf("mitm: open state.vscdb: %w", err)
	}
	defer db.Close()

	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS ItemTable (key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB);`); err != nil {
		return fmt.Errorf("mitm: ensure ItemTable: %w", err)
	}

	machineID := strings.TrimSpace(params.ServiceMachineID)
	if machineID == "" {
		_ = db.QueryRow(`SELECT value FROM ItemTable WHERE key = ?`, "storage.serviceMachineId").Scan(&machineID)
		if strings.TrimSpace(machineID) == "" {
			machineID = newRandomUUID()
		}
	}

	oauthPayload, err := BuildOAuthTokenPayload(params)
	if err != nil {
		return err
	}

	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("mitm: begin state.vscdb tx: %w", err)
	}
	defer func() {
		if tx != nil {
			_ = tx.Rollback()
		}
	}()

	entries := []struct{ k, v string }{
		{"storage.serviceMachineId", machineID},
		{"telemetry.serviceMachineId", machineID},
		{"antigravityUnifiedStateSync.oauthToken", oauthPayload},
		{"antigravityOnboarding", "true"},
	}
	if statusPayload := BuildUserStatusPayload(params.Email); statusPayload != "" {
		entries = append(entries, struct{ k, v string }{"antigravityUnifiedStateSync.userStatus", statusPayload})
	}
	if entPayload := BuildEnterprisePreferencesPayload(params.ProjectID); entPayload != "" {
		entries = append(entries, struct{ k, v string }{"antigravityUnifiedStateSync.enterprisePreferences", entPayload})
	}

	for _, e := range entries {
		if _, err := tx.Exec(`INSERT OR REPLACE INTO ItemTable (key, value) VALUES (?, ?)`, e.k, e.v); err != nil {
			return fmt.Errorf("mitm: upsert %s: %w", e.k, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("mitm: commit state.vscdb: %w", err)
	}
	tx = nil
	return nil
}

// CheckStateDB inspects whether state.vscdb contains a valid antigravityUnifiedStateSync.oauthToken entry.
func CheckStateDB(dbPath string) bool {
	if strings.TrimSpace(dbPath) == "" {
		return false
	}
	if _, err := os.Stat(dbPath); err != nil {
		return false
	}
	dsn := fmt.Sprintf("file:%s?mode=ro&_busy_timeout=1000", filepath.ToSlash(dbPath))
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return false
	}
	defer db.Close()

	var rawVal string
	if err := db.QueryRow(`SELECT value FROM ItemTable WHERE key = ?`, "antigravityUnifiedStateSync.oauthToken").Scan(&rawVal); err != nil {
		return false
	}
	refresh, access, err := DecodeOAuthTokenPayload(rawVal)
	return err == nil && (refresh != "" || access != "")
}

func newRandomUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b[:])
	return fmt.Sprintf("%s-%s-%s-%s-%s", h[0:8], h[8:12], h[12:16], h[16:20], h[20:32])
}
