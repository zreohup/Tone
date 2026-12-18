package speech

import (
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
	EngineOpenAITTS = "openai_tts"

	defaultOpenAITTSModel       = "tts-1"
	defaultOpenAITTSVoice       = "alloy"
	defaultOpenAITTSSampleRate  = 24000
	defaultOpenAITTSTimeout     = 45 * time.Second
	defaultOpenAIDesignCFMSteps = 25
	defaultOpenAIPreviewText    = "您好，请问有什么可以帮您？"
	maxOpenAITTSVoiceListBytes  = 4 << 20
	maxOpenAITTSResponseBytes   = 32 << 20
)

var (
	ErrOpenAITTSEndpoint = errors.New("speech: openai_tts endpoint required")
	ErrOpenAITTSRequest  = errors.New("speech: openai_tts invalid request")
	ErrOpenAITTSAPI      = errors.New("speech: openai_tts api error")
)

// OpenAISpeechRequest configures a synthesis call against a standard /v1/audio/speech service
// (such as IndexTTS-2.5, ZONOS3-Mini, Kokoro-82M, voicebox, or Neiroha).
type OpenAISpeechRequest struct {
	Text         string
	Voice        string
	Model        string
	Instructions string
	Speed        float64
	EmoAlpha     float64
	CFMSteps     int
	RefAudioWAV  []byte
	RefText      string
	Stream       bool
}

// OpenAISpeechClient connects to any standard OpenAI-compatible TTS HTTP endpoint.
type OpenAISpeechClient struct {
	BaseURL      string
	APIKey       string
	DefaultModel string
	HTTPClient   *http.Client
}

// NewOpenAISpeechClient constructs an OpenAISpeechClient targeting baseURL.
func NewOpenAISpeechClient(baseURL, apiKey string, httpClient *http.Client) *OpenAISpeechClient {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: defaultOpenAITTSTimeout}
	}
	return &OpenAISpeechClient{
		BaseURL:      strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		APIKey:       strings.TrimSpace(apiKey),
		DefaultModel: defaultOpenAITTSModel,
		HTTPClient:   httpClient,
	}
}

// OpenAITTSBuiltinVoices returns the 6 standard OpenAI-compatible preset voices.
func OpenAITTSBuiltinVoices() []VoiceCatalogItem {
	return []VoiceCatalogItem{
		{
			CatalogKey:  EngineOpenAITTS + ":alloy",
			EngineKind:  EngineOpenAITTS,
			SpeakerRef:  "alloy",
			Name:        "Alloy · 均衡中性声",
			Gender:      "neutral",
			Lang:        "zh-CN",
			Tags:        []string{"均衡", "标准", "通用"},
			SampleText:  "您好，这里是智能语音服务热线，请问有什么可以帮您？",
			TargetModel: defaultOpenAITTSModel,
		},
		{
			CatalogKey:  EngineOpenAITTS + ":nova",
			EngineKind:  EngineOpenAITTS,
			SpeakerRef:  "nova",
			Name:        "Nova · 温暖清晰女声",
			Gender:      "female",
			Lang:        "zh-CN",
			Tags:        []string{"温暖", "清晰", "客服"},
			SampleText:  "您好，很高兴为您服务，请问需要办理哪项业务？",
			TargetModel: defaultOpenAITTSModel,
		},
		{
			CatalogKey:  EngineOpenAITTS + ":shimmer",
			EngineKind:  EngineOpenAITTS,
			SpeakerRef:  "shimmer",
			Name:        "Shimmer · 柔和明亮女声",
			Gender:      "female",
			Lang:        "zh-CN",
			Tags:        []string{"柔和", "明亮", "回访"},
			SampleText:  "您好，感谢您的信任与支持，本次来电为您核实服务进度。",
			TargetModel: defaultOpenAITTSModel,
		},
		{
			CatalogKey:  EngineOpenAITTS + ":echo",
			EngineKind:  EngineOpenAITTS,
			SpeakerRef:  "echo",
			Name:        "Echo · 沉稳自然男声",
			Gender:      "male",
			Lang:        "zh-CN",
			Tags:        []string{"沉稳", "自然", "通知"},
			SampleText:  "您好，来电确认您预约的时间安排，如需调整请直接告知。",
			TargetModel: defaultOpenAITTSModel,
		},
		{
			CatalogKey:  EngineOpenAITTS + ":onyx",
			EngineKind:  EngineOpenAITTS,
			SpeakerRef:  "onyx",
			Name:        "Onyx · 浑厚商务男声",
			Gender:      "male",
			Lang:        "zh-CN",
			Tags:        []string{"浑厚", "商务", "播报"},
			SampleText:  "您好，现为您播报最新服务公告与办理须知。",
			TargetModel: defaultOpenAITTSModel,
		},
		{
			CatalogKey:  EngineOpenAITTS + ":fable",
			EngineKind:  EngineOpenAITTS,
			SpeakerRef:  "fable",
			Name:        "Fable · 叙事表现声",
			Gender:      "neutral",
			Lang:        "en-US",
			Tags:        []string{"叙事", "双语", "表现力"},
			SampleText:  "Hello, welcome to our service desk. How may I assist you today?",
			TargetModel: defaultOpenAITTSModel,
		},
	}
}

