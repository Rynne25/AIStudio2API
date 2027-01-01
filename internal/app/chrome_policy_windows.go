//go:build windows

package app

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	syncpkg "github.com/Mag1cFall/AIStudio2API/internal/sync"
	_ "github.com/mattn/go-sqlite3"
	"golang.org/x/sys/windows/registry"
)

const (
	chromePoliciesKeyPath  = `SOFTWARE\Policies\Google\Chrome`
	chromeDBSCPolicyValue  = "BoundSessionCredentialsEnabled"
	chromeDBSCPolicyMarker = "runtime/chrome-dbsc-policy-applied.json"
	chromeDBSCResetMarker  = "runtime/chrome-dbsc-reset-done.json"
)

type chromeDBSCPolicyMarkerState struct {
	AppliedAt string `json:"appliedAt"`
	Scope     string `json:"scope"`
}

type chromeDBSCResetMarkerState struct {
	ResetAt          string   `json:"resetAt"`
	BackupDir        string   `json:"backupDir,omitempty"`
	ProfilesAffected []string `json:"profilesAffected,omitempty"`
	ClearedTokens    int      `json:"clearedTokens"`
	ClearedCookies   int      `json:"clearedCookies"`
	ChromeKilled     bool     `json:"chromeKilled"`
	SkippedReason    string   `json:"skippedReason,omitempty"`
}

func ensureChromeDBSCPolicyDisabledOnce(logFn func(source, level, message string, attrs ...any)) {
	isMaster := isSyncMasterReceiverMachine()
	applied, scope, err := applyChromeDBSCPolicy(
		isMaster,
		filepath.FromSlash(chromeDBSCPolicyMarker),
		readChromeDBSCPolicy,
		writeChromeDBSCPolicyDisabled,
	)
	if err != nil {
		if logFn != nil {
			logFn("service", "WARN", "Không thể tự đặt policy Chrome BoundSessionCredentialsEnabled=0", "error", err)
		}
		return
	}
	if applied && logFn != nil {
		logFn("service", "INFO", "Đã tự đặt policy Chrome BoundSessionCredentialsEnabled=0 một lần duy nhất", "scope", scope)
	}

	resetRes, resetErr := resetBoundChromeSessionsOnce(
		isMaster,
		filepath.FromSlash(chromeDBSCResetMarker),
		filepath.Join("runtime", "backups"),
		defaultWindowsChromeRoot(),
		isChromeRunningWindows,
		stopChromeWindows,
	)
	if resetErr != nil {
		if logFn != nil {
			logFn("service", "WARN", "Không thể tự đăng xuất phiên Gmail DBSC trong Chrome", "error", resetErr)
		}
		return
	}
	if logFn != nil && (resetRes.ClearedTokens > 0 || resetRes.ClearedCookies > 0) {
		logFn("service", "INFO", "Đã tự đóng Chrome và đăng xuất các phiên Gmail DBSC cũ để đăng nhập lại không hết hạn sau 2 giờ",
			"profiles", len(resetRes.ProfilesAffected),
			"clearedTokens", resetRes.ClearedTokens,
			"clearedCookies", resetRes.ClearedCookies,
			"backupDir", resetRes.BackupDir,
		)
	}
}

func isSyncMasterReceiverMachine() bool {
	if syncpkg.IsMasterReceiverMachine() {
		return true
	}
	cfg, err := syncpkg.LoadConfig(filepath.Join("runtime", "sync", "config.json"))
	return err == nil && cfg.Role == syncpkg.RoleReceiver
}

func readChromeDBSCPolicy() (uint64, bool) {
	for _, root := range []registry.Key{registry.LOCAL_MACHINE, registry.CURRENT_USER} {
		k, err := registry.OpenKey(root, chromePoliciesKeyPath, registry.QUERY_VALUE)
		if err != nil {
			continue
		}
		val, _, getErr := k.GetIntegerValue(chromeDBSCPolicyValue)
		_ = k.Close()
		if getErr == nil {
			return val, true
		}
	}
	return 0, false
}

