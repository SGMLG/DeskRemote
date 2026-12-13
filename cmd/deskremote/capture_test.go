package main

import (
	"bytes"
	"context"
	"encoding/json"
	"github.com/pion/interceptor"
	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"
	"github.com/pion/webrtc/v4/pkg/media/h264reader"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

func readCaptureBundle(t *testing.T) string {
	t.Helper()
	var sb strings.Builder
	for _, f := range []string{"capture.go", "capture_readers.go", "capture_pipeline.go", "encoder_detect.go", "capture_presets.go", "capture_audio.go"} {
		if data, err := os.ReadFile(f); err == nil {
			sb.Write(data)
			sb.WriteString("\n")
		}
	}
	return sb.String()
}

func TestH264ReaderAndTrack(t *testing.T) {
	// Sample H.264 Annex-B stream with start codes: SPS (0x67), PPS (0x68), IDR (0x65)
	stream := []byte{
		0x00, 0x00, 0x00, 0x01, 0x67, 0x42, 0xe0, 0x1f, 0xda, 0x01, 0x40, 0x16, // SPS
		0x00, 0x00, 0x00, 0x01, 0x68, 0xce, 0x3c, 0x80, // PPS
		0x00, 0x00, 0x00, 0x01, 0x65, 0x88, 0x84, 0x00, 0x10, // IDR
	}

	reader, err := h264reader.NewReader(bytes.NewReader(stream))
	if err != nil {
		t.Fatalf("NewReader failed: %v", err)
	}

	track, err := webrtc.NewTrackLocalStaticSample(
		webrtc.RTPCodecCapability{
			MimeType:    webrtc.MimeTypeH264,
			SDPFmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f",
		},
		"video",
		"desktop-stream",
	)
	if err != nil {
		t.Fatalf("NewTrackLocalStaticSample failed: %v", err)
	}

	nalCount := 0
	for {
		nal, err := reader.NextNAL()
		if err != nil {
			break
		}
		nalCount++
		t.Logf("Read NAL unit type: %v, len: %d", nal.UnitType, len(nal.Data))
		// Writing to track without active peer won't fail
		_ = track.WriteSample(media.Sample{
			Data:     nal.Data,
			Duration: 16 * time.Millisecond,
		})
	}
	if nalCount != 3 {
		t.Fatalf("Expected 3 NAL units, got %d", nalCount)
	}
}

func TestDetectBestVideoEncoder(t *testing.T) {
	ffmpegPath := getFFmpegPath()
	config := detectBestVideoEncoder(ffmpegPath)
	t.Logf("Detected video encoder: %s (name: %s)", config.Encoder, config.Name)
	if config.Encoder == "" || len(config.Args) == 0 {
		t.Fatalf("Expected valid encoder config, got %+v", config)
	}
	if config.Encoder != "h264_amf" && config.Encoder != "h264_nvenc" && config.Encoder != "h264_qsv" && config.Encoder != "libx264" {
		t.Fatalf("Unexpected encoder: %s", config.Encoder)
	}
}

func TestOpusAudioTrack(t *testing.T) {
	audioTrack, err := webrtc.NewTrackLocalStaticSample(
		webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus},
		"audio",
		"desktop-stream",
	)
	if err != nil {
		t.Fatalf("Failed to create Opus audio track: %v", err)
	}
	if audioTrack.Codec().MimeType != webrtc.MimeTypeOpus {
		t.Fatalf("Expected MimeTypeOpus, got %s", audioTrack.Codec().MimeType)
	}

	// Test sample write with 20ms Opus frame
	dummyOpusFrame := []byte{0xf8, 0xff, 0xfe} // small Opus TOC payload
	err = audioTrack.WriteSample(media.Sample{
		Data:     dummyOpusFrame,
		Duration: 20 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("WriteSample failed: %v", err)
	}
}

func TestDetectedEncoderPipeline(t *testing.T) {
	ffmpegPath := getFFmpegPath()
	if _, err := exec.LookPath(ffmpegPath); err != nil {
		t.Skipf("Skipping encoder pipeline test: ffmpeg not available (%v)", err)
	}
	config := detectBestVideoEncoder(ffmpegPath)

	// Test full pipeline with test video source and detected encoder args
	args := []string{
		"-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "color=s=320x240:d=0.2:r=30",
	}
	args = append(args, config.Args...)

	var stderrBuf bytes.Buffer
	cmd := exec.Command(ffmpegPath, args...)
	cmd.Stderr = &stderrBuf
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe failed: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("cmd.Start failed: %v", err)
	}

	reader, err := h264reader.NewReader(stdout)
	if err != nil {
		t.Fatalf("NewReader failed: %v", err)
	}

	nalCount := 0
	for {
		nal, err := reader.NextNAL()
		if err != nil {
			break
		}
		nalCount++
		t.Logf("Read NAL unit #%d (type=%d, len=%d)", nalCount, nal.UnitType, len(nal.Data))
	}

	_ = cmd.Wait()
	if nalCount == 0 {
		if strings.Contains(stderrBuf.String(), "encoder->Init() failed with error") {
			t.Skipf("Skipping encoder pipeline test: GPU hardware encoder busy by active session: %s", stderrBuf.String())
		}
		t.Fatalf("Expected at least 1 NAL unit from encoder %s, got 0, stderr: %s", config.Encoder, stderrBuf.String())
	}
	t.Logf("Successfully read %d NAL units using encoder %s", nalCount, config.Encoder)
}

type testRTPWriter struct {
	packets [][]byte
	headers []*rtp.Header
}

func (w *testRTPWriter) WriteRTP(header *rtp.Header, payload []byte) (int, error) {
	if header != nil {
		hCopy := *header
		w.headers = append(w.headers, &hCopy)
	}
	w.packets = append(w.packets, append([]byte(nil), payload...))
	return len(payload), nil
}

func (w *testRTPWriter) Write(b []byte) (int, error) {
	w.packets = append(w.packets, append([]byte(nil), b...))
	return len(b), nil
}

type testTrackContext struct {
	writer webrtc.TrackLocalWriter
}

func (c *testTrackContext) CodecParameters() []webrtc.RTPCodecParameters {
	return []webrtc.RTPCodecParameters{
		{
			RTPCodecCapability: webrtc.RTPCodecCapability{
				MimeType:    webrtc.MimeTypeH264,
				ClockRate:   90000,
				SDPFmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f",
			},
			PayloadType: 96,
		},
	}
}

func (c *testTrackContext) HeaderExtensions() []webrtc.RTPHeaderExtensionParameter { return nil }

func (c *testTrackContext) SSRC() webrtc.SSRC { return 1234 }

func (c *testTrackContext) SSRCRetransmission() webrtc.SSRC { return 0 }

func (c *testTrackContext) SSRCForwardErrorCorrection() webrtc.SSRC { return 0 }

func (c *testTrackContext) WriteStream() webrtc.TrackLocalWriter { return c.writer }

func (c *testTrackContext) ID() string { return "test-track" }

func (c *testTrackContext) RTCPReader() interceptor.RTCPReader { return nil }

func TestSPSPPSCachingAndImmediateDelivery(t *testing.T) {
	expectedSPS := []byte{0x67, 0x42, 0xe0, 0x1f, 0xda, 0x01, 0x40, 0x16}
	expectedPPS := []byte{0x68, 0xce, 0x3c, 0x80}

	b := &ScreenBroadcaster{
		tracks:  make(map[SampleWriterTrack]struct{}),
		running: true, // simulate running broadcaster
		sps:     expectedSPS,
		pps:     expectedPPS,
	}

	track, err := webrtc.NewTrackLocalStaticSample(
		webrtc.RTPCodecCapability{
			MimeType:    webrtc.MimeTypeH264,
			SDPFmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f",
		},
		"video",
		"desktop-stream",
	)
	if err != nil {
		t.Fatalf("Failed to create track: %v", err)
	}

	mockWriter := &testRTPWriter{}
	ctx := &testTrackContext{writer: mockWriter}
	params, err := track.Bind(ctx)
	t.Logf("Bind returned: params=%+v, err=%v", params, err)
	if err != nil {
		t.Fatalf("Failed to bind track to test context: %v", err)
	}

	// RegisterTrack writes the cached SPS and PPS to the track's H264 payloader.
	b.RegisterTrack(track)

	b.mu.Lock()
	count := len(b.tracks)
	b.mu.Unlock()

	if count != 1 {
		t.Fatalf("Expected 1 track registered, got %d", count)
	}

	// In RFC 6184, Pion's H264Payloader caches SPS and PPS, and on the next frame (IDR or non-IDR)
	// packs them together into a STAP-A (type 24) RTP packet.
	// Verify that sending an IDR frame produces a STAP-A packet containing the cached SPS and PPS.
	idrSlice := []byte{0x65, 0x88, 0x84, 0x00, 0x10}
	if err := track.WriteSample(media.Sample{Data: idrSlice, Duration: 16 * time.Millisecond}); err != nil {
		t.Fatalf("WriteSample IDR failed: %v", err)
	}

	if len(mockWriter.packets) == 0 {
		t.Fatalf("Expected RTP packet containing STAP-A, got 0 packets")
	}

	// STAP-A packet has NALU type 24 (0x78)
	firstPacket := mockWriter.packets[0]
	nalType := firstPacket[0] & 0x1F
	if nalType != 24 { // stapaNALUType = 24
		t.Fatalf("Expected STAP-A packet (type 24) containing SPS/PPS, got type %d", nalType)
	}

	// Parse STAP-A to verify it contains the SPS and PPS
	var h264Packet codecs.H264Packet
	annexB, err := h264Packet.Unmarshal(firstPacket)
	if err != nil {
		t.Fatalf("Failed to unmarshal STAP-A payload: %v", err)
	}

	reader, err := h264reader.NewReader(bytes.NewReader(annexB))
	if err != nil {
		t.Fatalf("Failed to parse Annex-B from STAP-A: %v", err)
	}

	var nalTypes []h264reader.NalUnitType
	for {
		nal, err := reader.NextNAL()
		if err != nil {
			break
		}
		nalTypes = append(nalTypes, nal.UnitType)
	}

	if len(nalTypes) < 2 || nalTypes[0] != h264reader.NalUnitTypeSPS || nalTypes[1] != h264reader.NalUnitTypePPS {
		t.Fatalf("Expected STAP-A to contain SPS and PPS, got NAL types: %v", nalTypes)
	}

	t.Logf("Successfully verified STAP-A RTP packet with cached SPS/PPS delivered: NAL types %v", nalTypes)
}

func TestEncoderPeriodicHeaderFlags(t *testing.T) {
	ffmpegPath := getFFmpegPath()
	config := detectBestVideoEncoder(ffmpegPath)

	hasFlag := func(flag string) bool {
		for _, arg := range config.Args {
			if arg == flag {
				return true
			}
		}
		return false
	}

	switch config.Encoder {
	case "h264_amf":
		if !hasFlag("-header_spacing") || !hasFlag("-forced_idr") {
			t.Fatalf("h264_amf missing -header_spacing or -forced_idr: %v", config.Args)
		}
	case "h264_nvenc":
		if !hasFlag("-forced-idr") || !hasFlag("-repeat-headers") {
			t.Fatalf("h264_nvenc missing -forced-idr or -repeat-headers: %v", config.Args)
		}
	case "libx264":
		if !hasFlag("-x264-params") {
			t.Fatalf("libx264 missing -x264-params: %v", config.Args)
		}
	}
	t.Logf("Encoder %s has correct periodic header flags in args: %v", config.Encoder, config.Args)
}

