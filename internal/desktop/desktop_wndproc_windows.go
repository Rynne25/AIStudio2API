//go:build desktop && windows

package desktop

import (
	"encoding/json"
	"net/url"
	"slices"
	"strings"
	"unsafe"

	"github.com/wailsapp/wails/v3/pkg/w32"
)

func (w *winWindow) closeWebView() {
	if w.wv != nil {
		w.wv.close()
		w.wv = nil
	}
}

func (w *winWindow) syncBounds() {
	if w.wv != nil {
		w.wv.resizeToClient(w.bottomPad)
	}
}

func (w *winWindow) applyThemeFrame(theme string) {
	dark := int32(0)
	if theme == "dark" || (theme == "" && w32.IsCurrentlyDarkMode()) {
		dark = 1
	}
	w32.DwmSetWindowAttribute(w.hwnd, w32.DwmwaUseImmersiveDarkMode, unsafe.Pointer(&dark), unsafe.Sizeof(dark))
	w.extendFrame()
}

func (w *winWindow) extendFrame() {
	// 顶部不扩展 DWM 帧，避免 Windows 11 贴靠布局浮层遮挡标题栏最大化按钮
	_ = w32.ExtendFrameIntoClientAreaWithMargins(w.hwnd, w32.MARGINS{
		CxLeftWidth:    1,
		CxRightWidth:   1,
		CyTopHeight:    0,
		CyBottomHeight: 1,
	})
}

func (w *winWindow) handleWebMessage(message, source string) {
	if message == "wails:drag" {
		w32.ReleaseCapture()
		w32.PostMessage(w.hwnd, w32.WM_NCLBUTTONDOWN, w32.HTCAPTION, 0)
		return
	}
	if payload, ok := strings.CutPrefix(message, "wails:non-client-region:"); ok {
		var msg struct {
			Regions []nonClientRegion `json:"regions"`
		}
		if err := json.Unmarshal([]byte(payload), &msg); err == nil {
			w.regions = slices.Clone(msg.Regions)
		}
		return
	}
	command, found := strings.CutPrefix(message, messagePrefix)
	if !found {
		return
	}
	if command == "splash" {
		w.app.splashLoaded()
		return
	}
	w.app.mu.Lock()
	page := w.app.origin
	w.app.mu.Unlock()
	if parsed, err := url.Parse(source); page != "" && (err != nil || parsed.Scheme+"://"+parsed.Host != page) {
		return
	}
	switch command {
	case "minimise":
		w32.ShowWindow(w.hwnd, w32.SW_MINIMIZE)
	case "toggle-maximise":
		if isZoomed(w.hwnd) {
			w32.ShowWindow(w.hwnd, w32.SW_RESTORE)
		} else {
			w32.ShowWindow(w.hwnd, w32.SW_MAXIMIZE)
		}
	case "close":
		w32.PostMessage(w.hwnd, w32.WM_CLOSE, 0, 0)
	default:
		if locale, ok := strings.CutPrefix(command, "locale:"); ok {
			w.app.setLocale(locale)
		} else if theme, ok := strings.CutPrefix(command, "theme:"); ok {
			w.app.mu.Lock()
			w.app.theme = theme
			w.app.mu.Unlock()
			w.applyThemeFrame(theme)
		} else if busy, ok := strings.CutPrefix(command, "busy:"); ok {
			w.app.setBusy(busy == "1")
		} else if route, ok := strings.CutPrefix(command, "route:"); ok && page != "" {
			w.app.setRoute(route)
		} else if link, ok := strings.CutPrefix(command, "open:"); ok && page != "" {
			go w.app.openExternal(link)
		}
	}
}

