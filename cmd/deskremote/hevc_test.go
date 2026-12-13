package main

import (
	"bytes"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"
	"io"
	"strings"
	"testing"
	"time"
)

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