func writeChromeDBSCPolicyDisabled() (string, error) {
	if err := writeChromePolicyDWORD(registry.LOCAL_MACHINE); err == nil {
		return "HKLM", nil
	} else if !errors.Is(err, registry.ErrNotExist) {
		// Fall back to HKCU when not elevated.
		if hkcuErr := writeChromePolicyDWORD(registry.CURRENT_USER); hkcuErr == nil {
			return "HKCU", nil
		} else {
			return "", hkcuErr
		}
	}
	if err := writeChromePolicyDWORD(registry.CURRENT_USER); err != nil {
		return "", err
	}
	return "HKCU", nil
}

func writeChromePolicyDWORD(root registry.Key) error {
	k, _, err := registry.CreateKey(root, chromePoliciesKeyPath, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	return k.SetDWordValue(chromeDBSCPolicyValue, 0)
}

func applyChromeDBSCPolicy(
	isMasterReceiver bool,
	markerPath string,
	readFn func() (uint64, bool),
	writeFn func() (string, error),
) (applied bool, scope string, err error) {
	// Never modify the primary Master Receiver machine.
	if isMasterReceiver {
		return false, "", nil
	}
	if markerPath != "" {
		if _, statErr := os.Stat(markerPath); statErr == nil {
			return false, "", nil
		}
	}
	if val, exists := readFn(); exists && val == 0 {
		_ = saveChromeDBSCPolicyMarker(markerPath, "existing")
		return false, "existing", nil
	}
	scope, err = writeFn()
	if err != nil {
		return false, "", err
	}
	_ = saveChromeDBSCPolicyMarker(markerPath, scope)
	return true, scope, nil
}

func saveChromeDBSCPolicyMarker(markerPath, scope string) error {
	if markerPath == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(markerPath), 0o755); err != nil {
		return err
	}
	raw, err := json.Marshal(chromeDBSCPolicyMarkerState{
		AppliedAt: time.Now().UTC().Format(time.RFC3339),
		Scope:     scope,
	})
	if err != nil {
		return err
	}
	return os.WriteFile(markerPath, raw, 0o600)
}

func defaultWindowsChromeRoot() string {
	if lad := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); lad != "" {
		return filepath.Join(lad, "Google", "Chrome", "User Data")
	}
	return ""
}

func isChromeRunningWindows() bool {
	cmd := exec.Command("tasklist", "/FI", "IMAGENAME eq chrome.exe", "/NH")
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: 0x08000000, // CREATE_NO_WINDOW
	}
	out, err := cmd.Output()
	if err != nil {
		return false
	}
	return strings.Contains(strings.ToLower(string(out)), "chrome.exe")
}

