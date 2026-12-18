package speech

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"tone/internal/store"
)

type memVoiceLookup struct {
	mu           sync.RWMutex
	voices       map[string]store.Voice
	order        []string
	fallbackHook func(tenantID, gender string, tags []string) (store.Voice, bool, error)
}

func newMemVoiceLookup(voices ...store.Voice) *memVoiceLookup {
	m := &memVoiceLookup{
		voices: make(map[string]store.Voice, len(voices)),
		order:  make([]string, 0, len(voices)),
	}
	for _, v := range voices {
		m.voices[v.TenantID+"|"+v.ID] = v
		m.order = append(m.order, v.TenantID+"|"+v.ID)
	}
	return m
}

func (m *memVoiceLookup) GetVoice(_ context.Context, tenantID, voiceID string) (store.Voice, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	v, ok := m.voices[tenantID+"|"+voiceID]
	if !ok {
		return store.Voice{}, errors.New("not found")
	}
	return v, nil
}

func (m *memVoiceLookup) FindLocalFallbackVoice(_ context.Context, tenantID, gender string, tags []string) (store.Voice, bool, error) {
	if m.fallbackHook != nil {
		return m.fallbackHook(tenantID, gender, tags)
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	tagSet := make(map[string]struct{}, len(tags))
	for _, t := range tags {
		tagSet[t] = struct{}{}
	}
	bestScore := -1
	var best store.Voice
	found := false
	for _, key := range m.order {
		v := m.voices[key]
		if v.TenantID != tenantID || !v.Enabled || !isLocalVoiceEngine(normalizeVoiceEngine(v.EngineKind)) {
			continue
		}
		if gender != "" && !strings.EqualFold(v.Gender, gender) {
			continue
		}
		score := 0
		for _, t := range v.Tags {
			if _, ok := tagSet[t]; ok {
				score++
			}
		}
		if !found || score > bestScore {
			best = v
			bestScore = score
			found = true
		}
	}
	return best, found, nil
}

func (m *memVoiceLookup) FindFirstEnabledVoice(_ context.Context, tenantID string) (store.Voice, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, key := range m.order {
		v := m.voices[key]
		if v.TenantID == tenantID && v.Enabled {
			return v, true, nil
		}
	}
	return store.Voice{}, false, nil
}

func synthTestWAV24k() []byte {
	pcm := make([]int16, 480)
	for i := range pcm {
		pcm[i] = int16((i % 32) * 200)
	}
	return EncodeMonoWAV(pcm, 24000)
}

func synthRawPCM24kBytes(frames int) []byte {
	samples := frames * 480
	raw := make([]byte, samples*2)
	for i := 0; i < samples; i++ {
		val := int16(((i % 24) - 12) * 300)
		binary.LittleEndian.PutUint16(raw[i*2:i*2+2], uint16(val))
	}
	return raw
}

func TestVoiceResolverPriorityAndExactMatch(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	wav := synthTestWAV24k()
	refPath, sealHash, err := SaveVoiceRefWAV(tmpDir, "t1", "vc_cosy_clone", wav)
	if err != nil {
		t.Fatalf("SaveVoiceRefWAV: %v", err)
	}

	lookup := newMemVoiceLookup(
		store.Voice{
			TenantID:   "t1",
			ID:         "vc_first",
			Enabled:    true,
			SourceKind: "preset",
			EngineKind: EngineLocalQwen3,
			SpeakerRef: "Vivian",
			Gender:     "female",
		},
		store.Voice{
			TenantID:    "t1",
			ID:          "vc_speech_cfg",
			Enabled:     true,
			SourceKind:  "preset",
			EngineKind:  EngineLocalMOSS,
			SpeakerRef:  "moss_steady_m",
			TargetModel: "MOSS-TTS-Realtime",
			Gender:      "male",
		},
		store.Voice{
			TenantID:    "t1",
			ID:          "vc_task",
			Enabled:     true,
			SourceKind:  "designed",
			EngineKind:  EngineLocalCosy,
			SpeakerRef:  "中文女",
			VoicePrompt: "语气温和清晰，语速适中",
			Gender:      "female",
		},
		store.Voice{
			TenantID:    "t1",
			ID:          "vc_route",
			Enabled:     true,
			SourceKind:  "designed",
			EngineKind:  EngineBailianCloud,
			SpeakerRef:  "cosyvoice-v3.5-plus-vd-route01",
			TargetModel: "cosyvoice-v3.5-plus",
			Gender:      "female",
		},
		store.Voice{
			TenantID:      "t1",
			ID:            "vc_cosy_clone",
			Enabled:       true,
			SourceKind:    "cloned",
			EngineKind:    EngineLocalCosy,
			RefWAVPath:    refPath,
			SealHash:      sealHash,
			RefTranscript: "您好，请问有什么可以帮您？",
			Gender:        "female",
		},
		store.Voice{
			TenantID:   "t1",
			ID:         "vc_disabled",
			Enabled:    false,
			SourceKind: "preset",
			EngineKind: EngineLocalQwen3,
			SpeakerRef: "Dylan",
			Gender:     "male",
		},
	)

	resolver := NewVoiceResolver(lookup, NewVoiceRefCache(16, 4<<20))

	// 1. RouteVoiceID wins over TaskVoiceID and SpeechCfgVoiceID.
	got := resolver.ResolveCallVoice(ctx, VoiceResolveInput{
		TenantID:         "t1",
		RouteVoiceID:     "vc_route",
		TaskVoiceID:      "vc_task",
		SpeechCfgVoiceID: "vc_speech_cfg",
	})
	if got.VoiceID != "vc_route" || got.Mode != "cloud" || got.SpeakerRef != "cosyvoice-v3.5-plus-vd-route01" || got.TargetModel != "cosyvoice-v3.5-plus" {
		t.Fatalf("route priority mismatch: %+v", got)
	}

	// 2. Disabled RouteVoiceID falls through to TaskVoiceID (local_cosy instruct).
	got = resolver.ResolveCallVoice(ctx, VoiceResolveInput{
		TenantID:         "t1",
		RouteVoiceID:     "vc_disabled",
		TaskVoiceID:      "vc_task",
		SpeechCfgVoiceID: "vc_speech_cfg",
		TargetEngine:     DriverLocalCascade,
	})
	if got.VoiceID != "vc_task" || got.Mode != "instruct" || got.VoicePrompt != "语气温和清晰，语速适中" {
		t.Fatalf("task priority mismatch: %+v", got)
	}

	// 3. Missing RouteVoiceID & TaskVoiceID falls through to SpeechCfgVoiceID (local_moss preset).
	got = resolver.ResolveCallVoice(ctx, VoiceResolveInput{
		TenantID:         "t1",
		RouteVoiceID:     "vc_missing",
		SpeechCfgVoiceID: "vc_speech_cfg",
		TargetEngine:     EngineLocalMOSS,
	})
	if got.VoiceID != "vc_speech_cfg" || got.Mode != "moss_preset" || got.SpeakerRef != "moss_steady_m" {
		t.Fatalf("speech_cfg priority mismatch: %+v", got)
	}

	// 4. No explicit IDs falls through to FindFirstEnabledVoice (local_qwen3 preset).
	got = resolver.ResolveCallVoice(ctx, VoiceResolveInput{
		TenantID: "t1",
	})
	if got.VoiceID != "vc_first" || got.Mode != "qwen3_preset" || got.SpeakerRef != "Vivian" {
		t.Fatalf("first enabled fallback mismatch: %+v", got)
	}

	// 5. Empty tenant falls back to built-in local default (Serena).
	got = resolver.ResolveCallVoice(ctx, VoiceResolveInput{
		TenantID: "t_empty",
	})
	if got.SpeakerRef != "Serena" || got.EngineKind != EngineLocalQwen3 || got.Mode != "qwen3_preset" {
		t.Fatalf("built-in default mismatch: %+v", got)
	}

	// 6. Local CosyVoice cloned voice populates PromptWAV from VoiceRefCache in zero_shot mode.
	got = resolver.ResolveCallVoice(ctx, VoiceResolveInput{
		TenantID:     "t1",
		RouteVoiceID: "vc_cosy_clone",
		TargetEngine: EngineLocalCosy,
	})
	if got.Mode != "zero_shot" || len(got.PromptWAV) != len(wav) || got.RefTranscript != "您好，请问有什么可以帮您？" {
		t.Fatalf("cosy zero_shot cache population mismatch: mode=%s wavLen=%d transcript=%q", got.Mode, len(got.PromptWAV), got.RefTranscript)
	}
}

func TestVoiceResolverCrossEngineFailoverSelfHealing(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	wav := synthTestWAV24k()
	cloudSpeakerRef := "cosyvoice-v3.5-plus-vd-cloud-secret-01"

	refPath, sealHash, err := SaveVoiceRefWAV(tmpDir, "t1", "vc_cloud_anchor", wav)
	if err != nil {
		t.Fatalf("SaveVoiceRefWAV: %v", err)
	}

	cache := NewVoiceRefCache(16, 4<<20)
	// Warm the cache so failover runs in sub-millisecond memory path (<100ms SLA).
	if _, _, err := cache.GetOrLoad("t1", "vc_cloud_anchor", refPath, sealHash, "备份锚点台词"); err != nil {
		t.Fatalf("warm cache: %v", err)
	}

	lookup := newMemVoiceLookup(
		store.Voice{
			TenantID:      "t1",
			ID:            "vc_cloud_anchor",
			Enabled:       true,
			SourceKind:    "designed",
			EngineKind:    EngineBailianCloud,
			SpeakerRef:    cloudSpeakerRef,
			TargetModel:   "cosyvoice-v3.5-plus",
			RefWAVPath:    refPath,
			SealHash:      sealHash,
			RefTranscript: "备份锚点台词",
			Gender:        "female",
			Tags:          []string{"客服", "温和"},
		},
		store.Voice{
			TenantID:   "t1",
			ID:         "vc_local_fb",
			Enabled:    true,
			SourceKind: "preset",
			EngineKind: EngineLocalQwen3,
			SpeakerRef: "Serena",
			Gender:     "female",
			Tags:       []string{"客服", "温和"},
		},
		store.Voice{
			TenantID:    "t1",
			ID:          "vc_cloud_with_fb",
			Enabled:     true,
			SourceKind:  "preset",
			EngineKind:  EngineDoubaoCloud,
			SpeakerRef:  "zh_female_doubao_cloud_only",
			TargetModel: "seed-tts-2.0",
			FallbackID:  "vc_local_fb",
			Gender:      "female",
			Tags:        []string{"通知"},
		},
		store.Voice{
			TenantID:   "t1",
			ID:         "vc_local_male_tag",
			Enabled:    true,
			SourceKind: "preset",
			EngineKind: EngineLocalMOSS,
			SpeakerRef: "moss_steady_m",
			Gender:     "male",
			Tags:       []string{"政务", "播报"},
		},
		store.Voice{
			TenantID:    "t1",
			ID:          "vc_cloud_tag_match",
			Enabled:     true,
			SourceKind:  "preset",
			EngineKind:  EngineMOSSCloud,
			SpeakerRef:  "moss_cloud_only_male_99",
			TargetModel: "moss-tts-realtime",
			Gender:      "male",
			Tags:        []string{"政务", "播报"},
		},
		store.Voice{
			TenantID:    "t1",
			ID:          "vc_cloud_orphan_male",
			Enabled:     true,
			SourceKind:  "designed",
			EngineKind:  EngineBailianCloud,
			SpeakerRef:  "cosyvoice-v3.5-plus-vd-orphan-male",
			TargetModel: "cosyvoice-v3.5-plus",
			Gender:      "male",
		},
	)

	resolver := NewVoiceResolver(lookup, cache)

	// Case 1: Backup ref_wav_path -> zero_shot preserving same timbre in <100ms, never leaking cloud SpeakerRef.
	start := time.Now()
	got1 := resolver.ResolveCallVoice(ctx, VoiceResolveInput{
		TenantID:     "t1",
		RouteVoiceID: "vc_cloud_anchor",
		TargetEngine: DriverLocalCascade,
	})
	elapsed := time.Since(start)
	if elapsed >= 100*time.Millisecond {
		t.Fatalf("failover exceeded 100ms SLA: %v", elapsed)
	}
	if !got1.CrossEngineFallback || got1.FallbackReason != "local_ref_anchor" || got1.Mode != "zero_shot" {
		t.Fatalf("case 1 anchor failover mismatch: %+v", got1)
	}
	if len(got1.PromptWAV) != len(wav) {
		t.Fatalf("case 1 expected PromptWAV len=%d, got %d", len(wav), len(got1.PromptWAV))
	}
	if got1.SpeakerRef != "" || strings.Contains(got1.SpeakerRef, "cosyvoice-v3.5") {
		t.Fatalf("case 1 leaked cloud SpeakerRef: %q", got1.SpeakerRef)
	}

	// Case 2: Explicit fallback_id -> local voice, never leaking cloud SpeakerRef.
	got2 := resolver.ResolveCallVoice(ctx, VoiceResolveInput{
		TenantID:     "t1",
		RouteVoiceID: "vc_cloud_with_fb",
		TargetEngine: DriverLocalCascade,
	})
	if !got2.CrossEngineFallback || got2.FallbackReason != "fallback_id" || got2.VoiceID != "vc_local_fb" || got2.SpeakerRef != "Serena" {
		t.Fatalf("case 2 fallback_id mismatch: %+v", got2)
	}
	if got2.SpeakerRef == "zh_female_doubao_cloud_only" {
		t.Fatalf("case 2 leaked cloud SpeakerRef")
	}

	// Case 3: Gender + tags local fallback via FindLocalFallbackVoice.
	got3 := resolver.ResolveCallVoice(ctx, VoiceResolveInput{
		TenantID:     "t1",
		RouteVoiceID: "vc_cloud_tag_match",
		TargetEngine: DriverLocalCascade,
	})
	if !got3.CrossEngineFallback || got3.FallbackReason != "local_gender_tags" || got3.VoiceID != "vc_local_male_tag" || got3.SpeakerRef != "moss_steady_m" {
		t.Fatalf("case 3 gender+tags fallback mismatch: %+v", got3)
	}

	// Case 4: No anchor, no fallback_id, no local tenant voice -> built-in same-gender preset (Uncle_Fu for male, Serena for female).
	emptyLocalLookup := newMemVoiceLookup(
		store.Voice{
			TenantID:    "t2",
			ID:          "vc_cloud_m",
			Enabled:     true,
			SourceKind:  "designed",
			EngineKind:  EngineBailianCloud,
			SpeakerRef:  "cosyvoice-v3.5-plus-vd-male-only",
			TargetModel: "cosyvoice-v3.5-plus",
			Gender:      "male",
		},
		store.Voice{
			TenantID:    "t2",
			ID:          "vc_cloud_f",
			Enabled:     true,
			SourceKind:  "designed",
			EngineKind:  EngineBailianCloud,
			SpeakerRef:  "cosyvoice-v3.5-plus-vd-female-only",
			TargetModel: "cosyvoice-v3.5-plus",
			Gender:      "female",
		},
	)
	resolver2 := NewVoiceResolver(emptyLocalLookup, NewVoiceRefCache(8, 1<<20))

	got4m := resolver2.ResolveCallVoice(ctx, VoiceResolveInput{
		TenantID:     "t2",
		RouteVoiceID: "vc_cloud_m",
		TargetEngine: DriverLocalCascade,
	})
	if !got4m.CrossEngineFallback || got4m.FallbackReason != "builtin_local_preset" || got4m.SpeakerRef != "Uncle_Fu" {
		t.Fatalf("case 4 male builtin fallback mismatch: %+v", got4m)
	}
	if strings.Contains(got4m.SpeakerRef, "cosyvoice") {
		t.Fatalf("case 4 male leaked cloud SpeakerRef: %q", got4m.SpeakerRef)
	}

	got4f := resolver2.ResolveCallVoice(ctx, VoiceResolveInput{
		TenantID:     "t2",
		RouteVoiceID: "vc_cloud_f",
		TargetEngine: EngineLocalQwen3,
	})
	if !got4f.CrossEngineFallback || got4f.FallbackReason != "builtin_local_preset" || got4f.SpeakerRef != "Serena" {
		t.Fatalf("case 4 female builtin fallback mismatch: %+v", got4f)
	}

	got4cosy := resolver2.ResolveCallVoice(ctx, VoiceResolveInput{
		TenantID:     "t2",
		RouteVoiceID: "vc_cloud_m",
		TargetEngine: EngineLocalCosy,
	})
	if !got4cosy.CrossEngineFallback || got4cosy.EngineKind != EngineLocalCosy || got4cosy.SpeakerRef != "中文男" || got4cosy.Mode != "sft" {
		t.Fatalf("case 4 cosy builtin fallback mismatch: %+v", got4cosy)
	}
}

func TestCosyBuiltinVoicesAndInstructMode(t *testing.T) {
	items := CosyBuiltinVoices()
	if len(items) != 7 {
		t.Fatalf("expected 7 CosyBuiltinVoices, got %d", len(items))
	}
	wantRefs := map[string]bool{
		"中文女": true, "中文男": true, "粤语女": true,
		"英文女": true, "英文男": true, "日语男": true, "韩语女": true,
	}
	for _, it := range items {
		if it.EngineKind != EngineLocalCosy {
			t.Fatalf("unexpected engine kind: %+v", it)
		}
		delete(wantRefs, it.SpeakerRef)
	}
	if len(wantRefs) != 0 {
		t.Fatalf("missing CosyBuiltinVoices refs: %v", wantRefs)
	}

	var gotPath, gotSpk, gotInstruct string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		if err := r.ParseMultipartForm(4 << 20); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		gotSpk = r.FormValue("spk_id")
		gotInstruct = r.FormValue("instruct_text")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(synthRawPCM24kBytes(2))
	}))
	defer srv.Close()

	client := NewCosyVoiceClient(srv.URL)
	wav, err := client.SynthesizeWAV(context.Background(), TTSRequest{
		Text:         "您好，欢迎致电。",
		Mode:         "instruct",
		SpeakerID:    "中文女",
		Instructions: "请用温和亲切的语气播报",
	})
	if err != nil {
		t.Fatalf("SynthesizeWAV instruct: %v", err)
	}
	if gotPath != "/inference_instruct" || gotSpk != "中文女" || gotInstruct != "请用温和亲切的语气播报" {
		t.Fatalf("instruct multipart mismatch: path=%q spk=%q instruct=%q", gotPath, gotSpk, gotInstruct)
	}
	if len(wav) <= 44 || string(wav[:4]) != "RIFF" {
		t.Fatalf("expected valid WAV output, got %d bytes", len(wav))
	}
}

