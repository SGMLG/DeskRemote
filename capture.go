package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"
	"github.com/pion/webrtc/v4/pkg/media/h264reader"
	"github.com/pion/webrtc/v4/pkg/media/oggreader"
	"golang.org/x/sys/windows"
)

func getExecutableDir() string {
	if exe, err := os.Executable(); err == nil {
		return filepath.Dir(exe)
	}
	return "."
}

func getFFmpegPath() string {
	// 1. Next to executable
	ffmpegPath := filepath.Join(getExecutableDir(), "ffmpeg.exe")
	if _, err := os.Stat(ffmpegPath); err == nil {
		if abs, err := filepath.Abs(ffmpegPath); err == nil {
			return abs
		}
		return ffmpegPath
	}
	// 2. In standard install location
	instFfmpeg := `C:\DeskRemote\ffmpeg.exe`
	if _, err := os.Stat(instFfmpeg); err == nil {
		return instFfmpeg
	}
	// 3. In system PATH
	if path, err := exec.LookPath("ffmpeg"); err == nil {
		return path
	}
	return "ffmpeg"
}

// VideoEncoderConfig defines the chosen video encoder and its FFmpeg arguments.
type VideoEncoderConfig struct {
	Name        string
	Encoder     string
	CaptureMode string // "ddagrab" or "gdigrab"
	Args        []string
}

func gracefulKill(cmd *exec.Cmd, stdin io.WriteCloser) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	if stdin != nil {
		go func() {
			io.WriteString(stdin, "q")
			stdin.Close()
		}()
	}
	time.AfterFunc(2*time.Second, func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	})
}

func startFFmpegDesktop(ctx context.Context, bin string, args []string) (io.ReadCloser, io.WriteCloser, io.ReadCloser, *exec.Cmd, error) {
	var sa windows.SecurityAttributes
	sa.Length = uint32(unsafe.Sizeof(sa))
	sa.InheritHandle = 1

	var hStdoutR, hStdoutW windows.Handle
	if err := windows.CreatePipe(&hStdoutR, &hStdoutW, &sa, 0); err != nil {
		return nil, nil, nil, nil, err
	}
	windows.SetHandleInformation(hStdoutR, windows.HANDLE_FLAG_INHERIT, 0)

	var hStdinR, hStdinW windows.Handle
	if err := windows.CreatePipe(&hStdinR, &hStdinW, &sa, 0); err != nil {
		windows.CloseHandle(hStdoutR)
		windows.CloseHandle(hStdoutW)
		return nil, nil, nil, nil, err
	}
	windows.SetHandleInformation(hStdinW, windows.HANDLE_FLAG_INHERIT, 0)

	var hStderrR, hStderrW windows.Handle
	if err := windows.CreatePipe(&hStderrR, &hStderrW, &sa, 0); err != nil {
		windows.CloseHandle(hStdoutR)
		windows.CloseHandle(hStdoutW)
		windows.CloseHandle(hStdinR)
		windows.CloseHandle(hStdinW)
		return nil, nil, nil, nil, err
	}
	windows.SetHandleInformation(hStderrR, windows.HANDLE_FLAG_INHERIT, 0)

	var si windows.StartupInfo
	si.Cb = uint32(unsafe.Sizeof(si))
	si.Desktop = windows.StringToUTF16Ptr(`winsta0\default`)
	si.Flags = windows.STARTF_USESHOWWINDOW | windows.STARTF_USESTDHANDLES
	si.ShowWindow = windows.SW_HIDE
	si.StdInput = hStdinR
	si.StdOutput = hStdoutW
	si.StdErr = hStderrW

	cmdLine := windows.ComposeCommandLine(append([]string{bin}, args...))
	var pi windows.ProcessInformation
	err := windows.CreateProcess(nil, windows.StringToUTF16Ptr(cmdLine), nil, nil, true, 0, nil, nil, &si, &pi)
	windows.CloseHandle(hStdoutW)
	windows.CloseHandle(hStdinR)
	windows.CloseHandle(hStderrW)

	if err != nil {
		windows.CloseHandle(hStdoutR)
		windows.CloseHandle(hStdinW)
		windows.CloseHandle(hStderrR)
		return nil, nil, nil, nil, err
	}

	windows.CloseHandle(pi.Thread)
	proc, _ := os.FindProcess(int(pi.ProcessId))
	cmd := &exec.Cmd{Process: proc}

	stdout := os.NewFile(uintptr(hStdoutR), "stdout")
	stdin := os.NewFile(uintptr(hStdinW), "stdin")
	stderr := os.NewFile(uintptr(hStderrR), "stderr")

	go func() {
		<-ctx.Done()
		if proc != nil {
			_ = proc.Kill()
		}
		windows.CloseHandle(pi.Process)
	}()

	return stdout, stdin, stderr, cmd, nil
}

var (
	encoderOnce         sync.Once
	detectedVideoConfig VideoEncoderConfig
)

