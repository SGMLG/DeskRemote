//go:build windows

package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

var (
	dwmapi = syscall.NewLazyDLL("dwmapi.dll")

	procOpenDesktopW               = user32.NewProc("OpenDesktopW")
	procCloseDesktop               = user32.NewProc("CloseDesktop")
	procSetThreadDesktop           = user32.NewProc("SetThreadDesktop")
	procEnumDesktopWindows         = user32.NewProc("EnumDesktopWindows")
	procGetWindowTextW             = user32.NewProc("GetWindowTextW")
	procGetWindowTextLengthW       = user32.NewProc("GetWindowTextLengthW")
	procIsWindowVisible            = user32.NewProc("IsWindowVisible")
	procIsIconic                   = user32.NewProc("IsIconic")
	procGetWindowLongW             = user32.NewProc("GetWindowLongW")
	procGetWindowRect              = user32.NewProc("GetWindowRect")
	procGetWindowPlacement         = user32.NewProc("GetWindowPlacement")
	procPrintWindow                = user32.NewProc("PrintWindow")
	procBringWindowToTop           = user32.NewProc("BringWindowToTop")
	procDestroyIcon                = user32.NewProc("DestroyIcon")
	procDrawIconEx                 = user32.NewProc("DrawIconEx")
	procGetDC                      = user32.NewProc("GetDC")
	procReleaseDC                  = user32.NewProc("ReleaseDC")

	procDwmGetWindowAttribute      = dwmapi.NewProc("DwmGetWindowAttribute")

	procOpenProcess                = kernel32.NewProc("OpenProcess")
	procCloseHandle                = kernel32.NewProc("CloseHandle")
	procQueryFullProcessImageNameW = kernel32.NewProc("QueryFullProcessImageNameW")

	procSHGetFileInfoW             = shell32.NewProc("SHGetFileInfoW")
	procExtractIconExW             = shell32.NewProc("ExtractIconExW")

	procCreateCompatibleDC         = gdi32.NewProc("CreateCompatibleDC")
	procDeleteDC                   = gdi32.NewProc("DeleteDC")
	procCreateCompatibleBitmap     = gdi32.NewProc("CreateCompatibleBitmap")
	procCreateDIBSection           = gdi32.NewProc("CreateDIBSection")
	procSelectObject               = gdi32.NewProc("SelectObject")
	procDeleteObject               = gdi32.NewProc("DeleteObject")
	procBitBlt                     = gdi32.NewProc("BitBlt")
	procGetDIBits                  = gdi32.NewProc("GetDIBits")
)

const (
	GWL_EXSTYLE          = ^uintptr(19) // -20 in two's complement
	WS_EX_TOOLWINDOW     = 0x00000080
	WS_EX_APPWINDOW      = 0x00040000
	DWMWA_CLOAKED        = 14
	SW_RESTORE           = 9
	SW_SHOW              = 5
	SW_MINIMIZE          = 6
	SW_MAXIMIZE          = 3
	WM_CLOSE             = 0x0010
	SHGFI_ICON           = 0x000000100
	SHGFI_LARGEICON      = 0x000000000
	SHGFI_SMALLICON      = 0x000000001
	DI_NORMAL            = 0x0003
	PW_RENDERFULLCONTENT = 2
	BI_RGB               = 0
	DIB_RGB_COLORS       = 0
)

type RECT struct {
	Left, Top, Right, Bottom int32
}

type WINDOWPLACEMENT struct {
	Length           uint32
	Flags            uint32
	ShowCmd          uint32
	PtMinPosition    POINT
	PtMaxPosition    POINT
	RcNormalPosition RECT
}

type BITMAPINFOHEADER struct {
	BiSize          uint32
	BiWidth         int32
	BiHeight        int32
	BiPlanes        uint16
	BiBitCount      uint16
	BiCompression   uint32
	BiSizeImage     uint32
	BiXPelsPerMeter int32
	BiYPelsPerMeter int32
	BiClrUsed       uint32
	BiClrImportant  uint32
}

