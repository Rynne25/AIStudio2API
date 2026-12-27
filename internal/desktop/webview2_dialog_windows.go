//go:build desktop && windows

package desktop

import (
	"path/filepath"
	"syscall"
	"unsafe"

	"github.com/wailsapp/wails/v3/pkg/w32"
	"golang.org/x/sys/windows"
)

type fileDialogVtbl struct {
	iUnknownVtbl
	Show                uintptr
	SetFileTypes        uintptr
	SetFileTypeIndex    uintptr
	GetFileTypeIndex    uintptr
	Advise              uintptr
	Unadvise            uintptr
	SetOptions          uintptr
	GetOptions          uintptr
	SetDefaultFolder    uintptr
	SetFolder           uintptr
	GetFolder           uintptr
	GetCurrentSelection uintptr
	SetFileName         uintptr
	GetFileName         uintptr
	SetTitle            uintptr
	SetOkButtonLabel    uintptr
	SetFileNameLabel    uintptr
	GetResult           uintptr
}

type shellItemVtbl struct {
	iUnknownVtbl
	BindToHandler  uintptr
	GetParent      uintptr
	GetDisplayName uintptr
}

// pickFolderDialog 在调用线程上显示 Windows 文件夹选择对话框，取消时返回空串
func pickFolderDialog(owner w32.HWND, start string) (string, error) {
	const (
		clsctxInprocServer = 0x1
		fosPickFolders     = 0x20
		fosForceFileSystem = 0x40
		sigdnFileSysPath   = 0x80058000
		hrErrorCancelled   = 0x800704C7
	)
	var dlg *comObj
	hr, _, _ := procCoCreateInstance.Call(
		uintptr(unsafe.Pointer(&clsidFileOpenDialog)),
		0,
		clsctxInprocServer,
		uintptr(unsafe.Pointer(&iidFileOpenDialog)),
		uintptr(unsafe.Pointer(&dlg)),
	)
	if int32(hr) < 0 || dlg == nil {
		return "", syscall.Errno(hr)
	}
	defer comCallRelease(dlg)
	vtbl := (*fileDialogVtbl)(dlg.vtbl)
	dlgPtr := uintptr(unsafe.Pointer(dlg))

	var opts uint32
	_, _, _ = syscall.SyscallN(vtbl.GetOptions, dlgPtr, uintptr(unsafe.Pointer(&opts)))
	opts |= fosPickFolders | fosForceFileSystem
	_, _, _ = syscall.SyscallN(vtbl.SetOptions, dlgPtr, uintptr(opts))

	if start != "" {
		if abs, err := filepath.Abs(start); err == nil {
			if ptr, err := windows.UTF16PtrFromString(abs); err == nil {
				var folderItem *comObj
				sHR, _, _ := procSHCreateItemFromPath.Call(
					uintptr(unsafe.Pointer(ptr)),
					0,
					uintptr(unsafe.Pointer(&iidShellItem)),
					uintptr(unsafe.Pointer(&folderItem)),
				)
				if int32(sHR) >= 0 && folderItem != nil {
					_, _, _ = syscall.SyscallN(vtbl.SetFolder, dlgPtr, uintptr(unsafe.Pointer(folderItem)))
					comCallRelease(folderItem)
				}
			}
		}
	}

	hr, _, _ = syscall.SyscallN(vtbl.Show, dlgPtr, uintptr(owner))
	if uint32(hr) == hrErrorCancelled {
		return "", nil
	}
	if int32(hr) < 0 {
		return "", syscall.Errno(hr)
	}

	var resultItem *comObj
	hr, _, _ = syscall.SyscallN(vtbl.GetResult, dlgPtr, uintptr(unsafe.Pointer(&resultItem)))
	if int32(hr) < 0 || resultItem == nil {
		return "", syscall.Errno(hr)
	}
	defer comCallRelease(resultItem)

	sv := (*shellItemVtbl)(resultItem.vtbl)
	var pathPtr *uint16
	hr, _, _ = syscall.SyscallN(sv.GetDisplayName, uintptr(unsafe.Pointer(resultItem)), sigdnFileSysPath, uintptr(unsafe.Pointer(&pathPtr)))
	if int32(hr) < 0 || pathPtr == nil {
		return "", syscall.Errno(hr)
	}
	defer windows.CoTaskMemFree(unsafe.Pointer(pathPtr))
	return filepath.Clean(windows.UTF16PtrToString(pathPtr)), nil
}
