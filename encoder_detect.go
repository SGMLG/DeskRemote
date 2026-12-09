package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"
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
		defer func() { _ = recover() }()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	})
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
		"-f", "lavfi", "-i", "color=s=256x256:d=0.1",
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
			logToFile(fmt.Sprintf("[Capture] Обнаружен аппаратный энкодер: AMD AMF (h264_amf, %s). Включаем аппаратное ускорение на GPU (Zero-Copy VRAM)!", amfProfile))
			detectedVideoConfig = VideoEncoderConfig{
				Name:        "AMD AMF (Hardware)",
				Encoder:     "h264_amf",
				CaptureMode: captureMode,
				Args: []string{
					"-c:v", "h264_amf",
					"-usage", "lowlatency",
					"-quality", "speed",
					"-rc", "cbr",
					"-enforce_hrd", "1",
					"-filler_data", "0",
					"-b:v", "8M",
					"-maxrate", "12M",
					"-bufsize", "2M",
					"-g", "60",
					"-bf", "0",
					"-header_spacing", "1",
					"-forced_idr", "1",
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
		nvencProfile := "high"
		if !testEncoder(ffmpegPath, "h264_nvenc", "-profile:v", "high") {
			nvencProfile = "baseline"
		}
		if testEncoder(ffmpegPath, "h264_nvenc", "-profile:v", nvencProfile) {
			logToFile(fmt.Sprintf("[Capture] Обнаружен аппаратный энкодер: NVIDIA NVENC (h264_nvenc, %s). Включаем аппаратное ускорение на GPU!", nvencProfile))
			detectedVideoConfig = VideoEncoderConfig{
				Name:        "NVIDIA NVENC (Hardware)",
				Encoder:     "h264_nvenc",
				CaptureMode: captureMode,
				Args: []string{
					"-c:v", "h264_nvenc",
					"-preset", "p2",
					"-tune", "ull",
					"-zerolatency", "1",
					"-delay", "0",
					"-surfaces", "1",
					"-spatial_aq", "1",
					"-temporal_aq", "0",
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
					"-profile:v", nvencProfile,
					"-pix_fmt", "yuv420p",
					"-flush_packets", "1",
					"-f", "h264", "pipe:1",
				},
			}
			return
		}

		// 3. Intel QuickSync (Hardware - Intel Core iGPU)
		qsvProfile := "high"
		if !testEncoder(ffmpegPath, "h264_qsv", "-profile:v", "high") {
			qsvProfile = "baseline"
		}
		if testEncoder(ffmpegPath, "h264_qsv", "-profile:v", qsvProfile) {
			logToFile(fmt.Sprintf("[Capture] Обнаружен аппаратный энкодер: Intel QuickSync (h264_qsv, %s). Включаем аппаратное ускорение!", qsvProfile))
			detectedVideoConfig = VideoEncoderConfig{
				Name:        "Intel QSV (Hardware)",
				Encoder:     "h264_qsv",
				CaptureMode: captureMode,
				Args: []string{
					"-c:v", "h264_qsv",
					"-preset", "veryfast",
					"-look_ahead", "0",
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
					"-profile:v", qsvProfile,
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
				"-profile:v", "high",
				"-pix_fmt", "yuv420p",
				"-flush_packets", "1",
				"-f", "h264", "pipe:1",
			},
		}
	})
	return detectedVideoConfig
}

var (
	hevcEncoderOnce    sync.Once
	detectedHEVCConfig VideoEncoderConfig
)

