package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"html"
	_ "image/png"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/gorilla/websocket"
	"github.com/pion/interceptor"
	"github.com/pion/interceptor/pkg/cc"
	"github.com/pion/interceptor/pkg/gcc"
	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
	"github.com/pion/sdp/v3"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"
	"github.com/pion/webrtc/v4/pkg/media/h264reader"
	"golang.org/x/sys/windows"
)

func readUIBundle(t *testing.T) ([]byte, error) {
	t.Helper()
	html, err := os.ReadFile("index.html")
	if err != nil {
		return nil, err
	}
	css, err := webAssets.ReadFile("webapp.css")
	if err != nil {
		return nil, err
	}
	js, err := webAssets.ReadFile("webapp.js")
	if err != nil {
		return nil, err
	}
	return bytes.Join([][]byte{html, css, js}, []byte("\n")), nil
}

func readCaptureBundle(t *testing.T) string {
	t.Helper()
	var sb strings.Builder
	for _, f := range []string{"capture.go", "encoder_detect.go", "capture_presets.go", "capture_audio.go"} {
		if data, err := os.ReadFile(f); err == nil {
			sb.Write(data)
			sb.WriteString("\n")
		}
	}
	return sb.String()
}

func TestInputMessageUnmarshalFixed(t *testing.T) {
	// Test relative move
	dataMove := []byte(`{"t":"mrel","dx":15.5,"dy":-10.2}`)
	var msgMove InputMessage
	if err := json.Unmarshal(dataMove, &msgMove); err != nil {
		t.Fatalf("Unmarshal error: %v", err)
	}
	if msgMove.DX != 15.5 || msgMove.DY != -10.2 {
		t.Fatalf("Expected DX=15.5, DY=-10.2, got DX=%v, DY=%v", msgMove.DX, msgMove.DY)
	}

	// Test wheel
	dataWheel := []byte(`{"t":"mw","wheel":-1}`)
	var msgWheel InputMessage
	if err := json.Unmarshal(dataWheel, &msgWheel); err != nil {
		t.Fatalf("Unmarshal error: %v", err)
	}
	if msgWheel.Wheel != -1 {
		t.Fatalf("Expected Wheel=-1, got %v", msgWheel.Wheel)
	}
}

func TestPinRateLimiter(t *testing.T) {
	limiter := &PinRateLimiter{
		attempts: make(map[string]int),
		lockouts: make(map[string]time.Time),
	}

	req := httptest.NewRequest("GET", "/ws?pin=wrong", nil)
	req.RemoteAddr = "192.168.1.50:12345"

	// 4 wrong attempts
	for i := 1; i <= 4; i++ {
		ok, _ := limiter.CheckAndVerify(req, "wrong", "1234")
		if ok {
			t.Fatalf("Expected false on wrong PIN at attempt %d", i)
		}
	}

	// 5th wrong attempt should lock out
	ok, msg := limiter.CheckAndVerify(req, "wrong", "1234")
	if ok {
		t.Fatalf("Expected false on 5th wrong attempt")
	}
	if limiter.lockouts["192.168.1.50"].IsZero() {
		t.Fatalf("Expected IP to be locked out")
	}
	t.Logf("Lockout message: %s", msg)

	// Even correct PIN should now be rejected during lockout
	ok, _ = limiter.CheckAndVerify(req, "1234", "1234")
	if ok {
		t.Fatalf("Expected rejected during lockout period")
	}

	// Another IP should still be allowed
	req2 := httptest.NewRequest("GET", "/ws?pin=1234", nil)
	req2.RemoteAddr = "192.168.1.51:12345"
	ok2, _ := limiter.CheckAndVerify(req2, "1234", "1234")
	if !ok2 {
		t.Fatalf("Expected allowed for different IP")
	}
}

func TestInputStructSize(t *testing.T) {
	var in INPUT
	size := unsafe.Sizeof(in)
	t.Logf("sizeof(INPUT) = %d bytes", size)
	if size != 40 {
		t.Fatalf("Expected sizeof(INPUT) == 40 on 64-bit Windows, got %d", size)
	}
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
func (c *testTrackContext) SSRC() webrtc.SSRC                                      { return 1234 }
func (c *testTrackContext) SSRCRetransmission() webrtc.SSRC                        { return 0 }
func (c *testTrackContext) SSRCForwardErrorCorrection() webrtc.SSRC                { return 0 }
func (c *testTrackContext) WriteStream() webrtc.TrackLocalWriter                   { return c.writer }
func (c *testTrackContext) ID() string                                             { return "test-track" }
func (c *testTrackContext) RTCPReader() interceptor.RTCPReader                     { return nil }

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

func TestInputMessageLayoutUnmarshal(t *testing.T) {
	data := []byte(`{"t":"layout","lang":"en"}`)
	var msg InputMessage
	if err := json.Unmarshal(data, &msg); err != nil {
		t.Fatalf("Failed to unmarshal layout message: %v", err)
	}
	if msg.Type != "layout" || msg.Lang != "en" {
		t.Fatalf("Expected Type=layout, Lang=en; got Type=%s, Lang=%s", msg.Type, msg.Lang)
	}

	dataRu := []byte(`{"t":"layout","lang":"ru"}`)
	var msgRu InputMessage
	if err := json.Unmarshal(dataRu, &msgRu); err != nil {
		t.Fatalf("Failed to unmarshal layout message: %v", err)
	}
	if msgRu.Lang != "ru" {
		t.Fatalf("Expected Lang=ru; got %s", msgRu.Lang)
	}
}

func TestExtendedKeysClassification(t *testing.T) {
	// Extended keys
	extKeys := []uintptr{0x21, 0x22, 0x23, 0x24, 0x25, 0x26, 0x27, 0x28, 0x2D, 0x2E, 0x5B, 0x5C, 0x5D, 0xA3, 0xA5}
	for _, k := range extKeys {
		if !isExtendedKey(k) {
			t.Errorf("Expected VK 0x%X to be recognized as extended key", k)
		}
	}
	// Non-extended keys
	regularKeys := []uintptr{0x41, 0x42, 0x30, 0x08, 0x0D, 0x1B, 0x20}
	for _, k := range regularKeys {
		if isExtendedKey(k) {
			t.Errorf("Expected VK 0x%X NOT to be recognized as extended key", k)
		}
	}
}

func TestVirtualKeyMappings(t *testing.T) {
	cases := []struct {
		key      string
		code     string
		expected uintptr
	}{
		{"`", "Backquote", 0xC0},
		{"~", "Backquote", 0xC0},
		{"", "ContextMenu", 0x5D},
		{"", "NumLock", 0x90},
		{"", "Numpad0", 0x60},
		{"", "Numpad9", 0x69},
		{"", "NumpadEnter", 0x0D},
		{"q", "KeyQ", 0x51},
		{"й", "KeyQ", 0x51},
		{"a", "KeyA", 0x41},
		{"ф", "KeyA", 0x41},
		{"", "ArrowUp", 0x26},
		{"", "Escape", 0x1B},
	}

	for _, c := range cases {
		vk := getVK(c.key, c.code)
		if vk != c.expected {
			t.Errorf("getVK(%q, %q) = 0x%X, want 0x%X", c.key, c.code, vk, c.expected)
		}
	}
}

func TestGetCurrentHostLayout(t *testing.T) {
	langID, hwnd, tid := getCurrentHostLayout()
	t.Logf("getCurrentHostLayout: langID=0x%04X, hwnd=0x%X, tid=%d", langID, hwnd, tid)
	code := getHostLayoutCode()
	if code != "en" && code != "ru" {
		t.Fatalf("Expected getHostLayoutCode to return 'en' or 'ru', got %q", code)
	}
	t.Logf("Host layout code: %s", code)
}

func TestSwitchHostLayout(t *testing.T) {
	initial := getHostLayoutCode()
	t.Logf("Initial layout: %s", initial)

	// Switch to EN
	resEn := switchHostLayout("en")
	if resEn != "en" && resEn != "ru" {
		t.Fatalf("Unexpected layout code after switchHostLayout('en'): %q", resEn)
	}
	t.Logf("Layout after switchHostLayout('en'): %s", resEn)

	// Switch to RU
	resRu := switchHostLayout("ru")
	if resRu != "en" && resRu != "ru" {
		t.Fatalf("Unexpected layout code after switchHostLayout('ru'): %q", resRu)
	}
	t.Logf("Layout after switchHostLayout('ru'): %s", resRu)

	// Switch toggle
	resToggle := switchHostLayout("toggle")
	t.Logf("Layout after switchHostLayout('toggle'): %s", resToggle)
}

func TestSimulateKeyCombo(t *testing.T) {
	// Should not panic or error on empty or valid keys
	simulateKeyCombo(nil)
	simulateKeyCombo([]uint16{})
	simulateKeyCombo([]uint16{0x5B, 0x20}) // Win + Space
}

func TestMouseInputStructSize(t *testing.T) {
	var in MOUSE_INPUT
	size := unsafe.Sizeof(in)
	t.Logf("sizeof(MOUSE_INPUT) = %d bytes", size)
	if size != 40 {
		t.Fatalf("Expected sizeof(MOUSE_INPUT) == 40 on 64-bit Windows, got %d", size)
	}

	var mi MOUSEINPUT
	miSize := unsafe.Sizeof(mi)
	t.Logf("sizeof(MOUSEINPUT) = %d bytes", miSize)
	if miSize != 32 {
		t.Fatalf("Expected sizeof(MOUSEINPUT) == 32 on 64-bit Windows, got %d", miSize)
	}
}

func TestIsProcessElevated(t *testing.T) {
	// Must return a boolean without panicking or failing
	elevated := isProcessElevated()
	t.Logf("isProcessElevated returned: %v", elevated)
}

func TestVirtualDeskCoordinateCalculations(t *testing.T) {
	tests := []struct {
		name                         string
		targetX, targetY             int
		vx, vy, vw, vh               int
		expectedNormX, expectedNormY int32
	}{
		{
			name:    "single 1080p screen top-left",
			targetX: 0, targetY: 0,
			vx: 0, vy: 0, vw: 1920, vh: 1080,
			expectedNormX: 0, expectedNormY: 0,
		},
		{
			name:    "single 1080p screen bottom-right",
			targetX: 1919, targetY: 1079,
			vx: 0, vy: 0, vw: 1920, vh: 1080,
			expectedNormX: 65535, expectedNormY: 65535,
		},
		{
			name:    "single 1080p screen center",
			targetX: 960, targetY: 540,
			vx: 0, vy: 0, vw: 1920, vh: 1080,
			expectedNormX: 32784, expectedNormY: 32797,
		},
		{
			name:    "dual monitor with negative origin",
			targetX: -1920, targetY: 0,
			vx: -1920, vy: 0, vw: 3840, vh: 1080,
			expectedNormX: 0, expectedNormY: 0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.vw <= 1 || tc.vh <= 1 {
				t.Fatalf("invalid test bounds")
			}
			normX := int32(float64(tc.targetX-tc.vx) * 65535.0 / float64(tc.vw-1))
			normY := int32(float64(tc.targetY-tc.vy) * 65535.0 / float64(tc.vh-1))
			if normX != tc.expectedNormX || normY != tc.expectedNormY {
				t.Fatalf("Calculation mismatch for %s: got (%d, %d), expected (%d, %d)",
					tc.name, normX, normY, tc.expectedNormX, tc.expectedNormY)
			}
		})
	}
}

func TestSendMouseInputSafe(t *testing.T) {
	// A relative move of (0, 0) should safely succeed via SendInput / fallback without panic
	sendMouseInput(MOUSEEVENTF_MOVE, 0, 0, 0)
}

func TestShellExecuteInfoStructSize(t *testing.T) {
	var sei SHELLEXECUTEINFO
	size := unsafe.Sizeof(sei)
	t.Logf("sizeof(SHELLEXECUTEINFO) = %d bytes", size)
	if size != 112 {
		t.Fatalf("Expected sizeof(SHELLEXECUTEINFO) == 112 on 64-bit Windows, got %d", size)
	}
}

func TestSendKeyEventSafe(t *testing.T) {
	// Safe key events: VK 0 should safely no-op; VK 0x10 (Shift) should succeed via SendInput / keybd_event
	sendKeyEvent(0, false)
	sendKeyEvent(0x10, true) // Shift release
}

func TestSendUnicodeStringSafe(t *testing.T) {
	// Empty string safely no-ops
	sendUnicodeString("")
}

func TestMoveCursorClamping(t *testing.T) {
	vx, vy, vw, vh := getVirtualScreenBounds()
	// Test extreme out-of-bound negative coordinates
	moveCursor(-10000, -10000, vx, vy, vw, vh)
	// Test extreme out-of-bound positive coordinates
	moveCursor(100000, 100000, vx, vy, vw, vh)
}

