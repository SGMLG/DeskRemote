package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"github.com/pion/interceptor"
	"github.com/pion/interceptor/pkg/cc"
	"github.com/pion/interceptor/pkg/gcc"
	"github.com/pion/interceptor/pkg/nack"
	"github.com/pion/rtcp"
	"github.com/pion/webrtc/v4"
)

func handleSignaling(w http.ResponseWriter, r *http.Request, cfg Config) {
	ws, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer ws.Close()
	wsCtx, wsCancel := context.WithCancel(r.Context())
	defer wsCancel()

	var wsMutex sync.Mutex
	sendWS := func(msg SignalMessage) {
		wsMutex.Lock()
		defer wsMutex.Unlock()
		_ = ws.SetWriteDeadline(time.Now().Add(2 * time.Second))
		_ = ws.WriteJSON(msg)
	}

	// Limit incoming message size to 512KB to protect against memory exhaustion / OOM DoS
	ws.SetReadLimit(512 * 1024)

	// Sliding read deadline (60s) protects against completely dead/zombie TCP sockets
	_ = ws.SetReadDeadline(time.Now().Add(60 * time.Second))
	ws.SetPingHandler(func(appData string) error {
		_ = ws.SetReadDeadline(time.Now().Add(60 * time.Second))
		wsMutex.Lock()
		defer wsMutex.Unlock()
		return ws.WriteControl(websocket.PongMessage, []byte(appData), time.Now().Add(2*time.Second))
	})
	ws.SetPongHandler(func(appData string) error {
		_ = ws.SetReadDeadline(time.Now().Add(60 * time.Second))
		return nil
	})

	_, rawMsg, err := ws.ReadMessage()
	if err != nil {
		return
	}
	_ = ws.SetReadDeadline(time.Now().Add(60 * time.Second))

	var authMsg SignalMessage
	if err := json.Unmarshal(rawMsg, &authMsg); err != nil || (authMsg.Type != "auth" && authMsg.T != "auth") {
		return
	}
	sessionToken := authMsg.SessionToken
	var deviceClaim string
	if sessionToken != "" && validSessionToken(sessionToken) {
		// Valid active session token
	} else if authMsg.LoginToken != "" {
		if !consumeOneTimeLoginToken(authMsg.LoginToken) {
			sendWS(SignalMessage{Type: "error", Message: "Одноразовая ссылка недействительна или истекла. Запросите новую через /link в Telegram."})
			return
		}
		var issueErr error
		sessionToken, issueErr = issueSessionToken()
		if issueErr != nil {
			sendWS(SignalMessage{Type: "error", Message: "Не удалось создать сессию"})
			return
		}
		if authMsg.TrustDevice && findValidTrustedDevice(cfg.TrustedDevices, readTrustedDeviceCookie(r), time.Now()) < 0 {
			if claim, cErr := issueDeviceClaimToken(deriveDeviceLabel(r.UserAgent(), "")); cErr == nil {
				deviceClaim = claim
			}
		}
		logToFile("[Security] Успешная авторизация по одноразовой ссылке входа (TTL 3 мин)")
	} else {
		if authMsg.Pin == "" {
			// Client attempted session resumption with an expired token and no PIN provided.
			// Do NOT burn rate limiter attempts; notify client to prompt for PIN cleanly.
			sendWS(SignalMessage{Type: "session_expired", Message: "Сессия истекла. Введите PIN-код"})
			return
		}
		ok, errMsg := rateLimiter.CheckAndVerify(r, authMsg.Pin, cfg.PIN)
		if !ok {
			sendWS(SignalMessage{Type: "error", Message: errMsg})
			return
		}
		now := time.Now()
		trustedIdx := findValidTrustedDevice(cfg.TrustedDevices, readTrustedDeviceCookie(r), now)
		if cfg.TOTPEnabled && cfg.TOTPSecret != "" {
			if trustedIdx >= 0 {
				if now.Sub(cfg.TrustedDevices[trustedIdx].LastUsedAt) >= trustedDeviceTouchInterval {
					devID := cfg.TrustedDevices[trustedIdx].ID
					globalCfgMu.Lock()
					for i := range globalCfg.TrustedDevices {
						if globalCfg.TrustedDevices[i].ID == devID {
							globalCfg.TrustedDevices[i].LastUsedAt = now.UTC()
							updated := globalCfg
							globalCfgMu.Unlock()
							if updated.PIN != "" {
								go func(c Config) { _ = saveConfig(c) }(updated)
							}
							goto trustedTouched
						}
					}
					globalCfgMu.Unlock()
				}
			trustedTouched:
			} else {
				if strings.TrimSpace(authMsg.TOTPCode) == "" {
					// Never advertise TOTP before PIN verification passes.
					sendWS(SignalMessage{
						Type:    "totp_required",
						Message: "Введите 6-значный код из приложения-аутентификатора",
					})
					return
				}
				totpOK, totpErr := totpRateLimiter.CheckAndVerifyFunc(r, "Неверный 6-значный код 2FA", func() bool {
					return verifyAndConsumeTOTP(cfg.TOTPSecret, authMsg.TOTPCode, now)
				})
				if !totpOK {
					sendWS(SignalMessage{
						Type:    "totp_required",
						Error:   totpErr,
						Message: totpErr,
					})
					return
				}
				if authMsg.TrustDevice {
					if claim, cErr := issueDeviceClaimToken(deriveDeviceLabel(r.UserAgent(), "")); cErr == nil {
						deviceClaim = claim
					}
				}
			}
		} else if authMsg.TrustDevice && trustedIdx < 0 {
			if claim, cErr := issueDeviceClaimToken(deriveDeviceLabel(r.UserAgent(), "")); cErr == nil {
				deviceClaim = claim
			}
		}
		var issueErr error
		sessionToken, issueErr = issueSessionToken()
		if issueErr != nil {
			sendWS(SignalMessage{Type: "error", Message: "Не удалось создать сессию"})
			return
		}
	}

	iceCfg := cfg
	if iceCfg.TURNServer == "" && iceCfg.TURNTLSServer == "" && iceCfg.EnableIPv6 == nil {
		iceCfg = routeConfig(cfg)
	}
	iceServers := []webrtc.ICEServer{
		{URLs: append([]string(nil), defaultSTUNServers...)},
	}
	if turnURLs := parseTURNURLs(iceCfg.TURNServer, iceCfg.TURNTLSServer); len(turnURLs) > 0 {
		turnServer := webrtc.ICEServer{
			URLs: turnURLs,
		}
		if iceCfg.TURNUsername != "" {
			turnServer.Username = iceCfg.TURNUsername
			turnServer.Credential = iceCfg.TURNPassword
			turnServer.CredentialType = webrtc.ICECredentialTypePassword
		}
		iceServers = append(iceServers, turnServer)
		logToFile(fmt.Sprintf("[WebRTC] Добавлены TURN-серверы реле: %s (пользователь: %s)", strings.Join(turnURLs, ", "), iceCfg.TURNUsername))
	}

	var clientICEServers []ICEServerInfo
	for _, s := range iceServers {
		credStr, _ := s.Credential.(string)
		clientICEServers = append(clientICEServers, ICEServerInfo{
			URLs:       s.URLs,
			Username:   s.Username,
			Credential: credStr,
		})
	}

	clientPreferredCodec := strings.ToLower(strings.TrimSpace(authMsg.Codec))
	useHEVC := false
	ffmpegPath := getFFmpegPath()
	nativeHEVCReady := broadcaster.GetCaptureEngine() != "ffmpeg" && !broadcaster.IsNativeFallbackActive() && hasNativeHardwareMFT("hevc")
	hevcEnc := detectBestHEVCVideoEncoder(ffmpegPath)
	if nativeHEVCReady || hevcEnc.Encoder != "" {
		if clientPreferredCodec == "hevc" || clientPreferredCodec == "h265" {
			useHEVC = true
		}
	}

	activeCodecStr := "h264"
	if useHEVC {
		activeCodecStr = "hevc"
	}
	initialWebCodecs := strings.EqualFold(strings.TrimSpace(authMsg.DecoderMode), "webcodecs")

	primaryLAN := GetPrimaryLocalIP()
	lanURL := fmt.Sprintf("http://%s:%d", primaryLAN, cfg.GetHTTPPort())
	var lanHTTPSURL string
	if !cfg.DisableTLS {
		lanHTTPSURL = fmt.Sprintf("https://%s:%d", primaryLAN, cfg.GetTLSPort())
	}
	staticVFR := !broadcaster.IsDupFrames()
	cachedNAT := PeekCachedHostNATInfo()
	monitors := EnumerateMonitors()
	activeMon, _, fellBackMon := resolveMonitorInList(monitors, broadcaster.GetMonitorIndex())
	if fellBackMon {
		broadcaster.setMonitorIndexQuiet(activeMon)
	}
	activeMonIdx := activeMon.Index
	sendWS(SignalMessage{
		Type:              "auth_ok",
		SessionToken:      sessionToken,
		DeviceClaim:       deviceClaim,
		PINChangeRequired: cfg.PINChangeRequired,
		StaticVFR:         &staticVFR,
		LANURL:            lanURL,
		LANHTTPSURL:       lanHTTPSURL,
		QoS:               "AF41 (WMM Video)",
		Codec:             activeCodecStr,
		ICEServers:        clientICEServers,
		NATInfo:           cachedNAT,
		Monitors:          monitors,
		ActiveMonitor:     &activeMonIdx,
	})
	if cachedNAT == nil {
		go func() {
			info := GetCachedHostNATInfo(wsCtx)
			if wsCtx.Err() != nil {
				return
			}
			sendWS(SignalMessage{
				Type:    "nat_info",
				NATInfo: &info,
			})
		}()
	}
	CancelCurtainFailsafe()

	config := webrtc.Configuration{
		ICEServers: iceServers,
	}

	var (
		sessionMu     sync.Mutex
		activeSession *peerSession
		activeGen     atomic.Uint64
	)
	isCurrentGen := func(gen uint64) bool {
		return activeGen.Load() == gen
	}
	getActiveSession := func() *peerSession {
		sessionMu.Lock()
		defer sessionMu.Unlock()
		return activeSession
	}

	sendQualityNotification := func(msgType, res string, fps int, errMsg string) {
		go func() {
			defer func() {
				if r := recover(); r != nil {
					logToFile(fmt.Sprintf("[WebRTC] Panic in sendQualityNotification: %v", r))
				}
			}()
			sendWS(SignalMessage{
				Type:  msgType,
				T:     msgType,
				Res:   res,
				FPS:   fps,
				Error: errMsg,
			})

			dc := getActiveSession().getControlDC()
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
	monitorListenerID := broadcaster.AddMonitorListener(func(list []MonitorInfo, activeIdx int) {
		go func() {
			defer func() {
				if r := recover(); r != nil {
					logToFile(fmt.Sprintf("[WebRTC] Panic in monitorListener: %v", r))
				}
			}()
			idxCopy := activeIdx
			sendWS(SignalMessage{
				Type:          "monitors",
				T:             "monitors",
				Monitors:      list,
				ActiveMonitor: &idxCopy,
			})
			dc := getActiveSession().getControlDC()
			if dc != nil && dc.ReadyState() == webrtc.DataChannelStateOpen {
				payload, _ := json.Marshal(map[string]interface{}{
					"t":              "monitors",
					"monitors":       list,
					"active_monitor": activeIdx,
				})
				_ = dc.SendText(string(payload))
			}
		}()
	})
	defer func() {
		activeGen.Add(1)
		sessionMu.Lock()
		prev := activeSession
		activeSession = nil
		sessionMu.Unlock()
		prev.close()
		broadcaster.RemoveFallbackListener(fallbackListenerID)
		broadcaster.RemoveQualityAppliedListener(appliedListenerID)
		broadcaster.RemoveMonitorListener(monitorListenerID)
	}()

	scheduleCurtainFailsafe := func() {
		if !IsCurtainModeActive() {
			return
		}
		ScheduleCurtainFailsafe(DefaultCurtainFailsafeDelay, func() bool {
			return broadcaster.GetActiveClientsCount() > 0
		})
	}
	cancelCurtainFailsafe := func() {
		CancelCurtainFailsafe()
	}
	defer scheduleCurtainFailsafe()

	createPeerSession := func(gen uint64) (*peerSession, error) {
		mediaEngine := &webrtc.MediaEngine{}
		if err := RegisterDefaultCodecs(mediaEngine); err != nil {
			return nil, fmt.Errorf("ошибка регистрации кодеков: %w", err)
		}

		ir := &interceptor.Registry{}

		// 1. Congestion Control: Google Congestion Control (GCC / TWCC BWE)
		// Must be added to registry BEFORE ConfigureTWCCHeaderExtensionSender so that
		// TWCC Header Extension sender wraps GCC in the interceptor chain, writing
		// the transport-cc extension to the RTP header BEFORE GCC's feedback adapter reads it in OnSent.
		ccFactory, err := cc.NewInterceptor(func() (cc.BandwidthEstimator, error) {
			return gcc.NewSendSideBWE(
				gcc.SendSideBWEInitialBitrate(8_000_000),
				gcc.SendSideBWEMinBitrate(1_500_000),
				gcc.SendSideBWEMaxBitrate(30_000_000),
				gcc.SendSideBWEPacer(NewBoundedPacer(9_000_000, func() {
					if isCurrentGen(gen) {
						logToFile("[WebRTC-Pacer] Сброс устаревших RTP-пакетов при заторе WAN: запрос свежего IDR...")
						if globalSessionMgr != nil && globalSessionMgr.IsConnected() {
							_ = globalSessionMgr.RequestKeyframe()
						} else {
							broadcaster.RequestKeyframe()
						}
					}
				})),
			)
		})
		if err != nil {
			logToFile(fmt.Sprintf("[WebRTC] Ошибка создания CC/GCC интерцептора: %v", err))
		} else {
			ccFactory.OnNewPeerConnection(func(id string, estimator cc.BandwidthEstimator) {
				logToFile(fmt.Sprintf("[WebRTC-GCC] Congestion Control активирован для соединения: %s (gen=%d)", id, gen))
				estimator.OnTargetBitrateChange(func(targetBitrate int) {
					if !isCurrentGen(gen) {
						return
					}
					broadcaster.SetDynamicBitrate(targetBitrate / 1000)
				})
			})
			ir.Add(ccFactory)
		}

		// 2. TWCC sender header extension
		if err := webrtc.ConfigureTWCCHeaderExtensionSender(mediaEngine, ir); err != nil {
			logToFile(fmt.Sprintf("[WebRTC] Ошибка ConfigureTWCCHeaderExtensionSender: %v", err))
		}

		// 3. Default interceptors (NACK with 2048-packet WAN responder buffer, RTCP receiver reports)
		if err := webrtc.RegisterDefaultInterceptorsWithOptions(
			mediaEngine,
			ir,
			webrtc.WithNackResponderOptions(nack.ResponderSize(2048)),
		); err != nil {
			return nil, fmt.Errorf("ошибка регистрации дефолтных интерцепторов: %w", err)
		}

		// 4. Adaptive playout-delay controller (WAN-safe disabled default; min=0/max=0 on verified LAN only)
		playoutDelayCtrl := NewPlayoutDelayController()
		ir.Add(&PlayoutDelayInterceptorFactory{MinDelay: 0, MaxDelay: 0, Controller: playoutDelayCtrl})

		// Keep Pion's default receive MTU so incoming DTLS certificates and SCTP/STUN
		// packets (>1200 bytes) are not truncated; outbound RTP tracks already packetize at 1200 bytes.
		settingEngine := webrtc.SettingEngine{}

		// Wi-Fi QoS / DSCP: Mark WebRTC video UDP packets with DSCP 34 (AF41 -> WMM AC_VI) per RFC 8837.
		if qosNet, err := NewQoSNet(DSCP_AF41); err == nil {
			settingEngine.SetNet(qosNet)
		} else {
			logToFile(fmt.Sprintf("[QoS] Предупреждение: не удалось инициализировать QoSNet: %v", err))
		}

		// Filter out virtual/container adapters (Hyper-V, WSL, Docker, VirtualBox, etc.) when at least
		// one active physical interface exists. Replaces legacy SetNAT1To1IPs which failed with
		// ErrInvalidNAT1To1IPMapping on multi-homed hosts with >= 2 local IPv4 addresses.
		if hasPhysicalInterface() {
			settingEngine.SetInterfaceFilter(func(name string) bool {
				return !isVirtualInterfaceName(name)
			})
		}

		// Explicitly manage UDP4/UDP6 host & srflx gathering (pion/ice v4.4+ handles TURN TCP/TLS separately).
		networkTypes := []webrtc.NetworkType{webrtc.NetworkTypeUDP4}
		if iceCfg.IsIPv6Enabled() {
			networkTypes = append(networkTypes, webrtc.NetworkTypeUDP6)
		}
		settingEngine.SetNetworkTypes(networkTypes)

		api := webrtc.NewAPI(
			webrtc.WithMediaEngine(mediaEngine),
			webrtc.WithInterceptorRegistry(ir),
			webrtc.WithSettingEngine(settingEngine),
		)
		pc, err := api.NewPeerConnection(config)
		if err != nil {
			return nil, fmt.Errorf("ошибка NewPeerConnection: %w", err)
		}

		var videoTrack SampleWriterTrack
		var rtpVideoSender *webrtc.RTPSender
		if useHEVC {
			h265Track, err := NewH265TrackWriter("video", "desktop-video")
			if err != nil {
				_ = pc.Close()
				return nil, fmt.Errorf("ошибка NewH265TrackWriter: %w", err)
			}
			videoTrack = h265Track
			rtpVideoSender, err = pc.AddTrack(h265Track)
			if err != nil {
				_ = pc.Close()
				return nil, fmt.Errorf("ошибка AddTrack (hevc video): %w", err)
			}
			broadcaster.SetCodec("hevc")
			logToFile(fmt.Sprintf("[WebRTC] Активирован видеопоток HEVC (H.265 / RFC 7798, энкодер: %s)", hevcEnc.Name))
		} else {
			h264Track, err := webrtc.NewTrackLocalStaticSample(
				webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264},
				"video",
				"desktop-video",
			)
			if err != nil {
				_ = pc.Close()
				return nil, fmt.Errorf("ошибка NewTrackLocalStaticSample (video): %w", err)
			}
			videoTrack = h264Track
			rtpVideoSender, err = pc.AddTrack(h264Track)
			if err != nil {
				_ = pc.Close()
				return nil, fmt.Errorf("ошибка AddTrack (video): %w", err)
			}
			broadcaster.SetCodec("h264")
			logToFile("[WebRTC] Активирован видеопоток AVC (H.264 / RFC 6184)")
		}

		audioTrack, err := webrtc.NewTrackLocalStaticSample(
			webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus},
			"audio",
			"desktop-audio",
		)
		if err != nil {
			_ = pc.Close()
			return nil, fmt.Errorf("ошибка NewTrackLocalStaticSample (audio): %w", err)
		}
		rtpAudioSender, err := pc.AddTrack(audioTrack)
		if err != nil {
			_ = pc.Close()
			return nil, fmt.Errorf("ошибка AddTrack (audio): %w", err)
		}

		sess := &peerSession{
			gen:              gen,
			pc:               pc,
			videoTrack:       videoTrack,
			audioTrack:       audioTrack,
			rtpVideoSender:   rtpVideoSender,
			playoutDelayCtrl: playoutDelayCtrl,
		}
		sess.webCodecsActive.Store(initialWebCodecs)

		go func() {
			defer func() {
				if r := recover(); r != nil {
					logToFile(fmt.Sprintf("[WebRTC] Panic in rtpVideoSender.ReadRTCP: %v", r))
				}
			}()
			var lastKeyframeReq time.Time
			for {
				pkts, _, err := rtpVideoSender.ReadRTCP()
				if err != nil {
					return
				}
				if !isCurrentGen(gen) {
					continue
				}
				for _, pkt := range pkts {
					switch pkt.(type) {
					case *rtcp.PictureLossIndication, *rtcp.FullIntraRequest:
						if sess.IsWebCodecsActive() {
							// Chromium's internal WebRTC receiver reports 0 decoded frames when
							// WebCodecs encodedInsertableStreams consumes frames in a worker,
							// emitting spurious RTCP PLI every 0.5-3s even with 0% loss.
							// Real IDR requests arrive explicitly via DataChannel ("request_keyframe").
							continue
						}
						now := time.Now()
						if now.Sub(lastKeyframeReq) >= 500*time.Millisecond {
							lastKeyframeReq = now
							logToFile("[WebRTC] Получен запрос RTCP PLI/FIR: генерация ключевого кадра...")
							broadcaster.RequestKeyframe()
						}
					}
				}
			}
		}()

		go func() {
			defer func() {
				if r := recover(); r != nil {
					logToFile(fmt.Sprintf("[WebRTC] Panic in rtpAudioSender.ReadRTCP: %v", r))
				}
			}()
			for {
				if _, _, err := rtpAudioSender.ReadRTCP(); err != nil {
					return
				}
			}
		}()

		pc.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
			logToFile(fmt.Sprintf("[WebRTC] Состояние соединения (gen=%d): %s", gen, state.String()))
			if !isCurrentGen(gen) {
				if state == webrtc.PeerConnectionStateFailed || state == webrtc.PeerConnectionStateClosed {
					sess.unregisterTracks()
				}
				return
			}
			switch state {
			case webrtc.PeerConnectionStateConnected:
				cancelCurtainFailsafe()
				sess.registerTracks()
				if globalSessionMgr != nil && globalSessionMgr.IsConnected() {
					_ = globalSessionMgr.RequestKeyframe()
				} else {
					broadcaster.RequestKeyframe()
				}
			case webrtc.PeerConnectionStateDisconnected:
				ReleaseAllKeys()
				sess.scheduleDisconnectGrace(peerDisconnectGraceWindow, func() {
					if isCurrentGen(gen) {
						scheduleCurtainFailsafe()
					}
				})
			case webrtc.PeerConnectionStateFailed, webrtc.PeerConnectionStateClosed:
				sess.unregisterTracks()
				ReleaseAllKeys()
				scheduleCurtainFailsafe()
			}
		})

		pc.OnICEConnectionStateChange(func(state webrtc.ICEConnectionState) {
			logToFile(fmt.Sprintf("[WebRTC-ICE] Состояние ICE (gen=%d): %s", gen, state.String()))
		})

		pc.OnICECandidate(func(candidate *webrtc.ICECandidate) {
			if candidate == nil || !isCurrentGen(gen) {
				return
			}
			c := candidate.ToJSON()
			sendWS(SignalMessage{Type: "candidate", Candidate: &c})
		})

		handleJitterMode := func(mode string) {
			if !isCurrentGen(gen) {
				return
			}
			switch strings.ToLower(strings.TrimSpace(mode)) {
			case "lan":
				if isSelectedICEPairPrivateLAN(rtpVideoSender) {
					playoutDelayCtrl.SetLANZero()
				} else {
					playoutDelayCtrl.SetWAN()
				}
			case "wan":
				playoutDelayCtrl.SetWAN()
			}
		}

		handleDecoderMode := func(mode string) {
			if !isCurrentGen(gen) {
				return
			}
			sess.SetDecoderMode(mode)
		}

		pc.OnDataChannel(func(dc *webrtc.DataChannel) {
			if !isCurrentGen(gen) {
				return
			}
			switch dc.Label() {
			case "input-mouse":
				dc.OnMessage(func(msg webrtc.DataChannelMessage) {
					if !isCurrentGen(gen) {
						return
					}
					dispatchMouseDataChannelMessage(msg.Data)
				})
			case "control", "input":
				sess.setControlDC(dc)
				dc.OnOpen(func() {
					if !isCurrentGen(gen) {
						return
					}
					cancelCurtainFailsafe()
					curLang := getHostLayoutCode()
					data, _ := json.Marshal(InputMessage{Type: "layout", Lang: curLang})
					_ = dc.SendText(string(data))
					sendCurtainAck(dc, nil)
				})
				dc.OnClose(func() {
					sess.clearControlDC(dc)
					if !isCurrentGen(gen) {
						return
					}
					ReleaseAllKeys()
					scheduleCurtainFailsafe()
				})
				dc.OnMessage(func(msg webrtc.DataChannelMessage) {
					if !isCurrentGen(gen) {
						return
					}
					dispatchControlDataChannelMessage(dc, msg.Data, cancelCurtainFailsafe, handleJitterMode, handleDecoderMode)
				})
			}
		})

		return sess, nil
	}

	replacePeerSession := func() (*peerSession, error) {
		nextGen := activeGen.Add(1)
		nextSess, err := createPeerSession(nextGen)
		if err != nil {
			return nil, err
		}
		sessionMu.Lock()
		prev := activeSession
		activeSession = nextSess
		sessionMu.Unlock()
		prev.close()
		return nextSess, nil
	}

	if _, err := replacePeerSession(); err != nil {
		logToFile(fmt.Sprintf("[WebRTC] %v", err))
		return
	}

	sessionExpiryTimer := time.AfterFunc(sessionLifetime, func() {
		revokeSessionToken(sessionToken)
		getActiveSession().close()
		_ = ws.Close()
	})
	defer sessionExpiryTimer.Stop()

	var remoteDescSet bool
	var pendingCandidates []webrtc.ICECandidateInit

	for {
		_, rawMsg, err := ws.ReadMessage()
		if err != nil {
			logToFile(fmt.Sprintf("[WS] Соединение сигнального сокета разорвано: %v", err))
			break
		}
		_ = ws.SetReadDeadline(time.Now().Add(60 * time.Second))

		var msg SignalMessage
		if err := json.Unmarshal(rawMsg, &msg); err != nil {
			continue
		}

		msgType := msg.Type
		if msgType == "" {
			msgType = msg.T
		}

		switch msgType {
		case "ping":
			sendWS(SignalMessage{Type: "pong"})
		case "reset_pc":
			logToFile("[WebRTC] Получен запрос reset_pc: пересоздание PeerConnection на активном WebSocket...")
			if _, err := replacePeerSession(); err != nil {
				logToFile(fmt.Sprintf("[WebRTC] Ошибка пересоздания PeerConnection: %v", err))
				return
			}
			remoteDescSet = false
			pendingCandidates = nil
		case "offer":
			sess := getActiveSession()
			if sess == nil || sess.pc == nil {
				return
			}
			if msg.ICERestart {
				logToFile(fmt.Sprintf("[WebRTC] Получен offer с ICE Restart (gen=%d)...", sess.gen))
				remoteDescSet = false
				pendingCandidates = nil
			}
			if err := sess.pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: msg.SDP}); err != nil {
				logToFile(fmt.Sprintf("[WebRTC] SetRemoteDescription error: %v", err))
				return
			}
			remoteDescSet = true
			for _, c := range pendingCandidates {
				_ = sess.pc.AddICECandidate(c)
			}
			pendingCandidates = nil

			answer, err := sess.pc.CreateAnswer(nil)
			if err != nil {
				logToFile(fmt.Sprintf("[WebRTC] CreateAnswer error: %v", err))
				return
			}
			if err := sess.pc.SetLocalDescription(answer); err != nil {
				logToFile(fmt.Sprintf("[WebRTC] SetLocalDescription error: %v", err))
				return
			}
			sendWS(SignalMessage{Type: "answer", SDP: answer.SDP})
		case "candidate":
			sess := getActiveSession()
			if msg.Candidate != nil && sess != nil && sess.pc != nil {
				if !remoteDescSet {
					if len(pendingCandidates) < 100 {
						pendingCandidates = append(pendingCandidates, *msg.Candidate)
					}
				} else {
					_ = sess.pc.AddICECandidate(*msg.Candidate)
				}
			}
		case "quality":
			applyQualityUpdate(msg.Res, msg.Width, msg.Height, msg.FPS, msg.Preset, msg.Tier)
		case "cursor":
			if msg.DrawMouse != nil {
				broadcaster.SetDrawMouse(*msg.DrawMouse)
			}
		case "get_monitors":
			if globalSessionMgr != nil && globalSessionMgr.IsConnected() {
				_ = globalSessionMgr.RequestMonitors()
			}
			list := RefreshMonitors()
			mon, _, fellBack := resolveMonitorInList(list, broadcaster.GetMonitorIndex())
			if fellBack {
				broadcaster.setMonitorIndexQuiet(mon)
			}
			idxCopy := mon.Index
			sendWS(SignalMessage{
				Type:          "monitors",
				T:             "monitors",
				Monitors:      list,
				ActiveMonitor: &idxCopy,
			})
		case "select_monitor":
			if msg.Monitor != nil {
				mon, list, err := broadcaster.SetMonitorIndex(*msg.Monitor)
				if err != nil {
					sendWS(SignalMessage{Type: "monitor_error", T: "monitor_error", Error: err.Error()})
				} else {
					idxCopy := mon.Index
					sendWS(SignalMessage{
						Type:          "monitors",
						T:             "monitors",
						Monitors:      list,
						ActiveMonitor: &idxCopy,
					})
				}
			}
		case "request_keyframe", "force-keyframe", "force_keyframe":
			if globalSessionMgr != nil && globalSessionMgr.IsConnected() {
				_ = globalSessionMgr.RequestKeyframe()
			} else {
				broadcaster.RequestKeyframe()
			}
		case "logout":
			revokeSessionToken(sessionToken)
			cancelCurtainFailsafe()
			ResetCurtainModeFailsafe()
		}
	}
}