type BITMAPINFO struct {
	BmiHeader BITMAPINFOHEADER
	BmiColors [1]uint32
}

type SHFILEINFOW struct {
	HIcon         uintptr
	IIcon         int32
	DwAttributes  uint32
	SzDisplayName [260]uint16
	SzTypeName    [80]uint16
}

// WindowInfo holds client-facing metadata for an active desktop window.
type WindowInfo struct {
	HWND     uint64 `json:"hwnd"`
	Title    string `json:"title"`
	Process  string `json:"process"`
	Icon     string `json:"icon,omitempty"`     // Base64 PNG data URL
	IsIconic bool   `json:"is_iconic"`          // Minimized
	Width    int    `json:"width"`
	Height   int    `json:"height"`
}

// openUserDesktop attaches the current thread to the interactive "Default" desktop.
// Returns desktop handle and cleanup function.
func openUserDesktop() (uintptr, func()) {
	defaultDeskName, _ := syscall.UTF16PtrFromString("Default")
	// DESKTOP_READOBJECTS (0x0001) | DESKTOP_ENUMERATE (0x0100) | DESKTOP_WRITEOBJECTS (0x0080)
	hDesk, _, _ := procOpenDesktopW.Call(uintptr(unsafe.Pointer(defaultDeskName)), 0, 0, 0x01FF)
	if hDesk != 0 {
		procSetThreadDesktop.Call(hDesk)
		return hDesk, func() {
			procCloseDesktop.Call(hDesk)
		}
	}
	return 0, func() {}
}

// GetProcessExePath gets full executable path for a given PID.
func GetProcessExePath(pid uint32) string {
	if pid == 0 {
		return ""
	}
	// PROCESS_QUERY_LIMITED_INFORMATION = 0x1000
	hProc, _, _ := procOpenProcess.Call(0x1000, 0, uintptr(pid))
	if hProc == 0 {
		return ""
	}
	defer procCloseHandle.Call(hProc)

	buf := make([]uint16, 1024)
	size := uint32(len(buf))
	ret, _, _ := procQueryFullProcessImageNameW.Call(hProc, 0, uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&size)))
	if ret != 0 && size > 0 {
		return syscall.UTF16ToString(buf[:size])
	}
	return ""
}

var (
	globalIconCache   = make(map[string]string)
	globalIconCacheMu sync.RWMutex

	thumbnailSem     = make(chan struct{}, 4) // max 4 concurrent PrintWindow calls (TASK-127)
	thumbnailCache   = make(map[string]thumbCacheEntry)
	thumbnailCacheMu sync.RWMutex
)

type thumbCacheEntry struct {
	data      []byte
	timestamp time.Time
}

