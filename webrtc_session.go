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

func isSelectedICEPairPrivateLAN(sender *webrtc.RTPSender) bool {
	if sender == nil || sender.Transport() == nil || sender.Transport().ICETransport() == nil {
		return false
	}
	pair, err := sender.Transport().ICETransport().GetSelectedCandidatePair()
	if err != nil || pair == nil || pair.Local == nil || pair.Remote == nil {
		return false
	}
	if pair.Local.Typ != webrtc.ICECandidateTypeHost || pair.Remote.Typ != webrtc.ICECandidateTypeHost {
		return false
	}
	return isPrivateOrLocalAddressStr(pair.Local.Address) && isPrivateOrLocalAddressStr(pair.Remote.Address)
}

func sendCurtainAck(dc *webrtc.DataChannel, opErr error) {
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
}

func dispatchMouseDataChannelMessage(data []byte) {
	defer func() {
		if r := recover(); r != nil {
			logToFile(fmt.Sprintf("[WebRTC] Panic in mouse dc.OnMessage: %v", r))
		}
	}()
	if len(data) == 0 {
		return
	}
	broadcaster.RecordUserActivity()
	if globalSessionMgr != nil && globalSessionMgr.IsConnected() {
		if data[0] == 0x01 || data[0] == 0x05 {
			_ = globalSessionMgr.SendInput(data)
			return
		}
		var inputMsg InputMessage
		if json.Unmarshal(data, &inputMsg) == nil && (inputMsg.Type == "mm" || inputMsg.Type == "mrel") {
			_ = globalSessionMgr.SendInput(data)
		}
		return
	}
	if data[0] == 0x01 || data[0] == 0x05 {
		if binMsg, ok := parseBinaryInput(data); ok {
			handleInputEvent(binMsg)
		}
		return
	}
	var inputMsg InputMessage
	if json.Unmarshal(data, &inputMsg) == nil && (inputMsg.Type == "mm" || inputMsg.Type == "mrel") {
		handleInputEvent(inputMsg)
	}
}

