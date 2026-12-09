package main

import (
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"time"
)

func handleSecurityStatusAPI(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	if !checkPINAuth(r, "") {
		http.Error(w, `{"error":"Unauthorized"}`, http.StatusUnauthorized)
		return
	}

	now := time.Now()
	rawCookie := readTrustedDeviceCookie(r)

	globalCfgMu.Lock()
	pruned, changed := pruneTrustedDevices(globalCfg.TrustedDevices, now)
	if changed {
		globalCfg.TrustedDevices = pruned
		updated := globalCfg
		globalCfgMu.Unlock()
		if updated.PIN != "" {
			_ = saveConfig(updated)
		}
		globalCfgMu.RLock()
	} else {
		globalCfgMu.Unlock()
		globalCfgMu.RLock()
	}
	totpEnabled := globalCfg.TOTPEnabled && globalCfg.TOTPSecret != ""
	devicesCopy := append([]TrustedDevice(nil), globalCfg.TrustedDevices...)
	globalCfgMu.RUnlock()

	curIdx := findValidTrustedDevice(devicesCopy, rawCookie, now)
	pub := make([]TrustedDevicePublic, 0, len(devicesCopy))
	for i, d := range devicesCopy {
		pub = append(pub, TrustedDevicePublic{
			ID:         d.ID,
			Label:      d.Label,
			CreatedAt:  d.CreatedAt,
			LastUsedAt: d.LastUsedAt,
			ExpiresAt:  d.ExpiresAt,
			Current:    i == curIdx,
		})
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"totp_enabled":           totpEnabled,
		"is_local":               isLocalSetupRequest(r),
		"current_device_trusted": curIdx >= 0,
		"trusted_devices":        pub,
	})
}

func handleTOTPSetupAPI(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	if !checkPINAuth(r, "") {
		http.Error(w, `{"error":"Unauthorized"}`, http.StatusUnauthorized)
		return
	}
	host, err := os.Hostname()
	if err != nil || strings.TrimSpace(host) == "" {
		host = "Windows-PC"
	}
	setupID, secret, uri, qrDataURI, err := createPendingTOTPSetup(host, time.Now())
	if err != nil {
		http.Error(w, `{"error":"Не удалось сгенерировать секрет 2FA"}`, http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]string{
		"setup_id":         setupID,
		"secret":           secret,
		"secret_formatted": formatTOTPSecretReadable(secret),
		"otpauth_uri":      uri,
		"qr_data_uri":      qrDataURI,
	})
}

