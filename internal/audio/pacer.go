package audio

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"
)

const (
	DefaultPacerRingCap = 256
	maxCatchupBurst     = 3
)

var (
	ErrPacerClosed = errors.New("audio: pacer stopped")
	ErrFrameTooBig = errors.New("audio: frame exceeds 640-byte pool buffer")
)

var (
	pool160 = sync.Pool{
		New: func() any { return new([FrameSamples20ms]int16) },
	}
	pool320 = sync.Pool{
		New: func() any { return new([FrameSamples16k20ms]int16) },
	}
	pool640 = sync.Pool{
		New: func() any { return new([640]byte) },
	}
)

// AcquireFrame160 borrows a zeroed 20ms 8kHz PCM buffer from the shared sync.Pool.
func AcquireFrame160() *[FrameSamples20ms]int16 {
	buf := pool160.Get().(*[FrameSamples20ms]int16)
	clear(buf[:])
	return buf
}

// ReleaseFrame160 returns a 20ms 8kHz PCM buffer to the shared sync.Pool.
func ReleaseFrame160(buf *[FrameSamples20ms]int16) {
	if buf != nil {
		pool160.Put(buf)
	}
}

// AcquireFrame320 borrows a zeroed 20ms 16kHz PCM buffer from the shared sync.Pool.
func AcquireFrame320() *[FrameSamples16k20ms]int16 {
	buf := pool320.Get().(*[FrameSamples16k20ms]int16)
	clear(buf[:])
	return buf
}

// ReleaseFrame320 returns a 20ms 16kHz PCM buffer to the shared sync.Pool.
func ReleaseFrame320(buf *[FrameSamples16k20ms]int16) {
	if buf != nil {
		pool320.Put(buf)
	}
}

// AcquireFrame640 borrows a zeroed 640-byte frame buffer from the shared sync.Pool.
func AcquireFrame640() *[640]byte {
	buf := pool640.Get().(*[640]byte)
	clear(buf[:])
	return buf
}

// ReleaseFrame640 returns a 640-byte frame buffer to the shared sync.Pool.
func ReleaseFrame640(buf *[640]byte) {
	if buf != nil {
		pool640.Put(buf)
	}
}

type queuedFrame struct {
	buf *[640]byte
	n   int
}

// PacerConfig configures the 20ms monotonic-clock outbound media pacer.
type PacerConfig struct {
	RingCapacity       int
	Interval           time.Duration
	EmitSilenceOnEmpty bool
	SilenceByte        byte
	SilenceLen         int
	OnReset            func(epoch uint64)
}

// Pacer schedules 20ms audio frames using time.NewTicker and monotonic drift compensation,
// backed by a fixed ring buffer and sync.Pool frame buffers with <=15ms atomic ResetHard().
type Pacer struct {
	cfg     PacerConfig
	ring    []queuedFrame
	head    int
	tail    int
	count   int
	mu      sync.Mutex
	epoch   atomic.Uint64
	dropped atomic.Uint64
	emitted atomic.Uint64
	closed  atomic.Bool
}

// NewPacer constructs a 20ms Pacer with fixed ring capacity.
func NewPacer(cfg PacerConfig) *Pacer {
	if cfg.RingCapacity <= 0 {
		cfg.RingCapacity = DefaultPacerRingCap
	}
	if cfg.Interval <= 0 {
		cfg.Interval = FrameDurationMS * time.Millisecond
	}
	if cfg.SilenceLen <= 0 || cfg.SilenceLen > 640 {
		cfg.SilenceLen = FrameSamples20ms
	}
	return &Pacer{
		cfg:  cfg,
		ring: make([]queuedFrame, cfg.RingCapacity),
	}
}

