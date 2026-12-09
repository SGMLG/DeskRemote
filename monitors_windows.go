//go:build windows

package main

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	monitorCacheTTL     = 2 * time.Second
	monitorInfoPrimary  = 0x00000001
	dxgiErrorNotFound   = 0x887A0002
	maxDXGIAdapterQuery = 16
)

var (
	modDXGI                = windows.NewLazySystemDLL("dxgi.dll")
	procCreateDXGIFactory1 = modDXGI.NewProc("CreateDXGIFactory1")
	procEnumDisplayMon     = user32.NewProc("EnumDisplayMonitors")
	procGetMonitorInfoW    = user32.NewProc("GetMonitorInfoW")
	iidIDXGIFactory1       = comGUID{0x770aae78, 0xf26f, 0x4dba, [8]byte{0xa8, 0x29, 0x25, 0x3c, 0x83, 0xd1, 0xb3, 0x87}}
)

type winMonitorRect struct {
	Left   int32
	Top    int32
	Right  int32
	Bottom int32
}

type winMonitorInfoExW struct {
	CbSize    uint32
	RcMonitor winMonitorRect
	RcWork    winMonitorRect
	DwFlags   uint32
	SzDevice  [32]uint16
}

type dxgiOutputDesc struct {
	DeviceName         [32]uint16
	DesktopCoordinates winMonitorRect
	AttachedToDesktop  int32
	Rotation           int32
	Monitor            uintptr
}

// MonitorInfo describes a physical/logical desktop display and its capture mapping.
type MonitorInfo struct {
	Index          int    `json:"index"`
	DDAGrabIndex   int    `json:"ddagrab_index"`
	DeviceName     string `json:"device_name"`
	Label          string `json:"label"`
	Left           int    `json:"left"`
	Top            int    `json:"top"`
	Width          int    `json:"width"`
	Height         int    `json:"height"`
	Primary        bool   `json:"primary"`
	CaptureBackend string `json:"capture_backend"` // "dxgi" or "gdi"
}

var (
	enumMonitorsMu       sync.Mutex
	enumMonitorsAccum    []MonitorInfo
	enumMonitorsCallback = syscall.NewCallback(enumDisplayMonitorsProc)

	monitorStateMu      sync.RWMutex
	cachedMonitors      []MonitorInfo
	cachedMonitorsAt    time.Time
	externalMonitors    []MonitorInfo
	hasExternalMonitors bool
	activeMonitorIdx    atomic.Int32
	activeMonitorCache  atomic.Pointer[MonitorInfo]
	monitorEnumOverride func() []MonitorInfo // test hook
)

func utf16FixedToString(buf []uint16) string {
	n := 0
	for n < len(buf) && buf[n] != 0 {
		n++
	}
	return string(utf16.Decode(buf[:n]))
}

func enumDisplayMonitorsProc(hMonitor, _ uintptr, _ uintptr, _ uintptr) uintptr {
	var mi winMonitorInfoExW
	mi.CbSize = uint32(unsafe.Sizeof(mi))
	ret, _, _ := procGetMonitorInfoW.Call(hMonitor, uintptr(unsafe.Pointer(&mi)))
	if ret == 0 {
		return 1
	}
	w := int(mi.RcMonitor.Right - mi.RcMonitor.Left)
	h := int(mi.RcMonitor.Bottom - mi.RcMonitor.Top)
	if w <= 0 || h <= 0 {
		return 1
	}
	enumMonitorsAccum = append(enumMonitorsAccum, MonitorInfo{
		DDAGrabIndex: -1,
		DeviceName:   utf16FixedToString(mi.SzDevice[:]),
		Left:         int(mi.RcMonitor.Left),
		Top:          int(mi.RcMonitor.Top),
		Width:        w,
		Height:       h,
		Primary:      (mi.DwFlags & monitorInfoPrimary) != 0,
	})
	return 1
}

func enumerateWin32Monitors() []MonitorInfo {
	enumMonitorsMu.Lock()
	defer enumMonitorsMu.Unlock()
	enumMonitorsAccum = enumMonitorsAccum[:0]
	ret, _, _ := procEnumDisplayMon.Call(0, 0, enumMonitorsCallback, 0)
	if ret == 0 || len(enumMonitorsAccum) == 0 {
		return nil
	}
	out := make([]MonitorInfo, len(enumMonitorsAccum))
	copy(out, enumMonitorsAccum)
	return out
}

