//go:build windows

package main

import (
	"runtime"
	"strings"
	"testing"
	"unsafe"
)

func TestNativeDXGIStructABISizes(t *testing.T) {
	if got := unsafe.Sizeof(d3d11VideoProcessorStream{}); got != 72 {
		t.Fatalf("D3D11_VIDEO_PROCESSOR_STREAM size on amd64 must be 72, got %d", got)
	}
	if got := unsafe.Sizeof(dxgiAdapterDesc1{}); got != 312 {
		t.Fatalf("DXGI_ADAPTER_DESC1 size on amd64 must be 312, got %d", got)
	}
	if got := unsafe.Sizeof(dxgiOutduplDesc{}); got != 36 {
		t.Fatalf("DXGI_OUTDUPL_DESC size must be 36, got %d", got)
	}
	if got := unsafe.Sizeof(dxgiOutduplFrameInfo{}); got != 48 {
		t.Fatalf("DXGI_OUTDUPL_FRAME_INFO size must be 48, got %d", got)
	}
	if got := unsafe.Sizeof(d3d11Texture2DDesc{}); got != 44 {
		t.Fatalf("D3D11_TEXTURE2D_DESC size must be 44, got %d", got)
	}
	if got := unsafe.Sizeof(d3d11VPContentDesc{}); got != 40 {
		t.Fatalf("D3D11_VIDEO_PROCESSOR_CONTENT_DESC size must be 40, got %d", got)
	}
}

func TestAlignEvenDimensionsAndErrors(t *testing.T) {
	w, h := alignEvenDimensions(1919, 1079)
	if w != 1918 || h != 1078 {
		t.Fatalf("unexpected alignEvenDimensions(1919, 1079): %dx%d", w, h)
	}
	w, h = alignEvenDimensions(0, 1)
	if w != 2 || h != 2 {
		t.Fatalf("unexpected alignEvenDimensions(0, 1): %dx%d", w, h)
	}
	if !isDXGIWaitTimeout(uintptr(dxgiErrorWaitTimeout)) {
		t.Fatal("expected DXGI_ERROR_WAIT_TIMEOUT to match")
	}
	if !isDXGIAccessLost(uintptr(dxgiErrorAccessLost)) {
		t.Fatal("expected DXGI_ERROR_ACCESS_LOST to match")
	}
	if !isDXGIDeviceRemoved(uintptr(dxgiErrorDeviceRemoved)) || !isDXGIDeviceRemoved(uintptr(dxgiErrorDeviceReset)) {
		t.Fatal("expected device removed/reset HRESULTs to match")
	}
	if rw, rh := rotatedDimensions(1920, 1080, dxgiModeRotationRotate90); rw != 1080 || rh != 1920 {
		t.Fatalf("expected rotated 90 dimensions 1080x1920, got %dx%d", rw, rh)
	}
	if en, rot := dxgiRotationToVP(dxgiModeRotationRotate270); en != 1 || rot != d3d11VPRotation270 {
		t.Fatalf("unexpected VP rotation mapping: en=%d rot=%d", en, rot)
	}
}

func TestNativeDXGICaptureNV12(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping live DXGI hardware test in -short mode")
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	uninit, err := coInitMTA()
	if err != nil {
		t.Fatalf("coInitMTA failed: %v", err)
	}
	defer uninit()
	_ = attachThreadToInputDesktop()

	capturer, err := NewNativeDXGICapturer(0, 0, 0, 1280, 720, 60)
	if err != nil {
		msg := err.Error()
		if strings.Contains(msg, "80070005") || strings.Contains(msg, "887A0004") || strings.Contains(msg, "887A0026") {
			t.Skipf("interactive desktop DXGI unavailable in current session: %v", err)
		}
		t.Fatalf("NewNativeDXGICapturer failed: %v", err)
	}
	defer capturer.Close()

	if capturer.D3D11Device() == nil {
		t.Fatal("expected non-nil D3D11Device")
	}
	outW, outH := capturer.OutputSize()
	if outW != 1280 || outH != 720 {
		t.Fatalf("expected aligned 1280x720 output, got %dx%d", outW, outH)
	}

	var gotTex unsafe.Pointer
	for attempt := 0; attempt < 10; attempt++ {
		tex, slotIdx, timedOut, aErr := capturer.AcquireFrameNV12(100, attempt == 1)
		if aErr != nil {
			t.Fatalf("AcquireFrameNV12 attempt %d failed: %v", attempt, aErr)
		}
		if !timedOut && tex != nil {
			if slotIdx < 0 || slotIdx >= nativeNV12PoolSize {
				t.Fatalf("unexpected pool slot index %d", slotIdx)
			}
			gotTex = tex
			break
		}
	}
	if gotTex != nil && capturer.LastNV12Texture() != gotTex {
		t.Fatal("expected LastNV12Texture to return most recent slot texture")
	}
}
