//go:build desktop && windows

package desktop

import (
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"unsafe"

	"github.com/wailsapp/wails/v3/pkg/w32"
	"golang.org/x/sys/windows"
)

type comHeader struct {
	vtbl uintptr
	id   uintptr
	refs int32
}

type comEntry struct {
	pin       runtime.Pinner
	primary   *comHeader
	secondary *comHeader
	iid1      *windows.GUID
	iid2      *windows.GUID
	strictQI  bool
	value     any
}

var (
	comNextID   atomic.Uintptr
	comRegistry sync.Map
)

func newCOMObject(vtbl uintptr, value any) *comHeader {
	id := comNextID.Add(1)
	header := &comHeader{vtbl: vtbl, id: id, refs: 1}
	entry := &comEntry{primary: header, value: value}
	entry.pin.Pin(header)
	comRegistry.Store(id, entry)
	return header
}

func newStrictCOMObject(vtbl uintptr, iid *windows.GUID, value any) *comHeader {
	id := comNextID.Add(1)
	header := &comHeader{vtbl: vtbl, id: id, refs: 1}
	entry := &comEntry{primary: header, iid1: iid, strictQI: true, value: value}
	entry.pin.Pin(header)
	comRegistry.Store(id, entry)
	return header
}

func newDualCOMObject(vtbl1, vtbl2 uintptr, iid1, iid2 *windows.GUID, value any) *comHeader {
	id := comNextID.Add(1)
	primary := &comHeader{vtbl: vtbl1, id: id, refs: 1}
	secondary := &comHeader{vtbl: vtbl2, id: id, refs: 1}
	entry := &comEntry{
		primary:   primary,
		secondary: secondary,
		iid1:      iid1,
		iid2:      iid2,
		strictQI:  true,
		value:     value,
	}
	entry.pin.Pin(primary)
	entry.pin.Pin(secondary)
	comRegistry.Store(id, entry)
	return primary
}

func lookupCOMEntry(header *comHeader) *comEntry {
	if header == nil {
		return nil
	}
	raw, ok := comRegistry.Load(header.id)
	if !ok {
		return nil
	}
	return raw.(*comEntry)
}

func comAddRef(this *comHeader) uintptr {
	entry := lookupCOMEntry(this)
	if entry == nil {
		return 0
	}
	return uintptr(atomic.AddInt32(&entry.primary.refs, 1))
}

func comRelease(this *comHeader) uintptr {
	entry := lookupCOMEntry(this)
	if entry == nil {
		return 0
	}
	refs := atomic.AddInt32(&entry.primary.refs, -1)
	if refs <= 0 {
		comRegistry.Delete(entry.primary.id)
		entry.pin.Unpin()
		return 0
	}
	return uintptr(refs)
}

func comQueryInterface(this *comHeader, refiid *windows.GUID, ppv **comHeader) uintptr {
	const eNoInterface = 0x80004002
	entry := lookupCOMEntry(this)
	if entry == nil || ppv == nil {
		return eNoInterface
	}
	if !entry.strictQI {
		*ppv = this
		comAddRef(this)
		return 0
	}
	if refiid == nil {
		*ppv = nil
		return eNoInterface
	}
	want := *refiid
	switch {
	case want == iidIUnknown || (entry.iid1 != nil && want == *entry.iid1):
		*ppv = entry.primary
		comAddRef(entry.primary)
		return 0
	case entry.iid2 != nil && want == *entry.iid2 && entry.secondary != nil:
		*ppv = entry.secondary
		comAddRef(entry.secondary)
		return 0
	default:
		*ppv = nil
		return eNoInterface
	}
}

var (
	cbQueryInterface = windows.NewCallback(comQueryInterface)
	cbAddRef         = windows.NewCallback(comAddRef)
	cbRelease        = windows.NewCallback(comRelease)
)

// ICoreWebView2EnvironmentOptions / Options2

type webview2EnvOptions struct {
	args string
}

var (
	envOptionsVtbl = [11]uintptr{
		cbQueryInterface,
		cbAddRef,
		cbRelease,
		windows.NewCallback(func(this *comHeader, out **uint16) uintptr {
			entry := lookupCOMEntry(this)
			args := ""
			if entry != nil {
				args = entry.value.(*webview2EnvOptions).args
			}
			*out = allocCoTaskString(args)
			return 0
		}),
		windows.NewCallback(func(_ *comHeader, _ uintptr) uintptr { return 1 }),
		windows.NewCallback(func(_ *comHeader, out **uint16) uintptr {
			*out = allocCoTaskString("")
			return 0
		}),
		windows.NewCallback(func(_ *comHeader, _ uintptr) uintptr { return 1 }),
		windows.NewCallback(func(_ *comHeader, out **uint16) uintptr {
			*out = allocCoTaskString(webview2MinVersion)
			return 0
		}),
		windows.NewCallback(func(_ *comHeader, _ uintptr) uintptr { return 1 }),
		windows.NewCallback(func(_ *comHeader, out *int32) uintptr {
			*out = 0
			return 0
		}),
		windows.NewCallback(func(_ *comHeader, _ uintptr) uintptr { return 1 }),
	}
	envOptions2Vtbl = [5]uintptr{
		cbQueryInterface,
		cbAddRef,
		cbRelease,
		windows.NewCallback(func(_ *comHeader, out *int32) uintptr {
			*out = 0
			return 0
		}),
		windows.NewCallback(func(_ *comHeader, _ uintptr) uintptr { return 1 }),
	}
)

type invokeCallback func(arg1, arg2 uintptr)

