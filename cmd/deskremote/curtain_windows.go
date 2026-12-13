//go:build windows

package main

import (
	"flag"
	"fmt"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	gdi32                        = syscall.NewLazyDLL("gdi32.dll")
	procGetStockObject           = gdi32.NewProc("GetStockObject")
	procBlockInput               = user32.NewProc("BlockInput")
	procSendMessageW             = user32.NewProc("SendMessageW")
	procSendNotifyMessageW       = user32.NewProc("SendNotifyMessageW")
	procSetWindowDisplayAffinity = user32.NewProc("SetWindowDisplayAffinity")
	procDestroyWindow            = user32.NewProc("DestroyWindow")
	procShowWindow               = user32.NewProc("ShowWindow")
	procUpdateWindow             = user32.NewProc("UpdateWindow")
	procSetLayeredWindowAttributes = user32.NewProc("SetLayeredWindowAttributes")
	procSetWindowsHookExW        = user32.NewProc("SetWindowsHookExW")
	procUnhookWindowsHookEx      = user32.NewProc("UnhookWindowsHookEx")
	procCallNextHookEx           = user32.NewProc("CallNextHookEx")
	procPostThreadMessageW       = user32.NewProc("PostThreadMessageW")
	procPeekMessageW             = user32.NewProc("PeekMessageW")
)

const (
	hwndBroadcast         = uintptr(0xffff)
	wmSysCommand          = 0x0112
	scMonitorPower        = 0xF170
	monitorPowerOff       = uintptr(2)
	monitorPowerOn        = ^uintptr(0) // -1 in Win32
	wdaExcludeFromCapture = 0x00000011  // WDA_EXCLUDEFROMCAPTURE (Win10 2004+)
	smXVirtualScreen      = 76
	smYVirtualScreen      = 77
	smCxVirtualScreen     = 78
	smCyVirtualScreen     = 79
	wsExTopmost           = 0x00000008
	wsExTransparent       = 0x00000020
	wsExToolWindow        = 0x00000080
	wsExLayered           = 0x00080000
	wsExNoActivate        = 0x08000000
	wsPopup               = 0x80000000
	swShow                = 5
	swShowNoActivate      = 4
	lwaAlpha              = 0x00000002
	wmDestroy             = 0x0002
	wmClose               = 0x0010
	wmNCHitTest           = 0x0084
	htTransparent         = ^uintptr(0) // -1 in Win32
	blackBrush            = 4           // BLACK_BRUSH stock object in Win32 GDI

	whKeyboardLL        = 13
	whMouseLL           = 14
	llkhfInjected       = 0x00000001
	llmhfInjected       = 0x00000001
	wmQuit        = 0x0012
	wmNull        = 0x0000
	pmNoRemove    = 0x0000
)

type kbdLLHookStruct struct {
	vkCode      uint32
	scanCode    uint32
	flags       uint32
	time        uint32
	dwExtraInfo uintptr
}

type msLLHookStruct struct {
	pt          struct{ x, y int32 }
	mouseData   uint32
	flags       uint32
	time        uint32
	dwExtraInfo uintptr
}

var (
	inputHookOnce            sync.Once
	kbdHookCb                uintptr
	mouseHookCb              uintptr
	inputHookThreadRunning   bool
	inputHookThreadDone      chan struct{}
	inputHookThreadTID       uint32
	inputHookKbdHandle       uintptr
	inputHookMouseHandle     uintptr
	atomicCurtainInputActive atomic.Bool
)

func initInputHookCallbacks() {
	inputHookOnce.Do(func() {
		kbdHookCb = syscall.NewCallback(lowLevelKeyboardProc)
		mouseHookCb = syscall.NewCallback(lowLevelMouseProc)
	})
}

