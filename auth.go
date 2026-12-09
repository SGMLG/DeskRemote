package main

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	sessionLifetime           = 12 * time.Hour
	maxLiveSessions           = 128
	globalExtBackoffThreshold = 3
	globalExtFailDecay        = 15 * time.Minute
	globalExtMaxBackoff       = 30 * time.Second
	oneTimeLoginTTL           = 3 * time.Minute
	maxOneTimeLoginTokens     = 16
)

func validPIN(pin string) bool {
	if len(pin) < 6 || len(pin) > 16 {
		return false
	}
	for _, c := range pin {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

var sessionTokens = struct {
	sync.Mutex
	expires map[string]time.Time
}{expires: make(map[string]time.Time)}

type PinRateLimiter struct {
	mu                   sync.Mutex
	attempts             map[string]int
	attemptTimes         map[string]time.Time
	lockouts             map[string]time.Time
	globalExtFails       int
	globalExtLastFail    time.Time
	globalExtNextAllowed time.Time
	nowFunc              func() time.Time
}

func (limiter *PinRateLimiter) now() time.Time {
	if limiter.nowFunc != nil {
		return limiter.nowFunc()
	}
	return time.Now()
}

// calcGlobalPINBackoff returns progressive cooldown duration (1s -> 2s -> 4s -> 8s -> 16s -> cap 30s)
// for failed external PIN attempts across all non-LAN IP addresses without imposing permanent lockout.
func calcGlobalPINBackoff(fails int) time.Duration {
	if fails < globalExtBackoffThreshold {
		return 0
	}
	shift := fails - globalExtBackoffThreshold
	if shift > 5 {
		shift = 5
	}
	d := time.Duration(1<<shift) * time.Second
	if d > globalExtMaxBackoff {
		return globalExtMaxBackoff
	}
	return d
}

func isExternalAuthIP(ip string) bool {
	return !isPrivateOrLocalAddressStr(ip)
}

var rateLimiter = &PinRateLimiter{
	attempts:     make(map[string]int),
	attemptTimes: make(map[string]time.Time),
	lockouts:     make(map[string]time.Time),
}

func init() {
	// Background cleanup of expired RateLimiter entries to prevent memory leak
	go func() {
		ticker := time.NewTicker(10 * time.Minute)
		defer ticker.Stop()
		for range ticker.C {
			rateLimiter.mu.Lock()
			now := time.Now()
			for ip, lockUntil := range rateLimiter.lockouts {
				if now.After(lockUntil) {
					delete(rateLimiter.lockouts, ip)
					delete(rateLimiter.attempts, ip)
					if rateLimiter.attemptTimes != nil {
						delete(rateLimiter.attemptTimes, ip)
					}
				}
			}
			if rateLimiter.attemptTimes != nil {
				for ip, t := range rateLimiter.attemptTimes {
					if now.Sub(t) > 10*time.Minute {
						delete(rateLimiter.attempts, ip)
						delete(rateLimiter.attemptTimes, ip)
					}
				}
			}
			if rateLimiter.globalExtFails > 0 && now.Sub(rateLimiter.globalExtLastFail) > globalExtFailDecay {
				rateLimiter.globalExtFails = 0
				rateLimiter.globalExtLastFail = time.Time{}
				rateLimiter.globalExtNextAllowed = time.Time{}
			}
			rateLimiter.mu.Unlock()
		}
	}()
}

func getClientIP(r *http.Request) string {
	ip, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		ip = r.RemoteAddr
	}
	isLocal := ip == "127.0.0.1" || ip == "::1" || ip == "localhost"
	if isLocal {
		// Cloudflare Tunnel edge requests always attach CF-Ray.
		// Only trust proxy headers if CF-Ray is present and IP parses as valid.
		if r.Header.Get("CF-Ray") != "" {
			if cfIP := strings.TrimSpace(r.Header.Get("CF-Connecting-IP")); cfIP != "" && net.ParseIP(cfIP) != nil {
				return cfIP
			}
			if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
				parts := strings.Split(xff, ",")
				firstIP := strings.TrimSpace(parts[0])
				if net.ParseIP(firstIP) != nil {
					return firstIP
				}
			}
		}
	}
	return ip
}