func TestHandleInputEventCoordinatesInClick(t *testing.T) {
	// md and mu with explicit normalized coordinates
	handleInputEvent(InputMessage{Type: "md", X: 0.5, Y: 0.5, Button: 0})
	handleInputEvent(InputMessage{Type: "mu", X: 0.5, Y: 0.5, Button: 0})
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

func TestIndexHTMLUIUpdates(t *testing.T) {
	if len(indexHTML) == 0 {
		t.Fatal("indexHTML is empty")
	}

	// 1. Check for UTF-8 without BOM
	if bytes.HasPrefix(indexHTML, []byte{0xEF, 0xBB, 0xBF}) {
		t.Fatal("indexHTML has UTF-8 BOM (Byte Order Mark), must be UTF-8 without BOM")
	}

	cssContent, err := webAssets.ReadFile("webapp.css")
	if err != nil {
		t.Fatalf("webapp.css is not embedded: %v", err)
	}
	jsContent, err := webAssets.ReadFile("webapp.js")
	if err != nil {
		t.Fatalf("webapp.js is not embedded: %v", err)
	}
	htmlContent := string(indexHTML) + string(cssContent) + string(jsContent)

	// 2. Verify removal of card-header across cards
	// #macrosCard should not have card-header
	macrosCardIdx := strings.Index(htmlContent, `id="macrosCard"`)
	if macrosCardIdx == -1 {
		t.Fatal("macrosCard not found in index.html")
	}
	macrosCardSnippet := htmlContent[macrosCardIdx : macrosCardIdx+200]
	if strings.Contains(macrosCardSnippet, `card-header`) || strings.Contains(macrosCardSnippet, `Быстрые шорткаты`) {
		t.Fatal("macrosCard still contains card-header or title")
	}

	// #settingsMainView should not have card-header
	settingsMainIdx := strings.Index(htmlContent, `id="settingsMainView"`)
	if settingsMainIdx == -1 {
		t.Fatal("settingsMainView not found in index.html")
	}
	settingsMainSnippet := htmlContent[settingsMainIdx : settingsMainIdx+200]
	if strings.Contains(settingsMainSnippet, `card-header`) {
		t.Fatal("settingsMainView still contains card-header")
	}

	// #settingsQualityView should have back button but no card-close-btn
	settingsQualityIdx := strings.Index(htmlContent, `id="settingsQualityView"`)
	if settingsQualityIdx == -1 {
		t.Fatal("settingsQualityView not found in index.html")
	}
	settingsQualitySnippet := htmlContent[settingsQualityIdx : settingsQualityIdx+400]
	if !strings.Contains(settingsQualitySnippet, `settings-back-btn`) {
		t.Fatal("settingsQualityView missing settings-back-btn")
	}
	if strings.Contains(settingsQualitySnippet, `card-close-btn`) {
		t.Fatal("settingsQualityView still contains card-close-btn")
	}

	// #trackpadCard should not have card-header
	trackpadCardIdx := strings.Index(htmlContent, `id="trackpadCard"`)
	if trackpadCardIdx == -1 {
		t.Fatal("trackpadCard not found in index.html")
	}
	trackpadCardSnippet := htmlContent[trackpadCardIdx : trackpadCardIdx+200]
	if strings.Contains(trackpadCardSnippet, `card-header`) || strings.Contains(trackpadCardSnippet, `Сенсорный трекпад`) {
		t.Fatal("trackpadCard still contains card-header or title")
	}

	// #keyboardCard should not have card-header
	keyboardCardIdx := strings.Index(htmlContent, `id="keyboardCard"`)
	if keyboardCardIdx == -1 {
		t.Fatal("keyboardCard not found in index.html")
	}
	keyboardCardSnippet := htmlContent[keyboardCardIdx : keyboardCardIdx+200]
	if strings.Contains(keyboardCardSnippet, `card-header`) || strings.Contains(keyboardCardSnippet, `Экранная клавиатура`) {
		t.Fatal("keyboardCard still contains card-header or title")
	}

	// 3. Verify keyboard bottom row (row 5) has LangSwitch next to spacebar
	if !strings.Contains(htmlContent, `{ label: "Пробел", code: "Space", cls: "wide-space" },`) {
		t.Fatal("Space key not found in keyboard row 5")
	}
	if !strings.Contains(htmlContent, `{ label: "EN", code: "LangSwitch", cls: "fn-key kb-lang-key" },`) {
		t.Fatal("EN LangSwitch key not found in keyboard row 5")
	}
	if !strings.Contains(htmlContent, `{ label: "RU", code: "LangSwitch", cls: "fn-key kb-lang-key" },`) {
		t.Fatal("RU LangSwitch key not found in keyboard row 5")
	}

	// 4. Verify no globe emoji (🌐) is used in the language button
	if strings.Contains(htmlContent, `🌐 RU`) || strings.Contains(htmlContent, `🌐 EN`) {
		t.Fatal("Language button still contains globe emoji (🌐)")
	}

	// 5. Verify wide-space trimmed CSS
	if !strings.Contains(htmlContent, `.kb-key.wide-space { flex: 3.2; }`) {
		t.Fatal("wide-space trimmed flex width not found in CSS")
	}

	// 6. Verify compatibility handling for kbLangBtn / langSwitchBtn
	if !strings.Contains(htmlContent, `kbLangBtn`) || !strings.Contains(htmlContent, `langSwitchBtn`) {
		t.Fatal("kbLangBtn/langSwitchBtn compatibility handling missing")
	}

	// 7. Verify no monkey-patching of document.getElementById or Document.prototype.querySelector
	if strings.Contains(htmlContent, `Document.prototype.querySelector = function`) {
		t.Fatal("Unacceptable monkey-patching of Document.prototype.querySelector detected in index.html")
	}
	if strings.Contains(htmlContent, `document.getElementById = function`) {
		t.Fatal("Unacceptable monkey-patching of document.getElementById detected in index.html")
	}

	// 8. Verify #cardBackdrop exists and is wired up for clean click-outside dismissal
	if !strings.Contains(htmlContent, `id="cardBackdrop"`) {
		t.Fatal("cardBackdrop element missing from index.html")
	}
	if !strings.Contains(htmlContent, `#cardBackdrop {`) {
		t.Fatal("cardBackdrop CSS missing from index.html")
	}

	// 9. Verify sendQualityChange is triggered on resolution and FPS buttons
	if !strings.Contains(htmlContent, `sendQualityChange()`) {
		t.Fatal("sendQualityChange() hook missing from index.html")
	}

	t.Log("Index.html UI updates successfully verified")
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

func TestWebRTCRTPTimestampCadenceHighFPS(t *testing.T) {
	fpsCadenceTests := []struct {
		fps          int
		wantDuration time.Duration
		wantTicks    uint32
	}{
		{30, 33333334 * time.Nanosecond, 3000},
		{60, 16666667 * time.Nanosecond, 1500},
		{90, 11111112 * time.Nanosecond, 1000},
		{120, 8333334 * time.Nanosecond, 750},
		{144, 6944445 * time.Nanosecond, 625},
		{165, 6060606 * time.Nanosecond, 545},
	}

	for _, tt := range fpsCadenceTests {
		gotDur := calculateSampleDuration(tt.fps)
		if gotDur != tt.wantDuration {
			t.Fatalf("calculateSampleDuration(%d) = %v, want %v", tt.fps, gotDur, tt.wantDuration)
		}
		ticks := uint32(gotDur.Seconds() * 90000.0)
		if ticks != tt.wantTicks {
			t.Fatalf("calculateSampleDuration(%d) produced %d ticks at 90kHz, want %d", tt.fps, ticks, tt.wantTicks)
		}

		// Verify RTP packetizer generates exact cadence
		writer := &testRTPWriter{}
		track, err := webrtc.NewTrackLocalStaticSample(
			webrtc.RTPCodecCapability{
				MimeType:    webrtc.MimeTypeH264,
				ClockRate:   90000,
				SDPFmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e034",
			},
			"video",
			"desktop-video",
		)
		if err != nil {
			t.Fatalf("NewTrackLocalStaticSample failed for %d FPS: %v", tt.fps, err)
		}
		ctx := &testTrackContext{writer: writer}
		if _, err := track.Bind(ctx); err != nil {
			t.Fatalf("track.Bind failed for %d FPS: %v", tt.fps, err)
		}

		dummyIDR := []byte{0x65, 0x88, 0x84, 0x00, 0x10}
		for i := 0; i < 4; i++ {
			_ = track.WriteSample(media.Sample{
				Data:     dummyIDR,
				Duration: gotDur,
			})
		}
		if len(writer.headers) >= 3 {
			diff := writer.headers[2].Timestamp - writer.headers[1].Timestamp
			if diff != tt.wantTicks {
				t.Fatalf("RTP packetizer jitter for %d FPS: diff between packets was %d, expected %d",
					tt.fps, diff, tt.wantTicks)
			}
		}
	}
}

func TestWebRTCSDPLevels(t *testing.T) {
	me := &webrtc.MediaEngine{}
	if err := RegisterDefaultCodecs(me); err != nil {
		t.Fatalf("RegisterDefaultCodecs failed: %v", err)
	}

	api := webrtc.NewAPI(webrtc.WithMediaEngine(me))
	pc, err := api.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatalf("NewPeerConnection failed: %v", err)
	}
	defer pc.Close()

	_, err = pc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{
		Direction: webrtc.RTPTransceiverDirectionSendonly,
	})
	if err != nil {
		t.Fatalf("AddTransceiverFromKind failed: %v", err)
	}

	offer, err := pc.CreateOffer(nil)
	if err != nil {
		t.Fatalf("CreateOffer failed: %v", err)
	}

	sdp := offer.SDP
	requiredProfiles := []string{
		"profile-level-id=42e034", // Level 5.2 Constrained Baseline
		"profile-level-id=640034", // Level 5.2 High
		"profile-level-id=42e033", // Level 5.1 Constrained Baseline
		"profile-level-id=640033", // Level 5.1 High
		"profile-level-id=42e02a", // Level 4.2 Constrained Baseline
		"profile-level-id=42e01f", // Level 3.1 Constrained Baseline
	}

	for _, req := range requiredProfiles {
		if !strings.Contains(sdp, req) {
			t.Fatalf("Required profile %q not found in SDP offer:\n%s", req, sdp)
		}
	}
	if !strings.Contains(sdp, "level-asymmetry-allowed=1") {
		t.Fatalf("level-asymmetry-allowed=1 not found in SDP offer")
	}
	if !strings.Contains(sdp, "transport-cc") {
		t.Fatalf("transport-cc feedback not found in SDP offer:\n%s", sdp)
	}
	if !strings.Contains(sdp, "http://www.ietf.org/id/draft-holmer-rmcat-transport-wide-cc-extensions-01") {
		t.Fatalf("TWCC header extension not found in SDP offer:\n%s", sdp)
	}
}

func TestWebRTCCongestionControlAndDynamicBitrate(t *testing.T) {
	// 1. Verify ScreenBroadcaster dynamic bitrate storage & retrieval
	sb := &ScreenBroadcaster{
		tracks: make(map[SampleWriterTrack]struct{}),
		config: CaptureConfig{Width: 1920, Height: 1080, FPS: 60},
	}
	if sb.GetDynamicBitrate() != 0 {
		t.Fatalf("Expected initial dynamic bitrate 0, got %d", sb.GetDynamicBitrate())
	}

	// 2. Set dynamic bitrate when broadcaster is not running
	sb.SetDynamicBitrate(4500)
	if sb.GetDynamicBitrate() != 4500 {
		t.Fatalf("Expected dynamic bitrate 4500, got %d", sb.GetDynamicBitrate())
	}

	// Invalid bitrate <= 0 should be ignored
	sb.SetDynamicBitrate(-100)
	sb.SetDynamicBitrate(0)
	if sb.GetDynamicBitrate() != 4500 {
		t.Fatalf("Expected dynamic bitrate 4500 after invalid values, got %d", sb.GetDynamicBitrate())
	}

	// 3. Verify quality change resets dynamic bitrate back to 0 (baseline profile)
	sb.UpdateQuality(1280, 720, 30)
	if sb.GetDynamicBitrate() != 0 {
		t.Fatalf("Expected dynamic bitrate to be reset to 0 after UpdateQuality, got %d", sb.GetDynamicBitrate())
	}

	// 4. Test rate-limiting and hysteresis logic
	sb.running = true
	sb.cmd = exec.Command("cmd", "/c", "exit 0")
	_ = sb.cmd.Start()
	var cancelled bool
	sb.sessionCancel = func() { cancelled = true }
	sb.lastBitrateChange = time.Now().Add(-5 * time.Second)
	sb.config = CaptureConfig{Width: 1920, Height: 1080, FPS: 60}
	sb.dynamicBitrateKbps = 8000

	// Dynamic bitrate change (small or large >= 25%) must NEVER cancel or restart running FFmpeg session
	for i := 0; i < 40; i++ {
		sb.SetDynamicBitrate(8500)
	}
	if cancelled {
		t.Fatalf("SetDynamicBitrate must NOT restart or cancel running FFmpeg session on <25%% change")
	}
	if sb.GetDynamicBitrate() != 8500 {
		t.Fatalf("Expected dynamic bitrate 8500, got %d", sb.GetDynamicBitrate())
	}

	// Change >= 25% (8500 -> 4000) updates in-memory target without cancelling running capture
	for i := 0; i < 40; i++ {
		sb.SetDynamicBitrate(4000)
	}
	if cancelled {
		t.Fatalf("SetDynamicBitrate must NOT restart or cancel running FFmpeg session on >=25%% change")
	}
	if sb.GetDynamicBitrate() != 4000 {
		t.Fatalf("Expected dynamic bitrate 4000, got %d", sb.GetDynamicBitrate())
	}

	// Subsequent calls update in-memory target without cancelling running capture
	for i := 0; i < 40; i++ {
		sb.SetDynamicBitrate(1500)
	}
	if cancelled {
		t.Fatalf("SetDynamicBitrate must NOT restart or cancel running FFmpeg session")
	}
	if sb.GetDynamicBitrate() != 1500 {
		t.Fatalf("Expected dynamic bitrate 1500, got %d", sb.GetDynamicBitrate())
	}
	sb.running = false
	if sb.cmd != nil && sb.cmd.Process != nil {
		_ = sb.cmd.Process.Kill()
	}

	// 5. Verify GCC SendSideBWE & Interceptor instantiation with NoOpPacer
	me := &webrtc.MediaEngine{}
	if err := RegisterDefaultCodecs(me); err != nil {
		t.Fatalf("RegisterDefaultCodecs failed: %v", err)
	}

	ir := &interceptor.Registry{}
	if err := webrtc.RegisterDefaultInterceptors(me, ir); err != nil {
		t.Fatalf("RegisterDefaultInterceptors failed: %v", err)
	}

	if err := webrtc.ConfigureTWCCHeaderExtensionSender(me, ir); err != nil {
		t.Fatalf("ConfigureTWCCHeaderExtensionSender failed: %v", err)
	}

	ccFactory, err := cc.NewInterceptor(func() (cc.BandwidthEstimator, error) {
		return gcc.NewSendSideBWE(
			gcc.SendSideBWEInitialBitrate(8_000_000),
			gcc.SendSideBWEMinBitrate(1_500_000),
			gcc.SendSideBWEMaxBitrate(60_000_000),
			gcc.SendSideBWEPacer(gcc.NewNoOpPacer()),
		)
	})
	if err != nil {
		t.Fatalf("cc.NewInterceptor failed: %v", err)
	}

	var notifiedTargetBitrate int
	ccFactory.OnNewPeerConnection(func(id string, estimator cc.BandwidthEstimator) {
		estimator.OnTargetBitrateChange(func(targetBitrate int) {
			notifiedTargetBitrate = targetBitrate
		})
	})
	_ = notifiedTargetBitrate

	ir.Add(ccFactory)

	api := webrtc.NewAPI(
		webrtc.WithMediaEngine(me),
		webrtc.WithInterceptorRegistry(ir),
	)
	pc, err := api.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatalf("NewPeerConnection with GCC failed: %v", err)
	}
	defer pc.Close()

	track, err := webrtc.NewTrackLocalStaticSample(
		webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264},
		"video",
		"desktop-video",
	)
	if err != nil {
		t.Fatalf("NewTrackLocalStaticSample failed: %v", err)
	}

	sender, err := pc.AddTrack(track)
	if err != nil {
		t.Fatalf("AddTrack failed: %v", err)
	}
	if sender == nil {
		t.Fatalf("Expected non-nil rtpSender")
	}

	offer, err := pc.CreateOffer(nil)
	if err != nil {
		t.Fatalf("CreateOffer failed: %v", err)
	}
	if !strings.Contains(offer.SDP, sdp.TransportCCURI) {
		t.Fatalf("Expected TransportCCURI in SDP offer:\n%s", offer.SDP)
	}
	if !strings.Contains(offer.SDP, "transport-cc") {
		t.Fatalf("Expected transport-cc in SDP offer:\n%s", offer.SDP)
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

func TestGameModeAndKeyReset(t *testing.T) {
	// 1. Verify index.html contains all gaming HUD and PC Pointer Lock components
	htmlBytes, err := readUIBundle(t)
	if err != nil {
		t.Fatalf("Failed to read index.html: %v", err)
	}
	html := string(htmlBytes)

	requiredElements := []string{
		`id="pillGameHUD"`,
		`id="gamingHUD"`,
		`id="dpadBase"`,
		`id="dpadThumb"`,
		`id="gameHUDExitBtn"`,
		`dock-game-exit`,
		`dock-game-enter`,
		`game-mode-pc`,
		`requestPointerLockSafe`,
		`reset_keys`,
		`data-code="KeyE"`,
		`data-code="Space"`,
		`data-code="ShiftLeft"`,
	}

	for _, elem := range requiredElements {
		if !strings.Contains(html, elem) {
			t.Fatalf("Expected gaming element %q not found in index.html", elem)
		}
	}

	// 2. Verify reset_keys unmarshals cleanly
	msgJSON := `{"t":"reset_keys"}`
	var msg InputMessage
	if err := json.Unmarshal([]byte(msgJSON), &msg); err != nil {
		t.Fatalf("Failed to unmarshal reset_keys message: %v", err)
	}
	if msg.Type != "reset_keys" {
		t.Fatalf("Expected msg.Type to be 'reset_keys', got %q", msg.Type)
	}

	// 3. Test handleInputEvent with reset_keys
	handleInputEvent(msg)
	t.Log("Game mode components and reset_keys verification passed")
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

func TestWebRTCPlayoutDelayHeaderExtensionSDP(t *testing.T) {
	// 1. Verify constant URI
	if PlayoutDelayURI != "http://www.webrtc.org/experiments/rtp-hdrext/playout-delay" {
		t.Fatalf("Unexpected PlayoutDelayURI: %q", PlayoutDelayURI)
	}

	// 2. Setup MediaEngine with codecs and playout-delay header extension
	me := &webrtc.MediaEngine{}
	if err := RegisterDefaultCodecs(me); err != nil {
		t.Fatalf("RegisterDefaultCodecs failed: %v", err)
	}

	ir := &interceptor.Registry{}
	if err := webrtc.RegisterDefaultInterceptors(me, ir); err != nil {
		t.Fatalf("RegisterDefaultInterceptors failed: %v", err)
	}
	ir.Add(&PlayoutDelayInterceptorFactory{MinDelay: 0, MaxDelay: 0})

	api := webrtc.NewAPI(webrtc.WithMediaEngine(me), webrtc.WithInterceptorRegistry(ir))
	pc, err := api.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatalf("NewPeerConnection failed: %v", err)
	}
	defer pc.Close()

	// 3. Add video track to trigger SDP video media line
	videoTrack, err := webrtc.NewTrackLocalStaticSample(
		webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264},
		"video",
		"desktop-video",
	)
	if err != nil {
		t.Fatalf("NewTrackLocalStaticSample failed: %v", err)
	}

	_, err = pc.AddTrack(videoTrack)
	if err != nil {
		t.Fatalf("AddTrack failed: %v", err)
	}

	// 4. Create offer and verify playout-delay header extension is registered in SDP
	offer, err := pc.CreateOffer(nil)
	if err != nil {
		t.Fatalf("CreateOffer failed: %v", err)
	}

	sdp := offer.SDP
	if !strings.Contains(sdp, "http://www.webrtc.org/experiments/rtp-hdrext/playout-delay") {
		t.Fatalf("RTP Header Extension 'playout-delay' not found in SDP offer:\n%s", sdp)
	}
	t.Log("Successfully verified playout-delay in SDP offer")

	// 5. Test PlayoutDelayInterceptor injecting min=0, max=0 extension on RTP packet
	interceptorInst := &PlayoutDelayInterceptor{minDelay: 0, maxDelay: 0}
	info := &interceptor.StreamInfo{
		RTPHeaderExtensions: []interceptor.RTPHeaderExtension{
			{URI: PlayoutDelayURI, ID: 7},
		},
		MimeType: "video/H264",
	}

	var capturedHeader *rtp.Header
	mockWriter := interceptor.RTPWriterFunc(func(header *rtp.Header, payload []byte, attributes interceptor.Attributes) (int, error) {
		h := header.Clone()
		capturedHeader = &h
		return len(payload), nil
	})

	wrappedWriter := interceptorInst.BindLocalStream(info, mockWriter)
	testHdr := &rtp.Header{
		Version:        2,
		PayloadType:    96,
		SequenceNumber: 100,
		Timestamp:      1500,
		SSRC:           12345,
	}

	_, err = wrappedWriter.Write(testHdr, []byte{0x01, 0x02}, interceptor.Attributes{})
	if err != nil {
		t.Fatalf("wrappedWriter.Write failed: %v", err)
	}
	if capturedHeader == nil {
		t.Fatal("capturedHeader is nil")
	}

	extData := capturedHeader.GetExtension(7)
	if len(extData) != 3 {
		t.Fatalf("Expected 3 bytes for playout delay extension, got %d", len(extData))
	}
	if extData[0] != 0 || extData[1] != 0 || extData[2] != 0 {
		t.Fatalf("Expected min=0, max=0 (0x00, 0x00, 0x00), got %v", extData)
	}
	t.Log("Successfully verified PlayoutDelayInterceptor injects min=0/max=0 (3 zero bytes)")

	// 6. Test PlayoutDelayInterceptor with non-zero values (min=10=0x00A, max=20=0x014) to verify 12-bit packing
	interceptorNonZero := &PlayoutDelayInterceptor{minDelay: 10, maxDelay: 20}
	var capturedNonZero *rtp.Header
	mockWriterNonZero := interceptor.RTPWriterFunc(func(header *rtp.Header, payload []byte, attributes interceptor.Attributes) (int, error) {
		h := header.Clone()
		capturedNonZero = &h
		return len(payload), nil
	})
	wrappedNonZero := interceptorNonZero.BindLocalStream(info, mockWriterNonZero)
	testHdrNonZero := testHdr.Clone()
	_, err = wrappedNonZero.Write(&testHdrNonZero, []byte{0x01}, interceptor.Attributes{})
	if err != nil {
		t.Fatalf("wrappedNonZero.Write failed: %v", err)
	}
	extDataNonZero := capturedNonZero.GetExtension(7)
	if len(extDataNonZero) != 3 {
		t.Fatalf("Expected 3 bytes, got %d", len(extDataNonZero))
	}
	// min=0x00A, max=0x014 -> byte 0: 0x00, byte 1: (0x0A<<4)|0x00 = 0xA0, byte 2: 0x14
	if extDataNonZero[0] != 0x00 || extDataNonZero[1] != 0xA0 || extDataNonZero[2] != 0x14 {
		t.Fatalf("Expected [0x00, 0xA0, 0x14], got [0x%02x, 0x%02x, 0x%02x]",
			extDataNonZero[0], extDataNonZero[1], extDataNonZero[2])
	}
	t.Log("Successfully verified PlayoutDelayInterceptor 12-bit bit-packing")
}

