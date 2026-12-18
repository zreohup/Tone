package speech

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"tone/internal/audio"
	"tone/internal/llm"
)

const (
	// DriverLocalOmni identifies the local zero-ASR native omni-modal voice driver.
	DriverLocalOmni = "local_omni"

	OmniTransportAuto       = "auto"
	OmniTransportWSRealtime = "ws_realtime"
	OmniTransportHTTPAudio  = "http_audio"

	OmniVoiceOutAuto        = "auto"
	OmniVoiceOutNativeAudio = "native_audio"
	OmniVoiceOutHybridTTS   = "hybrid_tts"

	defaultOmniVoice          = "Chelsie"
	defaultOmniSampleRate     = 16000
	omniSampleRate24k         = 24000
	omniMaxHistoryTurns       = 24
	omniMaxSystemDirectives   = 6
	omniDefaultSilenceMS      = 500
	omniDefaultBargeMS        = 240
	omniSpeechRMSThreshDB     = -42.0
	omniMaxSpeechSamples16k   = 16000 * 30 // 30s cap per customer turn
	omniFallbackCustomerLabel = "[客户语音已原轨留存]"
	omniTagTranscript         = "【听辨】"
	omniTagReply              = "【回复】"
)

const omniTranscriptAnchorPrompt = "\n\n【输出格式要求】首行严格先输出客户原话逐字稿，再另起一行输出给客户的口语回复：\n【听辨】<客户原话逐字稿>\n【回复】<直接给客户的自然口语回复>"

// LocalOmniConfig carries normalized runtime settings for DriverLocalOmni.
type LocalOmniConfig struct {
	Transport     string // "auto" | "ws_realtime" | "http_audio"
	VoiceOut      string // "auto" | "native_audio" | "hybrid_tts"
	SampleRate    int    // 16000 | 24000
	OmniVoice     string // default "Chelsie"
	SeatName      string
	Dialect       string
	SilenceMS     int
	BargeMS       int
	HTTPClient    *http.Client
	Dialer        *net.Dialer
	ResolvedVoice *ResolvedCallVoice
}

type localOmniCfgCtxKey struct{}

// WithLocalOmniConfig attaches per-call LocalOmniConfig to ctx for LocalOmniDriver.Dial.
func WithLocalOmniConfig(ctx context.Context, cfg LocalOmniConfig) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if cfg.ResolvedVoice != nil {
		cp := *cfg.ResolvedVoice
		cfg.ResolvedVoice = &cp
	}
	return context.WithValue(ctx, localOmniCfgCtxKey{}, cfg)
}

// LocalOmniConfigFromContext retrieves per-call LocalOmniConfig attached via WithLocalOmniConfig.
func LocalOmniConfigFromContext(ctx context.Context) (LocalOmniConfig, bool) {
	if ctx == nil {
		return LocalOmniConfig{}, false
	}
	cfg, ok := ctx.Value(localOmniCfgCtxKey{}).(LocalOmniConfig)
	if !ok {
		return LocalOmniConfig{}, false
	}
	if cfg.ResolvedVoice != nil {
		cp := *cfg.ResolvedVoice
		cfg.ResolvedVoice = &cp
	}
	return cfg, true
}

// ParseLocalOmniExtra normalizes canonical extra_cfg fields for local_omni credentials.
func ParseLocalOmniExtra(extra map[string]any, baseURL string, hasCustomVoice bool) LocalOmniConfig {
	cfg := LocalOmniConfig{
		Transport:  OmniTransportAuto,
		VoiceOut:   OmniVoiceOutAuto,
		SampleRate: defaultOmniSampleRate,
		OmniVoice:  defaultOmniVoice,
		SilenceMS:  omniDefaultSilenceMS,
		BargeMS:    omniDefaultBargeMS,
	}

	if extra != nil {
		if raw := strings.ToLower(strings.TrimSpace(extraString(extra["transport"]))); raw != "" {
			switch raw {
			case OmniTransportWSRealtime, OmniTransportHTTPAudio, OmniTransportAuto:
				cfg.Transport = raw
			}
		}
		if raw := strings.ToLower(strings.TrimSpace(extraString(extra["voice_out"]))); raw != "" {
			switch raw {
			case OmniVoiceOutNativeAudio, OmniVoiceOutHybridTTS, OmniVoiceOutAuto:
				cfg.VoiceOut = raw
			}
		}
		if sr := extraInt(extra["sample_rate"]); sr == omniSampleRate24k || sr == defaultOmniSampleRate {
			cfg.SampleRate = sr
		}
		if voice := strings.TrimSpace(extraString(extra["omni_voice"])); voice != "" {
			cfg.OmniVoice = voice
		}
		if seat := strings.TrimSpace(extraString(extra["seat_name"])); seat != "" {
			cfg.SeatName = seat
		}
		if dialect := strings.TrimSpace(extraString(extra["dialect"])); dialect != "" {
			cfg.Dialect = dialect
		}
		if ms := extraInt(extra["silence_ms"]); ms > 0 {
			cfg.SilenceMS = ms
		}
		if ms := extraInt(extra["barge_ms"]); ms > 0 {
			cfg.BargeMS = ms
		}
	}

	cfg.Transport = resolveOmniTransport(cfg.Transport, baseURL)
	cfg.VoiceOut = resolveOmniVoiceOut(cfg.VoiceOut, hasCustomVoice)
	return cfg
}

func resolveOmniTransport(transport, baseURL string) string {
	switch strings.ToLower(strings.TrimSpace(transport)) {
	case OmniTransportWSRealtime:
		return OmniTransportWSRealtime
	case OmniTransportHTTPAudio:
		return OmniTransportHTTPAudio
	}
	lower := strings.ToLower(strings.TrimSpace(baseURL))
	if strings.HasPrefix(lower, "ws://") || strings.HasPrefix(lower, "wss://") || strings.Contains(lower, "/v1/realtime") {
		return OmniTransportWSRealtime
	}
	return OmniTransportHTTPAudio
}

func resolveOmniVoiceOut(voiceOut string, hasCustomVoice bool) string {
	switch strings.ToLower(strings.TrimSpace(voiceOut)) {
	case OmniVoiceOutNativeAudio:
		return OmniVoiceOutNativeAudio
	case OmniVoiceOutHybridTTS:
		return OmniVoiceOutHybridTTS
	}
	if hasCustomVoice {
		return OmniVoiceOutHybridTTS
	}
	return OmniVoiceOutNativeAudio
}

func extraString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case fmt.Stringer:
		return x.String()
	default:
		return ""
	}
}

func extraInt(v any) int {
	switch x := v.(type) {
	case int:
		return x
	case int32:
		return int(x)
	case int64:
		return int(x)
	case float64:
		return int(x)
	case float32:
		return int(x)
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return int(n)
		}
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(x)); err == nil {
			return n
		}
	}
	return 0
}

// LocalOmniDriver implements LiveDriver for zero-ASR native audio omni-modal servers
// over ws_realtime (OpenAI-Realtime duplex WS) and http_audio (multimodal SSE).
type LocalOmniDriver struct {
	cfg           LocalOmniConfig
	Qwen3         *Qwen3TTSClient
	MOSSLocal     *MOSSLocalClient
	VoxCPM        *VoxCPMClient
	Ming          *MingClient
	OpenAITTS     *OpenAISpeechClient
	VoiceResolver *VoiceResolver
	ResolvedVoice *ResolvedCallVoice
}

// NewLocalOmniDriver creates a LocalOmniDriver with optional default LocalOmniConfig.
func NewLocalOmniDriver(cfgs ...LocalOmniConfig) *LocalOmniDriver {
	d := &LocalOmniDriver{}
	if len(cfgs) > 0 {
		d.cfg = cfgs[0]
		if cfgs[0].ResolvedVoice != nil {
			cp := *cfgs[0].ResolvedVoice
			d.ResolvedVoice = &cp
		}
	}
	return d
}

