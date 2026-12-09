package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	rootCACertLifetime     = 10 * 365 * 24 * time.Hour
	leafCertLifetime       = 365 * 24 * time.Hour
	maxAcceptedLeafSpan    = 825 * 24 * time.Hour // Apple iOS/macOS private CA leaf validity ceiling
	leafRenewalLeadWindow  = 30 * 24 * time.Hour
	rootCARenewalWindow    = 90 * 24 * time.Hour
)

var (
	tlsCertMu          sync.RWMutex
	cachedTLSCert      *tls.Certificate
	cachedLeafCert     *x509.Certificate
	cachedCACert       *x509.Certificate
	cachedCACertBytes  []byte
	tlsCertDirOverride string // test-only override to avoid mutating workspace certificates
)

func getTLSCertDir() string {
	if tlsCertDirOverride != "" {
		return tlsCertDirOverride
	}
	return getExecutableDir()
}

// getTLSCertPaths returns absolute paths to leaf cert/key files.
func getTLSCertPaths() (certPath, keyPath string) {
	dir := getTLSCertDir()
	return filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
}

// getTLSCAPaths returns absolute paths to Root CA cert and DPAPI-encrypted private key.
func getTLSCAPaths() (caCertPath, caKeyPath string) {
	dir := getTLSCertDir()
	return filepath.Join(dir, "ca-cert.pem"), filepath.Join(dir, "ca-key.dpapi")
}

func resetTLSCertCache() {
	tlsCertMu.Lock()
	cachedTLSCert = nil
	cachedLeafCert = nil
	cachedCACert = nil
	cachedCACertBytes = nil
	tlsCertMu.Unlock()
}

func computeSubjectKeyID(pub *ecdsa.PublicKey) []byte {
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return nil
	}
	sum := sha256.Sum256(der)
	return sum[:20]
}

func newRandomSerialNumber() (*big.Int, error) {
	serialLimit := new(big.Int).Lsh(big.NewInt(1), 128)
	return rand.Int(rand.Reader, serialLimit)
}

// GenerateRootCAECDSA creates a long-lived (10-year) local Root CA ECDSA P-256 certificate
// used exclusively to sign short-lived LAN server leaf certificates.
func GenerateRootCAECDSA() ([]byte, []byte, error) {
	privKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to generate Root CA ECDSA key: %w", err)
	}
	serialNum, err := newRandomSerialNumber()
	if err != nil {
		return nil, nil, fmt.Errorf("failed to generate Root CA serial number: %w", err)
	}

	now := time.Now()
	template := x509.Certificate{
		SerialNumber: serialNum,
		Subject: pkix.Name{
			CommonName:   "DeskRemote Local Root CA",
			Organization: []string{"DeskRemote"},
		},
		NotBefore:             now.Add(-1 * time.Hour),
		NotAfter:              now.Add(rootCACertLifetime),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLen:            0,
		MaxPathLenZero:        true,
		SubjectKeyId:          computeSubjectKeyID(&privKey.PublicKey),
	}

	derBytes, err := x509.CreateCertificate(rand.Reader, &template, &template, &privKey.PublicKey, privKey)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create Root CA x509 certificate: %w", err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: derBytes})

	keyBytes, err := x509.MarshalECPrivateKey(privKey)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to marshal Root CA ECDSA key: %w", err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyBytes})
	return certPEM, keyPEM, nil
}

// GenerateLeafECDSA creates a 365-day end-entity server certificate (IsCA=false) signed by caCert/caKey
// covering loopback, all local LAN IPv4 addresses, localhost, deskremote.local, and the host name.
func GenerateLeafECDSA(caCert *x509.Certificate, caKey *ecdsa.PrivateKey) ([]byte, []byte, error) {
	if caCert == nil || caKey == nil {
		return nil, nil, fmt.Errorf("parent Root CA certificate and key are required")
	}
	privKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to generate server ECDSA key: %w", err)
	}
	serialNum, err := newRandomSerialNumber()
	if err != nil {
		return nil, nil, fmt.Errorf("failed to generate server serial number: %w", err)
	}

	now := time.Now()
	template := x509.Certificate{
		SerialNumber: serialNum,
		Subject: pkix.Name{
			CommonName:   "DeskRemote Local Server",
			Organization: []string{"DeskRemote"},
		},
		NotBefore:             now.Add(-1 * time.Hour),
		NotAfter:              now.Add(leafCertLifetime),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  false,
		SubjectKeyId:          computeSubjectKeyID(&privKey.PublicKey),
		AuthorityKeyId:        caCert.SubjectKeyId,
	}

	// 1. IP SANs: loopback, all physical LAN IPs, and primary IP
	ipMap := make(map[string]net.IP)
	ipMap["127.0.0.1"] = net.ParseIP("127.0.0.1")
	ipMap["::1"] = net.ParseIP("::1")
	for _, ipStr := range GetLocalIPv4Addresses() {
		if ip := net.ParseIP(ipStr); ip != nil {
			ipMap[ipStr] = ip
		}
	}
	if primary := GetPrimaryLocalIP(); primary != "" {
		if ip := net.ParseIP(primary); ip != nil {
			ipMap[primary] = ip
		}
	}
	for _, ip := range ipMap {
		template.IPAddresses = append(template.IPAddresses, ip)
	}

	// 2. DNS SANs: localhost, deskremote.local, and hostnames
	dnsMap := map[string]bool{
		"localhost":        true,
		"deskremote.local": true,
	}
	if hostname, err := os.Hostname(); err == nil && hostname != "" {
		dnsMap[hostname] = true
		dnsMap[strings.ToLower(hostname)] = true
		dnsMap[hostname+".local"] = true
	}
	for name := range dnsMap {
		template.DNSNames = append(template.DNSNames, name)
	}

	derBytes, err := x509.CreateCertificate(rand.Reader, &template, caCert, &privKey.PublicKey, caKey)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create server leaf certificate: %w", err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: derBytes})

	keyBytes, err := x509.MarshalECPrivateKey(privKey)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to marshal server ECDSA key: %w", err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyBytes})
	return certPEM, keyPEM, nil
}

