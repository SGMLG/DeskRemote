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
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/pion/webrtc/v4/pkg/media"
	"github.com/pion/webrtc/v4/pkg/media/h264reader"
	"golang.org/x/sys/windows"
)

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
	creationFlags := uint32(windows.CREATE_NO_WINDOW | windows.ABOVE_NORMAL_PRIORITY_CLASS)
	err := windows.CreateProcess(nil, windows.StringToUTF16Ptr(cmdLine), nil, nil, true, creationFlags, nil, nil, &si, &pi)
	windows.CloseHandle(hStdoutW)
	windows.CloseHandle(hStdinR)
	windows.CloseHandle(hStderrW)

	if err != nil {
		windows.CloseHandle(hStdoutR)
		windows.CloseHandle(hStdinW)
		windows.CloseHandle(hStderrR)
		return nil, nil, nil, nil, err
	}

	_ = windows.SetPriorityClass(pi.Process, windows.ABOVE_NORMAL_PRIORITY_CLASS)
	windows.CloseHandle(pi.Thread)
	proc, _ := os.FindProcess(int(pi.ProcessId))
	cmd := &exec.Cmd{Process: proc}

	stdout := os.NewFile(uintptr(hStdoutR), "stdout")
	stdin := os.NewFile(uintptr(hStdinW), "stdin")
	stderr := os.NewFile(uintptr(hStderrR), "stderr")

	go func() {
		defer windows.CloseHandle(pi.Process)

		done := make(chan struct{})
		go func() {
			select {
			case <-ctx.Done():
				if proc != nil {
					_ = proc.Kill()
				}
			case <-done:
			}
		}()

		_, _ = windows.WaitForSingleObject(pi.Process, windows.INFINITE)
		close(done)
	}()

	return stdout, stdin, stderr, cmd, nil
}






// ScreenBroadcaster implements a thread-safe singleton screen capture service.
// A single FFmpeg process captures the desktop and broadcasts frames to all active WebRTC tracks.
// When clients disconnect or reload (F5), a 3-second grace period prevents wasteful process restarts.
type ScreenBroadcaster struct {
	mu                     sync.Mutex
	tracks                 map[SampleWriterTrack]struct{}
	cachedTracks           []SampleWriterTrack
	atomicTracks           atomic.Pointer[[]SampleWriterTrack]
	running                bool
	generation             int
	cancelFunc             context.CancelFunc
	sessionCancel          context.CancelFunc
	idleTimer              *time.Timer
	cmd                    *exec.Cmd
	stdin                  io.WriteCloser
	debounceTimer          *time.Timer
	vps                    []byte
	sps                    []byte
	pps                    []byte
	config                 CaptureConfig
	stableConfig           CaptureConfig
	previousConfig         CaptureConfig
	isTestingConfig        bool
	fallbackListeners      map[int]func(oldRes string, oldFps int, errMsg string)
	nextListenerID         int
	appliedListeners       map[int]func(res string, fps int)
	nextAppliedID          int
	zeroCopyDisabled       bool
	gpuScaleDisabled       bool
	forceDXGI              bool
	isGdiActive            bool
	drawMouse              bool
	dupFrames              bool
	keyframeRequested      atomic.Bool
	lastIDR                []byte
	framesSinceIDR         int
	dynamicBitrateKbps     int // smoothed target for the next FFmpeg session
	bandwidthEstimateKbps  int // latest raw GCC estimate, kept for diagnostics
	lastBitrateChange      time.Time
	lastBitrateReconfigure time.Time
	bitrateRestartTimer    *time.Timer
	bitrateRestartTarget   int
	bitrateRestartGen      uint64
	lastIPCBWEstimateKbps  int
	lastIPCBWSentAt        time.Time
	externalSource         bool
	externalTelemetry      VideoStreamTelemetry
	hasExternalTelemetry   bool
	lastUserActivity       int64  // atomic UnixNano
	adaptiveFPS            bool   // Content-Adaptive Static FPS Clamping
	videoCodec             string // "h264" | "hevc"
	preferredCodec         string // "auto" | "hevc" | "h264"
	qualityPreset          string // "eco" | "fast" | "balanced" | "high" | "quality" | "auto"
	autoPresetTier         string // evaluated tier when qualityPreset == "auto"
	streamTelemetry        VideoStreamTelemetry
	outputFrameIntervals   []float64
	trackWriteDurations    []float64
	captureEncodeDurations []float64
	encoderActualFPS       float64
	encoderSpeed           float64
	encoderDropFrames      int64
	encoderDupFrames       int64
	encoderActualBitrate   float64
	encoderQueueLagMs      float64
	isHardwareEncoder      bool
	lastOutputFrameAt      time.Time
}

var (
	hasWorkerFrameHook atomic.Bool
	workerFrameHookMu  sync.RWMutex
	workerFrameHook    func(data []byte, duration time.Duration)
)

// SetWorkerFrameHook registers a callback invoked whenever ScreenBroadcaster emits a video sample.
func SetWorkerFrameHook(fn func(data []byte, duration time.Duration)) {
	workerFrameHookMu.Lock()
	workerFrameHook = fn
	hasWorkerFrameHook.Store(fn != nil)
	workerFrameHookMu.Unlock()
}

var broadcaster = &ScreenBroadcaster{
	tracks:            make(map[SampleWriterTrack]struct{}),
	config:            CaptureConfig{Width: 1920, Height: 1080, FPS: 60},
	stableConfig:      CaptureConfig{Width: 1920, Height: 1080, FPS: 60},
	fallbackListeners: make(map[int]func(oldRes string, oldFps int, errMsg string)),
	appliedListeners:  make(map[int]func(res string, fps int)),
	drawMouse:         false, // Ultra-low latency: local client cursor with draw_mouse=0
	dupFrames:         false, // Static VFR enabled by default on DXGI (forced true on GDI fallback)
	adaptiveFPS:       true,  // Content-Adaptive Static FPS Clamping (linked with !dupFrames)
	lastUserActivity:  time.Now().UnixNano(),
	videoCodec:        "h264",
	preferredCodec:    "auto",
	qualityPreset:     "auto",
}

func telemetryPercentileMs(values []float64, percentile float64) float64 {
	if len(values) == 0 {
		return 0
	}
	sorted := append([]float64(nil), values...)
	sort.Float64s(sorted)
	index := int(math.Ceil(percentile*float64(len(sorted)))) - 1
	if index < 0 {
		index = 0
	}
	if index >= len(sorted) {
		index = len(sorted) - 1
	}
	return sorted[index]
}

func appendTelemetryValue(values *[]float64, value float64) {
	*values = append(*values, value)
	if len(*values) > 120 {
		copy(*values, (*values)[len(*values)-120:])
		*values = (*values)[:120]
	}
}

// SetExternalTelemetry updates the cached video telemetry received from the interactive Session Worker via IPC.
func (b *ScreenBroadcaster) SetExternalTelemetry(metrics VideoStreamTelemetry) {
	b.mu.Lock()
	b.externalTelemetry = metrics
	b.hasExternalTelemetry = true
	b.mu.Unlock()
}

