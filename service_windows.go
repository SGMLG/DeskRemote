package main

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/pion/webrtc/v4/pkg/media"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

const (
	serviceName        = "DeskRemoteService"
	serviceDisplayName = "DeskRemote Service"
	serviceDesc        = "Высокопроизводительный сервер удаленного доступа DeskRemote с поддержкой экрана блокировки и UAC"
)

type deskRemoteService struct {
	cfg Config
}

func (s *deskRemoteService) Execute(args []string, r <-chan svc.ChangeRequest, changes chan<- svc.Status) (ssec bool, errno uint32) {
	const cmdsAccepted = svc.AcceptStop | svc.AcceptShutdown | svc.Accepted(windows.SERVICE_ACCEPT_SESSIONCHANGE)
	changes <- svc.Status{State: svc.StartPending}

	logToFile("[Service] Служба Windows DeskRemoteService запущена диспетчером SCM")
	enableProcessPrivileges()

	// Start DeskRemote background workers
	ctx, cancel := startBackgroundServiceCore(s.cfg)
	defer cancel()

	changes <- svc.Status{State: svc.Running, Accepts: cmdsAccepted}
	logToFile("[Service] Служба DeskRemoteService перешла в состояние RUNNING")

	for {
		select {
		case c := <-r:
			switch c.Cmd {
			case svc.Interrogate:
				changes <- c.CurrentStatus
			case svc.Stop, svc.Shutdown:
				logToFile(fmt.Sprintf("[Service] Получен сигнал остановки службы (%v)", c.Cmd))
				changes <- svc.Status{State: svc.StopPending}
				done := make(chan struct{})
				go func() {
					cancel()
					close(done)
				}()
				select {
				case <-done:
					logToFile("[Service] Все компоненты службы корректно завершены")
				case <-time.After(3 * time.Second):
					logToFile("[Service] Превышен таймаут остановки (3с), форсированный переход в STOPPED")
				}
				changes <- svc.Status{State: svc.Stopped}
				logToFile("[Service] Служба DeskRemoteService успешно остановлена")
				return false, 0
			case svc.Cmd(windows.SERVICE_CONTROL_SESSIONCHANGE):
				if globalSessionMgr != nil {
					globalSessionMgr.OnSessionEvent(c.EventType, c.EventData)
				}
				changes <- c.CurrentStatus
			default:
				logToFile(fmt.Sprintf("[Service] Неожиданный управляющий запрос SCM: %d", c.Cmd))
			}
		case <-ctx.Done():
			changes <- svc.Status{State: svc.Stopped}
			return false, 0
		}
	}
}

// runDeskRemoteAsService is invoked when launched by the Windows Service Control Manager.
func runDeskRemoteAsService(cfg Config) {
	logToFile("[Service] Вход в режим службы Windows (Session 0 / SCM)...")
	enableProcessPrivileges()
	err := svc.Run(serviceName, &deskRemoteService{cfg: cfg})
	if err != nil {
		logToFile(fmt.Sprintf("[Service] Ошибка исполнения службы: %v", err))
	}
}

// InstallDeskRemoteService registers the Windows Service in SCM with auto-start.
func InstallDeskRemoteService() error {
	exePath, err := os.Executable()
	if err != nil {
		return fmt.Errorf("ошибка определения пути к exe: %w", err)
	}
	exePath, err = filepath.Abs(exePath)
	if err != nil {
		return err
	}

	m, err := mgr.Connect()
	if err != nil {
		return fmt.Errorf("не удалось подключиться к диспетчеру служб Windows (SCM): %w (требуются права администратора)", err)
	}
	defer m.Disconnect()

	s, err := m.OpenService(serviceName)
	if err == nil {
		s.Close()
		return fmt.Errorf("служба %s уже установлена в системе", serviceName)
	}

	cfg := mgr.Config{
		ServiceType:  windows.SERVICE_WIN32_OWN_PROCESS,
		StartType:    mgr.StartAutomatic,
		ErrorControl: mgr.ErrorNormal,
		DisplayName:  serviceDisplayName,
		Description:  serviceDesc,
	}

	s, err = m.CreateService(serviceName, exePath, cfg)
	if err != nil {
		return fmt.Errorf("ошибка создания службы: %w", err)
	}
	defer s.Close()

	// Configure recovery action: restart service on failure
	recovery := []mgr.RecoveryAction{
		{Type: mgr.ServiceRestart, Delay: 5 * time.Second},
		{Type: mgr.ServiceRestart, Delay: 10 * time.Second},
		{Type: mgr.NoAction, Delay: 0},
	}
	_ = s.SetRecoveryActions(recovery, 86400)

	// Configure required service privileges in SCM so the service process receives SeAssignPrimaryTokenPrivilege
	cmd := exec.Command("sc.exe", "privs", serviceName, "SeTcbPrivilege/SeAssignPrimaryTokenPrivilege/SeIncreaseQuotaPrivilege/SeDebugPrivilege/SeShutdownPrivilege")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	_ = cmd.Run()

	logToFile(fmt.Sprintf("[Service] Служба %s успешно установлена с автозапуском", serviceName))
	return nil
}

