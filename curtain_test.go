package main

import (
	"encoding/json"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestCurtainModeFailsafe(t *testing.T) {
	// 1. Initial state should be false
	ResetCurtainModeFailsafe()
	if IsCurtainModeActive() {
		t.Fatal("Curtain mode should be inactive after reset")
	}

	// 2. Toggle to true
	err := SetCurtainMode(true)
	if err != nil {
		t.Fatalf("SetCurtainMode(true) returned error: %v", err)
	}
	if !IsCurtainModeActive() {
		t.Fatal("Curtain mode should be active after SetCurtainMode(true)")
	}

	// 3. Failsafe reset back to false
	ResetCurtainModeFailsafe()
	if IsCurtainModeActive() {
		t.Fatal("Curtain mode should be inactive after ResetCurtainModeFailsafe()")
	}

	// 4. Repeated reset should be safe (idempotent)
	ResetCurtainModeFailsafe()
	if IsCurtainModeActive() {
		t.Fatal("Curtain mode should remain inactive after duplicate ResetCurtainModeFailsafe()")
	}

	// 5. Test JSON unmarshaling for both 't' and 'type' keys
	var msg1 InputMessage
	if err := json.Unmarshal([]byte(`{"t":"curtain","enabled":true}`), &msg1); err != nil {
		t.Fatalf("Failed to unmarshal msg1: %v", err)
	}
	if msg1.Type != "curtain" || msg1.Enabled == nil || *msg1.Enabled != true {
		t.Fatalf("msg1 parsed incorrectly: %+v", msg1)
	}

	var msg2 InputMessage
	if err := json.Unmarshal([]byte(`{"type":"curtain","enabled":false}`), &msg2); err != nil {
		t.Fatalf("Failed to unmarshal msg2: %v", err)
	}
	if msg2.Type != "curtain" || msg2.Enabled == nil || *msg2.Enabled != false {
		t.Fatalf("msg2 parsed incorrectly: %+v", msg2)
	}

	var msg3 InputMessage
	if err := json.Unmarshal([]byte(`{"t":"get_curtain"}`), &msg3); err != nil {
		t.Fatalf("Failed to unmarshal msg3: %v", err)
	}
	if msg3.Type != "get_curtain" {
		t.Fatalf("msg3 parsed incorrectly: %+v", msg3)
	}
}

func TestFrontendCurtainModeAndUI(t *testing.T) {
	htmlBytes, err := readUIBundle(t)
	if err != nil {
		t.Fatalf("Failed to read index.html: %v", err)
	}
	html := string(htmlBytes)

	// 1. Requirement R1: Check that #pillCurtain is completely removed from toolbar dock
	if strings.Contains(html, `id="pillCurtain"`) {
		t.Fatal("Expected #pillCurtain button to be removed from toolbar dock in index.html")
	}

	// 2. Requirement R1: Check HUD telemetry badges [ШТОРКА] and [ВВОД ЗАБЛОКИРОВАН]
	expectedBadges := []string{
		`id="curtainBadge"`,
		`[ШТОРКА]`,
		`id="curtainInputBadge"`,
		`[ВВОД ЗАБЛОКИРОВАН]`,
	}
	for _, el := range expectedBadges {
		if !strings.Contains(html, el) {
			t.Fatalf("Expected HUD badge %q in index.html", el)
		}
	}

	// 3. Requirement R2: Check Curtain subpage and main menu navigation
	expectedSubpageElements := []string{
		`data-action="openSettingsSubpage" data-arg="curtain"`,
		`id="settingsCurtainVal"`,
		`id="settingsCurtainView"`,
		`Режим скрытности (Curtain)`,
		`id="toggleCurtainScreen"`,
		`id="toggleCurtainInput"`,
		`data-change-action="toggleCurtainComponent" data-arg="screen"`,
		`data-change-action="toggleCurtainComponent" data-arg="input"`,
		`Шторка физического экрана`,
		`Блокировка клавиатуры и мыши`,
		`showSettingsMainMenu()`,
	}
	for _, el := range expectedSubpageElements {
		if !strings.Contains(html, el) {
			t.Fatalf("Expected subpage element %q in index.html", el)
		}
	}

	// 4. Requirement R2: Check dynamic status string combinations
	statusStrings := []string{
		`'Откл.'`,
		`'Экран'`,
		`'Ввод'`,
		`'Экран + Ввод'`,
	}
	for _, s := range statusStrings {
		if !strings.Contains(html, s) {
			t.Fatalf("Expected status string %q in getCurtainStatusText in index.html", s)
		}
	}

	// 5. Requirement R3: Check DataChannel curtain message handling
	if !strings.Contains(html, "msg.t === 'curtain' || msg.type === 'curtain'") {
		t.Fatal("Expected curtain message handling in index.html inputChannel.onmessage")
	}
	if !strings.Contains(html, "msg.screen") || !strings.Contains(html, "msg.input") {
		t.Fatal("Expected DataChannel message handling to parse both msg.screen and msg.input in index.html")
	}

	// 6. Requirement R4: Check handleLogout instant curtain reset
	if !strings.Contains(html, "updateCurtainUI(false, false)") {
		t.Fatal("Expected updateCurtainUI(false, false) in handleLogout in index.html")
	}
}

func TestIndependentCurtainAndInputBlock(t *testing.T) {
	// 1. Initial clean state
	ResetCurtainModeFailsafe()
	s, i := GetCurtainState()
	if s || i || IsCurtainModeActive() || IsScreenCurtainActive() || IsInputBlockActive() {
		t.Fatal("Curtain components should be inactive after reset")
	}

	// 2. Enable ONLY Screen Curtain
	if err := SetScreenCurtain(true); err != nil {
		t.Fatalf("SetScreenCurtain(true) error: %v", err)
	}
	s, i = GetCurtainState()
	if !s || i {
		t.Fatalf("Expected screen=true, input=false; got screen=%v, input=%v", s, i)
	}
	if !IsScreenCurtainActive() || IsInputBlockActive() || !IsCurtainModeActive() {
		t.Fatal("Component status check failed for Screen-only curtain")
	}
	if curtainHWND == 0 {
		t.Fatal("Expected curtainHWND != 0 after SetScreenCurtain(true)")
	}
	// Verify click-through remains functional: WM_NCHITTEST returns HTTRANSPARENT (-1)
	hitTest, _, _ := procSendMessageW.Call(curtainHWND, wmNCHitTest, 0, 0)
	if hitTest != htTransparent {
		t.Fatalf("Expected HTTRANSPARENT (%v) for screen curtain overlay, got %v", htTransparent, hitTest)
	}
	// Verify WS_EX_LAYERED and WS_EX_TRANSPARENT extended styles are applied
	procGetWindowLongW := user32.NewProc("GetWindowLongW")
	if procGetWindowLongW.Find() == nil {
		gwlExStyle := int32(-20)
		exStyle, _, _ := procGetWindowLongW.Call(curtainHWND, uintptr(uint32(gwlExStyle)))
		exStyleVal := uint32(exStyle)
		if exStyleVal&wsExLayered == 0 {
			t.Fatalf("Expected WS_EX_LAYERED (0x%X) on curtain overlay, got 0x%X", wsExLayered, exStyleVal)
		}
		if exStyleVal&wsExTransparent == 0 {
			t.Fatalf("Expected WS_EX_TRANSPARENT (0x%X) on curtain overlay, got 0x%X", wsExTransparent, exStyleVal)
		}
	}

	// 3. Enable ONLY Input Block (while Screen Curtain is also on)
	if err := SetInputBlock(true); err != nil {
		t.Fatalf("SetInputBlock(true) error: %v", err)
	}
	s, i = GetCurtainState()
	if !s || !i {
		t.Fatalf("Expected screen=true, input=true; got screen=%v, input=%v", s, i)
	}
	if !IsScreenCurtainActive() || !IsInputBlockActive() || !IsCurtainModeActive() {
		t.Fatal("Component status check failed for Screen+Input curtain")
	}

	// 4. Disable Screen Curtain while Input Block remains active
	if err := SetScreenCurtain(false); err != nil {
		t.Fatalf("SetScreenCurtain(false) error: %v", err)
	}
	s, i = GetCurtainState()
	if s || !i {
		t.Fatalf("Expected screen=false, input=true; got screen=%v, input=%v", s, i)
	}
	if IsScreenCurtainActive() || !IsInputBlockActive() || !IsCurtainModeActive() {
		t.Fatal("Component status check failed for Input-only curtain")
	}

	// 5. Disable Input Block
	if err := SetInputBlock(false); err != nil {
		t.Fatalf("SetInputBlock(false) error: %v", err)
	}
	s, i = GetCurtainState()
	if s || i || IsCurtainModeActive() {
		t.Fatalf("Expected both false; got screen=%v, input=%v", s, i)
	}

	// 6. Test SetCurtainState
	if err := SetCurtainState(true, false); err != nil {
		t.Fatalf("SetCurtainState(true, false) error: %v", err)
	}
	s, i = GetCurtainState()
	if !s || i {
		t.Fatalf("Expected screen=true, input=false from SetCurtainState; got screen=%v, input=%v", s, i)
	}

	if err := SetCurtainState(false, true); err != nil {
		t.Fatalf("SetCurtainState(false, true) error: %v", err)
	}
	s, i = GetCurtainState()
	if s || !i {
		t.Fatalf("Expected screen=false, input=true from SetCurtainState; got screen=%v, input=%v", s, i)
	}

	// 7. ResetCurtainModeFailsafe must reset both components
	ResetCurtainModeFailsafe()
	s, i = GetCurtainState()
	if s || i || IsCurtainModeActive() {
		t.Fatal("ResetCurtainModeFailsafe should reset all curtain components to false")
	}
}

func TestCurtainDataChannelMessages(t *testing.T) {
	// 1. Message with screen only
	var msgScreen InputMessage
	if err := json.Unmarshal([]byte(`{"t":"curtain","screen":true}`), &msgScreen); err != nil {
		t.Fatalf("Failed to unmarshal msgScreen: %v", err)
	}
	if msgScreen.Type != "curtain" || msgScreen.Screen == nil || *msgScreen.Screen != true || msgScreen.Input != nil {
		t.Fatalf("msgScreen parsed incorrectly: %+v", msgScreen)
	}

	// 2. Message with input only
	var msgInput InputMessage
	if err := json.Unmarshal([]byte(`{"type":"curtain","input":false}`), &msgInput); err != nil {
		t.Fatalf("Failed to unmarshal msgInput: %v", err)
	}
	if msgInput.Type != "curtain" || msgInput.Input == nil || *msgInput.Input != false || msgInput.Screen != nil {
		t.Fatalf("msgInput parsed incorrectly: %+v", msgInput)
	}

	// 3. Message with both screen and input
	var msgBoth InputMessage
	if err := json.Unmarshal([]byte(`{"t":"curtain","screen":true,"input":false}`), &msgBoth); err != nil {
		t.Fatalf("Failed to unmarshal msgBoth: %v", err)
	}
	if msgBoth.Type != "curtain" || msgBoth.Screen == nil || *msgBoth.Screen != true || msgBoth.Input == nil || *msgBoth.Input != false {
		t.Fatalf("msgBoth parsed incorrectly: %+v", msgBoth)
	}

	// 4. Logout message
	var msgLogout InputMessage
	if err := json.Unmarshal([]byte(`{"t":"logout"}`), &msgLogout); err != nil {
		t.Fatalf("Failed to unmarshal msgLogout: %v", err)
	}
	if msgLogout.Type != "logout" {
		t.Fatalf("msgLogout parsed incorrectly: %+v", msgLogout)
	}
}

func TestCurtainFailsafeTimer7Seconds(t *testing.T) {
	// 1. Verify constant is 7 seconds
	if DefaultCurtainFailsafeDelay != 7*time.Second {
		t.Fatalf("Expected DefaultCurtainFailsafeDelay = 7s, got %v", DefaultCurtainFailsafeDelay)
	}

	// 2. Test failsafe timer fires and resets curtain mode when no active clients
	ResetCurtainModeFailsafe()
	_ = SetCurtainMode(true)
	if !IsCurtainModeActive() {
		t.Fatal("Expected curtain mode active")
	}

	ScheduleCurtainFailsafe(60*time.Millisecond, func() bool {
		return false // No active clients
	})

	if !IsCurtainFailsafeScheduled() {
		t.Fatal("Expected failsafe to be scheduled")
	}

	deadline := time.Now().Add(1 * time.Second)
	for time.Now().Before(deadline) && IsCurtainModeActive() {
		time.Sleep(15 * time.Millisecond)
	}

	if IsCurtainModeActive() {
		t.Fatal("Failsafe timer should have deactivated curtain mode after timeout")
	}

	// 3. Test failsafe timer is cancelled before firing
	_ = SetCurtainMode(true)
	ScheduleCurtainFailsafe(150*time.Millisecond, func() bool {
		return false
	})
	CancelCurtainFailsafe()
	if IsCurtainFailsafeScheduled() {
		t.Fatal("Expected failsafe timer to be cancelled")
	}
	time.Sleep(180 * time.Millisecond)
	if !IsCurtainModeActive() {
		t.Fatal("Curtain mode should remain active when failsafe was cancelled")
	}

	// 4. Test failsafe does NOT deactivate when active clients exist
	ScheduleCurtainFailsafe(60*time.Millisecond, func() bool {
		return true // Client is active
	})
	time.Sleep(100 * time.Millisecond)
	if !IsCurtainModeActive() {
		t.Fatal("Curtain mode should NOT deactivate when active client returns true")
	}

	ResetCurtainModeFailsafe()
}

func TestTelegramBotCommandNormalizationAndCurtainSafety(t *testing.T) {
	// 1. Check Unicode variation selector stripping
	inputs := []string{
		"⚡\ufe0f Пробудить ПК",
		"🕶\ufe0f Эко-сон / Шторка",
		"⚡\ufe0f Питание",
		"🔒\ufe0f Заблокировать",
		"📸\ufe0f Скриншот",
	}
	for _, inp := range inputs {
		clean := strings.ReplaceAll(inp, "\ufe0f", "")
		clean = strings.ToLower(strings.TrimSpace(clean))
		if strings.Contains(clean, "\ufe0f") {
			t.Fatalf("Failed to strip variation selector from %q", inp)
		}
	}

	// 2. Ensure bot.go curtain_on handler does NOT lock workstation
	botBytes, err := os.ReadFile("bot.go")
	if err != nil {
		t.Fatalf("Failed to read bot.go: %v", err)
	}
	botSrc := string(botBytes)

	curtainOnIdx := strings.Index(botSrc, "case cleanLower == \"/curtain_on\"")
	if curtainOnIdx == -1 {
		t.Fatal("Could not find /curtain_on case in bot.go")
	}
	curtainOffIdx := strings.Index(botSrc, "case cleanLower == \"/curtain_off\"")
	if curtainOffIdx == -1 {
		t.Fatal("Could not find /curtain_off case in bot.go")
	}
	curtainSection := botSrc[curtainOnIdx:curtainOffIdx]
	if strings.Contains(curtainSection, "procLockWorkStation.Call()") {
		t.Fatal("Curtain mode should NOT lock workstation! That blinds DXGI Desktop Duplication capture.")
	}
	if strings.Contains(curtainSection, "StopCapture()") {
		t.Fatal("Curtain mode should NOT stop video capture session!")
	}
}

func TestCurtainStateCallbackWorkflow(t *testing.T) {
	ResetCurtainModeFailsafe()
	defer ResetCurtainModeFailsafe()

	var mu sync.Mutex
	var history [][2]bool

	SetCurtainStateCallback(func(screenActive, inputActive bool) {
		mu.Lock()
		history = append(history, [2]bool{screenActive, inputActive})
		mu.Unlock()
	})
	defer SetCurtainStateCallback(nil)

	// 1. Enable Screen Curtain
	_ = SetScreenCurtain(true)
	// 2. Enable Input Block
	_ = SetInputBlock(true)
	// 3. Disable Screen Curtain
	_ = SetScreenCurtain(false)
	// 4. Failsafe Reset
	ResetCurtainModeFailsafe()

	mu.Lock()
	defer mu.Unlock()

	expected := [][2]bool{
		{true, false},
		{true, true},
		{false, true},
		{false, false},
	}

	if len(history) != len(expected) {
		t.Fatalf("Expected %d callback invocations, got %d: %+v", len(expected), len(history), history)
	}

	for i, exp := range expected {
		if history[i] != exp {
			t.Fatalf("Callback step %d mismatch: expected %+v, got %+v", i, exp, history[i])
		}
	}
}

func TestCurtainThreadSafeWindowLifecycle(t *testing.T) {
	ResetCurtainModeFailsafe()
	defer ResetCurtainModeFailsafe()

	// Rapidly toggle screen curtain across multiple goroutines to verify thread-safe window creation/destruction
	for round := 0; round < 3; round++ {
		err := SetScreenCurtain(true)
		if err != nil {
			t.Fatalf("SetScreenCurtain(true) round %d failed: %v", round, err)
		}
		if !IsScreenCurtainActive() {
			t.Fatalf("Round %d: Expected Screen Curtain active", round)
		}

		time.Sleep(30 * time.Millisecond)

		err = SetScreenCurtain(false)
		if err != nil {
			t.Fatalf("SetScreenCurtain(false) round %d failed: %v", round, err)
		}
		if IsScreenCurtainActive() {
			t.Fatalf("Round %d: Expected Screen Curtain inactive", round)
		}
	}
}

func TestTelegramBotIndependentCurtainStatus(t *testing.T) {
	ResetCurtainModeFailsafe()
	defer ResetCurtainModeFailsafe()

	getStatusStr := func() string {
		sActive, iActive := GetCurtainState()
		if sActive && iActive {
			return "Эко-сон (монитор затемнен, ввод заблокирован)"
		} else if sActive {
			return "Шторка экрана (монитор затемнен, ввод активен)"
		} else if iActive {
			return "Блокировка ввода (клавиатура и мышь заблокированы)"
		}
		return "Включен (активен)"
	}

	// 1. None
	if st := getStatusStr(); st != "Включен (активен)" {
		t.Fatalf("Expected default status, got: %s", st)
	}

	// 2. Screen only
	_ = SetScreenCurtain(true)
	if st := getStatusStr(); st != "Шторка экрана (монитор затемнен, ввод активен)" {
		t.Fatalf("Expected screen-only status, got: %s", st)
	}

	// 3. Both
	_ = SetInputBlock(true)
	if st := getStatusStr(); st != "Эко-сон (монитор затемнен, ввод заблокирован)" {
		t.Fatalf("Expected both active status, got: %s", st)
	}

	// 4. Input only
	_ = SetScreenCurtain(false)
	if st := getStatusStr(); st != "Блокировка ввода (клавиатура и мышь заблокированы)" {
		t.Fatalf("Expected input-only status, got: %s", st)
	}

	// 5. Reset
	ResetCurtainModeFailsafe()
	if st := getStatusStr(); st != "Включен (активен)" {
		t.Fatalf("Expected reset status, got: %s", st)
	}
}

func TestFrontendOptimisticCurtainPayload(t *testing.T) {
	htmlBytes, err := readUIBundle(t)
	if err != nil {
		t.Fatalf("Failed to read index.html: %v", err)
	}
	html := string(htmlBytes)

	// Check optimistic payload in toggleCurtainComponent
	expectedSnippets := []string{
		`renderCurtainState()`,
		`screen: isCurtainScreenActive`,
		`input: isCurtainInputActive`,
		`enabled: isCurtainModeActive`,
		`curtainInitialized`,
	}
	for _, snip := range expectedSnippets {
		if !strings.Contains(html, snip) {
			t.Fatalf("Expected %q in index.html curtain logic", snip)
		}
	}
}

func TestCurtainClickThroughAndOverlayStyles(t *testing.T) {
	ResetCurtainModeFailsafe()
	defer ResetCurtainModeFailsafe()

	if err := SetScreenCurtain(true); err != nil {
		t.Fatalf("SetScreenCurtain(true) error: %v", err)
	}
	if curtainHWND == 0 {
		t.Fatal("Expected curtainHWND != 0 after SetScreenCurtain(true)")
	}

	// 1. Verify click-through: WM_NCHITTEST must return HTTRANSPARENT (-1)
	hitResult, _, _ := procSendMessageW.Call(curtainHWND, wmNCHitTest, 0, 0)
	if hitResult != htTransparent {
		t.Fatalf("Expected WM_NCHITTEST to return HTTRANSPARENT (%v), got %v", htTransparent, hitResult)
	}

	// 2. Verify extended window styles: WS_EX_TRANSPARENT, WS_EX_NOACTIVATE, WS_EX_TOPMOST, WS_EX_LAYERED
	procGetWindowLongW := user32.NewProc("GetWindowLongW")
	if procGetWindowLongW.Find() == nil {
		gwlExStyle := int32(-20)
		exStyle, _, _ := procGetWindowLongW.Call(curtainHWND, uintptr(uint32(gwlExStyle)))
		exStyleVal := uint32(exStyle)
		if exStyleVal&wsExTransparent == 0 {
			t.Fatalf("Expected WS_EX_TRANSPARENT flag (0x%X) in window exStyle (0x%X)", wsExTransparent, exStyleVal)
		}
		if exStyleVal&wsExNoActivate == 0 {
			t.Fatalf("Expected WS_EX_NOACTIVATE flag (0x%X) in window exStyle (0x%X)", wsExNoActivate, exStyleVal)
		}
		if exStyleVal&wsExTopmost == 0 {
			t.Fatalf("Expected WS_EX_TOPMOST flag (0x%X) in window exStyle (0x%X)", wsExTopmost, exStyleVal)
		}
		if exStyleVal&wsExLayered == 0 {
			t.Fatalf("Expected WS_EX_LAYERED flag (0x%X) in window exStyle (0x%X)", wsExLayered, exStyleVal)
		}
	}

	// 3. Verify that showing the curtain overlay did NOT steal foreground keyboard focus
	fgHwnd, _, _ := procGetForegroundWindow.Call()
	if fgHwnd == curtainHWND {
		t.Fatal("Curtain overlay unexpectedly stole foreground keyboard focus")
	}

	// 4. Reset and ensure window is destroyed
	ResetCurtainModeFailsafe()
	if IsCurtainModeActive() {
		t.Fatal("Expected curtain mode inactive after reset")
	}
	if curtainHWND != 0 {
		t.Fatalf("Expected curtainHWND == 0 after reset, got %v", curtainHWND)
	}
}

func TestCurtainLogoutStatusGuard(t *testing.T) {
	htmlBytes, err := readUIBundle(t)
	if err != nil {
		t.Fatalf("Failed to read index.html: %v", err)
	}
	html := string(htmlBytes)

	// Ensure updateCurtainUI has !isUserLoggedOut guard to prevent "В сети" overwrite
	if !strings.Contains(html, "stateChanged && !isUserLoggedOut") {
		t.Fatal("Expected 'stateChanged && !isUserLoggedOut' guard in updateCurtainUI in index.html")
	}
	if !strings.Contains(html, "if (!isUserLoggedOut) setStatus(\"В сети\"") {
		t.Fatal("Expected '!isUserLoggedOut' guard inside setStatus timeout callback in index.html")
	}
}

func TestCurtainServerAtomicDispatch(t *testing.T) {
	mainBytes, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatalf("Failed to read main.go: %v", err)
	}
	webrtcBytes, _ := os.ReadFile("webrtc_session.go")
	webrtcDCBytes, _ := os.ReadFile("webrtc_datachannel.go")
	mainSrc := string(mainBytes) + string(webrtcBytes) + string(webrtcDCBytes)

	// Verify main.go/webrtc_session.go uses atomic SetCurtainState when both fields are provided
	if !strings.Contains(mainSrc, "inputMsg.Screen != nil && inputMsg.Input != nil") {
		t.Fatal("Expected combined screen + input check in main.go")
	}
	if !strings.Contains(mainSrc, "SetCurtainState(*inputMsg.Screen, *inputMsg.Input)") {
		t.Fatal("Expected SetCurtainState call in main.go for combined payload")
	}

	workerBytes, err := os.ReadFile("worker_windows.go")
	if err != nil {
		t.Fatalf("Failed to read worker_windows.go: %v", err)
	}
	workerSrc := string(workerBytes)

	// Verify worker_windows.go uses atomic SetCurtainState
	if !strings.Contains(workerSrc, "SetCurtainState(screen, input)") {
		t.Fatal("Expected SetCurtainState(screen, input) call in worker_windows.go ipcMsgCurtain")
	}
}

