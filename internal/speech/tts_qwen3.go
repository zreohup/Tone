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
	"math"
	"net/http"
	"sort"
	"strings"
	"time"

	"tone/internal/audio"
)

const (
	EngineLocalQwen3       = "local_qwen3"
	qwen3CustomVoiceModel  = "Qwen/Qwen3-TTS-12Hz-1.7B-CustomVoice"
	qwen3VoiceDesignModel  = "Qwen/Qwen3-TTS-12Hz-1.7B-VoiceDesign"
	qwen3BaseCloneModel    = "Qwen/Qwen3-TTS-12Hz-1.7B-Base"
	qwen3DefaultSampleRate = 24000
	qwen3DefaultTimeout    = 30 * time.Second
	qwen3MaxBodyBytes      = 64 << 20
	qwen3WAVHeaderMinBytes = 44
)

var (
	ErrQwen3TTS       = errors.New("speech: qwen3 tts error")
	ErrInvalidWAV     = errors.New("speech: invalid mono 16-bit pcm wav")
	ErrEmptyVoiceText = errors.New("speech: empty synthesis text")
)

// VoiceCatalogItem describes an available preset voice exposed by a local or cloud TTS engine.
type VoiceCatalogItem struct {
	CatalogKey     string   `json:"catalog_key"`
	EngineKind     string   `json:"engine_kind"`
	SpeakerRef     string   `json:"speaker_ref"`
	Name           string   `json:"name"`
	Gender         string   `json:"gender"`
	Lang           string   `json:"lang"`
	Tags           []string `json:"tags"`
	SampleText     string   `json:"sample_text"`
	TargetModel    string   `json:"target_model"`
	EngineReady    bool     `json:"engine_ready"`
	AdoptedVoiceID string   `json:"adopted_voice_id,omitempty"`
}

// DesignCandidate holds a single synthesized candidate from natural-language voice design.
type DesignCandidate struct {
	Index       int     `json:"index"`
	WAV24k      []byte  `json:"-"`
	SampleRate  int     `json:"sample_rate"`
	DurationMS  int     `json:"duration_ms"`
	SNRdB       float64 `json:"snr_db"`
	SpeakerRef  string  `json:"speaker_ref,omitempty"`
	TargetModel string  `json:"target_model,omitempty"`
}

// Qwen3TTSRequest configures a streaming or batch Qwen3-TTS synthesis call.
type Qwen3TTSRequest struct {
	Mode          string  `json:"mode"` // "preset" (default), "designed", "clone"
	Text          string  `json:"text"`
	SpeakerRef    string  `json:"speaker_ref,omitempty"`
	Instructions  string  `json:"instructions,omitempty"`
	Model         string  `json:"model,omitempty"`
	Language      string  `json:"language,omitempty"`
	ClonePromptID string  `json:"clone_prompt_id,omitempty"`
	RefAudioWAV   []byte  `json:"-"`
	RefAudioB64   string  `json:"ref_audio_b64,omitempty"`
	RefText       string  `json:"ref_text,omitempty"`
	Speed         float64 `json:"speed,omitempty"`
}