func (c *OpenAISpeechClient) client() *http.Client {
	if c != nil && c.HTTPClient != nil {
		return c.HTTPClient
	}
	return &http.Client{Timeout: defaultOpenAITTSTimeout}
}

func (c *OpenAISpeechClient) applyAuth(req *http.Request) {
	if c != nil && c.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.APIKey)
	}
}

func (c *OpenAISpeechClient) resolveModel(override string) string {
	if m := strings.TrimSpace(override); m != "" {
		return m
	}
	if c != nil {
		if m := strings.TrimSpace(c.DefaultModel); m != "" {
			return m
		}
	}
	return defaultOpenAITTSModel
}

// ListVoices queries GET {baseURL}/v1/voices and merges remote voices with OpenAITTSBuiltinVoices.
func (c *OpenAISpeechClient) ListVoices(ctx context.Context) ([]VoiceCatalogItem, error) {
	builtins := OpenAITTSBuiltinVoices()
	if c == nil || strings.TrimSpace(c.BaseURL) == "" {
		return builtins, ErrOpenAITTSEndpoint
	}
	if ctx == nil {
		ctx = context.Background()
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+"/v1/voices", nil)
	if err != nil {
		return builtins, err
	}
	c.applyAuth(req)

	resp, err := c.client().Do(req)
	if err != nil {
		return builtins, err
	}
	defer func() { _ = resp.Body.Close() }()

	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxOpenAITTSVoiceListBytes))
	if readErr != nil {
		return builtins, readErr
	}
	if resp.StatusCode != http.StatusOK {
		return builtins, fmt.Errorf("%w: list voices status %d: %s", ErrOpenAITTSAPI, resp.StatusCode, strings.TrimSpace(string(raw)))
	}

	remote := parseOpenAIRemoteVoices(raw)
	for i := range builtins {
		builtins[i].EngineReady = true
	}

	indexByRef := make(map[string]int, len(builtins))
	for i, item := range builtins {
		indexByRef[strings.ToLower(item.SpeakerRef)] = i
	}

	out := make([]VoiceCatalogItem, len(builtins), len(builtins)+len(remote))
	copy(out, builtins)

	defaultModel := c.resolveModel("")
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
		tags := rv.Tags
		if len(tags) == 0 {
			tags = []string{"标准接口"}
		}
		indexByRef[key] = len(out)
		out = append(out, VoiceCatalogItem{
			CatalogKey:  EngineOpenAITTS + ":" + ref,
			EngineKind:  EngineOpenAITTS,
			SpeakerRef:  ref,
			Name:        firstNonEmptyOpenAI(rv.Name, ref),
			Gender:      firstNonEmptyOpenAI(rv.Gender, "neutral"),
			Lang:        firstNonEmptyOpenAI(rv.Lang, rv.Language, "zh-CN"),
			Tags:        tags,
			SampleText:  firstNonEmptyOpenAI(rv.SampleText, defaultOpenAIPreviewText),
			TargetModel: firstNonEmptyOpenAI(rv.TargetModel, rv.Model, defaultModel),
			EngineReady: true,
		})
	}
	return out, nil
}

