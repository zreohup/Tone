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

	"tone/internal/seal"
	"tone/internal/store"
	"tone/internal/tenant"
)

func TestWave9MetaProvidersAndPublicCA(t *testing.T) {
	caPEM := []byte("-----BEGIN CERTIFICATE-----\nMIIBTEST\n-----END CERTIFICATE-----\n")
	p, err := NewPortal(Config{
		Edition:       EditionOnPrem,
		TLSCertSHA256: "abcdef0123456789",
		CACertPEM:     caPEM,
	})
	if err != nil {
		t.Fatalf("NewPortal: %v", err)
	}

	// 1. /api/v1/meta returns authoritative edition, ops_enabled, tls_cert_sha256, server_unix_ms.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/meta", nil)
	rr := httptest.NewRecorder()
	p.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("meta status=%d want 200", rr.Code)
	}
	var meta map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &meta); err != nil {
		t.Fatalf("unmarshal meta: %v", err)
	}
	if meta["edition"] != EditionOnPrem {
		t.Fatalf("edition=%v want %q", meta["edition"], EditionOnPrem)
	}
	if meta["ops_enabled"] != false {
		t.Fatalf("ops_enabled=%v want false", meta["ops_enabled"])
	}
	if meta["tls_cert_sha256"] != "abcdef0123456789" {
		t.Fatalf("tls_cert_sha256=%v", meta["tls_cert_sha256"])
	}
	if ms, ok := meta["server_unix_ms"].(float64); !ok || ms <= 0 {
		t.Fatalf("server_unix_ms=%v invalid", meta["server_unix_ms"])
	}
	if brand, ok := meta["brand"].(map[string]any); !ok || brand["name"] != "Tone" {
		t.Fatalf("default brand=%v want name=\"Tone\"", meta["brand"])
	}

	// 2. /api/v1/auth/providers returns oidc_enabled=false when unconfigured.
	reqProv := httptest.NewRequest(http.MethodGet, "/api/v1/auth/providers", nil)
	rrProv := httptest.NewRecorder()
	p.Handler().ServeHTTP(rrProv, reqProv)
	if rrProv.Code != http.StatusOK {
		t.Fatalf("providers status=%d want 200", rrProv.Code)
	}
	var prov map[string]any
	if err := json.Unmarshal(rrProv.Body.Bytes(), &prov); err != nil {
		t.Fatalf("unmarshal providers: %v", err)
	}
	if prov["oidc_enabled"] != false {
		t.Fatalf("oidc_enabled=%v want false", prov["oidc_enabled"])
	}

	// 3. /api/v1/public/ca.crt serves CA PEM.
	reqCA := httptest.NewRequest(http.MethodGet, "/api/v1/public/ca.crt", nil)
	rrCA := httptest.NewRecorder()
	p.Handler().ServeHTTP(rrCA, reqCA)
	if rrCA.Code != http.StatusOK {
		t.Fatalf("ca.crt status=%d want 200", rrCA.Code)
	}
	if !strings.Contains(rrCA.Header().Get("Content-Type"), "x-x509-ca-cert") {
		t.Fatalf("unexpected ca content-type=%q", rrCA.Header().Get("Content-Type"))
	}
	if !bytes.Equal(rrCA.Body.Bytes(), caPEM) {
		t.Fatalf("ca pem mismatch")
	}
}

func TestWave9VoicePreviewWAV(t *testing.T) {
	wav := synthesizePreviewWAV("local", "vc_demo")
	if len(wav) < 44 || string(wav[:4]) != "RIFF" || string(wav[8:12]) != "WAVE" {
		t.Fatalf("invalid synthesized WAV header: len=%d", len(wav))
	}
}

