//go:build desktop && windows

package desktop

import (
	"errors"
	"fmt"
	"strings"
	"syscall"
	"unsafe"

	"github.com/wailsapp/wails/v3/pkg/w32"
	"golang.org/x/sys/windows"
)

type webview2Host struct {
	hwnd           w32.HWND
	dll            *windows.DLL
	env3           *comObj
	compCtrl       *comObj
	compCtrl3      *comObj
	ctrl           *comObj
	ctrl2          *comObj
	webview        *comObj
	dcomp          *dcompHost
	dropTarget     *comHeader
	dropRegistered bool
	ready          bool
	closed         bool
	bgColor        uint32
	onReady        func()
	onMessage      func(message, source string)
	onCursor       func(cursor w32.HCURSOR, systemID uint32)
	onError        func(err error)
	pendingURL     string
	pendingHTM     string
}

// webview2InitScript 在文档创建前注入 window._wails 环境与 postMessage 桥，兼容 splash.html 与 desktop.ts
const webview2InitScript = `(function(){
window._wails = window._wails || {};
window._wails.environment = { OS: 'windows', Debug: false };
if (window.chrome && window.chrome.webview) {
  window._wails.invoke = window.chrome.webview.postMessage.bind(window.chrome.webview);
}
window.dispatchEvent(new Event('wails:runtime-config-ready'));
})();`

func argbColor(a, r, g, b uint8) uint32 {
	// COREWEBVIEW2_COLOR 按字节序 A, R, G, B 排列
	return uint32(a) | uint32(r)<<8 | uint32(g)<<16 | uint32(b)<<24
}

func (h *webview2Host) registerDropTarget() {
	if h.hwnd == 0 || h.dropRegistered {
		return
	}
	target := newStrictCOMObject(uintptr(unsafe.Pointer(&dropTargetVtbl[0])), &iidDropTarget, h)
	hr, _, _ := procRegisterDragDrop.Call(uintptr(h.hwnd), uintptr(unsafe.Pointer(target)))
	if int32(hr) < 0 {
		comRelease(target)
		h.fail(fmt.Errorf("register WebView2 drop target: 0x%08x", uint32(hr)))
		return
	}
	h.dropTarget = target
	h.dropRegistered = true
}

func (h *webview2Host) revokeDropTarget() {
	if h.dropRegistered {
		h.dropRegistered = false
		if h.hwnd != 0 {
			_, _, _ = procRevokeDragDrop.Call(uintptr(h.hwnd))
		}
	}
	if h.dropTarget != nil {
		comRelease(h.dropTarget)
		h.dropTarget = nil
	}
}

func (h *webview2Host) start(userDataDir string, browserArgs []string) error {
	h.registerDropTarget()
	dllPath, err := findWebView2DLL()
	if err != nil {
		return err
	}
	dll, err := windows.LoadDLL(dllPath)
	if err != nil {
		return fmt.Errorf("load WebView2 runtime: %w", err)
	}
	createProc, err := dll.FindProc("CreateWebViewEnvironmentWithOptionsInternal")
	if err != nil {
		dll.Release()
		return fmt.Errorf("find WebView2 entry: %w", err)
	}
	h.dll = dll

	userDataPtr, err := windows.UTF16PtrFromString(userDataDir)
	if err != nil {
		return err
	}
	optsObj := newDualCOMObject(
		uintptr(unsafe.Pointer(&envOptionsVtbl[0])),
		uintptr(unsafe.Pointer(&envOptions2Vtbl[0])),
		&iidEnvOptions,
		&iidEnvOptions2,
		&webview2EnvOptions{args: strings.Join(browserArgs, " ")},
	)
	defer comRelease(optsObj)

	envHandler := newInvokeHandler(func(hr, envAddr uintptr) {
		h.onEnvironmentCreated(hr, ptrFromRaw[comObj](envAddr))
	})
	defer comRelease(envHandler)

	preventWebView2Overrides()
	hr, _, callErr := createProc.Call(
		1,
		0,
		uintptr(unsafe.Pointer(userDataPtr)),
		uintptr(unsafe.Pointer(optsObj)),
		uintptr(unsafe.Pointer(envHandler)),
	)
	if int32(hr) < 0 {
		if callErr == nil || callErr == windows.ERROR_SUCCESS {
			callErr = syscall.Errno(hr)
		}
		return callErr
	}
	return nil
}

