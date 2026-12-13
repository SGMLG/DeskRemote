package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestCheckOriginSecurity(t *testing.T) {
	tests := []struct {
		name     string
		origin   string
		host     string
		expected bool
	}{
		{"empty origin", "", "192.168.1.50:8080", true},
		{"matching origin and host", "http://192.168.1.50:8080", "192.168.1.50:8080", true},
		{"matching origin and host diff port", "https://deskremote.trycloudflare.com", "deskremote.trycloudflare.com:443", true},
		{"cross origin attacker trycloudflare", "https://attacker.trycloudflare.com", "victim.trycloudflare.com", false},
		{"external attacker to LAN", "https://evil.com", "192.168.1.50:8080", false},
		{"external attacker to localhost", "https://evil.com", "localhost:8080", false},
		{"different localhost host blocked", "http://localhost:3000", "127.0.0.1:8080", false},
		{"different LAN host blocked", "http://192.168.1.20:3000", "192.168.1.50:8080", false},
		{"LAN to localhost blocked", "http://192.168.1.20:3000", "127.0.0.1:8080", false},
		{"LAN to localhost domain blocked", "http://192.168.1.20:3000", "localhost:8080", false},
		{"named tunnel cross origin blocked", "https://evil.com", "custom-tunnel.domain.com", false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest("GET", "/ws", nil)
			req.Host = tc.host
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			allowed := upgrader.CheckOrigin(req)
			if allowed != tc.expected {
				t.Fatalf("CheckOrigin failed for %s: origin=%q, host=%q; got %v, want %v",
					tc.name, tc.origin, tc.host, allowed, tc.expected)
			}
		})
	}
}

func TestRateLimiterTTL(t *testing.T) {
	limiter := &PinRateLimiter{
		attempts:     make(map[string]int),
		attemptTimes: make(map[string]time.Time),
		lockouts:     make(map[string]time.Time),
	}

	req := httptest.NewRequest("GET", "/ws?pin=wrong", nil)
	req.RemoteAddr = "10.0.0.99:12345"

	// 1 wrong attempt
	limiter.CheckAndVerify(req, "wrong", "1234")
	if limiter.attempts["10.0.0.99"] != 1 {
		t.Fatalf("Expected 1 attempt recorded")
	}
	if limiter.attemptTimes["10.0.0.99"].IsZero() {
		t.Fatalf("Expected attemptTimes to be set")
	}

	// 1. Test background worker cleanup
	limiter.mu.Lock()
	now := time.Now().Add(15 * time.Minute)
	for ip, tTime := range limiter.attemptTimes {
		if now.Sub(tTime) > 10*time.Minute {
			delete(limiter.attempts, ip)
			delete(limiter.attemptTimes, ip)
		}
	}
	limiter.mu.Unlock()

	if _, exists := limiter.attempts["10.0.0.99"]; exists {
		t.Fatal("Expected expired attempts to be pruned by TTL")
	}

	// 2. Test on-demand TTL reset in CheckAndVerify without waiting for ticker
	limiter.CheckAndVerify(req, "wrong", "1234")
	if limiter.attempts["10.0.0.99"] != 1 {
		t.Fatalf("Expected 1 attempt recorded for new try")
	}
	// Artificially age the attempt timestamp by 11 minutes
	limiter.mu.Lock()
	limiter.attemptTimes["10.0.0.99"] = time.Now().Add(-11 * time.Minute)
	limiter.mu.Unlock()

	// Next attempt should detect expired TTL, prune old attempt, and start fresh at attempt 1
	limiter.CheckAndVerify(req, "wrong", "1234")
	if count := limiter.attempts["10.0.0.99"]; count != 1 {
		t.Fatalf("Expected attempt count reset to 1 after TTL expiration, got %d", count)
	}
}

func TestCSPHeaderContainsWS(t *testing.T) {
	handler := securityHeadersMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/", nil)
	handler.ServeHTTP(rec, req)

	csp := rec.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "ws:") {
		t.Fatalf("Expected CSP to include 'ws:' scheme for HTTP LAN access, got: %s", csp)
	}
}

