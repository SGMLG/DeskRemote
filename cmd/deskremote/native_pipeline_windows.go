//go:build windows

package main

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/pion/webrtc/v4/pkg/media"
	"golang.org/x/sys/windows"
)

var (
	modAvrt                             = windows.NewLazySystemDLL("avrt.dll")
	procAvSetMmThreadCharacteristicsW   = modAvrt.NewProc("AvSetMmThreadCharacteristicsW")
	procAvRevertMmThreadCharacteristics = modAvrt.NewProc("AvRevertMmThreadCharacteristics")
)

func enableCaptureThreadMMCSS() func() {
	if procAvSetMmThreadCharacteristicsW.Find() != nil {
		return func() {}
	}
	for _, taskName := range []string{"Games", "Capture"} {
		ptr, err := windows.UTF16PtrFromString(taskName)
		if err != nil {
			continue
		}
		var taskIndex uint32
		handle, _, _ := procAvSetMmThreadCharacteristicsW.Call(uintptr(unsafe.Pointer(ptr)), uintptr(unsafe.Pointer(&taskIndex)))
		if handle != 0 {
			return func() {
				if procAvRevertMmThreadCharacteristics.Find() == nil {
					procAvRevertMmThreadCharacteristics.Call(handle)
				}
			}
		}
	}
	return func() {}
}

func nativeQualityVsSpeedForPreset(preset string) uint32 {
	switch preset {
	case "quality":
		return 55
	case "high":
		return 45
	case "balanced":
		return 35
	case "fast":
		return 28
	case "eco":
		return 15
	default:
		return 30
	}
}

var _ VideoPipeline = (*NativeVideoPipeline)(nil)

type nativeFrameSampleStat struct {
	at    time.Time
	bytes int
}

// NativeVideoPipeline implements VideoPipeline in Pure Go using NativeDXGICapturer
// and NativeMFEncoder with zero-restart runtime bitrate, cursor, VFR, and ForceIDR controls.
type NativeVideoPipeline struct {
	// Optional hooks and initial target override configured before Start().
	InitialBitrateKbps int
	OnFirstFrame       func(width, height, fps int)
	OnTelemetry        func(VideoStreamTelemetry)
	OnAccessUnitMeta   func(isKey bool, vps, sps, pps, lastIDR []byte, framesSinceIDR int, encodeDur time.Duration)

	drawMouse         atomic.Bool
	staticVFR         atomic.Bool
	monitorIdx        atomic.Int32
	forceIDRReq       atomic.Bool
	keyframeRequested atomic.Bool
	firstFrameSeen    atomic.Bool
	wakeCh            chan struct{}

	mu              sync.Mutex
	cfg             PipelineConfig
	capturer        *NativeDXGICapturer
	encoder         *NativeMFEncoder
	cancel          context.CancelFunc
	doneCh          chan struct{}
	running         bool
	exitErr         error
	telemetry       VideoStreamTelemetry
	nalCache        nalParamCache
	outputIntervals []float64
	encodeDurs      []float64
	recentFrames    []nativeFrameSampleStat
	lastOutputAt    time.Time
	framesEncoded   int
	dropFrames      int64
	dupFrames       int64
	activeKbps      int
	maxrateKbps     int
}

// NewNativeVideoPipeline constructs a NativeVideoPipeline ready to be started.
func NewNativeVideoPipeline() *NativeVideoPipeline {
	return &NativeVideoPipeline{
		wakeCh: make(chan struct{}, 1),
	}
}

func (p *NativeVideoPipeline) wakeLoop() {
	if p.wakeCh == nil {
		return
	}
	select {
	case p.wakeCh <- struct{}{}:
	default:
	}
}

