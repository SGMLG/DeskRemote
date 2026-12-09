package main

import (
	"context"
	_ "embed"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gorilla/websocket"
	"github.com/pion/interceptor"
	"github.com/pion/rtp"
	"github.com/pion/sdp/v3"
	"github.com/pion/webrtc/v4"
	"golang.org/x/sys/windows/svc"
)

//go:embed index.html
var indexHTML []byte

var upgrader = websocket.Upgrader{
	CheckOrigin: func(r *http.Request) bool {
		origin := r.Header.Get("Origin")
		if origin == "" {
			return true
		}
		return sameRequestOrigin(origin, r.Host)
	},
}

type ICEServerInfo struct {
	URLs       []string `json:"urls"`
	Username   string   `json:"username,omitempty"`
	Credential string   `json:"credential,omitempty"`
}

// globalCfg holds the live configuration; access via globalCfgMu.
var (
	globalCfgMu       sync.RWMutex
	globalCfg         Config
	tunnelRestartChan = make(chan struct{}, 1) // signals tunnel goroutine to restart
)

type SignalMessage struct {
	Type              string                   `json:"type"`
	T                 string                   `json:"t,omitempty"`
	Pin               string                   `json:"pin,omitempty"`
	TOTPCode          string                   `json:"totp_code,omitempty"`
	TrustDevice       bool                     `json:"trust_device,omitempty"`
	DeviceClaim       string                   `json:"device_claim,omitempty"`
	SessionToken      string                   `json:"session_token,omitempty"`
	LoginToken        string                   `json:"login_token,omitempty"`
	PINChangeRequired bool                     `json:"pin_change_required,omitempty"`
	SDP               string                   `json:"sdp,omitempty"`
	ICERestart        bool                     `json:"ice_restart,omitempty"`
	Candidate         *webrtc.ICECandidateInit `json:"candidate,omitempty"`
	Res               string                   `json:"res,omitempty"`
	FPS               int                      `json:"fps,omitempty"`
	Width             int                      `json:"w_px,omitempty"`
	Height            int                      `json:"h_px,omitempty"`
	Preset            string                   `json:"preset,omitempty"`
	Tier              string                   `json:"tier,omitempty"`
	DrawMouse         *bool                    `json:"draw_mouse,omitempty"`
	StaticVFR         *bool                    `json:"static_vfr,omitempty"`
	LANURL            string                   `json:"lan_url,omitempty"`
	LANHTTPSURL       string                   `json:"lan_https_url,omitempty"`
	QoS               string                   `json:"qos,omitempty"`
	Codec             string                   `json:"codec,omitempty"`
	DecoderMode       string                   `json:"decoder_mode,omitempty"`
	ICEServers        []ICEServerInfo          `json:"ice_servers,omitempty"`
	NATInfo           *HostNATInfo             `json:"nat_info,omitempty"`
	Monitors          []MonitorInfo            `json:"monitors,omitempty"`
	ActiveMonitor     *int                     `json:"active_monitor,omitempty"`
	Monitor           *int                     `json:"monitor,omitempty"`
	Message           string                   `json:"message,omitempty"`
	Error             string                   `json:"error,omitempty"`
}