// Qwen3BuiltinVoices returns the 9 official Qwen3-TTS-12Hz-1.7B-CustomVoice speakers.
func Qwen3BuiltinVoices() []VoiceCatalogItem {
	return []VoiceCatalogItem{
		{
			CatalogKey:  EngineLocalQwen3 + ":Serena",
			EngineKind:  EngineLocalQwen3,
			SpeakerRef:  "Serena",
			Name:        "Serena · 温和知性女声",
			Gender:      "female",
			Lang:        "zh-CN",
			Tags:        []string{"女声", "温和", "知性", "标准普通话"},
			SampleText:  "您好，欢迎致电智能服务热线，请问有什么可以帮您？",
			TargetModel: qwen3CustomVoiceModel,
		},
		{
			CatalogKey:  EngineLocalQwen3 + ":Vivian",
			EngineKind:  EngineLocalQwen3,
			SpeakerRef:  "Vivian",
			Name:        "Vivian · 明快清晰女声",
			Gender:      "female",
			Lang:        "zh-CN",
			Tags:        []string{"女声", "明快", "清晰", "通知回访"},
			SampleText:  "您好，您的预约信息已确认，请留意短信通知。",
			TargetModel: qwen3CustomVoiceModel,
		},
		{
			CatalogKey:  EngineLocalQwen3 + ":Uncle_Fu",
			EngineKind:  EngineLocalQwen3,
			SpeakerRef:  "Uncle_Fu",
			Name:        "Uncle_Fu · 沉稳醇厚男声",
			Gender:      "male",
			Lang:        "zh-CN",
			Tags:        []string{"男声", "沉稳", "醇厚", "政策播报"},
			SampleText:  "您好，现为您播报最新服务公告与办理须知。",
			TargetModel: qwen3CustomVoiceModel,
		},
		{
			CatalogKey:  EngineLocalQwen3 + ":Dylan",
			EngineKind:  EngineLocalQwen3,
			SpeakerRef:  "Dylan",
			Name:        "Dylan · 京味自然男声",
			Gender:      "male",
			Lang:        "zh-CN",
			Tags:        []string{"男声", "北京话", "自然", "亲切"},
			SampleText:  "您好嘞，这事儿我这就帮您查一下，您稍等一会儿。",
			TargetModel: qwen3CustomVoiceModel,
		},
		{
			CatalogKey:  EngineLocalQwen3 + ":Eric",
			EngineKind:  EngineLocalQwen3,
			SpeakerRef:  "Eric",
			Name:        "Eric · 巴蜀亲和男声",
			Gender:      "male",
			Lang:        "zh-CN",
			Tags:        []string{"男声", "四川话", "亲和", "方言"},
			SampleText:  "你好呀，莫着急，我马上帮你把进度核实清楚。",
			TargetModel: qwen3CustomVoiceModel,
		},
		{
			CatalogKey:  EngineLocalQwen3 + ":Ryan",
			EngineKind:  EngineLocalQwen3,
			SpeakerRef:  "Ryan",
			Name:        "Ryan · 商务英文男声",
			Gender:      "male",
			Lang:        "en-US",
			Tags:        []string{"男声", "英文", "标准", "商务"},
			SampleText:  "Hello, thank you for calling. How may I assist you today?",
			TargetModel: qwen3CustomVoiceModel,
		},
		{
			CatalogKey:  EngineLocalQwen3 + ":Aiden",
			EngineKind:  EngineLocalQwen3,
			SpeakerRef:  "Aiden",
			Name:        "Aiden · 阳光英文男声",
			Gender:      "male",
			Lang:        "en-US",
			Tags:        []string{"男声", "英文", "清澈", "双语"},
			SampleText:  "Hi there, your request has been received and we are on it.",
			TargetModel: qwen3CustomVoiceModel,
		},
		{
			CatalogKey:  EngineLocalQwen3 + ":Ono_Anna",
			EngineKind:  EngineLocalQwen3,
			SpeakerRef:  "Ono_Anna",
			Name:        "Ono_Anna · 自然日语女声",
			Gender:      "female",
			Lang:        "ja-JP",
			Tags:        []string{"女声", "日语", "自然", "轻快"},
			SampleText:  "お電話ありがとうございます。ご用件をお聞かせください。",
			TargetModel: qwen3CustomVoiceModel,
		},
		{
			CatalogKey:  EngineLocalQwen3 + ":Sohee",
			EngineKind:  EngineLocalQwen3,
			SpeakerRef:  "Sohee",
			Name:        "Sohee · 温暖韩语女声",
			Gender:      "female",
			Lang:        "ko-KR",
			Tags:        []string{"女声", "韩语", "温暖", "亲切"},
			SampleText:  "안녕하세요, 고객 지원 센터입니다. 무엇을 도와드릴까요?",
			TargetModel: qwen3CustomVoiceModel,
		},
	}
}

// Qwen3TTSClient talks to a local or private-LAN Qwen3-TTS OpenAI-compatible HTTP service.
type Qwen3TTSClient struct {
	BaseURL    string
	APIKey     string
	HTTPClient *http.Client
}

// NewQwen3TTSClient creates a Qwen3TTSClient targeting baseURL (e.g. http://127.0.0.1:8003).
func NewQwen3TTSClient(baseURL, apiKey string, httpClient *http.Client) *Qwen3TTSClient {
	hc := httpClient
	if hc == nil {
		hc = &http.Client{Timeout: qwen3DefaultTimeout}
	}
	return &Qwen3TTSClient{
		BaseURL:    strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		APIKey:     strings.TrimSpace(apiKey),
		HTTPClient: hc,
	}
}

