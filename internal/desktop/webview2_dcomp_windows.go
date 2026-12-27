//go:build desktop && windows

package desktop

import (
	"errors"
	"syscall"
	"unsafe"

	"github.com/wailsapp/wails/v3/pkg/w32"
)

type dcompDeviceVtbl struct {
	iUnknownVtbl
	Commit                  uintptr
	WaitForCommitCompletion uintptr
	GetFrameStatistics      uintptr
	CreateTargetForHwnd     uintptr
	CreateVisual            uintptr
}

type dcompTargetVtbl struct {
	iUnknownVtbl
	SetRoot uintptr
}

type dcompHost struct {
	device *comObj
	target *comObj
	visual *comObj
}

func newDCompHost(hwnd w32.HWND) (*dcompHost, error) {
	var device *comObj
	hr, _, _ := procDCompositionCreateDevice2.Call(0, uintptr(unsafe.Pointer(&iidDCompositionDevice)), uintptr(unsafe.Pointer(&device)))
	if int32(hr) < 0 || device == nil {
		return nil, syscall.Errno(hr)
	}
	dv := (*dcompDeviceVtbl)(device.vtbl)
	var target *comObj
	hr, _, _ = syscall.SyscallN(dv.CreateTargetForHwnd, uintptr(unsafe.Pointer(device)), uintptr(hwnd), 1, uintptr(unsafe.Pointer(&target)))
	if int32(hr) < 0 || target == nil {
		comCallRelease(device)
		return nil, syscall.Errno(hr)
	}
	var visual *comObj
	hr, _, _ = syscall.SyscallN(dv.CreateVisual, uintptr(unsafe.Pointer(device)), uintptr(unsafe.Pointer(&visual)))
	if int32(hr) < 0 || visual == nil {
		comCallRelease(target)
		comCallRelease(device)
		return nil, syscall.Errno(hr)
	}
	return &dcompHost{device: device, target: target, visual: visual}, nil
}

func (h *dcompHost) attach(compCtrl *comObj) error {
	if h == nil || compCtrl == nil {
		return errors.New("dcomp host not initialized")
	}
	cv := (*wvCompControllerVtbl)(compCtrl.vtbl)
	hr, _, _ := syscall.SyscallN(cv.PutRootVisualTarget, uintptr(unsafe.Pointer(compCtrl)), uintptr(unsafe.Pointer(h.visual)))
	if int32(hr) < 0 {
		return syscall.Errno(hr)
	}
	tv := (*dcompTargetVtbl)(h.target.vtbl)
	hr, _, _ = syscall.SyscallN(tv.SetRoot, uintptr(unsafe.Pointer(h.target)), uintptr(unsafe.Pointer(h.visual)))
	if int32(hr) < 0 {
		return syscall.Errno(hr)
	}
	dv := (*dcompDeviceVtbl)(h.device.vtbl)
	hr, _, _ = syscall.SyscallN(dv.Commit, uintptr(unsafe.Pointer(h.device)))
	if int32(hr) < 0 {
		return syscall.Errno(hr)
	}
	return nil
}

func (h *dcompHost) release() {
	if h == nil {
		return
	}
	comCallRelease(h.visual)
	comCallRelease(h.target)
	comCallRelease(h.device)
	h.visual, h.target, h.device = nil, nil, nil
}

// WebView2 vtable 定义（顺序与微软 WebView2 IDL 一致）

type wvEnvironment3Vtbl struct {
	iUnknownVtbl
	CreateCoreWebView2Controller            uintptr
	CreateWebResourceResponse               uintptr
	GetBrowserVersionString                 uintptr
	AddNewBrowserVersionAvailable           uintptr
	RemoveNewBrowserVersionAvailable        uintptr
	CreateWebResourceRequest                uintptr
	CreateCoreWebView2CompositionController uintptr
	CreateCoreWebView2PointerInfo           uintptr
}

type wvCompControllerVtbl struct {
	iUnknownVtbl
	GetRootVisualTarget uintptr
	PutRootVisualTarget uintptr
	SendMouseInput      uintptr
	SendPointerInput    uintptr
	GetCursor           uintptr
	GetSystemCursorId   uintptr
	AddCursorChanged    uintptr
	RemoveCursorChanged uintptr
}