func (b *ScreenBroadcaster) GetVideoStreamTelemetry() VideoStreamTelemetry {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.externalSource && b.hasExternalTelemetry {
		metrics := b.externalTelemetry
		if b.bandwidthEstimateKbps > 0 {
			metrics.DynamicEstimateKbps = b.bandwidthEstimateKbps
		}
		return metrics
	}
	metrics := b.streamTelemetry
	metrics.Active = b.running && b.cmd != nil
	metrics.DynamicEstimateKbps = b.bandwidthEstimateKbps
	metrics.FFmpegOutputIntervalP50Ms = telemetryPercentileMs(b.outputFrameIntervals, 0.50)
	metrics.FFmpegOutputIntervalP95Ms = telemetryPercentileMs(b.outputFrameIntervals, 0.95)
	metrics.OutputSamples = len(b.outputFrameIntervals)
	metrics.TrackWriteP50Ms = telemetryPercentileMs(b.trackWriteDurations, 0.50)
	metrics.TrackWriteP95Ms = telemetryPercentileMs(b.trackWriteDurations, 0.95)

	// Stage 1 runtime encoder & pipeline metrics
	metrics.EncoderActualFPS = b.encoderActualFPS
	metrics.EncoderSpeed = b.encoderSpeed
	metrics.EncoderDropFrames = b.encoderDropFrames
	metrics.EncoderDupFrames = b.encoderDupFrames
	metrics.EncoderActualBitrateKbps = b.encoderActualBitrate
	metrics.EncoderQueueLagMs = b.encoderQueueLagMs
	metrics.IsHardwareEncoder = b.isHardwareEncoder
	if metrics.Active {
		metrics.DupFrames = b.streamTelemetry.DupFrames
		metrics.StaticIdle = !metrics.DupFrames && !b.lastOutputFrameAt.IsZero() && time.Since(b.lastOutputFrameAt) > 1000*time.Millisecond
	} else {
		metrics.DupFrames = b.dupFrames
		metrics.StaticIdle = false
	}
	metrics.CaptureEncodeP50Ms = telemetryPercentileMs(b.captureEncodeDurations, 0.50)
	metrics.CaptureEncodeP95Ms = telemetryPercentileMs(b.captureEncodeDurations, 0.95)
	return metrics
}

func (b *ScreenBroadcaster) updateEncoderRuntimeStats(fps, speed float64, drops, dups int64, bitrate, lagMs float64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.encoderActualFPS = fps
	b.encoderSpeed = speed
	b.encoderDropFrames = drops
	b.encoderDupFrames = dups
	b.encoderActualBitrate = bitrate
	b.encoderQueueLagMs = lagMs

	targetFPS := b.config.FPS
	if targetFPS <= 0 {
		targetFPS = 60
	}
	baseFrameMs := 1000.0 / float64(targetFPS)
	estCaptureEncode := baseFrameMs + lagMs
	if speed > 0 && speed < 1.0 {
		estCaptureEncode = (baseFrameMs / speed) + lagMs
	}
	appendTelemetryValue(&b.captureEncodeDurations, estCaptureEncode)
}

func (b *ScreenBroadcaster) setVideoStreamTelemetry(metrics VideoStreamTelemetry) {
	b.mu.Lock()
	b.streamTelemetry = metrics
	b.lastOutputFrameAt = time.Time{}
	b.outputFrameIntervals = nil
	b.trackWriteDurations = nil
	b.captureEncodeDurations = nil
	b.encoderActualFPS = 0
	b.encoderSpeed = 0
	b.encoderDropFrames = 0
	b.encoderDupFrames = 0
	b.encoderActualBitrate = 0
	b.encoderQueueLagMs = 0
	b.mu.Unlock()
}