func resolveNativeMonitor(monitorIdx int) (MonitorInfo, error) {
	monitors := EnumerateMonitors()
	if len(monitors) == 0 {
		monitors = RefreshMonitors()
	}
	for _, m := range monitors {
		if m.Index == monitorIdx {
			if (m.CaptureBackend != "" && m.CaptureBackend != "dxgi") || m.DDAGrabIndex < 0 {
				return m, fmt.Errorf("monitor %d requires GDI capture (%s)", monitorIdx, m.CaptureBackend)
			}
			return m, nil
		}
	}
	if monitorIdx == 0 && len(monitors) > 0 {
		m := monitors[0]
		if (m.CaptureBackend != "" && m.CaptureBackend != "dxgi") || m.DDAGrabIndex < 0 {
			return m, fmt.Errorf("monitor %d requires GDI capture (%s)", m.Index, m.CaptureBackend)
		}
		return m, nil
	}
	if len(monitors) == 0 {
		return MonitorInfo{Index: monitorIdx, DDAGrabIndex: monitorIdx, CaptureBackend: "dxgi"}, nil
	}
	return MonitorInfo{}, fmt.Errorf("monitor %d not found among %d active displays", monitorIdx, len(monitors))
}

func computeNativeBitrates(width, height, fps int, codec, preset string, overrideKbps int) (kbps, maxKbps, vbvKbps, gop int) {
	if preset == "" || preset == "auto" {
		preset = "fast"
	}
	br := CalculateBitrateConfigWithPreset(width, height, fps, preset)
	if strings.EqualFold(codec, "hevc") {
		br.BitrateKbps = br.BitrateKbps * 65 / 100
		br.MaxrateKbps = br.MaxrateKbps * 65 / 100
		if br.BitrateKbps < 500 {
			br.BitrateKbps = 500
		}
		if br.MaxrateKbps < br.BitrateKbps {
			br.MaxrateKbps = br.BitrateKbps * 5 / 4
		}
	}
	kbps = br.BitrateKbps
	maxKbps = br.MaxrateKbps
	if overrideKbps > 0 {
		kbps = overrideKbps
		maxKbps = kbps * 5 / 4
	}
	// NativeVideoPipeline uses NACK + explicit ForceIDR, so a 5s GOP avoids periodic IDR bursts.
	nativeGOP := fps * 5
	if nativeGOP < 120 {
		nativeGOP = 120
	} else if nativeGOP > 600 {
		nativeGOP = 600
	}
	return kbps, maxKbps, br.BufsizeKbps, nativeGOP
}

type nativeFramePacer struct {
	interval time.Duration
	nextSlot time.Time
}

func newNativeFramePacer(fps int) *nativeFramePacer {
	return &nativeFramePacer{
		interval: calculateSampleDuration(fps),
	}
}

func (p *nativeFramePacer) waitDuration(now time.Time) time.Duration {
	if p == nil || p.interval <= 0 || p.nextSlot.IsZero() || !now.Before(p.nextSlot) {
		return 0
	}
	d := p.nextSlot.Sub(now)
	if d > p.interval {
		d = p.interval
	}
	return d
}

func (p *nativeFramePacer) markFrame(now time.Time) {
	if p == nil || p.interval <= 0 {
		return
	}
	if p.nextSlot.IsZero() || now.Sub(p.nextSlot) > 2*p.interval {
		p.nextSlot = now.Add(p.interval)
		return
	}
	p.nextSlot = p.nextSlot.Add(p.interval)
}

func (p *nativeFramePacer) reset() {
	if p != nil {
		p.nextSlot = time.Time{}
	}
}