func TestClientIPRateLimitProtection(t *testing.T) {
	// 1. Direct connection to localhost without CF-Ray header (trying to spoof CF-Connecting-IP)
	reqSpoofed := httptest.NewRequest("GET", "/ws", nil)
	reqSpoofed.RemoteAddr = "127.0.0.1:54321"
	reqSpoofed.Header.Set("CF-Connecting-IP", "198.51.100.99")
	ip := getClientIP(reqSpoofed)
	if ip != "127.0.0.1" {
		t.Fatalf("Expected spoofed CF-Connecting-IP to be ignored without CF-Ray, got %q", ip)
	}

	// 2. Legitimate Cloudflare Tunnel request with CF-Ray header
	reqCF := httptest.NewRequest("GET", "/ws", nil)
	reqCF.RemoteAddr = "127.0.0.1:54321"
	reqCF.Header.Set("CF-Ray", "8c1234567890abcd-AMS")
	reqCF.Header.Set("CF-Connecting-IP", "198.51.100.99")
	ipCF := getClientIP(reqCF)
	if ipCF != "198.51.100.99" {
		t.Fatalf("Expected valid CF-Connecting-IP with CF-Ray to be trusted, got %q", ipCF)
	}

	// 3. Invalid IP syntax in CF-Connecting-IP
	reqInvalid := httptest.NewRequest("GET", "/ws", nil)
	reqInvalid.RemoteAddr = "127.0.0.1:54321"
	reqInvalid.Header.Set("CF-Ray", "8c1234567890abcd-AMS")
	reqInvalid.Header.Set("CF-Connecting-IP", "invalid_ip_string; DROP TABLE")
	ipInvalid := getClientIP(reqInvalid)
	if ipInvalid != "127.0.0.1" {
		t.Fatalf("Expected invalid IP syntax to fallback to RemoteAddr 127.0.0.1, got %q", ipInvalid)
	}
}

