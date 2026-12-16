package speech

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func makeTestOpenAIWAV(sampleRate, durationMS int) []byte {
	n := sampleRate * durationMS / 1000
	pcm := make([]int16, n)
	for i := 0; i < n; i++ {
		val := math.Sin(2 * math.Pi * 440 * float64(i) / float64(sampleRate))
		pcm[i] = int16(val * 12000)
	}
	return EncodeMonoWAV(pcm, sampleRate)
}

func TestOpenAISpeechBuiltinVoices(t *testing.T) {
	voices := OpenAITTSBuiltinVoices()
	if len(voices) != 6 {
		t.Fatalf("expected 6 openai_tts builtin voices, got %d", len(voices))
	}
	want := map[string]bool{
		"alloy":   true,
		"nova":    true,
		"shimmer": true,
		"echo":    true,
		"onyx":    true,
		"fable":   true,
	}
	for _, v := range voices {
		if !want[v.SpeakerRef] {
			t.Errorf("unexpected builtin speaker %q", v.SpeakerRef)
		}
		delete(want, v.SpeakerRef)
		if v.EngineKind != EngineOpenAITTS {
			t.Errorf("expected engine_kind %s, got %q", EngineOpenAITTS, v.EngineKind)
		}
		if v.CatalogKey != EngineOpenAITTS+":"+v.SpeakerRef {
			t.Errorf("unexpected catalog_key %q", v.CatalogKey)
		}
	}
	if len(want) != 0 {
		t.Errorf("missing builtin voices: %v", want)
	}
}

func TestOpenAISpeechListVoices(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/voices" || r.Method != http.MethodGet {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Header.Get("Authorization") != "Bearer sk-oai-test" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"voices": []map[string]any{
				{"id": "alloy", "name": "Alloy Duplicate"},
				{"id": "indextts_zh_01", "name": "IndexTTS 知性女声", "gender": "female", "lang": "zh-CN", "model": "indextts-2.5"},
				{"voice_id": "kokoro_af_heart", "name": "Kokoro Heart", "gender": "female", "lang": "en-US"},
			},
		})
	}))
	defer srv.Close()

	client := NewOpenAISpeechClient(srv.URL, "sk-oai-test", srv.Client())
	items, err := client.ListVoices(context.Background())
	if err != nil {
		t.Fatalf("ListVoices failed: %v", err)
	}
	if len(items) != 8 {
		t.Fatalf("expected 8 merged voices (6 builtin + 2 remote), got %d", len(items))
	}
	if !items[0].EngineReady || items[6].SpeakerRef != "indextts_zh_01" || items[7].SpeakerRef != "kokoro_af_heart" {
		t.Fatalf("unexpected merged list: first=%+v sixth=%+v seventh=%+v", items[0], items[6], items[7])
	}

	emptyClient := NewOpenAISpeechClient("", "", nil)
	if _, err := emptyClient.ListVoices(context.Background()); !errors.Is(err, ErrOpenAITTSEndpoint) {
		t.Fatalf("expected ErrOpenAITTSEndpoint, got %v", err)
	}
}

func TestOpenAISpeechDesignVoice(t *testing.T) {
	wav48k := makeTestOpenAIWAV(48000, 200)
	wav44k := makeTestOpenAIWAV(44100, 200)
	var callNum atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/speech" || r.Method != http.MethodPost {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var req map[string]any
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if req["instructions"] == "" || req["input"] == "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if _, ok := req["emo_alpha"]; !ok {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if _, ok := req["cfm_steps"]; !ok {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		n := callNum.Add(1)
		w.Header().Set("Content-Type", "audio/wav")
		if n%2 == 1 {
			_, _ = w.Write(wav48k)
		} else {
			_, _ = w.Write(wav44k)
		}
	}))
	defer srv.Close()

	client := NewOpenAISpeechClient(srv.URL, "", srv.Client())
	cands, err := client.DesignVoice(context.Background(), "温和沉稳的女声，吐字清晰", "您好，请问有什么可以帮您？", 5)
	if err != nil {
		t.Fatalf("DesignVoice failed: %v", err)
	}
	if len(cands) != 3 {
		t.Fatalf("expected candidates clamped to 3, got %d", len(cands))
	}
	for i, c := range cands {
		if c.Index != i {
			t.Errorf("candidate %d index=%d", i, c.Index)
		}
		if c.SampleRate != 24000 {
			t.Errorf("candidate %d sample_rate=%d, want 24000", i, c.SampleRate)
		}
		pcm, sr, decErr := DecodeMonoWAV(c.WAV24k)
		if decErr != nil || sr != 24000 || len(pcm) == 0 {
			t.Errorf("candidate %d invalid 24kHz WAV: sr=%d samples=%d err=%v", i, sr, len(pcm), decErr)
		}
		if c.DurationMS < 180 || c.DurationMS > 220 {
			t.Errorf("candidate %d duration_ms=%d, want ~200", i, c.DurationMS)
		}
	}
}

