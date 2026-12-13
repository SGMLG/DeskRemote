//go:build windows

package main

import (
	"bytes"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"
)

func TestNativeMFStructABISizes(t *testing.T) {
	if got := unsafe.Sizeof(winVariant{}); got != 24 {
		t.Fatalf("winVariant sizeof = %d, want 24", got)
	}
	if got := unsafe.Sizeof(mftOutputDataBuffer{}); got != 32 {
		t.Fatalf("mftOutputDataBuffer sizeof = %d, want 32", got)
	}
	if got := unsafe.Sizeof(mftRegisterTypeInfo{}); got != 32 {
		t.Fatalf("mftRegisterTypeInfo sizeof = %d, want 32", got)
	}
	if got := unsafe.Sizeof(mftOutputStreamInfo{}); got != 12 {
		t.Fatalf("mftOutputStreamInfo sizeof = %d, want 12", got)
	}
}

func TestNativeMFSplitAnnexBNALsAndEmitHEVC(t *testing.T) {
	// Mixed 4-byte and 3-byte Annex-B start codes with VPS, SPS, PPS, and multi-slice IDR.
	vps := []byte{0x40, 0x01, 0x0c, 0x01} // type 32 (VPS)
	sps := []byte{0x42, 0x01, 0x01, 0x60} // type 33 (SPS)
	pps := []byte{0x44, 0x01, 0xc1, 0x73} // type 34 (PPS)
	idrSlice1 := []byte{0x26, 0x01, 0xaf, 0x11} // type 19 (IDR_W_RADL)
	idrSlice2 := []byte{0x26, 0x01, 0x20, 0x22} // second slice of same IDR AU

	var stream []byte
	stream = append(stream, 0x00, 0x00, 0x00, 0x01)
	stream = append(stream, vps...)
	stream = append(stream, 0x00, 0x00, 0x01)
	stream = append(stream, sps...)
	stream = append(stream, 0x00, 0x00, 0x01)
	stream = append(stream, pps...)
	stream = append(stream, 0x00, 0x00, 0x00, 0x01)
	stream = append(stream, idrSlice1...)
	stream = append(stream, 0x00, 0x00, 0x01)
	stream = append(stream, idrSlice2...)

	nals := splitAnnexBNALs(stream)
	if len(nals) != 5 {
		t.Fatalf("splitAnnexBNALs got %d NALs, want 5", len(nals))
	}
	for i, want := range [][]byte{vps, sps, pps, idrSlice1, idrSlice2} {
		if !bytes.Equal(nals[i], want) {
			t.Fatalf("nal[%d] = %x, want %x", i, nals[i], want)
		}
	}

	var emitted [][]byte
	EmitHEVCNALUs(stream, func(nal []byte) {
		cp := make([]byte, len(nal))
		copy(cp, nal)
		emitted = append(emitted, cp)
	})
	if len(emitted) != 5 {
		t.Fatalf("EmitHEVCNALUs emitted %d NALs, want 5", len(emitted))
	}
	for i, want := range [][]byte{vps, sps, pps, idrSlice1, idrSlice2} {
		if !bytes.Equal(emitted[i], want) {
			t.Fatalf("EmitHEVCNALUs[%d] = %x, want %x", i, emitted[i], want)
		}
	}
}

