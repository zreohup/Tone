package store

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestVoiceStudioMigrationAndIntegrityConstraint(t *testing.T) {
	st, _ := setupRLSStore(t)
	ctx := context.Background()

	adminPool, err := pgxpool.New(ctx, strings.TrimSpace(os.Getenv("TONE_TEST_PG_DSN")))
	if err != nil {
		t.Fatalf("open admin pool: %v", err)
	}
	defer adminPool.Close()

	// Verify 13 migrations and index existence.
	var migCnt int
	if err := adminPool.QueryRow(ctx, `SELECT COUNT(*) FROM tone_parts.schema_migrations`).Scan(&migCnt); err != nil {
		t.Fatalf("count migrations: %v", err)
	}
	if migCnt != 13 {
		t.Fatalf("expected 13 migrations, got %d", migCnt)
	}

	var idxExists bool
	if err := adminPool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM pg_catalog.pg_indexes
			WHERE schemaname = 'public'
			  AND tablename = 'voices'
			  AND indexname = 'idx_voices_tenant_source_engine'
		)
	`).Scan(&idxExists); err != nil {
		t.Fatalf("check index existence: %v", err)
	}
	if !idxExists {
		t.Fatalf("expected idx_voices_tenant_source_engine on public.voices")
	}

	if _, err := st.UpsertTenant(ctx, Tenant{
		TenantID: "org_alpha",
		Name:     "Alpha Voice Studio",
		Edition:  "onprem",
		Status:   "active",
	}); err != nil {
		t.Fatalf("upsert tenant: %v", err)
	}

	// 1. Cloned without auth_doc_hash must be rejected by voices_source_integrity_chk.
	if _, err := st.UpsertVoice(ctx, "org_alpha", Voice{
		ID:         "vc_clone_nohash",
		Name:       "Bad Cloned No Hash",
		SpeakerRef: "spk_bad_1",
		SourceKind: "cloned",
		EngineKind: "local_cosy",
		SNRdB:      28.0,
		Enabled:    true,
	}); err == nil || !strings.Contains(err.Error(), "voices_source_integrity_chk") {
		t.Fatalf("expected voices_source_integrity_chk error for cloned without auth_doc_hash, got: %v", err)
	}

	// 2. Cloned with snr_db < 15.0 must be rejected by voices_source_integrity_chk.
	if _, err := st.UpsertVoice(ctx, "org_alpha", Voice{
		ID:          "vc_clone_lowsnr",
		Name:        "Bad Cloned Low SNR",
		SpeakerRef:  "spk_bad_2",
		SourceKind:  "cloned",
		EngineKind:  "local_cosy",
		AuthDocHash: "sha256:abcdef0123456789",
		SNRdB:       14.9,
		Enabled:     true,
	}); err == nil || !strings.Contains(err.Error(), "voices_source_integrity_chk") {
		t.Fatalf("expected voices_source_integrity_chk error for cloned with snr_db < 15, got: %v", err)
	}

	// 3. Valid cloned voice (auth_doc_hash present AND snr_db >= 15.0) must succeed.
	cloned, err := st.UpsertVoice(ctx, "org_alpha", Voice{
		ID:            "vc_clone_ok",
		Name:          "Valid Cloned Voice",
		SpeakerRef:    "spk_clone_ok",
		Phrase:        "hello verify phrase",
		SealHash:      "seal_01",
		SNRdB:         22.5,
		Enabled:       true,
		AuthDocHash:   "sha256:valid_doc_hash_01",
		SourceKind:    "cloned",
		EngineKind:    "local_cosy",
		TargetModel:   "FunAudioLLM/Fun-CosyVoice3",
		RefWAVPath:    "/data/voices/vc_clone_ok.wav",
		RefTranscript: "hello verify phrase",
		Gender:        "female",
		Lang:          "zh-CN",
		Tags:          []string{"warm", "verified"},
		Meta:          json.RawMessage(`{"origin":"enroll"}`),
	})
	if err != nil {
		t.Fatalf("upsert valid cloned voice: %v", err)
	}
	if cloned.SourceKind != "cloned" || cloned.EngineKind != "local_cosy" || len(cloned.Tags) != 2 {
		t.Fatalf("unexpected cloned voice fields: %+v", cloned)
	}

	// 4. Preset voice without auth_doc_hash and snr_db=0 must succeed.
	preset, err := st.UpsertVoice(ctx, "org_alpha", Voice{
		ID:          "vc_preset_ok",
		Name:        "Serena",
		SpeakerRef:  "Serena",
		SourceKind:  "preset",
		EngineKind:  "local_qwen3",
		TargetModel: "Qwen/Qwen3-TTS-12Hz-1.7B-CustomVoice",
		PreviewText: "您好，请问有什么可以帮您？",
		Gender:      "female",
		Lang:        "zh-CN",
		Tags:        []string{"warm", "professional"},
		Enabled:     true,
	})
	if err != nil {
		t.Fatalf("upsert preset voice without auth_doc_hash: %v", err)
	}
	if preset.SourceKind != "preset" || preset.AuthDocHash != "" {
		t.Fatalf("unexpected preset voice: %+v", preset)
	}

	// 5. Designed voice without auth_doc_hash (with voice_prompt + ref_wav_path) must succeed.
	designed, err := st.UpsertVoice(ctx, "org_alpha", Voice{
		ID:          "vc_design_ok",
		Name:        "Custom Designed",
		SourceKind:  "designed",
		EngineKind:  "local_moss",
		TargetModel: "OpenMOSS/MOSS-VoiceGenerator",
		VoicePrompt: "gentle young female voice with clear articulation",
		PreviewText: "欢迎致电客服中心。",
		RefWAVPath:  "/data/voices/designed_01.wav",
		Gender:      "female",
		Lang:        "zh-CN",
		Tags:        []string{"gentle", "clear"},
		FallbackID:  preset.ID,
		Enabled:     true,
		Meta:        json.RawMessage(`{"design_seed":42}`),
	})
	if err != nil {
		t.Fatalf("upsert designed voice without auth_doc_hash: %v", err)
	}
	if designed.SourceKind != "designed" || designed.FallbackID != preset.ID {
		t.Fatalf("unexpected designed voice: %+v", designed)
	}

	// 6. Designed voice with empty voice_prompt must be rejected.
	if _, err := st.UpsertVoice(ctx, "org_alpha", Voice{
		ID:         "vc_design_noprompt",
		Name:       "Bad Designed",
		SpeakerRef: "spk_design_bad",
		SourceKind: "designed",
		EngineKind: "local_moss",
		Enabled:    true,
	}); err == nil || !strings.Contains(err.Error(), "voices_source_integrity_chk") {
		t.Fatalf("expected voices_source_integrity_chk error for designed without voice_prompt, got: %v", err)
	}

	// 7. GetVoice round-trip & ErrNotFound.
	got, err := st.GetVoice(ctx, "org_alpha", designed.ID)
	if err != nil {
		t.Fatalf("get designed voice: %v", err)
	}
	if got.VoicePrompt != designed.VoicePrompt || got.RefWAVPath != designed.RefWAVPath ||
		got.FallbackID != preset.ID || got.TargetModel != designed.TargetModel ||
		string(got.Meta) == "" {
		t.Fatalf("get voice mismatch: got=%+v", got)
	}
	if _, err := st.GetVoice(ctx, "org_alpha", "vc_nonexistent"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing voice, got %v", err)
	}
}

func TestAdoptPresetVoiceIdempotencyAndFallbackRanking(t *testing.T) {
	st, _ := setupRLSStore(t)
	ctx := context.Background()

	for _, tid := range []string{"org_alpha", "org_beta"} {
		if _, err := st.UpsertTenant(ctx, Tenant{
			TenantID: tid,
			Name:     "Tenant " + tid,
			Edition:  "onprem",
			Status:   "active",
		}); err != nil {
			t.Fatalf("upsert tenant %s: %v", tid, err)
		}
	}

	// AdoptPresetVoice twice for the same (tenant, engine_kind, speaker_ref) must be idempotent.
	first, err := st.AdoptPresetVoice(ctx, "org_alpha", Voice{
		Name:        "Serena",
		SpeakerRef:  "Serena",
		EngineKind:  "local_qwen3",
		TargetModel: "Qwen/Qwen3-TTS-12Hz-1.7B-CustomVoice",
		PreviewText: "您好，请问有什么可以帮您？",
		Gender:      "female",
		Lang:        "zh-CN",
		Tags:        []string{"warm", "professional"},
	})
	if err != nil {
		t.Fatalf("first adopt preset: %v", err)
	}
	if !strings.HasPrefix(first.ID, "vc_") || first.SourceKind != "preset" || !first.Enabled {
		t.Fatalf("unexpected adopted preset voice: %+v", first)
	}

	second, err := st.AdoptPresetVoice(ctx, "org_alpha", Voice{
		Name:       "Serena Duplicate",
		SpeakerRef: "Serena",
		EngineKind: "local_qwen3",
		Gender:     "female",
	})
	if err != nil {
		t.Fatalf("second adopt preset: %v", err)
	}
	if second.ID != first.ID {
		t.Fatalf("expected idempotent preset adoption returning %s, got %s", first.ID, second.ID)
	}

	// Cross-tenant adoption creates a distinct row and isolates under RLS.
	betaAdopted, err := st.AdoptPresetVoice(ctx, "org_beta", Voice{
		Name:       "Serena",
		SpeakerRef: "Serena",
		EngineKind: "local_qwen3",
		Gender:     "female",
	})
	if err != nil {
		t.Fatalf("beta adopt preset: %v", err)
	}
	if betaAdopted.ID == first.ID {
		t.Fatalf("expected distinct voice id for org_beta")
	}
	if _, err := st.GetVoice(ctx, "org_beta", first.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected RLS isolation hiding org_alpha voice from org_beta, got %v", err)
	}

	// Populate candidates for FindLocalFallbackVoice ranking on org_alpha.
	// Cloud voice (exact tags match, must be ignored by local fallback).
	if _, err := st.UpsertVoice(ctx, "org_alpha", Voice{
		ID:         "vc_cloud_01",
		Name:       "Cloud High Match",
		SpeakerRef: "doubao_zh_01",
		SourceKind: "preset",
		EngineKind: "doubao_cloud",
		Gender:     "female",
		Tags:       []string{"warm", "professional", "bilingual", "crisp"},
		Enabled:    true,
	}); err != nil {
		t.Fatalf("upsert cloud voice: %v", err)
	}
	// Disabled local voice (exact tags match, must be ignored).
	if _, err := st.UpsertVoice(ctx, "org_alpha", Voice{
		ID:         "vc_local_disabled",
		Name:       "Disabled Local",
		SpeakerRef: "cosy_disabled",
		SourceKind: "preset",
		EngineKind: "local_cosy",
		Gender:     "female",
		Tags:       []string{"warm", "professional", "bilingual", "crisp"},
		Enabled:    false,
	}); err != nil {
		t.Fatalf("upsert disabled local voice: %v", err)
	}
	// Enabled local female voice with 3 matching tags (should beat Serena's 2 tags).
	if _, err := st.UpsertVoice(ctx, "org_alpha", Voice{
		ID:         "vc_local_best_f",
		Name:       "Vivian Local",
		SpeakerRef: "Vivian",
		SourceKind: "preset",
		EngineKind: "local_moss",
		Gender:     "female",
		Tags:       []string{"warm", "professional", "bilingual"},
		Enabled:    true,
	}); err != nil {
		t.Fatalf("upsert best female local voice: %v", err)
	}
	// Enabled local male voice.
	if _, err := st.UpsertVoice(ctx, "org_alpha", Voice{
		ID:         "vc_local_male",
		Name:       "Uncle_Fu",
		SpeakerRef: "Uncle_Fu",
		SourceKind: "preset",
		EngineKind: "local_qwen3",
		Gender:     "male",
		Tags:       []string{"calm", "steady"},
		Enabled:    true,
	}); err != nil {
		t.Fatalf("upsert male local voice: %v", err)
	}

	bestF, ok, err := st.FindLocalFallbackVoice(ctx, "org_alpha", "female", []string{"warm", "professional", "bilingual"})
	if err != nil {
		t.Fatalf("find local fallback female: %v", err)
	}
	if !ok || bestF.ID != "vc_local_best_f" {
		t.Fatalf("expected vc_local_best_f (3 tag matches), got ok=%v id=%s", ok, bestF.ID)
	}

	bestM, ok, err := st.FindLocalFallbackVoice(ctx, "org_alpha", "male", []string{"steady"})
	if err != nil {
		t.Fatalf("find local fallback male: %v", err)
	}
	if !ok || bestM.ID != "vc_local_male" {
		t.Fatalf("expected vc_local_male, got ok=%v id=%s", ok, bestM.ID)
	}

	_, okNeutral, err := st.FindLocalFallbackVoice(ctx, "org_alpha", "neutral", []string{"warm"})
	if err != nil {
		t.Fatalf("find local fallback neutral: %v", err)
	}
	if okNeutral {
		t.Fatalf("expected no neutral local voice match")
	}

	firstEnabled, ok, err := st.FindFirstEnabledVoice(ctx, "org_alpha")
	if err != nil {
		t.Fatalf("find first enabled voice: %v", err)
	}
	if !ok || !firstEnabled.Enabled {
		t.Fatalf("expected enabled voice for org_alpha, got ok=%v voice=%+v", ok, firstEnabled)
	}

	list, err := st.ListVoices(ctx, "org_alpha")
	if err != nil {
		t.Fatalf("list voices: %v", err)
	}
	if len(list) != 5 {
		t.Fatalf("expected 5 voices in org_alpha, got %d", len(list))
	}
}

func TestVoiceHub10Engines14ProtocolsAndFallbackRefs(t *testing.T) {
	st, _ := setupRLSStore(t)
	ctx := context.Background()

	if _, err := st.UpsertTenant(ctx, Tenant{
		TenantID: "org_alpha",
		Name:     "Alpha Voice Hub",
		Edition:  "onprem",
		Status:   "active",
	}); err != nil {
		t.Fatalf("upsert tenant: %v", err)
	}

	// 1. Verify all 10 voices.engine_kind values are accepted.
	engines := []string{
		"local_cosy",
		"local_qwen3",
		"local_moss",
		"local_ming",
		"local_voxcpm",
		"openai_tts",
		"moss_cloud",
		"doubao_cloud",
		"bailian_cloud",
		"minimax_cloud",
	}
	for i, eng := range engines {
		v, err := st.UpsertVoice(ctx, "org_alpha", Voice{
			ID:         "vc_eng_" + eng,
			Name:       "Voice " + eng,
			SpeakerRef: "spk_" + eng,
			SourceKind: "preset",
			EngineKind: eng,
			Gender:     "female",
			Lang:       "zh-CN",
			Tags:       []string{"hub_common"},
			Enabled:    true,
			Meta:       json.RawMessage(`{"idx":` + string(rune('0'+i)) + `}`),
		})
		if err != nil {
			t.Fatalf("upsert voice engine %s: %v", eng, err)
		}
		if v.EngineKind != eng {
			t.Fatalf("engine mismatch: got %q want %q", v.EngineKind, eng)
		}
	}

	// Invalid engine_kind must be rejected by voices_engine_kind_chk.
	if _, err := st.UpsertVoice(ctx, "org_alpha", Voice{
		ID:         "vc_eng_invalid",
		Name:       "Bad Engine",
		SpeakerRef: "spk_bad",
		SourceKind: "preset",
		EngineKind: "unknown_engine",
		Enabled:    true,
	}); err == nil || !strings.Contains(err.Error(), "voices_engine_kind_chk") {
		t.Fatalf("expected voices_engine_kind_chk error, got: %v", err)
	}

	// 2. Verify all 15 provider_creds.protocol values are accepted.
	protocols := []struct {
		cat  string
		prot string
	}{
		{"chat", "openai_compat"},
		{"chat", "anthropic_compat"},
		{"chat", "strata_local"},
		{"realtime", "doubao_rt"},
		{"realtime", "bailian_rt"},
		{"realtime", "moss_live"},
		{"tts", "minimax_tts"},
		{"asr", "local_asr"},
		{"tts", "local_tts"},
		{"tts", "local_qwen3"},
		{"tts", "local_moss"},
		{"tts", "local_ming"},
		{"tts", "local_voxcpm"},
		{"tts", "openai_tts"},
		{"realtime", ProtocolLocalOmni},
	}
	for _, p := range protocols {
		cred, err := st.UpsertProviderCred(ctx, "org_alpha", ProviderCred{
			ID:         "prc_" + p.prot,
			Category:   p.cat,
			Protocol:   p.prot,
			Name:       "Cred " + p.prot,
			BaseURL:    "http://127.0.0.1:8006",
			AuthScheme: "none",
			ManagedBy:  "tenant",
			Priority:   1,
			Enabled:    true,
		}, "tenant_admin")
		if err != nil {
			t.Fatalf("upsert provider_cred protocol %s: %v", p.prot, err)
		}
		if cred.Protocol != p.prot {
			t.Fatalf("protocol mismatch: got %q want %q", cred.Protocol, p.prot)
		}
	}

	// Invalid protocol must be rejected by provider_creds_protocol_chk.
	if _, err := st.UpsertProviderCred(ctx, "org_alpha", ProviderCred{
		ID:         "prc_bad_proto",
		Category:   "tts",
		Protocol:   "bad_proto",
		Name:       "Bad Cred",
		BaseURL:    "http://127.0.0.1:8006",
		AuthScheme: "none",
		ManagedBy:  "tenant",
		Priority:   1,
		Enabled:    true,
	}, "tenant_admin"); err == nil || !strings.Contains(err.Error(), "provider_creds_protocol_chk") {
		t.Fatalf("expected provider_creds_protocol_chk error, got: %v", err)
	}

	// 3. Verify 5-engine + openai_tts local fallback ranking on tied tags:
	//    local_voxcpm > local_ming > local_qwen3 > local_moss > local_cosy > openai_tts.
	rankOrder := []string{
		"local_voxcpm",
		"local_ming",
		"local_qwen3",
		"local_moss",
		"local_cosy",
		"openai_tts",
	}
	for _, wantEng := range rankOrder {
		got, ok, err := st.FindLocalFallbackVoice(ctx, "org_alpha", "female", []string{"hub_common"})
		if err != nil {
			t.Fatalf("find fallback expecting %s: %v", wantEng, err)
		}
		if !ok || got.EngineKind != wantEng {
			t.Fatalf("expected fallback engine %s, got ok=%v eng=%s id=%s", wantEng, ok, got.EngineKind, got.ID)
		}
		// Disable the winning voice to verify the next local engine in rank order takes over.
		got.Enabled = false
		if _, err := st.UpsertVoice(ctx, "org_alpha", got); err != nil {
			t.Fatalf("disable %s: %v", got.ID, err)
		}
	}
	// After all 6 local-capable voices are disabled, only cloud voices remain so fallback must return false.
	if _, ok, err := st.FindLocalFallbackVoice(ctx, "org_alpha", "female", []string{"hub_common"}); err != nil || ok {
		t.Fatalf("expected no local fallback after disabling all local engines, got ok=%v err=%v", ok, err)
	}

	// 4. Verify ListVoicesWithRouteRefs and FindVoiceRefs (active routes + speech_cfg; disabled route excluded).
	if _, err := st.BindRoute(ctx, "org_alpha", Route{
		ID:        "rt_active_1",
		Code:      "hotline_main",
		Name:      "总机热线",
		Direction: "inbound",
		DID:       "4001001001",
		VoiceID:   "vc_eng_local_voxcpm",
		Enabled:   true,
	}); err != nil {
		t.Fatalf("bind active route: %v", err)
	}
	if _, err := st.BindRoute(ctx, "org_alpha", Route{
		ID:        "rt_disabled_1",
		Code:      "hotline_off",
		Name:      "停用热线",
		Direction: "inbound",
		DID:       "4001001002",
		VoiceID:   "vc_eng_local_voxcpm",
		Enabled:   false,
	}); err != nil {
		t.Fatalf("bind disabled route: %v", err)
	}
	if _, err := st.UpsertSpeechCfg(ctx, "org_alpha", SpeechCfg{
		ID:        "sp_default",
		Code:      "default",
		Name:      "默认语音方案",
		IsDefault: true,
		ASRKind:   "local_asr",
		ASRURL:    "http://127.0.0.1:8001",
		TTSKind:   "local_voxcpm",
		TTSURL:    "http://127.0.0.1:8006",
		VoiceID:   "vc_eng_local_voxcpm",
	}); err != nil {
		t.Fatalf("upsert speech_cfg: %v", err)
	}

	rNames, sNames, err := st.FindVoiceRefs(ctx, "org_alpha", "vc_eng_local_voxcpm")
	if err != nil {
		t.Fatalf("find voice refs: %v", err)
	}
	if len(rNames) != 1 || rNames[0] != "总机热线" {
		t.Fatalf("unexpected route refs: %v", rNames)
	}
	if len(sNames) != 1 || sNames[0] != "默认语音方案" {
		t.Fatalf("unexpected speech refs: %v", sNames)
	}

	withRefs, err := st.ListVoicesWithRouteRefs(ctx, "org_alpha")
	if err != nil {
		t.Fatalf("list voices with refs: %v", err)
	}
	var foundRef bool
	for _, item := range withRefs {
		if item.ID == "vc_eng_local_voxcpm" {
			foundRef = true
			if len(item.RouteNames) != 1 || item.RouteNames[0] != "总机热线" || len(item.SpeechNames) != 1 || item.SpeechNames[0] != "默认语音方案" {
				t.Fatalf("unexpected VoiceWithRefs: %+v", item)
			}
		}
	}
	if !foundRef {
		t.Fatalf("expected vc_eng_local_voxcpm in ListVoicesWithRouteRefs")
	}
}
