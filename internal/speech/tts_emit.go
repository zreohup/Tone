package speech

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"

	"tone/internal/audio"
	"tone/internal/llm"
)

const ttsMinClauseRunes = 24

// TTSEmitConfig configures a streaming multi-engine TTSEmitter shared by
// CascadeDriver and DriverLocalOmni (hybrid_tts mode).
type TTSEmitConfig struct {
	CallID        string
	VoiceID       string
	SeatName      string
	Dialect       string
	Cosy          *CosyVoiceClient
	Qwen3         *Qwen3TTSClient
	MOSSLocal     *MOSSLocalClient
	VoxCPM        *VoxCPMClient
	Ming          *MingClient
	OpenAITTS     *OpenAISpeechClient
	MiniMaxCred   *SpeechCred
	Edition       string
	HTTPClient    *http.Client
	SecretOpener  SpeechSecretOpener
	IsOnPrem      bool
	ResolvedVoice *ResolvedCallVoice
	Emit          func(LiveEvent)
	Events        chan<- LiveEvent
	Quit          <-chan struct{}
	TurnPrefix    string
}

// TTSEmitter scrubs streaming text deltas through llm.IdentityScrubber, splits
// sentences for low-latency synthesis, dispatches to the resolved TTS engine,
// downsamples to 8kHz PCM16, and emits LiveEventTranscript + LiveEventAudio.
type TTSEmitter struct {
	cfg        TTSEmitConfig
	turnPrefix string

	mu       sync.Mutex
	scrubber *llm.Scrubber
	pending  string
	turnID   string

	downMu   sync.Mutex
	down24   *audio.DownResampler24to8
	turnSeq  atomic.Uint64
	chunkSeq atomic.Uint64
	gen      atomic.Uint64
}

// NewTTSEmitter creates a TTSEmitter with streaming identity scrubbing and
// multi-engine 24kHz-to-8kHz synthesis.
func NewTTSEmitter(cfg TTSEmitConfig) *TTSEmitter {
	cfg.Edition = strings.ToLower(strings.TrimSpace(cfg.Edition))
	cfg.Dialect = strings.TrimSpace(cfg.Dialect)
	if !cfg.IsOnPrem {
		cfg.IsOnPrem = strings.EqualFold(cfg.Edition, "onprem") ||
			strings.EqualFold(strings.TrimSpace(os.Getenv("TONE_NET_MODE")), "onprem")
	}
	if cfg.IsOnPrem {
		cfg.MiniMaxCred = nil
	} else if cfg.MiniMaxCred != nil {
		cp := *cfg.MiniMaxCred
		cfg.MiniMaxCred = &cp
	}
	if cfg.ResolvedVoice != nil {
		cp := *cfg.ResolvedVoice
		cfg.ResolvedVoice = &cp
	}
	prefix := strings.TrimSpace(cfg.TurnPrefix)
	if prefix == "" {
		prefix = "tts"
	}
	return &TTSEmitter{
		cfg:        cfg,
		turnPrefix: prefix,
		scrubber:   llm.NewIdentityScrubber(cfg.SeatName),
		down24:     audio.NewDownResampler24to8(),
	}
}

// HasEngine reports whether at least one usable TTS backend is configured.
func (e *TTSEmitter) HasEngine() bool {
	if e == nil {
		return false
	}
	return e.cfg.Cosy != nil ||
		e.cfg.VoxCPM != nil ||
		e.cfg.Ming != nil ||
		e.cfg.OpenAITTS != nil ||
		e.cfg.Qwen3 != nil ||
		e.cfg.MOSSLocal != nil ||
		(!e.cfg.IsOnPrem && e.cfg.MiniMaxCred != nil)
}

// PushText ingests a streaming text delta, scrubs self-disclosure across chunk
// boundaries, and immediately synthesizes any completed sentences.
func (e *TTSEmitter) PushText(ctx context.Context, delta string) error {
	if e == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if delta == "" {
		return nil
	}

	e.mu.Lock()
	if clean := e.scrubber.Push(delta); clean != "" {
		e.pending += clean
	}
	sentences := splitReadySentences(&e.pending, false)
	var turnID string
	if len(sentences) > 0 {
		turnID = e.ensureTurnIDLocked()
	}
	gen := e.gen.Load()
	e.mu.Unlock()

	for _, sent := range sentences {
		if err := ctx.Err(); err != nil {
			return err
		}
		if e.gen.Load() != gen {
			return context.Canceled
		}
		if err := e.emitSentence(ctx, turnID, gen, sent); err != nil {
			return err
		}
	}
	return nil
}

