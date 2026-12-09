package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf16"

	"golang.org/x/sys/windows"
)

func TestWorkerIPCProtocol(t *testing.T) {
	// Test empty payload
	var buf bytes.Buffer
	err := writeIPC(&buf, ipcMsgPing, nil)
	if err != nil {
		t.Fatalf("writeIPC failed for empty payload: %v", err)
	}
	msgType, payload, err := readIPC(&buf)
	if err != nil {
		t.Fatalf("readIPC failed for empty payload: %v", err)
	}
	if msgType != ipcMsgPing || len(payload) != 0 {
		t.Fatalf("unexpected message: type=%d, len=%d", msgType, len(payload))
	}

	// Test large video frame payload
	buf.Reset()
	sampleData := make([]byte, 65536)
	for i := range sampleData {
		sampleData[i] = byte(i % 256)
	}
	err = writeIPC(&buf, ipcMsgVideoSample, sampleData)
	if err != nil {
		t.Fatalf("writeIPC failed for large payload: %v", err)
	}
	msgType, payload, err = readIPC(&buf)
	if err != nil {
		t.Fatalf("readIPC failed for large payload: %v", err)
	}
	if msgType != ipcMsgVideoSample || !bytes.Equal(payload, sampleData) {
		t.Fatalf("payload mismatch for large video frame")
	}

	// Test 16MB limit guard
	buf.Reset()
	var oversizeHdr [5]byte
	oversizeHdr[0] = ipcMsgVideoSample
	binary.BigEndian.PutUint32(oversizeHdr[1:5], 20*1024*1024)
	buf.Write(oversizeHdr[:])
	_, _, err = readIPC(&buf)
	if err == nil || !strings.Contains(err.Error(), "exceeds 16MB limit") {
		t.Fatalf("expected 16MB limit error, got: %v", err)
	}
}

