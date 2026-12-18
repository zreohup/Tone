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
	"net/http"
	"strings"
	"time"

	"tone/internal/audio"
)

const (
	EngineLocalMing      = "local_ming"
	mingDefaultModel     = "inclusionAI/Ming-3.0-tts"
	mingMoEModel         = "inclusionAI/Ming-3.0-tts-MoE-tiny"
	mingNativeSampleRate = 44100
	mingOutputSampleRate = 24000
	mingDefaultTimeout   = 30 * time.Second
	mingMaxBodyBytes     = 64 << 20
	mingChunk44kBytes    = 8820 // 4410 samples @ 44.1kHz (100ms, exact 30*147 -> 2400 samples @ 24kHz)
)

var (
	ErrMingTTS          = errors.New("speech: ming tts error")
	ErrMingModeConflict = errors.New("speech: ming freeform mode conflicts with voice_design, preset speaker, or emotion/dialect attributes")
)

// MingRequest configures a streaming or batch Ming-3.0-tts synthesis call.
type MingRequest struct {
	Text        string `json:"text"`
	SpeakerRef  string `json:"speaker_ref,omitempty"`
	VoicePrompt string `json:"voice_prompt,omitempty"`
	Model       string `json:"model,omitempty"`
	MingMode    string `json:"ming_mode,omitempty"`
	Emotion     string `json:"emotion,omitempty"`
	Dialect     string `json:"dialect,omitempty"`
	RefAudioWAV []byte `json:"-"`
	RefText     string `json:"ref_text,omitempty"`
	Stream      bool   `json:"stream,omitempty"`
}

// ValidateMingRequest enforces Ming-3.0 director freeform mode mutual exclusion.
// Freeform mode supports 14 paralinguistic tags (e.g. breath, laugh, sigh) and
// conflicts with voice_design, preset speaker, emotion, or dialect fields.
func ValidateMingRequest(req MingRequest) error {
	if !strings.EqualFold(strings.TrimSpace(req.MingMode), "freeform") {
		return nil
	}
	if strings.TrimSpace(req.VoicePrompt) != "" ||
		strings.TrimSpace(req.SpeakerRef) != "" ||
		strings.TrimSpace(req.Emotion) != "" ||
		strings.TrimSpace(req.Dialect) != "" {
		return ErrMingModeConflict
	}
	return nil
}

// MingBuiltinVoices returns the curated inclusionAI/Ming-3.0-tts built-in speaker presets.
func MingBuiltinVoices() []VoiceCatalogItem {
	return []VoiceCatalogItem{
		{
			CatalogKey:  EngineLocalMing + ":lingguang",
			EngineKind:  EngineLocalMing,
			SpeakerRef:  "lingguang",
			Name:        "灵光 · 温润自然女声",
			Gender:      "female",
			Lang:        "zh-CN",
			Tags:        []string{"女声", "温润", "自然", "标准普通话"},
			SampleText:  "您好，欢迎致电智能服务热线，请问有什么可以帮您？",
			TargetModel: mingDefaultModel,
		},
		{
			CatalogKey:  EngineLocalMing + ":ming_chuan",
			EngineKind:  EngineLocalMing,
			SpeakerRef:  "ming_chuan",
			Name:        "巴蜀亲切方言",
			Gender:      "female",
			Lang:        "zh-CN",
			Tags:        []string{"女声", "四川话", "亲切", "方言"},
			SampleText:  "你好呀，莫着急，我马上帮你把进度核实清楚。",
			TargetModel: mingDefaultModel,
		},
		{
			CatalogKey:  EngineLocalMing + ":ming_yue",
			EngineKind:  EngineLocalMing,
			SpeakerRef:  "ming_yue",
			Name:        "粤语自然女声",
			Gender:      "female",
			Lang:        "zh-HK",
			Tags:        []string{"女声", "粤语", "自然", "方言"},
			SampleText:  "你好，多谢致电服务热线，请问有咩可以帮到你？",
			TargetModel: mingDefaultModel,
		},
		{
			CatalogKey:  EngineLocalMing + ":ming_en",
			EngineKind:  EngineLocalMing,
			SpeakerRef:  "ming_en",
			Name:        "自然双语英文女声",
			Gender:      "female",
			Lang:        "en-US",
			Tags:        []string{"女声", "英文", "双语", "清晰"},
			SampleText:  "Hello, thank you for calling. How may I assist you today?",
			TargetModel: mingDefaultModel,
		},
	}
}