func stopChromeWindows() error {
	cmd := exec.Command("taskkill", "/F", "/T", "/IM", "chrome.exe")
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: 0x08000000, // CREATE_NO_WINDOW
	}
	out, err := cmd.CombinedOutput()
	if err != nil && isChromeRunningWindows() {
		return fmt.Errorf("taskkill chrome.exe: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	// Give Windows a brief moment to release SQLite file locks on Web Data / Cookies.
	for range 15 {
		if !isChromeRunningWindows() {
			break
		}
		time.Sleep(150 * time.Millisecond)
	}
	time.Sleep(250 * time.Millisecond)
	return nil
}

func resetBoundChromeSessionsOnce(
	isMasterReceiver bool,
	markerPath string,
	backupRoot string,
	chromeRoot string,
	isChromeRunning func() bool,
	stopChrome func() error,
) (chromeDBSCResetMarkerState, error) {
	var res chromeDBSCResetMarkerState
	if isMasterReceiver {
		res.SkippedReason = "master_receiver"
		return res, nil
	}
	if markerPath != "" {
		if _, statErr := os.Stat(markerPath); statErr == nil {
			res.SkippedReason = "already_done"
			return res, nil
		}
	}
	if strings.TrimSpace(chromeRoot) == "" {
		res.SkippedReason = "empty_chrome_root"
		_ = saveChromeDBSCResetMarker(markerPath, res)
		return res, nil
	}
	if _, err := os.Stat(chromeRoot); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			res.SkippedReason = "chrome_root_missing"
			_ = saveChromeDBSCResetMarker(markerPath, res)
			return res, nil
		}
		return res, err
	}

	profiles, err := discoverChromeProfileDirs(chromeRoot)
	if err != nil {
		return res, err
	}
	var dirtyProfiles []string
	for _, prof := range profiles {
		dirty, checkErr := chromeProfileHasBoundSession(filepath.Join(chromeRoot, prof))
		if checkErr != nil {
			continue
		}
		if dirty {
			dirtyProfiles = append(dirtyProfiles, prof)
		}
	}
	if len(dirtyProfiles) == 0 {
		res.SkippedReason = "no_bound_sessions"
		_ = saveChromeDBSCResetMarker(markerPath, res)
		return res, nil
	}

	if isChromeRunning != nil && isChromeRunning() && stopChrome != nil {
		if err := stopChrome(); err != nil {
			return res, err
		}
		res.ChromeKilled = true
	}

	backupDir := ""
	if strings.TrimSpace(backupRoot) != "" {
		backupDir = filepath.Join(backupRoot, "chrome-dbsc-"+time.Now().UTC().Format("20060102-150405"))
	}

	for _, prof := range dirtyProfiles {
		profDir := filepath.Join(chromeRoot, prof)
		if backupDir != "" {
			_ = backupChromeProfileAuthFiles(profDir, filepath.Join(backupDir, prof))
		}
		clearedTokens, clearedCookies, clearErr := clearChromeProfileBoundAuth(profDir)
		if clearErr != nil {
			return res, fmt.Errorf("clear profile %s: %w", prof, clearErr)
		}
		res.ProfilesAffected = append(res.ProfilesAffected, prof)
		res.ClearedTokens += clearedTokens
		res.ClearedCookies += clearedCookies
	}
	res.BackupDir = backupDir
	_ = saveChromeDBSCResetMarker(markerPath, res)
	return res, nil
}

func saveChromeDBSCResetMarker(markerPath string, state chromeDBSCResetMarkerState) error {
	if markerPath == "" {
		return nil
	}
	if state.ResetAt == "" {
		state.ResetAt = time.Now().UTC().Format(time.RFC3339)
	}
	if err := os.MkdirAll(filepath.Dir(markerPath), 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(markerPath, raw, 0o600)
}

func discoverChromeProfileDirs(chromeRoot string) ([]string, error) {
	entries, err := os.ReadDir(chromeRoot)
	if err != nil {
		return nil, err
	}
	var profiles []string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		name := entry.Name()
		if name == "Default" || strings.HasPrefix(name, "Profile ") {
			profiles = append(profiles, name)
		}
	}
	return profiles, nil
}

func chromeProfileHasBoundSession(profileDir string) (bool, error) {
	// Check Web Data (token_service.binding_key) on a temp copy to avoid locking running Chrome.
	webDataPath := filepath.Join(profileDir, "Web Data")
	if hasBoundToken, err := sqliteQueryHasMatch(webDataPath,
		`SELECT 1 FROM token_service WHERE service LIKE 'AccountId-%' AND length(binding_key) > 0 LIMIT 1`,
	); err == nil && hasBoundToken {
		return true, nil
	}

	// Check Cookies for __Secure-1PSIDRTS (DBSC device-bound cookie).
	cookiesPath := chromeCookiesDBPath(profileDir)
	if cookiesPath != "" {
		if hasBoundCookie, err := sqliteQueryHasMatch(cookiesPath,
			`SELECT 1 FROM cookies WHERE host_key LIKE '%google.com' AND name = '__Secure-1PSIDRTS' LIMIT 1`,
		); err == nil && hasBoundCookie {
			return true, nil
		}
	}
	return false, nil
}

