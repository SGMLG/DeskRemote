package main

import (
	"bytes"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"
)

// HEVC NAL Unit Types (ITU-T H.265 / RFC 7798)
const (
	HEVC_NAL_TRAIL_N    uint8 = 0
	HEVC_NAL_TRAIL_R    uint8 = 1
	HEVC_NAL_TSA_N      uint8 = 2
	HEVC_NAL_TSA_R      uint8 = 3
	HEVC_NAL_STSA_N     uint8 = 4
	HEVC_NAL_STSA_R     uint8 = 5
	HEVC_NAL_RADL_N     uint8 = 6
	HEVC_NAL_RADL_R     uint8 = 7
	HEVC_NAL_RASL_N     uint8 = 8
	HEVC_NAL_RASL_R     uint8 = 9
	HEVC_NAL_IDR_W_RADL uint8 = 19
	HEVC_NAL_IDR_N_LP   uint8 = 20
	HEVC_NAL_CRA_NUT    uint8 = 21
	HEVC_NAL_VPS        uint8 = 32
	HEVC_NAL_SPS        uint8 = 33
	HEVC_NAL_PPS        uint8 = 34
	HEVC_NAL_AUD        uint8 = 35
	HEVC_NAL_EOS        uint8 = 36
	HEVC_NAL_EOB        uint8 = 37
	HEVC_NAL_FD         uint8 = 38
	HEVC_NAL_PREFIX_SEI uint8 = 39
	HEVC_NAL_SUFFIX_SEI uint8 = 40

	// RFC 7798 RTP Payload Header Types
	HEVC_RTP_FU_TYPE uint8 = 49 // Fragmentation Unit
)

// GetHEVCNALUType extracts the 6-bit NAL unit type from the first byte of a 2-byte HEVC header.
// Bits 1..6 of byte 0: (byte0 >> 1) & 0x3F.
func GetHEVCNALUType(data []byte) uint8 {
	if len(data) < 1 {
		return 0
	}
	return (data[0] >> 1) & 0x3F
}

// IsHEVCKeyframe returns true if the NAL unit represents an IDR or CRA recovery point.
func IsHEVCKeyframe(nalType uint8) bool {
	return nalType == HEVC_NAL_IDR_W_RADL || nalType == HEVC_NAL_IDR_N_LP || nalType == HEVC_NAL_CRA_NUT
}

// IsHEVCParameterSet returns true if the NAL unit is VPS, SPS, or PPS.
func IsHEVCParameterSet(nalType uint8) bool {
	return nalType == HEVC_NAL_VPS || nalType == HEVC_NAL_SPS || nalType == HEVC_NAL_PPS
}

// IsHEVCSlice returns true if the NAL unit is a VCL slice (P/B/I frame).
func IsHEVCSlice(nalType uint8) bool {
	return (nalType <= 9) || (nalType >= 16 && nalType <= 21)
}

// HEVCNAL represents an extracted H.265 NAL unit.
type HEVCNAL struct {
	UnitType uint8
	Data     []byte
}

// HEVCReader reads Annex-B formatted H.265 streams and yields NAL units.
type HEVCReader struct {
	stream io.Reader
	buf    []byte
	tmp    []byte
	eof    bool
}

// NewHEVCReader creates a new HEVCReader reading from stream.
func NewHEVCReader(in io.Reader) (*HEVCReader, error) {
	if in == nil {
		return nil, fmt.Errorf("stream is nil")
	}
	return &HEVCReader{
		stream: in,
		buf:    make([]byte, 0, 65536),
		tmp:    make([]byte, 32768),
	}, nil
}

func findStartCode(buf []byte) (int, int) {
	idx := bytes.Index(buf, hevcStartCode3)
	if idx == -1 {
		return -1, 0
	}
	if idx > 0 && buf[idx-1] == 0 {
		return idx - 1, 4
	}
	return idx, 3
}

