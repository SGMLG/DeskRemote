package main

import (
	"encoding/json"
	"strings"
	"testing"
	"unsafe"
)

func TestInputMessageUnmarshalFixed(t *testing.T) {
	// Test relative move
	dataMove := []byte(`{"t":"mrel","dx":15.5,"dy":-10.2}`)
	var msgMove InputMessage
	if err := json.Unmarshal(dataMove, &msgMove); err != nil {
		t.Fatalf("Unmarshal error: %v", err)
	}
	if msgMove.DX != 15.5 || msgMove.DY != -10.2 {
		t.Fatalf("Expected DX=15.5, DY=-10.2, got DX=%v, DY=%v", msgMove.DX, msgMove.DY)
	}

	// Test wheel
	dataWheel := []byte(`{"t":"mw","wheel":-1}`)
	var msgWheel InputMessage
	if err := json.Unmarshal(dataWheel, &msgWheel); err != nil {
		t.Fatalf("Unmarshal error: %v", err)
	}
	if msgWheel.Wheel != -1 {
		t.Fatalf("Expected Wheel=-1, got %v", msgWheel.Wheel)
	}
}

func TestInputStructSize(t *testing.T) {
	var in INPUT
	size := unsafe.Sizeof(in)
	t.Logf("sizeof(INPUT) = %d bytes", size)
	if size != 40 {
		t.Fatalf("Expected sizeof(INPUT) == 40 on 64-bit Windows, got %d", size)
	}
}

func TestInputMessageLayoutUnmarshal(t *testing.T) {
	data := []byte(`{"t":"layout","lang":"en"}`)
	var msg InputMessage
	if err := json.Unmarshal(data, &msg); err != nil {
		t.Fatalf("Failed to unmarshal layout message: %v", err)
	}
	if msg.Type != "layout" || msg.Lang != "en" {
		t.Fatalf("Expected Type=layout, Lang=en; got Type=%s, Lang=%s", msg.Type, msg.Lang)
	}

	dataRu := []byte(`{"t":"layout","lang":"ru"}`)
	var msgRu InputMessage
	if err := json.Unmarshal(dataRu, &msgRu); err != nil {
		t.Fatalf("Failed to unmarshal layout message: %v", err)
	}
	if msgRu.Lang != "ru" {
		t.Fatalf("Expected Lang=ru; got %s", msgRu.Lang)
	}
}

func TestExtendedKeysClassification(t *testing.T) {
	// Extended keys
	extKeys := []uintptr{0x21, 0x22, 0x23, 0x24, 0x25, 0x26, 0x27, 0x28, 0x2D, 0x2E, 0x5B, 0x5C, 0x5D, 0xA3, 0xA5}
	for _, k := range extKeys {
		if !isExtendedKey(k) {
			t.Errorf("Expected VK 0x%X to be recognized as extended key", k)
		}
	}
	// Non-extended keys
	regularKeys := []uintptr{0x41, 0x42, 0x30, 0x08, 0x0D, 0x1B, 0x20}
	for _, k := range regularKeys {
		if isExtendedKey(k) {
			t.Errorf("Expected VK 0x%X NOT to be recognized as extended key", k)
		}
	}
}

func TestVirtualKeyMappings(t *testing.T) {
	cases := []struct {
		key      string
		code     string
		expected uintptr
	}{
		{"`", "Backquote", 0xC0},
		{"~", "Backquote", 0xC0},
		{"", "ContextMenu", 0x5D},
		{"", "NumLock", 0x90},
		{"", "Numpad0", 0x60},
		{"", "Numpad9", 0x69},
		{"", "NumpadEnter", 0x0D},
		{"q", "KeyQ", 0x51},
		{"й", "KeyQ", 0x51},
		{"a", "KeyA", 0x41},
		{"ф", "KeyA", 0x41},
		{"", "ArrowUp", 0x26},
		{"", "Escape", 0x1B},
	}

	for _, c := range cases {
		vk := getVK(c.key, c.code)
		if vk != c.expected {
			t.Errorf("getVK(%q, %q) = 0x%X, want 0x%X", c.key, c.code, vk, c.expected)
		}
	}
}

func TestGetCurrentHostLayout(t *testing.T) {
	langID, hwnd, tid := getCurrentHostLayout()
	t.Logf("getCurrentHostLayout: langID=0x%04X, hwnd=0x%X, tid=%d", langID, hwnd, tid)
	code := getHostLayoutCode()
	if code != "en" && code != "ru" {
		t.Fatalf("Expected getHostLayoutCode to return 'en' or 'ru', got %q", code)
	}
	t.Logf("Host layout code: %s", code)
}

