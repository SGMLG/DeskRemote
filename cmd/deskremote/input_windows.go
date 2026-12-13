//go:build windows

package main

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	user32                       = syscall.NewLazyDLL("user32.dll")
	procSetCursorPos             = user32.NewProc("SetCursorPos")
	procMouseEvent               = user32.NewProc("mouse_event")
	procKeybdEvent               = user32.NewProc("keybd_event")
	procGetSystemMetrics         = user32.NewProc("GetSystemMetrics")
	procLockWorkStation          = user32.NewProc("LockWorkStation")
	procSendInput                = user32.NewProc("SendInput")
	procSetProcessDPIAware       = user32.NewProc("SetProcessDPIAware")
	procMapVirtualKeyW           = user32.NewProc("MapVirtualKeyW")
	procGetForegroundWindow      = user32.NewProc("GetForegroundWindow")
	procGetWindowThreadProcessId = user32.NewProc("GetWindowThreadProcessId")
	procGetKeyboardLayout        = user32.NewProc("GetKeyboardLayout")
	procPostMessageW             = user32.NewProc("PostMessageW")
	procLoadKeyboardLayoutW      = user32.NewProc("LoadKeyboardLayoutW")
	procActivateKeyboardLayout   = user32.NewProc("ActivateKeyboardLayout")
	procAttachThreadInput        = user32.NewProc("AttachThreadInput")
	procGetCurrentThreadId       = kernel32.NewProc("GetCurrentThreadId")
	procShellExecuteExW          = shell32.NewProc("ShellExecuteExW")
)

const (
	SM_CXSCREEN        = 0
	SM_CYSCREEN        = 1
	SM_XVIRTUALSCREEN  = 76
	SM_YVIRTUALSCREEN  = 77
	SM_CXVIRTUALSCREEN = 78
	SM_CYVIRTUALSCREEN = 79

	deskRemoteExtraInfo = uintptr(0x4445534B) // 'DESK' signature to bypass low-level curtain input hooks

	MOUSEEVENTF_MOVE        = 0x0001
	MOUSEEVENTF_LEFTDOWN    = 0x0002
	MOUSEEVENTF_LEFTUP      = 0x0004
	MOUSEEVENTF_RIGHTDOWN   = 0x0008
	MOUSEEVENTF_RIGHTUP     = 0x0010
	MOUSEEVENTF_MIDDLEDOWN  = 0x0020
	MOUSEEVENTF_MIDDLEUP    = 0x0040
	MOUSEEVENTF_WHEEL       = 0x0800
	MOUSEEVENTF_VIRTUALDESK = 0x4000
	MOUSEEVENTF_ABSOLUTE    = 0x8000

	INPUT_MOUSE    = 0
	INPUT_KEYBOARD = 1

	KEYEVENTF_EXTENDEDKEY = 0x0001
	KEYEVENTF_KEYUP       = 0x0002
	KEYEVENTF_UNICODE     = 0x0004
	KEYEVENTF_SCANCODE    = 0x0008

	WM_INPUTLANGCHANGEREQUEST = 0x0050
	INPUTLANGCHANGE_FORWARD   = 0x0002
	KLF_ACTIVATE              = 0x00000001
	KLF_REORDER               = 0x00000008

	MAPVK_VK_TO_VSC         = 0
	SEE_MASK_NOCLOSEPROCESS = 0x00000040
)

type SHELLEXECUTEINFO struct {
	CbSize       uint32
	FMask        uint32
	Hwnd         uintptr
	LpVerb       *uint16
	LpFile       *uint16
	LpParameters *uint16
	LpDirectory  *uint16
	NShow        int32
	_            uint32 // 64-bit alignment padding
	HInstApp     uintptr
	LpIDList     uintptr
	LpClass      *uint16
	HkeyClass    uintptr
	DwHotKey     uint32
	_            uint32 // 64-bit alignment padding
	HIcon        uintptr
	HProcess     uintptr
}

type MOUSEINPUT struct {
	Dx          int32
	Dy          int32
	MouseData   uint32
	DwFlags     uint32
	Time        uint32
	_           uint32 // Padding for 64-bit alignment of DwExtraInfo
	DwExtraInfo uintptr
}

type MOUSE_INPUT struct {
	Type uint32
	_    uint32 // Padding for 64-bit union alignment
	Mi   MOUSEINPUT
}

type KEYBDINPUT struct {
	WVk         uint16
	WScan       uint16
	DwFlags     uint32
	Time        uint32
	DwExtraInfo uintptr
}

type INPUT struct {
	Type uint32
	_    uint32 // Padding for 64-bit union alignment
	Ki   KEYBDINPUT
	_    [8]byte // Union padding to match MOUSEINPUT size (40 bytes total on x64)
}

