//go:build windows

package mitm

import (
	"fmt"
	"math"
	"unsafe"

	"golang.org/x/sys/windows"
)

func protectPoolBytes(plain []byte) ([]byte, error) {
	if len(plain) == 0 {
		return nil, nil
	}
	if len(plain) > math.MaxUint32 {
		return nil, fmt.Errorf("mitm pool: dpapi encrypt: payload too large (%d bytes)", len(plain))
	}
	in := windows.DataBlob{
		Size: uint32(len(plain)),
		Data: &plain[0],
	}
	var out windows.DataBlob
	if err := windows.CryptProtectData(&in, nil, nil, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &out); err != nil {
		return nil, fmt.Errorf("mitm pool: dpapi encrypt: %w", err)
	}
	if out.Data == nil {
		return nil, nil
	}
	defer windows.LocalFree(windows.Handle(unsafe.Pointer(out.Data)))
	buf := make([]byte, out.Size)
	copy(buf, unsafe.Slice(out.Data, out.Size))
	return buf, nil
}

func unprotectPoolBytes(cipher []byte) ([]byte, error) {
	if len(cipher) == 0 {
		return nil, nil
	}
	if len(cipher) > math.MaxUint32 {
		return nil, fmt.Errorf("mitm pool: dpapi decrypt: payload too large (%d bytes)", len(cipher))
	}
	in := windows.DataBlob{
		Size: uint32(len(cipher)),
		Data: &cipher[0],
	}
	var out windows.DataBlob
	if err := windows.CryptUnprotectData(&in, nil, nil, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &out); err != nil {
		return nil, fmt.Errorf("mitm pool: dpapi decrypt: %w", err)
	}
	if out.Data == nil {
		return nil, nil
	}
	defer windows.LocalFree(windows.Handle(unsafe.Pointer(out.Data)))
	src := unsafe.Slice(out.Data, out.Size)
	buf := make([]byte, out.Size)
	copy(buf, src)
	clear(src)
	return buf, nil
}
