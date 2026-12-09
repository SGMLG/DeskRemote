package main

import (
	"bufio"
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf16"
	"unicode/utf8"
	"unsafe"
)

var (
	tunnelURLRegex   = regexp.MustCompile(`https://[a-zA-Z0-9-.]+\.trycloudflare\.com`)
	logChan          = make(chan string, 2048)
	logFlushChan     = make(chan chan struct{})
	logCloseChan     = make(chan chan struct{})
	logWorkerOnce    sync.Once
	logWorkerRunning uint32
)

const maxLogFileSize = 10 * 1024 * 1024 // 10 MB

func startLogWorker() {
	atomic.StoreUint32(&logWorkerRunning, 1)
	go runLogWorker()
}

func runLogWorker() {
	logPath := filepath.Join(getExecutableDir(), "deskremote.log")
	oldPath := logPath + ".old"

	// Rotate on startup if existing log is already larger than maxLogFileSize
	if fi, err := os.Stat(logPath); err == nil && fi.Size() >= maxLogFileSize {
		_ = os.Remove(oldPath)
		_ = os.Rename(logPath, oldPath)
	}

	f, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	var writer *bufio.Writer
	var currentSize int64
	if err == nil {
		writer = bufio.NewWriterSize(f, 64*1024)
		if fi, err := f.Stat(); err == nil {
			currentSize = fi.Size()
		}
	}

	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()

	dirty := false

	rotateIfNeeded := func(additional int64) {
		if f == nil || currentSize+additional < maxLogFileSize {
			return
		}
		if writer != nil {
			_ = writer.Flush()
		}
		_ = f.Sync()
		_ = f.Close()
		f = nil

		_ = os.Remove(oldPath)
		if err := os.Rename(logPath, oldPath); err != nil {
			_ = os.Truncate(logPath, 0)
		}

		newF, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
		if err == nil {
			f = newF
			writer = bufio.NewWriterSize(f, 64*1024)
			currentSize = 0
		} else {
			writer = nil
		}
	}

	writeEntry := func(entry string) {
		rotateIfNeeded(int64(len(entry)))
		if writer != nil {
			_, _ = writer.WriteString(entry)
			currentSize += int64(len(entry))
			dirty = true
		}
	}

	for {
		select {
		case entry := <-logChan:
			writeEntry(entry)
			drained := false
			for !drained {
				select {
				case nextEntry := <-logChan:
					writeEntry(nextEntry)
				default:
					drained = true
				}
			}

		case <-ticker.C:
			if dirty {
				if writer != nil {
					_ = writer.Flush()
				}
				if f != nil {
					_ = f.Sync()
				}
				dirty = false
			}

		case resp := <-logFlushChan:
			if writer != nil {
				_ = writer.Flush()
			}
			if f != nil {
				_ = f.Sync()
			}
			dirty = false
			close(resp)

		case resp := <-logCloseChan:
			drained := false
			for !drained {
				select {
				case nextEntry := <-logChan:
					writeEntry(nextEntry)
				default:
					drained = true
				}
			}
			if writer != nil {
				_ = writer.Flush()
			}
			if f != nil {
				_ = f.Sync()
				_ = f.Close()
			}
			dirty = false
			close(resp)
			return
		}
	}
}

// decodeConsoleOutput converts potential Windows OEM (CP866) or ANSI bytes to valid UTF-8 string.
func decodeConsoleOutput(b []byte) string {
	if utf8.Valid(b) {
		return string(b)
	}
	if len(b) == 0 {
		return ""
	}
	modKernel32 := syscall.NewLazyDLL("kernel32.dll")
	procMultiByteToWideChar := modKernel32.NewProc("MultiByteToWideChar")
	// CP_OEMCP = 1
	n, _, _ := procMultiByteToWideChar.Call(1, 0, uintptr(unsafe.Pointer(&b[0])), uintptr(len(b)), 0, 0)
	if n <= 0 {
		return string(b)
	}
	u16 := make([]uint16, n)
	_, _, _ = procMultiByteToWideChar.Call(1, 0, uintptr(unsafe.Pointer(&b[0])), uintptr(len(b)), uintptr(unsafe.Pointer(&u16[0])), n)
	return string(utf16.Decode(u16))
}