// runHotRestartableTunnel manages the Cloudflare tunnel lifecycle, supporting hot restarts
// via tunnelRestartChan and safely waiting for the previous cloudflared process to terminate.
func runHotRestartableTunnel(ctx context.Context, tgBot *TelegramBot, lanURL string, lanHTTPSURL ...string) {
	var tunnelCancel context.CancelFunc
	var tunnelDone chan struct{}

	startTunnel := func() {
		if tunnelCancel != nil {
			tunnelCancel()
			if tunnelDone != nil {
				select {
				case <-tunnelDone:
				case <-time.After(3 * time.Second):
					logToFile("[Tunnel] Предупреждение: таймаут ожидания завершения предыдущего cloudflared")
				}
			}
		}
		var tunnelCtx context.Context
		tunnelCtx, tunnelCancel = context.WithCancel(ctx)
		tunnelDone = make(chan struct{})
		globalCfgMu.RLock()
		token := globalCfg.TunnelToken
		localURL := fmt.Sprintf("http://localhost:%d", globalCfg.GetHTTPPort())
		tunnelProto := globalCfg.GetTunnelProtocol()
		globalCfgMu.RUnlock()

		doneCh := tunnelDone
		thisCtx := tunnelCtx
		go func() {
			defer close(doneCh)
			var httpsURL string
			if len(lanHTTPSURL) > 0 {
				httpsURL = lanHTTPSURL[0]
			}
			startCloudflareTunnel(thisCtx, token, localURL, tunnelProto, func(url string) {
				notifyURLReady(url, lanURL, httpsURL)
				if tgBot != nil {
					globalCfgMu.RLock()
					pin := globalCfg.PIN
					globalCfgMu.RUnlock()
					tgBot.NotifyTunnelReady(url, lanURL, pin, httpsURL)
				}
			})
		}()
	}

	startTunnel()

	for {
		select {
		case <-ctx.Done():
			if tunnelCancel != nil {
				tunnelCancel()
				if tunnelDone != nil {
					select {
					case <-tunnelDone:
					case <-time.After(2 * time.Second):
					}
				}
			}
			return
		case <-tunnelRestartChan:
			logToFile("[Tunnel] Получен сигнал перезапуска туннеля с новым токеном")
			startTunnel()
		}
	}
}

func startBackgroundServiceCore(cfg Config) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())

	// Store initial config globally so /api/config handlers can access it.
	globalCfgMu.Lock()
	globalCfg = cfg
	globalCfgMu.Unlock()

	setProcessAboveNormalPriority()
	timerCleanup := initSystemTimerResolution()
	initWindowsQoS()

	broadcaster.SetCaptureEngine(cfg.GetCaptureEngine())
	broadcaster.SetForceDXGI(cfg.ForceDXGI)
	broadcaster.SetDrawMouse(cfg.DrawMouse)
	broadcaster.SetAdaptiveFPS(cfg.IsStaticVFREnabled())
	if cfg.QualityPreset != "" {
		broadcaster.SetQualityPreset(cfg.QualityPreset)
	}
	logToFile(fmt.Sprintf("[Capture] Движок захвата: %s (HW MFT H264=%v, HEVC=%v)",
		cfg.GetCaptureEngine(), hasNativeHardwareMFT("h264"), hasNativeHardwareMFT("hevc")))
	broadcaster.SetExternalSource(true)
	audioBroadcaster.SetExternalSource(true)

	sm, err := NewSessionManager()
	if err != nil {
		logToFile(fmt.Sprintf("[Service] Ошибка инициализации диспетчера сессий: %v", err))
	} else {
		globalSessionMgr = sm
		sm.Start(ctx)
		SetCurtainStateCallback(func(screenActive, inputActive bool) {
			if globalSessionMgr != nil && globalSessionMgr.IsConnected() {
				_ = globalSessionMgr.SendCurtainState(screenActive, inputActive)
			}
		})
	}

	handler := setupHTTPRoutes(cfg)
	httpAddr := fmt.Sprintf(":%d", cfg.GetHTTPPort())
	server := &http.Server{Addr: httpAddr, Handler: handler, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 1 << 20}

	go func() {
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logToFile(fmt.Sprintf("[HTTP] Ошибка ListenAndServe службы: %v", err))
		}
	}()

	var tlsServer *http.Server
	var lanHTTPSURL string
	if !cfg.DisableTLS {
		tlsConfig, err := GetTLSConfig()
		if err != nil {
			logToFile(fmt.Sprintf("[TLS] Ошибка инициализации TLS сертификата службы: %v", err))
		} else {
			tlsAddr := fmt.Sprintf(":%d", cfg.GetTLSPort())
			tlsServer = &http.Server{
				Addr:              tlsAddr,
				Handler:           handler,
				TLSConfig:         tlsConfig,
				ReadHeaderTimeout: 10 * time.Second,
				IdleTimeout:       60 * time.Second,
				MaxHeaderBytes:    1 << 20,
			}
			go func() {
				if err := tlsServer.ListenAndServeTLS("", ""); err != nil && err != http.ErrServerClosed {
					logToFile(fmt.Sprintf("[HTTPS] Ошибка ListenAndServeTLS службы: %v", err))
				}
			}()
			if primaryLAN := GetPrimaryLocalIP(); primaryLAN != "" {
				lanHTTPSURL = fmt.Sprintf("https://%s:%d", primaryLAN, cfg.GetTLSPort())
			}
		}
	}

	primaryLAN := GetPrimaryLocalIP()
	lanURL := fmt.Sprintf("http://%s:%d", primaryLAN, cfg.GetHTTPPort())
	logToFile(fmt.Sprintf("[LAN] Служба активна. Локальный доступ: HTTP=%s, HTTPS=%s", lanURL, lanHTTPSURL))

	var tgBot *TelegramBot
	if cfg.TelegramBotToken != "" {
		tgBot = NewTelegramBot(cfg.TelegramBotToken, cfg.TelegramChatID, cfg.PIN)
		tgBot.Start()
	}

	// Hot-restartable Cloudflare Tunnel: watches tunnelRestartChan for token changes.
	go runHotRestartableTunnel(ctx, tgBot, lanURL, lanHTTPSURL)

	var shutdownOnce sync.Once
	serviceCancel := func() {
		shutdownOnce.Do(func() {
			logToFile("[Service] Остановка фоновых компонентов службы...")
			ResetCurtainModeFailsafe()
			cancel()
			if globalSessionMgr != nil {
				globalSessionMgr.Stop()
				globalSessionMgr = nil
			}
			if tgBot != nil {
				tgBot.Stop()
			}
			broadcaster.Stop()
			audioBroadcaster.Stop()
			shutCtx, sCancel := context.WithTimeout(context.Background(), 1*time.Second)
			_ = server.Shutdown(shutCtx)
			if tlsServer != nil {
				_ = tlsServer.Shutdown(shutCtx)
			}
			sCancel()
			_ = server.Close()
			if tlsServer != nil {
				_ = tlsServer.Close()
			}
			timerCleanup()
			closeLogger()
		})
	}

	return ctx, serviceCancel
}

