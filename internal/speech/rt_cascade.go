package speech

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"

	"vox/internal/audio"
	"vox/internal/kb"
	"vox/internal/llm"
)

const (
	cascadeSpeechRMSThreshDB = -42.0
	cascadeSilenceFlushCount = 12 // ~192ms @ 16ms frames triggers utterance finalization
)

// CascadeDriver runs the 100% air-gapped local ASR + LLM + CosyVoice3 cascade behind LiveDriver.
// Primary driver for EDITION=onprem and StrictCascade; Tier-4 fallback for EDITION=cloud.
type CascadeDriver struct {
	kbRetriever *kb.HybridRetriever
}

func NewCascadeDriver() *CascadeDriver { return &CascadeDriver{} }

// WithHybridKB attaches a self-contained PG hybrid KB retriever (with optional WeKnora RRF)
// to inject relevant knowledge snippets before each Responder turn.
func (d *CascadeDriver) WithHybridKB(r *kb.HybridRetriever) *CascadeDriver {
	if d != nil {
		d.kbRetriever = r
	}
	return d
}

func (d *CascadeDriver) Kind() string { return DriverLocalCascade }

func (d *CascadeDriver) Dial(_ context.Context, cfg LiveConfig) (LiveSession, error) {
	s := &cascadeSession{
		cfg:         cfg,
		kbRetriever: d.kbRetriever,
		down24:      audio.NewDownResampler24to8(),
		events:      make(chan LiveEvent, 128),
		quit:        make(chan struct{}),
	}
	s.emit(LiveEvent{Kind: LiveEventState, State: "live"})
	return s, nil
}

type cascadeSession struct {
	cfg           LiveConfig
	kbRetriever   *kb.HybridRetriever
	down24        *audio.DownResampler24to8
	downMu        sync.Mutex
	events        chan LiveEvent
	emitMu        sync.RWMutex
	quit          chan struct{}
	mu            sync.Mutex
	history       []MemoryTurn
	asrStream     *ASRStream
	asrCancel     context.CancelFunc
	turnCancel    context.CancelFunc
	inSpeech      bool
	silenceFrames int
	turnSeq       atomic.Uint64
	closeOnce     sync.Once
	closed        atomic.Bool
}

func (s *cascadeSession) Kind() string { return DriverLocalCascade }

// SendPCM16k streams 16kHz PCM into AsrServeClient; when speech ends (silence hangover),
// it finalizes the ASR stream, invokes Responder (KB+LLM+ScrubText), and streams CosyVoice3 24k->8k.
func (s *cascadeSession) SendPCM16k(pcm16 []int16) error {
	if s.closed.Load() {
		return ErrSessionClosed
	}
	if s.cfg.ASR == nil || len(pcm16) == 0 {
		return nil
	}

	rmsDB := FrameRMSDB(pcm16)
	isVoiced := rmsDB >= cascadeSpeechRMSThreshDB

	s.mu.Lock()
	if isVoiced {
		s.inSpeech = true
		s.silenceFrames = 0
		if s.asrStream == nil {
			asrCtx, cancel := context.WithCancel(context.Background())
			st, err := s.cfg.ASR.OpenStream(asrCtx, string(s.cfg.SystemPrompt))
			if err != nil {
				cancel()
				s.mu.Unlock()
				s.emit(LiveEvent{Kind: LiveEventError, Err: err})
				return err
			}
			s.asrStream = st
			s.asrCancel = cancel
		}
		st := s.asrStream
		s.mu.Unlock()
		return st.SendPCM16k(pcm16)
	}

	// Silence frame
	if !s.inSpeech || s.asrStream == nil {
		s.mu.Unlock()
		return nil
	}
	st := s.asrStream
	s.silenceFrames++
	shouldFlush := s.silenceFrames >= cascadeSilenceFlushCount
	var cancelASR context.CancelFunc
	if shouldFlush {
		s.asrStream = nil
		cancelASR = s.asrCancel
		s.asrCancel = nil
		s.inSpeech = false
		s.silenceFrames = 0
	}
	s.mu.Unlock()

	if err := st.SendPCM16k(pcm16); err != nil {
		if cancelASR != nil {
			cancelASR()
		}
		return err
	}
	if shouldFlush {
		go s.finalizeASRAndRespond(st, cancelASR)
	}
	return nil
}

