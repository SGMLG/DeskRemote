//go:build windows

package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"sync"
	"time"
)

// IPC Protocol opcodes between Service (Session 0) and Worker (Session 1/Winlogon).
const (
	ipcMsgAuth         byte = 0x01 // Worker -> Service: token
	ipcMsgAuthOK       byte = 0x02 // Service -> Worker: OK
	ipcMsgStartCapture byte = 0x03 // Service -> Worker: start video & audio capture
	ipcMsgStopCapture  byte = 0x04 // Service -> Worker: stop video & audio capture
	ipcMsgVideoSample    byte = 0x10 // Worker -> Service: [duration 8B] + [H.264/HEVC data]
	ipcMsgAudioSample    byte = 0x11 // Worker -> Service: [duration 8B] + [Opus data]
	ipcMsgTelemetry      byte = 0x12 // Worker -> Service: JSON VideoStreamTelemetry
	ipcMsgMonitors       byte = 0x13 // Worker -> Service: JSON []MonitorInfo
	ipcMsgInputData      byte = 0x20 // Service -> Worker: raw DataChannel message
	ipcMsgCurtain        byte = 0x21 // Service -> Worker: [1B: 1 or 0]
	ipcMsgKeyframeReq    byte = 0x22 // Service -> Worker: empty
	ipcMsgQuality        byte = 0x23 // Service -> Worker: [width 4B] + [height 4B] + [fps 4B]
	ipcMsgCursor         byte = 0x24 // Service -> Worker: [1B: 1 or 0]
	ipcMsgPreset         byte = 0x27 // Service -> Worker: [preset string]
	ipcMsgDynamicBitrate byte = 0x28 // Service -> Worker: [kbps 4B uint32]
	ipcMsgDupFrames      byte = 0x29 // Service -> Worker: [1B: 1 (CFR dup) or 0 (VFR static)]
	ipcMsgCodec          byte = 0x2A // Service -> Worker: [codec string: "h264"|"hevc"]
	ipcMsgSelectMonitor  byte = 0x2B // Service -> Worker: [monitor index 4B int32]
	ipcMsgGetMonitors    byte = 0x2C // Service -> Worker: empty (request fresh monitor list)
	ipcMsgPing         byte = 0x30 // Ping
	ipcMsgPong         byte = 0x31 // Pong
)

func writeIPC(w io.Writer, msgType byte, payload []byte) error {
	pLen := len(payload)
	if pLen <= 123 {
		var buf [128]byte
		buf[0] = msgType
		binary.BigEndian.PutUint32(buf[1:5], uint32(pLen))
		if pLen > 0 {
			copy(buf[5:], payload)
		}
		_, err := w.Write(buf[:5+pLen])
		return err
	}

	var hdr [5]byte
	hdr[0] = msgType
	binary.BigEndian.PutUint32(hdr[1:5], uint32(pLen))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	_, err := w.Write(payload)
	return err
}

// writeIPCSample streams a sample with duration header directly without intermediate heap allocations.
func writeIPCSample(w io.Writer, msgType byte, duration time.Duration, data []byte) error {
	totalLen := 8 + len(data)
	var hdr [13]byte
	hdr[0] = msgType
	binary.BigEndian.PutUint32(hdr[1:5], uint32(totalLen))
	binary.BigEndian.PutUint64(hdr[5:13], uint64(duration.Nanoseconds()))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	if len(data) > 0 {
		_, err := w.Write(data)
		return err
	}
	return nil
}

func readIPC(r io.Reader) (byte, []byte, error) {
	var hdr [5]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	msgType := hdr[0]
	length := binary.BigEndian.Uint32(hdr[1:5])
	if length > 16*1024*1024 {
		return 0, nil, fmt.Errorf("IPC frame exceeds 16MB limit: %d", length)
	}
	if length == 0 {
		return msgType, nil, nil
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, nil, err
	}
	return msgType, payload, nil
}