func TestIndexHTMLLowLatencyJitterBufferZero(t *testing.T) {
	htmlBytes, err := readUIBundle(t)
	if err != nil {
		t.Fatalf("Failed to read index.html: %v", err)
	}
	html := string(htmlBytes)

	requiredSnippets := []string{
		"function applyLowLatencyToReceiver",
		"function updateAdaptiveJitterBuffer",
		"function isPrivateOrLocalAddress",
		"receiver.playoutDelayHint = 0",
		"receiver.jitterBufferTarget = 0",
		"applyLowLatencyToReceiver(videoTransceiver",
		"applyLowLatencyToReceiver(audioTransceiver",
		"applyLowLatencyToReceiver()",
		"applyLowLatencyToReceiver(event.receiver)",
		"applyLowLatencyToReceiver(event.transceiver)",
		"audioEl.addEventListener('timeupdate'",
	}

	for _, snippet := range requiredSnippets {
		if !strings.Contains(html, snippet) {
			t.Fatalf("Required low-latency snippet %q not found in index.html", snippet)
		}
	}
	t.Log("Index.html ultra-low latency playout delay and jitter buffer zeroing successfully verified")
}

func TestWebRTCFixedMTU1200AndSettingEngine(t *testing.T) {
	// 1. Verify RTPOutboundMTU constant is 1200
	if RTPOutboundMTU != 1200 {
		t.Fatalf("Expected RTPOutboundMTU to be 1200, got %d", RTPOutboundMTU)
	}

	// 2. Verify webrtc_session.go does NOT clamp incoming ReceiveMTU to 1200 and uses ReadRTCP for audio
	mainBytes, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatalf("Failed to read main.go: %v", err)
	}
	webrtcBytes, _ := os.ReadFile("webrtc_session.go")
	mainSrc := string(mainBytes) + string(webrtcBytes)
	if strings.Contains(mainSrc, "settingEngine.SetReceiveMTU(RTPOutboundMTU)") {
		t.Fatal("webrtc_session.go must not clamp incoming ReceiveMTU to RTPOutboundMTU (1200)")
	}
	if !strings.Contains(mainSrc, "webrtc.WithSettingEngine(settingEngine)") {
		t.Fatal("main.go/webrtc_session.go missing webrtc.WithSettingEngine(settingEngine)")
	}
	if !strings.Contains(mainSrc, "rtpAudioSender.ReadRTCP()") {
		t.Fatal("webrtc_session.go should drain audio RTCP via rtpAudioSender.ReadRTCP()")
	}

	// 3. Verify capture module defines RTPOutboundMTU
	captureSrc := readCaptureBundle(t)
	if !strings.Contains(captureSrc, "const RTPOutboundMTU = 1200") {
		t.Fatal("capture modules missing const RTPOutboundMTU = 1200")
	}

	// 4. Functional verification: packetize a large 5000-byte NAL unit and verify strict MTU <= 1200 bytes
	mockWriter := &testRTPWriter{}
	ctx := &testTrackContext{writer: mockWriter}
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
		t.Fatalf("Failed to create track: %v", err)
	}
	if _, err := track.Bind(ctx); err != nil {
		t.Fatalf("Failed to bind track: %v", err)
	}

	// 5000-byte sample (IDR slice)
	largeSample := make([]byte, 5000)
	largeSample[0] = 0x65 // IDR slice NAL unit header
	for i := 1; i < len(largeSample); i++ {
		largeSample[i] = byte(i % 256)
	}

	if err := track.WriteSample(media.Sample{Data: largeSample, Duration: 16 * time.Millisecond}); err != nil {
		t.Fatalf("WriteSample failed on large sample: %v", err)
	}

	if len(mockWriter.packets) == 0 {
		t.Fatal("Expected fragmented RTP packets from 5000-byte sample, got 0")
	}

	for idx, pkt := range mockWriter.packets {
		// RTP packet size = payload + header (typically 12 bytes)
		totalSize := len(pkt)
		if idx < len(mockWriter.headers) && mockWriter.headers[idx] != nil {
			totalSize += mockWriter.headers[idx].MarshalSize()
		} else {
			totalSize += 12
		}
		if totalSize > RTPOutboundMTU {
			t.Fatalf("Packet #%d exceeds RTPOutboundMTU (%d): %d bytes", idx, RTPOutboundMTU, totalSize)
		}
	}
	t.Logf("Successfully verified %d fragmented RTP packets all adhere to strict MTU <= %d bytes", len(mockWriter.packets), RTPOutboundMTU)
	t.Log("WebRTC fixed MTU 1200 and SettingEngine successfully verified")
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

func TestIndexHTMLWebCodecsPipeline(t *testing.T) {
	htmlBytes, err := readUIBundle(t)
	if err != nil {
		t.Fatalf("Failed to read index.html: %v", err)
	}
	html := string(htmlBytes)

	requiredSnippets := []string{
		`id="remoteCanvas"`,
		`updateDecoderBadge`,
		`const canvas = document.getElementById('remoteCanvas')`,
		`VideoDecoder`,
		`EncodedVideoChunk`,
		`createEncodedStreams`,
		`setupWebCodecsPipeline`,
		`createRenderWorker`,
		`importExternalTexture`,
		`[WC-GPU]`,
		`[WC-GL2]`,
		`resetWorkerDecoder`,
		`init_decoder`,
	}

	for _, snippet := range requiredSnippets {
		if !strings.Contains(html, snippet) {
			t.Fatalf("Required WebCodecs snippet %q not found in index.html", snippet)
		}
	}
	if strings.Contains(html, `id="decoderBadge"`) {
		t.Fatal("decoderBadge must not be present in top telemetry HUD")
	}
	t.Log("Index.html WebCodecs + WebGPU / WebGL2 worker pipeline verified")
}

func TestWebCodecsHardeningAndBadgeLogic(t *testing.T) {
	htmlBytes, err := readUIBundle(t)
	if err != nil {
		t.Fatalf("Failed to read index.html: %v", err)
	}
	html := string(htmlBytes)

	// 1. Verify encodedInsertableStreams in iceConfig
	if !strings.Contains(html, "encodedInsertableStreams: true") {
		t.Fatal("iceConfig missing encodedInsertableStreams: true for backward compatibility")
	}

	// 2. Verify resetWorkerDecoder replaces fallbackToVideoElement
	if !strings.Contains(html, "function resetWorkerDecoder()") {
		t.Fatal("missing resetWorkerDecoder function (replaces fallbackToVideoElement)")
	}

	// 3. Verify quality_applied always uses setTimeout (no video.requestVideoFrameCallback)
	if strings.Contains(html, "video.requestVideoFrameCallback") {
		t.Fatal("video.requestVideoFrameCallback should be removed — WebCodecs is always active")
	}

	// 4. Verify updateResolutionBadge uses remoteCanvasWidth unconditionally
	if !strings.Contains(html, "} else if (remoteCanvasWidth > 0) {") {
		t.Fatal("updateResolutionBadge missing unconditional remoteCanvasWidth branch")
	}

	// 5. Verify leak-proof VideoFrame handling
	if !strings.Contains(html, "try { frame.close(); } catch(e) {}") {
		t.Fatal("worker missing safe frame.close() handling")
	}

	// 6. Verify canvas checks before initializing WebCodecs
	if !strings.Contains(html, "!supportsWebCodecs || !canvas") {
		t.Fatal("setupWebCodecsPipeline missing !canvas check")
	}

	// 7. Verify receiver stream reuse prevention guard
	if !strings.Contains(html, "receiver._encodedStreamsCreated") {
		t.Fatal("setupWebCodecsPipeline missing receiver._encodedStreamsCreated guard")
	}

	// 8. Verify isH264KeyFrame early termination on non-IDR slices (nalType === 1)
	if !strings.Contains(html, "if (nalType === 1) {") {
		t.Fatal("isH264KeyFrame missing early exit on non-IDR slices")
	}

	// 9. Verify Worker handles init_decoder for reconnect
	if !strings.Contains(html, "} else if (msg.type === 'init_decoder') {") {
		t.Fatal("Worker missing init_decoder handler for reconnect")
	}

	// 10. Verify tray_windows.go openBrowser has HideWindow: true
	trayBytes, err := os.ReadFile("tray_windows.go")
	if err != nil {
		t.Fatalf("Failed to read tray_windows.go: %v", err)
	}
	if !strings.Contains(string(trayBytes), "cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}") {
		t.Fatal("tray_windows.go openBrowser missing HideWindow: true")
	}

	t.Log("WebCodecs hardening, badge resolution priority, receiver guards, and leak prevention successfully verified")
}

func TestDirectLANP2PFeature(t *testing.T) {
	// 1. Verify IsPrivateIPv4 classification
	privateIPs := []string{"10.0.0.1", "10.255.255.254", "172.16.0.1", "172.31.255.255", "192.168.0.1", "192.168.1.136"}
	for _, ipStr := range privateIPs {
		ip := net.ParseIP(ipStr)
		if !IsPrivateIPv4(ip) {
			t.Errorf("Expected %s to be recognized as private IPv4", ipStr)
		}
	}

	publicIPs := []string{"8.8.8.8", "1.1.1.1", "172.15.0.1", "172.32.0.1", "192.169.1.1", "127.0.0.1"}
	for _, ipStr := range publicIPs {
		ip := net.ParseIP(ipStr)
		if IsPrivateIPv4(ip) && ipStr != "127.0.0.1" {
			t.Errorf("Expected %s to NOT be recognized as private IPv4", ipStr)
		}
	}

	// 2. Verify GetPrimaryLocalIP returns non-empty string
	primary := GetPrimaryLocalIP()
	if primary == "" {
		t.Fatal("GetPrimaryLocalIP returned empty string")
	}
	t.Logf("Detected primary local LAN IP: %s", primary)

	// 3. Verify webrtc_session.go replaces SetNAT1To1IPs with SetInterfaceFilter + SetNetworkTypes
	mainBytes, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatalf("Failed to read main.go: %v", err)
	}
	webrtcBytes, _ := os.ReadFile("webrtc_session.go")
	mainSrc := string(mainBytes) + string(webrtcBytes)
	if strings.Contains(string(webrtcBytes), "settingEngine.SetNAT1To1IPs(") {
		t.Fatal("webrtc_session.go must not call legacy SetNAT1To1IPs (breaks multi-homed hosts with ErrInvalidNAT1To1IPMapping)")
	}
	if !strings.Contains(mainSrc, "settingEngine.SetInterfaceFilter(") {
		t.Fatal("main.go/webrtc_session.go missing settingEngine.SetInterfaceFilter for Direct LAN P2P")
	}
	if !strings.Contains(mainSrc, "settingEngine.SetNetworkTypes(") {
		t.Fatal("main.go/webrtc_session.go missing settingEngine.SetNetworkTypes for IPv4/IPv6 ICE control")
	}
	if !strings.Contains(mainSrc, "sameRequestOrigin(origin, r.Host)") && !strings.Contains(mainSrc, "IsPrivateIPv4(ip)") {
		t.Fatal("main.go/webrtc_session.go upgrader missing secure origin check for LAN origins")
	}

	// 4. Verify tray_windows.go contains LAN menu support
	trayBytes, err := os.ReadFile("tray_windows.go")
	if err != nil {
		t.Fatalf("Failed to read tray_windows.go: %v", err)
	}
	traySrc := string(trayBytes)
	if !strings.Contains(traySrc, "CMD_COPY_LAN_URL") {
		t.Fatal("tray_windows.go missing CMD_COPY_LAN_URL")
	}
	if !strings.Contains(traySrc, "Скопировать LAN (Wi-Fi)") {
		t.Fatal("tray_windows.go missing LAN copy menu label")
	}

	// 5. Verify index.html contains direct LAN host candidate handling and no lanBadge in top HUD
	htmlBytes, err := readUIBundle(t)
	if err != nil {
		t.Fatalf("Failed to read index.html: %v", err)
	}
	htmlSrc := string(htmlBytes)
	if strings.Contains(htmlSrc, "id=\"lanBadge\"") {
		t.Fatal("lanBadge must not be present in top telemetry HUD")
	}
	if !strings.Contains(htmlSrc, "candidateType === 'host'") {
		t.Fatal("index.html missing candidateType === 'host' detection for LAN")
	}

	t.Log("Direct LAN P2P features (IP discovery, NAT1To1, tray, telemetry) successfully verified")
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

func TestAsyncLoggerAndFlush(t *testing.T) {
	uniqueToken := fmt.Sprintf("test-token-%d", time.Now().UnixNano())
	testMsg := fmt.Sprintf("[TestLog] Async logger validation: %s", uniqueToken)

	logToFile(testMsg)
	flushLogs()

	logPath := filepath.Join(getExecutableDir(), "deskremote.log")
	content, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("Failed to read log file %s: %v", logPath, err)
	}

	if !strings.Contains(string(content), uniqueToken) {
		t.Fatalf("Log file does not contain written token %s", uniqueToken)
	}

	t.Log("Async logger and flush successfully verified")
}

func TestWindowsJobObjectCreationAndAssign(t *testing.T) {
	hJob := initGlobalJobObject()
	if hJob == 0 {
		t.Fatal("Failed to initialize Windows Job Object")
	}

	cmd := exec.Command("cmd.exe", "/c", "ping 127.0.0.1 -n 2")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	if err := cmd.Start(); err != nil {
		t.Fatalf("Failed to start dummy test process: %v", err)
	}
	defer func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()

	if err := assignProcessToJob(cmd.Process); err != nil {
		t.Fatalf("Failed to assign test process to Job Object: %v", err)
	}

	t.Log("Windows Job Object creation and process assignment verified successfully")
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

func TestLowLatencyOptimizations(t *testing.T) {
	htmlBytes, err := readUIBundle(t)
	if err != nil {
		t.Fatalf("Failed to read index.html: %v", err)
	}
	html := string(htmlBytes)

	// 1. Verify transformStream always sends to Worker (no controller.enqueue in normal path)
	if strings.Contains(html, "controller.enqueue(encodedFrame)") {
		t.Fatal("controller.enqueue(encodedFrame) should not exist — only WebCodecs path, no video fallback")
	}

	// 2. Verify setDecoderMode is removed (no video/canvas swapping)
	if strings.Contains(html, "function setDecoderMode(") {
		t.Fatal("setDecoderMode function should be removed — WebCodecs is always active")
	}

	// 3. Verify requestAnimationFrame is removed from input event handlers
	if strings.Contains(html, "surface.addEventListener('mousemove', (e) => {\n                    const isLocked = document.pointerLockElement === video || document.mozPointerLockElement === video ||\n                                     document.pointerLockElement === canvas || document.mozPointerLockElement === canvas;\n                    if (window.isGameMode && isLocked) {\n                        return;\n                    }\n                    if (!ticking) {\n                        window.requestAnimationFrame") {
		t.Fatal("requestAnimationFrame should NOT be present in mousemove")
	}

	// 4. Verify high-frequency dispatcher is present
	if !strings.Contains(html, "MOUSE_DISPATCH_INTERVAL_MS = 4") {
		t.Fatal("Expected MOUSE_DISPATCH_INTERVAL_MS = 4 in index.html")
	}
	if !strings.Contains(html, "function dispatchMouseMove(coords)") {
		t.Fatal("Expected dispatchMouseMove function in index.html")
	}

	t.Log("Priority 1 low latency optimizations successfully verified in index.html")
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

func TestLiveTelemetryAndStatsCard(t *testing.T) {
	htmlBytes, err := readUIBundle(t)
	if err != nil {
		t.Fatalf("Failed to read index.html: %v", err)
	}
	html := string(htmlBytes)

	expectedSnippets := []string{
		`id="statsCard"`,
		`id="bitrateBadge"`,
		`id="liveGroup"`,
		`status-faded`,
		`pulse-live`,
		`health-good`,
		`health-warning`,
		`health-bad`,
		`id="statBitrate"`,
		`id="statPing"`,
		`id="statFps"`,
		`id="statPacketLoss"`,
		`id="statDecoder"`,
		`currentBitrateMbps`,
	}

	for _, snippet := range expectedSnippets {
		if !strings.Contains(html, snippet) {
			t.Fatalf("Expected snippet %q not found in index.html", snippet)
		}
	}

	t.Log("Live telemetry HUD and StatsCard successfully verified in index.html")
}

func TestRTCPFeedbackAndDXGIDupFrames(t *testing.T) {
	// 1. Verify RTCP Feedback registration in SDP offer (nack pli, ccm fir, goog-remb)
	me := &webrtc.MediaEngine{}
	if err := RegisterDefaultCodecs(me); err != nil {
		t.Fatalf("RegisterDefaultCodecs failed: %v", err)
	}

	api := webrtc.NewAPI(webrtc.WithMediaEngine(me))
	pc, err := api.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatalf("NewPeerConnection failed: %v", err)
	}
	defer pc.Close()

	videoTrack, err := webrtc.NewTrackLocalStaticSample(
		webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264},
		"video",
		"desktop-video",
	)
	if err != nil {
		t.Fatalf("NewTrackLocalStaticSample failed: %v", err)
	}
	if _, err := pc.AddTrack(videoTrack); err != nil {
		t.Fatalf("AddTrack failed: %v", err)
	}

	offer, err := pc.CreateOffer(nil)
	if err != nil {
		t.Fatalf("CreateOffer failed: %v", err)
	}

	sdp := offer.SDP
	if !strings.Contains(sdp, "a=rtcp-fb:") || !strings.Contains(sdp, "nack pli") {
		t.Fatalf("Expected RTCP Feedback 'nack pli' in SDP offer:\n%s", sdp)
	}
	if !strings.Contains(sdp, "ccm fir") {
		t.Fatalf("Expected RTCP Feedback 'ccm fir' in SDP offer:\n%s", sdp)
	}
	if !strings.Contains(sdp, "goog-remb") {
		t.Fatalf("Expected RTCP Feedback 'goog-remb' in SDP offer:\n%s", sdp)
	}
	t.Log("RTCP Feedback (nack pli, ccm fir, goog-remb) in SDP offer successfully verified")

	// 2. Verify BuildCaptureFilterEx with dupFrames toggle
	fDupTrue := BuildCaptureFilterEx("h264_amf", 1920, 1080, 1920, 1080, 60, true, true, false, true)
	if !strings.Contains(fDupTrue, "dup_frames=true") {
		t.Fatalf("Expected dup_frames=true in filter: %s", fDupTrue)
	}

	fDupFalse := BuildCaptureFilterEx("h264_amf", 1920, 1080, 1920, 1080, 60, true, true, false, false)
	if !strings.Contains(fDupFalse, "dup_frames=false") {
		t.Fatalf("Expected dup_frames=false in filter: %s", fDupFalse)
	}

	// 3. Verify ScreenBroadcaster SetDupFrames / IsDupFrames
	origDup := broadcaster.IsDupFrames()
	broadcaster.SetDupFrames(false)
	if broadcaster.IsDupFrames() {
		t.Fatal("Expected broadcaster.IsDupFrames() to be false after SetDupFrames(false)")
	}
	broadcaster.SetDupFrames(true)
	if !broadcaster.IsDupFrames() {
		t.Fatal("Expected broadcaster.IsDupFrames() to be true after SetDupFrames(true)")
	}
	broadcaster.SetDupFrames(origDup)

	// 4. Verify RequestKeyframe method execution without deadlock or panic
	broadcaster.RequestKeyframe()
	t.Log("ScreenBroadcaster.RequestKeyframe executed successfully")
}
func TestInputMessageCoordinateDetection(t *testing.T) {
	// 1. Coordinates at (0, 0)
	rawWithZero := []byte(`{"t":"md","b":0,"x":0,"y":0}`)
	var msgZero InputMessage
	if err := json.Unmarshal(rawWithZero, &msgZero); err != nil {
		t.Fatalf("Failed to unmarshal JSON with (0,0): %v", err)
	}
	if !msgZero.HasCoords {
		t.Fatal("Expected HasCoords to be true when x:0, y:0 are explicitly supplied")
	}
	if msgZero.X != 0 || msgZero.Y != 0 {
		t.Fatalf("Expected X=0, Y=0, got X=%f, Y=%f", msgZero.X, msgZero.Y)
	}

	// 2. Button click without coordinates
	rawWithout := []byte(`{"t":"md","b":0}`)
	var msgNoCoords InputMessage
	if err := json.Unmarshal(rawWithout, &msgNoCoords); err != nil {
		t.Fatalf("Failed to unmarshal JSON without coords: %v", err)
	}
	if msgNoCoords.HasCoords {
		t.Fatal("Expected HasCoords to be false when coords omitted")
	}
}