func TestOpenAISpeechSynthesizeStreamAndWAV(t *testing.T) {
	wav44k := makeTestOpenAIWAV(44100, 150)
	refWAV := makeTestOpenAIWAV(24000, 100)
	wantRefB64 := base64.StdEncoding.EncodeToString(refWAV)

	var lastPayload map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/speech" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&lastPayload); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "audio/wav")
		_, _ = w.Write(wav44k)
	}))
	defer srv.Close()

	client := NewOpenAISpeechClient(srv.URL, "sk-slot", srv.Client())

	// 1. Test clamping emo_alpha > 1.0 + forwarding cfm_steps, instructions, ref_audio_b64, ref_text, stream.
	var totalSamples int
	ttfa, err := client.SynthesizeStream(context.Background(), OpenAISpeechRequest{
		Text:         "您好，这是标准语音接口测试。",
		Voice:        "nova",
		Model:        "indextts-2.5",
		Instructions: "温和亲切，语速平稳",
		Speed:        1.05,
		EmoAlpha:     1.75,
		CFMSteps:     24,
		RefAudioWAV:  refWAV,
		RefText:      "参考文本示例",
		Stream:       true,
	}, func(chunk []int16) error {
		totalSamples += len(chunk)
		return nil
	})
	if err != nil {
		t.Fatalf("SynthesizeStream failed: %v", err)
	}
	if ttfa <= 0 {
		t.Errorf("expected positive TTFA, got %v", ttfa)
	}
	if totalSamples < 3400 || totalSamples > 3800 {
		t.Errorf("expected ~3600 samples at 24kHz for 150ms, got %d", totalSamples)
	}
	if got, ok := lastPayload["emo_alpha"].(float64); !ok || got != 1.0 {
		t.Errorf("expected emo_alpha clamped to 1.0, got %v", lastPayload["emo_alpha"])
	}
	if got, ok := lastPayload["cfm_steps"].(float64); !ok || int(got) != 24 {
		t.Errorf("expected cfm_steps=24, got %v", lastPayload["cfm_steps"])
	}
	if lastPayload["instructions"] != "温和亲切，语速平稳" {
		t.Errorf("unexpected instructions: %v", lastPayload["instructions"])
	}
	if lastPayload["ref_audio_b64"] != wantRefB64 {
		t.Errorf("ref_audio_b64 mismatch")
	}
	if lastPayload["ref_text"] != "参考文本示例" {
		t.Errorf("unexpected ref_text: %v", lastPayload["ref_text"])
	}
	if lastPayload["stream"] != true {
		t.Errorf("expected stream=true, got %v", lastPayload["stream"])
	}

	// 2. Test clamping negative emo_alpha -> 0.0 and SynthesizeWAV output.
	wavOut, err := client.SynthesizeWAV(context.Background(), OpenAISpeechRequest{
		Text:     "您好，试听合成。",
		Voice:    "shimmer",
		EmoAlpha: -0.5,
	})
	if err != nil {
		t.Fatalf("SynthesizeWAV failed: %v", err)
	}
	if got, ok := lastPayload["emo_alpha"].(float64); !ok || got != 0.0 {
		t.Errorf("expected negative emo_alpha clamped to 0.0, got %v", lastPayload["emo_alpha"])
	}
	pcmOut, srOut, decErr := DecodeMonoWAV(wavOut)
	if decErr != nil || srOut != 24000 || len(pcmOut) == 0 {
		t.Fatalf("expected valid 24kHz WAV from SynthesizeWAV: sr=%d samples=%d err=%v", srOut, len(pcmOut), decErr)
	}
}