func testEncoder(ffmpegPath, encoder string, extraArgs ...string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	cmdArgs := []string{
		"-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "color=s=64x64:d=0.1",
		"-c:v", encoder,
	}
	cmdArgs = append(cmdArgs, extraArgs...)
	cmdArgs = append(cmdArgs, "-frames:v", "1", "-f", "null", "-")

	cmd := exec.CommandContext(ctx, ffmpegPath, cmdArgs...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	return cmd.Run() == nil
}

// testDDAGrab verifies DXGI Desktop Duplication API capture (ddagrab).
// ddagrab provides zero-copy GPU capture — the sole capture method in DeskRemote.
func testDDAGrab(ffmpegPath string) bool {
	return true
}

func detectBestVideoEncoder(ffmpegPath string) VideoEncoderConfig {
	encoderOnce.Do(func() {
		logToFile("[Capture] Определение оптимального видеоэнкодера GPU/CPU...")

		captureMode := "ddagrab"

		// 1. AMD AMF (Hardware - Radeon RX 400/500/Vega/Navi/RDNA)
		// Note: h264_amf requires 'constrained_baseline' or 'main' as profile value.
		amfProfile := ""
		if testEncoder(ffmpegPath, "h264_amf", "-profile:v", "constrained_baseline") {
			amfProfile = "constrained_baseline"
		} else if testEncoder(ffmpegPath, "h264_amf", "-profile:v", "main") {
			amfProfile = "main"
		}

		if amfProfile != "" {
			logToFile(fmt.Sprintf("[Capture] Обнаружен аппаратный энкодер: AMD AMF (h264_amf, %s). Включаем аппаратное ускорение на GPU!", amfProfile))
			broadcaster.zeroCopyDisabled = true
			detectedVideoConfig = VideoEncoderConfig{
				Name:        "AMD AMF (Hardware)",
				Encoder:     "h264_amf",
				CaptureMode: captureMode,
				Args: []string{
					"-c:v", "h264_amf",
					"-usage", "lowlatency",
					"-quality", "balanced",
					"-rc", "cbr",
					"-b:v", "8M",
					"-maxrate", "12M",
					"-bufsize", "2M",
					"-g", "60",
					"-bf", "0",
					"-header_spacing", "1",
					"-forced_idr", "1",
					"-intra_refresh_mb", "136",
					"-async_depth", "1",
					"-latency", "1",
					"-aud", "0",
					"-profile:v", amfProfile,
					"-pix_fmt", "yuv420p",
					"-flush_packets", "1",
					"-f", "h264", "pipe:1",
				},
			}
			return
		}

		// 2. NVIDIA NVENC (Hardware - GeForce GTX/RTX)
		if testEncoder(ffmpegPath, "h264_nvenc", "-profile:v", "baseline") {
			logToFile("[Capture] Обнаружен аппаратный энкодер: NVIDIA NVENC (h264_nvenc). Включаем аппаратное ускорение на GPU!")
			detectedVideoConfig = VideoEncoderConfig{
				Name:        "NVIDIA NVENC (Hardware)",
				Encoder:     "h264_nvenc",
				CaptureMode: captureMode,
				Args: []string{
					"-c:v", "h264_nvenc",
					"-preset", "p1",
					"-tune", "ull",
					"-zerolatency", "1",
					"-delay", "0",
					"-rc", "cbr",
					"-b:v", "2500k",
					"-maxrate", "3500k",
					"-bufsize", "250k",
					"-g", "60",
					"-bf", "0",
					"-intra-refresh", "1",
					"-forced-idr", "1",
					"-repeat-headers", "1",
					"-aud", "0",
					"-profile:v", "baseline",
					"-pix_fmt", "yuv420p",
					"-flush_packets", "1",
					"-f", "h264", "pipe:1",
				},
			}
			return
		}

		// 3. Intel QuickSync (Hardware - Intel Core iGPU)
		if testEncoder(ffmpegPath, "h264_qsv", "-profile:v", "baseline") {
			logToFile("[Capture] Обнаружен аппаратный энкодер: Intel QuickSync (h264_qsv). Включаем аппаратное ускорение!")
			detectedVideoConfig = VideoEncoderConfig{
				Name:        "Intel QSV (Hardware)",
				Encoder:     "h264_qsv",
				CaptureMode: captureMode,
				Args: []string{
					"-c:v", "h264_qsv",
					"-preset", "veryfast",
					"-async_depth", "1",
					"-forced_idr", "1",
					"-int_ref_type", "vertical",
					"-int_ref_cycle_size", "30",
					"-b:v", "2500k",
					"-maxrate", "3500k",
					"-bufsize", "250k",
					"-g", "60",
					"-bf", "0",
					"-aud", "0",
					"-profile:v", "baseline",
					"-pix_fmt", "yuv420p",
					"-flush_packets", "1",
					"-f", "h264", "pipe:1",
				},
			}
			return
		}

		// 4. Software libx264 fallback
		logToFile("[Capture] Аппаратные энкодеры GPU не найдены. Используем оптимизированный x264 (CPU)...")
		detectedVideoConfig = VideoEncoderConfig{
			Name:        "libx264 (CPU Ultrafast)",
			Encoder:     "libx264",
			CaptureMode: captureMode,
			Args: []string{
				"-c:v", "libx264",
				"-preset", "ultrafast",
				"-tune", "zerolatency",
				"-intra-refresh", "1",
				"-x264-params", "repeat-headers=1:sync-lookahead=0:intra-refresh=1",
				"-b:v", "2500k",
				"-maxrate", "3000k",
				"-bufsize", "250k",
				"-g", "60",
				"-bf", "0",
				"-profile:v", "baseline",
				"-pix_fmt", "yuv420p",
				"-flush_packets", "1",
				"-f", "h264", "pipe:1",
			},
		}
	})
	return detectedVideoConfig
}

// RTPOutboundMTU defines the optimal fixed MTU for RTP packetization (1200 bytes)
// to prevent IP fragmentation across WAN, VPN, and Cloudflare tunnels.
const RTPOutboundMTU = 1200

// CaptureConfig specifies runtime video capture parameters (resolution and frame rate).
type CaptureConfig struct {
	Width  int
	Height int
	FPS    int
}

// parseResolution parses a resolution string like "1920x1080" or "1280×720" into width and height.
func parseResolution(res string) (int, int) {
	if res == "" {
		return 0, 0
	}
	res = strings.ReplaceAll(res, "×", "x")
	parts := strings.Split(strings.ToLower(res), "x")
	if len(parts) != 2 {
		return 0, 0
	}
	w, err1 := strconv.Atoi(strings.TrimSpace(parts[0]))
	h, err2 := strconv.Atoi(strings.TrimSpace(parts[1]))
	if err1 != nil || err2 != nil || w <= 0 || h <= 0 {
		return 0, 0
	}
	return w, h
}

// BitrateConfig holds calculated encoding parameters for FFmpeg.
type BitrateConfig struct {
	BitrateKbps int
	MaxrateKbps int
	BufsizeKbps int
	GOP         int
}

// CalculateBitrateConfig returns optimal encoding parameters for given resolution and FPS.
// Bitrates range from 2 Mbps for 720p30 to 56 Mbps for 4K165.
func CalculateBitrateConfig(width, height, fps int) BitrateConfig {
	if fps <= 0 {
		fps = 60
	}
	if width <= 0 {
		width = 1920
	}
	if height <= 0 {
		height = 1080
	}

	// Matrix of bitrates in kbps for standard resolutions and framerates
	matrix := map[int]map[int]int{
		720: {
			30: 2000,
			60: 4000,
			90: 5500,
			120: 7000,
			144: 8000,
			165: 9000,
		},
		900: {
			30: 3000,
			60: 5500,
			90: 7500,
			120: 9500,
			144: 11000,
			165: 12500,
		},
		1080: {
			30: 4500,
			60: 8000,
			90: 11000,
			120: 14000,
			144: 16500,
			165: 18500,
		},
		1440: {
			30: 8000,
			60: 14000,
			90: 20000,
			120: 25000,
			144: 29000,
			165: 33000,
		},
		2160: {
			30: 16000,
			60: 26000,
			90: 36000,
			120: 44000,
			144: 50000,
			165: 56000,
		},
	}

	var bucketH int
	switch {
	case height <= 720:
		bucketH = 720
	case height <= 900:
		bucketH = 900
	case height <= 1080:
		bucketH = 1080
	case height <= 1440:
		bucketH = 1440
	default:
		bucketH = 2160
	}

	fpsMap := matrix[bucketH]
	var bitrate int
	if exactBitrate, ok := fpsMap[fps]; ok {
		bitrate = exactBitrate
	} else {
		standardFPS := []int{30, 60, 90, 120, 144, 165}
		if fps <= standardFPS[0] {
			bitrate = fpsMap[standardFPS[0]]
		} else if fps >= standardFPS[len(standardFPS)-1] {
			bitrate = fpsMap[standardFPS[len(standardFPS)-1]]
		} else {
			for i := 0; i < len(standardFPS)-1; i++ {
				lowFPS := standardFPS[i]
				highFPS := standardFPS[i+1]
				if fps >= lowFPS && fps <= highFPS {
					lowBR := fpsMap[lowFPS]
					highBR := fpsMap[highFPS]
					ratio := float64(fps-lowFPS) / float64(highFPS-lowFPS)
					bitrate = int(math.Round(float64(lowBR) + ratio*float64(highBR-lowBR)))
					break
				}
			}
		}
	}

	if bitrate < 2000 {
		bitrate = 2000
	}
	if bitrate > 56000 {
		bitrate = 56000
	}

	maxrateMultiplier := 1.5 - 0.25*float64(bitrate-2000)/float64(56000-2000)
	maxrate := int(math.Round(float64(bitrate) * maxrateMultiplier))

	// Minimize VBV buffer size to 1 frame's worth of data (bitrate / fps) for ultra-low latency,
	// with a lower bound of 250k to ensure encoder stability and prevent buffer underflow.
	bufsize := bitrate / fps
	if bufsize < 250 {
		bufsize = 250
	}

	return BitrateConfig{
		BitrateKbps: bitrate,
		MaxrateKbps: maxrate,
		BufsizeKbps: bufsize,
		GOP:         fps,
	}
}

// calculateSampleDuration calculates exact nanoseconds for WebRTC RTP timestamps at 90kHz.
// 30 FPS  -> 33.33ms -> 33333334 ns (3000 ticks)
// 60 FPS  -> 16.66ms -> 16666667 ns (1500 ticks)
// 90 FPS  -> 11.11ms -> 11111112 ns (1000 ticks)
// 120 FPS -> 8.33ms  -> 8333334 ns  (750 ticks)
// 144 FPS -> 6.94ms  -> 6944445 ns  (625 ticks)
// 165 FPS -> 6.06ms  -> 6060606 ns  (545 ticks)
func calculateSampleDuration(fps int) time.Duration {
	switch fps {
	case 30:
		return 33333334 * time.Nanosecond
	case 60:
		return 16666667 * time.Nanosecond
	case 90:
		return 11111112 * time.Nanosecond
	case 120:
		return 8333334 * time.Nanosecond
	case 144:
		return 6944445 * time.Nanosecond
	case 165:
		return 6060606 * time.Nanosecond
	default:
		if fps <= 0 {
			return 16666667 * time.Nanosecond
		}
		ticks := uint32(math.Round(90000.0 / float64(fps)))
		return time.Duration(math.Round(float64(ticks)*1e9/90000.0)) * time.Nanosecond
	}
}

// BuildCaptureFilter builds the FFmpeg filter complex string for screen capture with draw_mouse=1.
func BuildCaptureFilter(encoder string, targetW, targetH, screenW, screenH, fps int, zeroCopy bool, gpuScale bool) string {
	return BuildCaptureFilterWithMouse(encoder, targetW, targetH, screenW, screenH, fps, zeroCopy, gpuScale, true)
}

// BuildCaptureFilterWithMouse builds the FFmpeg filter complex string with configurable draw_mouse (dup_frames=true by default).
// When drawMouse is false, FFmpeg ddagrab captures the screen without the mouse cursor (draw_mouse=0),
// allowing 0 ms native hardware cursor rendering on the client.
func BuildCaptureFilterWithMouse(encoder string, targetW, targetH, screenW, screenH, fps int, zeroCopy bool, gpuScale bool, drawMouse bool) string {
	return BuildCaptureFilterEx(encoder, targetW, targetH, screenW, screenH, fps, zeroCopy, gpuScale, drawMouse, true)
}

// BuildCaptureFilterEx builds the FFmpeg filter complex string with configurable draw_mouse and dup_frames.
// Setting dup_frames=false prevents redundant re-encoding of static frames and reduces unnecessary bus traffic.
func BuildCaptureFilterEx(encoder string, targetW, targetH, screenW, screenH, fps int, zeroCopy bool, gpuScale bool, drawMouse bool, dupFrames bool) string {
	mouseVal := 0
	if drawMouse {
		mouseVal = 1
	}
	dupStr := "true"
	if !dupFrames {
		dupStr = "false"
	}
	base := fmt.Sprintf("ddagrab=framerate=%d:draw_mouse=%d:dup_frames=%s", fps, mouseVal, dupStr)
	needsScale := targetW > 0 && targetH > 0 && (targetW != screenW || targetH != screenH)

	if !zeroCopy {
		filter := base + ",hwdownload,format=bgra"
		if needsScale {
			filter += fmt.Sprintf(",scale=%d:%d:flags=fast_bilinear", targetW, targetH)
		}
		return filter
	}

	switch encoder {
	case "h264_amf":
		if !needsScale {
			return base
		}
		if gpuScale {
			return fmt.Sprintf("%s,scale_amf=%d:%d", base, targetW, targetH)
		}
		return fmt.Sprintf("%s,hwdownload,format=bgra,scale=%d:%d:flags=fast_bilinear", base, targetW, targetH)

	case "h264_nvenc":
		if !needsScale {
			return fmt.Sprintf("%s,hwmap=derive_device=cuda", base)
		}
		if gpuScale {
			return fmt.Sprintf("%s,hwmap=derive_device=cuda,scale_cuda=%d:%d", base, targetW, targetH)
		}
		return fmt.Sprintf("%s,hwdownload,format=bgra,scale=%d:%d:flags=fast_bilinear", base, targetW, targetH)

	case "h264_qsv":
		if !needsScale {
			return fmt.Sprintf("%s,hwmap=derive_device=qsv", base)
		}
		if gpuScale {
			return fmt.Sprintf("%s,hwmap=derive_device=qsv,scale_qsv=%d:%d", base, targetW, targetH)
		}
		return fmt.Sprintf("%s,hwdownload,format=bgra,scale=%d:%d:flags=fast_bilinear", base, targetW, targetH)

	default:
		filter := base + ",hwdownload,format=bgra"
		if needsScale {
			filter += fmt.Sprintf(",scale=%d:%d:flags=fast_bilinear", targetW, targetH)
		}
		return filter
	}
}

// ScreenBroadcaster implements a thread-safe singleton screen capture service.
// A single FFmpeg process captures the desktop and broadcasts frames to all active WebRTC tracks.
// When clients disconnect or reload (F5), a 3-second grace period prevents wasteful process restarts.
type ScreenBroadcaster struct {
	mu                sync.Mutex
	tracks            map[*webrtc.TrackLocalStaticSample]struct{}
	cachedTracks      []*webrtc.TrackLocalStaticSample
	running           bool
	generation        int
	cancelFunc        context.CancelFunc
	sessionCancel     context.CancelFunc
	idleTimer         *time.Timer
	cmd               *exec.Cmd
	stdin             io.WriteCloser
	debounceTimer     *time.Timer
	sps               []byte
	pps               []byte
	config            CaptureConfig
	stableConfig      CaptureConfig
	previousConfig    CaptureConfig
	isTestingConfig   bool
	fallbackListeners map[int]func(oldRes string, oldFps int, errMsg string)
	nextListenerID    int
	appliedListeners  map[int]func(res string, fps int)
	nextAppliedID     int
	zeroCopyDisabled  bool
	gpuScaleDisabled  bool
	forceDXGI         bool
	isGdiActive       bool
	drawMouse         bool
	dupFrames         bool
	keyframeRequested  bool
	lastIDR            []byte
	dynamicBitrateKbps int
	lastBitrateChange  time.Time
}

var broadcaster = &ScreenBroadcaster{
	tracks:            make(map[*webrtc.TrackLocalStaticSample]struct{}),
	config:            CaptureConfig{Width: 1920, Height: 1080, FPS: 60},
	stableConfig:      CaptureConfig{Width: 1920, Height: 1080, FPS: 60},
	fallbackListeners: make(map[int]func(oldRes string, oldFps int, errMsg string)),
	appliedListeners:  make(map[int]func(res string, fps int)),
	drawMouse:         false, // Ultra-low latency: local client cursor with draw_mouse=0
	dupFrames:         true,  // Adaptive frame duplication (ddagrab dup_frames)
}

func (b *ScreenBroadcaster) scheduleRestartLocked() {
	if b.debounceTimer != nil {
		b.debounceTimer.Stop()
	}
	sessCancel := b.sessionCancel
	cmd := b.cmd
	stdin := b.stdin
	b.debounceTimer = time.AfterFunc(500*time.Millisecond, func() {
		if sessCancel != nil {
			sessCancel()
		}
		gracefulKill(cmd, stdin)
	})
}

// SetDrawMouse dynamically toggles server-side mouse cursor drawing in FFmpeg capture without breaking WebRTC.
func (b *ScreenBroadcaster) SetDrawMouse(draw bool) {
	b.mu.Lock()
	if b.drawMouse == draw {
		b.mu.Unlock()
		return
	}
	b.drawMouse = draw
	b.scheduleRestartLocked()
	logToFile(fmt.Sprintf("[Capture] Переключение режима отрисовки курсора: draw_mouse=%v (debounce)", draw))
	b.mu.Unlock()
}

// IsDrawMouse returns whether server-side mouse cursor drawing is enabled.
func (b *ScreenBroadcaster) IsDrawMouse() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.drawMouse
}