var procGetConsoleWindow = kernel32.NewProc("GetConsoleWindow")

func hideConsoleWindowFailsafe() {
	if procGetConsoleWindow.Find() == nil {
		if hwnd, _, _ := procGetConsoleWindow.Call(); hwnd != 0 {
			procShowWindow.Call(hwnd, 0 /* SW_HIDE */)
		}
	}
}

func main() {
	hideConsoleWindowFailsafe()
	if exePath, err := os.Executable(); err == nil {
		_ = os.Chdir(filepath.Dir(exePath))
	}

	// 1. Check if running under Windows Service Control Manager (Session 0)
	isService, err := svc.IsWindowsService()
	if err == nil && isService {
		cfg := loadConfig()
		runDeskRemoteAsService(cfg)
		return
	}

	// Enable DPI awareness for accurate multi-monitor and scaled coordinates
	if procSetProcessDPIAware != nil {
		_, _, _ = procSetProcessDPIAware.Call()
	}

	// Optimize process priority for ultra-low latency
	setProcessAboveNormalPriority()

	// Switch Windows system timer resolution to 1ms for ultra-low scheduling latency
	timerCleanup := initSystemTimerResolution()
	defer timerCleanup()

	// Initialize Windows QoS / DSCP packet marking (DSCP 34 / AF41 -> WMM AC_VI)
	initWindowsQoS()

	checkDependencies()

	cfg := loadConfig()

	serviceFlag := flag.String("service", "", "Управление службой Windows: install, uninstall, start, stop, status")
	tokenFlag := flag.String("token", cfg.TunnelToken, "Cloudflare Tunnel Token")
	pinFlag := flag.String("pin", "", "Задать PIN-код для доступа к экрану (6–16 цифр)")
	tgTokenFlag := flag.String("tg-token", cfg.TelegramBotToken, "Telegram Bot Token")
	tgChatFlag := flag.Int64("tg-chat", cfg.TelegramChatID, "Telegram Chat ID владельца")
	noElevateFlag := flag.Bool("no-elevate", false, "Не запрашивать повышение прав администратора")
	forceDXGIFlag := flag.Bool("force-dxgi", cfg.ForceDXGI, "Принудительно использовать DXGI захват (ddagrab) без fallback на GDI")
	drawMouseFlag := flag.Bool("draw-mouse", cfg.DrawMouse, "Отрисовывать курсор мыши на сервере через DXGI (draw_mouse)")
	workerFlag := flag.Bool("worker", false, "Запустить в режиме интерактивного агента сессии (Worker)")
	ipcFlag := flag.String("ipc", "", "IPC адрес мастера (Session 0)")
	workerTokenFlag := flag.String("worker-token", "", "Секретный токен для авторизации в IPC")
	sessionFlag := flag.Uint("session-id", 1, "ID сессии Windows")
	httpPortFlag := flag.Int("http-port", cfg.GetHTTPPort(), "Локальный HTTP порт сервера (по умолчанию 8080)")
	tlsPortFlag := flag.Int("tls-port", cfg.GetTLSPort(), "Локальный HTTPS порт сервера (по умолчанию 8443)")
	noTLSFlag := flag.Bool("no-tls", cfg.DisableTLS, "Отключить встроенный HTTPS/TLS сервер")
	captureEngineFlag := flag.String("capture-engine", cfg.GetCaptureEngine(), "Движок захвата экрана: auto (Native DXGI+MFT с fallback), native, ffmpeg")
	resetTOTPFlag := flag.Bool("reset-totp", false, "Сбросить двухфакторную аутентификацию (TOTP) в config.json и выйти")
	flag.Parse()
	if *resetTOTPFlag {
		cfg.TOTPEnabled = false
		cfg.TOTPSecret = ""
		if err := saveConfig(cfg); err != nil {
			logToFile(fmt.Sprintf("[Security] Не удалось сбросить TOTP через -reset-totp: %v", err))
			os.Exit(1)
		}
		logToFile("[Security] Двухфакторная аутентификация (TOTP) сброшена флагом -reset-totp.")
		os.Exit(0)
	}
	pinWasExplicit := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "pin" {
			pinWasExplicit = true
		}
	})

	cfg.CaptureEngine = normalizeCaptureEngine(*captureEngineFlag)
	broadcaster.SetCaptureEngine(cfg.GetCaptureEngine())

	if *httpPortFlag > 0 {
		cfg.HTTPPort = *httpPortFlag
	}
	if *tlsPortFlag > 0 {
		cfg.TLSPort = *tlsPortFlag
	}
	if *noTLSFlag {
		cfg.DisableTLS = true
	}

	if *workerFlag {
		token := *workerTokenFlag
		if token == "" {
			token = os.Getenv("DESKREMOTE_IPC_TOKEN")
		}
		if err := runSessionWorker(*ipcFlag, token, uint32(*sessionFlag)); err != nil {
			logToFile(fmt.Sprintf("[Worker] Ошибка работы агента сессии: %v", err))
			os.Exit(1)
		}
		os.Exit(0)
	}

	if *serviceFlag != "" {
		handled, sErr := HandleServiceCommand(*serviceFlag)
		if handled {
			if sErr != nil {
				os.Exit(1)
			}
			os.Exit(0)
		}
	}

	if !isProcessElevated() {
		if *noElevateFlag {
			logToFile("[Main] Предупреждение: сервер запущен без прав администратора (-no-elevate). Взаимодействие с защищенными окнами (Диспетчер задач, UAC) недоступно из-за Windows UIPI.")
		} else {
			logToFile("[Main] Процесс запущен без прав администратора. Запрос повышения прав через UAC...")
			if err := relaunchElevated(); err != nil {
				logToFile(fmt.Sprintf("[Main] Повышение прав не предоставлено (%v). Сервер продолжает работу в стандартном режиме (Medium Integrity Level). Управление Диспетчером задач будет ограничено Windows UIPI.", err))
			} else {
				logToFile("[Main] Процесс успешно перезапущен с правами администратора. Завершение непривилегированного экземпляра.")
				flushLogs()
				os.Exit(0)
			}
		}
	} else {
		logToFile("[Main] Сервер запущен с правами администратора (High Integrity Level). Управление Диспетчером задач активно.")
	}

	if *tokenFlag != "" {
		cfg.TunnelToken = *tokenFlag
	}
	if pinWasExplicit && *pinFlag != "" {
		if !validPIN(*pinFlag) {
			logToFile("[Security] -pin должен содержать от 6 до 16 цифр.")
			os.Exit(2)
		}
		cfg.PIN = *pinFlag
		cfg.PINChangeRequired = false
		saveConfig(cfg)
	}
	if *tgTokenFlag != "" {
		cfg.TelegramBotToken = *tgTokenFlag
	}
	if *tgChatFlag != 0 {
		cfg.TelegramChatID = *tgChatFlag
	}
	if *forceDXGIFlag {
		cfg.ForceDXGI = true
	}
	broadcaster.SetForceDXGI(cfg.ForceDXGI)
	if *drawMouseFlag != cfg.DrawMouse {
		cfg.DrawMouse = *drawMouseFlag
	}
	broadcaster.SetDrawMouse(cfg.DrawMouse)
	broadcaster.SetAdaptiveFPS(cfg.IsStaticVFREnabled())
	if cfg.QualityPreset != "" {
		broadcaster.SetQualityPreset(cfg.QualityPreset)
	}
	logToFile(fmt.Sprintf("[Capture] Движок захвата: %s (HW MFT H264=%v, HEVC=%v)",
		cfg.GetCaptureEngine(), hasNativeHardwareMFT("h264"), hasNativeHardwareMFT("hevc")))

	// Store initial config globally so /api/config handlers can access it.
	globalCfgMu.Lock()
	globalCfg = cfg
	globalCfgMu.Unlock()

	var tgBot *TelegramBot
	if cfg.TelegramBotToken != "" {
		tgBot = NewTelegramBot(cfg.TelegramBotToken, cfg.TelegramChatID, cfg.PIN)
		tgBot.Start()
	}

	ctx, cancel := context.WithCancel(context.Background())
	handler := setupHTTPRoutes(cfg)
	httpAddr := fmt.Sprintf(":%d", cfg.GetHTTPPort())
	server := &http.Server{Addr: httpAddr, Handler: handler, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 1 << 20}

	go func() {
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logToFile(fmt.Sprintf("[HTTP] Критическая ошибка ListenAndServe: %v", err))
		}
	}()

	var tlsServer *http.Server
	var lanHTTPSURL string
	if !cfg.DisableTLS {
		tlsConfig, err := GetTLSConfig()
		if err != nil {
			logToFile(fmt.Sprintf("[TLS] Ошибка инициализации TLS сертификата: %v", err))
		} else {
			tlsAddr := fmt.Sprintf(":%d", cfg.GetTLSPort())
			tlsServer = &http.Server{
				Addr:              tlsAddr,
				Handler:           handler,
				TLSConfig:         tlsConfig,
				ReadHeaderTimeout: 10 * time.Second,
				IdleTimeout:       60 * time.Second,
				MaxHeaderBytes:    1 << 20,
			}
			go func() {
				if err := tlsServer.ListenAndServeTLS("", ""); err != nil && err != http.ErrServerClosed {
					logToFile(fmt.Sprintf("[HTTPS] Критическая ошибка ListenAndServeTLS: %v", err))
				}
			}()
			if primaryLAN := GetPrimaryLocalIP(); primaryLAN != "" {
				lanHTTPSURL = fmt.Sprintf("https://%s:%d", primaryLAN, cfg.GetTLSPort())
			}
		}
	}

	primaryLAN := GetPrimaryLocalIP()
	lanURL := fmt.Sprintf("http://%s:%d", primaryLAN, cfg.GetHTTPPort())
	logToFile(fmt.Sprintf("[LAN] Локальный доступ в домашней сети: HTTP=%s, HTTPS=%s (все адаптеры: %s)", lanURL, lanHTTPSURL, strings.Join(GetLocalIPv4Addresses(), ", ")))

	notifyURLReady("", lanURL, lanHTTPSURL)
	if tgBot != nil {
		tgBot.SetURL("", lanURL, lanHTTPSURL)
	}

	go runHotRestartableTunnel(ctx, tgBot, lanURL, lanHTTPSURL)

	var shutdownOnce sync.Once
	shutdownApp := func() {
		shutdownOnce.Do(func() {
			logToFile("[Main] Остановка сервера...")
			ResetCurtainModeFailsafe()
			cancel()
			if tgBot != nil {
				tgBot.Stop()
			}
			broadcaster.Stop()
			audioBroadcaster.Stop()
			shutCtx, sCancel := context.WithTimeout(context.Background(), 1*time.Second)
			_ = server.Shutdown(shutCtx)
			if tlsServer != nil {
				_ = tlsServer.Shutdown(shutCtx)
			}
			sCancel()
			_ = server.Close()
			if tlsServer != nil {
				_ = tlsServer.Close()
			}
			timerCleanup()
			closeLogger()
		})
	}

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sigChan
		logToFile("[Main] Получен сигнал прерывания (SIGINT/SIGTERM)")
		shutdownApp()
		os.Exit(0)
	}()

	logToFile(fmt.Sprintf("[Main] Сервер запущен (HTTP :%d, HTTPS :%d), инициализация системного трея...", cfg.GetHTTPPort(), cfg.GetTLSPort()))
	initTray(shutdownApp)
	shutdownApp()
}