type InputMessage struct {
	Type      string  `json:"t"`
	X         float64 `json:"x,omitempty"`
	Y         float64 `json:"y,omitempty"`
	DX        float64 `json:"dx,omitempty"`
	DY        float64 `json:"dy,omitempty"`
	Button    int     `json:"b,omitempty"`
	Wheel     int     `json:"wheel,omitempty"` // Renamed from "dy" to avoid JSON unmarshal conflict!
	Key       string  `json:"key,omitempty"`
	Code      string  `json:"code,omitempty"`
	Str       string  `json:"str,omitempty"`
	Lang      string  `json:"lang,omitempty"`
	Res       string  `json:"res,omitempty"`
	FPS       int     `json:"fps,omitempty"`
	Width     int     `json:"w_px,omitempty"`
	Height    int     `json:"h_px,omitempty"`
	Preset    string  `json:"preset,omitempty"`
	Tier      string  `json:"tier,omitempty"`
	Mode      string  `json:"mode,omitempty"`
	DrawMouse *bool   `json:"draw_mouse,omitempty"`
	StaticVFR *bool   `json:"static_vfr,omitempty"`
	Monitor   *int    `json:"monitor,omitempty"`
	Curtain   *bool   `json:"curtain,omitempty"`
	Enabled   *bool   `json:"enabled,omitempty"`
	Screen    *bool   `json:"screen,omitempty"`
	Input     *bool   `json:"input,omitempty"`
	Error     string  `json:"error,omitempty"`
	HasCoords bool    `json:"has_coords,omitempty"`
	IsBinary  bool    `json:"is_binary,omitempty"`
}

func (m *InputMessage) UnmarshalJSON(data []byte) error {
	type Alias InputMessage
	aux := struct {
		*Alias
		AltType *string  `json:"type"`
		RawX    *float64 `json:"x"`
		RawY    *float64 `json:"y"`
	}{
		Alias: (*Alias)(m),
	}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	if m.Type == "" && aux.AltType != nil {
		m.Type = *aux.AltType
	}
	if aux.RawX != nil || aux.RawY != nil {
		m.HasCoords = true
		if aux.RawX != nil {
			m.X = *aux.RawX
		}
		if aux.RawY != nil {
			m.Y = *aux.RawY
		}
	}
	return nil
}

var keyMap = map[string]uintptr{
	// Row 1
	"Escape":    0x1B,
	"Backquote": 0xC0, "`": 0xC0, "~": 0xC0,
	"Digit1": 0x31, "1": 0x31,
	"Digit2": 0x32, "2": 0x32,
	"Digit3": 0x33, "3": 0x33,
	"Digit4": 0x34, "4": 0x34,
	"Digit5": 0x35, "5": 0x35,
	"Digit6": 0x36, "6": 0x36,
	"Digit7": 0x37, "7": 0x37,
	"Digit8": 0x38, "8": 0x38,
	"Digit9": 0x39, "9": 0x39,
	"Digit0": 0x30, "0": 0x30,
	"Minus": 0xBD, "-": 0xBD,
	"Equal": 0xBB, "=": 0xBB,
	"Backspace": 0x08,

	// Row 2
	"Tab":  0x09,
	"KeyQ": 0x51, "q": 0x51, "Q": 0x51,
	"KeyW": 0x57, "w": 0x57, "W": 0x57,
	"KeyE": 0x45, "e": 0x45, "E": 0x45,
	"KeyR": 0x52, "r": 0x52, "R": 0x52,
	"KeyT": 0x54, "t": 0x54, "T": 0x54,
	"KeyY": 0x59, "y": 0x59, "Y": 0x59,
	"KeyU": 0x55, "u": 0x55, "U": 0x55,
	"KeyI": 0x49, "i": 0x49, "I": 0x49,
	"KeyO": 0x4F, "o": 0x4F, "O": 0x4F,
	"KeyP": 0x50, "p": 0x50, "P": 0x50,
	"BracketLeft": 0xDB, "[": 0xDB,
	"BracketRight": 0xDD, "]": 0xDD,
	"Backslash": 0xDC, "\\": 0xDC,

	// Row 3
	"CapsLock": 0x14,
	"KeyA":     0x41, "a": 0x41, "A": 0x41,
	"KeyS": 0x53, "s": 0x53, "S": 0x53,
	"KeyD": 0x44, "d": 0x44, "D": 0x44,
	"KeyF": 0x46, "f": 0x46, "F": 0x46,
	"KeyG": 0x47, "g": 0x47, "G": 0x47,
	"KeyH": 0x48, "h": 0x48, "H": 0x48,
	"KeyJ": 0x4A, "j": 0x4A, "J": 0x4A,
	"KeyK": 0x4B, "k": 0x4B, "K": 0x4B,
	"KeyL": 0x4C, "l": 0x4C, "L": 0x4C,
	"Semicolon": 0xBA, ";": 0xBA,
	"Quote": 0xDE, "'": 0xDE,
	"Enter": 0x0D,

	// Row 4
	"ShiftLeft":  0x10,
	"ShiftRight": 0x10,
	"Shift":      0x10,
	"KeyZ":       0x5A, "z": 0x5A, "Z": 0x5A,
	"KeyX": 0x58, "x": 0x58, "X": 0x58,
	"KeyC": 0x43, "c": 0x43, "C": 0x43,
	"KeyV": 0x56, "v": 0x56, "V": 0x56,
	"KeyB": 0x42, "b": 0x42, "B": 0x42,
	"KeyN": 0x4E, "n": 0x4E, "N": 0x4E,
	"KeyM": 0x4D, "m": 0x4D, "M": 0x4D,
	"Comma": 0xBC, ",": 0xBC,
	"Period": 0xBE, ".": 0xBE,
	"Slash": 0xBF, "/": 0xBF,

	// Bottom row & Nav
	"ControlLeft":  0x11,
	"ControlRight": 0xA3,
	"Control":      0x11,
	"AltLeft":      0x12,
	"AltRight":     0xA5,
	"Alt":          0x12,
	"MetaLeft":     0x5B,
	"MetaRight":    0x5C,
	"Meta":         0x5B,
	"Space":        0x20, " ": 0x20,
	"ContextMenu": 0x5D,
	"ArrowLeft":   0x25,
	"ArrowUp":     0x26,
	"ArrowRight":  0x27,
	"ArrowDown":   0x28,
	"Delete":      0x2E,
	"Insert":      0x2D,
	"Home":        0x24,
	"End":         0x23,
	"PageUp":      0x21,
	"PageDown":    0x22,
	"PrintScreen": 0x2C,
	"ScrollLock":  0x91,
	"Pause":       0x13,

	// Function Keys
	"F1": 0x70, "F2": 0x71, "F3": 0x72, "F4": 0x73,
	"F5": 0x74, "F6": 0x75, "F7": 0x76, "F8": 0x77,
	"F9": 0x78, "F10": 0x79, "F11": 0x7A, "F12": 0x7B,

	// Numpad Keys
	"NumLock":        0x90,
	"Numpad0":        0x60,
	"Numpad1":        0x61,
	"Numpad2":        0x62,
	"Numpad3":        0x63,
	"Numpad4":        0x64,
	"Numpad5":        0x65,
	"Numpad6":        0x66,
	"Numpad7":        0x67,
	"Numpad8":        0x68,
	"Numpad9":        0x69,
	"NumpadMultiply": 0x6A,
	"NumpadAdd":      0x6B,
	"NumpadSubtract": 0x6D,
	"NumpadDecimal":  0x6E,
	"NumpadDivide":   0x6F,
	"NumpadEnter":    0x0D,
}

