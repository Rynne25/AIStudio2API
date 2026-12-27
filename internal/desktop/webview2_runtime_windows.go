//go:build desktop && windows

package desktop

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const (
	webview2MinVersion = "86.0.616.0"
	webview2ClientKey  = `Software\Microsoft\EdgeUpdate\ClientState\`
)

var webview2ChannelGUIDs = [4]string{
	"{F3017226-FE2A-4295-8BDF-00C3A9A7E4C5}",
	"{2CD8A007-E189-409D-A2C8-9AF4EF3C72AA}",
	"{0D50BFEC-CD6A-4F9A-964C-C7416E3ACB10}",
	"{65C35B14-6C1D-4122-AC46-7148CC9D6497}",
}

var (
	ole32DLL                      = windows.NewLazySystemDLL("ole32.dll")
	dcompDLL                      = windows.NewLazySystemDLL("dcomp.dll")
	shell32ComDLL                 = windows.NewLazySystemDLL("shell32.dll")
	procOleInitialize             = ole32DLL.NewProc("OleInitialize")
	procOleUninitialize           = ole32DLL.NewProc("OleUninitialize")
	procRegisterDragDrop          = ole32DLL.NewProc("RegisterDragDrop")
	procRevokeDragDrop            = ole32DLL.NewProc("RevokeDragDrop")
	procCoCreateInstance          = ole32DLL.NewProc("CoCreateInstance")
	procCoTaskMemAlloc            = ole32DLL.NewProc("CoTaskMemAlloc")
	procDCompositionCreateDevice2 = dcompDLL.NewProc("DCompositionCreateDevice2")
	procSHCreateItemFromPath      = shell32ComDLL.NewProc("SHCreateItemFromParsingName")
)

var (
	iidIUnknown           = mustGUID("{00000000-0000-0000-C000-000000000046}")
	iidDropTarget         = mustGUID("{00000122-0000-0000-C000-000000000046}")
	iidEnvOptions         = mustGUID("{2fde08a8-1e9a-4766-8c05-95a9ceb9d1c5}")
	iidEnvOptions2        = mustGUID("{ff85c98a-1ba7-4a6b-90c8-2b752c89e9e2}")
	iidEnvironment        = mustGUID("{b96d755e-0319-4e92-a296-23436f46a1fc}")
	iidEnvironment3       = mustGUID("{80a22ae3-be7c-4ce2-afe1-5a50056cdeeb}")
	iidCompController3    = mustGUID("{9570570e-4d76-4361-9ee1-f04d0dbdfb1e}")
	iidController         = mustGUID("{4D00C0D1-9434-4EB6-8078-8697A560334F}")
	iidController2        = mustGUID("{c979903e-d4ca-4228-92eb-47ee3fa96eab}")
	iidDCompositionDevice = mustGUID("{C37EA93A-E7AA-450D-B16F-9746CB0407F3}")
	clsidFileOpenDialog   = mustGUID("{DC1C5A9C-E88A-4dde-A5A1-60F82A20AEF7}")
	iidFileOpenDialog     = mustGUID("{d57c7288-d4ad-4768-be02-9d969532d960}")
	iidShellItem          = mustGUID("{43826d1e-e718-42ee-bc55-a1e261c37bfe}")
)

func mustGUID(s string) windows.GUID {
	g, err := windows.GUIDFromString(s)
	if err != nil {
		panic(err)
	}
	return g
}

func oleInitialize() bool {
	hr, _, _ := procOleInitialize.Call(0)
	return int32(hr) >= 0
}

func oleUninitialize() {
	_, _, _ = procOleUninitialize.Call()
}

// findWebView2DLL 在系统与当前用户注册表中定位兼容的 EmbeddedBrowserWebView.dll
func findWebView2DLL() (string, error) {
	arch := "x64"
	switch runtime.GOARCH {
	case "arm64":
		arch = "arm64"
	case "386":
		arch = "x86"
	}
	for _, guid := range webview2ChannelGUIDs {
		subKey := webview2ClientKey + guid
		for _, root := range []registry.Key{registry.LOCAL_MACHINE, registry.CURRENT_USER} {
			key, err := registry.OpenKey(root, subKey, registry.READ|registry.WOW64_32KEY)
			if err != nil {
				continue
			}
			folder, _, err := key.GetStringValue("EBWebView")
			key.Close()
			if err != nil || folder == "" {
				continue
			}
			if compareDottedVersion(filepath.Base(folder), webview2MinVersion) < 0 {
				continue
			}
			dllPath := filepath.Join(folder, "EBWebView", arch, "EmbeddedBrowserWebView.dll")
			if _, err := os.Stat(dllPath); err == nil {
				return dllPath, nil
			}
		}
	}
	return "", errors.New("WebView2 runtime not found")
}

func webview2Available() bool {
	_, err := findWebView2DLL()
	return err == nil
}

func compareDottedVersion(a, b string) int {
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	if len(pa) < 4 || len(pb) < 4 {
		return -1
	}
	for i := range 4 {
		va, errA := strconv.Atoi(pa[i])
		vb, errB := strconv.Atoi(pb[i])
		if errA != nil || errB != nil {
			return -1
		}
		if va != vb {
			if va < vb {
				return -1
			}
			return 1
		}
	}
	return 0
}

func preventWebView2Overrides() {
	os.Setenv("WEBVIEW2_PIPE_FOR_SCRIPT_DEBUGGER", "")
	os.Setenv("WEBVIEW2_ADDITIONAL_BROWSER_ARGUMENTS", "")
	os.Setenv("WEBVIEW2_RELEASE_CHANNEL_PREFERENCE", "0")
	os.Setenv("WEBVIEW2_BROWSER_EXECUTABLE_FOLDER", "")
	os.Setenv("WEBVIEW2_USER_DATA_FOLDER", "")
}

// ptrFromRaw 将系统或 COM 返回的原生堆地址转为 Go 强类型指针，仅用于非 Go 堆内存
func ptrFromRaw[T any](addr uintptr) *T {
	return *(**T)(unsafe.Pointer(&addr))
}

func allocCoTaskString(value string) *uint16 {
	units := utf16.Encode([]rune(value + "\x00"))
	addr, _, _ := procCoTaskMemAlloc.Call(uintptr(len(units) * 2))
	if addr == 0 {
		return nil
	}
	ptr := ptrFromRaw[uint16](addr)
	copy(unsafe.Slice(ptr, len(units)), units)
	return ptr
}

// comHeader 为不含 Go 指针的 COM 对象头，经 runtime.Pinner 固定地址供 COM 调用
