package main

import (
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/interceptor"
	"github.com/pion/rtp"
)

type testMockRetainer struct {
	retained atomic.Int32
	released atomic.Int32
	sentTrue atomic.Int32
	sentBool atomic.Int32 // counts false releases
}

func (r *testMockRetainer) Retain() {
	r.retained.Add(1)
}

func (r *testMockRetainer) Release(sent bool) {
	r.released.Add(1)
	if sent {
		r.sentTrue.Add(1)
	} else {
		r.sentBool.Add(1)
	}
}

type testMockRTPWriter struct {
	mu      sync.Mutex
	seqs    []uint16
	packets int
}

func (w *testMockRTPWriter) Write(header *rtp.Header, payload []byte, _ interceptor.Attributes) (int, error) {
	w.mu.Lock()
	w.seqs = append(w.seqs, header.SequenceNumber)
	w.packets++
	w.mu.Unlock()
	return header.MarshalSize() + len(payload), nil
}

func (w *testMockRTPWriter) snapshot() []uint16 {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make([]uint16, len(w.seqs))
	copy(out, w.seqs)
	return out
}

func TestBoundedPacerDeliveryAndClose(t *testing.T) {
	p := NewBoundedPacer(10_000_000, nil)
	writer := &testMockRTPWriter{}
	const ssrc = uint32(0xCAFEBABE)
	p.AddStream(ssrc, writer)

	ret := &testMockRetainer{}
	payload := make([]byte, 1000)
	for i := uint16(1); i <= 10; i++ {
		hdr := &rtp.Header{Version: 2, SSRC: ssrc, SequenceNumber: i}
		attrs := interceptor.Attributes{"resend": ret}
		if _, err := p.Write(hdr, payload, attrs); err != nil {
			t.Fatalf("Write(%d) failed: %v", i, err)
		}
	}

	deadline := time.Now().Add(1 * time.Second)
	for time.Now().Before(deadline) {
		if len(writer.snapshot()) == 10 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	seqs := writer.snapshot()
	if len(seqs) != 10 {
		t.Fatalf("expected 10 paced packets, got %d", len(seqs))
	}
	for i, s := range seqs {
		if s != uint16(i+1) {
			t.Fatalf("out-of-order seq[%d] = %d, want %d", i, s, i+1)
		}
	}
	if ret.retained.Load() != 10 || ret.sentTrue.Load() != 10 {
		t.Fatalf("retainer mismatch: retained=%d sentTrue=%d", ret.retained.Load(), ret.sentTrue.Load())
	}

	if err := p.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	if _, err := p.Write(&rtp.Header{Version: 2, SSRC: ssrc, SequenceNumber: 11}, payload, nil); err != io.ErrClosedPipe {
		t.Fatalf("expected io.ErrClosedPipe after Close, got %v", err)
	}
}

func TestBoundedPacerEvictsOverflowAndStalePackets(t *testing.T) {
	// 1. Packet-cap eviction test (slow pacing tick + maxPackets=4)
	dropCh := make(chan struct{}, 8)
	pCap := newBoundedPacerWithLimits(1_500_000, 5*time.Second, 4, 200*time.Millisecond, func() {
		select {
		case dropCh <- struct{}{}:
		default:
		}
	})
	defer pCap.Close()

	ret := &testMockRetainer{}
	payload := make([]byte, 1000)
	for i := uint16(1); i <= 8; i++ {
		if _, err := pCap.Write(&rtp.Header{Version: 2, SSRC: 1, SequenceNumber: i}, payload, interceptor.Attributes{"r": ret}); err != nil {
			t.Fatalf("Write overflow failed: %v", err)
		}
	}
	if pCap.DroppedPackets() < 4 {
		t.Fatalf("expected >=4 dropped packets on maxPackets=4, got %d", pCap.DroppedPackets())
	}
	if ret.sentBool.Load() < 4 {
		t.Fatalf("expected evicted packets to call Release(false) >=4 times, got %d", ret.sentBool.Load())
	}
	select {
	case <-dropCh:
	case <-time.After(300 * time.Millisecond):
		t.Fatal("expected onDrop callback on packet-cap overflow")
	}

	// 2. Age eviction test (1.5 Mbps rate = 281 KB/s with 1.5x burst, enqueue big burst with maxAge=25ms)
	ageDropCh := make(chan struct{}, 8)
	pAge := newBoundedPacerWithLimits(1_500_000, 25*time.Millisecond, 512, 15*time.Millisecond, func() {
		select {
		case ageDropCh <- struct{}{}:
		default:
		}
	})
	defer pAge.Close()
	pAge.AddStream(2, &testMockRTPWriter{})

	// 40 packets * 1200B = 48 KB -> takes >150ms at 1.5*1.5Mbps, so tail exceeds maxAge=25ms
	bigPayload := make([]byte, 1200)
	for i := uint16(1); i <= 40; i++ {
		_, _ = pAge.Write(&rtp.Header{Version: 2, SSRC: 2, SequenceNumber: i}, bigPayload, nil)
	}

	select {
	case <-ageDropCh:
	case <-time.After(1 * time.Second):
		t.Fatalf("expected onDrop on maxAge eviction, dropped=%d", pAge.DroppedPackets())
	}
	if pAge.DroppedPackets() == 0 {
		t.Fatal("expected DroppedPackets > 0 after age eviction")
	}
}