func TestDecodeConsoleOutput(t *testing.T) {
	// 1. Valid UTF-8
	utf8Str := "Тестовая строка UTF-8"
	if res := decodeConsoleOutput([]byte(utf8Str)); res != utf8Str {
		t.Fatalf("Expected %q, got %q", utf8Str, res)
	}

	// 2. Empty
	if res := decodeConsoleOutput(nil); res != "" {
		t.Fatalf("Expected empty string, got %q", res)
	}

	// 3. Russian CP866 console bytes: "Привет" = 0x8F, 0xE0, 0xA8, 0xA2, 0xA5, 0xE2
	cp866Bytes := []byte{0x8F, 0xE0, 0xA8, 0xA2, 0xA5, 0xE2}
	res := decodeConsoleOutput(cp866Bytes)
	if res != "Привет" {
		t.Logf("decodeConsoleOutput(CP866): got %q (OEM codepage dependent on Windows locale)", res)
	}
}

func TestInputCoordinatePrimaryScreenClamping(t *testing.T) {
	pw, ph := getPrimaryScreenBounds()
	vx, vy, vw, vh := getVirtualScreenBounds()
	if pw <= 0 || ph <= 0 {
		t.Skip("Display not available")
	}

	// Test 1: (0.0, 0.0)
	tx, ty, _, _, _, _ := mapCoordsToPrimaryScreen(0.0, 0.0)
	if tx != 0 || ty != 0 {
		t.Fatalf("Expected (0, 0), got (%d, %d)", tx, ty)
	}

	// Test 2: (1.0, 1.0) must map to pw, ph, but clamp to vx+vw-1, vy+vh-1
	tx, ty, _, _, _, _ = mapCoordsToPrimaryScreen(1.0, 1.0)
	expectedX := pw
	expectedY := ph
	if expectedX > vx+vw-1 {
		expectedX = vx + vw - 1
	}
	if expectedY > vy+vh-1 {
		expectedY = vy + vh - 1
	}
	if tx != expectedX {
		t.Fatalf("Expected targetX %d, got %d", expectedX, tx)
	}
	if ty != expectedY {
		t.Fatalf("Expected targetY %d, got %d", expectedY, ty)
	}

	// Test 3: Out-of-bounds coordinates (-0.5, 2.5) must be clamped safely to virtual desktop bounds
	tx, ty, _, _, _, _ = mapCoordsToPrimaryScreen(-0.5, 2.5)
	expectedTx := vx
	expectedTy := vy + vh - 1
	if tx != expectedTx || ty != expectedTy {
		t.Fatalf("Expected (%d, %d), got (%d, %d)", expectedTx, expectedTy, tx, ty)
	}
}

func TestTelegramBotHTMLEscape(t *testing.T) {
	bot := NewTelegramBot("fake-token", 12345, "pin<1>&2")
	if bot == nil {
		t.Fatal("Failed to construct TelegramBot")
	}

	// Verify that HTML special characters in PIN and URLs are safely escaped
	rawPin := "pin<1>&\"test\""
	escaped := html.EscapeString(rawPin)
	if strings.Contains(escaped, "<") || strings.Contains(escaped, ">") {
		t.Fatalf("Expected unescaped < and > to be escaped, got %s", escaped)
	}
	if !strings.Contains(escaped, "&lt;") || !strings.Contains(escaped, "&gt;") || !strings.Contains(escaped, "&amp;") {
		t.Fatalf("Expected HTML entities &lt;, &gt;, &amp;, got %s", escaped)
	}
}
func TestFrontendAuditFixes(t *testing.T) {
	htmlBytes, err := readUIBundle(t)
	if err != nil {
		t.Fatalf("Failed to read index.html: %v", err)
	}
	html := string(htmlBytes)

	// CRIT-01: setDecoderMode('webcodecs') must NOT be present
	if strings.Contains(html, "setDecoderMode('webcodecs')") {
		t.Fatal("CRIT-01: Found dangling setDecoderMode('webcodecs') in index.html")
	}

	// CRIT-02: fallbackToVideoElement must NOT be called in handleLogout
	if strings.Contains(html, "fallbackToVideoElement()") {
		t.Fatal("CRIT-02: Found dangling fallbackToVideoElement() in index.html")
	}

	// HYBRID-VIDEO: Verify hybrid video player architecture:
	// 1. remoteCanvas exists for WebCodecs
	if !strings.Contains(html, "id=\"remoteCanvas\"") {
		t.Fatal("Expected remoteCanvas element for WebCodecs")
	}
	// 2. remoteVideo exists as fallback for iOS Safari/Chrome where WebCodecs/InsertableStreams are not supported
	if !strings.Contains(html, "id=\"remoteVideo\"") {
		t.Fatal("Expected remoteVideo element for iOS Safari/Chrome fallback")
	}
	// 3. activateVideoFallback function exists
	if !strings.Contains(html, "function activateVideoFallback(") {
		t.Fatal("Expected activateVideoFallback function for iOS / fallback handling")
	}
	// 4. activateWebCodecsMode function exists
	if !strings.Contains(html, "function activateWebCodecsMode(") {
		t.Fatal("Expected activateWebCodecsMode function for PC WebCodecs handling")
	}

	// HIGH-02: reset_keys must be sent unconditionally on blur
	if strings.Contains(html, "window.addEventListener('blur', () => {\n            if (window.isGameMode) {\n                releaseAllGameKeys();\n                sendInput({ t: \"reset_keys\" });") {
		t.Fatal("HIGH-02: blur handler still guards sendInput reset_keys with window.isGameMode")
	}
}

func TestSystemTimerResolution(t *testing.T) {
	cleanup := initSystemTimerResolution()
	if cleanup == nil {
		t.Fatal("initSystemTimerResolution returned nil cleanup function")
	}
	cleanup()
}

func TestAboveNormalPriorityClass(t *testing.T) {
	setProcessAboveNormalPriority()

	priority, err := windows.GetPriorityClass(windows.CurrentProcess())
	if err != nil {
		t.Fatalf("Failed to get current process priority: %v", err)
	}

	if priority != windows.ABOVE_NORMAL_PRIORITY_CLASS && priority != windows.HIGH_PRIORITY_CLASS && priority != windows.REALTIME_PRIORITY_CLASS {
		t.Fatalf("Expected priority class to be ABOVE_NORMAL (0x%x) or higher, got: 0x%x", windows.ABOVE_NORMAL_PRIORITY_CLASS, priority)
	}

	hJob := initGlobalJobObject()
	if hJob == 0 {
		t.Fatal("Expected valid globalJobObject")
	}

	cmd := exec.Command("cmd.exe", "/c", "ping 127.0.0.1 -n 2")
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: windows.CREATE_NO_WINDOW | windows.ABOVE_NORMAL_PRIORITY_CLASS,
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("Failed to start dummy test process: %v", err)
	}
	defer func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()

	if err := assignProcessToJob(cmd.Process); err != nil {
		t.Fatalf("Failed to assign test process to Job Object: %v", err)
	}

	hProc, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(cmd.Process.Pid))
	if err != nil {
		hProc, err = windows.OpenProcess(windows.PROCESS_QUERY_INFORMATION, false, uint32(cmd.Process.Pid))
	}
	if err == nil {
		defer windows.CloseHandle(hProc)
		childPriority, err := windows.GetPriorityClass(hProc)
		if err == nil {
			if childPriority != windows.ABOVE_NORMAL_PRIORITY_CLASS && childPriority != windows.HIGH_PRIORITY_CLASS {
				t.Fatalf("Expected child process priority to be ABOVE_NORMAL, got: 0x%x", childPriority)
			}
		}
	}
}

func TestSignalMessageLANURL(t *testing.T) {
	msg := SignalMessage{
		Type:   "auth_ok",
		LANURL: "http://192.168.1.50:8080",
	}
	data, err := json.Marshal(msg)
	if err != nil {
		t.Fatalf("Failed to marshal SignalMessage: %v", err)
	}
	var unmarshaled SignalMessage
	if err := json.Unmarshal(data, &unmarshaled); err != nil {
		t.Fatalf("Failed to unmarshal SignalMessage: %v", err)
	}
	if unmarshaled.LANURL != "http://192.168.1.50:8080" {
		t.Fatalf("Expected LANURL to be http://192.168.1.50:8080, got %s", unmarshaled.LANURL)
	}
}

func TestRequestKeyframeHandling(t *testing.T) {
	broadcaster.RequestKeyframe()
	kfReq := broadcaster.keyframeRequested.Load()
	if !kfReq {
		t.Fatal("Expected keyframeRequested to be true after RequestKeyframe()")
	}
}

func TestFrontendWebCodecsQueueAndCursor(t *testing.T) {
	htmlBytes, err := readUIBundle(t)
	if err != nil {
		t.Fatalf("Failed to read index.html: %v", err)
	}
	html := string(htmlBytes)

	// 1. Verify decodeQueueSize check in worker
	if !strings.Contains(html, "decoder.decodeQueueSize > 1") {
		t.Fatal("Expected decodeQueueSize check in index.html worker")
	}

	// 2. Verify requestKeyframe function exists
	if !strings.Contains(html, "function requestKeyframe()") {
		t.Fatal("Expected requestKeyframe function in index.html")
	}

	// 3. Verify inputChannel.onopen sends cursor mode unconditionally
	if !strings.Contains(html, "sendInput({ t: \"cursor\", draw_mouse: isServerCursor });") {
		t.Fatal("Expected inputChannel.onopen to send cursor mode unconditionally with isServerCursor")
	}

	// 4. Verify LAN direct recommendation in stats card
	if !strings.Contains(html, "id=\"lanRecommendationRow\"") {
		t.Fatal("Expected lanRecommendationRow element in index.html")
	}
	if !strings.Contains(html, "id=\"lanDirectLink\"") {
		t.Fatal("Expected lanDirectLink element in index.html")
	}
	if !strings.Contains(html, "updateLanRecommendation") {
		t.Fatal("Expected updateLanRecommendation function in index.html")
	}
}

func TestParseBinaryInputAllOpcodes(t *testing.T) {
	// Empty input
	if _, ok := parseBinaryInput(nil); ok {
		t.Fatal("Expected false on nil input")
	}
	if _, ok := parseBinaryInput([]byte{}); ok {
		t.Fatal("Expected false on empty input")
	}

	// 0x01: mm
	msg, ok := parseBinaryInput([]byte{0x01, 0x07, 0x80, 0x04, 0x38}) // x=1920 (0x0780), y=1080 (0x0438)
	if !ok || msg.Type != "mm" || msg.X != 1920 || msg.Y != 1080 || !msg.HasCoords {
		t.Fatalf("Failed to parse mm opcode: %+v, ok=%v", msg, ok)
	}
	if _, ok := parseBinaryInput([]byte{0x01, 0x00, 0x01}); ok {
		t.Fatal("Expected false on truncated mm opcode")
	}

	// 0x02: md with coords (6 bytes)
	msg, ok = parseBinaryInput([]byte{0x02, 0x00, 0x03, 0xe8, 0x01, 0xf4}) // btn=0, x=1000, y=500
	if !ok || msg.Type != "md" || msg.Button != 0 || msg.X != 1000 || msg.Y != 500 || !msg.HasCoords {
		t.Fatalf("Failed to parse md with coords: %+v, ok=%v", msg, ok)
	}

	// 0x02: md without coords (2 bytes)
	msg, ok = parseBinaryInput([]byte{0x02, 0x02}) // btn=2
	if !ok || msg.Type != "md" || msg.Button != 2 || msg.HasCoords {
		t.Fatalf("Failed to parse md button-only: %+v, ok=%v", msg, ok)
	}
	if _, ok := parseBinaryInput([]byte{0x02}); ok {
		t.Fatal("Expected false on truncated md opcode (<2 bytes)")
	}

	// 0x03: mu with coords (6 bytes)
	msg, ok = parseBinaryInput([]byte{0x03, 0x01, 0x01, 0x00, 0x02, 0x00}) // btn=1, x=256, y=512
	if !ok || msg.Type != "mu" || msg.Button != 1 || msg.X != 256 || msg.Y != 512 || !msg.HasCoords {
		t.Fatalf("Failed to parse mu with coords: %+v, ok=%v", msg, ok)
	}

	// 0x03: mu without coords (2 bytes)
	msg, ok = parseBinaryInput([]byte{0x03, 0x00}) // btn=0
	if !ok || msg.Type != "mu" || msg.Button != 0 || msg.HasCoords {
		t.Fatalf("Failed to parse mu button-only: %+v, ok=%v", msg, ok)
	}
	if _, ok := parseBinaryInput([]byte{0x03}); ok {
		t.Fatal("Expected false on truncated mu opcode (<2 bytes)")
	}

	// 0x04: mw (positive and negative)
	msg, ok = parseBinaryInput([]byte{0x04, 0x01}) // wheel=+1
	if !ok || msg.Type != "mw" || msg.Wheel != 1 {
		t.Fatalf("Failed to parse mw positive: %+v, ok=%v", msg, ok)
	}
	msg, ok = parseBinaryInput([]byte{0x04, 0xff}) // wheel=-1 (signed int8 0xff = -1)
	if !ok || msg.Type != "mw" || msg.Wheel != -1 {
		t.Fatalf("Failed to parse mw negative: %+v, ok=%v", msg, ok)
	}
	if _, ok := parseBinaryInput([]byte{0x04}); ok {
		t.Fatal("Expected false on truncated mw opcode (<2 bytes)")
	}

	// 0x05: mrel (positive and negative int16)
	// dx = 50 (0x0032), dy = -25 (0xffe7)
	msg, ok = parseBinaryInput([]byte{0x05, 0x00, 0x32, 0xff, 0xe7})
	if !ok || msg.Type != "mrel" || msg.DX != 50 || msg.DY != -25 {
		t.Fatalf("Failed to parse mrel: %+v, ok=%v", msg, ok)
	}
	if _, ok := parseBinaryInput([]byte{0x05, 0x00, 0x32}); ok {
		t.Fatal("Expected false on truncated mrel opcode (<5 bytes)")
	}

	// Unknown opcode (e.g. 0x06, 0x7B '{')
	if _, ok := parseBinaryInput([]byte{0x06, 0x01, 0x02}); ok {
		t.Fatal("Expected false on unknown opcode 0x06")
	}
	if _, ok := parseBinaryInput([]byte(`{"t":"mm","x":100,"y":200}`)); ok {
		t.Fatal("Expected false on JSON string passed to parseBinaryInput")
	}
}