// enumeratePrimaryAdapterDXGIOutputs queries adapter 0 outputs in the exact 0-based order
// consumed by FFmpeg's ddagrab filter (output_idx=N).
func enumeratePrimaryAdapterDXGIOutputs() ([]MonitorInfo, bool) {
	if err := procCreateDXGIFactory1.Find(); err != nil {
		return nil, false
	}
	var factory unsafe.Pointer
	hr, _, _ := procCreateDXGIFactory1.Call(uintptr(unsafe.Pointer(&iidIDXGIFactory1)), uintptr(unsafe.Pointer(&factory)))
	if int32(hr) < 0 || factory == nil {
		return nil, false
	}
	defer comCall(factory, 2) // IUnknown::Release

	var adapter unsafe.Pointer
	// IDXGIFactory1::EnumAdapters1 is vtable index 12.
	hr = comCall(factory, 12, 0, uintptr(unsafe.Pointer(&adapter)))
	if int32(hr) < 0 || adapter == nil {
		return nil, false
	}
	defer comCall(adapter, 2)

	var outputs []MonitorInfo
	for i := 0; i < maxDXGIAdapterQuery; i++ {
		var output unsafe.Pointer
		// IDXGIAdapter::EnumOutputs is vtable index 7.
		hr = comCall(adapter, 7, uintptr(i), uintptr(unsafe.Pointer(&output)))
		if uint32(hr) == dxgiErrorNotFound || int32(hr) < 0 || output == nil {
			break
		}
		var desc dxgiOutputDesc
		// IDXGIOutput::GetDesc is vtable index 7.
		descHR := comCall(output, 7, uintptr(unsafe.Pointer(&desc)))
		comCall(output, 2)
		if int32(descHR) < 0 || desc.AttachedToDesktop == 0 {
			continue
		}
		w := int(desc.DesktopCoordinates.Right - desc.DesktopCoordinates.Left)
		h := int(desc.DesktopCoordinates.Bottom - desc.DesktopCoordinates.Top)
		if w <= 0 || h <= 0 {
			continue
		}
		outputs = append(outputs, MonitorInfo{
			DDAGrabIndex:   i,
			DeviceName:     utf16FixedToString(desc.DeviceName[:]),
			Left:           int(desc.DesktopCoordinates.Left),
			Top:            int(desc.DesktopCoordinates.Top),
			Width:          w,
			Height:         h,
			Primary:        desc.DesktopCoordinates.Left == 0 && desc.DesktopCoordinates.Top == 0,
			CaptureBackend: "dxgi",
		})
	}
	return outputs, true
}

func formatMonitorLabel(displayNum int, m MonitorInfo) string {
	if m.Primary {
		return fmt.Sprintf("Монитор %d (Основной) · %d×%d", displayNum, m.Width, m.Height)
	}
	return fmt.Sprintf("Монитор %d · %d×%d", displayNum, m.Width, m.Height)
}

