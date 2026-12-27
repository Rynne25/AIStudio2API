//go:build desktop && windows

package desktop

import (
	"context"
	"errors"

	"github.com/wailsapp/wails/v3/pkg/updater"
)

// 在线更新器适配（零反射直接驱动 wails/v3/pkg/updater）

type winUpdaterHost struct {
	app *App
}

func (winUpdaterHost) Emit(string, ...any) bool                              { return false }
func (winUpdaterHost) OnEvent(string, func(any)) func()                      { return func() {} }
func (winUpdaterHost) OpenWindow(updater.WindowOptions) updater.WindowHandle { return nil }
func (h winUpdaterHost) Quit() {
	if h.app != nil {
		h.app.quit()
	}
}

func (s *App) ensureUpdater(version string) (*updater.Updater, error) {
	s.updaterMu.Lock()
	defer s.updaterMu.Unlock()
	if s.updaterInst == nil {
		s.updaterInst = updater.New(winUpdaterHost{app: s})
	}
	if !s.updaterInit {
		if err := s.updaterInst.Init(updater.Config{
			CurrentVersion: version,
			Providers:      []updater.Provider{slot},
			Window:         updater.WindowNone,
		}); err != nil {
			return nil, err
		}
		s.updaterInit = true
	}
	return s.updaterInst, nil
}

// Install 以 provider 检查、下载、校验并暂存新版本，version 为当前版本号
func Install(ctx context.Context, version string, provider updater.Provider) error {
	app := currentWindowsDesktop.Load()
	if app == nil {
		return errors.New("desktop shell not initialized")
	}
	slot.set(provider)
	up, err := app.ensureUpdater(version)
	if err != nil {
		return err
	}
	release, err := up.Check(ctx)
	if err != nil {
		return err
	}
	if release == nil {
		return errors.New("没有可安装的新版本")
	}
	return up.DownloadAndInstall(ctx)
}

// Restart 启动更新器辅助进程并退出桌面应用，辅助进程在当前进程结束后替换文件并启动新版本
func Restart() error {
	app := currentWindowsDesktop.Load()
	if app == nil {
		return errors.New("desktop shell not initialized")
	}
	app.updaterMu.Lock()
	up := app.updaterInst
	app.updaterMu.Unlock()
	if up == nil {
		return errors.New("updater not initialized")
	}
	return up.Restart(context.Background())
}