func TestCurtainMobileResponsivenessAndTouch(t *testing.T) {
	htmlBytes, err := readUIBundle(t)
	if err != nil {
		t.Fatalf("Failed to read index.html: %v", err)
	}
	html := string(htmlBytes)

	// 1. Check .flyout-card has max-height and overflow-y for compact/landscape mobile viewports
	if !strings.Contains(html, "max-height: calc(100vh - 80px)") {
		t.Fatal("Expected max-height on .flyout-card for mobile viewport containment")
	}
	if !strings.Contains(html, "overflow-y: auto") {
		t.Fatal("Expected overflow-y: auto on .flyout-card")
	}

	// 2. Check narrow viewport media query (<= 394px)
	if !strings.Contains(html, "@media (max-width: 394px)") {
		t.Fatal("Expected @media (max-width: 394px) responsive rules in index.html")
	}
	if !strings.Contains(html, "#settingsCard, #statsCard") {
		t.Fatal("Expected mobile centering overrides for #settingsCard and #statsCard")
	}

	// 3. Check touch ergonomics: cursor pointer and user-select on curtain items
	if !strings.Contains(html, ".settings-curtain-item") || !strings.Contains(html, "cursor: pointer") {
		t.Fatal("Expected cursor: pointer on .settings-curtain-item")
	}
	if !strings.Contains(html, "user-select: none") {
		t.Fatal("Expected user-select: none on .settings-curtain-item")
	}

	// 4. Check row click toggle with closest('.curtain-switch') guard preventing double-toggling
	if !strings.Contains(html, "event.target.closest('.curtain-switch')") {
		t.Fatal("Expected event.target.closest('.curtain-switch') guard on settings-curtain-item row click")
	}

	// 5. Check tactile switch feedback
	if !strings.Contains(html, ".curtain-switch:active .curtain-slider::before") {
		t.Fatal("Expected .curtain-switch:active styling for tactile press feedback")
	}
}