func TestSessionManagerIPCWorkflow(t *testing.T) {
	sm, err := NewSessionManager()
	if err != nil {
		t.Fatalf("NewSessionManager failed: %v", err)
	}
	if sm.addr == "" || len(sm.token) != 32 {
		t.Fatalf("invalid SessionManager initialization: addr=%s, token=%s", sm.addr, sm.token)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sm.Start(ctx)
	defer sm.Stop()

	// 1. Invalid auth rejected
	badConn, err := net.Dial("tcp", sm.addr)
	if err != nil {
		t.Fatalf("Dial failed: %v", err)
	}
	_ = writeIPC(badConn, ipcMsgAuth, []byte("wrong_token_1234567890abcdef"))
	_, _, err = readIPC(badConn)
	if err == nil {
		t.Fatalf("expected connection close on invalid token")
	}
	badConn.Close()

	// 2. Valid auth accepted
	conn, err := net.Dial("tcp", sm.addr)
	if err != nil {
		t.Fatalf("Dial failed: %v", err)
	}
	defer conn.Close()

	if err := writeIPC(conn, ipcMsgAuth, []byte(sm.token)); err != nil {
		t.Fatalf("writeIPC auth failed: %v", err)
	}
	respType, _, err := readIPC(conn)
	if err != nil || respType != ipcMsgAuthOK {
		t.Fatalf("expected ipcMsgAuthOK, got type=%d, err=%v", respType, err)
	}

	time.Sleep(50 * time.Millisecond)
	if !sm.IsConnected() {
		t.Fatalf("expected sm.IsConnected() to be true")
	}

	// 3. Test service -> worker commands
	// StartCapture
	if err := sm.StartCapture(); err != nil {
		t.Fatalf("StartCapture failed: %v", err)
	}
	msgType, _, err := readIPC(conn)
	if err != nil || msgType != ipcMsgStartCapture {
		t.Fatalf("expected ipcMsgStartCapture, got type=%d, err=%v", msgType, err)
	}

	// SendQuality
	if err := sm.SendQuality(1920, 1080, 60); err != nil {
		t.Fatalf("SendQuality failed: %v", err)
	}
	msgType, qPayload, err := readIPC(conn)
	if err != nil || msgType != ipcMsgQuality || len(qPayload) != 12 {
		t.Fatalf("expected ipcMsgQuality with 12 bytes, got type=%d, len=%d", msgType, len(qPayload))
	}
	w := binary.BigEndian.Uint32(qPayload[0:4])
	h := binary.BigEndian.Uint32(qPayload[4:8])
	fps := binary.BigEndian.Uint32(qPayload[8:12])
	if w != 1920 || h != 1080 || fps != 60 {
		t.Fatalf("unexpected quality payload: %dx%d @ %d", w, h, fps)
	}

	// SendCursor
	if err := sm.SendCursor(true); err != nil {
		t.Fatalf("SendCursor failed: %v", err)
	}
	msgType, curPayload, err := readIPC(conn)
	if err != nil || msgType != ipcMsgCursor || len(curPayload) != 1 || curPayload[0] != 1 {
		t.Fatalf("expected ipcMsgCursor 1, got type=%d, payload=%v", msgType, curPayload)
	}

	// SendCurtain
	if err := sm.SendCurtain(true); err != nil {
		t.Fatalf("SendCurtain failed: %v", err)
	}
	msgType, curtainPayload, err := readIPC(conn)
	if err != nil || msgType != ipcMsgCurtain || len(curtainPayload) != 1 || curtainPayload[0] != 1 {
		t.Fatalf("expected ipcMsgCurtain 1, got type=%d, payload=%v", msgType, curtainPayload)
	}

	// RequestKeyframe
	if err := sm.RequestKeyframe(); err != nil {
		t.Fatalf("RequestKeyframe failed: %v", err)
	}
	msgType, _, err = readIPC(conn)
	if err != nil || msgType != ipcMsgKeyframeReq {
		t.Fatalf("expected ipcMsgKeyframeReq, got type=%d", msgType)
	}

	// SendInput
	inputData := []byte(`{"type":"key","code":"KeyA","state":"down"}`)
	if err := sm.SendInput(inputData); err != nil {
		t.Fatalf("SendInput failed: %v", err)
	}
	msgType, inPayload, err := readIPC(conn)
	if err != nil || msgType != ipcMsgInputData || !bytes.Equal(inPayload, inputData) {
		t.Fatalf("expected ipcMsgInputData, got type=%d", msgType)
	}

	// StopCapture
	if err := sm.StopCapture(); err != nil {
		t.Fatalf("StopCapture failed: %v", err)
	}
	msgType, _, err = readIPC(conn)
	if err != nil || msgType != ipcMsgStopCapture {
		t.Fatalf("expected ipcMsgStopCapture, got type=%d", msgType)
	}

	// 4. Test worker -> service video and audio samples
	videoSampleBuf := make([]byte, 8+4)
	binary.BigEndian.PutUint64(videoSampleBuf[0:8], uint64(time.Millisecond*16))
	copy(videoSampleBuf[8:], []byte{0x00, 0x00, 0x00, 0x01})
	if err := writeIPC(conn, ipcMsgVideoSample, videoSampleBuf); err != nil {
		t.Fatalf("writeIPC video sample failed: %v", err)
	}

	audioSampleBuf := make([]byte, 8+2)
	binary.BigEndian.PutUint64(audioSampleBuf[0:8], uint64(time.Millisecond*20))
	copy(audioSampleBuf[8:], []byte{0xFF, 0xEE})
	if err := writeIPC(conn, ipcMsgAudioSample, audioSampleBuf); err != nil {
		t.Fatalf("writeIPC audio sample failed: %v", err)
	}

	time.Sleep(50 * time.Millisecond)
}

func TestWriteIPCSampleRoundtrip(t *testing.T) {
	var buf bytes.Buffer
	testData := []byte("hevc_video_sample_frame_zero_alloc_payload_12345")
	dur := 33 * time.Millisecond

	if err := writeIPCSample(&buf, ipcMsgVideoSample, dur, testData); err != nil {
		t.Fatalf("writeIPCSample failed: %v", err)
	}

	msgType, payload, err := readIPC(&buf)
	if err != nil {
		t.Fatalf("readIPC failed: %v", err)
	}
	if msgType != ipcMsgVideoSample {
		t.Fatalf("expected msgType %d, got %d", ipcMsgVideoSample, msgType)
	}
	if len(payload) != 8+len(testData) {
		t.Fatalf("payload length mismatch: got %d, want %d", len(payload), 8+len(testData))
	}
	gotDur := time.Duration(binary.BigEndian.Uint64(payload[0:8]))
	if gotDur != dur {
		t.Fatalf("duration mismatch: got %v, want %v", gotDur, dur)
	}
	if !bytes.Equal(payload[8:], testData) {
		t.Fatalf("sample payload data mismatch")
	}
}

func TestBuildWorkerEnvBlock(t *testing.T) {
	testToken := "audit_token_test_secure_9876543210"
	// Passing invalid/empty token handle (0) should gracefully handle failure of CreateEnvironmentBlock and still return DESKREMOTE_IPC_TOKEN
	envSlice, flags, cleanup := buildWorkerEnvBlock(0, testToken)
	defer cleanup()

	if flags&windows.CREATE_UNICODE_ENVIRONMENT == 0 {
		t.Fatal("Expected CREATE_UNICODE_ENVIRONMENT flag")
	}
	if len(envSlice) < 2 {
		t.Fatalf("Expected non-empty envSlice, got len=%d", len(envSlice))
	}
	// Verify it ends with double null terminator
	if envSlice[len(envSlice)-1] != 0 || envSlice[len(envSlice)-2] != 0 {
		t.Fatalf("Expected double null termination at end of envBlock, got [%d, %d]",
			envSlice[len(envSlice)-2], envSlice[len(envSlice)-1])
	}

	// Convert UTF-16 back to string to verify token presence
	envStr := string(utf16.Decode(envSlice))
	expectedVar := "DESKREMOTE_IPC_TOKEN=" + testToken
	if !strings.Contains(envStr, expectedVar) {
		t.Fatalf("Expected %q in environment block string, got %q", expectedVar, envStr)
	}
}

func TestWindowsManagerAPI(t *testing.T) {
	// 1. Test ListActiveWindows
	wins := ListActiveWindows()
	t.Logf("Found %d active windows", len(wins))
	for i, w := range wins {
		t.Logf("Window #%d: HWND=0x%X, Title=%q, Process=%s, Iconic=%v, %dx%d, HasIcon=%v",
			i, w.HWND, w.Title, w.Process, w.IsIconic, w.Width, w.Height, len(w.Icon) > 0)
	}

	// 2. Test Thumbnail capture if any window exists
	if len(wins) > 0 {
		thumb, err := CaptureWindowThumbnail(uintptr(wins[0].HWND), 320)
		if err != nil {
			t.Logf("Thumbnail capture note for HWND 0x%X: %v", wins[0].HWND, err)
		} else {
			t.Logf("Thumbnail captured successfully: %d bytes", len(thumb))
		}
	}

	// 3. Test HTTP API with PIN auth
	globalCfgMu.Lock()
	savedGlobalCfg := globalCfg
	globalCfg = Config{PIN: "1234"}
	globalCfgMu.Unlock()
	defer func() {
		globalCfgMu.Lock()
		globalCfg = savedGlobalCfg
		globalCfgMu.Unlock()
	}()

	cfg := Config{PIN: "1234"}
	handler := setupHTTPRoutes(cfg)

	// Unauthorized request
	reqUnauth := httptest.NewRequest(http.MethodGet, "/api/windows", nil)
	rrUnauth := httptest.NewRecorder()
	handler.ServeHTTP(rrUnauth, reqUnauth)
	if rrUnauth.Code != http.StatusUnauthorized {
		t.Errorf("Expected 401 Unauthorized, got %d", rrUnauth.Code)
	}

	// Authorized request
	token, err := issueSessionToken()
	if err != nil {
		t.Fatalf("could not issue test session: %v", err)
	}
	defer revokeSessionToken(token)

	reqAuth := httptest.NewRequest(http.MethodGet, "/api/windows", nil)
	reqAuth.Header.Set("X-PIN", token)
	rrAuth := httptest.NewRecorder()
	handler.ServeHTTP(rrAuth, reqAuth)
	if rrAuth.Code != http.StatusOK {
		t.Errorf("Expected 200 OK, got %d", rrAuth.Code)
	}

	var parsedWins []WindowInfo
	if err := json.Unmarshal(rrAuth.Body.Bytes(), &parsedWins); err != nil {
		t.Errorf("Failed to unmarshal /api/windows response: %v", err)
	}
	t.Logf("HTTP /api/windows returned %d items", len(parsedWins))

	// Test Action Endpoint
	actionPayload := []byte(`{"action":"activate","hwnd":12345}`)
	reqAction := httptest.NewRequest(http.MethodPost, "/api/windows/action", bytes.NewReader(actionPayload))
	reqAction.Header.Set("X-PIN", token)
	rrAction := httptest.NewRecorder()
	handler.ServeHTTP(rrAction, reqAction)
	if rrAction.Code != http.StatusOK {
		t.Errorf("Expected 200 OK for /api/windows/action, got %d", rrAction.Code)
	}
}

func TestWorkerIPCPresetDispatch(t *testing.T) {
	// Verify ipcMsgPreset opcode is 0x27
	if ipcMsgPreset != 0x27 {
		t.Fatalf("Expected ipcMsgPreset = 0x27, got 0x%02X", ipcMsgPreset)
	}

	// Test simulated IPC message serialization & processing
	testPresets := []string{"balanced", "quality", "high", "eco", "auto", "fast"}
	for _, p := range testPresets {
		buf := make([]byte, 1+len(p))
		buf[0] = ipcMsgPreset
		copy(buf[1:], p)

		// Parse opcode and payload
		opcode := buf[0]
		if opcode != ipcMsgPreset {
			t.Fatalf("Opcode mismatch: expected 0x%02X, got 0x%02X", ipcMsgPreset, opcode)
		}
		extractedPreset := string(buf[1:])
		if extractedPreset != p {
			t.Fatalf("Preset extracted mismatch: expected %q, got %q", p, extractedPreset)
		}

		broadcaster.SetQualityPreset(extractedPreset)
		if broadcaster.GetQualityPreset() != p {
			t.Fatalf("Broadcaster preset mismatch after IPC: expected %q, got %q", p, broadcaster.GetQualityPreset())
		}
	}
}

func TestCallbackLeakPrevention(t *testing.T) {
	// Prior to fix CRIT-01, syscall.NewCallback was called on every ListActiveWindows call.
	// In Go runtime, the callback table has a hard limit of 2000 entries.
	// Exceeding 2000 calls triggered 'runtime: callback table full' fatal panic.
	// This test iterates 2100 times to verify callback reuse and no panic/leak.
	for i := 0; i < 2100; i++ {
		_ = ListActiveWindows()
	}
	t.Log("ListActiveWindows called 2100 times successfully without callback table overflow")
}

func TestIPCSafeWriteConcurrency(t *testing.T) {
	// Test CRIT-02: verify writeMu prevents concurrent interleave of header and payload in safeWrite
	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()
	defer serverConn.Close()

	sm := &SessionManager{
		conn:      clientConn,
		connected: true,
	}

	payloadCount := 100
	payloadData := []byte("concurrency-ipc-payload-test-data")

	var wg sync.WaitGroup
	wg.Add(payloadCount)

	// Reader goroutine reads frames and verifies header/payload integrity
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		for i := 0; i < payloadCount; i++ {
			msgType, data, err := readIPC(serverConn)
			if err != nil {
				t.Errorf("readIPC error at index %d: %v", i, err)
				return
			}
			if msgType != ipcMsgInputData {
				t.Errorf("Unexpected IPC message type: 0x%02X, want 0x%02X", msgType, ipcMsgInputData)
			}
			if !bytes.Equal(data, payloadData) {
				t.Errorf("Corrupted payload received: %q, want %q", string(data), string(payloadData))
			}
		}
	}()

	// Concurrent writers
	for i := 0; i < payloadCount; i++ {
		go func() {
			defer wg.Done()
			_ = sm.safeWrite(ipcMsgInputData, payloadData)
		}()
	}

	wg.Wait()
	select {
	case <-readDone:
	case <-time.After(5 * time.Second):
		t.Fatal("Timeout waiting for IPC concurrent reads to complete")
	}
	t.Log("IPCSafeWriteConcurrency verified: 100 concurrent safeWrite frames read without corruption")
}