// PlayoutDelayURI is the WebRTC experiment URI for setting min/max playout delay.
const PlayoutDelayURI = "http://www.webrtc.org/experiments/rtp-hdrext/playout-delay"

const (
	// PlayoutModeDisabled omits the playout-delay extension so browsers keep their adaptive jitter buffer.
	PlayoutModeDisabled int32 = 0
	// PlayoutModeLANZero emits min=0, max=0 (0 ms) strictly for verified local LAN routes.
	PlayoutModeLANZero int32 = 1
	// PlayoutModeWANReset emits 30 packets with min=0, max=100 (1000 ms) to clear Chromium's sticky max=0.
	PlayoutModeWANReset int32 = 2

	playoutDelayWANResetPackets int32  = 30
	playoutDelayWANResetMax     uint16 = 100 // 100 * 10 ms = 1000 ms upper bound
)

func packPlayoutDelay(minDelay, maxDelay uint16) []byte {
	minVal := minDelay & 0x0FFF
	maxVal := maxDelay & 0x0FFF
	return []byte{
		byte(minVal >> 4),
		byte((minVal&0x0F)<<4 | (maxVal>>8)&0x0F),
		byte(maxVal & 0xFF),
	}
}

var (
	playoutPayloadLANZero  = packPlayoutDelay(0, 0)
	playoutPayloadWANReset = packPlayoutDelay(0, playoutDelayWANResetMax)
)