// logToFile writes messages to deskremote.log asynchronously with periodic flush and log rotation.
func logToFile(msg string) {
	logWorkerOnce.Do(startLogWorker)

	timestamp := time.Now().Format("2006/01/02 15:04:05")
	entry := fmt.Sprintf("[%s] %s\n", timestamp, msg)

	select {
	case logChan <- entry:
	default:
		// Ring-buffer drop protection prevents memory exhaustion and frame freezes during extreme bursts
	}
}

// flushLogs flushes buffered logs to disk synchronously.
func flushLogs() {
	if atomic.LoadUint32(&logWorkerRunning) == 0 {
		return
	}
	resp := make(chan struct{})
	select {
	case logFlushChan <- resp:
		select {
		case <-resp:
		case <-time.After(1 * time.Second):
		}
	case <-time.After(500 * time.Millisecond):
	}
}

// closeLogger flushes all remaining logs and closes the log file descriptor.
func closeLogger() {
	if !atomic.CompareAndSwapUint32(&logWorkerRunning, 1, 0) {
		return
	}
	resp := make(chan struct{})
	select {
	case logCloseChan <- resp:
		select {
		case <-resp:
		case <-time.After(2 * time.Second):
		}
	case <-time.After(500 * time.Millisecond):
	}
}

func getCloudflaredPath() string {
	if p := filepath.Join(getExecutableDir(), "cloudflared.exe"); fileExists(p) {
		if abs, err := filepath.Abs(p); err == nil {
			return abs
		}
		return p
	}
	if p := `C:\DeskRemote\cloudflared.exe`; fileExists(p) {
		return p
	}
	if path, err := exec.LookPath("cloudflared"); err == nil {
		return path
	}
	return "cloudflared"
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// checkDependencies verifies that required binaries exist.
func checkDependencies() {
	ffmpegPath := getFFmpegPath()
	if !fileExists(ffmpegPath) {
		if hasNativeHardwareMFT("h264") {
			logToFile("[Deps] ffmpeg.exe не найден — будет использоваться встроенный нативный движок (Native DXGI + Media Foundation HW MFT).")
		} else {
			logToFile("[ВНИМАНИЕ] ffmpeg.exe не найден и аппаратный Media Foundation MFT недоступен! Захват экрана работать не будет.")
		}
	} else {
		logToFile(fmt.Sprintf("[Deps] ffmpeg обнаружен: %s", ffmpegPath))
	}

	cloudflaredPath := getCloudflaredPath()
	if !fileExists(cloudflaredPath) {
		logToFile("[ВНИМАНИЕ] cloudflared.exe не найден! Удаленный туннель Cloudflare запустить не удастся.")
	} else {
		logToFile(fmt.Sprintf("[Deps] cloudflared обнаружен: %s", cloudflaredPath))
	}
}

func normalizeTunnelProtocol(proto string) string {
	switch strings.ToLower(strings.TrimSpace(proto)) {
	case "http2":
		return "http2"
	case "quic":
		return "quic"
	default:
		return "auto"
	}
}

func buildCloudflaredArgs(token, localURL, activeProtocol string) []string {
	if strings.TrimSpace(localURL) == "" {
		localURL = "http://localhost:8080"
	}
	args := []string{"tunnel"}
	proto := normalizeTunnelProtocol(activeProtocol)
	if proto == "http2" || proto == "quic" {
		args = append(args, "--protocol", proto)
	}
	if token != "" {
		args = append(args, "run", "--token", token)
	} else {
		args = append(args, "--url", localURL)
	}
	return args
}

// calcTunnelBackoff computes exponential backoff (2s -> 4s -> 8s -> 16s -> 32s -> cap 60s)
// with +-20% jitter controlled by jitterUnit in [0, 1].
func calcTunnelBackoff(attempt int, jitterUnit float64) time.Duration {
	if attempt < 0 {
		attempt = 0
	}
	if attempt > 5 {
		attempt = 5
	}
	base := time.Duration(2<<attempt) * time.Second
	if base > 60*time.Second {
		base = 60 * time.Second
	}
	if jitterUnit < 0 {
		jitterUnit = 0
	} else if jitterUnit > 1 {
		jitterUnit = 1
	}
	multiplier := 0.8 + jitterUnit*0.4
	return time.Duration(float64(base) * multiplier)
}

func isQuicFailureLine(line string) bool {
	lower := strings.ToLower(line)
	if strings.Contains(lower, "failed to dial to edge with quic") ||
		strings.Contains(lower, "failed to create new quic connection") ||
		strings.Contains(lower, "no recent network activity") {
		return true
	}
	if strings.Contains(lower, "udp connectivity") && strings.Contains(lower, "fail") {
		return true
	}
	if strings.Contains(lower, "quic") && (strings.Contains(lower, "timeout") ||
		strings.Contains(lower, "timed out") ||
		strings.Contains(lower, "eof") ||
		strings.Contains(lower, "refused") ||
		strings.Contains(lower, "unreachable")) {
		return true
	}
	return false
}

func isTunnelRegisteredLine(line string) bool {
	lower := strings.ToLower(line)
	return strings.Contains(lower, "registered tunnel connection") ||
		(strings.Contains(lower, "connection") && strings.Contains(lower, "registered"))
}

type quicFailureTracker struct {
	mu     sync.Mutex
	window time.Duration
	times  []time.Time
}

func (t *quicFailureTracker) record(now time.Time) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	window := t.window
	if window <= 0 {
		window = 60 * time.Second
	}
	cutoff := now.Add(-window)
	kept := t.times[:0]
	for _, ts := range t.times {
		if !ts.Before(cutoff) {
			kept = append(kept, ts)
		}
	}
	t.times = append(kept, now)
	return len(t.times)
}

