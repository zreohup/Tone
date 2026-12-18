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
	EngineLocalMOSS          = "local_moss"
	defaultMOSSModel         = "MOSS-TTS-Realtime"
	defaultMOSSSampleRate    = 24000
	maxMOSSVoiceListBytes    = 4 << 20
	maxMOSSDesignResponseLen = 32 << 20
)

var (
	ErrMOSSLocalEndpoint = errors.New("speech: local moss endpoint required")
	ErrMOSSLocalRequest  = errors.New("speech: local moss invalid request")
	ErrMOSSLocalAPI      = errors.New("speech: local moss api error")
)

// MOSSLocalTTSRequest configures a local OpenMOSS synthesis request.
type MOSSLocalTTSRequest struct {
	Text           string
	SpeakerRef     string
	ReferenceAudio []byte
	ReferenceText  string
	Model          string
	SampleRate     int
	Speed          float64
}

// MOSSLocalBuiltinVoices returns the curated builtin voices for the local OpenMOSS engine.
func MOSSLocalBuiltinVoices() []VoiceCatalogItem {
	return []VoiceCatalogItem{
		{
			CatalogKey:  "local_moss:moss_warm_f",
			EngineKind:  EngineLocalMOSS,
			SpeakerRef:  "moss_warm_f",
			Name:        "MOSS 温暖女声",
			Gender:      "female",
			Lang:        "zh-CN",
			Tags:        []string{"温暖", "亲和", "客服"},
			SampleText:  "您好，请问有什么可以帮您？",
			TargetModel: defaultMOSSModel,
		},
		{
			CatalogKey:  "local_moss:moss_steady_m",
			EngineKind:  EngineLocalMOSS,
			SpeakerRef:  "moss_steady_m",
			Name:        "MOSS 沉稳男声",
			Gender:      "male",
			Lang:        "zh-CN",
			Tags:        []string{"沉稳", "专业", "政务"},
			SampleText:  "您好，为您播报最新服务通知。",
			TargetModel: defaultMOSSModel,
		},
		{
			CatalogKey:  "local_moss:moss_clear_f",
			EngineKind:  EngineLocalMOSS,
			SpeakerRef:  "moss_clear_f",
			Name:        "MOSS 清晰女声",
			Gender:      "female",
			Lang:        "zh-CN",
			Tags:        []string{"清晰", "干练", "通知"},
			SampleText:  "您好，您的预约信息已确认完成。",
			TargetModel: defaultMOSSModel,
		},
	}
}

// MOSSLocalClient connects to a local OpenMOSS VoiceGenerator / MOSS-TTS-Realtime HTTP server.
type MOSSLocalClient struct {
	BaseURL    string
	APIKey     string
	HTTPClient *http.Client
}

// NewMOSSLocalClient constructs a MOSSLocalClient targeting baseURL.
func NewMOSSLocalClient(baseURL, apiKey string, httpClient *http.Client) *MOSSLocalClient {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 45 * time.Second}
	}
	return &MOSSLocalClient{
		BaseURL:    strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		APIKey:     strings.TrimSpace(apiKey),
		HTTPClient: httpClient,
	}
}

func (c *MOSSLocalClient) setAuth(req *http.Request) {
	if c.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.APIKey)
	}
}