// UninstallDeskRemoteService stops and removes the service from SCM.
func UninstallDeskRemoteService() error {
	m, err := mgr.Connect()
	if err != nil {
		return fmt.Errorf("не удалось подключиться к SCM: %w", err)
	}
	defer m.Disconnect()

	s, err := m.OpenService(serviceName)
	if err != nil {
		return fmt.Errorf("служба %s не найдена: %w", serviceName, err)
	}
	defer s.Close()

	// Stop if running
	_, _ = s.Control(svc.Stop)

	err = s.Delete()
	if err != nil {
		return fmt.Errorf("ошибка удаления службы: %w", err)
	}

	logToFile(fmt.Sprintf("[Service] Служба %s успешно удалена из системы", serviceName))
	return nil
}

// StartDeskRemoteService starts the registered Windows Service.
func StartDeskRemoteService() error {
	m, err := mgr.Connect()
	if err != nil {
		return fmt.Errorf("не удалось подключиться к SCM: %w", err)
	}
	defer m.Disconnect()

	s, err := m.OpenService(serviceName)
	if err != nil {
		return fmt.Errorf("служба %s не найдена: %w", serviceName, err)
	}
	defer s.Close()

	err = s.Start()
	if err != nil {
		return fmt.Errorf("ошибка запуска службы: %w", err)
	}

	logToFile(fmt.Sprintf("[Service] Служба %s успешно запущена", serviceName))
	return nil
}

// StopDeskRemoteService stops the running Windows Service.
func StopDeskRemoteService() error {
	m, err := mgr.Connect()
	if err != nil {
		return fmt.Errorf("не удалось подключиться к SCM: %w", err)
	}
	defer m.Disconnect()

	s, err := m.OpenService(serviceName)
	if err != nil {
		return fmt.Errorf("служба %s не найдена: %w", serviceName, err)
	}
	defer s.Close()

	status, err := s.Control(svc.Stop)
	if err != nil {
		return fmt.Errorf("ошибка остановки службы: %w", err)
	}

	logToFile(fmt.Sprintf("[Service] Отправлен запрос остановки службы (состояние: %d)", status.State))
	return nil
}

// GetDeskRemoteServiceStatus returns the current status string of the Windows Service.
func GetDeskRemoteServiceStatus() (string, error) {
	m, err := mgr.Connect()
	if err != nil {
		return "SCM_ERROR", fmt.Errorf("не удалось подключиться к SCM: %w", err)
	}
	defer m.Disconnect()

	s, err := m.OpenService(serviceName)
	if err != nil {
		return "NOT_INSTALLED", nil
	}
	defer s.Close()

	status, err := s.Query()
	if err != nil {
		return "QUERY_ERROR", err
	}

	switch status.State {
	case svc.Running:
		return "RUNNING", nil
	case svc.Stopped:
		return "STOPPED", nil
	case svc.StartPending:
		return "START_PENDING", nil
	case svc.StopPending:
		return "STOP_PENDING", nil
	default:
		return fmt.Sprintf("STATE_%d", status.State), nil
	}
}

