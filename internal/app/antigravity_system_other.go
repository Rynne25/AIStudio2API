//go:build !windows

package app

import (
	"context"
	"fmt"

	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

func queryAutoStartStatus(_ context.Context, taskName string) api.AntigravityAutoStartStatus {
	return api.AntigravityAutoStartStatus{
		Supported: false,
		TaskName:  taskName,
	}
}

func setAutoStartStatus(_ context.Context, taskName string, _ bool) (api.AntigravityAutoStartStatus, error) {
	return api.AntigravityAutoStartStatus{
		Supported: false,
		TaskName:  taskName,
	}, fmt.Errorf("Windows Task Scheduler auto-start is only supported on Windows")
}