// WithConfig sets default LocalOmniConfig on the driver.
func (d *LocalOmniDriver) WithConfig(cfg LocalOmniConfig) *LocalOmniDriver {
	if d != nil {
		d.cfg = cfg
	}
	return d
}

// WithHTTPClient attaches a custom HTTP client (e.g. SafeLocalOmniClient).
func (d *LocalOmniDriver) WithHTTPClient(c *http.Client) *LocalOmniDriver {
	if d != nil {
		d.cfg.HTTPClient = c
	}
	return d
}

// WithVoiceResolver attaches a VoiceResolver to resolve per-call voices at Dial time.
func (d *LocalOmniDriver) WithVoiceResolver(r *VoiceResolver) *LocalOmniDriver {
	if d != nil {
		d.VoiceResolver = r
	}
	return d
}

// WithResolvedVoice pins an already-resolved call voice for hybrid_tts synthesis.
func (d *LocalOmniDriver) WithResolvedVoice(v *ResolvedCallVoice) *LocalOmniDriver {
	if d != nil && v != nil {
		cp := *v
		d.ResolvedVoice = &cp
	}
	return d
}

func (d *LocalOmniDriver) Kind() string { return DriverLocalOmni }

func (d *LocalOmniDriver) Dial(ctx context.Context, cfg LiveConfig) (LiveSession, error) {
	if strings.TrimSpace(cfg.EndpointURL) == "" {
		return nil, ErrEndpointEmpty
	}

	omniCfg := d.mergeConfig(ctx, cfg)
	ttsCfg, hasTTS := d.buildTTSEmitConfig(ctx, cfg, omniCfg)
	if omniCfg.VoiceOut == OmniVoiceOutAuto {
		hasCustom := hasTTS || omniCfg.ResolvedVoice != nil || strings.HasPrefix(strings.TrimSpace(cfg.VoiceID), "vc_")
		omniCfg.VoiceOut = resolveOmniVoiceOut(omniCfg.VoiceOut, hasCustom)
	}
	omniCfg.Transport = resolveOmniTransport(omniCfg.Transport, cfg.EndpointURL)

	if omniCfg.Transport == OmniTransportWSRealtime {
		return dialOmniWSSession(ctx, cfg, omniCfg, ttsCfg)
	}
	return dialOmniHTTPSession(ctx, cfg, omniCfg, ttsCfg)
}

func (d *LocalOmniDriver) mergeConfig(ctx context.Context, cfg LiveConfig) LocalOmniConfig {
	out := d.cfg
	if ctxCfg, ok := LocalOmniConfigFromContext(ctx); ok {
		if strings.TrimSpace(ctxCfg.Transport) != "" {
			out.Transport = ctxCfg.Transport
		}
		if strings.TrimSpace(ctxCfg.VoiceOut) != "" {
			out.VoiceOut = ctxCfg.VoiceOut
		}
		if ctxCfg.SampleRate == defaultOmniSampleRate || ctxCfg.SampleRate == omniSampleRate24k {
			out.SampleRate = ctxCfg.SampleRate
		}
		if strings.TrimSpace(ctxCfg.OmniVoice) != "" {
			out.OmniVoice = strings.TrimSpace(ctxCfg.OmniVoice)
		}
		if strings.TrimSpace(ctxCfg.SeatName) != "" {
			out.SeatName = strings.TrimSpace(ctxCfg.SeatName)
		}
		if strings.TrimSpace(ctxCfg.Dialect) != "" {
			out.Dialect = strings.TrimSpace(ctxCfg.Dialect)
		}
		if ctxCfg.SilenceMS > 0 {
			out.SilenceMS = ctxCfg.SilenceMS
		}
		if ctxCfg.BargeMS > 0 {
			out.BargeMS = ctxCfg.BargeMS
		}
		if ctxCfg.HTTPClient != nil {
			out.HTTPClient = ctxCfg.HTTPClient
		}
		if ctxCfg.Dialer != nil {
			out.Dialer = ctxCfg.Dialer
		}
		if ctxCfg.ResolvedVoice != nil {
			cp := *ctxCfg.ResolvedVoice
			out.ResolvedVoice = &cp
		}
	}
	if out.SampleRate != defaultOmniSampleRate && out.SampleRate != omniSampleRate24k {
		out.SampleRate = defaultOmniSampleRate
	}
	if strings.TrimSpace(out.OmniVoice) == "" {
		if v := strings.TrimSpace(cfg.VoiceID); v != "" && !strings.HasPrefix(v, "vc_") {
			out.OmniVoice = v
		} else {
			out.OmniVoice = defaultOmniVoice
		}
	}
	if out.SilenceMS <= 0 {
		out.SilenceMS = omniDefaultSilenceMS
	}
	if out.BargeMS <= 0 {
		out.BargeMS = omniDefaultBargeMS
	}
	if out.Transport == "" {
		out.Transport = OmniTransportAuto
	}
	if out.VoiceOut == "" {
		out.VoiceOut = OmniVoiceOutAuto
	}
	if out.ResolvedVoice == nil && d.ResolvedVoice != nil {
		cp := *d.ResolvedVoice
		out.ResolvedVoice = &cp
	}
	return out
}

func (d *LocalOmniDriver) buildTTSEmitConfig(ctx context.Context, cfg LiveConfig, omniCfg LocalOmniConfig) (TTSEmitConfig, bool) {
	cosy := cfg.TTS
	qwen3 := d.Qwen3
	mossLocal := d.MOSSLocal
	voxcpm := d.VoxCPM
	ming := d.Ming
	openaiTTS := d.OpenAITTS
	var minimaxCred *SpeechCred
	var edition string
	httpClient := omniCfg.HTTPClient
	var secretOpener SpeechSecretOpener

	if ctxClients, ok := TTSClientsFromContext(ctx); ok {
		if ctxClients.Cosy != nil {
			cosy = ctxClients.Cosy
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
		if httpClient == nil && ctxClients.HTTPClient != nil {
			httpClient = ctxClients.HTTPClient
		}
		secretOpener = ctxClients.SecretOpener
	}

	isOnPrem := strings.EqualFold(edition, "onprem") ||
		strings.EqualFold(strings.TrimSpace(os.Getenv("TONE_NET_MODE")), "onprem")
	if isOnPrem {
		minimaxCred = nil
	}

	resolved := omniCfg.ResolvedVoice
	if resolved == nil && d.VoiceResolver != nil {
		rv := d.VoiceResolver.ResolveCallVoice(ctx, VoiceResolveInput{
			TenantID:      cfg.TenantID,
			RouteVoiceID:  cfg.VoiceID,
			TargetEngine:  DriverLocalOmni,
			CloudTTSReady: !isOnPrem && minimaxCred != nil,
			OnPrem:        isOnPrem,
		})
		if rv.EngineKind != "" || rv.SpeakerRef != "" {
			resolved = &rv
		}
	}

	ttsCfg := TTSEmitConfig{
		CallID:        cfg.CallID,
		VoiceID:       cfg.VoiceID,
		SeatName:      omniCfg.SeatName,
		Dialect:       omniCfg.Dialect,
		Cosy:          cosy,
		Qwen3:         qwen3,
		MOSSLocal:     mossLocal,
		VoxCPM:        voxcpm,
		Ming:          ming,
		OpenAITTS:     openaiTTS,
		MiniMaxCred:   minimaxCred,
		Edition:       edition,
		HTTPClient:    httpClient,
		SecretOpener:  secretOpener,
		IsOnPrem:      isOnPrem,
		ResolvedVoice: resolved,
		TurnPrefix:    "omni",
	}
	hasEngine := cosy != nil || qwen3 != nil || mossLocal != nil || voxcpm != nil || ming != nil || openaiTTS != nil || (!isOnPrem && minimaxCred != nil)
	return ttsCfg, hasEngine
}

func resolveOmniHTTPClient(omniCfg LocalOmniConfig, ttsCfg TTSEmitConfig) *http.Client {
	if omniCfg.HTTPClient != nil {
		return omniCfg.HTTPClient
	}
	if omniCfg.Dialer != nil {
		return &http.Client{
			Transport: &http.Transport{
				DialContext: omniCfg.Dialer.DialContext,
			},
		}
	}
	if ttsCfg.HTTPClient != nil {
		return ttsCfg.HTTPClient
	}
	return &http.Client{Timeout: 60 * time.Second}
}

func buildOmniHeaders(cfg LiveConfig) http.Header {
	hdr := make(http.Header)
	if len(cfg.EphemeralAuth) > 0 {
		hdr.Set("Authorization", "Bearer "+string(cfg.EphemeralAuth))
	}
	for k, v := range cfg.Headers {
		hdr.Set(k, v)
	}
	return hdr
}

func formatOpenAITools(tools []LiveToolDef) []map[string]any {
	if len(tools) == 0 {
		return nil
	}
	out := make([]map[string]any, 0, len(tools))
	for _, t := range tools {
		name := strings.TrimSpace(t.Name)
		if name == "" {
			continue
		}
		out = append(out, map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        name,
				"description": t.Description,
				"parameters":  t.Parameters,
			},
		})
	}
	return out
}