var ruKeyMap = map[rune]uintptr{
	'й': 0x51, 'Й': 0x51,
	'ц': 0x57, 'Ц': 0x57,
	'у': 0x45, 'У': 0x45,
	'к': 0x52, 'К': 0x52,
	'е': 0x54, 'Е': 0x54,
	'н': 0x59, 'Н': 0x59,
	'г': 0x55, 'Г': 0x55,
	'ш': 0x49, 'Ш': 0x49,
	'щ': 0x4F, 'Щ': 0x4F,
	'з': 0x50, 'З': 0x50,
	'х': 0xDB, 'Х': 0xDB,
	'ъ': 0xDD, 'Ъ': 0xDD,
	'ф': 0x41, 'Ф': 0x41,
	'ы': 0x53, 'Ы': 0x53,
	'в': 0x44, 'В': 0x44,
	'а': 0x46, 'А': 0x46,
	'п': 0x47, 'П': 0x47,
	'р': 0x48, 'Р': 0x48,
	'о': 0x4A, 'О': 0x4A,
	'л': 0x4B, 'Л': 0x4B,
	'д': 0x4C, 'Д': 0x4C,
	'ж': 0xBA, 'Ж': 0xBA,
	'э': 0xDE, 'Э': 0xDE,
	'я': 0x5A, 'Я': 0x5A,
	'ч': 0x58, 'Ч': 0x58,
	'с': 0x43, 'С': 0x43,
	'м': 0x56, 'М': 0x56,
	'и': 0x42, 'И': 0x42,
	'т': 0x4E, 'Т': 0x4E,
	'ь': 0x4D, 'Ь': 0x4D,
	'б': 0xBC, 'Б': 0xBC,
	'ю': 0xBE, 'Ю': 0xBE,
	'ё': 0xC0, 'Ё': 0xC0,
}

func getVK(key, code string) uintptr {
	if vk, ok := keyMap[code]; ok {
		return vk
	}
	if vk, ok := keyMap[key]; ok {
		return vk
	}
	if len(key) > 0 {
		r := []rune(key)[0]
		if vk, ok := ruKeyMap[r]; ok {
			return vk
		}
	}
	if strings.HasPrefix(code, "Key") && len(code) == 4 {
		ch := code[3]
		if ch >= 'A' && ch <= 'Z' {
			return uintptr(ch)
		}
	}
	if strings.HasPrefix(code, "Digit") && len(code) == 6 {
		ch := code[5]
		if ch >= '0' && ch <= '9' {
			return uintptr(ch)
		}
	}
	return 0
}

