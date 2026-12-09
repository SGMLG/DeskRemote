package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"rsc.io/qr"
)

const (
	totpPeriodSeconds    = 30
	totpDigits           = 6
	totpSkewSteps        = 1
	pendingTOTPTTL       = 10 * time.Minute
	maxPendingTOTPSetups = 8
)

var totpBase32 = base32.StdEncoding.WithPadding(base32.NoPadding)

// generateTOTPSecret returns a random 160-bit Base32 secret (no padding) suitable for RFC 6238 authenticators.
func generateTOTPSecret() (string, error) {
	var raw [20]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return totpBase32.EncodeToString(raw[:]), nil
}

// formatTOTPSecretReadable groups a Base32 secret into 4-character blocks for manual entry.
func formatTOTPSecretReadable(secret string) string {
	clean := strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(secret), " ", ""))
	if len(clean) <= 4 {
		return clean
	}
	var b strings.Builder
	b.Grow(len(clean) + len(clean)/4)
	for i := 0; i < len(clean); i++ {
		if i > 0 && i%4 == 0 {
			b.WriteByte(' ')
		}
		b.WriteByte(clean[i])
	}
	return b.String()
}

// formatOTPAuthURI builds a standard otpauth://totp/ URI understood by Google Authenticator, Aegis, 1Password, etc.
func formatOTPAuthURI(issuer, account, secret string) string {
	issuer = strings.TrimSpace(issuer)
	if issuer == "" {
		issuer = "DeskRemote"
	}
	account = strings.TrimSpace(account)
	if account == "" {
		account = "Desktop"
	}
	label := url.PathEscape(issuer) + ":" + url.PathEscape(account)
	params := url.Values{}
	params.Set("secret", strings.ToUpper(strings.TrimSpace(secret)))
	params.Set("issuer", issuer)
	params.Set("algorithm", "SHA1")
	params.Set("digits", "6")
	params.Set("period", "30")
	return "otpauth://totp/" + label + "?" + params.Encode()
}

func normalizeTOTPCode(code string) (string, bool) {
	var digits [totpDigits]byte
	n := 0
	for i := 0; i < len(code); i++ {
		c := code[i]
		if c == ' ' || c == '-' || c == '\t' || c == '\r' || c == '\n' {
			continue
		}
		if c < '0' || c > '9' || n >= totpDigits {
			return "", false
		}
		digits[n] = c
		n++
	}
	if n != totpDigits {
		return "", false
	}
	return string(digits[:]), true
}

func computeTOTPCodeAtCounter(secret string, counter uint64) (string, error) {
	clean := strings.ToUpper(strings.ReplaceAll(strings.TrimRight(strings.TrimSpace(secret), "="), " ", ""))
	if clean == "" {
		return "", fmt.Errorf("empty TOTP secret")
	}
	key, err := totpBase32.DecodeString(clean)
	if err != nil {
		return "", fmt.Errorf("invalid Base32 TOTP secret: %w", err)
	}
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], counter)
	mac := hmac.New(sha1.New, key)
	_, _ = mac.Write(msg[:])
	sum := mac.Sum(nil)
	offset := sum[len(sum)-1] & 0x0f
	codeInt := (uint32(sum[offset]&0x7f) << 24) |
		(uint32(sum[offset+1]) << 16) |
		(uint32(sum[offset+2]) << 8) |
		uint32(sum[offset+3])
	return fmt.Sprintf("%06d", codeInt%1_000_000), nil
}

// computeTOTPCode calculates the 6-digit RFC 6238 SHA-1 TOTP code for timestamp at.
func computeTOTPCode(secret string, at time.Time) (string, error) {
	unix := at.Unix()
	if unix < 0 {
		return "", fmt.Errorf("timestamp precedes Unix epoch")
	}
	return computeTOTPCodeAtCounter(secret, uint64(unix/totpPeriodSeconds))
}

// verifyTOTPCode checks a 6-digit TOTP code across a +/-1 step window in constant time
// and rejects steps at or before lastUsedStep to prevent single-code replay.
func verifyTOTPCode(secret, code string, at time.Time, lastUsedStep int64) (bool, int64) {
	norm, ok := normalizeTOTPCode(code)
	if !ok {
		return false, 0
	}
	unix := at.Unix()
	if unix < 0 {
		return false, 0
	}
	curStep := unix / totpPeriodSeconds
	matched := false
	var matchedStep int64
	for offset := int64(-totpSkewSteps); offset <= int64(totpSkewSteps); offset++ {
		step := curStep + offset
		if step < 0 {
			continue
		}
		expected, err := computeTOTPCodeAtCounter(secret, uint64(step))
		if err != nil {
			return false, 0
		}
		if subtle.ConstantTimeCompare([]byte(norm), []byte(expected)) == 1 && step > lastUsedStep {
			matched = true
			matchedStep = step
		}
	}
	return matched, matchedStep
}

