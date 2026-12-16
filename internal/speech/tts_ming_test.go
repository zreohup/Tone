package speech

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
)

func makeMingSinePCM16(sampleRate int, samples int, freqHz float64) []int16 {
	out := make([]int16, samples)
	for i := 0; i < samples; i++ {
		v := math.Sin(2.0 * math.Pi * freqHz * float64(i) / float64(sampleRate))
		out[i] = int16(v * 14000.0)
	}
	return out
}

func TestMingValidateModeConflict(t *testing.T) {
	conflictCases := []struct {
		name string
		req  MingRequest
	}{
		{
			name: "freeform_with_voice_prompt",
			req: MingRequest{
				Text:        "你好呀<laugh>",
				MingMode:    "freeform",
				VoicePrompt: "温和知性女声",
			},
		},
		{
			name: "freeform_with_preset_speaker",
			req: MingRequest{
				Text:       "你好呀<breath>",
				MingMode:   "freeform",
				SpeakerRef: "lingguang",
			},
		},
		{
			name: "freeform_with_emotion",
			req: MingRequest{
				Text:     "真的吗<sigh>",
				MingMode: "freeform",
				Emotion:  "happy",
			},
		},
		{
			name: "freeform_with_dialect",
			req: MingRequest{
				Text:     "欢迎光临",
				MingMode: "FREEFORM",
				Dialect:  "sichuan",
			},
		},
		{
			name: "freeform_with_all_conflicting_fields",
			req: MingRequest{
				Text:        "综合冲突测试",
				MingMode:    "FreeForm",
				SpeakerRef:  "ming_chuan",
				VoicePrompt: "清亮播音腔",
				Emotion:     "calm",
				Dialect:     "cantonese",
			},
		},
	}

	for _, tc := range conflictCases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateMingRequest(tc.req)
			if !errors.Is(err, ErrMingModeConflict) {
				t.Fatalf("expected ErrMingModeConflict, got %v", err)
			}
		})
	}

	validCases := []struct {
		name string
		req  MingRequest
	}{
		{
			name: "freeform_paralinguistic_only",
			req: MingRequest{
				Text:     "哈喽<breath>这个方案非常不错<laugh>我们马上安排<sigh>",
				MingMode: "freeform",
			},
		},
		{
			name: "freeform_with_ref_audio_zero_shot",
			req: MingRequest{
				Text:        "你好<laugh>",
				MingMode:    "freeform",
				RefAudioWAV: EncodeMonoWAV(makeMingSinePCM16(24000, 480, 440), 24000),
				RefText:     "参考文本",
			},
		},
		{
			name: "normal_preset_with_emotion_and_dialect",
			req: MingRequest{
				Text:       "您好，请问有什么可以帮您？",
				SpeakerRef: "lingguang",
				Emotion:    "warm",
				Dialect:    "mandarin",
			},
		},
	}

	for _, tc := range validCases {
		t.Run(tc.name, func(t *testing.T) {
			if err := ValidateMingRequest(tc.req); err != nil {
				t.Fatalf("expected nil error, got %v", err)
			}
		})
	}
}

func TestMingBuiltinVoicesAndList(t *testing.T) {
	builtins := MingBuiltinVoices()
	wantRefs := map[string]bool{
		"lingguang":  false,
		"ming_chuan": false,
		"ming_yue":   false,
		"ming_en":    false,
	}
	for _, v := range builtins {
		if v.EngineKind != EngineLocalMing {
			t.Fatalf("unexpected engine kind: %s", v.EngineKind)
		}
		if _, ok := wantRefs[v.SpeakerRef]; ok {
			wantRefs[v.SpeakerRef] = true
		}
	}
	for ref, seen := range wantRefs {
		if !seen {
			t.Fatalf("missing builtin speaker_ref %q", ref)
		}
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/voices" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer ming-secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"voices":[{"speaker_ref":"lingguang","name":"Lingguang"},{"speaker_ref":"ming_custom","name":"定制客服女声","lang":"zh-CN","gender":"female"}]}`))
	}))
	defer srv.Close()

	client := NewMingClient(srv.URL, "ming-secret", srv.Client())
	voices, err := client.ListVoices(context.Background())
	if err != nil {
		t.Fatalf("ListVoices failed: %v", err)
	}
	if len(voices) != len(builtins)+1 {
		t.Fatalf("expected %d voices, got %d", len(builtins)+1, len(voices))
	}
	foundCustom := false
	for _, v := range voices {
		if !v.EngineReady {
			t.Fatalf("expected EngineReady=true for %s", v.SpeakerRef)
		}
		if v.SpeakerRef == "ming_custom" {
			foundCustom = true
		}
	}
	if !foundCustom {
		t.Fatal("expected merged remote voice ming_custom")
	}
}

