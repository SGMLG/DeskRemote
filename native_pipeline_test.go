//go:build windows

package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/pion/webrtc/v4/pkg/media"
)

func TestCaptureEngineConfigNormalization(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", "auto"},
		{"auto", "auto"},
		{"  AUTO ", "auto"},
		{"native", "native"},
		{"NATIVE", "native"},
		{"ffmpeg", "ffmpeg"},
		{"  FFmpeg\t", "ffmpeg"},
		{"unknown-engine", "auto"},
	}
	for _, tc := range cases {
		if got := normalizeCaptureEngine(tc.in); got != tc.want {
			t.Fatalf("normalizeCaptureEngine(%q) = %q, want %q", tc.in, got, tc.want)
		}
		cfg := Config{CaptureEngine: tc.in}
		if got := cfg.GetCaptureEngine(); got != tc.want {
			t.Fatalf("Config{CaptureEngine:%q}.GetCaptureEngine() = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestFormatKeyframeStatusPayloadModes(t *testing.T) {
	cases := []struct {
		delivered bool
		mode      string
		want      string
	}{
		{true, "native_idr", `{"t":"keyframe_status","delivered":true,"mode":"native_idr"}`},
		{true, "cached_idr", `{"t":"keyframe_status","delivered":true,"mode":"cached_idr"}`},
		{false, "queued_worker", `{"t":"keyframe_status","delivered":false,"mode":"queued_worker"}`},
		{false, "queued_next_gop", `{"t":"keyframe_status","delivered":false,"mode":"queued_next_gop"}`},
	}
	for _, tc := range cases {
		if got := formatKeyframeStatusPayloadWithMode(tc.delivered, tc.mode); got != tc.want {
			t.Fatalf("formatKeyframeStatusPayloadWithMode(%v, %q) = %s, want %s", tc.delivered, tc.mode, got, tc.want)
		}
	}
	if got := formatKeyframeStatusPayload(true); got != `{"t":"keyframe_status","delivered":true,"mode":"cached_idr"}` {
		t.Fatalf("formatKeyframeStatusPayload(true) = %s", got)
	}
	if got := formatKeyframeStatusPayload(false); got != `{"t":"keyframe_status","delivered":false,"mode":"queued_next_gop"}` {
		t.Fatalf("formatKeyframeStatusPayload(false) = %s", got)
	}
}

func TestNativeFallbackAntiCrashloop(t *testing.T) {
	b := &ScreenBroadcaster{
		videoCodec:    "h264",
		captureEngine: "auto",
	}

	b.mu.Lock()
	// Failure >10s ago should age out and not combine with a recent single failure.
	oldT := time.Now().Add(-15 * time.Second)
	if demoted := b.recordNativePreStableFailureLocked(oldT, false); demoted {
		b.mu.Unlock()
		t.Fatalf("single aged failure should not demote")
	}
	now := time.Now()
	if demoted := b.recordNativePreStableFailureLocked(now, false); demoted {
		b.mu.Unlock()
		t.Fatalf("first recent failure alone should not demote when aged failure expired")
	}
	// Second recent failure within 10s must trigger auto fallback to FFmpeg.
	if demoted := b.recordNativePreStableFailureLocked(now.Add(2*time.Second), false); !demoted {
		b.mu.Unlock()
		t.Fatalf("expected 2 failures within 10s to demote auto mode to FFmpeg")
	}
	if !b.nativeFallbackActive || b.shouldUseNativeLocked() {
		b.mu.Unlock()
		t.Fatalf("expected nativeFallbackActive=true and shouldUseNativeLocked()=false after demotion")
	}
	b.mu.Unlock()

	// Resetting engine back to auto clears fallback.
	b.SetCaptureEngine("ffmpeg")
	b.SetCaptureEngine("auto")
	if b.IsNativeFallbackActive() {
		t.Fatalf("SetCaptureEngine should clear nativeFallbackActive")
	}

	// Immediate failure (e.g., GDI-only monitor) demotes in 1 strike in auto mode.
	b.mu.Lock()
	if demoted := b.recordNativePreStableFailureLocked(time.Now(), true); !demoted || !b.nativeFallbackActive {
		b.mu.Unlock()
		t.Fatalf("expected immediate fallback error to demote auto mode immediately")
	}
	b.mu.Unlock()

	// Explicit "native" mode must NEVER demote to FFmpeg even on repeated/immediate failures.
	b.SetCaptureEngine("native")
	b.mu.Lock()
	for i := 0; i < 4; i++ {
		if demoted := b.recordNativePreStableFailureLocked(time.Now(), true); demoted {
			b.mu.Unlock()
			t.Fatalf("explicit native mode must never demote to FFmpeg")
		}
	}
	if !b.shouldUseNativeLocked() {
		b.mu.Unlock()
		t.Fatalf("explicit native mode must still report shouldUseNativeLocked()=true")
	}
	b.mu.Unlock()
}

func TestNativePipelineLiveLifecycle(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping live NativeVideoPipeline test in -short mode")
	}
	if !hasNativeHardwareMFT("h264") {
		t.Skip("no hardware H.264 MFT available")
	}

	pipe := NewNativeVideoPipeline()
	firstFrameCh := make(chan struct{}, 1)
	keyframeCh := make(chan []byte, 32)
	sampleCh := make(chan media.Sample, 64)

	pipe.OnFirstFrame = func(w, h, fps int) {
		select {
		case firstFrameCh <- struct{}{}:
		default:
		}
	}
	pipe.OnAccessUnitMeta = func(isKey bool, _, _, _, _ []byte, _ int, _ time.Duration) {
		if isKey {
			select {
			case keyframeCh <- []byte{1}:
			default:
			}
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := PipelineConfig{
		Width:        1280,
		Height:       720,
		FPS:          60,
		Codec:        "h264",
		Preset:       "fast",
		DrawMouse:    true,
		StaticVFR:    false,
		MonitorIndex: 0,
	}

	if err := pipe.Start(ctx, cfg, func(s media.Sample) {
		select {
		case sampleCh <- s:
		default:
		}
	}); err != nil {
		msg := strings.ToLower(err.Error())
		if strings.Contains(msg, "access") || strings.Contains(msg, "887a0026") || strings.Contains(msg, "desktop") || strings.Contains(msg, "80070005") {
			t.Skipf("DXGI Desktop Duplication unavailable in current session (%v)", err)
		}
		t.Fatalf("NativeVideoPipeline.Start failed: %v", err)
	}

	select {
	case <-firstFrameCh:
	case <-time.After(3 * time.Second):
		_ = pipe.Stop()
		t.Fatalf("did not receive OnFirstFrame within 3s")
	}

	tel := pipe.Telemetry()
	if !tel.Active || tel.CaptureMethod != "Native DXGI" || !tel.ZeroCopy || !tel.IsHardwareEncoder || tel.EncoderQueueLagMs != 0 {
		_ = pipe.Stop()
		t.Fatalf("unexpected telemetry: %+v", tel)
	}
	t.Logf("Native telemetry: method=%s encoder=%s zeroCopy=%v hw=%v target=%dkbps",
		tel.CaptureMethod, tel.EncoderName, tel.ZeroCopy, tel.IsHardwareEncoder, tel.TargetBitrateKbps)

	// Zero-restart live control toggles.
	if err := pipe.SetDrawMouse(false); err != nil {
		_ = pipe.Stop()
		t.Fatalf("SetDrawMouse(false) failed: %v", err)
	}
	if err := pipe.SetStaticVFR(true); err != nil {
		_ = pipe.Stop()
		t.Fatalf("SetStaticVFR(true) failed: %v", err)
	}
	if err := pipe.SetBitrate(3200); err != nil {
		_ = pipe.Stop()
		t.Fatalf("SetBitrate(3200) failed: %v", err)
	}
	if got := pipe.Telemetry().TargetBitrateKbps; got != 3200 {
		_ = pipe.Stop()
		t.Fatalf("expected telemetry TargetBitrateKbps=3200 after SetBitrate, got %d", got)
	}

	// Drain keyframe channel, allow Static VFR idle sleep, then ForceIDR must wake and emit IDR.
drainKF:
	for {
		select {
		case <-keyframeCh:
		default:
			break drainKF
		}
	}
	time.Sleep(80 * time.Millisecond)
drainKF2:
	for {
		select {
		case <-keyframeCh:
		default:
			break drainKF2
		}
	}

	if err := pipe.ForceIDR(); err != nil {
		_ = pipe.Stop()
		t.Fatalf("ForceIDR failed: %v", err)
	}
	select {
	case <-keyframeCh:
	case <-time.After(2 * time.Second):
		_ = pipe.Stop()
		t.Fatalf("ForceIDR did not produce a keyframe in Static VFR mode within 2s")
	}

	stopDone := make(chan error, 1)
	go func() {
		stopDone <- pipe.Stop()
	}()
	select {
	case err := <-stopDone:
		if err != nil {
			t.Fatalf("pipe.Stop() returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("pipe.Stop() deadlocked / timed out after 2s")
	}
}