func (w *winWindow) hitTestNonClient(screenX, screenY int) (uintptr, bool) {
	for i := len(w.regions) - 1; i >= 0; i-- {
		r := w.regions[i]
		left, top := w32.ClientToScreen(w.hwnd, r.Left, r.Top)
		right, bottom := w32.ClientToScreen(w.hwnd, r.Right, r.Bottom)
		if screenX < left || screenX >= right || screenY < top || screenY >= bottom {
			continue
		}
		switch r.Kind {
		case "maximize":
			return w32.HTMAXBUTTON, true
		case "caption":
			return w32.HTCAPTION, true
		case "minimize":
			return w32.HTMINBUTTON, true
		case "close":
			return w32.HTCLOSE, true
		}
	}
	return 0, false
}

func (w *winWindow) hitTestResizeBorder(screenX, screenY int) (uintptr, bool) {
	if isZoomed(w.hwnd) {
		return 0, false
	}
	rect := w32.GetWindowRect(w.hwnd)
	width := int(rect.Right - rect.Left)
	height := int(rect.Bottom - rect.Top)
	if width <= 0 || height <= 0 {
		return 0, false
	}
	x := screenX - int(rect.Left)
	y := screenY - int(rect.Top)
	if x < 0 || y < 0 || x >= width || y >= height {
		return 0, false
	}
	dpi := windowDPI(w.hwnd)
	borderX := metricForDPI(w32.SM_CXSIZEFRAME, dpi) + metricForDPI(w32.SM_CXPADDEDBORDER, dpi)
	borderY := metricForDPI(w32.SM_CYSIZEFRAME, dpi) + metricForDPI(w32.SM_CXPADDEDBORDER, dpi)
	borderX = max(borderX, 4)
	borderY = max(borderY, 4)
	left, right := x < borderX, x >= width-borderX
	top, bottom := y < borderY, y >= height-borderY
	switch {
	case top && left:
		return w32.HTTOPLEFT, true
	case top && right:
		return w32.HTTOPRIGHT, true
	case bottom && left:
		return w32.HTBOTTOMLEFT, true
	case bottom && right:
		return w32.HTBOTTOMRIGHT, true
	case top:
		return w32.HTTOP, true
	case bottom:
		return w32.HTBOTTOM, true
	case left:
		return w32.HTLEFT, true
	case right:
		return w32.HTRIGHT, true
	default:
		return 0, false
	}
}

func (w *winWindow) showCaptionSystemMenu(screenX, screenY int) bool {
	menu := w32.GetSystemMenu(w.hwnd, false)
	if menu == 0 {
		return false
	}
	zoomed := isZoomed(w.hwnd)
	setMenuEnabled(menu, w32.SC_RESTORE, zoomed)
	setMenuEnabled(menu, w32.SC_MOVE, !zoomed)
	setMenuEnabled(menu, w32.SC_SIZE, !zoomed)
	setMenuEnabled(menu, w32.SC_MAXIMIZE, !zoomed)

	w32.SetForegroundWindow(w.hwnd)
	cmd := w32.TrackPopupMenuCommand(
		menu,
		w32.TPM_LEFTALIGN|w32.TPM_TOPALIGN|w32.TPM_RIGHTBUTTON,
		int32(screenX),
		int32(screenY),
		w.hwnd,
		nil,
	)
	w32.PostMessage(w.hwnd, w32.WM_NULL, 0, 0)
	if cmd != 0 {
		w32.SendMessage(w.hwnd, w32.WM_SYSCOMMAND, cmd, 0)
	}
	return true
}

func (w *winWindow) trackMouseLeave(nonClient bool) {
	flags := uint32(w32.TME_LEAVE)
	if nonClient {
		flags |= w32.TME_NONCLIENT
	}
	track := w32.TRACKMOUSEEVENT{
		CbSize:    uint32(unsafe.Sizeof(w32.TRACKMOUSEEVENT{})),
		DwFlags:   flags,
		HwndTrack: w.hwnd,
	}
	w32.TrackMouseEvent(&track)
}

