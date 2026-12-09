package main

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode"
)

const (
	trustedDeviceCookieName    = "deskremote_device"
	trustedDeviceTTL           = 30 * 24 * time.Hour
	maxTrustedDevices          = 16
	trustedDeviceTouchInterval = time.Hour
	deviceClaimTTL             = 60 * time.Second
	maxDeviceClaimTokens       = 16
)

// TrustedDevice persists only the SHA-256 hash of an issued 30-day HttpOnly bypass cookie for TOTP 2FA.
type TrustedDevice struct {
	ID         string    `json:"id"`
	Label      string    `json:"label"`
	TokenHash  string    `json:"token_hash"`
	CreatedAt  time.Time `json:"created_at"`
	LastUsedAt time.Time `json:"last_used_at"`
	ExpiresAt  time.Time `json:"expires_at"`
}

// TrustedDevicePublic is the sanitized view exposed to the authenticated Security settings UI.
type TrustedDevicePublic struct {
	ID         string    `json:"id"`
	Label      string    `json:"label"`
	CreatedAt  time.Time `json:"created_at"`
	LastUsedAt time.Time `json:"last_used_at"`
	ExpiresAt  time.Time `json:"expires_at"`
	Current    bool      `json:"current"`
}

func hashDeviceToken(rawToken string) string {
	sum := sha256.Sum256([]byte(rawToken))
	return hex.EncodeToString(sum[:])
}

func isHexStringOfLen(s string, want int) bool {
	if len(s) != want {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func readTrustedDeviceCookie(r *http.Request) string {
	if r == nil {
		return ""
	}
	cookie, err := r.Cookie(trustedDeviceCookieName)
	if err != nil {
		return ""
	}
	val := strings.TrimSpace(cookie.Value)
	if !isHexStringOfLen(val, 64) {
		return ""
	}
	return strings.ToLower(val)
}

func isSecureHTTPRequest(r *http.Request) bool {
	if r == nil {
		return false
	}
	if r.TLS != nil {
		return true
	}
	if strings.TrimSpace(r.Header.Get("CF-Ray")) != "" {
		return true
	}
	proto := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Proto"), ",")[0])
	return strings.EqualFold(proto, "https")
}

func setTrustedDeviceCookie(w http.ResponseWriter, r *http.Request, rawToken string, ttl time.Duration) {
	maxAge := int(ttl.Seconds())
	http.SetCookie(w, &http.Cookie{
		Name:     trustedDeviceCookieName,
		Value:    rawToken,
		Path:     "/",
		MaxAge:   maxAge,
		Expires:  time.Now().Add(ttl),
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   isSecureHTTPRequest(r),
	})
}

func clearTrustedDeviceCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     trustedDeviceCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		Expires:  time.Unix(0, 0),
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   isSecureHTTPRequest(r),
	})
}

func sanitizeDeviceLabel(raw string) string {
	var b strings.Builder
	count := 0
	for _, r := range strings.TrimSpace(raw) {
		if unicode.IsControl(r) {
			continue
		}
		if count >= 64 {
			break
		}
		b.WriteRune(r)
		count++
	}
	return strings.TrimSpace(b.String())
}

func deriveDeviceLabel(userAgent, customLabel string) string {
	if clean := sanitizeDeviceLabel(customLabel); clean != "" {
		return clean
	}
	ua := userAgent
	browser := "Браузер"
	switch {
	case strings.Contains(ua, "Edg/") || strings.Contains(ua, "EdgA/") || strings.Contains(ua, "EdgiOS/"):
		browser = "Edge"
	case strings.Contains(ua, "OPR/") || strings.Contains(ua, "Opera"):
		browser = "Opera"
	case strings.Contains(ua, "YaBrowser/"):
		browser = "Яндекс.Браузер"
	case strings.Contains(ua, "Firefox/") || strings.Contains(ua, "FxiOS/"):
		browser = "Firefox"
	case strings.Contains(ua, "Chrome/") || strings.Contains(ua, "CriOS/"):
		browser = "Chrome"
	case strings.Contains(ua, "Safari/"):
		browser = "Safari"
	}
	platform := ""
	switch {
	case strings.Contains(ua, "iPhone"):
		platform = "iPhone"
	case strings.Contains(ua, "iPad"):
		platform = "iPad"
	case strings.Contains(ua, "Android"):
		platform = "Android"
	case strings.Contains(ua, "Windows"):
		platform = "Windows"
	case strings.Contains(ua, "Macintosh") || strings.Contains(ua, "Mac OS X"):
		platform = "macOS"
	case strings.Contains(ua, "Linux"):
		platform = "Linux"
	}
	if platform != "" {
		return browser + " · " + platform
	}
	return browser
}