func (b *ScreenBroadcaster) scheduleRestartLocked() {
	if b.debounceTimer != nil {
		b.debounceTimer.Stop()
	}
	// A manual quality/capture change supersedes any delayed bitrate-only restart.
	if b.bitrateRestartTimer != nil {
		b.bitrateRestartTimer.Stop()
		b.bitrateRestartTimer = nil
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
	if b.externalSource {
		b.mu.Unlock()
		if globalSessionMgr != nil {
			_ = globalSessionMgr.SendCursor(draw)
		}
		return
	}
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

// computeVFRSampleDuration returns wall-clock RTP sample duration clamped to [baseFrameDur/2, 2s]
// when Static VFR (dup_frames=false) is active after the initial frame; otherwise returns baseFrameDur.
func computeVFRSampleDuration(elapsed, baseFrameDur time.Duration, dupFrames bool, framesCount int) time.Duration {
	if dupFrames || framesCount <= 1 || elapsed <= 0 {
		return baseFrameDur
	}
	minDur := baseFrameDur / 2
	if minDur <= 0 {
		minDur = time.Millisecond
	}
	const maxDur = 2 * time.Second
	if elapsed < minDur {
		return minDur
	}
	if elapsed > maxDur {
		return maxDur
	}
	return elapsed
}

// computeEncoderQueueLagMs computes pipeline lag from FFmpeg -progress out_time_us counters.
// In Static VFR mode (dupFrames == false), stalled out_time_us or post-idle jumps >250ms re-anchor
// the clock and return 0 so static desktop pauses are never reported as encoder backlog.
func computeEncoderQueueLagMs(
	dupFrames bool,
	now, firstProgressTime, lastOutAdvanceAt time.Time,
	firstOutTimeUs, prevOutTimeUs, currentOutTimeUs int64,
) (lagMs float64, newFirstTime time.Time, newFirstOutUs int64, newLastAdvance time.Time) {
	newFirstTime = firstProgressTime
	newFirstOutUs = firstOutTimeUs
	newLastAdvance = lastOutAdvanceAt

	if !dupFrames {
		if currentOutTimeUs <= prevOutTimeUs {
			if currentOutTimeUs > 0 {
				return 0, now, currentOutTimeUs, lastOutAdvanceAt
			}
			return 0, firstProgressTime, firstOutTimeUs, lastOutAdvanceAt
		}
		if !lastOutAdvanceAt.IsZero() && now.Sub(lastOutAdvanceAt) > 250*time.Millisecond {
			return 0, now, currentOutTimeUs, now
		}
		newLastAdvance = now
	} else if currentOutTimeUs > prevOutTimeUs {
		newLastAdvance = now
	}

	if !newFirstTime.IsZero() && currentOutTimeUs > newFirstOutUs {
		elapsedWallMs := float64(now.Sub(newFirstTime).Milliseconds())
		elapsedStreamMs := float64(currentOutTimeUs-newFirstOutUs) / 1000.0
		lagMs = elapsedWallMs - elapsedStreamMs
		if lagMs < 0 {
			lagMs = 0
		}
	}
	return lagMs, newFirstTime, newFirstOutUs, newLastAdvance
}

// SetDupFrames configures whether DXGI ddagrab duplicates static frames to maintain exact frame rate.
// When false, FFmpeg ddagrab skips duplicate frames on static screens (-fps_mode vfr), cutting bitrate and GPU/CPU load.
func (b *ScreenBroadcaster) SetDupFrames(dup bool) {
	b.mu.Lock()
	if b.dupFrames == dup && b.adaptiveFPS == !dup {
		b.mu.Unlock()
		return
	}
	b.dupFrames = dup
	b.adaptiveFPS = !dup
	if b.externalSource {
		b.mu.Unlock()
		if globalSessionMgr != nil {
			_ = globalSessionMgr.SendDupFrames(dup)
		}
		logToFile(fmt.Sprintf("[Capture] Передача режима Static VFR в Worker IPC: dup_frames=%v", dup))
		return
	}
	if b.running || b.cmd != nil {
		b.scheduleRestartLocked()
	}
	logToFile(fmt.Sprintf("[Capture] Переключение режима дублирования кадров DXGI: dup_frames=%v (debounce)", dup))
	b.mu.Unlock()
}

// IsDupFrames returns whether DXGI dup_frames is enabled.
func (b *ScreenBroadcaster) IsDupFrames() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.dupFrames
}

// dynamicBitrateFloorLocked returns the codec- and resolution-aware minimum bitrate
// floor in kbps so desktop text remains legible even under GCC congestion.
// b.mu must be held by the caller.
func (b *ScreenBroadcaster) dynamicBitrateFloorLocked() int {
	pixels := b.config.Width * b.config.Height
	floor := 600
	if pixels >= 1920*1080 {
		floor = 1200
	} else if pixels >= 1280*720 {
		floor = 800
	}
	if b.videoCodec == "hevc" {
		floor = floor * 70 / 100
		if floor < 500 {
			floor = 500
		}
	}
	return floor
}

// bitrateCeilingLocked returns the codec-aware maximum configured by the current
// resolution, FPS and quality tier. b.mu must be held by the caller.
func (b *ScreenBroadcaster) bitrateCeilingLocked() int {
	width, height, fps := b.config.Width, b.config.Height, b.config.FPS
	preset := b.qualityPreset
	if preset == "" {
		preset = "fast"
	} else if preset == "auto" {
		preset = b.autoPresetTier
		if preset == "" {
			preset = "fast"
		}
	}
	ceiling := CalculateBitrateConfigWithPreset(width, height, fps, preset).MaxrateKbps
	if b.videoCodec == "hevc" {
		ceiling = ceiling * 65 / 100
	}
	floor := b.dynamicBitrateFloorLocked()
	if ceiling < floor {
		return floor
	}
	return ceiling
}

func relativeBitrateDelta(a, b int) float64 {
	if a <= 0 || b <= 0 {
		return 1
	}
	delta := a - b
	if delta < 0 {
		delta = -delta
	}
	return float64(delta) / float64(b)
}

func shouldReconfigureBitrate(targetKbps, activeKbps int) bool {
	if activeKbps <= 0 {
		return false
	}
	delta := relativeBitrateDelta(targetKbps, activeKbps)
	if targetKbps >= activeKbps {
		return delta >= 0.30
	}
	return delta >= 0.25
}

// queueBitrateReconfigureLocked converts a stable GCC target into an FFmpeg
// restart. A restart is deliberately rare: FFmpeg cannot change these encoder
// parameters reliably in place, and repeated restarts are worse than a brief
// mismatch between encoder rate and the WebRTC pacer. b.mu must be held.
func (b *ScreenBroadcaster) queueBitrateReconfigureLocked(targetKbps int, severeDrop bool) {
	if !b.running || b.externalSource || b.cmd == nil {
		return
	}

	activeKbps := b.streamTelemetry.TargetBitrateKbps
	if !shouldReconfigureBitrate(targetKbps, activeKbps) {
		if b.bitrateRestartTimer != nil {
			b.bitrateRestartTimer.Stop()
			b.bitrateRestartTimer = nil
			b.bitrateRestartGen++
		}
		return
	}

	now := time.Now()
	delay := 4 * time.Second
	if targetKbps < activeKbps {
		delay = 1500 * time.Millisecond
	}
	if !severeDrop && !b.lastBitrateReconfigure.IsZero() {
		cooldownRemaining := 25*time.Second - now.Sub(b.lastBitrateReconfigure)
		if cooldownRemaining > delay {
			delay = cooldownRemaining
		}
	}

	if b.bitrateRestartTimer != nil {
		if !severeDrop && relativeBitrateDelta(targetKbps, b.bitrateRestartTarget) < 0.10 {
			return
		}
		b.bitrateRestartTimer.Stop()
	}

	b.bitrateRestartGen++
	gen := b.bitrateRestartGen
	b.bitrateRestartTarget = targetKbps
	b.bitrateRestartTimer = time.AfterFunc(delay, func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.bitrateRestartGen != gen {
			return
		}
		b.bitrateRestartTimer = nil
		if !b.running || b.externalSource || b.cmd == nil {
			return
		}
		currentTarget := b.dynamicBitrateKbps
		if !shouldReconfigureBitrate(currentTarget, b.streamTelemetry.TargetBitrateKbps) {
			return
		}
		b.lastBitrateReconfigure = time.Now()
		logToFile(fmt.Sprintf("[GCC-BWE] Применение устойчивого целевого битрейта FFmpeg: %d -> %d kbps", b.streamTelemetry.TargetBitrateKbps, currentTarget))
		b.scheduleRestartLocked()
	})
}

// SetDynamicBitrate consumes the raw GCC estimate. It drops the encoder target
// quickly under congestion and raises it slowly after recovery. The raw value is
// retained separately so telemetry can distinguish network capacity from the
// bitrate of the currently running FFmpeg process.
func (b *ScreenBroadcaster) SetDynamicBitrate(kbps int) {
	b.mu.Lock()

	if kbps <= 0 {
		b.mu.Unlock()
		return
	}

	floor := b.dynamicBitrateFloorLocked()
	ceiling := b.bitrateCeilingLocked()
	if kbps < floor {
		kbps = floor
	}
	if kbps > ceiling {
		kbps = ceiling
	}

	oldEstimate := b.bandwidthEstimateKbps
	b.bandwidthEstimateKbps = kbps
	oldTarget := b.dynamicBitrateKbps
	if oldTarget == 0 {
		b.dynamicBitrateKbps = kbps
	} else if kbps < oldTarget {
		// Congestion must be handled quickly to keep the pacer queue short.
		b.dynamicBitrateKbps = int(math.Round(0.70*float64(kbps) + 0.30*float64(oldTarget)))
	} else {
		// Recover slowly to avoid oscillation when Wi-Fi capacity is variable.
		b.dynamicBitrateKbps = int(math.Round(0.18*float64(kbps) + 0.82*float64(oldTarget)))
	}
	if int(math.Abs(float64(kbps-b.dynamicBitrateKbps))) <= 2 {
		b.dynamicBitrateKbps = kbps
	}
	if b.dynamicBitrateKbps < floor {
		b.dynamicBitrateKbps = floor
	}
	if b.dynamicBitrateKbps > ceiling {
		b.dynamicBitrateKbps = ceiling
	}

	severeDrop := oldTarget > 0 && kbps*100 < oldTarget*60
	now := time.Now()
	forwardKbps := 0
	if b.externalSource {
		// Forward throttled raw GCC estimate so the interactive worker performs EWMA once
		// against its actual running FFmpeg bitrate (avoiding double smoothing).
		if severeDrop || b.lastIPCBWEstimateKbps == 0 ||
			now.Sub(b.lastIPCBWSentAt) >= 500*time.Millisecond ||
			relativeBitrateDelta(kbps, b.lastIPCBWEstimateKbps) >= 0.05 {
			b.lastIPCBWEstimateKbps = kbps
			b.lastIPCBWSentAt = now
			forwardKbps = kbps
		}
	} else {
		b.queueBitrateReconfigureLocked(b.dynamicBitrateKbps, severeDrop)
	}

	// Log significant raw GCC changes with rate limiting to avoid log flooding.
	if now.Sub(b.lastBitrateChange) >= 4*time.Second {
		if oldEstimate > 0 {
			if relativeBitrateDelta(kbps, oldEstimate) >= 0.25 {
				b.lastBitrateChange = now
				logToFile(fmt.Sprintf("[GCC-BWE] Оценка сети: %d -> %d kbps; целевой битрейт энкодера: %d kbps", oldEstimate, kbps, b.dynamicBitrateKbps))
			}
		} else {
			b.lastBitrateChange = now
			logToFile(fmt.Sprintf("[GCC-BWE] Начальная оценка сети: %d kbps; целевой битрейт энкодера: %d kbps", kbps, b.dynamicBitrateKbps))
		}
	}
	b.mu.Unlock()

	if forwardKbps > 0 && globalSessionMgr != nil {
		_ = globalSessionMgr.SendDynamicBitrate(forwardKbps)
	}
}