func dispatchControlDataChannelMessage(dc *webrtc.DataChannel, data []byte, cancelCurtainFailsafe func(), onJitterMode func(string)) {
	defer func() {
		if r := recover(); r != nil {
			logToFile(fmt.Sprintf("[WebRTC] Panic in control dc.OnMessage: %v", r))
		}
	}()
	useWorker := globalSessionMgr != nil && globalSessionMgr.IsConnected()

	if len(data) > 0 && data[0] <= 0x05 {
		broadcaster.RecordUserActivity()
		if useWorker {
			_ = globalSessionMgr.SendInput(data)
			return
		}
		if binMsg, ok := parseBinaryInput(data); ok {
			handleInputEvent(binMsg)
		}
		return
	}

	rawStr := strings.TrimSpace(string(data))
	if rawStr == "request_keyframe" || rawStr == "force-keyframe" || rawStr == "force_keyframe" {
		broadcaster.RecordUserActivity()
		if useWorker {
			_ = globalSessionMgr.RequestKeyframe()
		} else {
			broadcaster.RequestKeyframe()
		}
		_ = dc.SendText(`{"t":"keyframe_ack"}`)
		return
	}

	var inputMsg InputMessage
	if err := json.Unmarshal(data, &inputMsg); err != nil {
		return
	}
	switch inputMsg.Type {
	case "get_stream_metrics":
		response := struct {
			Type string `json:"t"`
			VideoStreamTelemetry
		}{Type: "stream_metrics", VideoStreamTelemetry: broadcaster.GetVideoStreamTelemetry()}
		if respBytes, err := json.Marshal(response); err == nil {
			_ = dc.SendText(string(respBytes))
		}
		return
	case "jitter_mode":
		if onJitterMode != nil {
			onJitterMode(inputMsg.Mode)
		}
		return
	}

	broadcaster.RecordUserActivity()
	switch inputMsg.Type {
	case "curtain":
		var opErr error
		if inputMsg.Screen != nil || inputMsg.Input != nil {
			if inputMsg.Screen != nil && inputMsg.Input != nil {
				opErr = SetCurtainState(*inputMsg.Screen, *inputMsg.Input)
			} else if inputMsg.Screen != nil {
				opErr = SetScreenCurtain(*inputMsg.Screen)
			} else if inputMsg.Input != nil {
				opErr = SetInputBlock(*inputMsg.Input)
			}
			if useWorker {
				s, i := GetCurtainState()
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
			if useWorker {
				_ = globalSessionMgr.SendCurtain(enabled)
			}
		}
		sendCurtainAck(dc, opErr)
	case "get_curtain":
		sendCurtainAck(dc, nil)
	case "logout":
		cancelCurtainFailsafe()
		ResetCurtainModeFailsafe()
	case "request_keyframe", "force-keyframe", "force_keyframe":
		if useWorker {
			_ = globalSessionMgr.RequestKeyframe()
		} else {
			broadcaster.RequestKeyframe()
		}
		_ = dc.SendText(`{"t":"keyframe_ack"}`)
	case "get_layout":
		curLang := getHostLayoutCode()
		payload, _ := json.Marshal(InputMessage{Type: "layout", Lang: curLang})
		_ = dc.SendText(string(payload))
	case "quality":
		applyQualityUpdate(inputMsg.Res, inputMsg.Width, inputMsg.Height, inputMsg.FPS, inputMsg.Preset, inputMsg.Tier)
	case "cursor":
		if inputMsg.DrawMouse != nil {
			broadcaster.SetDrawMouse(*inputMsg.DrawMouse)
		}
	case "layout":
		rawCopy := append([]byte(nil), data...)
		msgCopy := inputMsg
		go func() {
			defer func() {
				if r := recover(); r != nil {
					logToFile(fmt.Sprintf("[WebRTC] Panic in layout handler: %v", r))
				}
			}()
			if useWorker {
				_ = globalSessionMgr.SendInput(rawCopy)
			} else {
				handleInputEvent(msgCopy)
			}
			curLang := getHostLayoutCode()
			payload, _ := json.Marshal(InputMessage{Type: "layout", Lang: curLang})
			_ = dc.SendText(string(payload))
		}()
	default:
		if useWorker {
			_ = globalSessionMgr.SendInput(data)
		} else {
			handleInputEvent(inputMsg)
		}
	}
}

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

	// 4. Adaptive playout-delay controller: disabled by default (WAN-safe so NACK retransmits arrive);
	// switched to min=0/max=0 only after verified private LAN confirmation, with a 30-packet reset burst on WAN return.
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
				logToFile(fmt.Sprintf("[WebRTC] Panic in rtpAudioSender.ReadRTCP: %v", r))
			}
		}()
		for {
			if _, _, err := rtpAudioSender.ReadRTCP(); err != nil {
				return
			}
		}
	}()

	var controlDC *webrtc.DataChannel
	var controlDCMu sync.Mutex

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

			controlDCMu.Lock()
			dc := controlDC
			controlDCMu.Unlock()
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

	handleJitterMode := func(mode string) {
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

	pc.OnDataChannel(func(dc *webrtc.DataChannel) {
		switch dc.Label() {
		case "input-mouse":
			dc.OnMessage(func(msg webrtc.DataChannelMessage) {
				dispatchMouseDataChannelMessage(msg.Data)
			})
		case "control", "input":
			controlDCMu.Lock()
			controlDC = dc
			controlDCMu.Unlock()

			dc.OnOpen(func() {
				cancelCurtainFailsafe()
				curLang := getHostLayoutCode()
				data, _ := json.Marshal(InputMessage{Type: "layout", Lang: curLang})
				_ = dc.SendText(string(data))
				sendCurtainAck(dc, nil)
			})
			dc.OnClose(func() {
				controlDCMu.Lock()
				if controlDC == dc {
					controlDC = nil
				}
				controlDCMu.Unlock()
				ReleaseAllKeys()
				scheduleCurtainFailsafe()
			})
			dc.OnMessage(func(msg webrtc.DataChannelMessage) {
				dispatchControlDataChannelMessage(dc, msg.Data, cancelCurtainFailsafe, handleJitterMode)
			})
		}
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
