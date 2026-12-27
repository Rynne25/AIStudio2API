//go:build desktop && windows

package desktop

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"github.com/Mag1cFall/AIStudio2API/internal/i18n"
	"github.com/wailsapp/wails/v3/pkg/updater"
	"github.com/wailsapp/wails/v3/pkg/w32"
	"golang.org/x/sys/windows"
)

const (
	mainWindowClass   = "WailsWebviewWindow"
	watcherClassName  = "AIStudio2APITrayWatcher"
	trayIconID        = 1
	wmTrayCallback    = w32.WM_USER + 1
	wmInvoke          = w32.WM_APP + 1
	wmWakeInstance    = w32.WM_APP + 2
	wmQueryEndSession = 0x0011
	wmEndSession      = 0x0016
	wmSettingChange   = 0x001A
	notifyVersion4    = 4
	nimSetVersion     = 4
	iconSmall         = 0
	iconBig           = 1
	mfByCommand       = 0x00000000
	mfEnabled         = 0x00000000
	mfGrayed          = 0x00000001
	defaultWinWidth   = 1280
	defaultWinHeight  = 820
	minWinWidth       = 800
	minWinHeight      = 560
	wsExAppWindow     = 0x00040000
	wsExControlParent = 0x00010000
)

// defaultBrowserArgs 为 WebView2 默认附加命令行参数，限制本地磁盘缓存上限
var defaultBrowserArgs = []string{"--disk-cache-size=33554432"}

var (
	user32Win             = windows.NewLazySystemDLL("user32.dll")
	procFindWindowExW     = user32Win.NewProc("FindWindowExW")
	procEnableMenuItem    = user32Win.NewProc("EnableMenuItem")
	procIsZoomed          = user32Win.NewProc("IsZoomed")
	procIsIconic          = user32Win.NewProc("IsIconic")
	currentWindowsDesktop atomic.Pointer[App]
	registerMainOnce      sync.Once
	registerUIOnce        sync.Once
	registerWatcherOnce   sync.Once
	msgTaskbarCreated     uint32
)

// nonClientRegion 为管理页面上报的标题栏及窗口按钮物理像素区域
type nonClientRegion struct {
	Kind   string `json:"kind"`
	Left   int    `json:"left"`
	Top    int    `json:"top"`
	Right  int    `json:"right"`
	Bottom int    `json:"bottom"`
}

// App 承载 Windows 原生桌面窗口、系统托盘、自绘托盘菜单与单实例协调
type App struct {
	webview      bool
	installing   bool
	open         bool
	webviewDir   string
	stop         func(urgent bool)
	cleanupOnce  sync.Once
	stopOnce     sync.Once
	mutex        windows.Handle
	siClass      string
	siTitle      string
	uiThreadID   uint32
	uiHwnd       w32.HWND
	watcherHwnd  w32.HWND
	uiReady      chan struct{}
	appIconBig   w32.HICON
	appIconSmall w32.HICON
	trayIconH    w32.HICON
	window       *winWindow

	dispatchMu sync.Mutex
	dispatchQ  []func()

	mu      sync.Mutex
	origin  string
	url     string
	target  string
	loaded  bool
	busy    bool
	closing bool
	bounds  w32.RECT
	maxed   bool
	locale  string
	theme   string
	exiting bool

	updaterMu   sync.Mutex
	updaterInst *updater.Updater
	updaterInit bool
}

// winWindow 为主窗口及其合成托管的 WebView2 状态，仅在主 GUI 线程上操作
type winWindow struct {
	app            *App
	hwnd           w32.HWND
	wv             *webview2Host
	bottomPad      int32
	cursor         w32.HCURSOR
	regions        []nonClientRegion
	activeNCButton uintptr
	activeNCHover  bool
}

// New 初始化 Windows 桌面壳：启用每显示器 DPI 感知并获取单实例锁，已有实例运行时唤醒对方并退出
func New(show, _ bool, webviewDir string, stop func(urgent bool)) *App {
	_ = w32.SetProcessDpiAwarenessContext(^uintptr(3))
	id := "wails-app-" + singleInstanceID
	if suffix := strings.TrimSpace(os.Getenv("AISTUDIO_INSTANCE_SUFFIX")); suffix != "" {
		id += "-" + suffix
	}
	siClass := id + "-sic"
	siTitle := id + "-siw"
	mutexName := id + "-sim"

	mutex, err := windows.CreateMutex(nil, false, windows.StringToUTF16Ptr(mutexName))
	if errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		if mutex != 0 {
			_ = windows.CloseHandle(mutex)
		}
		wakeExistingInstance(siClass, siTitle)
		os.Exit(0)
	}

	shell := &App{
		webview:    webview2Available(),
		open:       show,
		webviewDir: webviewDir,
		stop:       stop,
		mutex:      mutex,
		siClass:    siClass,
		siTitle:    siTitle,
		uiReady:    make(chan struct{}),
		locale:     "vi",
	}
	if _, ok := trayLabels[shell.locale]; !ok {
		shell.locale = "vi"
	}
	if !shell.webview && show {
		shell.installing = true
	} else if !shell.webview {
		slog.Warn("没有找到 WebView2 运行时，管理页面在默认浏览器中打开")
	}
	currentWindowsDesktop.Store(shell)
	return shell
}