type wvCompController3Vtbl struct {
	wvCompControllerVtbl
	GetAutomationProvider uintptr
	DragEnter             uintptr
	DragLeave             uintptr
	DragOver              uintptr
	Drop                  uintptr
}

type wvController2Vtbl struct {
	iUnknownVtbl
	GetIsVisible                      uintptr
	PutIsVisible                      uintptr
	GetBounds                         uintptr
	PutBounds                         uintptr
	GetZoomFactor                     uintptr
	PutZoomFactor                     uintptr
	AddZoomFactorChanged              uintptr
	RemoveZoomFactorChanged           uintptr
	SetBoundsAndZoomFactor            uintptr
	MoveFocus                         uintptr
	AddMoveFocusRequested             uintptr
	RemoveMoveFocusRequested          uintptr
	AddGotFocus                       uintptr
	RemoveGotFocus                    uintptr
	AddLostFocus                      uintptr
	RemoveLostFocus                   uintptr
	AddAcceleratorKeyPressed          uintptr
	RemoveAcceleratorKeyPressed       uintptr
	GetParentWindow                   uintptr
	PutParentWindow                   uintptr
	NotifyParentWindowPositionChanged uintptr
	Close                             uintptr
	GetCoreWebView2                   uintptr
	GetDefaultBackgroundColor         uintptr
	PutDefaultBackgroundColor         uintptr
}

type wvCoreVtbl struct {
	iUnknownVtbl
	GetSettings                            uintptr
	GetSource                              uintptr
	Navigate                               uintptr
	NavigateToString                       uintptr
	AddNavigationStarting                  uintptr
	RemoveNavigationStarting               uintptr
	AddContentLoading                      uintptr
	RemoveContentLoading                   uintptr
	AddSourceChanged                       uintptr
	RemoveSourceChanged                    uintptr
	AddHistoryChanged                      uintptr
	RemoveHistoryChanged                   uintptr
	AddNavigationCompleted                 uintptr
	RemoveNavigationCompleted              uintptr
	AddFrameNavigationStarting             uintptr
	RemoveFrameNavigationStarting          uintptr
	AddFrameNavigationCompleted            uintptr
	RemoveFrameNavigationCompleted         uintptr
	AddScriptDialogOpening                 uintptr
	RemoveScriptDialogOpening              uintptr
	AddPermissionRequested                 uintptr
	RemovePermissionRequested              uintptr
	AddProcessFailed                       uintptr
	RemoveProcessFailed                    uintptr
	AddScriptToExecuteOnDocumentCreated    uintptr
	RemoveScriptToExecuteOnDocumentCreated uintptr
	ExecuteScript                          uintptr
	CapturePreview                         uintptr
	Reload                                 uintptr
	PostWebMessageAsJSON                   uintptr
	PostWebMessageAsString                 uintptr
	AddWebMessageReceived                  uintptr
	RemoveWebMessageReceived               uintptr
}

type wvSettingsVtbl struct {
	iUnknownVtbl
	GetIsScriptEnabled                uintptr
	PutIsScriptEnabled                uintptr
	GetIsWebMessageEnabled            uintptr
	PutIsWebMessageEnabled            uintptr
	GetAreDefaultScriptDialogsEnabled uintptr
	PutAreDefaultScriptDialogsEnabled uintptr
	GetIsStatusBarEnabled             uintptr
	PutIsStatusBarEnabled             uintptr
	GetAreDevToolsEnabled             uintptr
	PutAreDevToolsEnabled             uintptr
	GetAreDefaultContextMenusEnabled  uintptr
	PutAreDefaultContextMenusEnabled  uintptr
	GetAreHostObjectsAllowed          uintptr
	PutAreHostObjectsAllowed          uintptr
	GetIsZoomControlEnabled           uintptr
	PutIsZoomControlEnabled           uintptr
	GetIsBuiltInErrorPageEnabled      uintptr
	PutIsBuiltInErrorPageEnabled      uintptr
}

type wvMessageArgsVtbl struct {
	iUnknownVtbl
	GetSource                uintptr
	GetWebMessageAsJSON      uintptr
	TryGetWebMessageAsString uintptr
}

// webview2Host 管理单个窗口的 WebView2 合成宿主与全部 COM 生命周期
