package main

import (
	"bytes"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"
	"testing"
	"time"
)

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