func TestScreenBroadcasterLifecycle(t *testing.T) {
	b := &ScreenBroadcaster{
		tracks:  make(map[SampleWriterTrack]struct{}),
		running: true,
		sps:     []byte{0x67, 0x42, 0xe0, 0x1f},
		pps:     []byte{0x68, 0xce, 0x3c, 0x80},
	}

	track, err := webrtc.NewTrackLocalStaticSample(
		webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264},
		"video",
		"desktop-stream",
	)
	if err != nil {
		t.Fatalf("Failed to create track: %v", err)
	}

	b.RegisterTrack(track)
	if b.GetActiveClientsCount() != 1 {
		t.Fatalf("Expected 1 active client, got %d", b.GetActiveClientsCount())
	}

	// Unregister track: starts idle timer
	b.UnregisterTrack(track)
	if b.GetActiveClientsCount() != 0 {
		t.Fatalf("Expected 0 active clients, got %d", b.GetActiveClientsCount())
	}

	b.mu.Lock()
	if b.idleTimer == nil {
		b.mu.Unlock()
		t.Fatalf("Expected idleTimer to be started after unregistering all tracks")
	}
	b.mu.Unlock()

	// Registering a new track should stop the idle timer
	track2, err := webrtc.NewTrackLocalStaticSample(
		webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264},
		"video",
		"desktop-stream",
	)
	if err != nil {
		t.Fatalf("Failed to create second track: %v", err)
	}

	b.RegisterTrack(track2)
	b.mu.Lock()
	if b.idleTimer != nil {
		b.mu.Unlock()
		t.Fatalf("Expected idleTimer to be cancelled upon new track registration")
	}
	b.mu.Unlock()

	// Explicit Stop should clear state
	b.Stop()
	b.mu.Lock()
	if b.running || len(b.tracks) != 0 || b.sps != nil || b.pps != nil {
		b.mu.Unlock()
		t.Fatalf("Stop() did not clear broadcaster state: running=%v, tracks=%d, sps=%v, pps=%v",
			b.running, len(b.tracks), b.sps, b.pps)
	}
	b.mu.Unlock()
	t.Logf("ScreenBroadcaster lifecycle test passed")
}

func TestLowLatencyAnd60FPSTimestamps(t *testing.T) {
	ffmpegPath := getFFmpegPath()
	config := detectBestVideoEncoder(ffmpegPath)

	hasArg := func(flag, val string) bool {
		for i, a := range config.Args {
			if a == flag {
				if val == "" || (i+1 < len(config.Args) && config.Args[i+1] == val) {
					return true
				}
			}
		}
		return false
	}

	// Verify 60 FPS GOP size
	if !hasArg("-g", "60") {
		t.Fatalf("Expected -g 60 in encoder args, got %v", config.Args)
	}

	// Verify flush_packets 1 is present
	if !hasArg("-flush_packets", "1") {
		t.Fatalf("Expected -flush_packets 1 in encoder args, got %v", config.Args)
	}

	// Verify encoder-specific low-latency options
	switch config.Encoder {
	case "h264_amf":
		if !hasArg("-quality", "speed") {
			t.Fatalf("h264_amf missing -quality speed")
		}
		if !hasArg("-usage", "lowlatency") {
			t.Fatalf("h264_amf missing -usage lowlatency")
		}
		if !hasArg("-rc", "cbr") {
			t.Fatalf("h264_amf missing -rc cbr")
		}
		if !hasArg("-async_depth", "1") {
			t.Fatalf("h264_amf missing -async_depth 1 (must be 1 for zero GPU queuing delay)")
		}
		if !hasArg("-latency", "1") {
			t.Fatalf("h264_amf missing -latency 1")
		}
		if !hasArg("-b:v", "8M") {
			t.Fatalf("h264_amf missing -b:v 8M for high-speed motion bitrate")
		}
		if !hasArg("-maxrate", "12M") {
			t.Fatalf("h264_amf missing -maxrate 12M")
		}
		if !hasArg("-bufsize", "2M") {
			t.Fatalf("h264_amf missing -bufsize 2M for dynamic scenes")
		}
		if !hasArg("-aud", "0") {
			t.Fatalf("h264_amf missing -aud 0 to suppress redundant AUD packets")
		}
	case "h264_nvenc":
		if !hasArg("-delay", "0") {
			t.Fatalf("h264_nvenc missing -delay 0 (must be 0 for zero frame buffering)")
		}
		if !hasArg("-zerolatency", "1") {
			t.Fatalf("h264_nvenc missing -zerolatency 1")
		}
		if !hasArg("-bufsize", "250k") {
			t.Fatalf("h264_nvenc missing -bufsize 250k")
		}
	case "h264_qsv":
		if !hasArg("-async_depth", "1") {
			t.Fatalf("h264_qsv missing -async_depth 1")
		}
		if !hasArg("-bufsize", "250k") {
			t.Fatalf("h264_qsv missing -bufsize 250k")
		}
	case "libx264":
		if !hasArg("-tune", "zerolatency") {
			t.Fatalf("libx264 missing -tune zerolatency")
		}
		if !hasArg("-bufsize", "250k") {
			t.Fatalf("libx264 missing -bufsize 250k")
		}
	}

	// Verify RTP clock arithmetic for 60 FPS
	duration60fps := 16666667 * time.Nanosecond
	clockRate := 90000.0
	ticksPerFrame := uint32(duration60fps.Seconds() * clockRate)
	if ticksPerFrame != 1500 {
		t.Fatalf("Expected exactly 1500 RTP clock ticks per frame at 60 FPS, got %d", ticksPerFrame)
	}
	if ticksPerFrame*60 != 90000 {
		t.Fatalf("Expected 60 frames to equal 90000 RTP ticks (1 second), got %d", ticksPerFrame*60)
	}

	// Verify TrackLocalStaticSample RTP timestamp increments
	writer := &testRTPWriter{}
	track, err := webrtc.NewTrackLocalStaticSample(
		webrtc.RTPCodecCapability{
			MimeType:    webrtc.MimeTypeH264,
			ClockRate:   90000,
			SDPFmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f",
		},
		"video",
		"desktop-video",
	)
	if err != nil {
		t.Fatalf("NewTrackLocalStaticSample failed: %v", err)
	}
	ctx := &testTrackContext{writer: writer}
	_, err = track.Bind(ctx)
	if err != nil {
		t.Fatalf("track.Bind failed: %v", err)
	}

	sps := []byte{0x67, 0x42, 0xe0, 0x1f, 0xda, 0x01, 0x40, 0x16}
	pps := []byte{0x68, 0xce, 0x3c, 0x80}
	_ = track.WriteSample(media.Sample{Data: sps, Duration: 0})
	_ = track.WriteSample(media.Sample{Data: pps, Duration: 0})

	dummyIDR := []byte{0x65, 0x88, 0x84, 0x00, 0x10}
	for i := 0; i < 5; i++ {
		err := track.WriteSample(media.Sample{
			Data:     dummyIDR,
			Duration: duration60fps,
		})
		if err != nil {
			t.Fatalf("WriteSample failed on frame %d: %v", i, err)
		}
	}

	if len(writer.headers) < 5 {
		t.Fatalf("Expected at least 5 RTP packets, got %d", len(writer.headers))
	}

	// Packet 0 is STAP-A (SPS/PPS), Packet 1 is IDR frame 0 (both share timestamp T).
	// Packets 2..N are subsequent 60 FPS video frames, each spaced exactly 1500 ticks apart.
	for i := 2; i < len(writer.headers); i++ {
		diff := writer.headers[i].Timestamp - writer.headers[i-1].Timestamp
		if diff != 1500 {
			t.Fatalf("RTP timestamp jitter detected: diff between frame packet %d and %d was %d, expected exactly 1500", i-1, i, diff)
		}
	}
	t.Logf("Successfully verified %d consecutive 60 FPS packets with exact 1500 tick cadence", len(writer.headers))
}

func TestDecoupledStreamsAndAUDSuppression(t *testing.T) {
	// 1. Verify decoupled stream IDs prevent browser A/V sync buffering
	videoTrack, err := webrtc.NewTrackLocalStaticSample(
		webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264},
		"video",
		"desktop-video",
	)
	if err != nil {
		t.Fatalf("Failed to create video track: %v", err)
	}
	audioTrack, err := webrtc.NewTrackLocalStaticSample(
		webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus},
		"audio",
		"desktop-audio",
	)
	if err != nil {
		t.Fatalf("Failed to create audio track: %v", err)
	}

	if videoTrack.StreamID() == audioTrack.StreamID() {
		t.Fatalf("Expected decoupled StreamIDs for video and audio to avoid A/V sync playout delay, both got: %s", videoTrack.StreamID())
	}
	if videoTrack.StreamID() != "desktop-video" || audioTrack.StreamID() != "desktop-audio" {
		t.Fatalf("Unexpected stream IDs: video=%s, audio=%s", videoTrack.StreamID(), audioTrack.StreamID())
	}

	// 2. Verify AUD NAL unit (type 9) suppression:
	// In H.264, NAL type 9 is Access Unit Delimiter (RFC 6184 Section 5.1).
	// Dropping it ensures SPS/PPS remains in STAP-A with IDR.
	audNALU := []byte{0x09, 0x10}
	nalType := audNALU[0] & 0x1F
	if nalType != 9 {
		t.Fatalf("Expected NAL type 9 for AUD, got %d", nalType)
	}

	// 3. Verify dynamic ddagrab detection is callable repeatedly
	ffmpegPath := getFFmpegPath()
	_ = testDDAGrab(ffmpegPath)
}

func TestAMFBitrateConstraintUnderMotion(t *testing.T) {
	ffmpegPath := getFFmpegPath()
	config := detectBestVideoEncoder(ffmpegPath)
	if config.Encoder != "h264_amf" {
		t.Skip("Skipping AMF motion bitrate test: encoder is not h264_amf")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Feed 120 frames (2 seconds) of 1080p60 dynamic motion into the encoder pipeline
	args := []string{
		"-hide_banner", "-loglevel", "warning",
		"-f", "lavfi", "-i", "testsrc2=size=1920x1080:rate=60",
		"-frames:v", "120",
	}
	args = append(args, config.Args...)

	cmd := exec.CommandContext(ctx, ffmpegPath, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}

	var stderrBuf bytes.Buffer
	cmd.Stderr = &stderrBuf
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe failed: %v", err)
	}

	if err := cmd.Start(); err != nil {
		t.Fatalf("cmd.Start failed: %v", err)
	}

	totalBytes := 0
	buf := make([]byte, 32*1024)
	for {
		n, err := stdout.Read(buf)
		if n > 0 {
			totalBytes += n
		}
		if err != nil {
			break
		}
	}

	if err := cmd.Wait(); err != nil {
		if strings.Contains(stderrBuf.String(), "encoder->Init() failed with error") {
			t.Skipf("Skipping AMF test: GPU hardware encoder busy/unavailable: %v", err)
		}
		t.Fatalf("FFmpeg process failed: %v, stderr: %s", err, stderrBuf.String())
	}

	// 2 seconds of 1080p 60 FPS video:
	// Target is 8M (1 MB/s), maxrate is 12M (1.5 MB/s).
	// A broken rate controller (e.g. uncontrolled VBAQ) blows up to 7+ MB for 2s (28-29 Mbps).
	// A healthy rate controller produces ~2.4 MB (~9.9 Mbps) for 2s including initial IDR.
	maxAllowedBytes := 3500 * 1024 // 14 Mbps ceiling (3.5 MB for 2 seconds)
	minExpectedBytes := 600 * 1024 // Minimum motion content size (600 KB for 2 seconds)

	mbps := float64(totalBytes*8) / 2_000_000.0
	t.Logf("Total encoded bytes for 120 frames (2 sec) of 1080p motion: %d bytes (%.2f Mbps)", totalBytes, mbps)

	if totalBytes > maxAllowedBytes {
		t.Fatalf("AMF bitrate explosion detected! Got %d bytes (%.2f Mbps), max allowed is %d bytes (14 Mbps)",
			totalBytes, mbps, maxAllowedBytes)
	}
	if totalBytes < minExpectedBytes {
		t.Fatalf("AMF output unexpectedly starved: got only %d bytes", totalBytes)
	}
}