// PlayoutDelayController dynamically toggles RTP playout-delay extension emission per PeerConnection.
type PlayoutDelayController struct {
	mode           atomic.Int32
	wanResetRemain atomic.Int32
}

// NewPlayoutDelayController creates a controller starting in PlayoutModeDisabled (WAN-safe default).
func NewPlayoutDelayController() *PlayoutDelayController {
	return &PlayoutDelayController{}
}

// Mode returns the current playout-delay mode constant.
func (c *PlayoutDelayController) Mode() int32 {
	return c.mode.Load()
}

// SetLANZero enables 0 ms playout-delay header injection for verified LAN sessions.
func (c *PlayoutDelayController) SetLANZero() {
	c.wanResetRemain.Store(0)
	c.mode.Store(PlayoutModeLANZero)
}

// SetWAN restores adaptive browser buffering, emitting a short burst of max=1000 ms reset
// headers when transitioning away from PlayoutModeLANZero.
func (c *PlayoutDelayController) SetWAN() {
	if c.mode.Load() == PlayoutModeLANZero {
		// Store packet budget BEFORE publishing PlayoutModeWANReset so concurrent RTP writes never see 0.
		c.wanResetRemain.Store(playoutDelayWANResetPackets)
		if c.mode.CompareAndSwap(PlayoutModeLANZero, PlayoutModeWANReset) {
			return
		}
	}
	if c.mode.Load() == PlayoutModeWANReset {
		return
	}
	c.wanResetRemain.Store(0)
	c.mode.Store(PlayoutModeDisabled)
}