func TestNativeMFPackAccessUnitSample(t *testing.T) {
	t.Run("H264_AUD_Strip_And_ParamCache", func(t *testing.T) {
		var cache nalParamCache
		var kfReq atomic.Bool
		kfReq.Store(true)

		aud := []byte{0x09, 0xF0}
		sps := []byte{0x67, 0x4D, 0x40, 0x1F}
		pps := []byte{0x68, 0xEE, 0x3C, 0x80}
		idr1 := []byte{0x65, 0x88, 0x84, 0x21}
		idr2 := []byte{0x65, 0x00, 0x11, 0x22}

		var rawIDR []byte
		for _, nal := range [][]byte{aud, sps, pps, idr1, idr2} {
			rawIDR = append(rawIDR, 0x00, 0x00, 0x00, 0x01)
			rawIDR = append(rawIDR, nal...)
		}

		sample, hasSlice, isKey := packAccessUnitSample("h264", rawIDR, &cache, &kfReq, 16*time.Millisecond)
		if !hasSlice || !isKey {
			t.Fatalf("expected hasSlice=true isKey=true, got hasSlice=%v isKey=%v", hasSlice, isKey)
		}
		if kfReq.Load() {
			t.Fatalf("expected keyframeRequested flag to clear on IDR")
		}
		gotNALs := splitAnnexBNALs(sample.Data)
		if len(gotNALs) != 4 {
			t.Fatalf("expected AUD stripped and 4 NALs kept (SPS,PPS,IDR1,IDR2), got %d", len(gotNALs))
		}
		if gotNALs[0][0]&0x1F != 7 || gotNALs[1][0]&0x1F != 8 || gotNALs[2][0]&0x1F != 5 || gotNALs[3][0]&0x1F != 5 {
			t.Fatalf("unexpected NAL types after packing: %v", gotNALs)
		}
		replayed := buildAnnexBSample(cache.sps, cache.pps, cache.lastIDR)
		gotReplayed := splitAnnexBNALs(replayed)
		if len(gotReplayed) != 4 || !bytes.Equal(gotReplayed[0], sps) || !bytes.Equal(gotReplayed[1], pps) || !bytes.Equal(gotReplayed[2], idr1) || !bytes.Equal(gotReplayed[3], idr2) {
			t.Fatalf("expected cached replay (SPS+PPS+IDR1+IDR2) to split cleanly into 4 NALs, got %d", len(gotReplayed))
		}

		// Subsequent IDR emitted without inline SPS/PPS should get cached SPS/PPS prepended.
		var rawBareIDR []byte
		rawBareIDR = append(rawBareIDR, 0x00, 0x00, 0x00, 0x01)
		rawBareIDR = append(rawBareIDR, idr1...)
		sample2, hasSlice2, isKey2 := packAccessUnitSample("h264", rawBareIDR, &cache, &kfReq, 16*time.Millisecond)
		if !hasSlice2 || !isKey2 {
			t.Fatalf("expected bare IDR to pack as keyframe")
		}
		gotNALs2 := splitAnnexBNALs(sample2.Data)
		if len(gotNALs2) != 3 || !bytes.Equal(gotNALs2[0], sps) || !bytes.Equal(gotNALs2[1], pps) {
			t.Fatalf("expected cached SPS/PPS prepended to bare IDR, got %d NALs", len(gotNALs2))
		}
	})

	t.Run("HEVC_ParamCache_MultiSlice", func(t *testing.T) {
		var cache nalParamCache
		var kfReq atomic.Bool

		vps := []byte{0x40, 0x01, 0x0C, 0x01}
		sps := []byte{0x42, 0x01, 0x01, 0x60}
		pps := []byte{0x44, 0x01, 0xC1, 0x73}
		idr1 := []byte{0x26, 0x01, 0xAF, 0x11}
		idr2 := []byte{0x26, 0x01, 0x20, 0x22}

		var raw []byte
		for _, nal := range [][]byte{vps, sps, pps, idr1, idr2} {
			raw = append(raw, 0x00, 0x00, 0x00, 0x01)
			raw = append(raw, nal...)
		}
		sample, hasSlice, isKey := packAccessUnitSample("hevc", raw, &cache, &kfReq, 16*time.Millisecond)
		if !hasSlice || !isKey {
			t.Fatalf("expected HEVC multi-slice IDR sample")
		}
		got := splitAnnexBNALs(sample.Data)
		if len(got) != 5 {
			t.Fatalf("expected 5 NALs kept in single HEVC sample, got %d", len(got))
		}

		// Second IDR without param sets must get VPS+SPS+PPS prepended.
		var rawBare []byte
		rawBare = append(rawBare, 0x00, 0x00, 0x01)
		rawBare = append(rawBare, idr1...)
		sample2, _, isKey2 := packAccessUnitSample("hevc", rawBare, &cache, &kfReq, 16*time.Millisecond)
		if !isKey2 {
			t.Fatalf("expected bare HEVC IDR keyframe")
		}
		got2 := splitAnnexBNALs(sample2.Data)
		if len(got2) != 4 || !bytes.Equal(got2[0], vps) || !bytes.Equal(got2[1], sps) || !bytes.Equal(got2[2], pps) {
			t.Fatalf("expected cached VPS+SPS+PPS prepended to bare HEVC IDR, got %d NALs", len(got2))
		}
	})
}