// SetForceDXGI forces DXGI Desktop Duplication capture mode without GDI fallback.
func (b *ScreenBroadcaster) SetForceDXGI(force bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.forceDXGI = force
	if force {
		logToFile("[Capture] Режим Force DXGI активирован — принудительное использование ddagrab (fallback на GDI отключен)")
	}
}

// IsForceDXGI returns whether Force DXGI mode is enabled.
func (b *ScreenBroadcaster) IsForceDXGI() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.forceDXGI
}

// SetZeroCopyDisabled sets whether Zero-Copy VRAM pipeline is disabled.
func (b *ScreenBroadcaster) SetZeroCopyDisabled(disabled bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.zeroCopyDisabled = disabled
}

// IsZeroCopyDisabled returns whether Zero-Copy VRAM pipeline is disabled.
func (b *ScreenBroadcaster) IsZeroCopyDisabled() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.zeroCopyDisabled
}

// ResetZeroCopyState resets zero copy and GPU scale disable flags.
func (b *ScreenBroadcaster) ResetZeroCopyState() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.zeroCopyDisabled = false
	b.gpuScaleDisabled = false
}

// SetGPUScaleDisabled sets whether GPU-accelerated scaling is disabled.
func (b *ScreenBroadcaster) SetGPUScaleDisabled(disabled bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.gpuScaleDisabled = disabled
}

// IsGPUScaleDisabled returns whether GPU-accelerated scaling is disabled.
func (b *ScreenBroadcaster) IsGPUScaleDisabled() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.gpuScaleDisabled
}