func formatRealtimeTools(tools []LiveToolDef) []map[string]any {
	if len(tools) == 0 {
		return nil
	}
	out := make([]map[string]any, 0, len(tools))
	for _, t := range tools {
		name := strings.TrimSpace(t.Name)
		if name == "" {
			continue
		}
		out = append(out, map[string]any{
			"type":        "function",
			"name":        name,
			"description": t.Description,
			"parameters":  t.Parameters,
		})
	}
	return out
}

func encodePCM16WAV(pcm []int16, sampleRate int) []byte {
	if sampleRate <= 0 {
		sampleRate = defaultOmniSampleRate
	}
	return EncodeMonoWAV(pcm, sampleRate)
}

func omniPCM16ToLEBytes(pcm []int16) []byte {
	raw := make([]byte, len(pcm)*2)
	for i, s := range pcm {
		binary.LittleEndian.PutUint16(raw[i*2:i*2+2], uint16(s))
	}
	return raw
}

func leBytesToPCM16(raw []byte) []int16 {
	n := len(raw) / 2
	if n <= 0 {
		return nil
	}
	out := make([]int16, n)
	for i := 0; i < n; i++ {
		out[i] = int16(binary.LittleEndian.Uint16(raw[i*2 : i*2+2]))
	}
	return out
}

// upsample16to24 linearly interpolates 16kHz PCM16 to 24kHz PCM16 (ratio 3:2).
func upsample16to24(in []int16) []int16 {
	if len(in) == 0 {
		return nil
	}
	outLen := (len(in) * 3) / 2
	if outLen == 0 {
		return nil
	}
	out := make([]int16, outLen)
	for i := 0; i < outLen; i++ {
		pos := float64(i) * 2.0 / 3.0
		idx := int(pos)
		frac := pos - float64(idx)
		s0 := float64(in[idx])
		s1 := s0
		if idx+1 < len(in) {
			s1 = float64(in[idx+1])
		}
		v := s0 + (s1-s0)*frac
		if v > 32767 {
			v = 32767
		} else if v < -32768 {
			v = -32768
		}
		out[i] = int16(v)
	}
	return out
}

func (s *omniWSSession) drainAudio() {
	s.emitMu.RLock()
	defer s.emitMu.RUnlock()
	if s.closed.Load() {
		return
	}
	drainAudioEvents(s.events, s.quit)
}

func (s *omniWSSession) hasActiveHybridTurn() bool {
	s.turnMu.Lock()
	active := s.turnDeltaCh != nil
	s.turnMu.Unlock()
	return active
}

func drainAudioEvents(ch chan LiveEvent, quit <-chan struct{}) {
	var keep []LiveEvent
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				return
			}
			if ev.Kind != LiveEventAudio {
				keep = append(keep, ev)
			}
		default:
			for _, ev := range keep {
				select {
				case ch <- ev:
				case <-quit:
					return
				default:
				}
			}
			return
		}
	}
}

// ============================================================================
// Mode 1: ws_realtime (OpenAI-Realtime compatible duplex WebSocket)
// ============================================================================

type omniWSSession struct {
	ws      *wsClient
	cfg     LiveConfig
	omniCfg LocalOmniConfig
	emitter *TTSEmitter

	upMu   sync.Mutex
	up8to16 *audio.UpResampler8to16

	downMu    sync.Mutex
	down16    *audio.DownResampler16to8
	down24    *audio.DownResampler24to8
	pcmCarry  []int16

	scrubberMu sync.Mutex
	scrubber   *llm.Scrubber

	turnMu      sync.Mutex
	turnCancel  context.CancelFunc
	turnDeltaCh chan string
	turnDone    chan struct{}
	activeItem  string
	activeResp  string

	events    chan LiveEvent
	emitMu    sync.RWMutex
	quit      chan struct{}
	bargeGen  atomic.Uint64
	closeOnce sync.Once
	closed    atomic.Bool
}

func dialOmniWSSession(ctx context.Context, cfg LiveConfig, omniCfg LocalOmniConfig, ttsCfg TTSEmitConfig) (*omniWSSession, error) {
	wsURL, err := normalizeOmniWSURL(cfg.EndpointURL)
	if err != nil {
		return nil, err
	}
	client := resolveOmniHTTPClient(omniCfg, ttsCfg)
	ws, err := dialWSWithClient(ctx, wsURL, buildOmniHeaders(cfg), client)
	if err != nil {
		return nil, err
	}

	s := &omniWSSession{
		ws:       ws,
		cfg:      cfg,
		omniCfg:  omniCfg,
		up8to16:  audio.NewUpResampler8to16(),
		down16:   audio.NewDownResampler16to8(),
		down24:   audio.NewDownResampler24to8(),
		scrubber: llm.NewIdentityScrubber(omniCfg.SeatName),
		events:   make(chan LiveEvent, 128),
		quit:     make(chan struct{}),
	}
	ttsCfg.Emit = s.emit
	ttsCfg.Quit = s.quit
	s.emitter = NewTTSEmitter(ttsCfg)

	modalities := []string{"text", "audio"}
	if omniCfg.VoiceOut == OmniVoiceOutHybridTTS {
		modalities = []string{"text"}
	}
	transModel := strings.TrimSpace(cfg.Model)
	if transModel == "" {
		transModel = "local-omni"
	}

	sessPayload := map[string]any{
		"modalities":          modalities,
		"instructions":        string(cfg.SystemPrompt),
		"voice":               omniCfg.OmniVoice,
		"input_audio_format":  "pcm16",
		"output_audio_format": "pcm16",
		"input_audio_transcription": map[string]any{
			"model": transModel,
		},
		"turn_detection": map[string]any{
			"type":                "server_vad",
			"threshold":           0.60,
			"prefix_padding_ms":   200,
			"silence_duration_ms": omniCfg.SilenceMS,
		},
	}
	if rtTools := formatRealtimeTools(cfg.Tools); len(rtTools) > 0 {
		sessPayload["tools"] = rtTools
	}
	if err := s.writeJSON(map[string]any{
		"type":    "session.update",
		"session": sessPayload,
	}); err != nil {
		if cErr := ws.close(); cErr != nil {
			return nil, errors.Join(err, cErr)
		}
		return nil, err
	}

	s.emit(LiveEvent{Kind: LiveEventState, State: "live"})
	go s.readLoop()
	return s, nil
}

func normalizeOmniWSURL(rawURL string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return "", err
	}
	switch strings.ToLower(u.Scheme) {
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	case "ws", "wss":
	default:
		return "", fmt.Errorf("speech: unsupported ws_realtime scheme %q", u.Scheme)
	}
	return u.String(), nil
}

func (s *omniWSSession) Kind() string { return DriverLocalOmni }