// Flush drains buffered scrubber and sentence text, emits and synthesizes any
// remaining tail, and resets per-turn streaming state for the next turn.
func (e *TTSEmitter) Flush(ctx context.Context) error {
	if e == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	e.mu.Lock()
	if tail := e.scrubber.Flush(); tail != "" {
		e.pending += tail
	}
	sentences := splitReadySentences(&e.pending, true)
	e.pending = ""
	e.scrubber.Reset()
	var turnID string
	if len(sentences) > 0 {
		turnID = e.ensureTurnIDLocked()
	}
	e.turnID = ""
	gen := e.gen.Load()
	e.mu.Unlock()

	if err := ctx.Err(); err != nil {
		return err
	}
	for _, sent := range sentences {
		if err := ctx.Err(); err != nil {
			return err
		}
		if e.gen.Load() != gen {
			return context.Canceled
		}
		if err := e.emitSentence(ctx, turnID, gen, sent); err != nil {
			return err
		}
	}
	return nil
}

// EmitText pushes a complete text string and flushes it in one call.
func (e *TTSEmitter) EmitText(ctx context.Context, text string) error {
	if err := e.PushText(ctx, text); err != nil {
		return err
	}
	return e.Flush(ctx)
}

// Reset aborts any in-flight frame emission and clears scrubber, pending text,
// and resampler state without blocking on network I/O.
func (e *TTSEmitter) Reset() {
	if e == nil {
		return
	}
	e.gen.Add(1)
	e.mu.Lock()
	e.scrubber.Reset()
	e.pending = ""
	e.turnID = ""
	e.chunkSeq.Store(0)
	e.mu.Unlock()

	e.downMu.Lock()
	e.down24.Reset()
	e.downMu.Unlock()
}

func (e *TTSEmitter) ensureTurnIDLocked() string {
	if e.turnID == "" {
		e.turnID = fmt.Sprintf("%s_%d", e.turnPrefix, e.turnSeq.Add(1))
		e.chunkSeq.Store(0)
	}
	return e.turnID
}

func (e *TTSEmitter) emitSentence(ctx context.Context, turnID string, gen uint64, sentence string) error {
	text := strings.TrimSpace(sentence)
	if text == "" {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if e.gen.Load() != gen {
		return context.Canceled
	}

	e.emitEvent(ctx, LiveEvent{
		Kind:    LiveEventTranscript,
		Text:    text,
		Channel: 0,
		RunID:   turnID,
		TurnID:  turnID,
		Final:   true,
	})
	if !e.HasEngine() {
		return nil
	}

	downBuf := audio.AcquireFrame160()
	defer audio.ReleaseFrame160(downBuf)

	onChunk24k := func(pcm24k []int16) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if e.gen.Load() != gen {
			return context.Canceled
		}
		e.downMu.Lock()
		if err := ctx.Err(); err != nil {
			e.downMu.Unlock()
			return err
		}
		if e.gen.Load() != gen {
			e.downMu.Unlock()
			return context.Canceled
		}
		n, err := e.down24.Process(downBuf[:], pcm24k)
		e.downMu.Unlock()
		if err != nil {
			return err
		}
		if n == 0 {
			return nil
		}
		seq := e.chunkSeq.Add(1)
		frame := make([]int16, n)
		copy(frame, downBuf[:n])
		e.emitEvent(ctx, LiveEvent{
			Kind:    LiveEventAudio,
			PCM8k:   frame,
			RunID:   turnID,
			TurnID:  turnID,
			ChunkID: fmt.Sprintf("%s_%d", turnID, seq),
		})
		return nil
	}

	return e.DispatchTTS(ctx, text, onChunk24k)
}