// HandleServiceCommand executes a CLI command related to Windows Service management.
func HandleServiceCommand(action string) (handled bool, err error) {
	switch action {
	case "install":
		err = InstallDeskRemoteService()
		if err != nil {
			fmt.Printf("Ошибка установки службы: %v\n", err)
		} else {
			fmt.Printf("Служба %s успешно установлена с автоматическим запуском!\n", serviceName)
		}
		return true, err
	case "uninstall":
		err = UninstallDeskRemoteService()
		if err != nil {
			fmt.Printf("Ошибка удаления службы: %v\n", err)
		} else {
			fmt.Printf("Служба %s успешно удалена!\n", serviceName)
		}
		return true, err
	case "start":
		err = StartDeskRemoteService()
		if err != nil {
			fmt.Printf("Ошибка запуска службы: %v\n", err)
		} else {
			fmt.Printf("Служба %s успешно запущена!\n", serviceName)
		}
		return true, err
	case "stop":
		err = StopDeskRemoteService()
		if err != nil {
			fmt.Printf("Ошибка остановки службы: %v\n", err)
		} else {
			fmt.Printf("Служба %s успешно остановлена!\n", serviceName)
		}
		return true, err
	case "status":
		status, err := GetDeskRemoteServiceStatus()
		if err != nil {
			fmt.Printf("Ошибка опроса службы: %v\n", err)
		} else {
			fmt.Printf("Статус службы %s: %s\n", serviceName, status)
		}
		return true, err
	default:
		return false, nil
	}
}

// Global session manager pointer when running under Windows Service.
var globalSessionMgr *SessionManager

// SessionManager manages interactive worker processes across Windows sessions (Session 0 -> Session 1/Winlogon).
type SessionManager struct {
	listener       net.Listener
	addr           string
	token          string
	activeSession  uint32
	sessionEventCh chan uint32
	ctx            context.Context
	cancel         context.CancelFunc

	mu         sync.Mutex
	writeMu    sync.Mutex
	conn       net.Conn
	cmdProcess *os.Process
	spawnTime  time.Time
	connected  bool
	capturing  bool
}

// NewSessionManager creates a new SessionManager with a local loopback TCP listener and random token.
func NewSessionManager() (*SessionManager, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("ошибка создания IPC listener: %w", err)
	}

	tokBytes := make([]byte, 16)
	if _, err := rand.Read(tokBytes); err != nil {
		_ = l.Close()
		return nil, fmt.Errorf("ошибка генерации токена IPC: %w", err)
	}
	token := hex.EncodeToString(tokBytes)

	return &SessionManager{
		listener:       l,
		addr:           l.Addr().String(),
		token:          token,
		sessionEventCh: make(chan uint32, 16),
	}, nil
}

// Start begins the supervision and accept loops.
func (sm *SessionManager) Start(ctx context.Context) {
	sm.ctx, sm.cancel = context.WithCancel(ctx)
	logToFile(fmt.Sprintf("[SessionMgr] Запуск диспетчера интерактивных сессий (IPC: %s)...", sm.addr))
	go sm.acceptLoop()
	go sm.superviseLoop()
}

// Stop terminates worker processes and closes the IPC listener.
func (sm *SessionManager) Stop() {
	if sm == nil {
		return
	}
	if sm.cancel != nil {
		sm.cancel()
	}
	if sm.listener != nil {
		_ = sm.listener.Close()
	}
	sm.mu.Lock()
	if sm.conn != nil {
		_ = sm.conn.Close()
		sm.conn = nil
	}
	if sm.cmdProcess != nil {
		_ = sm.cmdProcess.Kill()
		sm.cmdProcess = nil
	}
	sm.connected = false
	sm.mu.Unlock()
	logToFile("[SessionMgr] Диспетчер сессий остановлен")
}

// IsConnected returns whether an interactive worker is currently connected over IPC.
func (sm *SessionManager) IsConnected() bool {
	if sm == nil {
		return false
	}
	sm.mu.Lock()
	defer sm.mu.Unlock()
	return sm.connected
}

func (sm *SessionManager) safeWrite(msgType byte, payload []byte) error {
	sm.writeMu.Lock()
	defer sm.writeMu.Unlock()

	sm.mu.Lock()
	conn := sm.conn
	connected := sm.connected
	sm.mu.Unlock()

	if !connected || conn == nil {
		return fmt.Errorf("рабочий агент не подключен")
	}

	_ = conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
	return writeIPC(conn, msgType, payload)
}

// StartCapture commands the worker to start screen and audio capture.
func (sm *SessionManager) StartCapture() error {
	if sm == nil {
		return nil
	}
	sm.mu.Lock()
	sm.capturing = true
	sm.mu.Unlock()
	return sm.safeWrite(ipcMsgStartCapture, nil)
}