func (t *quicFailureTracker) reset() {
	t.mu.Lock()
	t.times = t.times[:0]
	t.mu.Unlock()
}

func shouldSwitchTunnelToHTTP2OnExit(configuredProto, activeProto string, uptime time.Duration, stableReached bool, consecutiveEarlyFailures int, sawQuicError bool) bool {
	if normalizeTunnelProtocol(configuredProto) != "auto" || activeProto == "http2" {
		return false
	}
	if stableReached {
		return false
	}
	return consecutiveEarlyFailures >= 2 && (uptime < 45*time.Second || sawQuicError)
}

func startCloudflareTunnel(ctx context.Context, token, localURL, configuredProto string, onURLReady func(string)) {
	cloudflaredPath := getCloudflaredPath()
	configuredProto = normalizeTunnelProtocol(configuredProto)
	activeProto := configuredProto
	attempt := 0
	consecutiveEarlyFailures := 0

	sleepWithCtx := func(d time.Duration) bool {
		timer := time.NewTimer(d)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return false
		case <-timer.C:
			return true
		}
	}

	for {
		if ctx.Err() != nil {
			return
		}

		args := buildCloudflaredArgs(token, localURL, activeProto)
		modeLabel := localURL
		if token != "" {
			modeLabel = "named tunnel"
		}
		logToFile(fmt.Sprintf("[Tunnel] Запуск %s (режим: %s, протокол: %s)", cloudflaredPath, modeLabel, activeProto))

		runCtx, runCancel := context.WithCancel(ctx)
		cmd := exec.CommandContext(runCtx, cloudflaredPath, args...)
		cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
		stderr, err := cmd.StderrPipe()
		if err != nil {
			runCancel()
			wait := calcTunnelBackoff(attempt, rand.Float64())
			attempt++
			logToFile(fmt.Sprintf("[Tunnel] Ошибка StderrPipe: %v (повтор через %s)", err, wait.Round(100*time.Millisecond)))
			if !sleepWithCtx(wait) {
				return
			}
			continue
		}
		stdout, _ := cmd.StdoutPipe()

		startedAt := time.Now()
		if err := cmd.Start(); err != nil {
			runCancel()
			wait := calcTunnelBackoff(attempt, rand.Float64())
			attempt++
			logToFile(fmt.Sprintf("[Tunnel] Ошибка Start cloudflared: %v (проверьте наличие бинарника; повтор через %s)", err, wait.Round(100*time.Millisecond)))
			if !sleepWithCtx(wait) {
				return
			}
			continue
		}
		_ = assignProcessToJob(cmd.Process)
		logToFile("[Tunnel] Процесс cloudflared запущен!")

		var (
			stateMu       sync.Mutex
			notifiedReady bool
			registeredAt  time.Time
			sawQuicError  bool
			switchedLive  bool
		)
		tracker := &quicFailureTracker{window: 60 * time.Second}
		var wg sync.WaitGroup
		handleScan := func(scanner *bufio.Scanner, name string) {
			defer wg.Done()
			for scanner.Scan() {
				line := decodeConsoleOutput(scanner.Bytes())
				logToFile(fmt.Sprintf("[%s] %s", name, line))
				if strings.Contains(line, "trycloudflare.com") {
					match := tunnelURLRegex.FindString(line)
					if match != "" && onURLReady != nil {
						logToFile(fmt.Sprintf("[Tunnel] Найдена ссылка: %s", match))
						onURLReady(match)
					}
				}
				if isTunnelRegisteredLine(line) {
					tracker.reset()
					var notifyNamed bool
					stateMu.Lock()
					if registeredAt.IsZero() {
						registeredAt = time.Now()
					}
					if token != "" && !notifiedReady {
						notifiedReady = true
						notifyNamed = true
					}
					stateMu.Unlock()
					if notifyNamed && onURLReady != nil {
						logToFile("[Tunnel] Именованный туннель Cloudflare успешно подключен")
						onURLReady("Cloudflare Named Tunnel (Активен)")
					}
				} else if isQuicFailureLine(line) {
					count := tracker.record(time.Now())
					var triggerSwitch bool
					stateMu.Lock()
					sawQuicError = true
					if configuredProto == "auto" && activeProto != "http2" && !switchedLive && count >= 4 {
						switchedLive = true
						triggerSwitch = true
					}
					stateMu.Unlock()
					if triggerSwitch {
						logToFile(fmt.Sprintf("[Tunnel] Обнаружено %d ошибок QUIC за 60 с — переключение cloudflared на --protocol http2", count))
						runCancel()
					}
				}
			}
		}

		wg.Add(1)
		go handleScan(bufio.NewScanner(stderr), "stderr")
		if stdout != nil {
			wg.Add(1)
			go handleScan(bufio.NewScanner(stdout), "stdout")
		}

		waitErr := cmd.Wait()
		wg.Wait()
		runCancel()

		if ctx.Err() != nil {
			logToFile("[Tunnel] Завершение туннеля по контексту")
			return
		}

		uptime := time.Since(startedAt)
		stateMu.Lock()
		regAt := registeredAt
		hadQuicErr := sawQuicError
		didSwitchLive := switchedLive
		stateMu.Unlock()

		if didSwitchLive {
			activeProto = "http2"
			attempt = 0
			consecutiveEarlyFailures = 0
			if !sleepWithCtx(250 * time.Millisecond) {
				return
			}
			continue
		}

		stableReached := !regAt.IsZero() && time.Since(regAt) >= 60*time.Second
		if stableReached {
			attempt = 0
			consecutiveEarlyFailures = 0
		} else {
			consecutiveEarlyFailures++
		}

		if shouldSwitchTunnelToHTTP2OnExit(configuredProto, activeProto, uptime, stableReached, consecutiveEarlyFailures, hadQuicErr) {
			activeProto = "http2"
			attempt = 0
			consecutiveEarlyFailures = 0
			logToFile(fmt.Sprintf("[Tunnel] Повторяющиеся ранние сбои (%v, quic_err=%v) — переключение на --protocol http2", waitErr, hadQuicErr))
			if !sleepWithCtx(250 * time.Millisecond) {
				return
			}
			continue
		}

		wait := calcTunnelBackoff(attempt, rand.Float64())
		attempt++
		logToFile(fmt.Sprintf("[Tunnel] Процесс cloudflared завершился (%v), перезапуск через %s (попытка %d, протокол: %s)...", waitErr, wait.Round(100*time.Millisecond), attempt, activeProto))
		if !sleepWithCtx(wait) {
			logToFile("[Tunnel] Завершение туннеля по контексту")
			return
		}
	}
}
