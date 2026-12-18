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
	EngineLocalVoxCPM = "local_voxcpm"
	VoxCPMStepsDesign = 32
	VoxCPMStepsCall   = 10
	VoxCPMDefaultCFG  = 2.0

	toneCPMDefaultModel   = "openbmb/VoxCPM2"
	toneCPMNativeRate     = 48000
	toneCPMTargetRate     = 24000
	toneCPMDefaultTimeout = 45 * time.Second
	toneCPMMaxBodyBytes   = 64 << 20
)

// ErrVoxCPM indicates an error returned by or while communicating with a VoxCPM2 TTS server.
var ErrVoxCPM = errors.New("speech: voxcpm tts error")

// VoxCPMRequest configures a VoxCPM2 synthesis call (zero-ref design, preset, or controllable clone).
type VoxCPMRequest struct {
	Text        string  `json:"text"`
	VoicePrompt string  `json:"voice_prompt,omitempty"`
	SpeakerRef  string  `json:"speaker_ref,omitempty"`
	RefAudioWAV []byte  `json:"-"`
	RefText     string  `json:"ref_text,omitempty"`
	Steps       int     `json:"inference_timesteps,omitempty"`
	CFGValue    float64 `json:"cfg_value,omitempty"`
	Stream      bool    `json:"stream,omitempty"`
}

// VoxCPMClient talks to a local or private-LAN OpenBMB/VoxCPM2 (48kHz) HTTP service.
type VoxCPMClient struct {
	BaseURL    string
	APIKey     string
	HTTPClient *http.Client
}

// NewVoxCPMClient creates a VoxCPMClient targeting baseURL (e.g. http://127.0.0.1:8006).
func NewVoxCPMClient(baseURL, apiKey string, httpClient *http.Client) *VoxCPMClient {
	hc := httpClient
	if hc == nil {
		hc = &http.Client{Timeout: toneCPMDefaultTimeout}
	}
	return &VoxCPMClient{
		BaseURL:    strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		APIKey:     strings.TrimSpace(apiKey),
		HTTPClient: hc,
	}
}

// VoxCPMBuiltinVoices returns the curated builtin voices for the local VoxCPM2 engine.
func VoxCPMBuiltinVoices() []VoiceCatalogItem {
	return []VoiceCatalogItem{
		{
			CatalogKey:  EngineLocalVoxCPM + ":voxcpm_warm_female",
			EngineKind:  EngineLocalVoxCPM,
			SpeakerRef:  "voxcpm_warm_female",
			Name:        "晴岚 · 温暖自然女声",
			Gender:      "female",
			Lang:        "zh-CN",
			Tags:        []string{"女声", "温暖", "自然", "高保真"},
			SampleText:  "您好，欢迎致电智能服务热线，请问有什么可以帮您？",
			TargetModel: toneCPMDefaultModel,
		},
		{
			CatalogKey:  EngineLocalVoxCPM + ":voxcpm_steady_male",
			EngineKind:  EngineLocalVoxCPM,
			SpeakerRef:  "voxcpm_steady_male",
			Name:        "承宇 · 沉稳干练男声",
			Gender:      "male",
			Lang:        "zh-CN",
			Tags:        []string{"男声", "沉稳", "干练", "咨询播报"},
			SampleText:  "您好，您的业务申请已受理，稍后将为您同步最新进展。",
			TargetModel: toneCPMDefaultModel,
		},
		{
			CatalogKey:  EngineLocalVoxCPM + ":voxcpm_clear_narrator",
			EngineKind:  EngineLocalVoxCPM,
			SpeakerRef:  "voxcpm_clear_narrator",
			Name:        "清言 · 清澈播报声",
			Gender:      "female",
			Lang:        "zh-CN",
			Tags:        []string{"清澈", "播报", "多语种", "高保真"},
			SampleText:  "您好，现为您播报今日服务提示与办理须知。",
			TargetModel: toneCPMDefaultModel,
		},
	}
}

// FormatVoxCPMPrompt sanitizes parentheses in voicePrompt and formats "(" + clean + ")" + text
// for zero-ref parenthetical voice design or controllable cloning style modulation.
func FormatVoxCPMPrompt(voicePrompt, text string) string {
	clean := cleanParen(voicePrompt)
	body := strings.TrimSpace(text)
	if clean == "" {
		return body
	}
	return "(" + clean + ")" + body
}

