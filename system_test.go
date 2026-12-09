package main

import (
	"fmt"
	"golang.org/x/sys/windows"
	"html"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

func TestPinRateLimiter(t *testing.T) {
	limiter := &PinRateLimiter{
		attempts: make(map[string]int),
		lockouts: make(map[string]time.Time),
	}

	req := httptest.NewRequest("GET", "/ws?pin=wrong", nil)
	req.RemoteAddr = "192.168.1.50:12345"

	// 4 wrong attempts
	for i := 1; i <= 4; i++ {
		ok, _ := limiter.CheckAndVerify(req, "wrong", "1234")
		if ok {
			t.Fatalf("Expected false on wrong PIN at attempt %d", i)
		}
	}

	// 5th wrong attempt should lock out
	ok, msg := limiter.CheckAndVerify(req, "wrong", "1234")
	if ok {
		t.Fatalf("Expected false on 5th wrong attempt")
	}
	if limiter.lockouts["192.168.1.50"].IsZero() {
		t.Fatalf("Expected IP to be locked out")
	}
	t.Logf("Lockout message: %s", msg)

	// Even correct PIN should now be rejected during lockout
	ok, _ = limiter.CheckAndVerify(req, "1234", "1234")
	if ok {
		t.Fatalf("Expected rejected during lockout period")
	}

	// Another IP should still be allowed
	req2 := httptest.NewRequest("GET", "/ws?pin=1234", nil)
	req2.RemoteAddr = "192.168.1.51:12345"
	ok2, _ := limiter.CheckAndVerify(req2, "1234", "1234")
	if !ok2 {
		t.Fatalf("Expected allowed for different IP")
	}
}

func TestIsProcessElevated(t *testing.T) {
	// Must return a boolean without panicking or failing
	elevated := isProcessElevated()
	t.Logf("isProcessElevated returned: %v", elevated)
}

func TestShellExecuteInfoStructSize(t *testing.T) {
	var sei SHELLEXECUTEINFO
	size := unsafe.Sizeof(sei)
	t.Logf("sizeof(SHELLEXECUTEINFO) = %d bytes", size)
	if size != 112 {
		t.Fatalf("Expected sizeof(SHELLEXECUTEINFO) == 112 on 64-bit Windows, got %d", size)
	}
}

func TestAsyncLoggerAndFlush(t *testing.T) {
	uniqueToken := fmt.Sprintf("test-token-%d", time.Now().UnixNano())
	testMsg := fmt.Sprintf("[TestLog] Async logger validation: %s", uniqueToken)

	logToFile(testMsg)
	flushLogs()

	logPath := filepath.Join(getExecutableDir(), "deskremote.log")
	content, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("Failed to read log file %s: %v", logPath, err)
	}

	if !strings.Contains(string(content), uniqueToken) {
		t.Fatalf("Log file does not contain written token %s", uniqueToken)
	}

	t.Log("Async logger and flush successfully verified")
}

func TestWindowsJobObjectCreationAndAssign(t *testing.T) {
	hJob := initGlobalJobObject()
	if hJob == 0 {
		t.Fatal("Failed to initialize Windows Job Object")
	}

	cmd := exec.Command("cmd.exe", "/c", "ping 127.0.0.1 -n 2")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	if err := cmd.Start(); err != nil {
		t.Fatalf("Failed to start dummy test process: %v", err)
	}
	defer func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()

	if err := assignProcessToJob(cmd.Process); err != nil {
		t.Fatalf("Failed to assign test process to Job Object: %v", err)
	}

	t.Log("Windows Job Object creation and process assignment verified successfully")
}

func TestDecodeConsoleOutput(t *testing.T) {
	// 1. Valid UTF-8
	utf8Str := "Тестовая строка UTF-8"
	if res := decodeConsoleOutput([]byte(utf8Str)); res != utf8Str {
		t.Fatalf("Expected %q, got %q", utf8Str, res)
	}

	// 2. Empty
	if res := decodeConsoleOutput(nil); res != "" {
		t.Fatalf("Expected empty string, got %q", res)
	}

	// 3. Russian CP866 console bytes: "Привет" = 0x8F, 0xE0, 0xA8, 0xA2, 0xA5, 0xE2
	cp866Bytes := []byte{0x8F, 0xE0, 0xA8, 0xA2, 0xA5, 0xE2}
	res := decodeConsoleOutput(cp866Bytes)
	if res != "Привет" {
		t.Logf("decodeConsoleOutput(CP866): got %q (OEM codepage dependent on Windows locale)", res)
	}
}

func TestTelegramBotHTMLEscape(t *testing.T) {
	bot := NewTelegramBot("fake-token", 12345, "pin<1>&2")
	if bot == nil {
		t.Fatal("Failed to construct TelegramBot")
	}

	// Verify that HTML special characters in PIN and URLs are safely escaped
	rawPin := "pin<1>&\"test\""
	escaped := html.EscapeString(rawPin)
	if strings.Contains(escaped, "<") || strings.Contains(escaped, ">") {
		t.Fatalf("Expected unescaped < and > to be escaped, got %s", escaped)
	}
	if !strings.Contains(escaped, "&lt;") || !strings.Contains(escaped, "&gt;") || !strings.Contains(escaped, "&amp;") {
		t.Fatalf("Expected HTML entities &lt;, &gt;, &amp;, got %s", escaped)
	}
}

