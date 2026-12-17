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
	ErrPacerClosed       = errors.New("audio: pacer stopped")
	ErrFrameTooBig       = errors.New("audio: frame exceeds 640-byte pool buffer")
	ErrPacerBackpressure = errors.New("audio: pacer high-watermark backpressure")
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
	buf     *[640]byte
	n       int
	runID   string
	turnID  string
	chunkID string
	durMS   int64
}

// PlaybackReceipt reports exact played_audio_ms progress or hard-stop truncation for a response turn.
type PlaybackReceipt struct {
	RunID         string `json:"run_id,omitempty"`
	TurnID        string `json:"turn_id,omitempty"`
	ChunkID       string `json:"chunk_id,omitempty"`
	PlayedAudioMS int64  `json:"played_audio_ms"`
	QueuedTurnMS  int64  `json:"queued_turn_ms,omitempty"`
	DrainedFrames int    `json:"drained_frames,omitempty"`
	Epoch         uint64 `json:"epoch"`
	Stopped       bool   `json:"stopped,omitempty"`
}

// PacerConfig configures the 20ms monotonic-clock outbound media pacer.
type PacerConfig struct {
	RingCapacity       int
	Interval           time.Duration
	TargetBufMS        int
	MaxPipeMS          int
	Backpressure       bool
	EmitSilenceOnEmpty bool
	SilenceByte        byte
	SilenceLen         int
	Ambient            *AmbientTrack
	OnReset            func(epoch uint64)
	OnChunkCompleted   func(receipt PlaybackReceipt)
}

// Pacer schedules 20ms audio frames using time.NewTicker and monotonic drift compensation,
// backed by a fixed ring buffer and sync.Pool frame buffers with <=15ms atomic ResetHardReceipt().
type Pacer struct {
	cfg           PacerConfig
	ring          []queuedFrame
	head          int
	tail          int
	count         int
	maxPipeFrames int
	activeRunID   string
	activeTurnID  string
	lastChunkID   string
	playedMS      int64
	queuedTurnMS  int64
	mu            sync.Mutex
	epoch         atomic.Uint64
	dropped       atomic.Uint64
	emitted       atomic.Uint64
	closed        atomic.Bool
}

// NewPacer constructs a 20ms Pacer with fixed ring capacity and dual-watermark flow control.
func NewPacer(cfg PacerConfig) *Pacer {
	if cfg.RingCapacity <= 0 {
		cfg.RingCapacity = DefaultPacerRingCap
	}
	if cfg.Interval <= 0 {
		cfg.Interval = FrameDurationMS * time.Millisecond
	}
	if cfg.SilenceLen <= 0 || cfg.SilenceLen > 640 {
		if cfg.Ambient != nil {
			cfg.SilenceLen = FrameSamples20ms * 2
		} else {
			cfg.SilenceLen = FrameSamples20ms
		}
	}
	if cfg.TargetBufMS <= 0 {
		cfg.TargetBufMS = 60
	}
	maxPipeFrames := cfg.RingCapacity
	if cfg.MaxPipeMS > 0 {
		frameMS := int(cfg.Interval / time.Millisecond)
		if frameMS <= 0 {
			frameMS = FrameDurationMS
		}
		if f := cfg.MaxPipeMS / frameMS; f > 0 && f < maxPipeFrames {
			maxPipeFrames = f
		}
	}
	return &Pacer{
		cfg:           cfg,
		ring:          make([]queuedFrame, cfg.RingCapacity),
		maxPipeFrames: maxPipeFrames,
	}
}

// Enqueue copies frame into a pooled [640]byte buffer and pushes it onto the outbound ring.
// If the ring is full, the oldest frame is evicted back to sync.Pool to bound latency.
func (p *Pacer) Enqueue(frame []byte) error {
	return p.EnqueueTagged(frame, "", "", "", int64(p.cfg.Interval/time.Millisecond))
}