func lowLevelKeyboardProc(nCode int32, wParam uintptr, lParam *kbdLLHookStruct) uintptr {
	if nCode < 0 {
		r, _, _ := procCallNextHookEx.Call(0, uintptr(nCode), wParam, uintptr(unsafe.Pointer(lParam)))
		return r
	}

	if !atomicCurtainInputActive.Load() {
		r, _, _ := procCallNextHookEx.Call(0, uintptr(nCode), wParam, uintptr(unsafe.Pointer(lParam)))
		return r
	}

	if lParam != nil {
		// Injected by DeskRemote (SendInput) or software -> allow it
		if (lParam.flags&llkhfInjected) != 0 || lParam.dwExtraInfo == deskRemoteExtraInfo {
			r, _, _ := procCallNextHookEx.Call(0, uintptr(nCode), wParam, uintptr(unsafe.Pointer(lParam)))
			return r
		}
	}

	// Physical hardware keystroke -> swallow it
	return 1
}

func lowLevelMouseProc(nCode int32, wParam uintptr, lParam *msLLHookStruct) uintptr {
	if nCode < 0 {
		r, _, _ := procCallNextHookEx.Call(0, uintptr(nCode), wParam, uintptr(unsafe.Pointer(lParam)))
		return r
	}

	if !atomicCurtainInputActive.Load() {
		r, _, _ := procCallNextHookEx.Call(0, uintptr(nCode), wParam, uintptr(unsafe.Pointer(lParam)))
		return r
	}

	if lParam != nil {
		// Injected by DeskRemote (SendInput) or software -> allow it
		if (lParam.flags&llmhfInjected) != 0 || lParam.dwExtraInfo == deskRemoteExtraInfo {
			r, _, _ := procCallNextHookEx.Call(0, uintptr(nCode), wParam, uintptr(unsafe.Pointer(lParam)))
			return r
		}
	}

	// Physical hardware mouse event -> swallow it
	return 1
}

var (
	curtainMu            sync.Mutex
	curtainScreenActive  bool
	curtainInputActive   bool
	curtainHWND          uintptr
	curtainOverlayDone   chan struct{}
	curtainClassMu       sync.Once
	curtainFailsafeMu    sync.Mutex
	curtainFailsafeTimer *time.Timer

	curtainStateCallbackMu sync.RWMutex
	curtainStateCallback   func(screenActive, inputActive bool)

	curtainHardwareMockMu      sync.Mutex
	curtainHardwareMockEnabled bool
)

// SetCurtainHardwareMock allows unit tests to explicitly mock or unmock physical hardware calls.
func SetCurtainHardwareMock(mock bool) {
	curtainHardwareMockMu.Lock()
	curtainHardwareMockEnabled = mock
	curtainHardwareMockMu.Unlock()
}

func isCurtainHardwareMocked() bool {
	curtainHardwareMockMu.Lock()
	if curtainHardwareMockEnabled {
		curtainHardwareMockMu.Unlock()
		return true
	}
	curtainHardwareMockMu.Unlock()

	// Automatically guard physical hardware if running inside go test runner or deskremote.test
	for _, arg := range os.Args {
		if strings.HasPrefix(arg, "-test.") {
			return true
		}
	}
	if strings.Contains(strings.ToLower(os.Args[0]), ".test") {
		return true
	}
	return flag.Lookup("test.v") != nil
}

const DefaultCurtainFailsafeDelay = 7 * time.Second

// SetCurtainStateCallback registers a listener for curtain state changes (e.g. to synchronize with worker over IPC).
func SetCurtainStateCallback(cb func(screenActive, inputActive bool)) {
	curtainStateCallbackMu.Lock()
	curtainStateCallback = cb
	curtainStateCallbackMu.Unlock()
}

func notifyCurtainStateChanged(screen, input bool) {
	curtainStateCallbackMu.RLock()
	cb := curtainStateCallback
	curtainStateCallbackMu.RUnlock()
	if cb != nil {
		cb(screen, input)
	}
}