func handleTOTPEnableAPI(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	if !checkPINAuth(r, "") {
		http.Error(w, `{"error":"Unauthorized"}`, http.StatusUnauthorized)
		return
	}
	var req struct {
		SetupID string `json:"setup_id"`
		Code    string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"Некорректный JSON"}`, http.StatusBadRequest)
		return
	}
	secret, usedStep, ok := consumePendingTOTPSetup(strings.TrimSpace(req.SetupID), req.Code, time.Now())
	if !ok {
		http.Error(w, `{"error":"Неверный 6-значный код или срок настройки истёк"}`, http.StatusBadRequest)
		return
	}

	globalCfgMu.Lock()
	updated := globalCfg
	updated.TOTPSecret = secret
	updated.TOTPEnabled = true
	if err := saveConfig(updated); err != nil {
		globalCfgMu.Unlock()
		http.Error(w, `{"error":"Не удалось сохранить настройки 2FA"}`, http.StatusInternalServerError)
		return
	}
	globalCfg = updated
	globalCfgMu.Unlock()

	setTOTPReplayLastStep(usedStep)
	logToFile("[Security] Двухфакторная аутентификация (TOTP) включена")

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]bool{"success": true, "totp_enabled": true})
}

func handleTOTPDisableAPI(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	if !checkPINAuth(r, "") {
		http.Error(w, `{"error":"Unauthorized"}`, http.StatusUnauthorized)
		return
	}
	var req struct {
		Code string `json:"code"`
		Pin  string `json:"pin"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"Некорректный JSON"}`, http.StatusBadRequest)
		return
	}

	globalCfgMu.RLock()
	enabled := globalCfg.TOTPEnabled && globalCfg.TOTPSecret != ""
	secret := globalCfg.TOTPSecret
	expectedPIN := globalCfg.PIN
	globalCfgMu.RUnlock()

	if !enabled {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(map[string]bool{"success": true, "totp_enabled": false})
		return
	}

	verified := false
	var errMsg string
	if strings.TrimSpace(req.Code) != "" {
		verified, errMsg = totpRateLimiter.CheckAndVerifyFunc(r, "Неверный код 2FA", func() bool {
			return verifyAndConsumeTOTP(secret, req.Code, time.Now())
		})
	} else if isLocalSetupRequest(r) && req.Pin != "" {
		verified, errMsg = rateLimiter.CheckAndVerify(r, req.Pin, expectedPIN)
	} else if isLocalSetupRequest(r) {
		errMsg = "Введите текущий 6-значный код 2FA или PIN-код"
	} else {
		errMsg = "Для удалённого отключения 2FA введите текущий 6-значный код"
	}
	if !verified {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": errMsg})
		return
	}

	globalCfgMu.Lock()
	updated := globalCfg
	updated.TOTPEnabled = false
	updated.TOTPSecret = ""
	if err := saveConfig(updated); err != nil {
		globalCfgMu.Unlock()
		http.Error(w, `{"error":"Не удалось сохранить настройки 2FA"}`, http.StatusInternalServerError)
		return
	}
	globalCfg = updated
	globalCfgMu.Unlock()

	setTOTPReplayLastStep(0)
	logToFile("[Security] Двухфакторная аутентификация (TOTP) отключена")

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]bool{"success": true, "totp_enabled": false})
}

func handleTrustedDeviceClaimAPI(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	if !checkPINAuth(r, "") {
		http.Error(w, `{"error":"Unauthorized"}`, http.StatusUnauthorized)
		return
	}
	var req struct {
		Claim string `json:"claim"`
		Label string `json:"label"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"Некорректный JSON"}`, http.StatusBadRequest)
		return
	}
	savedLabel, ok := consumeDeviceClaimToken(strings.TrimSpace(req.Claim))
	if !ok {
		http.Error(w, `{"error":"Токен регистрации устройства недействителен или истёк"}`, http.StatusForbidden)
		return
	}
	label := deriveDeviceLabel(r.UserAgent(), req.Label)
	if savedLabel != "" && sanitizeDeviceLabel(req.Label) == "" {
		label = savedLabel
	}

	now := time.Now()
	globalCfgMu.Lock()
	updated := globalCfg
	newList, entry, rawToken, err := appendTrustedDevice(updated.TrustedDevices, label, now)
	if err != nil {
		globalCfgMu.Unlock()
		http.Error(w, `{"error":"Не удалось создать токен устройства"}`, http.StatusInternalServerError)
		return
	}
	updated.TrustedDevices = newList
	if err := saveConfig(updated); err != nil {
		globalCfgMu.Unlock()
		http.Error(w, `{"error":"Не удалось сохранить доверенное устройство"}`, http.StatusInternalServerError)
		return
	}
	globalCfg = updated
	globalCfgMu.Unlock()

	setTrustedDeviceCookie(w, r, rawToken, trustedDeviceTTL)
	logToFile("[Security] Добавлено доверенное устройство на 30 дней: " + entry.Label)

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"success": true,
		"device": TrustedDevicePublic{
			ID:         entry.ID,
			Label:      entry.Label,
			CreatedAt:  entry.CreatedAt,
			LastUsedAt: entry.LastUsedAt,
			ExpiresAt:  entry.ExpiresAt,
			Current:    true,
		},
	})
}

func handleTrustedDeviceRevokeAPI(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	if !checkPINAuth(r, "") {
		http.Error(w, `{"error":"Unauthorized"}`, http.StatusUnauthorized)
		return
	}
	var req struct {
		ID  string `json:"id"`
		All bool   `json:"all"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"Некорректный JSON"}`, http.StatusBadRequest)
		return
	}

	rawCookie := readTrustedDeviceCookie(r)
	curHash := ""
	if rawCookie != "" {
		curHash = hashDeviceToken(rawCookie)
	}

	globalCfgMu.Lock()
	updated := globalCfg
	newList, removed, removedHash := revokeTrustedDevice(updated.TrustedDevices, strings.TrimSpace(req.ID), req.All)
	if removed {
		updated.TrustedDevices = newList
		if err := saveConfig(updated); err != nil {
			globalCfgMu.Unlock()
			http.Error(w, `{"error":"Не удалось обновить список доверенных устройств"}`, http.StatusInternalServerError)
			return
		}
		globalCfg = updated
	}
	globalCfgMu.Unlock()

	clearCookie := req.All || (curHash != "" && len(removedHash) == 64 && subtle.ConstantTimeCompare([]byte(curHash), []byte(strings.ToLower(removedHash))) == 1)
	if clearCookie {
		clearTrustedDeviceCookie(w, r)
	}
	if removed {
		if req.All {
			logToFile("[Security] Отозваны все доверенные устройства")
		} else {
			logToFile("[Security] Отозвано доверенное устройство id=" + sanitizeDeviceLabel(req.ID))
		}
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]bool{
		"success":        true,
		"removed":        removed,
		"cookie_cleared": clearCookie,
	})
}