func (h *webview2Host) onEnvironmentCreated(hr uintptr, envObj *comObj) {
	if h.closed {
		return
	}
	if int32(hr) < 0 || envObj == nil {
		h.fail(fmt.Errorf("create WebView2 environment: 0x%08x", uint32(hr)))
		return
	}
	env := comCallQueryInterface(envObj, &iidEnvironment)
	if env == nil {
		h.fail(errors.New("query WebView2 environment"))
		return
	}
	env3 := comCallQueryInterface(env, &iidEnvironment3)
	comCallRelease(env)
	if env3 == nil {
		h.fail(errors.New("query WebView2 environment3"))
		return
	}
	h.env3 = env3

	ctrlHandler := newInvokeHandler(func(cHR, compAddr uintptr) {
		h.onCompositionControllerCreated(cHR, ptrFromRaw[comObj](compAddr))
	})
	defer comRelease(ctrlHandler)

	ev := (*wvEnvironment3Vtbl)(env3.vtbl)
	callHR, _, _ := syscall.SyscallN(ev.CreateCoreWebView2CompositionController, uintptr(unsafe.Pointer(env3)), uintptr(h.hwnd), uintptr(unsafe.Pointer(ctrlHandler)))
	if int32(callHR) < 0 {
		h.fail(fmt.Errorf("create WebView2 composition controller: 0x%08x", uint32(callHR)))
	}
}

func (h *webview2Host) onCompositionControllerCreated(hr uintptr, compCtrl *comObj) {
	if h.closed {
		return
	}
	if int32(hr) < 0 || compCtrl == nil {
		h.fail(fmt.Errorf("WebView2 composition controller callback: 0x%08x", uint32(hr)))
		return
	}
	comCallAddRef(compCtrl)
	h.compCtrl = compCtrl
	h.compCtrl3 = comCallQueryInterface(compCtrl, &iidCompController3)

	dcomp, err := newDCompHost(h.hwnd)
	if err != nil {
		h.fail(fmt.Errorf("init DirectComposition: %w", err))
		return
	}
	if err := dcomp.attach(compCtrl); err != nil {
		dcomp.release()
		h.fail(fmt.Errorf("attach DirectComposition visual: %w", err))
		return
	}
	h.dcomp = dcomp

	ctrl := comCallQueryInterface(compCtrl, &iidController)
	if ctrl == nil {
		h.fail(errors.New("query WebView2 controller"))
		return
	}
	h.ctrl = ctrl
	h.ctrl2 = comCallQueryInterface(ctrl, &iidController2)
	if h.ctrl2 != nil {
		cv2 := (*wvController2Vtbl)(h.ctrl2.vtbl)
		_, _, _ = syscall.SyscallN(cv2.PutDefaultBackgroundColor, uintptr(unsafe.Pointer(h.ctrl2)), uintptr(h.bgColor))
	}

	cv := (*wvController2Vtbl)(ctrl.vtbl)
	var wv *comObj
	getHR, _, _ := syscall.SyscallN(cv.GetCoreWebView2, uintptr(unsafe.Pointer(ctrl)), uintptr(unsafe.Pointer(&wv)))
	if int32(getHR) < 0 || wv == nil {
		h.fail(fmt.Errorf("get CoreWebView2: 0x%08x", uint32(getHR)))
		return
	}
	h.webview = wv

	h.configureSettings()
	h.registerEvents()
	h.resizeToClient(0)
	_, _, _ = syscall.SyscallN(cv.PutIsVisible, uintptr(unsafe.Pointer(ctrl)), 1)
	_, _, _ = syscall.SyscallN(cv.MoveFocus, uintptr(unsafe.Pointer(ctrl)), 0)
	h.registerInitScript()
}

func (h *webview2Host) registerInitScript() {
	scriptPtr, err := windows.UTF16PtrFromString(webview2InitScript)
	if err != nil {
		h.fail(fmt.Errorf("encode WebView2 init script: %w", err))
		return
	}
	scriptHandler := newInvokeHandler(func(hr, _ uintptr) {
		h.onInitScriptAdded(hr)
	})
	defer comRelease(scriptHandler)

	wvt := (*wvCoreVtbl)(h.webview.vtbl)
	callHR, _, _ := syscall.SyscallN(
		wvt.AddScriptToExecuteOnDocumentCreated,
		uintptr(unsafe.Pointer(h.webview)),
		uintptr(unsafe.Pointer(scriptPtr)),
		uintptr(unsafe.Pointer(scriptHandler)),
	)
	if int32(callHR) < 0 {
		h.fail(fmt.Errorf("add WebView2 init script: 0x%08x", uint32(callHR)))
	}
}