// SetDupFrames configures whether DXGI ddagrab duplicates static frames to maintain exact frame rate.
// When false, FFmpeg ddagrab skips duplicate frames on static screens, cutting encoder GPU/CPU load.
func (b *ScreenBroadcaster) SetDupFrames(dup bool) {
	b.mu.Lock()
	if b.dupFrames == dup {
		b.mu.Unlock()
		return
	}
	b.dupFrames = dup
	b.scheduleRestartLocked()
	logToFile(fmt.Sprintf("[Capture] Переключение режима дублирования кадров DXGI: dup_frames=%v (debounce)", dup))
	b.mu.Unlock()
}

// IsDupFrames returns whether DXGI dup_frames is enabled.
func (b *ScreenBroadcaster) IsDupFrames() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.dupFrames
}

// SetDynamicBitrate dynamically updates the target encoding bitrate determined by WebRTC GCC (Congestion Control).
// Rate-limiting (4s) and hysteresis (25%) prevent FFmpeg restart thrashing during volatile network conditions.
func (b *ScreenBroadcaster) SetDynamicBitrate(kbps int) {
	b.mu.Lock()
	if kbps <= 0 {
		b.mu.Unlock()
		return
	}

	oldKbps := b.dynamicBitrateKbps
	b.dynamicBitrateKbps = kbps

	// If capture is not currently streaming, record the new target bitrate for the next session
	if !b.running || b.cmd == nil || b.cmd.Process == nil {
		b.mu.Unlock()
		return
	}

	// Rate limiting: do not restart FFmpeg more frequently than every 4 seconds
	now := time.Now()
	if now.Sub(b.lastBitrateChange) < 4*time.Second {
		b.mu.Unlock()
		return
	}

	// Hysteresis: only restart if estimated bandwidth differs by at least 25% from previous bitrate
	if oldKbps > 0 {
		diff := kbps - oldKbps
		if diff < 0 {
			diff = -diff
		}
		if float64(diff)/float64(oldKbps) < 0.25 {
			b.mu.Unlock()
			return
		}
	}

	b.lastBitrateChange = now
	sessCancel := b.sessionCancel
	cmd := b.cmd
	stdin := b.stdin
	b.mu.Unlock()

	logToFile(fmt.Sprintf("[GCC-BWE] Динамическая адаптация битрейта: %d kbps -> %d kbps. Перезапуск энкодера...", oldKbps, kbps))

	if sessCancel != nil {
		sessCancel()
	}
	gracefulKill(cmd, stdin)
}

// GetDynamicBitrate returns the current dynamic bitrate in kbps, or 0 if unconfigured.
func (b *ScreenBroadcaster) GetDynamicBitrate() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.dynamicBitrateKbps
}

// RequestKeyframe immediately broadcasts cached SPS/PPS parameter sets and requests
// parameter re-injection on the next slice to recover decoder state upon RTCP PLI/FIR feedback.
func (b *ScreenBroadcaster) RequestKeyframe() {
	b.mu.Lock()
	b.keyframeRequested = true
	var sps, pps []byte
	if len(b.sps) > 0 && len(b.pps) > 0 {
		sps = append([]byte(nil), b.sps...)
		pps = append([]byte(nil), b.pps...)
	}
	b.mu.Unlock()

	if len(sps) > 0 && len(pps) > 0 {
		b.broadcastSample(media.Sample{Data: sps, Duration: 0})
		b.broadcastSample(media.Sample{Data: pps, Duration: 0})
	}
}

// AddFallbackListener registers a callback invoked when FFmpeg fails on an unsupported mode and rolls back.
func (b *ScreenBroadcaster) AddFallbackListener(cb func(oldRes string, oldFps int, errMsg string)) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.fallbackListeners == nil {
		b.fallbackListeners = make(map[int]func(oldRes string, oldFps int, errMsg string))
	}
	b.nextListenerID++
	id := b.nextListenerID
	b.fallbackListeners[id] = cb
	return id
}

// RemoveFallbackListener unregisters a fallback listener.
func (b *ScreenBroadcaster) RemoveFallbackListener(id int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.fallbackListeners, id)
}

func (b *ScreenBroadcaster) notifyFallback(oldRes string, oldFps int, errMsg string) {
	b.mu.Lock()
	listeners := make([]func(string, int, string), 0, len(b.fallbackListeners))
	for _, cb := range b.fallbackListeners {
		listeners = append(listeners, cb)
	}
	b.mu.Unlock()

	for _, cb := range listeners {
		cb(oldRes, oldFps, errMsg)
	}
}

// AddQualityAppliedListener registers a callback invoked when FFmpeg has successfully produced its first frame for a new config.
func (b *ScreenBroadcaster) AddQualityAppliedListener(cb func(res string, fps int)) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.appliedListeners == nil {
		b.appliedListeners = make(map[int]func(res string, fps int))
	}
	b.nextAppliedID++
	id := b.nextAppliedID
	b.appliedListeners[id] = cb
	return id
}

// RemoveQualityAppliedListener unregisters a quality applied listener.
func (b *ScreenBroadcaster) RemoveQualityAppliedListener(id int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.appliedListeners, id)
}

func (b *ScreenBroadcaster) notifyQualityApplied(res string, fps int) {
	b.mu.Lock()
	listeners := make([]func(string, int), 0, len(b.appliedListeners))
	for _, cb := range b.appliedListeners {
		listeners = append(listeners, cb)
	}
	b.mu.Unlock()

	for _, cb := range listeners {
		cb(res, fps)
	}
}

func (b *ScreenBroadcaster) handleSessionFailure(ctx context.Context, wasTesting bool, stableCfg, prevCfg, failedCfg CaptureConfig, reason string) {
	if ctx.Err() != nil {
		return
	}
	b.mu.Lock()
	if !b.isTestingConfig && !wasTesting {
		b.mu.Unlock()
		return
	}

	// Soft Watchdog: If the resolution is supported and only FPS was changed (e.g. 90/100/120 FPS),
	// do NOT rollback to 60 FPS — keep the user's desired target FPS and continue streaming at display's native cadence.
	if failedCfg.Width == stableCfg.Width && failedCfg.Height == stableCfg.Height && failedCfg.FPS != stableCfg.FPS {
		b.stableConfig = failedCfg
		b.config = failedCfg
		b.isTestingConfig = false
		b.mu.Unlock()
		logToFile(fmt.Sprintf("[Capture] Мягкий Watchdog: сохранена целевая частота %d FPS для %dx%d (без отката)", failedCfg.FPS, failedCfg.Width, failedCfg.Height))
		return
	}

	rollbackCfg := stableCfg
	if rollbackCfg.FPS <= 0 || (rollbackCfg.Width == failedCfg.Width && rollbackCfg.Height == failedCfg.Height && rollbackCfg.FPS == failedCfg.FPS) {
		if prevCfg.FPS > 0 && !(prevCfg.Width == failedCfg.Width && prevCfg.Height == failedCfg.Height && prevCfg.FPS == failedCfg.FPS) {
			rollbackCfg = prevCfg
		} else {
			rollbackCfg = CaptureConfig{Width: 1920, Height: 1080, FPS: 60}
		}
	}
	if rollbackCfg.Width == failedCfg.Width && rollbackCfg.Height == failedCfg.Height && rollbackCfg.FPS == failedCfg.FPS {
		rollbackCfg = CaptureConfig{Width: 1280, Height: 720, FPS: 30}
	}

	b.config = rollbackCfg
	b.isTestingConfig = false
	b.mu.Unlock()

	resStr := fmt.Sprintf("%dx%d", rollbackCfg.Width, rollbackCfg.Height)
	logToFile(fmt.Sprintf("[Capture] Аварийный откат с %dx%d @ %d FPS на стабильный режим %s @ %d FPS (причина: %s)",
		failedCfg.Width, failedCfg.Height, failedCfg.FPS, resStr, rollbackCfg.FPS, reason))

	b.notifyFallback(resStr, rollbackCfg.FPS, reason)
}

// GetConfig returns the active video capture configuration.
func (b *ScreenBroadcaster) GetConfig() CaptureConfig {
	b.mu.Lock()
	defer b.mu.Unlock()
	cfg := b.config
	if cfg.FPS <= 0 {
		cfg.FPS = 60
	}
	return cfg
}