var genericHandlerVtbl = [4]uintptr{
	cbQueryInterface,
	cbAddRef,
	cbRelease,
	windows.NewCallback(func(this *comHeader, arg1, arg2 uintptr) uintptr {
		entry := lookupCOMEntry(this)
		if entry != nil {
			if fn, ok := entry.value.(invokeCallback); ok && fn != nil {
				fn(arg1, arg2)
			}
		}
		return 0
	}),
}

func newInvokeHandler(fn invokeCallback) *comHeader {
	return newCOMObject(uintptr(unsafe.Pointer(&genericHandlerVtbl[0])), fn)
}

// IDropTarget 实现：将屏幕坐标转为宿主窗口客户区坐标后转发给 ICoreWebView2CompositionController3

func screenPointToClientPacked(hwnd w32.HWND, screenPt uintptr) uintptr {
	x := int(int32(uint32(screenPt)))
	y := int(int32(uint32(screenPt >> 32)))
	cx, cy, _ := w32.ScreenToClient(hwnd, x, y)
	return uintptr(uint32(int32(cx))) | uintptr(uint32(int32(cy)))<<32
}

// dropTargetHost 返回拖放目标所属的窗口，窗口已关闭时返回 nil
func dropTargetHost(this *comHeader) *webview2Host {
	entry := lookupCOMEntry(this)
	if entry == nil {
		return nil
	}
	h := entry.value.(*webview2Host)
	if h.closed || h.compCtrl3 == nil {
		return nil
	}
	return h
}

// forwardDrop 把系统拖放事件换算成窗口坐标后交给 WebView2，effect 传入允许的操作并写回 WebView2 选定的操作
func forwardDrop(this *comHeader, screenPt uintptr, effect *uint32, call func(*comObj, *wvCompController3Vtbl, uintptr, *uint32) uintptr) uintptr {
	const eInvalidArg = 0x80070057
	if effect == nil {
		return eInvalidArg
	}
	h := dropTargetHost(this)
	if h == nil {
		*effect = 0
		return 0
	}
	outEffect := *effect
	hr := call(h.compCtrl3, (*wvCompController3Vtbl)(h.compCtrl3.vtbl), screenPointToClientPacked(h.hwnd, screenPt), &outEffect)
	if int32(hr) < 0 {
		outEffect = 0
	}
	*effect = outEffect
	return hr
}

var dropTargetVtbl = [7]uintptr{
	cbQueryInterface,
	cbAddRef,
	cbRelease,
	windows.NewCallback(func(this *comHeader, dataObj, keyState, screenPt uintptr, effect *uint32) uintptr {
		return forwardDrop(this, screenPt, effect, func(controller *comObj, methods *wvCompController3Vtbl, point uintptr, effect *uint32) uintptr {
			hr, _, _ := syscall.SyscallN(methods.DragEnter, uintptr(unsafe.Pointer(controller)), dataObj, uintptr(uint32(keyState)), point, uintptr(unsafe.Pointer(effect)))
			return hr
		})
	}),
	windows.NewCallback(func(this *comHeader, keyState, screenPt uintptr, effect *uint32) uintptr {
		return forwardDrop(this, screenPt, effect, func(controller *comObj, methods *wvCompController3Vtbl, point uintptr, effect *uint32) uintptr {
			hr, _, _ := syscall.SyscallN(methods.DragOver, uintptr(unsafe.Pointer(controller)), uintptr(uint32(keyState)), point, uintptr(unsafe.Pointer(effect)))
			return hr
		})
	}),
	windows.NewCallback(func(this *comHeader) uintptr {
		h := dropTargetHost(this)
		if h == nil {
			return 0
		}
		cv3 := (*wvCompController3Vtbl)(h.compCtrl3.vtbl)
		hr, _, _ := syscall.SyscallN(cv3.DragLeave, uintptr(unsafe.Pointer(h.compCtrl3)))
		return hr
	}),
	windows.NewCallback(func(this *comHeader, dataObj, keyState, screenPt uintptr, effect *uint32) uintptr {
		return forwardDrop(this, screenPt, effect, func(controller *comObj, methods *wvCompController3Vtbl, point uintptr, effect *uint32) uintptr {
			hr, _, _ := syscall.SyscallN(methods.Drop, uintptr(unsafe.Pointer(controller)), dataObj, uintptr(uint32(keyState)), point, uintptr(unsafe.Pointer(effect)))
			return hr
		})
	}),
}

// 远端 COM 接口定义：comObj 由原生 DLL/COM 分配，vtbl 指向只读虚表

type iUnknownVtbl struct {
	QueryInterface uintptr
	AddRef         uintptr
	Release        uintptr
}

type comObj struct {
	vtbl unsafe.Pointer
}

func comCallRelease(obj *comObj) {
	if obj == nil {
		return
	}
	v := (*iUnknownVtbl)(obj.vtbl)
	_, _, _ = syscall.SyscallN(v.Release, uintptr(unsafe.Pointer(obj)))
}

func comCallAddRef(obj *comObj) {
	if obj == nil {
		return
	}
	v := (*iUnknownVtbl)(obj.vtbl)
	_, _, _ = syscall.SyscallN(v.AddRef, uintptr(unsafe.Pointer(obj)))
}

func comCallQueryInterface(obj *comObj, iid *windows.GUID) *comObj {
	if obj == nil {
		return nil
	}
	v := (*iUnknownVtbl)(obj.vtbl)
	var out *comObj
	hr, _, _ := syscall.SyscallN(v.QueryInterface, uintptr(unsafe.Pointer(obj)), uintptr(unsafe.Pointer(iid)), uintptr(unsafe.Pointer(&out)))
	if int32(hr) < 0 {
		return nil
	}
	return out
}

// DirectComposition