func TestWindowManagerCachingAndParallelism(t *testing.T) {
	wins := ListActiveWindows()
	if len(wins) == 0 {
		t.Skip("No active windows found to test thumbnail caching")
	}

	// 1. Verify globalIconCache caching and negative caching
	testNonexistent := "C:\\nonexistent_test_app_42.exe"
	res1 := ExtractAppIconAsPNG(testNonexistent)
	if res1 != "" {
		t.Fatalf("Expected empty string for non-existent exe, got %s", res1)
	}
	globalIconCacheMu.RLock()
	cachedVal, exists := globalIconCache[testNonexistent]
	globalIconCacheMu.RUnlock()
	if !exists || cachedVal != "" {
		t.Fatalf("Expected negative cache entry in globalIconCache, exists=%v, val=%q", exists, cachedVal)
	}
	res2 := ExtractAppIconAsPNG(testNonexistent)
	if res2 != "" {
		t.Fatalf("Expected cached empty string, got %s", res2)
	}

	for _, w := range wins {
		if w.Process != "" && len(w.Icon) > 0 {
			globalIconCacheMu.RLock()
			cacheSize := len(globalIconCache)
			globalIconCacheMu.RUnlock()
			if cacheSize > 0 {
				t.Logf("globalIconCache contains %d icons", cacheSize)
				break
			}
		}
	}

	// 2. Verify thumbnail caching
	targetHwnd := uintptr(wins[0].HWND)
	thumb1, err1 := CaptureWindowThumbnail(targetHwnd, 300)
	if err1 != nil {
		t.Skipf("CaptureWindowThumbnail failed for HWND %v: %v", targetHwnd, err1)
	}
	thumb2, err2 := CaptureWindowThumbnail(targetHwnd, 300)
	if err2 != nil {
		t.Fatalf("Second CaptureWindowThumbnail failed: %v", err2)
	}
	if !bytes.Equal(thumb1, thumb2) {
		t.Fatal("Expected second thumbnail call to return identical cached data")
	}

	// 3. Verify parallel thumbnail captures
	hwnds := make([]uintptr, 0, len(wins))
	for _, w := range wins {
		hwnds = append(hwnds, uintptr(w.HWND))
	}
	parallelResults := CaptureWindowThumbnailsParallel(hwnds, 200)
	t.Logf("CaptureWindowThumbnailsParallel captured %d/%d thumbnails concurrently", len(parallelResults), len(hwnds))
}