func (w *winWindow) forwardMouse(msg uint32, wParam, lParam uintptr) bool {
	if w.wv == nil {
		return false
	}
	var kind uint32
	switch msg {
	case w32.WM_MOUSELEAVE:
		kind = 675
	case w32.WM_MOUSEMOVE:
		kind = 512
		w.trackMouseLeave(false)
	case w32.WM_LBUTTONDOWN:
		kind = 513
	case w32.WM_LBUTTONUP:
		kind = 514
	case w32.WM_LBUTTONDBLCLK:
		kind = 515
	case w32.WM_RBUTTONDOWN:
		kind = 516
	case w32.WM_RBUTTONUP:
		kind = 517
	case w32.WM_RBUTTONDBLCLK:
		kind = 518
	case w32.WM_MBUTTONDOWN:
		kind = 519
	case w32.WM_MBUTTONUP:
		kind = 520
	case w32.WM_MBUTTONDBLCLK:
		kind = 521
	case w32.WM_MOUSEWHEEL:
		kind = 522
	case w32.WM_XBUTTONDOWN:
		kind = 523
	case w32.WM_XBUTTONUP:
		kind = 524
	case w32.WM_XBUTTONDBLCLK:
		kind = 525
	case w32.WM_MOUSEHWHEEL:
		kind = 526
	default:
		return false
	}

	var clientX, clientY int
	switch msg {
	case w32.WM_MOUSELEAVE:
	case w32.WM_MOUSEWHEEL, w32.WM_MOUSEHWHEEL:
		var ok bool
		clientX, clientY, ok = w32.ScreenToClient(w.hwnd, int(w32.GET_X_LPARAM(lParam)), int(w32.GET_Y_LPARAM(lParam)))
		if !ok {
			return false
		}
	default:
		clientX, clientY = int(w32.GET_X_LPARAM(lParam)), int(w32.GET_Y_LPARAM(lParam))
	}

	if msg == w32.WM_MOUSEMOVE && w.activeNCButton != 0 && w32.GetCapture() == w.hwnd {
		if sx, sy, ok := w32.GetCursorPos(); ok {
			hit, hitOK := w.hitTestNonClient(sx, sy)
			if hitOK && hit == w.activeNCButton {
				w.activeNCHover = true
			} else {
				if w.activeNCHover {
					w.wv.sendMouseInput(675, 0, 0, 0, 0)
					w.activeNCHover = false
				}
				return true
			}
		}
	}

	var mouseData uint32
	switch msg {
	case w32.WM_MOUSEWHEEL, w32.WM_MOUSEHWHEEL:
		mouseData = uint32(int16(wParam >> 16))
	case w32.WM_XBUTTONDOWN, w32.WM_XBUTTONUP, w32.WM_XBUTTONDBLCLK:
		mouseData = uint32(wParam >> 16)
	}
	if !w.wv.sendMouseInput(kind, uint32(wParam)&0xffff, mouseData, int32(clientX), int32(clientY)) {
		return false
	}
	w.updateCapture(msg)
	return true
}

func (w *winWindow) updateCapture(msg uint32) {
	switch msg {
	case w32.WM_LBUTTONDOWN, w32.WM_NCLBUTTONDOWN, w32.WM_NCLBUTTONDBLCLK,
		w32.WM_RBUTTONDOWN, w32.WM_MBUTTONDOWN, w32.WM_XBUTTONDOWN:
		if w32.GetCapture() != w.hwnd {
			w32.SetCapture(w.hwnd)
		}
	case w32.WM_LBUTTONUP, w32.WM_NCLBUTTONUP,
		w32.WM_RBUTTONUP, w32.WM_MBUTTONUP, w32.WM_XBUTTONUP:
		if w32.GetCapture() == w.hwnd {
			w32.ReleaseCapture()
			w.activeNCButton = 0
			w.activeNCHover = false
		}
	}
}