func TestWave9RedactOpsAssetsForTenant(t *testing.T) {
	opsCred := store.ProviderCred{
		ID:         "prc_ops_1",
		Name:       "平台默认模型",
		BaseURL:    "https://secret.internal/v1",
		ModelName:  "qwen4",
		AuthHeader: "X-API-Key",
		SecretHint: "••••1234",
		ManagedBy:  "ops",
	}
	redCred := redactOpsCredForTenant(opsCred)
	if redCred.BaseURL != "" || redCred.SecretHint != "" || redCred.AuthHeader != "" || redCred.ModelName != "" {
		t.Fatalf("ops cred leaked fields to tenant view: %+v", redCred)
	}
	if redCred.Name != opsCred.Name || redCred.ManagedBy != "ops" {
		t.Fatalf("ops cred lost display metadata: %+v", redCred)
	}

	opsTrunk := store.Trunk{
		ID:         "trk_ops_1",
		Name:       "平台外线池",
		Host:       "10.0.0.5",
		Port:       5060,
		AuthUser:   "gw_ops_1234",
		SecretHint: "••••9999",
		ManagedBy:  "ops",
	}
	redTrunk := redactOpsTrunkForTenant(opsTrunk)
	if redTrunk.Host != "" || redTrunk.Port != 0 || redTrunk.AuthUser != "" || redTrunk.SecretHint != "" {
		t.Fatalf("ops trunk leaked fields to tenant view: %+v", redTrunk)
	}
}

func TestWave9BurnBootstrapFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bootstrap.token")
	if err := os.WriteFile(path, []byte("secret-setup-code-64hex"), 0o600); err != nil {
		t.Fatalf("write bootstrap file: %v", err)
	}
	if err := burnBootstrapFile(path); err != nil {
		t.Fatalf("burnBootstrapFile: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("expected bootstrap file removed, got err=%v", err)
	}
	if err := burnBootstrapFile(path); err != nil {
		t.Fatalf("idempotent burnBootstrapFile: %v", err)
	}
}

func TestWave9EnrollByCodeInvalidTicket(t *testing.T) {
	p, err := NewPortal(Config{Edition: EditionOnPrem})
	if err != nil {
		t.Fatalf("NewPortal: %v", err)
	}
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	pubDER, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		t.Fatalf("MarshalPKIXPublicKey: %v", err)
	}
	sum := sha256.Sum256(pubDER)
	body, _ := json.Marshal(map[string]any{
		"enroll_ticket":   "et_nonexistent",
		"code6":           "123456",
		"pub_der_b64":     base64.StdEncoding.EncodeToString(pubDER),
		"fp_sha256_hex":   hex.EncodeToString(sum[:]),
		"challenge_sig_b64": "AAAA",
	})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/devices/enroll-by-code", bytes.NewReader(body))
	rr := httptest.NewRecorder()
	p.Handler().ServeHTTP(rr, req)
	// Without PG store, returns 500; verify route is registered (not 404).
	if rr.Code == http.StatusNotFound {
		t.Fatalf("enroll-by-code route not registered")
	}
}

func TestWave9ActivationCodeBruteForceLockout(t *testing.T) {
	p, err := NewPortal(Config{Edition: EditionOnPrem})
	if err != nil {
		t.Fatalf("NewPortal: %v", err)
	}
	ctx := httptest.NewRequest(http.MethodPost, "/", nil).Context()
	tid := "t_brute"
	realCode := "842917"
	if err := p.kv.Set(ctx, "tone:actcode_active:"+tid, realCode+":u_admin", 600_000_000_000); err != nil {
		t.Fatalf("set active code: %v", err)
	}
	if err := p.kv.Set(ctx, "tone:actcode:"+tid+":"+realCode, "u_admin", 600_000_000_000); err != nil {
		t.Fatalf("set legacy code: %v", err)
	}

	// 5 distinct wrong guesses must burn the real active code and lock out.
	wrongGuesses := []string{"000001", "000002", "000003", "000004", "000005"}
	for i, guess := range wrongGuesses {
		_, locked, ok := p.verifyTenantActivationCode(ctx, tid, guess)
		if ok {
			t.Fatalf("wrong guess %q unexpectedly succeeded", guess)
		}
		if i < 4 && locked {
			t.Fatalf("guess %d locked too early", i+1)
		}
		if i == 4 && !locked {
			t.Fatalf("5th distinct wrong guess did not trigger enroll_code_locked")
		}
	}

	// Subsequent submission of the real code must be rejected as locked and active keys must be gone.
	if _, locked, ok := p.verifyTenantActivationCode(ctx, tid, realCode); ok || !locked {
		t.Fatalf("real code after 5 wrong guesses: ok=%v locked=%v, want ok=false locked=true", ok, locked)
	}
	if _, exists, _ := p.kv.Get(ctx, "tone:actcode_active:"+tid); exists {
		t.Fatalf("active activation code was not burned on lockout")
	}
	if _, exists, _ := p.kv.Get(ctx, "tone:actcode:"+tid+":"+realCode); exists {
		t.Fatalf("legacy activation code key was not burned on lockout")
	}
}

