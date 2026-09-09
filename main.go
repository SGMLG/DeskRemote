package main

import (
	"context"
	"crypto/subtle"
	_ "embed"
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gorilla/websocket"
	"github.com/pion/interceptor"
	"github.com/pion/interceptor/pkg/cc"
	"github.com/pion/interceptor/pkg/gcc"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/sdp/v3"
	"github.com/pion/webrtc/v4"
)

//go:embed index.html
var indexHTML []byte

var upgrader = websocket.Upgrader{
	CheckOrigin: func(r *http.Request) bool {
		origin := r.Header.Get("Origin")
		if origin == "" {
			return true
		}
		u, err := url.Parse(origin)
		if err != nil {
			return false
		}
		originHost := u.Hostname()
		if originHost == "" {
			return false
		}

		reqHost, _, err := net.SplitHostPort(r.Host)
		if err != nil {
			reqHost = r.Host
		}

		if strings.EqualFold(originHost, reqHost) {
			return true
		}

		ip := net.ParseIP(originHost)
		reqIP := net.ParseIP(reqHost)

		isOriginLoopback := (ip != nil && ip.IsLoopback()) || originHost == "localhost"
		isReqLoopback := (reqIP != nil && reqIP.IsLoopback()) || reqHost == "localhost"
		if isOriginLoopback && isReqLoopback {
			return true
		}

		if ip != nil && IsPrivateIPv4(ip) {
			if reqIP != nil && IsPrivateIPv4(reqIP) {
				return true
			}
		}

		return false
	},
}

type SignalMessage struct {
	Type      string                   `json:"type"`
	T         string                   `json:"t,omitempty"`
	Pin       string                   `json:"pin,omitempty"`
	SDP       string                   `json:"sdp,omitempty"`
	Candidate *webrtc.ICECandidateInit `json:"candidate,omitempty"`
	Res       string                   `json:"res,omitempty"`
	FPS       int                      `json:"fps,omitempty"`
	Width     int                      `json:"w_px,omitempty"`
	Height    int                      `json:"h_px,omitempty"`
	DrawMouse *bool                    `json:"draw_mouse,omitempty"`
	Message   string                   `json:"message,omitempty"`
	Error     string                   `json:"error,omitempty"`
}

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
	if ip == "127.0.0.1" || ip == "::1" || ip == "localhost" {
		if cfIP := r.Header.Get("CF-Connecting-IP"); cfIP != "" {
			return strings.TrimSpace(cfIP)
		}
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			parts := strings.Split(xff, ",")
			return strings.TrimSpace(parts[0])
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

	valid := expectedPin == "" || subtle.ConstantTimeCompare([]byte(providedPin), []byte(expectedPin)) == 1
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

func securityHeadersMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'self' 'unsafe-inline' 'unsafe-eval' ws: wss: blob: data: https://*.trycloudflare.com")
		next.ServeHTTP(w, r)
	})
}