func (w *winWindow) handleClose() {
	s := w.app
	maxed, minimised := isZoomed(w.hwnd), isIconic(w.hwnd)
	rect := w32.GetWindowRect(w.hwnd)
	s.mu.Lock()
	keep := s.busy
	if keep {
		s.closing = true
	} else {
		s.loaded, s.busy, s.closing, s.maxed = false, false, false, maxed
		if !maxed && !minimised && rect != nil {
			s.bounds = *rect
		}
	}
	s.mu.Unlock()
	if keep {
		w32.ShowWindow(w.hwnd, w32.SW_HIDE)
		if w.wv != nil {
			w.wv.setVisible(false)
		}
		return
	}
	s.window = nil
	w.closeWebView()
	w32.DestroyWindow(w.hwnd)
	s.scheduleTrimMemory()
}

func (w *winWindow) wndProc(hwnd w32.HWND, msg uint32, wParam, lParam uintptr) uintptr {
	switch msg {
	case w32.WM_NCCALCSIZE:
		if wParam != 0 {
			rgrc := ptrFromRaw[w32.RECT](lParam)
			if isZoomed(hwnd) {
				monitor := w32.MonitorFromRect(rgrc, w32.MONITOR_DEFAULTTONEAREST)
				var info w32.MONITORINFO
				info.CbSize = uint32(unsafe.Sizeof(info))
				if monitor != 0 && w32.GetMonitorInfo(monitor, &info) {
					*rgrc = info.RcWork
				}
				w.bottomPad = 0
			} else {
				rgrc.Bottom += 1
				w.bottomPad = 1
			}
			return 0
		}
	case w32.WM_GETMINMAXINFO:
		mmi := ptrFromRaw[w32.MINMAXINFO](lParam)
		dpi := windowDPI(hwnd)
		mmi.PtMinTrackSize.X = int32(w32.MulDiv(minWinWidth, int(dpi), 96))
		mmi.PtMinTrackSize.Y = int32(w32.MulDiv(minWinHeight, int(dpi), 96))
		return 0
	case w32.WM_ERASEBKGND:
		dc := w32.HDC(wParam)
		rect := w32.GetClientRect(hwnd)
		if rect != nil {
			color := w32.RGB(13, 17, 23)
			w.app.mu.Lock()
			if w.app.theme == "light" {
				color = w32.RGB(246, 248, 250)
			}
			w.app.mu.Unlock()
			fill(dc, *rect, color)
		}
		return 1
	case w32.WM_NCHITTEST:
		if hit, handled := w32.DwmDefWindowProc(hwnd, msg, wParam, lParam); handled && hit != w32.HTCLIENT && hit != w32.HTNOWHERE {
			return hit
		}
		sx, sy := int(w32.GET_X_LPARAM(lParam)), int(w32.GET_Y_LPARAM(lParam))
		if hit, ok := w.hitTestResizeBorder(sx, sy); ok {
			return hit
		}
		if hit, ok := w.hitTestNonClient(sx, sy); ok {
			return hit
		}
		return w32.HTCLIENT
	case w32.WM_NCMOUSEMOVE:
		sx, sy := int(w32.GET_X_LPARAM(lParam)), int(w32.GET_Y_LPARAM(lParam))
		if hit, ok := w.hitTestNonClient(sx, sy); ok && hit == wParam {
			w.trackMouseLeave(true)
			if cx, cy, ok := w32.ScreenToClient(hwnd, sx, sy); ok && w.wv != nil {
				w.wv.sendMouseInput(512, 0, 0, int32(cx), int32(cy))
			}
			if res, handled := w32.DwmDefWindowProc(hwnd, msg, wParam, lParam); handled {
				return res
			}
		}
	case w32.WM_NCMOUSELEAVE:
		if w32.GetCapture() == hwnd && w.activeNCButton != 0 {
			return 0
		}
		if w.wv != nil {
			w.wv.sendMouseInput(675, 0, 0, 0, 0)
		}
	case w32.WM_NCLBUTTONDOWN, w32.WM_NCLBUTTONUP, w32.WM_NCLBUTTONDBLCLK:
		if wParam == w32.HTMINBUTTON || wParam == w32.HTMAXBUTTON || wParam == w32.HTCLOSE {
			sx, sy := int(w32.GET_X_LPARAM(lParam)), int(w32.GET_Y_LPARAM(lParam))
			if hit, ok := w.hitTestNonClient(sx, sy); ok && hit == wParam {
				if cx, cy, ok := w32.ScreenToClient(hwnd, sx, sy); ok && w.wv != nil {
					var kind, vkeys uint32
					switch msg {
					case w32.WM_NCLBUTTONDOWN:
						kind, vkeys = 513, 1
					case w32.WM_NCLBUTTONUP:
						kind, vkeys = 514, 0
					case w32.WM_NCLBUTTONDBLCLK:
						kind, vkeys = 515, 1
					}
					if w.wv.sendMouseInput(kind, vkeys, 0, int32(cx), int32(cy)) {
						if msg == w32.WM_NCLBUTTONDOWN || msg == w32.WM_NCLBUTTONDBLCLK {
							w.activeNCButton = wParam
							w.activeNCHover = true
						}
						w.updateCapture(msg)
						return 0
					}
				}
			}
		}
	case w32.WM_NCRBUTTONUP:
		if wParam == w32.HTCAPTION || wParam == w32.HTSYSMENU {
			sx, sy := int(w32.GET_X_LPARAM(lParam)), int(w32.GET_Y_LPARAM(lParam))
			if hit, ok := w.hitTestNonClient(sx, sy); ok && hit == w32.HTCAPTION {
				if w.showCaptionSystemMenu(sx, sy) {
					return 0
				}
			}
		}
	case w32.WM_MOUSEMOVE, w32.WM_MOUSELEAVE,
		w32.WM_LBUTTONDOWN, w32.WM_LBUTTONUP, w32.WM_LBUTTONDBLCLK,
		w32.WM_RBUTTONDOWN, w32.WM_RBUTTONUP, w32.WM_RBUTTONDBLCLK,
		w32.WM_MBUTTONDOWN, w32.WM_MBUTTONUP, w32.WM_MBUTTONDBLCLK,
		w32.WM_XBUTTONDOWN, w32.WM_XBUTTONUP, w32.WM_XBUTTONDBLCLK,
		w32.WM_MOUSEWHEEL, w32.WM_MOUSEHWHEEL:
		if w.forwardMouse(msg, wParam, lParam) {
			return 0
		}
	case w32.WM_SETCURSOR:
		if w.cursor != 0 && uint16(lParam&0xffff) == w32.HTCLIENT {
			w32.SetCursor(w.cursor)
			return 1
		}
	case w32.WM_SIZE:
		if wParam == w32.SIZE_MINIMIZED {
			if w.wv != nil {
				w.wv.setVisible(false)
			}
		} else {
			if w.wv != nil {
				w.wv.setVisible(true)
			}
			w.syncBounds()
		}
		return 0
	case w32.WM_MOVE, w32.WM_MOVING:
		if w.wv != nil {
			w.wv.notifyPositionChanged()
		}
	case w32.WM_WINDOWPOSCHANGED:
		if w.wv != nil {
			w.wv.notifyPositionChanged()
		}
	case w32.WM_ENTERSIZEMOVE:
		w32.SetFocus(hwnd)
	case w32.WM_ACTIVATE:
		state := wParam & 0xffff
		if state == w32.WA_ACTIVE || state == w32.WA_CLICKACTIVE {
			w.extendFrame()
			if w.wv != nil {
				w.wv.moveFocus()
			}
		}
	case w32.WM_SETFOCUS:
		if w.wv != nil {
			w.wv.moveFocus()
		}
	case w32.WM_DPICHANGED:
		suggested := ptrFromRaw[w32.RECT](lParam)
		if suggested != nil {
			w32.SetWindowPos(hwnd, 0, int(suggested.Left), int(suggested.Top), int(suggested.Right-suggested.Left), int(suggested.Bottom-suggested.Top), w32.SWP_NOZORDER|w32.SWP_NOACTIVATE)
			w.syncBounds()
		}
		return 0
	case wmSettingChange:
		w.app.mu.Lock()
		theme := w.app.theme
		w.app.mu.Unlock()
		if theme == "" {
			w.applyThemeFrame("")
		}
	case wmQueryEndSession:
		return 1
	case wmEndSession:
		if wParam != 0 {
			w.app.shutdownNow(true)
			w32.PostQuitMessage(0)
		}
		return 0
	case w32.WM_SYSCOMMAND:
		if wParam&0xfff0 == w32.SC_KEYMENU && !w32.IsWindowVisible(hwnd) {
			return 0
		}
	case w32.WM_CLOSE:
		w.handleClose()
		return 0
	case w32.WM_DESTROY:
		w.closeWebView()
		return 0
	}
	return w32.DefWindowProc(hwnd, msg, wParam, lParam)
}