func curtainWndProc(hwnd uintptr, msg uint32, wParam, lParam uintptr) uintptr {
	switch msg {
	case wmNCHitTest:
		// Return HTTRANSPARENT (-1) so mouse clicks and cursor hit-tests pass through
		// to the underlying windows and desktop applications seamlessly.
		return htTransparent
	case wmClose:
		procDestroyWindow.Call(hwnd)
		return 0
	case wmDestroy:
		procPostQuitMessage.Call(0)
		return 0
	}
	r, _, _ := procDefWindowProcW.Call(hwnd, uintptr(msg), wParam, lParam)
	return r
}

func registerCurtainWindowClass() {
	className, _ := windows.UTF16PtrFromString("DeskRemoteCurtainOverlay")
	wndProcCallback := syscall.NewCallback(curtainWndProc)

	var hbrBackground uintptr
	if procGetStockObject != nil {
		hbr, _, _ := procGetStockObject.Call(blackBrush)
		hbrBackground = hbr
	}
	if hbrBackground == 0 {
		hbrBackground = 6
	}

	wc := WNDCLASSEXW{
		CbSize:        uint32(unsafe.Sizeof(WNDCLASSEXW{})),
		Style:         0,
		LpfnWndProc:   wndProcCallback,
		HInstance:     0,
		HbrBackground: hbrBackground,
		LpszClassName: className,
	}
	_, _, _ = procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))
}

// wakePhysicalMonitors reliably powers physical monitors back on in Windows 10/11.
// Modern GPU drivers often ignore SC_MONITORPOWER -1 unless synthetic input events are sent.
func wakePhysicalMonitors() {
	if isCurtainHardwareMocked() {
		return
	}
	// 1. Asynchronous Win32 WM_SYSCOMMAND SC_MONITORPOWER -1 (non-blocking for broadcast)
	_, _, _ = procSendNotifyMessageW.Call(hwndBroadcast, wmSysCommand, scMonitorPower, monitorPowerOn)

	// 2. Synthesize mouse movement: Windows 10/11 display driver wakes DP/HDMI monitors on hardware input
	procMouseEvent.Call(0x0001 /* MOUSEEVENTF_MOVE */, 1, 1, 0, 0)
	time.Sleep(15 * time.Millisecond)
	procMouseEvent.Call(0x0001 /* MOUSEEVENTF_MOVE */, ^uintptr(0), ^uintptr(0), 0, 0) // -1, -1

	// 3. Synthesize Shift key press and release
	procKeybdEvent.Call(0x10 /* VK_SHIFT */, 0, 0, 0)
	time.Sleep(15 * time.Millisecond)
	procKeybdEvent.Call(0x10 /* VK_SHIFT */, 0, 2 /* KEYEVENTF_KEYUP */, 0)
}