// sendUnicodeString injects characters directly using WinAPI SendInput with KEYEVENTF_UNICODE.
// This preserves the host clipboard and works regardless of active input layout or languages.
func sendUnicodeString(text string) {
	utf16Chars := utf16.Encode([]rune(text))
	for _, ch := range utf16Chars {
		var inputs [2]INPUT
		// Key down
		inputs[0].Type = INPUT_KEYBOARD
		inputs[0].Ki.WScan = ch
		inputs[0].Ki.DwFlags = KEYEVENTF_UNICODE
		inputs[0].Ki.DwExtraInfo = deskRemoteExtraInfo

		// Key up
		inputs[1].Type = INPUT_KEYBOARD
		inputs[1].Ki.WScan = ch
		inputs[1].Ki.DwFlags = KEYEVENTF_UNICODE | KEYEVENTF_KEYUP
		inputs[1].Ki.DwExtraInfo = deskRemoteExtraInfo

		ret, _, _ := procSendInput.Call(2, uintptr(unsafe.Pointer(&inputs[0])), uintptr(unsafe.Sizeof(inputs[0])))
		if ret == 0 {
			procKeybdEvent.Call(0, uintptr(ch), KEYEVENTF_UNICODE, 0)
			procKeybdEvent.Call(0, uintptr(ch), KEYEVENTF_UNICODE|KEYEVENTF_KEYUP, 0)
		}
	}
}

var activeKeys sync.Map

// ReleaseAllKeys iterates over the active keys map, sends a keyup event for each, and clears the map.
func ReleaseAllKeys() {
	activeKeys.Range(func(key, value interface{}) bool {
		vk := key.(uintptr)
		sendKeyEvent(vk, true)
		return true
	})
}

type screenBoundsData struct {
	vx, vy, vw, vh int
	pw, ph         int
	expiresAt      int64 // UnixNano
}

var currentScreenBounds atomic.Pointer[screenBoundsData]

func refreshScreenBounds() *screenBoundsData {
	vx, _, _ := procGetSystemMetrics.Call(uintptr(SM_XVIRTUALSCREEN))
	vy, _, _ := procGetSystemMetrics.Call(uintptr(SM_YVIRTUALSCREEN))
	vw, _, _ := procGetSystemMetrics.Call(uintptr(SM_CXVIRTUALSCREEN))
	vh, _, _ := procGetSystemMetrics.Call(uintptr(SM_CYVIRTUALSCREEN))
	w1, _, _ := procGetSystemMetrics.Call(uintptr(SM_CXSCREEN))
	h1, _, _ := procGetSystemMetrics.Call(uintptr(SM_CYSCREEN))

	pw := int(int32(w1))
	ph := int(int32(h1))
	if pw <= 0 || ph <= 0 {
		pw, ph = 1920, 1080
	}

	// Sign-extend 32-bit Win32 GetSystemMetrics results so monitors positioned left or above primary stay negative on amd64.
	ivx := int(int32(vx))
	ivy := int(int32(vy))
	ivw := int(int32(vw))
	ivh := int(int32(vh))
	if ivw <= 0 || ivh <= 0 {
		ivx, ivy = 0, 0
		ivw, ivh = pw, ph
	}

	data := &screenBoundsData{
		vx:        ivx,
		vy:        ivy,
		vw:        ivw,
		vh:        ivh,
		pw:        pw,
		ph:        ph,
		expiresAt: time.Now().Add(1 * time.Second).UnixNano(),
	}
	currentScreenBounds.Store(data)
	return data
}

func getScreenBounds() *screenBoundsData {
	b := currentScreenBounds.Load()
	if b == nil || time.Now().UnixNano() > b.expiresAt {
		return refreshScreenBounds()
	}
	return b
}

func getVirtualScreenBounds() (x, y, w, h int) {
	b := getScreenBounds()
	return b.vx, b.vy, b.vw, b.vh
}

func getPrimaryScreenBounds() (w, h int) {
	b := getScreenBounds()
	return b.pw, b.ph
}

func isExtendedKey(vk uintptr) bool {
	switch vk {
	case 0x21, 0x22, 0x23, 0x24, 0x25, 0x26, 0x27, 0x28, // PageUp, PageDown, End, Home, Left, Up, Right, Down
		0x2C, 0x2D, 0x2E, // PrintScreen, Insert, Delete
		0x5B, 0x5C, 0x5D, // LWin, RWin, Apps/ContextMenu
		0x6F, 0x90, // NumpadDivide, NumLock
		0xA3, 0xA5: // RControl, RMenu/RAlt
		return true
	default:
		return false
	}
}

// sendKeyEvent sends a keyboard key event using WinAPI SendInput with accurate scan codes.
func sendKeyEvent(vk uintptr, isKeyUp bool) {
	if vk == 0 {
		return
	}

	var scanCode uintptr
	if isKeyUp {
		if stored, ok := activeKeys.Load(vk); ok {
			scanCode = stored.(uintptr)
		} else {
			scanCode, _, _ = procMapVirtualKeyW.Call(vk, uintptr(MAPVK_VK_TO_VSC))
		}
		activeKeys.Delete(vk)
	} else {
		scanCode, _, _ = procMapVirtualKeyW.Call(vk, uintptr(MAPVK_VK_TO_VSC))
		activeKeys.Store(vk, scanCode)
	}

	var inp INPUT
	inp.Type = INPUT_KEYBOARD

	var flags uint32
	if scanCode != 0 {
		inp.Ki.WScan = uint16(scanCode)
		inp.Ki.WVk = 0
		flags |= KEYEVENTF_SCANCODE
	} else {
		inp.Ki.WVk = uint16(vk)
	}

	if isKeyUp {
		flags |= KEYEVENTF_KEYUP
	}
	if isExtendedKey(vk) {
		flags |= KEYEVENTF_EXTENDEDKEY
	}
	inp.Ki.DwFlags = flags
	inp.Ki.DwExtraInfo = deskRemoteExtraInfo

	ret, _, _ := procSendInput.Call(1, uintptr(unsafe.Pointer(&inp)), uintptr(unsafe.Sizeof(inp)))
	if ret == 0 {
		var legacyFlags uintptr
		if isKeyUp {
			legacyFlags |= KEYEVENTF_KEYUP
		}
		if isExtendedKey(vk) {
			legacyFlags |= KEYEVENTF_EXTENDEDKEY
		}
		procKeybdEvent.Call(vk, scanCode, legacyFlags, 0)
	}
}