func (limiter *PinRateLimiter) CheckAndVerify(r *http.Request, providedPin, expectedPin string) (bool, string) {
	ip := getClientIP(r)

	limiter.mu.Lock()
	defer limiter.mu.Unlock()

	if limiter.attempts == nil {
		limiter.attempts = make(map[string]int)
	}
	if limiter.attemptTimes == nil {
		limiter.attemptTimes = make(map[string]time.Time)
	}
	if limiter.lockouts == nil {
		limiter.lockouts = make(map[string]time.Time)
	}

	now := limiter.now()
	external := isExternalAuthIP(ip)
	if lockUntil, locked := limiter.lockouts[ip]; locked {
		if now.Before(lockUntil) {
			remaining := int(lockUntil.Sub(now).Seconds())
			if remaining < 1 {
				remaining = 1
			}
			return false, fmt.Sprintf("Слишком много неверных попыток. IP заблокирован на %d сек.", remaining)
		}
		delete(limiter.lockouts, ip)
		delete(limiter.attempts, ip)
		delete(limiter.attemptTimes, ip)
	}

	// Global progressive backoff across all external (non-LAN / non-loopback) IPs to slow distributed
	// brute-force attacks over public tunnels without permanently locking out or impacting local/LAN access.
	if external {
		if limiter.globalExtFails > 0 && now.Sub(limiter.globalExtLastFail) > globalExtFailDecay {
			limiter.globalExtFails = 0
			limiter.globalExtLastFail = time.Time{}
			limiter.globalExtNextAllowed = time.Time{}
		}
		if now.Before(limiter.globalExtNextAllowed) {
			remaining := int(limiter.globalExtNextAllowed.Sub(now).Seconds()) + 1
			return false, fmt.Sprintf("Слишком много неверных попыток с внешних адресов. Подождите %d сек.", remaining)
		}
	}

	if t, exists := limiter.attemptTimes[ip]; exists {
		if now.Sub(t) > 10*time.Minute {
			delete(limiter.attempts, ip)
			delete(limiter.attemptTimes, ip)
		}
	}

	valid := expectedPin != "" && subtle.ConstantTimeCompare([]byte(providedPin), []byte(expectedPin)) == 1
	if !valid {
		limiter.attempts[ip]++
		limiter.attemptTimes[ip] = now
		count := limiter.attempts[ip]
		if external {
			limiter.globalExtFails++
			limiter.globalExtLastFail = now
			if wait := calcGlobalPINBackoff(limiter.globalExtFails); wait > 0 {
				limiter.globalExtNextAllowed = now.Add(wait)
			}
		}
		if count >= 5 {
			limiter.lockouts[ip] = now.Add(5 * time.Minute)
			logToFile(fmt.Sprintf("[Security] IP %s заблокирован на 5 минут после %d неудачных попыток ввода PIN", ip, count))
			return false, "Слишком много неверных попыток. Доступ заблокирован на 5 минут."
		}
		logToFile(fmt.Sprintf("[Security] Неверный PIN от IP %s (попытка %d/5)", ip, count))
		return false, "Неверный PIN-код"
	}

	delete(limiter.attempts, ip)
	delete(limiter.attemptTimes, ip)
	if external {
		limiter.globalExtFails = 0
		limiter.globalExtLastFail = time.Time{}
		limiter.globalExtNextAllowed = time.Time{}
	}
	return true, ""
}

// ResetAll clears all recorded failed attempts, active IP lockouts, and global external backoff state.
func (limiter *PinRateLimiter) ResetAll() {
	limiter.mu.Lock()
	defer limiter.mu.Unlock()
	limiter.attempts = make(map[string]int)
	limiter.attemptTimes = make(map[string]time.Time)
	limiter.lockouts = make(map[string]time.Time)
	limiter.globalExtFails = 0
	limiter.globalExtLastFail = time.Time{}
	limiter.globalExtNextAllowed = time.Time{}
}

func issueSessionToken() (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	token := hex.EncodeToString(raw[:])
	now := time.Now()
	sessionTokens.Lock()
	for key, expiry := range sessionTokens.expires {
		if now.After(expiry) {
			delete(sessionTokens.expires, key)
		}
	}
	if len(sessionTokens.expires) >= maxLiveSessions {
		var oldest string
		var oldestExpiry time.Time
		for key, expiry := range sessionTokens.expires {
			if oldest == "" || expiry.Before(oldestExpiry) {
				oldest, oldestExpiry = key, expiry
			}
		}
		delete(sessionTokens.expires, oldest)
	}
	sessionTokens.expires[token] = now.Add(sessionLifetime)
	sessionTokens.Unlock()
	return token, nil
}

func validSessionToken(token string) bool {
	if len(token) != 64 {
		return false
	}
	sessionTokens.Lock()
	defer sessionTokens.Unlock()
	expiry, ok := sessionTokens.expires[token]
	if ok && time.Now().After(expiry) {
		delete(sessionTokens.expires, token)
		return false
	}
	return ok
}

func revokeSessionToken(token string) {
	sessionTokens.Lock()
	delete(sessionTokens.expires, token)
	sessionTokens.Unlock()
}

var oneTimeLoginTokens = struct {
	sync.Mutex
	expires map[string]time.Time
}{expires: make(map[string]time.Time)}

// issueOneTimeLoginToken generates a single-use 32-byte hex login token with a 3-minute TTL
// intended for Telegram URL fragments (#login=<token>) instead of sharing the static PIN in chat history.
func issueOneTimeLoginToken() (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	token := hex.EncodeToString(raw[:])
	now := time.Now()
	oneTimeLoginTokens.Lock()
	for k, exp := range oneTimeLoginTokens.expires {
		if now.After(exp) {
			delete(oneTimeLoginTokens.expires, k)
		}
	}
	if len(oneTimeLoginTokens.expires) >= maxOneTimeLoginTokens {
		var oldest string
		var oldestExp time.Time
		for k, exp := range oneTimeLoginTokens.expires {
			if oldest == "" || exp.Before(oldestExp) {
				oldest, oldestExp = k, exp
			}
		}
		delete(oneTimeLoginTokens.expires, oldest)
	}
	oneTimeLoginTokens.expires[token] = now.Add(oneTimeLoginTTL)
	oneTimeLoginTokens.Unlock()
	return token, nil
}

// consumeOneTimeLoginToken atomically validates and deletes a single-use login token.
func consumeOneTimeLoginToken(token string) bool {
	if len(token) != 64 {
		return false
	}
	oneTimeLoginTokens.Lock()
	defer oneTimeLoginTokens.Unlock()
	exp, ok := oneTimeLoginTokens.expires[token]
	if !ok {
		return false
	}
	delete(oneTimeLoginTokens.expires, token)
	return !time.Now().After(exp)
}
