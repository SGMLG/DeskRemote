package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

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

func formatKeyframeStatusPayloadWithMode(delivered bool, mode string) string {
	switch mode {
	case "native_idr":
		return `{"t":"keyframe_status","delivered":true,"mode":"native_idr"}`
	case "cached_idr":
		return `{"t":"keyframe_status","delivered":true,"mode":"cached_idr"}`
	case "queued_worker":
		return `{"t":"keyframe_status","delivered":false,"mode":"queued_worker"}`
	case "queued_next_gop":
		return `{"t":"keyframe_status","delivered":false,"mode":"queued_next_gop"}`
	}
	if delivered {
		return `{"t":"keyframe_status","delivered":true,"mode":"cached_idr"}`
	}
	return `{"t":"keyframe_status","delivered":false,"mode":"queued_next_gop"}`
}

func formatKeyframeStatusPayload(delivered bool) string {
	if delivered {
		return formatKeyframeStatusPayloadWithMode(true, "cached_idr")
	}
	return formatKeyframeStatusPayloadWithMode(false, "queued_next_gop")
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

func dispatchControlDataChannelMessage(dc *webrtc.DataChannel, data []byte, cancelCurtainFailsafe func(), onJitterMode func(string), onDecoderMode func(string)) {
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
		delivered := false
		mode := "queued_next_gop"
		if useWorker {
			_ = globalSessionMgr.RequestKeyframe()
			mode = "queued_worker"
		} else {
			delivered, mode = broadcaster.RequestKeyframeWithMode()
		}
		_ = dc.SendText(formatKeyframeStatusPayloadWithMode(delivered, mode))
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
	case "decoder_mode":
		if onDecoderMode != nil {
			onDecoderMode(inputMsg.Mode)
		}
		return
	case "get_monitors":
		if useWorker {
			_ = globalSessionMgr.RequestMonitors()
		}
		list := RefreshMonitors()
		mon, _, fellBack := resolveMonitorInList(list, broadcaster.GetMonitorIndex())
		if fellBack {
			broadcaster.setMonitorIndexQuiet(mon)
		}
		payload, _ := json.Marshal(map[string]interface{}{
			"t":              "monitors",
			"monitors":       list,
			"active_monitor": mon.Index,
		})
		_ = dc.SendText(string(payload))
		return
	case "select_monitor":
		if inputMsg.Monitor != nil {
			mon, list, err := broadcaster.SetMonitorIndex(*inputMsg.Monitor)
			if err != nil {
				payload, _ := json.Marshal(map[string]interface{}{
					"t":     "monitor_error",
					"error": err.Error(),
				})
				_ = dc.SendText(string(payload))
				return
			}
			payload, _ := json.Marshal(map[string]interface{}{
				"t":              "monitors",
				"monitors":       list,
				"active_monitor": mon.Index,
			})
			_ = dc.SendText(string(payload))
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
		delivered := false
		mode := "queued_next_gop"
		if useWorker {
			_ = globalSessionMgr.RequestKeyframe()
			mode = "queued_worker"
		} else {
			delivered, mode = broadcaster.RequestKeyframeWithMode()
		}
		_ = dc.SendText(formatKeyframeStatusPayloadWithMode(delivered, mode))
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
	case "static_vfr":
		if inputMsg.StaticVFR != nil {
			enabled := *inputMsg.StaticVFR
			broadcaster.SetAdaptiveFPS(enabled)
			globalCfgMu.Lock()
			if globalCfg.PIN != "" {
				v := enabled
				globalCfg.StaticVFR = &v
				updated := globalCfg
				globalCfgMu.Unlock()
				_ = saveConfig(updated)
			} else {
				globalCfgMu.Unlock()
			}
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

const peerDisconnectGraceWindow = 2 * time.Second

type peerSession struct {
	gen                  uint64
	pc                   *webrtc.PeerConnection
	videoTrack           SampleWriterTrack
	audioTrack           *webrtc.TrackLocalStaticSample
	rtpVideoSender       *webrtc.RTPSender
	playoutDelayCtrl     *PlayoutDelayController
	webCodecsActive      atomic.Bool
	mu                   sync.Mutex
	tracksRegistered     bool
	closed               bool
	disconnectGraceTimer *time.Timer
	controlDC            *webrtc.DataChannel
}

func (s *peerSession) SetDecoderMode(mode string) {
	if s == nil {
		return
	}
	s.webCodecsActive.Store(strings.EqualFold(strings.TrimSpace(mode), "webcodecs"))
}

func (s *peerSession) IsWebCodecsActive() bool {
	if s == nil {
		return false
	}
	return s.webCodecsActive.Load()
}

func (s *peerSession) registerTracks() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	if s.disconnectGraceTimer != nil {
		s.disconnectGraceTimer.Stop()
		s.disconnectGraceTimer = nil
	}
	if !s.tracksRegistered && s.videoTrack != nil && s.audioTrack != nil {
		broadcaster.RegisterTrack(s.videoTrack)
		audioBroadcaster.RegisterTrack(s.audioTrack)
		s.tracksRegistered = true
	}
}

func (s *peerSession) unregisterTracks() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.disconnectGraceTimer != nil {
		s.disconnectGraceTimer.Stop()
		s.disconnectGraceTimer = nil
	}
	if s.tracksRegistered {
		if s.videoTrack != nil {
			broadcaster.UnregisterTrack(s.videoTrack)
		}
		if s.audioTrack != nil {
			audioBroadcaster.UnregisterTrack(s.audioTrack)
		}
		s.tracksRegistered = false
	}
}

func (s *peerSession) scheduleDisconnectGrace(d time.Duration, onExpire func()) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	if s.disconnectGraceTimer != nil {
		s.disconnectGraceTimer.Stop()
	}
	s.disconnectGraceTimer = time.AfterFunc(d, func() {
		s.unregisterTracks()
		if onExpire != nil {
			onExpire()
		}
	})
}

func (s *peerSession) setControlDC(dc *webrtc.DataChannel) {
	if s == nil {
		return
	}
	s.mu.Lock()
	if !s.closed {
		s.controlDC = dc
	}
	s.mu.Unlock()
}

func (s *peerSession) clearControlDC(dc *webrtc.DataChannel) {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.controlDC == dc {
		s.controlDC = nil
	}
	s.mu.Unlock()
}

func (s *peerSession) getControlDC() *webrtc.DataChannel {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.controlDC
}

func (s *peerSession) close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.closed = true
	s.controlDC = nil
	pc := s.pc
	s.mu.Unlock()
	s.unregisterTracks()
	if pc != nil {
		_ = pc.Close()
	}
}