// simulateKeyCombo simulates pressing and releasing a sequence of virtual keys using SendInput.
// A brief delay between press and release ensures Windows Shell hotkeys (like Win+Space)
// are reliably processed by the Windows input subsystem and Text Services Framework.
func simulateKeyCombo(vks []uint16) {
	if len(vks) == 0 {
		return
	}
	downInputs := make([]INPUT, len(vks))
	for i, vk := range vks {
		scanCode, _, _ := procMapVirtualKeyW.Call(uintptr(vk), uintptr(MAPVK_VK_TO_VSC))
		downInputs[i].Type = INPUT_KEYBOARD
		downInputs[i].Ki.WVk = vk
		downInputs[i].Ki.WScan = uint16(scanCode)
		downInputs[i].Ki.DwExtraInfo = deskRemoteExtraInfo
		if isExtendedKey(uintptr(vk)) {
			downInputs[i].Ki.DwFlags |= KEYEVENTF_EXTENDEDKEY
		}
	}
	procSendInput.Call(uintptr(len(downInputs)), uintptr(unsafe.Pointer(&downInputs[0])), uintptr(unsafe.Sizeof(downInputs[0])))

	time.Sleep(15 * time.Millisecond)

	upInputs := make([]INPUT, len(vks))
	for i := range vks {
		idx := len(vks) - 1 - i
		vk := vks[idx]
		scanCode, _, _ := procMapVirtualKeyW.Call(uintptr(vk), uintptr(MAPVK_VK_TO_VSC))
		upInputs[i].Type = INPUT_KEYBOARD
		upInputs[i].Ki.WVk = vk
		upInputs[i].Ki.WScan = uint16(scanCode)
		upInputs[i].Ki.DwFlags = KEYEVENTF_KEYUP
		upInputs[i].Ki.DwExtraInfo = deskRemoteExtraInfo
		if isExtendedKey(uintptr(vk)) {
			upInputs[i].Ki.DwFlags |= KEYEVENTF_EXTENDEDKEY
		}
	}
	procSendInput.Call(uintptr(len(upInputs)), uintptr(unsafe.Pointer(&upInputs[0])), uintptr(unsafe.Sizeof(upInputs[0])))
}

// getCurrentHostLayout returns the active language ID (e.g. 0x0409 for English, 0x0419 for Russian),
// the foreground window handle, and the foreground thread ID.
func getCurrentHostLayout() (langID uint16, hwnd uintptr, tid uint32) {
	hwnd, _, _ = procGetForegroundWindow.Call()
	if hwnd != 0 {
		var pid uint32
		t, _, _ := procGetWindowThreadProcessId.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
		tid = uint32(t)
	}
	hkl, _, _ := procGetKeyboardLayout.Call(uintptr(tid))
	if hkl == 0 {
		hkl, _, _ = procGetKeyboardLayout.Call(0)
	}
	langID = uint16(hkl & 0xFFFF)
	return
}

// getHostLayoutCode returns "en" or "ru" according to the host's active keyboard layout.
func getHostLayoutCode() string {
	langID, _, _ := getCurrentHostLayout()
	if (langID & 0xFF) == 0x09 {
		return "en"
	}
	return "ru"
}