// ExtractAppIconAsPNG extracts the application icon from exePath and returns it as a data:image/png;base64 URL.
// Cached persistently in globalIconCache to prevent redundant GDI descriptor allocations (TASK-128).
func ExtractAppIconAsPNG(exePath string) string {
	if exePath == "" {
		return ""
	}

	globalIconCacheMu.RLock()
	if cached, ok := globalIconCache[exePath]; ok {
		globalIconCacheMu.RUnlock()
		return cached
	}
	globalIconCacheMu.RUnlock()

	pathPtr, err := syscall.UTF16PtrFromString(exePath)
	if err != nil {
		globalIconCacheMu.Lock()
		globalIconCache[exePath] = ""
		globalIconCacheMu.Unlock()
		return ""
	}

	var shfi SHFILEINFOW
	shfiSize := uint32(unsafe.Sizeof(shfi))
	r, _, _ := procSHGetFileInfoW.Call(
		uintptr(unsafe.Pointer(pathPtr)),
		0,
		uintptr(unsafe.Pointer(&shfi)),
		uintptr(shfiSize),
		uintptr(SHGFI_ICON|SHGFI_LARGEICON),
	)

	hIcon := shfi.HIcon
	if r == 0 || hIcon == 0 {
		// Fallback to ExtractIconExW: pass 0 for phiconSmall to avoid creating and leaking hSmall HICON handle
		var hLarge uintptr
		procExtractIconExW.Call(uintptr(unsafe.Pointer(pathPtr)), 0, uintptr(unsafe.Pointer(&hLarge)), 0, 1)
		if hLarge != 0 {
			hIcon = hLarge
		}
	}

	if hIcon == 0 {
		globalIconCacheMu.Lock()
		globalIconCache[exePath] = ""
		globalIconCacheMu.Unlock()
		return ""
	}
	defer procDestroyIcon.Call(hIcon)

	// Render HICON to a 32x32 32-bit BGRA DIBSection
	const iconSize = 32
	hdcScreen, _, _ := procGetDC.Call(0)
	if hdcScreen == 0 {
		return ""
	}
	defer procReleaseDC.Call(0, hdcScreen)

	hdcMem, _, _ := procCreateCompatibleDC.Call(hdcScreen)
	if hdcMem == 0 {
		return ""
	}
	defer procDeleteDC.Call(hdcMem)

	var bi BITMAPINFO
	bi.BmiHeader.BiSize = uint32(unsafe.Sizeof(bi.BmiHeader))
	bi.BmiHeader.BiWidth = iconSize
	bi.BmiHeader.BiHeight = -iconSize // top-down
	bi.BmiHeader.BiPlanes = 1
	bi.BmiHeader.BiBitCount = 32
	bi.BmiHeader.BiCompression = BI_RGB

	var pBits unsafe.Pointer
	hBmp, _, _ := procCreateDIBSection.Call(hdcMem, uintptr(unsafe.Pointer(&bi)), DIB_RGB_COLORS, uintptr(unsafe.Pointer(&pBits)), 0, 0)
	if hBmp == 0 || pBits == nil {
		return ""
	}
	defer procDeleteObject.Call(hBmp)

	hOldBmp, _, _ := procSelectObject.Call(hdcMem, hBmp)
	defer procSelectObject.Call(hdcMem, hOldBmp)

	// Draw the icon onto memory DC
	procDrawIconEx.Call(hdcMem, 0, 0, hIcon, iconSize, iconSize, 0, 0, DI_NORMAL)

	// Convert BGRA pixel buffer into Go image.RGBA
	srcBytes := unsafe.Slice((*byte)(pBits), iconSize*iconSize*4)
	img := image.NewRGBA(image.Rect(0, 0, iconSize, iconSize))

	hasVisiblePixels := false
	for i := 0; i < iconSize*iconSize; i++ {
		b := srcBytes[i*4+0]
		g := srcBytes[i*4+1]
		r := srcBytes[i*4+2]
		a := srcBytes[i*4+3]
		if a > 0 {
			hasVisiblePixels = true
		}
		img.Pix[i*4+0] = r
		img.Pix[i*4+1] = g
		img.Pix[i*4+2] = b
		img.Pix[i*4+3] = a
	}

	// If alpha was completely 0 (some legacy icons do not fill alpha channel), make all non-black pixels fully opaque
	if !hasVisiblePixels {
		for i := 0; i < iconSize*iconSize; i++ {
			r := img.Pix[i*4+0]
			g := img.Pix[i*4+1]
			b := img.Pix[i*4+2]
			if r > 0 || g > 0 || b > 0 {
				img.Pix[i*4+3] = 255
			}
		}
	}

	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return ""
	}
	dataURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString(buf.Bytes())
	globalIconCacheMu.Lock()
	globalIconCache[exePath] = dataURL
	globalIconCacheMu.Unlock()
	return dataURL
}

var (
	enumWindowsCb     uintptr
	enumWindowsCbOnce sync.Once
	enumWindowsMu     sync.Mutex
	enumWindowsTarget *[]WindowInfo
	enumWindowsCache  map[string]string
)

