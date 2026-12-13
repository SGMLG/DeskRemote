package main

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func useTempTLSDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	tlsCertDirOverride = dir
	resetTLSCertCache()
	t.Cleanup(func() {
		tlsCertDirOverride = ""
		resetTLSCertCache()
	})
	return dir
}

func TestGenerateTwoTierTLS(t *testing.T) {
	caCertPEM, caKeyPEM, err := GenerateRootCAECDSA()
	if err != nil {
		t.Fatalf("GenerateRootCAECDSA failed: %v", err)
	}
	if len(caCertPEM) == 0 || len(caKeyPEM) == 0 {
		t.Fatal("Expected non-empty Root CA cert and key PEM")
	}

	caCert, caKey, err := parseCertAndECKey(caCertPEM, caKeyPEM)
	if err != nil {
		t.Fatalf("Failed to parse Root CA cert/key: %v", err)
	}
	if caCert.Subject.CommonName != "DeskRemote Local Root CA" {
		t.Errorf("Unexpected Root CA CommonName: %s", caCert.Subject.CommonName)
	}
	if caCert.PublicKeyAlgorithm != x509.ECDSA || caKey.Curve.Params().Name != "P-256" {
		t.Errorf("Expected ECDSA P-256 Root CA, got %v / %s", caCert.PublicKeyAlgorithm, caKey.Curve.Params().Name)
	}
	if !caCert.IsCA || !caCert.MaxPathLenZero || caCert.MaxPathLen != 0 {
		t.Errorf("Expected Root CA with IsCA=true and MaxPathLen=0 (MaxPathLenZero=true), got IsCA=%v MaxPathLen=%d Zero=%v",
			caCert.IsCA, caCert.MaxPathLen, caCert.MaxPathLenZero)
	}
	if len(caCert.SubjectKeyId) == 0 {
		t.Error("Expected non-empty Root CA SubjectKeyId")
	}
	if dur := caCert.NotAfter.Sub(caCert.NotBefore); dur < 9*365*24*time.Hour {
		t.Errorf("Expected Root CA validity ~10 years, got %v", dur)
	}

	leafCertPEM, leafKeyPEM, err := GenerateLeafECDSA(caCert, caKey)
	if err != nil {
		t.Fatalf("GenerateLeafECDSA failed: %v", err)
	}
	leafCert, leafKey, err := parseCertAndECKey(leafCertPEM, leafKeyPEM)
	if err != nil {
		t.Fatalf("Failed to parse leaf cert/key: %v", err)
	}
	if leafCert.Subject.CommonName != "DeskRemote Local Server" {
		t.Errorf("Unexpected leaf CommonName: %s", leafCert.Subject.CommonName)
	}
	if leafCert.IsCA {
		t.Error("Expected leaf certificate to have IsCA=false")
	}
	if leafKey.Curve.Params().Name != "P-256" {
		t.Errorf("Expected P-256 leaf curve, got %s", leafKey.Curve.Params().Name)
	}
	if !bytes.Equal(leafCert.AuthorityKeyId, caCert.SubjectKeyId) {
		t.Error("Expected leaf AuthorityKeyId to match Root CA SubjectKeyId")
	}
	leafDur := leafCert.NotAfter.Sub(leafCert.NotBefore)
	if leafDur > 366*24*time.Hour || leafDur > maxAcceptedLeafSpan {
		t.Errorf("Expected leaf validity <= 365 days (+skew), got %v", leafDur)
	}

	hasServerAuth := false
	for _, eku := range leafCert.ExtKeyUsage {
		if eku == x509.ExtKeyUsageServerAuth {
			hasServerAuth = true
		}
	}
	if !hasServerAuth {
		t.Error("Leaf certificate missing ExtKeyUsageServerAuth")
	}

	hasLoopback := false
	for _, ip := range leafCert.IPAddresses {
		if ip.String() == "127.0.0.1" {
			hasLoopback = true
			break
		}
	}
	if !hasLoopback {
		t.Error("Leaf certificate IPAddresses missing 127.0.0.1")
	}

	hasLocalhost := false
	hasDeskRemoteLocal := false
	for _, dns := range leafCert.DNSNames {
		if dns == "localhost" {
			hasLocalhost = true
		}
		if dns == "deskremote.local" {
			hasDeskRemoteLocal = true
		}
	}
	if !hasLocalhost || !hasDeskRemoteLocal {
		t.Errorf("Leaf certificate DNSNames missing localhost/deskremote.local: %v", leafCert.DNSNames)
	}

	roots := x509.NewCertPool()
	roots.AddCert(caCert)
	if _, err := leafCert.Verify(x509.VerifyOptions{
		Roots:     roots,
		DNSName:   "localhost",
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}); err != nil {
		t.Fatalf("Leaf certificate failed verification against Root CA: %v", err)
	}
}