func TestConfigAPI(t *testing.T) {
	// Preserve existing on-disk config so tests never overwrite user settings
	origDiskCfg := loadConfig()
	testPIN := "9876"
	globalCfgMu.Lock()
	origGlobalCfg := globalCfg
	globalCfg = Config{
		PIN:          testPIN,
		TunnelToken:  "original_tunnel_token",
		TURNServer:   "turn:turn.example.com:3478",
		TURNUsername: "testuser",
		TURNPassword: "secretpassword",
	}
	globalCfgMu.Unlock()
	defer func() {
		globalCfgMu.Lock()
		globalCfg = origGlobalCfg
		globalCfgMu.Unlock()
		saveConfig(origDiskCfg)
	}()
	sessionToken, err := issueSessionToken()
	if err != nil {
		t.Fatalf("could not issue test session: %v", err)
	}
	defer revokeSessionToken(sessionToken)

	// 1. GET /api/config without PIN -> 401 Unauthorized
	reqNoAuth := httptest.NewRequest("GET", "/api/config", nil)
	recNoAuth := httptest.NewRecorder()
	handleConfigGetAPI(recNoAuth, reqNoAuth)
	if recNoAuth.Code != http.StatusUnauthorized {
		t.Fatalf("Expected 401 Unauthorized without PIN, got %d", recNoAuth.Code)
	}

	// 2. GET /api/config with valid session token -> 200 OK with masked token & password
	reqAuth := httptest.NewRequest("GET", "/api/config", nil)
	reqAuth.Header.Set("X-PIN", sessionToken)
	recAuth := httptest.NewRecorder()
	handleConfigGetAPI(recAuth, reqAuth)
	if recAuth.Code != http.StatusOK {
		t.Fatalf("Expected 200 OK with valid session token, got %d", recAuth.Code)
	}

	var getResp configPublicResponse
	if err := json.NewDecoder(recAuth.Body).Decode(&getResp); err != nil {
		t.Fatalf("Failed to decode GET /api/config response: %v", err)
	}
	if !getResp.TunnelTokenSet {
		t.Errorf("Expected tunnel_token_set=true")
	}
	if getResp.TURNServer != "turn:turn.example.com:3478" {
		t.Errorf("Unexpected turn_server: %s", getResp.TURNServer)
	}
	if getResp.TURNUsername != "testuser" {
		t.Errorf("Unexpected turn_username: %s", getResp.TURNUsername)
	}
	if getResp.TURNPassword != "••••••••" {
		t.Errorf("Expected masked turn_password '••••••••', got %q", getResp.TURNPassword)
	}

	// 3. POST /api/config without PIN -> 401
	reqPostNoAuth := httptest.NewRequest("POST", "/api/config", strings.NewReader(`{}`))
	recPostNoAuth := httptest.NewRecorder()
	handleConfigSetAPI(recPostNoAuth, reqPostNoAuth)
	if recPostNoAuth.Code != http.StatusUnauthorized {
		t.Fatalf("Expected 401 Unauthorized on POST without PIN, got %d", recPostNoAuth.Code)
	}

	// 4. POST /api/config with new tunnel token -> tunnel_changed = true, channel signaled
	// Drain any existing signal in tunnelRestartChan
	select {
	case <-tunnelRestartChan:
	default:
	}

	newTok := "new_secret_tunnel_token"
	newServer := "turn:updated.relay.org:5349"
	newUname := "newadmin"
	newPass := "newstrongpass"
	updateBody, _ := json.Marshal(configUpdateRequest{
		TunnelToken:  &newTok,
		TURNServer:   &newServer,
		TURNUsername: &newUname,
		TURNPassword: &newPass,
	})

	reqPost := httptest.NewRequest("POST", "/api/config", bytes.NewReader(updateBody))
	reqPost.Header.Set("X-PIN", sessionToken)
	recPost := httptest.NewRecorder()
	handleConfigSetAPI(recPost, reqPost)
	if recPost.Code != http.StatusOK {
		t.Fatalf("Expected 200 OK on valid POST, got %d: %s", recPost.Code, recPost.Body.String())
	}

	var postResp map[string]interface{}
	if err := json.NewDecoder(recPost.Body).Decode(&postResp); err != nil {
		t.Fatalf("Failed to decode POST response: %v", err)
	}
	if postResp["success"] != true {
		t.Errorf("Expected success=true, got %v", postResp["success"])
	}
	if postResp["tunnel_changed"] != true {
		t.Errorf("Expected tunnel_changed=true, got %v", postResp["tunnel_changed"])
	}

	// Check channel notification
	select {
	case <-tunnelRestartChan:
		// success: restart signal sent
	default:
		t.Errorf("Expected tunnelRestartChan to have received a restart signal")
	}

	// Verify updated globalCfg
	globalCfgMu.RLock()
	cur := globalCfg
	globalCfgMu.RUnlock()
	if cur.TunnelToken != newTok {
		t.Errorf("globalCfg.TunnelToken was not updated: got %s, want %s", cur.TunnelToken, newTok)
	}
	if cur.TURNServer != newServer {
		t.Errorf("globalCfg.TURNServer was not updated: got %s, want %s", cur.TURNServer, newServer)
	}
	if cur.TURNUsername != newUname {
		t.Errorf("globalCfg.TURNUsername was not updated: got %s, want %s", cur.TURNUsername, newUname)
	}
	if cur.TURNPassword != newPass {
		t.Errorf("globalCfg.TURNPassword was not updated: got %s, want %s", cur.TURNPassword, newPass)
	}

	// 5. POST with masked token ("••••••••") -> must NOT overwrite existing token
	masked := "••••••••"
	updateMaskedBody, _ := json.Marshal(configUpdateRequest{
		TunnelToken: &masked,
	})
	reqPostMasked := httptest.NewRequest("POST", "/api/config", bytes.NewReader(updateMaskedBody))
	reqPostMasked.Header.Set("X-PIN", sessionToken)
	recPostMasked := httptest.NewRecorder()
	handleConfigSetAPI(recPostMasked, reqPostMasked)
	if recPostMasked.Code != http.StatusOK {
		t.Fatalf("Expected 200 OK on POST with masked token, got %d", recPostMasked.Code)
	}

	globalCfgMu.RLock()
	afterMaskedToken := globalCfg.TunnelToken
	globalCfgMu.RUnlock()
	if afterMaskedToken != newTok {
		t.Errorf("Masked token overwrote real token: got %s, want %s", afterMaskedToken, newTok)
	}
}