// GetDynamicBitrate returns the current dynamic bitrate in kbps, or 0 if unconfigured.
func (b *ScreenBroadcaster) GetDynamicBitrate() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.dynamicBitrateKbps
}

// RecordUserActivity timestamps the latest user input interaction (mouse movement, scroll, click, key press).
func (b *ScreenBroadcaster) RecordUserActivity() {
	atomic.StoreInt64(&b.lastUserActivity, time.Now().UnixNano())
}

// IsUserActive returns true if user interaction occurred within the specified timeout duration.
func (b *ScreenBroadcaster) IsUserActive(timeout time.Duration) bool {
	last := atomic.LoadInt64(&b.lastUserActivity)
	if last == 0 {
		return true // assume active if never recorded
	}
	return time.Since(time.Unix(0, last)) <= timeout
}

// SetAdaptiveFPS enables or disables Content-Adaptive Static FPS Clamping by toggling DXGI dup_frames (!enabled).
func (b *ScreenBroadcaster) SetAdaptiveFPS(enabled bool) {
	b.SetDupFrames(!enabled)
}

// IsAdaptiveFPS returns whether dynamic frame rate decimation during static scenes is enabled.
func (b *ScreenBroadcaster) IsAdaptiveFPS() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.adaptiveFPS
}


// buildAnnexBSample packs one or more raw NAL units (without start codes)
// into a single Annex-B byte slice using 4-byte start codes.
func buildAnnexBSample(nalus ...[]byte) []byte {
	total := 0
	for _, n := range nalus {
		if len(n) > 0 {
			total += 4 + len(n)
		}
	}
	if total == 0 {
		return nil
	}
	out := make([]byte, 0, total)
	for _, n := range nalus {
		if len(n) == 0 {
			continue
		}
		out = append(out, 0x00, 0x00, 0x00, 0x01)
		out = append(out, n...)
	}
	return out
}

// RequestKeyframe marks a keyframe request and broadcasts cached parameter sets + IDR
// ONLY when no P-frames have been emitted since that IDR (avoiding stale-reference artifacts).
func (b *ScreenBroadcaster) RequestKeyframe() {
	b.mu.Lock()
	if b.externalSource {
		b.mu.Unlock()
		if globalSessionMgr != nil {
			_ = globalSessionMgr.RequestKeyframe()
		}
		return
	}
	var sample []byte
	if b.framesSinceIDR == 0 && len(b.lastIDR) > 0 {
		b.keyframeRequested.Store(false)
		if b.videoCodec == "hevc" && len(b.vps) > 0 && len(b.sps) > 0 && len(b.pps) > 0 {
			sample = buildAnnexBSample(b.vps, b.sps, b.pps, b.lastIDR)
		} else if len(b.sps) > 0 && len(b.pps) > 0 {
			sample = buildAnnexBSample(b.sps, b.pps, b.lastIDR)
		}
	} else {
		b.keyframeRequested.Store(true)
	}
	b.mu.Unlock()

	if len(sample) > 0 {
		b.broadcastSample(media.Sample{Data: sample, Duration: 0})
	}
}

// ForceKeyframe requests an immediate IDR keyframe without restarting the capture pipeline.
func (b *ScreenBroadcaster) ForceKeyframe() {
	b.RequestKeyframe()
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
	b.dynamicBitrateKbps = 0
	b.bandwidthEstimateKbps = 0
	b.lastIPCBWEstimateKbps = 0
	if b.bitrateRestartTimer != nil {
		b.bitrateRestartTimer.Stop()
		b.bitrateRestartTimer = nil
		b.bitrateRestartGen++
	}
	if b.externalSource {
		b.mu.Unlock()
		if globalSessionMgr != nil {
			_ = globalSessionMgr.SendQuality(width, height, fps)
		}
		logToFile(fmt.Sprintf("[VideoBroadcaster] Передача параметров качества во внешнюю сессию: %dx%d @ %d FPS (было: %dx%d @ %d FPS)",
			width, height, fps, oldW, oldH, oldFPS))
		return
	}
	b.isTestingConfig = true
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

// SetCodec sets the active video codec ("h264" or "hevc") and schedules restart if needed.
func (b *ScreenBroadcaster) SetCodec(codec string) {
	b.mu.Lock()

	if codec != "hevc" && codec != "h264" {
		codec = "h264"
	}
	if b.videoCodec == codec {
		b.mu.Unlock()
		return
	}
	logToFile(fmt.Sprintf("[VideoBroadcaster] Переключение видеокодека: %s -> %s", b.videoCodec, codec))
	b.videoCodec = codec
	b.vps = nil
	b.sps = nil
	b.pps = nil
	b.lastIDR = nil
	b.framesSinceIDR = 0
	if b.externalSource {
		b.mu.Unlock()
		if globalSessionMgr != nil {
			_ = globalSessionMgr.SendCodec(codec)
		}
		return
	}
	if b.running {
		b.scheduleRestartLocked()
	}
	b.mu.Unlock()
}

// GetCodec returns the currently active video codec ("h264" or "hevc").
func (b *ScreenBroadcaster) GetCodec() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.videoCodec
}

// SetQualityPreset sets the active encoding quality preset ("eco", "fast", "balanced", "high", "quality", or "auto")
// and dynamically restarts the capture session if running.
func (b *ScreenBroadcaster) SetQualityPreset(preset string) {
	b.mu.Lock()

	switch preset {
	case "eco", "fast", "balanced", "high", "quality", "auto":
		// valid
	default:
		preset = "auto"
	}
	if b.qualityPreset == preset {
		b.mu.Unlock()
		return
	}
	oldPreset := b.qualityPreset
	if oldPreset == "" {
		oldPreset = "auto"
	}
	logToFile(fmt.Sprintf("[VideoBroadcaster] Переключение профиля качества: %s -> %s", oldPreset, preset))
	b.qualityPreset = preset

	if b.externalSource {
		b.mu.Unlock()
		if globalSessionMgr != nil {
			_ = globalSessionMgr.SendPreset(preset)
		}
		return
	}

	if b.running {
		b.scheduleRestartLocked()
	}
	b.mu.Unlock()
}

// GetQualityPreset returns the currently configured encoding quality preset ("eco", "fast", "balanced", "high", "quality", or "auto").
func (b *ScreenBroadcaster) GetQualityPreset() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.qualityPreset == "" {
		return "auto"
	}
	return b.qualityPreset
}

// GetEffectiveQualityPreset returns the concrete active preset used for FFmpeg encoding parameters.
func (b *ScreenBroadcaster) GetEffectiveQualityPreset() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	p := b.qualityPreset
	if p == "" {
		return "fast"
	}
	if p == "auto" {
		if b.autoPresetTier != "" {
			return b.autoPresetTier
		}
		return "fast"
	}
	return p
}