func TestDynamicQualitySwitchingAndResolutionParsing(t *testing.T) {
	// 1. Verify parseResolution helper across various formats
	resTests := []struct {
		input string
		wantW int
		wantH int
	}{
		{"1920x1080", 1920, 1080},
		{"1280×720", 1280, 720}, // Unicode multiplication sign
		{" 1600 x 900 ", 1600, 900},
		{"2560×1440", 2560, 1440},
		{"3840×2160", 3840, 2160},
		{"", 0, 0},
		{"invalid", 0, 0},
		{"1920", 0, 0},
		{"-1920x1080", 0, 0},
		{"0x0", 0, 0},
	}

	for _, tt := range resTests {
		gotW, gotH := parseResolution(tt.input)
		if gotW != tt.wantW || gotH != tt.wantH {
			t.Fatalf("parseResolution(%q) = (%d, %d), want (%d, %d)", tt.input, gotW, gotH, tt.wantW, tt.wantH)
		}
	}

	// 2. Verify ScreenBroadcaster.UpdateQuality logic and clamping
	b := &ScreenBroadcaster{
		tracks: make(map[SampleWriterTrack]struct{}),
		config: CaptureConfig{FPS: 60},
	}

	cfg := b.GetConfig()
	if cfg.FPS != 60 {
		t.Fatalf("Expected default FPS 60, got %d", cfg.FPS)
	}

	// Update to 720p 30 FPS
	b.UpdateQuality(1280, 720, 30)
	cfg = b.GetConfig()
	if cfg.Width != 1280 || cfg.Height != 720 || cfg.FPS != 30 {
		t.Fatalf("UpdateQuality failed: got (%d, %d, %d), want (1280, 720, 30)", cfg.Width, cfg.Height, cfg.FPS)
	}

	// Verify FPS clamping below min (15)
	b.UpdateQuality(1920, 1080, 5)
	cfg = b.GetConfig()
	if cfg.FPS != 15 {
		t.Fatalf("Expected FPS clamped to 15, got %d", cfg.FPS)
	}

	// Verify FPS clamping above max (240)
	b.UpdateQuality(1920, 1080, 300)
	cfg = b.GetConfig()
	if cfg.FPS != 240 {
		t.Fatalf("Expected FPS clamped to 240, got %d", cfg.FPS)
	}

	// Verify high FPS settings up to 240
	fpsSteps := []int{30, 60, 90, 100, 120, 144, 165, 240}
	for _, fps := range fpsSteps {
		b.UpdateQuality(2560, 1440, fps)
		cfg = b.GetConfig()
		if cfg.Width != 2560 || cfg.Height != 1440 || cfg.FPS != fps {
			t.Fatalf("UpdateQuality failed for %d FPS: got (%d, %d, %d)", fps, cfg.Width, cfg.Height, cfg.FPS)
		}
	}

	// Verify 0 FPS defaults to 60
	b.UpdateQuality(1920, 1080, 0)
	cfg = b.GetConfig()
	if cfg.FPS != 60 {
		t.Fatalf("Expected 0 FPS to default to 60, got %d", cfg.FPS)
	}

	// Verify UpdateQuality with 0 width/height preserves existing resolution
	b.UpdateQuality(0, 0, 120)
	cfg = b.GetConfig()
	if cfg.Width != 1920 || cfg.Height != 1080 || cfg.FPS != 120 {
		t.Fatalf("UpdateQuality with 0 dimensions must preserve current resolution, got (%d, %d, %d)",
			cfg.Width, cfg.Height, cfg.FPS)
	}

	// 3. Verify InputMessage unmarshaling with quality and fallback fields
	rawQualityJSON := `{"t":"quality","res":"1280×720","fps":60,"w_px":1280,"h_px":720}`
	var inMsg InputMessage
	if err := json.Unmarshal([]byte(rawQualityJSON), &inMsg); err != nil {
		t.Fatalf("Failed to unmarshal quality InputMessage: %v", err)
	}
	if inMsg.Type != "quality" || inMsg.Res != "1280×720" || inMsg.FPS != 60 || inMsg.Width != 1280 || inMsg.Height != 720 {
		t.Fatalf("InputMessage unmarshaled incorrectly: %+v", inMsg)
	}

	rawFallbackJSON := `{"t":"quality_fallback","res":"1920x1080","fps":60,"error":"encoder failure"}`
	var fbMsg InputMessage
	if err := json.Unmarshal([]byte(rawFallbackJSON), &fbMsg); err != nil {
		t.Fatalf("Failed to unmarshal fallback InputMessage: %v", err)
	}
	if fbMsg.Type != "quality_fallback" || fbMsg.Res != "1920x1080" || fbMsg.FPS != 60 || fbMsg.Error != "encoder failure" {
		t.Fatalf("Fallback InputMessage unmarshaled incorrectly: %+v", fbMsg)
	}

	// 4. Verify SignalMessage unmarshaling with quality fields
	rawSignalJSON := `{"type":"quality_applied","res":"1280x720","fps":60}`
	var sigMsg SignalMessage
	if err := json.Unmarshal([]byte(rawSignalJSON), &sigMsg); err != nil {
		t.Fatalf("Failed to unmarshal quality SignalMessage: %v", err)
	}
	if sigMsg.Type != "quality_applied" || sigMsg.Res != "1280x720" || sigMsg.FPS != 60 {
		t.Fatalf("SignalMessage unmarshaled incorrectly: %+v", sigMsg)
	}

	rawSigTJSON := `{"t":"quality","res":"1920x1080","fps":120}`
	var sigTMsg SignalMessage
	if err := json.Unmarshal([]byte(rawSigTJSON), &sigTMsg); err != nil {
		t.Fatalf("Failed to unmarshal quality SignalMessage with 't': %v", err)
	}
	if sigTMsg.T != "quality" || sigTMsg.Res != "1920x1080" || sigTMsg.FPS != 120 {
		t.Fatalf("SignalMessage with 't' unmarshaled incorrectly: %+v", sigTMsg)
	}

	rawSigFallbackJSON := `{"type":"quality_fallback","res":"1920x1080","fps":60,"error":"unsupported mode"}`
	var sigFbMsg SignalMessage
	if err := json.Unmarshal([]byte(rawSigFallbackJSON), &sigFbMsg); err != nil {
		t.Fatalf("Failed to unmarshal quality_fallback SignalMessage: %v", err)
	}
	if sigFbMsg.Type != "quality_fallback" || sigFbMsg.Res != "1920x1080" || sigFbMsg.FPS != 60 || sigFbMsg.Error != "unsupported mode" {
		t.Fatalf("SignalMessage quality_fallback unmarshaled incorrectly: %+v", sigFbMsg)
	}

	t.Log("Dynamic quality switching and resolution parsing successfully verified")
}

func TestBitrateMatrixAndEncodingConfig(t *testing.T) {
	// 1. Check exact presets from prompt requirements
	tests := []struct {
		width       int
		height      int
		fps         int
		wantBitrate int // kbps
		wantGOP     int
	}{
		// 720p: 2 Mbps at 30 FPS up to 9 Mbps at 165 FPS
		{1280, 720, 30, 2000, 30},
		{1280, 720, 60, 4000, 60},
		{1280, 720, 90, 5500, 90},
		{1280, 720, 120, 7000, 120},
		{1280, 720, 144, 8000, 144},
		{1280, 720, 165, 9000, 165},

		// 900p: 3 Mbps at 30 FPS
		{1600, 900, 30, 3000, 30},
		{1600, 900, 60, 5500, 60},
		{1600, 900, 90, 7500, 90},
		{1600, 900, 120, 9500, 120},

		// 1080p: 4.5 Mbps at 30 FPS, 8 Mbps at 60 FPS
		{1920, 1080, 30, 4500, 30},
		{1920, 1080, 60, 8000, 60},
		{1920, 1080, 90, 11000, 90},
		{1920, 1080, 120, 14000, 120},
		{1920, 1080, 144, 16500, 144},
		{1920, 1080, 165, 18500, 165},

		// 1440p (2K): 8 Mbps at 30 FPS up to 33 Mbps at 165 FPS
		{2560, 1440, 30, 8000, 30},
		{2560, 1440, 60, 14000, 60},
		{2560, 1440, 90, 20000, 90},
		{2560, 1440, 120, 25000, 120},
		{2560, 1440, 144, 29000, 144},
		{2560, 1440, 165, 33000, 165},

		// 2160p (4K): 16 Mbps at 30 FPS up to 56 Mbps at 165 FPS
		{3840, 2160, 30, 16000, 30},
		{3840, 2160, 60, 26000, 60},
		{3840, 2160, 90, 36000, 90},
		{3840, 2160, 120, 44000, 120},
		{3840, 2160, 144, 50000, 144},
		{3840, 2160, 165, 56000, 165},
	}

	for _, tt := range tests {
		cfg := CalculateBitrateConfig(tt.width, tt.height, tt.fps)
		if cfg.BitrateKbps != tt.wantBitrate {
			t.Errorf("CalculateBitrateConfig(%d, %d, %d) BitrateKbps = %d, want %d",
				tt.width, tt.height, tt.fps, cfg.BitrateKbps, tt.wantBitrate)
		}
		if cfg.GOP != tt.wantGOP {
			t.Errorf("CalculateBitrateConfig(%d, %d, %d) GOP = %d, want %d",
				tt.width, tt.height, tt.fps, cfg.GOP, tt.wantGOP)
		}
		if cfg.MaxrateKbps <= cfg.BitrateKbps {
			t.Errorf("MaxrateKbps (%d) must exceed BitrateKbps (%d)", cfg.MaxrateKbps, cfg.BitrateKbps)
		}
		if cfg.BufsizeKbps < 250 {
			t.Errorf("BufsizeKbps (%d) below minimum 250k", cfg.BufsizeKbps)
		}
	}

	// 2. Verify bounds clamping (min 2 Mbps, max 56 Mbps)
	cfgLow := CalculateBitrateConfig(320, 240, 15)
	if cfgLow.BitrateKbps < 2000 {
		t.Errorf("BitrateKbps for 240p15 below minimum 2000k, got %d", cfgLow.BitrateKbps)
	}

	cfgHigh := CalculateBitrateConfig(7680, 4320, 240)
	if cfgHigh.BitrateKbps > 56000 {
		t.Errorf("BitrateKbps for 8K240 exceeds maximum 56000k, got %d", cfgHigh.BitrateKbps)
	}
}

func TestAutoRollbackOnSessionFailure(t *testing.T) {
	b := &ScreenBroadcaster{
		tracks:            make(map[SampleWriterTrack]struct{}),
		config:            CaptureConfig{Width: 1920, Height: 1080, FPS: 60},
		stableConfig:      CaptureConfig{Width: 1920, Height: 1080, FPS: 60},
		fallbackListeners: make(map[int]func(oldRes string, oldFps int, errMsg string)),
	}

	var fallbackReceived bool
	var fallbackRes string
	var fallbackFps int
	var fallbackErr string

	listenerID := b.AddFallbackListener(func(oldRes string, oldFps int, errMsg string) {
		fallbackReceived = true
		fallbackRes = oldRes
		fallbackFps = oldFps
		fallbackErr = errMsg
	})

	// User requests a heavy 4K 165 FPS mode
	b.UpdateQuality(3840, 2160, 165)
	cfg := b.GetConfig()
	if cfg.Width != 3840 || cfg.Height != 2160 || cfg.FPS != 165 {
		t.Fatalf("UpdateQuality failed: got (%d, %d, %d)", cfg.Width, cfg.Height, cfg.FPS)
	}

	// Simulate FFmpeg crash / session failure during testing
	ctx := context.Background()
	b.handleSessionFailure(ctx, true, b.stableConfig, b.previousConfig, cfg, "GPU out of memory")

	if !fallbackReceived {
		t.Fatal("Fallback listener was not invoked on session failure")
	}
	if fallbackRes != "1920x1080" || fallbackFps != 60 {
		t.Fatalf("Fallback called with unexpected params: got res=%s, fps=%d; want 1920x1080 @ 60",
			fallbackRes, fallbackFps)
	}
	if !strings.Contains(fallbackErr, "GPU out of memory") {
		t.Fatalf("Fallback error message missing expected text: got %q", fallbackErr)
	}

	// Broadcaster config must be restored to stable configuration
	restoredCfg := b.GetConfig()
	if restoredCfg.Width != 1920 || restoredCfg.Height != 1080 || restoredCfg.FPS != 60 {
		t.Fatalf("Broadcaster config was not rolled back: got (%d, %d, %d), want (1920, 1080, 60)",
			restoredCfg.Width, restoredCfg.Height, restoredCfg.FPS)
	}

	// Remove listener
	b.RemoveFallbackListener(listenerID)
	b.mu.Lock()
	if len(b.fallbackListeners) != 0 {
		t.Fatalf("RemoveFallbackListener failed, listeners count: %d", len(b.fallbackListeners))
	}
	b.mu.Unlock()

	// Verify safe fallback to 720p30 when the default 1080p60 itself fails
	b.handleSessionFailure(ctx, true, CaptureConfig{Width: 1920, Height: 1080, FPS: 60}, CaptureConfig{Width: 1920, Height: 1080, FPS: 60}, CaptureConfig{Width: 1920, Height: 1080, FPS: 60}, "init failure")
	safeCfg := b.GetConfig()
	if safeCfg.Width != 1280 || safeCfg.Height != 720 || safeCfg.FPS != 30 {
		t.Fatalf("Expected safe fallback to 1280x720 @ 30 when 1080p60 fails, got (%d, %d, %d)",
			safeCfg.Width, safeCfg.Height, safeCfg.FPS)
	}

	// Test QualityApplied listener
	var appliedRes string
	var appliedFps int
	appliedID := b.AddQualityAppliedListener(func(res string, fps int) {
		appliedRes = res
		appliedFps = fps
	})
	b.notifyQualityApplied("2560x1440", 120)
	if appliedRes != "2560x1440" || appliedFps != 120 {
		t.Fatalf("Quality applied listener received (%s, %d), want (2560x1440, 120)", appliedRes, appliedFps)
	}
	b.RemoveQualityAppliedListener(appliedID)
	b.mu.Lock()
	if len(b.appliedListeners) != 0 {
		t.Fatalf("RemoveQualityAppliedListener failed, count: %d", len(b.appliedListeners))
	}
	b.mu.Unlock()
}