func mainWndProc(hwnd w32.HWND, msg uint32, wParam, lParam uintptr) uintptr {
	app := currentWindowsDesktop.Load()
	if app != nil && app.window != nil && (app.window.hwnd == hwnd || app.window.hwnd == 0) {
		if app.window.hwnd == 0 {
			app.window.hwnd = hwnd
		}
		return app.window.wndProc(hwnd, msg, wParam, lParam)
	}
	return w32.DefWindowProc(hwnd, msg, wParam, lParam)
}

func uiWndProc(hwnd w32.HWND, msg uint32, wParam, lParam uintptr) uintptr {
	app := currentWindowsDesktop.Load()
	if app == nil {
		return w32.DefWindowProc(hwnd, msg, wParam, lParam)
	}
	switch msg {
	case wmInvoke:
		app.drainDispatch()
		return 0
	case wmWakeInstance, w32.WM_COPYDATA:
		app.showOnUI()
		return 0
	case wmTrayCallback:
		if res, handled := app.trayMessage(uintptr(hwnd), msg, wParam, lParam); handled {
			return res
		}
		if lParam&0xffff == w32.WM_LBUTTONDBLCLK {
			app.showOnUI()
		}
		return 0
	}
	return w32.DefWindowProc(hwnd, msg, wParam, lParam)
}