func (c *PlayoutDelayController) nextPayload() ([]byte, bool) {
	switch c.mode.Load() {
	case PlayoutModeLANZero:
		return playoutPayloadLANZero, true
	case PlayoutModeWANReset:
		rem := c.wanResetRemain.Add(-1)
		if rem >= 0 {
			if rem == 0 {
				c.mode.CompareAndSwap(PlayoutModeWANReset, PlayoutModeDisabled)
			}
			return playoutPayloadWANReset, true
		}
		c.mode.CompareAndSwap(PlayoutModeWANReset, PlayoutModeDisabled)
		return nil, false
	default:
		return nil, false
	}
}

// PlayoutDelayInterceptorFactory creates PlayoutDelayInterceptor instances for WebRTC streams.
type PlayoutDelayInterceptorFactory struct {
	MinDelay   uint16
	MaxDelay   uint16
	Controller *PlayoutDelayController
}

// NewInterceptor constructs a PlayoutDelayInterceptor.
func (f *PlayoutDelayInterceptorFactory) NewInterceptor(_ string) (interceptor.Interceptor, error) {
	return &PlayoutDelayInterceptor{
		minDelay:   f.MinDelay,
		maxDelay:   f.MaxDelay,
		controller: f.Controller,
	}, nil
}

// PlayoutDelayInterceptor attaches the RTP playout-delay header extension to outgoing video RTP packets.
// When controller is nil, it statically injects minDelay/maxDelay (legacy/test mode).
type PlayoutDelayInterceptor struct {
	interceptor.NoOp
	minDelay   uint16
	maxDelay   uint16
	controller *PlayoutDelayController
}