func TestSwitchHostLayout(t *testing.T) {
	initial := getHostLayoutCode()
	t.Logf("Initial layout: %s", initial)

	// Switch to EN
	resEn := switchHostLayout("en")
	if resEn != "en" && resEn != "ru" {
		t.Fatalf("Unexpected layout code after switchHostLayout('en'): %q", resEn)
	}
	t.Logf("Layout after switchHostLayout('en'): %s", resEn)

	// Switch to RU
	resRu := switchHostLayout("ru")
	if resRu != "en" && resRu != "ru" {
		t.Fatalf("Unexpected layout code after switchHostLayout('ru'): %q", resRu)
	}
	t.Logf("Layout after switchHostLayout('ru'): %s", resRu)

	// Switch toggle
	resToggle := switchHostLayout("toggle")
	t.Logf("Layout after switchHostLayout('toggle'): %s", resToggle)
}

func TestSimulateKeyCombo(t *testing.T) {
	// Should not panic or error on empty or valid keys
	simulateKeyCombo(nil)
	simulateKeyCombo([]uint16{})
	simulateKeyCombo([]uint16{0x5B, 0x20}) // Win + Space
}

func TestMouseInputStructSize(t *testing.T) {
	var in MOUSE_INPUT
	size := unsafe.Sizeof(in)
	t.Logf("sizeof(MOUSE_INPUT) = %d bytes", size)
	if size != 40 {
		t.Fatalf("Expected sizeof(MOUSE_INPUT) == 40 on 64-bit Windows, got %d", size)
	}

	var mi MOUSEINPUT
	miSize := unsafe.Sizeof(mi)
	t.Logf("sizeof(MOUSEINPUT) = %d bytes", miSize)
	if miSize != 32 {
		t.Fatalf("Expected sizeof(MOUSEINPUT) == 32 on 64-bit Windows, got %d", miSize)
	}
}

func TestVirtualDeskCoordinateCalculations(t *testing.T) {
	tests := []struct {
		name                         string
		targetX, targetY             int
		vx, vy, vw, vh               int
		expectedNormX, expectedNormY int32
	}{
		{
			name:    "single 1080p screen top-left",
			targetX: 0, targetY: 0,
			vx: 0, vy: 0, vw: 1920, vh: 1080,
			expectedNormX: 0, expectedNormY: 0,
		},
		{
			name:    "single 1080p screen bottom-right",
			targetX: 1919, targetY: 1079,
			vx: 0, vy: 0, vw: 1920, vh: 1080,
			expectedNormX: 65535, expectedNormY: 65535,
		},
		{
			name:    "single 1080p screen center",
			targetX: 960, targetY: 540,
			vx: 0, vy: 0, vw: 1920, vh: 1080,
			expectedNormX: 32784, expectedNormY: 32797,
		},
		{
			name:    "dual monitor with negative origin",
			targetX: -1920, targetY: 0,
			vx: -1920, vy: 0, vw: 3840, vh: 1080,
			expectedNormX: 0, expectedNormY: 0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.vw <= 1 || tc.vh <= 1 {
				t.Fatalf("invalid test bounds")
			}
			normX := int32(float64(tc.targetX-tc.vx) * 65535.0 / float64(tc.vw-1))
			normY := int32(float64(tc.targetY-tc.vy) * 65535.0 / float64(tc.vh-1))
			if normX != tc.expectedNormX || normY != tc.expectedNormY {
				t.Fatalf("Calculation mismatch for %s: got (%d, %d), expected (%d, %d)",
					tc.name, normX, normY, tc.expectedNormX, tc.expectedNormY)
			}
		})
	}
}

func TestSendMouseInputSafe(t *testing.T) {
	// A relative move of (0, 0) should safely succeed via SendInput / fallback without panic
	sendMouseInput(MOUSEEVENTF_MOVE, 0, 0, 0)
}

func TestSendKeyEventSafe(t *testing.T) {
	// Safe key events: VK 0 should safely no-op; VK 0x10 (Shift) should succeed via SendInput / keybd_event
	sendKeyEvent(0, false)
	sendKeyEvent(0x10, true) // Shift release
}

func TestSendUnicodeStringSafe(t *testing.T) {
	// Empty string safely no-ops
	sendUnicodeString("")
}

