package api

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"tone/internal/seal"
	"tone/internal/speech"
	"tone/internal/store"
)

func mintVoiceStudioSession(t *testing.T, p *Portal, st *store.Store, kv *MemKV, tenantID, login string) (string, *ecdsa.PrivateKey, string) {
	ctx := context.Background()
	pwdHash, err := p.auth.HashPassword("VoiceStudio#2026")
	if err != nil {
		t.Fatalf("hash pwd: %v", err)
	}
	if _, err := st.CreateUser(ctx, tenantID, store.User{
		Login:         login,
		Email:         login + "@example.com",
		Name:          "Voice Admin " + login,
		PwdHash:       pwdHash,
		Role:          "org_admin",
		MustChangePwd: false,
	}); err != nil {
		t.Fatalf("CreateUser(%s): %v", tenantID, err)
	}
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("gen ecdsa: %v", err)
	}
	pubDER, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		t.Fatalf("marshal pubDER: %v", err)
	}
	fpSum := sha256.Sum256(pubDER)
	fpHex := hex.EncodeToString(fpSum[:])
	chSig := signChallengeDER(t, priv, tenantID+"|"+login+"|"+fpHex)
	rrLogin := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/auth/login", "", nil, "", map[string]any{
		"tenant_code":        tenantID,
		"login":              login,
		"password":           "VoiceStudio#2026",
		"client_mode":        "web_session",
		"device_pub_der_b64": base64.StdEncoding.EncodeToString(pubDER),
		"fp_sha256_hex":      fpHex,
		"challenge_sig_b64":  chSig,
	}, nil)
	if rrLogin.Code != http.StatusOK {
		t.Fatalf("login(%s/%s) status=%d body=%s", tenantID, login, rrLogin.Code, rrLogin.Body.String())
	}
	var loginResp struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(rrLogin.Body.Bytes(), &loginResp); err != nil {
		t.Fatalf("decode login(%s): %v", tenantID, err)
	}
	cid := "ws_vs_" + tenantID
	if cl, cErr := p.auth.VerifyJWT(ctx, loginResp.AccessToken); cErr == nil {
		_ = kv.Set(ctx, "tone:wss_grace:"+cl.TID+":"+cl.UID+":"+cl.DID, cid+"|", 60*time.Second)
	}
	return loginResp.AccessToken, priv, cid
}

func assertBCH51Watermark(t *testing.T, p *Portal, wavBytes []byte, tenantID, subject string) {
	pcm, sr, err := speech.DecodeMonoWAV(wavBytes)
	if err != nil {
		t.Fatalf("DecodeMonoWAV: %v (len=%d)", err, len(wavBytes))
	}
	if sr != seal.SampleRate8k {
		t.Fatalf("watermarked preview sample rate = %d, want %d", sr, seal.SampleRate8k)
	}
	if len(pcm) < seal.SampleRate8k {
		t.Fatalf("watermarked preview samples = %d, want >= %d", len(pcm), seal.SampleRate8k)
	}
	wantTag16 := voiceTenantTag16(tenantID)
	wantWM32 := voicePreviewWMTag32(tenantID, subject)
	_, gotTag16, gotWM32, _, err := seal.ExtractLeftQIM(pcm[:seal.SampleRate8k], p.voicePreviewQIMKey(), wantTag16)
	if err != nil {
		t.Fatalf("ExtractLeftQIM failed: %v", err)
	}
	if gotTag16 != wantTag16 {
		t.Fatalf("extracted tenantTag16 = %#x, want %#x", gotTag16, wantTag16)
	}
	if gotWM32 != wantWM32 {
		t.Fatalf("extracted wmTag32 = %d, want %d", gotWM32, wantWM32)
	}
}

func buildTestVoiceWAV(sampleRate int, freq float64) []byte {
	n := (sampleRate * 12) / 10
	pcm := make([]int16, n)
	for i := 0; i < n; i++ {
		t := float64(i) / float64(sampleRate)
		pcm[i] = int16(math.Round(7000.0 * math.Sin(2.0*math.Pi*freq*t)))
	}
	return speech.EncodeMonoWAV(pcm, sampleRate)
}