func (s *cascadeSession) finalizeASRAndRespond(st *ASRStream, cancelASR context.CancelFunc) {
	defer func() {
		_ = st.Close()
		if cancelASR != nil {
			cancelASR()
		}
	}()
	if err := st.End(); err != nil {
		return
	}

	var fullText strings.Builder
	for {
		ev, err := st.Recv()
		if err != nil {
			break
		}
		if ev.Delta != "" {
			fullText.WriteString(ev.Delta)
			s.emit(LiveEvent{
				Kind:    LiveEventTranscript,
				Text:    ev.Delta,
				Channel: 1,
				Final:   false,
			})
		}
		if ev.Done {
			if ev.Text != "" {
				fullText.Reset()
				fullText.WriteString(ev.Text)
			}
			break
		}
	}

	finalCustomer := strings.TrimSpace(fullText.String())
	if finalCustomer == "" || s.closed.Load() {
		return
	}
	s.emit(LiveEvent{
		Kind:    LiveEventTranscript,
		Text:    finalCustomer,
		Channel: 1,
		Final:   true,
	})

	if s.cfg.Responder == nil {
		if s.kbRetriever != nil && strings.TrimSpace(s.cfg.TenantID) != "" {
			if kbRes, kErr := s.kbRetriever.Search(context.Background(), kb.HybridSearchRequest{
				TenantID: s.cfg.TenantID,
				Query:    finalCustomer,
				Limit:    2,
			}); kErr == nil && len(kbRes.Hits) > 0 {
				if snippet := llm.ScrubText(strings.TrimSpace(kbRes.Hits[0].Content)); snippet != "" {
					turnCtx, turnCancel := context.WithCancel(context.Background())
					s.mu.Lock()
					if s.turnCancel != nil {
						s.turnCancel()
					}
					s.turnCancel = turnCancel
					s.mu.Unlock()
					defer turnCancel()
					s.synthesizeAndEmit(turnCtx, snippet)
				}
			}
		}
		return
	}
	turnCtx, turnCancel := context.WithCancel(context.Background())
	s.mu.Lock()
	if s.turnCancel != nil {
		s.turnCancel()
	}
	s.turnCancel = turnCancel
	s.mu.Unlock()
	defer turnCancel()

	promptInput := finalCustomer
	if s.kbRetriever != nil && strings.TrimSpace(s.cfg.TenantID) != "" {
		if kbRes, kErr := s.kbRetriever.Search(turnCtx, kb.HybridSearchRequest{
			TenantID: s.cfg.TenantID,
			Query:    finalCustomer,
			Limit:    3,
		}); kErr == nil && len(kbRes.Hits) > 0 {
			if ctxText := kb.FormatSnippets(kbRes.Hits, 900); ctxText != "" {
				promptInput = "[知识库参考]\n" + ctxText + "\n\n[客户原话]\n" + finalCustomer
			}
		}
	}

	reply, err := s.cfg.Responder(turnCtx, promptInput)
	if err != nil || turnCtx.Err() != nil {
		return
	}
	cleanReply := llm.ScrubText(strings.TrimSpace(reply))
	if cleanReply == "" {
		return
	}
	s.synthesizeAndEmit(turnCtx, cleanReply)
}

func (s *cascadeSession) synthesizeAndEmit(ctx context.Context, text string) {
	turnID := fmt.Sprintf("cas_%d", s.turnSeq.Add(1))
	s.emit(LiveEvent{
		Kind:    LiveEventTranscript,
		Text:    text,
		Channel: 0,
		RunID:   turnID,
		TurnID:  turnID,
		Final:   true,
	})
	if s.cfg.TTS == nil {
		return
	}
	downBuf := audio.AcquireFrame160()
	defer audio.ReleaseFrame160(downBuf)
	var chunkSeq int
	_, _ = s.cfg.TTS.SynthesizeStream(ctx, TTSRequest{
		Text:      text,
		SpeakerID: s.cfg.VoiceID,
		Mode:      "sft",
	}, func(pcm24k []int16) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		s.downMu.Lock()
		if ctx.Err() != nil {
			s.downMu.Unlock()
			return ctx.Err()
		}
		n, err := s.down24.Process(downBuf[:], pcm24k)
		s.downMu.Unlock()
		if err != nil {
			return err
		}
		chunkSeq++
		frame := make([]int16, n)
		copy(frame, downBuf[:n])
		s.emit(LiveEvent{
			Kind:    LiveEventAudio,
			PCM8k:   frame,
			RunID:   turnID,
			TurnID:  turnID,
			ChunkID: fmt.Sprintf("%s_%d", turnID, chunkSeq),
		})
		return nil
	})
}

func (s *cascadeSession) SendPlaybackReceipt(r PlaybackReceipt) error {
	if r.Stopped {
		return s.CancelResponse(r.RunID, r.TurnID, r.PlayedAudioMS)
	}
	return nil
}

func (s *cascadeSession) CancelResponse(_ string, _ string, _ int64) error {
	s.mu.Lock()
	tCan := s.turnCancel
	s.turnCancel = nil
	aCan := s.asrCancel
	s.asrCancel = nil
	st := s.asrStream
	s.asrStream = nil
	s.inSpeech = false
	s.silenceFrames = 0
	s.mu.Unlock()
	if tCan != nil {
		tCan()
	}
	if aCan != nil {
		aCan()
	}
	if st != nil {
		_ = st.Close()
	}
	s.downMu.Lock()
	s.down24.Reset()
	s.downMu.Unlock()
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
	clean := llm.ScrubText(strings.TrimSpace(text))
	if clean == "" {
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.mu.Lock()
	if s.turnCancel != nil {
		s.turnCancel()
	}
	s.turnCancel = cancel
	s.mu.Unlock()

	go func() {
		defer cancel()
		s.synthesizeAndEmit(ctx, clean)
	}()
	return nil
}

func (s *cascadeSession) Events() <-chan LiveEvent { return s.events }

func (s *cascadeSession) Close() error {
	s.closeOnce.Do(func() {
		s.closed.Store(true)
		close(s.quit)
		_ = s.CancelResponse("", "", 0)
		s.emitMu.Lock()
		close(s.events)
		s.emitMu.Unlock()
	})
	return nil
}

func (s *cascadeSession) emit(ev LiveEvent) {
	s.emitMu.RLock()
	defer s.emitMu.RUnlock()
	if s.closed.Load() {
		return
	}
	select {
	case s.events <- ev:
	case <-s.quit:
	}
}