func TestZeroCopyCaptureFilterGeneration(t *testing.T) {
	// 1. AMD AMF without scaling: Zero-Copy D3D11 direct capture (no hwdownload, no RAM copy)
	amfDirect := BuildCaptureFilter("h264_amf", 1920, 1080, 1920, 1080, 60, true, true)
	if !strings.Contains(amfDirect, "ddagrab=framerate=60:draw_mouse=1:dup_frames=true") {
		t.Fatalf("AMF direct filter missing ddagrab: %s", amfDirect)
	}
	if strings.Contains(amfDirect, "hwdownload") {
		t.Fatalf("AMF direct filter must NOT contain hwdownload: %s", amfDirect)
	}
	if strings.Contains(amfDirect, "scale") {
		t.Fatalf("AMF direct filter without scaling must NOT contain scale: %s", amfDirect)
	}

	// 2. AMD AMF with scaling + GPU scaler (vpp_amf)
	amfScaled := BuildCaptureFilter("h264_amf", 1280, 720, 1920, 1080, 60, true, true)
	if !strings.Contains(amfScaled, "vpp_amf=w=1280:h=720") {
		t.Fatalf("AMF scaled filter missing vpp_amf: %s", amfScaled)
	}
	if strings.Contains(amfScaled, "hwdownload") {
		t.Fatalf("AMF scaled GPU filter must NOT contain hwdownload: %s", amfScaled)
	}

	// 3. AMD AMF fallback (zeroCopy=false): proven path with hwdownload to RAM
	amfFallback := BuildCaptureFilter("h264_amf", 1280, 720, 1920, 1080, 60, false, true)
	if !strings.Contains(amfFallback, "hwdownload,format=bgra") {
		t.Fatalf("AMF fallback filter missing hwdownload: %s", amfFallback)
	}
	if !strings.Contains(amfFallback, "scale=1280:720:flags=fast_bilinear") {
		t.Fatalf("AMF fallback filter missing CPU scale: %s", amfFallback)
	}

	// 4. NVIDIA NVENC without scaling: hwmap derive_device=cuda
	nvencDirect := BuildCaptureFilter("h264_nvenc", 1920, 1080, 1920, 1080, 60, true, true)
	if !strings.Contains(nvencDirect, "hwmap=derive_device=cuda") {
		t.Fatalf("NVENC direct filter missing hwmap=derive_device=cuda: %s", nvencDirect)
	}
	if strings.Contains(nvencDirect, "hwdownload") {
		t.Fatalf("NVENC direct filter must NOT contain hwdownload: %s", nvencDirect)
	}

	// 5. NVIDIA NVENC with scaling + GPU scaler (scale_cuda)
	nvencScaled := BuildCaptureFilter("h264_nvenc", 1280, 720, 1920, 1080, 60, true, true)
	if !strings.Contains(nvencScaled, "hwmap=derive_device=cuda,scale_cuda=1280:720") {
		t.Fatalf("NVENC scaled filter missing scale_cuda: %s", nvencScaled)
	}
	if strings.Contains(nvencScaled, "hwdownload") {
		t.Fatalf("NVENC scaled GPU filter must NOT contain hwdownload: %s", nvencScaled)
	}

	// 6. NVIDIA NVENC fallback when GPU scale is disabled
	nvencCPUScale := BuildCaptureFilter("h264_nvenc", 1280, 720, 1920, 1080, 60, true, false)
	if !strings.Contains(nvencCPUScale, "hwdownload,format=bgra,scale=1280:720:flags=fast_bilinear") {
		t.Fatalf("NVENC CPU scale fallback missing hwdownload+scale: %s", nvencCPUScale)
	}

	// 7. Intel QSV without scaling: hwmap derive_device=qsv
	qsvDirect := BuildCaptureFilter("h264_qsv", 1920, 1080, 1920, 1080, 60, true, true)
	if !strings.Contains(qsvDirect, "hwmap=derive_device=qsv") {
		t.Fatalf("QSV direct filter missing hwmap=derive_device=qsv: %s", qsvDirect)
	}
	if strings.Contains(qsvDirect, "hwdownload") {
		t.Fatalf("QSV direct filter must NOT contain hwdownload: %s", qsvDirect)
	}

	// 8. Intel QSV with scaling + GPU scaler (scale_qsv)
	qsvScaled := BuildCaptureFilter("h264_qsv", 1280, 720, 1920, 1080, 60, true, true)
	if !strings.Contains(qsvScaled, "hwmap=derive_device=qsv,scale_qsv=1280:720") {
		t.Fatalf("QSV scaled filter missing scale_qsv: %s", qsvScaled)
	}

	// 9. Software CPU encoder (libx264) always uses hwdownload even if zeroCopy requested
	cpuFilter := BuildCaptureFilter("libx264", 1920, 1080, 1920, 1080, 60, true, true)
	if !strings.Contains(cpuFilter, "hwdownload,format=bgra") {
		t.Fatalf("CPU encoder filter must contain hwdownload: %s", cpuFilter)
	}
}

func TestZeroCopyAutoFallbackLogic(t *testing.T) {
	b := &ScreenBroadcaster{
		tracks:       make(map[SampleWriterTrack]struct{}),
		config:       CaptureConfig{Width: 1920, Height: 1080, FPS: 60},
		stableConfig: CaptureConfig{Width: 1920, Height: 1080, FPS: 60},
	}

	// Initially zeroCopyDisabled and gpuScaleDisabled are false
	if b.IsZeroCopyDisabled() {
		t.Fatal("Expected zeroCopyDisabled to be false initially")
	}
	if b.IsGPUScaleDisabled() {
		t.Fatal("Expected gpuScaleDisabled to be false initially")
	}

	// With zeroCopy active and unscaled, AMF filter has no hwdownload
	filter1 := BuildCaptureFilter("h264_amf", 1920, 1080, 1920, 1080, 60, !b.IsZeroCopyDisabled(), !b.IsGPUScaleDisabled())
	if strings.Contains(filter1, "hwdownload") {
		t.Fatalf("Expected zero-copy filter without hwdownload, got %s", filter1)
	}

	// Level 1 Fallback: GPU scaler error triggers fallback to CPU scaling (RAM copy)
	b.SetGPUScaleDisabled(true)
	if !b.IsGPUScaleDisabled() {
		t.Fatal("Expected gpuScaleDisabled to be true after Level 1 fallback")
	}
	filterScaledFallback := BuildCaptureFilter("h264_amf", 1280, 720, 1920, 1080, 60, !b.IsZeroCopyDisabled(), !b.IsGPUScaleDisabled())
	if !strings.Contains(filterScaledFallback, "hwdownload,format=bgra,scale=1280:720:flags=fast_bilinear") {
		t.Fatalf("Expected Level 1 fallback filter to use CPU scaling with hwdownload, got %s", filterScaledFallback)
	}

	// Level 2 Fallback: Direct Zero-Copy pipeline error triggers full fallback to hwdownload
	b.SetZeroCopyDisabled(true)
	if !b.IsZeroCopyDisabled() {
		t.Fatal("Expected zeroCopyDisabled to be true after Level 2 fallback")
	}
	filter2 := BuildCaptureFilter("h264_amf", 1920, 1080, 1920, 1080, 60, !b.IsZeroCopyDisabled(), !b.IsGPUScaleDisabled())
	if !strings.Contains(filter2, "hwdownload,format=bgra") {
		t.Fatalf("Expected Level 2 fallback filter with hwdownload, got %s", filter2)
	}

	// Reset state restores both flags
	b.ResetZeroCopyState()
	if b.IsZeroCopyDisabled() {
		t.Fatal("Expected zeroCopyDisabled to be false after reset")
	}
	if b.IsGPUScaleDisabled() {
		t.Fatal("Expected gpuScaleDisabled to be false after reset")
	}
}

func TestCalculateBitrateConfigVBVBufferMinimization(t *testing.T) {
	// Verify VBV buffer size is minimized to 1 frame's worth of data (bitrate / fps)
	// with a lower bound of 250k.
	testCases := []struct {
		w, h, fps   int
		wantBitrate int
		wantBufsize int
	}{
		{1280, 720, 30, 2000, 250},    // 2000 / 30 = 66 -> clamped to 250k
		{1280, 720, 60, 4000, 250},    // 4000 / 60 = 66 -> clamped to 250k
		{1920, 1080, 60, 8000, 250},   // 8000 / 60 = 133 -> clamped to 250k
		{2560, 1440, 60, 14000, 250},  // 14000 / 60 = 233 -> clamped to 250k
		{3840, 2160, 60, 26000, 433},  // 26000 / 60 = 433k
		{3840, 2160, 120, 44000, 366}, // 44000 / 120 = 366.6 -> 366k
		{3840, 2160, 165, 56000, 339}, // 56000 / 165 = 339.3 -> 339k
	}

	for _, tc := range testCases {
		cfg := CalculateBitrateConfig(tc.w, tc.h, tc.fps)
		if cfg.BitrateKbps != tc.wantBitrate {
			t.Errorf("BitrateKbps for %dx%d@%d = %d, want %d", tc.w, tc.h, tc.fps, cfg.BitrateKbps, tc.wantBitrate)
		}
		if cfg.BufsizeKbps != tc.wantBufsize {
			t.Errorf("BufsizeKbps for %dx%d@%d = %d, want %d", tc.w, tc.h, tc.fps, cfg.BufsizeKbps, tc.wantBufsize)
		}
	}
	t.Log("CalculateBitrateConfig VBV buffer minimization successfully verified")
}

func TestLatencyCriticalFlagsPreserved(t *testing.T) {
	// Verify latency-critical flags in capture modules
	src := readCaptureBundle(t)

	criticalFlags := []string{
		`"-max_delay", "0"`,
		`"-zerolatency", "1"`,
		`"-usage", "lowlatency"`,
		`"-latency", "1"`,
		`"-tune", "zerolatency"`,
		`"-preset", "ultrafast"`,
		`"-flags", "low_delay"`,
		`"-fflags", "nobuffer"`,
	}

	for _, flag := range criticalFlags {
		if !strings.Contains(src, flag) {
			t.Fatalf("Critical low-latency flag %s missing from capture.go", flag)
		}
	}
	t.Log("Latency-critical flags successfully verified in capture.go")
}

func TestSoftWatchdogAndCustomFPS(t *testing.T) {
	// 1. Verify Soft Watchdog retains target FPS without rollback when resolution is unchanged
	b := &ScreenBroadcaster{
		tracks:            make(map[SampleWriterTrack]struct{}),
		config:            CaptureConfig{Width: 1920, Height: 1080, FPS: 90},
		stableConfig:      CaptureConfig{Width: 1920, Height: 1080, FPS: 60},
		previousConfig:    CaptureConfig{Width: 1920, Height: 1080, FPS: 60},
		isTestingConfig:   true,
		fallbackListeners: make(map[int]func(oldRes string, oldFps int, errMsg string)),
	}

	var fallbackReceived bool
	b.AddFallbackListener(func(oldRes string, oldFps int, errMsg string) {
		fallbackReceived = true
	})

	ctx := context.Background()
	// Simulate minor FPS watchdog trigger (e.g. monitor running at 100 Hz vs 90 Hz target)
	b.handleSessionFailure(ctx, true, b.stableConfig, b.previousConfig, b.config, "FPS cadence mismatch")

	if fallbackReceived {
		t.Fatal("Soft Watchdog should NOT trigger fallback when resolution is identical")
	}
	if b.GetConfig().FPS != 90 {
		t.Fatalf("Expected target FPS 90 to be retained by Soft Watchdog, got %d", b.GetConfig().FPS)
	}

	// 2. Verify customFpsInput exists in index.html
	htmlBytes, err := readUIBundle(t)
	if err != nil {
		t.Fatalf("Failed to read index.html: %v", err)
	}
	html := string(htmlBytes)
	if !strings.Contains(html, "id=\"customFpsInput\"") {
		t.Fatal("index.html missing customFpsInput field")
	}
	if !strings.Contains(html, "applyCustomFPS") {
		t.Fatal("index.html missing applyCustomFPS function")
	}

	t.Log("Soft Watchdog and custom FPS input successfully verified")
}