// EnqueueTagged pushes a frame associated with (runID, turnID, chunkID) and its nominal duration in ms.
func (p *Pacer) EnqueueTagged(frame []byte, runID, turnID, chunkID string, durMS int64) error {
	if p.closed.Load() {
		return ErrPacerClosed
	}
	if len(frame) == 0 || len(frame) > 640 {
		return ErrFrameTooBig
	}
	if durMS <= 0 {
		durMS = int64(p.cfg.Interval / time.Millisecond)
		if durMS <= 0 {
			durMS = FrameDurationMS
		}
	}
	buf := AcquireFrame640()
	copy(buf[:len(frame)], frame)

	p.mu.Lock()
	limit := len(p.ring)
	if p.maxPipeFrames > 0 && p.maxPipeFrames < limit {
		limit = p.maxPipeFrames
	}
	if p.cfg.Backpressure && p.count >= limit {
		p.mu.Unlock()
		ReleaseFrame640(buf)
		return ErrPacerBackpressure
	}
	for p.count >= limit {
		evicted := p.ring[p.head]
		p.ring[p.head] = queuedFrame{}
		p.head = (p.head + 1) % len(p.ring)
		p.count--
		if evicted.buf != nil {
			ReleaseFrame640(evicted.buf)
		}
		p.dropped.Add(1)
	}
	if (runID != "" && runID != p.activeRunID) || (turnID != "" && turnID != p.activeTurnID) {
		if p.count == 0 {
			p.queuedTurnMS = 0
		}
	}
	p.queuedTurnMS += durMS
	p.ring[p.tail] = queuedFrame{
		buf:     buf,
		n:       len(frame),
		runID:   runID,
		turnID:  turnID,
		chunkID: chunkID,
		durMS:   durMS,
	}
	p.tail = (p.tail + 1) % len(p.ring)
	p.count++
	p.mu.Unlock()
	return nil
}

// IsHighWatermark reports whether buffered outbound audio meets or exceeds TargetBufMS.
func (p *Pacer) IsHighWatermark() bool {
	return p.BufferedMS() >= int64(p.cfg.TargetBufMS)
}

// QueuedTurnMS returns the total milliseconds enqueued for the current turn.
func (p *Pacer) QueuedTurnMS() int64 {
	p.mu.Lock()
	ms := p.queuedTurnMS
	p.mu.Unlock()
	return ms
}

// PlayedAudioMS returns the monotonic played_audio_ms accumulated for the current response turn.
func (p *Pacer) PlayedAudioMS() int64 {
	p.mu.Lock()
	ms := p.playedMS
	p.mu.Unlock()
	return ms
}

// BufferedMS returns the currently queued outbound audio duration in milliseconds.
func (p *Pacer) BufferedMS() int64 {
	p.mu.Lock()
	c := p.count
	p.mu.Unlock()
	frameMS := int64(p.cfg.Interval / time.Millisecond)
	if frameMS <= 0 {
		frameMS = FrameDurationMS
	}
	return int64(c) * frameMS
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
	return p.ResetHardReceipt().DrainedFrames
}

// ResetHardReceipt drains all queued frames in <=15ms and returns the exact played_audio_ms
// receipt for upstream playback.stopped / conversation.item.truncate synchronization.
func (p *Pacer) ResetHardReceipt() PlaybackReceipt {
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
	rec := PlaybackReceipt{
		RunID:         p.activeRunID,
		TurnID:        p.activeTurnID,
		ChunkID:       p.lastChunkID,
		PlayedAudioMS: p.playedMS,
		QueuedTurnMS:  p.queuedTurnMS,
		DrainedFrames: drained,
		Epoch:         epoch,
		Stopped:       true,
	}
	p.activeRunID = ""
	p.activeTurnID = ""
	p.lastChunkID = ""
	p.playedMS = 0
	p.queuedTurnMS = 0
	p.mu.Unlock()

	if p.cfg.OnReset != nil {
		p.cfg.OnReset(epoch)
	}
	return rec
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
					outFrame := item.buf[:item.n]
					if p.cfg.Ambient != nil {
						outFrame = p.cfg.Ambient.MixFrame(outFrame)
					}
					err := emit(outFrame, seq, epoch)
					ReleaseFrame640(item.buf)
					p.emitted.Add(1)
					var receipt *PlaybackReceipt
					p.mu.Lock()
					if (item.runID != "" && item.runID != p.activeRunID) || (item.turnID != "" && item.turnID != p.activeTurnID) {
						p.activeRunID = item.runID
						p.activeTurnID = item.turnID
						p.playedMS = 0
					}
					p.playedMS += item.durMS
					if item.chunkID != "" {
						p.lastChunkID = item.chunkID
					}
					if p.cfg.OnChunkCompleted != nil && item.chunkID != "" {
						r := PlaybackReceipt{
							RunID:         p.activeRunID,
							TurnID:        p.activeTurnID,
							ChunkID:       item.chunkID,
							PlayedAudioMS: p.playedMS,
							Epoch:         epoch,
						}
						receipt = &r
					}
					p.mu.Unlock()
					if receipt != nil {
						p.cfg.OnChunkCompleted(*receipt)
					}
					if err != nil {
						return err
					}
				} else if p.cfg.EmitSilenceOnEmpty {
					seq++
					p.emitted.Add(1)
					emptyFrame := silenceBuf[:p.cfg.SilenceLen]
					if p.cfg.Ambient != nil {
						emptyFrame = p.cfg.Ambient.NextFrameBytes(p.cfg.SilenceLen)
					}
					if err := emit(emptyFrame, seq, epoch); err != nil {
						return err
					}
				}
			}
		}
	}
}
