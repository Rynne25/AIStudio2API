//go:build !windows

package mitm

import "os/exec"

func flushDNSWindows() error {
	return nil
}

func hideCmdWindow(_ *exec.Cmd) {}