// MingClient talks to a local or private-LAN Ming-3.0-tts service (0.5B dense or
// Ling V3 MoE tiny served via SGLang-Omni or an OpenAI-compatible endpoint).
type MingClient struct {
	BaseURL      string
	APIKey       string
	DefaultModel string
	HTTPClient   *http.Client
}

// NewMingClient creates a MingClient targeting baseURL (e.g. http://127.0.0.1:8005).
func NewMingClient(baseURL, apiKey string, httpClient *http.Client) *MingClient {
	hc := httpClient
	if hc == nil {
		hc = &http.Client{Timeout: mingDefaultTimeout}
	}
	return &MingClient{
		BaseURL:      strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		APIKey:       strings.TrimSpace(apiKey),
		DefaultModel: mingDefaultModel,
		HTTPClient:   hc,
	}
}

func (c *MingClient) applyAuth(req *http.Request) {
	if c != nil && c.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.APIKey)
	}
}

func (c *MingClient) httpClient() *http.Client {
	if c != nil && c.HTTPClient != nil {
		return c.HTTPClient
	}
	return &http.Client{Timeout: mingDefaultTimeout}
}

func (c *MingClient) resolvedModel(override string) string {
	if m := strings.TrimSpace(override); m != "" {
		return m
	}
	if c != nil && strings.TrimSpace(c.DefaultModel) != "" {
		return strings.TrimSpace(c.DefaultModel)
	}
	return mingDefaultModel
}

type mingRemoteVoice struct {
	ID          string   `json:"id"`
	VoiceID     string   `json:"voice_id"`
	Speaker     string   `json:"speaker"`
	SpeakerRef  string   `json:"speaker_ref"`
	Name        string   `json:"name"`
	Gender      string   `json:"gender"`
	Lang        string   `json:"lang"`
	Language    string   `json:"language"`
	Tags        []string `json:"tags"`
	SampleText  string   `json:"sample_text"`
	TargetModel string   `json:"target_model"`
	Model       string   `json:"model"`
}

func (v mingRemoteVoice) resolvedRef() string {
	for _, s := range []string{v.SpeakerRef, v.Speaker, v.ID, v.VoiceID} {
		if t := strings.TrimSpace(s); t != "" {
			return t
		}
	}
	return ""
}