func parseCertAndECKey(certPEM, keyPEM []byte) (*x509.Certificate, *ecdsa.PrivateKey, error) {
	certBlock, _ := pem.Decode(certPEM)
	if certBlock == nil || certBlock.Type != "CERTIFICATE" {
		return nil, nil, fmt.Errorf("invalid certificate PEM")
	}
	cert, err := x509.ParseCertificate(certBlock.Bytes)
	if err != nil {
		return nil, nil, err
	}
	keyBlock, _ := pem.Decode(keyPEM)
	if keyBlock == nil {
		return nil, nil, fmt.Errorf("invalid private key PEM")
	}
	key, err := x509.ParseECPrivateKey(keyBlock.Bytes)
	if err != nil {
		return nil, nil, err
	}
	return cert, key, nil
}

func loadOrCreateRootCA(caCertPath, caKeyPath string) (*x509.Certificate, *ecdsa.PrivateKey, []byte, error) {
	certData, errCert := os.ReadFile(caCertPath)
	encKeyData, errKey := os.ReadFile(caKeyPath)
	if errCert == nil && errKey == nil {
		if keyPEM, errDec := unprotectBytesDPAPI(encKeyData); errDec == nil {
			if caCert, caKey, errParse := parseCertAndECKey(certData, keyPEM); errParse == nil {
				if caCert.IsCA && time.Now().Before(caCert.NotAfter.Add(-rootCARenewalWindow)) {
					return caCert, caKey, certData, nil
				}
			}
		} else {
			logToFile(fmt.Sprintf("[TLS] Не удалось расшифровать ключ Root CA через DPAPI (%v); будет создан новый Root CA.", errDec))
		}
	}

	caCertPEM, caKeyPEM, err := GenerateRootCAECDSA()
	if err != nil {
		return nil, nil, nil, err
	}
	encCAKey, err := protectBytesDPAPI(caKeyPEM)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to protect Root CA key with DPAPI: %w", err)
	}
	caCert, caKey, err := parseCertAndECKey(caCertPEM, caKeyPEM)
	if err != nil {
		return nil, nil, nil, err
	}

	if err := os.WriteFile(caCertPath, caCertPEM, 0644); err != nil {
		logToFile(fmt.Sprintf("[TLS] Предупреждение: не удалось сохранить ca-cert.pem: %v", err))
	}
	if err := os.WriteFile(caKeyPath, encCAKey, 0600); err != nil {
		logToFile(fmt.Sprintf("[TLS] Предупреждение: не удалось сохранить ca-key.dpapi: %v", err))
	} else if aclErr := restrictFileACLToPrivileged(caKeyPath); aclErr != nil {
		logToFile(fmt.Sprintf("[TLS] Предупреждение: не удалось ограничить ACL для ca-key.dpapi: %v", aclErr))
	}
	logToFile(fmt.Sprintf("[TLS] Создан новый локальный Root CA (ECDSA P-256, ключ защищён DPAPI + ACL): %s", caCertPath))
	return caCert, caKey, caCertPEM, nil
}

// isTLSCertValidForCA checks that leaf is a non-CA end-entity server certificate, satisfies the
// 825-day private CA validity limit, is not nearing expiry, chains to caCert, and covers current primary LAN IP.
func isTLSCertValidForCA(leaf, caCert *x509.Certificate) bool {
	if leaf == nil || caCert == nil || leaf.IsCA {
		return false
	}
	now := time.Now()
	if now.Before(leaf.NotBefore) || now.After(leaf.NotAfter.Add(-leafRenewalLeadWindow)) {
		return false
	}
	if leaf.NotAfter.Sub(leaf.NotBefore) > maxAcceptedLeafSpan {
		return false
	}
	roots := x509.NewCertPool()
	roots.AddCert(caCert)
	if _, err := leaf.Verify(x509.VerifyOptions{
		Roots:       roots,
		CurrentTime: now,
		KeyUsages:   []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}); err != nil {
		return false
	}
	primaryIP := GetPrimaryLocalIP()
	if primaryIP == "" {
		return true
	}
	target := net.ParseIP(primaryIP)
	if target == nil {
		return true
	}
	for _, ip := range leaf.IPAddresses {
		if ip.Equal(target) {
			return true
		}
	}
	return false
}