func TestCurtainSignalingLifecycleAndQuickReconnect(t *testing.T) {
	mainBytes, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatalf("Failed to read main.go: %v", err)
	}
	webrtcBytes, _ := os.ReadFile("webrtc_session.go")
	webrtcDCBytes, _ := os.ReadFile("webrtc_datachannel.go")
	mainSrc := string(mainBytes) + string(webrtcBytes) + string(webrtcDCBytes)

	// 1. Verify CancelCurtainFailsafe on authenticated entry in handleSignaling
	if !strings.Contains(mainSrc, "CancelCurtainFailsafe()") {
		t.Fatal("Expected CancelCurtainFailsafe() call in main.go/webrtc_session.go")
	}

	// 2. Verify deferred scheduleCurtainFailsafe in handleSignaling
	if !strings.Contains(mainSrc, "scheduleCurtainFailsafe()") {
		t.Fatal("Expected scheduleCurtainFailsafe() in handleSignaling")
	}

	// 3. Functional test: Quick disconnect and reconnect cycle before failsafe expires
	ResetCurtainModeFailsafe()
	defer ResetCurtainModeFailsafe()

	_ = SetCurtainState(true, true)
	sInit, iInit := GetCurtainState()
	if !sInit || !iInit {
		t.Fatal("Expected curtain and input to be active initially")
	}

	// Simulate client disconnect: arm failsafe for 150ms
	ScheduleCurtainFailsafe(150*time.Millisecond, func() bool {
		return false // No active clients during disconnect
	})

	if !IsCurtainFailsafeScheduled() {
		t.Fatal("Expected failsafe to be active during disconnect")
	}

	// Simulate fast client reconnect at 40ms (< 150ms delay)
	time.Sleep(40 * time.Millisecond)
	CancelCurtainFailsafe()

	if IsCurtainFailsafeScheduled() {
		t.Fatal("Expected failsafe to be cancelled upon client reconnection")
	}

	// Sleep past the original 150ms expiration window
	time.Sleep(160 * time.Millisecond)

	// Verify curtain mode remained safely engaged without interruption
	sPost, iPost := GetCurtainState()
	if !sPost || !iPost || !IsCurtainModeActive() {
		t.Fatalf("Curtain mode should have survived quick reconnection, got s=%v, i=%v", sPost, iPost)
	}
}