// NextNAL returns the next NAL unit from the Annex B stream.
func (r *HEVCReader) NextNAL() (*HEVCNAL, error) {
	for {
		start, startCodeLen := findStartCode(r.buf)
		if start == -1 {
			if r.eof {
				if len(r.buf) > 0 {
					data := r.buf
					r.buf = nil
					if len(data) >= 2 {
						return &HEVCNAL{UnitType: GetHEVCNALUType(data), Data: data}, nil
					}
				}
				return nil, io.EOF
			}
			n, err := r.stream.Read(r.tmp)
			if n > 0 {
				r.buf = append(r.buf, r.tmp[:n]...)
			}
			if err != nil {
				if err == io.EOF {
					r.eof = true
				} else {
					return nil, err
				}
			}
			continue
		}

		if start > 0 {
			r.buf = r.buf[start:]
		}

		nalStart := startCodeLen
		nextStart, _ := findStartCode(r.buf[nalStart:])
		if nextStart == -1 {
			if r.eof {
				data := r.buf[nalStart:]
				r.buf = nil
				if len(data) >= 2 {
					return &HEVCNAL{UnitType: GetHEVCNALUType(data), Data: data}, nil
				}
				return nil, io.EOF
			}
			n, err := r.stream.Read(r.tmp)
			if n > 0 {
				r.buf = append(r.buf, r.tmp[:n]...)
			}
			if err != nil {
				if err == io.EOF {
					r.eof = true
				} else {
					return nil, err
				}
			}
			continue
		}

		nalData := r.buf[nalStart : nalStart+nextStart]
		r.buf = r.buf[nalStart+nextStart:]
		if len(nalData) >= 2 {
			return &HEVCNAL{
				UnitType: GetHEVCNALUType(nalData),
				Data:     nalData,
			}, nil
		}
	}
}

// annexBNALUStartCode3 is standard 3-byte start code (0x00 0x00 0x01)
var hevcStartCode3 = []byte{0x00, 0x00, 0x01}

// annexBNALUStartCode4 is standard 4-byte start code (0x00 0x00 0x00 0x01)
var hevcStartCode4 = []byte{0x00, 0x00, 0x00, 0x01}

// EmitHEVCNALUs splits an Annex B byte slice into distinct NAL units,
// handling mixed 3-byte (00 00 01) and 4-byte (00 00 00 01) start codes in exact stream order.
func EmitHEVCNALUs(stream []byte, emit func(nalu []byte)) {
	pos := 0
	for pos < len(stream) {
		start, scLen := findStartCode(stream[pos:])
		if start == -1 {
			if pos == 0 && len(stream) > 0 {
				emit(stream)
			} else if pos > 0 && pos < len(stream) {
				emit(stream[pos:])
			}
			return
		}
		if start > 0 && pos == 0 {
			emit(stream[:start])
		}
		nalStart := pos + start + scLen
		if nalStart >= len(stream) {
			return
		}
		next, _ := findStartCode(stream[nalStart:])
		if next == -1 {
			emit(stream[nalStart:])
			return
		}
		if next > 0 {
			emit(stream[nalStart : nalStart+next])
		}
		pos = nalStart + next
	}
}

// H265Payloader payloads H.265 (HEVC) NAL units into RTP packets per RFC 7798.
type H265Payloader struct {
	vpsNalu, spsNalu, ppsNalu []byte
}

// Payload fragments an H.265 NAL unit into one or more RTP packet payloads adhering to MTU.
func (p *H265Payloader) Payload(mtu uint16, payload []byte) [][]byte {
	if len(payload) == 0 {
		return nil
	}
	capHint := 1
	if mtu > 0 {
		capHint = (len(payload) / int(mtu)) + 2
	}
	payloads := make([][]byte, 0, capHint)

	EmitHEVCNALUs(payload, func(nalu []byte) {
		if len(nalu) < 2 {
			return
		}

		nalType := GetHEVCNALUType(nalu)

		// RFC 7798: AUD NAL units SHOULD NOT be sent in RTP packets.
		if nalType == HEVC_NAL_AUD {
			return
		}

		// Single NAL Unit Packet (RFC 7798 Section 4.4.1)
		if len(nalu) <= int(mtu) {
			out := make([]byte, len(nalu))
			copy(out, nalu)
			payloads = append(payloads, out)
			return
		}

		// Fragmentation Unit (FU) (RFC 7798 Section 4.4.3)
		// FU indicator is 2 bytes:
		// byte 0: F (1 bit) | Type=49 (6 bits) | LayerId MSB (1 bit)
		// byte 1: LayerId LSB (5 bits) | TID (3 bits)
		h0 := nalu[0]
		h1 := nalu[1]

		fuPayHdr0 := (h0 & 0x81) | (HEVC_RTP_FU_TYPE << 1)
		fuPayHdr1 := h1

		// FU Header is 1 byte: S (1 bit) | E (1 bit) | FuType (6 bits)
		const fuHeaderSize = 3 // 2 bytes FU payload header + 1 byte FU header
		maxFragmentSize := int(mtu) - fuHeaderSize
		if maxFragmentSize <= 0 {
			return
		}

		naluIndex := 2 // skip original 2-byte NAL header
		naluRemaining := len(nalu) - naluIndex

		for naluRemaining > 0 {
			currentSize := maxFragmentSize
			if naluRemaining < currentSize {
				currentSize = naluRemaining
			}

			out := make([]byte, fuHeaderSize+currentSize)
			out[0] = fuPayHdr0
			out[1] = fuPayHdr1

			var fuHdr uint8 = nalType
			if naluIndex == 2 {
				fuHdr |= 0x80 // S = 1 (Start of fragmented NAL)
			}
			if naluRemaining == currentSize {
				fuHdr |= 0x40 // E = 1 (End of fragmented NAL)
			}
			out[2] = fuHdr

			copy(out[3:], nalu[naluIndex:naluIndex+currentSize])
			payloads = append(payloads, out)

			naluIndex += currentSize
			naluRemaining -= currentSize
		}
	})

	return payloads
}