// mergeDXGIAndWin32Monitors aligns Win32 virtual desktop bounds with primary-adapter DXGI output_idx.
// When dxgiOK is true, Win32 displays absent from adapter 0 are tagged with DDAGrabIndex = -1 ("gdi")
// so runCaptureSession falls back cleanly to gdigrab region capture instead of addressing the wrong output.
func mergeDXGIAndWin32Monitors(dxgiList []MonitorInfo, dxgiOK bool, win32List []MonitorInfo, fallbackW, fallbackH int) []MonitorInfo {
	dxgiByName := make(map[string]MonitorInfo, len(dxgiList))
	for _, d := range dxgiList {
		key := strings.ToUpper(strings.TrimSpace(d.DeviceName))
		if key != "" {
			dxgiByName[key] = d
		}
	}

	var merged []MonitorInfo
	if len(win32List) > 0 {
		merged = make([]MonitorInfo, 0, len(win32List))
		for _, w := range win32List {
			item := w
			key := strings.ToUpper(strings.TrimSpace(w.DeviceName))
			if d, ok := dxgiByName[key]; ok {
				item.DDAGrabIndex = d.DDAGrabIndex
				item.CaptureBackend = "dxgi"
			} else if dxgiOK {
				item.DDAGrabIndex = -1
				item.CaptureBackend = "gdi"
			} else {
				item.CaptureBackend = "dxgi"
			}
			merged = append(merged, item)
		}
	} else if len(dxgiList) > 0 {
		merged = make([]MonitorInfo, len(dxgiList))
		copy(merged, dxgiList)
	} else {
		if fallbackW <= 0 || fallbackH <= 0 {
			fallbackW, fallbackH = 1920, 1080
		}
		m := MonitorInfo{
			Index:          0,
			DDAGrabIndex:   0,
			DeviceName:     `\\.\DISPLAY1`,
			Left:           0,
			Top:            0,
			Width:          fallbackW,
			Height:         fallbackH,
			Primary:        true,
			CaptureBackend: "dxgi",
		}
		m.Label = formatMonitorLabel(1, m)
		return []MonitorInfo{m}
	}

	sort.SliceStable(merged, func(i, j int) bool {
		a, b := merged[i], merged[j]
		if a.Primary != b.Primary {
			return a.Primary
		}
		aDXGI := a.DDAGrabIndex >= 0
		bDXGI := b.DDAGrabIndex >= 0
		if aDXGI != bDXGI {
			return aDXGI
		}
		if aDXGI && a.DDAGrabIndex != b.DDAGrabIndex {
			return a.DDAGrabIndex < b.DDAGrabIndex
		}
		if a.Left != b.Left {
			return a.Left < b.Left
		}
		if a.Top != b.Top {
			return a.Top < b.Top
		}
		return a.DeviceName < b.DeviceName
	})

	for i := range merged {
		merged[i].Index = i
		if !dxgiOK && len(win32List) > 0 {
			merged[i].DDAGrabIndex = i
		}
		if merged[i].CaptureBackend == "" {
			if merged[i].DDAGrabIndex >= 0 {
				merged[i].CaptureBackend = "dxgi"
			} else {
				merged[i].CaptureBackend = "gdi"
			}
		}
		merged[i].Label = formatMonitorLabel(i+1, merged[i])
	}
	return merged
}

func cloneMonitors(list []MonitorInfo) []MonitorInfo {
	if len(list) == 0 {
		return nil
	}
	out := make([]MonitorInfo, len(list))
	copy(out, list)
	return out
}

func monitorsEqual(a, b []MonitorInfo) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func refreshActiveMonitorCacheLocked(list []MonitorInfo) {
	idx := int(activeMonitorIdx.Load())
	mon, _, _ := resolveMonitorInList(list, idx)
	cp := mon
	activeMonitorCache.Store(&cp)
}

// SetExternalMonitors stores the monitor inventory reported by the interactive desktop worker (Session 1).
func SetExternalMonitors(list []MonitorInfo) {
	monitorStateMu.Lock()
	if len(list) == 0 {
		externalMonitors = nil
		hasExternalMonitors = false
		monitorStateMu.Unlock()
		return
	}
	externalMonitors = cloneMonitors(list)
	hasExternalMonitors = true
	refreshActiveMonitorCacheLocked(externalMonitors)
	monitorStateMu.Unlock()
}

// ClearExternalMonitors clears worker-reported monitors when the IPC worker disconnects.
func ClearExternalMonitors() {
	monitorStateMu.Lock()
	externalMonitors = nil
	hasExternalMonitors = false
	monitorStateMu.Unlock()
}

// EnumerateMonitors returns the cached list of active displays, refreshing after monitorCacheTTL.
func EnumerateMonitors() []MonitorInfo {
	return getMonitors(false)
}

// RefreshMonitors bypasses the short display cache and re-queries DXGI and Win32 displays.
func RefreshMonitors() []MonitorInfo {
	return getMonitors(true)
}