// GetOrCreateTLSCertificate returns a valid [leaf, RootCA] tls.Certificate, creating the DPAPI-protected
// Root CA if missing and transparently re-issuing the 365-day leaf cert whenever the host LAN IP changes.
func GetOrCreateTLSCertificate() (tls.Certificate, error) {
	tlsCertMu.RLock()
	if cachedTLSCert != nil && cachedLeafCert != nil && cachedCACert != nil && isTLSCertValidForCA(cachedLeafCert, cachedCACert) {
		cert := *cachedTLSCert
		tlsCertMu.RUnlock()
		return cert, nil
	}
	tlsCertMu.RUnlock()

	tlsCertMu.Lock()
	defer tlsCertMu.Unlock()

	if cachedTLSCert != nil && cachedLeafCert != nil && cachedCACert != nil && isTLSCertValidForCA(cachedLeafCert, cachedCACert) {
		return *cachedTLSCert, nil
	}

	caCertPath, caKeyPath := getTLSCAPaths()
	caCert, caKey, caCertPEM, err := loadOrCreateRootCA(caCertPath, caKeyPath)
	if err != nil {
		return tls.Certificate{}, err
	}

	certPath, keyPath := getTLSCertPaths()
	certData, errCert := os.ReadFile(certPath)
	keyData, errKey := os.ReadFile(keyPath)
	if errCert == nil && errKey == nil {
		if pair, err := tls.X509KeyPair(certData, keyData); err == nil && len(pair.Certificate) > 0 {
			if leaf, errParse := x509.ParseCertificate(pair.Certificate[0]); errParse == nil {
				if isTLSCertValidForCA(leaf, caCert) {
					if len(pair.Certificate) == 1 {
						pair.Certificate = append(pair.Certificate, caCert.Raw)
					}
					cachedTLSCert = &pair
					cachedLeafCert = leaf
					cachedCACert = caCert
					cachedCACertBytes = caCertPEM
					return pair, nil
				}
				if leaf.IsCA {
					logToFile("[TLS] Обнаружен устаревший одноуровневый сертификат (IsCA=true). Выполняется миграция на Root CA + серверный сертификат (365 дн.). Установите обновлённый /cert.crt на устройствах один раз.")
				}
			}
		}
	}

	leafCertPEM, leafKeyPEM, err := GenerateLeafECDSA(caCert, caKey)
	if err != nil {
		return tls.Certificate{}, err
	}
	chainPEM := append(append([]byte(nil), leafCertPEM...), caCertPEM...)
	if err := os.WriteFile(certPath, chainPEM, 0644); err != nil {
		logToFile(fmt.Sprintf("[TLS] Предупреждение: не удалось сохранить cert.pem: %v", err))
	}
	if err := os.WriteFile(keyPath, leafKeyPEM, 0600); err != nil {
		logToFile(fmt.Sprintf("[TLS] Предупреждение: не удалось сохранить key.pem: %v", err))
	} else if aclErr := restrictFileACLToPrivileged(keyPath); aclErr != nil {
		logToFile(fmt.Sprintf("[TLS] Предупреждение: не удалось ограничить ACL для key.pem: %v", aclErr))
	}

	pair, err := tls.X509KeyPair(chainPEM, leafKeyPEM)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("failed to parse generated TLS key pair: %w", err)
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("failed to parse generated leaf certificate: %w", err)
	}

	cachedTLSCert = &pair
	cachedLeafCert = leaf
	cachedCACert = caCert
	cachedCACertBytes = caCertPEM
	logToFile(fmt.Sprintf("[TLS] Выпущен серверный ECDSA сертификат (365 дн., IsCA=false, подписан Root CA): %s", certPath))
	return pair, nil
}

// GetTLSConfig returns a tls.Config serving the active leaf+CA chain and dynamically rotating
// the leaf certificate on incoming TLS handshakes if the machine's LAN IP changes.
func GetTLSConfig() (*tls.Config, error) {
	cert, err := GetOrCreateTLSCertificate()
	if err != nil {
		return nil, err
	}
	return &tls.Config{
		Certificates: []tls.Certificate{cert},
		GetCertificate: func(_ *tls.ClientHelloInfo) (*tls.Certificate, error) {
			current, err := GetOrCreateTLSCertificate()
			if err != nil {
				return nil, err
			}
			return &current, nil
		},
		MinVersion: tls.VersionTLS12,
	}, nil
}

// GetTLSCertificatePEM returns the raw PEM bytes of the local Root CA certificate (/cert.crt)
// so clients trust the current and all future auto-rotated server leaf certificates.
func GetTLSCertificatePEM() ([]byte, error) {
	tlsCertMu.RLock()
	data := cachedCACertBytes
	tlsCertMu.RUnlock()
	if len(data) > 0 {
		return data, nil
	}
	if _, err := GetOrCreateTLSCertificate(); err != nil {
		return nil, err
	}
	tlsCertMu.RLock()
	defer tlsCertMu.RUnlock()
	return cachedCACertBytes, nil
}
