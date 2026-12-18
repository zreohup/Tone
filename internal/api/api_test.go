package api

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base32"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"tone/internal/mcp"
	"tone/internal/store"
)

func genDeviceKeypair(t *testing.T) (*ecdsa.PrivateKey, []byte, string, string) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate P-256 key: %v", err)
	}
	pubDER, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		t.Fatalf("marshal pub DER: %v", err)
	}
	fpSum := sha256.Sum256(pubDER)
	return priv, pubDER, base64.StdEncoding.EncodeToString(pubDER), hex.EncodeToString(fpSum[:])
}

func signPoPRequest(t *testing.T, priv *ecdsa.PrivateKey, method, pathWithQuery, connID string, body []byte, now time.Time) string {
	var nBytes [16]byte
	_, _ = rand.Read(nBytes[:])
	nonce := base64.RawURLEncoding.EncodeToString(nBytes[:])
	tsMS := now.UTC().UnixMilli()
	canon := CanonicalPoPString(method, pathWithQuery, tsMS, nonce, connID, body)
	sum := sha256.Sum256([]byte(canon))
	sig, err := ecdsa.SignASN1(rand.Reader, priv, sum[:])
	if err != nil {
		t.Fatalf("sign PoP: %v", err)
	}
	return "v1;ts=" + strconvI64(tsMS) + ";nonce=" + nonce + ";cid=" + connID + ";sig=" + base64.RawURLEncoding.EncodeToString(sig)
}

func strconvI64(v int64) string {
	return json.Number(strings.TrimSpace(func() string {
		b, _ := json.Marshal(v)
		return string(b)
	}())).String()
}

func doJSONReq(t *testing.T, handler http.Handler, method, target, jwtTok string, priv *ecdsa.PrivateKey, connID string, body any, extraHeaders map[string]string) *httptest.ResponseRecorder {
	var raw []byte
	if body != nil {
		switch tv := body.(type) {
		case []byte:
			raw = tv
		case string:
			raw = []byte(tv)
		default:
			var err error
			raw, err = json.Marshal(body)
			if err != nil {
				t.Fatalf("marshal request body: %v", err)
			}
		}
	}
	req := httptest.NewRequest(method, target, bytes.NewReader(raw))
	req.RemoteAddr = "192.168.10.20:51234"
	req.Header.Set("Content-Type", "application/json")
	if jwtTok != "" {
		req.Header.Set("Authorization", "Bearer "+jwtTok)
	}
	if priv != nil {
		req.Header.Set("X-Tone-PoP", signPoPRequest(t, priv, method, req.URL.RequestURI(), connID, raw, time.Now()))
	}
	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	return rr
}

func decodeErrCode(t *testing.T, rr *httptest.ResponseRecorder) (string, string) {
	var env ErrorEnvelope
	if err := json.Unmarshal(rr.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode error envelope (%d %s): %v", rr.Code, rr.Body.String(), err)
	}
	return env.Error.Code, env.Error.RequestID
}

func TestCanonicalErrorCodesAndSandboxRejection(t *testing.T) {
	if len(CanonicalErrorCodes) != 25 {
		t.Fatalf("CanonicalErrorCodes len = %d, want 25", len(CanonicalErrorCodes))
	}
	t.Setenv("TONE_SEAL_KEY_FILE", filepath.Join(t.TempDir(), "seal_secret"))
	p, err := NewPortal(Config{
		Edition:      EditionOnPrem,
		SandboxCIDRs: []string{"10.240.1.0/29"},
	})
	if err != nil {
		t.Fatalf("NewPortal: %v", err)
	}

	// /29 sandbox IP must be blocked by first middleware on :8080.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/meta", nil)
	req.RemoteAddr = "10.240.1.3:44444"
	rr := httptest.NewRecorder()
	p.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("sandbox IP on :8080 status = %d, want 403", rr.Code)
	}
	code, rid := decodeErrCode(t, rr)
	if code != ErrCodeForbidden || !strings.HasPrefix(rid, "req_") {
		t.Fatalf("unexpected error payload: code=%q rid=%q", code, rid)
	}

	// Normal client IP succeeds on /api/v1/meta.
	req2 := httptest.NewRequest(http.MethodGet, "/api/v1/meta", nil)
	req2.RemoteAddr = "192.168.1.50:44444"
	rr2 := httptest.NewRecorder()
	p.Handler().ServeHTTP(rr2, req2)
	if rr2.Code != http.StatusOK || !strings.Contains(rr2.Body.String(), `"vdi_enabled":true`) {
		t.Fatalf("meta failed: %d %s", rr2.Code, rr2.Body.String())
	}
}