// switchHostLayout switches the Windows active keyboard layout.
// Supports "en" (English 00000409), "ru" (Russian 00000419), or "toggle" (Win+Space).
// Returns the resulting layout code ("en" or "ru").
func switchHostLayout(lang string) string {
	targetLang := strings.ToLower(strings.TrimSpace(lang))
	curLangID, hwnd, tid := getCurrentHostLayout()
	isCurrentEN := (curLangID & 0xFF) == 0x09
	isCurrentRU := (curLangID & 0xFF) == 0x19

	var targetKLID string
	needSwitch := false

	switch targetLang {
	case "en", "eng", "english":
		targetKLID = "00000409"
		if !isCurrentEN {
			needSwitch = true
		}
	case "ru", "rus", "russian":
		targetKLID = "00000419"
		if !isCurrentRU {
			needSwitch = true
		}
	default: // "toggle" or empty
		needSwitch = true
		if isCurrentEN {
			targetKLID = "00000419"
		} else {
			targetKLID = "00000409"
		}
	}

	var hkl uintptr
	if targetKLID != "" {
		strPtr, _ := syscall.UTF16PtrFromString(targetKLID)
		hkl, _, _ = procLoadKeyboardLayoutW.Call(uintptr(unsafe.Pointer(strPtr)), uintptr(KLF_ACTIVATE|KLF_REORDER))
	}

	if hwnd != 0 && hkl != 0 {
		procPostMessageW.Call(hwnd, uintptr(WM_INPUTLANGCHANGEREQUEST), 0, hkl)
		curThreadID, _, _ := procGetCurrentThreadId.Call()
		if tid != 0 && tid != uint32(curThreadID) {
			procAttachThreadInput.Call(curThreadID, uintptr(tid), 1)
			procActivateKeyboardLayout.Call(hkl, uintptr(KLF_ACTIVATE|KLF_REORDER))
			procAttachThreadInput.Call(curThreadID, uintptr(tid), 0)
		}
	}

	if needSwitch {
		// Simulate Win+Space for universal Windows Shell switching across modern apps (UWP, Chromium, Terminal)
		for attempt := 0; attempt < 3; attempt++ {
			simulateKeyCombo([]uint16{0x5B, 0x20}) // Win + Space
			time.Sleep(30 * time.Millisecond)
			newLangID, _, _ := getCurrentHostLayout()
			if targetKLID == "00000409" && (newLangID&0xFF) == 0x09 {
				break
			}
			if targetKLID == "00000419" && (newLangID&0xFF) == 0x19 {
				break
			}
			if targetLang == "toggle" || targetLang == "" {
				break
			}
		}
	}

	finalCode := getHostLayoutCode()
	logToFile(fmt.Sprintf("[Input] Раскладка хоста: %s (запрошено: %s)", finalCode, lang))
	return finalCode
}

// sendMouseInput injects a mouse event via WinAPI SendInput with fallback to mouse_event.
// This works reliably across standard Win32 desktop apps and modern WinUI 3 / XAML apps (e.g. Windows 11 Task Manager).
func sendMouseInput(flags uint32, data uint32, dx, dy int32) {
	var inp MOUSE_INPUT
	inp.Type = INPUT_MOUSE
	inp.Mi.DwFlags = flags
	inp.Mi.MouseData = data
	inp.Mi.Dx = dx
	inp.Mi.Dy = dy
	inp.Mi.DwExtraInfo = deskRemoteExtraInfo

	ret, _, _ := procSendInput.Call(1, uintptr(unsafe.Pointer(&inp)), uintptr(unsafe.Sizeof(inp)))
	if ret == 0 {
		procMouseEvent.Call(uintptr(flags), uintptr(dx), uintptr(dy), uintptr(data), 0)
	}
}

// moveCursor updates the mouse cursor position accurately on multi-monitor virtual desktop
// and dispatches pointer movement into the Windows raw input queue so modern apps (like Task Manager)
// register hover and hit-testing states.
func moveCursor(targetX, targetY, vx, vy, vw, vh int) {
	// Clamp target coordinates within virtual screen bounds
	if targetX < vx {
		targetX = vx
	} else if targetX >= vx+vw {
		targetX = vx + vw - 1
	}
	if targetY < vy {
		targetY = vy
	} else if targetY >= vy+vh {
		targetY = vy + vh - 1
	}

	if vw > 1 && vh > 1 {
		rawNormX := float64(targetX-vx) * 65535.0 / float64(vw-1)
		rawNormY := float64(targetY-vy) * 65535.0 / float64(vh-1)
		if rawNormX < 0 {
			rawNormX = 0
		} else if rawNormX > 65535 {
			rawNormX = 65535
		}
		if rawNormY < 0 {
			rawNormY = 0
		} else if rawNormY > 65535 {
			rawNormY = 65535
		}
		sendMouseInput(MOUSEEVENTF_MOVE|MOUSEEVENTF_ABSOLUTE|MOUSEEVENTF_VIRTUALDESK, 0, int32(rawNormX), int32(rawNormY))
	} else {
		procSetCursorPos.Call(uintptr(targetX), uintptr(targetY))
	}
}

var (
	mouseBatchMu      sync.Mutex
	mouseBatchX       int
	mouseBatchY       int
	mouseBatchPending bool
	mouseBatcher      sync.Once
)

func startMouseBatcher() {
	go func() {
		ticker := time.NewTicker(time.Second / 250)
		for range ticker.C {
			flushMouseBatch()
		}
	}()
}

func flushMouseBatch() {
	mouseBatchMu.Lock()
	if mouseBatchPending {
		tx, ty := mouseBatchX, mouseBatchY
		mouseBatchPending = false
		mouseBatchMu.Unlock()

		vx, vy, vw, vh := getVirtualScreenBounds()
		moveCursor(tx, ty, vx, vy, vw, vh)
	} else {
		mouseBatchMu.Unlock()
	}
}

func mapCoordsToPrimaryScreen(msgX, msgY float64) (targetX, targetY, vx, vy, vw, vh int) {
	b := getScreenBounds()
	pw, ph := b.pw, b.ph
	vx, vy, vw, vh = b.vx, b.vy, b.vw, b.vh

	targetX = int(msgX * float64(pw))
	targetY = int(msgY * float64(ph))

	// Clamp to virtual desktop bounds for multi-monitor support
	if targetX < vx {
		targetX = vx
	} else if targetX >= vx+vw {
		targetX = vx + vw - 1
	}
	if targetY < vy {
		targetY = vy
	} else if targetY >= vy+vh {
		targetY = vy + vh - 1
	}

	return
}