func TestVoiceStudioFullFlowAndWatermark(t *testing.T) {
	st := openBizTestStore(t)
	dsn := strings.TrimSpace(os.Getenv("TONE_TEST_PG_DSN"))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	wav24k := buildTestVoiceWAV(24000, 320.0)
	var qwen3Hits atomic.Int32
	qwen3Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		qwen3Hits.Add(1)
		switch r.URL.Path {
		case "/v1/voices":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"voices":[{"id":"Serena","name":"Serena"},{"id":"Vivian","name":"Vivian"}]}`))
		case "/v1/audio/speech", "/v1/audio/speech/clone":
			w.Header().Set("Content-Type", "audio/wav")
			_, _ = w.Write(wav24k)
		case "/v1/voice-design":
			var req struct {
				Candidates int `json:"candidates"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.Candidates <= 0 {
				req.Candidates = 1
			}
			cands := make([]map[string]any, 0, req.Candidates)
			b64 := base64.StdEncoding.EncodeToString(wav24k)
			for i := 0; i < req.Candidates; i++ {
				cands = append(cands, map[string]any{
					"index":       i,
					"wav_b64":     b64,
					"sample_rate": 24000,
				})
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"candidates": cands})
		default:
			http.NotFound(w, r)
		}
	}))
	defer qwen3Srv.Close()
	t.Setenv("TONE_QWEN3_TTS_URL", qwen3Srv.URL)

	adminPool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("open admin pool: %v", err)
	}
	defer adminPool.Close()

	tenantA := "t_vs_a"
	tenantB := "t_vs_b"
	for _, tid := range []string{tenantA, tenantB} {
		for _, tbl := range []string{"records", "utterances", "calls", "routes", "kb_chunks", "kb_docs", "speech_cfg", "entries", "voices", "schedules", "resources", "schemas", "devices", "licenses", "users", "provider_creds"} {
			if _, dErr := adminPool.Exec(ctx, "DELETE FROM "+tbl+" WHERE tenant_id = $1", tid); dErr != nil {
				t.Fatalf("cleanup %s for %s: %v", tbl, tid, dErr)
			}
		}
		if _, uErr := adminPool.Exec(ctx, `
			INSERT INTO tenants (tenant_id, name, status, balance_micros, dek_wrap)
			VALUES ($1, $2, 'active', 50000000, NULL)
			ON CONFLICT (tenant_id) DO UPDATE SET balance_micros = 50000000, dek_wrap = NULL
		`, tid, "Voice Studio Tenant "+tid); uErr != nil {
			t.Fatalf("ensure tenant %s: %v", tid, uErr)
		}
	}

	vault, err := seal.EnsureOrLoadVault(filepath.Join(t.TempDir(), "seal_secret"))
	if err != nil {
		t.Fatalf("EnsureOrLoadVault: %v", err)
	}
	kv := NewMemKV(time.Now)
	audioDir := t.TempDir()
	voiceVault := NewVoiceVault()
	voiceVault.SetTenantKey(tenantA, "scoped-vs-key-a")

	p, err := NewPortal(Config{
		Edition:      EditionCloud,
		Vault:        vault,
		Store:        st,
		KV:           kv,
		AudioBaseDir: audioDir,
		RunnerSecret: "runner-vs-secret",
		VoiceVault:   voiceVault,
	})
	if err != nil {
		t.Fatalf("NewPortal: %v", err)
	}
	defer p.Hub().Close()

	tokA, privA, cidA := mintVoiceStudioSession(t, p, st, kv, tenantA, "vs_admin_a")
	tokB, privB, cidB := mintVoiceStudioSession(t, p, st, kv, tenantB, "vs_admin_b")

	// 1. GET /api/v1/voices/catalog?engine=all&gender=female
	rrCat := doJSONReq(t, p.Handler(), http.MethodGet, "/api/v1/voices/catalog?engine=all&gender=female", tokA, privA, cidA, nil, nil)
	if rrCat.Code != http.StatusOK {
		t.Fatalf("catalog status=%d body=%s", rrCat.Code, rrCat.Body.String())
	}
	var catResp struct {
		Voices []speech.VoiceCatalogItem `json:"voices"`
		OnPrem bool                      `json:"onprem"`
	}
	if err := json.Unmarshal(rrCat.Body.Bytes(), &catResp); err != nil {
		t.Fatalf("decode catalog: %v", err)
	}
	if catResp.OnPrem || len(catResp.Voices) < 6 {
		t.Fatalf("unexpected catalog response: onprem=%v count=%d", catResp.OnPrem, len(catResp.Voices))
	}
	hasLocal, hasCloud := false, false
	for _, it := range catResp.Voices {
		if it.Gender != "female" {
			t.Fatalf("expected gender=female filter, got %+v", it)
		}
		if it.EngineKind == "local_qwen3" {
			hasLocal = true
		}
		if it.EngineKind == "bailian_cloud" {
			hasCloud = true
		}
	}
	if !hasLocal || !hasCloud {
		t.Fatalf("expected both local and cloud voices in cloud edition catalog (local=%v cloud=%v)", hasLocal, hasCloud)
	}

	// 2. POST /api/v1/voices/catalog/preview + 51-bit BCH watermark verification
	rrPrev := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/voices/catalog/preview", tokA, privA, cidA, map[string]any{
		"engine_kind": "local_qwen3",
		"speaker_ref": "Serena",
		"text":        "您好，这里是智能语音坐席音色试听。",
	}, nil)
	if rrPrev.Code != http.StatusOK {
		t.Fatalf("catalog preview status=%d body=%s", rrPrev.Code, rrPrev.Body.String())
	}
	if ct := rrPrev.Header().Get("Content-Type"); ct != "audio/wav" {
		t.Fatalf("Content-Type = %q, want audio/wav", ct)
	}
	assertBCH51Watermark(t, p, rrPrev.Body.Bytes(), tenantA, "local_qwen3:Serena")

	// Exceeding 120 chars must be rejected with 400.
	rrTooLong := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/voices/catalog/preview", tokA, privA, cidA, map[string]any{
		"engine_kind": "local_qwen3",
		"speaker_ref": "Serena",
		"text":        strings.Repeat("测试", 65),
	}, nil)
	if rrTooLong.Code != http.StatusBadRequest {
		t.Fatalf("long preview text status=%d, want 400", rrTooLong.Code)
	}

	// 3. POST /api/v1/voices/adopt-preset idempotency (no auth_doc_hash required)
	rrAdopt1 := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/voices/adopt-preset", tokA, privA, cidA, map[string]any{
		"engine_kind": "local_qwen3",
		"speaker_ref": "Serena",
	}, nil)
	if rrAdopt1.Code != http.StatusOK {
		t.Fatalf("adopt-preset #1 status=%d body=%s", rrAdopt1.Code, rrAdopt1.Body.String())
	}
	var adopted1 store.Voice
	if err := json.Unmarshal(rrAdopt1.Body.Bytes(), &adopted1); err != nil {
		t.Fatalf("decode adopt #1: %v", err)
	}
	if !strings.HasPrefix(adopted1.ID, "vc_") || adopted1.SourceKind != "preset" || adopted1.AuthDocHash != "" {
		t.Fatalf("unexpected adopted voice: %+v", adopted1)
	}

	rrAdopt2 := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/voices/adopt-preset", tokA, privA, cidA, map[string]any{
		"engine_kind": "local_qwen3",
		"speaker_ref": "Serena",
	}, nil)
	if rrAdopt2.Code != http.StatusOK {
		t.Fatalf("adopt-preset #2 status=%d body=%s", rrAdopt2.Code, rrAdopt2.Body.String())
	}
	var adopted2 store.Voice
	if err := json.Unmarshal(rrAdopt2.Body.Bytes(), &adopted2); err != nil {
		t.Fatalf("decode adopt #2: %v", err)
	}
	if adopted2.ID != adopted1.ID {
		t.Fatalf("adopt-preset not idempotent: #1=%s #2=%s", adopted1.ID, adopted2.ID)
	}

	// Catalog must now mark Serena with adopted_voice_id == adopted1.ID
	rrCatAfter := doJSONReq(t, p.Handler(), http.MethodGet, "/api/v1/voices/catalog?engine=local_qwen3", tokA, privA, cidA, nil, nil)
	if rrCatAfter.Code != http.StatusOK {
		t.Fatalf("catalog after adopt status=%d", rrCatAfter.Code)
	}
	var catAfter struct {
		Voices []speech.VoiceCatalogItem `json:"voices"`
	}
	_ = json.Unmarshal(rrCatAfter.Body.Bytes(), &catAfter)
	foundAdopted := false
	for _, it := range catAfter.Voices {
		if it.SpeakerRef == "Serena" && it.AdoptedVoiceID == adopted1.ID {
			foundAdopted = true
			break
		}
	}
	if !foundAdopted {
		t.Fatalf("expected catalog to mark Serena adopted_voice_id=%s", adopted1.ID)
	}

	// 4. POST /api/v1/voices/design guardrails (celebrity impersonation + path traversal)
	rrCeleb := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/voices/design", tokA, privA, cidA, map[string]any{
		"engine_kind":  "local_qwen3",
		"voice_prompt": "模仿马斯克沉稳低沉的英文男声语气",
		"preview_text": "您好，这是语音设计试听测试。",
		"candidates":   1,
	}, nil)
	if rrCeleb.Code != http.StatusBadRequest {
		t.Fatalf("celebrity impersonation status=%d, want 400 (body=%s)", rrCeleb.Code, rrCeleb.Body.String())
	}

	rrTrav := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/voices/design", tokA, privA, cidA, map[string]any{
		"engine_kind":  "local_qwen3",
		"voice_prompt": "清晰温暖女声 ../etc/passwd 语速适中",
		"preview_text": "您好，这是语音设计试听测试。",
		"candidates":   1,
	}, nil)
	if rrTrav.Code != http.StatusBadRequest {
		t.Fatalf("path traversal prompt status=%d, want 400", rrTrav.Code)
	}

	// Valid design request -> transient pool + watermarked preview_wav_b64
	rrDesign := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/voices/design", tokA, privA, cidA, map[string]any{
		"engine_kind":  "local_qwen3",
		"voice_prompt": "三十岁左右知性温和女声，语速适中吐字清晰，亲切自然",
		"preview_text": "您好，欢迎致电智能客户服务中心，请问有什么可以帮您？",
		"gender":       "female",
		"lang":         "zh-CN",
		"candidates":   2,
	}, nil)
	if rrDesign.Code != http.StatusOK {
		t.Fatalf("design status=%d body=%s", rrDesign.Code, rrDesign.Body.String())
	}
	var designResp struct {
		DesignToken  string                  `json:"design_token"`
		EngineKind   string                  `json:"engine_kind"`
		ExpiresInSec int                     `json:"expires_in_sec"`
		Candidates   []voiceDesignPublicCand `json:"candidates"`
	}
	if err := json.Unmarshal(rrDesign.Body.Bytes(), &designResp); err != nil {
		t.Fatalf("decode design resp: %v", err)
	}
	if !strings.HasPrefix(designResp.DesignToken, "vd_") || designResp.ExpiresInSec != 900 || len(designResp.Candidates) != 2 {
		t.Fatalf("unexpected design resp: %+v", designResp)
	}
	cand0WAV, err := base64.StdEncoding.DecodeString(designResp.Candidates[0].PreviewWAVB64)
	if err != nil {
		t.Fatalf("decode candidate 0 wav: %v", err)
	}
	assertBCH51Watermark(t, p, cand0WAV, tenantA, designResp.DesignToken+":0")

	// 5. Cross-tenant design_token isolation: Tenant B CANNOT commit Tenant A's token!
	rrCross := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/voices/design/commit", tokB, privB, cidB, map[string]any{
		"design_token":    designResp.DesignToken,
		"candidate_index": 0,
		"name":            "窃取音色",
	}, nil)
	if rrCross.Code != http.StatusNotFound && rrCross.Code != http.StatusForbidden {
		t.Fatalf("cross-tenant design commit status=%d, want 404/403 (body=%s)", rrCross.Code, rrCross.Body.String())
	}

	// Tenant A commits design_token -> persists designed voice + ref wav + audit, destroys token
	rrCommit := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/voices/design/commit", tokA, privA, cidA, map[string]any{
		"design_token":    designResp.DesignToken,
		"candidate_index": 1,
		"name":            "知性客服定制女声",
		"tags":            []string{"客服", "知性"},
	}, nil)
	if rrCommit.Code != http.StatusOK {
		t.Fatalf("design commit status=%d body=%s", rrCommit.Code, rrCommit.Body.String())
	}
	var committed store.Voice
	if err := json.Unmarshal(rrCommit.Body.Bytes(), &committed); err != nil {
		t.Fatalf("decode commit resp: %v", err)
	}
	if !strings.HasPrefix(committed.ID, "vc_") || committed.SourceKind != "designed" || committed.RefWAVPath == "" || committed.SealHash == "" {
		t.Fatalf("unexpected committed voice: %+v", committed)
	}
	if _, statErr := os.Stat(committed.RefWAVPath); statErr != nil {
		t.Fatalf("expected committed ref wav on disk at %s: %v", committed.RefWAVPath, statErr)
	}

	// Re-committing consumed design_token must fail with 404.
	rrReplay := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/voices/design/commit", tokA, privA, cidA, map[string]any{
		"design_token":    designResp.DesignToken,
		"candidate_index": 1,
		"name":            "重复提交",
	}, nil)
	if rrReplay.Code != http.StatusNotFound {
		t.Fatalf("replayed design commit status=%d, want 404", rrReplay.Code)
	}

	// 6. Upgraded POST /api/v1/voices/{id}/preview with VoiceResolver + 51-bit BCH watermark
	rrVoicePrev := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/voices/"+committed.ID+"/preview", tokA, privA, cidA, map[string]any{
		"text": "您好，这是已固化设计音色的试听。",
	}, nil)
	if rrVoicePrev.Code != http.StatusOK {
		t.Fatalf("voice/{id}/preview status=%d body=%s", rrVoicePrev.Code, rrVoicePrev.Body.String())
	}
	assertBCH51Watermark(t, p, rrVoicePrev.Body.Bytes(), tenantA, committed.ID)

	// 7. Onboarding quick-route: default preset voice + honoring explicit voice_id from Step 3
	rrQuickDefault := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/onboarding/quick-route", tokA, privA, cidA, map[string]any{
		"template": "cs_callback",
	}, nil)
	if rrQuickDefault.Code != http.StatusOK {
		t.Fatalf("quick-route default status=%d body=%s", rrQuickDefault.Code, rrQuickDefault.Body.String())
	}
	var quickDefResp struct {
		Voice store.Voice `json:"voice"`
		Route store.Route `json:"route"`
	}
	_ = json.Unmarshal(rrQuickDefault.Body.Bytes(), &quickDefResp)
	if quickDefResp.Voice.SourceKind != "preset" {
		t.Fatalf("quick-route default voice source_kind=%q, want preset", quickDefResp.Voice.SourceKind)
	}

	rrQuickCustom := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/onboarding/quick-route", tokA, privA, cidA, map[string]any{
		"template": "gov_hotline",
		"voice_id": adopted1.ID,
	}, nil)
	if rrQuickCustom.Code != http.StatusOK {
		t.Fatalf("quick-route custom voice status=%d body=%s", rrQuickCustom.Code, rrQuickCustom.Body.String())
	}
	var quickCustResp struct {
		Voice     store.Voice     `json:"voice"`
		SpeechCfg store.SpeechCfg `json:"speech_cfg"`
		Route     store.Route     `json:"route"`
	}
	_ = json.Unmarshal(rrQuickCustom.Body.Bytes(), &quickCustResp)
	if quickCustResp.Voice.ID != adopted1.ID || quickCustResp.Route.VoiceID != adopted1.ID || quickCustResp.SpeechCfg.VoiceID != adopted1.ID {
		t.Fatalf("quick-route did not honor voice_id=%s: voice=%s route=%s speech=%s", adopted1.ID, quickCustResp.Voice.ID, quickCustResp.Route.VoiceID, quickCustResp.SpeechCfg.VoiceID)
	}

	// 8. Proxy :18080/v1/voice/dispatch resolves vc_xxx -> real SpeakerRef/TargetModel
	rrDisp := httptest.NewRecorder()
	reqDisp := httptest.NewRequest(http.MethodPost, "/v1/voice/dispatch", strings.NewReader(`{"tenant_id":"`+tenantA+`","call_id":"call-vs-1","route_id":"`+quickCustResp.Route.ID+`","strict_cascade":true}`))
	reqDisp.Header.Set("Content-Type", "application/json")
	reqDisp.Header.Set("X-Tone-Runner-Token", "runner-vs-secret")
	p.ProxyHandler().ServeHTTP(rrDisp, reqDisp)
	if rrDisp.Code != http.StatusOK {
		t.Fatalf("voice dispatch status=%d body=%s", rrDisp.Code, rrDisp.Body.String())
	}
	var dispResp struct {
		VoiceID     string `json:"voice_id"`
		SpeakerRef  string `json:"speaker_ref"`
		TargetModel string `json:"target_model"`
	}
	if err := json.Unmarshal(rrDisp.Body.Bytes(), &dispResp); err != nil {
		t.Fatalf("decode dispatch resp: %v", err)
	}
	if dispResp.VoiceID != "Serena" || dispResp.SpeakerRef != "Serena" || strings.HasPrefix(dispResp.VoiceID, "vc_") {
		t.Fatalf("expected dispatch to resolve vc_xxx -> Serena, got %+v", dispResp)
	}

	// 9. Verify resolveCloudVoiceCred decrypts sealed provider_creds with Kind "cred:<category>"
	dekWrap, err := vault.EnsureTenantDEKWrap(ctx, st, tenantA)
	if err != nil {
		t.Fatalf("EnsureTenantDEKWrap: %v", err)
	}
	sealedKey, err := vault.SealSecret(dekWrap, seal.CredAAD{
		TenantID:  tenantA,
		Kind:      "cred:tts",
		ManagedBy: "tenant",
		RecordID:  "pc_bailian_vs",
	}, []byte("sk-bailian-sealed-test-key"))
	if err != nil {
		t.Fatalf("SealSecret: %v", err)
	}
	if _, cErr := st.UpsertProviderCred(ctx, tenantA, store.ProviderCred{
		ID:         "pc_bailian_vs",
		Category:   "tts",
		Protocol:   "bailian_rt",
		Name:       "Bailian TTS Test",
		BaseURL:    "https://dashscope.aliyuncs.com",
		ModelName:  "cosyvoice-v2",
		AuthScheme: "bearer",
		SecretEnc:  sealedKey,
		SecretHint: seal.SecretHint("sk-bailian-sealed-test-key"),
		ManagedBy:  "tenant",
		Priority:   1,
		IsDefault:  true,
		Enabled:    true,
	}, "org_admin"); cErr != nil {
		t.Fatalf("UpsertProviderCred: %v", cErr)
	}
	decCred := p.resolveCloudVoiceCred(ctx, tenantA, "bailian_cloud")
	if decCred == nil || decCred.APIKey != "sk-bailian-sealed-test-key" {
		t.Fatalf("resolveCloudVoiceCred failed to decrypt sealed cred: %+v", decCred)
	}

	// 10. Catalog preview rate limit: 15 req/min per tenant (16th call -> 429)
	for i := 0; i < 16; i++ {
		rrRL := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/voices/catalog/preview", tokB, privB, cidB, map[string]any{
			"engine_kind": "local_qwen3",
			"speaker_ref": "Vivian",
			"text":        "限流测试音频。",
		}, nil)
		if i < 15 && rrRL.Code != http.StatusOK {
			t.Fatalf("preview #%d status=%d, want 200", i+1, rrRL.Code)
		}
		if i == 15 {
			if rrRL.Code != http.StatusTooManyRequests {
				t.Fatalf("preview #16 status=%d, want 429", rrRL.Code)
			}
			if code, _ := decodeErrCode(t, rrRL); code != errCodeRateLimited {
				t.Fatalf("preview #16 code=%q, want %s", code, errCodeRateLimited)
			}
		}
	}
}