func main() {
	if exePath, err := os.Executable(); err == nil {
		_ = os.Chdir(filepath.Dir(exePath))
	}

	// Enable DPI awareness for accurate multi-monitor and scaled coordinates
	if procSetProcessDPIAware != nil {
		_, _, _ = procSetProcessDPIAware.Call()
	}

	checkDependencies()

	cfg := loadConfig()

	tokenFlag := flag.String("token", cfg.TunnelToken, "Cloudflare Tunnel Token")
	pinFlag := flag.String("pin", cfg.PIN, "PIN-код для доступа к экрану")
	tgTokenFlag := flag.String("tg-token", cfg.TelegramBotToken, "Telegram Bot Token")
	tgChatFlag := flag.Int64("tg-chat", cfg.TelegramChatID, "Telegram Chat ID владельца")
	noElevateFlag := flag.Bool("no-elevate", false, "Не запрашивать повышение прав администратора")
	forceDXGIFlag := flag.Bool("force-dxgi", cfg.ForceDXGI, "Принудительно использовать DXGI захват (ddagrab) без fallback на GDI")
	drawMouseFlag := flag.Bool("draw-mouse", cfg.DrawMouse, "Отрисовывать курсор мыши на сервере через DXGI (draw_mouse)")
	flag.Parse()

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
	if *pinFlag != "" {
		cfg.PIN = *pinFlag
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

	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
		w.Header().Set("Pragma", "no-cache")
		w.Header().Set("Expires", "0")
		w.Write(indexHTML)
	})

	http.HandleFunc("/manifest.json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/manifest+json; charset=utf-8")
		w.Header().Set("Cache-Control", "public, max-age=3600")
		w.Write([]byte(`{
  "name": "DeskRemote - Удаленное управление",
  "short_name": "DeskRemote",
  "description": "Быстрый пульт дистанционного управления ПК через WebRTC",
  "start_url": "/",
  "display": "standalone",
  "background_color": "#070b14",
  "theme_color": "#070b14",
  "orientation": "any",
  "icons": [
    {
      "src": "/icon.svg",
      "sizes": "any",
      "type": "image/svg+xml",
      "purpose": "any maskable"
    }
  ]
}`))
	})

	http.HandleFunc("/icon.svg", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/svg+xml; charset=utf-8")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		w.Write([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 512 512">
  <defs>
    <linearGradient id="bg" x1="0%" y1="0%" x2="100%" y2="100%">
      <stop offset="0%" stop-color="#0b1329"/>
      <stop offset="100%" stop-color="#141e33"/>
    </linearGradient>
    <linearGradient id="screenGrad" x1="0%" y1="0%" x2="0%" y2="100%">
      <stop offset="0%" stop-color="#0e1726"/>
      <stop offset="100%" stop-color="#050a12"/>
    </linearGradient>
  </defs>
  <rect width="512" height="512" rx="112" fill="url(#bg)"/>
  <rect x="72" y="96" width="368" height="236" rx="20" fill="url(#screenGrad)" stroke="#38bdf8" stroke-width="8"/>
  <path d="M190 214 L256 160 L322 214" fill="none" stroke="#38bdf8" stroke-width="12" stroke-linecap="round" stroke-linejoin="round" opacity="0.4"/>
  <path d="M210 236 L256 198 L302 236" fill="none" stroke="#38bdf8" stroke-width="10" stroke-linecap="round" stroke-linejoin="round" opacity="0.7"/>
  <polygon points="256,230 256,280 270,266 286,276 292,266 276,256 290,256" fill="#38bdf8"/>
  <path d="M232 332 L224 396 L288 396 L280 332 Z" fill="#1e293b"/>
  <rect x="180" y="396" width="152" height="18" rx="9" fill="#334155"/>
  <circle cx="256" cy="122" r="6" fill="#22c55e"/>
</svg>`))
	})

	http.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		handleSignaling(w, r, cfg.PIN)
	})

	var tgBot *TelegramBot
	if cfg.TelegramBotToken != "" {
		tgBot = NewTelegramBot(cfg.TelegramBotToken, cfg.TelegramChatID, cfg.PIN)
		tgBot.Start()
	}

	ctx, cancel := context.WithCancel(context.Background())
	handler := securityHeadersMiddleware(http.DefaultServeMux)
	server := &http.Server{Addr: ":8080", Handler: handler}

	go func() {
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logToFile(fmt.Sprintf("[HTTP] Критическая ошибка ListenAndServe: %v", err))
		}
	}()

	primaryLAN := GetPrimaryLocalIP()
	lanURL := fmt.Sprintf("http://%s:8080", primaryLAN)
	logToFile(fmt.Sprintf("[LAN] Локальный доступ в домашней сети: %s (все адаптеры: %s)", lanURL, strings.Join(GetLocalIPv4Addresses(), ", ")))

	go startCloudflareTunnel(ctx, cfg.TunnelToken, func(url string) {
		notifyURLReady(url, lanURL)
		if tgBot != nil {
			tgBot.NotifyTunnelReady(url, lanURL, cfg.PIN)
		}
	})

	var shutdownOnce sync.Once
	shutdownApp := func() {
		shutdownOnce.Do(func() {
			logToFile("[Main] Завершение работы DeskRemote (Graceful Shutdown)...")
			cancel()
			if tgBot != nil {
				tgBot.Stop()
			}
			broadcaster.Stop()
			audioBroadcaster.Stop()
			_ = server.Shutdown(context.Background())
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

	logToFile("[Main] Сервер запущен на :8080, инициализация системного трея...")
	initTray(shutdownApp)
	shutdownApp()
}

// PlayoutDelayURI is the WebRTC experiment URI for setting min/max playout delay.
const PlayoutDelayURI = "http://www.webrtc.org/experiments/rtp-hdrext/playout-delay"

// PlayoutDelayInterceptorFactory creates PlayoutDelayInterceptor instances for WebRTC streams.
type PlayoutDelayInterceptorFactory struct {
	MinDelay uint16
	MaxDelay uint16
}

// NewInterceptor constructs a PlayoutDelayInterceptor.
func (f *PlayoutDelayInterceptorFactory) NewInterceptor(_ string) (interceptor.Interceptor, error) {
	return &PlayoutDelayInterceptor{
		minDelay: f.MinDelay,
		maxDelay: f.MaxDelay,
	}, nil
}

// PlayoutDelayInterceptor attaches the RFC playout-delay header extension to outgoing video RTP packets
// with minDelay=0 and maxDelay=0 to disable internal jitter buffering in Chromium and Safari.
type PlayoutDelayInterceptor struct {
	interceptor.NoOp
	minDelay uint16
	maxDelay uint16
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

	minVal := p.minDelay & 0x0FFF
	maxVal := p.maxDelay & 0x0FFF
	payload := []byte{
		byte(minVal >> 4),
		byte((minVal&0x0F)<<4 | (maxVal>>8)&0x0F),
		byte(maxVal & 0xFF),
	}

	return interceptor.RTPWriterFunc(func(header *rtp.Header, rtpPayload []byte, attributes interceptor.Attributes) (int, error) {
		if header != nil {
			_ = header.SetExtension(hdrExtID, payload)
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

func applyQualityUpdate(res string, w, h, fps int) {
	parsedW, parsedH := parseResolution(res)
	if w > 0 && h > 0 {
		parsedW, parsedH = w, h
	}
	broadcaster.UpdateQuality(parsedW, parsedH, fps)
}

func handleSignaling(w http.ResponseWriter, r *http.Request, expectedPin string) {
	ws, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer ws.Close()

	var wsMutex sync.Mutex
	sendWS := func(msg SignalMessage) {
		wsMutex.Lock()
		defer wsMutex.Unlock()
		_ = ws.SetWriteDeadline(time.Now().Add(2 * time.Second))
		_ = ws.WriteJSON(msg)
	}

	_, rawMsg, err := ws.ReadMessage()
	if err != nil {
		return
	}
	var authMsg SignalMessage
	if err := json.Unmarshal(rawMsg, &authMsg); err != nil || authMsg.Type != "auth" {
		return
	}
	ok, errMsg := rateLimiter.CheckAndVerify(r, authMsg.Pin, expectedPin)
	if !ok {
		sendWS(SignalMessage{Type: "error", Message: errMsg})
		return
	}

	config := webrtc.Configuration{
		ICEServers: []webrtc.ICEServer{
			{URLs: []string{
				"stun:stun.l.google.com:19302",
				"stun:stun1.l.google.com:19302",
				"stun:stun2.l.google.com:19302",
				"stun:stun.cloudflare.com:3478",
			}},
		},
	}

	mediaEngine := &webrtc.MediaEngine{}
	if err := RegisterDefaultCodecs(mediaEngine); err != nil {
		logToFile(fmt.Sprintf("[WebRTC] Ошибка регистрации кодеков: %v", err))
		return
	}

	ir := &interceptor.Registry{}

	// 1. Congestion Control: Google Congestion Control (GCC / TWCC BWE)
	// Must be added to registry BEFORE ConfigureTWCCHeaderExtensionSender so that
	// TWCC Header Extension sender wraps GCC in the interceptor chain, writing
	// the transport-cc extension to the RTP header BEFORE GCC's feedback adapter reads it in OnSent.
	ccFactory, err := cc.NewInterceptor(func() (cc.BandwidthEstimator, error) {
		return gcc.NewSendSideBWE(
			gcc.SendSideBWEInitialBitrate(8_000_000), // 8 Mbps initial
			gcc.SendSideBWEMinBitrate(1_500_000),     // 1.5 Mbps minimum
			gcc.SendSideBWEMaxBitrate(60_000_000),    // 60 Mbps maximum
			gcc.SendSideBWEPacer(gcc.NewNoOpPacer()),
		)
	})
	if err != nil {
		logToFile(fmt.Sprintf("[WebRTC] Ошибка создания CC/GCC интерцептора: %v", err))
	} else {
		ccFactory.OnNewPeerConnection(func(id string, estimator cc.BandwidthEstimator) {
			logToFile(fmt.Sprintf("[WebRTC-GCC] Congestion Control активирован для соединения: %s", id))
			estimator.OnTargetBitrateChange(func(targetBitrate int) {
				kbps := targetBitrate / 1000
				broadcaster.SetDynamicBitrate(kbps)
			})
		})
		ir.Add(ccFactory)
	}

	// 2. Configure TWCC sender interceptor to populate transport-wide sequence numbers on outgoing RTP packets
	if err := webrtc.ConfigureTWCCHeaderExtensionSender(mediaEngine, ir); err != nil {
		logToFile(fmt.Sprintf("[WebRTC] Ошибка ConfigureTWCCHeaderExtensionSender: %v", err))
	}

	// 3. Default interceptors (NACK, RTCP receiver reports)
	if err := webrtc.RegisterDefaultInterceptors(mediaEngine, ir); err != nil {
		logToFile(fmt.Sprintf("[WebRTC] Ошибка регистрации дефолтных интерцепторов: %v", err))
		return
	}

	// 4. Inject playout-delay min=0, max=0 extension to force Chromium/Safari C++ Jitter Buffer to 0 ms
	ir.Add(&PlayoutDelayInterceptorFactory{MinDelay: 0, MaxDelay: 0})

	// SettingEngine configured with fixed MTU 1200 to prevent IP fragmentation across WAN/VPN/Cloudflare
	settingEngine := webrtc.SettingEngine{}
	settingEngine.SetReceiveMTU(RTPOutboundMTU)

	// Direct LAN P2P: Register local LAN IPs as Host candidates so clients in same subnet connect with 1-2 ms latency
	if localIPs := GetLocalIPv4Addresses(); len(localIPs) > 0 {
		settingEngine.SetNAT1To1IPs(localIPs, webrtc.ICECandidateTypeHost)
	}

	api := webrtc.NewAPI(
		webrtc.WithMediaEngine(mediaEngine),
		webrtc.WithInterceptorRegistry(ir),
		webrtc.WithSettingEngine(settingEngine),
	)
	pc, err := api.NewPeerConnection(config)
	if err != nil {
		logToFile(fmt.Sprintf("[WebRTC] Ошибка NewPeerConnection: %v", err))
		return
	}
	defer pc.Close()

	// Universal H.264 video track (adapts to client's negotiated profile/level)
	videoTrack, err := webrtc.NewTrackLocalStaticSample(
		webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264},
		"video",
		"desktop-video",
	)
	if err != nil {
		logToFile(fmt.Sprintf("[WebRTC] Ошибка NewTrackLocalStaticSample (video): %v", err))
		return
	}

	rtpVideoSender, err := pc.AddTrack(videoTrack)
	if err != nil {
		logToFile(fmt.Sprintf("[WebRTC] Ошибка AddTrack (video): %v", err))
		return
	}

	go func() {
		var lastKeyframeReq time.Time
		for {
			pkts, _, err := rtpVideoSender.ReadRTCP()
			if err != nil {
				return
			}
			for _, pkt := range pkts {
				switch pkt.(type) {
				case *rtcp.PictureLossIndication, *rtcp.FullIntraRequest:
					now := time.Now()
					if now.Sub(lastKeyframeReq) >= 200*time.Millisecond {
						lastKeyframeReq = now
						logToFile("[WebRTC] Получен запрос RTCP PLI/FIR: генерация ключевого кадра...")
						broadcaster.RequestKeyframe()
					}
				}
			}
		}
	}()

	// Low-latency Opus stereo audio track (decoupled stream ID prevents browser A/V sync delay on video)
	audioTrack, err := webrtc.NewTrackLocalStaticSample(
		webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus},
		"audio",
		"desktop-audio",
	)
	if err != nil {
		logToFile(fmt.Sprintf("[WebRTC] Ошибка NewTrackLocalStaticSample (audio): %v", err))
		return
	}

	rtpAudioSender, err := pc.AddTrack(audioTrack)
	if err != nil {
		logToFile(fmt.Sprintf("[WebRTC] Ошибка AddTrack (audio): %v", err))
		return
	}

	go func() {
		buf := make([]byte, RTPOutboundMTU)
		for {
			if _, _, err := rtpAudioSender.Read(buf); err != nil {
				return
			}
		}
	}()

	var currentDC *webrtc.DataChannel
	var currentDCMu sync.Mutex

	sendQualityNotification := func(msgType, res string, fps int, errMsg string) {
		go func() {
			sendWS(SignalMessage{
				Type:  msgType,
				T:     msgType,
				Res:   res,
				FPS:   fps,
				Error: errMsg,
			})

			currentDCMu.Lock()
			dc := currentDC
			currentDCMu.Unlock()
			if dc != nil && dc.ReadyState() == webrtc.DataChannelStateOpen {
				ack, _ := json.Marshal(map[string]interface{}{
					"t":     msgType,
					"type":  msgType,
					"res":   res,
					"fps":   fps,
					"error": errMsg,
				})
				_ = dc.SendText(string(ack))
			}
		}()
	}

	fallbackListenerID := broadcaster.AddFallbackListener(func(oldRes string, oldFps int, errMsg string) {
		sendQualityNotification("quality_fallback", oldRes, oldFps, errMsg)
	})

	appliedListenerID := broadcaster.AddQualityAppliedListener(func(res string, fps int) {
		sendQualityNotification("quality_applied", res, fps, "")
	})

	var unregMu sync.Mutex
	var tracksRegistered bool
	var listenersActive = true

	unregisterTracks := func() {
		unregMu.Lock()
		defer unregMu.Unlock()
		if tracksRegistered {
			broadcaster.UnregisterTrack(videoTrack)
			audioBroadcaster.UnregisterTrack(audioTrack)
			tracksRegistered = false
		}
	}

	unregisterAll := func() {
		unregMu.Lock()
		defer unregMu.Unlock()
		if tracksRegistered {
			broadcaster.UnregisterTrack(videoTrack)
			audioBroadcaster.UnregisterTrack(audioTrack)
			tracksRegistered = false
		}
		if listenersActive {
			broadcaster.RemoveFallbackListener(fallbackListenerID)
			broadcaster.RemoveQualityAppliedListener(appliedListenerID)
			listenersActive = false
		}
	}
	defer unregisterAll()

	pc.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		logToFile(fmt.Sprintf("[WebRTC] Состояние соединения: %s", state.String()))
		if state == webrtc.PeerConnectionStateConnected {
			unregMu.Lock()
			if !tracksRegistered {
				broadcaster.RegisterTrack(videoTrack)
				audioBroadcaster.RegisterTrack(audioTrack)
				tracksRegistered = true
			}
			unregMu.Unlock()
		} else if state == webrtc.PeerConnectionStateFailed || state == webrtc.PeerConnectionStateClosed || state == webrtc.PeerConnectionStateDisconnected {
			unregisterTracks()
			ReleaseAllKeys()
		}
	})

	pc.OnICECandidate(func(candidate *webrtc.ICECandidate) {
		if candidate == nil {
			return
		}
		c := candidate.ToJSON()
		sendWS(SignalMessage{Type: "candidate", Candidate: &c})
	})

	pc.OnDataChannel(func(dc *webrtc.DataChannel) {
		if dc.Label() != "input" {
			return
		}
		currentDCMu.Lock()
		currentDC = dc
		currentDCMu.Unlock()

		dc.OnOpen(func() {
			curLang := getHostLayoutCode()
			data, _ := json.Marshal(InputMessage{Type: "layout", Lang: curLang})
			_ = dc.SendText(string(data))
		})
		dc.OnClose(func() {
			currentDCMu.Lock()
			if currentDC == dc {
				currentDC = nil
			}
			currentDCMu.Unlock()
			ReleaseAllKeys()
		})
		dc.OnMessage(func(msg webrtc.DataChannelMessage) {
			var inputMsg InputMessage
			if err := json.Unmarshal(msg.Data, &inputMsg); err == nil {
				if inputMsg.Type == "get_layout" {
					curLang := getHostLayoutCode()
					data, _ := json.Marshal(InputMessage{Type: "layout", Lang: curLang})
					_ = dc.SendText(string(data))
					return
				}
				if inputMsg.Type == "quality" {
					applyQualityUpdate(inputMsg.Res, inputMsg.Width, inputMsg.Height, inputMsg.FPS)
					return
				}
				if inputMsg.Type == "cursor" {
					if inputMsg.DrawMouse != nil {
						broadcaster.SetDrawMouse(*inputMsg.DrawMouse)
					}
					return
				}
				if inputMsg.Type == "layout" {
					go func() {
						handleInputEvent(inputMsg)
						curLang := getHostLayoutCode()
						data, _ := json.Marshal(InputMessage{Type: "layout", Lang: curLang})
						_ = dc.SendText(string(data))
					}()
					return
				}
				handleInputEvent(inputMsg)
			}
		})
	})

	var remoteDescSet bool
	var pendingCandidates []webrtc.ICECandidateInit

	for {
		_, rawMsg, err := ws.ReadMessage()
		if err != nil {
			break
		}

		var msg SignalMessage
		if err := json.Unmarshal(rawMsg, &msg); err != nil {
			continue
		}

		msgType := msg.Type
		if msgType == "" {
			msgType = msg.T
		}

		switch msgType {
		case "offer":
			if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: msg.SDP}); err != nil {
				logToFile(fmt.Sprintf("[WebRTC] SetRemoteDescription error: %v", err))
				return
			}
			remoteDescSet = true
			for _, c := range pendingCandidates {
				_ = pc.AddICECandidate(c)
			}
			pendingCandidates = nil

			answer, err := pc.CreateAnswer(nil)
			if err != nil {
				logToFile(fmt.Sprintf("[WebRTC] CreateAnswer error: %v", err))
				return
			}
			if err := pc.SetLocalDescription(answer); err != nil {
				logToFile(fmt.Sprintf("[WebRTC] SetLocalDescription error: %v", err))
				return
			}
			sendWS(SignalMessage{Type: "answer", SDP: answer.SDP})
		case "candidate":
			if msg.Candidate != nil {
				if !remoteDescSet {
					pendingCandidates = append(pendingCandidates, *msg.Candidate)
				} else {
					_ = pc.AddICECandidate(*msg.Candidate)
				}
			}
		case "quality":
			applyQualityUpdate(msg.Res, msg.Width, msg.Height, msg.FPS)
		case "cursor":
			if msg.DrawMouse != nil {
				broadcaster.SetDrawMouse(*msg.DrawMouse)
			}
		}
	}
}