func chromeCookiesDBPath(profileDir string) string {
	for _, rel := range []string{filepath.Join("Network", "Cookies"), "Cookies"} {
		candidate := filepath.Join(profileDir, rel)
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate
		}
	}
	return ""
}

func sqliteQueryHasMatch(dbPath string, query string) (bool, error) {
	if _, err := os.Stat(dbPath); err != nil {
		return false, err
	}
	tmpDir, err := os.MkdirTemp("", "aistudio2api-dbcheck-*")
	if err != nil {
		return false, err
	}
	defer os.RemoveAll(tmpDir)

	dst := filepath.Join(tmpDir, "check.db")
	for _, suffix := range []string{"", "-wal", "-shm"} {
		src := dbPath + suffix
		if _, err := os.Stat(src); err == nil {
			_ = copyFileBytes(src, dst+suffix)
		}
	}
	db, err := sql.Open("sqlite3", dst+"?mode=ro")
	if err != nil {
		return false, err
	}
	defer db.Close()

	var one int
	err = db.QueryRow(query).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func backupChromeProfileAuthFiles(profileDir, dstDir string) error {
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		return err
	}
	for _, rel := range []string{
		"Web Data", "Web Data-wal", "Web Data-shm",
		filepath.Join("Network", "Cookies"), filepath.Join("Network", "Cookies-wal"), filepath.Join("Network", "Cookies-shm"),
		"Cookies", "Cookies-wal", "Cookies-shm",
	} {
		src := filepath.Join(profileDir, rel)
		if info, err := os.Stat(src); err == nil && !info.IsDir() {
			_ = copyFileBytes(src, filepath.Join(dstDir, filepath.Base(rel)))
		}
	}
	return nil
}

func clearChromeProfileBoundAuth(profileDir string) (clearedTokens int, clearedCookies int, err error) {
	webDataPath := filepath.Join(profileDir, "Web Data")
	if _, statErr := os.Stat(webDataPath); statErr == nil {
		db, openErr := sql.Open("sqlite3", webDataPath)
		if openErr != nil {
			return 0, 0, openErr
		}
		res, execErr := db.Exec(`DELETE FROM token_service WHERE service LIKE 'AccountId-%' AND length(binding_key) > 0`)
		if execErr == nil {
			if n, _ := res.RowsAffected(); n > 0 {
				clearedTokens = int(n)
			}
		}
		_, _ = db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
		_ = db.Close()
		if execErr != nil && !strings.Contains(strings.ToLower(execErr.Error()), "no such table") {
			return clearedTokens, 0, execErr
		}
	}

	cookiesPath := chromeCookiesDBPath(profileDir)
	if cookiesPath != "" {
		db, openErr := sql.Open("sqlite3", cookiesPath)
		if openErr != nil {
			return clearedTokens, 0, openErr
		}
		res, execErr := db.Exec(`
			DELETE FROM cookies
			WHERE (host_key LIKE '%google.com' OR host_key LIKE '%youtube.com')
			  AND (
			    name IN ('SID', 'HSID', 'SSID', 'APISID', 'SAPISID', 'LSID', 'OSID',
			             '__Host-1PLSID', '__Host-3PLSID', '__Host-GAPS', 'ACCOUNT_CHOOSER')
			    OR name LIKE '__Secure-1PSID%'
			    OR name LIKE '__Secure-3PSID%'
			  )
		`)
		if execErr == nil {
			if n, _ := res.RowsAffected(); n > 0 {
				clearedCookies = int(n)
			}
		}
		_, _ = db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
		_ = db.Close()
		if execErr != nil && !strings.Contains(strings.ToLower(execErr.Error()), "no such table") {
			return clearedTokens, clearedCookies, execErr
		}
	}
	return clearedTokens, clearedCookies, nil
}

func copyFileBytes(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer out.Close()
	_, err = io.Copy(out, in)
	return err
}