func (h *webview2Host) onInitScriptAdded(hr uintptr) {
	if h.closed || h.webview == nil {
		return
	}
	if int32(hr) < 0 {
		h.fail(fmt.Errorf("register WebView2 init script: 0x%08x", uint32(hr)))
		return
	}
	h.ready = true
	if h.pendingURL != "" {
		h.navigate(h.pendingURL)
	} else if h.pendingHTM != "" {
		h.navigateToString(h.pendingHTM)
	}
	if h.onReady != nil {
		h.onReady()
	}
}

func (h *webview2Host) configureSettings() {
	wvt := (*wvCoreVtbl)(h.webview.vtbl)
	var settings *comObj
	hr, _, _ := syscall.SyscallN(wvt.GetSettings, uintptr(unsafe.Pointer(h.webview)), uintptr(unsafe.Pointer(&settings)))
	if int32(hr) < 0 || settings == nil {
		return
	}
	defer comCallRelease(settings)
	sv := (*wvSettingsVtbl)(settings.vtbl)
	p := uintptr(unsafe.Pointer(settings))
	_, _, _ = syscall.SyscallN(sv.PutIsScriptEnabled, p, 1)
	_, _, _ = syscall.SyscallN(sv.PutIsWebMessageEnabled, p, 1)
	_, _, _ = syscall.SyscallN(sv.PutAreDefaultScriptDialogsEnabled, p, 1)
	_, _, _ = syscall.SyscallN(sv.PutIsStatusBarEnabled, p, 0)
	_, _, _ = syscall.SyscallN(sv.PutAreDevToolsEnabled, p, 0)
	_, _, _ = syscall.SyscallN(sv.PutAreDefaultContextMenusEnabled, p, 1)
	_, _, _ = syscall.SyscallN(sv.PutAreHostObjectsAllowed, p, 0)
	_, _, _ = syscall.SyscallN(sv.PutIsZoomControlEnabled, p, 0)
	_, _, _ = syscall.SyscallN(sv.PutIsBuiltInErrorPageEnabled, p, 1)
}

func (h *webview2Host) registerEvents() {
	wvt := (*wvCoreVtbl)(h.webview.vtbl)
	wvPtr := uintptr(unsafe.Pointer(h.webview))

	msgHandler := newInvokeHandler(func(_, argsAddr uintptr) {
		if h.closed || argsAddr == 0 || h.onMessage == nil {
			return
		}
		argsObj := ptrFromRaw[comObj](argsAddr)
		av := (*wvMessageArgsVtbl)(argsObj.vtbl)
		var msgPtr *uint16
		hr, _, _ := syscall.SyscallN(av.TryGetWebMessageAsString, argsAddr, uintptr(unsafe.Pointer(&msgPtr)))
		if int32(hr) < 0 || msgPtr == nil {
			return
		}
		message := windows.UTF16PtrToString(msgPtr)
		windows.CoTaskMemFree(unsafe.Pointer(msgPtr))
		var srcPtr *uint16
		source := ""
		if sHR, _, _ := syscall.SyscallN(av.GetSource, argsAddr, uintptr(unsafe.Pointer(&srcPtr))); int32(sHR) >= 0 && srcPtr != nil {
			source = windows.UTF16PtrToString(srcPtr)
			windows.CoTaskMemFree(unsafe.Pointer(srcPtr))
		}
		h.onMessage(message, source)
	})
	var msgToken int64
	_, _, _ = syscall.SyscallN(wvt.AddWebMessageReceived, wvPtr, uintptr(unsafe.Pointer(msgHandler)), uintptr(unsafe.Pointer(&msgToken)))
	comRelease(msgHandler)

	cursorHandler := newInvokeHandler(func(senderAddr, _ uintptr) {
		if h.closed || senderAddr == 0 || h.onCursor == nil {
			return
		}
		senderObj := ptrFromRaw[comObj](senderAddr)
		cv := (*wvCompControllerVtbl)(senderObj.vtbl)
		var cur w32.HCURSOR
		var sysID uint32
		_, _, _ = syscall.SyscallN(cv.GetCursor, senderAddr, uintptr(unsafe.Pointer(&cur)))
		_, _, _ = syscall.SyscallN(cv.GetSystemCursorId, senderAddr, uintptr(unsafe.Pointer(&sysID)))
		h.onCursor(cur, sysID)
	})
	var cursorToken int64
	ccv := (*wvCompControllerVtbl)(h.compCtrl.vtbl)
	_, _, _ = syscall.SyscallN(ccv.AddCursorChanged, uintptr(unsafe.Pointer(h.compCtrl)), uintptr(unsafe.Pointer(cursorHandler)), uintptr(unsafe.Pointer(&cursorToken)))
	comRelease(cursorHandler)
}