func TestGlobalCfgAuthProtection(t *testing.T) {
	// REST requests must use a server-issued session token, never the raw PIN.
	globalCfgMu.Lock()
	prevPin := globalCfg.PIN
	globalCfg.PIN = "9876"
	globalCfgMu.Unlock()

	defer func() {
		globalCfgMu.Lock()
		globalCfg.PIN = prevPin
		globalCfgMu.Unlock()
	}()
	token, err := issueSessionToken()
	if err != nil {
		t.Fatalf("could not issue test session: %v", err)
	}
	defer revokeSessionToken(token)

	// 1. Request with empty PIN and no header should fail
	reqUnauthorized := httptest.NewRequest("GET", "/api/config", nil)
	reqUnauthorized.RemoteAddr = "10.200.1.1:12345"
	if checkPINAuth(reqUnauthorized, "") {
		t.Fatal("checkPINAuth with empty request PIN should have failed when globalCfg.PIN is set")
	}

	// 2. Request with wrong PIN in header should fail
	reqWrong := httptest.NewRequest("GET", "/api/config", nil)
	reqWrong.RemoteAddr = "10.200.1.1:12345"
	reqWrong.Header.Set("X-PIN", "0000")
	if checkPINAuth(reqWrong, "") {
		t.Fatal("checkPINAuth with wrong X-PIN should have failed")
	}

	// 3. Raw PIN must not be accepted as an API credential.
	reqCorrect := httptest.NewRequest("GET", "/api/config", nil)
	reqCorrect.RemoteAddr = "10.200.1.2:12345"
	reqCorrect.Header.Set("X-PIN", "9876")
	if checkPINAuth(reqCorrect, "") {
		t.Fatal("checkPINAuth must reject raw PINs")
	}

	// 4. A server-issued session token in X-PIN should succeed; query tokens are rejected.
	reqQuery := httptest.NewRequest("GET", "/api/config?pin="+token, nil)
	reqQuery.RemoteAddr = "10.200.1.3:12345"
	if checkPINAuth(reqQuery, "") {
		t.Fatal("checkPINAuth must reject query tokens")
	}
	reqSession := httptest.NewRequest("GET", "/api/config", nil)
	reqSession.Header.Set("X-PIN", token)
	if !checkPINAuth(reqSession, "") {
		t.Fatal("checkPINAuth with a valid session token should have succeeded")
	}
}

func TestRESTAPIRateLimiting(t *testing.T) {
	// Test HIGH-01: verify 5 incorrect attempts triggers lockout on REST API
	testIP := "192.0.2.99"
	defer func() {
		rateLimiter.ResetAll()
	}()

	for i := 1; i <= 5; i++ {
		req := httptest.NewRequest("GET", "/api/files", nil)
		req.RemoteAddr = testIP + ":54321"
		ok, _ := rateLimiter.CheckAndVerify(req, fmt.Sprintf("bad%d", i), "correctPIN")
		if ok {
			t.Fatalf("Attempt %d with bad PIN should have been rejected", i)
		}
	}

	// 6th attempt with CORRECT PIN should now be blocked due to rate limiting lockout
	reqLocked := httptest.NewRequest("GET", "/api/files", nil)
	reqLocked.RemoteAddr = testIP + ":54321"
	reqLocked.Header.Set("X-PIN", "correctPIN")
	if ok, _ := rateLimiter.CheckAndVerify(reqLocked, "correctPIN", "correctPIN"); ok {
		t.Fatal("Expected locked IP to be rejected even with correct PIN")
	}
	t.Log("Rate limiting verified: 5 bad attempts caused lockout on REST API")
}

func TestAtomicConfigSave(t *testing.T) {
	// Test MED-04: atomic config save
	cfgPath := getConfigPath()
	origCfg := loadConfig()
	defer saveConfig(origCfg)

	testCfg := origCfg
	testCfg.QualityPreset = "quality"
	testCfg.TunnelToken = "test-atomic-token"

	saveConfig(testCfg)

	// Verify file was written and can be read back
	loaded := loadConfig()
	if loaded.QualityPreset != "quality" || loaded.TunnelToken != "test-atomic-token" {
		t.Fatalf("Atomic saveConfig did not persist correctly: %+v", loaded)
	}

	// Verify no stray .tmp or .bak files
	files, _ := filepath.Glob(cfgPath + ".*")
	for _, f := range files {
		if strings.HasSuffix(f, ".tmp") || strings.HasSuffix(f, ".bak") {
			t.Errorf("Stray temporary config file found: %s", f)
		}
	}
	t.Log("Atomic saveConfig verified cleanly")
}