func TestCascadeDriverMultiEngineDispatch(t *testing.T) {
	ctx := context.Background()
	rawPCM := synthRawPCM24kBytes(3)
	refWAV := synthTestWAV24k()

	var (
		mu          sync.Mutex
		qwen3Hits   int
		qwen3Voice  string
		mossHits    int
		mossVoice   string
		cosyHits    int
		cosyPaths   []string
		cosyRefSize int
	)

	qwen3Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var payload map[string]any
		_ = json.Unmarshal(body, &payload)
		mu.Lock()
		qwen3Hits++
		if v, ok := payload["voice"].(string); ok {
			qwen3Voice = v
		}
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(rawPCM)
	}))
	defer qwen3Srv.Close()

	mossSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var payload map[string]any
		_ = json.Unmarshal(body, &payload)
		mu.Lock()
		mossHits++
		if v, ok := payload["voice"].(string); ok {
			mossVoice = v
		}
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(rawPCM)
	}))
	defer mossSrv.Close()

	cosySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseMultipartForm(4 << 20)
		refSize := 0
		if fh, _, err := r.FormFile("prompt_wav"); err == nil {
			b, _ := io.ReadAll(fh)
			_ = fh.Close()
			refSize = len(b)
		}
		mu.Lock()
		cosyHits++
		cosyPaths = append(cosyPaths, r.URL.Path)
		if refSize > 0 {
			cosyRefSize = refSize
		}
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(rawPCM)
	}))
	defer cosySrv.Close()

	waitAudio := func(t *testing.T, sess LiveSession) {
		deadline := time.After(2 * time.Second)
		for {
			select {
			case ev, ok := <-sess.Events():
				if !ok {
					t.Fatalf("events channel closed before audio")
				}
				if ev.Kind == LiveEventAudio && len(ev.PCM8k) > 0 {
					return
				}
			case <-deadline:
				t.Fatalf("timed out waiting for LiveEventAudio")
			}
		}
	}

	// 1. Dispatch local_qwen3 preset.
	dQwen := NewCascadeDriver().
		WithQwen3TTS(NewQwen3TTSClient(qwen3Srv.URL, "", qwen3Srv.Client())).
		WithMOSSLocalTTS(NewMOSSLocalClient(mossSrv.URL, "", mossSrv.Client())).
		WithResolvedVoice(&ResolvedCallVoice{
			EngineKind: EngineLocalQwen3,
			SpeakerRef: "Serena",
			Mode:       "qwen3_preset",
		})
	s1, err := dQwen.Dial(ctx, LiveConfig{CallID: "c1", TTS: NewCosyVoiceClient(cosySrv.URL)})
	if err != nil {
		t.Fatalf("Dial qwen3: %v", err)
	}
	if err := s1.SpeakSoothing("您好，正在为您查询。"); err != nil {
		t.Fatalf("SpeakSoothing qwen3: %v", err)
	}
	waitAudio(t, s1)
	_ = s1.Close()

	// 2. Dispatch local_moss preset.
	dMOSS := NewCascadeDriver().
		WithQwen3TTS(NewQwen3TTSClient(qwen3Srv.URL, "", qwen3Srv.Client())).
		WithMOSSLocalTTS(NewMOSSLocalClient(mossSrv.URL, "", mossSrv.Client())).
		WithResolvedVoice(&ResolvedCallVoice{
			EngineKind: EngineLocalMOSS,
			SpeakerRef: "moss_warm_f",
			Mode:       "moss_preset",
		})
	s2, err := dMOSS.Dial(ctx, LiveConfig{CallID: "c2", TTS: NewCosyVoiceClient(cosySrv.URL)})
	if err != nil {
		t.Fatalf("Dial moss: %v", err)
	}
	if err := s2.SpeakSoothing("您好，您的预约已确认。"); err != nil {
		t.Fatalf("SpeakSoothing moss: %v", err)
	}
	waitAudio(t, s2)
	_ = s2.Close()

	// 3. Dispatch local_cosy zero_shot with cached PromptWAV (via VoiceResolver cloud->local failover!).
	tmpDir := t.TempDir()
	refPath, sealHash, err := SaveVoiceRefWAV(tmpDir, "t1", "vc_cloud_failover", refWAV)
	if err != nil {
		t.Fatalf("SaveVoiceRefWAV: %v", err)
	}
	lookup := newMemVoiceLookup(store.Voice{
		TenantID:      "t1",
		ID:            "vc_cloud_failover",
		Enabled:       true,
		SourceKind:    "designed",
		EngineKind:    EngineBailianCloud,
		SpeakerRef:    "cosyvoice-v3.5-plus-vd-never-leak",
		RefWAVPath:    refPath,
		SealHash:      sealHash,
		RefTranscript: "您好，我是客服专员。",
		Gender:        "female",
	})
	dCosy := NewCascadeDriver().
		WithVoiceResolver(NewVoiceResolver(lookup, NewVoiceRefCache(8, 2<<20)))
	s3, err := dCosy.Dial(ctx, LiveConfig{
		CallID:   "c3",
		TenantID: "t1",
		VoiceID:  "vc_cloud_failover",
		TTS:      NewCosyVoiceClient(cosySrv.URL),
	})
	if err != nil {
		t.Fatalf("Dial cosy failover: %v", err)
	}
	if err := s3.SpeakSoothing("您好，已为您切换本地高保真线路。"); err != nil {
		t.Fatalf("SpeakSoothing cosy: %v", err)
	}
	waitAudio(t, s3)
	_ = s3.Close()

	mu.Lock()
	defer mu.Unlock()
	if qwen3Hits == 0 || qwen3Voice != "Serena" {
		t.Fatalf("expected qwen3 dispatch Serena, hits=%d voice=%q", qwen3Hits, qwen3Voice)
	}
	if mossHits == 0 || mossVoice != "moss_warm_f" {
		t.Fatalf("expected moss dispatch moss_warm_f, hits=%d voice=%q", mossHits, mossVoice)
	}
	if cosyHits == 0 || cosyRefSize != len(refWAV) || cosyPaths[0] != "/inference_zero_shot" {
		t.Fatalf("expected cosy zero_shot dispatch with ref WAV len=%d, got hits=%d size=%d paths=%v", len(refWAV), cosyHits, cosyRefSize, cosyPaths)
	}

	// Verify cross-engine model isolation: foreign/cloud TargetModel is never forwarded to local engines.
	cloudRV := &ResolvedCallVoice{
		EngineKind:  EngineBailianCloud,
		SpeakerRef:  "cosyvoice-v3.5-plus-vd-foreign",
		TargetModel: "cosyvoice-v3.5-plus",
		Gender:      "male",
		Mode:        "cloud",
	}
	qReq := buildQwen3Request("测试", cloudRV)
	if qReq.Model != "" || qReq.SpeakerRef != "Uncle_Fu" {
		t.Fatalf("buildQwen3Request leaked foreign model/speaker: %+v", qReq)
	}
	mReq := buildMOSSLocalRequest("测试", cloudRV)
	if mReq.Model != "" || mReq.SpeakerRef != "moss_steady_m" {
		t.Fatalf("buildMOSSLocalRequest leaked foreign model/speaker: %+v", mReq)
	}
	vReq := buildVoxCPMRequest("测试", cloudRV)
	if vReq.Steps != VoxCPMStepsCall || vReq.SpeakerRef != "voxcpm_steady_male" {
		t.Fatalf("buildVoxCPMRequest leaked foreign speaker or wrong steps: %+v", vReq)
	}
	mingReq := buildMingRequest("测试", cloudRV)
	if mingReq.Model != "" || mingReq.SpeakerRef != "lingguang" {
		t.Fatalf("buildMingRequest leaked foreign model/speaker: %+v", mingReq)
	}
	oaiReq := buildOpenAISpeechRequest("测试", cloudRV)
	if oaiReq.Model != "" || oaiReq.Voice != "onyx" {
		t.Fatalf("buildOpenAISpeechRequest leaked foreign model/voice: %+v", oaiReq)
	}
}