func (c *Qwen3TTSClient) applyAuth(req *http.Request) {
	if c != nil && c.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.APIKey)
	}
}

func (c *Qwen3TTSClient) httpClient() *http.Client {
	if c != nil && c.HTTPClient != nil {
		return c.HTTPClient
	}
	return &http.Client{Timeout: qwen3DefaultTimeout}
}

type qwen3RemoteVoice struct {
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

func (v qwen3RemoteVoice) resolvedRef() string {
	for _, s := range []string{v.SpeakerRef, v.Speaker, v.ID, v.VoiceID} {
		if t := strings.TrimSpace(s); t != "" {
			return t
		}
	}
	return ""
}

// ListVoices queries GET {baseURL}/v1/voices and merges remote speakers with Qwen3BuiltinVoices.
func (c *Qwen3TTSClient) ListVoices(ctx context.Context) ([]VoiceCatalogItem, error) {
	builtins := Qwen3BuiltinVoices()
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
		return builtins, fmt.Errorf("%w: list voices status %d: %s", ErrQwen3TTS, resp.StatusCode, strings.TrimSpace(string(raw)))
	}

	remote := parseQwen3RemoteVoices(raw)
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
			model = qwen3CustomVoiceModel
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
			CatalogKey:  EngineLocalQwen3 + ":" + ref,
			EngineKind:  EngineLocalQwen3,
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

func parseQwen3RemoteVoices(raw []byte) []qwen3RemoteVoice {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}
	var env struct {
		Voices []qwen3RemoteVoice `json:"voices"`
		Data   []qwen3RemoteVoice `json:"data"`
	}
	if err := json.Unmarshal(trimmed, &env); err == nil {
		if len(env.Voices) > 0 {
			return env.Voices
		}
		if len(env.Data) > 0 {
			return env.Data
		}
	}
	var arr []qwen3RemoteVoice
	if err := json.Unmarshal(trimmed, &arr); err == nil && len(arr) > 0 {
		return arr
	}
	var names []string
	if err := json.Unmarshal(trimmed, &names); err == nil && len(names) > 0 {
		out := make([]qwen3RemoteVoice, 0, len(names))
		for _, n := range names {
			out = append(out, qwen3RemoteVoice{SpeakerRef: n, Name: n})
		}
		return out
	}
	return nil
}

type qwen3DesignWireItem struct {
	Index       int    `json:"index"`
	WAVB64      string `json:"wav_b64"`
	AudioB64    string `json:"audio_b64"`
	B64JSON     string `json:"b64_json"`
	PCMB64      string `json:"pcm_b64"`
	SampleRate  int    `json:"sample_rate"`
	SpeakerRef  string `json:"speaker_ref"`
	TargetModel string `json:"target_model"`
}

func (w qwen3DesignWireItem) audioB64() string {
	for _, s := range []string{w.WAVB64, w.AudioB64, w.B64JSON, w.PCMB64} {
		if t := strings.TrimSpace(s); t != "" {
			return t
		}
	}
	return ""
}