// StopCapture commands the worker to stop capture when no clients are viewing.
func (sm *SessionManager) StopCapture() error {
	if sm == nil {
		return nil
	}
	sm.mu.Lock()
	sm.capturing = false
	sm.mu.Unlock()
	return sm.safeWrite(ipcMsgStopCapture, nil)
}

// RequestKeyframe forwards a keyframe request to the worker over IPC (under FFmpeg this queues
// parameter-set injection for the next GOP IDR rather than guaranteeing an immediate IDR frame).
func (sm *SessionManager) RequestKeyframe() error {
	if sm == nil {
		return nil
	}
	return sm.safeWrite(ipcMsgKeyframeReq, nil)
}

// ForceKeyframe forwards a keyframe request to the worker without restarting the pipeline.
func (sm *SessionManager) ForceKeyframe() error {
	return sm.RequestKeyframe()
}

// SendInput forwards DataChannel mouse/keyboard input to the worker.
func (sm *SessionManager) SendInput(data []byte) error {
	if sm == nil {
		return nil
	}
	return sm.safeWrite(ipcMsgInputData, data)
}

// SendCurtain controls Curtain Mode / Eco-Sleep on the worker.
func (sm *SessionManager) SendCurtain(enabled bool) error {
	if sm == nil {
		return nil
	}
	var val byte
	if enabled {
		val = 1
	}
	return sm.safeWrite(ipcMsgCurtain, []byte{val})
}

// SendCurtainState controls screen curtain and input block independently on the worker.
func (sm *SessionManager) SendCurtainState(screen, input bool) error {
	if sm == nil {
		return nil
	}
	var sVal, iVal byte
	if screen {
		sVal = 1
	}
	if input {
		iVal = 1
	}
	return sm.safeWrite(ipcMsgCurtain, []byte{sVal, iVal})
}

// SendQuality sends new resolution and target FPS to the worker.
func (sm *SessionManager) SendQuality(width, height, fps int) error {
	if sm == nil {
		return nil
	}
	var buf [12]byte
	binary.BigEndian.PutUint32(buf[0:4], uint32(width))
	binary.BigEndian.PutUint32(buf[4:8], uint32(height))
	binary.BigEndian.PutUint32(buf[8:12], uint32(fps))
	return sm.safeWrite(ipcMsgQuality, buf[:])
}

// SendCursor configures server-side mouse cursor rendering on the worker.
func (sm *SessionManager) SendCursor(drawMouse bool) error {
	if sm == nil {
		return nil
	}
	var val byte
	if drawMouse {
		val = 1
	}
	return sm.safeWrite(ipcMsgCursor, []byte{val})
}

// SendPreset transmits the active quality preset to the worker process.
func (sm *SessionManager) SendPreset(preset string) error {
	if sm == nil {
		return nil
	}
	return sm.safeWrite(ipcMsgPreset, []byte(preset))
}

// SendDynamicBitrate transmits a raw GCC bandwidth estimate (kbps) to the worker process.
func (sm *SessionManager) SendDynamicBitrate(kbps int) error {
	if sm == nil || kbps <= 0 {
		return nil
	}
	var buf [4]byte
	binary.BigEndian.PutUint32(buf[0:4], uint32(kbps))
	return sm.safeWrite(ipcMsgDynamicBitrate, buf[:])
}

// SendDupFrames synchronizes the DXGI dup_frames flag (false = Static VFR, true = constant frame duplication).
func (sm *SessionManager) SendDupFrames(dup bool) error {
	if sm == nil {
		return nil
	}
	var val byte
	if dup {
		val = 1
	}
	return sm.safeWrite(ipcMsgDupFrames, []byte{val})
}

// SendCodec transmits the selected video codec ("h264" or "hevc") to the worker process.
func (sm *SessionManager) SendCodec(codec string) error {
	if sm == nil || codec == "" {
		return nil
	}
	return sm.safeWrite(ipcMsgCodec, []byte(codec))
}

// SendMonitor transmits the active 0-based monitor index to the interactive desktop worker.
func (sm *SessionManager) SendMonitor(index int) error {
	if sm == nil || index < 0 {
		return nil
	}
	var buf [4]byte
	binary.BigEndian.PutUint32(buf[0:4], uint32(int32(index)))
	return sm.safeWrite(ipcMsgSelectMonitor, buf[:])
}

