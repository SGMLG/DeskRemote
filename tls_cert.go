package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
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

var (
	tlsCertMu       sync.RWMutex
	cachedTLSCert   *tls.Certificate
	cachedCertBytes []byte
)

// getTLSCertPaths returns absolute paths to cert.pem and key.pem in executable directory.
func getTLSCertPaths() (certPath, keyPath string) {
	dir := getExecutableDir()
	return filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
}

// GenerateSelfSignedECDSA creates a new self-signed ECDSA certificate for LAN and localhost.
func GenerateSelfSignedECDSA() ([]byte, []byte, error) {
	privKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to generate ECDSA key: %w", err)
	}

	serialLimit := new(big.Int).Lsh(big.NewInt(1), 128)
	serialNum, err := rand.Int(rand.Reader, serialLimit)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to generate serial number: %w", err)
	}

	template := x509.Certificate{
		SerialNumber: serialNum,
		Subject: pkix.Name{
			CommonName:   "DeskRemote Local Server",
			Organization: []string{"DeskRemote"},
		},
		NotBefore:             time.Now().Add(-1 * time.Hour),
		NotAfter:              time.Now().Add(10 * 365 * 24 * time.Hour), // 10 years validity
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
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
	dnsMap := make(map[string]bool)
	dnsMap["localhost"] = true
	dnsMap["deskremote.local"] = true
	if hostname, err := os.Hostname(); err == nil && hostname != "" {
		dnsMap[hostname] = true
		dnsMap[strings.ToLower(hostname)] = true
		dnsMap[hostname+".local"] = true
	}
	for name := range dnsMap {
		template.DNSNames = append(template.DNSNames, name)
	}

	derBytes, err := x509.CreateCertificate(rand.Reader, &template, &template, &privKey.PublicKey, privKey)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create x509 certificate: %w", err)
	}

	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: derBytes})

	keyBytes, err := x509.MarshalECPrivateKey(privKey)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to marshal ECDSA key: %w", err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyBytes})

	return certPEM, keyPEM, nil
}

// isTLSCertValid checks if certificate is not expired and covers current primary IP.
func isTLSCertValid(leaf *x509.Certificate) bool {
	if time.Now().After(leaf.NotAfter.Add(-24 * time.Hour)) {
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

// GetOrCreateTLSCertificate returns a valid tls.Certificate, generating and persisting if necessary.
func GetOrCreateTLSCertificate() (tls.Certificate, error) {
	tlsCertMu.Lock()
	defer tlsCertMu.Unlock()

	if cachedTLSCert != nil {
		return *cachedTLSCert, nil
	}

	certPath, keyPath := getTLSCertPaths()

	// Try reading existing certificate
	certData, errCert := os.ReadFile(certPath)
	keyData, errKey := os.ReadFile(keyPath)

	needGenerate := errCert != nil || errKey != nil

	if !needGenerate {
		cert, err := tls.X509KeyPair(certData, keyData)
		if err == nil && len(cert.Certificate) > 0 {
			leaf, errParse := x509.ParseCertificate(cert.Certificate[0])
			if errParse == nil && isTLSCertValid(leaf) {
				cachedTLSCert = &cert
				cachedCertBytes = certData
				return cert, nil
			}
		}
	}

	// Generate fresh ECDSA self-signed certificate
	certPEM, keyPEM, err := GenerateSelfSignedECDSA()
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("failed to generate TLS certificate: %w", err)
	}

	// Save to disk atomically or directly
	_ = os.WriteFile(certPath, certPEM, 0644)
	_ = os.WriteFile(keyPath, keyPEM, 0600)

	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("failed to parse generated TLS key pair: %w", err)
	}

	cachedTLSCert = &cert
	cachedCertBytes = certPEM
	logToFile(fmt.Sprintf("[TLS] Сгенерирован новый самоподписанный ECDSA TLS сертификат: %s", certPath))
	return cert, nil
}

// GetTLSConfig returns a tls.Config configured with the local self-signed certificate.
func GetTLSConfig() (*tls.Config, error) {
	cert, err := GetOrCreateTLSCertificate()
	if err != nil {
		return nil, err
	}
	return &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS12,
	}, nil
}

// GetTLSCertificatePEM returns raw PEM bytes of the active certificate.
func GetTLSCertificatePEM() ([]byte, error) {
	tlsCertMu.RLock()
	data := cachedCertBytes
	tlsCertMu.RUnlock()

	if len(data) > 0 {
		return data, nil
	}

	_, err := GetOrCreateTLSCertificate()
	if err != nil {
		return nil, err
	}

	tlsCertMu.RLock()
	defer tlsCertMu.RUnlock()
	return cachedCertBytes, nil
}
