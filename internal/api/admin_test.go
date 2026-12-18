package api

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"tone/internal/auth"
	"tone/internal/seal"
	"tone/internal/store"
)

func TestEncodeSignedLicenseBlobUnixSecondsAndVerify(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("gen ed25519: %v", err)
	}
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	p, err := NewPortal(Config{
		Edition:         EditionOnPrem,
		LicenseSignPriv: priv,
		LicensePubKey:   pub,
		Now:             func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewPortal: %v", err)
	}
	defer p.Hub().Close()

	lic := store.License{
		SerialNo:   "lic_unit_001",
		Profile:    "baremetal",
		Tag16:      7,
		MaxDevices: 25,
		VDISlots:   3,
		MaxSeats:   12,
		MaxLines:   40,
		Packs:      []string{"default"},
		IssuedAt:   now,
		ExpiresAt:  now.Add(90 * 24 * time.Hour),
		Status:     "active",
	}
	fp := auth.HostHardwareFingerprint("baremetal")
	blobB64 := p.encodeSignedLicenseBlob("local", lic, fp)
	if blobB64 == "" {
		t.Fatalf("expected non-empty signed license blob")
	}

	raw, err := base64.StdEncoding.DecodeString(blobB64)
	if err != nil {
		t.Fatalf("base64 decode: %v", err)
	}
	var env struct {
		Claims map[string]any `json:"claims"`
		Sig    string         `json:"sig"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("unmarshal env: %v", err)
	}
	if _, ok := env.Claims["issued_at"].(float64); !ok {
		t.Fatalf("issued_at must be numeric Unix seconds, got %T (%v)", env.Claims["issued_at"], env.Claims["issued_at"])
	}
	if _, ok := env.Claims["expires_at"].(float64); !ok {
		t.Fatalf("expires_at must be numeric Unix seconds, got %T (%v)", env.Claims["expires_at"], env.Claims["expires_at"])
	}
	if env.Claims["fingerprint_sha256"] != fp {
		t.Fatalf("fingerprint=%v, want %s", env.Claims["fingerprint_sha256"], fp)
	}

	parsed, err := p.licenses.Parse("local", blobB64)
	if err != nil {
		t.Fatalf("licenseVerifier.Parse failed: %v", err)
	}
	if parsed.SerialNo != lic.SerialNo || parsed.IssuedAt.Unix() != now.Unix() || parsed.ExpiresAt.Unix() != lic.ExpiresAt.Unix() {
		t.Fatalf("parsed mismatch: %+v", parsed)
	}
}

func TestFlexTagsAndMergeEntryNote(t *testing.T) {
	var a struct {
		Tags flexTags `json:"tags"`
	}
	if err := json.Unmarshal([]byte(`{"tags":["VIP"," 重点 ",""]}`), &a); err != nil {
		t.Fatalf("unmarshal array tags: %v", err)
	}
	if !a.Tags.set || a.Tags.value != "VIP,重点" {
		t.Fatalf("array tags=%+v, want VIP,重点", a.Tags)
	}

	var b struct {
		Tags flexTags `json:"tags"`
	}
	if err := json.Unmarshal([]byte(`{"tags":"普通，待跟进, 复查"}`), &b); err != nil {
		t.Fatalf("unmarshal string tags: %v", err)
	}
	if !b.Tags.set || b.Tags.value != "普通,待跟进,复查" {
		t.Fatalf("string tags=%+v", b.Tags)
	}

	merged := mergeEntryNote(json.RawMessage(`{"source":"web"}`), "首次回访")
	var m map[string]any
	if err := json.Unmarshal(merged, &m); err != nil {
		t.Fatalf("unmarshal merged attrs: %v", err)
	}
	if m["source"] != "web" || m["note"] != "首次回访" {
		t.Fatalf("merged attrs=%v", m)
	}
}

func TestParseFlexLicenseTime(t *testing.T) {
	if tm, ok := parseFlexLicenseTime(json.RawMessage(`1800000000`)); !ok || tm.Unix() != 1800000000 {
		t.Fatalf("unix parse failed: %v %v", tm, ok)
	}
	if tm, ok := parseFlexLicenseTime(json.RawMessage(`"2027-03-15"`)); !ok || tm.Year() != 2027 || tm.Month() != 3 || tm.Day() != 15 {
		t.Fatalf("date parse failed: %v %v", tm, ok)
	}
	if tm, ok := parseFlexLicenseTime(json.RawMessage(`"2027-05-01T10:20:30Z"`)); !ok || tm.Year() != 2027 || tm.Hour() != 10 {
		t.Fatalf("rfc3339 parse failed: %v %v", tm, ok)
	}
	if _, ok := parseFlexLicenseTime(json.RawMessage(`""`)); ok {
		t.Fatalf("empty string should not parse")
	}
}

func TestWave10AdminAndLicenseContracts(t *testing.T) {
	t.Setenv("TONE_SEAL_KEY_FILE", filepath.Join(t.TempDir(), "seal_secret"))
	st := openBizTestStore(t)
	ctx := context.Background()

	// Reset local users & licenses so we can test bootstrap cleanly.
	dsn := strings.TrimSpace(os.Getenv("TONE_TEST_PG_DSN"))
	adminPool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("open admin pool: %v", err)
	}
	defer adminPool.Close()
	for _, tbl := range []string{"records", "utterances", "calls", "routes", "entries", "voices", "schedules", "resources", "schemas", "devices", "licenses", "users"} {
		if _, err := adminPool.Exec(ctx, "DELETE FROM "+tbl+" WHERE tenant_id = 'local'"); err != nil {
			t.Fatalf("cleanup %s: %v", tbl, err)
		}
	}

	vault, err := seal.EnsureOrLoadVault(filepath.Join(t.TempDir(), "seal_secret"))
	if err != nil {
		t.Fatalf("EnsureOrLoadVault: %v", err)
	}
	licPub, licPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("gen lic key: %v", err)
	}
	bootFile := filepath.Join(t.TempDir(), "bootstrap.token")
	if err := os.WriteFile(bootFile, []byte("wave10-boot-token-999"), 0o600); err != nil {
		t.Fatalf("write boot token: %v", err)
	}
	kv := NewMemKV(time.Now)
	opsEnabled := true
	p, err := NewPortal(Config{
		Edition:            EditionOnPrem,
		OpsEnabled:         &opsEnabled,
		Vault:              vault,
		Store:              st,
		KV:                 kv,
		BootstrapTokenPath: bootFile,
		LicenseSignPriv:    licPriv,
		LicensePubKey:      licPub,
		BrandName:          "Tone Wave10",
	})
	if err != nil {
		t.Fatalf("NewPortal: %v", err)
	}
	defer p.Hub().Close()

	// 1. OnPrem bootstrap without lic_base64 and without eval_license -> 400 license_required.
	rrNoLic := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/auth/bootstrap", "", nil, "", map[string]any{
		"bootstrap_token": "wave10-boot-token-999",
		"admin_login":     "w10admin",
		"admin_name":      "Wave10 Admin",
		"admin_pwd":       "StrongPass#2026",
	}, nil)
	if rrNoLic.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 license_required, got %d body=%s", rrNoLic.Code, rrNoLic.Body.String())
	}
	if code, _ := decodeErrCode(t, rrNoLic); code != "license_required" {
		t.Fatalf("code=%q, want license_required", code)
	}

	// 2. OnPrem bootstrap with eval_license=true -> real signed 30-day .lic persisted.
	rrEval := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/auth/bootstrap", "", nil, "", map[string]any{
		"bootstrap_token": "wave10-boot-token-999",
		"eval_license":    true,
		"admin_login":     "w10admin",
		"admin_name":      "Wave10 Admin",
		"admin_pwd":       "StrongPass#2026",
	}, nil)
	if rrEval.Code != http.StatusOK {
		t.Fatalf("eval bootstrap status=%d body=%s", rrEval.Code, rrEval.Body.String())
	}
	activeLic, err := st.GetLatestLicense(ctx, "local")
	if err != nil {
		t.Fatalf("GetLatestLicense: %v", err)
	}
	if !strings.HasPrefix(activeLic.SerialNo, "eval_") || len(activeLic.RawBlob) == 0 || len(activeLic.SigEd25519) != ed25519.SignatureSize {
		t.Fatalf("unexpected persisted eval license: serial=%s rawLen=%d sigLen=%d", activeLic.SerialNo, len(activeLic.RawBlob), len(activeLic.SigEd25519))
	}
	if _, _, vErr := auth.ParseAndVerifyLicense(licPub, string(activeLic.RawBlob)); vErr != nil {
		t.Fatalf("persisted eval license signature verification failed: %v", vErr)
	}

	// Login via web_session as org_admin on local.
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("gen ecdsa: %v", err)
	}
	pubDER, _ := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	fpSum := sha256.Sum256(pubDER)
	fpHex := hex.EncodeToString(fpSum[:])
	chSig := signChallengeDER(t, priv, "local|w10admin|"+fpHex)
	rrLogin := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/auth/login", "", nil, "", map[string]any{
		"tenant_code":        "local",
		"login":              "w10admin",
		"password":           "StrongPass#2026",
		"client_mode":        "web_session",
		"device_pub_der_b64": base64.StdEncoding.EncodeToString(pubDER),
		"fp_sha256_hex":      fpHex,
		"challenge_sig_b64":  chSig,
	}, nil)
	if rrLogin.Code != http.StatusOK {
		t.Fatalf("login status=%d body=%s", rrLogin.Code, rrLogin.Body.String())
	}
	var loginResp struct {
		AccessToken string `json:"access_token"`
	}
	_ = json.Unmarshal(rrLogin.Body.Bytes(), &loginResp)
	tok := loginResp.AccessToken
	cid := "ws_w10_1"
	if cl, cErr := p.auth.VerifyJWT(ctx, tok); cErr == nil {
		_ = kv.Set(ctx, "tone:wss_grace:"+cl.TID+":"+cl.UID+":"+cl.DID, cid+"|", 60*time.Second)
	}

	// Mint a dedicated ops super_admin session for /api/v1/ops/* endpoints.
	opsPwdHash, err := p.auth.HashPassword("OpsStrong#2026")
	if err != nil {
		t.Fatalf("hash ops pwd: %v", err)
	}
	_, _ = st.ProvisionTenant(ctx, "init_ops", store.Tenant{
		TenantID: "ops",
		Code:     "ops",
		Name:     "Ops HQ",
		Edition:  EditionOnPrem,
		Tier:     "enterprise",
		Status:   "active",
	}, "ops_seed_admin", "Ops Seed", opsPwdHash)
	opsLogin := "w10super_" + newConnID()[3:9]
	if _, cErr := st.CreateUser(ctx, "ops", store.User{
		Login:         opsLogin,
		Name:          "Wave10 Super",
		PwdHash:       opsPwdHash,
		Role:          "super_admin",
		MustChangePwd: false,
	}); cErr != nil {
		t.Fatalf("create ops super_admin: %v", cErr)
	}
	opsChSig := signChallengeDER(t, priv, "ops|"+opsLogin+"|"+fpHex)
	rrOpsLogin := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/auth/login", "", nil, "", map[string]any{
		"tenant_code":        "ops",
		"login":              opsLogin,
		"password":           "OpsStrong#2026",
		"client_mode":        "web_session",
		"device_pub_der_b64": base64.StdEncoding.EncodeToString(pubDER),
		"fp_sha256_hex":      fpHex,
		"challenge_sig_b64":  opsChSig,
	}, nil)
	if rrOpsLogin.Code != http.StatusOK {
		t.Fatalf("ops login status=%d body=%s", rrOpsLogin.Code, rrOpsLogin.Body.String())
	}
	var opsLoginResp struct {
		AccessToken string `json:"access_token"`
	}
	_ = json.Unmarshal(rrOpsLogin.Body.Bytes(), &opsLoginResp)
	opsTok := opsLoginResp.AccessToken
	opsCID := "ws_w10_ops"
	if cl, cErr := p.auth.VerifyJWT(ctx, opsTok); cErr == nil {
		_ = kv.Set(ctx, "tone:wss_grace:"+cl.TID+":"+cl.UID+":"+cl.DID, opsCID+"|", 60*time.Second)
	}

	// 3. POST /api/v1/ops/licenses/issue with req_hash + expires_at -> lic_base64 verifiable.
	rrIss := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/ops/licenses/issue", opsTok, priv, opsCID, map[string]any{
		"tenant_id":     "local",
		"req_hash":      auth.HostHardwareFingerprint("baremetal"),
		"expires_at":    "2027-09-01",
		"max_devices":   30,
		"max_seats":     15,
		"push_activate": true,
	}, nil)
	if rrIss.Code != http.StatusOK {
		t.Fatalf("ops licenses issue status=%d body=%s", rrIss.Code, rrIss.Body.String())
	}
	var issResp struct {
		LicBase64 string `json:"lic_base64"`
		Pushed    bool   `json:"pushed"`
		Activated bool   `json:"activated"`
		SerialNo  string `json:"serial_no"`
		TenantID  string `json:"tenant_id"`
	}
	_ = json.Unmarshal(rrIss.Body.Bytes(), &issResp)
	if issResp.LicBase64 == "" || !issResp.Pushed || !issResp.Activated || issResp.SerialNo == "" || issResp.TenantID != "local" {
		t.Fatalf("unexpected issue response: %+v", issResp)
	}
	parsedIssued, err := p.licenses.Parse("local", issResp.LicBase64)
	if err != nil {
		t.Fatalf("Parse issued lic_base64 failed: %v", err)
	}
	if parsedIssued.ExpiresAt.Year() != 2027 || parsedIssued.ExpiresAt.Month() != 9 {
		t.Fatalf("unexpected expires_at: %v", parsedIssued.ExpiresAt)
	}

	// 4. POST /api/v1/users without password -> temp_password generated + must_change_pwd=true.
	rrUser := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/users", tok, priv, cid, map[string]any{
		"login": "w10staff",
		"name":  "Wave10 Staff",
		"role":  "agent",
	}, nil)
	if rrUser.Code != http.StatusCreated {
		t.Fatalf("create user status=%d body=%s", rrUser.Code, rrUser.Body.String())
	}
	var userResp struct {
		ID            string `json:"id"`
		MustChangePwd bool   `json:"must_change_pwd"`
		TempPassword  string `json:"temp_password"`
	}
	_ = json.Unmarshal(rrUser.Body.Bytes(), &userResp)
	if userResp.ID == "" || !userResp.MustChangePwd || len(userResp.TempPassword) < 16 {
		t.Fatalf("unexpected create user resp: %+v", userResp)
	}
	cand, err := st.AuthLookup(ctx, "local", "w10staff")
	if err != nil || !p.auth.VerifyPassword(userResp.TempPassword, cand.PwdHash) {
		t.Fatalf("temp_password should verify against stored Argon2id hash: err=%v", err)
	}

	// 5. POST /api/v1/voices/challenge & /api/v1/voices/enroll with omitted id & speaker_ref.
	rrCh := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/voices/challenge", tok, priv, cid, map[string]any{}, nil)
	if rrCh.Code != http.StatusOK {
		t.Fatalf("voices/challenge status=%d body=%s", rrCh.Code, rrCh.Body.String())
	}
	var chResp struct {
		Challenge string `json:"challenge"`
		Phrase    string `json:"phrase"`
		ExpiresIn int    `json:"expires_in"`
	}
	_ = json.Unmarshal(rrCh.Body.Bytes(), &chResp)
	if chResp.Challenge == "" || chResp.Challenge != chResp.Phrase || chResp.ExpiresIn <= 0 {
		t.Fatalf("unexpected challenge resp: %+v", chResp)
	}

	pcmSample := bytes.Repeat([]byte{0x01, 0x02}, 160)
	rrEnroll := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/voices/enroll", tok, priv, cid, map[string]any{
		"name":        "测试活体音色",
		"phrase":      chResp.Phrase,
		"sample_rate": 16000,
		"pcm_b64":     base64.StdEncoding.EncodeToString(pcmSample),
	}, nil)
	if rrEnroll.Code != http.StatusOK {
		t.Fatalf("voices/enroll status=%d body=%s", rrEnroll.Code, rrEnroll.Body.String())
	}
	var vcResp struct {
		ID          string  `json:"id"`
		SpeakerRef  string  `json:"speaker_ref"`
		SealHash    string  `json:"seal_hash"`
		SNRdB       float64 `json:"snr_db"`
		SampleBytes int     `json:"sample_bytes"`
	}
	_ = json.Unmarshal(rrEnroll.Body.Bytes(), &vcResp)
	if vcResp.ID == "" || vcResp.SpeakerRef == "" || vcResp.SealHash == "" || vcResp.SNRdB <= 0 || vcResp.SampleBytes != len(pcmSample) {
		t.Fatalf("unexpected voice enroll resp: %+v", vcResp)
	}

	// 6. POST /api/v1/resources with omitted id/code and enabled=true.
	rrRes := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/resources", tok, priv, cid, map[string]any{
		"name":    "一线值班组",
		"kind":    "group",
		"enabled": true,
	}, nil)
	if rrRes.Code != http.StatusOK {
		t.Fatalf("resources status=%d body=%s", rrRes.Code, rrRes.Body.String())
	}
	var resResp store.Resource
	_ = json.Unmarshal(rrRes.Body.Bytes(), &resResp)
	if resResp.ID == "" || resResp.Code == "" || !resResp.Active {
		t.Fatalf("unexpected resource resp: %+v", resResp)
	}

	// 7. POST/PATCH /api/v1/entries with array/string tags + note, and POST /api/v1/entries/import.
	rrEnt := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/entries", tok, priv, cid, map[string]any{
		"name":  "张伟",
		"phone": "13800138001",
		"tags":  []string{"VIP", "回访"},
		"note":  "周一下午联系",
	}, nil)
	if rrEnt.Code != http.StatusCreated {
		t.Fatalf("create entry status=%d body=%s", rrEnt.Code, rrEnt.Body.String())
	}
	var ent store.Entry
	_ = json.Unmarshal(rrEnt.Body.Bytes(), &ent)
	if ent.Tags != "VIP,回访" || !strings.Contains(string(ent.Attrs), "周一下午联系") {
		t.Fatalf("unexpected entry: tags=%q attrs=%s", ent.Tags, string(ent.Attrs))
	}

	rrPatch := doJSONReq(t, p.Handler(), http.MethodPatch, "/api/v1/entries/"+ent.ID, tok, priv, cid, map[string]any{
		"tags": "高意向,已确认",
		"note": "已更新备注",
	}, nil)
	if rrPatch.Code != http.StatusOK {
		t.Fatalf("patch entry status=%d body=%s", rrPatch.Code, rrPatch.Body.String())
	}
	var patched store.Entry
	_ = json.Unmarshal(rrPatch.Body.Bytes(), &patched)
	if patched.Tags != "高意向,已确认" || !strings.Contains(string(patched.Attrs), "已更新备注") {
		t.Fatalf("unexpected patched entry: tags=%q attrs=%s", patched.Tags, string(patched.Attrs))
	}

	rrImp1 := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/entries/import", tok, priv, cid, map[string]any{
		"csv_text": "姓名,手机号,标签,备注\n李雷,13900139001,重点,重要客户\n",
	}, nil)
	if rrImp1.Code != http.StatusOK || !strings.Contains(rrImp1.Body.String(), `"imported":1`) {
		t.Fatalf("import csv_text failed: code=%d body=%s", rrImp1.Code, rrImp1.Body.String())
	}

	// Raw text/csv body with PoP.
	rawCSV := []byte("姓名,手机号,标签\n韩梅梅,13900139002,复购\n")
	rawReq := httptest.NewRequest(http.MethodPost, "/api/v1/entries/import", bytes.NewReader(rawCSV))
	rawReq.Header.Set("Content-Type", "text/csv")
	rawReq.Header.Set("Authorization", "Bearer "+tok)
	rawReq.Header.Set("X-Tone-PoP", signPoPRequest(t, priv, http.MethodPost, "/api/v1/entries/import", cid, rawCSV, time.Now().UTC()))
	rrImp2 := httptest.NewRecorder()
	p.Handler().ServeHTTP(rrImp2, rawReq)
	if rrImp2.Code != http.StatusOK || !strings.Contains(rrImp2.Body.String(), `"imported":1`) {
		t.Fatalf("import raw text/csv failed: code=%d body=%s", rrImp2.Code, rrImp2.Body.String())
	}

	// 8. Array-form Schema.Spec -> handleOpsReviewsList + handleRecordsExport CSV expansion.
	scArr, err := st.PutSchema(ctx, "local", store.Schema{
		ID:    "sc_arr_v1",
		Code:  "sc_arr",
		Title: "数组形态采集单",
		Spec:  json.RawMessage(`[{"key":"city","label":"所在城市","data_type":"text"},{"key":"budget","label":"预算区间","data_type":"text"}]`),
	})
	if err != nil {
		t.Fatalf("PutSchema array: %v", err)
	}
	callRow, err := st.CreateCall(ctx, "local", store.Call{
		ID:        store.NewUUIDv7(),
		Direction: "inbound",
		Caller:    "13800138001",
		Callee:    "4001001000",
		Status:    "ended",
	})
	if err != nil {
		t.Fatalf("CreateCall: %v", err)
	}
	if _, err := st.AppendUtterance(ctx, "local", store.Utterance{
		CallID:  callRow.ID,
		Seq:     1,
		Channel: 1,
		Speaker: "caller",
		Text:    "我在杭州，预算50万",
		StartMS: 100,
		EndMS:   1200,
	}); err != nil {
		t.Fatalf("AppendUtterance: %v", err)
	}
	if _, err := st.SaveRecord(ctx, "local", store.Record{
		ID:       "rec_arr_1",
		CallID:   callRow.ID,
		SchemaID: scArr.ID,
		EntryID:  ent.ID,
		Status:   "confirmed",
		Intent:   "high",
		Data:     json.RawMessage(`{"city":"杭州","budget":"50万"}`),
		Evidence: []store.EvidenceItem{{Field: "city", UtteranceSeq: 1, Quote: "杭州"}},
	}); err != nil {
		t.Fatalf("SaveRecord: %v", err)
	}

	rrRev := doJSONReq(t, p.Handler(), http.MethodGet, "/api/v1/ops/reviews?tenant_id=local", opsTok, priv, opsCID, nil, nil)
	if rrRev.Code != http.StatusOK {
		t.Fatalf("ops/reviews status=%d body=%s", rrRev.Code, rrRev.Body.String())
	}
	if !strings.Contains(rrRev.Body.String(), "所在城市") || !strings.Contains(rrRev.Body.String(), "预算区间") {
		t.Fatalf("expected normalized schema fields in ops/reviews: %s", rrRev.Body.String())
	}

	rrExp := doJSONReq(t, p.Handler(), http.MethodGet, "/api/v1/records/export?format=csv", tok, priv, cid, nil, nil)
	if rrExp.Code != http.StatusOK {
		t.Fatalf("records/export status=%d body=%s", rrExp.Code, rrExp.Body.String())
	}
	csvOut := rrExp.Body.String()
	if !strings.HasPrefix(csvOut, "\xef\xbb\xbf") {
		t.Fatalf("expected UTF-8 BOM in CSV export")
	}
	if !strings.Contains(csvOut, "所在城市") || !strings.Contains(csvOut, "预算区间") || !strings.Contains(csvOut, "杭州") || !strings.Contains(csvOut, "50万") {
		t.Fatalf("expected custom schema columns and values in CSV export, got:\n%s", csvOut)
	}
}