func TestPINAuthAndRateLimiterFixes(t *testing.T) {
	limiter := &PinRateLimiter{
		attempts:     make(map[string]int),
		attemptTimes: make(map[string]time.Time),
		lockouts:     make(map[string]time.Time),
	}

	req, _ := http.NewRequest("GET", "http://localhost:8080/ws", nil)
	req.RemoteAddr = "198.51.100.22:12345"

	// 1. Five bad attempts trigger lockout
	for i := 1; i <= 5; i++ {
		ok, _ := limiter.CheckAndVerify(req, "bad", "123456")
		if ok {
			t.Fatalf("Expected bad PIN to fail")
		}
	}
	if ok, _ := limiter.CheckAndVerify(req, "123456", "123456"); ok {
		t.Fatalf("Expected locked out IP to fail even with correct PIN")
	}

	// 2. ResetAll clears lockouts
	limiter.ResetAll()
	if ok, _ := limiter.CheckAndVerify(req, "123456", "123456"); !ok {
		t.Fatalf("Expected correct PIN to pass after ResetAll")
	}

	// 3. Test TelegramBot.getActivePIN synchronization
	bot := NewTelegramBot("fake-token", 12345, "111111")
	if p := bot.getActivePIN(); p != "111111" {
		t.Errorf("Expected initial pin 111111, got %s", p)
	}

	// NotifyTunnelReady updates b.pin
	bot.NotifyTunnelReady("https://test.trycloudflare.com", "http://192.168.1.10:8080", "222222")
	if p := bot.getActivePIN(); p != "222222" {
		t.Errorf("Expected updated pin 222222 after NotifyTunnelReady, got %s", p)
	}

	// globalCfg takes precedence when set
	globalCfgMu.Lock()
	oldGlobalPIN := globalCfg.PIN
	globalCfg.PIN = "333333"
	globalCfgMu.Unlock()

	if p := bot.getActivePIN(); p != "333333" {
		t.Errorf("Expected globalCfg PIN 333333 to take precedence, got %s", p)
	}

	// Restore
	globalCfgMu.Lock()
	globalCfg.PIN = oldGlobalPIN
	globalCfgMu.Unlock()

	// 4. Test expired session token handling via WebSocket
	testCfg := Config{
		PIN: "123456",
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handleSignaling(w, r, testCfg)
	}))
	defer server.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/ws"
	wsConn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("Failed to connect to test WebSocket: %v", err)
	}
	defer wsConn.Close()

	// Send expired session_token with NO pin
	expiredPayload := []byte(`{"type":"auth","session_token":"deadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeef"}`)
	if err := wsConn.WriteMessage(websocket.TextMessage, expiredPayload); err != nil {
		t.Fatalf("Failed to send auth: %v", err)
	}

	_ = wsConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, resp, err := wsConn.ReadMessage()
	if err != nil {
		t.Fatalf("Failed to read auth response: %v", err)
	}
	var sigMsg SignalMessage
	if err := json.Unmarshal(resp, &sigMsg); err != nil || sigMsg.Type != "session_expired" {
		t.Fatalf("Expected session_expired message type, got: %s", string(resp))
	}
}

func TestGlobalExternalPINBackoff(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	limiter := &PinRateLimiter{
		nowFunc: func() time.Time { return now },
	}

	// 3 failed attempts from 3 DIFFERENT external IPs trigger global 1s backoff
	for i, ip := range []string{"198.51.100.1:1000", "198.51.100.2:1000", "198.51.100.3:1000"} {
		req := httptest.NewRequest("GET", "/ws", nil)
		req.RemoteAddr = ip
		if ok, _ := limiter.CheckAndVerify(req, "000000", "654321"); ok {
			t.Fatalf("attempt %d should fail", i+1)
		}
	}

	// 4th external IP is throttled immediately even with the correct PIN (no permanent lockout)
	extReq := httptest.NewRequest("GET", "/ws", nil)
	extReq.RemoteAddr = "203.0.113.9:2000"
	if ok, msg := limiter.CheckAndVerify(extReq, "654321", "654321"); ok || !strings.Contains(msg, "Подождите") {
		t.Fatalf("expected global external backoff rejection, got ok=%v msg=%q", ok, msg)
	}

	// Localhost and private LAN clients are completely exempt from global external backoff
	for _, localIP := range []string{"127.0.0.1:3000", "192.168.1.42:3000", "10.0.0.5:3000"} {
		lanReq := httptest.NewRequest("GET", "/ws", nil)
		lanReq.RemoteAddr = localIP
		if ok, msg := limiter.CheckAndVerify(lanReq, "654321", "654321"); !ok {
			t.Fatalf("expected %s to bypass global external backoff, got %q", localIP, msg)
		}
	}

	// Advancing clock past 1s backoff allows external login and resets global failure counter
	now = now.Add(1500 * time.Millisecond)
	if ok, msg := limiter.CheckAndVerify(extReq, "654321", "654321"); !ok {
		t.Fatalf("expected external login to succeed after backoff window, got %q", msg)
	}
	if limiter.globalExtFails != 0 {
		t.Fatalf("expected globalExtFails reset to 0, got %d", limiter.globalExtFails)
	}
}

