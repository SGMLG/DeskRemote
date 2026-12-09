package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/pion/interceptor"
	"github.com/pion/interceptor/pkg/cc"
	"github.com/pion/interceptor/pkg/gcc"
	"github.com/pion/rtcp"
	"github.com/pion/webrtc/v4"
)

func handleSignaling(w http.ResponseWriter, r *http.Request, cfg Config) {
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
	if sessionToken != "" && validSessionToken(sessionToken) {
		// Valid active session token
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
		var issueErr error
		sessionToken, issueErr = issueSessionToken()
		if issueErr != nil {
			sendWS(SignalMessage{Type: "error", Message: "Не удалось создать сессию"})
			return
		}
	}

	iceServers := []webrtc.ICEServer{
		{URLs: []string{
			"stun:stun.cloudflare.com:3478",
			"stun:stun.l.google.com:19302",
			"stun:stun1.l.google.com:19302",
			"stun:stun2.l.google.com:19302",
			"stun:stun3.l.google.com:19302",
			"stun:stun4.l.google.com:19302",
			"stun:stun.sipnet.ru:3478",
		}},
	}
	if cfg.TURNServer != "" {
		turnServer := webrtc.ICEServer{
			URLs: []string{cfg.TURNServer},
		}
		if cfg.TURNUsername != "" {
			turnServer.Username = cfg.TURNUsername
			turnServer.Credential = cfg.TURNPassword
			turnServer.CredentialType = webrtc.ICECredentialTypePassword
		}
		iceServers = append(iceServers, turnServer)
		logToFile(fmt.Sprintf("[WebRTC] Добавлен TURN-сервер реле: %s (пользователь: %s)", cfg.TURNServer, cfg.TURNUsername))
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
	hevcEnc := detectBestHEVCVideoEncoder(ffmpegPath)
	if hevcEnc.Encoder != "" {
		if clientPreferredCodec == "hevc" || clientPreferredCodec == "h265" {
			useHEVC = true
		}
	}

	activeCodecStr := "h264"
	if useHEVC {
		activeCodecStr = "hevc"
	}

	primaryLAN := GetPrimaryLocalIP()
	lanURL := fmt.Sprintf("http://%s:%d", primaryLAN, cfg.GetHTTPPort())
	var lanHTTPSURL string
	if !cfg.DisableTLS {
		lanHTTPSURL = fmt.Sprintf("https://%s:%d", primaryLAN, cfg.GetTLSPort())
	}
	sendWS(SignalMessage{
		Type:              "auth_ok",
		SessionToken:      sessionToken,
		PINChangeRequired: cfg.PINChangeRequired,
		LANURL:            lanURL,
		LANHTTPSURL:       lanHTTPSURL,
		QoS:               "AF41 (WMM Video)",
		Codec:             activeCodecStr,
		ICEServers:        clientICEServers,
	})
	CancelCurtainFailsafe()

	config := webrtc.Configuration{
		ICEServers: iceServers,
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
			gcc.SendSideBWEInitialBitrate(4_500_000), // 4.5 Mbps initial (prevents throttling 1080p on startup)
			gcc.SendSideBWEMinBitrate(1_000_000),     // 1.0 Mbps minimum (preserves desktop text legibility under congestion)
			gcc.SendSideBWEMaxBitrate(30_000_000),    // 30 Mbps maximum
			gcc.SendSideBWEPacer(gcc.NewLeakyBucketPacer(4_500_000)),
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

	// Wi-Fi QoS / DSCP: Mark all WebRTC UDP packets with DSCP 46 (EF -> WMM AC_VO) with fallback to DSCP 34 (AF41 -> WMM AC_VI)
	if qosNet, err := NewQoSNet(DSCP_EF); err == nil {
		settingEngine.SetNet(qosNet)
	} else if qosNet, err := NewQoSNet(DSCP_AF41); err == nil {
		settingEngine.SetNet(qosNet)
	} else {
		logToFile(fmt.Sprintf("[QoS] Предупреждение: не удалось инициализировать QoSNet: %v", err))
	}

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
	sessionExpiryTimer := time.AfterFunc(sessionLifetime, func() {
		revokeSessionToken(sessionToken)
		_ = pc.Close()
	})
	defer sessionExpiryTimer.Stop()

	var videoTrack SampleWriterTrack
	var rtpVideoSender *webrtc.RTPSender
	if useHEVC {
		h265Track, err := NewH265TrackWriter("video", "desktop-video")
		if err != nil {
			logToFile(fmt.Sprintf("[WebRTC] Ошибка NewH265TrackWriter: %v", err))
			return
		}
		videoTrack = h265Track
		rtpVideoSender, err = pc.AddTrack(h265Track)
		if err != nil {
			logToFile(fmt.Sprintf("[WebRTC] Ошибка AddTrack (hevc video): %v", err))
			return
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
			logToFile(fmt.Sprintf("[WebRTC] Ошибка NewTrackLocalStaticSample (video): %v", err))
			return
		}
		videoTrack = h264Track
		rtpVideoSender, err = pc.AddTrack(h264Track)
		if err != nil {
			logToFile(fmt.Sprintf("[WebRTC] Ошибка AddTrack (video): %v", err))
			return
		}
		broadcaster.SetCodec("h264")
		logToFile("[WebRTC] Активирован видеопоток AVC (H.264 / RFC 6184)")
	}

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
		defer func() {
			if r := recover(); r != nil {
				logToFile(fmt.Sprintf("[WebRTC] Panic in rtpAudioSender.Read: %v", r))
			}
		}()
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

	pc.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		logToFile(fmt.Sprintf("[WebRTC] Состояние соединения: %s", state.String()))
		if state == webrtc.PeerConnectionStateConnected {
			cancelCurtainFailsafe()
			unregMu.Lock()
			if !tracksRegistered {
				broadcaster.RegisterTrack(videoTrack)
				audioBroadcaster.RegisterTrack(audioTrack)
				tracksRegistered = true
			}
			unregMu.Unlock()
			if globalSessionMgr != nil && globalSessionMgr.IsConnected() {
				_ = globalSessionMgr.RequestKeyframe()
			} else {
				broadcaster.RequestKeyframe()
			}
		} else if state == webrtc.PeerConnectionStateFailed || state == webrtc.PeerConnectionStateClosed || state == webrtc.PeerConnectionStateDisconnected {
			unregisterTracks()
			ReleaseAllKeys()
			scheduleCurtainFailsafe()
		}
	})

	pc.OnICEConnectionStateChange(func(state webrtc.ICEConnectionState) {
		logToFile(fmt.Sprintf("[WebRTC-ICE] Состояние ICE: %s", state.String()))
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
			cancelCurtainFailsafe()
			curLang := getHostLayoutCode()
			data, _ := json.Marshal(InputMessage{Type: "layout", Lang: curLang})
			_ = dc.SendText(string(data))

			// Синхронизация статуса шторки сразу при открытии канала
			sActive, iActive := GetCurtainState()
			curtainAck, _ := json.Marshal(map[string]interface{}{
				"t":       "curtain",
				"type":    "curtain",
				"enabled": sActive || iActive,
				"screen":  sActive,
				"input":   iActive,
			})
			_ = dc.SendText(string(curtainAck))
		})
		dc.OnClose(func() {
			currentDCMu.Lock()
			if currentDC == dc {
				currentDC = nil
			}
			currentDCMu.Unlock()
			ReleaseAllKeys()
			scheduleCurtainFailsafe()
		})
		dc.OnMessage(func(msg webrtc.DataChannelMessage) {
			defer func() {
				if r := recover(); r != nil {
					logToFile(fmt.Sprintf("[WebRTC] Panic in dc.OnMessage: %v", r))
				}
			}()
			var telemetryRequest InputMessage
			if json.Unmarshal(msg.Data, &telemetryRequest) == nil && telemetryRequest.Type == "get_stream_metrics" {
				response := struct {
					Type string `json:"t"`
					VideoStreamTelemetry
				}{Type: "stream_metrics", VideoStreamTelemetry: broadcaster.GetVideoStreamTelemetry()}
				if data, err := json.Marshal(response); err == nil {
					_ = dc.SendText(string(data))
				}
				return
			}
			broadcaster.RecordUserActivity()
			rawStr := strings.TrimSpace(string(msg.Data))
			if rawStr == "request_keyframe" || rawStr == "force-keyframe" || rawStr == "force_keyframe" {
				if globalSessionMgr != nil && globalSessionMgr.IsConnected() {
					_ = globalSessionMgr.RequestKeyframe()
				} else {
					broadcaster.RequestKeyframe()
				}
				_ = dc.SendText(`{"t":"keyframe_ack"}`)
				return
			}
			if globalSessionMgr != nil && globalSessionMgr.IsConnected() {
				if len(msg.Data) > 0 && msg.Data[0] <= 0x05 {
					_ = globalSessionMgr.SendInput(msg.Data)
					return
				}
				var inputMsg InputMessage
				if err := json.Unmarshal(msg.Data, &inputMsg); err == nil {
					if inputMsg.Type == "curtain" {
						var opErr error
						if inputMsg.Screen != nil || inputMsg.Input != nil {
							if inputMsg.Screen != nil && inputMsg.Input != nil {
								opErr = SetCurtainState(*inputMsg.Screen, *inputMsg.Input)
							} else if inputMsg.Screen != nil {
								opErr = SetScreenCurtain(*inputMsg.Screen)
							} else if inputMsg.Input != nil {
								opErr = SetInputBlock(*inputMsg.Input)
							}
							s, i := GetCurtainState()
							if globalSessionMgr != nil && globalSessionMgr.IsConnected() {
								_ = globalSessionMgr.SendCurtainState(s, i)
							}
						} else {
							enabled := true
							if inputMsg.Enabled != nil {
								enabled = *inputMsg.Enabled
							} else if inputMsg.Curtain != nil {
								enabled = *inputMsg.Curtain
							}
							opErr = SetCurtainMode(enabled)
							if globalSessionMgr != nil && globalSessionMgr.IsConnected() {
								_ = globalSessionMgr.SendCurtain(enabled)
							}
						}
						sActive, iActive := GetCurtainState()
						ackMap := map[string]interface{}{
							"t":       "curtain",
							"type":    "curtain",
							"enabled": sActive || iActive,
							"screen":  sActive,
							"input":   iActive,
						}
						if opErr != nil {
							ackMap["error"] = opErr.Error()
						}
						ack, _ := json.Marshal(ackMap)
						_ = dc.SendText(string(ack))
						return
					}
					if inputMsg.Type == "get_curtain" {
						sActive, iActive := GetCurtainState()
						ack, _ := json.Marshal(map[string]interface{}{
							"t":       "curtain",
							"type":    "curtain",
							"enabled": sActive || iActive,
							"screen":  sActive,
							"input":   iActive,
						})
						_ = dc.SendText(string(ack))
						return
					}
					if inputMsg.Type == "logout" {
						cancelCurtainFailsafe()
						ResetCurtainModeFailsafe()
						return
					}
					if inputMsg.Type == "request_keyframe" || inputMsg.Type == "force-keyframe" || inputMsg.Type == "force_keyframe" {
						_ = globalSessionMgr.RequestKeyframe()
						_ = dc.SendText(`{"t":"keyframe_ack"}`)
						return
					}
					if inputMsg.Type == "get_layout" {
						curLang := getHostLayoutCode()
						data, _ := json.Marshal(InputMessage{Type: "layout", Lang: curLang})
						_ = dc.SendText(string(data))
						return
					}
					if inputMsg.Type == "quality" {
						applyQualityUpdate(inputMsg.Res, inputMsg.Width, inputMsg.Height, inputMsg.FPS, inputMsg.Preset, inputMsg.Tier)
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
							defer func() {
								if r := recover(); r != nil {
									logToFile(fmt.Sprintf("[WebRTC] Panic in layout handler: %v", r))
								}
							}()
							_ = globalSessionMgr.SendInput(msg.Data)
							curLang := getHostLayoutCode()
							data, _ := json.Marshal(InputMessage{Type: "layout", Lang: curLang})
							_ = dc.SendText(string(data))
						}()
						return
					}
					_ = globalSessionMgr.SendInput(msg.Data)
					return
				}
			}

			if len(msg.Data) > 0 && msg.Data[0] <= 0x05 {
				if binMsg, ok := parseBinaryInput(msg.Data); ok {
					handleInputEvent(binMsg)
					return
				}
			}
			var inputMsg InputMessage
			if err := json.Unmarshal(msg.Data, &inputMsg); err == nil {
				if inputMsg.Type == "curtain" {
					var opErr error
					if inputMsg.Screen != nil || inputMsg.Input != nil {
						if inputMsg.Screen != nil && inputMsg.Input != nil {
							opErr = SetCurtainState(*inputMsg.Screen, *inputMsg.Input)
						} else if inputMsg.Screen != nil {
							opErr = SetScreenCurtain(*inputMsg.Screen)
						} else if inputMsg.Input != nil {
							opErr = SetInputBlock(*inputMsg.Input)
						}
					} else {
						enabled := true
						if inputMsg.Enabled != nil {
							enabled = *inputMsg.Enabled
						} else if inputMsg.Curtain != nil {
							enabled = *inputMsg.Curtain
						}
						opErr = SetCurtainMode(enabled)
					}
					sActive, iActive := GetCurtainState()
					ackMap := map[string]interface{}{
						"t":       "curtain",
						"type":    "curtain",
						"enabled": sActive || iActive,
						"screen":  sActive,
						"input":   iActive,
					}
					if opErr != nil {
						ackMap["error"] = opErr.Error()
					}
					ack, _ := json.Marshal(ackMap)
					_ = dc.SendText(string(ack))
					return
				}
				if inputMsg.Type == "get_curtain" {
					sActive, iActive := GetCurtainState()
					ack, _ := json.Marshal(map[string]interface{}{
						"t":       "curtain",
						"type":    "curtain",
						"enabled": sActive || iActive,
						"screen":  sActive,
						"input":   iActive,
					})
					_ = dc.SendText(string(ack))
					return
				}
				if inputMsg.Type == "logout" {
					cancelCurtainFailsafe()
					ResetCurtainModeFailsafe()
					return
				}
				if inputMsg.Type == "request_keyframe" || inputMsg.Type == "force-keyframe" || inputMsg.Type == "force_keyframe" {
					broadcaster.RequestKeyframe()
					_ = dc.SendText(`{"t":"keyframe_ack"}`)
					return
				}
				if inputMsg.Type == "get_layout" {
					curLang := getHostLayoutCode()
					data, _ := json.Marshal(InputMessage{Type: "layout", Lang: curLang})
					_ = dc.SendText(string(data))
					return
				}
				if inputMsg.Type == "quality" {
					applyQualityUpdate(inputMsg.Res, inputMsg.Width, inputMsg.Height, inputMsg.FPS, inputMsg.Preset, inputMsg.Tier)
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
						defer func() {
							if r := recover(); r != nil {
								logToFile(fmt.Sprintf("[WebRTC] Panic in layout handler: %v", r))
							}
						}()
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
					if len(pendingCandidates) < 100 {
						pendingCandidates = append(pendingCandidates, *msg.Candidate)
					}
				} else {
					_ = pc.AddICECandidate(*msg.Candidate)
				}
			}
		case "quality":
			applyQualityUpdate(msg.Res, msg.Width, msg.Height, msg.FPS, msg.Preset, msg.Tier)
		case "cursor":
			if msg.DrawMouse != nil {
				broadcaster.SetDrawMouse(*msg.DrawMouse)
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
