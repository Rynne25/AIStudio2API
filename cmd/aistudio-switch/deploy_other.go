//go:build !windows

package main

import (
	"os"
	"os/exec"
)

func hideProcessWindow(_ *exec.Cmd) {}

func killProcessTree(pid int) {
	if pid <= 0 {
		return
	}
	if p, err := os.FindProcess(pid); err == nil {
		_ = p.Kill()
	}
}

func stopUnmanagedExecutable(_ string) {}