// ListVoices fetches GET {baseURL}/v1/voices (falling back to GET {baseURL}/speakers on 404)
// and merges remote speakers with MOSSLocalBuiltinVoices.
func (c *MOSSLocalClient) ListVoices(ctx context.Context) ([]VoiceCatalogItem, error) {
	builtins := MOSSLocalBuiltinVoices()
	if c == nil || c.BaseURL == "" {
		return builtins, ErrMOSSLocalEndpoint
	}

	raw, status, err := c.fetchVoiceListRaw(ctx, c.BaseURL+"/v1/voices")
	if err == nil && status == http.StatusNotFound {
		raw, status, err = c.fetchVoiceListRaw(ctx, c.BaseURL+"/speakers")
	}
	if err != nil {
		return builtins, err
	}
	if status != http.StatusOK {
		return builtins, fmt.Errorf("%w: status %d: %s", ErrMOSSLocalAPI, status, strings.TrimSpace(string(raw)))
	}

	remote, err := parseMOSSVoiceList(raw)
	if err != nil {
		return builtins, err
	}

	merged := make([]VoiceCatalogItem, 0, len(builtins)+len(remote))
	byRef := make(map[string]int, len(builtins)+len(remote))
	for _, b := range builtins {
		b.EngineReady = true
		byRef[b.SpeakerRef] = len(merged)
		merged = append(merged, b)
	}
	for _, item := range remote {
		item.EngineKind = EngineLocalMOSS
		item.EngineReady = true
		if item.CatalogKey == "" {
			item.CatalogKey = EngineLocalMOSS + ":" + item.SpeakerRef
		}
		if item.Name == "" {
			item.Name = item.SpeakerRef
		}
		if item.Gender == "" {
			item.Gender = "neutral"
		}
		if item.Lang == "" {
			item.Lang = "zh-CN"
		}
		if item.TargetModel == "" {
			item.TargetModel = defaultMOSSModel
		}
		if idx, exists := byRef[item.SpeakerRef]; exists {
			if item.Name != item.SpeakerRef {
				merged[idx].Name = item.Name
			}
			if len(item.Tags) > 0 {
				merged[idx].Tags = item.Tags
			}
			if item.SampleText != "" {
				merged[idx].SampleText = item.SampleText
			}
			continue
		}
		byRef[item.SpeakerRef] = len(merged)
		merged = append(merged, item)
	}
	return merged, nil
}

func (c *MOSSLocalClient) fetchVoiceListRaw(ctx context.Context, endpoint string) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, 0, err
	}
	c.setAuth(req)

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxMOSSVoiceListBytes))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	return raw, resp.StatusCode, nil
}

type mossVoiceWire struct {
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

func (w mossVoiceWire) toCatalogItem() (VoiceCatalogItem, bool) {
	ref := strings.TrimSpace(w.SpeakerRef)
	if ref == "" {
		ref = strings.TrimSpace(w.ID)
	}
	if ref == "" {
		ref = strings.TrimSpace(w.VoiceID)
	}
	if ref == "" {
		return VoiceCatalogItem{}, false
	}
	lang := strings.TrimSpace(w.Lang)
	if lang == "" {
		lang = strings.TrimSpace(w.Language)
	}
	model := strings.TrimSpace(w.TargetModel)
	if model == "" {
		model = strings.TrimSpace(w.Model)
	}
	return VoiceCatalogItem{
		CatalogKey:  EngineLocalMOSS + ":" + ref,
		EngineKind:  EngineLocalMOSS,
		SpeakerRef:  ref,
		Name:        strings.TrimSpace(w.Name),
		Gender:      strings.TrimSpace(w.Gender),
		Lang:        lang,
		Tags:        w.Tags,
		SampleText:  strings.TrimSpace(w.SampleText),
		TargetModel: model,
		EngineReady: true,
	}, true
}

func parseMOSSVoiceList(raw []byte) ([]VoiceCatalogItem, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, nil
	}

	if trimmed[0] == '[' {
		return decodeMOSSVoiceArray(trimmed)
	}

	var env struct {
		Voices   json.RawMessage `json:"voices"`
		Data     json.RawMessage `json:"data"`
		Speakers json.RawMessage `json:"speakers"`
	}
	if err := json.Unmarshal(trimmed, &env); err != nil {
		return nil, err
	}
	for _, field := range []json.RawMessage{env.Voices, env.Data, env.Speakers} {
		if len(bytes.TrimSpace(field)) > 0 {
			return decodeMOSSVoiceArray(field)
		}
	}
	return nil, nil
}

func decodeMOSSVoiceArray(raw []byte) ([]VoiceCatalogItem, error) {
	var objs []mossVoiceWire
	if err := json.Unmarshal(raw, &objs); err == nil {
		out := make([]VoiceCatalogItem, 0, len(objs))
		for _, o := range objs {
			if item, ok := o.toCatalogItem(); ok {
				out = append(out, item)
			}
		}
		return out, nil
	}
	var names []string
	if err := json.Unmarshal(raw, &names); err != nil {
		return nil, err
	}
	out := make([]VoiceCatalogItem, 0, len(names))
	for _, n := range names {
		ref := strings.TrimSpace(n)
		if ref == "" {
			continue
		}
		out = append(out, VoiceCatalogItem{
			CatalogKey:  EngineLocalMOSS + ":" + ref,
			EngineKind:  EngineLocalMOSS,
			SpeakerRef:  ref,
			Name:        ref,
			Gender:      "neutral",
			Lang:        "zh-CN",
			TargetModel: defaultMOSSModel,
			EngineReady: true,
		})
	}
	return out, nil
}

