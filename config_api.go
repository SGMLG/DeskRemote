package main

import (
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"net/http"
)

func handlePINChangeAPI(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	if !isLocalSetupRequest(r) {
		http.Error(w, "PIN setup is local-only", http.StatusForbidden)
		return
	}
	if !validSessionToken(r.Header.Get("X-PIN")) {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	var req struct {
		NewPIN string `json:"new_pin"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid JSON", http.StatusBadRequest)
		return
	}
	if !validPIN(req.NewPIN) {
		http.Error(w, "PIN must contain 6 to 16 digits", http.StatusBadRequest)
		return
	}
	globalCfgMu.Lock()
	if subtle.ConstantTimeCompare([]byte(req.NewPIN), []byte(globalCfg.PIN)) == 1 {
		globalCfgMu.Unlock()
		http.Error(w, "New PIN must differ from the temporary PIN", http.StatusBadRequest)
		return
	}
	updated := globalCfg
	updated.PIN = req.NewPIN
	updated.PINChangeRequired = false
	if err := saveConfig(updated); err != nil {
		globalCfgMu.Unlock()
		http.Error(w, "Could not persist PIN configuration", http.StatusInternalServerError)
		return
	}
	globalCfg = updated
	globalCfgMu.Unlock()
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(map[string]bool{"success": true})
}

// configPublicResponse is the sanitized config returned to the browser (tokens masked).
type configPublicResponse struct {
	TunnelTokenSet bool   `json:"tunnel_token_set"`
	TURNServer     string `json:"turn_server"`
	TURNTLSServer  string `json:"turn_tls_server"`
	TURNUsername   string `json:"turn_username"`
	TURNPassword   string `json:"turn_password"`
	EnableIPv6     bool   `json:"enable_ipv6"`
	StaticVFR      bool   `json:"static_vfr"`
	QualityPreset  string `json:"quality_preset"`
	CaptureEngine  string `json:"capture_engine"`
	TLSEnabled     bool   `json:"tls_enabled"`
	TLSPort        int    `json:"tls_port"`
	HTTPPort       int    `json:"http_port"`
	LANHTTPSURL    string `json:"lan_https_url,omitempty"`
}

// handleConfigGetAPI returns the current server configuration (sensitive values masked).
func handleConfigGetAPI(w http.ResponseWriter, r *http.Request) {
	globalCfgMu.RLock()
	cfg := globalCfg
	globalCfgMu.RUnlock()

	if !checkPINAuth(r, cfg.PIN) {
		http.Error(w, `{"error":"Unauthorized"}`, http.StatusUnauthorized)
		return
	}

	resp := configPublicResponse{
		TunnelTokenSet: cfg.TunnelToken != "",
		TURNServer:     cfg.TURNServer,
		TURNTLSServer:  cfg.TURNTLSServer,
		TURNUsername:   cfg.TURNUsername,
		EnableIPv6:     cfg.IsIPv6Enabled(),
		StaticVFR:      cfg.IsStaticVFREnabled(),
		CaptureEngine:  cfg.GetCaptureEngine(),
		TLSEnabled:     !cfg.DisableTLS,
		TLSPort:        cfg.GetTLSPort(),
		HTTPPort:       cfg.GetHTTPPort(),
		LANHTTPSURL: func() string {
			if !cfg.DisableTLS {
				primaryLAN := GetPrimaryLocalIP()
				if primaryLAN != "" {
					return fmt.Sprintf("https://%s:%d", primaryLAN, cfg.GetTLSPort())
				}
			}
			return ""
		}(),
		// Return masked password placeholder if set
		TURNPassword: func() string {
			if cfg.TURNPassword != "" {
				return "••••••••"
			}
			return ""
		}(),
		QualityPreset: func() string {
			if cfg.QualityPreset != "" {
				return cfg.QualityPreset
			}
			return "fast"
		}(),
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(resp)
}

// configUpdateRequest is the body accepted by POST /api/config.
type configUpdateRequest struct {
	TunnelToken   *string `json:"tunnel_token"`
	TURNServer    *string `json:"turn_server"`
	TURNTLSServer *string `json:"turn_tls_server"`
	TURNUsername  *string `json:"turn_username"`
	TURNPassword  *string `json:"turn_password"`
	EnableIPv6    *bool   `json:"enable_ipv6"`
	StaticVFR     *bool   `json:"static_vfr"`
	QualityPreset *string `json:"quality_preset"`
	CaptureEngine *string `json:"capture_engine"`
}

// handleConfigSetAPI updates config.json and hot-restarts the tunnel when the token changes.
func handleConfigSetAPI(w http.ResponseWriter, r *http.Request) {
	globalCfgMu.RLock()
	currentCfg := globalCfg
	globalCfgMu.RUnlock()

	if !checkPINAuth(r, currentCfg.PIN) {
		http.Error(w, `{"error":"Unauthorized"}`, http.StatusUnauthorized)
		return
	}

	var req configUpdateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"Invalid JSON: %v"}`, err), http.StatusBadRequest)
		return
	}

	globalCfgMu.Lock()
	tunnelChanged := false

	if req.TunnelToken != nil {
		// "••••••••" means "keep existing token" — do not overwrite.
		if *req.TunnelToken != "••••••••" {
			if currentCfg.TunnelToken != *req.TunnelToken {
				tunnelChanged = true
			}
			globalCfg.TunnelToken = *req.TunnelToken
		}
	}
	if req.TURNServer != nil {
		globalCfg.TURNServer = *req.TURNServer
	}
	if req.TURNTLSServer != nil {
		globalCfg.TURNTLSServer = *req.TURNTLSServer
	}
	if req.TURNUsername != nil {
		globalCfg.TURNUsername = *req.TURNUsername
	}
	if req.TURNPassword != nil && *req.TURNPassword != "••••••••" {
		globalCfg.TURNPassword = *req.TURNPassword
	}
	if req.EnableIPv6 != nil {
		v := *req.EnableIPv6
		globalCfg.EnableIPv6 = &v
	}
	if req.StaticVFR != nil {
		v := *req.StaticVFR
		globalCfg.StaticVFR = &v
		broadcaster.SetAdaptiveFPS(v)
	}
	if req.QualityPreset != nil {
		p := *req.QualityPreset
		if p == "eco" || p == "fast" || p == "balanced" || p == "high" || p == "quality" || p == "auto" {
			globalCfg.QualityPreset = p
			broadcaster.SetQualityPreset(p)
		}
	}
	if req.CaptureEngine != nil {
		eng := normalizeCaptureEngine(*req.CaptureEngine)
		globalCfg.CaptureEngine = eng
		broadcaster.SetCaptureEngine(eng)
	}

	updatedCfg := globalCfg
	globalCfgMu.Unlock()

	saveConfig(updatedCfg)
	logToFile(fmt.Sprintf("[Config] Конфигурация обновлена через API (tunnel_changed=%v)", tunnelChanged))

	if tunnelChanged {
		// Non-blocking signal — channel is buffered(1).
		select {
		case tunnelRestartChan <- struct{}{}:
		default:
		}
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"success":        true,
		"tunnel_changed": tunnelChanged,
	})
}