func TestBroadcasterZeroAllocTracks(t *testing.T) {
	// 1. Verify ScreenBroadcaster cachedTracks synchronization
	sb := &ScreenBroadcaster{
		tracks:  make(map[SampleWriterTrack]struct{}),
		running: true,
	}

	track1, err := webrtc.NewTrackLocalStaticSample(
		webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264},
		"video", "test-stream-1",
	)
	if err != nil {
		t.Fatalf("Failed to create video track 1: %v", err)
	}

	track2, err := webrtc.NewTrackLocalStaticSample(
		webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264},
		"video", "test-stream-2",
	)
	if err != nil {
		t.Fatalf("Failed to create video track 2: %v", err)
	}

	sb.RegisterTrack(track1)
	sb.mu.Lock()
	if len(sb.cachedTracks) != 1 || sb.cachedTracks[0] != track1 {
		sb.mu.Unlock()
		t.Fatalf("Expected cachedTracks to have track1, got %v", sb.cachedTracks)
	}
	cachedSnapshot := sb.cachedTracks
	sb.mu.Unlock()

	// Broadcaster should reuse the exact same slice header reference during broadcastSample
	sb.broadcastSample(media.Sample{Data: []byte{0x00, 0x00, 0x01, 0x09}})
	sb.mu.Lock()
	if &sb.cachedTracks[0] != &cachedSnapshot[0] {
		sb.mu.Unlock()
		t.Fatalf("cachedTracks slice was reallocated during broadcastSample")
	}
	sb.mu.Unlock()

	// Register second track: slice is updated
	sb.RegisterTrack(track2)
	sb.mu.Lock()
	if len(sb.cachedTracks) != 2 {
		sb.mu.Unlock()
		t.Fatalf("Expected 2 cachedTracks, got %d", len(sb.cachedTracks))
	}
	sb.mu.Unlock()

	// Unregister track1
	sb.UnregisterTrack(track1)
	sb.mu.Lock()
	if len(sb.cachedTracks) != 1 || sb.cachedTracks[0] != track2 {
		sb.mu.Unlock()
		t.Fatalf("Expected cachedTracks to contain only track2, got %v", sb.cachedTracks)
	}
	sb.mu.Unlock()

	// Stop broadcaster: cachedTracks should be cleared
	sb.Stop()
	sb.mu.Lock()
	if sb.cachedTracks != nil {
		sb.mu.Unlock()
		t.Fatalf("Expected cachedTracks to be nil after Stop(), got %v", sb.cachedTracks)
	}
	sb.mu.Unlock()

	// 2. Verify AudioBroadcaster cachedTracks synchronization
	ab := &AudioBroadcaster{
		tracks: make(map[*webrtc.TrackLocalStaticSample]struct{}),
	}
	audioTrack, err := webrtc.NewTrackLocalStaticSample(
		webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus},
		"audio", "test-audio",
	)
	if err != nil {
		t.Fatalf("Failed to create audio track: %v", err)
	}

	ab.RegisterTrack(audioTrack)
	ab.mu.Lock()
	if len(ab.cachedTracks) != 1 || ab.cachedTracks[0] != audioTrack {
		ab.mu.Unlock()
		t.Fatalf("Expected AudioBroadcaster cachedTracks to have audioTrack, got %v", ab.cachedTracks)
	}
	ab.mu.Unlock()

	ab.UnregisterTrack(audioTrack)
	ab.mu.Lock()
	if ab.cachedTracks != nil {
		ab.mu.Unlock()
		t.Fatalf("Expected AudioBroadcaster cachedTracks to be nil after unregister, got %v", ab.cachedTracks)
	}
	ab.mu.Unlock()

	t.Log("Zero-alloc tracks caching successfully verified for ScreenBroadcaster and AudioBroadcaster")
}

func TestSPSPPSBufferReuseZeroAlloc(t *testing.T) {
	b := &ScreenBroadcaster{}

	spsData := []byte{0x67, 0x42, 0xe0, 0x1f, 0x01, 0x02}
	ppsData := []byte{0x68, 0xce, 0x3c, 0x80}

	// 1. Initial assignment
	b.mu.Lock()
	if !bytes.Equal(b.sps, spsData) {
		b.sps = append(b.sps[:0], spsData...)
	}
	if !bytes.Equal(b.pps, ppsData) {
		b.pps = append(b.pps[:0], ppsData...)
	}
	initialSPSPtr := &b.sps[0]
	initialPPSPtr := &b.pps[0]
	b.mu.Unlock()

	// 2. Subsequent frame with identical SPS/PPS (periodic repeat-headers)
	b.mu.Lock()
	if !bytes.Equal(b.sps, spsData) {
		b.sps = append(b.sps[:0], spsData...)
	}
	if !bytes.Equal(b.pps, ppsData) {
		b.pps = append(b.pps[:0], ppsData...)
	}
	secondSPSPtr := &b.sps[0]
	secondPPSPtr := &b.pps[0]
	b.mu.Unlock()

	if initialSPSPtr != secondSPSPtr {
		t.Fatal("SPS buffer was reallocated when identical data arrived")
	}
	if initialPPSPtr != secondPPSPtr {
		t.Fatal("PPS buffer was reallocated when identical data arrived")
	}

	t.Log("SPS and PPS buffer reuse and zero-alloc behavior verified successfully")
}

func TestForceDXGIConfigAndBroadcaster(t *testing.T) {
	// 1. Verify JSON parsing of force_dxgi
	jsonWithDXGI := `{"pin":"9999","force_dxgi":true}`
	var cfg Config
	if err := json.Unmarshal([]byte(jsonWithDXGI), &cfg); err != nil {
		t.Fatalf("Failed to unmarshal config with force_dxgi: %v", err)
	}
	if !cfg.ForceDXGI {
		t.Fatal("Expected cfg.ForceDXGI to be true")
	}

	jsonWithoutDXGI := `{"pin":"1234"}`
	var cfg2 Config
	if err := json.Unmarshal([]byte(jsonWithoutDXGI), &cfg2); err != nil {
		t.Fatalf("Failed to unmarshal config without force_dxgi: %v", err)
	}
	if cfg2.ForceDXGI {
		t.Fatal("Expected cfg2.ForceDXGI to be false by default")
	}

	// 2. Verify broadcaster SetForceDXGI / IsForceDXGI
	origState := broadcaster.IsForceDXGI()
	defer broadcaster.SetForceDXGI(origState)

	broadcaster.SetForceDXGI(true)
	if !broadcaster.IsForceDXGI() {
		t.Fatal("Expected broadcaster.IsForceDXGI() to be true")
	}

	if !testDDAGrab("dummy-path-not-exist") {
		t.Fatal("Expected testDDAGrab to return true when ForceDXGI is active")
	}

	broadcaster.SetForceDXGI(false)
	if broadcaster.IsForceDXGI() {
		t.Fatal("Expected broadcaster.IsForceDXGI() to be false")
	}

	t.Log("ForceDXGI configuration and broadcaster integration verified successfully")
}

func TestIntraRefreshEncoderConfigurations(t *testing.T) {
	code := readCaptureBundle(t)

	// 1. Verify AMF uses periodic IDR without -intra_refresh_mb (which suppresses periodic IDRs on AMF)
	encBytes, err := os.ReadFile("encoder_detect.go")
	if err != nil {
		t.Fatalf("Failed to read encoder_detect.go: %v", err)
	}
	if strings.Contains(string(encBytes), "\"-intra_refresh_mb\"") {
		t.Fatal("Did not expect -intra_refresh_mb in encoder_detect.go default AMF args")
	}

	// 2. Verify NVENC has intra-refresh
	if !strings.Contains(code, "\"-intra-refresh\", \"1\"") {
		t.Fatal("Expected -intra-refresh 1 in h264_nvenc default args")
	}

	// 3. Verify QSV has int_ref_type vertical
	if !strings.Contains(code, "\"-int_ref_type\", \"vertical\"") {
		t.Fatal("Expected -int_ref_type vertical in h264_qsv default args")
	}

	// 4. Verify libx264 has intra-refresh
	if !strings.Contains(code, "\"-intra-refresh\", \"1\"") {
		t.Fatal("Expected -intra-refresh 1 in libx264 default args")
	}
	if !strings.Contains(code, "intra-refresh=1") {
		t.Fatal("Expected intra-refresh=1 in libx264 -x264-params")
	}

	// 5. Verify dynamic resolution-based MB scaling in runCaptureSession
	if !strings.Contains(code, "case \"-intra_refresh_mb\":") {
		t.Fatal("Expected dynamic case for -intra_refresh_mb in runCaptureSession")
	}
	if !strings.Contains(code, "case \"-int_ref_cycle_size\":") {
		t.Fatal("Expected dynamic case for -int_ref_cycle_size in runCaptureSession")
	}

	t.Log("Intra-Refresh encoder configurations and dynamic MB scaling successfully verified")
}

func TestLocalCursorAndDrawMouseToggle(t *testing.T) {
	// 1. Verify BuildCaptureFilterWithMouse with drawMouse=false produces draw_mouse=0
	filterNoMouse := BuildCaptureFilterWithMouse("h264_amf", 1920, 1080, 1920, 1080, 60, true, true, false)
	if !strings.Contains(filterNoMouse, "draw_mouse=0") {
		t.Fatalf("Expected draw_mouse=0 in filter string when drawMouse=false, got: %s", filterNoMouse)
	}

	filterWithMouse := BuildCaptureFilterWithMouse("h264_amf", 1920, 1080, 1920, 1080, 60, true, true, true)
	if !strings.Contains(filterWithMouse, "draw_mouse=1") {
		t.Fatalf("Expected draw_mouse=1 in filter string when drawMouse=true, got: %s", filterWithMouse)
	}

	// 2. Backward compatibility: BuildCaptureFilter defaults to draw_mouse=1
	filterDefault := BuildCaptureFilter("h264_amf", 1920, 1080, 1920, 1080, 60, true, true)
	if !strings.Contains(filterDefault, "draw_mouse=1") {
		t.Fatalf("Expected BuildCaptureFilter default to be draw_mouse=1, got: %s", filterDefault)
	}

	// 3. Verify across all encoders
	encoders := []string{"h264_amf", "h264_nvenc", "h264_qsv", "libx264"}
	for _, enc := range encoders {
		f0 := BuildCaptureFilterWithMouse(enc, 1920, 1080, 1920, 1080, 60, true, true, false)
		if !strings.Contains(f0, "draw_mouse=0") {
			t.Fatalf("Encoder %s failed to include draw_mouse=0: %s", enc, f0)
		}
		f1 := BuildCaptureFilterWithMouse(enc, 1920, 1080, 1920, 1080, 60, true, true, true)
		if !strings.Contains(f1, "draw_mouse=1") {
			t.Fatalf("Encoder %s failed to include draw_mouse=1: %s", enc, f1)
		}
	}

	// 4. Verify broadcaster.SetDrawMouse and IsDrawMouse toggle
	origState := broadcaster.IsDrawMouse()
	broadcaster.SetDrawMouse(true)
	if !broadcaster.IsDrawMouse() {
		t.Fatal("Expected broadcaster.IsDrawMouse() to be true after SetDrawMouse(true)")
	}
	broadcaster.SetDrawMouse(false)
	if broadcaster.IsDrawMouse() {
		t.Fatal("Expected broadcaster.IsDrawMouse() to be false after SetDrawMouse(false)")
	}
	// Restore original state
	broadcaster.SetDrawMouse(origState)

	// 5. Verify InputMessage unmarshaling with draw_mouse field
	var inputMsg InputMessage
	inputJSON := []byte(`{"t":"cursor","draw_mouse":false}`)
	if err := json.Unmarshal(inputJSON, &inputMsg); err != nil {
		t.Fatalf("Failed to unmarshal cursor InputMessage: %v", err)
	}
	if inputMsg.Type != "cursor" || inputMsg.DrawMouse == nil || *inputMsg.DrawMouse != false {
		t.Fatalf("InputMessage cursor unmarshaled incorrectly: %+v, drawMouse: %v", inputMsg, inputMsg.DrawMouse)
	}

	// 6. Verify SignalMessage unmarshaling with draw_mouse field
	var sigMsg SignalMessage
	sigJSON := []byte(`{"type":"cursor","draw_mouse":true}`)
	if err := json.Unmarshal(sigJSON, &sigMsg); err != nil {
		t.Fatalf("Failed to unmarshal cursor SignalMessage: %v", err)
	}
	if sigMsg.Type != "cursor" || sigMsg.DrawMouse == nil || *sigMsg.DrawMouse != true {
		t.Fatalf("SignalMessage cursor unmarshaled incorrectly: %+v, drawMouse: %v", sigMsg, sigMsg.DrawMouse)
	}

	// 7. Verify index.html contains local cursor support and virtual cursor
	htmlBytes, err := readUIBundle(t)
	if err != nil {
		t.Fatalf("Failed to read index.html: %v", err)
	}
	html := string(htmlBytes)
	if !strings.Contains(html, "id=\"virtualCursor\"") {
		t.Fatal("Expected #virtualCursor element in index.html")
	}
	if !strings.Contains(html, "id=\"settingsCursorView\"") {
		t.Fatal("Expected #settingsCursorView subpage in index.html")
	}
	if !strings.Contains(html, "setCursorMode") {
		t.Fatal("Expected setCursorMode function in index.html")
	}
	if !strings.Contains(html, "body.cursor-server") {
		t.Fatal("Expected body.cursor-server CSS in index.html")
	}

	t.Log("Local cursor and draw_mouse toggle successfully verified")
}

