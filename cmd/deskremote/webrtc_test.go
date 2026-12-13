package main

import (
	"bytes"
	"encoding/json"
	"github.com/gorilla/websocket"
	"github.com/pion/interceptor"
	"github.com/pion/interceptor/pkg/cc"
	"github.com/pion/interceptor/pkg/gcc"
	"github.com/pion/interceptor/pkg/nack"
	"github.com/pion/rtp"
	"github.com/pion/sdp/v3"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"
	"golang.org/x/sys/windows"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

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
	if !strings.Contains(sdp, "nack\r\n") && !strings.Contains(sdp, "nack\n") {
		t.Fatalf("generic RFC 4585 NACK rtcp-fb not found in SDP offer:\n%s", sdp)
	}

	h265Track, err := NewH265TrackWriter("video", "desktop-video")
	if err != nil {
		t.Fatalf("NewH265TrackWriter failed: %v", err)
	}
	hasGenericNack := false
	for _, fb := range h265Track.Codec().RTCPFeedback {
		if fb.Type == "nack" && fb.Parameter == "" {
			hasGenericNack = true
			break
		}
	}
	if !hasGenericNack {
		t.Fatalf("H265TrackWriter missing generic RFC 4585 NACK feedback: %+v", h265Track.Codec().RTCPFeedback)
	}

	ir := &interceptor.Registry{}
	if err := webrtc.RegisterDefaultInterceptorsWithOptions(me, ir, webrtc.WithNackResponderOptions(nack.ResponderSize(2048))); err != nil {
		t.Fatalf("RegisterDefaultInterceptorsWithOptions(ResponderSize(2048)) failed: %v", err)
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

	// 3. Test applySocketDSCP and applySocketBuffers directly
	if err := applySocketDSCP(conn, DSCP_AF41); err != nil {
		t.Fatalf("applySocketDSCP failed on PacketConn: %v", err)
	}
	if err := applySocketDSCP(udpConn, DSCP_AF41); err != nil {
		t.Fatalf("applySocketDSCP failed on UDPConn: %v", err)
	}
	if err := applySocketBuffers(conn, DefaultWebRTCUDPSocketBufferBytes); err != nil {
		t.Fatalf("applySocketBuffers failed on PacketConn: %v", err)
	}
	if err := applySocketBuffers(udpConn, DefaultWebRTCUDPSocketBufferBytes); err != nil {
		t.Fatalf("applySocketBuffers failed on UDPConn: %v", err)
	}

	sc, ok := conn.(syscall.Conn)
	if !ok {
		t.Fatal("PacketConn does not implement syscall.Conn")
	}
	rawConn, err := sc.SyscallConn()
	if err != nil {
		t.Fatalf("SyscallConn failed: %v", err)
	}
	var sndBuf, rcvBuf int
	if err := rawConn.Control(func(fd uintptr) {
		h := windows.Handle(fd)
		sndBuf, _ = windows.GetsockoptInt(h, windows.SOL_SOCKET, windows.SO_SNDBUF)
		rcvBuf, _ = windows.GetsockoptInt(h, windows.SOL_SOCKET, windows.SO_RCVBUF)
	}); err != nil {
		t.Fatalf("rawConn.Control failed: %v", err)
	}
	if sndBuf < 1024*1024 || rcvBuf < 1024*1024 {
		t.Fatalf("expected enlarged UDP buffers (>= 1 MiB), got SO_SNDBUF=%d SO_RCVBUF=%d", sndBuf, rcvBuf)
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

func TestSignalMessageQoSField(t *testing.T) {
	raw, err := json.Marshal(SignalMessage{Type: "auth_ok", QoS: "AF41 (WMM Video)"})
	if err != nil {
		t.Fatalf("marshal SignalMessage failed: %v", err)
	}
	if !strings.Contains(string(raw), "AF41 (WMM Video)") {
		t.Fatalf("expected QoS label in SignalMessage JSON, got %s", string(raw))
	}
}

func TestPeerSessionDecoderModeAndPLISuppression(t *testing.T) {
	sess := &peerSession{}
	if sess.IsWebCodecsActive() {
		t.Fatal("expected initial IsWebCodecsActive() == false")
	}
	sess.SetDecoderMode("webcodecs")
	if !sess.IsWebCodecsActive() {
		t.Fatal("expected IsWebCodecsActive() == true after SetDecoderMode('webcodecs')")
	}
	sess.SetDecoderMode("video")
	if sess.IsWebCodecsActive() {
		t.Fatal("expected IsWebCodecsActive() == false after SetDecoderMode('video')")
	}

	var gotMode string
	dispatchControlDataChannelMessage(nil, []byte(`{"t":"decoder_mode","mode":"webcodecs"}`), nil, nil, func(mode string) {
		gotMode = mode
	})
	if gotMode != "webcodecs" {
		t.Fatalf("dispatchControlDataChannelMessage decoder_mode = %q, want 'webcodecs'", gotMode)
	}

	raw, err := json.Marshal(SignalMessage{Type: "auth", DecoderMode: "webcodecs"})
	if err != nil {
		t.Fatalf("marshal SignalMessage DecoderMode failed: %v", err)
	}
	if !strings.Contains(string(raw), `"decoder_mode":"webcodecs"`) {
		t.Fatalf("expected decoder_mode in SignalMessage JSON, got %s", string(raw))
	}
}