// DesignVoice synthesizes 1..3 voice candidates via POST {baseURL}/v1/audio/speech using
// instructions, emo_alpha, and cfm_steps, normalizing any input sample rate to 24kHz via Resample24K.
func (c *OpenAISpeechClient) DesignVoice(ctx context.Context, voicePrompt, previewText string, candidates int) ([]DesignCandidate, error) {
	if c == nil || strings.TrimSpace(c.BaseURL) == "" {
		return nil, ErrOpenAITTSEndpoint
	}
	if ctx == nil {
		ctx = context.Background()
	}
	prompt := strings.TrimSpace(voicePrompt)
	if prompt == "" {
		return nil, fmt.Errorf("%w: voice_prompt required", ErrOpenAITTSRequest)
	}
	preview := strings.TrimSpace(previewText)
	if preview == "" {
		preview = defaultOpenAIPreviewText
	}
	if candidates <= 0 {
		candidates = 1
	} else if candidates > 3 {
		candidates = 3
	}

	designEmoAlphas := [3]float64{0.25, 0.28, 0.30}
	model := c.resolveModel("")
	out := make([]DesignCandidate, 0, candidates)
	for i := 0; i < candidates; i++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		raw, err := c.postSpeech(ctx, OpenAISpeechRequest{
			Text:         preview,
			Voice:        defaultOpenAITTSVoice,
			Model:        model,
			Instructions: prompt,
			EmoAlpha:     designEmoAlphas[i],
			CFMSteps:     defaultOpenAIDesignCFMSteps,
		})
		if err != nil {
			return nil, err
		}
		pcm24k, wav24k, snrDB, rErr := Resample24K(raw, defaultOpenAITTSSampleRate)
		if rErr != nil {
			return nil, fmt.Errorf("%w: resample candidate %d: %v", ErrOpenAITTSAPI, i, rErr)
		}
		durMS := (len(pcm24k) / 2) * 1000 / defaultOpenAITTSSampleRate
		out = append(out, DesignCandidate{
			Index:       i,
			WAV24k:      wav24k,
			SampleRate:  defaultOpenAITTSSampleRate,
			DurationMS:  durMS,
			SNRdB:       snrDB,
			TargetModel: model,
		})
	}
	return out, nil
}