func setScreenCurtainLocked(enabled bool) {
	if enabled == curtainScreenActive {
		return
	}

	if enabled {
		logToFile("[Curtain] Активация шторки физического экрана (Curtain Screen)...")

		// 1. Request physical monitor backlight power save (non-blocking notification to prevent deadlock)
		if !isCurtainHardwareMocked() {
			_, _, _ = procSendNotifyMessageW.Call(hwndBroadcast, wmSysCommand, scMonitorPower, monitorPowerOff)
		} else {
			logToFile("[Curtain] Тестовый режим: отключение подсветки физического монитора пропущено для безопасности")
		}

		// 2. Create fullscreen black overlay window on virtual desktop with dedicated message pump
		ready := make(chan uintptr, 1)
		done := make(chan struct{})
		curtainOverlayDone = done

		go func() {
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			defer close(done)

			curtainClassMu.Do(registerCurtainWindowClass)
			className, _ := windows.UTF16PtrFromString("DeskRemoteCurtainOverlay")
			windowTitle, _ := windows.UTF16PtrFromString("DeskRemote Privacy Screen")

			vx, _, _ := procGetSystemMetrics.Call(smXVirtualScreen)
			vy, _, _ := procGetSystemMetrics.Call(smYVirtualScreen)
			vw, _, _ := procGetSystemMetrics.Call(smCxVirtualScreen)
			vh, _, _ := procGetSystemMetrics.Call(smCyVirtualScreen)

			x := int32(vx)
			y := int32(vy)
			w := int32(vw)
			h := int32(vh)
			if w <= 0 || h <= 0 {
				x = 0
				y = 0
				w = 1920
				h = 1080
			}

			// In test mode, create the overlay off-screen so tests verify window lifecycle/styles
			// without covering the developer's physical monitor.
			if isCurtainHardwareMocked() {
				x = -32000
				y = -32000
				w = 100
				h = 100
			}

			hwnd, _, _ := procCreateWindowExW.Call(
				wsExTopmost|wsExToolWindow|wsExTransparent|wsExLayered|wsExNoActivate,
				uintptr(unsafe.Pointer(className)),
				uintptr(unsafe.Pointer(windowTitle)),
				wsPopup,
				uintptr(x), uintptr(y), uintptr(w), uintptr(h),
				0, 0, 0, 0,
			)
			if hwnd == 0 {
				ready <- 0
				return
			}

			// Exclude the black overlay from DXGI Desktop Duplication capture
			retAff, _, affErr := procSetWindowDisplayAffinity.Call(hwnd, wdaExcludeFromCapture)
			if retAff == 0 {
				logToFile(fmt.Sprintf("[Curtain] Предупреждение SetWindowDisplayAffinity: %v", affErr))
			} else {
				logToFile("[Curtain] WDA_EXCLUDEFROMCAPTURE успешно применен к окну шторки")
			}

			// Configure layered window attributes: fully opaque black visual curtain (alpha=255)
			// with WS_EX_LAYERED | WS_EX_TRANSPARENT enabling 100% mouse click-through
			if procSetLayeredWindowAttributes != nil && procSetLayeredWindowAttributes.Find() == nil {
				retLwa, _, lwaErr := procSetLayeredWindowAttributes.Call(hwnd, 0, 255, lwaAlpha)
				if retLwa == 0 {
					logToFile(fmt.Sprintf("[Curtain] Предупреждение SetLayeredWindowAttributes: %v", lwaErr))
				} else {
					logToFile("[Curtain] SetLayeredWindowAttributes успешно применен к окну шторки (alpha=255, click-through)")
				}
			}

			_, _, _ = procShowWindow.Call(hwnd, swShowNoActivate)
			_, _, _ = procUpdateWindow.Call(hwnd)

			ready <- hwnd

			// Win32 message pump on the window owner thread
			var msg MSG
			for {
				r, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0)
				if int32(r) <= 0 {
					break
				}
				procTranslateMessage.Call(uintptr(unsafe.Pointer(&msg)))
				procDispatchMessageW.Call(uintptr(unsafe.Pointer(&msg)))
			}
		}()

		curtainHWND = <-ready
		if curtainHWND == 0 {
			logToFile("[Curtain] Ошибка: Не удалось создать окно шторки экрана")
			return
		}
		curtainScreenActive = true
		logToFile("[Curtain] Шторка экрана активирована: физический монитор скрыт, удаленный видеопоток продолжается")
	} else {
		logToFile("[Curtain] Отключение шторки экрана (пробуждение дисплеев)...")

		// 1. Destroy curtain overlay window on its owner thread via posted WM_CLOSE
		if curtainHWND != 0 {
			_, _, _ = procPostMessageW.Call(curtainHWND, wmClose, 0, 0)
			if curtainOverlayDone != nil {
				select {
				case <-curtainOverlayDone:
				case <-time.After(500 * time.Millisecond):
				}
				curtainOverlayDone = nil
			}
			curtainHWND = 0
		}

		// 2. Wake physical monitors & GPU display pipeline
		wakePhysicalMonitors()

		curtainScreenActive = false
		logToFile("[Curtain] Шторка экрана отключена: физические мониторы включены")
	}
}