func TestVoiceResolverTenEnginesAndMiniMaxFailover(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	wav := synthTestWAV24k()
	refPath, sealHash, err := SaveVoiceRefWAV(tmpDir, "t1", "vc_minimax_anchor", wav)
	if err != nil {
		t.Fatalf("SaveVoiceRefWAV: %v", err)
	}
	cache := NewVoiceRefCache(16, 4<<20)
	if _, _, err := cache.GetOrLoad("t1", "vc_minimax_anchor", refPath, sealHash, "您好，我是客服专员。"); err != nil {
		t.Fatalf("warm cache: %v", err)
	}

	lookup := newMemVoiceLookup(
		store.Voice{
			TenantID:    "t1",
			ID:          "vc_voxcpm",
			Enabled:     true,
			SourceKind:  "designed",
			EngineKind:  EngineLocalVoxCPM,
			VoicePrompt: "温暖知性女声",
			Gender:      "female",
		},
		store.Voice{
			TenantID:    "t1",
			ID:          "vc_ming",
			Enabled:     true,
			SourceKind:  "preset",
			EngineKind:  EngineLocalMing,
			SpeakerRef:  "lingguang",
			TargetModel: "inclusionAI/Ming-3.0-tts-MoE-tiny",
			Gender:      "female",
			Meta:        json.RawMessage(`{"dialect":"zh-CN"}`),
		},
		store.Voice{
			TenantID:   "t1",
			ID:         "vc_openai",
			Enabled:    true,
			SourceKind: "preset",
			EngineKind: EngineOpenAITTS,
			SpeakerRef: "nova",
			Gender:     "female",
			Meta:       json.RawMessage(`{"emo_alpha":0.28,"cfm_steps":24,"instructions":"语速平稳自然"}`),
		},
		store.Voice{
			TenantID:      "t1",
			ID:            "vc_minimax_anchor",
			Enabled:       true,
			SourceKind:    "designed",
			EngineKind:    EngineMiniMaxCloud,
			SpeakerRef:    "minimax_cloud_secret_voice_01",
			TargetModel:   "speech-2.8-hd",
			RefWAVPath:    refPath,
			SealHash:      sealHash,
			RefTranscript: "您好，我是客服专员。",
			Gender:        "female",
		},
		store.Voice{
			TenantID:    "t1",
			ID:          "vc_minimax_no_ref",
			Enabled:     true,
			SourceKind:  "preset",
			EngineKind:  EngineMiniMaxCloud,
			SpeakerRef:  "female-shaonv",
			TargetModel: "speech-02-turbo",
			Gender:      "male",
		},
	)
	resolver := NewVoiceResolver(lookup, cache)

	// Exact match for local_voxcpm, local_ming, openai_tts, minimax_cloud.
	vGot := resolver.ResolveCallVoice(ctx, VoiceResolveInput{TenantID: "t1", RouteVoiceID: "vc_voxcpm", TargetEngine: EngineLocalVoxCPM})
	if vGot.EngineKind != EngineLocalVoxCPM || vGot.Mode != "voxcpm_design" || vGot.VoicePrompt != "温暖知性女声" {
		t.Fatalf("local_voxcpm exact mismatch: %+v", vGot)
	}
	mGot := resolver.ResolveCallVoice(ctx, VoiceResolveInput{TenantID: "t1", RouteVoiceID: "vc_ming", TargetEngine: EngineLocalMing})
	if mGot.EngineKind != EngineLocalMing || mGot.Mode != "ming_preset" || mGot.SpeakerRef != "lingguang" || mGot.TargetModel != "inclusionAI/Ming-3.0-tts-MoE-tiny" {
		t.Fatalf("local_ming exact mismatch: %+v", mGot)
	}
	oGot := resolver.ResolveCallVoice(ctx, VoiceResolveInput{TenantID: "t1", RouteVoiceID: "vc_openai", TargetEngine: EngineOpenAITTS})
	if oGot.EngineKind != EngineOpenAITTS || oGot.Mode != "openai_preset" || oGot.SpeakerRef != "nova" || metaFloat(oGot.Meta, "emo_alpha") != 0.28 || metaInt(oGot.Meta, "cfm_steps") != 24 {
		t.Fatalf("openai_tts exact mismatch: %+v", oGot)
	}
	cGot := resolver.ResolveCallVoice(ctx, VoiceResolveInput{TenantID: "t1", RouteVoiceID: "vc_minimax_anchor", TargetEngine: EngineMiniMaxCloud})
	if cGot.EngineKind != EngineMiniMaxCloud || cGot.Mode != "cloud" || cGot.SpeakerRef != "minimax_cloud_secret_voice_01" {
		t.Fatalf("minimax_cloud exact mismatch: %+v", cGot)
	}

	// <100ms minimax_cloud -> local_voxcpm / local_ming / openai_tts zero-shot anchor failover, never leaking cloud SpeakerRef or TargetModel.
	for _, target := range []struct {
		engine string
		mode   string
	}{
		{EngineLocalVoxCPM, "voxcpm_clone"},
		{EngineLocalMing, "ming_clone"},
		{EngineOpenAITTS, "openai_clone"},
	} {
		start := time.Now()
		fb := resolver.ResolveCallVoice(ctx, VoiceResolveInput{
			TenantID:     "t1",
			RouteVoiceID: "vc_minimax_anchor",
			TargetEngine: target.engine,
		})
		if elapsed := time.Since(start); elapsed >= 100*time.Millisecond {
			t.Fatalf("minimax -> %s failover exceeded 100ms: %v", target.engine, elapsed)
		}
		if !fb.CrossEngineFallback || fb.FallbackReason != "local_ref_anchor" || fb.EngineKind != target.engine || fb.Mode != target.mode {
			t.Fatalf("minimax -> %s failover mismatch: %+v", target.engine, fb)
		}
		if fb.SpeakerRef != "" || fb.TargetModel != "" || len(fb.PromptWAV) != len(wav) {
			t.Fatalf("minimax -> %s leaked cloud fields or missing PromptWAV: spk=%q model=%q wav=%d", target.engine, fb.SpeakerRef, fb.TargetModel, len(fb.PromptWAV))
		}
	}

	// Built-in same-gender preset fallback for local_voxcpm, local_ming, openai_tts when no local male voice exists.
	emptyMale := newMemVoiceLookup(store.Voice{
		TenantID:    "t3",
		ID:          "vc_mm_m",
		Enabled:     true,
		SourceKind:  "preset",
		EngineKind:  EngineMiniMaxCloud,
		SpeakerRef:  "male-qn-qingse",
		TargetModel: "speech-2.8-hd",
		Gender:      "male",
	})
	res3 := NewVoiceResolver(emptyMale, NewVoiceRefCache(8, 1<<20))
	fbTone := res3.ResolveCallVoice(ctx, VoiceResolveInput{TenantID: "t3", RouteVoiceID: "vc_mm_m", TargetEngine: EngineLocalVoxCPM})
	if fbTone.EngineKind != EngineLocalVoxCPM || fbTone.SpeakerRef != "voxcpm_steady_male" || fbTone.TargetModel == "speech-2.8-hd" {
		t.Fatalf("voxcpm builtin male fallback mismatch: %+v", fbTone)
	}
	fbMing := res3.ResolveCallVoice(ctx, VoiceResolveInput{TenantID: "t3", RouteVoiceID: "vc_mm_m", TargetEngine: EngineLocalMing})
	if fbMing.EngineKind != EngineLocalMing || fbMing.SpeakerRef != "lingguang" || fbMing.TargetModel == "speech-2.8-hd" {
		t.Fatalf("ming builtin fallback mismatch: %+v", fbMing)
	}
	fbOAI := res3.ResolveCallVoice(ctx, VoiceResolveInput{TenantID: "t3", RouteVoiceID: "vc_mm_m", TargetEngine: EngineOpenAITTS})
	if fbOAI.EngineKind != EngineOpenAITTS || fbOAI.SpeakerRef != "onyx" || fbOAI.TargetModel == "speech-2.8-hd" {
		t.Fatalf("openai_tts builtin male fallback mismatch: %+v", fbOAI)
	}
}