var totpReplayState = struct {
	sync.Mutex
	lastStep int64
}{}

func verifyAndConsumeTOTP(secret, code string, at time.Time) bool {
	totpReplayState.Lock()
	defer totpReplayState.Unlock()
	ok, step := verifyTOTPCode(secret, code, at, totpReplayState.lastStep)
	if !ok {
		return false
	}
	totpReplayState.lastStep = step
	return true
}

func setTOTPReplayLastStep(step int64) {
	totpReplayState.Lock()
	totpReplayState.lastStep = step
	totpReplayState.Unlock()
}

type pendingTOTPSetup struct {
	secret    string
	expiresAt time.Time
}

var pendingTOTPSetups = struct {
	sync.Mutex
	items map[string]pendingTOTPSetup
}{items: make(map[string]pendingTOTPSetup)}

func createPendingTOTPSetup(account string, now time.Time) (setupID, secret, uri, qrDataURI string, err error) {
	secret, err = generateTOTPSecret()
	if err != nil {
		return "", "", "", "", err
	}
	var rawID [16]byte
	if _, err = rand.Read(rawID[:]); err != nil {
		return "", "", "", "", err
	}
	setupID = hex.EncodeToString(rawID[:])
	uri = formatOTPAuthURI("DeskRemote", account, secret)
	if dataURI, qrErr := renderQRCodeSVGDataURI(uri); qrErr == nil {
		qrDataURI = dataURI
	}

	pendingTOTPSetups.Lock()
	for id, item := range pendingTOTPSetups.items {
		if now.After(item.expiresAt) {
			delete(pendingTOTPSetups.items, id)
		}
	}
	if len(pendingTOTPSetups.items) >= maxPendingTOTPSetups {
		var oldestID string
		var oldestExp time.Time
		for id, item := range pendingTOTPSetups.items {
			if oldestID == "" || item.expiresAt.Before(oldestExp) {
				oldestID, oldestExp = id, item.expiresAt
			}
		}
		delete(pendingTOTPSetups.items, oldestID)
	}
	pendingTOTPSetups.items[setupID] = pendingTOTPSetup{
		secret:    secret,
		expiresAt: now.Add(pendingTOTPTTL),
	}
	pendingTOTPSetups.Unlock()
	return setupID, secret, uri, qrDataURI, nil
}

// consumePendingTOTPSetup verifies code against setupID and removes the setup entry only on success or expiry.
func consumePendingTOTPSetup(setupID, code string, now time.Time) (secret string, usedStep int64, ok bool) {
	if len(setupID) != 32 {
		return "", 0, false
	}
	pendingTOTPSetups.Lock()
	defer pendingTOTPSetups.Unlock()
	item, exists := pendingTOTPSetups.items[setupID]
	if !exists {
		return "", 0, false
	}
	if now.After(item.expiresAt) {
		delete(pendingTOTPSetups.items, setupID)
		return "", 0, false
	}
	valid, step := verifyTOTPCode(item.secret, code, now, 0)
	if !valid {
		return "", 0, false
	}
	delete(pendingTOTPSetups.items, setupID)
	return item.secret, step, true
}

// renderQRCodeSVGDataURI encodes content into an offline ISO/IEC 18004 QR SVG wrapped in a base64 data URI,
// compatible with strict CSP img-src 'self' blob: data: and zero outbound network calls.
func renderQRCodeSVGDataURI(content string) (string, error) {
	code, err := qr.Encode(content, qr.M)
	if err != nil {
		return "", err
	}
	const quiet = 4
	total := code.Size + quiet*2
	var b strings.Builder
	b.Grow(total * total * 3)
	fmt.Fprintf(&b, `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %d %d" width="220" height="220" shape-rendering="crispEdges"><rect width="100%%" height="100%%" fill="#ffffff"/><path fill="#000000" d="`, total, total)
	for y := 0; y < code.Size; y++ {
		for x := 0; x < code.Size; x++ {
			if code.Black(x, y) {
				fmt.Fprintf(&b, "M%d %dh1v1h-1z", x+quiet, y+quiet)
			}
		}
	}
	b.WriteString(`"/></svg>`)
	return "data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString([]byte(b.String())), nil
}
