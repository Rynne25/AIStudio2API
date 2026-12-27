//go:build desktop && windows

package desktop

import (
	"log/slog"
	"net/url"
	"runtime/debug"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"github.com/wailsapp/wails/v3/pkg/w32"
	"golang.org/x/sys/windows"
)

func (s *App) createWindowOnUI() *winWindow {
	if s.window != nil && s.window.hwnd != 0 {
		return s.window
	}
	inst := w32.GetModuleHandle("")
	registerMainOnce.Do(func() {
		class := w32.WNDCLASSEX{
			Style:     w32.CS_HREDRAW | w32.CS_VREDRAW | w32.CS_DBLCLKS,
			WndProc:   syscall.NewCallback(mainWndProc),
			Instance:  inst,
			Icon:      s.appIconBig,
			IconSm:    s.appIconSmall,
			Cursor:    w32.LoadCursorWithResourceID(0, w32.IDC_ARROW),
			ClassName: w32.MustStringToUTF16Ptr(mainWindowClass),
		}
		class.Size = uint32(unsafe.Sizeof(class))
		w32.RegisterClassEx(&class)
	})

	s.mu.Lock()
	target, bounds, maxed, theme := s.target, s.bounds, s.maxed, s.theme
	s.mu.Unlock()

	x, y, width, height := initialWindowRect(bounds)
	w := &winWindow{app: s, bottomPad: 1}
	s.window = w

	hwnd := w32.CreateWindowEx(
		wsExControlParent|wsExAppWindow,
		w32.MustStringToUTF16Ptr(mainWindowClass),
		w32.MustStringToUTF16Ptr("AIStudio2API"),
		w32.WS_OVERLAPPEDWINDOW,
		x, y, width, height,
		0, 0, inst, nil,
	)
	if hwnd == 0 {
		s.window = nil
		slog.Error("桌面窗口错误", "error", "create main window failed")
		return nil
	}
	w.hwnd = hwnd
	if s.appIconBig != 0 {
		w32.SendMessage(hwnd, w32.WM_SETICON, iconBig, uintptr(s.appIconBig))
	}
	if s.appIconSmall != 0 {
		w32.SendMessage(hwnd, w32.WM_SETICON, iconSmall, uintptr(s.appIconSmall))
	}
	w.applyThemeFrame(theme)
	w32.SetWindowPos(hwnd, 0, 0, 0, 0, 0, w32.SWP_FRAMECHANGED|w32.SWP_NOMOVE|w32.SWP_NOSIZE|w32.SWP_NOZORDER|w32.SWP_NOACTIVATE)

	bg := argbColor(255, 13, 17, 23)
	if theme == "light" {
		bg = argbColor(255, 246, 248, 250)
	}
	wv := &webview2Host{
		hwnd:    hwnd,
		bgColor: bg,
		onReady: func() {
			w.syncBounds()
		},
		onMessage: func(message, source string) {
			w.handleWebMessage(message, source)
		},
		onCursor: func(cur w32.HCURSOR, sysID uint32) {
			if cur == 0 && sysID != 0 {
				cur = w32.LoadCursorWithResourceID(0, uint16(sysID))
			}
			if cur != 0 {
				w.cursor = cur
				w32.SetCursor(cur)
			}
		},
		onError: func(err error) {
			slog.Error("桌面窗口错误", "error", err)
		},
	}
	if target != "" {
		wv.pendingURL = target
	} else {
		wv.pendingHTM = splashPage
	}
	w.wv = wv
	if err := wv.start(s.webviewDir, defaultBrowserArgs); err != nil {
		slog.Error("桌面窗口错误", "error", err)
	}

	s.mu.Lock()
	s.loaded = target != ""
	s.mu.Unlock()

	if maxed {
		w32.ShowWindow(hwnd, w32.SW_SHOWMAXIMIZED)
	} else {
		w32.ShowWindow(hwnd, w32.SW_SHOW)
	}
	w32.SetForegroundWindow(hwnd)
	return w
}

func initialWindowRect(saved w32.RECT) (x, y, width, height int) {
	if saved.Right-saved.Left > 0 && saved.Bottom-saved.Top > 0 {
		return int(saved.Left), int(saved.Top), int(saved.Right - saved.Left), int(saved.Bottom - saved.Top)
	}
	monitor := w32.MonitorFromPoint(0, 0, w32.MONITOR_DEFAULTTOPRIMARY)
	var dpiX, dpiY w32.UINT = 96, 96
	if monitor != 0 {
		w32.GetDPIForMonitor(monitor, w32.MDT_EFFECTIVE_DPI, &dpiX, &dpiY)
	}
	if dpiX == 0 {
		dpiX = 96
	}
	width = w32.MulDiv(defaultWinWidth, int(dpiX), 96)
	height = w32.MulDiv(defaultWinHeight, int(dpiX), 96)
	var info w32.MONITORINFO
	info.CbSize = uint32(unsafe.Sizeof(info))
	if monitor != 0 && w32.GetMonitorInfo(monitor, &info) {
		workW := int(info.RcWork.Right - info.RcWork.Left)
		workH := int(info.RcWork.Bottom - info.RcWork.Top)
		width = min(width, workW)
		height = min(height, workH)
		x = int(info.RcWork.Left) + (workW-width)/2
		y = int(info.RcWork.Top) + (workH-height)/2
		return x, y, width, height
	}
	return w32.CW_USEDEFAULT, w32.CW_USEDEFAULT, width, height
}