// mapCoordsToMonitor maps normalized [0..1] pointer coordinates onto the bounds of a specific display,
// clamping both to the target monitor rectangle and to the Windows virtual desktop bounds.
func mapCoordsToMonitor(msgX, msgY float64, mon MonitorInfo, vx, vy, vw, vh int) (targetX, targetY int) {
	mw, mh := mon.Width, mon.Height
	if mw <= 0 || mh <= 0 {
		mw, mh = vw, vh
	}
	targetX = mon.Left + int(msgX*float64(mw))
	targetY = mon.Top + int(msgY*float64(mh))

	if targetX < mon.Left {
		targetX = mon.Left
	} else if mw > 0 && targetX >= mon.Left+mw {
		targetX = mon.Left + mw - 1
	}
	if targetY < mon.Top {
		targetY = mon.Top
	} else if mh > 0 && targetY >= mon.Top+mh {
		targetY = mon.Top + mh - 1
	}

	if vw > 0 {
		if targetX < vx {
			targetX = vx
		} else if targetX >= vx+vw {
			targetX = vx + vw - 1
		}
	}
	if vh > 0 {
		if targetY < vy {
			targetY = vy
		} else if targetY >= vy+vh {
			targetY = vy + vh - 1
		}
	}
	return targetX, targetY
}

func mapCoordsToActiveMonitor(msgX, msgY float64) (targetX, targetY, vx, vy, vw, vh int) {
	b := getScreenBounds()
	vx, vy, vw, vh = b.vx, b.vy, b.vw, b.vh
	mon := getActiveMonitorFast()
	if mon.Width <= 0 || mon.Height <= 0 {
		mon = MonitorInfo{Left: 0, Top: 0, Width: b.pw, Height: b.ph, Primary: true}
	}
	targetX, targetY = mapCoordsToMonitor(msgX, msgY, mon, vx, vy, vw, vh)
	return
}

func handleInputEvent(msg InputMessage) {
	normX, normY := msg.X, msg.Y
	if msg.IsBinary && (msg.HasCoords || msg.X > 0 || msg.Y > 0) {
		normX = msg.X / 65535.0
		normY = msg.Y / 65535.0
	}

	switch msg.Type {
	case "mm":
		targetX, targetY, _, _, _, _ := mapCoordsToActiveMonitor(normX, normY)
		mouseBatcher.Do(startMouseBatcher)
		mouseBatchMu.Lock()
		mouseBatchX = targetX
		mouseBatchY = targetY
		mouseBatchPending = true
		mouseBatchMu.Unlock()

	case "mrel":
		flushMouseBatch()
		sendMouseInput(MOUSEEVENTF_MOVE, 0, int32(msg.DX), int32(msg.DY))

	case "md":
		flushMouseBatch()
		if msg.HasCoords || msg.X > 0 || msg.Y > 0 {
			targetX, targetY, vx, vy, vw, vh := mapCoordsToActiveMonitor(normX, normY)
			moveCursor(targetX, targetY, vx, vy, vw, vh)
		}
		var flag uint32
		switch msg.Button {
		case 0:
			flag = MOUSEEVENTF_LEFTDOWN
		case 1:
			flag = MOUSEEVENTF_MIDDLEDOWN
		case 2:
			flag = MOUSEEVENTF_RIGHTDOWN
		}
		if flag != 0 {
			sendMouseInput(flag, 0, 0, 0)
		}

	case "mu":
		flushMouseBatch()
		if msg.HasCoords || msg.X > 0 || msg.Y > 0 {
			targetX, targetY, vx, vy, vw, vh := mapCoordsToActiveMonitor(normX, normY)
			moveCursor(targetX, targetY, vx, vy, vw, vh)
		}
		var flag uint32
		switch msg.Button {
		case 0:
			flag = MOUSEEVENTF_LEFTUP
		case 1:
			flag = MOUSEEVENTF_MIDDLEUP
		case 2:
			flag = MOUSEEVENTF_RIGHTUP
		}
		if flag != 0 {
			sendMouseInput(flag, 0, 0, 0)
		}

	case "mw":
		flushMouseBatch()
		// msg.Wheel contains scroll direction (-1 or 1)
		sendMouseInput(MOUSEEVENTF_WHEEL, uint32(msg.Wheel*120), 0, 0)

	case "kd":
		flushMouseBatch()
		vk := getVK(msg.Key, msg.Code)
		if vk != 0 {
			sendKeyEvent(vk, false)
		}

	case "ku":
		flushMouseBatch()
		vk := getVK(msg.Key, msg.Code)
		if vk != 0 {
			sendKeyEvent(vk, true)
		}

	case "char":
		flushMouseBatch()
		if len(msg.Str) > 0 {
			sendUnicodeString(msg.Str)
		}

	case "reset_keys":
		flushMouseBatch()
		ReleaseAllKeys()

	case "layout":
		switchHostLayout(msg.Lang)

	case "quality":
		applyQualityUpdate(msg.Res, msg.Width, msg.Height, msg.FPS, msg.Preset, msg.Tier)

	case "lock":
		// Lock workstation via official Windows API
		logToFile("[Input] Блокировка рабочей станции (LockWorkStation)")
		procLockWorkStation.Call()
	}
}