func TestDPAPIConfigSecretEncryptionAndACL(t *testing.T) {
	orig := Config{
		PIN:              "654321",
		TunnelToken:      "cf-secret-token-xyz",
		TelegramBotToken: "123456:ABC-DEF-secret",
		TURNPassword:     "turn-pass-secret",
	}

	enc, err := encryptConfigSecrets(orig)
	if err != nil {
		t.Fatalf("encryptConfigSecrets failed: %v", err)
	}
	for name, val := range map[string]string{
		"tunnel_token":       enc.TunnelToken,
		"telegram_bot_token": enc.TelegramBotToken,
		"turn_password":      enc.TURNPassword,
	} {
		if !strings.HasPrefix(val, dpapiSecretPrefix) {
			t.Fatalf("expected %s to have %q prefix, got %q", name, dpapiSecretPrefix, val)
		}
		if strings.Contains(val, "secret") {
			t.Fatalf("expected %s ciphertext not to contain plaintext secret", name)
		}
	}

	// Round-trip decrypt reports needsMigration=false when already encrypted
	dec, needsMigration := decryptConfigSecrets(enc)
	if needsMigration {
		t.Fatal("expected needsMigration=false for DPAPI-encrypted config")
	}
	if dec.TunnelToken != orig.TunnelToken || dec.TelegramBotToken != orig.TelegramBotToken || dec.TURNPassword != orig.TURNPassword {
		t.Fatalf("decrypted config mismatch: %+v", dec)
	}

	// Plaintext legacy config decrypts cleanly with needsMigration=true
	plainDec, plainMigrate := decryptConfigSecrets(orig)
	if !plainMigrate || plainDec.TunnelToken != orig.TunnelToken {
		t.Fatalf("expected transparent plaintext migration, got migrate=%v cfg=%+v", plainMigrate, plainDec)
	}

	// Corrupted DPAPI blob fails closed (returns empty string, not raw ciphertext)
	corrupt := Config{TunnelToken: dpapiSecretPrefix + "not-valid-base64!!!"}
	corruptDec, _ := decryptConfigSecrets(corrupt)
	if corruptDec.TunnelToken != "" {
		t.Fatalf("expected empty secret for invalid DPAPI blob, got %q", corruptDec.TunnelToken)
	}

	// NTFS ACL restriction succeeds on a temp file and remains readable by current process
	tmpFile := filepath.Join(t.TempDir(), "secret.dat")
	if err := os.WriteFile(tmpFile, []byte("ok"), 0600); err != nil {
		t.Fatalf("write temp file failed: %v", err)
	}
	if err := restrictFileACLToPrivileged(tmpFile); err != nil {
		t.Fatalf("restrictFileACLToPrivileged failed: %v", err)
	}
	if got, err := os.ReadFile(tmpFile); err != nil || string(got) != "ok" {
		t.Fatalf("owner could not read ACL-restricted file: data=%q err=%v", string(got), err)
	}
}

