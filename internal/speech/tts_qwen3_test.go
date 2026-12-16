package speech

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func synthSinePCM24k(freqHz float64, amp float64, durationMS int) []int16 {
	n := 24000 * durationMS / 1000
	out := make([]int16, n)
	for i := 0; i < n; i++ {
		v := amp * math.Sin(2*math.Pi*freqHz*float64(i)/24000.0)
		out[i] = int16(v)
	}
	return out
}

func pcm16ToBytes(pcm []int16) []byte {
	b := make([]byte, len(pcm)*2)
	for i, s := range pcm {
		binary.LittleEndian.PutUint16(b[i*2:i*2+2], uint16(s))
	}
	return b
}

func TestQwen3BuiltinVoices(t *testing.T) {
	voices := Qwen3BuiltinVoices()
	if len(voices) != 9 {
		t.Fatalf("expected 9 builtin voices, got %d", len(voices))
	}

	wantSpeakers := map[string]string{
		"Serena":   "zh-CN",
		"Vivian":   "zh-CN",
		"Uncle_Fu": "zh-CN",
		"Dylan":    "zh-CN",
		"Eric":     "zh-CN",
		"Ryan":     "en-US",
		"Aiden":    "en-US",
		"Ono_Anna": "ja-JP",
		"Sohee":    "ko-KR",
	}

	seen := make(map[string]bool, len(voices))
	for _, v := range voices {
		wantLang, ok := wantSpeakers[v.SpeakerRef]
		if !ok {
			t.Fatalf("unexpected builtin speaker %q", v.SpeakerRef)
		}
		if seen[v.SpeakerRef] {
			t.Fatalf("duplicate builtin speaker %q", v.SpeakerRef)
		}
		seen[v.SpeakerRef] = true
		if v.Lang != wantLang {
			t.Errorf("speaker %s: got lang %q, want %q", v.SpeakerRef, v.Lang, wantLang)
		}
		if v.EngineKind != EngineLocalQwen3 {
			t.Errorf("speaker %s: got engine_kind %q, want %q", v.SpeakerRef, v.EngineKind, EngineLocalQwen3)
		}
		if v.CatalogKey != EngineLocalQwen3+":"+v.SpeakerRef {
			t.Errorf("speaker %s: got catalog_key %q", v.SpeakerRef, v.CatalogKey)
		}
		if v.Name == "" || v.Gender == "" || v.SampleText == "" || v.TargetModel == "" || len(v.Tags) == 0 {
			t.Errorf("speaker %s has incomplete metadata: %+v", v.SpeakerRef, v)
		}
		if v.EngineReady {
			t.Errorf("speaker %s should default to EngineReady=false", v.SpeakerRef)
		}
	}

	raw, err := json.Marshal(voices[0])
	if err != nil {
		t.Fatalf("marshal VoiceCatalogItem: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal VoiceCatalogItem map: %v", err)
	}
	for _, key := range []string{"catalog_key", "engine_kind", "speaker_ref", "name", "gender", "lang", "tags", "sample_text", "target_model", "engine_ready"} {
		if _, ok := m[key]; !ok {
			t.Errorf("missing expected json key %q in %s", key, string(raw))
		}
	}
}