func enumWindowsProc(hwnd uintptr, lparam uintptr) uintptr {
	vis, _, _ := procIsWindowVisible.Call(hwnd)
	if vis == 0 {
		return 1 // continue
	}

	lenRet, _, _ := procGetWindowTextLengthW.Call(hwnd)
	if lenRet == 0 {
		return 1
	}

	// Check extended styles
	exStyle, _, _ := procGetWindowLongW.Call(hwnd, GWL_EXSTYLE)
	if (exStyle&WS_EX_TOOLWINDOW) != 0 && (exStyle&WS_EX_APPWINDOW) == 0 {
		return 1
	}

	// Filter cloaked windows (hidden UWP or background virtual desktop apps)
	if procDwmGetWindowAttribute.Find() == nil {
		var cloaked uint32
		procDwmGetWindowAttribute.Call(hwnd, DWMWA_CLOAKED, uintptr(unsafe.Pointer(&cloaked)), 4)
		if cloaked != 0 {
			return 1
		}
	}

	// Get title
	buf := make([]uint16, lenRet+1)
	procGetWindowTextW.Call(hwnd, uintptr(unsafe.Pointer(&buf[0])), uintptr(lenRet+1))
	title := strings.TrimSpace(syscall.UTF16ToString(buf))
	if title == "" || title == "Program Manager" || title == "Windows Input Experience" {
		return 1
	}

	// Check iconic / minimized state and dimensions
	isIconicRet, _, _ := procIsIconic.Call(hwnd)
	isIconic := isIconicRet != 0

	var w, h int
	if isIconic {
		var wp WINDOWPLACEMENT
		wp.Length = uint32(unsafe.Sizeof(wp))
		procGetWindowPlacement.Call(hwnd, uintptr(unsafe.Pointer(&wp)))
		w = int(wp.RcNormalPosition.Right - wp.RcNormalPosition.Left)
		h = int(wp.RcNormalPosition.Bottom - wp.RcNormalPosition.Top)
	} else {
		var rect RECT
		procGetWindowRect.Call(hwnd, uintptr(unsafe.Pointer(&rect)))
		w = int(rect.Right - rect.Left)
		h = int(rect.Bottom - rect.Top)
	}

	if w <= 0 || h <= 0 {
		return 1
	}

	// Process info
	var pid uint32
	procGetWindowThreadProcessId.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
	exePath := GetProcessExePath(pid)
	procName := ""
	if exePath != "" {
		procName = filepath.Base(exePath)
	}

	// Icon
	iconDataURL := ""
	if exePath != "" {
		if cached, ok := enumWindowsCache[exePath]; ok {
			iconDataURL = cached
		} else {
			iconDataURL = ExtractAppIconAsPNG(exePath)
			if enumWindowsCache != nil {
				enumWindowsCache[exePath] = iconDataURL
			}
		}
	}

	if enumWindowsTarget != nil {
		*enumWindowsTarget = append(*enumWindowsTarget, WindowInfo{
			HWND:     uint64(hwnd),
			Title:    title,
			Process:  procName,
			Icon:     iconDataURL,
			IsIconic: isIconic,
			Width:    w,
			Height:   h,
		})
	}

	return 1
}

// ListActiveWindows returns all top-level interactive application windows.
func ListActiveWindows() []WindowInfo {
	_, cleanup := openUserDesktop()
	defer cleanup()

	enumWindowsCbOnce.Do(func() {
		enumWindowsCb = syscall.NewCallback(enumWindowsProc)
	})

	enumWindowsMu.Lock()
	defer enumWindowsMu.Unlock()

	var result []WindowInfo
	enumWindowsTarget = &result
	enumWindowsCache = make(map[string]string)
	defer func() {
		enumWindowsTarget = nil
		enumWindowsCache = nil
	}()

	defaultDeskName, _ := syscall.UTF16PtrFromString("Default")
	hDesk, _, _ := procOpenDesktopW.Call(uintptr(unsafe.Pointer(defaultDeskName)), 0, 0, 0x01FF)
	if hDesk != 0 {
		procEnumDesktopWindows.Call(hDesk, enumWindowsCb, 0)
		procCloseDesktop.Call(hDesk)
	} else {
		procEnumDesktopWindows.Call(0, enumWindowsCb, 0)
	}

	return result
}

