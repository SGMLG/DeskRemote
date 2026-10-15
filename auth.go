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

const sessionLifetime = 12 * time.Hour
const maxLiveSessions = 128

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
	mu           sync.Mutex
	attempts     map[string]int
	attemptTimes map[string]time.Time
	lockouts     map[string]time.Time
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

	if limiter.attemptTimes == nil {
		limiter.attemptTimes = make(map[string]time.Time)
	}

	now := time.Now()
	if lockUntil, locked := limiter.lockouts[ip]; locked {
		if now.Before(lockUntil) {
			remaining := int(time.Until(lockUntil).Seconds())
			return false, fmt.Sprintf("Слишком много неверных попыток. IP заблокирован на %d сек.", remaining)
		}
		delete(limiter.lockouts, ip)
		delete(limiter.attempts, ip)
		delete(limiter.attemptTimes, ip)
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
	return true, ""
}

// ResetAll clears all recorded failed attempts and active IP lockouts.
func (limiter *PinRateLimiter) ResetAll() {
	limiter.mu.Lock()
	defer limiter.mu.Unlock()
	limiter.attempts = make(map[string]int)
	limiter.attemptTimes = make(map[string]time.Time)
	limiter.lockouts = make(map[string]time.Time)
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