// isProcessElevated returns true if current process token has High Integrity / Administrator rights.
func isProcessElevated() bool {
	var token windows.Token
	err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_QUERY, &token)
	if err != nil {
		return false
	}
	defer token.Close()
	return token.IsElevated()
}

// relaunchElevated requests UAC elevation and relaunches the current executable as administrator.
// Uses ShellExecuteExW with SEE_MASK_NOCLOSEPROCESS to verify whether elevation was granted.
func relaunchElevated() error {
	exePath, err := os.Executable()
	if err != nil {
		return err
	}

	verbPtr, _ := syscall.UTF16PtrFromString("runas")
	exePtr, _ := syscall.UTF16PtrFromString(exePath)
	cwdPtr, _ := syscall.UTF16PtrFromString(filepath.Dir(exePath))

	var args string
	if len(os.Args) > 1 {
		var escapedArgs []string
		for _, arg := range os.Args[1:] {
			if strings.Contains(arg, " ") || strings.Contains(arg, `"`) {
				escapedArgs = append(escapedArgs, `"`+strings.ReplaceAll(arg, `"`, `\"`)+`"`)
			} else {
				escapedArgs = append(escapedArgs, arg)
			}
		}
		args = strings.Join(escapedArgs, " ")
	}

	var argsPtr *uint16
	if args != "" {
		argsPtr, _ = syscall.UTF16PtrFromString(args)
	}

	var sei SHELLEXECUTEINFO
	sei.CbSize = uint32(unsafe.Sizeof(sei))
	sei.FMask = SEE_MASK_NOCLOSEPROCESS
	sei.LpVerb = verbPtr
	sei.LpFile = exePtr
	sei.LpParameters = argsPtr
	sei.LpDirectory = cwdPtr
	sei.NShow = windows.SW_SHOWNORMAL

	ret, _, errCode := procShellExecuteExW.Call(uintptr(unsafe.Pointer(&sei)))
	if ret == 0 {
		if errCode != nil && errCode != windows.ERROR_SUCCESS {
			return errCode
		}
		return fmt.Errorf("ShellExecuteEx failed")
	}

	if sei.HProcess != 0 {
		_ = windows.CloseHandle(windows.Handle(sei.HProcess))
	}
	return nil
}

// parseBinaryInput decodes high-frequency compact binary mouse events directly without JSON allocations.
// Opcodes:
// 0x01: mm   - [0x01, x_hi, x_lo, y_hi, y_lo] (5 bytes)
// 0x02: md   - [0x02, btn, x_hi, x_lo, y_hi, y_lo] (6 bytes)
// 0x03: mu   - [0x03, btn, x_hi, x_lo, y_hi, y_lo] (6 bytes)
// 0x04: mw   - [0x04, wheel_int8] (2 bytes)
// 0x05: mrel - [0x05, dx_hi, dx_lo, dy_hi, dy_lo] (5 bytes)
func parseBinaryInput(data []byte) (InputMessage, bool) {
	if len(data) == 0 {
		return InputMessage{}, false
	}
	switch data[0] {
	case 0x01: // Mouse Move (mm)
		if len(data) < 5 {
			return InputMessage{}, false
		}
		x := float64(binary.BigEndian.Uint16(data[1:3]))
		y := float64(binary.BigEndian.Uint16(data[3:5]))
		return InputMessage{Type: "mm", X: x, Y: y, HasCoords: true, IsBinary: true}, true

	case 0x02: // Mouse Down (md)
		if len(data) < 2 {
			return InputMessage{}, false
		}
		btn := int(data[1])
		if len(data) >= 6 {
			x := float64(binary.BigEndian.Uint16(data[2:4]))
			y := float64(binary.BigEndian.Uint16(data[4:6]))
			return InputMessage{Type: "md", Button: btn, X: x, Y: y, HasCoords: true, IsBinary: true}, true
		}
		return InputMessage{Type: "md", Button: btn, IsBinary: true}, true

	case 0x03: // Mouse Up (mu)
		if len(data) < 2 {
			return InputMessage{}, false
		}
		btn := int(data[1])
		if len(data) >= 6 {
			x := float64(binary.BigEndian.Uint16(data[2:4]))
			y := float64(binary.BigEndian.Uint16(data[4:6]))
			return InputMessage{Type: "mu", Button: btn, X: x, Y: y, HasCoords: true, IsBinary: true}, true
		}
		return InputMessage{Type: "mu", Button: btn, IsBinary: true}, true

	case 0x04: // Mouse Wheel (mw)
		if len(data) < 2 {
			return InputMessage{}, false
		}
		wheel := int(int8(data[1]))
		return InputMessage{Type: "mw", Wheel: wheel, IsBinary: true}, true

	case 0x05: // Mouse Move Relative (mrel)
		if len(data) < 5 {
			return InputMessage{}, false
		}
		dx := float64(int16(binary.BigEndian.Uint16(data[1:3])))
		dy := float64(int16(binary.BigEndian.Uint16(data[3:5])))
		return InputMessage{Type: "mrel", DX: dx, DY: dy, IsBinary: true}, true
	}
	return InputMessage{}, false
}