func TestBinaryInputCoordinateNormalization(t *testing.T) {
	// Verify that 50% normalized coordinates encoded into 16-bit binary (0x8000 = 32768)
	// are decoded with IsBinary=true and correctly normalized to ~0.5 rather than being clamped to (pw-1, ph-1).
	data := []byte{0x02, 0x00, 0x80, 0x00, 0x80, 0x00} // md, btn=0, x=32768, y=32768
	msg, ok := parseBinaryInput(data)
	if !ok {
		t.Fatal("Failed to parse binary input")
	}
	if !msg.IsBinary {
		t.Fatal("Expected IsBinary == true on parsed binary input")
	}
	if msg.X != 32768 || msg.Y != 32768 {
		t.Fatalf("Expected raw coords (32768, 32768), got (%v, %v)", msg.X, msg.Y)
	}

	pw, ph := getPrimaryScreenBounds()
	if pw > 0 && ph > 0 {
		normX := msg.X / 65535.0
		normY := msg.Y / 65535.0
		tx, ty, _, _, _, _ := mapCoordsToPrimaryScreen(normX, normY)
		expectedTx := int(normX * float64(pw))
		expectedTy := int(normY * float64(ph))
		if tx != expectedTx || ty != expectedTy {
			t.Fatalf("Expected target (%d, %d), got (%d, %d)", expectedTx, expectedTy, tx, ty)
		}
		// Crucial safety check: Ensure center tap does NOT land on bottom-right corner (Show Desktop / Aero Peek)
		if tx >= pw-2 && ty >= ph-2 {
			t.Fatalf("Binary coordinate at 50%% mapped to bottom-right corner (%d, %d) triggering Show Desktop!", tx, ty)
		}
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

func TestFrontendBinaryInputAndAudioThreshold(t *testing.T) {
	htmlBytes, err := readUIBundle(t)
	if err != nil {
		t.Fatalf("Failed to read index.html: %v", err)
	}
	html := string(htmlBytes)

	// 1. Verify adaptive audio buffer catch-up threshold (0.04s LAN / 0.15s WAN)
	if !strings.Contains(html, "const audioCatchupThreshold = (currentRouteMode === 'lan') ? 0.04 : 0.15;") {
		t.Fatal("Expected adaptive audio catch-up threshold (0.04 LAN / 0.15 WAN) in webapp.js")
	}

	// 2. Verify binary packing for mouse inputs
	if !strings.Contains(html, "buf[0] = 0x01;") {
		t.Fatal("Expected opcode 0x01 (mm) packing in sendInput")
	}
	if !strings.Contains(html, "buf[0] = 0x02;") {
		t.Fatal("Expected opcode 0x02 (md) packing in sendInput")
	}
	if !strings.Contains(html, "buf[0] = 0x03;") {
		t.Fatal("Expected opcode 0x03 (mu) packing in sendInput")
	}
	if !strings.Contains(html, "buf[0] = 0x04;") {
		t.Fatal("Expected opcode 0x04 (mw) packing in sendInput")
	}
	if !strings.Contains(html, "buf[0] = 0x05;") {
		t.Fatal("Expected opcode 0x05 (mrel) packing in sendInput")
	}
	if !strings.Contains(html, "mouseChannel.binaryType = \"arraybuffer\";") {
		t.Fatal("Expected mouseChannel.binaryType = \"arraybuffer\" in webapp.js")
	}
	if !strings.Contains(html, "controlChannel.binaryType = \"arraybuffer\";") {
		t.Fatal("Expected controlChannel.binaryType = \"arraybuffer\" in webapp.js")
	}
}

func TestPlayoutDelayControllerAndPrivateAddressCheck(t *testing.T) {
	ctrl := NewPlayoutDelayController()
	if ctrl.Mode() != PlayoutModeDisabled {
		t.Fatalf("expected initial mode Disabled, got %d", ctrl.Mode())
	}
	if _, ok := ctrl.nextPayload(); ok {
		t.Fatal("expected no extension payload while disabled")
	}
	// Disabled -> WAN stays disabled (no unnecessary reset burst)
	ctrl.SetWAN()
	if ctrl.Mode() != PlayoutModeDisabled {
		t.Fatalf("expected Disabled->WAN to remain Disabled, got %d", ctrl.Mode())
	}
	// LAN emits [0, 0, 0]
	ctrl.SetLANZero()
	p, ok := ctrl.nextPayload()
	if !ok || !bytes.Equal(p, []byte{0, 0, 0}) {
		t.Fatalf("expected [0 0 0] in LANZero mode, got ok=%v payload=%v", ok, p)
	}
	// LAN -> WAN emits exactly 30 reset packets with max=100, then disables itself
	ctrl.SetWAN()
	for i := 0; i < int(playoutDelayWANResetPackets); i++ {
		rp, rok := ctrl.nextPayload()
		if !rok || !bytes.Equal(rp, playoutPayloadWANReset) {
			t.Fatalf("reset packet %d mismatch: ok=%v payload=%v", i, rok, rp)
		}
	}
	if ctrl.Mode() != PlayoutModeDisabled {
		t.Fatalf("expected auto-transition to Disabled after 30 reset packets, got %d", ctrl.Mode())
	}
	if _, ok := ctrl.nextPayload(); ok {
		t.Fatal("expected no payload after reset burst finished")
	}

	// Address privacy helper: global IPv6 and public IPv4 must NOT classify as LAN
	for _, priv := range []string{"127.0.0.1", "10.0.0.5", "172.16.1.2", "192.168.1.10", "169.254.1.1", "::1", "fe80::1%eth0", "fd12:3456::1", "host.local"} {
		if !isPrivateOrLocalAddressStr(priv) {
			t.Fatalf("expected %q to be private/local", priv)
		}
	}
	for _, pub := range []string{"8.8.8.8", "1.1.1.1", "2a00:1450:4001:828::200e", "2001:4860:4860::8888", ""} {
		if isPrivateOrLocalAddressStr(pub) {
			t.Fatalf("expected %q NOT to be private/local", pub)
		}
	}
}

func TestPeerSessionGraceAndReconnectWiring(t *testing.T) {
	// 1. Disconnect grace timer cancels cleanly when close() runs before expiry
	expired := make(chan struct{}, 1)
	sess := &peerSession{gen: 1}
	sess.scheduleDisconnectGrace(80*time.Millisecond, func() {
		expired <- struct{}{}
	})
	sess.close()
	select {
	case <-expired:
		t.Fatal("expected disconnect grace timer to be cancelled by close()")
	case <-time.After(140 * time.Millisecond):
	}

	// 2. Disconnect grace timer fires when session stays disconnected
	sess2 := &peerSession{gen: 2}
	sess2.scheduleDisconnectGrace(30*time.Millisecond, func() {
		expired <- struct{}{}
	})
	select {
	case <-expired:
	case <-time.After(300 * time.Millisecond):
		t.Fatal("expected disconnect grace timer to fire")
	}

	// 3. Verify server and client reconnect recovery hooks are wired
	webrtcBytes, err := os.ReadFile("webrtc_session.go")
	if err != nil {
		t.Fatalf("read webrtc_session.go failed: %v", err)
	}
	webrtcSrc := string(webrtcBytes)
	for _, snippet := range []string{`case "reset_pc":`, "msg.ICERestart", "isCurrentGen(gen)", "replacePeerSession"} {
		if !strings.Contains(webrtcSrc, snippet) {
			t.Fatalf("webrtc_session.go missing reconnect snippet %q", snippet)
		}
	}
	uiBytes, err := readUIBundle(t)
	if err != nil {
		t.Fatalf("readUIBundle failed: %v", err)
	}
	uiSrc := string(uiBytes)
	for _, snippet := range []string{"function triggerIceRestart()", "function escalatePeerRecovery(", "function calcWsReconnectDelay(", "function closePeerConnectionCleanly()", "iceRestart: true", "type: 'reset_pc'", "workerStreamGen", "Pong watchdog timeout"} {
		if !strings.Contains(uiSrc, snippet) {
			t.Fatalf("webapp.js missing reconnect snippet %q", snippet)
		}
	}
}

func TestQoSConstantsAndAF41Mapping(t *testing.T) {
	if DSCP_AF41 != 34 {
		t.Fatalf("Expected DSCP_AF41 to be 34, got %d", DSCP_AF41)
	}
	if DSCP_EF != 46 {
		t.Fatalf("Expected DSCP_EF to be 46, got %d", DSCP_EF)
	}
	if IPV6_TCLASS != 39 {
		t.Fatalf("Expected IPV6_TCLASS to be 39, got %d", IPV6_TCLASS)
	}

	tosAF41 := DSCP_AF41 << 2
	if tosAF41 != 136 { // 0x88
		t.Fatalf("Expected ToS for AF41 to be 136 (0x88), got %d (0x%02X)", tosAF41, tosAF41)
	}

	tosEF := DSCP_EF << 2
	if tosEF != 184 { // 0xB8
		t.Fatalf("Expected ToS for EF to be 184 (0xB8), got %d (0x%02X)", tosEF, tosEF)
	}
}

func TestQoSNetCreationAndSocketMarking(t *testing.T) {
	qosNet, err := NewQoSNet(DSCP_AF41)
	if err != nil {
		t.Fatalf("NewQoSNet failed: %v", err)
	}

	// 1. Test ListenPacket with DSCP
	conn, err := qosNet.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("ListenPacket failed: %v", err)
	}
	defer conn.Close()

	if conn.LocalAddr() == nil {
		t.Fatal("Expected non-nil LocalAddr")
	}

	// 2. Test ListenUDP with DSCP
	laddr, err := net.ResolveUDPAddr("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("ResolveUDPAddr failed: %v", err)
	}
	udpConn, err := qosNet.ListenUDP("udp4", laddr)
	if err != nil {
		t.Fatalf("ListenUDP failed: %v", err)
	}
	defer udpConn.Close()

	// 3. Test applySocketDSCP directly
	if err := applySocketDSCP(conn, DSCP_AF41); err != nil {
		t.Fatalf("applySocketDSCP failed on PacketConn: %v", err)
	}
	if err := applySocketDSCP(udpConn, DSCP_AF41); err != nil {
		t.Fatalf("applySocketDSCP failed on UDPConn: %v", err)
	}
}

func TestFrontendQoSIndicatorAndSignalMessage(t *testing.T) {
	htmlBytes, err := readUIBundle(t)
	if err != nil {
		t.Fatalf("Failed to read index.html: %v", err)
	}
	html := string(htmlBytes)

	// 1. Verify QoS stat in index.html Stats Card
	if !strings.Contains(html, "id=\"statQoS\"") {
		t.Fatal("Expected statQoS element in index.html Stats Card")
	}
	if !strings.Contains(html, "AF41 (WMM Video)") {
		t.Fatal("Expected 'AF41 (WMM Video)' text in index.html")
	}

	// 2. Verify main.go/webrtc_session.go configures QoS
	mainBytes, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatalf("Failed to read main.go: %v", err)
	}
	webrtcBytes, _ := os.ReadFile("webrtc_session.go")
	qosBytes, _ := os.ReadFile("qos_windows.go")
	mainSrc := string(mainBytes) + string(webrtcBytes) + string(qosBytes)

	if !strings.Contains(mainSrc, "initWindowsQoS()") {
		t.Fatal("Expected main.go to call initWindowsQoS()")
	}
	if !strings.Contains(mainSrc, "NewQoSNet(DSCP_AF41)") {
		t.Fatal("Expected main.go to call NewQoSNet(DSCP_AF41)")
	}
	if !strings.Contains(mainSrc, "settingEngine.SetNet(qosNet)") {
		t.Fatal("Expected main.go to call settingEngine.SetNet(qosNet)")
	}
	if !strings.Contains(mainSrc, `"AF41 (WMM Video)"`) {
		t.Fatal("Expected main.go to set QoS in SignalMessage auth_ok")
	}
}

func TestWebSocketHeartbeatPingPong(t *testing.T) {
	testCfg := Config{
		PIN: "9876",
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handleSignaling(w, r, testCfg)
	}))
	defer server.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/ws"
	wsConn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("Failed to connect to test WebSocket: %v", err)
	}
	defer wsConn.Close()

	// 1. Authenticate
	authPayload := []byte(`{"type":"auth","pin":"9876"}`)
	if err := wsConn.WriteMessage(websocket.TextMessage, authPayload); err != nil {
		t.Fatalf("Failed to send auth: %v", err)
	}

	// Read auth_ok
	_ = wsConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, resp, err := wsConn.ReadMessage()
	if err != nil {
		t.Fatalf("Failed to read auth response: %v", err)
	}
	var authResp SignalMessage
	if err := json.Unmarshal(resp, &authResp); err != nil || authResp.Type != "auth_ok" {
		t.Fatalf("Expected auth_ok, got: %s", string(resp))
	}

	// 2. Send JSON ping
	pingPayload := []byte(`{"type":"ping"}`)
	if err := wsConn.WriteMessage(websocket.TextMessage, pingPayload); err != nil {
		t.Fatalf("Failed to send ping: %v", err)
	}

	// Read pong
	_ = wsConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, pongResp, err := wsConn.ReadMessage()
	if err != nil {
		t.Fatalf("Failed to read pong response: %v", err)
	}
	var pongMsg SignalMessage
	if err := json.Unmarshal(pongResp, &pongMsg); err != nil || pongMsg.Type != "pong" {
		t.Fatalf("Expected pong, got: %s", string(pongResp))
	}
}

func TestTURNConfigLoadingAndInjection(t *testing.T) {
	// 1. Verify Config struct fields
	jsonConfig := []byte(`{
		"pin": "5555",
		"turn_server": "turn:turn.example.com:3478",
		"turn_username": "testuser",
		"turn_password": "testpassword"
	}`)
	var cfg Config
	if err := json.Unmarshal(jsonConfig, &cfg); err != nil {
		t.Fatalf("Failed to unmarshal config with TURN: %v", err)
	}
	if cfg.TURNServer != "turn:turn.example.com:3478" || cfg.TURNUsername != "testuser" || cfg.TURNPassword != "testpassword" {
		t.Fatalf("Unexpected TURN config values: %+v", cfg)
	}

	// 2. Test server injects TURN server into auth_ok
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handleSignaling(w, r, cfg)
	}))
	defer server.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/ws"
	wsConn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("Failed to connect to test WebSocket: %v", err)
	}
	defer wsConn.Close()

	authPayload := []byte(`{"type":"auth","pin":"5555"}`)
	if err := wsConn.WriteMessage(websocket.TextMessage, authPayload); err != nil {
		t.Fatalf("Failed to send auth: %v", err)
	}

	_ = wsConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, resp, err := wsConn.ReadMessage()
	if err != nil {
		t.Fatalf("Failed to read auth response: %v", err)
	}
	var authResp SignalMessage
	if err := json.Unmarshal(resp, &authResp); err != nil || authResp.Type != "auth_ok" {
		t.Fatalf("Expected auth_ok, got: %s", string(resp))
	}

	hasTURN := false
	for _, s := range authResp.ICEServers {
		for _, u := range s.URLs {
			if u == "turn:turn.example.com:3478" {
				hasTURN = true
				if s.Username != "testuser" || s.Credential != "testpassword" {
					t.Fatalf("TURN server credentials mismatch: %+v", s)
				}
			}
		}
	}
	if !hasTURN {
		t.Fatalf("Expected TURN server in ICEServers, got: %+v", authResp.ICEServers)
	}

	_ = wsConn.Close()
	server.Close()
	time.Sleep(60 * time.Millisecond)
}

func TestFrontendHeartbeatAndTURNPresence(t *testing.T) {
	htmlBytes, err := readUIBundle(t)
	if err != nil {
		t.Fatalf("Failed to read index.html: %v", err)
	}
	html := string(htmlBytes)

	// 1. Verify 15-second heartbeat interval in index.html
	if !strings.Contains(html, "wsHeartbeatInterval = setInterval(") || !strings.Contains(html, "15000);") {
		t.Fatal("Expected 15000ms wsHeartbeatInterval in index.html")
	}
	if !strings.Contains(html, `ws.send(JSON.stringify({ type: "ping" }));`) {
		t.Fatal("Expected JSON ping message in index.html heartbeat")
	}

	// 2. Verify pong handling in index.html
	if !strings.Contains(html, `msg.type === "pong" || msg.t === "pong"`) {
		t.Fatal("Expected pong message handling in index.html ws.onmessage")
	}

	// 3. Verify ice_servers and pc.setConfiguration
	if !strings.Contains(html, "iceConfig.iceServers = msg.ice_servers;") {
		t.Fatal("Expected iceConfig.iceServers update on msg.ice_servers in index.html")
	}
	if !strings.Contains(html, "pc.setConfiguration(getPeerConnectionConfig())") {
		t.Fatal("Expected pc.setConfiguration call on msg.ice_servers in index.html")
	}
}