func (h *webview2Host) navigate(target string) {
	h.pendingURL = target
	h.pendingHTM = ""
	if !h.ready || h.webview == nil || h.closed {
		return
	}
	ptr, err := windows.UTF16PtrFromString(target)
	if err != nil {
		return
	}
	wvt := (*wvCoreVtbl)(h.webview.vtbl)
	_, _, _ = syscall.SyscallN(wvt.Navigate, uintptr(unsafe.Pointer(h.webview)), uintptr(unsafe.Pointer(ptr)))
}

func (h *webview2Host) navigateToString(html string) {
	h.pendingHTM = html
	if !h.ready || h.webview == nil || h.closed {
		return
	}
	ptr, err := windows.UTF16PtrFromString(html)
	if err != nil {
		return
	}
	wvt := (*wvCoreVtbl)(h.webview.vtbl)
	_, _, _ = syscall.SyscallN(wvt.NavigateToString, uintptr(unsafe.Pointer(h.webview)), uintptr(unsafe.Pointer(ptr)))
}

func (h *webview2Host) resizeToClient(bottomPad int32) {
	if h.ctrl == nil || h.closed || h.hwnd == 0 {
		return
	}
	rect := w32.GetClientRect(h.hwnd)
	if rect == nil {
		return
	}
	bounds := *rect
	if bounds.Bottom-bounds.Top > bottomPad {
		bounds.Bottom -= bottomPad
	}
	cv := (*wvController2Vtbl)(h.ctrl.vtbl)
	_, _, _ = syscall.SyscallN(cv.PutBounds, uintptr(unsafe.Pointer(h.ctrl)), uintptr(unsafe.Pointer(&bounds)))
}

func (h *webview2Host) setVisible(visible bool) {
	if h.ctrl == nil || h.closed {
		return
	}
	var v uintptr
	if visible {
		v = 1
	}
	cv := (*wvController2Vtbl)(h.ctrl.vtbl)
	_, _, _ = syscall.SyscallN(cv.PutIsVisible, uintptr(unsafe.Pointer(h.ctrl)), v)
}

func (h *webview2Host) moveFocus() {
	if h.ctrl == nil || h.closed {
		return
	}
	cv := (*wvController2Vtbl)(h.ctrl.vtbl)
	_, _, _ = syscall.SyscallN(cv.MoveFocus, uintptr(unsafe.Pointer(h.ctrl)), 0)
}

func (h *webview2Host) notifyPositionChanged() {
	if h.ctrl == nil || h.closed {
		return
	}
	cv := (*wvController2Vtbl)(h.ctrl.vtbl)
	_, _, _ = syscall.SyscallN(cv.NotifyParentWindowPositionChanged, uintptr(unsafe.Pointer(h.ctrl)))
}

func (h *webview2Host) sendMouseInput(kind, virtualKeys, mouseData uint32, x, y int32) bool {
	if h.compCtrl == nil || h.closed {
		return false
	}
	packedPoint := uintptr(uint32(x)) | uintptr(uint32(y))<<32
	cv := (*wvCompControllerVtbl)(h.compCtrl.vtbl)
	hr, _, _ := syscall.SyscallN(cv.SendMouseInput, uintptr(unsafe.Pointer(h.compCtrl)), uintptr(kind), uintptr(virtualKeys), uintptr(mouseData), packedPoint)
	return int32(hr) >= 0
}

func (h *webview2Host) close() {
	if h.closed {
		return
	}
	h.closed = true
	h.ready = false
	h.revokeDropTarget()
	if h.ctrl != nil {
		cv := (*wvController2Vtbl)(h.ctrl.vtbl)
		_, _, _ = syscall.SyscallN(cv.Close, uintptr(unsafe.Pointer(h.ctrl)))
	}
	comCallRelease(h.webview)
	comCallRelease(h.ctrl2)
	comCallRelease(h.ctrl)
	comCallRelease(h.compCtrl3)
	comCallRelease(h.compCtrl)
	comCallRelease(h.env3)
	h.webview, h.ctrl2, h.ctrl, h.compCtrl3, h.compCtrl, h.env3 = nil, nil, nil, nil, nil, nil
	if h.dcomp != nil {
		h.dcomp.release()
		h.dcomp = nil
	}
	if h.dll != nil {
		if canUnload, err := h.dll.FindProc("DllCanUnloadNow"); err == nil {
			if r, _, _ := canUnload.Call(); r == 0 {
				h.dll.Release()
			}
		}
		h.dll = nil
	}
}

func (h *webview2Host) fail(err error) {
	if h.onError != nil {
		h.onError(err)
	}
}

// IFileOpenDialog：选择文件夹的系统模态对话框
