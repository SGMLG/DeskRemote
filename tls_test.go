package main

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestGenerateSelfSignedECDSA(t *testing.T) {
	certPEM, keyPEM, err := GenerateSelfSignedECDSA()
	if err != nil {
		t.Fatalf("GenerateSelfSignedECDSA failed: %v", err)
	}
	if len(certPEM) == 0 {
		t.Fatal("Expected non-empty certPEM")
	}
	if len(keyPEM) == 0 {
		t.Fatal("Expected non-empty keyPEM")
	}

	// Verify certificate
	certBlock, _ := pem.Decode(certPEM)
	if certBlock == nil || certBlock.Type != "CERTIFICATE" {
		t.Fatalf("Failed to decode cert PEM block: %v", certBlock)
	}
	cert, err := x509.ParseCertificate(certBlock.Bytes)
	if err != nil {
		t.Fatalf("Failed to parse X.509 certificate: %v", err)
	}

	if cert.Subject.CommonName != "DeskRemote Local Server" {
		t.Errorf("Unexpected Subject CommonName: %s", cert.Subject.CommonName)
	}
	if cert.PublicKeyAlgorithm != x509.ECDSA {
		t.Errorf("Expected ECDSA public key, got %v", cert.PublicKeyAlgorithm)
	}
	if !cert.IsCA {
		t.Error("Expected IsCA=true for local self-signed root cert")
	}

	duration := cert.NotAfter.Sub(cert.NotBefore)
	if duration < 9*365*24*time.Hour {
		t.Errorf("Expected certificate validity ~10 years, got %v", duration)
	}

	// Verify SAN IPs
	hasLoopback := false
	for _, ip := range cert.IPAddresses {
		if ip.String() == "127.0.0.1" {
			hasLoopback = true
			break
		}
	}
	if !hasLoopback {
		t.Error("Certificate IPAddresses missing 127.0.0.1")
	}

	// Verify SAN DNS
	hasLocalhost := false
	hasDeskRemoteLocal := false
	for _, dns := range cert.DNSNames {
		if dns == "localhost" {
			hasLocalhost = true
		}
		if dns == "deskremote.local" {
			hasDeskRemoteLocal = true
		}
	}
	if !hasLocalhost {
		t.Error("Certificate DNSNames missing 'localhost'")
	}
	if !hasDeskRemoteLocal {
		t.Error("Certificate DNSNames missing 'deskremote.local'")
	}

	// Verify private key
	keyBlock, _ := pem.Decode(keyPEM)
	if keyBlock == nil || keyBlock.Type != "EC PRIVATE KEY" {
		t.Fatalf("Failed to decode key PEM block: %v", keyBlock)
	}
	privKey, err := x509.ParseECPrivateKey(keyBlock.Bytes)
	if err != nil {
		t.Fatalf("Failed to parse EC private key: %v", err)
	}
	if privKey.Curve.Params().Name != "P-256" {
		t.Errorf("Expected P-256 curve, got %s", privKey.Curve.Params().Name)
	}
}

func TestGetOrCreateTLSCertificate(t *testing.T) {
	cert, err := GetOrCreateTLSCertificate()
	if err != nil {
		t.Fatalf("GetOrCreateTLSCertificate failed: %v", err)
	}
	if len(cert.Certificate) == 0 {
		t.Fatal("Expected non-empty cert.Certificate chain")
	}

	// Test caching returns identical certificate
	cert2, err := GetOrCreateTLSCertificate()
	if err != nil {
		t.Fatalf("Second GetOrCreateTLSCertificate failed: %v", err)
	}
	if len(cert2.Certificate) == 0 {
		t.Fatal("Expected non-empty cert2.Certificate chain")
	}

	// Verify PEM export
	pemBytes, err := GetTLSCertificatePEM()
	if err != nil {
		t.Fatalf("GetTLSCertificatePEM failed: %v", err)
	}
	if !strings.Contains(string(pemBytes), "BEGIN CERTIFICATE") {
		t.Fatalf("Expected BEGIN CERTIFICATE in PEM export, got: %s", string(pemBytes))
	}
}

func TestGetTLSConfig(t *testing.T) {
	cfg, err := GetTLSConfig()
	if err != nil {
		t.Fatalf("GetTLSConfig failed: %v", err)
	}
	if cfg == nil {
		t.Fatal("Expected non-nil tls.Config")
	}
	if cfg.MinVersion != tls.VersionTLS12 {
		t.Errorf("Expected MinVersion TLS 1.2, got %x", cfg.MinVersion)
	}
	if len(cfg.Certificates) == 0 {
		t.Fatal("Expected at least 1 certificate in tls.Config")
	}
}