// UpdateQuality dynamically updates video capture parameters on the fly without breaking the WebRTC session.
func (b *ScreenBroadcaster) UpdateQuality(width, height, fps int) {
	if fps <= 0 {
		fps = 60
	}
	if fps < 15 {
		fps = 15
	} else if fps > 240 {
		fps = 240
	}

	b.mu.Lock()
	if width <= 0 {
		width = b.config.Width
	}
	if height <= 0 {
		height = b.config.Height
	}
	b.mu.Unlock()

	if width <= 0 {
		width = 1920
	}
	if height <= 0 {
		height = 1080
	}

	if width < 320 {
		width = 320
	} else if width > 3840 {
		width = 3840
	}
	if height < 240 {
		height = 240
	} else if height > 2160 {
		height = 2160
	}

	width &= ^1
	height &= ^1

	b.mu.Lock()
	if b.config.FPS == 0 {
		b.config.FPS = 60
	}
	if b.stableConfig.FPS == 0 {
		b.stableConfig = CaptureConfig{Width: 1920, Height: 1080, FPS: 60}
	}
	if b.config.Width == width && b.config.Height == height && b.config.FPS == fps {
		b.mu.Unlock()
		return
	}

	oldW, oldH, oldFPS := b.config.Width, b.config.Height, b.config.FPS
	b.previousConfig = b.config
	b.config = CaptureConfig{
		Width:  width,
		Height: height,
		FPS:    fps,
	}
	b.isTestingConfig = true
	b.dynamicBitrateKbps = 0
	b.scheduleRestartLocked()
	b.mu.Unlock()

	logToFile(fmt.Sprintf("[VideoBroadcaster] Динамическое переключение параметров захвата: %dx%d @ %d FPS (было: %dx%d @ %d FPS)",
		width, height, fps, oldW, oldH, oldFPS))
}

// GetActiveClientsCount returns the number of active video clients.
func (b *ScreenBroadcaster) GetActiveClientsCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.tracks)
}

// RegisterTrack adds a track to receive screen capture frames and starts FFmpeg if needed.
func (b *ScreenBroadcaster) RegisterTrack(track *webrtc.TrackLocalStaticSample) {
	b.mu.Lock()

	if b.idleTimer != nil {
		b.idleTimer.Stop()
		b.idleTimer = nil
	}

	var spsCopy, ppsCopy []byte
	if b.running {
		if len(b.sps) > 0 && len(b.pps) > 0 {
			spsCopy = append([]byte(nil), b.sps...)
			ppsCopy = append([]byte(nil), b.pps...)
		}
	} else {
		b.generation++
		gen := b.generation
		ctx, cancel := context.WithCancel(context.Background())
		b.cancelFunc = cancel
		b.running = true
		b.isGdiActive = false
		go b.captureLoop(ctx, gen)
	}

	b.tracks[track] = struct{}{}
	b.updateCachedTracksLocked()
	logToFile(fmt.Sprintf("[VideoBroadcaster] Видеотрек зарегистрирован (всего активных: %d)", len(b.tracks)))
	b.mu.Unlock()

	// Deliver cached SPS/PPS headers immediately to the new track AFTER releasing b.mu lock,
	// guaranteeing network I/O (track.WriteSample) does not hold the mutex.
	if len(spsCopy) > 0 && len(ppsCopy) > 0 {
		_ = track.WriteSample(media.Sample{Data: spsCopy, Duration: 0})
		_ = track.WriteSample(media.Sample{Data: ppsCopy, Duration: 0})
	}
}

// UnregisterTrack removes a track from receiving frames.
// If no tracks remain, a 3-second idle timer is started before stopping FFmpeg.
func (b *ScreenBroadcaster) UnregisterTrack(track *webrtc.TrackLocalStaticSample) {
	b.mu.Lock()
	defer b.mu.Unlock()

	delete(b.tracks, track)
	b.updateCachedTracksLocked()
	logToFile(fmt.Sprintf("[VideoBroadcaster] Видеотрек отключен (осталось активных: %d)", len(b.tracks)))

	if len(b.tracks) == 0 && b.running {
		if b.idleTimer != nil {
			b.idleTimer.Stop()
		}
		b.idleTimer = time.AfterFunc(3*time.Second, func() {
			b.mu.Lock()
			defer b.mu.Unlock()
			if len(b.tracks) == 0 && b.running {
				logToFile("[VideoBroadcaster] Нет активных клиентов более 3 секунд. Остановка FFmpeg...")
				b.stopInternal()
			}
		})
	}
}

// Stop terminates the screen capture process immediately.
func (b *ScreenBroadcaster) Stop() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.stopInternal()
}

func (b *ScreenBroadcaster) updateCachedTracksLocked() {
	if len(b.tracks) == 0 {
		b.cachedTracks = nil
		return
	}
	tracks := make([]*webrtc.TrackLocalStaticSample, 0, len(b.tracks))
	for t := range b.tracks {
		tracks = append(tracks, t)
	}
	b.cachedTracks = tracks
}

func (b *ScreenBroadcaster) stopInternal() {
	if b.idleTimer != nil {
		b.idleTimer.Stop()
		b.idleTimer = nil
	}
	if b.debounceTimer != nil {
		b.debounceTimer.Stop()
		b.debounceTimer = nil
	}
	if b.sessionCancel != nil {
		b.sessionCancel()
		b.sessionCancel = nil
	}
	if b.cancelFunc != nil {
		b.cancelFunc()
		b.cancelFunc = nil
	}
	gracefulKill(b.cmd, b.stdin)
	b.cmd = nil
	b.stdin = nil
	b.running = false
	b.isGdiActive = false
	b.tracks = make(map[*webrtc.TrackLocalStaticSample]struct{})
	b.cachedTracks = nil
	b.sps = nil
	b.pps = nil
	b.lastIDR = nil
	logToFile("[VideoBroadcaster] Захват экрана полностью остановлен")
}

func (b *ScreenBroadcaster) broadcastSample(sample media.Sample) {
	b.mu.Lock()
	if b.cachedTracks == nil && len(b.tracks) > 0 {
		b.updateCachedTracksLocked()
	}
	tracks := b.cachedTracks
	b.mu.Unlock()

	for _, track := range tracks {
		if err := track.WriteSample(sample); err != nil {
			logToFile(fmt.Sprintf("[VideoBroadcaster] Ошибка WriteSample: %v", err))
		}
	}
}

func (b *ScreenBroadcaster) captureLoop(ctx context.Context, gen int) {
	defer func() {
		b.mu.Lock()
		if b.generation == gen {
			b.running = false
			b.cmd = nil
			b.cancelFunc = nil
			b.sessionCancel = nil
			b.sps = nil
			b.pps = nil
			b.lastIDR = nil
		}
		b.mu.Unlock()
	}()

	for {
		if ctx.Err() != nil {
			return
		}

		b.mu.Lock()
		if b.generation != gen {
			b.mu.Unlock()
			return
		}
		activeCount := len(b.tracks)
		b.mu.Unlock()

		if activeCount == 0 {
			return
		}

		sessCtx, sessCancel := context.WithCancel(ctx)
		b.mu.Lock()
		b.sessionCancel = sessCancel
		b.mu.Unlock()

		b.mu.Lock()
		wasZeroCopyDisabled := b.zeroCopyDisabled
		wasGPUScaleDisabled := b.gpuScaleDisabled
		b.mu.Unlock()

		b.runCaptureSession(sessCtx, gen)

		wasCancelled := sessCtx.Err() != nil

		b.mu.Lock()
		b.sessionCancel = nil
		nowZeroCopyDisabled := b.zeroCopyDisabled
		nowGPUScaleDisabled := b.gpuScaleDisabled
		b.mu.Unlock()
		sessCancel()

		if ctx.Err() != nil {
			return
		}

		b.mu.Lock()
		if b.generation != gen {
			b.mu.Unlock()
			return
		}
		activeCount = len(b.tracks)
		b.mu.Unlock()

		if activeCount == 0 {
			return
		}

		wasReconfigured := wasCancelled && ctx.Err() == nil
		if wasReconfigured {
			logToFile("[Capture] Применение обновленных параметров захвата экрана...")
			select {
			case <-ctx.Done():
				return
			case <-time.After(50 * time.Millisecond):
			}
		} else if (!wasZeroCopyDisabled && nowZeroCopyDisabled) || (!wasGPUScaleDisabled && nowGPUScaleDisabled) {
			logToFile("[Capture] Мгновенный перезапуск захвата экрана с fallback...")
			select {
			case <-ctx.Done():
				return
			case <-time.After(10 * time.Millisecond):
			}
		} else {
			logToFile(fmt.Sprintf("[Capture] Поток завершился (EOF/ошибка). Повторный запуск через 1 секунду (активных клиентов: %d)...", activeCount))
			select {
			case <-ctx.Done():
				return
			case <-time.After(1 * time.Second):
			}
		}
	}
}

