package main

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
)

// Config holds persistent DeskRemote configuration options.
type Config struct {
	PIN               string   `json:"pin"`
	TunnelToken       string   `json:"tunnel_token"`
	TelegramBotToken  string   `json:"telegram_bot_token"`
	TelegramChatID    int64    `json:"telegram_chat_id"`
	ForceDXGI         bool     `json:"force_dxgi"`
	DrawMouse         bool     `json:"draw_mouse"`
	TURNServer        string   `json:"turn_server,omitempty"`
	TURNUsername      string   `json:"turn_username,omitempty"`
	TURNPassword      string   `json:"turn_password,omitempty"`
	QualityPreset     string   `json:"quality_preset,omitempty"`
	PINChangeRequired bool     `json:"pin_change_required,omitempty"`
	FileAccessRoots   []string `json:"file_access_roots,omitempty"`
	HTTPPort          int      `json:"http_port,omitempty"`
	TLSPort           int      `json:"tls_port,omitempty"`
	DisableTLS        bool     `json:"disable_tls,omitempty"`
	TunnelProtocol    string   `json:"tunnel_protocol,omitempty"`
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

func getConfigPath() string {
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

	if !validPIN(cfg.PIN) {
		pin, pinErr := generateInitialPIN()
		if pinErr != nil {
			logToFile(fmt.Sprintf("[Config] Не удалось создать PIN: %v", pinErr))
		} else {
			cfg.PIN = pin
		}
		cfg.PINChangeRequired = false
		saveConfig(cfg)
	}
	if cfg.QualityPreset == "" {
		cfg.QualityPreset = "auto"
	}

	return cfg
}

func saveConfig(cfg Config) error {
	path := getConfigPath()
	data, err := json.MarshalIndent(cfg, "", "  ")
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
		return nil
	}
	_ = os.Remove(bakPath)
	return nil
}
