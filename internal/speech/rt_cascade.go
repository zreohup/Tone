package speech

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"vox/internal/audio"
	"vox/internal/kb"
	"vox/internal/llm"
)

type ttsClientsCtxKey struct{}

// WithTTSClients attaches per-call resolved TTS clients to ctx for CascadeDriver.Dial.
func WithTTSClients(ctx context.Context, clients ResolvedTTSClients) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, ttsClientsCtxKey{}, clients)
}

// TTSClientsFromContext retrieves per-call resolved TTS clients attached via WithTTSClients.
func TTSClientsFromContext(ctx context.Context) (ResolvedTTSClients, bool) {
	if ctx == nil {
		return ResolvedTTSClients{}, false
	}
	clients, ok := ctx.Value(ttsClientsCtxKey{}).(ResolvedTTSClients)
	return clients, ok
}

type memoryTurnsCtxKey struct{}

// WithMemoryTurns attaches a defensive copy of conversation memory turns to ctx for CascadeDriver responders.
func WithMemoryTurns(ctx context.Context, turns []MemoryTurn) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if len(turns) == 0 {
		return context.WithValue(ctx, memoryTurnsCtxKey{}, []MemoryTurn(nil))
	}
	cp := make([]MemoryTurn, len(turns))
	copy(cp, turns)
	return context.WithValue(ctx, memoryTurnsCtxKey{}, cp)
}

// MemoryTurnsFromContext retrieves a defensive copy of conversation memory turns attached via WithMemoryTurns.
func MemoryTurnsFromContext(ctx context.Context) []MemoryTurn {
	if ctx == nil {
		return nil
	}
	turns, ok := ctx.Value(memoryTurnsCtxKey{}).([]MemoryTurn)
	if !ok || len(turns) == 0 {
		return nil
	}
	cp := make([]MemoryTurn, len(turns))
	copy(cp, turns)
	return cp
}

const (
	cascadeSpeechRMSThreshDB   = -42.0
	cascadeSilenceFlushCount   = 12 // ~192ms @ 16ms frames triggers utterance finalization
	cascadeMaxHistoryTurns     = 24
	cascadeMaxSystemDirectives = 6
)