// DesignVoice generates 1..3 voice candidates from a natural-language prompt via POST /v1/voice-design,
// falling back automatically to POST /v1/audio/speech with instruct + varying seeds if /v1/voice-design returns 404.
func (c *Qwen3TTSClient) DesignVoice(ctx context.Context, voicePrompt, previewText, lang string, candidates int) ([]DesignCandidate, error) {
	if c == nil || c.BaseURL == "" {
		return nil, ErrEndpointEmpty
	}
	if ctx == nil {
		ctx = context.Background()
	}
	prompt := strings.TrimSpace(voicePrompt)
	preview := strings.TrimSpace(previewText)
	if prompt == "" {
		return nil, fmt.Errorf("%w: empty voice prompt", ErrQwen3TTS)
	}
	if preview == "" {
		return nil, fmt.Errorf("%w: empty preview text", ErrQwen3TTS)
	}
	lang = strings.TrimSpace(lang)
	if lang == "" {
		lang = "zh-CN"
	}
	if candidates < 1 {
		candidates = 1
	}
	if candidates > 3 {
		candidates = 3
	}

	payload := map[string]any{
		"model":           qwen3VoiceDesignModel,
		"voice_prompt":    prompt,
		"instruct":        prompt,
		"text":            preview,
		"preview_text":    preview,
		"language":        lang,
		"candidates":      candidates,
		"n":               candidates,
		"response_format": "wav",
		"sample_rate":     qwen3DefaultSampleRate,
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

	if resp.StatusCode == http.StatusNotFound {
		_, drainErr := io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		if drainErr != nil {
			return nil, drainErr
		}
		return c.designViaSpeechFallback(ctx, prompt, preview, lang, candidates)
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, qwen3MaxBodyBytes))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: voice-design status %d: %s", ErrQwen3TTS, resp.StatusCode, strings.TrimSpace(string(raw)))
	}

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.HasPrefix(ct, "audio/") || strings.HasPrefix(ct, "application/octet-stream") || qwen3IsRIFFWAV(raw) {
		cand, cErr := buildQwen3DesignCandidate(0, raw, qwen3DefaultSampleRate, "", qwen3VoiceDesignModel)
		if cErr != nil {
			return nil, cErr
		}
		return []DesignCandidate{cand}, nil
	}

	var env struct {
		Candidates []qwen3DesignWireItem `json:"candidates"`
		Data       []qwen3DesignWireItem `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("%w: decode voice-design json: %v", ErrQwen3TTS, err)
	}
	items := env.Candidates
	if len(items) == 0 {
		items = env.Data
	}
	if len(items) == 0 {
		return nil, fmt.Errorf("%w: voice-design returned zero candidates", ErrQwen3TTS)
	}
	if len(items) > candidates {
		items = items[:candidates]
	}

	out := make([]DesignCandidate, 0, len(items))
	for i, item := range items {
		b64 := item.audioB64()
		if b64 == "" {
			return nil, fmt.Errorf("%w: candidate %d missing audio data", ErrQwen3TTS, i)
		}
		audioBytes, dErr := qwen3DecodeBase64(b64)
		if dErr != nil {
			return nil, fmt.Errorf("%w: candidate %d invalid base64: %v", ErrQwen3TTS, i, dErr)
		}
		sr := item.SampleRate
		if sr <= 0 {
			sr = qwen3DefaultSampleRate
		}
		model := strings.TrimSpace(item.TargetModel)
		if model == "" {
			model = qwen3VoiceDesignModel
		}
		idx := item.Index
		if idx == 0 && i > 0 {
			idx = i
		}
		cand, cErr := buildQwen3DesignCandidate(idx, audioBytes, sr, strings.TrimSpace(item.SpeakerRef), model)
		if cErr != nil {
			return nil, fmt.Errorf("%w: candidate %d: %v", ErrQwen3TTS, i, cErr)
		}
		out = append(out, cand)
	}
	return out, nil
}

func (c *Qwen3TTSClient) designViaSpeechFallback(ctx context.Context, prompt, preview, lang string, candidates int) ([]DesignCandidate, error) {
	out := make([]DesignCandidate, 0, candidates)
	for i := 0; i < candidates; i++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		payload := map[string]any{
			"model":           qwen3VoiceDesignModel,
			"input":           preview,
			"instructions":    prompt,
			"instruct":        prompt,
			"language":        lang,
			"response_format": "wav",
			"sample_rate":     qwen3DefaultSampleRate,
			"seed":            1001 + i,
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
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, qwen3MaxBodyBytes))
		closeErr := resp.Body.Close()
		if readErr != nil {
			return nil, readErr
		}
		if closeErr != nil {
			return nil, closeErr
		}
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("%w: speech fallback status %d: %s", ErrQwen3TTS, resp.StatusCode, strings.TrimSpace(string(raw)))
		}
		cand, cErr := buildQwen3DesignCandidate(i, raw, qwen3DefaultSampleRate, "", qwen3VoiceDesignModel)
		if cErr != nil {
			return nil, fmt.Errorf("%w: speech fallback candidate %d: %v", ErrQwen3TTS, i, cErr)
		}
		out = append(out, cand)
	}
	return out, nil
}

func buildQwen3DesignCandidate(index int, raw []byte, defaultSR int, speakerRef, targetModel string) (DesignCandidate, error) {
	if len(raw) == 0 {
		return DesignCandidate{}, errors.New("empty audio payload")
	}
	var pcm []int16
	var sr int
	var wavBytes []byte

	if qwen3IsRIFFWAV(raw) {
		decoded, wavSR, err := DecodeMonoWAV(raw)
		if err != nil {
			return DesignCandidate{}, err
		}
		pcm = decoded
		sr = wavSR
		wavBytes = append([]byte(nil), raw...)
	} else {
		if len(raw) < 2 {
			return DesignCandidate{}, errors.New("raw pcm too short")
		}
		sr = defaultSR
		if sr <= 0 {
			sr = qwen3DefaultSampleRate
		}
		pcm = qwen3BytesToPCM16LE(raw)
		wavBytes = EncodeMonoWAV(pcm, sr)
	}

	durationMS := 0
	if sr > 0 && len(pcm) > 0 {
		durationMS = len(pcm) * 1000 / sr
	}
	return DesignCandidate{
		Index:       index,
		WAV24k:      wavBytes,
		SampleRate:  sr,
		DurationMS:  durationMS,
		SNRdB:       ComputePCM16SNRdB(pcm),
		SpeakerRef:  speakerRef,
		TargetModel: targetModel,
	}, nil
}

// SynthesizeStream streams 24kHz mono 16-bit PCM frames into onChunk24k and returns time-to-first-audio.
func (c *Qwen3TTSClient) SynthesizeStream(ctx context.Context, req Qwen3TTSRequest, onChunk24k func(pcm24k []int16) error) (time.Duration, error) {
	if c == nil || c.BaseURL == "" {
		return 0, ErrEndpointEmpty
	}
	if onChunk24k == nil {
		return 0, errors.New("speech: nil onChunk24k callback")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	text := strings.TrimSpace(req.Text)
	if text == "" {
		return 0, ErrEmptyVoiceText
	}

	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	if mode == "" {
		mode = "preset"
	}

	var endpoint string
	payload := map[string]any{
		"input":           text,
		"response_format": "pcm",
		"sample_rate":     qwen3DefaultSampleRate,
		"stream":          true,
	}
	if lang := strings.TrimSpace(req.Language); lang != "" {
		payload["language"] = lang
	}
	if req.Speed > 0 {
		payload["speed"] = req.Speed
	}

	switch mode {
	case "designed", "clone", "cloned":
		endpoint = c.BaseURL + "/v1/audio/speech/clone"
		model := strings.TrimSpace(req.Model)
		if model == "" {
			model = qwen3BaseCloneModel
		}
		payload["model"] = model
		payload["text"] = text
		if cid := strings.TrimSpace(req.ClonePromptID); cid != "" {
			payload["clone_prompt_id"] = cid
		}
		refB64 := strings.TrimSpace(req.RefAudioB64)
		if refB64 == "" && len(req.RefAudioWAV) > 0 {
			refB64 = base64.StdEncoding.EncodeToString(req.RefAudioWAV)
		}
		if refB64 != "" {
			payload["ref_audio_b64"] = refB64
		}
		if rt := strings.TrimSpace(req.RefText); rt != "" {
			payload["ref_text"] = rt
		}
		if inst := strings.TrimSpace(req.Instructions); inst != "" {
			payload["instructions"] = inst
		}
	default:
		endpoint = c.BaseURL + "/v1/audio/speech"
		model := strings.TrimSpace(req.Model)
		if model == "" {
			model = qwen3CustomVoiceModel
		}
		voice := strings.TrimSpace(req.SpeakerRef)
		if voice == "" {
			voice = "Serena"
		}
		payload["model"] = model
		payload["voice"] = voice
		if inst := strings.TrimSpace(req.Instructions); inst != "" {
			payload["instructions"] = inst
		}
	}

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return 0, err
	}

	start := time.Now()
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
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
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return 0, fmt.Errorf("%w: status %d: %s", ErrQwen3TTS, resp.StatusCode, strings.TrimSpace(string(errBody)))
	}

	br := bufio.NewReaderSize(resp.Body, 16*1024)
	if stripErr := qwen3SkipWAVHeaderIfPresent(br); stripErr != nil {
		return 0, stripErr
	}

	const frameBytes24k = audio.FrameSamples24k20ms * 2 // 960 bytes
	rawChunk := make([]byte, frameBytes24k)
	pcm24k := make([]int16, audio.FrameSamples24k20ms)
	var firstAudio time.Duration
	pending := 0

	for {
		if ctx.Err() != nil {
			return firstAudio, ctx.Err()
		}
		n, rErr := br.Read(rawChunk[pending:])
		if n > 0 {
			if firstAudio == 0 {
				firstAudio = time.Since(start)
			}
			pending += n
			if pending == frameBytes24k {
				for i := 0; i < audio.FrameSamples24k20ms; i++ {
					pcm24k[i] = int16(binary.LittleEndian.Uint16(rawChunk[i*2 : i*2+2]))
				}
				if cErr := onChunk24k(pcm24k); cErr != nil {
					return firstAudio, cErr
				}
				pending = 0
			}
		}
		if rErr != nil {
			if errors.Is(rErr, io.EOF) {
				if pending >= 2 {
					samples := pending / 2
					for i := 0; i < samples; i++ {
						pcm24k[i] = int16(binary.LittleEndian.Uint16(rawChunk[i*2 : i*2+2]))
					}
					if cErr := onChunk24k(pcm24k[:samples]); cErr != nil {
						return firstAudio, cErr
					}
				}
				return firstAudio, nil
			}
			return firstAudio, rErr
		}
	}
}

// SynthesizeWAV collects SynthesizeStream output into a valid 24kHz mono 16-bit PCM WAV byte slice.
func (c *Qwen3TTSClient) SynthesizeWAV(ctx context.Context, req Qwen3TTSRequest) ([]byte, error) {
	var all []int16
	_, err := c.SynthesizeStream(ctx, req, func(pcm24k []int16) error {
		all = append(all, pcm24k...)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return EncodeMonoWAV(all, qwen3DefaultSampleRate), nil
}

// EncodeMonoWAV encodes mono 16-bit signed little-endian PCM samples into a standard 44-byte RIFF/WAVE payload.
func EncodeMonoWAV(pcm []int16, sampleRate int) []byte {
	if sampleRate <= 0 {
		sampleRate = qwen3DefaultSampleRate
	}
	dataSize := len(pcm) * 2
	out := make([]byte, qwen3WAVHeaderMinBytes+dataSize)

	copy(out[0:4], "RIFF")
	binary.LittleEndian.PutUint32(out[4:8], uint32(36+dataSize))
	copy(out[8:12], "WAVE")

	copy(out[12:16], "fmt ")
	binary.LittleEndian.PutUint32(out[16:20], 16)
	binary.LittleEndian.PutUint16(out[20:22], 1) // PCM
	binary.LittleEndian.PutUint16(out[22:24], 1) // Mono
	binary.LittleEndian.PutUint32(out[24:28], uint32(sampleRate))
	binary.LittleEndian.PutUint32(out[28:32], uint32(sampleRate*2))
	binary.LittleEndian.PutUint16(out[32:34], 2)  // BlockAlign
	binary.LittleEndian.PutUint16(out[34:36], 16) // BitsPerSample

	copy(out[36:40], "data")
	binary.LittleEndian.PutUint32(out[40:44], uint32(dataSize))

	for i, s := range pcm {
		binary.LittleEndian.PutUint16(out[qwen3WAVHeaderMinBytes+i*2:qwen3WAVHeaderMinBytes+i*2+2], uint16(s))
	}
	return out
}

// DecodeMonoWAV parses a RIFF/WAVE payload and returns mono 16-bit PCM samples and sample rate.
func DecodeMonoWAV(wav []byte) ([]int16, int, error) {
	if !qwen3IsRIFFWAV(wav) || len(wav) < qwen3WAVHeaderMinBytes {
		return nil, 0, ErrInvalidWAV
	}

	var (
		hasFmt        bool
		audioFormat   uint16
		numChannels   uint16
		sampleRate    int
		bitsPerSample uint16
		dataPayload   []byte
		hasData       bool
	)

	offset := 12
	for offset+8 <= len(wav) {
		chunkID := string(wav[offset : offset+4])
		chunkSize := int(binary.LittleEndian.Uint32(wav[offset+4 : offset+8]))
		offset += 8
		if chunkSize < 0 || offset+chunkSize > len(wav) {
			if chunkID == "data" && offset <= len(wav) {
				dataPayload = wav[offset:]
				hasData = true
				break
			}
			return nil, 0, ErrInvalidWAV
		}
		chunkBody := wav[offset : offset+chunkSize]
		switch chunkID {
		case "fmt ":
			if len(chunkBody) < 16 {
				return nil, 0, ErrInvalidWAV
			}
			audioFormat = binary.LittleEndian.Uint16(chunkBody[0:2])
			numChannels = binary.LittleEndian.Uint16(chunkBody[2:4])
			sampleRate = int(binary.LittleEndian.Uint32(chunkBody[4:8]))
			bitsPerSample = binary.LittleEndian.Uint16(chunkBody[14:16])
			hasFmt = true
		case "data":
			dataPayload = chunkBody
			hasData = true
		}
		offset += chunkSize
		if chunkSize%2 == 1 && offset < len(wav) {
			offset++
		}
		if hasFmt && hasData {
			break
		}
	}

	if !hasFmt || !hasData || audioFormat != 1 || numChannels != 1 || bitsPerSample != 16 || sampleRate <= 0 {
		return nil, 0, ErrInvalidWAV
	}
	return qwen3BytesToPCM16LE(dataPayload), sampleRate, nil
}

// ComputePCM16SNRdB estimates the signal-to-noise ratio in decibels for 16-bit linear PCM audio.
func ComputePCM16SNRdB(pcm []int16) float64 {
	if len(pcm) == 0 {
		return 0
	}
	var totalSq float64
	for _, s := range pcm {
		v := float64(s)
		totalSq += v * v
	}
	meanSq := totalSq / float64(len(pcm))
	if meanSq <= 0 {
		return 0
	}

	const frameSize = 240 // 10ms @ 24kHz
	numFrames := len(pcm) / frameSize
	var sigPower, noisePower float64

	if numFrames >= 4 {
		energies := make([]float64, numFrames)
		for f := 0; f < numFrames; f++ {
			var sum float64
			base := f * frameSize
			for i := 0; i < frameSize; i++ {
				v := float64(pcm[base+i])
				sum += v * v
			}
			energies[f] = sum / float64(frameSize)
		}
		sort.Float64s(energies)
		p10 := energies[numFrames/10]
		p90 := energies[(numFrames*9)/10]
		if p90 > p10*2.0 && p90 > 0 {
			sigPower = p90
			noisePower = p10
			if noisePower < 1.0 {
				noisePower = 1.0
			}
		} else {
			sigPower = meanSq
			noisePower = 1.0
		}
	} else {
		sigPower = meanSq
		noisePower = 1.0
	}

	snr := 10.0 * math.Log10(sigPower/noisePower)
	if snr < 0 {
		return 0
	}
	if snr > 90.0 {
		return 90.0
	}
	return math.Round(snr*100) / 100
}

func qwen3IsRIFFWAV(b []byte) bool {
	return len(b) >= 12 && string(b[0:4]) == "RIFF" && string(b[8:12]) == "WAVE"
}

func qwen3BytesToPCM16LE(raw []byte) []int16 {
	samples := len(raw) / 2
	out := make([]int16, samples)
	for i := 0; i < samples; i++ {
		out[i] = int16(binary.LittleEndian.Uint16(raw[i*2 : i*2+2]))
	}
	return out
}

func qwen3DecodeBase64(s string) ([]byte, error) {
	if idx := strings.Index(s, ","); idx >= 0 && strings.HasPrefix(s[:idx], "data:") {
		s = s[idx+1:]
	}
	s = strings.TrimSpace(s)
	if b, err := base64.StdEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	return base64.RawStdEncoding.DecodeString(s)
}

func qwen3SkipWAVHeaderIfPresent(br *bufio.Reader) error {
	peek, err := br.Peek(12)
	if err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, bufio.ErrBufferFull) {
			return nil
		}
		return err
	}
	if !qwen3IsRIFFWAV(peek) {
		return nil
	}
	if _, dErr := br.Discard(12); dErr != nil {
		return dErr
	}
	var hdr [8]byte
	for {
		if _, rErr := io.ReadFull(br, hdr[:]); rErr != nil {
			return fmt.Errorf("%w: truncated wav stream header: %v", ErrInvalidWAV, rErr)
		}
		chunkID := string(hdr[0:4])
		chunkSize := int64(binary.LittleEndian.Uint32(hdr[4:8]))
		if chunkID == "data" {
			return nil
		}
		if chunkSize < 0 || chunkSize > 1<<20 {
			return ErrInvalidWAV
		}
		skip := chunkSize
		if skip%2 == 1 {
			skip++
		}
		if _, cErr := io.CopyN(io.Discard, br, skip); cErr != nil {
			return fmt.Errorf("%w: skip wav chunk %q: %v", ErrInvalidWAV, chunkID, cErr)
		}
	}
}