func cleanParen(s string) string {
	r := strings.NewReplacer(
		"(", "",
		")", "",
		"（", "",
		"）", "",
		"\r", " ",
		"\n", " ",
	)
	return strings.Join(strings.Fields(r.Replace(s)), " ")
}

func (c *VoxCPMClient) applyAuth(req *http.Request) {
	if c != nil && c.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.APIKey)
	}
}

func (c *VoxCPMClient) httpClient() *http.Client {
	if c != nil && c.HTTPClient != nil {
		return c.HTTPClient
	}
	return &http.Client{Timeout: toneCPMDefaultTimeout}
}

// ListVoices queries GET {baseURL}/v1/voices and merges remote speakers with VoxCPMBuiltinVoices.
func (c *VoxCPMClient) ListVoices(ctx context.Context) ([]VoiceCatalogItem, error) {
	builtins := VoxCPMBuiltinVoices()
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
		return builtins, fmt.Errorf("%w: list voices status %d: %s", ErrVoxCPM, resp.StatusCode, strings.TrimSpace(string(raw)))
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
			model = toneCPMDefaultModel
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
			CatalogKey:  EngineLocalVoxCPM + ":" + ref,
			EngineKind:  EngineLocalVoxCPM,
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

// DesignVoice generates 1..3 high-fidelity voice candidates using VoxCPMStepsDesign (32) and
// parenthetical prompt formatting, normalizing 48kHz audio to 24kHz mono WAV via Resample24K.
func (c *VoxCPMClient) DesignVoice(ctx context.Context, voicePrompt, previewText string, candidates int) ([]DesignCandidate, error) {
	if c == nil || c.BaseURL == "" {
		return nil, ErrEndpointEmpty
	}
	if ctx == nil {
		ctx = context.Background()
	}
	prompt := cleanParen(voicePrompt)
	preview := strings.TrimSpace(previewText)
	if prompt == "" {
		return nil, fmt.Errorf("%w: empty voice prompt", ErrVoxCPM)
	}
	if preview == "" {
		return nil, fmt.Errorf("%w: empty preview text", ErrVoxCPM)
	}
	if candidates < 1 {
		candidates = 1
	}
	if candidates > 3 {
		candidates = 3
	}

	formatted := FormatVoxCPMPrompt(prompt, preview)
	payload := map[string]any{
		"model":               toneCPMDefaultModel,
		"voice_prompt":        prompt,
		"input":               formatted,
		"text":                formatted,
		"preview_text":        preview,
		"candidates":          candidates,
		"n":                   candidates,
		"inference_timesteps": VoxCPMStepsDesign,
		"cfg_value":           VoxCPMDefaultCFG,
		"response_format":     "wav",
		"sample_rate":         toneCPMNativeRate,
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
		if _, drainErr := io.Copy(io.Discard, io.LimitReader(resp.Body, 4096)); drainErr != nil {
			return nil, drainErr
		}
		return c.designViaSpeechFallback(ctx, prompt, formatted, candidates)
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, toneCPMMaxBodyBytes))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: voice-design status %d: %s", ErrVoxCPM, resp.StatusCode, strings.TrimSpace(string(raw)))
	}

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.HasPrefix(ct, "audio/") || strings.HasPrefix(ct, "application/octet-stream") || qwen3IsRIFFWAV(raw) {
		cand, cErr := buildVoxCPMDesignCandidate(0, raw, toneCPMNativeRate, "", toneCPMDefaultModel)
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
		return nil, fmt.Errorf("%w: decode voice-design json: %v", ErrVoxCPM, err)
	}
	items := env.Candidates
	if len(items) == 0 {
		items = env.Data
	}
	if len(items) == 0 {
		return nil, fmt.Errorf("%w: voice-design returned zero candidates", ErrVoxCPM)
	}
	if len(items) > candidates {
		items = items[:candidates]
	}

	out := make([]DesignCandidate, 0, len(items))
	for i, item := range items {
		b64 := item.audioB64()
		if b64 == "" {
			return nil, fmt.Errorf("%w: candidate %d missing audio data", ErrVoxCPM, i)
		}
		audioBytes, dErr := qwen3DecodeBase64(b64)
		if dErr != nil {
			return nil, fmt.Errorf("%w: candidate %d invalid base64: %v", ErrVoxCPM, i, dErr)
		}
		sr := item.SampleRate
		if sr <= 0 {
			sr = toneCPMNativeRate
		}
		model := strings.TrimSpace(item.TargetModel)
		if model == "" {
			model = toneCPMDefaultModel
		}
		idx := item.Index
		if idx == 0 && i > 0 {
			idx = i
		}
		cand, cErr := buildVoxCPMDesignCandidate(idx, audioBytes, sr, strings.TrimSpace(item.SpeakerRef), model)
		if cErr != nil {
			return nil, fmt.Errorf("%w: candidate %d: %v", ErrVoxCPM, i, cErr)
		}
		out = append(out, cand)
	}
	return out, nil
}