// CaptureWindowThumbnail captures a window image via PrintWindow and returns JPEG bytes resized to target width.
// Uses thumbnailCache to prevent redundant GDI render passes and thumbnailSem to serialize worker concurrency.
func CaptureWindowThumbnail(hwnd uintptr, targetWidth int) ([]byte, error) {
	if targetWidth <= 0 {
		targetWidth = 360
	}
	cacheKey := fmt.Sprintf("%d_%d", hwnd, targetWidth)
	thumbnailCacheMu.RLock()
	if entry, ok := thumbnailCache[cacheKey]; ok && time.Since(entry.timestamp) < 1500*time.Millisecond {
		thumbnailCacheMu.RUnlock()
		return entry.data, nil
	}
	thumbnailCacheMu.RUnlock()

	// Limit concurrent PrintWindow / GDI captures to protect desktop heap and prevent descriptor exhaustion (TASK-127)
	thumbnailSem <- struct{}{}
	defer func() { <-thumbnailSem }()

	// Double-check cache after acquiring semaphore
	thumbnailCacheMu.RLock()
	if entry, ok := thumbnailCache[cacheKey]; ok && time.Since(entry.timestamp) < 1500*time.Millisecond {
		thumbnailCacheMu.RUnlock()
		return entry.data, nil
	}
	thumbnailCacheMu.RUnlock()

	_, cleanup := openUserDesktop()
	defer cleanup()

	isIconicRet, _, _ := procIsIconic.Call(hwnd)
	isIconic := isIconicRet != 0

	var w, h int
	if isIconic {
		var wp WINDOWPLACEMENT
		wp.Length = uint32(unsafe.Sizeof(wp))
		procGetWindowPlacement.Call(hwnd, uintptr(unsafe.Pointer(&wp)))
		w = int(wp.RcNormalPosition.Right - wp.RcNormalPosition.Left)
		h = int(wp.RcNormalPosition.Bottom - wp.RcNormalPosition.Top)
	} else {
		var rect RECT
		procGetWindowRect.Call(hwnd, uintptr(unsafe.Pointer(&rect)))
		w = int(rect.Right - rect.Left)
		h = int(rect.Bottom - rect.Top)
	}

	if w <= 0 || h <= 0 {
		return nil, fmt.Errorf("invalid window dimensions: %dx%d", w, h)
	}

	// Limit maximum capture dimension for efficiency
	if w > 3840 {
		w = 3840
	}
	if h > 2160 {
		h = 2160
	}

	hdcScreen, _, _ := procGetDC.Call(0)
	if hdcScreen == 0 {
		return nil, fmt.Errorf("failed to get screen DC")
	}
	defer procReleaseDC.Call(0, hdcScreen)

	hdcMem, _, _ := procCreateCompatibleDC.Call(hdcScreen)
	if hdcMem == 0 {
		return nil, fmt.Errorf("failed to create memory DC")
	}
	defer procDeleteDC.Call(hdcMem)

	var bi BITMAPINFO
	bi.BmiHeader.BiSize = uint32(unsafe.Sizeof(bi.BmiHeader))
	bi.BmiHeader.BiWidth = int32(w)
	bi.BmiHeader.BiHeight = -int32(h) // top-down
	bi.BmiHeader.BiPlanes = 1
	bi.BmiHeader.BiBitCount = 32
	bi.BmiHeader.BiCompression = BI_RGB

	var pBits unsafe.Pointer
	hBmp, _, _ := procCreateDIBSection.Call(hdcMem, uintptr(unsafe.Pointer(&bi)), DIB_RGB_COLORS, uintptr(unsafe.Pointer(&pBits)), 0, 0)
	if hBmp == 0 || pBits == nil {
		return nil, fmt.Errorf("failed to create DIB section")
	}
	defer procDeleteObject.Call(hBmp)

	hOldBmp, _, _ := procSelectObject.Call(hdcMem, hBmp)
	defer procSelectObject.Call(hdcMem, hOldBmp)

	// Call PrintWindow
	pwRet, _, _ := procPrintWindow.Call(hwnd, hdcMem, PW_RENDERFULLCONTENT)
	printed := pwRet != 0

	// If PrintWindow failed and window is not iconic, fallback to BitBlt from screen
	if !printed && !isIconic {
		var rect RECT
		procGetWindowRect.Call(hwnd, uintptr(unsafe.Pointer(&rect)))
		procBitBlt.Call(hdcMem, 0, 0, uintptr(w), uintptr(h), hdcScreen, uintptr(rect.Left), uintptr(rect.Top), 0x00CC0020 /* SRCCOPY */)
	}

	// Convert BGRA pixel buffer into RGBA
	srcPix := unsafe.Slice((*byte)(pBits), w*h*4)

	// Target downscaled thumbnail dimensions
	if targetWidth <= 0 {
		targetWidth = 360
	}
	if targetWidth > w {
		targetWidth = w
	}
	targetHeight := int(float64(targetWidth) * float64(h) / float64(w))
	if targetHeight <= 0 {
		targetHeight = 1
	}

	thumbImg := image.NewRGBA(image.Rect(0, 0, targetWidth, targetHeight))

	// Fast box downsample to thumbnail with precomputed horizontal coordinate lookup table
	xScale := float64(w) / float64(targetWidth)
	yScale := float64(h) / float64(targetHeight)

	xTable := make([]int, targetWidth)
	for tx := 0; tx < targetWidth; tx++ {
		sx := int(float64(tx) * xScale)
		if sx >= w {
			sx = w - 1
		}
		xTable[tx] = sx * 4
	}

	for ty := 0; ty < targetHeight; ty++ {
		sy := int(float64(ty) * yScale)
		if sy >= h {
			sy = h - 1
		}
		rowOffset := sy * w * 4
		targetRowOffset := ty * targetWidth * 4

		for tx := 0; tx < targetWidth; tx++ {
			srcIdx := rowOffset + xTable[tx]
			dstIdx := targetRowOffset + tx*4

			// BGRA -> RGBA
			thumbImg.Pix[dstIdx+0] = srcPix[srcIdx+2] // R
			thumbImg.Pix[dstIdx+1] = srcPix[srcIdx+1] // G
			thumbImg.Pix[dstIdx+2] = srcPix[srcIdx+0] // B
			thumbImg.Pix[dstIdx+3] = 255              // Opaque
		}
	}

	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, thumbImg, &jpeg.Options{Quality: 75}); err != nil {
		return nil, err
	}
	resultBytes := buf.Bytes()

	thumbnailCacheMu.Lock()
	if len(thumbnailCache) > 100 {
		now := time.Now()
		for k, v := range thumbnailCache {
			if now.Sub(v.timestamp) > 5*time.Second {
				delete(thumbnailCache, k)
			}
		}
		if len(thumbnailCache) > 150 {
			thumbnailCache = make(map[string]thumbCacheEntry)
		}
	}
	thumbnailCache[cacheKey] = thumbCacheEntry{
		data:      resultBytes,
		timestamp: time.Now(),
	}
	thumbnailCacheMu.Unlock()

	return resultBytes, nil
}