func TestCascadeDriverNewEnginesVoxCPMMingOpenAI(t *testing.T) {
	ctx := context.Background()
	rawPCM := synthRawPCM24kBytes(3)
	refWAV := synthTestWAV24k()

	var (
		mu              sync.Mutex
		toneSteps        float64
		toneText         string
		toneHasRef       bool
		mingModel       string
		mingHasRef      bool
		oaiEmoAlpha     float64
		oaiCFMSteps     float64
		oaiInstructions string
		oaiHasRef       bool
	)

	toneSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var payload map[string]any
		_ = json.Unmarshal(body, &payload)
		mu.Lock()
		if v, ok := payload["inference_timesteps"].(float64); ok {
			toneSteps = v
		}
		if v, ok := payload["input"].(string); ok {
			toneText = v
		}
		if v, ok := payload["ref_audio_b64"].(string); ok && v != "" {
			toneHasRef = true
		}
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(rawPCM)
	}))
	defer toneSrv.Close()

	mingSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var payload map[string]any
		_ = json.Unmarshal(body, &payload)
		mu.Lock()
		if v, ok := payload["model"].(string); ok {
			mingModel = v
		}
		if v, ok := payload["ref_audio"].(string); ok && v != "" {
			mingHasRef = true
		}
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(rawPCM)
	}))
	defer mingSrv.Close()

	oaiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var payload map[string]any
		_ = json.Unmarshal(body, &payload)
		mu.Lock()
		if v, ok := payload["emo_alpha"].(float64); ok {
			oaiEmoAlpha = v
		}
		if v, ok := payload["cfm_steps"].(float64); ok {
			oaiCFMSteps = v
		}
		if v, ok := payload["instructions"].(string); ok {
			oaiInstructions = v
		}
		if v, ok := payload["ref_audio_b64"].(string); ok && v != "" {
			oaiHasRef = true
		}
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(rawPCM)
	}))
	defer oaiSrv.Close()

	// 1. VoxCPM2 10-step call mode + parenthetical style + zero-shot ref.
	dTone := NewCascadeDriver().
		WithVoxCPM(NewVoxCPMClient(toneSrv.URL, "", toneSrv.Client())).
		WithResolvedVoice(&ResolvedCallVoice{
			EngineKind:    EngineLocalVoxCPM,
			Mode:          "voxcpm_clone",
			VoicePrompt:   "温暖自然",
			PromptWAV:     refWAV,
			RefTranscript: "参考文本",
		})
	sv, err := dTone.Dial(ctx, LiveConfig{CallID: "c_tone"})
	if err != nil {
		t.Fatalf("Dial voxcpm: %v", err)
	}
	if err := sv.(*cascadeSession).dispatchTTS(ctx, "您好，欢迎致电。", func([]int16) error { return nil }); err != nil {
		t.Fatalf("dispatchTTS voxcpm: %v", err)
	}
	_ = sv.Close()

	// 2. Ming-3.0 MoE + zero-shot ref.
	dMing := NewCascadeDriver().
		WithMing(NewMingClient(mingSrv.URL, "", mingSrv.Client())).
		WithResolvedVoice(&ResolvedCallVoice{
			EngineKind:    EngineLocalMing,
			Mode:          "ming_clone",
			TargetModel:   "inclusionAI/Ming-3.0-tts-MoE-tiny",
			PromptWAV:     refWAV,
			RefTranscript: "参考文本",
		})
	sm, err := dMing.Dial(ctx, LiveConfig{CallID: "c_ming"})
	if err != nil {
		t.Fatalf("Dial ming: %v", err)
	}
	if err := sm.(*cascadeSession).dispatchTTS(ctx, "您好，业务已办结。", func([]int16) error { return nil }); err != nil {
		t.Fatalf("dispatchTTS ming: %v", err)
	}
	_ = sm.Close()

	// 3. Ming-3.0 ErrMingModeConflict deterministic rejection.
	dMingConflict := NewCascadeDriver().
		WithMing(NewMingClient(mingSrv.URL, "", mingSrv.Client())).
		WithResolvedVoice(&ResolvedCallVoice{
			EngineKind: EngineLocalMing,
			Mode:       "ming_freeform",
			SpeakerRef: "lingguang",
			Meta:       map[string]any{"ming_mode": "freeform"},
		})
	smc, err := dMingConflict.Dial(ctx, LiveConfig{CallID: "c_ming_conflict"})
	if err != nil {
		t.Fatalf("Dial ming conflict: %v", err)
	}
	if err := smc.(*cascadeSession).dispatchTTS(ctx, "测试冲突", func([]int16) error { return nil }); !errors.Is(err, ErrMingModeConflict) {
		t.Fatalf("expected ErrMingModeConflict, got %v", err)
	}
	_ = smc.Close()

	// 4. OpenAI TTS slot with emo_alpha, cfm_steps, instructions, zero-shot ref.
	dOAI := NewCascadeDriver().
		WithOpenAITTS(NewOpenAISpeechClient(oaiSrv.URL, "", oaiSrv.Client())).
		WithResolvedVoice(&ResolvedCallVoice{
			EngineKind:    EngineOpenAITTS,
			Mode:          "openai_clone",
			SpeakerRef:    "nova",
			PromptWAV:     refWAV,
			RefTranscript: "参考文本",
			Meta:          map[string]any{"emo_alpha": 0.27, "cfm_steps": 20, "instructions": "柔和播报"},
		})
	so, err := dOAI.Dial(ctx, LiveConfig{CallID: "c_oai"})
	if err != nil {
		t.Fatalf("Dial openai_tts: %v", err)
	}
	if err := so.(*cascadeSession).dispatchTTS(ctx, "您好，请问有什么可以帮您？", func([]int16) error { return nil }); err != nil {
		t.Fatalf("dispatchTTS openai_tts: %v", err)
	}
	_ = so.Close()

	mu.Lock()
	defer mu.Unlock()
	if toneSteps != VoxCPMStepsCall || !strings.HasPrefix(toneText, "(温暖自然)") || !toneHasRef {
		t.Fatalf("voxcpm dispatch mismatch: steps=%v text=%q hasRef=%v", toneSteps, toneText, toneHasRef)
	}
	if mingModel != "inclusionAI/Ming-3.0-tts-MoE-tiny" || !mingHasRef {
		t.Fatalf("ming dispatch mismatch: model=%q hasRef=%v", mingModel, mingHasRef)
	}
	if oaiEmoAlpha != 0.27 || oaiCFMSteps != 20 || oaiInstructions != "柔和播报" || !oaiHasRef {
		t.Fatalf("openai_tts dispatch mismatch: emo=%v cfm=%v instr=%q hasRef=%v", oaiEmoAlpha, oaiCFMSteps, oaiInstructions, oaiHasRef)
	}
}