func TestGetOrCreateTLSCertificate(t *testing.T) {
	dir := useTempTLSDir(t)

	cert, err := GetOrCreateTLSCertificate()
	if err != nil {
		t.Fatalf("GetOrCreateTLSCertificate failed: %v", err)
	}
	if len(cert.Certificate) < 2 {
		t.Fatalf("Expected [leaf, rootCA] chain, got %d cert(s)", len(cert.Certificate))
	}

	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil || leaf.IsCA {
		t.Fatalf("Expected non-CA leaf at chain[0], err=%v isCA=%v", err, leaf != nil && leaf.IsCA)
	}

	// Root CA private key stored on disk must be DPAPI-encrypted (not raw PEM)
	caKeyBytes, err := os.ReadFile(filepath.Join(dir, "ca-key.dpapi"))
	if err != nil {
		t.Fatalf("Expected ca-key.dpapi on disk: %v", err)
	}
	if len(caKeyBytes) == 0 || bytes.Contains(caKeyBytes, []byte("BEGIN EC PRIVATE KEY")) {
		t.Fatal("Expected ca-key.dpapi to be DPAPI-encrypted, found plaintext PEM or empty file")
	}

	// Caching returns identical leaf certificate
	cert2, err := GetOrCreateTLSCertificate()
	if err != nil {
		t.Fatalf("Second GetOrCreateTLSCertificate failed: %v", err)
	}
	if !bytes.Equal(cert.Certificate[0], cert2.Certificate[0]) {
		t.Fatal("Expected cached leaf certificate to match initial certificate")
	}

	// PEM export returns Root CA certificate (IsCA=true)
	pemBytes, err := GetTLSCertificatePEM()
	if err != nil {
		t.Fatalf("GetTLSCertificatePEM failed: %v", err)
	}
	block, _ := pem.Decode(pemBytes)
	if block == nil || block.Type != "CERTIFICATE" {
		t.Fatalf("Expected valid CERTIFICATE PEM export, got: %s", string(pemBytes))
	}
	rootCert, err := x509.ParseCertificate(block.Bytes)
	if err != nil || !rootCert.IsCA {
		t.Fatalf("Expected exported /cert.crt PEM to be Root CA (IsCA=true), err=%v isCA=%v", err, rootCert != nil && rootCert.IsCA)
	}
}