func wakeExistingInstance(className, title string) {
	classPtr := windows.StringToUTF16Ptr(className)
	titlePtr := windows.StringToUTF16Ptr(title)
	for range 40 {
		hwnd, _, _ := procFindWindowExW.Call(w32.HWND_MESSAGE, 0, uintptr(unsafe.Pointer(classPtr)), uintptr(unsafe.Pointer(titlePtr)))
		if hwnd != 0 {
			w32.PostMessage(w32.HWND(hwnd), wmWakeInstance, 0, 0)
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// Run 在锁定的 Win32 STA 线程上运行托盘、窗口与消息循环，直到用户退出或 ctx 取消
func (s *App) Run(ctx context.Context, start func() (string, error)) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	if oleInitialize() {
		defer oleUninitialize()
	}
	s.uiThreadID = windows.GetCurrentThreadId()
	s.loadIcons()
	s.createMessageWindows()
	s.addTrayIcon()
	close(s.uiReady)

	if s.webview && s.open {
		s.createWindowOnUI()
	}
	if s.installing {
		go s.installRuntime()
	}

	go func() {
		pageURL, err := start()
		if err != nil {
			if ctx.Err() == nil {
				messageBox(i18n.Translate(i18n.Console, err.Error()), windows.MB_OK|windows.MB_ICONERROR|windows.MB_SYSTEMMODAL)
			}
			s.quit()
			return
		}
		s.navigate(pageURL)
	}()

	stopWatch := context.AfterFunc(ctx, s.quit)
	defer stopWatch()

	var msg w32.MSG
	for {
		ret := w32.GetMessage(&msg, 0, 0, 0)
		if ret <= 0 {
			break
		}
		w32.TranslateMessage(&msg)
		w32.DispatchMessage(&msg)
	}

	s.shutdownNow(false)
	return nil
}

// shutdownNow 同步执行服务停机（落盘账本与本地库）并释放窗口与托盘，保证正常退出与系统关机/注销只执行一次
// urgent 为 true 时对应系统关机/注销（WM_ENDSESSION），走短时限停机并优先关闭三个本地库
func (s *App) shutdownNow(urgent bool) {
	s.mu.Lock()
	s.exiting = true
	s.mu.Unlock()
	s.stopOnce.Do(func() {
		if s.stop != nil {
			s.stop(urgent)
		}
	})
	s.cleanupOnce.Do(s.cleanupOnUI)
}

func (s *App) loadIcons() {
	if icon, err := w32.CreateLargeHIconFromImage(appIcon); err == nil {
		s.appIconBig = icon
	}
	if icon, err := w32.CreateSmallHIconFromImage(appIcon); err == nil {
		s.appIconSmall = icon
	}
	if s.appIconBig == 0 {
		s.appIconBig = w32.LoadIconWithResourceID(w32.GetModuleHandle(""), 3)
	}
	if s.appIconSmall == 0 {
		s.appIconSmall = s.appIconBig
	}
	if icon, err := w32.CreateSmallHIconFromImage(trayIcon); err == nil {
		s.trayIconH = icon
	} else {
		s.trayIconH = s.appIconSmall
	}
}

func (s *App) createMessageWindows() {
	inst := w32.GetModuleHandle("")
	registerUIOnce.Do(func() {
		msgTaskbarCreated = w32.RegisterWindowMessage(w32.MustStringToUTF16Ptr("TaskbarCreated"))
		class := w32.WNDCLASSEX{
			WndProc:   syscall.NewCallback(uiWndProc),
			Instance:  inst,
			ClassName: w32.MustStringToUTF16Ptr(s.siClass),
		}
		class.Size = uint32(unsafe.Sizeof(class))
		w32.RegisterClassEx(&class)
	})
	s.uiHwnd = w32.CreateWindowEx(
		0,
		w32.MustStringToUTF16Ptr(s.siClass),
		w32.MustStringToUTF16Ptr(s.siTitle),
		0, 0, 0, 0, 0,
		w32.HWND_MESSAGE, 0, inst, nil,
	)

	registerWatcherOnce.Do(func() {
		class := w32.WNDCLASSEX{
			WndProc:   syscall.NewCallback(watcherWndProc),
			Instance:  inst,
			ClassName: w32.MustStringToUTF16Ptr(watcherClassName),
		}
		class.Size = uint32(unsafe.Sizeof(class))
		w32.RegisterClassEx(&class)
	})
	s.watcherHwnd = w32.CreateWindowEx(
		w32.WS_EX_TOOLWINDOW,
		w32.MustStringToUTF16Ptr(watcherClassName),
		w32.MustStringToUTF16Ptr(""),
		w32.WS_POPUP, 0, 0, 0, 0,
		0, 0, inst, nil,
	)
}

func (s *App) addTrayIcon() {
	if s.uiHwnd == 0 {
		return
	}
	var nid w32.NOTIFYICONDATA
	nid.CbSize = uint32(unsafe.Sizeof(nid))
	nid.HWnd = s.uiHwnd
	nid.UID = trayIconID
	nid.UFlags = w32.NIF_MESSAGE | w32.NIF_ICON | w32.NIF_TIP
	nid.UCallbackMessage = wmTrayCallback
	nid.HIcon = s.trayIconH
	copy(nid.SzTip[:len(nid.SzTip)-1], windows.StringToUTF16("AIStudio2API"))
	if w32.ShellNotifyIcon(w32.NIM_ADD, &nid) {
		nid.UVersion = notifyVersion4
		w32.ShellNotifyIcon(nimSetVersion, &nid)
	}
}

func (s *App) removeTrayIcon() {
	if s.uiHwnd == 0 {
		return
	}
	var nid w32.NOTIFYICONDATA
	nid.CbSize = uint32(unsafe.Sizeof(nid))
	nid.HWnd = s.uiHwnd
	nid.UID = trayIconID
	w32.ShellNotifyIcon(w32.NIM_DELETE, &nid)
}

func (s *App) cleanupOnUI() {
	if activeMenu != nil {
		w32.DestroyWindow(activeMenu.hwnd)
	}
	if s.window != nil {
		w := s.window
		s.window = nil
		w.closeWebView()
		if w.hwnd != 0 {
			w32.DestroyWindow(w.hwnd)
		}
	}
	s.removeTrayIcon()
	if s.watcherHwnd != 0 {
		w32.DestroyWindow(s.watcherHwnd)
		s.watcherHwnd = 0
	}
	if s.uiHwnd != 0 {
		w32.DestroyWindow(s.uiHwnd)
		s.uiHwnd = 0
	}
	if s.mutex != 0 {
		_ = windows.CloseHandle(s.mutex)
		s.mutex = 0
	}
}

func (s *App) dispatch(fn func()) {
	<-s.uiReady
	s.dispatchMu.Lock()
	s.dispatchQ = append(s.dispatchQ, fn)
	s.dispatchMu.Unlock()
	if s.uiHwnd != 0 {
		w32.PostMessage(s.uiHwnd, wmInvoke, 0, 0)
	}
}

func (s *App) dispatchSync(fn func()) {
	<-s.uiReady
	if windows.GetCurrentThreadId() == s.uiThreadID {
		fn()
		return
	}
	done := make(chan struct{})
	s.dispatch(func() {
		defer close(done)
		fn()
	})
	<-done
}

func (s *App) drainDispatch() {
	for {
		s.dispatchMu.Lock()
		if len(s.dispatchQ) == 0 {
			s.dispatchMu.Unlock()
			return
		}
		batch := s.dispatchQ
		s.dispatchQ = nil
		s.dispatchMu.Unlock()
		for _, fn := range batch {
			fn()
		}
	}
}

func (s *App) quit() {
	s.mu.Lock()
	if s.exiting {
		s.mu.Unlock()
		return
	}
	s.exiting = true
	s.mu.Unlock()
	s.dispatch(func() {
		w32.PostQuitMessage(0)
	})
}

func (s *App) show() {
	s.mu.Lock()
	webview := s.webview
	s.mu.Unlock()
	if !webview {
		s.openPage()
		return
	}
	s.dispatch(s.showOnUI)
}

func (s *App) showOnUI() {
	s.mu.Lock()
	webview := s.webview
	s.closing = false
	s.mu.Unlock()
	if !webview {
		go s.openPage()
		return
	}
	w := s.createWindowOnUI()
	if w == nil || w.hwnd == 0 {
		return
	}
	if isIconic(w.hwnd) {
		w32.ShowWindow(w.hwnd, w32.SW_RESTORE)
	} else if !w32.IsWindowVisible(w.hwnd) {
		s.mu.Lock()
		maxed := s.maxed
		s.mu.Unlock()
		if maxed {
			w32.ShowWindow(w.hwnd, w32.SW_SHOWMAXIMIZED)
		} else {
			w32.ShowWindow(w.hwnd, w32.SW_SHOW)
		}
	}
	w32.SetForegroundWindow(w.hwnd)
	if w.wv != nil {
		w.wv.setVisible(true)
		w.wv.moveFocus()
	}
}
