package main

import (
	"errors"
	"io"
	"maps"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/interceptor"
	"github.com/pion/interceptor/pkg/gcc"
	"github.com/pion/rtp"
)

var _ gcc.Pacer = (*BoundedPacer)(nil)

const (
	boundedPacerTick             = 5 * time.Millisecond
	boundedPacerBurstFactor      = 1.5
	boundedPacerMinBitrate       = 1_500_000
	boundedPacerMaxQueueAge      = 150 * time.Millisecond
	boundedPacerMaxQueuePackets  = 512
	boundedPacerMaxBudgetWindow  = 25 * time.Millisecond
	boundedPacerDropNotifyPeriod = 1 * time.Second
)

// pacerRetainer matches Pion's internal rtpbuffer.Resend lifecycle without importing internal packages.
type pacerRetainer interface {
	Retain()
	Release(sent bool)
}

type boundedPacerItem struct {
	enqueuedAt time.Time
	header     *rtp.Header
	payload    *[]byte
	attributes interceptor.Attributes
	retainer   pacerRetainer
}

// BoundedPacer implements gcc.Pacer with sub-millisecond fractional byte accounting
// and bounded queue age/length eviction so WAN congestion cannot build multi-second lag.
type BoundedPacer struct {
	maxAge     time.Duration
	maxPackets int
	tick       time.Duration
	onDrop     func()

	mu             sync.Mutex
	targetBitrate  int
	ssrcToWriter   map[uint32]interceptor.RTPWriter
	queue          []*boundedPacerItem
	head           int
	closed         bool
	lastDropNotify time.Time

	pool           sync.Pool
	done           chan struct{}
	closeOnce      sync.Once
	droppedPackets atomic.Int64
}

// NewBoundedPacer constructs a BoundedPacer configured for low-latency WAN streaming.
func NewBoundedPacer(initialBitrate int, onDrop func()) *BoundedPacer {
	return newBoundedPacerWithLimits(
		initialBitrate,
		boundedPacerMaxQueueAge,
		boundedPacerMaxQueuePackets,
		boundedPacerTick,
		onDrop,
	)
}

func newBoundedPacerWithLimits(
	initialBitrate int,
	maxAge time.Duration,
	maxPackets int,
	tick time.Duration,
	onDrop func(),
) *BoundedPacer {
	if initialBitrate < boundedPacerMinBitrate {
		initialBitrate = boundedPacerMinBitrate
	}
	if maxAge <= 0 {
		maxAge = boundedPacerMaxQueueAge
	}
	if maxPackets <= 0 {
		maxPackets = boundedPacerMaxQueuePackets
	}
	if tick <= 0 {
		tick = boundedPacerTick
	}

	p := &BoundedPacer{
		maxAge:        maxAge,
		maxPackets:    maxPackets,
		tick:          tick,
		onDrop:        onDrop,
		targetBitrate: int(boundedPacerBurstFactor * float64(initialBitrate)),
		ssrcToWriter:  make(map[uint32]interceptor.RTPWriter),
		done:          make(chan struct{}),
	}
	p.pool = sync.Pool{
		New: func() any {
			b := make([]byte, 0, 1500)
			return &b
		},
	}

	go p.run()
	return p
}

// AddStream registers an RTPWriter for a given SSRC.
func (p *BoundedPacer) AddStream(ssrc uint32, writer interceptor.RTPWriter) {
	p.mu.Lock()
	p.ssrcToWriter[ssrc] = writer
	p.mu.Unlock()
}

// SetTargetBitrate updates the pacing bitrate with the burst factor applied.
func (p *BoundedPacer) SetTargetBitrate(rate int) {
	if rate < boundedPacerMinBitrate {
		rate = boundedPacerMinBitrate
	}
	eff := int(boundedPacerBurstFactor * float64(rate))
	p.mu.Lock()
	p.targetBitrate = eff
	p.mu.Unlock()
}

func (p *BoundedPacer) queuedLenLocked() int {
	return len(p.queue) - p.head
}

func (p *BoundedPacer) popFrontLocked() *boundedPacerItem {
	if p.head >= len(p.queue) {
		return nil
	}
	it := p.queue[p.head]
	p.queue[p.head] = nil
	p.head++
	if p.head == len(p.queue) {
		p.queue = p.queue[:0]
		p.head = 0
	} else if p.head >= 64 && p.head*2 >= len(p.queue) {
		remaining := copy(p.queue, p.queue[p.head:])
		clear(p.queue[remaining:])
		p.queue = p.queue[:remaining]
		p.head = 0
	}
	return it
}

func (p *BoundedPacer) discardItem(it *boundedPacerItem) {
	if it == nil {
		return
	}
	if it.retainer != nil {
		it.retainer.Release(false)
	}
	if it.payload != nil {
		p.pool.Put(it.payload)
	}
}

