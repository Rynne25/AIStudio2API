//go:build windows

package mitm

import (
	"fmt"
	"os/exec"
	"strings"
	"syscall"
)

func flushDNSWindows() error {
	cmd := exec.Command("ipconfig", "/flushdns")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("mitm: flushdns failed: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}