func TestVoicesOnPremCloudBlockZeroHTTP(t *testing.T) {
	st := openBizTestStore(t)
	dsn := strings.TrimSpace(os.Getenv("TONE_TEST_PG_DSN"))
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	adminPool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("open admin pool: %v", err)
	}
	defer adminPool.Close()

	tid := "t_vs_onprem"
	for _, tbl := range []string{"devices", "users", "voices", "provider_creds"} {
		_, _ = adminPool.Exec(ctx, "DELETE FROM "+tbl+" WHERE tenant_id = $1", tid)
	}
	if _, uErr := adminPool.Exec(ctx, `INSERT INTO tenants (tenant_id, name, status) VALUES ($1, 'OnPrem Test', 'active') ON CONFLICT (tenant_id) DO NOTHING`, tid); uErr != nil {
		t.Fatalf("ensure tenant %s: %v", tid, uErr)
	}

	var cloudHits atomic.Int32
	cloudSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cloudHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer cloudSrv.Close()

	vault, err := seal.EnsureOrLoadVault(filepath.Join(t.TempDir(), "seal_secret"))
	if err != nil {
		t.Fatalf("EnsureOrLoadVault: %v", err)
	}
	kv := NewMemKV(time.Now)

	// Test both Edition=onprem and TONE_NET_MODE=onprem with Edition=cloud
	cases := []struct {
		name    string
		edition string
		netMode string
	}{
		{name: "edition_onprem", edition: EditionOnPrem, netMode: ""},
		{name: "env_tone_net_mode_onprem", edition: EditionCloud, netMode: "onprem"},
	}

	for idx, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TONE_NET_MODE", tc.netMode)
			p, pErr := NewPortal(Config{
				Edition: tc.edition,
				Vault:   vault,
				Store:   st,
				KV:      kv,
			})
			if pErr != nil {
				t.Fatalf("NewPortal: %v", pErr)
			}
			p.netPolicy.AllowLoopback = true
			defer p.Hub().Close()

			tok, priv, cid := mintVoiceStudioSession(t, p, st, kv, tid, "onprem_admin_"+string(rune('a'+idx)))

			// 1. GET /api/v1/voices/catalog?engine=bailian_cloud -> 403 cloud_blocked_onprem
			rrCat := doJSONReq(t, p.Handler(), http.MethodGet, "/api/v1/voices/catalog?engine=bailian_cloud", tok, priv, cid, nil, nil)
			if rrCat.Code != http.StatusForbidden {
				t.Fatalf("onprem cloud catalog status=%d, want 403", rrCat.Code)
			}
			if code, _ := decodeErrCode(t, rrCat); code != errCodeCloudBlockedOnPrem {
				t.Fatalf("onprem cloud catalog code=%q, want %s", code, errCodeCloudBlockedOnPrem)
			}

			// 2. GET /api/v1/voices/catalog?engine=all -> 200 with ONLY local engines
			rrAll := doJSONReq(t, p.Handler(), http.MethodGet, "/api/v1/voices/catalog?engine=all", tok, priv, cid, nil, nil)
			if rrAll.Code != http.StatusOK {
				t.Fatalf("onprem all catalog status=%d", rrAll.Code)
			}
			var allResp struct {
				Voices []speech.VoiceCatalogItem `json:"voices"`
				OnPrem bool                      `json:"onprem"`
			}
			_ = json.Unmarshal(rrAll.Body.Bytes(), &allResp)
			if !allResp.OnPrem {
				t.Fatalf("expected onprem=true")
			}
			for _, v := range allResp.Voices {
				if isCloudVoiceEngine(v.EngineKind) {
					t.Fatalf("cloud voice %+v leaked in onprem catalog", v)
				}
			}

			// 3. POST /api/v1/voices/catalog/preview with doubao_cloud -> 403 cloud_blocked_onprem
			rrPrev := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/voices/catalog/preview", tok, priv, cid, map[string]any{
				"engine_kind": "doubao_cloud",
				"speaker_ref": "zh_female_cancan_mars_bigtts",
				"text":        "离线阻断测试。",
			}, nil)
			if rrPrev.Code != http.StatusForbidden {
				t.Fatalf("onprem cloud preview status=%d, want 403", rrPrev.Code)
			}
			if code, _ := decodeErrCode(t, rrPrev); code != errCodeCloudBlockedOnPrem {
				t.Fatalf("onprem cloud preview code=%q, want %s", code, errCodeCloudBlockedOnPrem)
			}

			// 4. POST /api/v1/voices/design with moss_cloud -> 403 cloud_blocked_onprem
			rrDes := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/voices/design", tok, priv, cid, map[string]any{
				"engine_kind":  "moss_cloud",
				"voice_prompt": "沉稳温和专业女声，吐字清晰自然",
				"preview_text": "您好，欢迎致电客服热线。",
				"candidates":   1,
			}, nil)
			if rrDes.Code != http.StatusForbidden {
				t.Fatalf("onprem cloud design status=%d, want 403", rrDes.Code)
			}
			if code, _ := decodeErrCode(t, rrDes); code != errCodeCloudBlockedOnPrem {
				t.Fatalf("onprem cloud design code=%q, want %s", code, errCodeCloudBlockedOnPrem)
			}

			// 5. POST /api/v1/voices with cloud engine_kind -> 403 cloud_blocked_onprem
			rrPostCloud := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/voices", tok, priv, cid, map[string]any{
				"name":          "云端绕过音色",
				"engine_kind":   "bailian_cloud",
				"speaker_ref":   "longxiaochun_v2",
				"auth_doc_hash": "hash123",
			}, nil)
			if rrPostCloud.Code != http.StatusForbidden {
				t.Fatalf("onprem POST /voices cloud engine status=%d, want 403", rrPostCloud.Code)
			}

			// 6. POST /api/v1/voices strips client-supplied ref_wav_path and blocks impersonation
			rrPostImp := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/voices", tok, priv, cid, map[string]any{
				"name":          "模仿马斯克音色",
				"engine_kind":   "local_qwen3",
				"speaker_ref":   "Serena",
				"auth_doc_hash": "hash123",
			}, nil)
			if rrPostImp.Code != http.StatusBadRequest {
				t.Fatalf("POST /voices impersonation status=%d, want 400", rrPostImp.Code)
			}
			rrPostStrip := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/voices", tok, priv, cid, map[string]any{
				"name":          "路径清洗测试音色",
				"engine_kind":   "local_qwen3",
				"speaker_ref":   "Serena",
				"ref_wav_path":  "/etc/passwd",
				"auth_doc_hash": "hash123",
			}, nil)
			if rrPostStrip.Code != http.StatusOK {
				t.Fatalf("POST /voices strip ref_wav_path status=%d body=%s", rrPostStrip.Code, rrPostStrip.Body.String())
			}
			var stripped store.Voice
			_ = json.Unmarshal(rrPostStrip.Body.Bytes(), &stripped)
			if stripped.RefWAVPath != "" {
				t.Fatalf("client-supplied ref_wav_path was not cleared: %q", stripped.RefWAVPath)
			}

			// 7. POST /api/v1/voices/design/commit with pre-seeded cloud session -> 403 cloud_blocked_onprem
			cloudSessRaw, _ := json.Marshal(voiceDesignSession{
				Token:      "vd_cloud_blocked",
				TenantID:   tid,
				EngineKind: "moss_cloud",
				Candidates: []voiceDesignStoredCand{{Index: 0, RawWAVB64: base64.StdEncoding.EncodeToString(synthesizeOfflineVoiceWAV(tid, "c", "hi", 8000))}},
			})
			_ = kv.Set(ctx, voiceDesignKVKey(tid, "vd_cloud_blocked"), string(cloudSessRaw), time.Minute)
			rrCommitCloud := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/voices/design/commit", tok, priv, cid, map[string]any{
				"design_token":    "vd_cloud_blocked",
				"candidate_index": 0,
				"name":            "云端设计提交",
			}, nil)
			if rrCommitCloud.Code != http.StatusForbidden {
				t.Fatalf("onprem cloud design/commit status=%d, want 403", rrCommitCloud.Code)
			}

			if cloudHits.Load() != 0 {
				t.Fatalf("expected ZERO outbound cloud HTTP hits in onprem mode, got %d", cloudHits.Load())
			}
		})
	}
}