// CascadeDriver runs the 100% air-gapped local ASR + LLM + multi-engine local TTS cascade behind LiveDriver.
// Primary driver for EDITION=onprem and StrictCascade; Tier-4 fallback for EDITION=cloud.
type CascadeDriver struct {
	kbRetriever   *kb.HybridRetriever
	Qwen3         *Qwen3TTSClient
	MOSSLocal     *MOSSLocalClient
	VoxCPM        *VoxCPMClient
	Ming          *MingClient
	OpenAITTS     *OpenAISpeechClient
	VoiceResolver *VoiceResolver
	ResolvedVoice *ResolvedCallVoice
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

// WithQwen3TTS attaches an optional local Qwen3-TTS client for local_qwen3 synthesis.
func (d *CascadeDriver) WithQwen3TTS(c *Qwen3TTSClient) *CascadeDriver {
	if d != nil {
		d.Qwen3 = c
	}
	return d
}

// WithMOSSLocalTTS attaches an optional local OpenMOSS TTS client for local_moss synthesis.
func (d *CascadeDriver) WithMOSSLocalTTS(c *MOSSLocalClient) *CascadeDriver {
	if d != nil {
		d.MOSSLocal = c
	}
	return d
}

// WithVoxCPM attaches an optional local OpenBMB/VoxCPM2 client for local_voxcpm synthesis.
func (d *CascadeDriver) WithVoxCPM(c *VoxCPMClient) *CascadeDriver {
	if d != nil {
		d.VoxCPM = c
	}
	return d
}

// WithMing attaches an optional local Ming-3.0-tts client for local_ming synthesis.
func (d *CascadeDriver) WithMing(c *MingClient) *CascadeDriver {
	if d != nil {
		d.Ming = c
	}
	return d
}

// WithOpenAITTS attaches an optional standard OpenAI-compatible TTS client for openai_tts synthesis.
func (d *CascadeDriver) WithOpenAITTS(c *OpenAISpeechClient) *CascadeDriver {
	if d != nil {
		d.OpenAITTS = c
	}
	return d
}

// WithVoiceResolver attaches a VoiceResolver to resolve per-call voices at Dial time.
func (d *CascadeDriver) WithVoiceResolver(r *VoiceResolver) *CascadeDriver {
	if d != nil {
		d.VoiceResolver = r
	}
	return d
}

// WithResolvedVoice pins an already-resolved call voice for sessions dialed by this driver.
func (d *CascadeDriver) WithResolvedVoice(v *ResolvedCallVoice) *CascadeDriver {
	if d != nil {
		d.ResolvedVoice = v
	}
	return d
}

func (d *CascadeDriver) Kind() string { return DriverLocalCascade }

func (d *CascadeDriver) Dial(ctx context.Context, cfg LiveConfig) (LiveSession, error) {
	qwen3 := d.Qwen3
	mossLocal := d.MOSSLocal
	voxcpm := d.VoxCPM
	ming := d.Ming
	openaiTTS := d.OpenAITTS
	var minimaxCred *SpeechCred
	var edition string
	var httpClient *http.Client
	var secretOpener SpeechSecretOpener

	if ctxClients, ok := TTSClientsFromContext(ctx); ok {
		if ctxClients.Cosy != nil {
			cfg.TTS = ctxClients.Cosy
		}
		if ctxClients.Qwen3 != nil {
			qwen3 = ctxClients.Qwen3
		}
		if ctxClients.MOSS != nil {
			mossLocal = ctxClients.MOSS
		}
		if ctxClients.VoxCPM != nil {
			voxcpm = ctxClients.VoxCPM
		}
		if ctxClients.Ming != nil {
			ming = ctxClients.Ming
		}
		if ctxClients.OpenAITTS != nil {
			openaiTTS = ctxClients.OpenAITTS
		}
		if ctxClients.MiniMax != nil {
			cp := *ctxClients.MiniMax
			minimaxCred = &cp
		}
		edition = strings.ToLower(strings.TrimSpace(ctxClients.Edition))
		httpClient = ctxClients.HTTPClient
		secretOpener = ctxClients.SecretOpener
	}

	isOnPrem := strings.EqualFold(edition, "onprem") || strings.EqualFold(strings.TrimSpace(os.Getenv("VOX_NET_MODE")), "onprem")
	if isOnPrem {
		minimaxCred = nil
	}

	var resolved *ResolvedCallVoice
	if d.ResolvedVoice != nil {
		cp := *d.ResolvedVoice
		resolved = &cp
	} else if d.VoiceResolver != nil {
		rv := d.VoiceResolver.ResolveCallVoice(ctx, VoiceResolveInput{
			TenantID:      cfg.TenantID,
			RouteVoiceID:  cfg.VoiceID,
			TargetEngine:  DriverLocalCascade,
			CloudTTSReady: !isOnPrem && minimaxCred != nil,
			OnPrem:        isOnPrem,
		})
		resolved = &rv
	}
	s := &cascadeSession{
		cfg:           cfg,
		kbRetriever:   d.kbRetriever,
		qwen3:         qwen3,
		mossLocal:     mossLocal,
		voxcpm:        voxcpm,
		ming:          ming,
		openaiTTS:     openaiTTS,
		minimaxCred:   minimaxCred,
		edition:       edition,
		httpClient:    httpClient,
		secretOpener:  secretOpener,
		isOnPrem:      isOnPrem,
		resolvedVoice: resolved,
		down24:        audio.NewDownResampler24to8(),
		events:        make(chan LiveEvent, 128),
		quit:          make(chan struct{}),
	}
	s.emit(LiveEvent{Kind: LiveEventState, State: "live"})
	return s, nil
}

type cascadeSession struct {
	cfg           LiveConfig
	kbRetriever   *kb.HybridRetriever
	qwen3         *Qwen3TTSClient
	mossLocal     *MOSSLocalClient
	voxcpm        *VoxCPMClient
	ming          *MingClient
	openaiTTS     *OpenAISpeechClient
	minimaxCred   *SpeechCred
	edition       string
	httpClient    *http.Client
	secretOpener  SpeechSecretOpener
	isOnPrem      bool
	resolvedVoice *ResolvedCallVoice
	down24        *audio.DownResampler24to8
	downMu        sync.Mutex
	events        chan LiveEvent
	emitMu        sync.RWMutex
	quit          chan struct{}
	mu            sync.Mutex
	histMu        sync.Mutex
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
		s.appendHistory(MemoryTurn{Role: "user", Text: finalCustomer, At: time.Now().UTC()})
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
					s.appendHistory(MemoryTurn{Role: "assistant", Text: snippet, At: time.Now().UTC()})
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

	memSnap := s.snapshotHistory()
	s.appendHistory(MemoryTurn{Role: "user", Text: finalCustomer, At: time.Now().UTC()})

	rctx := WithMemoryTurns(turnCtx, memSnap)
	reply, err := s.cfg.Responder(rctx, promptInput)
	if err != nil || turnCtx.Err() != nil {
		return
	}
	cleanReply := llm.ScrubText(strings.TrimSpace(reply))
	if cleanReply == "" {
		return
	}
	s.appendHistory(MemoryTurn{Role: "assistant", Text: cleanReply, At: time.Now().UTC()})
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
	if s.cfg.TTS == nil && s.voxcpm == nil && s.ming == nil && s.openaiTTS == nil && s.qwen3 == nil && s.mossLocal == nil && (s.isOnPrem || s.minimaxCred == nil) {
		return
	}
	downBuf := audio.AcquireFrame160()
	defer audio.ReleaseFrame160(downBuf)
	var chunkSeq int
	onChunk24k := func(pcm24k []int16) error {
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
	}
	if err := s.dispatchTTS(ctx, text, onChunk24k); err != nil && ctx.Err() == nil {
		slog.Warn("cascade_tts_error", "call_id", s.cfg.CallID, "err", err)
	}
}

func (s *cascadeSession) dispatchTTS(ctx context.Context, text string, onChunk24k func(pcm24k []int16) error) error {
	rv := s.resolvedVoice
	if rv == nil {
		switch {
		case s.cfg.TTS != nil:
			_, err := s.cfg.TTS.SynthesizeStream(ctx, TTSRequest{
				Text:      text,
				SpeakerID: s.cfg.VoiceID,
				Mode:      "sft",
			}, onChunk24k)
			return err
		case s.voxcpm != nil:
			_, err := s.voxcpm.SynthesizeStream(ctx, VoxCPMRequest{
				Text:       text,
				SpeakerRef: s.cfg.VoiceID,
				Steps:      VoxCPMStepsCall,
				Stream:     true,
			}, onChunk24k)
			return err
		case s.ming != nil:
			_, err := s.ming.SynthesizeStream(ctx, MingRequest{
				Text:       text,
				SpeakerRef: s.cfg.VoiceID,
				Stream:     true,
			}, onChunk24k)
			return err
		case s.qwen3 != nil:
			_, err := s.qwen3.SynthesizeStream(ctx, Qwen3TTSRequest{
				Mode:       "preset",
				Text:       text,
				SpeakerRef: s.cfg.VoiceID,
			}, onChunk24k)
			return err
		case s.mossLocal != nil:
			_, err := s.mossLocal.SynthesizeStream(ctx, MOSSLocalTTSRequest{
				Text:       text,
				SpeakerRef: s.cfg.VoiceID,
			}, onChunk24k)
			return err
		case s.openaiTTS != nil:
			_, err := s.openaiTTS.SynthesizeStream(ctx, OpenAISpeechRequest{
				Text:   text,
				Voice:  s.cfg.VoiceID,
				Stream: true,
			}, onChunk24k)
			return err
		case !s.isOnPrem && s.minimaxCred != nil:
			return s.synthesizeMiniMax(ctx, text, &ResolvedCallVoice{
				EngineKind: EngineMiniMaxCloud,
				SpeakerRef: s.cfg.VoiceID,
			}, onChunk24k)
		default:
			return nil
		}
	}

	var lastErr error
	tried := make(map[string]bool, 7)

	// 0. Dispatch minimax_cloud when non-onprem, cred is ready, and resolved voice targets minimax_cloud.
	if rv.EngineKind == EngineMiniMaxCloud && !s.isOnPrem && s.minimaxCred != nil {
		tried[EngineMiniMaxCloud] = true
		err := s.synthesizeMiniMax(ctx, text, rv, onChunk24k)
		if err == nil || ctx.Err() != nil {
			return err
		}
		slog.Warn("cascade_minimax_tts_fallback", "call_id", s.cfg.CallID, "err", err)
		lastErr = err
	}

	// 1. Dispatch local_voxcpm when matched and client is configured.
	if (rv.EngineKind == EngineLocalVoxCPM || rv.Mode == "voxcpm_preset" || rv.Mode == "voxcpm_design" || rv.Mode == "voxcpm_clone") && s.voxcpm != nil {
		tried[EngineLocalVoxCPM] = true
		req := buildVoxCPMRequest(text, rv)
		_, err := s.voxcpm.SynthesizeStream(ctx, req, onChunk24k)
		if err == nil || ctx.Err() != nil {
			return err
		}
		lastErr = err
	}

	// 2. Dispatch local_ming when matched and client is configured.
	if (rv.EngineKind == EngineLocalMing || rv.Mode == "ming_preset" || rv.Mode == "ming_design" || rv.Mode == "ming_clone" || rv.Mode == "ming_freeform") && s.ming != nil {
		tried[EngineLocalMing] = true
		req := buildMingRequest(text, rv)
		if vErr := ValidateMingRequest(req); vErr != nil {
			return vErr
		}
		_, err := s.ming.SynthesizeStream(ctx, req, onChunk24k)
		if err == nil || ctx.Err() != nil || errors.Is(err, ErrMingModeConflict) {
			return err
		}
		lastErr = err
	}

	// 3. Dispatch openai_tts when matched and client is configured.
	if (rv.EngineKind == EngineOpenAITTS || rv.Mode == "openai_preset" || rv.Mode == "openai_clone") && s.openaiTTS != nil {
		tried[EngineOpenAITTS] = true
		req := buildOpenAISpeechRequest(text, rv)
		_, err := s.openaiTTS.SynthesizeStream(ctx, req, onChunk24k)
		if err == nil || ctx.Err() != nil {
			return err
		}
		lastErr = err
	}

	// 4. Dispatch local_qwen3 when matched and client is configured.
	if (rv.EngineKind == EngineLocalQwen3 || rv.Mode == "qwen3_preset" || rv.Mode == "qwen3_clone") && s.qwen3 != nil {
		tried[EngineLocalQwen3] = true
		req := buildQwen3Request(text, rv)
		_, err := s.qwen3.SynthesizeStream(ctx, req, onChunk24k)
		if err == nil || ctx.Err() != nil {
			return err
		}
		lastErr = err
	}

	// 5. Dispatch local_moss when matched and client is configured.
	if (rv.EngineKind == EngineLocalMOSS || rv.Mode == "moss_preset" || rv.Mode == "moss_clone") && s.mossLocal != nil {
		tried[EngineLocalMOSS] = true
		req := buildMOSSLocalRequest(text, rv)
		_, err := s.mossLocal.SynthesizeStream(ctx, req, onChunk24k)
		if err == nil || ctx.Err() != nil {
			return err
		}
		lastErr = err
	}

	// 6. Dispatch local_cosy (primary for local_cosy / zero_shot / instruct, or fallback when primary client unavailable).
	if s.cfg.TTS != nil && !tried[EngineLocalCosy] {
		tried[EngineLocalCosy] = true
		req := buildCosyRequest(text, rv)
		_, err := s.cfg.TTS.SynthesizeStream(ctx, req, onChunk24k)
		if err == nil || ctx.Err() != nil {
			return err
		}
		lastErr = err
	}

	// 7. Last-resort local fallback across any remaining configured engines.
	if s.voxcpm != nil && !tried[EngineLocalVoxCPM] {
		req := buildVoxCPMRequest(text, rv)
		_, err := s.voxcpm.SynthesizeStream(ctx, req, onChunk24k)
		if err == nil || ctx.Err() != nil {
			return err
		}
		lastErr = err
	}
	if s.ming != nil && !tried[EngineLocalMing] {
		req := buildMingRequest(text, rv)
		if vErr := ValidateMingRequest(req); vErr == nil {
			_, err := s.ming.SynthesizeStream(ctx, req, onChunk24k)
			if err == nil || ctx.Err() != nil {
				return err
			}
			lastErr = err
		}
	}
	if s.qwen3 != nil && !tried[EngineLocalQwen3] {
		req := buildQwen3Request(text, rv)
		_, err := s.qwen3.SynthesizeStream(ctx, req, onChunk24k)
		if err == nil || ctx.Err() != nil {
			return err
		}
		lastErr = err
	}
	if s.mossLocal != nil && !tried[EngineLocalMOSS] {
		req := buildMOSSLocalRequest(text, rv)
		_, err := s.mossLocal.SynthesizeStream(ctx, req, onChunk24k)
		if err == nil || ctx.Err() != nil {
			return err
		}
		lastErr = err
	}
	if s.openaiTTS != nil && !tried[EngineOpenAITTS] {
		req := buildOpenAISpeechRequest(text, rv)
		_, err := s.openaiTTS.SynthesizeStream(ctx, req, onChunk24k)
		if err == nil || ctx.Err() != nil {
			return err
		}
		lastErr = err
	}
	return lastErr
}

func (s *cascadeSession) synthesizeMiniMax(ctx context.Context, text string, rv *ResolvedCallVoice, onChunk24k func(pcm24k []int16) error) error {
	if s.isOnPrem || strings.EqualFold(strings.TrimSpace(os.Getenv("VOX_NET_MODE")), "onprem") {
		return ErrCloudBlockedOnPrem
	}
	if s.minimaxCred == nil {
		return ErrNoSpeechCreds
	}
	cred := *s.minimaxCred
	speakerRef := ""
	targetModel := ""
	if rv != nil {
		speakerRef = strings.TrimSpace(rv.SpeakerRef)
		targetModel = strings.TrimSpace(rv.TargetModel)
	}
	if speakerRef == "" {
		speakerRef = "female-shaonv"
	}
	if targetModel == "" {
		targetModel = strings.TrimSpace(cred.ModelName)
	}

	cv := CloudVoiceCred{
		BaseURL:     strings.TrimSpace(cred.BaseURL),
		TargetModel: strings.TrimSpace(cred.ModelName),
		Extra:       make(map[string]string, len(cred.ExtraCfg)),
	}
	for k, v := range cred.ExtraCfg {
		if sv, ok := v.(string); ok {
			cv.Extra[k] = strings.TrimSpace(sv)
		}
	}
	if cv.AppID == "" {
		cv.AppID = cv.Extra["app_id"]
	}

	var wav []byte
	callPreview := func(apiKey string) error {
		callCred := cv
		if strings.TrimSpace(apiKey) != "" {
			callCred.APIKey = strings.TrimSpace(apiKey)
		} else if k := cv.Extra["api_key"]; k != "" {
			callCred.APIKey = k
		}
		cli := NewCloudVoiceClient(s.edition, s.httpClient)
		var pErr error
		wav, pErr = cli.PreviewCloudVoice(ctx, EngineMiniMaxCloud, callCred, speakerRef, targetModel, text)
		return pErr
	}

	if !strings.EqualFold(cred.AuthScheme, AuthSchemeNone) && len(cred.SecretEnc) > 0 {
		if s.secretOpener == nil {
			return ErrOpenerMissing
		}
		cat := strings.TrimSpace(cred.Category)
		if cat == "" {
			cat = CategoryTTS
		}
		kindTag := "cred:" + cat
		if err := s.secretOpener.BorrowSecret(ctx, cred.TenantID, kindTag, cred.ManagedBy, cred.ID, cred.DEKWrap, cred.SecretEnc, func(plain []byte) error {
			return callPreview(string(plain))
		}); err != nil {
			return err
		}
	} else {
		if err := callPreview(""); err != nil {
			return err
		}
	}

	return emitWAVAs24kChunks(ctx, wav, onChunk24k)
}

func emitWAVAs24kChunks(ctx context.Context, wav []byte, onChunk24k func(pcm24k []int16) error) error {
	pcm, sr, err := DecodeMonoWAV(wav)
	if err != nil {
		return err
	}
	if len(pcm) == 0 {
		return nil
	}
	if sr != 24000 {
		pcm24kBytes, _, _, rErr := Resample24K(wav, sr)
		if rErr != nil {
			return rErr
		}
		pcm = qwen3BytesToPCM16LE(pcm24kBytes)
	}
	const chunkSamples = audio.FrameSamples24k20ms
	for off := 0; off < len(pcm); off += chunkSamples {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		end := off + chunkSamples
		if end > len(pcm) {
			end = len(pcm)
		}
		if err := onChunk24k(pcm[off:end]); err != nil {
			return err
		}
	}
	return nil
}

func isCloneDispatchMode(mode string) bool {
	switch mode {
	case "zero_shot", "qwen3_clone", "moss_clone", "voxcpm_clone", "ming_clone", "openai_clone":
		return true
	default:
		return false
	}
}

func buildVoxCPMRequest(text string, rv *ResolvedCallVoice) VoxCPMRequest {
	req := VoxCPMRequest{
		Text:        text,
		VoicePrompt: rv.VoicePrompt,
		Steps:       VoxCPMStepsCall,
		Stream:      true,
	}
	if len(rv.PromptWAV) > 0 && isCloneDispatchMode(rv.Mode) {
		req.RefAudioWAV = rv.PromptWAV
		req.RefText = rv.RefTranscript
		return req
	}
	if rv.EngineKind == EngineLocalVoxCPM && rv.SpeakerRef != "" {
		req.SpeakerRef = rv.SpeakerRef
	} else if rv.VoicePrompt == "" {
		req.SpeakerRef = defaultVoxCPMSpeaker(normalizeVoiceGender(rv.Gender))
	}
	return req
}

func buildMingRequest(text string, rv *ResolvedCallVoice) MingRequest {
	req := MingRequest{
		Text:   text,
		Stream: true,
	}
	if rv.EngineKind == EngineLocalMing {
		req.Model = rv.TargetModel
		req.MingMode = metaString(rv.Meta, "ming_mode")
		req.Emotion = metaString(rv.Meta, "emotion")
		req.Dialect = metaString(rv.Meta, "dialect")
	}
	if rv.Mode == "ming_freeform" && req.MingMode == "" {
		req.MingMode = "freeform"
	}
	if len(rv.PromptWAV) > 0 && isCloneDispatchMode(rv.Mode) {
		req.RefAudioWAV = rv.PromptWAV
		req.RefText = rv.RefTranscript
		return req
	}
	if strings.EqualFold(req.MingMode, "freeform") {
		if rv.EngineKind == EngineLocalMing {
			req.VoicePrompt = rv.VoicePrompt
			req.SpeakerRef = rv.SpeakerRef
		}
		return req
	}
	req.VoicePrompt = rv.VoicePrompt
	if rv.EngineKind == EngineLocalMing && rv.SpeakerRef != "" {
		req.SpeakerRef = rv.SpeakerRef
	} else if req.VoicePrompt == "" {
		req.SpeakerRef = defaultMingSpeaker(normalizeVoiceGender(rv.Gender))
	}
	return req
}

func buildOpenAISpeechRequest(text string, rv *ResolvedCallVoice) OpenAISpeechRequest {
	instructions := metaString(rv.Meta, "instructions")
	if instructions == "" {
		instructions = rv.VoicePrompt
	}
	req := OpenAISpeechRequest{
		Text:         text,
		Instructions: instructions,
		Speed:        metaFloat(rv.Meta, "speed"),
		EmoAlpha:     metaFloat(rv.Meta, "emo_alpha"),
		CFMSteps:     metaInt(rv.Meta, "cfm_steps"),
		Stream:       true,
	}
	if rv.EngineKind == EngineOpenAITTS {
		req.Model = rv.TargetModel
	}
	if len(rv.PromptWAV) > 0 && isCloneDispatchMode(rv.Mode) {
		req.RefAudioWAV = rv.PromptWAV
		req.RefText = rv.RefTranscript
	}
	if rv.EngineKind == EngineOpenAITTS && rv.SpeakerRef != "" {
		req.Voice = rv.SpeakerRef
	} else {
		req.Voice = defaultOpenAITTSSpeaker(normalizeVoiceGender(rv.Gender))
	}
	return req
}

func buildQwen3Request(text string, rv *ResolvedCallVoice) Qwen3TTSRequest {
	req := Qwen3TTSRequest{
		Text:         text,
		Instructions: rv.VoicePrompt,
	}
	if rv.EngineKind == EngineLocalQwen3 {
		req.Model = rv.TargetModel
	}
	if len(rv.PromptWAV) > 0 && isCloneDispatchMode(rv.Mode) {
		req.Mode = "clone"
		req.RefAudioWAV = rv.PromptWAV
		req.RefText = rv.RefTranscript
		return req
	}
	req.Mode = "preset"
	if rv.EngineKind == EngineLocalQwen3 && rv.SpeakerRef != "" {
		req.SpeakerRef = rv.SpeakerRef
	} else {
		req.SpeakerRef = defaultQwen3Speaker(normalizeVoiceGender(rv.Gender))
	}
	return req
}

func buildMOSSLocalRequest(text string, rv *ResolvedCallVoice) MOSSLocalTTSRequest {
	req := MOSSLocalTTSRequest{
		Text: text,
	}
	if rv.EngineKind == EngineLocalMOSS {
		req.Model = rv.TargetModel
	}
	if len(rv.PromptWAV) > 0 && isCloneDispatchMode(rv.Mode) {
		req.ReferenceAudio = rv.PromptWAV
		req.ReferenceText = rv.RefTranscript
		return req
	}
	if rv.EngineKind == EngineLocalMOSS && rv.SpeakerRef != "" {
		req.SpeakerRef = rv.SpeakerRef
	} else {
		req.SpeakerRef = defaultMOSSSpeaker(normalizeVoiceGender(rv.Gender))
	}
	return req
}

func buildCosyRequest(text string, rv *ResolvedCallVoice) TTSRequest {
	if len(rv.PromptWAV) > 0 && isCloneDispatchMode(rv.Mode) {
		return TTSRequest{
			Text:       text,
			Mode:       "zero_shot",
			PromptWAV:  rv.PromptWAV,
			PromptText: rv.RefTranscript,
		}
	}
	spk := defaultCosySpeaker(normalizeVoiceGender(rv.Gender))
	if rv.EngineKind == EngineLocalCosy && rv.SpeakerRef != "" {
		spk = rv.SpeakerRef
	}
	if rv.Mode == "instruct" {
		return TTSRequest{
			Text:         text,
			Mode:         "instruct",
			SpeakerID:    spk,
			InstructText: rv.VoicePrompt,
			Instructions: rv.VoicePrompt,
			VoicePrompt:  rv.VoicePrompt,
		}
	}
	return TTSRequest{
		Text:      text,
		Mode:      "sft",
		SpeakerID: spk,
	}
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
	s.appendHistory(turns...)
	return nil
}

func normalizeMemoryTurn(t MemoryTurn) (MemoryTurn, bool) {
	text := strings.TrimSpace(t.Text)
	if text == "" {
		return MemoryTurn{}, false
	}
	role := strings.ToLower(strings.TrimSpace(t.Role))
	switch role {
	case "", "customer", "caller":
		role = "user"
	case "ai", "bot":
		role = "assistant"
	case "user", "assistant", "system":
	default:
		role = "user"
	}
	at := t.At
	if at.IsZero() {
		at = time.Now().UTC()
	}
	return MemoryTurn{Role: role, Text: text, At: at}, true
}

func (s *cascadeSession) appendHistory(turns ...MemoryTurn) {
	if len(turns) == 0 {
		return
	}
	s.histMu.Lock()
	defer s.histMu.Unlock()
	for _, raw := range turns {
		t, ok := normalizeMemoryTurn(raw)
		if !ok {
			continue
		}
		if n := len(s.history); n > 0 {
			last := s.history[n-1]
			if last.Role == t.Role && last.Text == t.Text {
				continue
			}
		}
		s.history = append(s.history, t)
	}
	s.trimHistoryLocked()
}

func (s *cascadeSession) trimHistoryLocked() {
	if len(s.history) <= cascadeMaxHistoryTurns {
		return
	}
	keep := make([]bool, len(s.history))
	kept := 0
	sysKept := 0
	for i := len(s.history) - 1; i >= 0 && sysKept < cascadeMaxSystemDirectives; i-- {
		if s.history[i].Role == "system" {
			keep[i] = true
			kept++
			sysKept++
		}
	}
	for i := len(s.history) - 1; i >= 0 && kept < cascadeMaxHistoryTurns; i-- {
		if !keep[i] {
			keep[i] = true
			kept++
		}
	}
	compacted := make([]MemoryTurn, 0, kept)
	for i, t := range s.history {
		if keep[i] {
			compacted = append(compacted, t)
		}
	}
	s.history = compacted
}

func (s *cascadeSession) snapshotHistory() []MemoryTurn {
	s.histMu.Lock()
	defer s.histMu.Unlock()
	if len(s.history) == 0 {
		return nil
	}
	cp := make([]MemoryTurn, len(s.history))
	copy(cp, s.history)
	return cp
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