// RequestMonitors asks the interactive desktop worker to push a refreshed display list.
func (sm *SessionManager) RequestMonitors() error {
	if sm == nil {
		return nil
	}
	return sm.safeWrite(ipcMsgGetMonitors, nil)
}

// OnSessionEvent is invoked by the service Execute handler on Windows session change events.
func (sm *SessionManager) OnSessionEvent(eventType uint32, _ uintptr) {
	if sm == nil {
		return
	}
	select {
	case sm.sessionEventCh <- eventType:
	default:
	}
}

func (sm *SessionManager) acceptLoop() {
	for {
		conn, err := sm.listener.Accept()
		if err != nil {
			select {
			case <-sm.ctx.Done():
				return
			default:
				time.Sleep(100 * time.Millisecond)
				continue
			}
		}
		go sm.handleWorkerConn(conn)
	}
}

func (sm *SessionManager) handleWorkerConn(conn net.Conn) {
	defer conn.Close()

	// 1. Handshake with 5-second deadline
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	msgType, payload, err := readIPC(conn)
	if err != nil || msgType != ipcMsgAuth || string(payload) != sm.token {
		logToFile(fmt.Sprintf("[SessionMgr] Отклонено неавторизованное подключение worker: %v (msgType=%d)", err, msgType))
		return
	}

	// 2. Auth OK
	if err := writeIPC(conn, ipcMsgAuthOK, nil); err != nil {
		return
	}
	_ = conn.SetReadDeadline(time.Time{})

	sm.mu.Lock()
	if sm.conn != nil {
		_ = sm.conn.Close()
	}
	sm.conn = conn
	sm.connected = true
	shouldCapture := sm.capturing || broadcaster.GetActiveClientsCount() > 0
	sm.mu.Unlock()

	logToFile("[SessionMgr] Рабочий агент успешно подключен и авторизован по IPC")

	// If WebRTC clients are active, start capture immediately
	if shouldCapture {
		_ = sm.safeWrite(ipcMsgStartCapture, nil)
		cfg := broadcaster.GetConfig()
		_ = sm.SendQuality(cfg.Width, cfg.Height, cfg.FPS)
		_ = sm.SendCursor(broadcaster.IsDrawMouse())
		_ = sm.SendDupFrames(broadcaster.IsDupFrames())
		_ = sm.SendMonitor(broadcaster.GetMonitorIndex())
		preset := broadcaster.GetQualityPreset()
		if preset != "" {
			_ = sm.SendPreset(preset)
		}
		if codec := broadcaster.GetCodec(); codec != "" {
			_ = sm.SendCodec(codec)
		}
		if dynKbps := broadcaster.GetDynamicBitrate(); dynKbps > 0 {
			_ = sm.SendDynamicBitrate(dynKbps)
		}
	}

	// 3. Media and telemetry stream processing loop
	for {
		msgType, payload, err := readIPC(conn)
		if err != nil {
			logToFile(fmt.Sprintf("[SessionMgr] Связь с рабочим агентом потеряна: %v", err))
			break
		}

		switch msgType {
		case ipcMsgVideoSample:
			if len(payload) >= 8 {
				durNano := binary.BigEndian.Uint64(payload[0:8])
				data := payload[8:]
				broadcaster.BroadcastExternalSample(media.Sample{
					Data:     data,
					Duration: time.Duration(durNano),
				})
			}
		case ipcMsgAudioSample:
			if len(payload) >= 8 {
				durNano := binary.BigEndian.Uint64(payload[0:8])
				data := payload[8:]
				audioBroadcaster.BroadcastExternalSample(media.Sample{
					Data:     data,
					Duration: time.Duration(durNano),
				})
			}
		case ipcMsgTelemetry:
			var metrics VideoStreamTelemetry
			if err := json.Unmarshal(payload, &metrics); err == nil {
				broadcaster.SetExternalTelemetry(metrics)
			}
		case ipcMsgMonitors:
			var list []MonitorInfo
			if err := json.Unmarshal(payload, &list); err == nil && len(list) > 0 {
				SetExternalMonitors(list)
				mon, _, fellBack := resolveMonitorInList(list, broadcaster.GetMonitorIndex())
				if fellBack {
					broadcaster.setMonitorIndexQuiet(mon)
					_ = sm.SendMonitor(mon.Index)
				}
				broadcaster.notifyMonitors(list, mon.Index)
			}
		case ipcMsgPing:
			_ = sm.safeWrite(ipcMsgPong, nil)
		case ipcMsgPong:
			// Heartbeat ACK
		}
	}

	clearedActive := false
	sm.mu.Lock()
	if sm.conn == conn {
		sm.conn = nil
		sm.connected = false
		clearedActive = true
	}
	sm.mu.Unlock()
	if clearedActive {
		ClearExternalMonitors()
		broadcaster.SetExternalTelemetry(VideoStreamTelemetry{Active: false})
	}
}