// Start initializes DXGI Desktop Duplication and Media Foundation hardware encoding on a locked OS thread.
func (p *NativeVideoPipeline) Start(ctx context.Context, cfg PipelineConfig, onSample func(media.Sample)) error {
	if onSample == nil {
		return fmt.Errorf("NativeVideoPipeline.Start: nil onSample callback")
	}
	if cfg.FPS <= 0 {
		cfg.FPS = 60
	}
	if strings.EqualFold(cfg.Codec, "hevc") || strings.EqualFold(cfg.Codec, "h265") {
		cfg.Codec = "hevc"
	} else {
		cfg.Codec = "h264"
	}
	if cfg.Preset == "" || cfg.Preset == "auto" {
		cfg.Preset = "fast"
	}

	mon, err := resolveNativeMonitor(cfg.MonitorIndex)
	if err != nil {
		return err
	}

	p.mu.Lock()
	if p.running {
		p.mu.Unlock()
		return fmt.Errorf("NativeVideoPipeline already running")
	}
	if p.wakeCh == nil {
		p.wakeCh = make(chan struct{}, 1)
	}
	loopCtx, cancel := context.WithCancel(ctx)
	doneCh := make(chan struct{})
	p.cfg = cfg
	p.cancel = cancel
	p.doneCh = doneCh
	p.running = true
	p.exitErr = nil
	p.nalCache = nalParamCache{}
	p.outputIntervals = nil
	p.encodeDurs = nil
	p.recentFrames = nil
	p.lastOutputAt = time.Time{}
	p.framesEncoded = 0
	p.dropFrames = 0
	p.dupFrames = 0
	p.firstFrameSeen.Store(false)
	p.forceIDRReq.Store(false)
	p.keyframeRequested.Store(false)
	p.drawMouse.Store(cfg.DrawMouse)
	p.staticVFR.Store(cfg.StaticVFR)
	p.monitorIdx.Store(int32(cfg.MonitorIndex))
	p.mu.Unlock()

	initErrCh := make(chan error, 1)
	go p.runThreadLoop(loopCtx, cfg, mon, onSample, initErrCh, doneCh)

	select {
	case initErr := <-initErrCh:
		if initErr != nil {
			cancel()
			<-doneCh
			return initErr
		}
		return nil
	case <-ctx.Done():
		cancel()
		<-doneCh
		return ctx.Err()
	}
}