func TestVoiceHubProtocolsProbeCleanNoiseMingConflictAndRevokeRefs(t *testing.T) {
	t.Setenv("TONE_SEAL_KEY_FILE", filepath.Join(t.TempDir(), "seal_secret"))
	st := openBizTestStore(t)
	ctx := context.Background()
	kv := NewMemKV(time.Now)
	audioDir := t.TempDir()

	// Local test servers for VoxCPM2 (48kHz), Ming-3.0 (44.1kHz), OpenAI TTS (24kHz), and cloud blocker check.
	var cloudProbeHits atomic.Int32
	wav48k := synthesizeOfflineVoiceWAV("t_hub", "voxcpm48", "您好", 48000)
	wav44k := synthesizeOfflineVoiceWAV("t_hub", "ming44", "您好", 44100)
	wav24k := synthesizeOfflineVoiceWAV("t_hub", "oai24", "您好", 24000)

	voxcpmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/voices":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"voices":[{"id":"voxcpm_warm_female","name":"棚级暖声女声"}]}`))
		case "/v1/audio/speech", "/v1/voice-design":
			w.Header().Set("Content-Type", "audio/wav")
			_, _ = w.Write(wav48k)
		default:
			http.NotFound(w, r)
		}
	}))
	defer voxcpmSrv.Close()

	mingSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/voices":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"voices":[{"id":"lingguang","name":"灵光标准女声"}]}`))
		case "/v1/audio/speech", "/v1/voice-design":
			w.Header().Set("Content-Type", "audio/wav")
			_, _ = w.Write(wav44k)
		default:
			http.NotFound(w, r)
		}
	}))
	defer mingSrv.Close()

	oaiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/voices":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"voices":[{"id":"alloy","name":"Alloy"}]}`))
		case "/v1/audio/speech", "/v1/audio/speech/clone":
			w.Header().Set("Content-Type", "audio/wav")
			_, _ = w.Write(wav24k)
		default:
			http.NotFound(w, r)
		}
	}))
	defer oaiSrv.Close()

	cloudSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cloudProbeHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer cloudSrv.Close()

	t.Setenv("TONE_VOXCPM_TTS_URL", voxcpmSrv.URL)
	t.Setenv("TONE_MING_TTS_URL", mingSrv.URL)
	t.Setenv("TONE_OPENAI_TTS_URL", oaiSrv.URL)

	p, err := NewPortal(Config{
		Edition:      EditionOnPrem,
		Store:        st,
		KV:           kv,
		AudioBaseDir: audioDir,
	})
	if err != nil {
		t.Fatalf("NewPortal: %v", err)
	}
	defer p.Hub().Close()

	tid := "t_hub_" + newConnID()[3:9]
	if _, err := st.UpsertTenant(ctx, store.Tenant{
		TenantID: tid,
		Code:     tid,
		Name:     "Voice Hub Test Org",
		Edition:  EditionOnPrem,
		Status:   "active",
	}); err != nil {
		t.Fatalf("UpsertTenant: %v", err)
	}
	tok, priv, cid := mintVoiceStudioSession(t, p, st, kv, tid, "hubadmin_"+tid)

	// 1. Vault: save new protocols + reject unknown protocol + probe real endpoints.
	for _, tc := range []struct {
		proto string
		url   string
	}{
		{"local_voxcpm", voxcpmSrv.URL},
		{"local_ming", mingSrv.URL},
		{"openai_tts", oaiSrv.URL},
	} {
		rrSave := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/creds", tok, priv, cid, map[string]any{
			"category":    "tts",
			"protocol":    tc.proto,
			"name":        "Node " + tc.proto,
			"base_url":    tc.url,
			"auth_scheme": "none",
		}, nil)
		if rrSave.Code != http.StatusCreated {
			t.Fatalf("save cred %s status=%d body=%s", tc.proto, rrSave.Code, rrSave.Body.String())
		}
		var saved store.ProviderCred
		_ = json.Unmarshal(rrSave.Body.Bytes(), &saved)

		rrProbe := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/providers/test", tok, priv, cid, map[string]any{
			"cred_id": saved.ID,
		}, nil)
		if rrProbe.Code != http.StatusOK {
			t.Fatalf("probe %s status=%d body=%s", tc.proto, rrProbe.Code, rrProbe.Body.String())
		}
		var pr struct {
			OK        bool   `json:"ok"`
			Status    string `json:"status"`
			LatencyMS int64  `json:"latency_ms"`
		}
		_ = json.Unmarshal(rrProbe.Body.Bytes(), &pr)
		if !pr.OK || pr.Status != "ok" {
			t.Fatalf("probe %s expected ok, got %+v body=%s", tc.proto, pr, rrProbe.Body.String())
		}
	}

	rrBadProto := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/creds", tok, priv, cid, map[string]any{
		"category":    "tts",
		"protocol":    "bogus_proto",
		"name":        "Bad",
		"base_url":    voxcpmSrv.URL,
		"auth_scheme": "none",
	}, nil)
	if rrBadProto.Code != http.StatusBadRequest {
		t.Fatalf("invalid protocol status=%d, want 400", rrBadProto.Code)
	}

	// minimax_tts saved in vault, but probing in onprem MUST return 403 with zero HTTP hits.
	rrMiniMaxSave := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/creds", tok, priv, cid, map[string]any{
		"category":    "tts",
		"protocol":    "minimax_tts",
		"name":        "MiniMax Cloud",
		"base_url":    cloudSrv.URL,
		"auth_scheme": "bearer",
		"secret":      "mm-test-secret-9999",
	}, nil)
	if rrMiniMaxSave.Code != http.StatusCreated {
		t.Fatalf("save minimax_tts status=%d body=%s", rrMiniMaxSave.Code, rrMiniMaxSave.Body.String())
	}
	var mmSaved store.ProviderCred
	_ = json.Unmarshal(rrMiniMaxSave.Body.Bytes(), &mmSaved)

	rrMiniMaxProbe := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/providers/test", tok, priv, cid, map[string]any{
		"cred_id": mmSaved.ID,
	}, nil)
	if rrMiniMaxProbe.Code != http.StatusForbidden {
		t.Fatalf("onprem minimax_tts probe status=%d, want 403 body=%s", rrMiniMaxProbe.Code, rrMiniMaxProbe.Body.String())
	}
	if cloudProbeHits.Load() != 0 {
		t.Fatalf("expected 0 cloud probe hits in onprem, got %d", cloudProbeHits.Load())
	}

	// 2. Catalog includes local_voxcpm, local_ming, openai_tts.
	rrCat := doJSONReq(t, p.Handler(), http.MethodGet, "/api/v1/voices/catalog?engine=all", tok, priv, cid, nil, nil)
	if rrCat.Code != http.StatusOK {
		t.Fatalf("catalog status=%d body=%s", rrCat.Code, rrCat.Body.String())
	}
	catBody := rrCat.Body.String()
	for _, wantEng := range []string{"local_voxcpm", "local_ming", "openai_tts"} {
		if !strings.Contains(catBody, wantEng) {
			t.Fatalf("catalog missing engine %s", wantEng)
		}
	}

	// 3. ErrMingModeConflict -> 400 on /design and /catalog/preview.
	rrMingDesignConflict := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/voices/design", tok, priv, cid, map[string]any{
		"engine_kind":  "local_ming",
		"voice_prompt": "清亮稳重的客服女声，语速适中自然",
		"preview_text": "您好，欢迎致电智能语音服务中心。",
		"meta":         map[string]any{"ming_mode": "freeform"},
	}, nil)
	if rrMingDesignConflict.Code != http.StatusBadRequest {
		t.Fatalf("ming freeform design conflict status=%d, want 400 body=%s", rrMingDesignConflict.Code, rrMingDesignConflict.Body.String())
	}
	rrMingPrevConflict := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/voices/catalog/preview", tok, priv, cid, map[string]any{
		"engine_kind": "local_ming",
		"speaker_ref": "lingguang",
		"text":        "您好测试",
		"meta":        map[string]any{"ming_mode": "freeform"},
	}, nil)
	if rrMingPrevConflict.Code != http.StatusBadRequest {
		t.Fatalf("ming freeform preset preview conflict status=%d, want 400 body=%s", rrMingPrevConflict.Code, rrMingPrevConflict.Body.String())
	}
	// Valid local_ming freeform design (empty voice_prompt + preview_text) MUST succeed + commit + preview!
	rrMingFreeformOK := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/voices/design", tok, priv, cid, map[string]any{
		"engine_kind":  "local_ming",
		"voice_prompt": "",
		"preview_text": "您好[轻笑]，欢迎致电智能语音服务中心。",
		"meta":         map[string]any{"ming_mode": "freeform"},
	}, nil)
	if rrMingFreeformOK.Code != http.StatusOK {
		t.Fatalf("ming freeform valid design status=%d, want 200 body=%s", rrMingFreeformOK.Code, rrMingFreeformOK.Body.String())
	}
	var mingFreeformResp struct {
		DesignToken string `json:"design_token"`
	}
	_ = json.Unmarshal(rrMingFreeformOK.Body.Bytes(), &mingFreeformResp)
	rrMingFreeformCommit := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/voices/design/commit", tok, priv, cid, map[string]any{
		"design_token":    mingFreeformResp.DesignToken,
		"candidate_index": 0,
		"name":            "百灵导演自由音色",
	}, nil)
	if rrMingFreeformCommit.Code != http.StatusOK {
		t.Fatalf("ming freeform commit status=%d, want 200 body=%s", rrMingFreeformCommit.Code, rrMingFreeformCommit.Body.String())
	}
	var mingCommitted store.Voice
	_ = json.Unmarshal(rrMingFreeformCommit.Body.Bytes(), &mingCommitted)
	if mingCommitted.VoicePrompt != mingFreeformPromptSentinel {
		t.Fatalf("ming freeform committed voice_prompt = %q, want %q", mingCommitted.VoicePrompt, mingFreeformPromptSentinel)
	}
	rrMingFreeformPrev := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/voices/"+mingCommitted.ID+"/preview", tok, priv, cid, map[string]any{
		"text": "您好[轻笑]，导演模式试听正常。",
	}, nil)
	if rrMingFreeformPrev.Code != http.StatusOK {
		t.Fatalf("ming freeform preview status=%d, want 200 body=%s", rrMingFreeformPrev.Code, rrMingFreeformPrev.Body.String())
	}

	// 4. Design + Commit with Resample24K + CleanNoise (48kHz VoxCPM -> 24kHz cleaned anchor + cache warm).
	rrDesign := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/voices/design", tok, priv, cid, map[string]any{
		"engine_kind":  "local_voxcpm",
		"voice_prompt": "温和沉稳的客服女声，咬字清晰自然",
		"preview_text": "您好，很高兴为您提供咨询服务。",
		"candidates":   1,
	}, nil)
	if rrDesign.Code != http.StatusOK {
		t.Fatalf("voxcpm design status=%d body=%s", rrDesign.Code, rrDesign.Body.String())
	}
	var designResp struct {
		DesignToken string `json:"design_token"`
	}
	_ = json.Unmarshal(rrDesign.Body.Bytes(), &designResp)

	rrCommit := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/voices/design/commit", tok, priv, cid, map[string]any{
		"design_token":    designResp.DesignToken,
		"candidate_index": 0,
		"name":            "棚级净噪测试音色",
	}, nil)
	if rrCommit.Code != http.StatusOK {
		t.Fatalf("voxcpm commit status=%d body=%s", rrCommit.Code, rrCommit.Body.String())
	}
	var committed store.Voice
	_ = json.Unmarshal(rrCommit.Body.Bytes(), &committed)
	if committed.RefWAVPath == "" {
		t.Fatalf("committed voice missing RefWAVPath")
	}
	diskWAV, rErr := os.ReadFile(committed.RefWAVPath)
	if rErr != nil {
		t.Fatalf("read committed ref wav: %v", rErr)
	}
	_, sr, dErr := speech.DecodeMonoWAV(diskWAV)
	if dErr != nil || sr != 24000 {
		t.Fatalf("committed ref wav expected 24kHz mono WAV, got sr=%d err=%v", sr, dErr)
	}
	if _, ok, cErr := p.voiceRefCache.GetOrLoad(tid, committed.ID, "", committed.SealHash, ""); cErr != nil || !ok {
		t.Fatalf("expected voiceRefCache warmed for %s: ok=%v err=%v", committed.ID, ok, cErr)
	}

	// 5. POST /api/v1/voices with pcm_b64 normalizes + cleans + warms cache.
	rrEnroll := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/voices", tok, priv, cid, map[string]any{
		"name":        "直传净噪音色",
		"engine_kind": "local_ming",
		"speaker_ref": "spk_clean_1",
		"pcm_b64":     base64.StdEncoding.EncodeToString(wav44k),
		"sample_rate": 44100,
	}, nil)
	if rrEnroll.Code != http.StatusOK {
		t.Fatalf("POST /voices with pcm_b64 status=%d body=%s", rrEnroll.Code, rrEnroll.Body.String())
	}
	var enrolled store.Voice
	_ = json.Unmarshal(rrEnroll.Body.Bytes(), &enrolled)
	if enrolled.RefWAVPath == "" {
		t.Fatalf("enrolled voice missing RefWAVPath")
	}
	if _, ok, cErr := p.voiceRefCache.GetOrLoad(tid, enrolled.ID, "", enrolled.SealHash, ""); cErr != nil || !ok {
		t.Fatalf("expected voiceRefCache warmed for enrolled voice %s: ok=%v err=%v", enrolled.ID, ok, cErr)
	}

	// 6. Revoke conflict protection via FindVoiceRefs (active route + speech_cfg -> 409 naming both).
	if _, err := st.UpsertSpeechCfg(ctx, tid, store.SpeechCfg{
		ID:      "sc_ref_chk",
		Code:    "ref_chk",
		Name:    "默认接待话术",
		VoiceID: committed.ID,
	}); err != nil {
		t.Fatalf("UpsertSpeechCfg: %v", err)
	}
	if _, err := st.BindRoute(ctx, tid, store.Route{
		ID:        "rt_ref_chk",
		Code:      "4008001234",
		Name:      "VIP专线路由",
		DID:       "4008001234",
		Direction: "inbound",
		VoiceID:   committed.ID,
		Enabled:   true,
	}); err != nil {
		t.Fatalf("BindRoute: %v", err)
	}
	rrRevoke409 := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/voices/"+committed.ID+"/revoke", tok, priv, cid, nil, nil)
	if rrRevoke409.Code != http.StatusConflict {
		t.Fatalf("revoke bound voice status=%d, want 409 body=%s", rrRevoke409.Code, rrRevoke409.Body.String())
	}
	if code, _ := decodeErrCode(t, rrRevoke409); code != ErrCodeVoiceBoundToRoute {
		t.Fatalf("revoke bound voice code=%q, want %s (body=%s)", code, ErrCodeVoiceBoundToRoute, rrRevoke409.Body.String())
	}
	var revokeErrEnv struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(rrRevoke409.Body.Bytes(), &revokeErrEnv)
	if !strings.Contains(revokeErrEnv.Error.Message, "VIP专线路由") || !strings.Contains(revokeErrEnv.Error.Message, "默认接待话术") || !strings.Contains(revokeErrEnv.Error.Message, "该音色正被活跃路由") {
		t.Fatalf("409 conflict Chinese message should explicitly name route and speech config, got: %q", revokeErrEnv.Error.Message)
	}
}