func TestWave10DeterministicSubkeysAndLicenseParse(t *testing.T) {
	kek := bytes.Repeat([]byte{0x42}, 32)
	v1, err := seal.NewVault(kek, nil)
	if err != nil {
		t.Fatalf("NewVault 1: %v", err)
	}
	v2, err := seal.NewVault(kek, nil)
	if err != nil {
		t.Fatalf("NewVault 2: %v", err)
	}

	p1, err := NewPortal(Config{Edition: EditionOnPrem, Vault: v1})
	if err != nil {
		t.Fatalf("NewPortal 1: %v", err)
	}
	p2, err := NewPortal(Config{Edition: EditionOnPrem, Vault: v2})
	if err != nil {
		t.Fatalf("NewPortal 2: %v", err)
	}
	if !bytes.Equal(p1.cfg.TOTPEncKey, p2.cfg.TOTPEncKey) {
		t.Fatal("TOTPEncKey not deterministically derived across restarts")
	}
	if !bytes.Equal(p1.cfg.JWTSigningPriv, p2.cfg.JWTSigningPriv) {
		t.Fatal("JWTSigningPriv not deterministically derived across restarts")
	}
	if !bytes.Equal(p1.cfg.LicenseSignPriv, p2.cfg.LicenseSignPriv) {
		t.Fatal("LicenseSignPriv not deterministically derived across restarts")
	}

	now := time.Now().UTC().Truncate(time.Second)
	hostFP := computeHostFingerprint(EditionOnPrem)

	// 1. RFC3339 issued_at/expires_at + matching fingerprint_sha256 signed by derived LicenseSignPriv
	rfcBlob := p1.encodeSignedLicenseBlob("local", store.License{
		SerialNo:   "lic_rfc_01",
		Profile:    "baremetal",
		MaxDevices: 10,
		MaxSeats:   5,
		MaxLines:   10,
		IssuedAt:   now,
		ExpiresAt:  now.Add(30 * 24 * time.Hour),
	}, hostFP)
	lic1, err := p2.licenses.Parse("local", rfcBlob)
	if err != nil {
		t.Fatalf("Parse RFC3339 license across restart: %v", err)
	}
	if lic1.SerialNo != "lic_rfc_01" || !lic1.ExpiresAt.Equal(now.Add(30*24*time.Hour)) {
		t.Fatalf("unexpected parsed RFC3339 license: %+v", lic1)
	}

	// 2. Unix-second int64 issued_at/expires_at + empty fingerprint_sha256
	unixClaims := map[string]any{
		"serial_no":  "lic_unix_02",
		"profile":    "baremetal",
		"issued_at":  now.Unix(),
		"expires_at": now.Add(60 * 24 * time.Hour).Unix(),
	}
	cb, _ := json.Marshal(unixClaims)
	canon, _ := canonicalizeJSONBytes(cb)
	sig := ed25519.Sign(p1.cfg.LicenseSignPriv, canon)
	envBytes, _ := json.Marshal(map[string]any{
		"claims":      json.RawMessage(canon),
		"sig_ed25519": base64.StdEncoding.EncodeToString(sig),
	})
	lic2, err := p2.licenses.Parse("local", base64.StdEncoding.EncodeToString(envBytes))
	if err != nil {
		t.Fatalf("Parse Unix license: %v", err)
	}
	if lic2.SerialNo != "lic_unix_02" || !lic2.ExpiresAt.Equal(now.Add(60*24*time.Hour)) {
		t.Fatalf("unexpected parsed Unix license: %+v", lic2)
	}

	// 3. Mismatched non-empty fingerprint_sha256 MUST fail
	badBlob := p1.encodeSignedLicenseBlob("local", store.License{
		SerialNo:  "lic_bad_fp",
		Profile:   "baremetal",
		IssuedAt:  now,
		ExpiresAt: now.Add(30 * 24 * time.Hour),
	}, "0000000000000000000000000000000000000000000000000000000000000000")
	if _, err := p2.licenses.Parse("local", badBlob); err == nil {
		t.Fatal("expected mismatched fingerprint_sha256 to be rejected")
	}
}