// ListVoices queries GET {baseURL}/v1/voices and merges remote speakers with MingBuiltinVoices.
func (c *MingClient) ListVoices(ctx context.Context) ([]VoiceCatalogItem, error) {
	builtins := MingBuiltinVoices()
	if c == nil || c.BaseURL == "" {
		return builtins, ErrEndpointEmpty
	}
	if ctx == nil {
		ctx = context.Background()
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+"/v1/voices", nil)
	if err != nil {
		return builtins, err
	}
	c.applyAuth(req)

	resp, err := c.httpClient().Do(req)
	if err != nil {
		return builtins, err
	}
	defer resp.Body.Close()

	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if readErr != nil {
		return builtins, readErr
	}
	if resp.StatusCode != http.StatusOK {
		return builtins, fmt.Errorf("%w: list voices status %d: %s", ErrMingTTS, resp.StatusCode, strings.TrimSpace(string(raw)))
	}

	remote := parseMingRemoteVoices(raw)
	for i := range builtins {
		builtins[i].EngineReady = true
	}

	indexByRef := make(map[string]int, len(builtins))
	for i, item := range builtins {
		indexByRef[strings.ToLower(item.SpeakerRef)] = i
	}

	out := make([]VoiceCatalogItem, len(builtins), len(builtins)+len(remote))
	copy(out, builtins)

	for _, rv := range remote {
		ref := rv.resolvedRef()
		if ref == "" {
			continue
		}
		key := strings.ToLower(ref)
		if idx, exists := indexByRef[key]; exists {
			if out[idx].TargetModel == "" && rv.TargetModel != "" {
				out[idx].TargetModel = rv.TargetModel
			}
			continue
		}
		name := strings.TrimSpace(rv.Name)
		if name == "" {
			name = ref
		}
		gender := strings.TrimSpace(rv.Gender)
		if gender == "" {
			gender = "neutral"
		}
		lang := strings.TrimSpace(rv.Lang)
		if lang == "" {
			lang = strings.TrimSpace(rv.Language)
		}
		if lang == "" {
			lang = "zh-CN"
		}
		model := strings.TrimSpace(rv.TargetModel)
		if model == "" {
			model = strings.TrimSpace(rv.Model)
		}
		if model == "" {
			model = c.resolvedModel("")
		}
		sample := strings.TrimSpace(rv.SampleText)
		if sample == "" {
			sample = "您好，欢迎使用智能语音服务。"
		}
		tags := rv.Tags
		if len(tags) == 0 {
			tags = []string{"自定义"}
		}
		indexByRef[key] = len(out)
		out = append(out, VoiceCatalogItem{
			CatalogKey:  EngineLocalMing + ":" + ref,
			EngineKind:  EngineLocalMing,
			SpeakerRef:  ref,
			Name:        name,
			Gender:      gender,
			Lang:        lang,
			Tags:        tags,
			SampleText:  sample,
			TargetModel: model,
			EngineReady: true,
		})
	}
	return out, nil
}

func parseMingRemoteVoices(raw []byte) []mingRemoteVoice {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}
	var env struct {
		Voices []mingRemoteVoice `json:"voices"`
		Data   []mingRemoteVoice `json:"data"`
	}
	if err := json.Unmarshal(trimmed, &env); err == nil {
		if len(env.Voices) > 0 {
			return env.Voices
		}
		if len(env.Data) > 0 {
			return env.Data
		}
	}
	var arr []mingRemoteVoice
	if err := json.Unmarshal(trimmed, &arr); err == nil && len(arr) > 0 {
		return arr
	}
	var names []string
	if err := json.Unmarshal(trimmed, &names); err == nil && len(names) > 0 {
		out := make([]mingRemoteVoice, 0, len(names))
		for _, n := range names {
			out = append(out, mingRemoteVoice{SpeakerRef: n, Name: n})
		}
		return out
	}
	return nil
}

type mingDesignWireItem struct {
	Index       int    `json:"index"`
	WAVB64      string `json:"wav_b64"`
	AudioB64    string `json:"audio_b64"`
	B64JSON     string `json:"b64_json"`
	PCMB64      string `json:"pcm_b64"`
	SampleRate  int    `json:"sample_rate"`
	SpeakerRef  string `json:"speaker_ref"`
	TargetModel string `json:"target_model"`
}

func (w mingDesignWireItem) audioB64() string {
	for _, s := range []string{w.WAVB64, w.AudioB64, w.B64JSON, w.PCMB64} {
		if t := strings.TrimSpace(s); t != "" {
			return t
		}
	}
	return ""
}