func TestTLSEndpoints(t *testing.T) {
	handler := setupHTTPRoutes(Config{})

	tests := []struct {
		path string
	}{
		{"/cert.crt"},
		{"/api/tls/cert"},
	}

	for _, tc := range tests {
		req := httptest.NewRequest("GET", tc.path, nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Errorf("[%s] Expected HTTP 200, got %d", tc.path, rec.Code)
		}
		contentType := rec.Header().Get("Content-Type")
		if contentType != "application/x-x509-ca-cert" {
			t.Errorf("[%s] Expected Content-Type application/x-x509-ca-cert, got %s", tc.path, contentType)
		}

		body := rec.Body.Bytes()
		block, _ := pem.Decode(body)
		if block == nil || block.Type != "CERTIFICATE" {
			t.Errorf("[%s] Expected valid CERTIFICATE PEM block, got %v", tc.path, block)
		}
	}
}

func TestHTTPSLiveRequest(t *testing.T) {
	tlsCfg, err := GetTLSConfig()
	if err != nil {
		t.Fatalf("GetTLSConfig failed: %v", err)
	}

	globalCfgMu.Lock()
	oldCfg := globalCfg
	globalCfg = Config{
		PIN: "123456",
	}
	globalCfgMu.Unlock()
	defer func() {
		globalCfgMu.Lock()
		globalCfg = oldCfg
		globalCfgMu.Unlock()
	}()

	handler := setupHTTPRoutes(globalCfg)
	ts := httptest.NewUnstartedServer(handler)
	ts.TLS = tlsCfg
	ts.StartTLS()
	defer ts.Close()

	// Extract certificate to trust in test client
	certPEM, err := GetTLSCertificatePEM()
	if err != nil {
		t.Fatalf("GetTLSCertificatePEM failed: %v", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(certPEM) {
		t.Fatal("Failed to append self-signed cert to client test pool")
	}

	client := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{
				RootCAs: pool,
			},
		},
		Timeout: 5 * time.Second,
	}

	// 1. Fetch /api/config without PIN -> 401 Unauthorized over HTTPS
	respUnauth, err := client.Get(ts.URL + "/api/config")
	if err != nil {
		t.Fatalf("HTTPS GET /api/config failed: %v", err)
	}
	respUnauth.Body.Close()
	if respUnauth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("Expected HTTP 401 without auth, got %d", respUnauth.StatusCode)
	}

	// 2. Fetch /api/config with valid session token over HTTPS -> 200 OK
	sessionToken, err := issueSessionToken()
	if err != nil {
		t.Fatalf("issueSessionToken failed: %v", err)
	}
	defer revokeSessionToken(sessionToken)

	reqAuth, err := http.NewRequest("GET", ts.URL+"/api/config", nil)
	if err != nil {
		t.Fatalf("Failed to create request: %v", err)
	}
	reqAuth.Header.Set("X-PIN", sessionToken)
	resp, err := client.Do(reqAuth)
	if err != nil {
		t.Fatalf("HTTPS GET /api/config with session token failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("Expected HTTP 200 over HTTPS, got %d", resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("Failed to read response body: %v", err)
	}

	var cfgResp map[string]interface{}
	if err := json.Unmarshal(body, &cfgResp); err != nil {
		t.Fatalf("Failed to unmarshal JSON: %v", err)
	}

	if enabled, ok := cfgResp["tls_enabled"].(bool); !ok || !enabled {
		t.Errorf("Expected tls_enabled: true in config response, got %v", cfgResp["tls_enabled"])
	}
	if port, ok := cfgResp["tls_port"].(float64); !ok || int(port) != 8443 {
		t.Errorf("Expected tls_port: 8443 in config response, got %v", cfgResp["tls_port"])
	}

	// 2. Download /cert.crt over HTTPS
	respCert, err := client.Get(ts.URL + "/cert.crt")
	if err != nil {
		t.Fatalf("HTTPS GET /cert.crt failed: %v", err)
	}
	defer respCert.Body.Close()

	if respCert.StatusCode != http.StatusOK {
		t.Fatalf("Expected HTTP 200 for cert.crt, got %d", respCert.StatusCode)
	}
}

func TestConfigPorts(t *testing.T) {
	// Defaults
	defCfg := Config{}
	if defCfg.GetHTTPPort() != 8080 {
		t.Errorf("Expected default HTTP port 8080, got %d", defCfg.GetHTTPPort())
	}
	if defCfg.GetTLSPort() != 8443 {
		t.Errorf("Expected default TLS port 8443, got %d", defCfg.GetTLSPort())
	}

	// Custom
	custCfg := Config{
		HTTPPort: 9090,
		TLSPort:  9443,
	}
	if custCfg.GetHTTPPort() != 9090 {
		t.Errorf("Expected custom HTTP port 9090, got %d", custCfg.GetHTTPPort())
	}
	if custCfg.GetTLSPort() != 9443 {
		t.Errorf("Expected custom TLS port 9443, got %d", custCfg.GetTLSPort())
	}
}