func TestTenantSpeechRouterNewTTSProtocols(t *testing.T) {
	ctx := context.Background()
	res := &fakeSpeechResolver{
		entries: map[string][]SpeechCred{
			"t1|tts": {
				{ID: "c_tone", TenantID: "t1", Category: CategoryTTS, Protocol: ProtocolLocalVoxCPM, BaseURL: "http://127.0.0.1:8006", AuthScheme: AuthSchemeNone, ManagedBy: ManagedByTenant, Priority: 1, IsDefault: true, ModelMode: ModeTenantSelf, AllowGlobalFallback: true},
				{ID: "c_ming", TenantID: "t1", Category: CategoryTTS, Protocol: ProtocolLocalMing, BaseURL: "http://127.0.0.1:8005", ModelName: "inclusionAI/Ming-3.0-tts-MoE-tiny", AuthScheme: AuthSchemeNone, ManagedBy: ManagedByTenant, Priority: 2, ModelMode: ModeTenantSelf, AllowGlobalFallback: true},
				{ID: "c_oai", TenantID: "t1", Category: CategoryTTS, Protocol: ProtocolOpenAITTS, BaseURL: "http://127.0.0.1:17493", ModelName: "indextts-2.5", AuthScheme: AuthSchemeBearer, SecretEnc: []byte("enc"), ManagedBy: ManagedByTenant, Priority: 3, ModelMode: ModeTenantSelf, AllowGlobalFallback: true},
				{ID: "c_mm", TenantID: "t1", Category: CategoryTTS, Protocol: ProtocolMiniMaxTTS, BaseURL: "https://api.minimax.chat", ModelName: "speech-2.8-hd", AuthScheme: AuthSchemeBearer, SecretEnc: []byte("enc_mm"), ManagedBy: ManagedByTenant, Priority: 4, ModelMode: ModeTenantSelf, AllowGlobalFallback: true},
			},
		},
		fallback: map[string]bool{"t1|tts": true},
	}
	opener := &fakeSpeechOpener{
		values: map[string]string{
			"t1|cred:tts|tenant|c_oai": "oai-secret-key",
		},
	}
	fbCosy := NewCosyVoiceClient("http://127.0.0.1:8002")

	// Cloud edition resolves all 4 new protocols + fallback Cosy.
	cloudRouter := NewTenantSpeechRouter("cloud", res, opener, nil, nil, fbCosy)
	clients, err := cloudRouter.ResolveTTSClients(ctx, "t1", "")
	if err != nil {
		t.Fatalf("ResolveTTSClients cloud: %v", err)
	}
	if clients.PrimaryProtocol != ProtocolLocalVoxCPM || clients.VoxCPM == nil || clients.VoxCPM.BaseURL != "http://127.0.0.1:8006" {
		t.Fatalf("expected VoxCPM primary client, got %+v", clients)
	}
	if clients.Ming == nil || clients.Ming.BaseURL != "http://127.0.0.1:8005" || clients.Ming.DefaultModel != "inclusionAI/Ming-3.0-tts-MoE-tiny" {
		t.Fatalf("expected Ming client, got %+v", clients.Ming)
	}
	if clients.OpenAITTS == nil || clients.OpenAITTS.BaseURL != "http://127.0.0.1:17493" || clients.OpenAITTS.APIKey != "oai-secret-key" {
		t.Fatalf("expected OpenAITTS client with borrowed key, got %+v", clients.OpenAITTS)
	}
	if clients.MiniMax == nil || clients.MiniMax.Protocol != ProtocolMiniMaxTTS {
		t.Fatalf("expected MiniMax cred in cloud edition, got %+v", clients.MiniMax)
	}
	if clients.Cosy != fbCosy {
		t.Fatalf("expected fallback CosyVoiceClient when no local_tts cred configured")
	}

	// ResolveTTS honors fallbackTTS instead of mis-wrapping non-Cosy protocol URL.
	cosyCli, err := cloudRouter.ResolveTTS(ctx, "t1", "")
	if err != nil || cosyCli != fbCosy {
		t.Fatalf("ResolveTTS expected fallbackTTS, got %v err=%v", cosyCli, err)
	}

	// Onprem edition blocks minimax_tts while preserving local_voxcpm, local_ming, openai_tts.
	onpremRouter := NewTenantSpeechRouter("onprem", res, opener, nil, nil, fbCosy)
	onpremClients, err := onpremRouter.ResolveTTSClients(ctx, "t1", "")
	if err != nil {
		t.Fatalf("ResolveTTSClients onprem: %v", err)
	}
	if onpremClients.MiniMax != nil {
		t.Fatalf("onprem must not resolve minimax_tts cloud cred")
	}
	if onpremClients.VoxCPM == nil || onpremClients.Ming == nil || onpremClients.OpenAITTS == nil {
		t.Fatalf("onprem missing local TTS clients: %+v", onpremClients)
	}

	// TONE_NET_MODE=onprem on a cloud edition router also blocks minimax_tts and cloud realtime.
	t.Setenv("TONE_NET_MODE", "onprem")
	netModeClients, err := cloudRouter.ResolveTTSClients(ctx, "t1", "")
	if err != nil {
		t.Fatalf("ResolveTTSClients cloud+TONE_NET_MODE=onprem: %v", err)
	}
	if netModeClients.MiniMax != nil {
		t.Fatalf("TONE_NET_MODE=onprem must block minimax_tts even on cloud edition")
	}
	if !cloudRouter.isOnPrem() {
		t.Fatalf("expected cloudRouter.isOnPrem() == true when TONE_NET_MODE=onprem")
	}
}