func setInputBlockLocked(enabled bool) error {
	if enabled == curtainInputActive {
		return nil
	}

	if enabled {
		logToFile("[Curtain] Активация хуков блокировки физического ввода (мышь и клавиатура)...")
		if !inputHookThreadRunning {
			initInputHookCallbacks()
			ready := make(chan error, 1)
			inputHookThreadDone = make(chan struct{})
			inputHookThreadRunning = true

			go func() {
				runtime.LockOSThread()
				defer runtime.UnlockOSThread()
				defer close(inputHookThreadDone)

				tid, _, _ := procGetCurrentThreadId.Call()
				inputHookThreadTID = uint32(tid)

				var msg MSG
				procPeekMessageW.Call(uintptr(unsafe.Pointer(&msg)), 0, wmNull, wmNull, pmNoRemove)

				if !isCurtainHardwareMocked() {
					hKbd, _, kbdErr := procSetWindowsHookExW.Call(whKeyboardLL, kbdHookCb, 0, 0)
					if hKbd == 0 {
						ready <- fmt.Errorf("сбой SetWindowsHookEx(WH_KEYBOARD_LL): %v", kbdErr)
						return
					}
					hMouse, _, mouseErr := procSetWindowsHookExW.Call(whMouseLL, mouseHookCb, 0, 0)
					if hMouse == 0 {
						procUnhookWindowsHookEx.Call(hKbd)
						ready <- fmt.Errorf("сбой SetWindowsHookEx(WH_MOUSE_LL): %v", mouseErr)
						return
					}
					inputHookKbdHandle = hKbd
					inputHookMouseHandle = hMouse
					logToFile("[Curtain] Хуки WH_KEYBOARD_LL и WH_MOUSE_LL успешно зарегистрированы")
				} else {
					logToFile("[Curtain] Тестовый режим: установка хуков ввода пропущена")
				}

				ready <- nil

				for {
					r, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0)
					if int32(r) <= 0 || msg.Message == wmQuit {
						break
					}
					procTranslateMessage.Call(uintptr(unsafe.Pointer(&msg)))
					procDispatchMessageW.Call(uintptr(unsafe.Pointer(&msg)))
				}

				if inputHookKbdHandle != 0 {
					procUnhookWindowsHookEx.Call(inputHookKbdHandle)
					inputHookKbdHandle = 0
				}
				if inputHookMouseHandle != 0 {
					procUnhookWindowsHookEx.Call(inputHookMouseHandle)
					inputHookMouseHandle = 0
				}
				logToFile("[Curtain] Хуки ввода успешно сняты")
			}()

			if err := <-ready; err != nil {
				inputHookThreadRunning = false
				logToFile(fmt.Sprintf("[Curtain] Ошибка запуска перехвата ввода: %v", err))
				return err
			}
		}

		atomicCurtainInputActive.Store(true)
		curtainInputActive = true
		logToFile("[Curtain] Локальный физический ввод заблокирован (удаленный ввод активен)")
	} else {
		logToFile("[Curtain] Разблокировка локального физического ввода...")
		atomicCurtainInputActive.Store(false)
		curtainInputActive = false
		if inputHookThreadRunning {
			if inputHookThreadTID != 0 {
				procPostThreadMessageW.Call(uintptr(inputHookThreadTID), wmQuit, 0, 0)
			}
			if inputHookThreadDone != nil {
				select {
				case <-inputHookThreadDone:
				case <-time.After(500 * time.Millisecond):
				}
				inputHookThreadDone = nil
			}
			inputHookThreadRunning = false
			inputHookThreadTID = 0
		}
		logToFile("[Curtain] Локальный физический ввод разблокирован")
	}
	return nil
}

// SetScreenCurtain toggles physical monitor privacy overlay independently.
func SetScreenCurtain(enabled bool) error {
	curtainMu.Lock()
	changed := (enabled != curtainScreenActive)
	setScreenCurtainLocked(enabled)
	s, i := curtainScreenActive, curtainInputActive
	curtainMu.Unlock()
	if !s && !i {
		CancelCurtainFailsafe()
	}
	if changed {
		notifyCurtainStateChanged(s, i)
	}
	return nil
}