func TestTLSLeafRotationAndLegacyMigration(t *testing.T) {
	dir := useTempTLSDir(t)

	initial, err := GetOrCreateTLSCertificate()
	if err != nil {
		t.Fatalf("initial GetOrCreateTLSCertificate failed: %v", err)
	}
	leaf1, _ := x509.ParseCertificate(initial.Certificate[0])
	ca1, _ := x509.ParseCertificate(initial.Certificate[1])

	// 1. Removing cert.pem / key.pem re-issues a fresh leaf under the exact same Root CA
	_ = os.Remove(filepath.Join(dir, "cert.pem"))
	_ = os.Remove(filepath.Join(dir, "key.pem"))
	resetTLSCertCache()

	rotated, err := GetOrCreateTLSCertificate()
	if err != nil {
		t.Fatalf("rotated GetOrCreateTLSCertificate failed: %v", err)
	}
	leaf2, _ := x509.ParseCertificate(rotated.Certificate[0])
	ca2, _ := x509.ParseCertificate(rotated.Certificate[1])
	if ca2.SerialNumber.Cmp(ca1.SerialNumber) != 0 {
		t.Fatalf("Expected Root CA serial to remain unchanged on leaf rotation (%s != %s)", ca2.SerialNumber, ca1.SerialNumber)
	}
	if leaf2.SerialNumber.Cmp(leaf1.SerialNumber) == 0 {
		t.Fatal("Expected rotated leaf certificate to have a new serial number")
	}

	// 2. Writing a legacy single-tier self-signed cert (IsCA=true) triggers transparent migration
	legacyCertPEM, legacyKeyPEM, err := GenerateRootCAECDSA()
	if err != nil {
		t.Fatalf("GenerateRootCAECDSA for legacy fixture failed: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cert.pem"), legacyCertPEM, 0644); err != nil {
		t.Fatalf("write legacy cert.pem failed: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "key.pem"), legacyKeyPEM, 0600); err != nil {
		t.Fatalf("write legacy key.pem failed: %v", err)
	}
	resetTLSCertCache()

	migrated, err := GetOrCreateTLSCertificate()
	if err != nil {
		t.Fatalf("migrated GetOrCreateTLSCertificate failed: %v", err)
	}
	leaf3, _ := x509.ParseCertificate(migrated.Certificate[0])
	ca3, _ := x509.ParseCertificate(migrated.Certificate[1])
	if leaf3.IsCA {
		t.Fatal("Expected migrated leaf certificate to have IsCA=false")
	}
	if ca3.SerialNumber.Cmp(ca1.SerialNumber) != 0 {
		t.Fatalf("Expected migration to sign new leaf with existing Root CA (%s != %s)", ca3.SerialNumber, ca1.SerialNumber)
	}
}

func TestGetTLSConfig(t *testing.T) {
	useTempTLSDir(t)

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
	if cfg.GetCertificate == nil {
		t.Fatal("Expected dynamic GetCertificate hook for seamless leaf rotation")
	}
	dynCert, err := cfg.GetCertificate(&tls.ClientHelloInfo{ServerName: "localhost"})
	if err != nil || dynCert == nil || len(dynCert.Certificate) < 2 {
		t.Fatalf("GetCertificate failed: cert=%v err=%v", dynCert, err)
	}
}

func TestTLSEndpoints(t *testing.T) {
	useTempTLSDir(t)
	handler := setupHTTPRoutes(Config{})

	for _, path := range []string{"/cert.crt", "/api/tls/cert"} {
		req := httptest.NewRequest("GET", path, nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Errorf("[%s] Expected HTTP 200, got %d", path, rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); ct != "application/x-x509-ca-cert" {
			t.Errorf("[%s] Expected Content-Type application/x-x509-ca-cert, got %s", path, ct)
		}
		if model := rec.Header().Get("X-DeskRemote-TLS-Model"); model != "ca-v2" {
			t.Errorf("[%s] Expected X-DeskRemote-TLS-Model=ca-v2, got %q", path, model)
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-cache" {
			t.Errorf("[%s] Expected Cache-Control=no-cache, got %q", path, cc)
		}

		block, _ := pem.Decode(rec.Body.Bytes())
		if block == nil || block.Type != "CERTIFICATE" {
			t.Fatalf("[%s] Expected valid CERTIFICATE PEM block, got %v", path, block)
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil || !cert.IsCA {
			t.Errorf("[%s] Expected Root CA certificate (IsCA=true), err=%v isCA=%v", path, err, cert != nil && cert.IsCA)
		}
	}
}

func TestHTTPSLiveRequest(t *testing.T) {
	useTempTLSDir(t)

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

	// Trust only the exported Root CA PEM (verifies full leaf -> Root CA chain)
	certPEM, err := GetTLSCertificatePEM()
	if err != nil {
		t.Fatalf("GetTLSCertificatePEM failed: %v", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(certPEM) {
		t.Fatal("Failed to append Root CA cert to client test pool")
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

	// 3. Download /cert.crt over HTTPS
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