func (p *NativeVideoPipeline) runThreadLoop(
	loopCtx context.Context,
	cfg PipelineConfig,
	mon MonitorInfo,
	onSample func(media.Sample),
	initErrCh chan<- error,
	doneCh chan struct{},
) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	cleanupMMCSS := enableCaptureThreadMMCSS()
	defer cleanupMMCSS()
	defer close(doneCh)

	cleanupCOM, comErr := coInitMTA()
	if comErr != nil {
		p.finishLoop(nil, nil, comErr)
		initErrCh <- comErr
		return
	}
	defer cleanupCOM()
	_ = attachThreadToInputDesktop()

	encErrCh := make(chan error, 8)
	baseFrameDur := time.Second / time.Duration(cfg.FPS)
	ddagrabIdx := mon.DDAGrabIndex
	if ddagrabIdx < 0 {
		ddagrabIdx = 0
	}

	buildEncoder := func(capDev *NativeDXGICapturer, overrideBitrate int) (*NativeMFEncoder, VideoStreamTelemetry, error) {
		outW, outH := capDev.OutputSize()
		kbps, maxKbps, vbvKbps, gop := computeNativeBitrates(outW, outH, cfg.FPS, cfg.Codec, cfg.Preset, overrideBitrate)

		enc, err := NewNativeMFEncoder(NativeMFConfig{
			D3D11Device:    capDev.D3D11Device(),
			AdapterLuid:    capDev.AdapterLuid(),
			Codec:          cfg.Codec,
			Width:          outW,
			Height:         outH,
			FPS:            cfg.FPS,
			BitrateKbps:    kbps,
			MaxrateKbps:    maxKbps,
			GOP:            gop,
			VBVBufferKbps:  vbvKbps,
			QualityVsSpeed: nativeQualityVsSpeedForPreset(cfg.Preset),
			OnFrame: func(raw []byte, isKey bool, encodeDur time.Duration) {
				p.handleEncodedFrame(raw, isKey, encodeDur, baseFrameDur, cfg.Codec, outW, outH, cfg.FPS, onSample)
			},
			OnError: func(err error) {
				select {
				case encErrCh <- err:
				default:
				}
			},
		})
		if err != nil {
			return nil, VideoStreamTelemetry{}, err
		}

		tel := VideoStreamTelemetry{
			Active:            true,
			Codec:             cfg.Codec,
			CaptureMethod:     "Native DXGI",
			Encoder:           enc.FriendlyName(),
			EncoderName:       enc.FriendlyName(),
			Preset:            cfg.Preset,
			Width:             outW,
			Height:            outH,
			FPS:               cfg.FPS,
			TargetBitrateKbps: kbps,
			MaxrateKbps:       maxKbps,
			VBVBufferKbps:     vbvKbps,
			ZeroCopy:          true,
			EncoderSpeed:      1.0,
			EncoderQueueLagMs: 0,
			IsHardwareEncoder: true,
			DupFrames:         !p.staticVFR.Load(),
		}
		return enc, tel, nil
	}

	openPair := func(overrideBitrate int) (*NativeDXGICapturer, *NativeMFEncoder, VideoStreamTelemetry, error) {
		capDev, err := NewNativeDXGICapturer(ddagrabIdx, mon.Left, mon.Top, cfg.Width, cfg.Height, cfg.FPS)
		if err != nil {
			return nil, nil, VideoStreamTelemetry{}, err
		}
		encDev, tel, err := buildEncoder(capDev, overrideBitrate)
		if err != nil {
			capDev.Close()
			return nil, nil, VideoStreamTelemetry{}, err
		}
		return capDev, encDev, tel, nil
	}

	capDev, encDev, initTel, err := openPair(p.InitialBitrateKbps)
	if err != nil {
		p.finishLoop(nil, nil, err)
		initErrCh <- err
		return
	}

	p.mu.Lock()
	p.capturer = capDev
	p.encoder = encDev
	p.activeKbps = initTel.TargetBitrateKbps
	p.maxrateKbps = initTel.MaxrateKbps
	p.telemetry = initTel
	p.mu.Unlock()

	if p.OnTelemetry != nil {
		p.OnTelemetry(initTel)
	}
	initErrCh <- nil

	var (
		finalErr   error
		tdrRetry   bool
		loopStart  = time.Now()
		framePacer = newNativeFramePacer(cfg.FPS)
	)
	timeoutMs := uint32(1000 / cfg.FPS)
	if timeoutMs < 8 {
		timeoutMs = 8
	} else if timeoutMs > 33 {
		timeoutMs = 33
	}

	defer func() {
		p.finishLoop(capDev, encDev, finalErr)
	}()

	for {
		if loopCtx.Err() != nil {
			finalErr = loopCtx.Err()
			return
		}

		select {
		case encErr := <-encErrCh:
			if encErr != nil && loopCtx.Err() == nil {
				finalErr = encErr
				return
			}
		default:
		}

		if !p.firstFrameSeen.Load() && time.Since(loopStart) > 2*time.Second {
			finalErr = errors.New("native MFT watchdog: no encoded frame within 2s")
			return
		}

		if !p.forceIDRReq.Load() {
			if wait := framePacer.waitDuration(time.Now()); wait > 500*time.Microsecond {
				waitTimer := time.NewTimer(wait)
				select {
				case <-loopCtx.Done():
					waitTimer.Stop()
					finalErr = loopCtx.Err()
					return
				case <-p.wakeCh:
					waitTimer.Stop()
					framePacer.reset()
				case <-waitTimer.C:
				}
			}
		}

		tex, _, timedOut, acqErr := capDev.AcquireFrameNV12(timeoutMs, p.drawMouse.Load())
		if acqErr != nil {
			if errors.Is(acqErr, errDXGIAccessLost) {
				_ = attachThreadToInputDesktop()
				refreshScreenBounds()
				if updated := RefreshMonitors(); len(updated) > 0 {
					for _, m := range updated {
						if m.Index == mon.Index {
							mon = m
							break
						}
					}
				}
				var (
					resChanged bool
					recErr     error
				)
				for attempt := 0; attempt < 5; attempt++ {
					resChanged, _, _, recErr = capDev.RecreateDuplication()
					if recErr == nil {
						break
					}
					select {
					case <-loopCtx.Done():
						finalErr = loopCtx.Err()
						return
					case <-time.After(50 * time.Millisecond):
					}
				}
				if recErr != nil {
					finalErr = recErr
					return
				}
				if resChanged && cfg.Width == 0 && cfg.Height == 0 {
					p.mu.Lock()
					curBitrate := p.activeKbps
					oldEnc := p.encoder
					p.encoder = nil
					p.nalCache = nalParamCache{}
					p.mu.Unlock()
					if oldEnc != nil {
						oldEnc.Close()
					}
					newEnc, newTel, encCreateErr := buildEncoder(capDev, curBitrate)
					if encCreateErr != nil {
						encDev = nil
						finalErr = encCreateErr
						return
					}
					encDev = newEnc
					p.mu.Lock()
					p.encoder = encDev
					p.activeKbps = newTel.TargetBitrateKbps
					p.maxrateKbps = newTel.MaxrateKbps
					p.telemetry.Width = newTel.Width
					p.telemetry.Height = newTel.Height
					p.telemetry.Encoder = newTel.Encoder
					p.telemetry.EncoderName = newTel.EncoderName
					p.mu.Unlock()
					if p.OnTelemetry != nil {
						p.OnTelemetry(p.Telemetry())
					}
				}
				framePacer.reset()
				continue
			}

			if errors.Is(acqErr, errDXGIDeviceRemoved) && !tdrRetry {
				tdrRetry = true
				logToFile("[NativePipeline] Зафиксирован DXGI/D3D11 DeviceRemoved (TDR), пересоздание DXGI+MFT...")
				p.mu.Lock()
				curBitrate := p.activeKbps
				oldEnc := p.encoder
				oldCap := p.capturer
				p.encoder = nil
				p.capturer = nil
				p.nalCache = nalParamCache{}
				p.mu.Unlock()
				if oldEnc != nil {
					oldEnc.Close()
				}
				if oldCap != nil {
					oldCap.Close()
				}
				encDev = nil
				capDev = nil

				select {
				case <-loopCtx.Done():
					finalErr = loopCtx.Err()
					return
				case <-time.After(150 * time.Millisecond):
				}

				newCap, newEnc, newTel, reinitErr := openPair(curBitrate)
				if reinitErr != nil {
					finalErr = reinitErr
					return
				}
				capDev = newCap
				encDev = newEnc
				p.mu.Lock()
				p.capturer = capDev
				p.encoder = encDev
				p.telemetry.Encoder = newTel.Encoder
				p.telemetry.EncoderName = newTel.EncoderName
				p.mu.Unlock()
				framePacer.reset()
				continue
			}

			finalErr = acqErr
			return
		}

		if timedOut {
			forced := p.forceIDRReq.Swap(false)
			cfr := !p.staticVFR.Load()
			needInitial := !p.firstFrameSeen.Load()
			if forced || cfr || needInitial {
				last := capDev.LastNV12Texture()
				if last != nil {
					if forced {
						_ = encDev.ForceIDR()
					}
					if subErr := encDev.SubmitNV12(last, 50); subErr != nil {
						if isTransientSubmitErr(subErr) {
							p.mu.Lock()
							p.dropFrames++
							p.mu.Unlock()
						} else if loopCtx.Err() == nil {
							finalErr = subErr
							return
						}
					} else {
						framePacer.markFrame(time.Now())
						if cfr && !forced {
							p.mu.Lock()
							p.dupFrames++
							p.mu.Unlock()
						}
					}
					continue
				}
			}
			framePacer.reset()
			timer := time.NewTimer(baseFrameDur)
			select {
			case <-loopCtx.Done():
				timer.Stop()
				finalErr = loopCtx.Err()
				return
			case <-p.wakeCh:
				timer.Stop()
			case <-timer.C:
			}
			continue
		}

		if tex != nil {
			if p.forceIDRReq.Swap(false) {
				_ = encDev.ForceIDR()
			}
			if subErr := encDev.SubmitNV12(tex, 50); subErr != nil {
				if isTransientSubmitErr(subErr) {
					p.mu.Lock()
					p.dropFrames++
					p.mu.Unlock()
					continue
				}
				if loopCtx.Err() == nil {
					finalErr = subErr
					return
				}
			}
			framePacer.markFrame(time.Now())
		}
	}
}