// SynthesizeStream invokes POST {baseURL}/v1/audio/speech, forwards emo_alpha (clamped 0.0..1.0),
// cfm_steps, instructions, and optional ref_audio_b64 + ref_text, normalizes audio to 24kHz int16,
// and emits 20ms PCM frames to onChunk24k.
func (c *OpenAISpeechClient) SynthesizeStream(ctx context.Context, req OpenAISpeechRequest, onChunk24k func([]int16) error) (time.Duration, error) {
	if c == nil || strings.TrimSpace(c.BaseURL) == "" {
		return 0, ErrOpenAITTSEndpoint
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(req.Text) == "" {
		return 0, ErrEmptyVoiceText
	}
	if onChunk24k == nil {
		return 0, fmt.Errorf("%w: onChunk24k callback required", ErrOpenAITTSRequest)
	}

	start := time.Now()
	raw, err := c.postSpeech(ctx, req)
	if err != nil {
		return 0, err
	}
	firstAudio := time.Since(start)
	if firstAudio <= 0 {
		firstAudio = time.Nanosecond
	}

	pcm24kBytes, _, _, rErr := Resample24K(raw, defaultOpenAITTSSampleRate)
	if rErr != nil {
		return firstAudio, fmt.Errorf("%w: resample audio: %v", ErrOpenAITTSAPI, rErr)
	}

	totalSamples := len(pcm24kBytes) / 2
	if totalSamples == 0 {
		return firstAudio, nil
	}

	const frameSize = audio.FrameSamples24k20ms
	frame := make([]int16, frameSize)
	for offset := 0; offset < totalSamples; offset += frameSize {
		if ctx.Err() != nil {
			return firstAudio, ctx.Err()
		}
		n := totalSamples - offset
		if n > frameSize {
			n = frameSize
		}
		for i := 0; i < n; i++ {
			bIdx := (offset + i) * 2
			frame[i] = int16(binary.LittleEndian.Uint16(pcm24kBytes[bIdx : bIdx+2]))
		}
		if cbErr := onChunk24k(frame[:n]); cbErr != nil {
			return firstAudio, cbErr
		}
	}
	return firstAudio, nil
}

// SynthesizeWAV collects SynthesizeStream output into a 24kHz mono 16-bit PCM WAV byte slice.
func (c *OpenAISpeechClient) SynthesizeWAV(ctx context.Context, req OpenAISpeechRequest) ([]byte, error) {
	var all []int16
	_, err := c.SynthesizeStream(ctx, req, func(pcm24k []int16) error {
		all = append(all, pcm24k...)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return EncodeMonoWAV(all, defaultOpenAITTSSampleRate), nil
}

func (c *OpenAISpeechClient) postSpeech(ctx context.Context, req OpenAISpeechRequest) ([]byte, error) {
	payload := map[string]any{
		"model":           c.resolveModel(req.Model),
		"input":           strings.TrimSpace(req.Text),
		"voice":           firstNonEmptyOpenAI(req.Voice, defaultOpenAITTSVoice),
		"response_format": "wav",
	}
	if req.Speed > 0 {
		payload["speed"] = clampOpenAIFloat(req.Speed, 0.25, 4.0)
	}
	if inst := strings.TrimSpace(req.Instructions); inst != "" {
		payload["instructions"] = inst
	}
	if req.EmoAlpha != 0 {
		payload["emo_alpha"] = clampOpenAIFloat(req.EmoAlpha, 0.0, 1.0)
	}
	if req.CFMSteps > 0 {
		payload["cfm_steps"] = req.CFMSteps
	}
	if len(req.RefAudioWAV) > 0 {
		payload["ref_audio_b64"] = base64.StdEncoding.EncodeToString(req.RefAudioWAV)
	}
	if refText := strings.TrimSpace(req.RefText); refText != "" {
		payload["ref_text"] = refText
	}
	if req.Stream {
		payload["stream"] = true
	}

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/v1/audio/speech", bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	c.applyAuth(httpReq)

	resp, err := c.client().Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxOpenAITTSResponseBytes))
	if readErr != nil {
		return nil, readErr
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: status %d: %s", ErrOpenAITTSAPI, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if len(raw) == 0 {
		return nil, fmt.Errorf("%w: empty audio response", ErrOpenAITTSAPI)
	}
	return raw, nil
}

type openAIRemoteVoice struct {
	ID          string   `json:"id"`
	VoiceID     string   `json:"voice_id"`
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

func (v openAIRemoteVoice) resolvedRef() string {
	return firstNonEmptyOpenAI(v.SpeakerRef, v.VoiceID, v.ID)
}

func parseOpenAIRemoteVoices(raw []byte) []openAIRemoteVoice {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}
	var env struct {
		Voices []openAIRemoteVoice `json:"voices"`
		Data   []openAIRemoteVoice `json:"data"`
	}
	if err := json.Unmarshal(trimmed, &env); err == nil {
		if len(env.Voices) > 0 {
			return env.Voices
		}
		if len(env.Data) > 0 {
			return env.Data
		}
	}
	var objList []openAIRemoteVoice
	if err := json.Unmarshal(trimmed, &objList); err == nil && len(objList) > 0 {
		return objList
	}
	var strList []string
	if err := json.Unmarshal(trimmed, &strList); err == nil && len(strList) > 0 {
		out := make([]openAIRemoteVoice, 0, len(strList))
		for _, s := range strList {
			if id := strings.TrimSpace(s); id != "" {
				out = append(out, openAIRemoteVoice{ID: id, Name: id})
			}
		}
		return out
	}
	var envStr struct {
		Voices []string `json:"voices"`
	}
	if err := json.Unmarshal(trimmed, &envStr); err == nil && len(envStr.Voices) > 0 {
		out := make([]openAIRemoteVoice, 0, len(envStr.Voices))
		for _, s := range envStr.Voices {
			if id := strings.TrimSpace(s); id != "" {
				out = append(out, openAIRemoteVoice{ID: id, Name: id})
			}
		}
		return out
	}
	return nil
}

func clampOpenAIFloat(v, minVal, maxVal float64) float64 {
	if v < minVal {
		return minVal
	}
	if v > maxVal {
		return maxVal
	}
	return v
}

func firstNonEmptyOpenAI(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}