func TestMingDesignVoiceAnd44k1To24kResample(t *testing.T) {
	// 44100 samples @ 44.1kHz (1.0s) -> exact 24000 samples @ 24kHz (80:147 ratio).
	wav44k := EncodeMonoWAV(makeMingSinePCM16(44100, 44100, 440), 44100)
	b64WAV := base64.StdEncoding.EncodeToString(wav44k)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/voice-design" {
			http.NotFound(w, r)
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if body["voice_prompt"] != "清亮亲切的年轻女声" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		resp := map[string]any{
			"candidates": []map[string]any{
				{"index": 0, "wav_b64": b64WAV, "sample_rate": 44100, "speaker_ref": "ming_d0"},
				{"index": 1, "wav_b64": b64WAV, "sample_rate": 44100, "speaker_ref": "ming_d1"},
			},
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	client := NewMingClient(srv.URL, "", srv.Client())
	cands, err := client.DesignVoice(context.Background(), "清亮亲切的年轻女声", "您好，欢迎致电。", 2)
	if err != nil {
		t.Fatalf("DesignVoice failed: %v", err)
	}
	if len(cands) != 2 {
		t.Fatalf("expected 2 candidates, got %d", len(cands))
	}
	for i, c := range cands {
		if c.SampleRate != 24000 {
			t.Fatalf("candidate %d expected 24000Hz, got %d", i, c.SampleRate)
		}
		pcm, sr, err := DecodeMonoWAV(c.WAV24k)
		if err != nil {
			t.Fatalf("candidate %d invalid WAV24k: %v", i, err)
		}
		if sr != 24000 {
			t.Fatalf("candidate %d decoded sr=%d, want 24000", i, sr)
		}
		// Exact 80:147 ratio: 44100 * 80 / 147 = 24000 samples.
		if len(pcm) != 24000 {
			t.Fatalf("candidate %d expected exact 24000 samples (80:147 of 44100), got %d", i, len(pcm))
		}
	}
}

func TestMingDesignVoiceSpeechFallback(t *testing.T) {
	wav44k := EncodeMonoWAV(makeMingSinePCM16(44100, 14700, 500), 44100) // 14700 * 80 / 147 = 8000 samples
	speechCalls := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/voice-design":
			http.NotFound(w, r)
		case "/v1/audio/speech":
			speechCalls++
			w.Header().Set("Content-Type", "audio/wav")
			_, _ = w.Write(wav44k)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := NewMingClient(srv.URL, "", srv.Client())
	cands, err := client.DesignVoice(context.Background(), "沉稳男声", "您好，系统已就绪。", 2)
	if err != nil {
		t.Fatalf("DesignVoice fallback failed: %v", err)
	}
	if speechCalls != 2 || len(cands) != 2 {
		t.Fatalf("expected 2 fallback speech calls and 2 candidates, got calls=%d cands=%d", speechCalls, len(cands))
	}
	pcm, sr, err := DecodeMonoWAV(cands[0].WAV24k)
	if err != nil {
		t.Fatalf("DecodeMonoWAV failed: %v", err)
	}
	if sr != 24000 || len(pcm) != 8000 {
		t.Fatalf("expected 24000Hz and exact 8000 samples, got sr=%d len=%d", sr, len(pcm))
	}
}

func TestMingSynthesizeStreamAndFreeformZeroShot(t *testing.T) {
	// 14700 samples @ 44.1kHz -> exact 8000 samples @ 24kHz (80:147).
	wav44k := EncodeMonoWAV(makeMingSinePCM16(44100, 14700, 440), 44100)
	var lastPayload map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/speech" {
			http.NotFound(w, r)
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

	client := NewMingClient(srv.URL, "", srv.Client())

	// 1. Conflict must be rejected before any HTTP call.
	_, err := client.SynthesizeStream(context.Background(), MingRequest{
		Text:       "冲突测试<laugh>",
		MingMode:   "freeform",
		SpeakerRef: "lingguang",
	}, func([]int16) error { return nil })
	if !errors.Is(err, ErrMingModeConflict) {
		t.Fatalf("expected ErrMingModeConflict, got %v", err)
	}
	if lastPayload != nil {
		t.Fatalf("expected zero HTTP calls on conflict, got payload=%v", lastPayload)
	}

	// 2. Valid freeform call with Ling V3 MoE tiny model.
	wavOut, err := client.SynthesizeWAV(context.Background(), MingRequest{
		Text:     "欢迎致电<breath>请问有什么可以帮您<laugh>",
		MingMode: "freeform",
		Model:    mingMoEModel,
		Stream:   true,
	})
	if err != nil {
		t.Fatalf("freeform SynthesizeWAV failed: %v", err)
	}
	if lastPayload["ming_mode"] != "freeform" {
		t.Fatalf("expected ming_mode=freeform, got %v", lastPayload["ming_mode"])
	}
	if lastPayload["model"] != mingMoEModel {
		t.Fatalf("expected model=%s, got %v", mingMoEModel, lastPayload["model"])
	}
	if _, hasVoice := lastPayload["voice"]; hasVoice {
		t.Fatalf("freeform payload must not include voice, got %v", lastPayload["voice"])
	}
	pcm24k, sr, err := DecodeMonoWAV(wavOut)
	if err != nil {
		t.Fatalf("DecodeMonoWAV failed: %v", err)
	}
	if sr != 24000 || len(pcm24k) != 8000 {
		t.Fatalf("expected 24000Hz and exact 8000 samples (80:147 of 14700), got sr=%d len=%d", sr, len(pcm24k))
	}

	// 3. Preset lingguang synthesis.
	lastPayload = nil
	var streamed int
	_, err = client.SynthesizeStream(context.Background(), MingRequest{
		Text:       "您好，这里是灵光语音。",
		SpeakerRef: "lingguang",
		Stream:     true,
	}, func(chunk []int16) error {
		streamed += len(chunk)
		return nil
	})
	if err != nil {
		t.Fatalf("preset SynthesizeStream failed: %v", err)
	}
	if lastPayload["voice"] != "lingguang" {
		t.Fatalf("expected voice=lingguang, got %v", lastPayload["voice"])
	}
	if streamed != 8000 {
		t.Fatalf("expected exact 8000 streamed 24kHz samples, got %d", streamed)
	}

	// 4. Zero-shot ref_audio + ref_text streaming.
	lastPayload = nil
	refWAV := EncodeMonoWAV(makeMingSinePCM16(24000, 2400, 300), 24000)
	streamed = 0
	_, err = client.SynthesizeStream(context.Background(), MingRequest{
		Text:        "零样本流式合成测试",
		RefAudioWAV: refWAV,
		RefText:     "这是参考音频的对应文本",
		Stream:      true,
	}, func(chunk []int16) error {
		streamed += len(chunk)
		return nil
	})
	if err != nil {
		t.Fatalf("zero-shot SynthesizeStream failed: %v", err)
	}
	if lastPayload["ref_audio"] == "" || lastPayload["ref_text"] != "这是参考音频的对应文本" {
		t.Fatalf("expected ref_audio and ref_text in payload, got %v", lastPayload)
	}
	if streamed != 8000 {
		t.Fatalf("expected exact 8000 streamed 24kHz samples, got %d", streamed)
	}
}
