//go:build windows

package app

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	syncpkg "github.com/Mag1cFall/AIStudio2API/internal/sync"
	"golang.org/x/sys/windows/registry"
)

const (
	chromePoliciesKeyPath    = `SOFTWARE\Policies\Google\Chrome`
	chromeDBSCPolicyValue    = "BoundSessionCredentialsEnabled"
	chromeDBSCPolicyMarker   = "runtime/chrome-dbsc-policy-applied.json"
)

type chromeDBSCPolicyMarkerState struct {
	AppliedAt string `json:"appliedAt"`
	Scope     string `json:"scope"`
}

func ensureChromeDBSCPolicyDisabledOnce(logFn func(source, level, message string, attrs ...any)) {
	applied, scope, err := applyChromeDBSCPolicy(
		syncpkg.IsMasterReceiverMachine(),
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