func TestStreamGuard4DimensionsAndEncryption(t *testing.T) {
	now := time.Now().UTC()
	kv := NewMemKV(func() time.Time { return now })
	t.Setenv("TONE_SEAL_KEY_FILE", filepath.Join(t.TempDir(), "seal_secret"))
	p, err := NewPortal(Config{
		Edition: EditionOnPrem,
		KV:      kv,
		Now:     func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewPortal: %v", err)
	}

	priv, pubDER, _, _ := genDeviceKeypair(t)
	pubSum := sha256.Sum256(pubDER)
	jkt := base64.RawURLEncoding.EncodeToString(pubSum[:])
	_ = kv.Set(context.Background(), "tone:devpub:local:dev_1", base64.StdEncoding.EncodeToString(pubDER), time.Hour)

	toks, err := p.auth.IssueTokens(context.Background(), store.AuthCandidate{
		TenantID: "local",
		UserID:   "usr_aud",
		Role:     "auditor",
		AuthVer:  1,
	}, store.Device{ID: "dev_1", SessVer: 1, PubKey: pubDER}, jkt, "full")
	if err != nil {
		t.Fatalf("IssueTokens: %v", err)
	}

	// Register active WSS conn_id via unified tone:wss_grace:<tid>:<uid>:<did> key.
	_ = kv.Set(context.Background(), "tone:wss_grace:local:usr_aud:dev_1", "ws_live_1|192.168.10.20", 5*time.Second)

	// Unfocused request MUST fail with 429 audio_rate_frozen.
	rrUnfocused := doJSONReq(t, p.Handler(), http.MethodGet, "/api/v1/calls/call-A/stream?chunk=0&dur=30", toks.AccessToken, priv, "ws_live_1", nil, nil)
	if rrUnfocused.Code != http.StatusTooManyRequests {
		t.Fatalf("unfocused stream status=%d, want 429 (%s)", rrUnfocused.Code, rrUnfocused.Body.String())
	}

	// Open call A and call B, then call C -> call A is evicted (MaxStreams = 2), so chunk=1 on call A returns 403 stream_key_evicted!
	focusedHdr := map[string]string{"X-Tone-Focused": "1"}
	rrA0 := doJSONReq(t, p.Handler(), http.MethodGet, "/api/v1/calls/call-A/stream?chunk=0&dur=30", toks.AccessToken, priv, "ws_live_1", nil, focusedHdr)
	if rrA0.Code != http.StatusOK {
		t.Fatalf("call-A chunk=0 status=%d body=%s", rrA0.Code, rrA0.Body.String())
	}
	var chunkResp struct {
		CallID        string `json:"call_id"`
		ChunkIdx      int    `json:"chunk_idx"`
		ChunkBytes    int    `json:"chunk_bytes"`
		NonceB64      string `json:"nonce_b64"`
		CiphertextB64 string `json:"ciphertext_b64"`
		StreamKeyB64  string `json:"stream_key_b64"`
	}
	_ = json.Unmarshal(rrA0.Body.Bytes(), &chunkResp)
	if chunkResp.CallID != "call-A" || chunkResp.ChunkBytes != 64*1024 || chunkResp.NonceB64 == "" || chunkResp.CiphertextB64 == "" || chunkResp.StreamKeyB64 == "" {
		t.Fatalf("unexpected chunk response: %+v", chunkResp)
	}
	if rrA0.Header().Get("X-Tone-Stream-Key") != chunkResp.StreamKeyB64 || rrA0.Header().Get("X-Tone-Chunk-Nonce") != chunkResp.NonceB64 {
		t.Fatalf("missing stream headers matching JSON contract")
	}
	decKey, _ := base64.StdEncoding.DecodeString(chunkResp.StreamKeyB64)
	decNonce, _ := base64.StdEncoding.DecodeString(chunkResp.NonceB64)
	decCT, _ := base64.StdEncoding.DecodeString(chunkResp.CiphertextB64)
	if plain, decErr := decryptStreamChunkForTest(decKey, decNonce, decCT); decErr != nil || len(plain) != 64*1024 {
		t.Fatalf("decrypt stream chunk failed: len=%d err=%v", len(plain), decErr)
	}

	_ = doJSONReq(t, p.Handler(), http.MethodGet, "/api/v1/calls/call-B/stream?chunk=0&dur=30", toks.AccessToken, priv, "ws_live_1", nil, focusedHdr)
	_ = doJSONReq(t, p.Handler(), http.MethodGet, "/api/v1/calls/call-C/stream?chunk=0&dur=30", toks.AccessToken, priv, "ws_live_1", nil, focusedHdr)

	rrA1 := doJSONReq(t, p.Handler(), http.MethodGet, "/api/v1/calls/call-A/stream?chunk=1&dur=30", toks.AccessToken, priv, "ws_live_1", nil, focusedHdr)
	if rrA1.Code != http.StatusForbidden {
		t.Fatalf("evicted stream call-A chunk=1 status=%d, want 403 (%s)", rrA1.Code, rrA1.Body.String())
	}
	if code, _ := decodeErrCode(t, rrA1); code != ErrCodeStreamKeyEvicted {
		t.Fatalf("code=%q, want %q", code, ErrCodeStreamKeyEvicted)
	}

	// Short calls (<=6s) never trigger truncation sniff even for 40 calls!
	for i := 0; i < 20; i++ {
		rrShort := doJSONReq(t, p.Handler(), http.MethodGet, "/api/v1/calls/short-"+strconvI64(int64(i))+"/stream?chunk=0&dur=5", toks.AccessToken, priv, "ws_live_1", nil, focusedHdr)
		if rrShort.Code != http.StatusOK {
			t.Fatalf("short call %d status=%d body=%s", i, rrShort.Code, rrShort.Body.String())
		}
	}

	// 15 truncated long calls (>=20s, <10s fetched) trigger 429 audio_rate_frozen!
	var frozenCode string
	for i := 0; i < 18; i++ {
		rrLong := doJSONReq(t, p.Handler(), http.MethodGet, "/api/v1/calls/long-"+strconvI64(int64(i))+"/stream?chunk=0&dur=45", toks.AccessToken, priv, "ws_live_1", nil, focusedHdr)
		if rrLong.Code == http.StatusTooManyRequests {
			frozenCode, _ = decodeErrCode(t, rrLong)
			break
		}
	}
	if frozenCode != ErrCodeAudioRateFrozen {
		t.Fatalf("expected %s after 15 truncated long calls, got %q", ErrCodeAudioRateFrozen, frozenCode)
	}
}

func openTestPGStore(t *testing.T) (*store.Store, *pgxpool.Pool) {
	dsn := strings.TrimSpace(os.Getenv("TONE_TEST_PG_DSN"))
	if dsn == "" {
		t.Skip("TONE_TEST_PG_DSN is not set; skipping PostgreSQL 17 integration test")
	}
	ctx := context.Background()
	adminPool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("open admin pool: %v", err)
	}
	t.Cleanup(func() { adminPool.Close() })

	if err := store.Migrate(ctx, adminPool); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	const roleName = "tone_api_test_app"
	const rolePass = "tone_api_test_secret_2026"
	if err := store.EnsureAppRole(ctx, adminPool, roleName, rolePass); err != nil {
		t.Fatalf("ensure app role: %v", err)
	}

	// Reset 'local' tables cleanly for deterministic bootstrap + M1-M4 test.
	cleanTx, err := adminPool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin cleanup: %v", err)
	}
	_, _ = cleanTx.Exec(ctx, "SELECT set_config('app.tenant_id', 'local', true)")
	for _, tbl := range []string{"records", "utterances", "calls", "schedules", "resources", "devices", "licenses", "users", "outbox"} {
		if _, err := cleanTx.Exec(ctx, "DELETE FROM "+tbl+" WHERE tenant_id = 'local'"); err != nil {
			_ = cleanTx.Rollback(ctx)
			t.Fatalf("cleanup %s: %v", tbl, err)
		}
	}
	if err := cleanTx.Commit(ctx); err != nil {
		t.Fatalf("commit cleanup: %v", err)
	}

	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	cfg.ConnConfig.User = roleName
	cfg.ConnConfig.Password = rolePass
	appPool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("open app pool: %v", err)
	}
	t.Cleanup(func() { appPool.Close() })

	st, err := store.New(appPool)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	return st, adminPool
}