func TestOneTimeLoginTokenSingleUseAndExpiry(t *testing.T) {
	tok, err := issueOneTimeLoginToken()
	if err != nil {
		t.Fatalf("issueOneTimeLoginToken failed: %v", err)
	}
	if len(tok) != 64 {
		t.Fatalf("expected 64-char hex token, got len=%d (%q)", len(tok), tok)
	}
	if !consumeOneTimeLoginToken(tok) {
		t.Fatal("expected first consumeOneTimeLoginToken call to succeed")
	}
	if consumeOneTimeLoginToken(tok) {
		t.Fatal("expected replay consumeOneTimeLoginToken call to fail")
	}
	if consumeOneTimeLoginToken("short") {
		t.Fatal("expected malformed short token to be rejected")
	}

	expiredTok, err := issueOneTimeLoginToken()
	if err != nil {
		t.Fatalf("issueOneTimeLoginToken (expired fixture) failed: %v", err)
	}
	oneTimeLoginTokens.Lock()
	oneTimeLoginTokens.expires[expiredTok] = time.Now().Add(-1 * time.Second)
	oneTimeLoginTokens.Unlock()
	if consumeOneTimeLoginToken(expiredTok) {
		t.Fatal("expected expired one-time login token to be rejected")
	}
}

func TestTelegramAccessLinksNoPlaintextPIN(t *testing.T) {
	tok := strings.Repeat("a", 64)
	if got := appendOneTimeLoginFragment("https://demo.trycloudflare.com#old", tok); got != "https://demo.trycloudflare.com#login="+tok {
		t.Fatalf("unexpected fragment URL: %q", got)
	}
	const namedLabel = "Cloudflare Named Tunnel (Активен)"
	if got := appendOneTimeLoginFragment(namedLabel, tok); got != namedLabel {
		t.Fatalf("expected non-HTTP label to stay untouched, got %q", got)
	}

	msg := formatTelegramAccessLinks("https://demo.trycloudflare.com", "http://192.168.1.10:8080", "https://192.168.1.10:8443", tok)
	if !strings.Contains(msg, "https://demo.trycloudflare.com#login="+tok) {
		t.Fatalf("expected WAN URL with #login fragment, got: %s", msg)
	}
	if !strings.Contains(msg, "https://192.168.1.10:8443#login="+tok) {
		t.Fatalf("expected LAN HTTPS URL with #login fragment, got: %s", msg)
	}
	if strings.Contains(msg, "?login=") || strings.Contains(msg, "?pin=") {
		t.Fatalf("login token must use URL fragment (#login=), not query string: %s", msg)
	}
}

func TestWebSocketOneTimeLoginAuth(t *testing.T) {
	tok, err := issueOneTimeLoginToken()
	if err != nil {
		t.Fatalf("issueOneTimeLoginToken failed: %v", err)
	}
	testCfg := Config{PIN: "987654"}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handleSignaling(w, r, testCfg)
	}))
	defer server.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/ws"

	// 1. Valid one-time login token exchanges for auth_ok + 64-char session_token
	ws1, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial ws1 failed: %v", err)
	}
	defer ws1.Close()

	payload := fmt.Sprintf(`{"type":"auth","login_token":"%s"}`, tok)
	if err := ws1.WriteMessage(websocket.TextMessage, []byte(payload)); err != nil {
		t.Fatalf("write auth to ws1 failed: %v", err)
	}
	_ = ws1.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, resp1, err := ws1.ReadMessage()
	if err != nil {
		t.Fatalf("read ws1 auth response failed: %v", err)
	}
	var msg1 SignalMessage
	if err := json.Unmarshal(resp1, &msg1); err != nil || msg1.Type != "auth_ok" || len(msg1.SessionToken) != 64 {
		t.Fatalf("expected auth_ok with 64-char session_token, got: %s", string(resp1))
	}
	defer revokeSessionToken(msg1.SessionToken)
	ws1.Close()

	// 2. Replaying the same one-time token is rejected with type "error"
	ws2, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial ws2 failed: %v", err)
	}
	defer ws2.Close()

	if err := ws2.WriteMessage(websocket.TextMessage, []byte(payload)); err != nil {
		t.Fatalf("write replay auth to ws2 failed: %v", err)
	}
	_ = ws2.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, resp2, err := ws2.ReadMessage()
	if err != nil {
		t.Fatalf("read ws2 replay response failed: %v", err)
	}
	var msg2 SignalMessage
	if err := json.Unmarshal(resp2, &msg2); err != nil || msg2.Type != "error" {
		t.Fatalf("expected error on replayed login_token, got: %s", string(resp2))
	}
}
