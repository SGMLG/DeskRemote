package main

import (
	"bufio"
	"context"
	"fmt"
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
		logToFile("[ВНИМАНИЕ] ffmpeg.exe не найден! Захват экрана работать не будет.")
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

func startCloudflareTunnel(ctx context.Context, token string, onURLReady func(string)) {
	cloudflaredPath := getCloudflaredPath()

	for {
		if ctx.Err() != nil {
			return
		}

		logToFile(fmt.Sprintf("[Tunnel] Запуск %s", cloudflaredPath))

		var args []string
		if token != "" {
			args = []string{"tunnel", "run", "--token", token}
		} else {
			args = []string{"tunnel", "--url", "http://localhost:8080"}
		}

		cmd := exec.CommandContext(ctx, cloudflaredPath, args...)
		cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
		stderr, err := cmd.StderrPipe()
		if err != nil {
			logToFile(fmt.Sprintf("[Tunnel] Ошибка StderrPipe: %v", err))
			select {
			case <-ctx.Done():
				return
			case <-time.After(3 * time.Second):
			}
			continue
		}
		stdout, _ := cmd.StdoutPipe()

		if err := cmd.Start(); err != nil {
			logToFile(fmt.Sprintf("[Tunnel] Ошибка Start cloudflared: %v (проверьте наличие бинарника)", err))
			select {
			case <-ctx.Done():
				return
			case <-time.After(3 * time.Second):
			}
			continue
		}
		_ = assignProcessToJob(cmd.Process)
		logToFile("[Tunnel] Процесс cloudflared запущен!")

		var notifiedReady bool
		var wg sync.WaitGroup
		handleScan := func(scanner *bufio.Scanner, name string) {
			defer wg.Done()
			for scanner.Scan() {
				line := decodeConsoleOutput(scanner.Bytes())
				logToFile(fmt.Sprintf("[%s] %s", name, line))
				lowerLine := strings.ToLower(line)
				if strings.Contains(line, "trycloudflare.com") {
					match := tunnelURLRegex.FindString(line)
					if match != "" && onURLReady != nil {
						logToFile(fmt.Sprintf("[Tunnel] Найдена ссылка: %s", match))
						onURLReady(match)
					}
				} else if token != "" && !notifiedReady && (strings.Contains(lowerLine, "registered tunnel connection") || (strings.Contains(lowerLine, "connection") && strings.Contains(lowerLine, "registered"))) {
					notifiedReady = true
					if onURLReady != nil {
						logToFile("[Tunnel] Именованный туннель Cloudflare успешно подключен")
						onURLReady("Cloudflare Named Tunnel (Активен)")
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

		if ctx.Err() != nil {
			logToFile("[Tunnel] Завершение туннеля по контексту")
			return
		}

		logToFile(fmt.Sprintf("[Tunnel] Процесс cloudflared завершился (%v), перезапуск через 3 секунды...", waitErr))
		select {
		case <-ctx.Done():
			logToFile("[Tunnel] Завершение туннеля по контексту")
			return
		case <-time.After(3 * time.Second):
		}
	}
}