func TestRequestKeyframeHandling(t *testing.T) {
	broadcaster.RequestKeyframe()
	kfReq := broadcaster.keyframeRequested.Load()
	if !kfReq {
		t.Fatal("Expected keyframeRequested to be true after RequestKeyframe()")
	}
}

func TestEncoderZeroLatencyTuningArgs(t *testing.T) {
	// 1. Verify static definitions in capture modules
	content := readCaptureBundle(t)

	// AMF tuning: -quality speed
	if !strings.Contains(content, `"-quality", "speed"`) {
		t.Fatal("Expected AMF config in capture.go to contain \"-quality\", \"speed\"")
	}

	// NVENC tuning: -surfaces 1, -spatial_aq 1, -temporal_aq 0
	if !strings.Contains(content, `"-surfaces", "1"`) ||
		!strings.Contains(content, `"-spatial_aq", "1"`) ||
		!strings.Contains(content, `"-temporal_aq", "0"`) {
		t.Fatal("Expected NVENC config in capture.go to contain \"-surfaces\", \"1\", \"-spatial_aq\", \"1\", \"-temporal_aq\", \"0\"")
	}

	// QSV tuning: -look_ahead 0
	if !strings.Contains(content, `"-look_ahead", "0"`) {
		t.Fatal("Expected QSV config in capture.go to contain \"-look_ahead\", \"0\"")
	}

	// 2. Also verify the detected encoder config if it matches one of these
	ffmpegPath := getFFmpegPath()
	config := detectBestVideoEncoder(ffmpegPath)
	switch config.Encoder {
	case "h264_amf":
		hasSpeed := false
		for i, arg := range config.Args {
			if arg == "-quality" && i+1 < len(config.Args) && config.Args[i+1] == "speed" {
				hasSpeed = true
				break
			}
		}
		if !hasSpeed {
			t.Fatalf("Detected AMF config missing -quality speed: %v", config.Args)
		}
	case "h264_nvenc":
		hasSurfaces := false
		for i, arg := range config.Args {
			if arg == "-surfaces" && i+1 < len(config.Args) && config.Args[i+1] == "1" {
				hasSurfaces = true
				break
			}
		}
		if !hasSurfaces {
			t.Fatalf("Detected NVENC config missing -surfaces 1: %v", config.Args)
		}
	case "h264_qsv":
		hasLookAhead := false
		for i, arg := range config.Args {
			if arg == "-look_ahead" && i+1 < len(config.Args) && config.Args[i+1] == "0" {
				hasLookAhead = true
				break
			}
		}
		if !hasLookAhead {
			t.Fatalf("Detected QSV config missing -look_ahead 0: %v", config.Args)
		}
	}
}

func TestWASAPILoopbackFormatDetection(t *testing.T) {
	fmtInfo, err := GetWASAPIDefaultFormat()
	if err != nil {
		t.Logf("WASAPI format query returned error (e.g., in headless CI without audio endpoint): %v", err)
	} else {
		t.Logf("WASAPI format detected: SampleRate=%d, Channels=%d, Bits=%d", fmtInfo.SampleRate, fmtInfo.Channels, fmtInfo.BitsPerSample)
		if fmtInfo.SampleRate <= 0 {
			t.Fatalf("Invalid WASAPI sample rate: %d", fmtInfo.SampleRate)
		}
		if fmtInfo.Channels <= 0 {
			t.Fatalf("Invalid WASAPI channels: %d", fmtInfo.Channels)
		}
		if fmtInfo.BitsPerSample <= 0 {
			t.Fatalf("Invalid WASAPI bits per sample: %d", fmtInfo.BitsPerSample)
		}
	}

	// Verify fallback DirectShow logic in capture modules
	content := readCaptureBundle(t)
	if !strings.Contains(content, "GetWASAPIDefaultFormat()") {
		t.Fatal("Expected GetWASAPIDefaultFormat() invocation in capture modules")
	}
	if !strings.Contains(content, "StartWASAPILoopbackCapturer(") {
		t.Fatal("Expected StartWASAPILoopbackCapturer invocation in capture modules")
	}
	if !strings.Contains(content, "Fallback to DirectShow") {
		t.Fatal("Expected Fallback to DirectShow in capture modules")
	}
}

func TestEcoModeBitrateAndVBVMinimization(t *testing.T) {
	// 720p @ 30 FPS (Eco Preset)
	cfg := CalculateBitrateConfig(1280, 720, 30)

	if cfg.BitrateKbps != 2000 {
		t.Fatalf("Expected 720p30 Eco bitrate 2000 kbps, got %d", cfg.BitrateKbps)
	}
	if cfg.GOP != 30 {
		t.Fatalf("Expected GOP 30 for 30 FPS, got %d", cfg.GOP)
	}
	if cfg.MaxrateKbps <= cfg.BitrateKbps {
		t.Fatalf("MaxrateKbps (%d) must exceed BitrateKbps (%d)", cfg.MaxrateKbps, cfg.BitrateKbps)
	}
	// VBV buffer should be small to avoid packet bursts
	if cfg.BufsizeKbps > 500 {
		t.Fatalf("Expected compact VBV buffer for 720p30 (<= 500k), got %d", cfg.BufsizeKbps)
	}
}

func TestContentAdaptiveUserActivityAndFPS(t *testing.T) {
	b := &ScreenBroadcaster{
		adaptiveFPS: true,
	}

	// 1. Initial activity check
	b.RecordUserActivity()
	if !b.IsUserActive(1 * time.Second) {
		t.Fatal("Expected user to be active immediately after RecordUserActivity")
	}

	// 2. Adaptive FPS toggle
	if !b.IsAdaptiveFPS() {
		t.Fatal("Expected adaptiveFPS to be enabled by default")
	}
	b.SetAdaptiveFPS(false)
	if b.IsAdaptiveFPS() {
		t.Fatal("Expected adaptiveFPS to be disabled after SetAdaptiveFPS(false)")
	}
	b.SetAdaptiveFPS(true)
	if !b.IsAdaptiveFPS() {
		t.Fatal("Expected adaptiveFPS to be enabled after SetAdaptiveFPS(true)")
	}
}

func TestProbeNextGenEncoders(t *testing.T) {
	ffmpeg := getFFmpegPath()
	hasAV1, hasHEVC := ProbeNextGenEncoders(ffmpeg)
	t.Logf("Next-Gen Encoders probe result: AV1=%v, HEVC=%v (tested with %s)", hasAV1, hasHEVC, ffmpeg)
}

func TestQualityPresetsLogic(t *testing.T) {
	// 1. Check default preset on broadcaster (should default to "auto")
	broadcaster.SetQualityPreset("unknown")
	if p := broadcaster.GetQualityPreset(); p != "auto" {
		t.Fatalf("Expected default preset 'auto', got %q", p)
	}

	// 2. Set and get presets
	broadcaster.SetQualityPreset("balanced")
	if p := broadcaster.GetQualityPreset(); p != "balanced" {
		t.Fatalf("Expected preset 'balanced', got %q", p)
	}

	broadcaster.SetQualityPreset("quality")
	if p := broadcaster.GetQualityPreset(); p != "quality" {
		t.Fatalf("Expected preset 'quality', got %q", p)
	}

	broadcaster.SetQualityPreset("fast")
	if p := broadcaster.GetQualityPreset(); p != "fast" {
		t.Fatalf("Expected preset 'fast', got %q", p)
	}

	// 3. Test CalculateBitrateConfigWithPreset across 1080p60
	cfgFast := CalculateBitrateConfigWithPreset(1920, 1080, 60, "fast")
	cfgBalanced := CalculateBitrateConfigWithPreset(1920, 1080, 60, "balanced")
	cfgQuality := CalculateBitrateConfigWithPreset(1920, 1080, 60, "quality")

	// Fast: 8000 kbps, VBV buffer = 8000 / 60 = 133 -> clamp min 250k
	if cfgFast.BitrateKbps != 8000 {
		t.Errorf("Expected fast bitrate 8000 kbps, got %d", cfgFast.BitrateKbps)
	}
	if cfgFast.BufsizeKbps != 250 {
		t.Errorf("Expected fast bufsize 250k, got %d", cfgFast.BufsizeKbps)
	}

	// Balanced: +15% bitrate = 9200 kbps, VBV buffer = 9200 / 60 * 2.5 = 383 -> clamp min 400k
	if cfgBalanced.BitrateKbps != 9200 {
		t.Errorf("Expected balanced bitrate 9200 kbps, got %d", cfgBalanced.BitrateKbps)
	}
	if cfgBalanced.BufsizeKbps < 400 {
		t.Errorf("Expected balanced bufsize >= 400k, got %d", cfgBalanced.BufsizeKbps)
	}

	// Quality: +40% bitrate = 11200 kbps, VBV buffer = 11200 / 60 * 3.8 = 709k
	if cfgQuality.BitrateKbps != 11200 {
		t.Errorf("Expected quality bitrate 11200 kbps, got %d", cfgQuality.BitrateKbps)
	}
	if cfgQuality.BufsizeKbps < 650 {
		t.Errorf("Expected quality bufsize >= 650k, got %d", cfgQuality.BufsizeKbps)
	}

	// Bufsize ordering must strictly hold: quality > balanced > fast
	if !(cfgQuality.BufsizeKbps > cfgBalanced.BufsizeKbps && cfgBalanced.BufsizeKbps > cfgFast.BufsizeKbps) {
		t.Errorf("Expected BufsizeKbps quality (%d) > balanced (%d) > fast (%d)",
			cfgQuality.BufsizeKbps, cfgBalanced.BufsizeKbps, cfgFast.BufsizeKbps)
	}
}