func (e *TTSEmitter) emitEvent(ctx context.Context, ev LiveEvent) {
	if e.cfg.Emit != nil {
		e.cfg.Emit(ev)
		return
	}
	if e.cfg.Events == nil {
		return
	}
	if e.cfg.Quit != nil {
		select {
		case e.cfg.Events <- ev:
		case <-ctx.Done():
		case <-e.cfg.Quit:
		}
		return
	}
	select {
	case e.cfg.Events <- ev:
	case <-ctx.Done():
	}
}

// DispatchTTS routes a single scrubbed text segment to the resolved TTS engine
// with deterministic fallback across configured local engines.
func (e *TTSEmitter) DispatchTTS(ctx context.Context, text string, onChunk24k func(pcm24k []int16) error) error {
	if e == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	rv := e.cfg.ResolvedVoice
	if rv == nil {
		switch {
		case e.cfg.Cosy != nil:
			_, err := e.cfg.Cosy.SynthesizeStream(ctx, TTSRequest{
				Text:      text,
				SpeakerID: e.cfg.VoiceID,
				Mode:      "sft",
			}, onChunk24k)
			return err
		case e.cfg.VoxCPM != nil:
			_, err := e.cfg.VoxCPM.SynthesizeStream(ctx, VoxCPMRequest{
				Text:       text,
				SpeakerRef: e.cfg.VoiceID,
				Steps:      VoxCPMStepsCall,
				Stream:     true,
			}, onChunk24k)
			return err
		case e.cfg.Ming != nil:
			_, err := e.cfg.Ming.SynthesizeStream(ctx, MingRequest{
				Text:       text,
				SpeakerRef: e.cfg.VoiceID,
				Dialect:    e.cfg.Dialect,
				Stream:     true,
			}, onChunk24k)
			return err
		case e.cfg.Qwen3 != nil:
			_, err := e.cfg.Qwen3.SynthesizeStream(ctx, Qwen3TTSRequest{
				Mode:       "preset",
				Text:       text,
				SpeakerRef: e.cfg.VoiceID,
			}, onChunk24k)
			return err
		case e.cfg.MOSSLocal != nil:
			_, err := e.cfg.MOSSLocal.SynthesizeStream(ctx, MOSSLocalTTSRequest{
				Text:       text,
				SpeakerRef: e.cfg.VoiceID,
			}, onChunk24k)
			return err
		case e.cfg.OpenAITTS != nil:
			_, err := e.cfg.OpenAITTS.SynthesizeStream(ctx, OpenAISpeechRequest{
				Text:   text,
				Voice:  e.cfg.VoiceID,
				Stream: true,
			}, onChunk24k)
			return err
		case !e.cfg.IsOnPrem && e.cfg.MiniMaxCred != nil:
			return e.synthesizeMiniMax(ctx, text, &ResolvedCallVoice{
				EngineKind: EngineMiniMaxCloud,
				SpeakerRef: e.cfg.VoiceID,
			}, onChunk24k)
		default:
			return nil
		}
	}

	var lastErr error
	tried := make(map[string]bool, 7)

	// 0. Dispatch minimax_cloud when non-onprem, cred is ready, and resolved voice targets minimax_cloud.
	if rv.EngineKind == EngineMiniMaxCloud && !e.cfg.IsOnPrem && e.cfg.MiniMaxCred != nil {
		tried[EngineMiniMaxCloud] = true
		err := e.synthesizeMiniMax(ctx, text, rv, onChunk24k)
		if err == nil || ctx.Err() != nil {
			return err
		}
		lastErr = err
	}

	// 1. Dispatch local_voxcpm when matched and client is configured.
	if (rv.EngineKind == EngineLocalVoxCPM || rv.Mode == "voxcpm_preset" || rv.Mode == "voxcpm_design" || rv.Mode == "voxcpm_clone") && e.cfg.VoxCPM != nil {
		tried[EngineLocalVoxCPM] = true
		req := buildVoxCPMRequest(text, rv)
		_, err := e.cfg.VoxCPM.SynthesizeStream(ctx, req, onChunk24k)
		if err == nil || ctx.Err() != nil {
			return err
		}
		lastErr = err
	}

	// 2. Dispatch local_ming when matched and client is configured.
	if (rv.EngineKind == EngineLocalMing || rv.Mode == "ming_preset" || rv.Mode == "ming_design" || rv.Mode == "ming_clone" || rv.Mode == "ming_freeform") && e.cfg.Ming != nil {
		tried[EngineLocalMing] = true
		req := buildMingRequestWithDialect(text, rv, e.cfg.Dialect)
		if vErr := ValidateMingRequest(req); vErr != nil {
			return vErr
		}
		_, err := e.cfg.Ming.SynthesizeStream(ctx, req, onChunk24k)
		if err == nil || ctx.Err() != nil || errors.Is(err, ErrMingModeConflict) {
			return err
		}
		lastErr = err
	}

	// 3. Dispatch openai_tts when matched and client is configured.
	if (rv.EngineKind == EngineOpenAITTS || rv.Mode == "openai_preset" || rv.Mode == "openai_clone") && e.cfg.OpenAITTS != nil {
		tried[EngineOpenAITTS] = true
		req := buildOpenAISpeechRequest(text, rv)
		_, err := e.cfg.OpenAITTS.SynthesizeStream(ctx, req, onChunk24k)
		if err == nil || ctx.Err() != nil {
			return err
		}
		lastErr = err
	}

	// 4. Dispatch local_qwen3 when matched and client is configured.
	if (rv.EngineKind == EngineLocalQwen3 || rv.Mode == "qwen3_preset" || rv.Mode == "qwen3_clone") && e.cfg.Qwen3 != nil {
		tried[EngineLocalQwen3] = true
		req := buildQwen3Request(text, rv)
		_, err := e.cfg.Qwen3.SynthesizeStream(ctx, req, onChunk24k)
		if err == nil || ctx.Err() != nil {
			return err
		}
		lastErr = err
	}

	// 5. Dispatch local_moss when matched and client is configured.
	if (rv.EngineKind == EngineLocalMOSS || rv.Mode == "moss_preset" || rv.Mode == "moss_clone") && e.cfg.MOSSLocal != nil {
		tried[EngineLocalMOSS] = true
		req := buildMOSSLocalRequest(text, rv)
		_, err := e.cfg.MOSSLocal.SynthesizeStream(ctx, req, onChunk24k)
		if err == nil || ctx.Err() != nil {
			return err
		}
		lastErr = err
	}

	// 6. Dispatch local_cosy (primary for local_cosy / zero_shot / instruct, or fallback when primary client unavailable).
	if e.cfg.Cosy != nil && !tried[EngineLocalCosy] {
		tried[EngineLocalCosy] = true
		req := buildCosyRequest(text, rv)
		_, err := e.cfg.Cosy.SynthesizeStream(ctx, req, onChunk24k)
		if err == nil || ctx.Err() != nil {
			return err
		}
		lastErr = err
	}

	// 7. Last-resort local fallback across any remaining configured engines.
	if e.cfg.VoxCPM != nil && !tried[EngineLocalVoxCPM] {
		req := buildVoxCPMRequest(text, rv)
		_, err := e.cfg.VoxCPM.SynthesizeStream(ctx, req, onChunk24k)
		if err == nil || ctx.Err() != nil {
			return err
		}
		lastErr = err
	}
	if e.cfg.Ming != nil && !tried[EngineLocalMing] {
		req := buildMingRequestWithDialect(text, rv, e.cfg.Dialect)
		if vErr := ValidateMingRequest(req); vErr == nil {
			_, err := e.cfg.Ming.SynthesizeStream(ctx, req, onChunk24k)
			if err == nil || ctx.Err() != nil {
				return err
			}
			lastErr = err
		}
	}
	if e.cfg.Qwen3 != nil && !tried[EngineLocalQwen3] {
		req := buildQwen3Request(text, rv)
		_, err := e.cfg.Qwen3.SynthesizeStream(ctx, req, onChunk24k)
		if err == nil || ctx.Err() != nil {
			return err
		}
		lastErr = err
	}
	if e.cfg.MOSSLocal != nil && !tried[EngineLocalMOSS] {
		req := buildMOSSLocalRequest(text, rv)
		_, err := e.cfg.MOSSLocal.SynthesizeStream(ctx, req, onChunk24k)
		if err == nil || ctx.Err() != nil {
			return err
		}
		lastErr = err
	}
	if e.cfg.OpenAITTS != nil && !tried[EngineOpenAITTS] {
		req := buildOpenAISpeechRequest(text, rv)
		_, err := e.cfg.OpenAITTS.SynthesizeStream(ctx, req, onChunk24k)
		if err == nil || ctx.Err() != nil {
			return err
		}
		lastErr = err
	}
	return lastErr
}