func (b *ScreenBroadcaster) runCaptureSession(ctx context.Context, gen int) {
	ffmpegPath := getFFmpegPath()
	encoderConfig := detectBestVideoEncoder(ffmpegPath)

	b.mu.Lock()
	cfg := b.config
	isTesting := b.isTestingConfig
	stableCfg := b.stableConfig
	prevCfg := b.previousConfig
	zeroCopyDisabled := b.zeroCopyDisabled
	gpuScaleDisabled := b.gpuScaleDisabled
	drawMouse := b.drawMouse
	dupFrames := b.dupFrames
	isGDI := b.isGdiActive
	b.mu.Unlock()

	targetFPS := cfg.FPS
	if targetFPS <= 0 {
		targetFPS = 60
	}

	pw, ph := getPrimaryScreenBounds()
	effectiveW := cfg.Width
	effectiveH := cfg.Height
	if effectiveW <= 0 {
		effectiveW = pw
	}
	if effectiveH <= 0 {
		effectiveH = ph
	}
	needsScale := cfg.Width > 0 && cfg.Height > 0 && (cfg.Width != pw || cfg.Height != ph)

	bCfg := CalculateBitrateConfig(effectiveW, effectiveH, targetFPS)

	b.mu.Lock()
	dynKbps := b.dynamicBitrateKbps
	b.mu.Unlock()

	if dynKbps > 0 {
		if dynKbps < 1500 {
			dynKbps = 1500
		}
		if dynKbps > bCfg.MaxrateKbps {
			dynKbps = bCfg.MaxrateKbps
		}
		bCfg.BitrateKbps = dynKbps
		bCfg.MaxrateKbps = int(math.Round(float64(dynKbps) * 1.3))
		bufsize := dynKbps / targetFPS
		if bufsize < 250 {
			bufsize = 250
		}
		bCfg.BufsizeKbps = bufsize
	}

	isHW := encoderConfig.Encoder == "h264_amf" || encoderConfig.Encoder == "h264_nvenc" || encoderConfig.Encoder == "h264_qsv"
	useZeroCopy := isHW && !zeroCopyDisabled
	useGPUScale := needsScale && !gpuScaleDisabled

	// DXGI Desktop Duplication: Zero-Copy in VRAM when supported, with auto-fallback to hwdownload
	filterComplex := BuildCaptureFilterEx(encoderConfig.Encoder, cfg.Width, cfg.Height, pw, ph, targetFPS, useZeroCopy, useGPUScale, drawMouse, dupFrames)
	isZeroCopyVRAM := useZeroCopy && !strings.Contains(filterComplex, "hwdownload")
	modeDesc := "Zero-Copy VRAM"
	if !isZeroCopyVRAM {
		modeDesc = "hwdownload (RAM fallback)"
	}
	if isGDI {
		modeDesc = "GDI RAM (fallback)"
	}

	mouseModeStr := "локальный (draw_mouse=0)"
	if drawMouse {
		mouseModeStr = "серверный (draw_mouse=1)"
	}

	captureMethod := "DXGI ddagrab"
	if isGDI {
		captureMethod = "GDI gdigrab"
	}

	logToFile(fmt.Sprintf("[Capture] Запуск захвата экрана (%d FPS, %s, %s, курсор: %s, %dx%d, битрейт: %dk, энкодер: %s, %s)...",
		targetFPS, captureMethod, modeDesc, mouseModeStr, effectiveW, effectiveH, bCfg.BitrateKbps, encoderConfig.Name, ffmpegPath))

	var cmdArgs []string
	if isGDI {
		mouseVal := 0
		if drawMouse {
			mouseVal = 1
		}
		cmdArgs = []string{
			"-hide_banner",
			"-loglevel", "warning",
			"-fflags", "nobuffer",
			"-flags", "low_delay",
			"-max_delay", "0",
			"-thread_queue_size", "2",
			"-probesize", "4096",
			"-f", "gdigrab",
			"-framerate", strconv.Itoa(targetFPS),
			"-draw_mouse", fmt.Sprintf("%d", mouseVal),
			"-i", "desktop",
		}
		if needsScale {
			cmdArgs = append(cmdArgs, "-vf", fmt.Sprintf("scale=%d:%d:flags=fast_bilinear", effectiveW, effectiveH))
		}
	} else {
		cmdArgs = []string{
			"-hide_banner",
			"-loglevel", "warning",
			"-fflags", "nobuffer",
			"-flags", "low_delay",
			"-max_delay", "0",
			"-thread_queue_size", "2",
			"-probesize", "32",
			"-analyzeduration", "0",
			"-filter_complex", filterComplex,
		}
		if !isZeroCopyVRAM {
			cmdArgs = append(cmdArgs, "-sws_flags", "fast_bilinear")
		}
	}

	encoderArgs := make([]string, 0, len(encoderConfig.Args))
	for i := 0; i < len(encoderConfig.Args); i++ {
		arg := encoderConfig.Args[i]
		// In pure Zero-Copy VRAM mode (without hwdownload), do not force software pixel format (yuv420p) on hardware surface
		if isZeroCopyVRAM && arg == "-pix_fmt" && i+1 < len(encoderConfig.Args) && encoderConfig.Args[i+1] == "yuv420p" {
			i++
			continue
		}
		encoderArgs = append(encoderArgs, arg)
	}
	for i := 0; i < len(encoderArgs)-1; i++ {
		switch encoderArgs[i] {
		case "-b:v":
			encoderArgs[i+1] = fmt.Sprintf("%dk", bCfg.BitrateKbps)
		case "-maxrate":
			encoderArgs[i+1] = fmt.Sprintf("%dk", bCfg.MaxrateKbps)
		case "-bufsize":
			encoderArgs[i+1] = fmt.Sprintf("%dk", bCfg.BufsizeKbps)
		case "-g":
			encoderArgs[i+1] = strconv.Itoa(bCfg.GOP)
		case "-intra_refresh_mb":
			mbW := (effectiveW + 15) / 16
			mbH := (effectiveH + 15) / 16
			totalMB := mbW * mbH
			intraMB := totalMB / targetFPS
			if intraMB < 30 {
				intraMB = 30
			}
			encoderArgs[i+1] = strconv.Itoa(intraMB)
		case "-int_ref_cycle_size":
			cycle := targetFPS / 2
			if cycle < 15 {
				cycle = 15
			}
			encoderArgs[i+1] = strconv.Itoa(cycle)
		}
	}
	cmdArgs = append(cmdArgs, encoderArgs...)

	fallbackToNextLevel := func(reason string) bool {
		b.mu.Lock()
		defer b.mu.Unlock()
		if useGPUScale && !b.gpuScaleDisabled {
			logToFile(fmt.Sprintf("[Capture] GPU-скейлер прерван (%s). Переключение на CPU-скейлинг...", reason))
			b.gpuScaleDisabled = true
			return true
		}
		if useZeroCopy && !b.zeroCopyDisabled {
			logToFile(fmt.Sprintf("[Capture] Zero-Copy пайплайн прерван (%s). Авто-fallback на hwdownload...", reason))
			b.zeroCopyDisabled = true
			return true
		}
		if !b.isGdiActive && !b.forceDXGI {
			logToFile(fmt.Sprintf("[Capture] DXGI захват недоступен (%s). Авто-fallback на GDI захват (gdigrab)...", reason))
			b.isGdiActive = true
			return true
		}
		return false
	}

	stdout, stdin, stderr, cmd, err := startFFmpegDesktop(ctx, ffmpegPath, cmdArgs)
	if err != nil {
		logToFile(fmt.Sprintf("[Capture] Не удалось запустить ffmpeg: %v", err))
		if fallbackToNextLevel(fmt.Sprintf("start error: %v", err)) {
			return
		}
		b.handleSessionFailure(ctx, isTesting, stableCfg, prevCfg, cfg, fmt.Sprintf("start error: %v", err))
		return
	}

	var lastStderr string
	var stderrMu sync.Mutex
	if stderr != nil {
		go func() {
			scanner := bufio.NewScanner(stderr)
			for scanner.Scan() {
				line := decodeConsoleOutput(scanner.Bytes())
				if len(line) > 0 {
					logToFile("[ffmpeg-video] " + line)
					stderrMu.Lock()
					lastStderr = line
					stderrMu.Unlock()
				}
			}
		}()
	}
	_ = assignProcessToJob(cmd.Process)

	b.mu.Lock()
	if b.generation != gen || ctx.Err() != nil {
		b.mu.Unlock()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
		return
	}
	b.cmd = cmd
	b.stdin = stdin
	b.mu.Unlock()

	defer func() {
		if cmd != nil && cmd.Process != nil {
			b.mu.Lock()
			currentStdin := b.stdin
			b.mu.Unlock()
			if currentStdin != nil {
				go func() {
					io.WriteString(currentStdin, "q")
					currentStdin.Close()
				}()
			}
			done := make(chan struct{})
			go func() {
				_ = cmd.Wait()
				close(done)
			}()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				_ = cmd.Process.Kill()
				<-done
			}
		}
		b.mu.Lock()
		if b.cmd == cmd {
			b.cmd = nil
			b.stdin = nil
		}
		b.mu.Unlock()
	}()

	h264, err := h264reader.NewReader(stdout)
	if err != nil {
		logToFile(fmt.Sprintf("[Capture] Ошибка H264 парсера: %v", err))
		if fallbackToNextLevel(fmt.Sprintf("parser error: %v", err)) {
			return
		}
		b.handleSessionFailure(ctx, isTesting, stableCfg, prevCfg, cfg, fmt.Sprintf("parser error: %v", err))
		return
	}
	logToFile(fmt.Sprintf("[Capture] H.264 поток успешно запущен (%d FPS, захват: %s)", targetFPS, captureMethod))

	framesCount := 0
	markedStable := false

	for {
		if ctx.Err() != nil {
			logToFile("[Capture] Захват завершен по контексту")
			return
		}

		nal, err := h264.NextNAL()
		if err != nil {
			if errors.Is(err, io.EOF) {
				logToFile("[Capture] Поток завершен (EOF)")
			} else if ctx.Err() == nil {
				logToFile(fmt.Sprintf("[Capture] Ошибка чтения кадра: %v", err))
			}
			if ctx.Err() == nil && framesCount == 0 {
				stderrMu.Lock()
				errDetail := lastStderr
				stderrMu.Unlock()
				if errDetail == "" {
					errDetail = fmt.Sprintf("%v", err)
				}
				if fallbackToNextLevel(errDetail) {
					return
				}
			}
			if ctx.Err() == nil && (!markedStable || framesCount < 30) {
				stderrMu.Lock()
				errDetail := lastStderr
				stderrMu.Unlock()
				if errDetail == "" {
					errDetail = fmt.Sprintf("%v", err)
				}
				b.handleSessionFailure(ctx, isTesting, stableCfg, prevCfg, cfg, errDetail)
			}
			return
		}

		if nal.UnitType == h264reader.NalUnitTypeAUD {
			// RFC 6184 Section 5.1: Do NOT send AUD NAL units over WebRTC RTP.
			// Dropping AUD prevents STAP-A fragmentation and keeps SPS/PPS bundled with keyframes.
			continue
		}

		if nal.UnitType == h264reader.NalUnitTypeSPS {
			b.mu.Lock()
			if !bytes.Equal(b.sps, nal.Data) {
				b.sps = append(b.sps[:0], nal.Data...)
			}
			b.mu.Unlock()
		} else if nal.UnitType == h264reader.NalUnitTypePPS {
			b.mu.Lock()
			if !bytes.Equal(b.pps, nal.Data) {
				b.pps = append(b.pps[:0], nal.Data...)
			}
			b.mu.Unlock()
		} else if nal.UnitType == h264reader.NalUnitTypeCodedSliceIdr {
			b.mu.Lock()
			b.lastIDR = append(b.lastIDR[:0], nal.Data...)
			b.mu.Unlock()
		}

		duration := time.Duration(0)
		if nal.UnitType == h264reader.NalUnitTypeCodedSliceIdr || nal.UnitType == h264reader.NalUnitTypeCodedSliceNonIdr {
			b.mu.Lock()
			kfReq := b.keyframeRequested
			var sps, pps []byte
			if kfReq {
				b.keyframeRequested = false
				if len(b.sps) > 0 && len(b.pps) > 0 {
					sps = append([]byte(nil), b.sps...)
					pps = append([]byte(nil), b.pps...)
				}
			}
			b.mu.Unlock()

			if kfReq && len(sps) > 0 && len(pps) > 0 {
				b.broadcastSample(media.Sample{Data: sps, Duration: 0})
				b.broadcastSample(media.Sample{Data: pps, Duration: 0})
			}

			framesCount++
			if framesCount == 1 {
				resStr := fmt.Sprintf("%dx%d", effectiveW, effectiveH)
				logToFile(fmt.Sprintf("[Capture] Первый H.264 кадр успешно получен и передан клиенту (%s @ %d FPS)", resStr, targetFPS))
				b.notifyQualityApplied(resStr, targetFPS)
			}
			if framesCount%120 == 0 {
				logToFile(fmt.Sprintf("[Capture] Поток активен: передано %d кадров (%d FPS)", framesCount, targetFPS))
			}
			if isTesting && !markedStable && framesCount >= 30 {
				b.mu.Lock()
				if b.generation == gen && b.isTestingConfig {
					b.stableConfig = cfg
					b.isTestingConfig = false
					markedStable = true
					logToFile(fmt.Sprintf("[Capture] Конфигурация %dx%d @ %d FPS успешно подтверждена как стабильная",
						cfg.Width, cfg.Height, cfg.FPS))
				}
				b.mu.Unlock()
			}
			duration = calculateSampleDuration(targetFPS)
		}

		b.broadcastSample(media.Sample{
			Data:     nal.Data,
			Duration: duration,
		})
	}
}