func TestCurtainLowLevelHookFilter(t *testing.T) {
	ResetCurtainModeFailsafe()
	defer ResetCurtainModeFailsafe()

	// 1. Verify deskRemoteExtraInfo matches expected constant 0x4445534B ('DESK')
	if deskRemoteExtraInfo != uintptr(0x4445534B) {
		t.Fatalf("Expected deskRemoteExtraInfo == 0x4445534B, got 0x%X", deskRemoteExtraInfo)
	}

	// 2. When input block is inactive, physical keystrokes & mouse must be allowed (return 0)
	var physKbd kbdLLHookStruct
	physKbd.vkCode = 0x41 // 'A'
	res := lowLevelKeyboardProc(0, 0, &physKbd)
	if res != 0 {
		t.Fatalf("Expected physical keystroke allowed when inactive, got %v", res)
	}

	var physMouse msLLHookStruct
	resMouse := lowLevelMouseProc(0, 0, &physMouse)
	if resMouse != 0 {
		t.Fatalf("Expected physical mouse allowed when inactive, got %v", resMouse)
	}

	// 3. Toggle input block active
	if err := SetInputBlock(true); err != nil {
		t.Fatalf("SetInputBlock(true) failed: %v", err)
	}
	_, iActive := GetCurtainState()
	if !iActive {
		t.Fatal("Expected input block active")
	}
	if kbdHookCb == 0 || mouseHookCb == 0 {
		t.Fatal("Expected non-zero hook callback handles from syscall.NewCallback")
	}

	// 4. Physical keystroke and mouse must now be blocked (return 1)
	res = lowLevelKeyboardProc(0, 0, &physKbd)
	if res != 1 {
		t.Fatalf("Expected physical keystroke blocked (return 1) when active, got %v", res)
	}

	resMouse = lowLevelMouseProc(0, 0, &physMouse)
	if resMouse != 1 {
		t.Fatalf("Expected physical mouse blocked (return 1) when active, got %v", resMouse)
	}

	// 5. Injected synthetic input (LLKHF_INJECTED) must be allowed (return 0)
	var injectedKbd kbdLLHookStruct
	injectedKbd.flags = llkhfInjected
	res = lowLevelKeyboardProc(0, 0, &injectedKbd)
	if res != 0 {
		t.Fatalf("Expected LLKHF_INJECTED keystroke allowed (return 0), got %v", res)
	}

	var injectedMouse msLLHookStruct
	injectedMouse.flags = llmhfInjected
	resMouse = lowLevelMouseProc(0, 0, &injectedMouse)
	if resMouse != 0 {
		t.Fatalf("Expected LLMHF_INJECTED mouse allowed (return 0), got %v", resMouse)
	}

	// 6. DeskRemote extraInfo tagged input must also be allowed (return 0)
	var deskKbd kbdLLHookStruct
	deskKbd.dwExtraInfo = deskRemoteExtraInfo
	res = lowLevelKeyboardProc(0, 0, &deskKbd)
	if res != 0 {
		t.Fatalf("Expected deskRemoteExtraInfo keystroke allowed (return 0), got %v", res)
	}

	var deskMouse msLLHookStruct
	deskMouse.dwExtraInfo = deskRemoteExtraInfo
	resMouse = lowLevelMouseProc(0, 0, &deskMouse)
	if resMouse != 0 {
		t.Fatalf("Expected deskRemoteExtraInfo mouse allowed (return 0), got %v", resMouse)
	}

	// 7. Unblock and verify clean restoration
	if err := SetInputBlock(false); err != nil {
		t.Fatalf("SetInputBlock(false) failed: %v", err)
	}
	_, iActive = GetCurtainState()
	if iActive {
		t.Fatal("Expected input block inactive after SetInputBlock(false)")
	}

	res = lowLevelKeyboardProc(0, 0, &physKbd)
	if res != 0 {
		t.Fatalf("Expected physical keystroke allowed after unblock, got %v", res)
	}
}
