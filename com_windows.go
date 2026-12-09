//go:build windows

package main

import (
	"fmt"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	modOle32             = windows.NewLazySystemDLL("ole32.dll")
	procCoInitializeEx   = modOle32.NewProc("CoInitializeEx")
	procCoUninitialize   = modOle32.NewProc("CoUninitialize")
	procCoCreateInstance = modOle32.NewProc("CoCreateInstance")
	procCoTaskMemFree    = modOle32.NewProc("CoTaskMemFree")

	procOpenInputDesktop = user32.NewProc("OpenInputDesktop")
)

type comGUID struct {
	Data1 uint32
	Data2 uint16
	Data3 uint16
	Data4 [8]byte
}

const (
	comCLSCTX_ALL           = 23
	comCOINIT_MULTITHREADED = 0x0
	hresultRPCChangedMode   = 0x80010106
	desktopGenericAll       = 0x10000000
)

var iidIUnknown = comGUID{0x00000000, 0x0000, 0x0000, [8]byte{0xC0, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x46}}

type comVtbl *[1024]uintptr

// comCall invokes a COM interface vtable method on obj using a 16-slot stack buffer
// so D3D11, DXGI, and Media Foundation calls with up to 15 parameters work cleanly.
func comCall(obj unsafe.Pointer, index int, args ...uintptr) uintptr {
	if obj == nil {
		return 0x80004003 // E_POINTER
	}
	vtable := *(*comVtbl)(obj)
	method := vtable[index]
	var buf [16]uintptr
	buf[0] = uintptr(obj)
	n := copy(buf[1:], args)
	r1, _, _ := syscall.SyscallN(method, buf[:1+n]...)
	return r1
}

func comAddRef(obj unsafe.Pointer) {
	if obj != nil {
		comCall(obj, 1)
	}
}

func comRelease(obj unsafe.Pointer) {
	if obj != nil {
		comCall(obj, 2)
	}
}

func comQueryInterface(obj unsafe.Pointer, iid *comGUID) (unsafe.Pointer, error) {
	if obj == nil || iid == nil {
		return nil, fmt.Errorf("QueryInterface: nil pointer")
	}
	var out unsafe.Pointer
	hr := comCall(obj, 0, uintptr(unsafe.Pointer(iid)), uintptr(unsafe.Pointer(&out)))
	if int32(hr) < 0 || out == nil {
		return nil, hrError("QueryInterface", hr)
	}
	return out, nil
}

func coInitMTA() (func(), error) {
	hr, _, _ := procCoInitializeEx.Call(0, uintptr(comCOINIT_MULTITHREADED))
	if int32(hr) < 0 && uint32(hr) != hresultRPCChangedMode {
		return func() {}, hrError("CoInitializeEx", hr)
	}
	return func() {
		procCoUninitialize.Call()
	}, nil
}

func hrSucceeded(hr uintptr) bool {
	return int32(hr) >= 0
}

func hrError(op string, hr uintptr) error {
	return fmt.Errorf("%s failed: HRESULT 0x%08X", op, uint32(hr))
}

// attachThreadToInputDesktop binds the locked OS capture thread to the currently active
// Windows input desktop (Default, Winlogon, UAC Secure Desktop).
func attachThreadToInputDesktop() error {
	hDesk, _, err := procOpenInputDesktop.Call(0, 0, uintptr(desktopGenericAll))
	if hDesk == 0 {
		if err != nil && err != windows.ERROR_SUCCESS {
			return fmt.Errorf("OpenInputDesktop failed: %w", err)
		}
		return fmt.Errorf("OpenInputDesktop returned NULL")
	}
	defer procCloseDesktop.Call(hDesk)

	ok, _, err := procSetThreadDesktop.Call(hDesk)
	if ok == 0 {
		if err != nil && err != windows.ERROR_SUCCESS {
			return fmt.Errorf("SetThreadDesktop failed: %w", err)
		}
		return fmt.Errorf("SetThreadDesktop failed")
	}
	return nil
}