func (s *omniWSSession) writeJSON(v any) error {
	if s.closed.Load() {
		return ErrSessionClosed
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return s.ws.writeFrame(wsOpText, raw)
}

// PushAudio upsamples 8kHz PCM16 to the configured 16kHz or 24kHz sample rate
// and appends it to the realtime input audio buffer.
func (s *omniWSSession) PushAudio(pcm8k []int16) error {
	if s.closed.Load() {
		return ErrSessionClosed
	}
	if len(pcm8k) == 0 {
		return nil
	}
	pcm16 := make([]int16, len(pcm8k)*2)
	s.upMu.Lock()
	n, err := s.up8to16.Process(pcm16, pcm8k)
	s.upMu.Unlock()
	if err != nil {
		return err
	}
	return s.SendPCM16k(pcm16[:n])
}

func (s *omniWSSession) SendPCM16k(pcm16 []int16) error {
	if s.closed.Load() {
		return ErrSessionClosed
	}
	if len(pcm16) == 0 {
		return nil
	}
	payload := pcm16
	if s.omniCfg.SampleRate == omniSampleRate24k {
		payload = upsample16to24(pcm16)
	}
	return s.writeJSON(map[string]any{
		"type":  "input_audio_buffer.append",
		"audio": base64.StdEncoding.EncodeToString(omniPCM16ToLEBytes(payload)),
	})
}

func (s *omniWSSession) SendPlaybackReceipt(r PlaybackReceipt) error {
	if !r.Stopped {
		return nil
	}
	return s.CancelResponse(r.RunID, r.TurnID, r.PlayedAudioMS)
}

// BargeIn cancels the active assistant response, truncates server audio at playedMS,
// aborts any in-flight hybrid_tts turn, and drains buffered outbound audio within <15ms.
func (s *omniWSSession) BargeIn(playedMS int64) error {
	s.turnMu.Lock()
	itemID := s.activeItem
	respID := s.activeResp
	s.turnMu.Unlock()
	return s.CancelResponse(respID, itemID, playedMS)
}

func (s *omniWSSession) CancelResponse(_ string, itemID string, playedMS int64) error {
	if s.closed.Load() {
		return ErrSessionClosed
	}
	s.bargeGen.Add(1)
	s.cancelHybridTurn()
	s.emitter.Reset()

	s.scrubberMu.Lock()
	s.scrubber.Reset()
	s.scrubberMu.Unlock()

	s.downMu.Lock()
	s.down16.Reset()
	s.down24.Reset()
	s.pcmCarry = s.pcmCarry[:0]
	s.downMu.Unlock()

	s.drainAudio()

	if err := s.writeJSON(map[string]any{"type": "response.cancel"}); err != nil {
		return err
	}
	trimmedID := strings.TrimSpace(itemID)
	if trimmedID == "" {
		s.turnMu.Lock()
		trimmedID = strings.TrimSpace(s.activeItem)
		s.turnMu.Unlock()
	}
	if trimmedID == "" {
		trimmedID = "current"
	}
	if playedMS < 0 {
		playedMS = 0
	}
	return s.writeJSON(map[string]any{
		"type":          "conversation.item.truncate",
		"item_id":       trimmedID,
		"content_index": 0,
		"audio_end_ms":  playedMS,
	})
}

func (s *omniWSSession) InjectMemory(turns []MemoryTurn) error {
	if s.closed.Load() {
		return ErrSessionClosed
	}
	for _, raw := range turns {
		t, ok := normalizeMemoryTurn(raw)
		if !ok {
			continue
		}
		if err := s.writeJSON(map[string]any{
			"type": "conversation.item.create",
			"item": map[string]any{
				"type": "message",
				"role": t.Role,
				"content": []map[string]any{
					{"type": "input_text", "text": t.Text},
				},
			},
		}); err != nil {
			return err
		}
	}
	return nil
}

// SubmitToolOutput submits a function_call_output item and optionally requests a response.
func (s *omniWSSession) SubmitToolOutput(callID, output string, speak bool) error {
	return s.InjectToolResult(callID, output, speak)
}

func (s *omniWSSession) InjectToolResult(callID, output string, speak bool) error {
	if s.closed.Load() {
		return ErrSessionClosed
	}
	if err := s.writeJSON(map[string]any{
		"type": "conversation.item.create",
		"item": map[string]any{
			"type":    "function_call_output",
			"call_id": callID,
			"output":  output,
		},
	}); err != nil {
		return err
	}
	if speak {
		return s.writeJSON(map[string]any{"type": "response.create"})
	}
	return nil
}

func (s *omniWSSession) SpeakSoothing(text string) error {
	if s.closed.Load() {
		return ErrSessionClosed
	}
	clean := llm.ScrubIdentityText(strings.TrimSpace(text), s.omniCfg.SeatName)
	if clean == "" {
		return nil
	}
	if s.omniCfg.VoiceOut == OmniVoiceOutHybridTTS {
		s.cancelHybridTurn()
		ctx, cancel := context.WithCancel(context.Background())
		s.turnMu.Lock()
		s.turnCancel = cancel
		s.turnMu.Unlock()
		go func() {
			defer cancel()
			if err := s.emitter.EmitText(ctx, clean); err != nil && ctx.Err() == nil {
				slog.Warn("omni_ws_soothing_tts_error", "call_id", s.cfg.CallID, "err", err)
			}
		}()
		return nil
	}
	return s.writeJSON(map[string]any{
		"type": "response.create",
		"response": map[string]any{
			"modalities":   []string{"audio", "text"},
			"instructions": clean,
		},
	})
}

func (s *omniWSSession) Events() <-chan LiveEvent { return s.events }

func (s *omniWSSession) Close() error {
	var err error
	s.closeOnce.Do(func() {
		s.closed.Store(true)
		close(s.quit)
		s.cancelHybridTurn()
		s.emitter.Reset()
		err = s.ws.close()
	})
	return err
}

func (s *omniWSSession) emit(ev LiveEvent) {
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

func (s *omniWSSession) ensureHybridTurn() chan string {
	s.turnMu.Lock()
	defer s.turnMu.Unlock()
	if s.turnDeltaCh != nil {
		return s.turnDeltaCh
	}
	ctx, cancel := context.WithCancel(context.Background())
	ch := make(chan string, 64)
	done := make(chan struct{})
	s.turnCancel = cancel
	s.turnDeltaCh = ch
	s.turnDone = done
	go func() {
		defer close(done)
		defer cancel()
		for delta := range ch {
			if ctx.Err() != nil {
				return
			}
			if err := s.emitter.PushText(ctx, delta); err != nil {
				return
			}
		}
		if ctx.Err() == nil {
			if err := s.emitter.Flush(ctx); err != nil && ctx.Err() == nil {
				slog.Warn("omni_ws_hybrid_flush_error", "call_id", s.cfg.CallID, "err", err)
			}
		}
	}()
	return ch
}

func (s *omniWSSession) finishHybridTurn() {
	s.turnMu.Lock()
	ch := s.turnDeltaCh
	s.turnDeltaCh = nil
	s.turnMu.Unlock()
	if ch != nil {
		close(ch)
	}
}

func (s *omniWSSession) cancelHybridTurn() {
	s.turnMu.Lock()
	cancel := s.turnCancel
	ch := s.turnDeltaCh
	s.turnCancel = nil
	s.turnDeltaCh = nil
	s.turnDone = nil
	s.turnMu.Unlock()
	if cancel != nil {
		cancel()
	}
	if ch != nil {
		close(ch)
	}
}

func (s *omniWSSession) pushHybridDelta(delta string) {
	if delta == "" {
		return
	}
	ch := s.ensureHybridTurn()
	select {
	case ch <- delta:
	case <-s.quit:
	}
}

func (s *omniWSSession) readLoop() {
	defer func() {
		s.cancelHybridTurn()
		s.emitMu.Lock()
		s.closed.Store(true)
		close(s.events)
		s.emitMu.Unlock()
	}()

	for {
		op, payload, err := s.ws.readFrame()
		if err != nil {
			if !s.closed.Load() {
				s.emit(LiveEvent{Kind: LiveEventError, Err: err})
			}
			return
		}
		if op == wsOpClose {
			s.emit(LiveEvent{Kind: LiveEventState, State: "closed"})
			return
		}
		if op != wsOpText {
			continue
		}

		var msg struct {
			Type       string          `json:"type"`
			ResponseID string          `json:"response_id"`
			ItemID     string          `json:"item_id"`
			Delta      string          `json:"delta"`
			Transcript string          `json:"transcript"`
			Text       string          `json:"text"`
			SampleRate int             `json:"sample_rate"`
			CallID     string          `json:"call_id"`
			Name       string          `json:"name"`
			Arguments  json.RawMessage `json:"arguments"`
			Response   struct {
				ID string `json:"id"`
			} `json:"response"`
			Item struct {
				ID string `json:"id"`
			} `json:"item"`
		}
		if jErr := json.Unmarshal(payload, &msg); jErr != nil {
			continue
		}

		if id := strings.TrimSpace(msg.ItemID); id != "" {
			s.turnMu.Lock()
			s.activeItem = id
			s.turnMu.Unlock()
		} else if id := strings.TrimSpace(msg.Item.ID); id != "" {
			s.turnMu.Lock()
			s.activeItem = id
			s.turnMu.Unlock()
		}
		if rid := strings.TrimSpace(msg.ResponseID); rid != "" {
			s.turnMu.Lock()
			s.activeResp = rid
			s.turnMu.Unlock()
		} else if rid := strings.TrimSpace(msg.Response.ID); rid != "" {
			s.turnMu.Lock()
			s.activeResp = rid
			s.turnMu.Unlock()
		}

		switch msg.Type {
		case "conversation.item.input_audio_transcription.completed", "input_transcript":
			txt := strings.TrimSpace(msg.Transcript)
			if txt == "" {
				txt = strings.TrimSpace(msg.Text)
			}
			if txt == "" {
				txt = strings.TrimSpace(msg.Delta)
			}
			if txt != "" {
				s.emit(LiveEvent{
					Kind:    LiveEventTranscript,
					Text:    txt,
					Channel: 1,
					Final:   true,
					TurnID:  msg.ItemID,
				})
			}

		case "response.audio.delta":
			if s.omniCfg.VoiceOut != OmniVoiceOutNativeAudio {
				continue
			}
			gen := s.bargeGen.Load()
			raw, dErr := base64.StdEncoding.DecodeString(msg.Delta)
			if dErr != nil || len(raw) < 4 {
				continue
			}
			sr := msg.SampleRate
			if sr != defaultOmniSampleRate && sr != omniSampleRate24k {
				sr = s.omniCfg.SampleRate
			}
			pcm8 := s.downsampleNativePCM(raw, sr)
			if len(pcm8) > 0 && s.bargeGen.Load() == gen {
				s.emit(LiveEvent{
					Kind:   LiveEventAudio,
					PCM8k:  pcm8,
					RunID:  msg.ResponseID,
					TurnID: msg.ItemID,
				})
			}

		case "response.audio_transcript.delta", "response.text.delta":
			if s.omniCfg.VoiceOut == OmniVoiceOutHybridTTS {
				s.pushHybridDelta(msg.Delta)
				continue
			}
			if msg.Delta != "" {
				s.scrubberMu.Lock()
				clean := s.scrubber.Push(msg.Delta)
				s.scrubberMu.Unlock()
				if clean != "" {
					s.emit(LiveEvent{
						Kind:    LiveEventTranscript,
						Text:    clean,
						Channel: 0,
						Final:   false,
						RunID:   msg.ResponseID,
						TurnID:  msg.ItemID,
					})
				}
			}

		case "response.audio_transcript.done", "response.text.done":
			if s.omniCfg.VoiceOut == OmniVoiceOutHybridTTS {
				if !s.hasActiveHybridTurn() {
					if msg.Transcript != "" {
						s.pushHybridDelta(msg.Transcript)
					} else if msg.Text != "" {
						s.pushHybridDelta(msg.Text)
					}
				}
				s.finishHybridTurn()
				continue
			}
			full := strings.TrimSpace(msg.Transcript)
			if full == "" {
				full = strings.TrimSpace(msg.Text)
			}
			s.scrubberMu.Lock()
			tail := s.scrubber.Flush()
			s.scrubber.Reset()
			s.scrubberMu.Unlock()
			var clean string
			if full != "" {
				clean = strings.TrimSpace(llm.ScrubIdentityText(full, s.omniCfg.SeatName))
			} else {
				clean = strings.TrimSpace(tail)
			}
			if clean != "" {
				s.emit(LiveEvent{
					Kind:    LiveEventTranscript,
					Text:    clean,
					Channel: 0,
					Final:   true,
					RunID:   msg.ResponseID,
					TurnID:  msg.ItemID,
				})
			}

		case "response.done":
			if s.omniCfg.VoiceOut == OmniVoiceOutHybridTTS {
				s.finishHybridTurn()
			}

		case "input_audio_buffer.speech_started":
			s.emit(LiveEvent{Kind: LiveEventBargeIn})

		case "response.function_call_arguments.done":
			s.emit(LiveEvent{
				Kind:       LiveEventToolCall,
				ToolCallID: msg.CallID,
				ToolName:   msg.Name,
				ToolArgs:   msg.Arguments,
			})
		}
	}
}

func (s *omniWSSession) downsampleNativePCM(raw []byte, sampleRate int) []int16 {
	samples := leBytesToPCM16(raw)
	if len(samples) == 0 {
		return nil
	}
	s.downMu.Lock()
	defer s.downMu.Unlock()
	if len(s.pcmCarry) > 0 {
		combined := make([]int16, len(s.pcmCarry)+len(samples))
		copy(combined, s.pcmCarry)
		copy(combined[len(s.pcmCarry):], samples)
		samples = combined
		s.pcmCarry = s.pcmCarry[:0]
	}

	if sampleRate == omniSampleRate24k {
		rem := len(samples) % 3
		if rem > 0 {
			s.pcmCarry = append(s.pcmCarry[:0], samples[len(samples)-rem:]...)
			samples = samples[:len(samples)-rem]
		}
		if len(samples) == 0 {
			return nil
		}
		out := make([]int16, len(samples)/3)
		n, err := s.down24.Process(out, samples)
		if err != nil {
			return nil
		}
		return out[:n]
	}

	rem := len(samples) % 2
	if rem > 0 {
		s.pcmCarry = append(s.pcmCarry[:0], samples[len(samples)-rem:]...)
		samples = samples[:len(samples)-rem]
	}
	if len(samples) == 0 {
		return nil
	}
	out := make([]int16, len(samples)/2)
	n, err := s.down16.Process(out, samples)
	if err != nil {
		return nil
	}
	return out[:n]
}

// ============================================================================
// Mode 2: http_audio (Zero-ASR multimodal POST /v1/chat/completions SSE)
// ============================================================================

type omniHTTPSession struct {
	cfg         LiveConfig
	omniCfg     LocalOmniConfig
	endpointURL string
	httpClient  *http.Client
	emitter     *TTSEmitter

	upMu    sync.Mutex
	up8to16 *audio.UpResampler8to16

	downMu   sync.Mutex
	down16   *audio.DownResampler16to8
	down24   *audio.DownResampler24to8
	pcmCarry []int16

	vadMu      sync.Mutex
	speechBuf  []int16
	inSpeech   bool
	silenceMS  int
	voicedMS   int
	turnCancel context.CancelFunc
	turnActive bool

	histMu  sync.Mutex
	history []MemoryTurn

	events    chan LiveEvent
	emitMu    sync.RWMutex
	quit      chan struct{}
	bargeGen  atomic.Uint64
	turnSeq   atomic.Uint64
	closeOnce sync.Once
	closed    atomic.Bool
}

func dialOmniHTTPSession(_ context.Context, cfg LiveConfig, omniCfg LocalOmniConfig, ttsCfg TTSEmitConfig) (*omniHTTPSession, error) {
	endpoint := normalizeOmniChatURL(cfg.EndpointURL)
	if endpoint == "" {
		return nil, ErrEndpointEmpty
	}
	client := resolveOmniHTTPClient(omniCfg, ttsCfg)
	s := &omniHTTPSession{
		cfg:         cfg,
		omniCfg:     omniCfg,
		endpointURL: endpoint,
		httpClient:  client,
		up8to16:     audio.NewUpResampler8to16(),
		down16:      audio.NewDownResampler16to8(),
		down24:      audio.NewDownResampler24to8(),
		events:      make(chan LiveEvent, 128),
		quit:        make(chan struct{}),
	}
	ttsCfg.Emit = s.emit
	ttsCfg.Quit = s.quit
	s.emitter = NewTTSEmitter(ttsCfg)
	s.emit(LiveEvent{Kind: LiveEventState, State: "live"})
	return s, nil
}

func normalizeOmniChatURL(rawURL string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(rawURL), "/")
	if trimmed == "" {
		return ""
	}
	lower := strings.ToLower(trimmed)
	if strings.HasSuffix(lower, "/chat/completions") {
		return trimmed
	}
	if strings.HasSuffix(lower, "/v1") {
		return trimmed + "/chat/completions"
	}
	return trimmed + "/v1/chat/completions"
}

func (s *omniHTTPSession) Kind() string { return DriverLocalOmni }

// PushAudio upsamples 8kHz PCM16 to 16kHz and feeds the local VAD endpointing buffer.
func (s *omniHTTPSession) PushAudio(pcm8k []int16) error {
	if s.closed.Load() {
		return ErrSessionClosed
	}
	if len(pcm8k) == 0 {
		return nil
	}
	pcm16 := make([]int16, len(pcm8k)*2)
	s.upMu.Lock()
	n, err := s.up8to16.Process(pcm16, pcm8k)
	s.upMu.Unlock()
	if err != nil {
		return err
	}
	return s.SendPCM16k(pcm16[:n])
}

func (s *omniHTTPSession) SendPCM16k(pcm16 []int16) error {
	if s.closed.Load() {
		return ErrSessionClosed
	}
	if len(pcm16) == 0 {
		return nil
	}

	rmsDB := FrameRMSDB(pcm16)
	isVoiced := rmsDB >= omniSpeechRMSThreshDB
	frameMS := (len(pcm16) * 1000) / defaultOmniSampleRate
	if frameMS <= 0 {
		frameMS = 10
	}

	var triggerBarge bool
	var flushPCM []int16

	s.vadMu.Lock()
	if isVoiced {
		s.inSpeech = true
		s.silenceMS = 0
		s.voicedMS += frameMS
		if len(s.speechBuf)+len(pcm16) <= omniMaxSpeechSamples16k {
			s.speechBuf = append(s.speechBuf, pcm16...)
		}
		if s.turnActive && s.voicedMS >= s.omniCfg.BargeMS {
			triggerBarge = true
		}
	} else if s.inSpeech {
		if len(s.speechBuf)+len(pcm16) <= omniMaxSpeechSamples16k {
			s.speechBuf = append(s.speechBuf, pcm16...)
		}
		s.silenceMS += frameMS
		if s.silenceMS >= s.omniCfg.SilenceMS {
			flushPCM = s.speechBuf
			s.speechBuf = nil
			s.inSpeech = false
			s.silenceMS = 0
			s.voicedMS = 0
		}
	}
	s.vadMu.Unlock()

	if triggerBarge {
		_ = s.BargeIn(0)
		s.emit(LiveEvent{Kind: LiveEventBargeIn})
	}
	if len(flushPCM) > 0 {
		go s.runAudioTurn(flushPCM)
	}
	return nil
}

func (s *omniHTTPSession) SendPlaybackReceipt(r PlaybackReceipt) error {
	if !r.Stopped {
		return nil
	}
	return s.CancelResponse(r.RunID, r.TurnID, r.PlayedAudioMS)
}

// BargeIn cancels the active multimodal SSE turn and resets TTSEmitter within <15ms.
func (s *omniHTTPSession) BargeIn(playedMS int64) error {
	return s.CancelResponse("", "", playedMS)
}

func (s *omniHTTPSession) CancelResponse(_ string, _ string, _ int64) error {
	if s.closed.Load() {
		return ErrSessionClosed
	}
	s.bargeGen.Add(1)
	s.vadMu.Lock()
	cancel := s.turnCancel
	s.turnCancel = nil
	s.turnActive = false
	s.vadMu.Unlock()

	if cancel != nil {
		cancel()
	}
	s.emitter.Reset()

	s.downMu.Lock()
	s.down16.Reset()
	s.down24.Reset()
	s.pcmCarry = s.pcmCarry[:0]
	s.downMu.Unlock()

	s.drainAudio()
	return nil
}

func (s *omniHTTPSession) InjectMemory(turns []MemoryTurn) error {
	if s.closed.Load() {
		return ErrSessionClosed
	}
	s.appendHistory(turns...)
	return nil
}

// SubmitToolOutput records a tool output and optionally speaks a follow-up turn.
func (s *omniHTTPSession) SubmitToolOutput(callID, output string, speak bool) error {
	return s.InjectToolResult(callID, output, speak)
}

func (s *omniHTTPSession) InjectToolResult(callID, output string, speak bool) error {
	if s.closed.Load() {
		return ErrSessionClosed
	}
	trimmed := strings.TrimSpace(output)
	if trimmed != "" {
		s.appendHistory(MemoryTurn{
			Role: "system",
			Text: fmt.Sprintf("[工具回执 %s] %s", strings.TrimSpace(callID), trimmed),
			At:   time.Now().UTC(),
		})
	}
	if !speak || trimmed == "" {
		return nil
	}
	return s.SpeakSoothing(trimmed)
}

func (s *omniHTTPSession) SpeakSoothing(text string) error {
	if s.closed.Load() {
		return ErrSessionClosed
	}
	clean := llm.ScrubIdentityText(strings.TrimSpace(text), s.omniCfg.SeatName)
	if clean == "" {
		return nil
	}
	turnCtx, turnCancel := s.startTurnContext()
	go func() {
		defer s.endTurnContext(turnCancel)
		if err := s.emitter.EmitText(turnCtx, clean); err != nil && turnCtx.Err() == nil {
			slog.Warn("omni_http_soothing_tts_error", "call_id", s.cfg.CallID, "err", err)
		}
	}()
	return nil
}

func (s *omniHTTPSession) Events() <-chan LiveEvent { return s.events }

func (s *omniHTTPSession) Close() error {
	s.closeOnce.Do(func() {
		s.closed.Store(true)
		close(s.quit)
		s.vadMu.Lock()
		cancel := s.turnCancel
		s.turnCancel = nil
		s.turnActive = false
		s.vadMu.Unlock()
		if cancel != nil {
			cancel()
		}
		s.emitter.Reset()
		s.emitMu.Lock()
		close(s.events)
		s.emitMu.Unlock()
	})
	return nil
}

func (s *omniHTTPSession) drainAudio() {
	s.emitMu.RLock()
	defer s.emitMu.RUnlock()
	if s.closed.Load() {
		return
	}
	drainAudioEvents(s.events, s.quit)
}

func (s *omniHTTPSession) emit(ev LiveEvent) {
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

func (s *omniHTTPSession) startTurnContext() (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	s.vadMu.Lock()
	prev := s.turnCancel
	s.turnCancel = cancel
	s.turnActive = true
	s.vadMu.Unlock()
	if prev != nil {
		prev()
	}
	return ctx, cancel
}

func (s *omniHTTPSession) endTurnContext(cancel context.CancelFunc) {
	cancel()
	s.vadMu.Lock()
	s.turnActive = false
	s.vadMu.Unlock()
}

func (s *omniHTTPSession) appendHistory(turns ...MemoryTurn) {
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

func (s *omniHTTPSession) trimHistoryLocked() {
	if len(s.history) <= omniMaxHistoryTurns {
		return
	}
	keep := make([]bool, len(s.history))
	kept := 0
	sysKept := 0
	for i := len(s.history) - 1; i >= 0 && sysKept < omniMaxSystemDirectives; i-- {
		if s.history[i].Role == "system" {
			keep[i] = true
			kept++
			sysKept++
		}
	}
	for i := len(s.history) - 1; i >= 0 && kept < omniMaxHistoryTurns; i-- {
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

func (s *omniHTTPSession) snapshotHistory() []MemoryTurn {
	s.histMu.Lock()
	defer s.histMu.Unlock()
	if len(s.history) == 0 {
		return nil
	}
	cp := make([]MemoryTurn, len(s.history))
	copy(cp, s.history)
	return cp
}

func (s *omniHTTPSession) runAudioTurn(pcm16k []int16) {
	if s.closed.Load() || len(pcm16k) == 0 {
		return
	}
	turnCtx, turnCancel := s.startTurnContext()
	defer s.endTurnContext(turnCancel)

	gen := s.bargeGen.Load()
	turnID := fmt.Sprintf("omni_http_%d", s.turnSeq.Add(1))
	wavBytes := encodePCM16WAV(pcm16k, defaultOmniSampleRate)
	b64WAV := base64.StdEncoding.EncodeToString(wavBytes)

	messages := make([]map[string]any, 0, omniMaxHistoryTurns+2)
	sysPrompt := strings.TrimSpace(string(s.cfg.SystemPrompt)) + omniTranscriptAnchorPrompt
	messages = append(messages, map[string]any{
		"role":    "system",
		"content": sysPrompt,
	})
	for _, h := range s.snapshotHistory() {
		messages = append(messages, map[string]any{
			"role":    h.Role,
			"content": h.Text,
		})
	}
	messages = append(messages, map[string]any{
		"role": "user",
		"content": []map[string]any{
			{
				"type": "input_audio",
				"input_audio": map[string]any{
					"data":   b64WAV,
					"format": "wav",
				},
			},
		},
	})

	model := strings.TrimSpace(s.cfg.Model)
	if model == "" {
		model = "local-omni"
	}
	bodyMap := map[string]any{
		"model":            model,
		"stream":           true,
		"messages":         messages,
		"reasoning_effort": "none",
		"chat_template_kwargs": map[string]any{
			"enable_thinking": false,
		},
	}
	if s.omniCfg.VoiceOut == OmniVoiceOutNativeAudio {
		bodyMap["modalities"] = []string{"text", "audio"}
		bodyMap["audio"] = map[string]any{
			"voice":  s.omniCfg.OmniVoice,
			"format": "pcm16",
		}
	}
	if openTools := formatOpenAITools(s.cfg.Tools); len(openTools) > 0 {
		bodyMap["tools"] = openTools
	}

	rawBody, err := json.Marshal(bodyMap)
	if err != nil {
		s.emit(LiveEvent{Kind: LiveEventError, Err: err})
		return
	}

	req, err := http.NewRequestWithContext(turnCtx, http.MethodPost, s.endpointURL, bytes.NewReader(rawBody))
	if err != nil {
		s.emit(LiveEvent{Kind: LiveEventError, Err: err})
		return
	}
	req.Header = buildOmniHeaders(s.cfg)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")

	resp, err := s.httpClient.Do(req)
	if err != nil {
		if turnCtx.Err() == nil && !s.closed.Load() {
			s.emit(LiveEvent{Kind: LiveEventError, Err: err})
		}
		return
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errSnippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		if turnCtx.Err() == nil && !s.closed.Load() {
			s.emit(LiveEvent{
				Kind: LiveEventError,
				Err:  fmt.Errorf("speech: local_omni http_audio status %d: %s", resp.StatusCode, strings.TrimSpace(string(errSnippet))),
			})
		}
		return
	}

	s.consumeSSE(turnCtx, resp.Body, turnID, gen)
}

type omniParseState int

const (
	omniParseInit omniParseState = iota
	omniParseTranscript
	omniParseReply
)

type omniSSEToolAcc struct {
	ID   string
	Name string
	Args strings.Builder
}

func (s *omniHTTPSession) consumeSSE(ctx context.Context, body io.Reader, turnID string, gen uint64) {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

	state := omniParseInit
	var buf strings.Builder
	var customerText string
	customerEmitted := false

	var replyBuilder strings.Builder
	nativeScrubber := llm.NewIdentityScrubber(s.omniCfg.SeatName)
	toolCalls := make(map[int]*omniSSEToolAcc)

	emitCustomer := func(text string) {
		if customerEmitted {
			return
		}
		clean := strings.TrimSpace(text)
		if clean == "" {
			clean = omniFallbackCustomerLabel
		}
		customerText = clean
		customerEmitted = true
		s.emit(LiveEvent{
			Kind:    LiveEventTranscript,
			Text:    clean,
			Channel: 1,
			Final:   true,
			RunID:   turnID,
			TurnID:  turnID,
		})
	}

	pushReply := func(delta string) bool {
		if delta == "" {
			return true
		}
		if ctx.Err() != nil || s.bargeGen.Load() != gen {
			return false
		}
		if s.omniCfg.VoiceOut == OmniVoiceOutHybridTTS {
			if err := s.emitter.PushText(ctx, delta); err != nil {
				return false
			}
			replyBuilder.WriteString(delta)
			return true
		}
		if clean := nativeScrubber.Push(delta); clean != "" {
			replyBuilder.WriteString(clean)
		}
		return true
	}

	processTextChunk := func(chunk string) bool {
		if chunk == "" {
			return true
		}
		if state == omniParseReply {
			return pushReply(chunk)
		}

		buf.WriteString(chunk)
		for {
			cur := buf.String()
			if state == omniParseInit {
				trimmed := strings.TrimLeft(cur, " \t\r\n")
				if trimmed == "" {
					return true
				}
				if strings.HasPrefix(trimmed, omniTagTranscript) {
					rest := trimmed[len(omniTagTranscript):]
					buf.Reset()
					buf.WriteString(rest)
					state = omniParseTranscript
					continue
				}
				if strings.HasPrefix(trimmed, omniTagReply) {
					emitCustomer("")
					rest := trimmed[len(omniTagReply):]
					buf.Reset()
					state = omniParseReply
					return pushReply(rest)
				}
				if isTagPrefix(trimmed, omniTagTranscript) || isTagPrefix(trimmed, omniTagReply) {
					return true
				}
				emitCustomer("")
				buf.Reset()
				state = omniParseReply
				return pushReply(trimmed)
			}

			if state == omniParseTranscript {
				if idx := strings.Index(cur, omniTagReply); idx >= 0 {
					emitCustomer(cur[:idx])
					rest := cur[idx+len(omniTagReply):]
					buf.Reset()
					state = omniParseReply
					return pushReply(rest)
				}
				if nl := strings.IndexByte(cur, '\n'); nl >= 0 {
					after := strings.TrimLeft(cur[nl+1:], " \t\r\n")
					if after == "" {
						return true
					}
					if strings.HasPrefix(after, omniTagReply) {
						emitCustomer(cur[:nl])
						rest := after[len(omniTagReply):]
						buf.Reset()
						state = omniParseReply
						return pushReply(rest)
					}
					if isTagPrefix(after, omniTagReply) {
						return true
					}
					emitCustomer(cur[:nl])
					buf.Reset()
					state = omniParseReply
					return pushReply(after)
				}
				return true
			}
			return true
		}
	}

	for scanner.Scan() {
		if ctx.Err() != nil || s.bargeGen.Load() != gen {
			return
		}
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, ":") {
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" {
			continue
		}
		if data == "[DONE]" {
			break
		}

		var chunk struct {
			XInputTranscript string `json:"x_input_transcript"`
			InputTranscript  string `json:"input_transcript"`
			Audio            *struct {
				Transcript string `json:"transcript"`
				Data       string `json:"data"`
				SampleRate int    `json:"sample_rate"`
			} `json:"audio"`
			Choices []struct {
				Delta struct {
					Content          string `json:"content"`
					XInputTranscript string `json:"x_input_transcript"`
					Audio            *struct {
						Transcript string `json:"transcript"`
						Data       string `json:"data"`
						SampleRate int    `json:"sample_rate"`
					} `json:"audio"`
					ToolCalls []struct {
						Index    int    `json:"index"`
						ID       string `json:"id"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			continue
		}

		if ext := omniFirstNonEmpty(chunk.XInputTranscript, chunk.InputTranscript); ext != "" {
			emitCustomer(ext)
		}
		if chunk.Audio != nil && strings.TrimSpace(chunk.Audio.Transcript) != "" && !customerEmitted {
			emitCustomer(chunk.Audio.Transcript)
		}

		for _, ch := range chunk.Choices {
			if ext := strings.TrimSpace(ch.Delta.XInputTranscript); ext != "" {
				emitCustomer(ext)
			}
			if ch.Delta.Audio != nil {
				if tr := strings.TrimSpace(ch.Delta.Audio.Transcript); tr != "" {
					if !customerEmitted && strings.HasPrefix(tr, omniTagTranscript) {
						if !processTextChunk(tr) {
							return
						}
					} else if s.omniCfg.VoiceOut == OmniVoiceOutNativeAudio {
						if !processTextChunk(tr) {
							return
						}
					} else if !customerEmitted {
						emitCustomer(tr)
					}
				}
				if ch.Delta.Audio.Data != "" && s.omniCfg.VoiceOut == OmniVoiceOutNativeAudio {
					if raw, dErr := base64.StdEncoding.DecodeString(ch.Delta.Audio.Data); dErr == nil && len(raw) > 0 {
						pcm8 := s.downsampleHTTPNativeAudio(raw, ch.Delta.Audio.SampleRate)
						if len(pcm8) > 0 && ctx.Err() == nil && s.bargeGen.Load() == gen {
							s.emit(LiveEvent{
								Kind:   LiveEventAudio,
								PCM8k:  pcm8,
								RunID:  turnID,
								TurnID: turnID,
							})
						}
					}
				}
			}
			if ch.Delta.Content != "" {
				if !processTextChunk(ch.Delta.Content) {
					return
				}
			}
			for _, tc := range ch.Delta.ToolCalls {
				acc, ok := toolCalls[tc.Index]
				if !ok {
					acc = &omniSSEToolAcc{}
					toolCalls[tc.Index] = acc
				}
				if tc.ID != "" {
					acc.ID = tc.ID
				}
				if tc.Function.Name != "" {
					acc.Name = tc.Function.Name
				}
				if tc.Function.Arguments != "" {
					acc.Args.WriteString(tc.Function.Arguments)
				}
			}
		}
	}

	if ctx.Err() != nil || s.bargeGen.Load() != gen {
		return
	}

	// Finalize any remaining buffered text.
	rem := strings.TrimSpace(buf.String())
	switch state {
	case omniParseTranscript:
		emitCustomer(rem)
	case omniParseInit:
		emitCustomer("")
		if rem != "" {
			_ = pushReply(rem)
		}
	case omniParseReply:
		emitCustomer("")
	}

	if s.omniCfg.VoiceOut == OmniVoiceOutHybridTTS {
		if err := s.emitter.Flush(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("omni_http_hybrid_flush_error", "call_id", s.cfg.CallID, "err", err)
		}
	} else {
		if tail := nativeScrubber.Flush(); tail != "" {
			replyBuilder.WriteString(tail)
		}
		if cleanReply := strings.TrimSpace(replyBuilder.String()); cleanReply != "" {
			s.emit(LiveEvent{
				Kind:    LiveEventTranscript,
				Text:    cleanReply,
				Channel: 0,
				Final:   true,
				RunID:   turnID,
				TurnID:  turnID,
			})
		}
	}

	if len(toolCalls) > 0 {
		for idx := 0; idx < len(toolCalls); idx++ {
			tc, ok := toolCalls[idx]
			if !ok || strings.TrimSpace(tc.Name) == "" {
				continue
			}
			argsRaw := strings.TrimSpace(tc.Args.String())
			if argsRaw == "" {
				argsRaw = "{}"
			}
			s.emit(LiveEvent{
				Kind:       LiveEventToolCall,
				ToolCallID: tc.ID,
				ToolName:   tc.Name,
				ToolArgs:   json.RawMessage(argsRaw),
				RunID:      turnID,
				TurnID:     turnID,
			})
		}
	}

	now := time.Now().UTC()
	if customerText != "" {
		s.appendHistory(MemoryTurn{Role: "user", Text: customerText, At: now})
	}
	if replyText := strings.TrimSpace(llm.ScrubIdentityText(replyBuilder.String(), s.omniCfg.SeatName)); replyText != "" {
		s.appendHistory(MemoryTurn{Role: "assistant", Text: replyText, At: now})
	}
}

func (s *omniHTTPSession) downsampleHTTPNativeAudio(raw []byte, hintRate int) []int16 {
	sr := hintRate
	pcmBytes := raw
	if len(raw) >= 44 && string(raw[:4]) == "RIFF" && string(raw[8:12]) == "WAVE" {
		if parsed, wavRate, ok := decodeSimpleMonoWAV(raw); ok {
			pcmBytes = parsed
			sr = wavRate
		}
	}
	if sr != defaultOmniSampleRate && sr != omniSampleRate24k && sr != 8000 {
		sr = s.omniCfg.SampleRate
	}
	samples := leBytesToPCM16(pcmBytes)
	if len(samples) == 0 {
		return nil
	}
	if sr == 8000 {
		return samples
	}

	s.downMu.Lock()
	defer s.downMu.Unlock()
	if len(s.pcmCarry) > 0 {
		combined := make([]int16, len(s.pcmCarry)+len(samples))
		copy(combined, s.pcmCarry)
		copy(combined[len(s.pcmCarry):], samples)
		samples = combined
		s.pcmCarry = s.pcmCarry[:0]
	}

	if sr == omniSampleRate24k {
		rem := len(samples) % 3
		if rem > 0 {
			s.pcmCarry = append(s.pcmCarry[:0], samples[len(samples)-rem:]...)
			samples = samples[:len(samples)-rem]
		}
		if len(samples) == 0 {
			return nil
		}
		out := make([]int16, len(samples)/3)
		n, err := s.down24.Process(out, samples)
		if err != nil {
			return nil
		}
		return out[:n]
	}

	rem := len(samples) % 2
	if rem > 0 {
		s.pcmCarry = append(s.pcmCarry[:0], samples[len(samples)-rem:]...)
		samples = samples[:len(samples)-rem]
	}
	if len(samples) == 0 {
		return nil
	}
	out := make([]int16, len(samples)/2)
	n, err := s.down16.Process(out, samples)
	if err != nil {
		return nil
	}
	return out[:n]
}

func decodeSimpleMonoWAV(wav []byte) ([]byte, int, bool) {
	if len(wav) < 44 || string(wav[:4]) != "RIFF" || string(wav[8:12]) != "WAVE" {
		return nil, 0, false
	}
	sampleRate := int(binary.LittleEndian.Uint32(wav[24:28]))
	pos := 12
	for pos+8 <= len(wav) {
		chunkID := string(wav[pos : pos+4])
		chunkSize := int(binary.LittleEndian.Uint32(wav[pos+4 : pos+8]))
		pos += 8
		if chunkID == "data" {
			end := pos + chunkSize
			if end > len(wav) {
				end = len(wav)
			}
			return wav[pos:end], sampleRate, true
		}
		pos += chunkSize
		if chunkSize%2 == 1 {
			pos++
		}
	}
	return nil, 0, false
}

func isTagPrefix(s, tag string) bool {
	if s == "" || len(s) >= len(tag) {
		return false
	}
	if !utf8.ValidString(s) {
		return false
	}
	return strings.HasPrefix(tag, s)
}

func omniFirstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}