func pruneTrustedDevices(list []TrustedDevice, now time.Time) ([]TrustedDevice, bool) {
	if len(list) == 0 {
		return nil, false
	}
	out := make([]TrustedDevice, 0, len(list))
	changed := false
	for _, d := range list {
		if d.ID == "" || !isHexStringOfLen(d.TokenHash, 64) || now.After(d.ExpiresAt) {
			changed = true
			continue
		}
		out = append(out, d)
	}
	return out, changed
}

func findValidTrustedDevice(list []TrustedDevice, rawToken string, now time.Time) int {
	if !isHexStringOfLen(rawToken, 64) || len(list) == 0 {
		return -1
	}
	wantHash := []byte(hashDeviceToken(strings.ToLower(rawToken)))
	matchIdx := -1
	for i, d := range list {
		if now.After(d.ExpiresAt) || len(d.TokenHash) != 64 {
			continue
		}
		if subtle.ConstantTimeCompare([]byte(strings.ToLower(d.TokenHash)), wantHash) == 1 {
			matchIdx = i
		}
	}
	return matchIdx
}

func appendTrustedDevice(list []TrustedDevice, label string, now time.Time) ([]TrustedDevice, TrustedDevice, string, error) {
	var rawBytes [32]byte
	if _, err := rand.Read(rawBytes[:]); err != nil {
		return nil, TrustedDevice{}, "", err
	}
	var idBytes [8]byte
	if _, err := rand.Read(idBytes[:]); err != nil {
		return nil, TrustedDevice{}, "", err
	}
	rawToken := hex.EncodeToString(rawBytes[:])
	entry := TrustedDevice{
		ID:         hex.EncodeToString(idBytes[:]),
		Label:      deriveDeviceLabel("", label),
		TokenHash:  hashDeviceToken(rawToken),
		CreatedAt:  now.UTC(),
		LastUsedAt: now.UTC(),
		ExpiresAt:  now.UTC().Add(trustedDeviceTTL),
	}

	out, _ := pruneTrustedDevices(list, now)
	for len(out) >= maxTrustedDevices {
		oldestIdx := 0
		for i := 1; i < len(out); i++ {
			if out[i].LastUsedAt.Before(out[oldestIdx].LastUsedAt) {
				oldestIdx = i
			}
		}
		out = append(out[:oldestIdx], out[oldestIdx+1:]...)
	}
	out = append(out, entry)
	return out, entry, rawToken, nil
}

func revokeTrustedDevice(list []TrustedDevice, id string, revokeAll bool) ([]TrustedDevice, bool, string) {
	if revokeAll {
		if len(list) == 0 {
			return nil, false, ""
		}
		return nil, true, ""
	}
	if id == "" || len(list) == 0 {
		return list, false, ""
	}
	out := make([]TrustedDevice, 0, len(list))
	removed := false
	var removedHash string
	for _, d := range list {
		if d.ID == id {
			removed = true
			removedHash = d.TokenHash
			continue
		}
		out = append(out, d)
	}
	return out, removed, removedHash
}

type deviceClaimEntry struct {
	label     string
	expiresAt time.Time
}

var deviceClaimTokens = struct {
	sync.Mutex
	items map[string]deviceClaimEntry
}{items: make(map[string]deviceClaimEntry)}

// issueDeviceClaimToken creates a short-lived single-use token returned in WebSocket auth_ok
// so the browser can immediately claim an HttpOnly SameSite=Strict cookie over HTTPS/HTTP POST.
func issueDeviceClaimToken(label string) (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	claim := hex.EncodeToString(raw[:])
	now := time.Now()
	deviceClaimTokens.Lock()
	for k, v := range deviceClaimTokens.items {
		if now.After(v.expiresAt) {
			delete(deviceClaimTokens.items, k)
		}
	}
	if len(deviceClaimTokens.items) >= maxDeviceClaimTokens {
		var oldest string
		var oldestExp time.Time
		for k, v := range deviceClaimTokens.items {
			if oldest == "" || v.expiresAt.Before(oldestExp) {
				oldest, oldestExp = k, v.expiresAt
			}
		}
		delete(deviceClaimTokens.items, oldest)
	}
	deviceClaimTokens.items[claim] = deviceClaimEntry{
		label:     sanitizeDeviceLabel(label),
		expiresAt: now.Add(deviceClaimTTL),
	}
	deviceClaimTokens.Unlock()
	return claim, nil
}

func consumeDeviceClaimToken(claim string) (string, bool) {
	if !isHexStringOfLen(claim, 64) {
		return "", false
	}
	key := strings.ToLower(claim)
	deviceClaimTokens.Lock()
	defer deviceClaimTokens.Unlock()
	entry, ok := deviceClaimTokens.items[key]
	if !ok {
		return "", false
	}
	delete(deviceClaimTokens.items, key)
	if time.Now().After(entry.expiresAt) {
		return "", false
	}
	return entry.label, true
}