func isTransientSubmitErr(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "in-flight queue full") ||
		strings.Contains(msg, "timeout waiting for METransformNeedInput") ||
		strings.Contains(msg, "MFT not accepting input")
}

func (p *NativeVideoPipeline) handleEncodedFrame(
	raw []byte,
	isKey bool,
	encodeDur time.Duration,
	baseFrameDur time.Duration,
	codec string,
	outW, outH, fps int,
	onSample func(media.Sample),
) {
	now := time.Now()
	encMs := float64(encodeDur) / float64(time.Millisecond)

	p.mu.Lock()
	var elapsed time.Duration
	if !p.lastOutputAt.IsZero() {
		elapsed = now.Sub(p.lastOutputAt)
		appendTelemetryValue(&p.outputIntervals, float64(elapsed)/float64(time.Millisecond))
	}
	p.lastOutputAt = now
	if encMs > 0 {
		appendTelemetryValue(&p.encodeDurs, encMs)
	}
	p.framesEncoded++
	sampleDur := computeVFRSampleDuration(elapsed, baseFrameDur, !p.staticVFR.Load(), p.framesEncoded)
	sample, hasSlice, packedKey := packAccessUnitSample(codec, raw, &p.nalCache, &p.keyframeRequested, sampleDur)
	if !hasSlice {
		p.mu.Unlock()
		return
	}

	p.recentFrames = append(p.recentFrames, nativeFrameSampleStat{at: now, bytes: len(sample.Data)})
	cutoff := now.Add(-1 * time.Second)
	trimIdx := 0
	for trimIdx < len(p.recentFrames) && p.recentFrames[trimIdx].at.Before(cutoff) {
		trimIdx++
	}
	if trimIdx > 0 {
		p.recentFrames = p.recentFrames[trimIdx:]
	}
	var windowBytes int
	for _, st := range p.recentFrames {
		windowBytes += st.bytes
	}
	windowSpanSec := 1.0
	if len(p.recentFrames) > 1 {
		span := p.recentFrames[len(p.recentFrames)-1].at.Sub(p.recentFrames[0].at).Seconds()
		if span > 0.2 {
			windowSpanSec = span
		}
	}
	p.telemetry.Active = true
	p.telemetry.OutputSamples = len(p.outputIntervals)
	p.telemetry.FFmpegOutputIntervalP50Ms = telemetryPercentileMs(p.outputIntervals, 0.50)
	p.telemetry.FFmpegOutputIntervalP95Ms = telemetryPercentileMs(p.outputIntervals, 0.95)
	p.telemetry.CaptureEncodeP50Ms = telemetryPercentileMs(p.encodeDurs, 0.50)
	p.telemetry.CaptureEncodeP95Ms = telemetryPercentileMs(p.encodeDurs, 0.95)
	p.telemetry.EncoderActualFPS = float64(len(p.recentFrames)) / windowSpanSec
	p.telemetry.EncoderActualBitrateKbps = (float64(windowBytes) * 8.0 / 1000.0) / windowSpanSec
	p.telemetry.EncoderSpeed = 1.0
	p.telemetry.EncoderDropFrames = p.dropFrames
	p.telemetry.EncoderDupFrames = p.dupFrames
	p.telemetry.EncoderQueueLagMs = 0
	p.telemetry.DupFrames = !p.staticVFR.Load()
	p.telemetry.StaticIdle = false
	if p.activeKbps > 0 {
		p.telemetry.TargetBitrateKbps = p.activeKbps
		p.telemetry.MaxrateKbps = p.maxrateKbps
	}
	telSnapshot := p.telemetry

	var vpsCopy, spsCopy, ppsCopy, idrCopy []byte
	framesSinceIDR := p.nalCache.framesSinceIDR
	if len(p.nalCache.vps) > 0 {
		vpsCopy = append([]byte(nil), p.nalCache.vps...)
	}
	if len(p.nalCache.sps) > 0 {
		spsCopy = append([]byte(nil), p.nalCache.sps...)
	}
	if len(p.nalCache.pps) > 0 {
		ppsCopy = append([]byte(nil), p.nalCache.pps...)
	}
	if len(p.nalCache.lastIDR) > 0 {
		idrCopy = append([]byte(nil), p.nalCache.lastIDR...)
	}
	firstFrame := p.firstFrameSeen.CompareAndSwap(false, true)
	p.mu.Unlock()

	if firstFrame && p.OnFirstFrame != nil {
		p.OnFirstFrame(outW, outH, fps)
	}
	if p.OnAccessUnitMeta != nil {
		p.OnAccessUnitMeta(packedKey || isKey, vpsCopy, spsCopy, ppsCopy, idrCopy, framesSinceIDR, encodeDur)
	}
	if p.OnTelemetry != nil {
		p.OnTelemetry(telSnapshot)
	}
	onSample(sample)
}