// BindLocalStream intercepts outgoing RTP packets and injects the playout-delay header extension.
func (p *PlayoutDelayInterceptor) BindLocalStream(info *interceptor.StreamInfo, writer interceptor.RTPWriter) interceptor.RTPWriter {
	var hdrExtID uint8
	for _, e := range info.RTPHeaderExtensions {
		if e.URI == PlayoutDelayURI {
			hdrExtID = uint8(e.ID)
			break
		}
	}
	if hdrExtID == 0 {
		return writer
	}

	staticPayload := packPlayoutDelay(p.minDelay, p.maxDelay)
	ctrl := p.controller

	return interceptor.RTPWriterFunc(func(header *rtp.Header, rtpPayload []byte, attributes interceptor.Attributes) (int, error) {
		if header != nil {
			if ctrl != nil {
				if payload, ok := ctrl.nextPayload(); ok {
					_ = header.SetExtension(hdrExtID, payload)
				}
			} else {
				_ = header.SetExtension(hdrExtID, staticPayload)
			}
		}
		return writer.Write(header, rtpPayload, attributes)
	})
}

// RegisterDefaultCodecs registers the supported audio and video codecs on the MediaEngine.
// H.264 profile-level-id includes Level 5.2 (4K165), Level 5.1 (4K60/2K120), Level 4.2 (1080p60),
// and Level 3.1 (mobile baseline fallback) with level-asymmetry-allowed=1.
func RegisterDefaultCodecs(mediaEngine *webrtc.MediaEngine) error {
	if err := mediaEngine.RegisterCodec(webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{
			MimeType:    webrtc.MimeTypeOpus,
			ClockRate:   48000,
			Channels:    2,
			SDPFmtpLine: "minptime=10;useinbandfec=1",
		},
		PayloadType: 111,
	}, webrtc.RTPCodecTypeAudio); err != nil {
		return err
	}

	// Next-Gen Video Codec: AV1 (RFC 9053) for up to 40% bitrate savings
	_ = mediaEngine.RegisterCodec(webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{
			MimeType:  webrtc.MimeTypeAV1,
			ClockRate: 90000,
			RTCPFeedback: []webrtc.RTCPFeedback{
				{Type: "nack", Parameter: ""},
				{Type: "nack", Parameter: "pli"},
				{Type: "ccm", Parameter: "fir"},
				{Type: "goog-remb", Parameter: ""},
				{Type: webrtc.TypeRTCPFBTransportCC, Parameter: ""},
			},
		},
		PayloadType: 95,
	}, webrtc.RTPCodecTypeVideo)

	// Next-Gen Video Codec: HEVC / H.265 (RFC 7798)
	_ = mediaEngine.RegisterCodec(webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{
			MimeType:  webrtc.MimeTypeH265,
			ClockRate: 90000,
			RTCPFeedback: []webrtc.RTCPFeedback{
				{Type: "nack", Parameter: ""},
				{Type: "nack", Parameter: "pli"},
				{Type: "ccm", Parameter: "fir"},
				{Type: "goog-remb", Parameter: ""},
				{Type: webrtc.TypeRTCPFBTransportCC, Parameter: ""},
			},
		},
		PayloadType: 94,
	}, webrtc.RTPCodecTypeVideo)

	h264Codecs := []struct {
		payloadType webrtc.PayloadType
		fmtp        string
	}{
		{96, "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e034"},  // Constrained Baseline 5.2 (4K165)
		{97, "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=640034"},  // High 5.2 (4K165)
		{98, "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=420034"},  // Baseline 5.2 (4K165)
		{99, "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e033"},  // Constrained Baseline 5.1 (4K60 / 2K120)
		{100, "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=640033"}, // High 5.1 (4K60 / 2K120)
		{101, "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=420033"}, // Baseline 5.1 (4K60 / 2K120)
		{102, "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e02a"}, // Constrained Baseline 4.2 (1080p60)
		{104, "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42002a"}, // Baseline 4.2
		{106, "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=64002a"}, // High 4.2
		{108, "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f"}, // Constrained Baseline 3.1
		{110, "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42001f"}, // Baseline 3.1
	}
	for _, c := range h264Codecs {
		if err := mediaEngine.RegisterCodec(webrtc.RTPCodecParameters{
			RTPCodecCapability: webrtc.RTPCodecCapability{
				MimeType:    webrtc.MimeTypeH264,
				ClockRate:   90000,
				SDPFmtpLine: c.fmtp,
				RTCPFeedback: []webrtc.RTCPFeedback{
					{Type: "nack", Parameter: ""},
					{Type: "nack", Parameter: "pli"},
					{Type: "ccm", Parameter: "fir"},
					{Type: "goog-remb", Parameter: ""},
					{Type: webrtc.TypeRTCPFBTransportCC, Parameter: ""},
				},
			},
			PayloadType: c.payloadType,
		}, webrtc.RTPCodecTypeVideo); err != nil {
			return err
		}
	}

	// Register Playout Delay header extension (http://www.webrtc.org/experiments/rtp-hdrext/playout-delay)
	// for video to enforce zero playout delay in Chromium/Safari WebRTC C++ engine.
	if err := mediaEngine.RegisterHeaderExtension(webrtc.RTPHeaderExtensionCapability{
		URI: PlayoutDelayURI,
	}, webrtc.RTPCodecTypeVideo); err != nil {
		return err
	}

	// Register Transport-Wide Congestion Control (TWCC) header extension for video
	if err := mediaEngine.RegisterHeaderExtension(webrtc.RTPHeaderExtensionCapability{
		URI: sdp.TransportCCURI,
	}, webrtc.RTPCodecTypeVideo); err != nil {
		return err
	}

	return nil
}

func applyQualityUpdate(res string, w, h, fps int, preset, tier string) {
	if preset == "auto" {
		broadcaster.SetQualityPreset("auto")
		if tier != "" {
			broadcaster.SetAutoTier(tier, fps)
		}
	} else if preset != "" {
		broadcaster.SetQualityPreset(preset)
	}
	parsedW, parsedH := parseResolution(res)
	if w > 0 && h > 0 {
		parsedW, parsedH = w, h
	}
	broadcaster.UpdateQuality(parsedW, parsedH, fps)
}