func (c *VoxCPMClient) designViaSpeechFallback(ctx context.Context, prompt, formatted string, candidates int) ([]DesignCandidate, error) {
	out := make([]DesignCandidate, 0, candidates)
	for i := 0; i < candidates; i++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		payload := map[string]any{
			"model":               toneCPMDefaultModel,
			"input":               formatted,
			"text":                formatted,
			"voice_prompt":        prompt,
			"inference_timesteps": VoxCPMStepsDesign,
			"cfg_value":           VoxCPMDefaultCFG,
			"response_format":     "wav",
			"sample_rate":         toneCPMNativeRate,
			"stream":              false,
			"seed":                2001 + i,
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
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, toneCPMMaxBodyBytes))
		closeErr := resp.Body.Close()
		if readErr != nil {
			return nil, readErr
		}
		if closeErr != nil {
			return nil, closeErr
		}
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("%w: speech fallback status %d: %s", ErrVoxCPM, resp.StatusCode, strings.TrimSpace(string(raw)))
		}
		cand, cErr := buildVoxCPMDesignCandidate(i, raw, toneCPMNativeRate, "", toneCPMDefaultModel)
		if cErr != nil {
			return nil, fmt.Errorf("%w: speech fallback candidate %d: %v", ErrVoxCPM, i, cErr)
		}
		out = append(out, cand)
	}
	return out, nil
}

func buildVoxCPMDesignCandidate(index int, raw []byte, hintRate int, speakerRef, targetModel string) (DesignCandidate, error) {
	if len(raw) == 0 {
		return DesignCandidate{}, errors.New("empty audio payload")
	}
	if hintRate <= 0 {
		hintRate = toneCPMNativeRate
	}
	pcm24k, wav24k, snrDB, err := Resample24K(raw, hintRate)
	if err != nil {
		return DesignCandidate{}, err
	}
	durationMS := (len(pcm24k) / 2) * 1000 / toneCPMTargetRate
	return DesignCandidate{
		Index:       index,
		WAV24k:      wav24k,
		SampleRate:  toneCPMTargetRate,
		DurationMS:  durationMS,
		SNRdB:       snrDB,
		SpeakerRef:  speakerRef,
		TargetModel: targetModel,
	}, nil
}