func TestVoiceStrictErrorsNoFallbackAndZeroCrossTalk(t *testing.T) {
	t.Setenv("TONE_SEAL_KEY_FILE", filepath.Join(t.TempDir(), "seal_secret"))
	for _, envKey := range []string{
		"TONE_QWEN3_TTS_URL",
		"TONE_VOXCPM_TTS_URL",
		"TONE_MING_TTS_URL",
		"TONE_MOSS_LOCAL_TTS_URL",
		"TONE_COSY_TTS_URL",
		"TONE_OPENAI_TTS_URL",
	} {
		t.Setenv(envKey, "")
	}

	st := openBizTestStore(t)
	dsn := strings.TrimSpace(os.Getenv("TONE_TEST_PG_DSN"))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	adminPool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("open admin pool: %v", err)
	}
	defer adminPool.Close()

	tid := "t_strict_" + newConnID()[3:9]
	for _, tbl := range []string{"records", "utterances", "calls", "routes", "speech_cfg", "voices", "devices", "users", "provider_creds"} {
		_, _ = adminPool.Exec(ctx, "DELETE FROM "+tbl+" WHERE tenant_id = $1", tid)
	}
	if _, err := adminPool.Exec(ctx, `
		INSERT INTO tenants (tenant_id, name, status, balance_micros, dek_wrap)
		VALUES ($1, 'Strict Voice Org', 'active', 50000000, NULL)
		ON CONFLICT (tenant_id) DO NOTHING
	`, tid); err != nil {
		t.Fatalf("ensure strict tenant: %v", err)
	}
	if _, err := adminPool.Exec(ctx, `
		INSERT INTO tenants (tenant_id, name, status, balance_micros)
		VALUES ('ops', 'Ops HQ', 'active', 50000000)
		ON CONFLICT (tenant_id) DO NOTHING
	`); err != nil {
		t.Fatalf("ensure ops tenant: %v", err)
	}

	vault, err := seal.EnsureOrLoadVault(filepath.Join(t.TempDir(), "seal_strict"))
	if err != nil {
		t.Fatalf("EnsureOrLoadVault: %v", err)
	}
	kv := NewMemKV(time.Now)
	p, err := NewPortal(Config{
		Edition:      EditionCloud,
		Vault:        vault,
		Store:        st,
		KV:           kv,
		AudioBaseDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("NewPortal: %v", err)
	}
	p.netPolicy.Edition = EditionOnPrem
	p.netPolicy.AllowLoopback = true
	defer p.Hub().Close()

	tok, priv, cid := mintVoiceStudioSession(t, p, st, kv, tid, "strict_admin_"+tid)

	// Mint super_admin session on ops tenant + 4h support grant for ops preview tests.
	saLogin := "strict_ops_" + newConnID()[3:9]
	saPwdHash, err := p.auth.HashPassword("VoiceStudio#2026")
	if err != nil {
		t.Fatalf("hash ops pwd: %v", err)
	}
	if _, err := st.CreateUser(ctx, "ops", store.User{
		Login:   saLogin,
		Name:    "Strict Ops Admin",
		Role:    "super_admin",
		PwdHash: saPwdHash,
		Status:  "active",
	}); err != nil {
		t.Fatalf("create ops super_admin: %v", err)
	}
	saPriv, _, saPubB64, saFP := genDeviceKeypair(t)
	saSig := signChallengeDER(t, saPriv, "ops|"+saLogin+"|"+saFP)
	rrOpsLogin := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/auth/login", "", nil, "", map[string]any{
		"tenant_code":        "ops",
		"login":              saLogin,
		"password":           "VoiceStudio#2026",
		"client_mode":        "web_session",
		"device_pub_der_b64": saPubB64,
		"fp_sha256_hex":      saFP,
		"challenge_sig_b64":  saSig,
	}, nil)
	if rrOpsLogin.Code != http.StatusOK {
		t.Fatalf("ops login status=%d body=%s", rrOpsLogin.Code, rrOpsLogin.Body.String())
	}
	var opsAuth struct {
		AccessToken string `json:"access_token"`
		User        struct {
			ID string `json:"id"`
		} `json:"user"`
		Device struct {
			ID string `json:"id"`
		} `json:"device"`
	}
	_ = json.Unmarshal(rrOpsLogin.Body.Bytes(), &opsAuth)
	saCID := "ws_strict_ops"
	_ = kv.Set(ctx, "tone:wss_grace:ops:"+opsAuth.User.ID+":"+opsAuth.Device.ID, saCID+"|", time.Minute)

	rrGrant := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/support-grants", tok, priv, cid, map[string]any{
		"ttl_hours": 4,
	}, nil)
	if rrGrant.Code != http.StatusOK {
		t.Fatalf("issue support grant status=%d body=%s", rrGrant.Code, rrGrant.Body.String())
	}
	var grantResp struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(rrGrant.Body.Bytes(), &grantResp)

	// Seed one local_voxcpm voice so /{id}/preview and /ops/tenants/{tid}/voices/{id}/preview can be tested.
	toneVoice, err := st.UpsertVoice(ctx, tid, store.Voice{
		ID:         "vc_strict_voxcpm",
		Name:       "严格校验音色",
		SourceKind: "preset",
		EngineKind: "local_voxcpm",
		SpeakerRef: "voxcpm_warm_female",
		Gender:     "female",
		Lang:       "zh-CN",
		Enabled:    true,
	})
	if err != nil {
		t.Fatalf("seed toneVoice: %v", err)
	}

	assertVoiceCount := func(want int, label string) {
		list, lErr := st.ListVoices(ctx, tid)
		if lErr != nil {
			t.Fatalf("ListVoices(%s): %v", label, lErr)
		}
		if len(list) != want {
			t.Fatalf("%s: public.voices count = %d, want %d (must not write rows on failure)", label, len(list), want)
		}
	}

	// A. Unconfigured engine -> 422 voice_engine_not_configured across ALL 4 endpoints, ZERO fake WAV, ZERO DB rows.
	unconfChecks := []struct {
		name    string
		path    string
		token   string
		key     *ecdsa.PrivateKey
		connID  string
		body    map[string]any
		headers map[string]string
	}{
		{
			name:   "catalog_preview_unconfigured",
			path:   "/api/v1/voices/catalog/preview",
			token:  tok,
			key:    priv,
			connID: cid,
			body:   map[string]any{"engine_kind": "local_voxcpm", "speaker_ref": "voxcpm_warm_female", "text": "未配置引擎试听测试"},
		},
		{
			name:   "design_unconfigured",
			path:   "/api/v1/voices/design",
			token:  tok,
			key:    priv,
			connID: cid,
			body:   map[string]any{"engine_kind": "local_voxcpm", "voice_prompt": "知性温暖客服女声，吐字清晰自然", "preview_text": "您好，欢迎致电客服热线。", "candidates": 1},
		},
		{
			name:   "voice_preview_unconfigured",
			path:   "/api/v1/voices/" + toneVoice.ID + "/preview",
			token:  tok,
			key:    priv,
			connID: cid,
			body:   map[string]any{"text": "未配置引擎音色试听"},
		},
		{
			name:    "ops_preview_unconfigured",
			path:    "/api/v1/ops/tenants/" + tid + "/voices/" + toneVoice.ID + "/preview",
			token:   opsAuth.AccessToken,
			key:     saPriv,
			connID:  saCID,
			body:    map[string]any{"text": "总后台未配置引擎试听"},
			headers: map[string]string{"X-Tone-Support-Grant": grantResp.Code},
		},
	}
	for _, tc := range unconfChecks {
		rr := doJSONReq(t, p.Handler(), http.MethodPost, tc.path, tc.token, tc.key, tc.connID, tc.body, tc.headers)
		if rr.Code != http.StatusUnprocessableEntity {
			t.Fatalf("%s: status=%d, want 422 body=%s", tc.name, rr.Code, rr.Body.String())
		}
		if strings.Contains(rr.Header().Get("Content-Type"), "audio/wav") {
			t.Fatalf("%s: returned fake audio/wav when engine is unconfigured", tc.name)
		}
		if code, _ := decodeErrCode(t, rr); code != ErrCodeVoiceEngineNotConfigured {
			t.Fatalf("%s: code=%q, want %s body=%s", tc.name, code, ErrCodeVoiceEngineNotConfigured, rr.Body.String())
		}
	}
	assertVoiceCount(1, "after unconfigured 422 checks")

	// B. Upstream HTTP 500 -> 502 voice_preview_failed across ALL 4 endpoints, ZERO fake WAV, ZERO DB rows.
	var failHits atomic.Int32
	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		failHits.Add(1)
		http.Error(w, "upstream synthesis failure", http.StatusInternalServerError)
	}))
	defer failSrv.Close()

	rrFailCred := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/creds", tok, priv, cid, map[string]any{
		"category":    "tts",
		"protocol":    "local_voxcpm",
		"name":        "Failing VoxCPM",
		"base_url":    failSrv.URL,
		"auth_scheme": "none",
	}, nil)
	if rrFailCred.Code != http.StatusCreated {
		t.Fatalf("save failing voxcpm cred status=%d body=%s", rrFailCred.Code, rrFailCred.Body.String())
	}
	var failCred store.ProviderCred
	_ = json.Unmarshal(rrFailCred.Body.Bytes(), &failCred)

	for _, tc := range unconfChecks {
		rr := doJSONReq(t, p.Handler(), http.MethodPost, tc.path, tc.token, tc.key, tc.connID, tc.body, tc.headers)
		if rr.Code != http.StatusBadGateway {
			t.Fatalf("%s (upstream 500): status=%d, want 502 body=%s", tc.name, rr.Code, rr.Body.String())
		}
		if strings.Contains(rr.Header().Get("Content-Type"), "audio/wav") {
			t.Fatalf("%s (upstream 500): returned fake audio/wav on upstream 500", tc.name)
		}
		if code, _ := decodeErrCode(t, rr); code != ErrCodeVoicePreviewFailed {
			t.Fatalf("%s (upstream 500): code=%q, want %s body=%s", tc.name, code, ErrCodeVoicePreviewFailed, rr.Body.String())
		}
	}
	if failHits.Load() < 4 {
		t.Fatalf("expected >=4 hits on failing upstream server, got %d", failHits.Load())
	}
	assertVoiceCount(1, "after upstream 500 checks")

	// Remove the failing cred before testing multi-engine isolation.
	rrDelFail := doJSONReq(t, p.Handler(), http.MethodDelete, "/api/v1/creds/"+failCred.ID, tok, priv, cid, nil, nil)
	if rrDelFail.Code != http.StatusOK && rrDelFail.Code != http.StatusNoContent {
		t.Fatalf("delete failing cred status=%d body=%s", rrDelFail.Code, rrDelFail.Body.String())
	}

	// C. Co-existing local_cosy + local_voxcpm + minimax_cloud in the SAME tenant:
	// previewing local_voxcpm or minimax_cloud MUST hit its own server and hit CosyVoice 0 times!
	var cosyHits, voxcpmHits, minimaxHits atomic.Int32
	wav48k := buildTestVoiceWAV(48000, 360.0)
	wav32k := buildTestVoiceWAV(32000, 420.0)

	cosyPoisonSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cosyHits.Add(1)
		http.Error(w, "cosyvoice must not be called", http.StatusInternalServerError)
	}))
	defer cosyPoisonSrv.Close()

	voxcpmOKSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		voxcpmHits.Add(1)
		w.Header().Set("Content-Type", "audio/wav")
		_, _ = w.Write(wav48k)
	}))
	defer voxcpmOKSrv.Close()

	minimaxOKSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		minimaxHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"audio":       hex.EncodeToString(wav32k),
				"sample_rate": 32000,
			},
			"base_resp": map[string]any{
				"status_code": 0,
				"status_msg":  "success",
			},
		})
	}))
	defer minimaxOKSrv.Close()

	for _, credReq := range []map[string]any{
		{"category": "tts", "protocol": "local_tts", "name": "Cosy Poison", "base_url": cosyPoisonSrv.URL, "auth_scheme": "none"},
		{"category": "tts", "protocol": "local_voxcpm", "name": "VoxCPM OK", "base_url": voxcpmOKSrv.URL, "auth_scheme": "none"},
		{"category": "tts", "protocol": "minimax_tts", "name": "MiniMax OK", "base_url": minimaxOKSrv.URL, "auth_scheme": "bearer", "secret": "sk-minimax-strict-test"},
	} {
		rrC := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/creds", tok, priv, cid, credReq, nil)
		if rrC.Code != http.StatusCreated {
			t.Fatalf("save multi-engine cred %v status=%d body=%s", credReq["protocol"], rrC.Code, rrC.Body.String())
		}
	}

	minimaxVoice, err := st.UpsertVoice(ctx, tid, store.Voice{
		ID:         "vc_strict_minimax",
		Name:       "MiniMax 严格试听音色",
		SourceKind: "preset",
		EngineKind: "minimax_cloud",
		SpeakerRef: "female-shaonv",
		Gender:     "female",
		Lang:       "zh-CN",
		Enabled:    true,
	})
	if err != nil {
		t.Fatalf("seed minimaxVoice: %v", err)
	}

	// Preview local_voxcpm via tenant preview & ops preview.
	rrTonePrev := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/voices/"+toneVoice.ID+"/preview", tok, priv, cid, map[string]any{
		"text": "VoxCPM 多引擎隔离试听。",
	}, nil)
	if rrTonePrev.Code != http.StatusOK || !strings.Contains(rrTonePrev.Header().Get("Content-Type"), "audio/wav") {
		t.Fatalf("voxcpm preview status=%d ct=%q body=%s", rrTonePrev.Code, rrTonePrev.Header().Get("Content-Type"), rrTonePrev.Body.String())
	}
	assertBCH51Watermark(t, p, rrTonePrev.Body.Bytes(), tid, toneVoice.ID)

	rrToneOpsPrev := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/ops/tenants/"+tid+"/voices/"+toneVoice.ID+"/preview", opsAuth.AccessToken, saPriv, saCID, map[string]any{
		"text": "总后台 VoxCPM 隔离试听。",
	}, map[string]string{"X-Tone-Support-Grant": grantResp.Code})
	if rrToneOpsPrev.Code != http.StatusOK || !strings.Contains(rrToneOpsPrev.Header().Get("Content-Type"), "audio/wav") {
		t.Fatalf("ops voxcpm preview status=%d body=%s", rrToneOpsPrev.Code, rrToneOpsPrev.Body.String())
	}
	assertBCH51Watermark(t, p, rrToneOpsPrev.Body.Bytes(), tid, "ops:"+toneVoice.ID)

	// Preview minimax_cloud via tenant preview & ops preview.
	rrMMPrev := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/voices/"+minimaxVoice.ID+"/preview", tok, priv, cid, map[string]any{
		"text": "MiniMax 多引擎隔离试听。",
	}, nil)
	if rrMMPrev.Code != http.StatusOK || !strings.Contains(rrMMPrev.Header().Get("Content-Type"), "audio/wav") {
		t.Fatalf("minimax preview status=%d ct=%q body=%s", rrMMPrev.Code, rrMMPrev.Header().Get("Content-Type"), rrMMPrev.Body.String())
	}
	assertBCH51Watermark(t, p, rrMMPrev.Body.Bytes(), tid, minimaxVoice.ID)

	rrMMOpsPrev := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/ops/tenants/"+tid+"/voices/"+minimaxVoice.ID+"/preview", opsAuth.AccessToken, saPriv, saCID, map[string]any{
		"text": "总后台 MiniMax 隔离试听。",
	}, map[string]string{"X-Tone-Support-Grant": grantResp.Code})
	if rrMMOpsPrev.Code != http.StatusOK || !strings.Contains(rrMMOpsPrev.Header().Get("Content-Type"), "audio/wav") {
		t.Fatalf("ops minimax preview status=%d body=%s", rrMMOpsPrev.Code, rrMMOpsPrev.Body.String())
	}
	assertBCH51Watermark(t, p, rrMMOpsPrev.Body.Bytes(), tid, "ops:"+minimaxVoice.ID)

	if voxcpmHits.Load() != 2 {
		t.Fatalf("expected 2 VoxCPM hits, got %d", voxcpmHits.Load())
	}
	if minimaxHits.Load() != 2 {
		t.Fatalf("expected 2 MiniMax hits, got %d", minimaxHits.Load())
	}
	if cosyHits.Load() != 0 {
		t.Fatalf("CosyVoice cross-talk / TTSPreviewFn hijack detected: cosyHits=%d, want 0", cosyHits.Load())
	}
}