// DesignVoice generates 1..3 voice candidates from a natural-language prompt via
// POST {baseURL}/v1/voice-design (falling back to POST {baseURL}/v1/audio/speech on 404/405),
// normalizing 44.1kHz Ming-3.0 output to 24kHz mono WAV via Resample24K.
func (c *MingClient) DesignVoice(ctx context.Context, voicePrompt, previewText string, candidates int) ([]DesignCandidate, error) {
	if c == nil || c.BaseURL == "" {
		return nil, ErrEndpointEmpty
	}
	if ctx == nil {
		ctx = context.Background()
	}
	prompt := strings.TrimSpace(voicePrompt)
	preview := strings.TrimSpace(previewText)
	if prompt == "" {
		return nil, fmt.Errorf("%w: empty voice prompt", ErrMingTTS)
	}
	if preview == "" {
		return nil, fmt.Errorf("%w: empty preview text", ErrMingTTS)
	}
	if candidates < 1 {
		candidates = 1
	}
	if candidates > 3 {
		candidates = 3
	}

	model := c.resolvedModel("")
	payload := map[string]any{
		"model":           model,
		"voice_prompt":    prompt,
		"instruct":        prompt,
		"text":            preview,
		"preview_text":    preview,
		"candidates":      candidates,
		"n":               candidates,
		"response_format": "wav",
		"sample_rate":     mingNativeSampleRate,
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/v1/voice-design", bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	c.applyAuth(req)

	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed {
		if _, drainErr := io.Copy(io.Discard, io.LimitReader(resp.Body, 4096)); drainErr != nil {
			return nil, drainErr
		}
		return c.designViaSpeechFallback(ctx, prompt, preview, candidates)
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, mingMaxBodyBytes))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: voice-design status %d: %s", ErrMingTTS, resp.StatusCode, strings.TrimSpace(string(raw)))
	}

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.HasPrefix(ct, "audio/") || strings.HasPrefix(ct, "application/octet-stream") || mingIsRIFFWAV(raw) {
		cand, cErr := buildMingDesignCandidate(0, raw, mingNativeSampleRate, "", model)
		if cErr != nil {
			return nil, cErr
		}
		return []DesignCandidate{cand}, nil
	}

	var env struct {
		Candidates []mingDesignWireItem `json:"candidates"`
		Data       []mingDesignWireItem `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("%w: decode voice-design json: %v", ErrMingTTS, err)
	}
	items := env.Candidates
	if len(items) == 0 {
		items = env.Data
	}
	if len(items) == 0 {
		return nil, fmt.Errorf("%w: voice-design returned zero candidates", ErrMingTTS)
	}
	if len(items) > candidates {
		items = items[:candidates]
	}

	out := make([]DesignCandidate, 0, len(items))
	for i, item := range items {
		b64 := item.audioB64()
		if b64 == "" {
			return nil, fmt.Errorf("%w: candidate %d missing audio data", ErrMingTTS, i)
		}
		audioBytes, dErr := mingDecodeBase64(b64)
		if dErr != nil {
			return nil, fmt.Errorf("%w: candidate %d invalid base64: %v", ErrMingTTS, i, dErr)
		}
		hintRate := item.SampleRate
		if hintRate <= 0 {
			hintRate = mingNativeSampleRate
		}
		targetModel := strings.TrimSpace(item.TargetModel)
		if targetModel == "" {
			targetModel = model
		}
		idx := item.Index
		if idx == 0 && i > 0 {
			idx = i
		}
		cand, cErr := buildMingDesignCandidate(idx, audioBytes, hintRate, strings.TrimSpace(item.SpeakerRef), targetModel)
		if cErr != nil {
			return nil, fmt.Errorf("%w: candidate %d: %v", ErrMingTTS, i, cErr)
		}
		out = append(out, cand)
	}
	return out, nil
}

func (c *MingClient) designViaSpeechFallback(ctx context.Context, prompt, preview string, candidates int) ([]DesignCandidate, error) {
	model := c.resolvedModel("")
	out := make([]DesignCandidate, 0, candidates)
	for i := 0; i < candidates; i++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		payload := map[string]any{
			"model":           model,
			"input":           preview,
			"text":            preview,
			"voice_prompt":    prompt,
			"instructions":    prompt,
			"response_format": "wav",
			"sample_rate":     mingNativeSampleRate,
			"seed":            2001 + i,
		}
		bodyBytes, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/v1/audio/speech", bytes.NewReader(bodyBytes))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		c.applyAuth(req)

		resp, err := c.httpClient().Do(req)
		if err != nil {
			return nil, err
		}
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, mingMaxBodyBytes))
		closeErr := resp.Body.Close()
		if readErr != nil {
			return nil, readErr
		}
		if closeErr != nil {
			return nil, closeErr
		}
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("%w: speech fallback status %d: %s", ErrMingTTS, resp.StatusCode, strings.TrimSpace(string(raw)))
		}
		cand, cErr := buildMingDesignCandidate(i, raw, mingNativeSampleRate, "", model)
		if cErr != nil {
			return nil, fmt.Errorf("%w: speech fallback candidate %d: %v", ErrMingTTS, i, cErr)
		}
		out = append(out, cand)
	}
	return out, nil
}

func buildMingDesignCandidate(index int, raw []byte, hintRate int, speakerRef, targetModel string) (DesignCandidate, error) {
	if len(raw) == 0 {
		return DesignCandidate{}, errors.New("empty audio payload")
	}
	if hintRate <= 0 {
		hintRate = mingNativeSampleRate
	}
	pcm24k, wav24k, snrDB, err := Resample24K(raw, hintRate)
	if err != nil {
		return DesignCandidate{}, err
	}
	samples := len(pcm24k) / 2
	durationMS := samples * 1000 / mingOutputSampleRate
	return DesignCandidate{
		Index:       index,
		WAV24k:      wav24k,
		SampleRate:  mingOutputSampleRate,
		DurationMS:  durationMS,
		SNRdB:       snrDB,
		SpeakerRef:  speakerRef,
		TargetModel: targetModel,
	}, nil
}

// SynthesizeStream enforces ValidateMingRequest, posts to /v1/audio/speech (supporting
// preset speakers, voice_prompt design, freeform paralinguistic mode, and ref_audio +
// ref_text zero-shot streaming), and resamples 44.1kHz output to 24kHz int16 frames.
func (c *MingClient) SynthesizeStream(ctx context.Context, req MingRequest, onChunk24k func([]int16) error) (time.Duration, error) {
	if c == nil || c.BaseURL == "" {
		return 0, ErrEndpointEmpty
	}
	if onChunk24k == nil {
		return 0, errors.New("speech: nil onChunk24k callback")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ValidateMingRequest(req); err != nil {
		return 0, err
	}
	text := strings.TrimSpace(req.Text)
	if text == "" {
		return 0, ErrEmptyVoiceText
	}

	payload := map[string]any{
		"model":           c.resolvedModel(req.Model),
		"input":           text,
		"text":            text,
		"response_format": "pcm",
		"sample_rate":     mingNativeSampleRate,
		"stream":          true,
	}

	if strings.EqualFold(strings.TrimSpace(req.MingMode), "freeform") {
		payload["ming_mode"] = "freeform"
	} else {
		if mm := strings.TrimSpace(req.MingMode); mm != "" {
			payload["ming_mode"] = mm
		}
		if sr := strings.TrimSpace(req.SpeakerRef); sr != "" {
			payload["voice"] = sr
			payload["speaker_ref"] = sr
		} else if len(req.RefAudioWAV) == 0 && strings.TrimSpace(req.VoicePrompt) == "" {
			payload["voice"] = "lingguang"
			payload["speaker_ref"] = "lingguang"
		}
		if vp := strings.TrimSpace(req.VoicePrompt); vp != "" {
			payload["voice_prompt"] = vp
			payload["instructions"] = vp
		}
		if em := strings.TrimSpace(req.Emotion); em != "" {
			payload["emotion"] = em
		}
		if dl := strings.TrimSpace(req.Dialect); dl != "" {
			payload["dialect"] = dl
		}
	}

	if len(req.RefAudioWAV) > 0 {
		refB64 := base64.StdEncoding.EncodeToString(req.RefAudioWAV)
		payload["ref_audio"] = refB64
		payload["ref_audio_b64"] = refB64
	}
	if rt := strings.TrimSpace(req.RefText); rt != "" {
		payload["ref_text"] = rt
	}

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return 0, err
	}

	start := time.Now()
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/v1/audio/speech", bytes.NewReader(bodyBytes))
	if err != nil {
		return 0, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	c.applyAuth(httpReq)

	resp, err := c.httpClient().Do(httpReq)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		errBody, readErr := io.ReadAll(io.LimitReader(resp.Body, 4096))
		if readErr != nil {
			return 0, fmt.Errorf("%w: status %d (read body: %v)", ErrMingTTS, resp.StatusCode, readErr)
		}
		return 0, fmt.Errorf("%w: status %d: %s", ErrMingTTS, resp.StatusCode, strings.TrimSpace(string(errBody)))
	}

	return streamMingAudioTo24k(ctx, resp.Body, start, onChunk24k)
}

// SynthesizeWAV collects SynthesizeStream output into a 24kHz mono 16-bit PCM WAV byte slice.
func (c *MingClient) SynthesizeWAV(ctx context.Context, req MingRequest) ([]byte, error) {
	var all []int16
	_, err := c.SynthesizeStream(ctx, req, func(pcm24k []int16) error {
		all = append(all, pcm24k...)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return EncodeMonoWAV(all, mingOutputSampleRate), nil
}

type mingWAVMeta struct {
	isWAV         bool
	audioFormat   uint16
	numChannels   uint16
	sampleRate    int
	bitsPerSample uint16
	headerBytes   []byte
}

func parseMingWAVStreamHeader(br *bufio.Reader) (mingWAVMeta, error) {
	peek, err := br.Peek(12)
	if err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, bufio.ErrBufferFull) {
			return mingWAVMeta{}, nil
		}
		return mingWAVMeta{}, err
	}
	if !mingIsRIFFWAV(peek) {
		return mingWAVMeta{}, nil
	}

	var hdrBuf bytes.Buffer
	riffHdr := make([]byte, 12)
	if _, err := io.ReadFull(br, riffHdr); err != nil {
		return mingWAVMeta{}, fmt.Errorf("%w: truncated wav header: %v", ErrInvalidWAV, err)
	}
	hdrBuf.Write(riffHdr)

	meta := mingWAVMeta{isWAV: true}
	var chunkHdr [8]byte
	for {
		if _, err := io.ReadFull(br, chunkHdr[:]); err != nil {
			return mingWAVMeta{}, fmt.Errorf("%w: truncated wav chunk header: %v", ErrInvalidWAV, err)
		}
		hdrBuf.Write(chunkHdr[:])
		chunkID := string(chunkHdr[0:4])
		chunkSize := int64(binary.LittleEndian.Uint32(chunkHdr[4:8]))
		if chunkID == "data" {
			meta.headerBytes = hdrBuf.Bytes()
			return meta, nil
		}
		if chunkSize < 0 || chunkSize > 1<<20 {
			return mingWAVMeta{}, ErrInvalidWAV
		}
		skip := chunkSize
		if skip%2 == 1 {
			skip++
		}
		body := make([]byte, skip)
		if _, err := io.ReadFull(br, body); err != nil {
			return mingWAVMeta{}, fmt.Errorf("%w: truncated wav chunk %q: %v", ErrInvalidWAV, chunkID, err)
		}
		hdrBuf.Write(body)
		if chunkID == "fmt " && len(body) >= 16 {
			meta.audioFormat = binary.LittleEndian.Uint16(body[0:2])
			meta.numChannels = binary.LittleEndian.Uint16(body[2:4])
			meta.sampleRate = int(binary.LittleEndian.Uint32(body[4:8]))
			meta.bitsPerSample = binary.LittleEndian.Uint16(body[14:16])
		}
	}
}

func streamMingAudioTo24k(ctx context.Context, body io.Reader, start time.Time, onChunk24k func([]int16) error) (time.Duration, error) {
	br := bufio.NewReaderSize(body, 32*1024)
	meta, err := parseMingWAVStreamHeader(br)
	if err != nil {
		return 0, err
	}

	// Non-mono or non-16-bit PCM WAV (e.g., stereo or 32-bit float): let Resample24K decode the full WAV.
	if meta.isWAV && (meta.audioFormat != 1 || meta.numChannels != 1 || meta.bitsPerSample != 16) {
		rest, rErr := io.ReadAll(io.LimitReader(br, mingMaxBodyBytes))
		if rErr != nil {
			return 0, rErr
		}
		firstAudio := time.Since(start)
		fullWAV := make([]byte, 0, len(meta.headerBytes)+len(rest))
		fullWAV = append(fullWAV, meta.headerBytes...)
		fullWAV = append(fullWAV, rest...)
		pcm24k, _, _, rsErr := Resample24K(fullWAV, mingNativeSampleRate)
		if rsErr != nil {
			return firstAudio, rsErr
		}
		return firstAudio, emitPCM24kFrames(ctx, pcm24k, onChunk24k)
	}

	sampleRate := mingNativeSampleRate
	if meta.isWAV && meta.sampleRate > 0 {
		sampleRate = meta.sampleRate
	}

	chunkBytes := mingChunk44kBytes
	if sampleRate == mingOutputSampleRate {
		chunkBytes = audio.FrameSamples24k20ms * 2 // 960 bytes = 20ms @ 24kHz
	} else if sampleRate != mingNativeSampleRate {
		chunkBytes = (sampleRate / 10) * 2
		if chunkBytes < 960 {
			chunkBytes = 960
		}
	}

	buf := make([]byte, chunkBytes)
	pending := 0
	var firstAudio time.Duration

	flushChunk := func(raw []byte) error {
		if len(raw) < 2 {
			return nil
		}
		usable := raw[:len(raw)-(len(raw)%2)]
		if sampleRate == mingOutputSampleRate {
			return emitPCM24kFrames(ctx, usable, onChunk24k)
		}
		pcm24k, _, _, rsErr := Resample24K(usable, sampleRate)
		if rsErr != nil {
			return rsErr
		}
		return emitPCM24kFrames(ctx, pcm24k, onChunk24k)
	}

	for {
		if ctx.Err() != nil {
			return firstAudio, ctx.Err()
		}
		n, rErr := br.Read(buf[pending:])
		if n > 0 {
			if firstAudio == 0 {
				firstAudio = time.Since(start)
			}
			pending += n
			if pending == chunkBytes {
				if fErr := flushChunk(buf[:pending]); fErr != nil {
					return firstAudio, fErr
				}
				pending = 0
			}
		}
		if rErr != nil {
			if errors.Is(rErr, io.EOF) {
				if pending >= 2 {
					if fErr := flushChunk(buf[:pending]); fErr != nil {
						return firstAudio, fErr
					}
				}
				return firstAudio, nil
			}
			return firstAudio, rErr
		}
	}
}

func emitPCM24kFrames(ctx context.Context, pcm24kBytes []byte, onChunk24k func([]int16) error) error {
	totalSamples := len(pcm24kBytes) / 2
	if totalSamples == 0 {
		return nil
	}
	frame := make([]int16, audio.FrameSamples24k20ms)
	offset := 0
	for offset < totalSamples {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		n := totalSamples - offset
		if n > audio.FrameSamples24k20ms {
			n = audio.FrameSamples24k20ms
		}
		for i := 0; i < n; i++ {
			pos := (offset + i) * 2
			frame[i] = int16(binary.LittleEndian.Uint16(pcm24kBytes[pos : pos+2]))
		}
		if err := onChunk24k(frame[:n]); err != nil {
			return err
		}
		offset += n
	}
	return nil
}

func mingIsRIFFWAV(b []byte) bool {
	return len(b) >= 12 && string(b[0:4]) == "RIFF" && string(b[8:12]) == "WAVE"
}

func mingDecodeBase64(s string) ([]byte, error) {
	if idx := strings.Index(s, ","); idx >= 0 && strings.HasPrefix(s[:idx], "data:") {
		s = s[idx+1:]
	}
	s = strings.TrimSpace(s)
	if b, err := base64.StdEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	return base64.RawStdEncoding.DecodeString(s)
}