func TestWave10SPAStaticFallbackAndMapBlock(t *testing.T) {
	webDir := t.TempDir()
	assetsDir := filepath.Join(webDir, "assets")
	if err := os.MkdirAll(assetsDir, 0o755); err != nil {
		t.Fatalf("mkdir assets: %v", err)
	}
	if err := os.WriteFile(filepath.Join(webDir, "index.html"), []byte("<html><body>tone-spa</body></html>"), 0o644); err != nil {
		t.Fatalf("write index: %v", err)
	}
	if err := os.WriteFile(filepath.Join(assetsDir, "app.js"), []byte("console.log('ok')"), 0o644); err != nil {
		t.Fatalf("write app.js: %v", err)
	}
	if err := os.WriteFile(filepath.Join(assetsDir, "app.js.map"), []byte(`{"version":3}`), 0o644); err != nil {
		t.Fatalf("write app.js.map: %v", err)
	}

	p, err := NewPortal(Config{Edition: EditionOnPrem, WebDistDir: webDir})
	if err != nil {
		t.Fatalf("NewPortal: %v", err)
	}

	// 1. Static asset served with immutable cache header
	rrAsset := httptest.NewRecorder()
	p.Handler().ServeHTTP(rrAsset, httptest.NewRequest(http.MethodGet, "/assets/app.js", nil))
	if rrAsset.Code != http.StatusOK || !strings.Contains(rrAsset.Body.String(), "console.log") {
		t.Fatalf("static asset status=%d body=%s", rrAsset.Code, rrAsset.Body.String())
	}
	if !strings.Contains(rrAsset.Header().Get("Cache-Control"), "immutable") {
		t.Fatalf("expected immutable Cache-Control, got %q", rrAsset.Header().Get("Cache-Control"))
	}

	// 2. Source map blocked with 404
	rrMap := httptest.NewRecorder()
	p.Handler().ServeHTTP(rrMap, httptest.NewRequest(http.MethodGet, "/assets/app.js.map", nil))
	if rrMap.Code != http.StatusNotFound {
		t.Fatalf("*.map status=%d want 404", rrMap.Code)
	}

	// 3. SPA route falls back to index.html
	rrSPA := httptest.NewRecorder()
	p.Handler().ServeHTTP(rrSPA, httptest.NewRequest(http.MethodGet, "/console/calls", nil))
	if rrSPA.Code != http.StatusOK || !strings.Contains(rrSPA.Body.String(), "tone-spa") {
		t.Fatalf("SPA fallback status=%d body=%s", rrSPA.Code, rrSPA.Body.String())
	}

	// 4. Unknown /api/ and /internal/ routes MUST NOT fall back to index.html
	for _, path := range []string{"/api/v1/does-not-exist", "/internal/does-not-exist"} {
		rrAPI := httptest.NewRecorder()
		p.Handler().ServeHTTP(rrAPI, httptest.NewRequest(http.MethodGet, path, nil))
		if rrAPI.Code != http.StatusNotFound {
			t.Fatalf("path %s status=%d want 404", path, rrAPI.Code)
		}
	}
}

