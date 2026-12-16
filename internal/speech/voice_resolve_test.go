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

	"vox/internal/store"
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
}
