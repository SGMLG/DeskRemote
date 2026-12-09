package main

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
)

// Config holds persistent DeskRemote configuration options.
type Config struct {
	PIN               string          `json:"pin"`
	TunnelToken       string          `json:"tunnel_token"`
	TelegramBotToken  string          `json:"telegram_bot_token"`
	TelegramChatID    int64           `json:"telegram_chat_id"`
	ForceDXGI         bool            `json:"force_dxgi"`
	DrawMouse         bool            `json:"draw_mouse"`
	TURNServer        string          `json:"turn_server,omitempty"`
	TURNTLSServer     string          `json:"turn_tls_server,omitempty"`
	TURNUsername      string          `json:"turn_username,omitempty"`
	TURNPassword      string          `json:"turn_password,omitempty"`
	EnableIPv6        *bool           `json:"enable_ipv6,omitempty"`
	StaticVFR         *bool           `json:"static_vfr,omitempty"`
	QualityPreset     string          `json:"quality_preset,omitempty"`
	CaptureEngine     string          `json:"capture_engine,omitempty"`
	PINChangeRequired bool            `json:"pin_change_required,omitempty"`
	FileAccessRoots   []string        `json:"file_access_roots,omitempty"`
	HTTPPort          int             `json:"http_port,omitempty"`
	TLSPort           int             `json:"tls_port,omitempty"`
	DisableTLS        bool            `json:"disable_tls,omitempty"`
	TunnelProtocol    string          `json:"tunnel_protocol,omitempty"`
	TOTPEnabled       bool            `json:"totp_enabled,omitempty"`
	TOTPSecret        string          `json:"totp_secret,omitempty"`
	TrustedDevices    []TrustedDevice `json:"trusted_devices,omitempty"`
}

func normalizeCaptureEngine(engine string) string {
	switch strings.ToLower(strings.TrimSpace(engine)) {
	case "native":
		return "native"
	case "ffmpeg":
		return "ffmpeg"
	default:
		return "auto"
	}
}

// IsIPv6Enabled reports whether ICE IPv6 UDP6 host/srflx candidates are enabled (default true).
func (c Config) IsIPv6Enabled() bool {
	return c.EnableIPv6 == nil || *c.EnableIPv6
}

// IsStaticVFREnabled reports whether DXGI static-frame skipping (dup_frames=false + -fps_mode vfr) is enabled (default true).
func (c Config) IsStaticVFREnabled() bool {
	return c.StaticVFR == nil || *c.StaticVFR
}

// GetCaptureEngine returns the normalized capture engine ("auto", "native", or "ffmpeg").
func (c Config) GetCaptureEngine() string {
	return normalizeCaptureEngine(c.CaptureEngine)
}

// GetTunnelProtocol returns the normalized cloudflared transport protocol ("auto", "quic", or "http2").
func (c Config) GetTunnelProtocol() string {
	return normalizeTunnelProtocol(c.TunnelProtocol)
}

// GetHTTPPort returns configured HTTP port or default 8080.
func (c Config) GetHTTPPort() int {
	if c.HTTPPort > 0 {
		return c.HTTPPort
	}
	return 8080
}

// GetTLSPort returns configured HTTPS/TLS port or default 8443.
func (c Config) GetTLSPort() int {
	if c.TLSPort > 0 {
		return c.TLSPort
	}
	return 8443
}

func routeConfig(fallback Config) Config {
	globalCfgMu.RLock()
	current := globalCfg
	globalCfgMu.RUnlock()
	if current.PIN == "" {
		return fallback
	}
	return current
}

func generateInitialPIN() (string, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(100_000_000))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%08d", n.Int64()), nil
}

var configPathOverride string

func getConfigPath() string {
	if configPathOverride != "" {
		return configPathOverride
	}
	return filepath.Join(getExecutableDir(), "config.json")
}

// loadConfig reads config.json or returns default configuration, writing a template if missing.
func loadConfig() Config {
	cfg := Config{
		TunnelToken:      "",
		TelegramBotToken: "",
		TelegramChatID:   0,
		QualityPreset:    "auto",
	}

	path := getConfigPath()
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			pin, pinErr := generateInitialPIN()
			if pinErr != nil {
				logToFile(fmt.Sprintf("[Config] Не удалось создать PIN: %v", pinErr))
				return cfg
			}
			cfg.PIN = pin
			cfg.PINChangeRequired = false
			saveConfig(cfg)
			logToFile(fmt.Sprintf("[Config] Создана конфигурация. Сгенерирован безопасный PIN в %s, готов к подключению.", path))
		}
		return cfg
	}

	if err := json.Unmarshal(data, &cfg); err != nil {
		logToFile(fmt.Sprintf("[Config] Предупреждение: ошибка парсинга config.json (%v), используются значения по умолчанию", err))
	}

	var migratedSecrets bool
	cfg, migratedSecrets = decryptConfigSecrets(cfg)

	pinRegenerated := false
	if !validPIN(cfg.PIN) {
		pin, pinErr := generateInitialPIN()
		if pinErr != nil {
			logToFile(fmt.Sprintf("[Config] Не удалось создать PIN: %v", pinErr))
		} else {
			cfg.PIN = pin
		}
		cfg.PINChangeRequired = false
		pinRegenerated = true
	}
	if cfg.QualityPreset == "" {
		cfg.QualityPreset = "auto"
	}
	if pinRegenerated || migratedSecrets {
		if migratedSecrets {
			logToFile("[Config] Чувствительные токены в config.json автоматически зашифрованы через Windows DPAPI.")
		}
		_ = saveConfig(cfg)
	}

	return cfg
}