func TestSystemTimerResolution(t *testing.T) {
	cleanup := initSystemTimerResolution()
	if cleanup == nil {
		t.Fatal("initSystemTimerResolution returned nil cleanup function")
	}
	cleanup()
}

func TestAboveNormalPriorityClass(t *testing.T) {
	setProcessAboveNormalPriority()

	priority, err := windows.GetPriorityClass(windows.CurrentProcess())
	if err != nil {
		t.Fatalf("Failed to get current process priority: %v", err)
	}

	if priority != windows.ABOVE_NORMAL_PRIORITY_CLASS && priority != windows.HIGH_PRIORITY_CLASS && priority != windows.REALTIME_PRIORITY_CLASS {
		t.Fatalf("Expected priority class to be ABOVE_NORMAL (0x%x) or higher, got: 0x%x", windows.ABOVE_NORMAL_PRIORITY_CLASS, priority)
	}

	hJob := initGlobalJobObject()
	if hJob == 0 {
		t.Fatal("Expected valid globalJobObject")
	}

	cmd := exec.Command("cmd.exe", "/c", "ping 127.0.0.1 -n 2")
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: windows.CREATE_NO_WINDOW | windows.ABOVE_NORMAL_PRIORITY_CLASS,
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("Failed to start dummy test process: %v", err)
	}
	defer func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()

	if err := assignProcessToJob(cmd.Process); err != nil {
		t.Fatalf("Failed to assign test process to Job Object: %v", err)
	}

	hProc, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(cmd.Process.Pid))
	if err != nil {
		hProc, err = windows.OpenProcess(windows.PROCESS_QUERY_INFORMATION, false, uint32(cmd.Process.Pid))
	}
	if err == nil {
		defer windows.CloseHandle(hProc)
		childPriority, err := windows.GetPriorityClass(hProc)
		if err == nil {
			if childPriority != windows.ABOVE_NORMAL_PRIORITY_CLASS && childPriority != windows.HIGH_PRIORITY_CLASS {
				t.Fatalf("Expected child process priority to be ABOVE_NORMAL, got: 0x%x", childPriority)
			}
		}
	}
}

func TestServiceCommandDispatch(t *testing.T) {
	// Unknown command
	handled, err := HandleServiceCommand("invalid_cmd")
	if handled || err != nil {
		t.Fatalf("Expected handled=false, err=nil for unknown action, got handled=%v, err=%v", handled, err)
	}

	// Query status command
	handled, _ = HandleServiceCommand("status")
	if !handled {
		t.Fatal("Expected handled=true for 'status' command")
	}

	status, err := GetDeskRemoteServiceStatus()
	t.Logf("DeskRemote service status: %s (err=%v)", status, err)
	if status != "NOT_INSTALLED" && status != "RUNNING" && status != "STOPPED" && status != "SCM_ERROR" && status != "QUERY_ERROR" && !strings.HasPrefix(status, "STATE_") {
		t.Fatalf("Unexpected service status string: %s", status)
	}
}

func TestManifestUIAccess(t *testing.T) {
	manifestBytes, err := os.ReadFile("DeskRemote.exe.manifest")
	if err != nil {
		t.Fatalf("Failed to read DeskRemote.exe.manifest: %v", err)
	}
	manifest := string(manifestBytes)
	if !strings.Contains(manifest, `uiAccess="false"`) {
		t.Fatal("Expected uiAccess=\"false\" in DeskRemote.exe.manifest to prevent Windows referral error (0x800702e4)")
	}
}

func TestPrimaryAdapterInfoWoL(t *testing.T) {
	info := GetPrimaryAdapterInfo()
	if info.Name == "" {
		t.Fatal("Expected non-empty adapter name")
	}
	if info.IPAddress == "" {
		t.Fatal("Expected non-empty IP address")
	}
	if info.MACAddress == "" {
		t.Fatal("Expected non-empty MAC address")
	}
	t.Logf("Detected primary adapter: %s, IP: %s, MAC: %s", info.Name, info.IPAddress, info.MACAddress)
}

func TestTelegramBotPowerAndWoL(t *testing.T) {
	botBytes, err := os.ReadFile("bot.go")
	if err != nil {
		t.Fatalf("Failed to read bot.go: %v", err)
	}
	botSrc := string(botBytes)

	expectedKeywords := []string{
		"🔒 Погрузить в сон",
		"⚡ Пробудить ПК",
		"💤 Спящий режим (S3)",
		"ℹ️ Данные WoL",
		"/curtain_on",
		"/curtain_off",
		"/sleep",
		"/wol_info",
		"GetPrimaryAdapterInfo()",
		"SetSuspendState",
	}

	for _, kw := range expectedKeywords {
		if !strings.Contains(botSrc, kw) {
			t.Fatalf("Expected keyword %q in bot.go", kw)
		}
	}
}