func watcherWndProc(hwnd w32.HWND, msg uint32, wParam, lParam uintptr) uintptr {
	if msgTaskbarCreated != 0 && msg == msgTaskbarCreated {
		if app := currentWindowsDesktop.Load(); app != nil {
			app.addTrayIcon()
		}
		return 0
	}
	switch msg {
	case wmQueryEndSession:
		return 1
	case wmEndSession:
		if wParam != 0 {
			if app := currentWindowsDesktop.Load(); app != nil {
				app.shutdownNow(true)
				w32.PostQuitMessage(0)
			}
		}
		return 0
	}
	return w32.DefWindowProc(hwnd, msg, wParam, lParam)
}

func isZoomed(hwnd w32.HWND) bool {
	r, _, _ := procIsZoomed.Call(uintptr(hwnd))
	return r != 0
}

func isIconic(hwnd w32.HWND) bool {
	r, _, _ := procIsIconic.Call(uintptr(hwnd))
	return r != 0
}

func setMenuEnabled(menu w32.HMENU, cmd uintptr, enabled bool) {
	flag := uintptr(mfByCommand | mfGrayed)
	if enabled {
		flag = mfByCommand | mfEnabled
	}
	_, _, _ = procEnableMenuItem.Call(uintptr(menu), cmd, flag)
}

func windowDPI(hwnd w32.HWND) w32.UINT {
	if hwnd != 0 && w32.HasGetDpiForWindowFunc() {
		if dpi := w32.GetDpiForWindow(hwnd); dpi != 0 {
			return dpi
		}
	}
	return 96
}

func metricForDPI(index int, dpi w32.UINT) int {
	if dpi != 0 && w32.HasGetSystemMetricsForDpiFunc() {
		return w32.GetSystemMetricsForDpi(index, dpi)
	}
	return w32.GetSystemMetrics(index)
}