// Enqueue copies frame into a pooled [640]byte buffer and pushes it onto the outbound ring.
// If the ring is full, the oldest frame is evicted back to sync.Pool to bound latency.
func (p *Pacer) Enqueue(frame []byte) error {
	if p.closed.Load() {
		return ErrPacerClosed
	}
	if len(frame) == 0 || len(frame) > 640 {
		return ErrFrameTooBig
	}
	buf := AcquireFrame640()
	copy(buf[:len(frame)], frame)

	p.mu.Lock()
	if p.count == len(p.ring) {
		evicted := p.ring[p.head]
		p.ring[p.head] = queuedFrame{}
		p.head = (p.head + 1) % len(p.ring)
		p.count--
		if evicted.buf != nil {
			ReleaseFrame640(evicted.buf)
		}
		p.dropped.Add(1)
	}
	p.ring[p.tail] = queuedFrame{buf: buf, n: len(frame)}
	p.tail = (p.tail + 1) % len(p.ring)
	p.count++
	p.mu.Unlock()
	return nil
}

// Queued returns the current number of frames buffered in the ring.
func (p *Pacer) Queued() int {
	p.mu.Lock()
	n := p.count
	p.mu.Unlock()
	return n
}

// Epoch returns the monotonic flush generation counter incremented on ResetHard().
func (p *Pacer) Epoch() uint64 {
	return p.epoch.Load()
}

// Dropped returns the number of frames evicted due to ring overflow.
func (p *Pacer) Dropped() uint64 {
	return p.dropped.Load()
}

// Emitted returns the total number of frames emitted by Run.
func (p *Pacer) Emitted() uint64 {
	return p.emitted.Load()
}

// ResetHard atomically advances the flush epoch and drains all queued frames back to sync.Pool.
func (p *Pacer) ResetHard() int {
	epoch := p.epoch.Add(1)

	p.mu.Lock()
	drained := p.count
	for p.count > 0 {
		item := p.ring[p.head]
		p.ring[p.head] = queuedFrame{}
		p.head = (p.head + 1) % len(p.ring)
		p.count--
		if item.buf != nil {
			ReleaseFrame640(item.buf)
		}
	}
	p.head = 0
	p.tail = 0
	p.mu.Unlock()

	if p.cfg.OnReset != nil {
		p.cfg.OnReset(epoch)
	}
	return drained
}

func (p *Pacer) popFrame() (queuedFrame, bool) {
	p.mu.Lock()
	if p.count == 0 {
		p.mu.Unlock()
		return queuedFrame{}, false
	}
	item := p.ring[p.head]
	p.ring[p.head] = queuedFrame{}
	p.head = (p.head + 1) % len(p.ring)
	p.count--
	p.mu.Unlock()
	return item, true
}

// Run drives the 20ms ticker loop with monotonic drift compensation until ctx is cancelled.
func (p *Pacer) Run(ctx context.Context, emit func(frame []byte, seq uint64, epoch uint64) error) error {
	if emit == nil {
		return errors.New("audio: emit callback required")
	}
	ticker := time.NewTicker(p.cfg.Interval)
	defer ticker.Stop()

	var silenceBuf [640]byte
	if p.cfg.SilenceByte != 0 {
		for i := 0; i < p.cfg.SilenceLen; i++ {
			silenceBuf[i] = p.cfg.SilenceByte
		}
	}

	origin := time.Now()
	var tickIdx int64
	var seq uint64

	for {
		select {
		case <-ctx.Done():
			p.closed.Store(true)
			p.ResetHard()
			return ctx.Err()
		case now := <-ticker.C:
			tickIdx++
			expected := origin.Add(time.Duration(tickIdx) * p.cfg.Interval)
			behind := now.Sub(expected)
			due := 1
			if behind >= p.cfg.Interval {
				extra := int(behind / p.cfg.Interval)
				if extra > maxCatchupBurst-1 {
					skip := int64(extra - (maxCatchupBurst - 1))
					tickIdx += skip
					extra = maxCatchupBurst - 1
				}
				due += extra
				tickIdx += int64(extra)
			}

			for i := 0; i < due; i++ {
				epoch := p.epoch.Load()
				item, ok := p.popFrame()
				if ok {
					seq++
					err := emit(item.buf[:item.n], seq, epoch)
					ReleaseFrame640(item.buf)
					p.emitted.Add(1)
					if err != nil {
						return err
					}
				} else if p.cfg.EmitSilenceOnEmpty {
					seq++
					p.emitted.Add(1)
					if err := emit(silenceBuf[:p.cfg.SilenceLen], seq, epoch); err != nil {
						return err
					}
				}
			}
		}
	}
}
