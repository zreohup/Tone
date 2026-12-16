package speech

import (
	"bytes"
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

func synthSinePCM(sampleRate int, freqHz float64, amp float64, durationMS int) []int16 {
	n := sampleRate * durationMS / 1000
	out := make([]int16, n)
	for i := 0; i < n; i++ {
		v := amp * math.Sin(2*math.Pi*freqHz*float64(i)/float64(sampleRate))
		out[i] = int16(v)
	}
	return out
}

func TestVoxCPMBuiltinVoices(t *testing.T) {
	voices := VoxCPMBuiltinVoices()
	if len(voices) != 3 {
		t.Fatalf("expected 3 builtin voices, got %d", len(voices))
	}
	seen := make(map[string]bool, len(voices))
	for _, v := range voices {
		if seen[v.SpeakerRef] {
			t.Fatalf("duplicate speaker %q", v.SpeakerRef)
		}
		seen[v.SpeakerRef] = true
		if v.EngineKind != EngineLocalVoxCPM {
			t.Errorf("voice %s: got engine_kind %q, want %q", v.SpeakerRef, v.EngineKind, EngineLocalVoxCPM)
		}
		if v.CatalogKey != EngineLocalVoxCPM+":"+v.SpeakerRef {
			t.Errorf("voice %s: unexpected catalog_key %q", v.SpeakerRef, v.CatalogKey)
		}
		if v.Name == "" || v.Gender == "" || v.Lang == "" || v.SampleText == "" || v.TargetModel == "" || len(v.Tags) == 0 {
			t.Errorf("voice %s has incomplete metadata: %+v", v.SpeakerRef, v)
		}
		if v.EngineReady {
			t.Errorf("voice %s should default to EngineReady=false", v.SpeakerRef)
		}
	}
}

func TestVoxCPMFormatPrompt(t *testing.T) {
	cases := []struct {
		prompt string
		text   string
		want   string
	}{
		{
			prompt: "温暖自然女声，语速适中",
			text:   "您好，请问有什么可以帮您？",
			want:   "(温暖自然女声，语速适中)您好，请问有什么可以帮您？",
		},
		{
			prompt: "(沉稳)男声（带微笑）\n语速略慢",
			text:   "  您的申请已受理。  ",
			want:   "(沉稳男声带微笑 语速略慢)您的申请已受理。",
		},
		{
			prompt: "((（）))  ",
			text:   "纯文本合成",
			want:   "纯文本合成",
		},
		{
			prompt: "",
			text:   "直接播报",
			want:   "直接播报",
		},
	}
	for _, tc := range cases {
		got := FormatVoxCPMPrompt(tc.prompt, tc.text)
		if got != tc.want {
			t.Errorf("FormatVoxCPMPrompt(%q, %q) = %q, want %q", tc.prompt, tc.text, got, tc.want)
		}
	}
}

func TestVoxCPMListVoicesMerge(t *testing.T) {
	var authHeader string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/voices" || r.Method != http.MethodGet {
			http.NotFound(w, r)
			return
		}
		authHeader = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"voices":[{"speaker_ref":"voxcpm_warm_female","name":"晴岚"},{"speaker_ref":"studio_lin","name":"林岚 · 定制女声","gender":"female","lang":"zh-CN","tags":["定制","女声"]}]}`))
	}))
	defer srv.Close()

	client := NewVoxCPMClient(srv.URL, "vc-secret-token", srv.Client())
	voices, err := client.ListVoices(context.Background())
	if err != nil {
		t.Fatalf("ListVoices failed: %v", err)
	}
	if authHeader != "Bearer vc-secret-token" {
		t.Fatalf("expected bearer auth header, got %q", authHeader)
	}
	if len(voices) != 4 {
		t.Fatalf("expected 4 merged voices (3 builtin + 1 custom), got %d", len(voices))
	}
	foundCustom := false
	for _, v := range voices {
		if !v.EngineReady {
			t.Errorf("voice %s should have EngineReady=true", v.SpeakerRef)
		}
		if v.SpeakerRef == "studio_lin" {
			foundCustom = true
			if v.CatalogKey != "local_voxcpm:studio_lin" || v.Gender != "female" {
				t.Errorf("unexpected custom voice metadata: %+v", v)
			}
		}
	}
	if !foundCustom {
		t.Fatalf("merged voices missing studio_lin")
	}

	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer errSrv.Close()

	offline := NewVoxCPMClient(errSrv.URL, "", errSrv.Client())
	fallback, err := offline.ListVoices(context.Background())
	if err == nil {
		t.Fatalf("expected error on 503 response")
	}
	if len(fallback) != 3 || fallback[0].EngineReady {
		t.Fatalf("expected 3 offline builtin voices, got len=%d ready=%v", len(fallback), fallback[0].EngineReady)
	}
}

func TestVoxCPMDesignVoiceHighStepsAndResample48kTo24k(t *testing.T) {
	pcm48kA := synthSinePCM(48000, 440, 12000, 200) // 9600 samples @ 48kHz -> 4800 @ 24kHz
	wav48kA := EncodeMonoWAV(pcm48kA, 48000)
	pcm48kB := synthSinePCM(48000, 660, 10000, 300) // 14400 samples @ 48kHz -> 7200 @ 24kHz
	raw48kB := pcm16ToBytes(pcm48kB)

	var gotSteps float64
	var gotCFG float64
	var gotInput string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/voice-design" || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		gotSteps, _ = body["inference_timesteps"].(float64)
		gotCFG, _ = body["cfg_value"].(float64)
		gotInput, _ = body["input"].(string)

		resp := map[string]any{
			"candidates": []map[string]any{
				{
					"index":       0,
					"wav_b64":     base64.StdEncoding.EncodeToString(wav48kA),
					"sample_rate": 48000,
					"speaker_ref": "vc_cand_0",
				},
				{
					"index":       1,
					"pcm_b64":     base64.StdEncoding.EncodeToString(raw48kB),
					"sample_rate": 48000,
					"speaker_ref": "vc_cand_1",
				},
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	client := NewVoxCPMClient(srv.URL, "", srv.Client())
	cands, err := client.DesignVoice(context.Background(), "温和(知性)女声", "您好，欢迎致电。", 2)
	if err != nil {
		t.Fatalf("DesignVoice failed: %v", err)
	}
	if int(gotSteps) != VoxCPMStepsDesign {
		t.Errorf("expected design steps %d, got %v", VoxCPMStepsDesign, gotSteps)
	}
	if math.Abs(gotCFG-VoxCPMDefaultCFG) > 1e-6 {
		t.Errorf("expected cfg_value %v, got %v", VoxCPMDefaultCFG, gotCFG)
	}
	if gotInput != "(温和知性女声)您好，欢迎致电。" {
		t.Errorf("unexpected parenthetical input %q", gotInput)
	}
	if len(cands) != 2 {
		t.Fatalf("expected 2 candidates, got %d", len(cands))
	}

	wantSamples := []int{4800, 7200}
	for i, cand := range cands {
		if cand.SampleRate != 24000 {
			t.Errorf("candidate %d: expected 24000Hz, got %d", i, cand.SampleRate)
		}
		decoded, sr, dErr := DecodeMonoWAV(cand.WAV24k)
		if dErr != nil {
			t.Fatalf("candidate %d: DecodeMonoWAV failed: %v", i, dErr)
		}
		if sr != 24000 {
			t.Errorf("candidate %d: decoded wav sr=%d, want 24000", i, sr)
		}
		if len(decoded) != wantSamples[i] {
			t.Errorf("candidate %d: 48k->24k exact 1:2 sample count got %d, want %d", i, len(decoded), wantSamples[i])
		}
	}
}

func TestVoxCPMDesignVoiceSpeechFallback(t *testing.T) {
	pcm48k := synthSinePCM(48000, 500, 11000, 100) // 4800 @ 48kHz -> 2400 @ 24kHz
	wav48k := EncodeMonoWAV(pcm48k, 48000)

	var speechCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/voice-design":
			http.NotFound(w, r)
		case "/v1/audio/speech":
			speechCalls.Add(1)
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if int(body["inference_timesteps"].(float64)) != VoxCPMStepsDesign {
				http.Error(w, "wrong steps", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "audio/wav")
			_, _ = w.Write(wav48k)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := NewVoxCPMClient(srv.URL, "", srv.Client())
	cands, err := client.DesignVoice(context.Background(), "清澈播报女声", "测试试听。", 2)
	if err != nil {
		t.Fatalf("DesignVoice fallback failed: %v", err)
	}
	if speechCalls.Load() != 2 {
		t.Fatalf("expected 2 fallback calls, got %d", speechCalls.Load())
	}
	if len(cands) != 2 {
		t.Fatalf("expected 2 candidates, got %d", len(cands))
	}
	decoded, sr, err := DecodeMonoWAV(cands[0].WAV24k)
	if err != nil || sr != 24000 || len(decoded) != 2400 {
		t.Fatalf("unexpected fallback candidate: sr=%d samples=%d err=%v", sr, len(decoded), err)
	}
}

func TestVoxCPMSynthesizeStreamLowStepsAndControllableClone(t *testing.T) {
	// 120ms @ 48kHz = 5760 samples -> exact 1:2 = 2880 samples @ 24kHz
	pcm48k := synthSinePCM(48000, 440, 12000, 120)
	wav48k := EncodeMonoWAV(pcm48k, 48000)
	refWAV := EncodeMonoWAV(synthSinePCM(24000, 300, 8000, 100), 24000)

	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/speech" || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "audio/wav")
		_, _ = w.Write(wav48k)
	}))
	defer srv.Close()

	client := NewVoxCPMClient(srv.URL, "token-123", srv.Client())
	var collected []int16
	ttfa, err := client.SynthesizeStream(context.Background(), VoxCPMRequest{
		Text:        "请问还有其他需要协助吗？",
		VoicePrompt: "语速稍慢（更温和）",
		RefAudioWAV: refWAV,
		RefText:     "您好，这里是服务专线。",
	}, func(chunk []int16) error {
		collected = append(collected, chunk...)
		return nil
	})
	if err != nil {
		t.Fatalf("SynthesizeStream failed: %v", err)
	}
	if ttfa <= 0 {
		t.Errorf("expected positive TTFA, got %v", ttfa)
	}
	if int(gotBody["inference_timesteps"].(float64)) != VoxCPMStepsCall {
		t.Errorf("expected call steps %d, got %v", VoxCPMStepsCall, gotBody["inference_timesteps"])
	}
	if streamFlag, ok := gotBody["stream"].(bool); !ok || !streamFlag {
		t.Errorf("expected stream=true, got %v", gotBody["stream"])
	}
	if gotBody["input"] != "(语速稍慢更温和)请问还有其他需要协助吗？" {
		t.Errorf("unexpected controllable clone input %q", gotBody["input"])
	}
	if gotBody["ref_text"] != "您好，这里是服务专线。" {
		t.Errorf("unexpected ref_text %q", gotBody["ref_text"])
	}
	wantRefB64 := base64.StdEncoding.EncodeToString(refWAV)
	if gotBody["ref_audio_b64"] != wantRefB64 {
		t.Errorf("ref_audio_b64 mismatch")
	}
	if len(collected) != 2880 {
		t.Fatalf("expected exact 1:2 resampled 2880 samples @ 24kHz, got %d", len(collected))
	}
}

func TestVoxCPMSynthesizeWAVRawPCM48k(t *testing.T) {
	// Raw 48kHz PCM (no WAV header): 100ms = 4800 samples -> 2400 samples @ 24kHz
	pcm48k := synthSinePCM(48000, 440, 10000, 100)
	raw48k := pcm16ToBytes(pcm48k)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(raw48k)
	}))
	defer srv.Close()

	client := NewVoxCPMClient(srv.URL, "", srv.Client())
	wav24k, err := client.SynthesizeWAV(context.Background(), VoxCPMRequest{
		Text:       "原始流式测试",
		SpeakerRef: "voxcpm_warm_female",
	})
	if err != nil {
		t.Fatalf("SynthesizeWAV failed: %v", err)
	}
	if !bytes.HasPrefix(wav24k, []byte("RIFF")) {
		t.Fatalf("expected RIFF WAV output")
	}
	pcm24k, sr, err := DecodeMonoWAV(wav24k)
	if err != nil {
		t.Fatalf("DecodeMonoWAV failed: %v", err)
	}
	if sr != 24000 {
		t.Fatalf("expected 24000Hz, got %d", sr)
	}
	if len(pcm24k) != 2400 {
		t.Fatalf("expected 2400 samples @ 24kHz, got %d", len(pcm24k))
	}

	if _, err := client.SynthesizeWAV(context.Background(), VoxCPMRequest{Text: "   "}); !errors.Is(err, ErrEmptyVoiceText) {
		t.Fatalf("expected ErrEmptyVoiceText, got %v", err)
	}
}