// finishLoop always closes the encoder BEFORE closing the D3D11 capturer so MFT releases surfaces first.
func (p *NativeVideoPipeline) finishLoop(capDev *NativeDXGICapturer, encDev *NativeMFEncoder, err error) {
	p.mu.Lock()
	curEnc := p.encoder
	if curEnc == nil {
		curEnc = encDev
	}
	curCap := p.capturer
	if curCap == nil {
		curCap = capDev
	}
	p.encoder = nil
	p.capturer = nil
	p.running = false
	p.telemetry.Active = false
	p.exitErr = err
	p.mu.Unlock()

	if curEnc != nil {
		curEnc.Close()
	}
	if curCap != nil {
		curCap.Close()
	}
}

// Wait blocks until the pipeline loop exits and returns its exit error.
func (p *NativeVideoPipeline) Wait() error {
	p.mu.Lock()
	doneCh := p.doneCh
	exitErr := p.exitErr
	p.mu.Unlock()
	if doneCh != nil {
		<-doneCh
		p.mu.Lock()
		exitErr = p.exitErr
		p.mu.Unlock()
	}
	return exitErr
}

// SetBitrate updates the hardware MFT bitrate dynamically via ICodecAPI without restarting capture.
func (p *NativeVideoPipeline) SetBitrate(kbps int) error {
	if kbps <= 0 {
		return nil
	}
	maxKbps := kbps * 5 / 4
	p.mu.Lock()
	enc := p.encoder
	if enc != nil {
		p.activeKbps = kbps
		p.maxrateKbps = maxKbps
		p.telemetry.TargetBitrateKbps = kbps
		p.telemetry.MaxrateKbps = maxKbps
	}
	p.mu.Unlock()
	if enc == nil {
		return fmt.Errorf("native encoder not active")
	}
	return enc.SetBitrate(kbps, maxKbps)
}

