//go:build windows

package main

import (
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
)

const createNoWindow = 0x08000000

func hideProcessWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: createNoWindow,
	}
}

func killProcessTree(pid int) {
	if pid <= 0 {
		return
	}
	cmd := exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(pid))
	hideProcessWindow(cmd)
	_ = cmd.Run()
}

func stopUnmanagedExecutable(exePath string) {
	exePath = strings.TrimSpace(exePath)
	if exePath == "" {
		return
	}
	escaped := strings.ReplaceAll(exePath, "'", "''")
	script := fmt.Sprintf(`Get-CimInstance Win32_Process | Where-Object { $_.ExecutablePath -and ($_.ExecutablePath -ieq '%s') } | ForEach-Object { taskkill /T /F /PID $_.ProcessId | Out-Null }`, escaped)
	cmd := exec.Command("pwsh", "-NoProfile", "-WindowStyle", "Hidden", "-Command", script)
	hideProcessWindow(cmd)
	_ = cmd.Run()
}