// CaptureWindowThumbnailsParallel captures thumbnails for multiple windows concurrently using the worker pool (TASK-127).
func CaptureWindowThumbnailsParallel(hwnds []uintptr, targetWidth int) map[uintptr][]byte {
	results := make(map[uintptr][]byte)
	var mu sync.Mutex
	var wg sync.WaitGroup

	for _, hwnd := range hwnds {
		wg.Add(1)
		go func(h uintptr) {
			defer wg.Done()
			if data, err := CaptureWindowThumbnail(h, targetWidth); err == nil && len(data) > 0 {
				mu.Lock()
				results[h] = data
				mu.Unlock()
			}
		}(hwnd)
	}
	wg.Wait()
	return results
}

// ActivateWindow restores, focuses and brings window to top with focus stealing bypass.
func ActivateWindow(hwnd uintptr) {
	_, cleanup := openUserDesktop()
	defer cleanup()

	isIconicRet, _, _ := procIsIconic.Call(hwnd)
	if isIconicRet != 0 {
		procShowWindow.Call(hwnd, uintptr(SW_RESTORE))
	} else {
		procShowWindow.Call(hwnd, uintptr(SW_SHOW))
	}

	fgHwnd, _, _ := procGetForegroundWindow.Call()
	var fgPid uint32
	fgTid, _, _ := procGetWindowThreadProcessId.Call(fgHwnd, uintptr(unsafe.Pointer(&fgPid)))
	curTid, _, _ := procGetCurrentThreadId.Call()

	if fgTid != 0 && fgTid != curTid {
		procAttachThreadInput.Call(curTid, fgTid, 1)
	}

	procBringWindowToTop.Call(hwnd)
	procSetForegroundWindow.Call(hwnd)

	if fgTid != 0 && fgTid != curTid {
		procAttachThreadInput.Call(curTid, fgTid, 0)
	}
}

