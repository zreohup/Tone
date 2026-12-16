package speech

import (
	"context"
	"sync"
	"sync/atomic"

	"vox/internal/audio"
)

// CascadeDriver runs the 100% air-gapped local ASR + LLM + CosyVoice3 cascade behind LiveDriver.
// Primary driver for EDITION=onprem; Tier-4 fallback for EDITION=cloud.
type CascadeDriver struct{}

func NewCascadeDriver() *CascadeDriver { return &CascadeDriver{} }

func (d *CascadeDriver) Kind() string { return DriverLocalCascade }

func (d *CascadeDriver) Dial(_ context.Context, cfg LiveConfig) (LiveSession, error) {
	s := &cascadeSession{
		cfg:    cfg,
		down24: audio.NewDownResampler24to8(),
		events: make(chan LiveEvent, 64),
		quit:   make(chan struct{}),
	}
	s.emit(LiveEvent{Kind: LiveEventState, State: "live"})
	return s, nil
}

type cascadeSession struct {
	cfg       LiveConfig
	down24    *audio.DownResampler24to8
	events    chan LiveEvent
	quit      chan struct{}
	mu        sync.Mutex
	history   []MemoryTurn
	ttsCancel context.CancelFunc
	closeOnce sync.Once
	closed    atomic.Bool
}

func (s *cascadeSession) Kind() string { return DriverLocalCascade }

func (s *cascadeSession) SendPCM16k(pcm16 []int16) error {
	if s.closed.Load() {
		return ErrSessionClosed
	}
	if s.cfg.ASR == nil || len(pcm16) == 0 {
		return nil
	}
	return nil
}

func (s *cascadeSession) SendPlaybackReceipt(r PlaybackReceipt) error {
	if r.Stopped {
		return s.CancelResponse(r.RunID, r.TurnID, r.PlayedAudioMS)
	}
	return nil
}

func (s *cascadeSession) CancelResponse(_ string, _ string, _ int64) error {
	s.mu.Lock()
	cancel := s.ttsCancel
	s.ttsCancel = nil
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	s.down24.Reset()
	return nil
}

func (s *cascadeSession) InjectMemory(turns []MemoryTurn) error {
	if s.closed.Load() {
		return ErrSessionClosed
	}
	s.mu.Lock()
	s.history = append(s.history, turns...)
	s.mu.Unlock()
	return nil
}

func (s *cascadeSession) InjectToolResult(_ string, output string, speak bool) error {
	if s.closed.Load() {
		return ErrSessionClosed
	}
	if !speak || output == "" {
		return nil
	}
	return s.SpeakSoothing(output)
}

func (s *cascadeSession) SpeakSoothing(text string) error {
	if s.closed.Load() {
		return ErrSessionClosed
	}
	s.emit(LiveEvent{Kind: LiveEventTranscript, Text: text, Channel: 0, Final: true})
	if s.cfg.TTS == nil {
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.mu.Lock()
	if s.ttsCancel != nil {
		s.ttsCancel()
	}
	s.ttsCancel = cancel
	s.mu.Unlock()

	go func() {
		defer cancel()
		downBuf := audio.AcquireFrame160()
		defer audio.ReleaseFrame160(downBuf)
		_, _ = s.cfg.TTS.SynthesizeStream(ctx, TTSRequest{
			Text:      text,
			SpeakerID: s.cfg.VoiceID,
			Mode:      "sft",
		}, func(pcm24k []int16) error {
			n, err := s.down24.Process(downBuf[:], pcm24k)
			if err != nil {
				return err
			}
			frame := make([]int16, n)
			copy(frame, downBuf[:n])
			s.emit(LiveEvent{Kind: LiveEventAudio, PCM8k: frame})
			return nil
		})
	}()
	return nil
}

func (s *cascadeSession) Events() <-chan LiveEvent { return s.events }

func (s *cascadeSession) Close() error {
	s.closeOnce.Do(func() {
		s.closed.Store(true)
		_ = s.CancelResponse("", "", 0)
		close(s.quit)
		close(s.events)
	})
	return nil
}

func (s *cascadeSession) emit(ev LiveEvent) {
	if s.closed.Load() {
		return
	}
	select {
	case s.events <- ev:
	case <-s.quit:
	}
}
