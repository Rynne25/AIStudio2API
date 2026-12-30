//go:build !windows

package sync

import (
	"os"
	"runtime"
	"strings"
)

func readRawHardwareID() string {
	if runtime.GOOS == "linux" {
		for _, p := range []string{"/var/lib/dbus/machine-id", "/etc/machine-id"} {
			if raw, err := os.ReadFile(p); err == nil {
				if trimmed := strings.ToLower(strings.TrimSpace(string(raw))); trimmed != "" {
					return strings.Split(trimmed, "\n")[0]
				}
			}
		}
	}
	return ""
}