// CloseWindow sends WM_CLOSE to gracefully close the target window.
func CloseWindow(hwnd uintptr) {
	procPostMessageW.Call(hwnd, uintptr(WM_CLOSE), 0, 0)
}

// MinimizeWindow minimizes the target window.
func MinimizeWindow(hwnd uintptr) {
	procShowWindow.Call(hwnd, uintptr(SW_MINIMIZE))
}

// HTTP API Handlers

// handleWindowsListAPI returns JSON list of active windows.
func handleWindowsListAPI(w http.ResponseWriter, r *http.Request, cfg Config) {
	if !checkPINAuth(r, cfg.PIN) {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	windows := ListActiveWindows()
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	_ = json.NewEncoder(w).Encode(windows)
}

// handleWindowThumbnailAPI captures and returns a window thumbnail JPEG.
func handleWindowThumbnailAPI(w http.ResponseWriter, r *http.Request, cfg Config) {
	if !checkPINAuth(r, cfg.PIN) {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	hwndStr := r.URL.Query().Get("hwnd")
	hwndVal, err := strconv.ParseUint(hwndStr, 10, 64)
	if err != nil || hwndVal == 0 {
		http.Error(w, "Invalid hwnd", http.StatusBadRequest)
		return
	}

	widthStr := r.URL.Query().Get("w")
	targetWidth := 360
	if widthStr != "" {
		if val, err := strconv.Atoi(widthStr); err == nil && val > 50 && val <= 1920 {
			targetWidth = val
		}
	}

	thumbBytes, err := CaptureWindowThumbnail(uintptr(hwndVal), targetWidth)
	if err != nil {
		// Fallback: return 404
		w.Header().Set("Content-Type", "image/jpeg")
		w.WriteHeader(http.StatusNotFound)
		return
	}

	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "private, max-age=2")
	w.Header().Set("Content-Length", strconv.Itoa(len(thumbBytes)))
	_, _ = w.Write(thumbBytes)
}

// handleWindowActionAPI performs actions like activate, close, or minimize.
func handleWindowActionAPI(w http.ResponseWriter, r *http.Request, cfg Config) {
	if !checkPINAuth(r, cfg.PIN) {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		Action string `json:"action"` // "activate", "close", "minimize"
		HWND   uint64 `json:"hwnd"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.HWND == 0 {
		http.Error(w, "Invalid request payload", http.StatusBadRequest)
		return
	}

	hwnd := uintptr(req.HWND)
	switch strings.ToLower(req.Action) {
	case "activate", "focus":
		ActivateWindow(hwnd)
	case "close":
		CloseWindow(hwnd)
	case "minimize":
		MinimizeWindow(hwnd)
	default:
		http.Error(w, "Unknown action", http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"success": true,
		"action":  req.Action,
		"hwnd":    req.HWND,
	})
}
