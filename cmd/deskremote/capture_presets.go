package main

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// RTPOutboundMTU defines the optimal fixed MTU for RTP packetization (1200 bytes)
// to prevent IP fragmentation across WAN, VPN, and Cloudflare tunnels.
const RTPOutboundMTU = 1200

// QualityPreset defines encoding quality presets: "eco", "fast", "balanced", "high", "quality", or "auto".
type QualityPreset string

const (
	QualityPresetEco      QualityPreset = "eco"
	QualityPresetFast     QualityPreset = "fast"
	QualityPresetBalanced QualityPreset = "balanced"
	QualityPresetHigh     QualityPreset = "high"
	QualityPresetQuality  QualityPreset = "quality"
	QualityPresetAuto     QualityPreset = "auto"
)

// CaptureConfig specifies runtime video capture parameters (resolution and frame rate).
type CaptureConfig struct {
	Width  int
	Height int
	FPS    int
}

// VideoStreamTelemetry describes the active capture/encode profile and observed
// FFmpeg-to-WebRTC handoff timings. It is sent only to the connected session.
type VideoStreamTelemetry struct {
	Active                    bool    `json:"active"`
	Codec                     string  `json:"codec"`
	CaptureMethod             string  `json:"capture_method"`
	Encoder                   string  `json:"encoder"`
	EncoderName               string  `json:"encoder_name"`
	Preset                    string  `json:"preset"`
	Width                     int     `json:"width"`
	Height                    int     `json:"height"`
	FPS                       int     `json:"fps"`
	TargetBitrateKbps         int     `json:"target_bitrate_kbps"`
	MaxrateKbps               int     `json:"maxrate_kbps"`
	VBVBufferKbps             int     `json:"vbv_buffer_kbps"`
	DynamicEstimateKbps       int     `json:"dynamic_estimate_kbps"`
	ZeroCopy                  bool    `json:"zero_copy"`
	OutputSamples             int     `json:"output_samples"`
	FFmpegOutputIntervalP50Ms float64 `json:"ffmpeg_output_interval_p50_ms"`
	FFmpegOutputIntervalP95Ms float64 `json:"ffmpeg_output_interval_p95_ms"`
	TrackWriteP50Ms           float64 `json:"track_write_p50_ms"`
	TrackWriteP95Ms           float64 `json:"track_write_p95_ms"`
	EncoderActualFPS          float64 `json:"encoder_actual_fps"`
	EncoderSpeed              float64 `json:"encoder_speed"`
	EncoderDropFrames         int64   `json:"encoder_drop_frames"`
	EncoderDupFrames          int64   `json:"encoder_dup_frames"`
	EncoderActualBitrateKbps  float64 `json:"encoder_actual_bitrate_kbps"`
	EncoderQueueLagMs         float64 `json:"encoder_queue_lag_ms"`
	IsHardwareEncoder         bool    `json:"is_hardware"`
	DupFrames                 bool    `json:"dup_frames"`
	StaticIdle                bool    `json:"static_idle"`
	CaptureEncodeP50Ms        float64 `json:"capture_encode_p50_ms"`
	CaptureEncodeP95Ms        float64 `json:"capture_encode_p95_ms"`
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

// CalculateBitrateConfig returns optimal encoding parameters for given resolution and FPS using the active preset.
func CalculateBitrateConfig(width, height, fps int) BitrateConfig {
	return CalculateBitrateConfigWithPreset(width, height, fps, broadcaster.GetEffectiveQualityPreset())
}

// standardBitrateMatrix maps resolution heights to framerate-specific kbps bitrates.
var standardBitrateMatrix = map[int]map[int]int{
	720: {
		30:  2000,
		60:  4000,
		90:  5500,
		120: 7000,
		144: 8000,
		165: 9000,
	},
	900: {
		30:  3000,
		60:  5500,
		90:  7500,
		120: 9500,
		144: 11000,
		165: 12500,
	},
	1080: {
		30:  4500,
		60:  8000,
		90:  11000,
		120: 14000,
		144: 16500,
		165: 18500,
	},
	1440: {
		30:  8000,
		60:  14000,
		90:  20000,
		120: 25000,
		144: 29000,
		165: 33000,
	},
	2160: {
		30:  16000,
		60:  26000,
		90:  36000,
		120: 44000,
		144: 50000,
		165: 56000,
	},
}

// CalculateBitrateConfigWithPreset returns optimal encoding parameters for given resolution, FPS, and quality preset.
// Presets:
//   - "fast": Ultra-low latency, compact 1-frame buffer (min 250k), standard bitrate.
//   - "balanced": Golden ratio, ~2.5 frames buffer (min 400k), +15% bitrate.
//   - "quality": Pro Max visual fidelity, ~3.8 frames buffer (min 650k), +40% bitrate.
func CalculateBitrateConfigWithPreset(width, height, fps int, preset string) BitrateConfig {
	if fps <= 0 {
		fps = 60
	}
	if width <= 0 {
		width = 1920
	}
	if height <= 0 {
		height = 1080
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

	fpsMap := standardBitrateMatrix[bucketH]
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

	// Apply preset-specific bitrate tuning, VBV buffering and GOP sizing based on empirical benchmarks:
	// - "eco": Extreme bandwidth saving, -30% bitrate (min 1500k), 1.0-frame VBV buffer, 1.0s GOP.
	// - "fast": Lowest latency, compact 1.0-frame buffer (bitrate / fps, min 250k), standard 1.0s GOP.
	// - "balanced": Golden ratio, 2.2 frames buffer (min 380k), 1.5s GOP (reduces IDR bursts by 33%), +15% bitrate.
	// - "high": High fidelity, 3.0 frames buffer (min 500k), 1.5s GOP, +25% bitrate.
	// - "quality": Pro Max visual fidelity, 3.8 frames buffer (min 650k), 2.0s GOP (allocates saved IDR budget to text sharpness), +40% bitrate.
	var bufsize int
	var gop int
	switch preset {
	case "quality":
		bitrate = int(math.Round(float64(bitrate) * 1.40))
		if bitrate > 56000 {
			bitrate = 56000
		}
		bufsize = int(math.Round(float64(bitrate) / float64(fps) * 3.8))
		if bufsize < 650 {
			bufsize = 650
		}
		gop = int(math.Round(float64(fps) * 2.0))
	case "high":
		bitrate = int(math.Round(float64(bitrate) * 1.25))
		if bitrate > 56000 {
			bitrate = 56000
		}
		bufsize = int(math.Round(float64(bitrate) / float64(fps) * 3.0))
		if bufsize < 500 {
			bufsize = 500
		}
		gop = int(math.Round(float64(fps) * 1.5))
	case "balanced":
		bitrate = int(math.Round(float64(bitrate) * 1.15))
		if bitrate > 56000 {
			bitrate = 56000
		}
		bufsize = int(math.Round(float64(bitrate) / float64(fps) * 2.5))
		if bufsize < 400 {
			bufsize = 400
		}
		gop = int(math.Round(float64(fps) * 1.5))
	case "eco":
		bitrate = int(math.Round(float64(bitrate) * 0.70))
		if bitrate < 1500 {
			bitrate = 1500
		}
		bufsize = bitrate / fps
		if bufsize < 180 {
			bufsize = 180
		}
		gop = fps
	default: // "fast", "auto"
		bufsize = bitrate / fps
		if bufsize < 250 {
			bufsize = 250
		}
		gop = fps
	}

	if gop < 15 {
		gop = 15
	} else if gop > 240 {
		gop = 240
	}

	maxrateMultiplier := 1.5 - 0.25*float64(bitrate-2000)/float64(56000-2000)
	maxrate := int(math.Round(float64(bitrate) * maxrateMultiplier))

	return BitrateConfig{
		BitrateKbps: bitrate,
		MaxrateKbps: maxrate,
		BufsizeKbps: bufsize,
		GOP:         gop,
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
	return BuildCaptureFilterForMonitor(encoder, targetW, targetH, screenW, screenH, fps, zeroCopy, gpuScale, drawMouse, dupFrames, 0)
}

// BuildCaptureFilterForMonitor builds the FFmpeg filter complex string targeting the given DXGI ddagrab output index.
// For outputIdx <= 0 the output_idx option is omitted so the single-monitor filter stays byte-identical to default behavior.
func BuildCaptureFilterForMonitor(encoder string, targetW, targetH, screenW, screenH, fps int, zeroCopy bool, gpuScale bool, drawMouse bool, dupFrames bool, outputIdx int) string {
	mouseVal := 0
	if drawMouse {
		mouseVal = 1
	}
	dupStr := "true"
	if !dupFrames {
		dupStr = "false"
	}
	outputOpt := ""
	if outputIdx > 0 {
		outputOpt = fmt.Sprintf("output_idx=%d:", outputIdx)
	}
	base := fmt.Sprintf("ddagrab=%sframerate=%d:draw_mouse=%d:dup_frames=%s", outputOpt, fps, mouseVal, dupStr)
	needsScale := targetW > 0 && targetH > 0 && (targetW != screenW || targetH != screenH)

	if !zeroCopy {
		filter := base + ",hwdownload,format=bgra"
		if needsScale {
			filter += fmt.Sprintf(",scale=%d:%d:flags=fast_bilinear", targetW, targetH)
		}
		return filter
	}

	switch encoder {
	case "h264_amf", "hevc_amf":
		if !needsScale {
			return base
		}
		if gpuScale {
			return fmt.Sprintf("%s,vpp_amf=w=%d:h=%d", base, targetW, targetH)
		}
		return fmt.Sprintf("%s,hwdownload,format=bgra,scale=%d:%d:flags=fast_bilinear", base, targetW, targetH)

	case "h264_nvenc", "hevc_nvenc":
		if !needsScale {
			return fmt.Sprintf("%s,hwmap=derive_device=cuda", base)
		}
		if gpuScale {
			return fmt.Sprintf("%s,hwmap=derive_device=cuda,scale_cuda=%d:%d", base, targetW, targetH)
		}
		return fmt.Sprintf("%s,hwdownload,format=bgra,scale=%d:%d:flags=fast_bilinear", base, targetW, targetH)

	case "h264_qsv", "hevc_qsv":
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