func TestQwen3ListVoicesMerge(t *testing.T) {
	var authHeader string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/voices" || r.Method != http.MethodGet {
			http.NotFound(w, r)
			return
		}
		authHeader = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"voices":[{"speaker_ref":"Serena","name":"Serena"},{"speaker_ref":"Studio_Chen","name":"陈老师 · 定制男声","gender":"male","lang":"zh-CN","tags":["定制","男声"]}]}`))
	}))
	defer srv.Close()

	client := NewQwen3TTSClient(srv.URL, "q3-secret-token", srv.Client())
	voices, err := client.ListVoices(context.Background())
	if err != nil {
		t.Fatalf("ListVoices failed: %v", err)
	}
	if authHeader != "Bearer q3-secret-token" {
		t.Fatalf("expected bearer auth header, got %q", authHeader)
	}
	if len(voices) != 10 {
		t.Fatalf("expected 10 merged voices (9 builtin + 1 custom), got %d", len(voices))
	}
	foundCustom := false
	for _, v := range voices {
		if !v.EngineReady {
			t.Errorf("voice %s should have EngineReady=true", v.SpeakerRef)
		}
		if v.SpeakerRef == "Studio_Chen" {
			foundCustom = true
			if v.CatalogKey != "local_qwen3:Studio_Chen" || v.Gender != "male" {
				t.Errorf("unexpected custom voice metadata: %+v", v)
			}
		}
	}
	if !foundCustom {
		t.Fatalf("merged voices missing Studio_Chen")
	}

	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer errSrv.Close()

	offlineClient := NewQwen3TTSClient(errSrv.URL, "", errSrv.Client())
	fallbackVoices, err := offlineClient.ListVoices(context.Background())
	if err == nil {
		t.Fatalf("expected error on 503 response")
	}
	if len(fallbackVoices) != 9 {
		t.Fatalf("expected 9 builtin voices even on error, got %d", len(fallbackVoices))
	}
	if fallbackVoices[0].EngineReady {
		t.Fatalf("expected EngineReady=false on error")
	}
}

func TestQwen3DesignVoiceCandidates(t *testing.T) {
	pcmA := synthSinePCM24k(440, 12000, 300)
	wavA := EncodeMonoWAV(pcmA, 24000)
	pcmB := synthSinePCM24k(520, 10000, 400)
	rawPCMB := pcm16ToBytes(pcmB)
	pcmC := synthSinePCM24k(660, 14000, 250)
	wavC := EncodeMonoWAV(pcmC, 24000)

	var gotN int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/voice-design" || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		var reqBody map[string]any
		if err := json.NewDecoder(r.Body).Decode(&reqBody); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if nVal, ok := reqBody["candidates"].(float64); ok {
			gotN = int(nVal)
		}
		resp := map[string]any{
			"candidates": []map[string]any{
				{
					"index":       0,
					"wav_b64":     base64.StdEncoding.EncodeToString(wavA),
					"sample_rate": 24000,
					"speaker_ref": "vd_cand_0",
				},
				{
					"index":       1,
					"pcm_b64":     base64.StdEncoding.EncodeToString(rawPCMB),
					"sample_rate": 24000,
					"speaker_ref": "vd_cand_1",
				},
				{
					"index":       2,
					"b64_json":    base64.StdEncoding.EncodeToString(wavC),
					"sample_rate": 24000,
					"speaker_ref": "vd_cand_2",
				},
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	client := NewQwen3TTSClient(srv.URL, "", srv.Client())
	cands, err := client.DesignVoice(context.Background(), "温和知性的青年女声，语速适中", "您好，请问有什么可以帮您？", "zh-CN", 5)
	if err != nil {
		t.Fatalf("DesignVoice failed: %v", err)
	}
	if gotN != 3 {
		t.Fatalf("expected candidates clamped to 3, server received %d", gotN)
	}
	if len(cands) != 3 {
		t.Fatalf("expected 3 candidates, got %d", len(cands))
	}

	wantDur := []int{300, 400, 250}
	for i, c := range cands {
		if c.Index != i {
			t.Errorf("cand[%d]: got index %d", i, c.Index)
		}
		if c.SampleRate != 24000 {
			t.Errorf("cand[%d]: got sample_rate %d", i, c.SampleRate)
		}
		if c.DurationMS != wantDur[i] {
			t.Errorf("cand[%d]: got duration_ms %d, want %d", i, c.DurationMS, wantDur[i])
		}
		if c.SNRdB < 15.0 {
			t.Errorf("cand[%d]: expected SNR >= 15 dB, got %.2f", i, c.SNRdB)
		}
		decoded, sr, dErr := DecodeMonoWAV(c.WAV24k)
		if dErr != nil {
			t.Errorf("cand[%d]: WAV24k invalid: %v", i, dErr)
		}
		if sr != 24000 || len(decoded) == 0 {
			t.Errorf("cand[%d]: decoded sr=%d samples=%d", i, sr, len(decoded))
		}
	}
}

func TestQwen3DesignVoiceOpenAIFallback(t *testing.T) {
	var speechCalls atomic.Int32
	seenSeeds := make(map[int]bool)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/voice-design":
			http.NotFound(w, r)
		case "/v1/audio/speech":
			callIdx := int(speechCalls.Add(1))
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if body["instruct"] == "" || body["input"] == "" {
				http.Error(w, "missing instruct or input", http.StatusBadRequest)
				return
			}
			if seedF, ok := body["seed"].(float64); ok {
				seenSeeds[int(seedF)] = true
			}
			pcm := synthSinePCM24k(400+float64(callIdx)*50, 11000, 200)
			w.Header().Set("Content-Type", "audio/wav")
			_, _ = w.Write(EncodeMonoWAV(pcm, 24000))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := NewQwen3TTSClient(srv.URL, "", srv.Client())
	cands, err := client.DesignVoice(context.Background(), "沉稳大气的中年男声", "欢迎致电客服中心。", "zh-CN", 3)
	if err != nil {
		t.Fatalf("DesignVoice fallback failed: %v", err)
	}
	if speechCalls.Load() != 3 {
		t.Fatalf("expected 3 fallback speech calls, got %d", speechCalls.Load())
	}
	if len(seenSeeds) != 3 {
		t.Fatalf("expected 3 distinct seeds, got %d", len(seenSeeds))
	}
	if len(cands) != 3 {
		t.Fatalf("expected 3 candidates, got %d", len(cands))
	}
	for i, c := range cands {
		if c.DurationMS != 200 || c.SampleRate != 24000 || c.SNRdB < 15.0 {
			t.Errorf("fallback cand[%d] unexpected metrics: %+v", i, c)
		}
	}
}

func TestQwen3SynthesizeStreamPresetAndClone(t *testing.T) {
	wantPCM := synthSinePCM24k(480, 9000, 50) // 1200 samples (2.5 x 480-sample frames)
	wantRaw := pcm16ToBytes(wantPCM)
	wantWAV := EncodeMonoWAV(wantPCM, 24000)

	var lastPresetVoice, lastPresetInst string
	var lastClonePromptID, lastCloneRefB64, lastCloneRefText string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		switch r.URL.Path {
		case "/v1/audio/speech":
			lastPresetVoice, _ = body["voice"].(string)
			lastPresetInst, _ = body["instructions"].(string)
			if lastPresetInst == "return-wav" {
				w.Header().Set("Content-Type", "audio/wav")
				_, _ = w.Write(wantWAV)
				return
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(wantRaw)
		case "/v1/audio/speech/clone":
			lastClonePromptID, _ = body["clone_prompt_id"].(string)
			lastCloneRefB64, _ = body["ref_audio_b64"].(string)
			lastCloneRefText, _ = body["ref_text"].(string)
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(wantRaw)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := NewQwen3TTSClient(srv.URL, "token-1", srv.Client())

	// 1. Preset streaming raw PCM
	var gotPCM []int16
	ttfa, err := client.SynthesizeStream(context.Background(), Qwen3TTSRequest{
		Mode:         "preset",
		Text:         "您好，请稍候。",
		SpeakerRef:   "Vivian",
		Instructions: "语气温柔",
	}, func(pcm24k []int16) error {
		gotPCM = append(gotPCM, pcm24k...)
		return nil
	})
	if err != nil {
		t.Fatalf("preset raw PCM SynthesizeStream failed: %v", err)
	}
	if ttfa <= 0 {
		t.Fatalf("expected positive first-audio duration, got %v", ttfa)
	}
	if lastPresetVoice != "Vivian" || lastPresetInst != "语气温柔" {
		t.Fatalf("unexpected preset payload voice=%q instructions=%q", lastPresetVoice, lastPresetInst)
	}
	if len(gotPCM) != len(wantPCM) {
		t.Fatalf("got %d samples, want %d", len(gotPCM), len(wantPCM))
	}
	for i := range wantPCM {
		if gotPCM[i] != wantPCM[i] {
			t.Fatalf("sample[%d] mismatch: got %d want %d", i, gotPCM[i], wantPCM[i])
		}
	}

	// 2. Preset streaming WAV header stripping via SynthesizeWAV
	wavOut, err := client.SynthesizeWAV(context.Background(), Qwen3TTSRequest{
		Mode:         "preset",
		Text:         "您好，这是WAV流。",
		SpeakerRef:   "Serena",
		Instructions: "return-wav",
	})
	if err != nil {
		t.Fatalf("SynthesizeWAV failed: %v", err)
	}
	decodedWAV, sr, err := DecodeMonoWAV(wavOut)
	if err != nil {
		t.Fatalf("DecodeMonoWAV on SynthesizeWAV output failed: %v", err)
	}
	if sr != 24000 || len(decodedWAV) != len(wantPCM) {
		t.Fatalf("decodedWAV sr=%d len=%d, want 24000 / %d", sr, len(decodedWAV), len(wantPCM))
	}

	// 3. Clone / designed mode with ref WAV + ref text
	refWAV := EncodeMonoWAV(synthSinePCM24k(300, 5000, 20), 24000)
	var clonePCM []int16
	_, err = client.SynthesizeStream(context.Background(), Qwen3TTSRequest{
		Mode:          "clone",
		Text:          "克隆音色测试文本。",
		ClonePromptID: "cp_001",
		RefAudioWAV:   refWAV,
		RefText:       "参考文本。",
	}, func(pcm24k []int16) error {
		clonePCM = append(clonePCM, pcm24k...)
		return nil
	})
	if err != nil {
		t.Fatalf("clone SynthesizeStream failed: %v", err)
	}
	if lastClonePromptID != "cp_001" || lastCloneRefText != "参考文本。" || lastCloneRefB64 != base64.StdEncoding.EncodeToString(refWAV) {
		t.Fatalf("unexpected clone payload: promptID=%q refText=%q refB64Len=%d", lastClonePromptID, lastCloneRefText, len(lastCloneRefB64))
	}
	if len(clonePCM) != len(wantPCM) {
		t.Fatalf("clone got %d samples, want %d", len(clonePCM), len(wantPCM))
	}
}

func TestMonoWAVAndSNR(t *testing.T) {
	orig := synthSinePCM24k(440, 12000, 100)
	wav := EncodeMonoWAV(orig, 24000)
	decoded, sr, err := DecodeMonoWAV(wav)
	if err != nil {
		t.Fatalf("DecodeMonoWAV failed: %v", err)
	}
	if sr != 24000 {
		t.Fatalf("expected 24000Hz, got %d", sr)
	}
	if len(decoded) != len(orig) {
		t.Fatalf("decoded len=%d, want %d", len(decoded), len(orig))
	}
	for i := range orig {
		if decoded[i] != orig[i] {
			t.Fatalf("sample %d mismatch: got %d want %d", i, decoded[i], orig[i])
		}
	}

	// Insert an extra LIST chunk before data to verify chunk-walking decoder
	var withList bytes.Buffer
	withList.Write(wav[:36])
	withList.WriteString("LIST")
	var listLen [4]byte
	binary.LittleEndian.PutUint32(listLen[:], 4)
	withList.Write(listLen[:])
	withList.WriteString("INFO")
	withList.Write(wav[36:])
	withListBytes := withList.Bytes()
	binary.LittleEndian.PutUint32(withListBytes[4:8], uint32(len(withListBytes)-8))

	decoded2, sr2, err := DecodeMonoWAV(withListBytes)
	if err != nil {
		t.Fatalf("DecodeMonoWAV with LIST chunk failed: %v", err)
	}
	if sr2 != 24000 || len(decoded2) != len(orig) {
		t.Fatalf("LIST wav decoded sr=%d len=%d", sr2, len(decoded2))
	}

	if _, _, err := DecodeMonoWAV([]byte("not a wav")); !errors.Is(err, ErrInvalidWAV) {
		t.Fatalf("expected ErrInvalidWAV, got %v", err)
	}

	if snr := ComputePCM16SNRdB(make([]int16, 2400)); snr != 0 {
		t.Fatalf("expected 0 dB for silence, got %.2f", snr)
	}
	if snr := ComputePCM16SNRdB(orig); snr < 30.0 {
		t.Fatalf("expected >30 dB for clean sine wave, got %.2f", snr)
	}

	// Signal with quiet pause frames + loud speech frames
	mixed := make([]int16, 4800) // 200ms @ 24kHz
	for i := 0; i < 1200; i++ {
		if i%2 == 0 {
			mixed[i] = 40
		} else {
			mixed[i] = -40
		}
	}
	tone := synthSinePCM24k(500, 10000, 150)
	copy(mixed[1200:], tone)
	mixedSNR := ComputePCM16SNRdB(mixed)
	if mixedSNR < 20.0 || mixedSNR > 60.0 {
		t.Fatalf("expected realistic SNR in [20, 60] dB for mixed signal, got %.2f", mixedSNR)
	}
}