func TestMoveCursorClamping(t *testing.T) {
	vx, vy, vw, vh := getVirtualScreenBounds()
	// Test extreme out-of-bound negative coordinates
	moveCursor(-10000, -10000, vx, vy, vw, vh)
	// Test extreme out-of-bound positive coordinates
	moveCursor(100000, 100000, vx, vy, vw, vh)
}

func TestHandleInputEventCoordinatesInClick(t *testing.T) {
	// md and mu with explicit normalized coordinates
	handleInputEvent(InputMessage{Type: "md", X: 0.5, Y: 0.5, Button: 0})
	handleInputEvent(InputMessage{Type: "mu", X: 0.5, Y: 0.5, Button: 0})
}

func TestGameModeAndKeyReset(t *testing.T) {
	// 1. Verify index.html contains all gaming HUD and PC Pointer Lock components
	htmlBytes, err := readUIBundle(t)
	if err != nil {
		t.Fatalf("Failed to read index.html: %v", err)
	}
	html := string(htmlBytes)

	requiredElements := []string{
		`id="pillGameHUD"`,
		`id="gamingHUD"`,
		`id="dpadBase"`,
		`id="dpadThumb"`,
		`id="gameHUDExitBtn"`,
		`dock-game-exit`,
		`dock-game-enter`,
		`game-mode-pc`,
		`requestPointerLockSafe`,
		`reset_keys`,
		`data-code="KeyE"`,
		`data-code="Space"`,
		`data-code="ShiftLeft"`,
	}

	for _, elem := range requiredElements {
		if !strings.Contains(html, elem) {
			t.Fatalf("Expected gaming element %q not found in index.html", elem)
		}
	}

	// 2. Verify reset_keys unmarshals cleanly
	msgJSON := `{"t":"reset_keys"}`
	var msg InputMessage
	if err := json.Unmarshal([]byte(msgJSON), &msg); err != nil {
		t.Fatalf("Failed to unmarshal reset_keys message: %v", err)
	}
	if msg.Type != "reset_keys" {
		t.Fatalf("Expected msg.Type to be 'reset_keys', got %q", msg.Type)
	}

	// 3. Test handleInputEvent with reset_keys
	handleInputEvent(msg)
	t.Log("Game mode components and reset_keys verification passed")
}

func TestInputMessageCoordinateDetection(t *testing.T) {
	// 1. Coordinates at (0, 0)
	rawWithZero := []byte(`{"t":"md","b":0,"x":0,"y":0}`)
	var msgZero InputMessage
	if err := json.Unmarshal(rawWithZero, &msgZero); err != nil {
		t.Fatalf("Failed to unmarshal JSON with (0,0): %v", err)
	}
	if !msgZero.HasCoords {
		t.Fatal("Expected HasCoords to be true when x:0, y:0 are explicitly supplied")
	}
	if msgZero.X != 0 || msgZero.Y != 0 {
		t.Fatalf("Expected X=0, Y=0, got X=%f, Y=%f", msgZero.X, msgZero.Y)
	}

	// 2. Button click without coordinates
	rawWithout := []byte(`{"t":"md","b":0}`)
	var msgNoCoords InputMessage
	if err := json.Unmarshal(rawWithout, &msgNoCoords); err != nil {
		t.Fatalf("Failed to unmarshal JSON without coords: %v", err)
	}
	if msgNoCoords.HasCoords {
		t.Fatal("Expected HasCoords to be false when coords omitted")
	}
}

func TestInputCoordinatePrimaryScreenClamping(t *testing.T) {
	pw, ph := getPrimaryScreenBounds()
	vx, vy, vw, vh := getVirtualScreenBounds()
	if pw <= 0 || ph <= 0 {
		t.Skip("Display not available")
	}

	// Test 1: (0.0, 0.0)
	tx, ty, _, _, _, _ := mapCoordsToPrimaryScreen(0.0, 0.0)
	if tx != 0 || ty != 0 {
		t.Fatalf("Expected (0, 0), got (%d, %d)", tx, ty)
	}

	// Test 2: (1.0, 1.0) must map to pw, ph, but clamp to vx+vw-1, vy+vh-1
	tx, ty, _, _, _, _ = mapCoordsToPrimaryScreen(1.0, 1.0)
	expectedX := pw
	expectedY := ph
	if expectedX > vx+vw-1 {
		expectedX = vx + vw - 1
	}
	if expectedY > vy+vh-1 {
		expectedY = vy + vh - 1
	}
	if tx != expectedX {
		t.Fatalf("Expected targetX %d, got %d", expectedX, tx)
	}
	if ty != expectedY {
		t.Fatalf("Expected targetY %d, got %d", expectedY, ty)
	}

	// Test 3: Out-of-bounds coordinates (-0.5, 2.5) must be clamped safely to virtual desktop bounds
	tx, ty, _, _, _, _ = mapCoordsToPrimaryScreen(-0.5, 2.5)
	expectedTx := vx
	expectedTy := vy + vh - 1
	if tx != expectedTx || ty != expectedTy {
		t.Fatalf("Expected (%d, %d), got (%d, %d)", expectedTx, expectedTy, tx, ty)
	}
}