func encryptConfigSecrets(cfg Config) (Config, error) {
	out := cfg
	var err error
	if out.TunnelToken, err = protectSecretString(cfg.TunnelToken); err != nil {
		return cfg, fmt.Errorf("tunnel_token: %w", err)
	}
	if out.TelegramBotToken, err = protectSecretString(cfg.TelegramBotToken); err != nil {
		return cfg, fmt.Errorf("telegram_bot_token: %w", err)
	}
	if out.TURNPassword, err = protectSecretString(cfg.TURNPassword); err != nil {
		return cfg, fmt.Errorf("turn_password: %w", err)
	}
	if out.TOTPSecret, err = protectSecretString(cfg.TOTPSecret); err != nil {
		return cfg, fmt.Errorf("totp_secret: %w", err)
	}
	return out, nil
}

func decryptConfigSecrets(cfg Config) (Config, bool) {
	out := cfg
	needsMigration := false
	decryptField := func(name, val string) string {
		if val == "" {
			return ""
		}
		plain, wasEnc, err := unprotectSecretString(val)
		if err != nil {
			logToFile(fmt.Sprintf("[Config] Не удалось расшифровать %s через DPAPI (файл перенесён с другого ПК?): %v", name, err))
			return ""
		}
		if !wasEnc {
			needsMigration = true
		}
		return plain
	}
	out.TunnelToken = decryptField("tunnel_token", cfg.TunnelToken)
	out.TelegramBotToken = decryptField("telegram_bot_token", cfg.TelegramBotToken)
	out.TURNPassword = decryptField("turn_password", cfg.TURNPassword)
	out.TOTPSecret = decryptField("totp_secret", cfg.TOTPSecret)
	return out, needsMigration
}

func saveConfig(cfg Config) error {
	path := getConfigPath()
	diskCfg, encErr := encryptConfigSecrets(cfg)
	if encErr != nil {
		logToFile(fmt.Sprintf("[Config] Ошибка шифрования секретов через DPAPI: %v", encErr))
		return encErr
	}
	data, err := json.MarshalIndent(diskCfg, "", "  ")
	if err != nil {
		logToFile(fmt.Sprintf("[Config] Ошибка маршалинга конфигурации: %v", err))
		return err
	}

	tmpPath := fmt.Sprintf("%s.%d.tmp", path, os.Getpid())
	if writeErr := os.WriteFile(tmpPath, data, 0600); writeErr != nil {
		logToFile(fmt.Sprintf("[Config] Ошибка записи во временный файл конфигурации: %v", writeErr))
		return writeErr
	}

	// On Windows, atomically replace target file. If direct rename fails due to file locks,
	// retry or fallback to direct write.
	bakPath := path + ".bak"
	_ = os.Remove(bakPath)
	if _, err := os.Stat(path); err == nil {
		_ = os.Rename(path, bakPath)
	}

	if err := os.Rename(tmpPath, path); err != nil {
		// Restore backup if rename of tmp failed
		_ = os.Rename(bakPath, path)
		if writeErr := os.WriteFile(path, data, 0600); writeErr != nil {
			logToFile(fmt.Sprintf("[Config] Ошибка сохранения config.json: %v", writeErr))
			_ = os.Remove(tmpPath)
			return writeErr
		}
		_ = os.Remove(tmpPath)
		_ = os.Remove(bakPath)
		if aclErr := restrictFileACLToPrivileged(path); aclErr != nil {
			logToFile(fmt.Sprintf("[Config] Предупреждение: не удалось ограничить ACL для config.json: %v", aclErr))
		}
		return nil
	}
	_ = os.Remove(bakPath)
	if aclErr := restrictFileACLToPrivileged(path); aclErr != nil {
		logToFile(fmt.Sprintf("[Config] Предупреждение: не удалось ограничить ACL для config.json: %v", aclErr))
	}
	return nil
}