func (s *App) navigate(pageURL string) {
	address, _ := url.Parse(pageURL)
	origin := address.Scheme + "://" + address.Host
	target := origin + pageAddress(address)
	s.mu.Lock()
	s.origin, s.url, s.target = origin, pageURL, target
	loaded := s.loaded
	browse := !s.webview && !s.installing && s.open
	hiddenStart := !s.open
	s.mu.Unlock()
	if browse {
		s.openPage()
	}
	if loaded {
		s.dispatch(func() {
			if s.window != nil && s.window.wv != nil {
				s.window.wv.navigate(target)
			}
		})
	}
	if hiddenStart {
		s.scheduleTrimMemory()
	}
}

func (s *App) splashLoaded() {
	s.mu.Lock()
	first, target := !s.loaded, s.target
	s.loaded = true
	s.mu.Unlock()
	if first && target != "" && s.window != nil && s.window.wv != nil {
		s.window.wv.navigate(target)
	}
}

func (s *App) installRuntime() {
	installed := installWebView2()
	s.mu.Lock()
	s.webview, s.installing = installed, false
	s.mu.Unlock()
	if installed {
		s.show()
		return
	}
	slog.Warn("没有找到 WebView2 运行时，管理页面在默认浏览器中打开")
	s.openPage()
}

func (s *App) setBusy(busy bool) {
	s.mu.Lock()
	s.busy = busy
	release := !busy && s.closing
	s.mu.Unlock()
	if release {
		s.dispatch(func() {
			if s.window != nil && s.window.hwnd != 0 {
				w32.PostMessage(s.window.hwnd, w32.WM_CLOSE, 0, 0)
			}
		})
	}
}

func (s *App) setRoute(route string) {
	address, err := url.Parse(route)
	if err != nil || !strings.HasPrefix(address.Path, "/") {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.target = s.origin + pageAddress(address)
}

func (s *App) setLocale(locale string) {
	if _, ok := trayLabels[locale]; !ok {
		return
	}
	s.mu.Lock()
	s.locale = locale
	s.mu.Unlock()
}

func (s *App) labels() [4]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return trayLabels[s.locale]
}

func (s *App) toggleAutostart() {
	enabled, err := s.autostartEnabled()
	if err == nil {
		err = s.setAutostart(!enabled)
	}
	if err != nil {
		slog.Warn("开机自启动设置失败", "error", err)
		messageBox(err.Error(), windows.MB_OK|windows.MB_ICONERROR|windows.MB_SYSTEMMODAL)
	}
}

// openBrowserURL 在系统默认浏览器中打开指定地址
func openBrowserURL(target string) error {
	return w32.ShellExecute(0, "open", target, "", "", w32.SW_SHOWNORMAL)
}

func (s *App) openPage() {
	s.mu.Lock()
	pageURL := s.url
	s.mu.Unlock()
	if pageURL == "" {
		return
	}
	if err := openBrowserURL(pageURL); err != nil {
		slog.Warn("管理页面打开失败", "error", err)
	}
}

func (s *App) openExternal(link string) {
	address, err := url.Parse(link)
	if err != nil || (address.Scheme != "http" && address.Scheme != "https") {
		return
	}
	if err := openBrowserURL(address.String()); err != nil {
		slog.Warn("链接打开失败", "error", err)
	}
}

// PickPath 以系统文件夹对话框选择账户目录，以当前主窗口为所有者；用户取消时返回空串
func (s *App) PickPath(start string) (string, error) {
	var (
		picked string
		err    error
	)
	s.dispatchSync(func() {
		var owner w32.HWND
		if s.window != nil {
			owner = s.window.hwnd
		}
		picked, err = pickFolderDialog(owner, start)
	})
	return picked, err
}

// scheduleTrimMemory 在无可见主窗口时回收 Go 堆内存并向系统归还空闲页，降低托盘常驻实际私有内存
func (s *App) scheduleTrimMemory() {
	go func() {
		trimMemoryOnce(s)
		time.Sleep(1500 * time.Millisecond)
		trimMemoryOnce(s)
	}()
}

func trimMemoryOnce(s *App) {
	var hasWindow bool
	s.dispatchSync(func() {
		hasWindow = s.window != nil && s.window.hwnd != 0
	})
	if hasWindow {
		return
	}
	debug.FreeOSMemory()
}

// 主窗口消息与非客户区实现