// DesignVoice calls POST {baseURL}/v1/voice/generations and returns 1..3 normalized DesignCandidate WAV clips.
func (c *MOSSLocalClient) DesignVoice(ctx context.Context, instruction, text string, n int) ([]DesignCandidate, error) {
	if c == nil || c.BaseURL == "" {
		return nil, ErrMOSSLocalEndpoint
	}
	inst := strings.TrimSpace(instruction)
	txt := strings.TrimSpace(text)
	if inst == "" || txt == "" {
		return nil, fmt.Errorf("%w: instruction and text are required", ErrMOSSLocalRequest)
	}
	if n <= 0 {
		n = 1
	}
	if n > 3 {
		n = 3
	}

	payload := struct {
		Instruction    string `json:"instruction"`
		Text           string `json:"text"`
		N              int    `json:"n"`
		ResponseFormat string `json:"response_format"`
		SampleRate     int    `json:"sample_rate"`
	}{
		Instruction:    inst,
		Text:           txt,
		N:              n,
		ResponseFormat: "wav",
		SampleRate:     defaultMOSSSampleRate,
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/v1/voice/generations", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	c.setAuth(req)

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxMOSSDesignResponseLen))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: status %d: %s", ErrMOSSLocalAPI, resp.StatusCode, strings.TrimSpace(string(raw)))
	}

	var parsed struct {
		Data []struct {
			Index       int    `json:"index"`
			B64JSON     string `json:"b64_json"`
			DurationMS  int    `json:"duration_ms"`
			SpeakerRef  string `json:"speaker_ref"`
			TargetModel string `json:"target_model"`
			Model       string `json:"model"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, err
	}
	if len(parsed.Data) == 0 {
		return nil, fmt.Errorf("%w: empty design candidates", ErrMOSSLocalAPI)
	}

	out := make([]DesignCandidate, 0, len(parsed.Data))
	for i, item := range parsed.Data {
		b64 := strings.TrimSpace(item.B64JSON)
		if idx := strings.Index(b64, ","); idx >= 0 && strings.HasPrefix(b64[:idx], "data:") {
			b64 = b64[idx+1:]
		}
		audioBytes, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid b64_json at index %d: %v", ErrMOSSLocalAPI, i, err)
		}
		if len(audioBytes) == 0 {
			continue
		}

		var pcm []int16
		sampleRate := defaultMOSSSampleRate
		wavBytes := audioBytes
		if len(audioBytes) >= 44 && string(audioBytes[:4]) == "RIFF" && string(audioBytes[8:12]) == "WAVE" {
			decodedPCM, sr, decErr := DecodeMonoWAV(audioBytes)
			if decErr != nil {
				return nil, fmt.Errorf("%w: decode wav candidate %d: %v", ErrMOSSLocalAPI, i, decErr)
			}
			pcm = decodedPCM
			sampleRate = sr
		} else {
			samples := len(audioBytes) / 2
			pcm = make([]int16, samples)
			for s := 0; s < samples; s++ {
				pcm[s] = int16(binary.LittleEndian.Uint16(audioBytes[s*2 : s*2+2]))
			}
			wavBytes = EncodeMonoWAV(pcm, sampleRate)
		}

		durMS := item.DurationMS
		if durMS <= 0 && sampleRate > 0 {
			durMS = len(pcm) * 1000 / sampleRate
		}
		idxVal := item.Index
		if idxVal == 0 && i > 0 {
			idxVal = i
		}
		targetModel := strings.TrimSpace(item.TargetModel)
		if targetModel == "" {
			targetModel = strings.TrimSpace(item.Model)
		}
		if targetModel == "" {
			targetModel = "MOSS-VoiceGenerator"
		}

		out = append(out, DesignCandidate{
			Index:       idxVal,
			WAV24k:      wavBytes,
			SampleRate:  sampleRate,
			DurationMS:  durMS,
			SNRdB:       ComputePCM16SNRdB(pcm),
			SpeakerRef:  strings.TrimSpace(item.SpeakerRef),
			TargetModel: targetModel,
		})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: no valid audio candidates", ErrMOSSLocalAPI)
	}
	return out, nil
}

// SynthesizeStream streams 24kHz mono int16 LE PCM frames via POST {baseURL}/v1/audio/speech.
func (c *MOSSLocalClient) SynthesizeStream(ctx context.Context, req MOSSLocalTTSRequest, onChunk24k func(pcm24k []int16) error) (time.Duration, error) {
	if c == nil || c.BaseURL == "" {
		return 0, ErrMOSSLocalEndpoint
	}
	if onChunk24k == nil {
		return 0, fmt.Errorf("%w: nil onChunk24k callback", ErrMOSSLocalRequest)
	}
	text := strings.TrimSpace(req.Text)
	if text == "" {
		return 0, fmt.Errorf("%w: text required", ErrMOSSLocalRequest)
	}

	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = defaultMOSSModel
	}
	sampleRate := req.SampleRate
	if sampleRate <= 0 {
		sampleRate = defaultMOSSSampleRate
	}

	payload := map[string]any{
		"model":           model,
		"input":           text,
		"stream":          true,
		"response_format": "pcm",
		"sample_rate":     sampleRate,
	}
	if len(req.ReferenceAudio) > 0 {
		payload["reference_audio"] = base64.StdEncoding.EncodeToString(req.ReferenceAudio)
		if refText := strings.TrimSpace(req.ReferenceText); refText != "" {
			payload["reference_text"] = refText
		}
	} else {
		voice := strings.TrimSpace(req.SpeakerRef)
		if voice == "" {
			voice = "moss_warm_f"
		}
		payload["voice"] = voice
	}
	if req.Speed > 0 {
		payload["speed"] = req.Speed
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return 0, err
	}

	start := time.Now()
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/v1/audio/speech", bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	c.setAuth(httpReq)

	resp, err := c.HTTPClient.Do(httpReq)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		errBody, rErr := io.ReadAll(io.LimitReader(resp.Body, 4096))
		if rErr != nil {
			return 0, fmt.Errorf("%w: status %d", ErrMOSSLocalAPI, resp.StatusCode)
		}
		return 0, fmt.Errorf("%w: status %d: %s", ErrMOSSLocalAPI, resp.StatusCode, strings.TrimSpace(string(errBody)))
	}

	const frameBytes24k = audio.FrameSamples24k20ms * 2 // 960 bytes
	rawChunk := make([]byte, frameBytes24k)
	pcm24k := make([]int16, audio.FrameSamples24k20ms)
	var firstAudio time.Duration
	pending := 0
	headerChecked := false

	for {
		if ctx.Err() != nil {
			return firstAudio, ctx.Err()
		}
		n, rErr := resp.Body.Read(rawChunk[pending:])
		if n > 0 {
			if firstAudio == 0 {
				firstAudio = time.Since(start)
			}
			pending += n
			if !headerChecked && pending >= 44 {
				headerChecked = true
				if string(rawChunk[:4]) == "RIFF" && string(rawChunk[8:12]) == "WAVE" {
					copy(rawChunk, rawChunk[44:pending])
					pending -= 44
				}
			}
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
					tail := make([]int16, samples)
					for i := 0; i < samples; i++ {
						tail[i] = int16(binary.LittleEndian.Uint16(rawChunk[i*2 : i*2+2]))
					}
					if cErr := onChunk24k(tail); cErr != nil {
						return firstAudio, cErr
					}
				}
				return firstAudio, nil
			}
			return firstAudio, rErr
		}
	}
}

// SynthesizeWAV collects SynthesizeStream into a 24kHz mono 16-bit PCM WAV byte slice.
func (c *MOSSLocalClient) SynthesizeWAV(ctx context.Context, req MOSSLocalTTSRequest) ([]byte, error) {
	sampleRate := req.SampleRate
	if sampleRate <= 0 {
		sampleRate = defaultMOSSSampleRate
	}
	var allPCM []int16
	_, err := c.SynthesizeStream(ctx, req, func(pcm24k []int16) error {
		allPCM = append(allPCM, pcm24k...)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return EncodeMonoWAV(allPCM, sampleRate), nil
}