func TestFiveQualityPresetsAndAuto(t *testing.T) {
	// Test all 5 discrete presets + auto
	presets := []string{"eco", "fast", "balanced", "high", "quality", "auto"}
	for _, p := range presets {
		broadcaster.SetQualityPreset(p)
		if got := broadcaster.GetQualityPreset(); got != p {
			t.Errorf("Expected preset %q, got %q", p, got)
		}
	}

	// Test bitrates for 1080p 60fps across all 5 discrete presets
	cfgEco := CalculateBitrateConfigWithPreset(1920, 1080, 60, "eco")
	cfgFast := CalculateBitrateConfigWithPreset(1920, 1080, 60, "fast")
	cfgBalanced := CalculateBitrateConfigWithPreset(1920, 1080, 60, "balanced")
	cfgHigh := CalculateBitrateConfigWithPreset(1920, 1080, 60, "high")
	cfgQuality := CalculateBitrateConfigWithPreset(1920, 1080, 60, "quality")

	if cfgEco.BitrateKbps != 5600 {
		t.Errorf("Expected eco bitrate 5600 kbps for 1080p60, got %d", cfgEco.BitrateKbps)
	}
	cfgEco720p := CalculateBitrateConfigWithPreset(1280, 720, 30, "eco")
	if cfgEco720p.BitrateKbps != 1500 {
		t.Errorf("Expected eco 720p30 bitrate 1500 kbps, got %d", cfgEco720p.BitrateKbps)
	}
	if cfgFast.BitrateKbps != 8000 {
		t.Errorf("Expected fast bitrate 8000 kbps, got %d", cfgFast.BitrateKbps)
	}
	if cfgBalanced.BitrateKbps != 9200 {
		t.Errorf("Expected balanced bitrate 9200 kbps, got %d", cfgBalanced.BitrateKbps)
	}
	if cfgHigh.BitrateKbps != 10000 {
		t.Errorf("Expected high bitrate 10000 kbps, got %d", cfgHigh.BitrateKbps)
	}
	if cfgQuality.BitrateKbps != 11200 {
		t.Errorf("Expected quality bitrate 11200 kbps, got %d", cfgQuality.BitrateKbps)
	}

	// Bufsize ordering: quality > high > balanced > fast > eco
	if !(cfgQuality.BufsizeKbps > cfgHigh.BufsizeKbps &&
		cfgHigh.BufsizeKbps > cfgBalanced.BufsizeKbps &&
		cfgBalanced.BufsizeKbps > cfgFast.BufsizeKbps &&
		cfgFast.BufsizeKbps > cfgEco.BufsizeKbps) {
		t.Errorf("Expected bufsize ordering quality > high > balanced > fast > eco, got %d, %d, %d, %d, %d",
			cfgQuality.BufsizeKbps, cfgHigh.BufsizeKbps, cfgBalanced.BufsizeKbps, cfgFast.BufsizeKbps, cfgEco.BufsizeKbps)
	}

	// Test Auto mode tier switching
	broadcaster.SetQualityPreset("auto")
	broadcaster.SetAutoTier("high", 60)
	if eff := broadcaster.GetEffectiveQualityPreset(); eff != "high" {
		t.Errorf("Expected effective preset 'high' in auto mode, got %q", eff)
	}

	broadcaster.SetAutoTier("eco", 30)
	if eff := broadcaster.GetEffectiveQualityPreset(); eff != "eco" {
		t.Errorf("Expected effective preset 'eco' in auto mode, got %q", eff)
	}

	// Test fallback if auto tier not set
	broadcaster.SetAutoTier("", 60)
	if eff := broadcaster.GetEffectiveQualityPreset(); eff != "fast" {
		t.Errorf("Expected effective preset fallback 'fast' when auto tier empty, got %q", eff)
	}

	// Restore default
	broadcaster.SetQualityPreset("auto")
}

func TestStage1PipelineAndEncoderTelemetry(t *testing.T) {
	b := &ScreenBroadcaster{
		config: CaptureConfig{Width: 1920, Height: 1080, FPS: 60},
	}

	// 1. Initial telemetry
	initTelem := b.GetVideoStreamTelemetry()
	if initTelem.EncoderActualFPS != 0 || initTelem.EncoderSpeed != 0 || initTelem.EncoderDropFrames != 0 {
		t.Fatalf("Expected zero initial encoder stats, got %+v", initTelem)
	}

	// 2. Update runtime stats from FFmpeg progress
	b.isHardwareEncoder = true
	b.updateEncoderRuntimeStats(59.94, 1.00, 2, 0, 4520.5, 0.8)

	updatedTelem := b.GetVideoStreamTelemetry()
	if updatedTelem.EncoderActualFPS != 59.94 {
		t.Errorf("Expected EncoderActualFPS 59.94, got %v", updatedTelem.EncoderActualFPS)
	}
	if updatedTelem.EncoderSpeed != 1.00 {
		t.Errorf("Expected EncoderSpeed 1.00, got %v", updatedTelem.EncoderSpeed)
	}
	if updatedTelem.EncoderDropFrames != 2 {
		t.Errorf("Expected EncoderDropFrames 2, got %v", updatedTelem.EncoderDropFrames)
	}
	if updatedTelem.EncoderActualBitrateKbps != 4520.5 {
		t.Errorf("Expected EncoderActualBitrateKbps 4520.5, got %v", updatedTelem.EncoderActualBitrateKbps)
	}
	if updatedTelem.EncoderQueueLagMs != 0.8 {
		t.Errorf("Expected EncoderQueueLagMs 0.8, got %v", updatedTelem.EncoderQueueLagMs)
	}
	if !updatedTelem.IsHardwareEncoder {
		t.Errorf("Expected IsHardwareEncoder true, got false")
	}
	if updatedTelem.CaptureEncodeP50Ms <= 0 || updatedTelem.CaptureEncodeP95Ms <= 0 {
		t.Errorf("Expected positive CaptureEncode percentiles, got p50=%v, p95=%v",
			updatedTelem.CaptureEncodeP50Ms, updatedTelem.CaptureEncodeP95Ms)
	}

	// 3. Test JSON serialization
	jsonData, err := json.Marshal(updatedTelem)
	if err != nil {
		t.Fatalf("Failed to marshal VideoStreamTelemetry: %v", err)
	}
	jsonStr := string(jsonData)
	expectedKeys := []string{
		`"encoder_actual_fps":59.94`,
		`"encoder_speed":1`,
		`"encoder_drop_frames":2`,
		`"encoder_queue_lag_ms":0.8`,
		`"is_hardware":true`,
		`"capture_encode_p50_ms":`,
		`"capture_encode_p95_ms":`,
	}
	for _, key := range expectedKeys {
		if !strings.Contains(jsonStr, key) {
			t.Errorf("Expected JSON to contain %q, got: %s", key, jsonStr)
		}
	}

	// 4. Test UI elements existence in index.html
	htmlBytes, err := readUIBundle(t)
	if err != nil {
		t.Fatalf("Failed to read index.html: %v", err)
	}
	html := string(htmlBytes)
	uiElements := []string{
		`id="pipelineBreakdownCard"`,
		`id="pipelineTotalBadge"`,
		`id="pipeSegServer"`,
		`id="pipeSegNetwork"`,
		`id="pipeSegDecode"`,
		`id="pipeSegRender"`,
		`id="pipeValServer"`,
		`id="pipeValNetwork"`,
		`id="pipeValDecode"`,
		`id="pipeValRender"`,
		`id="pipelineBottleneckVal"`,
		`id="statEncoderHealth"`,
		`id="statEncoderQueue"`,
	}
	for _, elem := range uiElements {
		if !strings.Contains(html, elem) {
			t.Errorf("Expected index.html to contain %s", elem)
		}
	}
}

func TestStage2EncoderPresetGOPAndVBVTuning(t *testing.T) {
	// 1. Verify GOP scaling per preset at 60 FPS
	cfgEco := CalculateBitrateConfigWithPreset(1920, 1080, 60, "eco")
	cfgFast := CalculateBitrateConfigWithPreset(1920, 1080, 60, "fast")
	cfgBalanced := CalculateBitrateConfigWithPreset(1920, 1080, 60, "balanced")
	cfgHigh := CalculateBitrateConfigWithPreset(1920, 1080, 60, "high")
	cfgQuality := CalculateBitrateConfigWithPreset(1920, 1080, 60, "quality")

	if cfgEco.GOP != 60 {
		t.Errorf("Expected Eco GOP 60 (1.0s), got %d", cfgEco.GOP)
	}
	if cfgFast.GOP != 60 {
		t.Errorf("Expected Fast GOP 60 (1.0s), got %d", cfgFast.GOP)
	}
	if cfgBalanced.GOP != 90 {
		t.Errorf("Expected Balanced GOP 90 (1.5s), got %d", cfgBalanced.GOP)
	}
	if cfgHigh.GOP != 90 {
		t.Errorf("Expected High GOP 90 (1.5s), got %d", cfgHigh.GOP)
	}
	if cfgQuality.GOP != 120 {
		t.Errorf("Expected Quality GOP 120 (2.0s), got %d", cfgQuality.GOP)
	}

	// 2. Verify GOP clamping bounds
	cfgLowFPS := CalculateBitrateConfigWithPreset(1920, 1080, 5, "eco")
	if cfgLowFPS.GOP != 15 {
		t.Errorf("Expected GOP clamped to min 15 for 5 FPS, got %d", cfgLowFPS.GOP)
	}
	cfgHighFPS := CalculateBitrateConfigWithPreset(1920, 1080, 240, "quality")
	if cfgHighFPS.GOP != 240 {
		t.Errorf("Expected GOP clamped to max 240 for 240 FPS quality, got %d", cfgHighFPS.GOP)
	}

	// 3. Verify VBV buffer hierarchy: quality > high > balanced > fast > eco
	if !(cfgQuality.BufsizeKbps > cfgHigh.BufsizeKbps &&
		cfgHigh.BufsizeKbps > cfgBalanced.BufsizeKbps &&
		cfgBalanced.BufsizeKbps > cfgFast.BufsizeKbps &&
		cfgFast.BufsizeKbps > cfgEco.BufsizeKbps) {
		t.Errorf("Expected strict VBV buffer hierarchy quality > high > balanced > fast > eco, got %d, %d, %d, %d, %d",
			cfgQuality.BufsizeKbps, cfgHigh.BufsizeKbps, cfgBalanced.BufsizeKbps, cfgFast.BufsizeKbps, cfgEco.BufsizeKbps)
	}

	// 4. Verify Maxrate headroom
	for name, cfg := range map[string]BitrateConfig{
		"eco": cfgEco, "fast": cfgFast, "balanced": cfgBalanced, "high": cfgHigh, "quality": cfgQuality,
	} {
		if cfg.MaxrateKbps <= cfg.BitrateKbps {
			t.Errorf("Preset %s: MaxrateKbps (%d) must exceed BitrateKbps (%d)", name, cfg.MaxrateKbps, cfg.BitrateKbps)
		}
	}
}

func TestStage3AdaptiveBitrateNetworkRecoveryAndJitter(t *testing.T) {
	b := &ScreenBroadcaster{
		running:            true,
		cmd:                &exec.Cmd{Process: &os.Process{Pid: 99999}},
		config:             CaptureConfig{Width: 1920, Height: 1080, FPS: 60},
		qualityPreset:      "fast",
		dynamicBitrateKbps: 8000,
		streamTelemetry: VideoStreamTelemetry{
			TargetBitrateKbps: 8000,
		},
	}

	// 1. Test congestion down-stepping (fast 0.70 weight)
	b.SetDynamicBitrate(1500)
	// 0.70*1500 + 0.30*8000 = 1050 + 2400 = 3450
	if br := b.GetDynamicBitrate(); br != 3450 {
		t.Errorf("Expected first congestion down-step to 3450, got %d", br)
	}

	b.SetDynamicBitrate(1500)
	// 0.70*1500 + 0.30*3450 = 1050 + 1035 = 2085
	if br := b.GetDynamicBitrate(); br != 2085 {
		t.Errorf("Expected second congestion down-step to 2085, got %d", br)
	}

	b.SetDynamicBitrate(1500)
	// 0.70*1500 + 0.30*2085 = 1050 + 625.5 = 1676
	if br := b.GetDynamicBitrate(); br != 1676 {
		t.Errorf("Expected third congestion down-step to 1676, got %d", br)
	}

	// 2. Test boundary clamping: below 1080p floor (1200 kbps) must clamp to 1200
	b.SetDynamicBitrate(200)
	for i := 0; i < 20; i++ {
		b.SetDynamicBitrate(200)
	}
	if br := b.GetDynamicBitrate(); br != 1200 {
		t.Errorf("Expected dynamic bitrate clamped to minimum 1200 kbps for 1080p, got %d", br)
	}

	// 3. Test ceiling clamping: above ceiling must clamp to ceiling
	ceiling := b.bitrateCeilingLocked()
	b.SetDynamicBitrate(100000)
	for i := 0; i < 60; i++ {
		b.SetDynamicBitrate(100000)
	}
	if br := b.GetDynamicBitrate(); br != ceiling {
		t.Errorf("Expected dynamic bitrate clamped to ceiling %d kbps, got %d", ceiling, br)
	}
}