func TestWave10LoopbackTicketSingleUseAndDialValidation(t *testing.T) {
	var seenTenant, seenRoute, seenUser, seenCtxTenant string
	loopbackSrv := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenTenant = r.Header.Get("X-Tenant-ID")
		seenRoute = r.Header.Get("X-Route-ID")
		seenUser = r.Header.Get("X-User-ID")
		if tid, err := tenant.ResolveID(r.Context(), tenant.ModeCloud); err == nil {
			seenCtxTenant = tid
		}
		w.WriteHeader(http.StatusOK)
	})

	p, err := NewPortal(Config{
		Edition:           EditionOnPrem,
		LoopbackWSHandler: loopbackSrv,
	})
	if err != nil {
		t.Fatalf("NewPortal: %v", err)
	}

	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	pubDER, _ := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	ctx := httptest.NewRequest(http.MethodPost, "/", nil).Context()
	_ = p.kv.Set(ctx, "tone:devpub:local:dev_lbt", base64.StdEncoding.EncodeToString(pubDER), time.Hour)
	_ = p.kv.Set(ctx, "tone:wss_grace:local:u_admin_lbt:dev_lbt", "ws_lbt_1|192.168.10.20", 30*time.Second)
	pubSum := sha256.Sum256(pubDER)
	pair, err := p.auth.IssueTokens(ctx, store.AuthCandidate{
		UserID: "u_admin_lbt", TenantID: "local", Role: "org_admin", AuthVer: 1, Status: "active",
	}, store.Device{
		ID: "dev_lbt", TenantID: "local", Status: "active", SessVer: 1, PubKey: pubDER,
	}, base64.RawURLEncoding.EncodeToString(pubSum[:]), "full")
	if err != nil {
		t.Fatalf("IssueTokens: %v", err)
	}

	// 1. Issue single-use loopback ticket
	rrTok := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/calls/loopback/ticket", pair.AccessToken, priv, "ws_lbt_1", map[string]any{
		"route_id": "rt_tpl_gov_hotline",
	}, nil)
	if rrTok.Code != http.StatusOK {
		t.Fatalf("loopback ticket status=%d body=%s", rrTok.Code, rrTok.Body.String())
	}
	var tokResp struct {
		Ticket    string `json:"ticket"`
		ExpiresIn int    `json:"expires_in"`
	}
	if err := json.Unmarshal(rrTok.Body.Bytes(), &tokResp); err != nil {
		t.Fatalf("decode ticket: %v", err)
	}
	if !strings.HasPrefix(tokResp.Ticket, "lbt_") || len(tokResp.Ticket) != 52 || tokResp.ExpiresIn != 60 {
		t.Fatalf("unexpected ticket response: %+v", tokResp)
	}

	// 2. First WS request with loopback_ticket succeeds
	rrWS1 := httptest.NewRecorder()
	p.Handler().ServeHTTP(rrWS1, httptest.NewRequest(http.MethodGet, "/api/v1/calls/loopback/ws?loopback_ticket="+tokResp.Ticket, nil))
	if rrWS1.Code != http.StatusOK {
		t.Fatalf("loopback ws first consume status=%d body=%s", rrWS1.Code, rrWS1.Body.String())
	}
	if seenTenant != "local" || seenRoute != "rt_tpl_gov_hotline" || seenUser != "u_admin_lbt" || seenCtxTenant != "local" {
		t.Fatalf("unexpected forwarded headers/ctx: tenant=%q route=%q user=%q ctxTenant=%q", seenTenant, seenRoute, seenUser, seenCtxTenant)
	}

	// 3. Replaying the same loopback_ticket MUST fail with 401
	rrWS2 := httptest.NewRecorder()
	p.Handler().ServeHTTP(rrWS2, httptest.NewRequest(http.MethodGet, "/api/v1/calls/loopback/ws?loopback_ticket="+tokResp.Ticket, nil))
	if rrWS2.Code != http.StatusUnauthorized {
		t.Fatalf("loopback ws replay status=%d want 401", rrWS2.Code)
	}

	// 4. ?token= fallback still works
	rrWS3 := httptest.NewRecorder()
	p.Handler().ServeHTTP(rrWS3, httptest.NewRequest(http.MethodGet, "/api/v1/calls/loopback/ws?token="+pair.AccessToken+"&route_id=rt_fallback", nil))
	if rrWS3.Code != http.StatusOK || seenRoute != "rt_fallback" {
		t.Fatalf("loopback ws token fallback status=%d route=%q", rrWS3.Code, seenRoute)
	}

	// 5. POST /api/v1/calls/dial validates callee and returns 422 trunk_not_ready when no trunk exists
	rrBadCallee := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/calls/dial", pair.AccessToken, priv, "ws_lbt_1", map[string]any{
		"callee": "abc",
	}, nil)
	if rrBadCallee.Code != http.StatusBadRequest {
		t.Fatalf("bad callee status=%d want 400", rrBadCallee.Code)
	}
	rrNoTrunk := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/calls/dial", pair.AccessToken, priv, "ws_lbt_1", map[string]any{
		"callee": "13800138000",
	}, nil)
	if rrNoTrunk.Code != http.StatusUnprocessableEntity || !strings.Contains(rrNoTrunk.Body.String(), "trunk_not_ready") {
		t.Fatalf("no trunk status=%d body=%s", rrNoTrunk.Code, rrNoTrunk.Body.String())
	}

	// 6. Template alias mapping
	cases := map[string]string{
		"gov_hotline":      "gov_hotline",
		"service_followup": "cs_callback",
		"cs_callback":      "cs_callback",
		"campus_repair":    "park_repair",
		"park_repair":      "park_repair",
		"notice_confirm":   "notice_confirm",
	}
	for in, want := range cases {
		if got := resolveOnboardTemplateKey(in); got != want {
			t.Fatalf("resolveOnboardTemplateKey(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestWave15LocalOmniVaultPolicyAndProbePG(t *testing.T) {
	t.Setenv("TONE_SEAL_KEY_FILE", filepath.Join(t.TempDir(), "seal_secret"))
	st := openBizTestStore(t)
	ctx := context.Background()
	kv := NewMemKV(time.Now)

	p, err := NewPortal(Config{
		Edition: EditionOnPrem,
		Store:   st,
		KV:      kv,
	})
	if err != nil {
		t.Fatalf("NewPortal: %v", err)
	}
	defer p.Hub().Close()

	// 1. /api/v1/meta defaults to brand.name == "Tone".
	rrMeta := httptest.NewRecorder()
	p.Handler().ServeHTTP(rrMeta, httptest.NewRequest(http.MethodGet, "/api/v1/meta", nil))
	if rrMeta.Code != http.StatusOK {
		t.Fatalf("meta status=%d body=%s", rrMeta.Code, rrMeta.Body.String())
	}
	var metaResp struct {
		Brand struct {
			Name string `json:"name"`
		} `json:"brand"`
	}
	if err := json.Unmarshal(rrMeta.Body.Bytes(), &metaResp); err != nil {
		t.Fatalf("decode meta: %v", err)
	}
	if metaResp.Brand.Name != "Tone" {
		t.Fatalf("meta brand.name=%q want %q", metaResp.Brand.Name, "Tone")
	}

	// Provision isolated tenant + org_admin.
	suffix := store.NewUUIDv7()[24:]
	tid := "t_omni_" + suffix
	adminHash, err := p.auth.HashPassword("ToneAdmin#2026!")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	if _, err := st.ProvisionTenant(ctx, "sys", store.Tenant{
		TenantID: tid,
		Code:     "omni" + suffix,
		Name:     "Omni Vault Org",
		Edition:  EditionOnPrem,
		Tier:     "flagship",
		Status:   "active",
	}, "admin_"+suffix, "Omni Admin", adminHash); err != nil {
		t.Fatalf("ProvisionTenant: %v", err)
	}
	users, err := st.ListUsers(ctx, tid, store.UserFilter{})
	if err != nil || len(users) == 0 {
		t.Fatalf("ListUsers: %v len=%d", err, len(users))
	}
	adminID := users[0].ID
	adminPriv, adminPubDER, _, _ := genDeviceKeypair(t)
	pubSum := sha256.Sum256(adminPubDER)
	dev, err := st.EnrollPhysicalDevice(ctx, tid, store.DeviceEnroll{
		Kind:     "physical",
		SlotKey:  "slot_omni_" + suffix,
		Label:    "Tone Desk",
		PubKey:   adminPubDER,
		FPSHA256: pubSum[:],
		Status:   "active",
	})
	if err != nil {
		t.Fatalf("EnrollPhysicalDevice: %v", err)
	}
	jkt := base64.RawURLEncoding.EncodeToString(pubSum[:])
	connID := "ws_omni_" + suffix
	_ = kv.Set(ctx, "tone:wss_grace:"+tid+":"+adminID+":"+dev.ID, connID+"|192.168.10.20", time.Minute)
	toks, err := p.auth.IssueTokens(ctx, store.AuthCandidate{
		TenantID: tid,
		UserID:   adminID,
		Role:     "org_admin",
		AuthVer:  users[0].AuthVer,
		Status:   "active",
	}, dev, jkt, "full")
	if err != nil {
		t.Fatalf("IssueTokens: %v", err)
	}

	// 2. Saving local_omni rejects public IP and all protected internal ports on onprem.
	blockedURLs := []string{
		"http://8.8.8.8:8007",
		"ws://1.1.1.1:8007/v1/realtime",
		"http://127.0.0.1:8081",
		"http://127.0.0.1:18080",
		"http://127.0.0.1:5432",
		"http://127.0.0.1:6379",
		"http://127.0.0.1:17830",
	}
	for _, badURL := range blockedURLs {
		rrBad := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/creds", toks.AccessToken, adminPriv, connID, map[string]any{
			"category":    "realtime",
			"protocol":    "local_omni",
			"name":        "Blocked Omni",
			"base_url":    badURL,
			"auth_scheme": "none",
		}, nil)
		if rrBad.Code != http.StatusUnprocessableEntity {
			t.Fatalf("expected 422 for blocked local_omni url %q, got %d body=%s", badURL, rrBad.Code, rrBad.Body.String())
		}
		rrProbeBad := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/providers/test", toks.AccessToken, adminPriv, connID, map[string]any{
			"category":    "realtime",
			"protocol":    "local_omni",
			"base_url":    badURL,
			"auth_scheme": "none",
		}, nil)
		if rrProbeBad.Code != http.StatusUnprocessableEntity {
			t.Fatalf("expected 422 for blocked local_omni probe %q, got %d body=%s", badURL, rrProbeBad.Code, rrProbeBad.Body.String())
		}
	}

	// 3. Reject non-realtime category and invalid canonical extra_cfg fields.
	rrWrongCat := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/creds", toks.AccessToken, adminPriv, connID, map[string]any{
		"category":    "asr",
		"protocol":    "local_omni",
		"name":        "Wrong Cat",
		"base_url":    "http://10.10.0.8:8007",
		"auth_scheme": "none",
	}, nil)
	if rrWrongCat.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for non-realtime local_omni, got %d body=%s", rrWrongCat.Code, rrWrongCat.Body.String())
	}

	// 4. Saving local_omni succeeds for local/LAN URL with canonical extra_cfg and probes cleanly.
	omniSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"Qwen3-Omni-30B-A3B"}]}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer omniSrv.Close()

	rrSave := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/creds", toks.AccessToken, adminPriv, connID, map[string]any{
		"category":    "realtime",
		"protocol":    "local_omni",
		"name":        "Local Omni LAN",
		"base_url":    omniSrv.URL,
		"model_name":  "Qwen3-Omni-30B-A3B",
		"auth_scheme": "none",
		"extra_cfg": map[string]any{
			"transport":   "http_audio",
			"voice_out":   "native_audio",
			"sample_rate": 24000,
			"omni_voice":  "Chelsie",
		},
	}, nil)
	if rrSave.Code != http.StatusCreated {
		t.Fatalf("save local_omni status=%d body=%s", rrSave.Code, rrSave.Body.String())
	}
	var saved store.ProviderCred
	if err := json.Unmarshal(rrSave.Body.Bytes(), &saved); err != nil {
		t.Fatalf("decode saved cred: %v", err)
	}
	if saved.Protocol != "local_omni" || saved.Category != "realtime" {
		t.Fatalf("unexpected saved cred: %+v", saved)
	}
	var savedExtra map[string]any
	if err := json.Unmarshal(saved.ExtraCfg, &savedExtra); err != nil {
		t.Fatalf("decode extra_cfg: %v", err)
	}
	if savedExtra["transport"] != "http_audio" || savedExtra["voice_out"] != "native_audio" || savedExtra["sample_rate"] != float64(24000) || savedExtra["omni_voice"] != "Chelsie" {
		t.Fatalf("unexpected normalized extra_cfg: %+v", savedExtra)
	}

	rrTest := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/providers/test", toks.AccessToken, adminPriv, connID, map[string]any{
		"cred_id": saved.ID,
	}, nil)
	if rrTest.Code != http.StatusOK {
		t.Fatalf("probe local_omni status=%d body=%s", rrTest.Code, rrTest.Body.String())
	}
	var probeResp struct {
		OK        bool  `json:"ok"`
		LatencyMS int64 `json:"latency_ms"`
	}
	if err := json.Unmarshal(rrTest.Body.Bytes(), &probeResp); err != nil {
		t.Fatalf("decode probeResp: %v", err)
	}
	if !probeResp.OK {
		t.Fatalf("expected probe ok=true, got body=%s", rrTest.Body.String())
	}
}