// SetAutoTier updates the dynamically evaluated quality tier and optional target FPS in "auto" mode.
func (b *ScreenBroadcaster) SetAutoTier(tier string, targetFPS int) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.qualityPreset != "auto" {
		return
	}

	switch tier {
	case "eco", "fast", "balanced", "high", "quality":
		// valid
	default:
		tier = "fast"
	}

	fpsChanged := targetFPS > 0 && b.config.FPS != targetFPS
	tierChanged := b.autoPresetTier != tier

	if !fpsChanged && !tierChanged {
		return
	}

	logToFile(fmt.Sprintf("[VideoBroadcaster] Автопилот адаптировал ступень: %s (был: %s), FPS: %d (был: %d)",
		tier, b.autoPresetTier, targetFPS, b.config.FPS))

	b.autoPresetTier = tier
	if targetFPS > 0 {
		b.config.FPS = targetFPS
	}

	if b.externalSource {
		if globalSessionMgr != nil {
			_ = globalSessionMgr.SendPreset(tier)
			if targetFPS > 0 {
				_ = globalSessionMgr.SendQuality(b.config.Width, b.config.Height, targetFPS)
			}
		}
		return
	}

	if b.running {
		b.scheduleRestartLocked()
	}
}

// RegisterTrack adds a track to receive screen capture frames and starts FFmpeg if needed.
func (b *ScreenBroadcaster) RegisterTrack(track SampleWriterTrack) {
	b.mu.Lock()

	if b.externalSource {
		b.tracks[track] = struct{}{}
		b.updateCachedTracksLocked()
		logToFile(fmt.Sprintf("[VideoBroadcaster] Видеотрек зарегистрирован (внешний источник, всего: %d)", len(b.tracks)))
		if len(b.tracks) == 1 && globalSessionMgr != nil {
			_ = globalSessionMgr.StartCapture()
		}
		b.mu.Unlock()
		return
	}

	needRestart := false
	if b.idleTimer != nil {
		b.idleTimer.Stop()
		b.idleTimer = nil
		// If idle timer was ticking, all previous clients had disconnected (e.g. page reload).
		// Restart FFmpeg capture loop so the client receives a fresh SPS/PPS and IDR keyframe at frame 0.
		if b.running {
			needRestart = true
		}
	}

	if needRestart {
		if b.cancelFunc != nil {
			b.cancelFunc()
		}
		if b.stdin != nil {
			_ = b.stdin.Close()
		}
		if b.cmd != nil && b.cmd.Process != nil {
			_ = b.cmd.Process.Kill()
		}
		b.running = false
	}

	var initSample []byte
	var vpsCopy, spsCopy, ppsCopy []byte
	if b.running {
		if b.framesSinceIDR == 0 && len(b.lastIDR) > 0 {
			if b.videoCodec == "hevc" && len(b.vps) > 0 && len(b.sps) > 0 && len(b.pps) > 0 {
				initSample = buildAnnexBSample(b.vps, b.sps, b.pps, b.lastIDR)
			} else if len(b.sps) > 0 && len(b.pps) > 0 {
				initSample = buildAnnexBSample(b.sps, b.pps, b.lastIDR)
			}
		} else {
			if len(b.vps) > 0 {
				vpsCopy = append([]byte(nil), b.vps...)
			}
			if len(b.sps) > 0 && len(b.pps) > 0 {
				spsCopy = append([]byte(nil), b.sps...)
				ppsCopy = append([]byte(nil), b.pps...)
			}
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

	// Deliver cached parameter sets (and IDR only if still at frame 0 of GOP) AFTER releasing b.mu lock,
	// guaranteeing network I/O (track.WriteSample) does not hold the mutex.
	if len(initSample) > 0 {
		_ = track.WriteSample(media.Sample{Data: initSample, Duration: 0})
	} else {
		if len(vpsCopy) > 0 {
			_ = track.WriteSample(media.Sample{Data: vpsCopy, Duration: 0})
		}
		if len(spsCopy) > 0 && len(ppsCopy) > 0 {
			_ = track.WriteSample(media.Sample{Data: spsCopy, Duration: 0})
			_ = track.WriteSample(media.Sample{Data: ppsCopy, Duration: 0})
		}
	}
}

// UnregisterTrack removes a track from receiving frames.
// If no tracks remain, a 3-second idle timer is started before stopping FFmpeg.
func (b *ScreenBroadcaster) UnregisterTrack(track SampleWriterTrack) {
	b.mu.Lock()
	defer b.mu.Unlock()

	delete(b.tracks, track)
	b.updateCachedTracksLocked()
	logToFile(fmt.Sprintf("[VideoBroadcaster] Видеотрек отключен (осталось активных: %d)", len(b.tracks)))

	if b.externalSource {
		if len(b.tracks) == 0 && globalSessionMgr != nil {
			if b.idleTimer != nil {
				b.idleTimer.Stop()
			}
			b.idleTimer = time.AfterFunc(3*time.Second, func() {
				b.mu.Lock()
				defer b.mu.Unlock()
				if len(b.tracks) == 0 && globalSessionMgr != nil {
					logToFile("[VideoBroadcaster] Нет активных клиентов более 3 секунд. Остановка захвата во внешней сессии...")
					_ = globalSessionMgr.StopCapture()
				}
			})
		}
		return
	}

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
		b.atomicTracks.Store(nil)
		return
	}
	tracks := make([]SampleWriterTrack, 0, len(b.tracks))
	for t := range b.tracks {
		tracks = append(tracks, t)
	}
	b.cachedTracks = tracks
	b.atomicTracks.Store(&tracks)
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
	if b.bitrateRestartTimer != nil {
		b.bitrateRestartTimer.Stop()
		b.bitrateRestartTimer = nil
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
	b.tracks = make(map[SampleWriterTrack]struct{})
	b.cachedTracks = nil
	b.atomicTracks.Store(nil)
	b.vps = nil
	b.sps = nil
	b.pps = nil
	b.lastIDR = nil
	b.framesSinceIDR = 0
	b.streamTelemetry = VideoStreamTelemetry{}
	b.outputFrameIntervals = nil
	b.trackWriteDurations = nil
	b.captureEncodeDurations = nil
	b.encoderActualFPS = 0
	b.encoderSpeed = 0
	b.encoderDropFrames = 0
	b.encoderDupFrames = 0
	b.encoderActualBitrate = 0
	b.encoderQueueLagMs = 0
	b.lastOutputFrameAt = time.Time{}
	logToFile("[VideoBroadcaster] Захват экрана полностью остановлен")
}

// SetExternalSource toggles whether ScreenBroadcaster receives frames externally (Worker IPC).
func (b *ScreenBroadcaster) SetExternalSource(ext bool) {
	b.mu.Lock()
	b.externalSource = ext
	b.mu.Unlock()
}

// BroadcastExternalSample pushes a sample from an external source (Worker IPC) to all connected WebRTC tracks.
func (b *ScreenBroadcaster) BroadcastExternalSample(sample media.Sample) {
	b.broadcastSample(sample)
}

// StartWorkerCapture starts the capture loop for the interactive session worker.
func (b *ScreenBroadcaster) StartWorkerCapture(ctx context.Context) {
	b.mu.Lock()
	if !b.running {
		b.generation++
		gen := b.generation
		b.cancelFunc = func() {}
		b.running = true
		b.isGdiActive = false
		go b.captureLoop(ctx, gen)
	}
	b.mu.Unlock()
}

func (b *ScreenBroadcaster) broadcastSample(sample media.Sample) {
	frameSample := sample.Duration > 0
	writeStarted := time.Now()
	if frameSample {
		b.mu.Lock()
		if !b.lastOutputFrameAt.IsZero() {
			interval := float64(writeStarted.Sub(b.lastOutputFrameAt)) / float64(time.Millisecond)
			appendTelemetryValue(&b.outputFrameIntervals, interval)
		}
		b.lastOutputFrameAt = writeStarted
		b.mu.Unlock()
	}

	if hasWorkerFrameHook.Load() {
		workerFrameHookMu.RLock()
		hook := workerFrameHook
		workerFrameHookMu.RUnlock()
		if hook != nil {
			hook(sample.Data, sample.Duration)
		}
	}

	tracksPtr := b.atomicTracks.Load()
	if tracksPtr == nil {
		return
	}
	for _, track := range *tracksPtr {
		if err := track.WriteSample(sample); err != nil {
			logToFile(fmt.Sprintf("[VideoBroadcaster] Ошибка WriteSample: %v", err))
		}
	}
	if frameSample {
		writeDuration := float64(time.Since(writeStarted)) / float64(time.Millisecond)
		b.mu.Lock()
		appendTelemetryValue(&b.trackWriteDurations, writeDuration)
		b.mu.Unlock()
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
			b.vps = nil
			b.sps = nil
			b.pps = nil
			b.lastIDR = nil
			b.framesSinceIDR = 0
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

		hasHook := hasWorkerFrameHook.Load()

		if activeCount == 0 && !hasHook {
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

		if activeCount == 0 && !hasWorkerFrameHook.Load() {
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
	activeCodec := b.GetCodec()
	var encoderConfig VideoEncoderConfig
	if activeCodec == "hevc" {
		encoderConfig = detectBestHEVCVideoEncoder(ffmpegPath)
	} else {
		encoderConfig = detectBestVideoEncoder(ffmpegPath)
	}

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
	if isGDI {
		dupFrames = true // GDI gdigrab has no duplicate-frame skipping; keep constant frame duplication
	}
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

	currentPreset := b.GetEffectiveQualityPreset()
	bCfg := CalculateBitrateConfigWithPreset(effectiveW, effectiveH, targetFPS, currentPreset)
	if activeCodec == "hevc" {
		// HEVC delivers ~35-40% higher compression efficiency at equivalent visual quality
		bCfg.BitrateKbps = bCfg.BitrateKbps * 65 / 100
		bCfg.MaxrateKbps = bCfg.MaxrateKbps * 65 / 100
		bCfg.BufsizeKbps = bCfg.BufsizeKbps * 65 / 100
	}

	b.mu.Lock()
	dynKbps := b.dynamicBitrateKbps
	dynFloor := b.dynamicBitrateFloorLocked()
	b.mu.Unlock()

	if dynKbps > 0 {
		if dynKbps < dynFloor {
			dynKbps = dynFloor
		}
		if dynKbps > bCfg.MaxrateKbps {
			dynKbps = bCfg.MaxrateKbps
		}
		bCfg.BitrateKbps = dynKbps
		bCfg.MaxrateKbps = int(math.Round(float64(dynKbps) * 1.25))

		var bufMul float64
		switch currentPreset {
		case "quality":
			bufMul = 3.8
		case "balanced":
			bufMul = 2.5
		default:
			bufMul = 1.5
		}
		bufsize := int(math.Round(float64(dynKbps) / float64(targetFPS) * bufMul))
		if bufsize < 250 {
			bufsize = 250
		}
		bCfg.BufsizeKbps = bufsize
	}

	isHW := encoderConfig.Encoder == "h264_amf" || encoderConfig.Encoder == "h264_nvenc" || encoderConfig.Encoder == "h264_qsv" ||
		encoderConfig.Encoder == "hevc_amf" || encoderConfig.Encoder == "hevc_nvenc" || encoderConfig.Encoder == "hevc_qsv"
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

	logToFile(fmt.Sprintf("[Capture] Запуск захвата экрана (%d FPS, %s, %s, кодек: %s, пресет: %s, курсор: %s, %dx%d, битрейт: %dk, энкодер: %s, %s)...",
		targetFPS, captureMethod, modeDesc, activeCodec, currentPreset, mouseModeStr, effectiveW, effectiveH, bCfg.BitrateKbps, encoderConfig.Name, ffmpegPath))

	var cmdArgs []string
	if isGDI {
		mouseVal := 0
		if drawMouse {
			mouseVal = 1
		}
		cmdArgs = []string{
			"-hide_banner",
			"-loglevel", "warning",
			"-progress", "pipe:2",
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
			"-progress", "pipe:2",
			"-fflags", "nobuffer",
			"-flags", "low_delay",
			"-max_delay", "0",
			"-thread_queue_size", "2",
			"-probesize", "32",
			"-analyzeduration", "0",
			"-filter_complex", filterComplex,
		}
		if !dupFrames {
			cmdArgs = append(cmdArgs, "-fps_mode", "vfr")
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
		case "-preset":
			if encoderConfig.Encoder == "h264_nvenc" || encoderConfig.Encoder == "hevc_nvenc" {
				switch currentPreset {
				case "quality":
					encoderArgs[i+1] = "p3"
				case "high", "balanced":
					encoderArgs[i+1] = "p2"
				default:
					encoderArgs[i+1] = "p1"
				}
			} else if encoderConfig.Encoder == "libx264" {
				switch currentPreset {
				case "quality":
					encoderArgs[i+1] = "fast"
				case "high":
					encoderArgs[i+1] = "faster"
				case "balanced":
					encoderArgs[i+1] = "veryfast"
				default:
					encoderArgs[i+1] = "ultrafast"
				}
			}
		case "-quality":
			if encoderConfig.Encoder == "h264_amf" || encoderConfig.Encoder == "hevc_amf" {
				switch currentPreset {
				case "quality":
					encoderArgs[i+1] = "quality"
				case "high", "balanced":
					encoderArgs[i+1] = "balanced"
				default:
					encoderArgs[i+1] = "speed"
				}
			}
		case "-spatial_aq":
			if currentPreset == "fast" || currentPreset == "eco" {
				encoderArgs[i+1] = "0"
			} else {
				encoderArgs[i+1] = "1"
			}
		case "-profile:v":
			if activeCodec == "hevc" {
				encoderArgs[i+1] = "main"
			} else if currentPreset == "fast" || currentPreset == "eco" {
				if encoderConfig.Encoder == "h264_amf" {
					encoderArgs[i+1] = "constrained_baseline"
				} else {
					encoderArgs[i+1] = "baseline"
				}
			} else {
				if encoderConfig.Encoder == "h264_amf" {
					encoderArgs[i+1] = "main"
				} else {
					encoderArgs[i+1] = "high"
				}
			}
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
			var currentFps float64
			var currentSpeed float64
			var currentDrop int64
			var currentDup int64
			var currentBitrate float64
			var currentOutTimeUs int64
			var prevOutTimeUs int64
			firstProgressTime := time.Time{}
			lastOutAdvanceAt := time.Time{}
			firstOutTimeUs := int64(0)

			for scanner.Scan() {
				line := decodeConsoleOutput(scanner.Bytes())
				trimmed := strings.TrimSpace(line)
				if len(trimmed) == 0 {
					continue
				}

				if strings.HasPrefix(trimmed, "fps=") {
					if v, err := strconv.ParseFloat(strings.TrimSpace(strings.TrimPrefix(trimmed, "fps=")), 64); err == nil {
						currentFps = v
					}
				} else if strings.HasPrefix(trimmed, "speed=") {
					sStr := strings.TrimSuffix(strings.TrimSpace(strings.TrimPrefix(trimmed, "speed=")), "x")
					if v, err := strconv.ParseFloat(sStr, 64); err == nil {
						currentSpeed = v
					}
				} else if strings.HasPrefix(trimmed, "drop_frames=") {
					if v, err := strconv.ParseInt(strings.TrimSpace(strings.TrimPrefix(trimmed, "drop_frames=")), 10, 64); err == nil {
						currentDrop = v
					}
				} else if strings.HasPrefix(trimmed, "dup_frames=") {
					if v, err := strconv.ParseInt(strings.TrimSpace(strings.TrimPrefix(trimmed, "dup_frames=")), 10, 64); err == nil {
						currentDup = v
					}
				} else if strings.HasPrefix(trimmed, "bitrate=") {
					bStr := strings.TrimSuffix(strings.TrimSpace(strings.TrimPrefix(trimmed, "bitrate=")), "kbits/s")
					if v, err := strconv.ParseFloat(bStr, 64); err == nil {
						currentBitrate = v
					}
				} else if strings.HasPrefix(trimmed, "out_time_us=") {
					if v, err := strconv.ParseInt(strings.TrimSpace(strings.TrimPrefix(trimmed, "out_time_us=")), 10, 64); err == nil {
						currentOutTimeUs = v
						if firstProgressTime.IsZero() && v > 0 {
							firstProgressTime = time.Now()
							firstOutTimeUs = v
						}
					}
				} else if strings.HasPrefix(trimmed, "progress=") {
					var lagMs float64
					lagMs, firstProgressTime, firstOutTimeUs, lastOutAdvanceAt = computeEncoderQueueLagMs(
						dupFrames,
						time.Now(),
						firstProgressTime,
						lastOutAdvanceAt,
						firstOutTimeUs,
						prevOutTimeUs,
						currentOutTimeUs,
					)
					prevOutTimeUs = currentOutTimeUs
					b.updateEncoderRuntimeStats(currentFps, currentSpeed, currentDrop, currentDup, currentBitrate, lagMs)
				} else if strings.HasPrefix(trimmed, "frame=") || strings.HasPrefix(trimmed, "total_size=") || strings.HasPrefix(trimmed, "out_time=") || strings.HasPrefix(trimmed, "out_time_ms=") || strings.HasPrefix(trimmed, "stream_") {
					// Known progress protocol keys, do not log to file
					continue
				} else {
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
	b.isHardwareEncoder = isHW
	b.mu.Unlock()
	b.setVideoStreamTelemetry(VideoStreamTelemetry{
		Active:            true,
		Codec:             activeCodec,
		CaptureMethod:     captureMethod,
		Encoder:           encoderConfig.Encoder,
		EncoderName:       encoderConfig.Name,
		Preset:            currentPreset,
		Width:             effectiveW,
		Height:            effectiveH,
		FPS:               targetFPS,
		TargetBitrateKbps: bCfg.BitrateKbps,
		MaxrateKbps:       bCfg.MaxrateKbps,
		VBVBufferKbps:     bCfg.BufsizeKbps,
		ZeroCopy:          isZeroCopyVRAM,
		IsHardwareEncoder: isHW,
		DupFrames:         dupFrames,
	})

	defer func() {
		if stdout != nil {
			_ = stdout.Close()
		}
		if stderr != nil {
			_ = stderr.Close()
		}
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

	if activeCodec == "hevc" {
		b.runHEVCReaderLoop(ctx, stdout, targetFPS, effectiveW, effectiveH, captureMethod, dupFrames, isTesting, gen, cfg, stableCfg, prevCfg, &stderrMu, &lastStderr, fallbackToNextLevel)
		return
	}

	h264, err := h264reader.NewReader(stdout)
	if err != nil {
		logToFile(fmt.Sprintf("[Capture] Ошибка H264 парсера: %v", err))
		if fallbackToNextLevel(fmt.Sprintf("parser error: %v", err)) {
			return
		}
		b.handleSessionFailure(ctx, isTesting, stableCfg, prevCfg, cfg, fmt.Sprintf("parser error: %v", err))
		return
	}
	logToFile(fmt.Sprintf("[Capture] H.264 поток успешно запущен (%d FPS, захват: %s, dup_frames=%v)", targetFPS, captureMethod, dupFrames))

	minStableFrames := 30
	if !dupFrames {
		minStableFrames = 1
	}
	baseFrameDur := calculateSampleDuration(targetFPS)
	var lastFrameWallTime time.Time
	framesCount := 0
	markedStable := false
	var pendingSPS, pendingPPS []byte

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
			if ctx.Err() == nil && (!markedStable || framesCount < minStableFrames) {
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
			pendingSPS = append(pendingSPS[:0], nal.Data...)
			continue
		} else if nal.UnitType == h264reader.NalUnitTypePPS {
			b.mu.Lock()
			if !bytes.Equal(b.pps, nal.Data) {
				b.pps = append(b.pps[:0], nal.Data...)
			}
			b.mu.Unlock()
			pendingPPS = append(pendingPPS[:0], nal.Data...)
			continue
		} else if nal.UnitType == h264reader.NalUnitTypeCodedSliceIdr {
			b.mu.Lock()
			b.lastIDR = append(b.lastIDR[:0], nal.Data...)
			b.framesSinceIDR = 0
			if len(pendingSPS) == 0 && len(b.sps) > 0 {
				pendingSPS = append(pendingSPS[:0], b.sps...)
			}
			if len(pendingPPS) == 0 && len(b.pps) > 0 {
				pendingPPS = append(pendingPPS[:0], b.pps...)
			}
			b.mu.Unlock()
			b.keyframeRequested.Store(false)
		} else if nal.UnitType == h264reader.NalUnitTypeCodedSliceNonIdr {
			b.mu.Lock()
			b.framesSinceIDR++
			if b.keyframeRequested.CompareAndSwap(true, false) {
				if len(pendingSPS) == 0 && len(b.sps) > 0 {
					pendingSPS = append(pendingSPS[:0], b.sps...)
				}
				if len(pendingPPS) == 0 && len(b.pps) > 0 {
					pendingPPS = append(pendingPPS[:0], b.pps...)
				}
			}
			b.mu.Unlock()
		}

		duration := time.Duration(0)
		sampleData := nal.Data
		if nal.UnitType == h264reader.NalUnitTypeCodedSliceIdr || nal.UnitType == h264reader.NalUnitTypeCodedSliceNonIdr {
			if len(pendingSPS) > 0 || len(pendingPPS) > 0 {
				sampleData = buildAnnexBSample(pendingSPS, pendingPPS, nal.Data)
				pendingSPS = pendingSPS[:0]
				pendingPPS = pendingPPS[:0]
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
			if isTesting && !markedStable && framesCount >= minStableFrames {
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
			nowFrame := time.Now()
			var elapsed time.Duration
			if !lastFrameWallTime.IsZero() {
				elapsed = nowFrame.Sub(lastFrameWallTime)
			}
			lastFrameWallTime = nowFrame
			duration = computeVFRSampleDuration(elapsed, baseFrameDur, dupFrames, framesCount)
		}

		b.broadcastSample(media.Sample{
			Data:     sampleData,
			Duration: duration,
		})
	}
}

func (b *ScreenBroadcaster) runHEVCReaderLoop(
	ctx context.Context,
	stdout io.Reader,
	targetFPS int,
	effectiveW, effectiveH int,
	captureMethod string,
	dupFrames bool,
	isTesting bool,
	gen int,
	cfg, stableCfg, prevCfg CaptureConfig,
	stderrMu *sync.Mutex,
	lastStderr *string,
	fallbackToNextLevel func(string) bool,
) {
	hevcReader, err := NewHEVCReader(stdout)
	if err != nil {
		logToFile(fmt.Sprintf("[Capture] Ошибка HEVC парсера: %v", err))
		if fallbackToNextLevel(fmt.Sprintf("hevc parser error: %v", err)) {
			return
		}
		b.handleSessionFailure(ctx, isTesting, stableCfg, prevCfg, cfg, fmt.Sprintf("hevc parser error: %v", err))
		return
	}
	logToFile(fmt.Sprintf("[Capture] HEVC поток успешно запущен (%d FPS, захват: %s, dup_frames=%v)", targetFPS, captureMethod, dupFrames))

	minStableFrames := 30
	if !dupFrames {
		minStableFrames = 1
	}
	baseFrameDur := calculateSampleDuration(targetFPS)
	var lastFrameWallTime time.Time
	framesCount := 0
	markedStable := false
	var pendingVPS, pendingSPS, pendingPPS []byte

	for {
		if ctx.Err() != nil {
			logToFile("[Capture] Захват завершен по контексту")
			return
		}

		nal, err := hevcReader.NextNAL()
		if err != nil {
			if errors.Is(err, io.EOF) {
				logToFile("[Capture] HEVC поток завершен (EOF)")
			} else if ctx.Err() == nil {
				logToFile(fmt.Sprintf("[Capture] Ошибка чтения HEVC кадра: %v", err))
			}
			if ctx.Err() == nil && framesCount == 0 {
				stderrMu.Lock()
				errDetail := *lastStderr
				stderrMu.Unlock()
				if errDetail == "" {
					errDetail = fmt.Sprintf("%v", err)
				}
				if fallbackToNextLevel(errDetail) {
					return
				}
			}
			if ctx.Err() == nil && (!markedStable || framesCount < minStableFrames) {
				stderrMu.Lock()
				errDetail := *lastStderr
				stderrMu.Unlock()
				if errDetail == "" {
					errDetail = fmt.Sprintf("%v", err)
				}
				b.handleSessionFailure(ctx, isTesting, stableCfg, prevCfg, cfg, errDetail)
			}
			return
		}

		if nal.UnitType == HEVC_NAL_AUD {
			// RFC 7798: Drop Access Unit Delimiter (NAL type 35)
			continue
		}

		isIRAP := nal.UnitType == HEVC_NAL_IDR_W_RADL || nal.UnitType == HEVC_NAL_IDR_N_LP || nal.UnitType == HEVC_NAL_CRA_NUT
		if nal.UnitType == HEVC_NAL_VPS {
			b.mu.Lock()
			if !bytes.Equal(b.vps, nal.Data) {
				b.vps = append(b.vps[:0], nal.Data...)
			}
			b.mu.Unlock()
			pendingVPS = append(pendingVPS[:0], nal.Data...)
			continue
		} else if nal.UnitType == HEVC_NAL_SPS {
			b.mu.Lock()
			if !bytes.Equal(b.sps, nal.Data) {
				b.sps = append(b.sps[:0], nal.Data...)
			}
			b.mu.Unlock()
			pendingSPS = append(pendingSPS[:0], nal.Data...)
			continue
		} else if nal.UnitType == HEVC_NAL_PPS {
			b.mu.Lock()
			if !bytes.Equal(b.pps, nal.Data) {
				b.pps = append(b.pps[:0], nal.Data...)
			}
			b.mu.Unlock()
			pendingPPS = append(pendingPPS[:0], nal.Data...)
			continue
		} else if isIRAP {
			b.mu.Lock()
			b.lastIDR = append(b.lastIDR[:0], nal.Data...)
			b.framesSinceIDR = 0
			if len(pendingVPS) == 0 && len(b.vps) > 0 {
				pendingVPS = append(pendingVPS[:0], b.vps...)
			}
			if len(pendingSPS) == 0 && len(b.sps) > 0 {
				pendingSPS = append(pendingSPS[:0], b.sps...)
			}
			if len(pendingPPS) == 0 && len(b.pps) > 0 {
				pendingPPS = append(pendingPPS[:0], b.pps...)
			}
			b.mu.Unlock()
			b.keyframeRequested.Store(false)
		} else if nal.UnitType <= 21 {
			b.mu.Lock()
			b.framesSinceIDR++
			if b.keyframeRequested.CompareAndSwap(true, false) {
				if len(pendingVPS) == 0 && len(b.vps) > 0 {
					pendingVPS = append(pendingVPS[:0], b.vps...)
				}
				if len(pendingSPS) == 0 && len(b.sps) > 0 {
					pendingSPS = append(pendingSPS[:0], b.sps...)
				}
				if len(pendingPPS) == 0 && len(b.pps) > 0 {
					pendingPPS = append(pendingPPS[:0], b.pps...)
				}
			}
			b.mu.Unlock()
		}

		duration := time.Duration(0)
		sampleData := nal.Data
		isSlice := nal.UnitType <= 21 // VCL NAL units in HEVC: 0 to 31 (0..21 are video slices)
		if isSlice {
			if len(pendingVPS) > 0 || len(pendingSPS) > 0 || len(pendingPPS) > 0 {
				sampleData = buildAnnexBSample(pendingVPS, pendingSPS, pendingPPS, nal.Data)
				pendingVPS = pendingVPS[:0]
				pendingSPS = pendingSPS[:0]
				pendingPPS = pendingPPS[:0]
			}

			framesCount++
			if framesCount == 1 {
				resStr := fmt.Sprintf("%dx%d", effectiveW, effectiveH)
				logToFile(fmt.Sprintf("[Capture] Первый HEVC кадр успешно получен и передан клиенту (%s @ %d FPS)", resStr, targetFPS))
				b.notifyQualityApplied(resStr, targetFPS)
			}
			if framesCount%120 == 0 {
				logToFile(fmt.Sprintf("[Capture] HEVC поток активен: передано %d кадров (%d FPS)", framesCount, targetFPS))
			}
			if isTesting && !markedStable && framesCount >= minStableFrames {
				b.mu.Lock()
				if b.generation == gen && b.isTestingConfig {
					b.stableConfig = cfg
					b.isTestingConfig = false
					markedStable = true
					logToFile(fmt.Sprintf("[Capture] Конфигурация %dx%d @ %d FPS (HEVC) успешно подтверждена как стабильная",
						cfg.Width, cfg.Height, cfg.FPS))
				}
				b.mu.Unlock()
			}
			nowFrame := time.Now()
			var elapsed time.Duration
			if !lastFrameWallTime.IsZero() {
				elapsed = nowFrame.Sub(lastFrameWallTime)
			}
			lastFrameWallTime = nowFrame
			duration = computeVFRSampleDuration(elapsed, baseFrameDur, dupFrames, framesCount)
		}

		b.broadcastSample(media.Sample{
			Data:     sampleData,
			Duration: duration,
		})
	}
}