func TestNativeMFHardwareEnum(t *testing.T) {
	h264Avail := hasNativeHardwareMFT("h264")
	hevcAvail := hasNativeHardwareMFT("hevc")
	t.Logf("hasNativeHardwareMFT h264=%v hevc=%v", h264Avail, hevcAvail)
}

func runLiveNativeMFEncodeSmoke(t *testing.T, codec string, testForceIDR bool) {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping live Media Foundation hardware encode test in -short mode")
	}
	if !hasNativeHardwareMFT(codec) {
		t.Skipf("no hardware MFT available for codec=%s", codec)
	}

	cleanupCOM, err := coInitMTA()
	if err != nil {
		t.Fatalf("coInitMTA failed: %v", err)
	}
	defer cleanupCOM()
	_ = attachThreadToInputDesktop()

	capturer, err := NewNativeDXGICapturer(0, 0, 0, 1280, 720, 60)
	if err != nil {
		msg := strings.ToLower(err.Error())
		if strings.Contains(msg, "access") || strings.Contains(msg, "887a0026") || strings.Contains(msg, "desktop") || strings.Contains(msg, "80070005") {
			t.Skipf("DXGI Desktop Duplication unavailable in current session (%v)", err)
		}
		t.Fatalf("NewNativeDXGICapturer failed: %v", err)
	}
	defer capturer.Close()

	outW, outH := capturer.OutputSize()
	type encEvent struct {
		data  []byte
		isKey bool
	}
	frameCh := make(chan encEvent, 64)
	errCh := make(chan error, 8)

	enc, err := NewNativeMFEncoder(NativeMFConfig{
		D3D11Device: capturer.D3D11Device(),
		AdapterLuid: capturer.AdapterLuid(),
		Codec:       codec,
		Width:       outW,
		Height:      outH,
		FPS:         60,
		BitrateKbps: 2000,
		MaxrateKbps: 2500,
		GOP:         60,
		OnFrame: func(data []byte, isKeyFrame bool, encodeDur time.Duration) {
			cp := make([]byte, len(data))
			copy(cp, data)
			select {
			case frameCh <- encEvent{data: cp, isKey: isKeyFrame}:
			default:
			}
		},
		OnError: func(err error) {
			select {
			case errCh <- err:
			default:
			}
		},
	})
	if err != nil {
		t.Fatalf("NewNativeMFEncoder(%s) failed: %v", codec, err)
	}
	t.Logf("Initialized HW MFT encoder: %s (%dx%d outFlags=0x%x outBufSize=%d)", enc.FriendlyName(), outW, outH, enc.outFlags, enc.outBufSize)

	submitNext := func() {
		tex, _, timedOut, acqErr := capturer.AcquireFrameNV12(30, true)
		if acqErr != nil {
			t.Fatalf("AcquireFrameNV12 failed: %v", acqErr)
		}
		if timedOut {
			tex = capturer.LastNV12Texture()
		}
		if tex == nil {
			return
		}
		if subErr := enc.SubmitNV12(tex, 500); subErr != nil {
			select {
			case encErr := <-errCh:
				t.Fatalf("SubmitNV12 failed (%v, frameIdx=%d, inFlight=%d); async OnError: %v", subErr, enc.frameIdx, enc.InFlightCount(), encErr)
			default:
				t.Fatalf("SubmitNV12 failed (frameIdx=%d, inFlight=%d): %v", enc.frameIdx, enc.InFlightCount(), subErr)
			}
		}
	}

	gotInitialIDR := false
	gotTotalFrames := 0
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) && !gotInitialIDR {
		submitNext()
		select {
		case encErr := <-errCh:
			t.Fatalf("encoder async error: %v", encErr)
		case ev := <-frameCh:
			gotTotalFrames++
			nals := splitAnnexBNALs(ev.data)
			if len(nals) > 0 && ev.isKey {
				if strings.EqualFold(codec, "hevc") {
					if hasAnnexBKeyframe("hevc", ev.data) {
						gotInitialIDR = true
					}
				} else {
					var hasSPS, hasPPS, hasIDR bool
					for _, n := range nals {
						switch n[0] & 0x1F {
						case 7:
							hasSPS = true
						case 8:
							hasPPS = true
						case 5:
							hasIDR = true
						}
					}
					if hasSPS && hasPPS && hasIDR {
						gotInitialIDR = true
					}
				}
			}
		case <-time.After(16 * time.Millisecond):
		}
	}
	if !gotInitialIDR {
		t.Fatalf("did not receive initial %s IDR keyframe (totalFrames=%d)", codec, gotTotalFrames)
	}

	if testForceIDR {
		if err := enc.SetBitrate(3500, 4375); err != nil {
			t.Fatalf("SetBitrate(3500, 4375) failed: %v", err)
		}
		// Drain pending buffered frames before forcing IDR.
	drainLoop:
		for {
			select {
			case <-frameCh:
			default:
				break drainLoop
			}
		}
		if err := enc.ForceIDR(); err != nil {
			t.Fatalf("ForceIDR failed: %v", err)
		}
		gotForcedIDR := false
		forceDeadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(forceDeadline) && !gotForcedIDR {
			submitNext()
			select {
			case encErr := <-errCh:
				t.Fatalf("encoder async error after ForceIDR: %v", encErr)
			case ev := <-frameCh:
				if ev.isKey {
					gotForcedIDR = true
				}
			case <-time.After(16 * time.Millisecond):
			}
		}
		if !gotForcedIDR {
			t.Fatalf("ForceIDR did not emit a new keyframe within 3s")
		}
	}

	closeDone := make(chan struct{})
	go func() {
		enc.Close()
		close(closeDone)
	}()
	select {
	case <-closeDone:
	case <-time.After(2 * time.Second):
		t.Fatalf("enc.Close() deadlocked / timed out after 2s")
	}
}