// runSessionWorker runs in an interactive Windows session (Session 1 or Winlogon).
// It captures screen via DXGI and audio via WASAPI, sends media over IPC to the
// master service in Session 0, and receives mouse/keyboard input and curtain commands.
func runSessionWorker(ipcAddr, token string, sessionID uint32) (err error) {
	defer func() {
		if r := recover(); r != nil {
			logToFile(fmt.Sprintf("[Worker] Паника в runSessionWorker: %v", r))
			err = fmt.Errorf("worker panic: %v", r)
		}
	}()

	logToFile(fmt.Sprintf("[Worker] Запуск интерактивного агента DeskRemote в сессии %d (IPC: %s)...", sessionID, ipcAddr))

	if procSetProcessDPIAware != nil {
		_, _, _ = procSetProcessDPIAware.Call()
	}

	setProcessAboveNormalPriority()
	timerCleanup := initSystemTimerResolution()
	defer timerCleanup()

	// Connect to master service in Session 0
	conn, err := net.DialTimeout("tcp", ipcAddr, 7*time.Second)
	if err != nil {
		logToFile(fmt.Sprintf("[Worker] Ошибка подключения к IPC мастер-сервиса: %v", err))
		return err
	}
	defer conn.Close()

	if tcpConn, ok := conn.(*net.TCPConn); ok {
		_ = tcpConn.SetKeepAlive(true)
		_ = tcpConn.SetKeepAlivePeriod(5 * time.Second)
		_ = tcpConn.SetNoDelay(true)
	}

	// 1. Authenticate with token
	if err := writeIPC(conn, ipcMsgAuth, []byte(token)); err != nil {
		logToFile(fmt.Sprintf("[Worker] Ошибка отправки токена авторизации: %v", err))
		return err
	}

	respType, _, err := readIPC(conn)
	if err != nil || respType != ipcMsgAuthOK {
		logToFile(fmt.Sprintf("[Worker] Авторизация в IPC отклонена мастером: %v (type=%d)", err, respType))
		return fmt.Errorf("IPC auth failed: %v", err)
	}
	logToFile("[Worker] Авторизация в IPC успешно пройдена")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Ensure physical input and monitors recover if worker exits
	defer ResetCurtainModeFailsafe()

	var writeMu sync.Mutex
	safeWriteIPC := func(msgType byte, payload []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return writeIPC(conn, msgType, payload)
	}
	safeWriteIPCSample := func(msgType byte, duration time.Duration, data []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return writeIPCSample(conn, msgType, duration, data)
	}

	// 2. Set up video and audio capture hooks to forward samples over IPC
	SetWorkerFrameHook(func(data []byte, duration time.Duration) {
		if err := safeWriteIPCSample(ipcMsgVideoSample, duration, data); err != nil {
			cancel()
		}
	})

	SetWorkerAudioHook(func(data []byte, duration time.Duration) {
		if err := safeWriteIPCSample(ipcMsgAudioSample, duration, data); err != nil {
			cancel()
		}
	})

	logToFile("[Worker] Хуки захвата экрана (DXGI) и звука (WASAPI) готовы к работе")

	// Heartbeat sender
	go func() {
		defer func() {
			if r := recover(); r != nil {
				logToFile(fmt.Sprintf("[Worker] Паника в heartbeat sender: %v", r))
			}
		}()
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := safeWriteIPC(ipcMsgPing, nil); err != nil {
					cancel()
					return
				}
			}
		}
	}()

	// Periodic telemetry reporter (Worker -> Service) so Session 0 serves live encoder metrics
	go func() {
		defer func() {
			if r := recover(); r != nil {
				logToFile(fmt.Sprintf("[Worker] Паника в telemetry sender: %v", r))
			}
		}()
		ticker := time.NewTicker(1 * time.Second)
		defer ticker.Stop()
		wasActive := false
		var lastMonitors []MonitorInfo
		sendMonitorsIfChanged := func(force bool) bool {
			list := RefreshMonitors()
			if !force && monitorsEqual(lastMonitors, list) {
				return true
			}
			lastMonitors = cloneMonitors(list)
			if payload, err := json.Marshal(list); err == nil {
				if err := safeWriteIPC(ipcMsgMonitors, payload); err != nil {
					return false
				}
			}
			return true
		}
		if !sendMonitorsIfChanged(true) {
			cancel()
			return
		}
		tickCount := 0
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				tickCount++
				if tickCount%5 == 0 {
					if !sendMonitorsIfChanged(false) {
						cancel()
						return
					}
				}
				metrics := broadcaster.GetVideoStreamTelemetry()
				if !metrics.Active && !wasActive {
					continue
				}
				wasActive = metrics.Active
				if payload, err := json.Marshal(metrics); err == nil {
					if err := safeWriteIPC(ipcMsgTelemetry, payload); err != nil {
						cancel()
						return
					}
				}
			}
		}
	}()

	// 3. Read loop for incoming commands from Service
	for {
		msgType, payload, err := readIPC(conn)
		if err != nil {
			logToFile(fmt.Sprintf("[Worker] Соединение с IPC мастером закрыто: %v", err))
			break
		}

		switch msgType {
		case ipcMsgPing:
			_ = safeWriteIPC(ipcMsgPong, nil)

		case ipcMsgPong:
			// Heartbeat ACK

		case ipcMsgStartCapture:
			logToFile("[Worker] Получен сигнал старта захвата экрана и аудио")
			broadcaster.StartWorkerCapture(ctx)
			audioBroadcaster.StartWorkerCapture(ctx)

		case ipcMsgStopCapture:
			logToFile("[Worker] Получен сигнал остановки захвата (нет клиентов)")
			broadcaster.Stop()
			audioBroadcaster.Stop()

		case ipcMsgQuality:
			if len(payload) >= 12 {
				w := int(binary.BigEndian.Uint32(payload[0:4]))
				h := int(binary.BigEndian.Uint32(payload[4:8]))
				fps := int(binary.BigEndian.Uint32(payload[8:12]))
				logToFile(fmt.Sprintf("[Worker] Применение параметров качества: %dx%d @ %d FPS", w, h, fps))
				broadcaster.UpdateQuality(w, h, fps)
			}

		case ipcMsgCursor:
			if len(payload) > 0 {
				draw := payload[0] == 1
				logToFile(fmt.Sprintf("[Worker] Настройка отрисовки курсора: %v", draw))
				broadcaster.SetDrawMouse(draw)
			}

		case ipcMsgPreset:
			preset := string(payload)
			logToFile(fmt.Sprintf("[Worker] Применение профиля качества кодирования: %s", preset))
			broadcaster.SetQualityPreset(preset)

		case ipcMsgDynamicBitrate:
			if len(payload) >= 4 {
				kbps := int(binary.BigEndian.Uint32(payload[0:4]))
				broadcaster.SetDynamicBitrate(kbps)
			}

		case ipcMsgDupFrames:
			if len(payload) >= 1 {
				dup := payload[0] != 0
				logToFile(fmt.Sprintf("[Worker] Переключение Static VFR / dup_frames: dup_frames=%v", dup))
				broadcaster.SetDupFrames(dup)
			}

		case ipcMsgCodec:
			codec := string(payload)
			logToFile(fmt.Sprintf("[Worker] Переключение видеокодека: %s", codec))
			broadcaster.SetCodec(codec)

		case ipcMsgSelectMonitor:
			if len(payload) >= 4 {
				idx := int(int32(binary.BigEndian.Uint32(payload[0:4])))
				mon, _, err := broadcaster.SetMonitorIndex(idx)
				if err != nil {
					logToFile(fmt.Sprintf("[Worker] Ошибка переключения монитора #%d: %v", idx, err))
				} else {
					setActiveMonitorState(mon)
					logToFile(fmt.Sprintf("[Worker] Активный монитор переключён: %s (index=%d, ddagrab=%d)", mon.Label, mon.Index, mon.DDAGrabIndex))
				}
			}

		case ipcMsgGetMonitors:
			list := RefreshMonitors()
			if enc, err := json.Marshal(list); err == nil {
				_ = safeWriteIPC(ipcMsgMonitors, enc)
			}

		case ipcMsgInputData:
			broadcaster.RecordUserActivity()
			if len(payload) > 0 && payload[0] <= 0x05 {
				if binMsg, ok := parseBinaryInput(payload); ok {
					handleInputEvent(binMsg)
					continue
				}
			}
			var inputMsg InputMessage
			if err := json.Unmarshal(payload, &inputMsg); err == nil {
				if inputMsg.Type == "curtain" {
					if inputMsg.Screen != nil || inputMsg.Input != nil {
						if inputMsg.Screen != nil && inputMsg.Input != nil {
							_ = SetCurtainState(*inputMsg.Screen, *inputMsg.Input)
						} else if inputMsg.Screen != nil {
							_ = SetScreenCurtain(*inputMsg.Screen)
						} else if inputMsg.Input != nil {
							_ = SetInputBlock(*inputMsg.Input)
						}
					} else {
						enabled := true
						if inputMsg.Enabled != nil {
							enabled = *inputMsg.Enabled
						} else if inputMsg.Curtain != nil {
							enabled = *inputMsg.Curtain
						}
						_ = SetCurtainMode(enabled)
					}
					continue
				}
				if inputMsg.Type == "request_keyframe" || inputMsg.Type == "force-keyframe" || inputMsg.Type == "force_keyframe" {
					broadcaster.RequestKeyframe()
					continue
				}
				if inputMsg.Type == "logout" {
					ResetCurtainModeFailsafe()
					continue
				}
				handleInputEvent(inputMsg)
			}

		case ipcMsgCurtain:
			if len(payload) >= 2 {
				screen := payload[0] == 1
				input := payload[1] == 1
				_ = SetCurtainState(screen, input)
			} else if len(payload) > 0 {
				enabled := payload[0] == 1
				_ = SetCurtainMode(enabled)
			}

		case ipcMsgKeyframeReq:
			broadcaster.RequestKeyframe()
		}
	}

	logToFile("[Worker] Интерактивный агент завершил работу")
	return nil
}