func (sm *SessionManager) superviseLoop() {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-sm.ctx.Done():
			return
		case ev := <-sm.sessionEventCh:
			logToFile(fmt.Sprintf("[SessionMgr] Обработка события сессии Windows (%d)...", ev))
			sm.checkAndSpawnWorker()
		case <-ticker.C:
			sm.checkAndSpawnWorker()
		}
	}
}

func (sm *SessionManager) checkAndSpawnWorker() {
	activeSession := windows.WTSGetActiveConsoleSessionId()
	if activeSession == 0xFFFFFFFF {
		// No active console session
		return
	}

	sm.mu.Lock()
	defer sm.mu.Unlock()

	// If session changed, terminate old process
	if sm.activeSession != 0 && sm.activeSession != activeSession {
		logToFile(fmt.Sprintf("[SessionMgr] Активная сессия сменилась с %d на %d", sm.activeSession, activeSession))
		if sm.cmdProcess != nil {
			_ = sm.cmdProcess.Kill()
			sm.cmdProcess = nil
		}
		if sm.conn != nil {
			_ = sm.conn.Close()
			sm.conn = nil
		}
		sm.connected = false
	}
	sm.activeSession = activeSession

	if sm.cmdProcess != nil {
		if sm.connected {
			return
		}
		if time.Since(sm.spawnTime) < 10*time.Second {
			return
		}
		logToFile("[SessionMgr] Рабочий агент не подключился за 10 секунд. Перезапуск...")
		_ = sm.cmdProcess.Kill()
		sm.cmdProcess = nil
	}

	proc, err := spawnWorkerProcess(sm.addr, sm.token, activeSession)
	if err != nil {
		logToFile(fmt.Sprintf("[SessionMgr] Ошибка запуска рабочего агента (сессия %d): %v", activeSession, err))
		return
	}
	_ = assignProcessToJob(proc)
	sm.cmdProcess = proc
	sm.spawnTime = time.Now()

	go func(p *os.Process) {
		_, _ = p.Wait()
		sm.mu.Lock()
		if sm.cmdProcess == p {
			sm.cmdProcess = nil
			sm.connected = false
		}
		sm.mu.Unlock()
	}(proc)
}

// enableProcessPrivileges enables essential Windows privileges (SeTcbPrivilege, SeDebugPrivilege, etc.)
// for the service process, allowing it to acquire interactive session tokens and spawn workers.
func enableProcessPrivileges() {
	privs := []string{
		"SeTcbPrivilege",
		"SeDebugPrivilege",
		"SeAssignPrimaryTokenPrivilege",
		"SeIncreaseQuotaPrivilege",
	}
	hProc, err := windows.GetCurrentProcess()
	if err != nil {
		logToFile(fmt.Sprintf("[Service] Ошибка GetCurrentProcess: %v", err))
		return
	}
	var hToken windows.Token
	err = windows.OpenProcessToken(hProc, windows.TOKEN_ADJUST_PRIVILEGES|windows.TOKEN_QUERY, &hToken)
	if err != nil {
		logToFile(fmt.Sprintf("[Service] Ошибка OpenProcessToken: %v", err))
		return
	}
	defer hToken.Close()

	for _, p := range privs {
		pUTF, _ := windows.UTF16PtrFromString(p)
		var luid windows.LUID
		if err := windows.LookupPrivilegeValue(nil, pUTF, &luid); err == nil {
			var tp windows.Tokenprivileges
			tp.PrivilegeCount = 1
			tp.Privileges[0].Luid = luid
			tp.Privileges[0].Attributes = windows.SE_PRIVILEGE_ENABLED
			err = windows.AdjustTokenPrivileges(hToken, false, &tp, uint32(unsafe.Sizeof(tp)), nil, nil)
			if err != nil {
				logToFile(fmt.Sprintf("[Service] Не удалось включить привилегию %s: %v", p, err))
			}
		}
	}
}