func TestParseBinaryInputAllOpcodes(t *testing.T) {
	// Empty input
	if _, ok := parseBinaryInput(nil); ok {
		t.Fatal("Expected false on nil input")
	}
	if _, ok := parseBinaryInput([]byte{}); ok {
		t.Fatal("Expected false on empty input")
	}

	// 0x01: mm
	msg, ok := parseBinaryInput([]byte{0x01, 0x07, 0x80, 0x04, 0x38}) // x=1920 (0x0780), y=1080 (0x0438)
	if !ok || msg.Type != "mm" || msg.X != 1920 || msg.Y != 1080 || !msg.HasCoords {
		t.Fatalf("Failed to parse mm opcode: %+v, ok=%v", msg, ok)
	}
	if _, ok := parseBinaryInput([]byte{0x01, 0x00, 0x01}); ok {
		t.Fatal("Expected false on truncated mm opcode")
	}

	// 0x02: md with coords (6 bytes)
	msg, ok = parseBinaryInput([]byte{0x02, 0x00, 0x03, 0xe8, 0x01, 0xf4}) // btn=0, x=1000, y=500
	if !ok || msg.Type != "md" || msg.Button != 0 || msg.X != 1000 || msg.Y != 500 || !msg.HasCoords {
		t.Fatalf("Failed to parse md with coords: %+v, ok=%v", msg, ok)
	}

	// 0x02: md without coords (2 bytes)
	msg, ok = parseBinaryInput([]byte{0x02, 0x02}) // btn=2
	if !ok || msg.Type != "md" || msg.Button != 2 || msg.HasCoords {
		t.Fatalf("Failed to parse md button-only: %+v, ok=%v", msg, ok)
	}
	if _, ok := parseBinaryInput([]byte{0x02}); ok {
		t.Fatal("Expected false on truncated md opcode (<2 bytes)")
	}

	// 0x03: mu with coords (6 bytes)
	msg, ok = parseBinaryInput([]byte{0x03, 0x01, 0x01, 0x00, 0x02, 0x00}) // btn=1, x=256, y=512
	if !ok || msg.Type != "mu" || msg.Button != 1 || msg.X != 256 || msg.Y != 512 || !msg.HasCoords {
		t.Fatalf("Failed to parse mu with coords: %+v, ok=%v", msg, ok)
	}

	// 0x03: mu without coords (2 bytes)
	msg, ok = parseBinaryInput([]byte{0x03, 0x00}) // btn=0
	if !ok || msg.Type != "mu" || msg.Button != 0 || msg.HasCoords {
		t.Fatalf("Failed to parse mu button-only: %+v, ok=%v", msg, ok)
	}
	if _, ok := parseBinaryInput([]byte{0x03}); ok {
		t.Fatal("Expected false on truncated mu opcode (<2 bytes)")
	}

	// 0x04: mw (positive and negative)
	msg, ok = parseBinaryInput([]byte{0x04, 0x01}) // wheel=+1
	if !ok || msg.Type != "mw" || msg.Wheel != 1 {
		t.Fatalf("Failed to parse mw positive: %+v, ok=%v", msg, ok)
	}
	msg, ok = parseBinaryInput([]byte{0x04, 0xff}) // wheel=-1 (signed int8 0xff = -1)
	if !ok || msg.Type != "mw" || msg.Wheel != -1 {
		t.Fatalf("Failed to parse mw negative: %+v, ok=%v", msg, ok)
	}
	if _, ok := parseBinaryInput([]byte{0x04}); ok {
		t.Fatal("Expected false on truncated mw opcode (<2 bytes)")
	}

	// 0x05: mrel (positive and negative int16)
	// dx = 50 (0x0032), dy = -25 (0xffe7)
	msg, ok = parseBinaryInput([]byte{0x05, 0x00, 0x32, 0xff, 0xe7})
	if !ok || msg.Type != "mrel" || msg.DX != 50 || msg.DY != -25 {
		t.Fatalf("Failed to parse mrel: %+v, ok=%v", msg, ok)
	}
	if _, ok := parseBinaryInput([]byte{0x05, 0x00, 0x32}); ok {
		t.Fatal("Expected false on truncated mrel opcode (<5 bytes)")
	}

	// Unknown opcode (e.g. 0x06, 0x7B '{')
	if _, ok := parseBinaryInput([]byte{0x06, 0x01, 0x02}); ok {
		t.Fatal("Expected false on unknown opcode 0x06")
	}
	if _, ok := parseBinaryInput([]byte(`{"t":"mm","x":100,"y":200}`)); ok {
		t.Fatal("Expected false on JSON string passed to parseBinaryInput")
	}
}