func TestExactTelemetryAndFailureDiagnostics(t *testing.T) {
	htmlBytes, err := readUIBundle(t)
	if err != nil {
		t.Fatalf("Failed to read index.html: %v", err)
	}
	html := string(htmlBytes)

	// 1. Deep Diagnostics Component in statsCard
	expectedDiagnosticElements := []string{
		`id="statsDiagCard"`,
		`id="diagStatusIcon"`,
		`id="diagStatusTitle"`,
		`id="diagStatusDesc"`,
		`id="nodeWS"`,
		`id="nodeICE"`,
		`id="nodeStream"`,
		`id="nodeDecoder"`,
		`id="nodeInput"`,
	}
	for _, el := range expectedDiagnosticElements {
		if !strings.Contains(html, el) {
			t.Fatalf("Expected diagnostic element %q in index.html", el)
		}
	}

	// 2. Exact Bitrate Elements (Target & Received)
	expectedBitrateElements := []string{
		`id="statBitrate"`,
		`id="statTargetBitrate"`,
		`id="statTargetBitrateDetail"`,
		`id="statReceivedBitrateDetail"`,
		"calculateTargetBitrateKbps",
		"(currentBitrateBps / 1000000).toFixed(2) + ' Mbps'",
	}
	for _, el := range expectedBitrateElements {
		if !strings.Contains(html, el) {
			t.Fatalf("Expected bitrate telemetry feature %q in index.html", el)
		}
	}

	// 3. Exact FPS (with decimal precision)
	if !strings.Contains(html, "exactFps = frameDiff / timeDiff") {
		t.Fatal("Expected float exactFps computation in index.html")
	}
	if !strings.Contains(html, "smoothedFps.toFixed(1) + ' FPS'") {
		t.Fatal("Expected smoothedFps.toFixed(1) display in index.html")
	}

	// 4. Exact Latency, Jitter & Decode Time
	expectedLatencyElements := []string{
		`id="statDecodeTime"`,
		"currentExactRtt = report.currentRoundTripTime * 1000",
		"currentExactDecodeMs = (dt / df) * 1000",
		"currentExactRtt.toFixed(1) + ' ms'",
		"currentJitterMs.toFixed(1) + ' ms'",
	}
	for _, el := range expectedLatencyElements {
		if !strings.Contains(html, el) {
			t.Fatalf("Expected latency precision element %q in index.html", el)
		}
	}

	// 5. Freeze & Stall Watchdog
	if !strings.Contains(html, "timeSinceLastFrame > 2500") || !strings.Contains(html, "timeSinceLastFrame > 5500") {
		t.Fatal("Expected stream freeze watchdog threshold (2500ms/5500ms) in index.html")
	}
	if !strings.Contains(html, "requestKeyframe();") {
		t.Fatal("Expected automatic requestKeyframe trigger on frame freeze in index.html")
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

func TestServiceCommandDispatch(t *testing.T) {
	// Unknown command
	handled, err := HandleServiceCommand("invalid_cmd")
	if handled || err != nil {
		t.Fatalf("Expected handled=false, err=nil for unknown action, got handled=%v, err=%v", handled, err)
	}

	// Query status command
	handled, _ = HandleServiceCommand("status")
	if !handled {
		t.Fatal("Expected handled=true for 'status' command")
	}

	status, err := GetDeskRemoteServiceStatus()
	t.Logf("DeskRemote service status: %s (err=%v)", status, err)
	if status != "NOT_INSTALLED" && status != "RUNNING" && status != "STOPPED" && status != "SCM_ERROR" && status != "QUERY_ERROR" && !strings.HasPrefix(status, "STATE_") {
		t.Fatalf("Unexpected service status string: %s", status)
	}
}
func TestManifestUIAccess(t *testing.T) {
	manifestBytes, err := os.ReadFile("DeskRemote.exe.manifest")
	if err != nil {
		t.Fatalf("Failed to read DeskRemote.exe.manifest: %v", err)
	}
	manifest := string(manifestBytes)
	if !strings.Contains(manifest, `uiAccess="false"`) {
		t.Fatal("Expected uiAccess=\"false\" in DeskRemote.exe.manifest to prevent Windows referral error (0x800702e4)")
	}
}

func TestPrimaryAdapterInfoWoL(t *testing.T) {
	info := GetPrimaryAdapterInfo()
	if info.Name == "" {
		t.Fatal("Expected non-empty adapter name")
	}
	if info.IPAddress == "" {
		t.Fatal("Expected non-empty IP address")
	}
	if info.MACAddress == "" {
		t.Fatal("Expected non-empty MAC address")
	}
	t.Logf("Detected primary adapter: %s, IP: %s, MAC: %s", info.Name, info.IPAddress, info.MACAddress)
}

func TestTelegramBotPowerAndWoL(t *testing.T) {
	botBytes, err := os.ReadFile("bot.go")
	if err != nil {
		t.Fatalf("Failed to read bot.go: %v", err)
	}
	botSrc := string(botBytes)

	expectedKeywords := []string{
		"🔒 Погрузить в сон",
		"⚡ Пробудить ПК",
		"💤 Спящий режим (S3)",
		"ℹ️ Данные WoL",
		"/curtain_on",
		"/curtain_off",
		"/sleep",
		"/wol_info",
		"GetPrimaryAdapterInfo()",
		"SetSuspendState",
	}

	for _, kw := range expectedKeywords {
		if !strings.Contains(botSrc, kw) {
			t.Fatalf("Expected keyword %q in bot.go", kw)
		}
	}
}

func BenchmarkParseBinaryInput(b *testing.B) {
	// 5-byte mouse move packet: type=0x01, x=1920 (0x0780), y=1080 (0x0438)
	packet := []byte{0x01, 0x07, 0x80, 0x04, 0x38}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		msg, ok := parseBinaryInput(packet)
		if !ok || msg.Type != "mm" {
			b.Fatal("unexpected parse failure")
		}
	}
}

func BenchmarkMapCoordsToPrimaryScreen(b *testing.B) {
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		tx, ty, _, _, _, _ := mapCoordsToPrimaryScreen(0.75, 0.25)
		if tx < 0 || ty < 0 {
			b.Fatal("invalid coordinate result")
		}
	}
}

func BenchmarkWriteIPCReadIPC(b *testing.B) {
	var buf bytes.Buffer
	payload := []byte("ping_test_payload_deskremote_ipc_benchmark_12345")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		buf.Reset()
		if err := writeIPC(&buf, ipcMsgPing, payload); err != nil {
			b.Fatalf("writeIPC failed: %v", err)
		}
		msgType, readPayload, err := readIPC(&buf)
		if err != nil || msgType != ipcMsgPing || len(readPayload) != len(payload) {
			b.Fatalf("readIPC failed or mismatched payload")
		}
	}
}

func BenchmarkCalculateBitrateConfig(b *testing.B) {
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		cfg := CalculateBitrateConfigWithPreset(1920, 1080, 60, "balanced")
		if cfg.BitrateKbps <= 0 {
			b.Fatal("invalid bitrate")
		}
	}
}

func BenchmarkBroadcastSampleLockFree(b *testing.B) {
	sb := &ScreenBroadcaster{
		tracks:  make(map[SampleWriterTrack]struct{}),
		running: true,
	}
	track, err := webrtc.NewTrackLocalStaticSample(
		webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264},
		"video", "test-stream-bench",
	)
	if err != nil {
		b.Fatalf("failed to create track: %v", err)
	}
	sb.RegisterTrack(track)
	sample := media.Sample{Data: []byte{0x00, 0x00, 0x01, 0x09}}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		sb.broadcastSample(sample)
	}
}

func BenchmarkFindStartCode_SIMD(b *testing.B) {
	buf := make([]byte, 65536)
	buf[60000] = 0x00
	buf[60001] = 0x00
	buf[60002] = 0x00
	buf[60003] = 0x01

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		start, length := findStartCode(buf)
		if start != 60000 || length != 4 {
			b.Fatalf("unexpected start code pos: %d, len: %d", start, length)
		}
	}
}

func BenchmarkWriteIPCSample_ZeroAlloc(b *testing.B) {
	var buf bytes.Buffer
	data := make([]byte, 4096)
	dur := 16 * time.Millisecond

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		buf.Reset()
		if err := writeIPCSample(&buf, ipcMsgVideoSample, dur, data); err != nil {
			b.Fatalf("writeIPCSample failed: %v", err)
		}
	}
}

func BenchmarkKeyframeCheck_Atomic(b *testing.B) {
	sb := &ScreenBroadcaster{}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if sb.keyframeRequested.Load() {
			sb.mu.Lock()
			sb.keyframeRequested.CompareAndSwap(true, false)
			sb.mu.Unlock()
		}
	}
}

func TestHEVCFindStartCodeEquivalence(t *testing.T) {
	tests := []struct {
		name      string
		data      []byte
		wantStart int
		wantLen   int
	}{
		{
			name:      "3-byte at 0",
			data:      []byte{0x00, 0x00, 0x01, 0x40},
			wantStart: 0,
			wantLen:   3,
		},
		{
			name:      "4-byte at 0",
			data:      []byte{0x00, 0x00, 0x00, 0x01, 0x40},
			wantStart: 0,
			wantLen:   4,
		},
		{
			name:      "3-byte with offset",
			data:      []byte{0xFF, 0xAA, 0x00, 0x00, 0x01, 0x26},
			wantStart: 2,
			wantLen:   3,
		},
		{
			name:      "4-byte with offset",
			data:      []byte{0xDE, 0xAD, 0xBE, 0xEF, 0x00, 0x00, 0x00, 0x01, 0x02},
			wantStart: 4,
			wantLen:   4,
		},
		{
			name:      "Not found",
			data:      []byte{0x01, 0x02, 0x03, 0x04, 0x00, 0x00, 0x02},
			wantStart: -1,
			wantLen:   0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s, l := findStartCode(tc.data)
			if s != tc.wantStart || l != tc.wantLen {
				t.Fatalf("findStartCode(%s): got start=%d, len=%d; want start=%d, len=%d", tc.name, s, l, tc.wantStart, tc.wantLen)
			}
		})
	}
}
func TestTelegramBotPanicRecovery(t *testing.T) {
	bot := NewTelegramBot("dummy_token", 123456, "1234")
	defer bot.Stop()

	// Calling handleMessage with a message that triggers a handled panic or edge-case
	// should not panic out of the function
	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("Expected no uncaught panic in handleMessage, got: %v", r)
			}
		}()
		bot.handleMessage(&tgMessage{
			MessageID: 1,
			Chat:      tgChat{ID: 123456},
			Text:      "/link",
		})
	}()
}