func getMonitors(force bool) []MonitorInfo {
	monitorStateMu.RLock()
	if hasExternalMonitors {
		out := cloneMonitors(externalMonitors)
		monitorStateMu.RUnlock()
		return out
	}
	override := monitorEnumOverride
	if !force && override == nil && len(cachedMonitors) > 0 && time.Since(cachedMonitorsAt) < monitorCacheTTL {
		out := cloneMonitors(cachedMonitors)
		monitorStateMu.RUnlock()
		return out
	}
	monitorStateMu.RUnlock()

	var list []MonitorInfo
	if override != nil {
		list = cloneMonitors(override())
	} else {
		dxgiList, dxgiOK := enumeratePrimaryAdapterDXGIOutputs()
		win32List := enumerateWin32Monitors()
		pw, ph := getPrimaryScreenBounds()
		list = mergeDXGIAndWin32Monitors(dxgiList, dxgiOK, win32List, pw, ph)
	}

	monitorStateMu.Lock()
	if !hasExternalMonitors {
		cachedMonitors = cloneMonitors(list)
		cachedMonitorsAt = time.Now()
		refreshActiveMonitorCacheLocked(list)
	} else {
		list = cloneMonitors(externalMonitors)
	}
	monitorStateMu.Unlock()
	return list
}

func resolveMonitorInList(list []MonitorInfo, idx int) (mon MonitorInfo, resolvedIdx int, fellBack bool) {
	if len(list) == 0 {
		pw, ph := getPrimaryScreenBounds()
		return MonitorInfo{
			Index:          0,
			DDAGrabIndex:   0,
			DeviceName:     `\\.\DISPLAY1`,
			Label:          formatMonitorLabel(1, MonitorInfo{Width: pw, Height: ph, Primary: true}),
			Width:          pw,
			Height:         ph,
			Primary:        true,
			CaptureBackend: "dxgi",
		}, 0, idx != 0
	}
	for i, m := range list {
		if m.Index == idx {
			return m, m.Index, false
		}
		if i == idx && m.Index == 0 && i > 0 {
			return m, i, false
		}
	}
	for _, m := range list {
		if m.Primary {
			return m, m.Index, true
		}
	}
	return list[0], list[0].Index, true
}

// ResolveActiveMonitor returns the display corresponding to idx, or falls back to the primary display
// if idx is no longer attached (e.g. after monitor hot-unplug).
func ResolveActiveMonitor(idx int, forceRefresh bool) (MonitorInfo, []MonitorInfo, bool) {
	list := getMonitors(forceRefresh)
	mon, _, fellBack := resolveMonitorInList(list, idx)
	return mon, list, fellBack
}

func setActiveMonitorState(mon MonitorInfo) {
	activeMonitorIdx.Store(int32(mon.Index))
	cp := mon
	activeMonitorCache.Store(&cp)
}

func getActiveMonitorFast() MonitorInfo {
	if p := activeMonitorCache.Load(); p != nil && p.Width > 0 && p.Height > 0 {
		return *p
	}
	mon, _, _ := ResolveActiveMonitor(int(activeMonitorIdx.Load()), false)
	cp := mon
	activeMonitorCache.Store(&cp)
	return mon
}

// buildGDICaptureInputArgs constructs ffmpeg gdigrab input arguments scoped to the target monitor rectangle.
func buildGDICaptureInputArgs(mon MonitorInfo, targetFPS int, drawMouse bool) []string {
	mouseVal := "0"
	if drawMouse {
		mouseVal = "1"
	}
	args := []string{
		"-hide_banner",
		"-loglevel", "warning",
		"-progress", "pipe:2",
		"-fflags", "nobuffer",
		"-flags", "low_delay",
		"-max_delay", "0",
		"-thread_queue_size", "2",
		"-probesize", "4096",
		"-f", "gdigrab",
		"-framerate", fmt.Sprintf("%d", targetFPS),
		"-draw_mouse", mouseVal,
	}
	if mon.Width > 0 && mon.Height > 0 {
		args = append(args,
			"-offset_x", fmt.Sprintf("%d", mon.Left),
			"-offset_y", fmt.Sprintf("%d", mon.Top),
			"-video_size", fmt.Sprintf("%dx%d", mon.Width, mon.Height),
		)
	}
	return append(args, "-i", "desktop")
}