func TestNativeMFEncodeH264AndControls(t *testing.T) {
	runLiveNativeMFEncodeSmoke(t, "h264", true)
}

func TestNativeMFEncodeHEVC(t *testing.T) {
	runLiveNativeMFEncodeSmoke(t, "hevc", false)
}

func TestNativeMFFHD60TuningHelpers(t *testing.T) {
	if mfMaxInFlightFrames != 4 {
		t.Fatalf("mfMaxInFlightFrames = %d, want 4", mfMaxInFlightFrames)
	}
	if got := computeNativeVBVBytes(8000, 60, 133); got < 33000 || got > 2097152 {
		t.Fatalf("computeNativeVBVBytes(8000,60,133) out of expected range: %d", got)
	}
	if got := computeNativeVBVBytes(9200, 60, 400); got != 50000 {
		t.Fatalf("computeNativeVBVBytes(9200,60,400) = %d, want 50000", got)
	}
	if got := computeNativeVBVBytes(500, 120, 10); got != 32768 {
		t.Fatalf("computeNativeVBVBytes lower clamp = %d, want 32768", got)
	}
	if got := computeNativeVBVBytes(100000, 30, 50000); got != 2097152 {
		t.Fatalf("computeNativeVBVBytes upper clamp = %d, want 2097152", got)
	}
	if got := computeNativeVBVBytes(0, 0, 0); got < 32768 {
		t.Fatalf("computeNativeVBVBytes(0,0,0) = %d, want >= 32768", got)
	}

	if nativeQualityVsSpeedForPreset("quality") <= nativeQualityVsSpeedForPreset("fast") {
		t.Fatalf("expected quality preset QualityVsSpeed > fast preset")
	}
	if prio, ok := setD3D11GPUThreadPriority(nil); ok || prio != 0 {
		t.Fatalf("setD3D11GPUThreadPriority(nil) = (%d,%v), want (0,false)", prio, ok)
	}
	cleanupMMCSS := enableCaptureThreadMMCSS()
	cleanupMMCSS()
}