// SetInputBlock toggles physical keyboard & mouse blocking independently.
func SetInputBlock(enabled bool) error {
	curtainMu.Lock()
	changed := (enabled != curtainInputActive)
	err := setInputBlockLocked(enabled)
	s, i := curtainScreenActive, curtainInputActive
	curtainMu.Unlock()
	if !s && !i {
		CancelCurtainFailsafe()
	}
	if changed {
		notifyCurtainStateChanged(s, i)
	}
	return err
}

// SetCurtainState updates both screen curtain and input block states.
func SetCurtainState(screenEnabled, inputEnabled bool) error {
	curtainMu.Lock()
	changed := (screenEnabled != curtainScreenActive || inputEnabled != curtainInputActive)
	setScreenCurtainLocked(screenEnabled)
	err := setInputBlockLocked(inputEnabled)
	s, i := curtainScreenActive, curtainInputActive
	curtainMu.Unlock()
	if !s && !i {
		CancelCurtainFailsafe()
	}
	if changed {
		notifyCurtainStateChanged(s, i)
	}
	return err
}

// SetCurtainMode toggles physical monitor privacy and blocks local physical input together.
func SetCurtainMode(enabled bool) error {
	return SetCurtainState(enabled, enabled)
}

// GetCurtainState reports the current status of screen curtain and input block.
func GetCurtainState() (screenActive bool, inputActive bool) {
	curtainMu.Lock()
	defer curtainMu.Unlock()
	return curtainScreenActive, curtainInputActive
}

// IsScreenCurtainActive reports whether the physical screen curtain is engaged.
func IsScreenCurtainActive() bool {
	curtainMu.Lock()
	defer curtainMu.Unlock()
	return curtainScreenActive
}

// IsInputBlockActive reports whether local input blocking is engaged.
func IsInputBlockActive() bool {
	curtainMu.Lock()
	defer curtainMu.Unlock()
	return curtainInputActive
}

// IsCurtainModeActive reports whether either curtain component is engaged.
func IsCurtainModeActive() bool {
	curtainMu.Lock()
	defer curtainMu.Unlock()
	return curtainScreenActive || curtainInputActive
}

// ScheduleCurtainFailsafe schedules deactivation of all curtain protections after delay (default 7s).
// If isActiveSession returns false when the timer fires, ResetCurtainModeFailsafe is executed.
func ScheduleCurtainFailsafe(delay time.Duration, isActiveSession func() bool) {
	curtainFailsafeMu.Lock()
	defer curtainFailsafeMu.Unlock()

	if curtainFailsafeTimer != nil {
		curtainFailsafeTimer.Stop()
	}
	if !IsCurtainModeActive() {
		return
	}
	if delay <= 0 {
		delay = DefaultCurtainFailsafeDelay
	}
	curtainFailsafeTimer = time.AfterFunc(delay, func() {
		curtainFailsafeMu.Lock()
		curtainFailsafeTimer = nil
		curtainFailsafeMu.Unlock()

		if isActiveSession == nil || !isActiveSession() {
			logToFile(fmt.Sprintf("[Curtain] Failsafe: нет активных клиентов более %v. Снятие режима скрытности...", delay))
			ResetCurtainModeFailsafe()
		}
	})
}

// CancelCurtainFailsafe cancels any pending curtain failsafe timer.
func CancelCurtainFailsafe() {
	curtainFailsafeMu.Lock()
	defer curtainFailsafeMu.Unlock()
	if curtainFailsafeTimer != nil {
		curtainFailsafeTimer.Stop()
		curtainFailsafeTimer = nil
	}
}

// IsCurtainFailsafeScheduled reports whether a failsafe timer is currently running.
func IsCurtainFailsafeScheduled() bool {
	curtainFailsafeMu.Lock()
	defer curtainFailsafeMu.Unlock()
	return curtainFailsafeTimer != nil
}

// ResetCurtainModeFailsafe ensures that if connection drops or server terminates, curtain mode is safely deactivated.
func ResetCurtainModeFailsafe() {
	CancelCurtainFailsafe()
	_ = SetCurtainState(false, false)
}