func TestVoiceResolverMiniMaxCloudCascadeFidelity(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	wav := synthTestWAV24k()
	refPath, sealHash, err := SaveVoiceRefWAV(tmpDir, "t1", "vc_mm_anchor", wav)
	if err != nil {
		t.Fatalf("SaveVoiceRefWAV: %v", err)
	}
	cache := NewVoiceRefCache(16, 4<<20)
	if _, _, err := cache.GetOrLoad("t1", "vc_mm_anchor", refPath, sealHash, "迷你麦备份锚点"); err != nil {
		t.Fatalf("warm cache: %v", err)
	}

	const (
		mmSpeakerAnchor = "minimax_voice_anchor_secret_01"
		mmSpeakerPreset = "minimax_voice_preset_secret_02"
		mmTargetModel   = "speech-2.8-hd"
	)

	lookup := newMemVoiceLookup(
		store.Voice{
			TenantID:      "t1",
			ID:            "vc_mm_anchor",
			Enabled:       true,
			SourceKind:    "cloned",
			EngineKind:    EngineMiniMaxCloud,
			SpeakerRef:    mmSpeakerAnchor,
			TargetModel:   mmTargetModel,
			RefWAVPath:    refPath,
			SealHash:      sealHash,
			RefTranscript: "迷你麦备份锚点",
			Gender:        "female",
			Tags:          []string{"客服"},
		},
		store.Voice{
			TenantID:    "t1",
			ID:          "vc_mm_no_anchor",
			Enabled:     true,
			SourceKind:  "preset",
			EngineKind:  EngineMiniMaxCloud,
			SpeakerRef:  mmSpeakerPreset,
			TargetModel: mmTargetModel,
			Gender:      "male",
		},
		store.Voice{
			TenantID:    "t1",
			ID:          "vc_bailian_rt",
			Enabled:     true,
			SourceKind:  "designed",
			EngineKind:  EngineBailianCloud,
			SpeakerRef:  "cosyvoice-v3.5-plus-vd-rt-only",
			TargetModel: "cosyvoice-v3.5-plus",
			Gender:      "female",
		},
	)
	resolver := NewVoiceResolver(lookup, cache)

	// 1. MiniMax preserved on local_cascade and cascade alias when CloudTTSReady=true && !OnPrem.
	for _, target := range []string{DriverLocalCascade, "cascade"} {
		got := resolver.ResolveCallVoice(ctx, VoiceResolveInput{
			TenantID:      "t1",
			RouteVoiceID:  "vc_mm_anchor",
			TargetEngine:  target,
			CloudTTSReady: true,
			OnPrem:        false,
		})
		if got.EngineKind != EngineMiniMaxCloud || got.TargetEngine != EngineMiniMaxCloud || got.Mode != "cloud" {
			t.Fatalf("target=%s expected preserved minimax_cloud, got %+v", target, got)
		}
		if got.SpeakerRef != mmSpeakerAnchor || got.TargetModel != mmTargetModel || got.CrossEngineFallback {
			t.Fatalf("target=%s expected exact minimax speaker/model without fallback, got %+v", target, got)
		}
	}

	// 2. Non-TTS cloud realtime engine (bailian_cloud) still heals to local even when CloudTTSReady=true.
	gotRT := resolver.ResolveCallVoice(ctx, VoiceResolveInput{
		TenantID:      "t1",
		RouteVoiceID:  "vc_bailian_rt",
		TargetEngine:  DriverLocalCascade,
		CloudTTSReady: true,
		OnPrem:        false,
	})
	if !gotRT.CrossEngineFallback || gotRT.EngineKind == EngineBailianCloud || strings.Contains(gotRT.SpeakerRef, "cosyvoice-v3.5") {
		t.Fatalf("bailian_cloud must still heal to local on cascade, got %+v", gotRT)
	}

	// 3. CloudTTSReady=false triggers <100ms local_ref_anchor self-healing with zero cloud ID leak.
	start := time.Now()
	gotNoCloud := resolver.ResolveCallVoice(ctx, VoiceResolveInput{
		TenantID:      "t1",
		RouteVoiceID:  "vc_mm_anchor",
		TargetEngine:  DriverLocalCascade,
		CloudTTSReady: false,
		OnPrem:        false,
	})
	if elapsed := time.Since(start); elapsed >= 100*time.Millisecond {
		t.Fatalf("minimax fallback exceeded 100ms SLA: %v", elapsed)
	}
	if !gotNoCloud.CrossEngineFallback || gotNoCloud.FallbackReason != "local_ref_anchor" || gotNoCloud.Mode != "zero_shot" {
		t.Fatalf("CloudTTSReady=false expected local_ref_anchor zero_shot, got %+v", gotNoCloud)
	}
	if gotNoCloud.SpeakerRef != "" || gotNoCloud.TargetModel != "" || gotNoCloud.EngineKind == EngineMiniMaxCloud {
		t.Fatalf("CloudTTSReady=false leaked cloud fields: %+v", gotNoCloud)
	}

	// 4. OnPrem=true forces local fallback even when CloudTTSReady=true (anchor + built-in preset, zero leak).
	gotOnPremAnchor := resolver.ResolveCallVoice(ctx, VoiceResolveInput{
		TenantID:      "t1",
		RouteVoiceID:  "vc_mm_anchor",
		TargetEngine:  DriverLocalCascade,
		CloudTTSReady: true,
		OnPrem:        true,
	})
	if !gotOnPremAnchor.CrossEngineFallback || gotOnPremAnchor.FallbackReason != "local_ref_anchor" || gotOnPremAnchor.SpeakerRef != "" || gotOnPremAnchor.TargetModel != "" {
		t.Fatalf("OnPrem=true anchor fallback mismatch or leak: %+v", gotOnPremAnchor)
	}

	gotOnPremPreset := resolver.ResolveCallVoice(ctx, VoiceResolveInput{
		TenantID:      "t1",
		RouteVoiceID:  "vc_mm_no_anchor",
		TargetEngine:  DriverLocalCascade,
		CloudTTSReady: true,
		OnPrem:        true,
	})
	if !gotOnPremPreset.CrossEngineFallback || gotOnPremPreset.FallbackReason != "builtin_local_preset" {
		t.Fatalf("OnPrem=true no-anchor expected builtin_local_preset, got %+v", gotOnPremPreset)
	}
	if gotOnPremPreset.SpeakerRef != "Uncle_Fu" || gotOnPremPreset.EngineKind == EngineMiniMaxCloud || gotOnPremPreset.TargetModel == mmTargetModel {
		t.Fatalf("OnPrem=true preset leaked cloud fields or wrong gender: %+v", gotOnPremPreset)
	}

	// 5. TONE_NET_MODE=onprem forces local fallback even when OnPrem=false && CloudTTSReady=true.
	t.Setenv("TONE_NET_MODE", "onprem")
	gotEnvOnPrem := resolver.ResolveCallVoice(ctx, VoiceResolveInput{
		TenantID:      "t1",
		RouteVoiceID:  "vc_mm_no_anchor",
		TargetEngine:  DriverLocalCascade,
		CloudTTSReady: true,
		OnPrem:        false,
	})
	if !gotEnvOnPrem.CrossEngineFallback || gotEnvOnPrem.FallbackReason != "builtin_local_preset" || gotEnvOnPrem.SpeakerRef != "Uncle_Fu" || gotEnvOnPrem.TargetModel == mmTargetModel {
		t.Fatalf("TONE_NET_MODE=onprem fallback mismatch or leak: %+v", gotEnvOnPrem)
	}
}