func TestBinaryInputCoordinateNormalization(t *testing.T) {
	// Verify that 50% normalized coordinates encoded into 16-bit binary (0x8000 = 32768)
	// are decoded with IsBinary=true and correctly normalized to ~0.5 rather than being clamped to (pw-1, ph-1).
	data := []byte{0x02, 0x00, 0x80, 0x00, 0x80, 0x00} // md, btn=0, x=32768, y=32768
	msg, ok := parseBinaryInput(data)
	if !ok {
		t.Fatal("Failed to parse binary input")
	}
	if !msg.IsBinary {
		t.Fatal("Expected IsBinary == true on parsed binary input")
	}
	if msg.X != 32768 || msg.Y != 32768 {
		t.Fatalf("Expected raw coords (32768, 32768), got (%v, %v)", msg.X, msg.Y)
	}

	pw, ph := getPrimaryScreenBounds()
	if pw > 0 && ph > 0 {
		normX := msg.X / 65535.0
		normY := msg.Y / 65535.0
		tx, ty, _, _, _, _ := mapCoordsToPrimaryScreen(normX, normY)
		expectedTx := int(normX * float64(pw))
		expectedTy := int(normY * float64(ph))
		if tx != expectedTx || ty != expectedTy {
			t.Fatalf("Expected target (%d, %d), got (%d, %d)", expectedTx, expectedTy, tx, ty)
		}
		// Crucial safety check: Ensure center tap does NOT land on bottom-right corner (Show Desktop / Aero Peek)
		if tx >= pw-2 && ty >= ph-2 {
			t.Fatalf("Binary coordinate at 50%% mapped to bottom-right corner (%d, %d) triggering Show Desktop!", tx, ty)
		}
	}
}

func TestMultiTouchGesturesKeyCombos(t *testing.T) {
	// 1. Verify virtual key codes required for 3-finger Windows gestures
	gestureKeys := []struct {
		code     string
		expected uintptr
		name     string
	}{
		{"MetaLeft", 0x5B, "Windows Key (Task View, Show Desktop)"},
		{"Tab", 0x09, "Tab Key (Task View Win+Tab)"},
		{"KeyD", 0x44, "D Key (Show Desktop Win+D)"},
		{"ControlLeft", 0x11, "Control Key (Virtual Desktops)"},
		{"ArrowRight", 0x27, "Right Arrow (Next Desktop)"},
		{"ArrowLeft", 0x25, "Left Arrow (Previous Desktop)"},
	}

	for _, k := range gestureKeys {
		vk := getVK("", k.code)
		if vk != k.expected {
			t.Errorf("Gesture key %s (%s): getVK(\"\", %q) = 0x%X, want 0x%X", k.name, k.code, k.code, vk, k.expected)
		}
	}

	// 2. Verify mouse wheel input message handling for 2-finger scroll
	wheelMessages := []InputMessage{
		{Type: "mw", Wheel: 1},  // Natural swipe down -> scroll up
		{Type: "mw", Wheel: -1}, // Natural swipe up -> scroll down
		{Type: "mw", Wheel: 3},  // Fast swipe
		{Type: "mw", Wheel: -3},
	}
	for _, wm := range wheelMessages {
		handleInputEvent(wm)
	}

	// 3. Verify 2-finger right-click tap
	handleInputEvent(InputMessage{Type: "mm", X: 0.5, Y: 0.5})
	handleInputEvent(InputMessage{Type: "md", Button: 2, X: 0.5, Y: 0.5})
	handleInputEvent(InputMessage{Type: "mu", Button: 2, X: 0.5, Y: 0.5})
}