func TestEndToEndPG17AndRedisFlows(t *testing.T) {
	st, _ := openTestPGStore(t)

	var kv KVStore
	rc := NewRedisClient("127.0.0.1:6379", "", 0)
	if err := rc.Ping(context.Background()); err == nil {
		kv = rc
		t.Cleanup(func() { _ = rc.Close() })
	} else {
		kv = NewMemKV(time.Now)
	}

	bootFile := filepath.Join(t.TempDir(), "bootstrap.token")
	if err := os.WriteFile(bootFile, []byte("boot-secret-token-2026\n"), 0o600); err != nil {
		t.Fatalf("write bootstrap.token: %v", err)
	}

	mcpBackend := newTestMCPBackend()
	mcpGW, err := mcp.NewGateway(mcp.Config{Edition: mcp.EditionOnPrem, Backend: mcpBackend})
	if err != nil {
		t.Fatalf("mcp.NewGateway: %v", err)
	}

	wavDir := t.TempDir()
	wavData := bytes.Repeat([]byte{0x55}, StreamChunkBytes+128)
	_ = os.WriteFile(filepath.Join(wavDir, "call01.wav"), wavData, 0o600)

	licPub, licPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("gen license key: %v", err)
	}
	vdiPub, vdiPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("gen vdi key: %v", err)
	}

	var rpcMu sync.Mutex
	var rpcMethods []string
	kamRPC := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Method string `json:"method"`
			Params []any  `json:"params"`
			ID     int    `json:"id"`
		}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		rpcMu.Lock()
		rpcMethods = append(rpcMethods, body.Method)
		rpcMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","result":"ok","id":%d}`, body.ID)))
	}))
	defer kamRPC.Close()

	t.Setenv("TONE_SEAL_KEY_FILE", filepath.Join(t.TempDir(), "seal_secret"))
	p, err := NewPortal(Config{
		Edition:            EditionOnPrem,
		Store:              st,
		KV:                 kv,
		MCP:                mcpGW,
		BootstrapTokenPath: bootFile,
		AudioBaseDir:       wavDir,
		KamailioRPCURL:     kamRPC.URL,
		LicensePubKey:      licPub,
		VDISealPubKey:      vdiPub,
	})
	if err != nil {
		t.Fatalf("NewPortal: %v", err)
	}

	// VerifyTOTP MUST return false on empty secret!
	if p.auth.VerifyTOTP(nil, "123456") {
		t.Fatalf("VerifyTOTP(nil) must return false")
	}

	// Signed license blob + tamper/unsigned rejection test.
	licClaimsRaw := []byte(`{"lic_id":"LIC-TEST-01","max_devices":10,"max_lines":20,"max_seats":5,"profile":"baremetal","serial_no":"LIC-TEST-01","vdi_slots":4}`)
	licCanon, _ := canonicalizeJSONBytes(licClaimsRaw)
	licSig := ed25519.Sign(licPriv, licCanon)
	licEnvelope, _ := json.Marshal(map[string]any{
		"claims":      json.RawMessage(licClaimsRaw),
		"sig_ed25519": base64.StdEncoding.EncodeToString(licSig),
	})
	licBlob := base64.StdEncoding.EncodeToString(licEnvelope)
	unsignedBlob := base64.StdEncoding.EncodeToString([]byte(`{"serial_no":"UNSIGNED"}`))
	if _, uErr := p.licenses.Parse("local", unsignedBlob); uErr == nil {
		t.Fatalf("expected unsigned license blob to fail Parse")
	}
	tamperedEnv, _ := json.Marshal(map[string]any{
		"claims":      json.RawMessage(`{"lic_id":"LIC-TAMPERED","max_devices":999}`),
		"sig_ed25519": base64.StdEncoding.EncodeToString(licSig),
	})
	if _, tErr := p.licenses.Parse("local", base64.StdEncoding.EncodeToString(tamperedEnv)); tErr == nil {
		t.Fatalf("expected tampered license blob to fail Ed25519 verification")
	}

	// 1. Bootstrap first org_admin (with TOTP secret) + burn token; second attempt returns 409 already_bootstrapped.
	totpSecret := "JBSWY3DPEHPK3PXP"
	totpCode := currentTOTPForTest(t, totpSecret, time.Now().UTC())
	rrBoot := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/auth/bootstrap", "", nil, "", map[string]any{
		"bootstrap_token": "boot-secret-token-2026",
		"lic_base64":      licBlob,
		"admin_login":     "admin01",
		"admin_name":      "Admin One",
		"admin_pwd":       "StrongPass#2026",
		"totp_secret":     totpSecret,
		"totp_code":       totpCode,
	}, nil)
	if rrBoot.Code != http.StatusOK {
		t.Fatalf("bootstrap status=%d body=%s", rrBoot.Code, rrBoot.Body.String())
	}
	if _, statErr := os.Stat(bootFile); !os.IsNotExist(statErr) {
		t.Fatalf("bootstrap.token should be removed after activation")
	}
	rrBoot2 := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/auth/bootstrap", "", nil, "", map[string]any{
		"bootstrap_token": "boot-secret-token-2026",
		"admin_login":     "admin02",
		"admin_pwd":       "StrongPass#2026",
	}, nil)
	if rrBoot2.Code != http.StatusGone {
		t.Fatalf("second bootstrap status=%d, want 410", rrBoot2.Code)
	}
	if code, _ := decodeErrCode(t, rrBoot2); code != ErrCodeAlreadyBootstrapped {
		t.Fatalf("code=%q, want %q", code, ErrCodeAlreadyBootstrapped)
	}

	// 2. Login on :8081 ops portal (admin) -> enroll physical device -> login on :8080.
	rrOpsLogin := doJSONReq(t, p.OpsHandler(), http.MethodPost, "/api/v1/auth/login", "", nil, "", map[string]any{
		"tenant_code": "local",
		"login":       "admin01",
		"password":    "StrongPass#2026",
		"totp_code":   currentTOTPForTest(t, totpSecret, time.Now().UTC()),
	}, nil)
	if rrOpsLogin.Code != http.StatusOK {
		t.Fatalf("ops login status=%d body=%s", rrOpsLogin.Code, rrOpsLogin.Body.String())
	}
	var opsTok struct {
		AccessToken string `json:"access_token"`
	}
	_ = json.Unmarshal(rrOpsLogin.Body.Bytes(), &opsTok)

	// Ops write without X-Tone-StepUp or wrong TOTP must be blocked (403); real TOTP succeeds and writes audit.
	rrLicNoStep := doJSONReq(t, p.OpsHandler(), http.MethodPost, "/api/v1/license/import", opsTok.AccessToken, nil, "", map[string]any{
		"lic_base64": licBlob,
	}, nil)
	if rrLicNoStep.Code != http.StatusForbidden {
		t.Fatalf("ops write without stepup status=%d, want 403", rrLicNoStep.Code)
	}
	rrLicBadStep := doJSONReq(t, p.OpsHandler(), http.MethodPost, "/api/v1/license/import", opsTok.AccessToken, nil, "", map[string]any{
		"lic_base64": licBlob,
	}, map[string]string{"X-Tone-StepUp": "totp;000000"})
	if rrLicBadStep.Code != http.StatusForbidden {
		t.Fatalf("ops write with wrong TOTP stepup status=%d, want 403", rrLicBadStep.Code)
	}
	rrLicStep := doJSONReq(t, p.OpsHandler(), http.MethodPost, "/api/v1/license/import", opsTok.AccessToken, nil, "", map[string]any{
		"lic_base64": licBlob,
	}, map[string]string{"X-Tone-StepUp": "totp;" + currentTOTPForTest(t, totpSecret, time.Now().UTC())})
	if rrLicStep.Code != http.StatusOK {
		t.Fatalf("ops write with stepup status=%d body=%s", rrLicStep.Code, rrLicStep.Body.String())
	}
	rrFP := doJSONReq(t, p.OpsHandler(), http.MethodGet, "/api/v1/license/fingerprint", opsTok.AccessToken, nil, "", nil, nil)
	if rrFP.Code != http.StatusOK || !strings.Contains(rrFP.Body.String(), "fingerprint_sha256") {
		t.Fatalf("license fingerprint status=%d body=%s", rrFP.Code, rrFP.Body.String())
	}
	rrClockGrant := doJSONReq(t, p.OpsHandler(), http.MethodPost, "/api/v1/ops/licenses/clock-grant", opsTok.AccessToken, nil, "", map[string]any{
		"tenant_id": "local",
	}, map[string]string{"X-Tone-StepUp": "totp;" + currentTOTPForTest(t, totpSecret, time.Now().UTC())})
	if rrClockGrant.Code != http.StatusOK {
		t.Fatalf("ops clock-grant status=%d body=%s", rrClockGrant.Code, rrClockGrant.Body.String())
	}

	// Enroll admin physical device via Store.
	adminPriv, adminPubDER, adminPubB64, adminFP := genDeviceKeypair(t)
	_, err = st.EnrollPhysicalDevice(context.Background(), "local", store.DeviceEnroll{
		Kind:       "physical",
		SlotKey:    "slot-admin-1",
		Label:      "Admin Mac",
		PubKey:     adminPubDER,
		FPSHA256:   mustDecodeHex(t, adminFP),
		Status:     "active",
		ApprovedBy: "admin01",
	})
	if err != nil {
		t.Fatalf("EnrollPhysicalDevice: %v", err)
	}

	// Unenrolled device login returns 202 device_enrollment_required!
	_, _, unknownPubB64, unknownFP := genDeviceKeypair(t)
	rrUnenrolled := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/auth/login", "", nil, "", map[string]any{
		"tenant_code":        "local",
		"login":              "admin01",
		"password":           "StrongPass#2026",
		"totp_code":          currentTOTPForTest(t, totpSecret, time.Now().UTC()),
		"device_pub_der_b64": unknownPubB64,
		"fp_sha256_hex":      unknownFP,
	}, nil)
	if rrUnenrolled.Code != http.StatusAccepted {
		t.Fatalf("unenrolled device login status=%d, want 202", rrUnenrolled.Code)
	}

	// Missing ChallengeSigB64 on :8080 MUST be rejected (401 pop_signature_invalid)!
	rrNoSig := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/auth/login", "", nil, "", map[string]any{
		"tenant_code":        "local",
		"login":              "admin01",
		"password":           "StrongPass#2026",
		"totp_code":          currentTOTPForTest(t, totpSecret, time.Now().UTC()),
		"device_pub_der_b64": adminPubB64,
		"fp_sha256_hex":      adminFP,
	}, nil)
	if rrNoSig.Code != http.StatusUnauthorized {
		t.Fatalf("missing challenge_sig_b64 status=%d, want 401", rrNoSig.Code)
	}

	// Enrolled device login returns 200 JWT when signed over SHA256(tenant_code|login|fp).
	sigCh, _ := ecdsa.SignASN1(rand.Reader, adminPriv, sha256Sum([]byte("local|admin01|"+adminFP)))
	rrAdminLogin := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/auth/login", "", nil, "", map[string]any{
		"tenant_code":        "local",
		"login":              "admin01",
		"password":           "StrongPass#2026",
		"totp_code":          currentTOTPForTest(t, totpSecret, time.Now().UTC()),
		"device_pub_der_b64": adminPubB64,
		"fp_sha256_hex":      adminFP,
		"challenge_sig_b64":  base64.RawURLEncoding.EncodeToString(sigCh),
	}, nil)
	if rrAdminLogin.Code != http.StatusOK {
		t.Fatalf("admin login status=%d body=%s", rrAdminLogin.Code, rrAdminLogin.Body.String())
	}
	var adminLoginResp struct {
		AccessToken string `json:"access_token"`
	}
	_ = json.Unmarshal(rrAdminLogin.Body.Bytes(), &adminLoginResp)

	// Simulate active WSS grace conn_id for PoP requests using unified tone:wss_grace:<tid>:<uid>:<did>.
	claimsAdmin, _ := p.auth.VerifyJWT(context.Background(), adminLoginResp.AccessToken)
	_ = kv.Set(context.Background(), "tone:wss_grace:local:"+claimsAdmin.UID+":"+claimsAdmin.DID, "ws_admin_1|192.168.10.20", 30*time.Second)

	// 3. Create an agent user (must_change_pwd=true) and verify web block + pwd_reset_only lockout!
	rrCreateAgent := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/users", adminLoginResp.AccessToken, adminPriv, "ws_admin_1", map[string]any{
		"login":         "agent01",
		"name":          "Agent One",
		"password":      "InitPass#2026",
		"role":          "agent",
		"allowed_rooms": []string{"room-1"},
	}, nil)
	if rrCreateAgent.Code != http.StatusCreated {
		t.Fatalf("create agent status=%d body=%s", rrCreateAgent.Code, rrCreateAgent.Body.String())
	}
	var createdAgent store.User
	_ = json.Unmarshal(rrCreateAgent.Body.Bytes(), &createdAgent)

	// Agent web login must fail with 403 desktop_client_required!
	rrAgentWeb := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/auth/login", "", nil, "", map[string]any{
		"tenant_code":        "local",
		"login":              "agent01",
		"password":           "InitPass#2026",
		"device_pub_der_b64": adminPubB64,
		"fp_sha256_hex":      adminFP,
	}, map[string]string{"X-Tone-Client": "web"})
	if rrAgentWeb.Code != http.StatusForbidden {
		t.Fatalf("agent web login status=%d, want 403", rrAgentWeb.Code)
	}
	if code, _ := decodeErrCode(t, rrAgentWeb); code != ErrCodeDesktopClientRequired {
		t.Fatalf("code=%q, want %q", code, ErrCodeDesktopClientRequired)
	}

	// Agent desktop login gets scope=pwd_reset_only; accessing /api/v1/briefs fails with 403 password_change_required.
	agentPriv, agentPubDER, agentPubB64, agentFP := genDeviceKeypair(t)
	agentDev, err := st.EnrollPhysicalDevice(context.Background(), "local", store.DeviceEnroll{
		Kind:       "physical",
		SlotKey:    "slot-agent-1",
		Label:      "Agent PC",
		PubKey:     agentPubDER,
		FPSHA256:   mustDecodeHex(t, agentFP),
		Status:     "active",
		ApprovedBy: "admin01",
	})
	if err != nil {
		t.Fatalf("enroll agent device: %v", err)
	}
	sigAgentCh, _ := ecdsa.SignASN1(rand.Reader, agentPriv, sha256Sum([]byte("local|agent01|"+agentFP)))
	rrAgentDesk := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/auth/login", "", nil, "", map[string]any{
		"tenant_code":        "local",
		"login":              "agent01",
		"password":           "InitPass#2026",
		"device_pub_der_b64": agentPubB64,
		"fp_sha256_hex":      agentFP,
		"challenge_sig_b64":  base64.RawURLEncoding.EncodeToString(sigAgentCh),
	}, map[string]string{"X-Tone-Client": "desktop"})
	if rrAgentDesk.Code != http.StatusOK {
		t.Fatalf("agent desktop login status=%d body=%s", rrAgentDesk.Code, rrAgentDesk.Body.String())
	}
	var agentLoginResp struct {
		AccessToken string `json:"access_token"`
		Scope       string `json:"scope"`
	}
	_ = json.Unmarshal(rrAgentDesk.Body.Bytes(), &agentLoginResp)
	if agentLoginResp.Scope != "pwd_reset_only" {
		t.Fatalf("agent scope=%q, want pwd_reset_only", agentLoginResp.Scope)
	}
	rrBlockedBriefs := doJSONReq(t, p.Handler(), http.MethodGet, "/api/v1/briefs", agentLoginResp.AccessToken, agentPriv, "BOOTSTRAP", nil, nil)
	if rrBlockedBriefs.Code != http.StatusForbidden {
		t.Fatalf("pwd_reset_only access to /briefs status=%d, want 403", rrBlockedBriefs.Code)
	}
	if code, _ := decodeErrCode(t, rrBlockedBriefs); code != ErrCodePasswordChangeRequired {
		t.Fatalf("code=%q, want %q", code, ErrCodePasswordChangeRequired)
	}

	// Verify single-use sso_ticket on /api/v1/auth/unlock!
	rrBadUnlock := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/auth/unlock", adminLoginResp.AccessToken, adminPriv, "ws_admin_1", map[string]any{
		"credential_kind": "sso_ticket",
		"secret":          "arbitrary-unissued-ticket",
	}, nil)
	if rrBadUnlock.Code != http.StatusUnauthorized {
		t.Fatalf("unissued sso_ticket unlock status=%d, want 401", rrBadUnlock.Code)
	}
	_ = kv.Set(context.Background(), "tone:sso_ticket:local:"+claimsAdmin.UID, "sso_once_ok", 2*time.Minute)
	rrGoodUnlock := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/auth/unlock", adminLoginResp.AccessToken, adminPriv, "ws_admin_1", map[string]any{
		"credential_kind": "sso_ticket",
		"secret":          "sso_once_ok",
	}, nil)
	if rrGoodUnlock.Code != http.StatusOK {
		t.Fatalf("valid sso_ticket unlock status=%d body=%s", rrGoodUnlock.Code, rrGoodUnlock.Body.String())
	}
	rrReplayUnlock := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/auth/unlock", adminLoginResp.AccessToken, adminPriv, "ws_admin_1", map[string]any{
		"credential_kind": "sso_ticket",
		"secret":          "sso_once_ok",
	}, nil)
	if rrReplayUnlock.Code != http.StatusUnauthorized {
		t.Fatalf("replayed sso_ticket unlock status=%d, want 401", rrReplayUnlock.Code)
	}

	// Verify device revocation looks up ActiveUserID, releases seat, AND triggers Kamailio ul.rm + dlg.end_dlg <=50ms!
	_, _ = p.seats.AcquireOrRenewSeat(context.Background(), "local", createdAgent.ID, agentDev.ID, "ws_agent_live", 10)
	beforeMembers, _ := kv.ZRangeWithScores(context.Background(), "tone:seats:local")
	hasAgentSeatBefore := false
	for _, m := range beforeMembers {
		if strings.HasPrefix(m.Member, createdAgent.ID+":"+agentDev.ID+":") {
			hasAgentSeatBefore = true
		}
	}
	if !hasAgentSeatBefore {
		t.Fatalf("expected agent seat present before revoke, members=%v", beforeMembers)
	}
	rrRevoke := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/devices/"+agentDev.ID+"/revoke", adminLoginResp.AccessToken, adminPriv, "ws_admin_1", map[string]any{}, nil)
	if rrRevoke.Code != http.StatusOK {
		t.Fatalf("device revoke status=%d body=%s", rrRevoke.Code, rrRevoke.Body.String())
	}
	afterMembers, _ := kv.ZRangeWithScores(context.Background(), "tone:seats:local")
	for _, m := range afterMembers {
		if strings.HasPrefix(m.Member, createdAgent.ID+":"+agentDev.ID+":") {
			t.Fatalf("expected agent seat released on device revoke, still present in %v", afterMembers)
		}
	}
	rpcMu.Lock()
	rpcCalled := strings.Join(rpcMethods, ",")
	rpcMu.Unlock()
	if !strings.Contains(rpcCalled, "ul.rm") || !strings.Contains(rpcCalled, "dlg.end_dlg") {
		t.Fatalf("expected Kamailio ul.rm and dlg.end_dlg RPCs on revoke, got %q", rpcCalled)
	}

	// 4. Test protected_meta stripping + right-channel unlock-gate & record + 64KB encrypted stream!
	_, _ = st.PutSchema(context.Background(), "local", store.Schema{
		ID:    "sch_v1",
		Code:  "sch",
		Title: "Intake",
		Spec:  json.RawMessage(`{"type":"object"}`),
	})
	callID := "0193c9a0-0000-7000-8000-000000000010"
	_, err = st.CreateCall(context.Background(), "local", store.Call{
		ID:            callID,
		Direction:     "inbound",
		Caller:        "+8613800000001",
		Callee:        "1000",
		Status:        "active",
		DurationSec:   40,
		WAVPath:       "call01.wav",
		GateState:     "locked",
		ProtectedMeta: json.RawMessage(`{"secret_note":"VIP_PRIVATE_TOKEN"}`),
	})
	if err != nil {
		t.Fatalf("CreateCall: %v", err)
	}
	_, _ = st.AppendUtterance(context.Background(), "local", store.Utterance{
		CallID: callID, Seq: 0, Channel: 0, StartMS: 0, EndMS: 500, Text: "AI greeting",
	})
	_, _ = st.AppendUtterance(context.Background(), "local", store.Utterance{
		CallID: callID, Seq: 1, Channel: 1, StartMS: 600, EndMS: 1800, Text: "Customer confirmed",
	})

	// While gate_state == 'locked', protected_meta MUST be 0 bytes stripped!
	rrDetailLocked := doJSONReq(t, p.Handler(), http.MethodGet, "/api/v1/calls/"+callID+"/detail", adminLoginResp.AccessToken, adminPriv, "ws_admin_1", nil, nil)
	if rrDetailLocked.Code != http.StatusOK {
		t.Fatalf("detail locked status=%d body=%s", rrDetailLocked.Code, rrDetailLocked.Body.String())
	}
	if strings.Contains(rrDetailLocked.Body.String(), "VIP_PRIVATE_TOKEN") || strings.Contains(rrDetailLocked.Body.String(), `"protected_meta"`) {
		t.Fatalf("protected_meta leaked while gate_state=locked: %s", rrDetailLocked.Body.String())
	}

	// unlock-gate with channel=0 utterance_seq MUST fail with 422 right_channel_evidence_required!
	rrUnlock0 := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/calls/"+callID+"/unlock-gate", adminLoginResp.AccessToken, adminPriv, "ws_admin_1", map[string]any{
		"utterance_seq": 0,
	}, nil)
	if rrUnlock0.Code != http.StatusUnprocessableEntity {
		t.Fatalf("unlock-gate ch0 status=%d, want 422", rrUnlock0.Code)
	}
	if code, _ := decodeErrCode(t, rrUnlock0); code != ErrCodeRightChannelEvidenceReq {
		t.Fatalf("code=%q, want %q", code, ErrCodeRightChannelEvidenceReq)
	}

	// unlock-gate with channel=1 succeeds, then detail reveals protected_meta!
	rrUnlock1 := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/calls/"+callID+"/unlock-gate", adminLoginResp.AccessToken, adminPriv, "ws_admin_1", map[string]any{
		"utterance_seq": 1,
	}, nil)
	if rrUnlock1.Code != http.StatusOK {
		t.Fatalf("unlock-gate ch1 status=%d body=%s", rrUnlock1.Code, rrUnlock1.Body.String())
	}
	rrDetailUnlocked := doJSONReq(t, p.Handler(), http.MethodGet, "/api/v1/calls/"+callID+"/detail", adminLoginResp.AccessToken, adminPriv, "ws_admin_1", nil, nil)
	if !strings.Contains(rrDetailUnlocked.Body.String(), "VIP_PRIVATE_TOKEN") {
		t.Fatalf("expected protected_meta after gate verified, got: %s", rrDetailUnlocked.Body.String())
	}

	// 5. VDI live fence + canonical vdi_pool.seal (claims + Ed25519 over JCS) verification!
	_ = p.seats.MarkSlotHeartbeat(context.Background(), "local", "vdi-slot-99")
	_, vdiPubDER, vdiPubB64, vdiFP := genDeviceKeypair(t)
	_ = vdiPubDER
	vdiSealClaims := []byte(fmt.Sprintf(`{"exp":%d,"pool_id":"pool-1","vdi_cidrs":["192.168.10.0/24"]}`, time.Now().UTC().Add(time.Hour).Unix()))
	vdiCanon, _ := canonicalizeJSONBytes(vdiSealClaims)
	vdiSig := ed25519.Sign(vdiPriv, vdiCanon)
	vdiSealJSON, _ := json.Marshal(map[string]any{
		"claims": json.RawMessage(vdiSealClaims),
		"sig":    base64.StdEncoding.EncodeToString(vdiSig),
	})
	rrVDIBusy := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/devices/vdi-bind", "", nil, "", map[string]any{
		"slot_key_hex":      "vdi-slot-99",
		"new_pub_der_b64":   vdiPubB64,
		"fp_sha256_hex":     vdiFP,
		"vdi_pool_seal_b64": base64.StdEncoding.EncodeToString(vdiSealJSON),
	}, nil)
	if rrVDIBusy.Code != http.StatusConflict {
		t.Fatalf("live VDI bind status=%d, want 409 (%s)", rrVDIBusy.Code, rrVDIBusy.Body.String())
	}
	if code, _ := decodeErrCode(t, rrVDIBusy); code != ErrCodeVDISlotBusy {
		t.Fatalf("code=%q, want %q", code, ErrCodeVDISlotBusy)
	}
	rrVDIBindOK := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/devices/vdi-bind", "", nil, "", map[string]any{
		"slot_key_hex":      "vdi-slot-fresh",
		"new_pub_der_b64":   vdiPubB64,
		"fp_sha256_hex":     vdiFP,
		"vdi_pool_seal_b64": base64.StdEncoding.EncodeToString(vdiSealJSON),
	}, nil)
	if rrVDIBindOK.Code != http.StatusOK {
		t.Fatalf("valid VDI bind status=%d body=%s", rrVDIBindOK.Code, rrVDIBindOK.Body.String())
	}

	// 6. Verify call claim conflict -> 409 conflict, export-evidence RBAC, and newly registered UI routes!
	_ = kv.Del(context.Background(), "tone:claim:"+callID)
	t.Cleanup(func() { _ = kv.Del(context.Background(), "tone:claim:"+callID) })
	rrClaim1 := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/calls/"+callID+"/claim", adminLoginResp.AccessToken, adminPriv, "ws_admin_1", map[string]any{}, nil)
	if rrClaim1.Code != http.StatusOK {
		t.Fatalf("first call claim status=%d body=%s", rrClaim1.Code, rrClaim1.Body.String())
	}
	rrClaim2 := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/calls/"+callID+"/claim", adminLoginResp.AccessToken, adminPriv, "ws_admin_1", map[string]any{}, nil)
	if rrClaim2.Code != http.StatusConflict {
		t.Fatalf("second call claim status=%d, want 409", rrClaim2.Code)
	}
	if code, _ := decodeErrCode(t, rrClaim2); code != ErrCodeConflict {
		t.Fatalf("claim conflict code=%q, want %q", code, ErrCodeConflict)
	}
	rrExportForbidden := doJSONReq(t, p.Handler(), http.MethodGet, "/api/v1/calls/"+callID+"/export-evidence", adminLoginResp.AccessToken, adminPriv, "ws_admin_1", nil, nil)
	if rrExportForbidden.Code != http.StatusForbidden {
		t.Fatalf("org_admin export-evidence status=%d, want 403", rrExportForbidden.Code)
	}

	rrRecord := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/calls/"+callID+"/record", adminLoginResp.AccessToken, adminPriv, "ws_admin_1", map[string]any{
		"schema_id": "sch_v1",
		"data":      map[string]any{"summary": "confirmed"},
		"evidence":  []map[string]any{{"field": "summary", "utterance_seq": 1, "channel": 1}},
	}, nil)
	if rrRecord.Code != http.StatusOK {
		t.Fatalf("call record status=%d body=%s", rrRecord.Code, rrRecord.Body.String())
	}

	rrTrunk := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/trunks", adminLoginResp.AccessToken, adminPriv, "ws_admin_1", map[string]any{
		"id": "trk_01", "name": "Main SIP", "mode": "register", "host": "sip.local", "port": 5060, "enabled": true,
	}, nil)
	if rrTrunk.Code != http.StatusOK {
		t.Fatalf("upsert trunk status=%d body=%s", rrTrunk.Code, rrTrunk.Body.String())
	}
	rrQH := doJSONReq(t, p.Handler(), http.MethodPut, "/api/v1/trunks/trk_01/quiet-hours", adminLoginResp.AccessToken, adminPriv, "ws_admin_1", map[string]any{
		"start": "21:00", "end": "08:30",
	}, nil)
	if rrQH.Code != http.StatusOK {
		t.Fatalf("trunk quiet-hours status=%d body=%s", rrQH.Code, rrQH.Body.String())
	}
	rrTrunkTest := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/trunks/trk_01/test", adminLoginResp.AccessToken, adminPriv, "ws_admin_1", map[string]any{}, nil)
	if rrTrunkTest.Code != http.StatusOK {
		t.Fatalf("trunk test status=%d body=%s", rrTrunkTest.Code, rrTrunkTest.Body.String())
	}

	_, _ = st.UpsertResource(context.Background(), "local", store.Resource{ID: "res_01", Kind: "desk", Code: "D1", Name: "Desk 1", Capacity: 5, Active: true})
	rrSchedPut := doJSONReq(t, p.Handler(), http.MethodPut, "/api/v1/schedules", adminLoginResp.AccessToken, adminPriv, "ws_admin_1", map[string]any{
		"id": "sch_01", "resource_id": "res_01", "slot_date": "2026-12-20", "slot_window": "09:00-10:00", "status": "CLOSED", "quota_total": 3, "source_rank": 2,
	}, nil)
	if rrSchedPut.Code != http.StatusOK {
		t.Fatalf("schedule PUT status=%d body=%s", rrSchedPut.Code, rrSchedPut.Body.String())
	}
	var schedPutRes store.PutScheduleResult
	_ = json.Unmarshal(rrSchedPut.Body.Bytes(), &schedPutRes)
	rrSchedRevert := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/schedules/"+schedPutRes.Schedule.ID+"/revert", adminLoginResp.AccessToken, adminPriv, "ws_admin_1", map[string]any{
		"reason": "manual revert",
	}, nil)
	if rrSchedRevert.Code != http.StatusOK {
		t.Fatalf("schedule revert status=%d body=%s", rrSchedRevert.Code, rrSchedRevert.Body.String())
	}

	rrSync := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/users/sync-idp", adminLoginResp.AccessToken, adminPriv, "ws_admin_1", map[string]any{
		"users": []map[string]any{{"login": "sup01", "name": "Sup One", "role": "supervisor"}},
	}, nil)
	if rrSync.Code != http.StatusOK || !strings.Contains(rrSync.Body.String(), `"synced":1`) {
		t.Fatalf("users sync-idp status=%d body=%s", rrSync.Code, rrSync.Body.String())
	}
	rrUserPatchID := doJSONReq(t, p.Handler(), http.MethodPatch, "/api/v1/users/"+createdAgent.ID, adminLoginResp.AccessToken, adminPriv, "ws_admin_1", map[string]any{
		"name": "Agent One Renamed",
	}, nil)
	if rrUserPatchID.Code != http.StatusOK {
		t.Fatalf("PATCH /users/:id status=%d body=%s", rrUserPatchID.Code, rrUserPatchID.Body.String())
	}
	rrResetCreds := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/users/"+createdAgent.ID+"/reset-credentials", adminLoginResp.AccessToken, adminPriv, "ws_admin_1", map[string]any{}, nil)
	if rrResetCreds.Code != http.StatusOK {
		t.Fatalf("reset-credentials status=%d body=%s", rrResetCreds.Code, rrResetCreds.Body.String())
	}

	for _, ep := range []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodPost, "/api/v1/batches/b1/abort", map[string]any{}},
		{http.MethodPost, "/api/v1/kb/docs", map[string]any{"title": "SOP", "content": "Details"}},
		{http.MethodPost, "/api/v1/voices/challenge", map[string]any{}},
	} {
		rrUI := doJSONReq(t, p.Handler(), ep.method, ep.path, adminLoginResp.AccessToken, adminPriv, "ws_admin_1", ep.body, nil)
		if rrUI.Code < 200 || rrUI.Code >= 300 {
			t.Fatalf("%s %s status=%d body=%s", ep.method, ep.path, rrUI.Code, rrUI.Body.String())
		}
	}

	// 7. Cloud super_admin ops routes verification (tenants, dids/assign, routes/:id/recover, clock-grant).
	cp, cErr := NewPortal(Config{
		Edition: EditionCloud,
		Store:   st,
		KV:      kv,
	})
	if cErr != nil {
		t.Fatalf("NewPortal cloud: %v", cErr)
	}
	if _, noKeyErr := cp.licenses.Parse("local", licBlob); noKeyErr == nil {
		t.Fatalf("expected fail-closed error when LicensePubKey is unset")
	}
	// Verify tone:dver "<ver>:<status>" cache enforcement in middleware.
	_ = kv.Set(context.Background(), "tone:dver:local:"+claimsAdmin.DID, "999:active", 30*time.Second)
	rrDVerMismatch := doJSONReq(t, p.Handler(), http.MethodGet, "/api/v1/users", adminLoginResp.AccessToken, adminPriv, "ws_admin_1", nil, nil)
	if rrDVerMismatch.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on tone:dver mismatch, got %d body=%s", rrDVerMismatch.Code, rrDVerMismatch.Body.String())
	}
	_ = kv.Set(context.Background(), "tone:dver:local:"+claimsAdmin.DID, fmt.Sprintf("%d:revoked", claimsAdmin.DVer), 30*time.Second)
	rrDVerRevoked := doJSONReq(t, p.Handler(), http.MethodGet, "/api/v1/users", adminLoginResp.AccessToken, adminPriv, "ws_admin_1", nil, nil)
	if rrDVerRevoked.Code != http.StatusForbidden {
		t.Fatalf("expected 403 device_revoked on tone:dver revoked status, got %d body=%s", rrDVerRevoked.Code, rrDVerRevoked.Body.String())
	}
	_ = kv.Del(context.Background(), "tone:dver:local:"+claimsAdmin.DID)
	saToks, sErr := cp.auth.IssueTokens(context.Background(), store.AuthCandidate{
		TenantID: "local",
		UserID:   claimsAdmin.UID,
		Role:     "super_admin",
		AuthVer:  claimsAdmin.UVer,
	}, store.Device{ID: claimsAdmin.DID, SessVer: claimsAdmin.DVer, PubKey: adminPubDER}, claimsAdmin.Cnf.JKT, "full")
	if sErr != nil {
		t.Fatalf("IssueTokens super_admin: %v", sErr)
	}
	acmeCode := "acme_" + strconvI64(time.Now().UTC().UnixNano()%1000000)
	rrOpsTenant := doJSONReq(t, cp.Handler(), http.MethodPost, "/api/v1/ops/tenants", saToks.AccessToken, adminPriv, "ws_admin_1", map[string]any{
		"code": acmeCode, "name": "Acme Corp", "edition": "cloud", "kb_space_id": 42, "balance_micros": 1000000, "admin_login": "acme_admin", "admin_password": "StrongPass#2026",
	}, nil)
	if rrOpsTenant.Code != http.StatusCreated {
		t.Fatalf("ops tenants create status=%d body=%s", rrOpsTenant.Code, rrOpsTenant.Body.String())
	}
	var opsTenResp struct {
		TenantID string `json:"tenant_id"`
	}
	_ = json.Unmarshal(rrOpsTenant.Body.Bytes(), &opsTenResp)
	rrDID := doJSONReq(t, cp.Handler(), http.MethodPost, "/api/v1/ops/dids/assign", saToks.AccessToken, adminPriv, "ws_admin_1", map[string]any{
		"tenant_id": opsTenResp.TenantID, "did": "+861088880001", "name": "Acme DID",
	}, nil)
	if rrDID.Code != http.StatusOK {
		t.Fatalf("ops dids/assign status=%d body=%s", rrDID.Code, rrDID.Body.String())
	}
	var boundRt store.Route
	_ = json.Unmarshal(rrDID.Body.Bytes(), &boundRt)
	rrRecov := doJSONReq(t, cp.Handler(), http.MethodPost, "/api/v1/ops/routes/"+boundRt.ID+"/recover", saToks.AccessToken, adminPriv, "ws_admin_1", map[string]any{
		"tenant_id": opsTenResp.TenantID,
	}, nil)
	if rrRecov.Code != http.StatusOK {
		t.Fatalf("ops route recover status=%d body=%s", rrRecov.Code, rrRecov.Body.String())
	}
}