func (e *TTSEmitter) synthesizeMiniMax(ctx context.Context, text string, rv *ResolvedCallVoice, onChunk24k func(pcm24k []int16) error) error {
	if e.cfg.IsOnPrem || strings.EqualFold(strings.TrimSpace(os.Getenv("TONE_NET_MODE")), "onprem") {
		return ErrCloudBlockedOnPrem
	}
	if e.cfg.MiniMaxCred == nil {
		return ErrNoSpeechCreds
	}
	cred := *e.cfg.MiniMaxCred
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
		cli := NewCloudVoiceClient(e.cfg.Edition, e.cfg.HTTPClient)
		var pErr error
		wav, pErr = cli.PreviewCloudVoice(ctx, EngineMiniMaxCloud, callCred, speakerRef, targetModel, text)
		return pErr
	}

	if !strings.EqualFold(cred.AuthScheme, AuthSchemeNone) && len(cred.SecretEnc) > 0 {
		if e.cfg.SecretOpener == nil {
			return ErrOpenerMissing
		}
		cat := strings.TrimSpace(cred.Category)
		if cat == "" {
			cat = CategoryTTS
		}
		kindTag := "cred:" + cat
		if err := e.cfg.SecretOpener.BorrowSecret(ctx, cred.TenantID, kindTag, cred.ManagedBy, cred.ID, cred.DEKWrap, cred.SecretEnc, func(plain []byte) error {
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
		if err := ctx.Err(); err != nil {
			return err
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

func splitReadySentences(buf *string, flushAll bool) []string {
	s := *buf
	if s == "" {
		return nil
	}
	var out []string
	start := 0
	segRunes := 0
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		segRunes++
		nextIdx := i + size
		shouldSplit := isStrongSentenceBoundary(s, i, nextIdx, r) ||
			(segRunes >= ttsMinClauseRunes && isWeakClauseBoundary(r))
		if shouldSplit {
			for nextIdx < len(s) {
				cr, cSize := utf8.DecodeRuneInString(s[nextIdx:])
				if !isTrailingCloser(cr) {
					break
				}
				nextIdx += cSize
			}
			if seg := strings.TrimSpace(s[start:nextIdx]); seg != "" {
				out = append(out, seg)
			}
			start = nextIdx
			segRunes = 0
			i = nextIdx
			continue
		}
		i = nextIdx
	}
	rem := s[start:]
	if flushAll {
		if tail := strings.TrimSpace(rem); tail != "" {
			out = append(out, tail)
		}
		*buf = ""
	} else {
		*buf = rem
	}
	return out
}

func isStrongSentenceBoundary(s string, idx, nextIdx int, r rune) bool {
	switch r {
	case '。', '！', '？', '；', '!', '?', ';', '\n', '\r':
		return true
	case '.':
		prevDigit := idx > 0 && s[idx-1] >= '0' && s[idx-1] <= '9'
		nextDigit := nextIdx < len(s) && s[nextIdx] >= '0' && s[nextIdx] <= '9'
		return !(prevDigit && nextDigit)
	default:
		return false
	}
}

func isWeakClauseBoundary(r rune) bool {
	switch r {
	case '，', ',', '、', '：', ':':
		return true
	default:
		return false
	}
}

func isTrailingCloser(r rune) bool {
	switch r {
	case '”', '’', '」', '』', '）', ')', '"', '\'', '》', '】', ']':
		return true
	default:
		return false
	}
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

func buildMingRequestWithDialect(text string, rv *ResolvedCallVoice, defaultDialect string) MingRequest {
	req := buildMingRequest(text, rv)
	if req.Dialect == "" && defaultDialect != "" && !strings.EqualFold(req.MingMode, "freeform") {
		req.Dialect = strings.TrimSpace(defaultDialect)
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