func (p *BoundedPacer) shouldNotifyDropLocked(now time.Time) bool {
	if p.onDrop == nil {
		return false
	}
	if !p.lastDropNotify.IsZero() && now.Sub(p.lastDropNotify) < boundedPacerDropNotifyPeriod {
		return false
	}
	p.lastDropNotify = now
	return true
}

// Write enqueues a copy of the RTP packet for paced transmission, evicting stale head items if full.
func (p *BoundedPacer) Write(header *rtp.Header, payload []byte, attributes interceptor.Attributes) (int, error) {
	if header == nil {
		return 0, errors.New("bounded pacer: nil rtp header")
	}

	buf, ok := p.pool.Get().(*[]byte)
	if !ok || buf == nil {
		b := make([]byte, 0, 1500)
		buf = &b
	}
	*buf = append((*buf)[:0], payload...)
	hdr := header.Clone()
	attrs := maps.Clone(attributes)

	var retainer pacerRetainer
	for _, v := range attributes {
		if r, ok := v.(pacerRetainer); ok && r != nil {
			retainer = r
			break
		}
	}

	now := time.Now()
	var evicted []*boundedPacerItem
	notify := false

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		p.pool.Put(buf)
		return 0, io.ErrClosedPipe
	}
	if retainer != nil {
		retainer.Retain()
	}
	p.queue = append(p.queue, &boundedPacerItem{
		enqueuedAt: now,
		header:     &hdr,
		payload:    buf,
		attributes: attrs,
		retainer:   retainer,
	})

	for p.queuedLenLocked() > p.maxPackets {
		if it := p.popFrontLocked(); it != nil {
			evicted = append(evicted, it)
		}
	}
	if len(evicted) > 0 {
		p.droppedPackets.Add(int64(len(evicted)))
		notify = p.shouldNotifyDropLocked(now)
	}
	p.mu.Unlock()

	for _, it := range evicted {
		p.discardItem(it)
	}
	if notify && p.onDrop != nil {
		go p.onDrop()
	}

	return header.MarshalSize() + len(payload), nil
}

func (p *BoundedPacer) run() {
	ticker := time.NewTicker(p.tick)
	defer ticker.Stop()

	lastTick := time.Now()
	var budgetBytes float64

	for {
		select {
		case <-p.done:
			return
		case now := <-ticker.C:
			dt := now.Sub(lastTick).Seconds()
			if dt < 0 {
				dt = 0
			}
			lastTick = now

			var expired []*boundedPacerItem
			notify := false

			p.mu.Lock()
			if p.closed {
				p.mu.Unlock()
				return
			}
			rate := p.targetBitrate
			budgetBytes += dt * float64(rate) / 8.0
			maxBudget := boundedPacerMaxBudgetWindow.Seconds() * float64(rate) / 8.0
			if budgetBytes > maxBudget {
				budgetBytes = maxBudget
			}

			for p.queuedLenLocked() > 0 {
				front := p.queue[p.head]
				if front == nil || now.Sub(front.enqueuedAt) <= p.maxAge {
					break
				}
				expired = append(expired, p.popFrontLocked())
			}
			if len(expired) > 0 {
				p.droppedPackets.Add(int64(len(expired)))
				notify = p.shouldNotifyDropLocked(now)
			}

			for p.queuedLenLocked() > 0 && budgetBytes > 0 {
				next := p.popFrontLocked()
				if next == nil {
					break
				}
				writer := p.ssrcToWriter[next.header.SSRC]
				p.mu.Unlock()

				for _, it := range expired {
					p.discardItem(it)
				}
				expired = nil
				if notify && p.onDrop != nil {
					go p.onDrop()
					notify = false
				}

				var written int
				var err error
				if writer != nil {
					written, err = writer.Write(next.header, *next.payload, next.attributes)
				}
				if next.retainer != nil {
					next.retainer.Release(writer != nil && err == nil)
				}
				if written <= 0 {
					written = next.header.MarshalSize() + len(*next.payload)
				}
				if next.payload != nil {
					p.pool.Put(next.payload)
				}
				budgetBytes -= float64(written)

				p.mu.Lock()
				if p.closed {
					p.mu.Unlock()
					return
				}
			}
			p.mu.Unlock()

			for _, it := range expired {
				p.discardItem(it)
			}
			if notify && p.onDrop != nil {
				go p.onDrop()
			}
		}
	}
}

// DroppedPackets returns the total number of stale/overflow RTP packets evicted by the pacer.
func (p *BoundedPacer) DroppedPackets() int64 {
	return p.droppedPackets.Load()
}

// Close stops the pacer loop and releases all queued packets.
func (p *BoundedPacer) Close() error {
	p.closeOnce.Do(func() {
		close(p.done)
		p.mu.Lock()
		p.closed = true
		var remaining []*boundedPacerItem
		for p.queuedLenLocked() > 0 {
			if it := p.popFrontLocked(); it != nil {
				remaining = append(remaining, it)
			}
		}
		p.mu.Unlock()
		for _, it := range remaining {
			p.discardItem(it)
		}
	})
	return nil
}