// SynthesizeStream streams VoxCPM2 synthesis (defaulting to low-latency inference_timesteps=10,
// stream=true) and resamples 48kHz audio chunks to 24kHz mono int16 via Resample24K.
func (c *VoxCPMClient) SynthesizeStream(ctx context.Context, req VoxCPMRequest, onChunk24k func([]int16) error) (time.Duration, error) {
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

	steps := req.Steps
	if steps <= 0 {
		steps = VoxCPMStepsCall
	}
	cfgVal := req.CFGValue
	if cfgVal <= 0 {
		cfgVal = VoxCPMDefaultCFG
	}

	formatted := FormatVoxCPMPrompt(req.VoicePrompt, text)
	payload := map[string]any{
		"model":               toneCPMDefaultModel,
		"input":               formatted,
		"text":                formatted,
		"inference_timesteps": steps,
		"cfg_value":           cfgVal,
		"response_format":     "pcm",
		"sample_rate":         toneCPMNativeRate,
		"stream":              true,
	}
	if vp := cleanParen(req.VoicePrompt); vp != "" {
		payload["voice_prompt"] = vp
	}
	if spk := strings.TrimSpace(req.SpeakerRef); spk != "" {
		payload["voice"] = spk
		payload["speaker_ref"] = spk
	}
	if len(req.RefAudioWAV) > 0 {
		payload["ref_audio_b64"] = base64.StdEncoding.EncodeToString(req.RefAudioWAV)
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
			return 0, fmt.Errorf("%w: status %d (read body: %v)", ErrVoxCPM, resp.StatusCode, readErr)
		}
		return 0, fmt.Errorf("%w: status %d: %s", ErrVoxCPM, resp.StatusCode, strings.TrimSpace(string(errBody)))
	}

	br := bufio.NewReaderSize(resp.Body, 32*1024)
	streamRate, hdrErr := toneCPMSkipWAVHeader(br, toneCPMNativeRate)
	if hdrErr != nil {
		return 0, hdrErr
	}

	chunkBytes := (streamRate / 50) * 2
	if chunkBytes < audio.FrameSamples24k20ms*2 {
		chunkBytes = audio.FrameSamples24k20ms * 2
	}
	if chunkBytes%4 != 0 {
		chunkBytes += 4 - (chunkBytes % 4)
	}

	rawBuf := make([]byte, chunkBytes)
	var firstAudio time.Duration
	pending := 0

	emit := func(raw []byte) error {
		if len(raw) < 2 {
			return nil
		}
		even := len(raw) - (len(raw) % 2)
		pcm24kBytes, _, _, rErr := Resample24K(raw[:even], streamRate)
		if rErr != nil {
			return rErr
		}
		if len(pcm24kBytes) < 2 {
			return nil
		}
		return onChunk24k(qwen3BytesToPCM16LE(pcm24kBytes))
	}

	for {
		if ctx.Err() != nil {
			return firstAudio, ctx.Err()
		}
		n, rErr := br.Read(rawBuf[pending:])
		if n > 0 {
			if firstAudio == 0 {
				firstAudio = time.Since(start)
			}
			pending += n
			if pending == chunkBytes {
				if cErr := emit(rawBuf[:pending]); cErr != nil {
					return firstAudio, cErr
				}
				pending = 0
			}
		}
		if rErr != nil {
			if errors.Is(rErr, io.EOF) {
				if pending >= 2 {
					if cErr := emit(rawBuf[:pending]); cErr != nil {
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
func (c *VoxCPMClient) SynthesizeWAV(ctx context.Context, req VoxCPMRequest) ([]byte, error) {
	var all []int16
	_, err := c.SynthesizeStream(ctx, req, func(pcm24k []int16) error {
		all = append(all, pcm24k...)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return EncodeMonoWAV(all, toneCPMTargetRate), nil
}

func toneCPMSkipWAVHeader(br *bufio.Reader, defaultRate int) (int, error) {
	peek, err := br.Peek(12)
	if err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, bufio.ErrBufferFull) {
			return defaultRate, nil
		}
		return defaultRate, err
	}
	if !qwen3IsRIFFWAV(peek) {
		return defaultRate, nil
	}
	if _, dErr := br.Discard(12); dErr != nil {
		return defaultRate, dErr
	}

	rate := defaultRate
	var hdr [8]byte
	for {
		if _, rErr := io.ReadFull(br, hdr[:]); rErr != nil {
			return rate, fmt.Errorf("%w: truncated wav stream header: %v", ErrInvalidWAV, rErr)
		}
		chunkID := string(hdr[0:4])
		chunkSize := int64(binary.LittleEndian.Uint32(hdr[4:8]))
		if chunkID == "data" {
			if rate <= 0 {
				rate = defaultRate
			}
			return rate, nil
		}
		if chunkSize < 0 || chunkSize > 1<<20 {
			return rate, ErrInvalidWAV
		}
		if chunkID == "fmt " && chunkSize >= 16 && chunkSize <= 64*1024 {
			fmtBuf := make([]byte, chunkSize)
			if _, fErr := io.ReadFull(br, fmtBuf); fErr != nil {
				return rate, fmt.Errorf("%w: read wav fmt chunk: %v", ErrInvalidWAV, fErr)
			}
			if sr := int(binary.LittleEndian.Uint32(fmtBuf[4:8])); sr > 0 {
				rate = sr
			}
			if chunkSize%2 == 1 {
				if _, pErr := br.Discard(1); pErr != nil {
					return rate, pErr
				}
			}
			continue
		}
		skip := chunkSize
		if skip%2 == 1 {
			skip++
		}
		if _, cErr := io.CopyN(io.Discard, br, skip); cErr != nil {
			return rate, fmt.Errorf("%w: skip wav chunk %q: %v", ErrInvalidWAV, chunkID, cErr)
		}
	}
}