// SampleWriterTrack is the common interface for WebRTC video tracks supporting WriteSample.
type SampleWriterTrack interface {
	webrtc.TrackLocal
	WriteSample(sample media.Sample) error
}

// H265TrackWriter wraps a TrackLocalStaticRTP to packetize H.265 samples via H265Payloader.
type H265TrackWriter struct {
	*webrtc.TrackLocalStaticRTP
	payloader  *H265Payloader
	packetizer rtp.Packetizer
	sequencer  rtp.Sequencer
	clockRate  uint32
	mu         sync.Mutex
}

// NewH265TrackWriter creates an H.265 video track conforming to SampleWriterTrack.
func NewH265TrackWriter(id, streamID string) (*H265TrackWriter, error) {
	capability := webrtc.RTPCodecCapability{
		MimeType:  webrtc.MimeTypeH265,
		ClockRate: 90000,
		RTCPFeedback: []webrtc.RTCPFeedback{
			{Type: "nack", Parameter: ""},
			{Type: "nack", Parameter: "pli"},
			{Type: "ccm", Parameter: "fir"},
			{Type: "goog-remb", Parameter: ""},
			{Type: webrtc.TypeRTCPFBTransportCC, Parameter: ""},
		},
	}

	rtpTrack, err := webrtc.NewTrackLocalStaticRTP(capability, id, streamID)
	if err != nil {
		return nil, fmt.Errorf("NewTrackLocalStaticRTP failed: %w", err)
	}

	return &H265TrackWriter{
		TrackLocalStaticRTP: rtpTrack,
		payloader:           &H265Payloader{},
		clockRate:           90000,
	}, nil
}

// Bind delegates binding to TrackLocalStaticRTP and initializes the RFC 7798 packetizer.
func (w *H265TrackWriter) Bind(t webrtc.TrackLocalContext) (webrtc.RTPCodecParameters, error) {
	codec, err := w.TrackLocalStaticRTP.Bind(t)
	if err != nil {
		return codec, err
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	if w.packetizer == nil {
		w.sequencer = rtp.NewRandomSequencer()
		w.packetizer = rtp.NewPacketizer(
			1200, // Safe MTU for WebRTC video RTP
			uint8(codec.PayloadType),
			uint32(t.SSRC()),
			w.payloader,
			w.sequencer,
			codec.ClockRate,
		)
		w.clockRate = codec.ClockRate
	}

	return codec, nil
}

// WriteSample packetizes an H.265 Annex B sample and transmits it over RTP.
func (w *H265TrackWriter) WriteSample(sample media.Sample) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.packetizer == nil {
		return nil // Not bound yet; wait for peer connection negotiation
	}

	samples := uint32(sample.Duration.Seconds() * float64(w.clockRate))
	if samples == 0 && sample.Duration > 0 {
		samples = uint32(sample.Duration.Nanoseconds() * int64(w.clockRate) / int64(time.Second))
	}

	packets := w.packetizer.Packetize(sample.Data, samples)
	for _, p := range packets {
		if err := w.TrackLocalStaticRTP.WriteRTP(p); err != nil {
			return err
		}
	}

	return nil
}
