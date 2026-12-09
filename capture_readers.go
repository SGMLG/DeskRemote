package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/pion/webrtc/v4/pkg/media"
	"github.com/pion/webrtc/v4/pkg/media/h264reader"
)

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

func (b *ScreenBroadcaster) runH264ReaderLoop(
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