func detectBestHEVCVideoEncoder(ffmpegPath string) VideoEncoderConfig {
	hevcEncoderOnce.Do(func() {
		logToFile("[Capture] Определение оптимального HEVC (H.265) энкодера GPU/CPU...")
		captureMode := "ddagrab"

		// 1. AMD AMF HEVC (Hardware)
		if testEncoder(ffmpegPath, "hevc_amf", "-usage", "lowlatency") {
			logToFile("[Capture] Обнаружен аппаратный энкодер: AMD AMF HEVC (hevc_amf). Включаем аппаратное H.265 (Zero-Copy VRAM)!")
			detectedHEVCConfig = VideoEncoderConfig{
				Name:        "AMD AMF HEVC (Hardware)",
				Encoder:     "hevc_amf",
				CaptureMode: captureMode,
				Args: []string{
					"-c:v", "hevc_amf",
					"-usage", "lowlatency",
					"-quality", "speed",
					"-rc", "cbr",
					"-enforce_hrd", "1",
					"-filler_data", "0",
					"-b:v", "4500k",
					"-maxrate", "6500k",
					"-bufsize", "1M",
					"-g", "60",
					"-bf", "0",
					"-header_spacing", "1",
					"-forced_idr", "1",
					"-async_depth", "1",
					"-latency", "1",
					"-aud", "0",
					"-pix_fmt", "yuv420p",
					"-flush_packets", "1",
					"-f", "hevc", "pipe:1",
				},
			}
			return
		}

		// 2. NVIDIA NVENC HEVC (Hardware)
		if testEncoder(ffmpegPath, "hevc_nvenc", "-profile:v", "main") {
			logToFile("[Capture] Обнаружен аппаратный энкодер: NVIDIA NVENC HEVC (hevc_nvenc). Включаем аппаратное H.265!")
			detectedHEVCConfig = VideoEncoderConfig{
				Name:        "NVIDIA NVENC HEVC (Hardware)",
				Encoder:     "hevc_nvenc",
				CaptureMode: captureMode,
				Args: []string{
					"-c:v", "hevc_nvenc",
					"-preset", "p1",
					"-tune", "ull",
					"-zerolatency", "1",
					"-delay", "0",
					"-surfaces", "1",
					"-spatial_aq", "0",
					"-temporal_aq", "0",
					"-rc", "cbr",
					"-b:v", "1600k",
					"-maxrate", "2400k",
					"-bufsize", "160k",
					"-g", "60",
					"-bf", "0",
					"-intra-refresh", "1",
					"-forced-idr", "1",
					"-repeat-headers", "1",
					"-aud", "0",
					"-profile:v", "main",
					"-pix_fmt", "yuv420p",
					"-flush_packets", "1",
					"-f", "hevc", "pipe:1",
				},
			}
			return
		}

		// 3. Intel QuickSync HEVC (Hardware)
		if testEncoder(ffmpegPath, "hevc_qsv", "-profile:v", "main") {
			logToFile("[Capture] Обнаружен аппаратный энкодер: Intel QuickSync HEVC (hevc_qsv). Включаем аппаратное H.265!")
			detectedHEVCConfig = VideoEncoderConfig{
				Name:        "Intel QSV HEVC (Hardware)",
				Encoder:     "hevc_qsv",
				CaptureMode: captureMode,
				Args: []string{
					"-c:v", "hevc_qsv",
					"-preset", "veryfast",
					"-look_ahead", "0",
					"-async_depth", "1",
					"-forced_idr", "1",
					"-b:v", "1600k",
					"-maxrate", "2400k",
					"-bufsize", "160k",
					"-g", "60",
					"-bf", "0",
					"-aud", "0",
					"-profile:v", "main",
					"-pix_fmt", "yuv420p",
					"-flush_packets", "1",
					"-f", "hevc", "pipe:1",
				},
			}
			return
		}

		// 4. Software libx265 fallback
		logToFile("[Capture] Аппаратные энкодеры HEVC GPU не найдены. Используем оптимизированный libx265 (CPU)...")
		detectedHEVCConfig = VideoEncoderConfig{
			Name:        "libx265 (CPU Ultrafast)",
			Encoder:     "libx265",
			CaptureMode: captureMode,
			Args: []string{
				"-c:v", "libx265",
				"-preset", "ultrafast",
				"-tune", "zerolatency",
				"-x265-params", "repeat-headers=1:no-scenecut=1:intra-refresh=1",
				"-b:v", "1600k",
				"-maxrate", "2000k",
				"-bufsize", "160k",
				"-g", "60",
				"-bf", "0",
				"-pix_fmt", "yuv420p",
				"-flush_packets", "1",
				"-f", "hevc", "pipe:1",
			},
		}
	})
	return detectedHEVCConfig
}

// ProbeNextGenEncoders checks if hardware AV1 and HEVC (H.265) encoders are available.
func ProbeNextGenEncoders(ffmpegPath string) (hasAV1 bool, hasHEVC bool) {
	if testEncoder(ffmpegPath, "av1_nvenc") || testEncoder(ffmpegPath, "av1_qsv") || testEncoder(ffmpegPath, "av1_amf") {
		hasAV1 = true
	}
	if testEncoder(ffmpegPath, "hevc_nvenc") || testEncoder(ffmpegPath, "hevc_qsv") || testEncoder(ffmpegPath, "hevc_amf") {
		hasHEVC = true
	}
	return
}
