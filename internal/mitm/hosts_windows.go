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
	hideCmdWindow(cmd)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("mitm: flushdns failed: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func hideCmdWindow(cmd *exec.Cmd) {
	if cmd != nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{
			HideWindow:    true,
			CreationFlags: 0x08000000, // CREATE_NO_WINDOW
		}
	}
}