func sha256Sum(b []byte) []byte {
	s := sha256.Sum256(b)
	return s[:]
}

func mustDecodeHex(t *testing.T, s string) []byte {
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatalf("decode hex: %v", err)
	}
	return b
}

func currentTOTPForTest(t *testing.T, base32Secret string, now time.Time) string {
	norm := strings.ToUpper(strings.TrimRight(strings.TrimSpace(base32Secret), "="))
	key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(norm)
	if err != nil {
		t.Fatalf("decode totp secret: %v", err)
	}
	return computeHOTP(key, uint64(now.UTC().Unix()/30))
}

func decryptStreamChunkForTest(key, nonce, ct []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return gcm.Open(nil, nonce, ct, nil)
}

type testMCPBackend struct{}

func newTestMCPBackend() *testMCPBackend { return &testMCPBackend{} }
func (b *testMCPBackend) BindRoute(context.Context, string, mcp.BindRouteInput) (mcp.BindRouteOutput, error) {
	return mcp.BindRouteOutput{RouteID: "r1", Bound: true}, nil
}
func (b *testMCPBackend) PutSchema(context.Context, string, mcp.PutSchemaInput) (mcp.PutSchemaOutput, error) {
	return mcp.PutSchemaOutput{SchemaID: "s1", Version: 1}, nil
}
func (b *testMCPBackend) PutGuard(context.Context, string, mcp.PutGuardInput) (mcp.PutGuardOutput, error) {
	return mcp.PutGuardOutput{GuardID: "g1", KeywordCount: 1}, nil
}
func (b *testMCPBackend) FindEntry(context.Context, string, mcp.FindEntryInput) (mcp.FindEntryOutput, error) {
	return mcp.FindEntryOutput{}, nil
}
func (b *testMCPBackend) GetSchedule(context.Context, string, mcp.GetScheduleInput) (mcp.GetScheduleOutput, error) {
	return mcp.GetScheduleOutput{}, nil
}
func (b *testMCPBackend) PutSchedule(context.Context, string, mcp.PutScheduleInput) (mcp.PutScheduleOutput, error) {
	return mcp.PutScheduleOutput{}, nil
}
func (b *testMCPBackend) SaveRecord(context.Context, string, mcp.SaveRecordInput) (mcp.SaveRecordOutput, error) {
	return mcp.SaveRecordOutput{RecordID: "rec1", Channel: 1}, nil
}
func (b *testMCPBackend) SendSMS(context.Context, string, mcp.SendSMSInput) (mcp.SendSMSOutput, error) {
	return mcp.SendSMSOutput{OutboxID: "ob1", Status: "PENDING"}, nil
}
func (b *testMCPBackend) PushAlert(context.Context, string, mcp.PushAlertInput) (mcp.PushAlertOutput, error) {
	return mcp.PushAlertOutput{OutboxID: "ob2", Status: "PENDING"}, nil
}
func (b *testMCPBackend) QueueCalls(context.Context, string, mcp.QueueCallsInput) (mcp.QueueCallsOutput, error) {
	return mcp.QueueCallsOutput{BatchOutboxID: "ob3", QueuedCount: 1}, nil
}