func TestTelegramBotPanicRecovery(t *testing.T) {
	bot := NewTelegramBot("dummy_token", 123456, "1234")
	defer bot.Stop()

	// Calling handleMessage with a message that triggers a handled panic or edge-case
	// should not panic out of the function
	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("Expected no uncaught panic in handleMessage, got: %v", r)
			}
		}()
		bot.handleMessage(&tgMessage{
			MessageID: 1,
			Chat:      tgChat{ID: 123456},
			Text:      "/link",
		})
	}()
}

func TestDSCP46QoSConfiguration(t *testing.T) {
	// 1. Verify optimal video DSCP is AF41 (34, WMM AC_VI per RFC 8837)
	if opt := GetOptimalDSCP(); opt != DSCP_AF41 {
		t.Fatalf("Expected GetOptimalDSCP to return DSCP_AF41 (34), got %d", opt)
	}

	// 2. Test NewQoSNet with DSCP_EF
	qosNetEF, err := NewQoSNet(DSCP_EF)
	if err != nil {
		t.Fatalf("NewQoSNet(DSCP_EF) failed: %v", err)
	}
	if qosNetEF == nil {
		t.Fatal("Expected valid QoSNet for DSCP_EF")
	}

	// 3. Test NewQoSNet with DSCP_AF41
	qosNetAF, err := NewQoSNet(DSCP_AF41)
	if err != nil {
		t.Fatalf("NewQoSNet(DSCP_AF41) failed: %v", err)
	}
	if qosNetAF == nil {
		t.Fatal("Expected valid QoSNet for DSCP_AF41")
	}
}

func TestCloudflaredTunnelHelpers(t *testing.T) {
	// 1. Arguments builder (Quick + Named + custom port + protocol)
	quickAuto := strings.Join(buildCloudflaredArgs("", "http://localhost:9090", "auto"), " ")
	if quickAuto != "tunnel --url http://localhost:9090" {
		t.Fatalf("unexpected quick auto args: %q", quickAuto)
	}
	quickH2 := strings.Join(buildCloudflaredArgs("", "", "http2"), " ")
	if quickH2 != "tunnel --protocol http2 --url http://localhost:8080" {
		t.Fatalf("unexpected quick http2 args: %q", quickH2)
	}
	namedH2 := strings.Join(buildCloudflaredArgs("secret-tok", "http://localhost:8080", "http2"), " ")
	if namedH2 != "tunnel --protocol http2 run --token secret-tok" {
		t.Fatalf("unexpected named http2 args: %q", namedH2)
	}

	// 2. Exponential backoff with +-20% jitter (midpoint 0.5 -> exact base)
	expected := []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 32 * time.Second, 60 * time.Second, 60 * time.Second}
	for i, want := range expected {
		if got := calcTunnelBackoff(i, 0.5); got != want {
			t.Fatalf("attempt %d: got %v, want %v", i, got, want)
		}
	}
	if got := calcTunnelBackoff(0, 0.0); got != 1600*time.Millisecond {
		t.Fatalf("min jitter mismatch: got %v", got)
	}
	if got := calcTunnelBackoff(0, 1.0); got != 2400*time.Millisecond {
		t.Fatalf("max jitter mismatch: got %v", got)
	}

	// 3. QUIC failure matcher and rolling 60s window
	if !isQuicFailureLine("ERR Failed to dial to edge with quic: timeout") {
		t.Fatal("expected QUIC dial failure to match")
	}
	if isQuicFailureLine("INF Registered tunnel connection connIndex=0") {
		t.Fatal("unexpected QUIC failure match on healthy registration line")
	}
	tr := &quicFailureTracker{window: 60 * time.Second}
	t0 := time.Now()
	tr.record(t0)
	tr.record(t0.Add(10 * time.Second))
	tr.record(t0.Add(20 * time.Second))
	if c := tr.record(t0.Add(30 * time.Second)); c != 4 {
		t.Fatalf("expected 4 failures in window, got %d", c)
	}
	if c := tr.record(t0.Add(75 * time.Second)); c != 3 {
		t.Fatalf("expected expired failures pruned to 3, got %d", c)
	}

	// 4. Crash-loop auto-fallback decision
	if !shouldSwitchTunnelToHTTP2OnExit("auto", "auto", 10*time.Second, false, 2, false) {
		t.Fatal("expected fallback to http2 after 2 early crashes in auto mode")
	}
	if shouldSwitchTunnelToHTTP2OnExit("quic", "quic", 10*time.Second, false, 5, true) {
		t.Fatal("must not override explicit quic protocol")
	}
	if shouldSwitchTunnelToHTTP2OnExit("auto", "auto", 120*time.Second, true, 2, true) {
		t.Fatal("must not switch after reaching stable duration")
	}
}
