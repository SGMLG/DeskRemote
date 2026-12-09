package main

import (
	"bytes"
	"encoding/base32"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestTOTPRFC6238SHA1Vectors(t *testing.T) {
	// RFC 6238 Appendix B ASCII test seed "12345678901234567890" (20 bytes)
	secret := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString([]byte("12345678901234567890"))
	vectors := []struct {
		unix int64
		want string // last 6 digits of RFC 6238 8-digit SHA-1 vectors
	}{
		{59, "287082"},
		{1111111109, "081804"},
		{1111111111, "050471"},
		{1234567890, "005924"},
		{2000000000, "279037"},
	}
	for _, tc := range vectors {
		got, err := computeTOTPCode(secret, time.Unix(tc.unix, 0).UTC())
		if err != nil {
			t.Fatalf("unix=%d unexpected err: %v", tc.unix, err)
		}
		if got != tc.want {
			t.Fatalf("unix=%d got %s, want %s", tc.unix, got, tc.want)
		}
	}
}

func TestTOTPSkewAntiReplayAndQRSVG(t *testing.T) {
	secret, err := generateTOTPSecret()
	if err != nil {
		t.Fatalf("generateTOTPSecret: %v", err)
	}
	base := time.Unix(1_700_000_010, 0).UTC()
	prevCode, err := computeTOTPCode(secret, base.Add(-30*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	curCode, err := computeTOTPCode(secret, base)
	if err != nil {
		t.Fatal(err)
	}
	oldCode, err := computeTOTPCode(secret, base.Add(-90*time.Second))
	if err != nil {
		t.Fatal(err)
	}

	if ok, step := verifyTOTPCode(secret, oldCode, base, 0); ok || step != 0 {
		t.Fatalf("expected code from -90s to fail, got ok=%v step=%d", ok, step)
	}
	ok, stepPrev := verifyTOTPCode(secret, prevCode[:3]+" "+prevCode[3:], base, 0)
	if !ok {
		t.Fatal("expected code from -30s (with space formatting) to pass")
	}
	if okReplay, _ := verifyTOTPCode(secret, prevCode, base, stepPrev); okReplay {
		t.Fatal("expected replayed TOTP code for same step to be rejected")
	}
	if okCur, stepCur := verifyTOTPCode(secret, curCode, base, stepPrev); !okCur || stepCur <= stepPrev {
		t.Fatalf("expected newer step code to pass, got ok=%v step=%d prev=%d", okCur, stepCur, stepPrev)
	}

	uri := formatOTPAuthURI("DeskRemote", "Office-PC", secret)
	if !strings.HasPrefix(uri, "otpauth://totp/DeskRemote:Office-PC?") || !strings.Contains(uri, "secret="+secret) {
		t.Fatalf("unexpected otpauth URI: %s", uri)
	}
	dataURI, err := renderQRCodeSVGDataURI(uri)
	if err != nil {
		t.Fatalf("renderQRCodeSVGDataURI: %v", err)
	}
	const prefix = "data:image/svg+xml;base64,"
	if !strings.HasPrefix(dataURI, prefix) {
		t.Fatalf("unexpected QR data URI prefix: %q", dataURI[:min(len(dataURI), 32)])
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(dataURI, prefix))
	if err != nil || !strings.Contains(string(decoded), "<svg ") || !strings.Contains(string(decoded), "<path ") {
		t.Fatalf("invalid decoded QR SVG: err=%v len=%d", err, len(decoded))
	}
}

func TestTOTPSecretDPAPIRoundTrip(t *testing.T) {
	secret, err := generateTOTPSecret()
	if err != nil {
		t.Fatal(err)
	}
	encCfg, err := encryptConfigSecrets(Config{TOTPEnabled: true, TOTPSecret: secret})
	if err != nil {
		t.Fatalf("encryptConfigSecrets: %v", err)
	}
	if encCfg.TOTPSecret == secret || !strings.HasPrefix(encCfg.TOTPSecret, dpapiSecretPrefix) {
		t.Fatalf("expected TOTPSecret encrypted with DPAPI prefix, got len=%d", len(encCfg.TOTPSecret))
	}
	decCfg, migrated := decryptConfigSecrets(encCfg)
	if migrated {
		t.Fatal("expected already-encrypted TOTPSecret not to flag migration")
	}
	if decCfg.TOTPSecret != secret {
		t.Fatal("decrypted TOTPSecret did not match original")
	}
}

func TestTrustedDevicesLifecycleAndLabel(t *testing.T) {
	if got := deriveDeviceLabel("Mozilla/5.0 (iPhone; CPU iPhone OS 18_0 like Mac OS X) AppleWebKit/605.1.15 Version/18.0 Mobile Safari/604.1", ""); got != "Safari · iPhone" {
		t.Fatalf("unexpected iOS UA label: %q", got)
	}
	if got := deriveDeviceLabel("Mozilla/5.0 (Windows NT 10.0; Win64; x64) Chrome/135.0.0.0 Edg/135.0.0.0", ""); got != "Edge · Windows" {
		t.Fatalf("unexpected Edge UA label: %q", got)
	}

	now := time.Now().UTC()
	var list []TrustedDevice
	var firstRaw string
	for i := 0; i < maxTrustedDevices+2; i++ {
		var err error
		var raw string
		list, _, raw, err = appendTrustedDevice(list, "Device", now.Add(time.Duration(i)*time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			firstRaw = raw
		}
	}
	if len(list) != maxTrustedDevices {
		t.Fatalf("expected list capped at %d, got %d", maxTrustedDevices, len(list))
	}
	if findValidTrustedDevice(list, firstRaw, now) != -1 {
		t.Fatal("expected oldest device to be evicted")
	}
	// Expired entries are ignored and pruned.
	list[0].ExpiresAt = now.Add(-time.Second)
	pruned, changed := pruneTrustedDevices(list, now)
	if !changed || len(pruned) != maxTrustedDevices-1 {
		t.Fatalf("expected 1 expired entry pruned, changed=%v len=%d", changed, len(pruned))
	}
}

func useTempConfigForTest(t *testing.T, initial Config) {
	t.Helper()
	origPath := configPathOverride
	globalCfgMu.Lock()
	origCfg := globalCfg
	globalCfg = initial
	globalCfgMu.Unlock()
	configPathOverride = filepath.Join(t.TempDir(), "config.json")
	rateLimiter.ResetAll()
	totpRateLimiter.ResetAll()
	setTOTPReplayLastStep(0)
	t.Cleanup(func() {
		configPathOverride = origPath
		globalCfgMu.Lock()
		globalCfg = origCfg
		globalCfgMu.Unlock()
		rateLimiter.ResetAll()
		totpRateLimiter.ResetAll()
		setTOTPReplayLastStep(0)
	})
}

func wsAuthAttempt(t *testing.T, srvURL string, payload SignalMessage, cookies []*http.Cookie) SignalMessage {
	t.Helper()
	wsURL := "ws" + strings.TrimPrefix(srvURL, "http") + "/ws"
	hdr := http.Header{}
	hdr.Set("Origin", srvURL)
	for _, c := range cookies {
		hdr.Add("Cookie", c.Name+"="+c.Value)
	}
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, hdr)
	if err != nil {
		t.Fatalf("ws dial failed: %v", err)
	}
	defer conn.Close()
	if err := conn.WriteJSON(payload); err != nil {
		t.Fatalf("ws write failed: %v", err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	var resp SignalMessage
	if err := conn.ReadJSON(&resp); err != nil {
		t.Fatalf("ws read failed: %v", err)
	}
	return resp
}

func TestTOTPAndTrustedDeviceEndToEndFlow(t *testing.T) {
	const pin = "654321"
	cfg := Config{PIN: pin}
	useTempConfigForTest(t, cfg)

	srv := httptest.NewServer(setupHTTPRoutes(cfg))
	defer srv.Close()

	// 1. With TOTP disabled, PIN-only login succeeds as before.
	r1 := wsAuthAttempt(t, srv.URL, SignalMessage{Type: "auth", Pin: pin}, nil)
	if r1.Type != "auth_ok" || r1.SessionToken == "" {
		t.Fatalf("expected auth_ok without TOTP, got %+v", r1)
	}
	sess := r1.SessionToken
	defer revokeSessionToken(sess)

	// 2. Start TOTP setup via authenticated POST.
	doJSON := func(method, path string, body interface{}, cookies []*http.Cookie) *http.Response {
		t.Helper()
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		req, err := http.NewRequest(method, srv.URL+path, &buf)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-PIN", sess)
		for _, c := range cookies {
			req.AddCookie(c)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	setupResp := doJSON(http.MethodPost, "/api/auth/totp/setup", nil, nil)
	defer setupResp.Body.Close()
	if setupResp.StatusCode != http.StatusOK {
		t.Fatalf("totp setup status=%d", setupResp.StatusCode)
	}
	var setupData struct {
		SetupID   string `json:"setup_id"`
		Secret    string `json:"secret"`
		QRDataURI string `json:"qr_data_uri"`
	}
	if err := json.NewDecoder(setupResp.Body).Decode(&setupData); err != nil {
		t.Fatal(err)
	}
	if setupData.SetupID == "" || setupData.Secret == "" || !strings.HasPrefix(setupData.QRDataURI, "data:image/svg+xml;base64,") {
		t.Fatalf("incomplete setup response: %+v", setupData)
	}

	// Wrong confirmation code must fail without discarding setup.
	badEnable := doJSON(http.MethodPost, "/api/auth/totp/enable", map[string]string{"setup_id": setupData.SetupID, "code": "000000"}, nil)
	badEnable.Body.Close()
	if badEnable.StatusCode != http.StatusBadRequest {
		// Edge case: if generated TOTP happens to be 000000, skip assertion.
		if c, _ := computeTOTPCode(setupData.Secret, time.Now()); c != "000000" {
			t.Fatalf("expected 400 for wrong setup code, got %d", badEnable.StatusCode)
		}
	}

	// Enable with valid code from previous 30s step so current step stays fresh for WS sign-in.
	enrollCode, err := computeTOTPCode(setupData.Secret, time.Now().Add(-30*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	okEnable := doJSON(http.MethodPost, "/api/auth/totp/enable", map[string]string{"setup_id": setupData.SetupID, "code": enrollCode}, nil)
	okEnable.Body.Close()
	if okEnable.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on totp enable, got %d", okEnable.StatusCode)
	}

	// 3. Wrong PIN must NOT disclose totp_required.
	wrongPin := wsAuthAttempt(t, srv.URL, SignalMessage{Type: "auth", Pin: "111111"}, nil)
	if wrongPin.Type != "error" {
		t.Fatalf("wrong PIN should return error, not %q", wrongPin.Type)
	}

	// 4. Right PIN without TOTP returns totp_required.
	needTOTP := wsAuthAttempt(t, srv.URL, SignalMessage{Type: "auth", Pin: pin}, nil)
	if needTOTP.Type != "totp_required" {
		t.Fatalf("expected totp_required, got %+v", needTOTP)
	}

	// 5. Re-submitting valid PIN with wrong TOTP 5 times triggers independent TOTP lockout.
	badCode := "999999"
	curCode, err := computeTOTPCode(setupData.Secret, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if curCode == badCode {
		badCode = "888888"
	}
	var lastBad SignalMessage
	for i := 0; i < 5; i++ {
		lastBad = wsAuthAttempt(t, srv.URL, SignalMessage{Type: "auth", Pin: pin, TOTPCode: badCode}, nil)
		if lastBad.Type != "totp_required" {
			t.Fatalf("attempt %d: expected totp_required, got %+v", i+1, lastBad)
		}
	}
	if !strings.Contains(lastBad.Message, "заблокирован") {
		t.Fatalf("expected TOTP lockout on 5th failure despite valid PIN, got %q", lastBad.Message)
	}
	totpRateLimiter.ResetAll()

	// 6. Replaying enrollment code is rejected.
	replay := wsAuthAttempt(t, srv.URL, SignalMessage{Type: "auth", Pin: pin, TOTPCode: enrollCode}, nil)
	if replay.Type != "totp_required" {
		t.Fatalf("expected replayed enrollment code to be rejected, got %+v", replay)
	}

	// 7. Valid PIN + fresh TOTP + trust_device yields device_claim.
	okLogin := wsAuthAttempt(t, srv.URL, SignalMessage{Type: "auth", Pin: pin, TOTPCode: curCode, TrustDevice: true}, nil)
	if okLogin.Type != "auth_ok" || okLogin.DeviceClaim == "" {
		t.Fatalf("expected auth_ok with device_claim, got %+v", okLogin)
	}
	defer revokeSessionToken(okLogin.SessionToken)

	// 8. Claim HttpOnly SameSite=Strict cookie.
	claimResp := doJSON(http.MethodPost, "/api/auth/trusted-device/claim", map[string]string{"claim": okLogin.DeviceClaim, "label": "Test Browser"}, nil)
	defer claimResp.Body.Close()
	if claimResp.StatusCode != http.StatusOK {
		t.Fatalf("claim status=%d", claimResp.StatusCode)
	}
	var deviceCookie *http.Cookie
	for _, c := range claimResp.Cookies() {
		if c.Name == trustedDeviceCookieName {
			deviceCookie = c
		}
	}
	if deviceCookie == nil || !deviceCookie.HttpOnly || deviceCookie.SameSite != http.SameSiteStrictMode {
		t.Fatalf("expected HttpOnly SameSite=Strict trusted device cookie, got %+v", deviceCookie)
	}

	// 9. Subsequent WS sign-in with cookie bypasses TOTP.
	bypass := wsAuthAttempt(t, srv.URL, SignalMessage{Type: "auth", Pin: pin}, []*http.Cookie{deviceCookie})
	if bypass.Type != "auth_ok" {
		t.Fatalf("expected trusted device to bypass TOTP, got %+v", bypass)
	}
	defer revokeSessionToken(bypass.SessionToken)

	// 10. Revoking all trusted devices clears cookie and restores TOTP prompt.
	revResp := doJSON(http.MethodPost, "/api/auth/trusted-devices/revoke", map[string]bool{"all": true}, []*http.Cookie{deviceCookie})
	revResp.Body.Close()
	if revResp.StatusCode != http.StatusOK {
		t.Fatalf("revoke status=%d", revResp.StatusCode)
	}
	afterRevoke := wsAuthAttempt(t, srv.URL, SignalMessage{Type: "auth", Pin: pin}, []*http.Cookie{deviceCookie})
	if afterRevoke.Type != "totp_required" {
		t.Fatalf("expected totp_required after device revoke, got %+v", afterRevoke)
	}

	// 11. Disable TOTP locally with current PIN.
	disResp := doJSON(http.MethodPost, "/api/auth/totp/disable", map[string]string{"pin": pin}, nil)
	disResp.Body.Close()
	if disResp.StatusCode != http.StatusOK {
		t.Fatalf("local disable status=%d", disResp.StatusCode)
	}
	afterDisable := wsAuthAttempt(t, srv.URL, SignalMessage{Type: "auth", Pin: pin}, nil)
	if afterDisable.Type != "auth_ok" {
		t.Fatalf("expected auth_ok after TOTP disabled, got %+v", afterDisable)
	}
	defer revokeSessionToken(afterDisable.SessionToken)
}