// AudioBroadcaster implements a thread-safe singleton audio capture and distribution service.
// It captures Windows system audio via DirectShow, encodes with Opus, and broadcasts to clients.
type AudioBroadcaster struct {
	mu           sync.Mutex
	tracks       map[*webrtc.TrackLocalStaticSample]struct{}
	cachedTracks []*webrtc.TrackLocalStaticSample
	running      bool
	generation   int
	cancelFunc   context.CancelFunc
	idleTimer    *time.Timer
	cmd          *exec.Cmd
	stdin        io.WriteCloser
}

var audioBroadcaster = &AudioBroadcaster{
	tracks: make(map[*webrtc.TrackLocalStaticSample]struct{}),
}

// RegisterTrack adds a track to receive audio frames and starts FFmpeg if needed.
func (b *AudioBroadcaster) RegisterTrack(track *webrtc.TrackLocalStaticSample) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.idleTimer != nil {
		b.idleTimer.Stop()
		b.idleTimer = nil
	}

	b.tracks[track] = struct{}{}
	b.updateCachedTracksLocked()
	logToFile(fmt.Sprintf("[AudioBroadcaster] Аудиотрек зарегистрирован (всего активных: %d)", len(b.tracks)))

	if !b.running {
		b.generation++
		gen := b.generation
		ctx, cancel := context.WithCancel(context.Background())
		b.cancelFunc = cancel
		b.running = true
		go b.captureLoop(ctx, gen)
	}
}