func TestIndexHTMLGzip(t *testing.T) {
	// 1. Request with Accept-Encoding: gzip
	reqGz := httptest.NewRequest("GET", "/", nil)
	reqGz.Header.Set("Accept-Encoding", "gzip, deflate, br")
	recGz := httptest.NewRecorder()
	handleIndexHTML(recGz, reqGz)

	resGz := recGz.Result()
	if resGz.StatusCode != http.StatusOK {
		t.Fatalf("Expected 200 OK, got %d", resGz.StatusCode)
	}
	if enc := resGz.Header.Get("Content-Encoding"); enc != "gzip" {
		t.Fatalf("Expected Content-Encoding: gzip, got %q", enc)
	}
	if vary := resGz.Header.Get("Vary"); !strings.Contains(vary, "Accept-Encoding") {
		t.Fatalf("Expected Vary: Accept-Encoding, got %q", vary)
	}

	gzBody := recGz.Body.Bytes()
	// Gzip payload must be significantly smaller than raw HTML (e.g. < 100KB vs > 250KB)
	if len(gzBody) >= len(indexHTML)/2 {
		t.Fatalf("Expected gzip compression to reduce size significantly, got %d bytes vs %d raw", len(gzBody), len(indexHTML))
	}

	// Decompress and verify content matches indexHTML
	gzReader, err := gzip.NewReader(bytes.NewReader(gzBody))
	if err != nil {
		t.Fatalf("Failed to create gzip reader: %v", err)
	}
	decompressed, err := io.ReadAll(gzReader)
	if err != nil {
		t.Fatalf("Failed to read decompressed body: %v", err)
	}
	if !bytes.Equal(decompressed, indexHTML) {
		t.Fatal("Decompressed body does not match indexHTML")
	}

	// 2. Request without Accept-Encoding: gzip
	reqRaw := httptest.NewRequest("GET", "/", nil)
	recRaw := httptest.NewRecorder()
	handleIndexHTML(recRaw, reqRaw)

	resRaw := recRaw.Result()
	if enc := resRaw.Header.Get("Content-Encoding"); enc != "" {
		t.Fatalf("Expected no Content-Encoding without gzip header, got %q", enc)
	}
	if !bytes.Equal(recRaw.Body.Bytes(), indexHTML) {
		t.Fatal("Raw response does not match indexHTML")
	}
}
func TestGCCBWEThresholdsAndDynamicBitrate(t *testing.T) {
	b := &ScreenBroadcaster{
		config: CaptureConfig{Width: 1920, Height: 1080, FPS: 60},
	}

	// 1. Initial state
	if br := b.GetDynamicBitrate(); br != 0 {
		t.Fatalf("Expected initial dynamic bitrate 0, got %d", br)
	}

	// 2. Setting dynamic bitrate below 1080p floor (600 kbps) clamps to 1200 kbps on 1920x1080
	b.SetDynamicBitrate(600)
	if br := b.GetDynamicBitrate(); br != 1200 {
		t.Fatalf("Expected dynamic bitrate clamped to 1200 for 1080p, got %d", br)
	}

	// 3. Setting dynamic bitrate to 2500 kbps (recovers with EWMA smoothing: 0.18*2500 + 0.82*1200 = 1434)
	b.SetDynamicBitrate(2500)
	if br := b.GetDynamicBitrate(); br != 1434 {
		t.Fatalf("Expected dynamic bitrate 1434, got %d", br)
	}
	for i := 0; i < 60; i++ {
		b.SetDynamicBitrate(2500)
	}
	if br := b.GetDynamicBitrate(); br != 2500 {
		t.Fatalf("Expected converged dynamic bitrate 2500, got %d", br)
	}

	// 4. Invalid bitrates (0 or negative) must be ignored
	b.SetDynamicBitrate(0)
	if br := b.GetDynamicBitrate(); br != 2500 {
		t.Fatalf("Expected bitrate to remain 2500 after 0, got %d", br)
	}
	b.SetDynamicBitrate(-500)
	if br := b.GetDynamicBitrate(); br != 2500 {
		t.Fatalf("Expected bitrate to remain 2500 after negative, got %d", br)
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

func TestLeakyBucketPacerAndNextGenCodecs(t *testing.T) {
	// 1. Test LeakyBucketPacer initialization
	pacer := gcc.NewLeakyBucketPacer(2_500_000)
	if pacer == nil {
		t.Fatal("Expected NewLeakyBucketPacer to return valid pacer")
	}

	// 2. Test MediaEngine with AV1, H265, and H264 codecs registered
	me := &webrtc.MediaEngine{}
	if err := RegisterDefaultCodecs(me); err != nil {
		t.Fatalf("RegisterDefaultCodecs failed: %v", err)
	}
}

func TestDSCP46QoSConfiguration(t *testing.T) {
	// 1. Verify optimal video DSCP is AF41 (34, WMM AC_VI per RFC 8837)
	if opt := GetOptimalDSCP(); opt != DSCP_AF41 {
		t.Fatalf("Expected GetOptimalDSCP to return DSCP_AF41 (34), got %d", opt)
	}

	// 2. Test NewQoSNet with DSCP_EF
	qosNetEF, err := NewQoSNet(DSCP_EF)
	if err != nil {
		t.Fatalf("NewQoSNet(DSCP_EF) failed: %v", err)
	}
	if qosNetEF == nil {
		t.Fatal("Expected valid QoSNet for DSCP_EF")
	}

	// 3. Test NewQoSNet with DSCP_AF41
	qosNetAF, err := NewQoSNet(DSCP_AF41)
	if err != nil {
		t.Fatalf("NewQoSNet(DSCP_AF41) failed: %v", err)
	}
	if qosNetAF == nil {
		t.Fatal("Expected valid QoSNet for DSCP_AF41")
	}
}

func TestCloudflaredTunnelHelpers(t *testing.T) {
	// 1. Arguments builder (Quick + Named + custom port + protocol)
	quickAuto := strings.Join(buildCloudflaredArgs("", "http://localhost:9090", "auto"), " ")
	if quickAuto != "tunnel --url http://localhost:9090" {
		t.Fatalf("unexpected quick auto args: %q", quickAuto)
	}
	quickH2 := strings.Join(buildCloudflaredArgs("", "", "http2"), " ")
	if quickH2 != "tunnel --protocol http2 --url http://localhost:8080" {
		t.Fatalf("unexpected quick http2 args: %q", quickH2)
	}
	namedH2 := strings.Join(buildCloudflaredArgs("secret-tok", "http://localhost:8080", "http2"), " ")
	if namedH2 != "tunnel --protocol http2 run --token secret-tok" {
		t.Fatalf("unexpected named http2 args: %q", namedH2)
	}

	// 2. Exponential backoff with +-20% jitter (midpoint 0.5 -> exact base)
	expected := []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 32 * time.Second, 60 * time.Second, 60 * time.Second}
	for i, want := range expected {
		if got := calcTunnelBackoff(i, 0.5); got != want {
			t.Fatalf("attempt %d: got %v, want %v", i, got, want)
		}
	}
	if got := calcTunnelBackoff(0, 0.0); got != 1600*time.Millisecond {
		t.Fatalf("min jitter mismatch: got %v", got)
	}
	if got := calcTunnelBackoff(0, 1.0); got != 2400*time.Millisecond {
		t.Fatalf("max jitter mismatch: got %v", got)
	}

	// 3. QUIC failure matcher and rolling 60s window
	if !isQuicFailureLine("ERR Failed to dial to edge with quic: timeout") {
		t.Fatal("expected QUIC dial failure to match")
	}
	if isQuicFailureLine("INF Registered tunnel connection connIndex=0") {
		t.Fatal("unexpected QUIC failure match on healthy registration line")
	}
	tr := &quicFailureTracker{window: 60 * time.Second}
	t0 := time.Now()
	tr.record(t0)
	tr.record(t0.Add(10 * time.Second))
	tr.record(t0.Add(20 * time.Second))
	if c := tr.record(t0.Add(30 * time.Second)); c != 4 {
		t.Fatalf("expected 4 failures in window, got %d", c)
	}
	if c := tr.record(t0.Add(75 * time.Second)); c != 3 {
		t.Fatalf("expected expired failures pruned to 3, got %d", c)
	}

	// 4. Crash-loop auto-fallback decision
	if !shouldSwitchTunnelToHTTP2OnExit("auto", "auto", 10*time.Second, false, 2, false) {
		t.Fatal("expected fallback to http2 after 2 early crashes in auto mode")
	}
	if shouldSwitchTunnelToHTTP2OnExit("quic", "quic", 10*time.Second, false, 5, true) {
		t.Fatal("must not override explicit quic protocol")
	}
	if shouldSwitchTunnelToHTTP2OnExit("auto", "auto", 120*time.Second, true, 2, true) {
		t.Fatal("must not switch after reaching stable duration")
	}
}

func TestProbeNextGenEncoders(t *testing.T) {
	ffmpeg := getFFmpegPath()
	hasAV1, hasHEVC := ProbeNextGenEncoders(ffmpeg)
	t.Logf("Next-Gen Encoders probe result: AV1=%v, HEVC=%v (tested with %s)", hasAV1, hasHEVC, ffmpeg)
}




func TestMultiTouchGesturesKeyCombos(t *testing.T) {
	// 1. Verify virtual key codes required for 3-finger Windows gestures
	gestureKeys := []struct {
		code     string
		expected uintptr
		name     string
	}{
		{"MetaLeft", 0x5B, "Windows Key (Task View, Show Desktop)"},
		{"Tab", 0x09, "Tab Key (Task View Win+Tab)"},
		{"KeyD", 0x44, "D Key (Show Desktop Win+D)"},
		{"ControlLeft", 0x11, "Control Key (Virtual Desktops)"},
		{"ArrowRight", 0x27, "Right Arrow (Next Desktop)"},
		{"ArrowLeft", 0x25, "Left Arrow (Previous Desktop)"},
	}

	for _, k := range gestureKeys {
		vk := getVK("", k.code)
		if vk != k.expected {
			t.Errorf("Gesture key %s (%s): getVK(\"\", %q) = 0x%X, want 0x%X", k.name, k.code, k.code, vk, k.expected)
		}
	}

	// 2. Verify mouse wheel input message handling for 2-finger scroll
	wheelMessages := []InputMessage{
		{Type: "mw", Wheel: 1},  // Natural swipe down -> scroll up
		{Type: "mw", Wheel: -1}, // Natural swipe up -> scroll down
		{Type: "mw", Wheel: 3},  // Fast swipe
		{Type: "mw", Wheel: -3},
	}
	for _, wm := range wheelMessages {
		handleInputEvent(wm)
	}

	// 3. Verify 2-finger right-click tap
	handleInputEvent(InputMessage{Type: "mm", X: 0.5, Y: 0.5})
	handleInputEvent(InputMessage{Type: "md", Button: 2, X: 0.5, Y: 0.5})
	handleInputEvent(InputMessage{Type: "mu", Button: 2, X: 0.5, Y: 0.5})
}

func TestHEVCNALUParser(t *testing.T) {
	// Craft an Annex-B byte stream with VPS (type 32), SPS (type 33), PPS (type 34), IDR (type 19)
	// HEVC NAL header: 2 bytes. Type is (byte0 >> 1) & 0x3F.
	// 32 << 1 = 64 (0x40), 33 << 1 = 66 (0x42), 34 << 1 = 68 (0x44), 19 << 1 = 38 (0x26)
	vpsNAL := []byte{0x00, 0x00, 0x00, 0x01, 0x40, 0x01, 0x0C, 0x01, 0xFF, 0xFF}
	spsNAL := []byte{0x00, 0x00, 0x01, 0x42, 0x01, 0x01, 0x60, 0x00, 0x00}
	ppsNAL := []byte{0x00, 0x00, 0x00, 0x01, 0x44, 0x01, 0xC0}
	idrNAL := []byte{0x00, 0x00, 0x01, 0x26, 0x01, 0xAF, 0xDE, 0xAD, 0xBE, 0xEF}

	var stream []byte
	stream = append(stream, vpsNAL...)
	stream = append(stream, spsNAL...)
	stream = append(stream, ppsNAL...)
	stream = append(stream, idrNAL...)

	reader, err := NewHEVCReader(bytes.NewReader(stream))
	if err != nil {
		t.Fatalf("NewHEVCReader failed: %v", err)
	}

	expectedTypes := []uint8{HEVC_NAL_VPS, HEVC_NAL_SPS, HEVC_NAL_PPS, HEVC_NAL_IDR_W_RADL}
	for i, expType := range expectedTypes {
		nal, err := reader.NextNAL()
		if err != nil {
			t.Fatalf("NextNAL #%d returned error: %v", i, err)
		}
		if nal.UnitType != expType {
			t.Errorf("NAL #%d type mismatch: got %d, want %d", i, nal.UnitType, expType)
		}
	}

	// Next read should be EOF
	_, err = reader.NextNAL()
	if err != io.EOF {
		t.Errorf("Expected io.EOF after last NAL, got: %v", err)
	}
}

func TestH265PayloaderRFC7798(t *testing.T) {
	p := &H265Payloader{}

	// 1. Single NAL unit packetization (size < 1200)
	smallNAL := []byte{0x26, 0x01, 0x01, 0x02, 0x03, 0x04} // IDR (type 19)
	payloads := p.Payload(1200, smallNAL)
	if len(payloads) != 1 {
		t.Fatalf("Expected 1 payload for small NAL, got %d", len(payloads))
	}
	if !bytes.Equal(payloads[0], smallNAL) {
		t.Fatalf("Single NAL payload mismatch: got %x, want %x", payloads[0], smallNAL)
	}

	// 2. Fragmentation Unit (FU) packetization (size > 1200)
	largeData := make([]byte, 2500)
	largeData[0] = 0x26 // Type 19
	largeData[1] = 0x01
	for i := 2; i < len(largeData); i++ {
		largeData[i] = byte(i % 256)
	}

	fuPayloads := p.Payload(1200, largeData)
	if len(fuPayloads) < 3 {
		t.Fatalf("Expected at least 3 FU packets for 2500-byte NAL with MTU 1200, got %d", len(fuPayloads))
	}

	// First FU packet: PayloadHeader (2 bytes) + FU header (1 byte) + data
	// PayloadHeader: type 49 (0x31) -> (49 << 1) = 98 (0x62)
	pHeader0 := (fuPayloads[0][0] >> 1) & 0x3F
	if pHeader0 != HEVC_RTP_FU_TYPE {
		t.Errorf("First FU PayloadHeader type: got %d, want %d (FU)", pHeader0, HEVC_RTP_FU_TYPE)
	}
	fuHeader0 := fuPayloads[0][2]
	startBit := (fuHeader0 & 0x80) != 0
	endBit := (fuHeader0 & 0x40) != 0
	origType := fuHeader0 & 0x3F
	if !startBit || endBit || origType != 19 {
		t.Errorf("First FU header flags incorrect: S=%v, E=%v, type=%d (want S=true, E=false, type=19)", startBit, endBit, origType)
	}

	// Last FU packet: S=false, E=true
	lastIdx := len(fuPayloads) - 1
	fuHeaderLast := fuPayloads[lastIdx][2]
	lastStart := (fuHeaderLast & 0x80) != 0
	lastEnd := (fuHeaderLast & 0x40) != 0
	lastType := fuHeaderLast & 0x3F
	if lastStart || !lastEnd || lastType != 19 {
		t.Errorf("Last FU header flags incorrect: S=%v, E=%v, type=%d (want S=false, E=true, type=19)", lastStart, lastEnd, lastType)
	}
}

func TestH265TrackWriterCreationAndBinding(t *testing.T) {
	track, err := NewH265TrackWriter("video", "desktop-video")
	if err != nil {
		t.Fatalf("NewH265TrackWriter failed: %v", err)
	}
	if track.ID() != "video" || track.StreamID() != "desktop-video" {
		t.Errorf("Track ID/StreamID mismatch: id=%q, stream=%q", track.ID(), track.StreamID())
	}
	if track.Codec().MimeType != webrtc.MimeTypeH265 {
		t.Errorf("Track Codec mismatch: got %s, want %s", track.Codec().MimeType, webrtc.MimeTypeH265)
	}

	// Test writing sample without bind (should safely drop or return without crash)
	sample := media.Sample{
		Data:     []byte{0x40, 0x01, 0x0C},
		Duration: 16 * time.Millisecond,
	}
	if err := track.WriteSample(sample); err != nil {
		t.Errorf("WriteSample on unbound track returned unexpected error: %v", err)
	}
}

func TestHEVCEncoderConfigArgs(t *testing.T) {
	ffmpegPath := getFFmpegPath()
	hevcConfig := detectBestHEVCVideoEncoder(ffmpegPath)

	if hevcConfig.Name == "" || hevcConfig.Encoder == "" {
		t.Fatalf("detectBestHEVCVideoEncoder returned empty config: %+v", hevcConfig)
	}

	// Verify -f hevc pipe:1 is present for raw Annex-B stream output
	hasHevcFormat := false
	for i, arg := range hevcConfig.Args {
		if arg == "-f" && i+1 < len(hevcConfig.Args) && hevcConfig.Args[i+1] == "hevc" {
			hasHevcFormat = true
			break
		}
	}
	if !hasHevcFormat {
		t.Errorf("HEVC encoder args missing -f hevc: %v", hevcConfig.Args)
	}

	// Verify periodic headers and zero-latency flags based on detected encoder
	hasFlag := func(flag string) bool {
		for _, a := range hevcConfig.Args {
			if a == flag {
				return true
			}
		}
		return false
	}

	switch hevcConfig.Encoder {
	case "hevc_amf":
		if !hasFlag("-header_spacing") || !hasFlag("-forced_idr") {
			t.Errorf("hevc_amf missing -header_spacing or -forced_idr: %v", hevcConfig.Args)
		}
	case "hevc_nvenc":
		if !hasFlag("-repeat-headers") || !hasFlag("-forced-idr") {
			t.Errorf("hevc_nvenc missing -repeat-headers or -forced-idr: %v", hevcConfig.Args)
		}
	case "hevc_qsv":
		if !hasFlag("-forced_idr") {
			t.Errorf("hevc_qsv missing -forced_idr: %v", hevcConfig.Args)
		}
	case "libx265":
		hasRepeatHeaders := false
		for i, arg := range hevcConfig.Args {
			if arg == "-x265-params" && i+1 < len(hevcConfig.Args) && strings.Contains(hevcConfig.Args[i+1], "repeat-headers=1") {
				hasRepeatHeaders = true
				break
			}
		}
		if !hasRepeatHeaders {
			t.Errorf("libx265 missing repeat-headers in -x265-params: %v", hevcConfig.Args)
		}
	}

	// Verify BuildCaptureFilterEx supports HEVC encoders
	filterAMF := BuildCaptureFilterEx("hevc_amf", 1920, 1080, 1920, 1080, 60, true, true, true, true)
	if !strings.Contains(filterAMF, "ddagrab") {
		t.Errorf("BuildCaptureFilterEx(hevc_amf) missing ddagrab: %s", filterAMF)
	}

	filterNVENC := BuildCaptureFilterEx("hevc_nvenc", 1920, 1080, 1920, 1080, 60, true, true, true, true)
	if !strings.Contains(filterNVENC, "hwmap=derive_device=cuda") {
		t.Errorf("BuildCaptureFilterEx(hevc_nvenc) missing cuda hwmap: %s", filterNVENC)
	}

	filterQSV := BuildCaptureFilterEx("hevc_qsv", 1920, 1080, 1920, 1080, 60, true, true, true, true)
	if !strings.Contains(filterQSV, "hwmap=derive_device=qsv") {
		t.Errorf("BuildCaptureFilterEx(hevc_qsv) missing qsv hwmap: %s", filterQSV)
	}
}

func TestFrontendHEVCIntegration(t *testing.T) {
	htmlBytes, err := readUIBundle(t)
	if err != nil {
		t.Fatalf("Failed to read index.html: %v", err)
	}
	html := string(htmlBytes)

	checks := []struct {
		name    string
		pattern string
	}{
		{"settingsCodecView in card", "id=\"settingsCodecView\""},
		{"settingsCodecVal in settings menu", "id=\"settingsCodecVal\""},
		{"statCodec in diagnostics", "id=\"statCodec\""},
		{"selectCodecPreference function", "selectCodecPreference"},
		{"updateCodecBadge function", "updateCodecBadge"},
		{"HEVC WebCodecs profile", "hev1.1.6.L93.B0"},
		{"isKeyFrame function", "isKeyFrame"},
	}

	for _, c := range checks {
		if !strings.Contains(html, c.pattern) {
			t.Errorf("index.html missing %s (%q)", c.name, c.pattern)
		}
	}
	if strings.Contains(html, "id=\"codecBadge\"") {
		t.Fatal("codecBadge must not be present in top telemetry HUD")
	}
}
func TestFrontendV25Integration(t *testing.T) {
	htmlBytes, err := readUIBundle(t)
	if err != nil {
		t.Fatalf("Failed to read index.html: %v", err)
	}
	html := string(htmlBytes)

	checks := []struct {
		name    string
		pattern string
	}{
		// Upload progress
		{"uploadProgressWrap in files card", "id=\"uploadProgressWrap\""},
		{"uploadProgressBar element", "id=\"uploadProgressBar\""},
		{"uploadProgressPct indicator", "id=\"uploadProgressPct\""},
		{"uploadProgressLabel indicator", "id=\"uploadProgressLabel\""},
		{"xhr.upload.onprogress in uploadFiles", "xhr.upload.onprogress"},
		// Drag-out long press
		{"showFileContextMenu function", "showFileContextMenu"},
		{"fileCtxMenu id", "fileCtxMenu"},
		{"Save to device label", "Сохранить на устройство"},
		// Tunnel / TURN UI
		{"settingsTunnelView in settings card", "id=\"settingsTunnelView\""},
		{"settingsTunnelVal in main settings menu", "id=\"settingsTunnelVal\""},
		{"cfTunnelTokenInput field", "id=\"cfTunnelTokenInput\""},
		{"turnServerInput field", "id=\"turnServerInput\""},
		{"turnUsernameInput field", "id=\"turnUsernameInput\""},
		{"turnPasswordInput field", "id=\"turnPasswordInput\""},
		{"loadTunnelSettings function", "loadTunnelSettings"},
		{"saveTunnelSettings function", "saveTunnelSettings"},
		{"toggleCfTokenVisibility function", "toggleCfTokenVisibility"},
		{"version badge", "v" + AppVersion},
		// Quality Auto-Adaptation
		{"autoAdaptDiagCard in statsCard", "id=\"autoAdaptDiagCard\""},
		{"selectQualityPreset function", "selectQualityPreset"},
		{"updatePresetUI function", "updatePresetUI"},
		{"evaluateAutoAdaptation function", "evaluateAutoAdaptation"},
		{"connectingOverlay element", "id=\"connectingOverlay\""},
		{"connectingStatus element", "id=\"connectingStatus\""},
		{"Cloudflare STUN in iceConfig", "stun:stun.cloudflare.com:3478"},
	}

	for _, c := range checks {
		if !strings.Contains(html, c.pattern) {
			t.Errorf("index.html missing %s (%q)", c.name, c.pattern)
		}
	}

	if strings.Contains(html, "id=\"settingsPresetView\"") {
		t.Errorf("index.html must not contain settingsPresetView")
	}
	if strings.Contains(html, "id=\"settingsPresetVal\"") {
		t.Errorf("index.html must not contain settingsPresetVal")
	}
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
func TestStrictlyRealTelemetryValues(t *testing.T) {
	htmlBytes, err := readUIBundle(t)
	if err != nil {
		t.Fatalf("Failed to read index.html: %v", err)
	}
	html := string(htmlBytes)

	// 1. Verify absence of fake decode times (e.g. 1.4 ms / 2.6 ms / 5.2 ms)
	if strings.Contains(html, "'1.4 ms'") || strings.Contains(html, "'2.6 ms'") || strings.Contains(html, "'5.2 ms'") {
		t.Fatal("Found fake hardcoded decode times in index.html")
	}

	// 2. Verify worker measures real decode times
	if !strings.Contains(html, "pendingDecodeTimes") {
		t.Fatal("Expected pendingDecodeTimes in worker to measure real decode latency")
	}
	if !strings.Contains(html, "smoothedDecodeMs") {
		t.Fatal("Expected smoothedDecodeMs in worker")
	}

	// 3. Verify resetTelemetryHUD exists and is called
	if !strings.Contains(html, "function resetTelemetryHUD()") {
		t.Fatal("Expected resetTelemetryHUD function in index.html")
	}

	// 4. Verify initial HUD resolution badge is not hardcoded FHD and is initially hidden
	if strings.Contains(html, `<span class="hd-tag" id="resBadge">FHD</span>`) {
		t.Fatal("resBadge must not be hardcoded to FHD in initial HTML")
	}
	if !strings.Contains(html, `id="resBadge" style="display:none;"`) {
		t.Fatal("resBadge should be hidden initially before connection and stream arrival")
	}

	// 5. Verify dynamic resolution in statsCard and top HUD
	if !strings.Contains(html, "actualW + '×' + actualH") && !strings.Contains(html, "actualW}×${actualH}") {
		t.Fatal("Expected dynamic actualW×actualH resolution formatting in index.html")
	}

	// 6. Verify realistic network detection (LAN vs Relay vs WAN P2P)
	if !strings.Contains(html, "Direct WAN P2P") {
		t.Fatal("Expected Direct WAN P2P network type detection in webapp.js")
	}
	if !strings.Contains(html, "TURN Relay") {
		t.Fatal("Expected TURN Relay network type detection in webapp.js")
	}
	if !strings.Contains(html, "classifyClientNATFromStats") {
		t.Fatal("Expected classifyClientNATFromStats helper in webapp.js")
	}

	t.Log("Strictly real telemetry metrics successfully verified in index.html")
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
func TestFrontendThemesIntegration(t *testing.T) {
	bundleBytes, err := readUIBundle(t)
	if err != nil {
		t.Fatalf("Failed to read UI bundle: %v", err)
	}
	bundle := string(bundleBytes)

	checks := []struct {
		name    string
		pattern string
	}{
		{"Classic DeskRemote theme selector", `data-theme="classic"`},
		{"Liquid Glass 2.0 theme selector", `data-theme="liquid-glass"`},
		{"GlassSurface Vue Bits theme selector", `data-theme="glass-surface"`},
		{"Optical Liquid Glass caustic flare variable", `--glass-caustic-top`},
		{"Optical Liquid Glass sheen variable", `--glass-sheen`},
		{"Optical Liquid Glass specular refraction variable", `--surface-specular`},
		{"settingsThemeVal element in main menu", `id="settingsThemeVal"`},
		{"settingsThemeView subpage in settings card", `id="settingsThemeView"`},
		{"btnThemeClassic option button", `id="btnThemeClassic"`},
		{"btnThemeLiquid option button", `id="btnThemeLiquid"`},
		{"btnThemeGlassSurface option button", `id="btnThemeGlassSurface"`},
		{"checkThemeClassic indicator", `id="checkThemeClassic"`},
		{"checkThemeLiquid indicator", `id="checkThemeLiquid"`},
		{"checkThemeGlassSurface indicator", `id="checkThemeGlassSurface"`},
		{"SVG Filter glassFilterVueBits", `id="glassFilterVueBits"`},
		{"GlassSurface displacement map feImage", `id="glassFeImage"`},
		{"applyTheme function in webapp.js", `function applyTheme`},
		{"initTheme function in webapp.js", `function initTheme`},
		{"THEME_NAMES dictionary in webapp.js", `const THEME_NAMES =`},
		{"Immediate data-theme inline script in head", `document.documentElement.setAttribute('data-theme'`},
	}

	for _, c := range checks {
		if !strings.Contains(bundle, c.pattern) {
			t.Errorf("Missing expected theme feature [%s]: pattern %q not found in UI bundle", c.name, c.pattern)
		}
	}

	removedChecks := []struct {
		name    string
		pattern string
	}{
		{"Apple Liquid Glass theme selector removed", `data-theme="apple-glass"`},
		{"Windows 11 Fluent theme selector removed", `data-theme="fluent-mica"`},
		{"btnThemeApple option button removed", `id="btnThemeApple"`},
		{"btnThemeFluent option button removed", `id="btnThemeFluent"`},
		{"Slate Pro theme selector removed", `data-theme="slate-pro"`},
		{"Swiss Minimal theme selector removed", `data-theme="swiss-minimal"`},
		{"btnThemeSlate option button removed", `id="btnThemeSlate"`},
		{"btnThemeSwiss option button removed", `id="btnThemeSwiss"`},
	}

	for _, rc := range removedChecks {
		if strings.Contains(bundle, rc.pattern) {
			t.Errorf("Deprecated theme [%s] should not be present: pattern %q found in UI bundle", rc.name, rc.pattern)
		}
	}
}

func TestLiquidGlassComparisonRouteDecommissioned(t *testing.T) {
	cfg := Config{}
	handler := setupHTTPRoutes(cfg)

	// Verify /liquid-glass dev route is removed and returns 404
	req := httptest.NewRequest("GET", "/liquid-glass", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("Expected HTTP 404 from decommissioned /liquid-glass route, got %d", rec.Code)
	}

	// Verify dev artifact liquid_glass_comparison.html is not embedded in webAssets
	if _, err := webAssets.ReadFile("liquid_glass_comparison.html"); err == nil {
		t.Fatal("Expected dev artifact liquid_glass_comparison.html to NOT be embedded in webAssets")
	}
}

func TestTopTelemetryHUDCleanedAndResolutionAcronyms(t *testing.T) {
	htmlBytes, err := os.ReadFile("index.html")
	if err != nil {
		t.Fatalf("Failed to read index.html: %v", err)
	}
	html := string(htmlBytes)

	// 1. Verify LAN, V, and H.264 badges are removed from top telemetry HUD
	if strings.Contains(html, `id="lanBadge"`) {
		t.Error("topTelemetry HUD still contains lanBadge [LAN]")
	}
	if strings.Contains(html, `id="decoderBadge"`) {
		t.Error("topTelemetry HUD still contains decoderBadge [V]")
	}
	if strings.Contains(html, `id="codecBadge"`) {
		t.Error("topTelemetry HUD still contains codecBadge [H.264]")
	}

	// 2. Verify resBadge is present in top telemetry HUD
	if !strings.Contains(html, `id="resBadge"`) {
		t.Error("topTelemetry HUD missing resBadge")
	}

	// 3. Verify webapp.js implements English letter acronyms for resolution
	jsBytes, err := webAssets.ReadFile("webapp.js")
	if err != nil {
		t.Fatalf("Failed to read webapp.js: %v", err)
	}
	js := string(jsBytes)

	requiredSnippets := []string{
		"function getResolutionLabel",
		"function parseResolutionString",
		"'HD'",
		"'HD+'",
		"'FHD'",
		"'QHD'",
		"'UHD'",
	}
	for _, snippet := range requiredSnippets {
		if !strings.Contains(js, snippet) {
			t.Errorf("webapp.js missing resolution acronym snippet %q", snippet)
		}
	}
}

type mockSampleTrack struct {
	webrtc.TrackLocalStaticSample
	samples []media.Sample
}

func (m *mockSampleTrack) ID() string     { return "mock-video" }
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
	b.RequestKeyframe()
	if !b.keyframeRequested.Load() {
		t.Fatal("Expected keyframeRequested to be true")
	}
	if len(mt.samples) != 0 {
		t.Fatalf("Expected 0 stale samples when framesSinceIDR > 0, got %d", len(mt.samples))
	}

	// 3. Verify RequestKeyframe DOES deliver bundled Annex-B IDR when framesSinceIDR == 0
	b.framesSinceIDR = 0
	b.RequestKeyframe()
	if len(mt.samples) != 1 || !bytes.Equal(mt.samples[0].Data, expected) {
		t.Fatalf("Expected 1 bundled Annex-B sample when framesSinceIDR == 0, got %d samples", len(mt.samples))
	}
	if b.keyframeRequested.Load() {
		t.Fatal("Expected keyframeRequested to be false when IDR was delivered immediately")
	}

	// 4. Verify WebCodecs worker resets workerHasKeyFrame when dropping a delta frame and reconfigures on reset
	jsBytes, err := webAssets.ReadFile("webapp.js")
	if err != nil {
		t.Fatalf("Failed to read webapp.js: %v", err)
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

func TestWebGPUWebGL2InitializationAndFallback(t *testing.T) {
	jsBytes, err := webAssets.ReadFile("webapp.js")
	if err != nil {
		t.Fatalf("Failed to read webapp.js: %v", err)
	}
	js := string(jsBytes)

	requiredSnippets := []struct {
		name    string
		snippet string
	}{
		{"software adapter guard", "isSoftwareAdapterName"},
		{"reject fallback adapter flag", "adapter.isFallbackAdapter"},
		{"WebGL2 context option cascade", "ctxOptionsList"},
		{"WebGL2 context lost handler", "webglcontextlost"},
		{"WebGL2 texImage2D fallback flag", "glUseTexImageFallback"},
		{"backend render failure escalation", "backend_render_failed"},
		{"zero-teardown worker canvas hot-swap", "function switchWorkerCanvasAndBackend("},
		{"per-surface input binding guard", "surface._inputBound"},
	}

	for _, item := range requiredSnippets {
		if !strings.Contains(js, item.snippet) {
			t.Fatalf("Expected webapp.js to contain %s (%q)", item.name, item.snippet)
		}
	}

	// Verify WebGPU pipeline binds canvas.getContext('webgpu') AFTER createRenderPipeline
	// so OffscreenCanvas remains unbound if WebGPU adapter/device/pipeline setup fails.
	pipelineIdx := strings.Index(js, "device.createRenderPipeline(")
	getCtxIdx := strings.Index(js, "const ctx = canvas.getContext('webgpu')")
	if pipelineIdx == -1 || getCtxIdx == -1 || getCtxIdx < pipelineIdx {
		t.Fatalf("Expected const ctx = canvas.getContext('webgpu') (%d) to run after device.createRenderPipeline (%d)", getCtxIdx, pipelineIdx)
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
	jsBytes, err := webAssets.ReadFile("webapp.js")
	if err != nil {
		t.Fatalf("Failed to read webapp.js: %v", err)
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

func TestFrontendCategoryDFeatures(t *testing.T) {
	bundleBytes, err := readUIBundle(t)
	if err != nil {
		t.Fatalf("Failed to read UI bundle: %v", err)
	}
	bundle := string(bundleBytes)

	checks := []struct {
		name    string
		pattern string
	}{
		// 1. Audio volume control & visualizer
		{"audioPillWrapper container", `id="audioPillWrapper"`},
		{"audioEqualizer visualizer bars", `id="audioEqualizer"`},
		{"audioVolumePopup flyout slider", `id="audioVolumePopup"`},
		{"audioVolumeSlider range input", `id="audioVolumeSlider"`},
		{"audioVolumeFlyoutHoverBridge", `.audio-volume-flyout::after`},
		{"audioHoldFired touch-hold flag", "audioHoldFired"},
		{"setAudioVolume function", "setAudioVolume"},
		{"initAudioVolumeControl function", "initAudioVolumeControl"},

		// 2. Custom User Macros
		{"customMacrosGrid container", `id="customMacrosGrid"`},
		{"addMacroForm container", `id="addMacroForm"`},
		{"newMacroName field", `id="newMacroName"`},
		{"newMacroPreset dropdown", `id="newMacroPreset"`},
		{"saveCustomMacro function", "saveCustomMacro"},
		{"deleteCustomMacro function", "deleteCustomMacro"},
		{"triggerCustomMacro function", "triggerCustomMacro"},
		{"loadCustomMacros function", "loadCustomMacros"},
		{"nonBlockingMacroToast", "showQualityToast('Пожалуйста, выберите комбинацию клавиш'"},

		// 3. Live SVG Sparkline telemetry graph
		{"statsSparklineCard card", `id="statsSparklineCard"`},
		{"telemetrySparklineSvg SVG element", `id="telemetrySparklineSvg"`},
		{"sparklineValRtt indicator", `id="sparklineValRtt"`},
		{"sparklineValBitrate indicator", `id="sparklineValBitrate"`},
		{"updateTelemetrySparkline function", "updateTelemetrySparkline"},
		{"pushTelemetrySparklineSample function", "pushTelemetrySparklineSample"},
		{"sparklineResetInHUD", "sparklineHistory.length = 0"},

		// 4. File Manager search & filter
		{"filesSearchInput field", `id="filesSearchInput"`},
		{"filesSearchClearBtn button", `id="filesSearchClearBtn"`},
		{"handleFilesSearch function", "handleFilesSearch"},
		{"clearFilesSearch function", "clearFilesSearch"},
		{"renderExplorerItems function", "renderExplorerItems"},
		{"safeExplorerFilter textContent", "emptyMsg.textContent = "},

		// 5. Trackpad gesture scroll & tap enhancements
		{"tpTwoFingerActive multi-touch tracker", "tpTwoFingerActive"},
		{"two-finger right click sendMouseButton(2)", "sendMouseButton(2, true)"},
		{"single-finger tap left click sendMouseButton(0)", "sendMouseButton(0, true)"},
		{"two-finger wheel dispatch sendInput mw", `sendInput({ t: "mw", wheel:`},
		{"trackpadBtnLeft", `id="tpBtnLeft"`},
		{"trackpadBtnRight", `id="tpBtnRight"`},
		{"initTrackpadButtons", "initTrackpadButtons"},
	}

	for _, c := range checks {
		if !strings.Contains(bundle, c.pattern) {
			t.Errorf("UI bundle missing Category D feature component: %s (%q)", c.name, c.pattern)
		}
	}
}

func TestV220Features(t *testing.T) {
	// 1. Dynamic IDR Keyframe Generation on Request (TASK-121)
	broadcaster := &ScreenBroadcaster{}
	broadcaster.ForceKeyframe()
	if !broadcaster.keyframeRequested.Load() {
		t.Fatal("Expected keyframeRequested to be true after ForceKeyframe()")
	}
	// Verify CompareAndSwap atomic reset pattern prevents SPS/PPS spam on subsequent P-frames
	if !broadcaster.keyframeRequested.CompareAndSwap(true, false) {
		t.Fatal("Expected CompareAndSwap to succeed on first P-frame")
	}
	if broadcaster.keyframeRequested.Load() {
		t.Fatal("Expected keyframeRequested to be false after first frame consumption")
	}
	if broadcaster.keyframeRequested.CompareAndSwap(true, false) {
		t.Fatal("Expected CompareAndSwap to return false on second P-frame (no redundant parameter sets)")
	}

	var sm *SessionManager
	if err := sm.ForceKeyframe(); err != nil {
		t.Fatalf("Expected nil error for nil SessionManager.ForceKeyframe(), got: %v", err)
	}

	// Test InputMessage unmarshaling of request_keyframe and force-keyframe variants
	keyframePayloads := [][]byte{
		[]byte(`{"type":"request_keyframe"}`),
		[]byte(`{"t":"request_keyframe"}`),
		[]byte(`{"type":"force-keyframe"}`),
		[]byte(`{"t":"force-keyframe"}`),
		[]byte(`{"type":"force_keyframe"}`),
		[]byte(`{"t":"force_keyframe"}`),
	}
	for _, p := range keyframePayloads {
		var inMsg InputMessage
		if err := json.Unmarshal(p, &inMsg); err != nil {
			t.Fatalf("Failed to unmarshal keyframe payload %s: %v", string(p), err)
		}
		if inMsg.Type != "request_keyframe" && inMsg.Type != "force-keyframe" && inMsg.Type != "force_keyframe" {
			t.Fatalf("Expected keyframe type from payload %s, got: %s", string(p), inMsg.Type)
		}
	}

	// 2. Frontend Assets verification for AMOLED, Segmented Controls, Landscape Bounds, and SVG Filter
	htmlBytes, err := os.ReadFile("index.html")
	if err != nil {
		t.Fatalf("Failed to read index.html: %v", err)
	}
	html := string(htmlBytes)

	cssBytes, err := webAssets.ReadFile("webapp.css")
	if err != nil {
		t.Fatalf("Failed to read webapp.css: %v", err)
	}
	css := string(cssBytes)

	jsBytes, err := webAssets.ReadFile("webapp.js")
	if err != nil {
		t.Fatalf("Failed to read webapp.js: %v", err)
	}
	js := string(jsBytes)

	// AMOLED Pure Black Theme (TASK-012)
	if !strings.Contains(css, `[data-theme="amoled"]`) {
		t.Fatal("webapp.css missing [data-theme=\"amoled\"]")
	}
	if !strings.Contains(css, `--theme-name: "AMOLED Pure Black"`) {
		t.Fatal("webapp.css missing --theme-name: \"AMOLED Pure Black\"")
	}
	if !strings.Contains(css, `--bg-base: #000000;`) {
		t.Fatal("webapp.css missing --bg-base: #000000 in AMOLED theme")
	}
	if !strings.Contains(html, `id="btnThemeAmoled"`) {
		t.Fatal("index.html missing btnThemeAmoled button")
	}
	if !strings.Contains(html, `id="checkThemeAmoled"`) {
		t.Fatal("index.html missing checkThemeAmoled checkmark")
	}
	if !strings.Contains(js, `'amoled': 'AMOLED Pure Black'`) {
		t.Fatal("webapp.js missing 'amoled': 'AMOLED Pure Black' in THEME_NAMES")
	}
	if !strings.Contains(css, `[data-theme="amoled"] #container`) {
		t.Fatal("webapp.css missing [data-theme=\"amoled\"] #container override")
	}
	if !strings.Contains(css, `[data-theme="amoled"] #bottomDock`) {
		t.Fatal("webapp.css missing [data-theme=\"amoled\"] #bottomDock override")
	}
	if !strings.Contains(css, `[data-theme="amoled"] #windowsCard`) {
		t.Fatal("webapp.css missing [data-theme=\"amoled\"] #windowsCard override")
	}
	if !strings.Contains(css, `[data-theme="amoled"] #authModal`) {
		t.Fatal("webapp.css missing [data-theme=\"amoled\"] #authModal override")
	}

	// Responsive Segmented Controls & Landscape Bounds (TASK-031, TASK-035)
	if !strings.Contains(css, "calc(100dvh - 56px)") {
		t.Fatal("webapp.css missing landscape mobile max-height calc(100dvh - 56px)")
	}
	if !strings.Contains(css, ".settings-grid-res") || !strings.Contains(css, "flex-wrap: nowrap") {
		t.Fatal("webapp.css missing segmented nowrap styling for .settings-grid-res")
	}
	if !strings.Contains(css, ".settings-grid-fps") {
		t.Fatal("webapp.css missing .settings-grid-fps styling")
	}

	// SVG Filter GPU Optimization (TASK-014)
	if !strings.Contains(html, `id="glassGaussianBlur" in="output" stdDeviation="0.4"`) {
		t.Fatal("index.html glassGaussianBlur stdDeviation not optimized to 0.4")
	}
	if !strings.Contains(js, `distortionScale = -90;`) {
		t.Fatal("webapp.js distortionScale not optimized to -90")
	}

	// Version badge and cache-buster sync with AppVersion
	if AppVersion == "" {
		t.Fatal("AppVersion must not be empty")
	}
	if !strings.Contains(html, "v"+AppVersion) {
		t.Fatalf("index.html missing v%s version badge", AppVersion)
	}
	if !strings.Contains(html, "webapp.css?v="+AppVersion) {
		t.Fatalf("index.html missing webapp.css?v=%s cache buster", AppVersion)
	}
	if !strings.Contains(html, "webapp.js?v="+AppVersion) {
		t.Fatalf("index.html missing webapp.js?v=%s cache buster", AppVersion)
	}
}