func findWinlogonToken(sessionID uint32) (windows.Token, error) {
	hSnap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return 0, fmt.Errorf("CreateToolhelp32Snapshot: %w", err)
	}
	defer windows.CloseHandle(hSnap)

	var pe windows.ProcessEntry32
	pe.Size = uint32(unsafe.Sizeof(pe))
	err = windows.Process32First(hSnap, &pe)
	for err == nil {
		exeName := windows.UTF16ToString(pe.ExeFile[:])
		if strings.EqualFold(exeName, "winlogon.exe") {
			var procSession uint32
			if err := windows.ProcessIdToSessionId(pe.ProcessID, &procSession); err == nil && procSession == sessionID {
				hProc, err := windows.OpenProcess(windows.PROCESS_QUERY_INFORMATION, false, pe.ProcessID)
				if err != nil {
					hProc, err = windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pe.ProcessID)
				}
				if err == nil {
					var hToken windows.Token
					err = windows.OpenProcessToken(hProc, windows.TOKEN_DUPLICATE|windows.TOKEN_ASSIGN_PRIMARY|windows.TOKEN_QUERY, &hToken)
					if err != nil {
						err = windows.OpenProcessToken(hProc, windows.TOKEN_DUPLICATE|windows.TOKEN_QUERY, &hToken)
					}
					windows.CloseHandle(hProc)
					if err == nil {
						return hToken, nil
					}
				}
			}
		}
		err = windows.Process32Next(hSnap, &pe)
	}
	return 0, fmt.Errorf("winlogon.exe не найден в сессии %d", sessionID)
}

func createSystemSessionToken(sessionID uint32) (windows.Token, error) {
	hProc, err := windows.GetCurrentProcess()
	if err != nil {
		return 0, err
	}
	var hToken windows.Token
	err = windows.OpenProcessToken(hProc, windows.TOKEN_DUPLICATE|windows.TOKEN_QUERY|windows.TOKEN_ADJUST_DEFAULT, &hToken)
	if err != nil {
		return 0, err
	}
	defer hToken.Close()

	var dupToken windows.Token
	err = windows.DuplicateTokenEx(
		hToken,
		windows.TOKEN_ALL_ACCESS,
		nil,
		windows.SecurityImpersonation,
		windows.TokenPrimary,
		&dupToken,
	)
	if err != nil {
		return 0, fmt.Errorf("DuplicateTokenEx: %w", err)
	}

	err = windows.SetTokenInformation(dupToken, windows.TokenSessionId, (*byte)(unsafe.Pointer(&sessionID)), 4)
	if err != nil {
		dupToken.Close()
		return 0, fmt.Errorf("SetTokenInformation(TokenSessionId=%d): %w", sessionID, err)
	}
	return dupToken, nil
}

func getSessionPrimaryToken(sessionID uint32) (windows.Token, string, error) {
	// 1. Try WTSQueryUserToken (interactive logged-in user token)
	var userTok windows.Token
	if err := windows.WTSQueryUserToken(sessionID, &userTok); err == nil {
		var dupToken windows.Token
		err = windows.DuplicateTokenEx(
			userTok,
			windows.TOKEN_ALL_ACCESS,
			nil,
			windows.SecurityImpersonation,
			windows.TokenPrimary,
			&dupToken,
		)
		if err == nil {
			userTok.Close()
			return dupToken, "WTSUserToken", nil
		}
		// Direct token fallback if DuplicateTokenEx fails
		return userTok, "WTSUserTokenDirect", nil
	}

	// 2. Try findWinlogonToken (winlogon.exe token in the target session)
	if wlTok, err := findWinlogonToken(sessionID); err == nil {
		var dupToken windows.Token
		err = windows.DuplicateTokenEx(
			wlTok,
			windows.TOKEN_ALL_ACCESS,
			nil,
			windows.SecurityImpersonation,
			windows.TokenPrimary,
			&dupToken,
		)
		wlTok.Close()
		if err == nil {
			return dupToken, "WinlogonToken", nil
		}
	}

	// 3. Fallback: duplicate SYSTEM token and assign to sessionID
	if sysTok, err := createSystemSessionToken(sessionID); err == nil {
		return sysTok, "SystemSessionToken", nil
	} else {
		return 0, "", fmt.Errorf("не удалось получить токен сессии %d (system fallback: %w)", sessionID, err)
	}
}