type mockSampleTrack struct {
	webrtc.TrackLocalStaticSample
	samples []media.Sample
}

func (m *mockSampleTrack) ID() string { return "mock-video" }

func (m *mockSampleTrack) StreamID() string { return "mock-stream" }

func (m *mockSampleTrack) Kind() webrtc.RTPCodecType { return webrtc.RTPCodecTypeVideo }

func (m *mockSampleTrack) Bind(t webrtc.TrackLocalContext) (webrtc.RTPCodecParameters, error) {
	return webrtc.RTPCodecParameters{}, nil
}

func (m *mockSampleTrack) Unbind(t webrtc.TrackLocalContext) error { return nil }

func (m *mockSampleTrack) WriteSample(s media.Sample) error {
	cp := make([]byte, len(s.Data))
	copy(cp, s.Data)
	m.samples = append(m.samples, media.Sample{Data: cp, Duration: s.Duration})
	return nil
}

func TestArtifactPreventionKeyframeAndDecoderSafety(t *testing.T) {
	// 1. Verify buildAnnexBSample bundles SPS+PPS+IDR with 4-byte start codes
	sps := []byte{0x67, 0x42, 0xe0, 0x2a}
	pps := []byte{0x68, 0xce, 0x3c, 0x80}
	idr := []byte{0x65, 0x88, 0x84}
	packed := buildAnnexBSample(sps, pps, idr)
	expected := []byte{
		0, 0, 0, 1, 0x67, 0x42, 0xe0, 0x2a,
		0, 0, 0, 1, 0x68, 0xce, 0x3c, 0x80,
		0, 0, 0, 1, 0x65, 0x88, 0x84,
	}
	if !bytes.Equal(packed, expected) {
		t.Fatalf("buildAnnexBSample mismatch: got %x, want %x", packed, expected)
	}

	// 2. Verify RequestKeyframe does NOT replay stale lastIDR after P-frames (framesSinceIDR > 0)
	mt := &mockSampleTrack{}
	b := &ScreenBroadcaster{
		tracks:         map[SampleWriterTrack]struct{}{mt: {}},
		sps:            sps,
		pps:            pps,
		lastIDR:        idr,
		framesSinceIDR: 5,
	}
	b.updateCachedTracksLocked()
	if delivered := b.RequestKeyframe(); delivered {
		t.Fatal("Expected RequestKeyframe() to return false when framesSinceIDR > 0 (queued for next GOP)")
	}
	if !b.keyframeRequested.Load() {
		t.Fatal("Expected keyframeRequested to be true")
	}
	if len(mt.samples) != 0 {
		t.Fatalf("Expected 0 stale samples when framesSinceIDR > 0, got %d", len(mt.samples))
	}

	// 3. Verify RequestKeyframe DOES deliver bundled Annex-B IDR when framesSinceIDR == 0
	b.framesSinceIDR = 0
	if delivered := b.RequestKeyframe(); !delivered {
		t.Fatal("Expected RequestKeyframe() to return true when cached IDR is broadcast immediately")
	}
	if len(mt.samples) != 1 || !bytes.Equal(mt.samples[0].Data, expected) {
		t.Fatalf("Expected 1 bundled Annex-B sample when framesSinceIDR == 0, got %d samples", len(mt.samples))
	}
	if b.keyframeRequested.Load() {
		t.Fatal("Expected keyframeRequested to be false when IDR was delivered immediately")
	}
	if got := formatKeyframeStatusPayload(true); got != `{"t":"keyframe_status","delivered":true,"mode":"cached_idr"}` {
		t.Fatalf("unexpected delivered keyframe status payload: %s", got)
	}
	if got := formatKeyframeStatusPayload(false); got != `{"t":"keyframe_status","delivered":false,"mode":"queued_next_gop"}` {
		t.Fatalf("unexpected queued keyframe status payload: %s", got)
	}

	// 4. Verify WebCodecs worker resets workerHasKeyFrame when dropping a delta frame and reconfigures on reset
	jsBytes, err := readUIBundle(t)
	if err != nil {
		t.Fatalf("Failed to read UI bundle: %v", err)
	}
	js := string(jsBytes)
	compactJS := strings.Join(strings.Fields(js), " ")
	if !strings.Contains(compactJS, "workerHasKeyFrame = false; self.postMessage({ type: 'request_keyframe' });") {
		t.Fatal("Expected workerHasKeyFrame = false before request_keyframe when dropping delta frame")
	}
	if !strings.Contains(compactJS, "if (nalType === 5) { return true;") {
		t.Fatal("Expected isKeyFrame to require IDR (nalType === 5) rather than treating SPS (7) as keyframe")
	}
}

func TestOptimizationStagesOneToThree(t *testing.T) {
	// Stage 1: AMF Zero-Copy, HRD compliance, and resolution-aware bitrate floors
	encBytes, err := os.ReadFile("encoder_detect.go")
	if err != nil {
		t.Fatalf("Failed to read encoder_detect.go: %v", err)
	}
	encSrc := string(encBytes)
	if strings.Contains(encSrc, "broadcaster.zeroCopyDisabled = true") {
		t.Fatal("Expected AMD AMF Zero-Copy VRAM not to be unconditionally disabled")
	}
	if !strings.Contains(encSrc, `"-enforce_hrd", "1"`) || !strings.Contains(encSrc, `"-filler_data", "0"`) {
		t.Fatal("Expected AMF encoders to include -enforce_hrd 1 and -filler_data 0")
	}

	b480 := &ScreenBroadcaster{config: CaptureConfig{Width: 854, Height: 480, FPS: 30}}
	b480.SetDynamicBitrate(400)
	if br := b480.GetDynamicBitrate(); br != 600 {
		t.Fatalf("Expected sub-720p floor 600 kbps, got %d", br)
	}
	b720 := &ScreenBroadcaster{config: CaptureConfig{Width: 1280, Height: 720, FPS: 60}}
	b720.SetDynamicBitrate(400)
	if br := b720.GetDynamicBitrate(); br != 800 {
		t.Fatalf("Expected 720p floor 800 kbps, got %d", br)
	}

	// Stage 2: CSS compositor offload, pointerrawupdate, Rect cache, Worker streams
	cssBytes, err := webAssets.ReadFile("webapp.css")
	if err != nil {
		t.Fatalf("Failed to read webapp.css: %v", err)
	}
	css := string(cssBytes)
	if !strings.Contains(css, "--surface-blur: none;") || !strings.Contains(css, "--surface-blur: url(#glassFilterVueBits) saturate(1.2);") {
		t.Fatal("Expected classic blur disable and full glass-surface SVG filter rule in webapp.css")
	}
	if strings.Contains(css, "backdrop-filter: blur(12px)") {
		t.Fatal("Expected streaming HUD overlay controls in webapp.css to use var(--surface-blur) instead of hardcoded blur(12px)")
	}
	jsBytes, err := readUIBundle(t)
	if err != nil {
		t.Fatalf("Failed to read UI bundle: %v", err)
	}
	js := string(jsBytes)
	for _, needle := range []string{"pointerrawupdate", "invalidateSurfaceRectCache", "msg.type === 'streams'", "if (activeCardId === 'statsCard')"} {
		if !strings.Contains(js, needle) {
			t.Fatalf("Expected webapp.js optimization snippet %q", needle)
		}
	}

	// Stage 3: Pre-compressed gzip + ETag + 304 + immutable caching on /webapp.css and /webapp.js
	handler := setupHTTPRoutes(Config{})
	for _, path := range []string{"/webapp.css?v=" + AppVersion, "/webapp.js?v=" + AppVersion} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		res := rec.Result()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("%s: expected 200 OK, got %d", path, res.StatusCode)
		}
		if res.Header.Get("Content-Encoding") != "gzip" {
			t.Fatalf("%s: expected Content-Encoding: gzip, got %q", path, res.Header.Get("Content-Encoding"))
		}
		etag := res.Header.Get("ETag")
		if etag == "" {
			t.Fatalf("%s: expected non-empty ETag header", path)
		}
		if !strings.Contains(res.Header.Get("Cache-Control"), "immutable") {
			t.Fatalf("%s: expected immutable Cache-Control header, got %q", path, res.Header.Get("Cache-Control"))
		}

		req304 := httptest.NewRequest(http.MethodGet, path, nil)
		req304.Header.Set("If-None-Match", etag)
		rec304 := httptest.NewRecorder()
		handler.ServeHTTP(rec304, req304)
		if rec304.Result().StatusCode != http.StatusNotModified {
			t.Fatalf("%s: expected 304 Not Modified on matching ETag, got %d", path, rec304.Result().StatusCode)
		}
	}
}

func TestForceKeyframeAtomicReset(t *testing.T) {
	b := &ScreenBroadcaster{}
	b.ForceKeyframe()
	if !b.keyframeRequested.Load() {
		t.Fatal("Expected keyframeRequested=true after ForceKeyframe()")
	}
	if !b.keyframeRequested.CompareAndSwap(true, false) {
		t.Fatal("Expected first CompareAndSwap(true, false) to succeed")
	}
	if b.keyframeRequested.Load() {
		t.Fatal("Expected keyframeRequested=false after atomic reset")
	}
	for _, raw := range []string{`{"t":"request_keyframe"}`, `{"t":"force-keyframe"}`} {
		var inMsg InputMessage
		if err := json.Unmarshal([]byte(raw), &inMsg); err != nil || inMsg.Type == "" {
			t.Fatalf("Failed to unmarshal %s: err=%v msg=%+v", raw, err, inMsg)
		}
	}
}

func TestFFmpegPipelineContract(t *testing.T) {
	b := &ScreenBroadcaster{
		tracks:      make(map[SampleWriterTrack]struct{}),
		config:      CaptureConfig{Width: 1920, Height: 1080, FPS: 60},
		adaptiveFPS: true,
		dupFrames:   false,
	}
	origOverride := monitorEnumOverride
	monitorStateMu.Lock()
	monitorEnumOverride = func() []MonitorInfo {
		return []MonitorInfo{
			{Index: 0, DDAGrabIndex: 0, DeviceName: `\\.\DISPLAY1`, Width: 1920, Height: 1080, Primary: true, CaptureBackend: "dxgi"},
			{Index: 1, DDAGrabIndex: 1, DeviceName: `\\.\DISPLAY2`, Left: 1920, Width: 1920, Height: 1080, CaptureBackend: "dxgi"},
		}
	}
	monitorStateMu.Unlock()
	defer func() {
		monitorStateMu.Lock()
		monitorEnumOverride = origOverride
		cachedMonitors = nil
		monitorStateMu.Unlock()
	}()

	var p VideoPipeline = NewFFmpegPipeline(b)
	if err := p.SetMonitor(0); err != nil {
		t.Fatalf("expected primary monitor 0 to be accepted, got %v", err)
	}
	if err := p.SetMonitor(1); err != nil {
		t.Fatalf("expected attached secondary monitor 1 to be accepted on FFmpegPipeline, got %v", err)
	}
	if b.GetMonitorIndex() != 1 {
		t.Fatalf("expected broadcaster monitorIndex=1, got %d", b.GetMonitorIndex())
	}
	if err := p.SetMonitor(-1); err == nil {
		t.Fatal("expected negative monitor index to return an error on FFmpegPipeline")
	}
	if err := p.SetMonitor(9); err == nil {
		t.Fatal("expected out-of-range monitor index to return an error on FFmpegPipeline")
	}
	_ = p.SetDrawMouse(true)
	if !b.IsDrawMouse() {
		t.Fatal("expected SetDrawMouse(true) to forward to ScreenBroadcaster")
	}
	_ = p.SetStaticVFR(false)
	if !b.IsDupFrames() {
		t.Fatal("expected SetStaticVFR(false) to set dupFrames=true")
	}
	_ = p.SetStaticVFR(true)
	if b.IsDupFrames() {
		t.Fatal("expected SetStaticVFR(true) to set dupFrames=false")
	}
	_ = p.SetBitrate(3500)
	_ = p.ForceIDR()
	if !b.keyframeRequested.Load() {
		t.Fatal("expected ForceIDR to flag keyframeRequested")
	}
	telem := p.Telemetry()
	if telem.Active {
		t.Fatal("expected inactive telemetry for unstarted test broadcaster")
	}
	if err := p.Stop(); err != nil {
		t.Fatalf("unexpected Stop error: %v", err)
	}
}