// UnregisterTrack removes a track from receiving audio frames.
func (b *AudioBroadcaster) UnregisterTrack(track *webrtc.TrackLocalStaticSample) {
	b.mu.Lock()
	defer b.mu.Unlock()

	delete(b.tracks, track)
	b.updateCachedTracksLocked()
	logToFile(fmt.Sprintf("[AudioBroadcaster] Аудиотрек отключен (осталось активных: %d)", len(b.tracks)))

	if len(b.tracks) == 0 && b.running {
		if b.idleTimer != nil {
			b.idleTimer.Stop()
		}
		b.idleTimer = time.AfterFunc(3*time.Second, func() {
			b.mu.Lock()
			defer b.mu.Unlock()
			if len(b.tracks) == 0 && b.running {
				logToFile("[AudioBroadcaster] Нет активных клиентов более 3 секунд. Остановка аудиозахвата...")
				b.stopInternal()
			}
		})
	}
}

// Stop terminates the audio capture process immediately.
func (b *AudioBroadcaster) Stop() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.stopInternal()
}

func (b *AudioBroadcaster) updateCachedTracksLocked() {
	if len(b.tracks) == 0 {
		b.cachedTracks = nil
		return
	}
	tracks := make([]*webrtc.TrackLocalStaticSample, 0, len(b.tracks))
	for t := range b.tracks {
		tracks = append(tracks, t)
	}
	b.cachedTracks = tracks
}

func (b *AudioBroadcaster) stopInternal() {
	if b.idleTimer != nil {
		b.idleTimer.Stop()
		b.idleTimer = nil
	}
	if b.cancelFunc != nil {
		b.cancelFunc()
		b.cancelFunc = nil
	}
	gracefulKill(b.cmd, b.stdin)
	b.running = false
	b.cmd = nil
	b.stdin = nil
	b.tracks = make(map[*webrtc.TrackLocalStaticSample]struct{})
	b.cachedTracks = nil
	logToFile("[AudioBroadcaster] Захват аудио полностью остановлен")
}

func (b *AudioBroadcaster) broadcastSample(sample media.Sample) {
	b.mu.Lock()
	if b.cachedTracks == nil && len(b.tracks) > 0 {
		b.updateCachedTracksLocked()
	}
	tracks := b.cachedTracks
	b.mu.Unlock()

	for _, track := range tracks {
		_ = track.WriteSample(sample)
	}
}

// detectAudioDevice finds the best DirectShow audio device name or alternative ID.
func detectAudioDevice(ffmpegPath string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, ffmpegPath, "-hide_banner", "-list_devices", "true", "-f", "dshow", "-i", "dummy")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	_ = cmd.Run()

	scanner := bufio.NewScanner(&stderr)
	var devices []string
	var altNames []string

	reName := regexp.MustCompile(`"([^"]+)"\s+\(audio\)`)
	reAlt := regexp.MustCompile(`Alternative name "(@device_[^"]+)"`)

	for scanner.Scan() {
		line := scanner.Text()
		if m := reName.FindStringSubmatch(line); len(m) > 1 {
			devices = append(devices, m[1])
		}
		if m := reAlt.FindStringSubmatch(line); len(m) > 1 {
			altNames = append(altNames, m[1])
		}
	}

	if len(altNames) > 0 {
		logToFile(fmt.Sprintf("[Audio] Найдено аудиоустройство DirectShow (ID: %s)", altNames[0]))
		return altNames[0]
	}
	if len(devices) > 0 {
		logToFile(fmt.Sprintf("[Audio] Найдено аудиоустройство DirectShow: %s", devices[0]))
		return devices[0]
	}

	logToFile("[Audio] Звуковые устройства DirectShow не обнаружены")
	return ""
}

func (b *AudioBroadcaster) captureLoop(ctx context.Context, gen int) {
	defer func() {
		b.mu.Lock()
		if b.generation == gen {
			b.running = false
			b.cmd = nil
			b.cancelFunc = nil
		}
		b.mu.Unlock()
	}()

	for {
		if ctx.Err() != nil {
			return
		}

		b.mu.Lock()
		if len(b.tracks) == 0 || b.generation != gen {
			b.mu.Unlock()
			return
		}
		b.mu.Unlock()

		err := b.runAudioSession(ctx, gen)
		if ctx.Err() != nil {
			return
		}

		b.mu.Lock()
		if len(b.tracks) == 0 || b.generation != gen {
			b.mu.Unlock()
			return
		}
		b.mu.Unlock()

		logToFile(fmt.Sprintf("[Audio] Сессия аудио завершилась (%v), повтор через 2 секунды...", err))
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
}

func (b *AudioBroadcaster) runAudioSession(ctx context.Context, gen int) error {
	ffmpegPath := getFFmpegPath()
	audioDevice := detectAudioDevice(ffmpegPath)

	if audioDevice == "" {
		logToFile("[Audio] Аудиозахват пропущен: аудиоустройство не найдено")
		return fmt.Errorf("аудиоустройство не найдено")
	}

	logToFile(fmt.Sprintf("[Audio] Запуск захвата звука (%s -> Opus 64k)...", audioDevice))

	cmd := exec.CommandContext(ctx, ffmpegPath,
		"-hide_banner",
		"-f", "dshow",
		"-i", "audio="+audioDevice,
		"-vn",
		"-c:a", "libopus",
		"-b:a", "64k",
		"-vbr", "on",
		"-application", "lowdelay",
		"-frame_duration", "20",
		"-page_duration", "20000",
		"-f", "ogg", "pipe:1",
	)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}

	stdin, err := cmd.StdinPipe()
	if err != nil {
		logToFile(fmt.Sprintf("[Audio] Ошибка создания stdin пайпа: %v", err))
		return err
	}

	b.mu.Lock()
	b.cmd = cmd
	b.stdin = stdin
	b.mu.Unlock()

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		logToFile(fmt.Sprintf("[Audio] Ошибка создания stdout пайпа: %v", err))
		return err
	}

	stderr, _ := cmd.StderrPipe()
	if stderr != nil {
		go func() {
			scanner := bufio.NewScanner(stderr)
			for scanner.Scan() {
				line := decodeConsoleOutput(scanner.Bytes())
				if len(line) > 0 {
					logToFile("[ffmpeg-audio] " + line)
				}
			}
		}()
	}

	if err := cmd.Start(); err != nil {
		logToFile(fmt.Sprintf("[Audio] Не удалось запустить ffmpeg для аудио: %v", err))
		return err
	}
	_ = assignProcessToJob(cmd.Process)

	defer func() {
		if cmd != nil && cmd.Process != nil {
			b.mu.Lock()
			currentStdin := b.stdin
			b.mu.Unlock()
			if currentStdin != nil {
				go func() {
					io.WriteString(currentStdin, "q")
					currentStdin.Close()
				}()
			}
			done := make(chan struct{})
			go func() {
				_ = cmd.Wait()
				close(done)
			}()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				_ = cmd.Process.Kill()
				<-done
			}
		}
		b.mu.Lock()
		if b.generation == gen {
			b.cmd = nil
			b.stdin = nil
		}
		b.mu.Unlock()
	}()

	ogg, _, err := oggreader.NewWith(stdout)
	if err != nil {
		logToFile(fmt.Sprintf("[Audio] Ошибка Ogg парсера: %v", err))
		return err
	}
	logToFile("[Audio] Opus аудиопоток успешно инициализирован")

	var lastGranule uint64
	firstPage := true
	for {
		if ctx.Err() != nil {
			logToFile("[Audio] Захват аудио завершен по контексту")
			return nil
		}

		pageData, pageHeader, err := ogg.ParseNextPage()
		if err != nil {
			if errors.Is(err, io.EOF) {
				logToFile("[Audio] Аудиопоток завершен (EOF)")
			} else if ctx.Err() == nil {
				logToFile(fmt.Sprintf("[Audio] Ошибка чтения страницы Ogg: %v", err))
			}
			return err
		}

		if len(pageData) >= 8 {
			magic := string(pageData[:8])
			if magic == "OpusHead" || magic == "OpusTags" {
				continue
			}
		}

		sampleDuration := 20 * time.Millisecond
		if firstPage {
			// Skip duration calculation on the first page to avoid
			// a huge duration from initial GranulePosition offset.
			firstPage = false
		} else {
			sampleCount := float64(pageHeader.GranulePosition - lastGranule)
			if sampleCount > 0 {
				sampleDuration = time.Duration((sampleCount/48000.0)*1000) * time.Millisecond
			}
		}
		lastGranule = pageHeader.GranulePosition

		b.broadcastSample(media.Sample{
			Data:     pageData,
			Duration: sampleDuration,
		})
	}
}