// buildWorkerEnvBlock clones the user token's environment block and injects DESKREMOTE_IPC_TOKEN.
func buildWorkerEnvBlock(dupToken windows.Token, ipcToken string) ([]uint16, uint32, func()) {
	var rawEnv *uint16
	cleanup := func() {}
	var envSlice []uint16

	if err := windows.CreateEnvironmentBlock(&rawEnv, dupToken, false); err == nil && rawEnv != nil {
		cleanup = func() { windows.DestroyEnvironmentBlock(rawEnv) }
		rawSlice := (*[1 << 24]uint16)(unsafe.Pointer(rawEnv))
		i := 0
		for {
			u1 := rawSlice[i]
			if u1 == 0 {
				break
			}
			for {
				ch := rawSlice[i]
				envSlice = append(envSlice, ch)
				i++
				if ch == 0 {
					break
				}
			}
		}
	}

	tokenEntry, _ := windows.UTF16FromString("DESKREMOTE_IPC_TOKEN=" + ipcToken)
	envSlice = append(envSlice, tokenEntry...)
	envSlice = append(envSlice, 0)

	return envSlice, windows.CREATE_UNICODE_ENVIRONMENT, cleanup
}

func spawnWorkerProcess(ipcAddr, token string, sessionID uint32) (*os.Process, error) {
	enableProcessPrivileges()

	dupToken, source, err := getSessionPrimaryToken(sessionID)
	if err != nil {
		return nil, fmt.Errorf("ошибка получения токена сессии %d: %w", sessionID, err)
	}
	defer dupToken.Close()

	exePath, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("ошибка os.Executable: %w", err)
	}
	exePath, err = filepath.Abs(exePath)
	if err != nil {
		return nil, err
	}

	// Security (HIGH-01): Pass token via secure environment variable rather than command-line arguments
	cmdLine := fmt.Sprintf(`"%s" -worker -ipc %s -session-id %d -capture-engine %s`, exePath, ipcAddr, sessionID, broadcaster.GetCaptureEngine())
	cmdLineUTF16, err := windows.UTF16PtrFromString(cmdLine)
	if err != nil {
		return nil, err
	}

	cwd := filepath.Dir(exePath)
	cwdUTF16, _ := windows.UTF16PtrFromString(cwd)

	customEnv, envFlags, envCleanup := buildWorkerEnvBlock(dupToken, token)
	defer envCleanup()
	flags := uint32(windows.CREATE_NO_WINDOW) | envFlags
	var envBlock *uint16
	if len(customEnv) > 0 {
		envBlock = &customEnv[0]
	}

	desktops := []string{`winsta0\default`, `winsta0\winlogon`, ""}
	var lastErr error
	var pi windows.ProcessInformation

	for _, desktop := range desktops {
		var si windows.StartupInfo
		si.Cb = uint32(unsafe.Sizeof(si))
		if desktop != "" {
			si.Desktop = windows.StringToUTF16Ptr(desktop)
		}

		err = windows.CreateProcessAsUser(
			dupToken,
			nil,
			cmdLineUTF16,
			nil,
			nil,
			false,
			flags,
			envBlock,
			cwdUTF16,
			&si,
			&pi,
		)
		runtime.KeepAlive(customEnv)
		if err == nil {
			windows.CloseHandle(pi.Thread)
			proc, findErr := os.FindProcess(int(pi.ProcessId))
			windows.CloseHandle(pi.Process)
			if findErr != nil {
				return nil, fmt.Errorf("ошибка FindProcess(pid=%d): %w", pi.ProcessId, findErr)
			}

			deskName := desktop
			if deskName == "" {
				deskName = "inherited"
			}
			logToFile(fmt.Sprintf("[SessionMgr] Рабочий агент запущен (PID=%d, сессия=%d, токен=%s, desktop=%s)",
				pi.ProcessId, sessionID, source, deskName))
			return proc, nil
		}
		lastErr = err
		logToFile(fmt.Sprintf("[SessionMgr] CreateProcessAsUser (%s, desktop=%s) ошибка: %v, пробуем следующий...", source, desktop, err))
	}

	return nil, fmt.Errorf("ошибка CreateProcessAsUser (%s): %w", source, lastErr)
}
