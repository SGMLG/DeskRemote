package main

import (
	"context"
	"fmt"
	"sync"

	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"
)

// PipelineConfig describes requested capture and encoding parameters for a VideoPipeline session.
type PipelineConfig struct {
	Width        int
	Height       int
	FPS          int
	Codec        string
	Preset       string
	DrawMouse    bool
	StaticVFR    bool
	MonitorIndex int
}

// VideoPipeline abstracts screen capture + video encoding behind a uniform contract,
// decoupling WebRTC streaming from the FFmpeg implementation ahead of the native DXGI/MFT pipeline (v3.0).
type VideoPipeline interface {
	Start(ctx context.Context, cfg PipelineConfig, onSample func(media.Sample)) error
	SetBitrate(kbps int) error
	ForceIDR() error
	SetDrawMouse(draw bool) error
	SetStaticVFR(enabled bool) error
	SetMonitor(outputIdx int) error
	Telemetry() VideoStreamTelemetry
	Stop() error
}

type pipelineSampleTrack struct {
	id       string
	onSample func(media.Sample)
}

func (t *pipelineSampleTrack) ID() string                { return t.id }
func (t *pipelineSampleTrack) RID() string               { return "" }
func (t *pipelineSampleTrack) StreamID() string          { return "deskremote-pipeline" }
func (t *pipelineSampleTrack) Kind() webrtc.RTPCodecType { return webrtc.RTPCodecTypeVideo }
func (t *pipelineSampleTrack) Bind(webrtc.TrackLocalContext) (webrtc.RTPCodecParameters, error) {
	return webrtc.RTPCodecParameters{}, nil
}
func (t *pipelineSampleTrack) Unbind(webrtc.TrackLocalContext) error { return nil }
func (t *pipelineSampleTrack) WriteSample(s media.Sample) error {
	if t.onSample != nil {
		t.onSample(s)
	}
	return nil
}

// FFmpegPipeline adapts the existing FFmpeg-backed ScreenBroadcaster to the VideoPipeline interface.
type FFmpegPipeline struct {
	mu          sync.Mutex
	broadcaster *ScreenBroadcaster
	activeTrack *pipelineSampleTrack
	stopWatch   func() bool
}

var _ VideoPipeline = (*FFmpegPipeline)(nil)

// NewFFmpegPipeline wraps broadcaster in a VideoPipeline adapter.
func NewFFmpegPipeline(b *ScreenBroadcaster) *FFmpegPipeline {
	if b == nil {
		b = broadcaster
	}
	return &FFmpegPipeline{broadcaster: b}
}

func (p *FFmpegPipeline) Start(ctx context.Context, cfg PipelineConfig, onSample func(media.Sample)) error {
	if err := p.SetMonitor(cfg.MonitorIndex); err != nil {
		return err
	}
	if cfg.Codec != "" {
		p.broadcaster.SetCodec(cfg.Codec)
	}
	p.broadcaster.SetDrawMouse(cfg.DrawMouse)
	p.broadcaster.SetAdaptiveFPS(cfg.StaticVFR)
	if cfg.Preset != "" {
		p.broadcaster.SetQualityPreset(cfg.Preset)
	}
	if cfg.Width > 0 && cfg.Height > 0 && cfg.FPS > 0 {
		p.broadcaster.UpdateQuality(cfg.Width, cfg.Height, cfg.FPS)
	}

	p.mu.Lock()
	if p.activeTrack != nil {
		old := p.activeTrack
		p.activeTrack = nil
		if p.stopWatch != nil {
			p.stopWatch()
			p.stopWatch = nil
		}
		p.mu.Unlock()
		p.broadcaster.UnregisterTrack(old)
		p.mu.Lock()
	}
	track := &pipelineSampleTrack{id: fmt.Sprintf("ffmpeg-pipeline-%p", p), onSample: onSample}
	p.activeTrack = track
	p.stopWatch = context.AfterFunc(ctx, func() {
		_ = p.Stop()
	})
	p.mu.Unlock()

	p.broadcaster.RegisterTrack(track)
	return nil
}

func (p *FFmpegPipeline) SetBitrate(kbps int) error {
	p.broadcaster.SetDynamicBitrate(kbps)
	return nil
}

func (p *FFmpegPipeline) ForceIDR() error {
	p.broadcaster.ForceKeyframe()
	return nil
}

func (p *FFmpegPipeline) SetDrawMouse(draw bool) error {
	p.broadcaster.SetDrawMouse(draw)
	return nil
}

func (p *FFmpegPipeline) SetStaticVFR(enabled bool) error {
	p.broadcaster.SetAdaptiveFPS(enabled)
	return nil
}

func (p *FFmpegPipeline) SetMonitor(outputIdx int) error {
	if outputIdx != 0 {
		return fmt.Errorf("monitor index %d is not supported by FFmpegPipeline (requires native DXGI pipeline)", outputIdx)
	}
	return nil
}

func (p *FFmpegPipeline) Telemetry() VideoStreamTelemetry {
	return p.broadcaster.GetVideoStreamTelemetry()
}

func (p *FFmpegPipeline) Stop() error {
	p.mu.Lock()
	track := p.activeTrack
	stopWatch := p.stopWatch
	p.activeTrack = nil
	p.stopWatch = nil
	p.mu.Unlock()
	if stopWatch != nil {
		stopWatch()
	}
	if track != nil {
		p.broadcaster.UnregisterTrack(track)
	}
	return nil
}