// ForceIDR triggers an immediate keyframe on the next encoded frame, waking Static VFR idle waits.
func (p *NativeVideoPipeline) ForceIDR() error {
	p.forceIDRReq.Store(true)
	p.keyframeRequested.Store(true)
	p.wakeLoop()

	p.mu.Lock()
	enc := p.encoder
	p.mu.Unlock()
	if enc == nil {
		return fmt.Errorf("native encoder not active")
	}
	return enc.ForceIDR()
}

// SetDrawMouse toggles server cursor capture dynamically without restarting DXGI/MFT.
func (p *NativeVideoPipeline) SetDrawMouse(draw bool) error {
	p.drawMouse.Store(draw)
	return nil
}

// SetStaticVFR toggles Static VFR (skipping duplicate frames when screen is static) without restart.
func (p *NativeVideoPipeline) SetStaticVFR(enabled bool) error {
	p.staticVFR.Store(enabled)
	p.mu.Lock()
	p.telemetry.DupFrames = !enabled
	p.mu.Unlock()
	p.wakeLoop()
	return nil
}

// SetMonitor requests a monitor switch; changing DXGI output adapter/duplication requires reopening the session.
func (p *NativeVideoPipeline) SetMonitor(outputIdx int) error {
	if int(p.monitorIdx.Load()) == outputIdx {
		return nil
	}
	return fmt.Errorf("monitor change (%d -> %d) requires session reopen", p.monitorIdx.Load(), outputIdx)
}

// Telemetry returns a snapshot of the native pipeline telemetry metrics.
func (p *NativeVideoPipeline) Telemetry() VideoStreamTelemetry {
	p.mu.Lock()
	defer p.mu.Unlock()
	t := p.telemetry
	t.DupFrames = !p.staticVFR.Load()
	if t.Active && p.staticVFR.Load() && !p.lastOutputAt.IsZero() && time.Since(p.lastOutputAt) > time.Second {
		t.StaticIdle = true
	} else {
		t.StaticIdle = false
	}
	return t
}

// Stop cancels the capture loop and waits for clean MFT -> DXGI teardown.
func (p *NativeVideoPipeline) Stop() error {
	p.mu.Lock()
	cancel := p.cancel
	doneCh := p.doneCh
	p.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	p.wakeLoop()
	if doneCh != nil {
		<-doneCh
	}
	return nil
}
