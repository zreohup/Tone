package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"tone/internal/api"
	"tone/internal/auth"
	"tone/internal/llm"
	"tone/internal/seal"
	"tone/internal/speech"
	"tone/internal/store"
	"tone/internal/tenant"
)

type gate16PGEnv struct {
	adminPool *pgxpool.Pool
	appDSN    string
}

func openGate16PG(t *testing.T) gate16PGEnv {
	dsn := strings.TrimSpace(os.Getenv("TONE_TEST_PG_DSN"))
	if dsn == "" {
		t.Skip("TONE_TEST_PG_DSN is not set; skipping Gate 16 real PG17 test")
	}
	ctx := context.Background()
	baseCfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	maintPool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("open maintenance pool: %v", err)
	}

	var rnd [4]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		maintPool.Close()
		t.Fatalf("rand db suffix: %v", err)
	}
	dbName := "tone_g16_" + hex.EncodeToString(rnd[:])
	if _, err := maintPool.Exec(ctx, "CREATE DATABASE "+dbName); err != nil {
		maintPool.Close()
		t.Fatalf("create isolated db %s: %v", dbName, err)
	}

	isoCfg := baseCfg.Copy()
	isoCfg.ConnConfig.Database = dbName
	adminPool, err := pgxpool.NewWithConfig(ctx, isoCfg)
	if err != nil {
		_, _ = maintPool.Exec(ctx, "DROP DATABASE IF EXISTS "+dbName+" WITH (FORCE)")
		maintPool.Close()
		t.Fatalf("open isolated admin pool: %v", err)
	}
	t.Cleanup(func() {
		adminPool.Close()
		dropCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = maintPool.Exec(dropCtx, "DROP DATABASE IF EXISTS "+dbName+" WITH (FORCE)")
		maintPool.Close()
	})

	if err := store.Migrate(ctx, adminPool); err != nil {
		t.Fatalf("store.Migrate(%s): %v", dbName, err)
	}
	const roleName = "tone_gate16_app"
	const rolePass = "tone_gate16_secret_2026"
	if err := store.EnsureAppRole(ctx, adminPool, roleName, rolePass); err != nil {
		t.Fatalf("store.EnsureAppRole(%s): %v", dbName, err)
	}

	appDSN := fmt.Sprintf("postgres://%s:%s@%s:%d/%s?sslmode=disable",
		roleName, rolePass, baseCfg.ConnConfig.Host, baseCfg.ConnConfig.Port, dbName)

	return gate16PGEnv{
		adminPool: adminPool,
		appDSN:    appDSN,
	}
}

func resetGate16Tenants(t *testing.T, adminPool *pgxpool.Pool, tenantIDs ...string) {
	ctx := context.Background()
	tables := []string{
		"outbox", "briefs", "records", "utterances", "calls",
		"schedules", "resources", "entries", "routes", "guards",
		"schemas", "kb_chunks", "kb_docs", "voices", "speech_cfg",
		"provider_creds", "trunks", "devices", "licenses", "users",
	}
	for _, tid := range tenantIDs {
		tx, err := adminPool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin reset %s: %v", tid, err)
		}
		if _, err := tx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true)", tid); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatalf("set_config reset %s: %v", tid, err)
		}
		for _, tbl := range tables {
			if _, err := tx.Exec(ctx, "DELETE FROM "+tbl+" WHERE tenant_id = $1", tid); err != nil {
				_ = tx.Rollback(ctx)
				t.Fatalf("delete %s (%s): %v", tbl, tid, err)
			}
		}
		if tid == "local" {
			if _, err := tx.Exec(ctx, `
				INSERT INTO tenants (tenant_id, code, name, edition, status, model_mode, sip_mode, allow_global_fallback)
				VALUES ('local', 'local', 'Local Org', 'onprem', 'active', 'tenant_self', 'tenant_self', true)
				ON CONFLICT (tenant_id) DO UPDATE SET
					dek_wrap = NULL,
					model_mode = 'tenant_self',
					sip_mode = 'tenant_self',
					allow_global_fallback = true,
					status = 'active',
					cred_epoch = 1
			`); err != nil {
				_ = tx.Rollback(ctx)
				t.Fatalf("reset local tenant: %v", err)
			}
		} else if tid != "ops" {
			if _, err := tx.Exec(ctx, "DELETE FROM tenants WHERE tenant_id = $1", tid); err != nil {
				_ = tx.Rollback(ctx)
				t.Fatalf("delete tenant %s: %v", tid, err)
			}
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("commit reset %s: %v", tid, err)
		}
	}
}

type gate16WebClient struct {
	baseURL string
	httpCli *http.Client
	priv    *ecdsa.PrivateKey
	pubDER  []byte
	fpHex   string
	token   string
}

func newGate16WebClient(t *testing.T, baseURL string) *gate16WebClient {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate P-256 key: %v", err)
	}
	pubDER, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		t.Fatalf("marshal pubkey: %v", err)
	}
	sum := sha256.Sum256(pubDER)
	return &gate16WebClient{
		baseURL: strings.TrimRight(baseURL, "/"),
		httpCli: &http.Client{Timeout: 10 * time.Second},
		priv:    priv,
		pubDER:  pubDER,
		fpHex:   hex.EncodeToString(sum[:]),
	}
}

func (c *gate16WebClient) setBaseURL(baseURL string) {
	c.baseURL = strings.TrimRight(baseURL, "/")
}

func (c *gate16WebClient) signChallenge(t *testing.T, msg string) string {
	sum := sha256.Sum256([]byte(msg))
	sig, err := ecdsa.SignASN1(rand.Reader, c.priv, sum[:])
	if err != nil {
		t.Fatalf("sign challenge: %v", err)
	}
	return base64.StdEncoding.EncodeToString(sig)
}

func (c *gate16WebClient) signPoP(t *testing.T, method, pathWithQuery string, body []byte) string {
	var nBytes [16]byte
	if _, err := rand.Read(nBytes[:]); err != nil {
		t.Fatalf("rand nonce: %v", err)
	}
	nonce := base64.RawURLEncoding.EncodeToString(nBytes[:])
	tsMS := time.Now().UTC().UnixMilli()
	const cid = "BOOTSTRAP"
	canon := api.CanonicalPoPString(method, pathWithQuery, tsMS, nonce, cid, body)
	sum := sha256.Sum256([]byte(canon))
	sig, err := ecdsa.SignASN1(rand.Reader, c.priv, sum[:])
	if err != nil {
		t.Fatalf("sign PoP: %v", err)
	}
	return "v1;ts=" + strconv.FormatInt(tsMS, 10) + ";nonce=" + nonce + ";cid=" + cid + ";sig=" + base64.RawURLEncoding.EncodeToString(sig)
}

func (c *gate16WebClient) doJSON(t *testing.T, method, pathWithQuery string, body any, withAuth bool) (int, http.Header, []byte) {
	var raw []byte
	if body != nil {
		switch v := body.(type) {
		case []byte:
			raw = v
		case string:
			raw = []byte(v)
		default:
			var err error
			raw, err = json.Marshal(body)
			if err != nil {
				t.Fatalf("marshal %s %s: %v", method, pathWithQuery, err)
			}
		}
	}
	req, err := http.NewRequest(method, c.baseURL+pathWithQuery, bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("new request %s %s: %v", method, pathWithQuery, err)
	}
	if len(raw) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	if withAuth {
		if c.token == "" {
			t.Fatalf("missing auth token for %s %s", method, pathWithQuery)
		}
		req.Header.Set("Authorization", "Bearer "+c.token)
		req.Header.Set("X-Tone-PoP", c.signPoP(t, method, pathWithQuery, raw))
	}
	resp, err := c.httpCli.Do(req)
	if err != nil {
		t.Fatalf("http do %s %s: %v", method, pathWithQuery, err)
	}
	defer func() {
		if cerr := resp.Body.Close(); cerr != nil {
			t.Errorf("close resp body: %v", cerr)
		}
	}()
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read resp %s %s: %v", method, pathWithQuery, err)
	}
	return resp.StatusCode, resp.Header, respBody
}

func (c *gate16WebClient) loginWebSession(t *testing.T, tenantCode, login, password, totpCode string) {
	ch := tenantCode + "|" + login + "|" + c.fpHex
	payload := map[string]any{
		"tenant_code":        tenantCode,
		"login":              login,
		"password":           password,
		"client_mode":        "web_session",
		"device_pub_der_b64": base64.StdEncoding.EncodeToString(c.pubDER),
		"fp_sha256_hex":      c.fpHex,
		"challenge_sig_b64":  c.signChallenge(t, ch),
	}
	if totpCode != "" {
		payload["totp_code"] = totpCode
	}
	code, _, body := c.doJSON(t, http.MethodPost, "/api/v1/auth/login", payload, false)
	if code != http.StatusOK {
		t.Fatalf("login (%s/%s) failed: status=%d body=%s", tenantCode, login, code, string(body))
	}
	var out struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(body, &out); err != nil || out.AccessToken == "" {
		t.Fatalf("login (%s/%s) invalid response: %s", tenantCode, login, string(body))
	}
	c.token = out.AccessToken
}

func bootGate16Runtime(t *testing.T, stateDir, appDSN, sipRegAddr, webDistDir string, extraDeps Dependencies) (*Runtime, *httptest.Server) {
	env := map[string]string{
		"EDITION":          "onprem",
		"TONE_STATE_DIR":    stateDir,
		"DATABASE_URL":     appDSN,
		"TONE_SIP_REG_ADDR": sipRegAddr,
		"TONE_PORTAL_ADDR":  "127.0.0.1:0",
		"TONE_OPS_ADDR":     "127.0.0.1:0",
		"TONE_PROXY_ADDR":   "127.0.0.1:0",
		"MCP_ADDR":         "127.0.0.1:0",
		"TONE_BRAND_NAME":   "Tone Gate16",
	}
	if webDistDir != "" {
		env["TONE_WEB_DIR"] = webDistDir
	}
	cfg, err := LoadConfig(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	extraDeps.SkipAutoSeed = true
	rt, err := Assemble(context.Background(), cfg, NewLogger(&bytes.Buffer{}, slog.LevelError), extraDeps)
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	srv := httptest.NewServer(rt.Portal.Handler())
	return rt, srv
}

func computeSIPDigestMD5(method, uri, username, realm, nonce, secret string) string {
	ha1Sum := md5.Sum([]byte(username + ":" + realm + ":" + secret))
	ha1 := hex.EncodeToString(ha1Sum[:])
	ha2Sum := md5.Sum([]byte(method + ":" + uri))
	ha2 := hex.EncodeToString(ha2Sum[:])
	respSum := md5.Sum([]byte(ha1 + ":" + nonce + ":" + ha2))
	return hex.EncodeToString(respSum[:])
}

func extractQuotedParam(hdr, key string) string {
	re := regexp.MustCompile(key + `="([^"]+)"`)
	m := re.FindStringSubmatch(hdr)
	if len(m) < 2 {
		return ""
	}
	return m[1]
}

// TestGate16CrossProcessRestartAndRotation verifies Gate 16 cross-restart persistence
// against real PG17: auto-generated 0600 seal_secret, bootstrap with TOTP + eval_license,
// encrypted provider_creds + reverse_reg trunk, clean shutdown & fresh boot on the same
// TONE_STATE_DIR, TOTP login, provider test decryption, real UDP SIP REGISTER Digest auth,
// ops license issue -> tenant import, and rewrap-keys KEK rotation verified on instance #3.
func TestGate16CrossProcessRestartAndRotation(t *testing.T) {
	pg := openGate16PG(t)
	resetGate16Tenants(t, pg.adminPool, "local", "ops")
	if _, err := pg.adminPool.Exec(context.Background(), "UPDATE tenants SET dek_wrap = NULL WHERE dek_wrap IS NOT NULL"); err != nil {
		t.Fatalf("clear stale dek_wrap in test db: %v", err)
	}

	t.Setenv("TONE_SEAL_KEY", "")
	t.Setenv("TONE_SEAL_KEY_PREV", "")
	t.Setenv("TONE_SEAL_KEY_FILE", "")
	t.Setenv("TONE_TOTP_KEY", "")
	t.Setenv("TONE_JWT_SEED_HEX", "")
	t.Setenv("TONE_LICENSE_PRIVKEY_HEX", "")
	t.Setenv("TONE_LICENSE_PUBKEY_HEX", "")

	stateDir := t.TempDir()
	bootTok := "gate16-bootstrap-token-9f8e7d6c"
	if err := os.WriteFile(filepath.Join(stateDir, "bootstrap.token"), []byte(bootTok+"\n"), 0o600); err != nil {
		t.Fatalf("write bootstrap.token: %v", err)
	}

	const credSecret = "sk-gate16-upstream-secret-2026"
	var upstreamHits atomic.Int32
	var upstreamAuthOK atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		if r.Header.Get("Authorization") == "Bearer "+credSecret {
			upstreamAuthOK.Add(1)
		}
		if strings.HasSuffix(r.URL.Path, "/models") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"gate16-chat-model"}]}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"id\":\"cmpl-g16\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":null}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"id\":\"cmpl-g16\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer upstream.Close()

	// === Instance #1: fresh TONE_STATE_DIR (auto-generates 0600 seal_secret) ===
	rt1, srv1 := bootGate16Runtime(t, stateDir, pg.appDSN, "off", "", Dependencies{})

	sealFile := filepath.Join(stateDir, "secrets", "seal_secret")
	info, err := os.Stat(sealFile)
	if err != nil {
		t.Fatalf("expected auto-generated seal_secret at %s: %v", sealFile, err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 && perm != 0o400 {
		t.Fatalf("seal_secret perm=%04o, want 0600 or 0400", perm)
	}

	totpSecret, err := auth.GenerateTOTPSecret()
	if err != nil {
		t.Fatalf("GenerateTOTPSecret: %v", err)
	}
	totpCode1, err := auth.ComputeTOTP(totpSecret, time.Now().UTC())
	if err != nil {
		t.Fatalf("ComputeTOTP 1: %v", err)
	}

	adminCli := newGate16WebClient(t, srv1.URL)
	code, _, body := adminCli.doJSON(t, http.MethodPost, "/api/v1/auth/bootstrap", map[string]any{
		"bootstrap_token": bootTok,
		"eval_license":    true,
		"admin_login":     "g16admin",
		"admin_name":      "Gate16 Admin",
		"admin_pwd":       "Gate16Admin#2026",
		"totp_secret":     totpSecret,
		"totp_code":       totpCode1,
	}, false)
	if code != http.StatusOK {
		t.Fatalf("bootstrap failed: status=%d body=%s", code, string(body))
	}

	adminCli.loginWebSession(t, "local", "g16admin", "Gate16Admin#2026", totpCode1)

	// Save encrypted provider_creds pointing to local httptest.Server.
	code, _, body = adminCli.doJSON(t, http.MethodPost, "/api/v1/creds", map[string]any{
		"category":    "chat",
		"protocol":    "openai_compat",
		"name":        "Gate16 Upstream",
		"base_url":    upstream.URL + "/v1",
		"model_name":  "gate16-chat-model",
		"auth_scheme": "bearer",
		"secret":      credSecret,
		"is_default":  true,
		"enabled":     true,
	}, true)
	if code != http.StatusCreated && code != http.StatusOK {
		t.Fatalf("create provider_cred failed: status=%d body=%s", code, string(body))
	}
	var credResp struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(body, &credResp); err != nil || credResp.ID == "" {
		t.Fatalf("invalid create provider_cred response: %s", string(body))
	}

	// Save reverse_reg SIP trunk.
	code, _, body = adminCli.doJSON(t, http.MethodPost, "/api/v1/trunks", map[string]any{
		"name": "Gate16 Reverse Gateway",
		"mode": "reverse_reg",
	}, true)
	if code != http.StatusCreated && code != http.StatusOK {
		t.Fatalf("create reverse_reg trunk failed: status=%d body=%s", code, string(body))
	}
	var trunkResp struct {
		ID         string `json:"id"`
		AuthUser   string `json:"auth_user"`
		AuthSecret string `json:"auth_secret"`
		Trunk      struct {
			ID string `json:"id"`
		} `json:"trunk"`
	}
	if err := json.Unmarshal(body, &trunkResp); err != nil || trunkResp.ID == "" || trunkResp.AuthUser == "" || trunkResp.AuthSecret == "" {
		t.Fatalf("invalid reverse_reg trunk response: %s", string(body))
	}
	if trunkResp.Trunk.ID != trunkResp.ID {
		t.Fatalf("trunk.id=%q != top-level id=%q", trunkResp.Trunk.ID, trunkResp.ID)
	}

	// Initialize ops super_admin via CLI for license issuance on Instance #2.
	var opsCLIOut bytes.Buffer
	if err := runCLI([]string{
		"init-ops", "--dsn", pg.appDSN, "--user", "g16ops", "--password", "Gate16Ops#2026", "--edition", "onprem",
	}, &opsCLIOut); err != nil {
		t.Fatalf("cli init-ops: %v", err)
	}

	// Clean shutdown of Instance #1.
	srv1.Close()
	if err := rt1.Close(); err != nil {
		t.Fatalf("rt1.Close: %v", err)
	}

	// === Instance #2: brand-new toned runtime on exact same TONE_STATE_DIR & DB ===
	rt2, srv2 := bootGate16Runtime(t, stateDir, pg.appDSN, "127.0.0.1:0", "", Dependencies{})
	regCtx, regCancel := context.WithCancel(context.Background())
	udpAddr, _, err := rt2.StartSIPRegistrar(regCtx)
	if err != nil {
		regCancel()
		srv2.Close()
		_ = rt2.Close()
		t.Fatalf("rt2.StartSIPRegistrar: %v", err)
	}

	// (a) Admin logs in on Instance #2 with original password + TOTP code.
	totpCode2, err := auth.ComputeTOTP(totpSecret, time.Now().UTC())
	if err != nil {
		t.Fatalf("ComputeTOTP 2: %v", err)
	}
	adminCli2 := newGate16WebClient(t, srv2.URL)
	adminCli2.loginWebSession(t, "local", "g16admin", "Gate16Admin#2026", totpCode2)

	// (b) POST /api/v1/providers/test with {cred_id} decrypts and reaches local upstream.
	code, _, body = adminCli2.doJSON(t, http.MethodPost, "/api/v1/providers/test", map[string]any{
		"cred_id": credResp.ID,
	}, true)
	if code != http.StatusOK {
		t.Fatalf("providers/test failed on instance #2: status=%d body=%s", code, string(body))
	}
	var testResp struct {
		OK     bool   `json:"ok"`
		CredID string `json:"cred_id"`
		Detail string `json:"detail"`
	}
	if err := json.Unmarshal(body, &testResp); err != nil || !testResp.OK || testResp.CredID != credResp.ID {
		t.Fatalf("providers/test expected ok=true, got: %s", string(body))
	}
	if upstreamAuthOK.Load() == 0 {
		t.Fatalf("upstream did not receive decrypted bearer secret (hits=%d authOK=%d)", upstreamHits.Load(), upstreamAuthOK.Load())
	}

	// (c) Real UDP SIP REGISTER -> 401 Digest challenge -> authenticated REGISTER -> 200 OK & NAT contact recorded.
	uConn, err := net.DialTimeout("udp", udpAddr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial registrar udp %s: %v", udpAddr, err)
	}
	defer func() {
		if cerr := uConn.Close(); cerr != nil {
			t.Errorf("close udp conn: %v", cerr)
		}
	}()
	if err := uConn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatalf("set udp deadline: %v", err)
	}
	regURI := "sip:tone.internal"
	unauthReg := fmt.Sprintf(
		"REGISTER %s SIP/2.0\r\n"+
			"Via: SIP/2.0/UDP 127.0.0.1:5099;branch=z9hG4bK-g16-1;rport\r\n"+
			"From: <sip:%s@tone.internal>;tag=g16a\r\n"+
			"To: <sip:%s@tone.internal>\r\n"+
			"Call-ID: g16-reg-001\r\n"+
			"CSeq: 1 REGISTER\r\n"+
			"Contact: <sip:%s@127.0.0.1:5099>\r\n"+
			"User-Agent: Gate16-GW/1.0\r\n"+
			"Expires: 120\r\n"+
			"Content-Length: 0\r\n\r\n",
		regURI, trunkResp.AuthUser, trunkResp.AuthUser, trunkResp.AuthUser,
	)
	if _, err := uConn.Write([]byte(unauthReg)); err != nil {
		t.Fatalf("write unauth REGISTER: %v", err)
	}
	buf := make([]byte, 4096)
	n, err := uConn.Read(buf)
	if err != nil {
		t.Fatalf("read 401 challenge: %v", err)
	}
	chalStr := string(buf[:n])
	if !strings.Contains(chalStr, "401 Unauthorized") {
		t.Fatalf("expected 401 Unauthorized, got:\n%s", chalStr)
	}
	realm := extractQuotedParam(chalStr, "realm")
	nonce := extractQuotedParam(chalStr, "nonce")
	if realm == "" || nonce == "" {
		t.Fatalf("missing realm/nonce in 401 challenge:\n%s", chalStr)
	}
	digestResp := computeSIPDigestMD5("REGISTER", regURI, trunkResp.AuthUser, realm, nonce, trunkResp.AuthSecret)
	authReg := fmt.Sprintf(
		"REGISTER %s SIP/2.0\r\n"+
			"Via: SIP/2.0/UDP 127.0.0.1:5099;branch=z9hG4bK-g16-2;rport\r\n"+
			"From: <sip:%s@tone.internal>;tag=g16a\r\n"+
			"To: <sip:%s@tone.internal>\r\n"+
			"Call-ID: g16-reg-001\r\n"+
			"CSeq: 2 REGISTER\r\n"+
			"Contact: <sip:%s@127.0.0.1:5099>\r\n"+
			"User-Agent: Gate16-GW/1.0\r\n"+
			"Expires: 120\r\n"+
			"Authorization: Digest username=\"%s\", realm=\"%s\", nonce=\"%s\", uri=\"%s\", algorithm=MD5, response=\"%s\"\r\n"+
			"Content-Length: 0\r\n\r\n",
		regURI, trunkResp.AuthUser, trunkResp.AuthUser, trunkResp.AuthUser,
		trunkResp.AuthUser, realm, nonce, regURI, digestResp,
	)
	if _, err := uConn.Write([]byte(authReg)); err != nil {
		t.Fatalf("write auth REGISTER: %v", err)
	}
	n, err = uConn.Read(buf)
	if err != nil {
		t.Fatalf("read 200 OK: %v", err)
	}
	okStr := string(buf[:n])
	if !strings.Contains(okStr, "200 OK") {
		t.Fatalf("expected 200 OK for Digest REGISTER, got:\n%s", okStr)
	}

	// Verify NAT source address recorded on trunk in PG17.
	code, _, body = adminCli2.doJSON(t, http.MethodGet, "/api/v1/trunks", nil, true)
	if code != http.StatusOK {
		t.Fatalf("list trunks failed: status=%d body=%s", code, string(body))
	}
	var trunksList struct {
		Trunks []store.Trunk `json:"trunks"`
	}
	if err := json.Unmarshal(body, &trunksList); err != nil {
		t.Fatalf("unmarshal trunks: %v", err)
	}
	var foundNAT bool
	localUDPAddr := uConn.LocalAddr().String()
	for _, tr := range trunksList.Trunks {
		if tr.ID == trunkResp.ID && tr.RegSourceAddr == localUDPAddr {
			foundNAT = true
			break
		}
	}
	if !foundNAT {
		t.Fatalf("expected trunk %s to record NAT reg_source_addr=%s, got %+v", trunkResp.ID, localUDPAddr, trunksList.Trunks)
	}

	// (d) Ops POST /api/v1/ops/licenses/issue -> tenant POST /api/v1/license/import activates cleanly.
	code, _, body = adminCli2.doJSON(t, http.MethodGet, "/api/v1/license/fingerprint", nil, true)
	if code != http.StatusOK {
		t.Fatalf("license fingerprint failed: status=%d body=%s", code, string(body))
	}
	var fpResp struct {
		FingerprintSHA256 string `json:"fingerprint_sha256"`
	}
	if err := json.Unmarshal(body, &fpResp); err != nil || fpResp.FingerprintSHA256 == "" {
		t.Fatalf("invalid fingerprint response: %s", string(body))
	}

	opsCli2 := newGate16WebClient(t, srv2.URL)
	opsCli2.loginWebSession(t, "ops", "g16ops", "Gate16Ops#2026", "")

	code, _, body = opsCli2.doJSON(t, http.MethodPost, "/api/v1/ops/licenses/issue", map[string]any{
		"tenant_id":          "local",
		"serial_no":          "lic_gate16_rotated_01",
		"fingerprint_sha256": fpResp.FingerprintSHA256,
		"valid_days":         180,
		"max_devices":        25,
		"max_seats":          12,
		"max_lines":          40,
		"push_activate":      false,
	}, true)
	if code != http.StatusOK {
		t.Fatalf("ops licenses/issue failed: status=%d body=%s", code, string(body))
	}
	var issResp struct {
		LicBase64 string `json:"lic_base64"`
		SerialNo  string `json:"serial_no"`
	}
	if err := json.Unmarshal(body, &issResp); err != nil || issResp.LicBase64 == "" {
		t.Fatalf("invalid ops licenses/issue response: %s", string(body))
	}

	code, _, body = adminCli2.doJSON(t, http.MethodPost, "/api/v1/license/import", map[string]any{
		"lic_base64": issResp.LicBase64,
	}, true)
	if code != http.StatusOK {
		t.Fatalf("license/import failed: status=%d body=%s", code, string(body))
	}
	var impResp struct {
		SerialNo string `json:"serial_no"`
		Status   string `json:"status"`
	}
	if err := json.Unmarshal(body, &impResp); err != nil || impResp.SerialNo != "lic_gate16_rotated_01" || impResp.Status != "active" {
		t.Fatalf("unexpected license/import response: %s", string(body))
	}

	// Clean shutdown of Instance #2.
	regCancel()
	srv2.Close()
	if err := rt2.Close(); err != nil {
		t.Fatalf("rt2.Close: %v", err)
	}

	// (e) Rotate KEK via `rewrap-keys` (TONE_SEAL_KEY_PREV -> new TONE_SEAL_KEY) & verify on Instance #3.
	oldKeyRaw, err := os.ReadFile(sealFile)
	if err != nil {
		t.Fatalf("read old seal_secret: %v", err)
	}
	oldKeyHex := strings.TrimSpace(string(oldKeyRaw))
	newKeyBytes := make([]byte, 32)
	if _, err := rand.Read(newKeyBytes); err != nil {
		t.Fatalf("rand new KEK: %v", err)
	}
	newKeyHex := hex.EncodeToString(newKeyBytes)

	t.Setenv("TONE_SEAL_KEY", newKeyHex)
	t.Setenv("TONE_SEAL_KEY_PREV", oldKeyHex)
	var rewrapBuf bytes.Buffer
	if err := runCLI([]string{"rewrap-keys", "--dsn", pg.appDSN, "--json"}, &rewrapBuf); err != nil {
		t.Fatalf("cli rewrap-keys: %v", err)
	}
	var rwRep rewrapReport
	if err := json.Unmarshal(rewrapBuf.Bytes(), &rwRep); err != nil {
		t.Fatalf("unmarshal rewrap report (%s): %v", rewrapBuf.String(), err)
	}
	if rwRep.Scanned < 1 || rwRep.Rewrapped < 1 {
		t.Fatalf("expected scanned>=1 and rewrapped>=1, got %+v", rwRep)
	}

	// Boot Instance #3 with ONLY the new TONE_SEAL_KEY (TONE_SEAL_KEY_PREV completely removed!).
	t.Setenv("TONE_SEAL_KEY", newKeyHex)
	t.Setenv("TONE_SEAL_KEY_PREV", "")
	rt3, srv3 := bootGate16Runtime(t, stateDir, pg.appDSN, "off", "", Dependencies{})
	defer func() {
		srv3.Close()
		if cerr := rt3.Close(); cerr != nil {
			t.Errorf("rt3.Close: %v", cerr)
		}
	}()

	opsCli3 := newGate16WebClient(t, srv3.URL)
	opsCli3.loginWebSession(t, "ops", "g16ops", "Gate16Ops#2026", "")
	beforeAuthHits := upstreamAuthOK.Load()
	code, _, body = opsCli3.doJSON(t, http.MethodPost, "/api/v1/providers/test", map[string]any{
		"tenant_id": "local",
		"cred_id":   credResp.ID,
	}, true)
	if code != http.StatusOK {
		t.Fatalf("providers/test on instance #3 after KEK rotation failed: status=%d body=%s", code, string(body))
	}
	var testResp3 struct {
		OK bool `json:"ok"`
	}
	if err := json.Unmarshal(body, &testResp3); err != nil || !testResp3.OK {
		t.Fatalf("expected ok=true on instance #3 after rotation, got: %s", string(body))
	}
	if upstreamAuthOK.Load() <= beforeAuthHits {
		t.Fatalf("instance #3 did not decrypt cred with rotated KEK and reach upstream")
	}
}

type sentinelFallbackLLM struct {
	calls atomic.Int32
}

func (s *sentinelFallbackLLM) Stream(_ context.Context, _ llm.TurnReq, _ func(chunk string) error) (llm.TurnResult, error) {
	s.calls.Add(1)
	return llm.TurnResult{Text: "fallback-used"}, nil
}

func (s *sentinelFallbackLLM) Routes(_ context.Context) ([]llm.RouteMeta, error) {
	return []llm.RouteMeta{{Provider: "sentinel", Model: "global-default"}}, nil
}

func (s *sentinelFallbackLLM) Close() error {
	return nil
}

// TestGate16EmptyCredsNoFallback verifies that a tenant with 0 provider_creds and
// allow_global_fallback=false is strictly blocked from falling back to global LLM or speech sources.
func TestGate16EmptyCredsNoFallback(t *testing.T) {
	pg := openGate16PG(t)
	const tid = "g16_nofb"
	resetGate16Tenants(t, pg.adminPool, tid)
	t.Cleanup(func() { resetGate16Tenants(t, pg.adminPool, tid) })

	t.Setenv("TONE_SEAL_KEY", "")
	t.Setenv("TONE_SEAL_KEY_PREV", "")
	t.Setenv("TONE_SEAL_KEY_FILE", "")

	ctx := context.Background()
	st, err := store.Open(ctx, pg.appDSN)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	if _, err := st.UpsertTenant(ctx, store.Tenant{
		TenantID: tid,
		Code:     tid,
		Name:     "No Fallback Tenant",
		Edition:  "onprem",
		Status:   "active",
	}); err != nil {
		t.Fatalf("UpsertTenant: %v", err)
	}
	allowFalse := false
	if _, err := st.UpdateTenantOps(ctx, tid, store.TenantOpsPatch{
		AllowGlobalFallback: &allowFalse,
	}); err != nil {
		t.Fatalf("UpdateTenantOps allow_global_fallback=false: %v", err)
	}

	fallbackLLM := &sentinelFallbackLLM{}
	stateDir := t.TempDir()
	rt, srv := bootGate16Runtime(t, stateDir, pg.appDSN, "off", "", Dependencies{
		LLM: fallbackLLM,
	})
	defer func() {
		srv.Close()
		if cerr := rt.Close(); cerr != nil {
			t.Errorf("rt.Close: %v", cerr)
		}
	}()

	// 1. LLM router must return allowFallback=false, 0 creds, and block Stream without touching fallbackLLM.
	entries, allowFB, err := rt.LLMRouter.ResolveChain(ctx, tid, llm.CategoryChat, "")
	if err != nil {
		t.Fatalf("LLMRouter.ResolveChain: %v", err)
	}
	if len(entries) != 0 || allowFB {
		t.Fatalf("expected 0 entries and allowFallback=false, got len=%d allowFallback=%v", len(entries), allowFB)
	}
	if _, sErr := rt.LLMRouter.Stream(tenant.WithID(ctx, tid), llm.TurnReq{
		Messages: []llm.Message{{Role: "user", Content: "hello"}},
	}, func(string) error {
		return nil
	}); sErr == nil {
		t.Fatalf("expected LLMRouter.Stream to fail when allow_global_fallback=false and 0 creds")
	}
	if fallbackLLM.calls.Load() != 0 {
		t.Fatalf("fallback LLM was invoked %d times despite allow_global_fallback=false", fallbackLLM.calls.Load())
	}

	// 2. Speech router with explicit global fallback ASR/TTS must also block both ASR and TTS.
	speechRouter := speech.NewTenantSpeechRouter(
		"onprem",
		&storeCredBridge{pg: rt.PGStore},
		&vaultSecretOpener{vault: rt.Vault},
		rt.NetPolicy.SafeHTTPClient(5*time.Second),
		speech.NewAsrServeClient("http://127.0.0.1:8001", ""),
		speech.NewCosyVoiceClient("http://127.0.0.1:8002"),
	)
	for _, cat := range []string{speech.CategoryASR, speech.CategoryTTS} {
		sCreds, sAllowFB, sErr := speechRouter.ResolveChain(ctx, tid, cat, "")
		if sErr != nil {
			t.Fatalf("SpeechRouter.ResolveChain(%s): %v", cat, sErr)
		}
		if len(sCreds) != 0 || sAllowFB {
			t.Fatalf("expected 0 speech creds and allowFallback=false for %s, got len=%d allowFallback=%v", cat, len(sCreds), sAllowFB)
		}
	}
	if _, err := speechRouter.ResolveASR(ctx, tid, ""); !errors.Is(err, speech.ErrNoSpeechCreds) {
		t.Fatalf("expected ErrNoSpeechCreds from ResolveASR, got %v", err)
	}
	if _, err := speechRouter.ResolveTTS(ctx, tid, ""); !errors.Is(err, speech.ErrNoSpeechCreds) {
		t.Fatalf("expected ErrNoSpeechCreds from ResolveTTS, got %v", err)
	}
}

// TestGate16ContractsAndLoopback verifies zero-stub frontend-exact JSON payloads across
// all Wave 10 contract endpoints, 8kHz loopback WebSocket PCM + barge_in + hangup summary + VerifyWAV,
// dual-form Schema.Spec + UTF-8 BOM CSV export, and SPA static fallback with .map 404.
func TestGate16ContractsAndLoopback(t *testing.T) {
	pg := openGate16PG(t)
	resetGate16Tenants(t, pg.adminPool, "local")

	t.Setenv("TONE_SEAL_KEY", "")
	t.Setenv("TONE_SEAL_KEY_PREV", "")
	t.Setenv("TONE_SEAL_KEY_FILE", "")

	stateDir := t.TempDir()
	bootTok := "gate16-contracts-boot-token-1234"
	if err := os.WriteFile(filepath.Join(stateDir, "bootstrap.token"), []byte(bootTok), 0o600); err != nil {
		t.Fatalf("write bootstrap.token: %v", err)
	}

	// Build a minimal static SPA directory including a .map file to prove *.map is always 404.
	webDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(webDir, "assets"), 0o755); err != nil {
		t.Fatalf("mkdir assets: %v", err)
	}
	const indexHTML = "<!doctype html><html><body><div id=\"root\">tone-gate16-spa</div></body></html>"
	if err := os.WriteFile(filepath.Join(webDir, "index.html"), []byte(indexHTML), 0o644); err != nil {
		t.Fatalf("write index.html: %v", err)
	}
	if err := os.WriteFile(filepath.Join(webDir, "assets", "test.js.map"), []byte(`{"version":3}`), 0o644); err != nil {
		t.Fatalf("write test.js.map: %v", err)
	}

	rt, srv := bootGate16Runtime(t, stateDir, pg.appDSN, "off", webDir, Dependencies{})
	defer func() {
		srv.Close()
		if cerr := rt.Close(); cerr != nil {
			t.Errorf("rt.Close: %v", cerr)
		}
	}()

	cli := newGate16WebClient(t, srv.URL)

	// 0. SPA static fallback: / -> 200, /admin/routes -> 200, /assets/test.js.map -> 404.
	code, _, body := cli.doJSON(t, http.MethodGet, "/", nil, false)
	if code != http.StatusOK || !strings.Contains(string(body), "tone-gate16-spa") {
		t.Fatalf("GET / failed: status=%d body=%s", code, string(body))
	}
	code, _, body = cli.doJSON(t, http.MethodGet, "/admin/routes", nil, false)
	if code != http.StatusOK || !strings.Contains(string(body), "tone-gate16-spa") {
		t.Fatalf("GET /admin/routes SPA fallback failed: status=%d body=%s", code, string(body))
	}
	code, _, _ = cli.doJSON(t, http.MethodGet, "/assets/test.js.map", nil, false)
	if code != http.StatusNotFound {
		t.Fatalf("GET /assets/test.js.map expected 404, got %d", code)
	}

	// Bootstrap & login as org_admin.
	code, _, body = cli.doJSON(t, http.MethodPost, "/api/v1/auth/bootstrap", map[string]any{
		"bootstrap_token": bootTok,
		"eval_license":    true,
		"admin_login":     "g16user",
		"admin_name":      "Gate16 Contract Admin",
		"admin_pwd":       "ContractPass#2026",
	}, false)
	if code != http.StatusOK {
		t.Fatalf("bootstrap failed: status=%d body=%s", code, string(body))
	}
	cli.loginWebSession(t, "local", "g16user", "ContractPass#2026", "")

	// 1. GET /api/v1/onboarding/readiness (has_cred == has_provider).
	code, _, body = cli.doJSON(t, http.MethodGet, "/api/v1/onboarding/readiness", nil, true)
	if code != http.StatusOK {
		t.Fatalf("onboarding/readiness failed: status=%d body=%s", code, string(body))
	}
	var readyResp map[string]any
	if err := json.Unmarshal(body, &readyResp); err != nil {
		t.Fatalf("unmarshal readiness: %v", err)
	}
	hasCred, okCred := readyResp["has_cred"].(bool)
	hasProv, okProv := readyResp["has_provider"].(bool)
	if !okCred || !okProv || hasCred != hasProv {
		t.Fatalf("readiness contract mismatch: %s", string(body))
	}

	// 2. POST /api/v1/trunks/scan (gateways & hits dual keys).
	code, _, body = cli.doJSON(t, http.MethodPost, "/api/v1/trunks/scan", map[string]any{
		"cidr":  "192.168.254.254/32",
		"ports": []int{5069},
	}, true)
	if code != http.StatusOK {
		t.Fatalf("trunks/scan failed: status=%d body=%s", code, string(body))
	}
	var trunkScanResp map[string]any
	if err := json.Unmarshal(body, &trunkScanResp); err != nil {
		t.Fatalf("unmarshal trunks/scan: %v", err)
	}
	if _, okG := trunkScanResp["gateways"].([]any); !okG {
		t.Fatalf("trunks/scan missing gateways array: %s", string(body))
	}
	if _, okH := trunkScanResp["hits"].([]any); !okH {
		t.Fatalf("trunks/scan missing hits array: %s", string(body))
	}

	// 3. POST /api/v1/providers/scan (endpoints & items dual keys).
	code, _, body = cli.doJSON(t, http.MethodPost, "/api/v1/providers/scan", map[string]any{
		"hosts": []string{"127.0.0.1"},
	}, true)
	if code != http.StatusOK {
		t.Fatalf("providers/scan failed: status=%d body=%s", code, string(body))
	}
	var provScanResp map[string]any
	if err := json.Unmarshal(body, &provScanResp); err != nil {
		t.Fatalf("unmarshal providers/scan: %v", err)
	}
	if _, okE := provScanResp["endpoints"].([]any); !okE {
		t.Fatalf("providers/scan missing endpoints array: %s", string(body))
	}
	if _, okI := provScanResp["items"].([]any); !okI {
		t.Fatalf("providers/scan missing items array: %s", string(body))
	}

	// 4. POST /api/v1/onboarding/quick-route (pack_id -> route_id, schema_fields).
	code, _, body = cli.doJSON(t, http.MethodPost, "/api/v1/onboarding/quick-route", map[string]any{
		"pack_id": "service_followup",
	}, true)
	if code != http.StatusOK {
		t.Fatalf("onboarding/quick-route failed: status=%d body=%s", code, string(body))
	}
	var qrResp struct {
		RouteID      string `json:"route_id"`
		SchemaID     string `json:"schema_id"`
		SchemaFields []any  `json:"schema_fields"`
	}
	if err := json.Unmarshal(body, &qrResp); err != nil || qrResp.RouteID == "" || qrResp.SchemaID == "" || len(qrResp.SchemaFields) == 0 {
		t.Fatalf("unexpected quick-route response: %s", string(body))
	}

	// 5. Loopback ticket + 8kHz WS roundtrip (PCM uplink, utterance, barge_in, hangup -> summary + VerifyWAV).
	code, _, body = cli.doJSON(t, http.MethodPost, "/api/v1/calls/loopback/ticket", map[string]any{
		"route_id": qrResp.RouteID,
	}, true)
	if code != http.StatusOK {
		t.Fatalf("loopback/ticket failed: status=%d body=%s", code, string(body))
	}
	var lbtResp struct {
		Ticket    string `json:"ticket"`
		ExpiresIn int    `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &lbtResp); err != nil || !strings.HasPrefix(lbtResp.Ticket, "lbt_") || lbtResp.ExpiresIn <= 0 {
		t.Fatalf("invalid loopback/ticket response: %s", string(body))
	}

	wsURL := srv.URL + "/api/v1/calls/loopback/ws?loopback_ticket=" + lbtResp.Ticket + "&route_id=" + qrResp.RouteID + "&sample_rate=8000"
	ws := dialTestWS(t, wsURL)
	defer func() {
		if cerr := ws.Close(); cerr != nil && !errors.Is(cerr, net.ErrClosed) {
			t.Logf("close ws: %v", cerr)
		}
	}()

	var sawReady, sawGreeting, sawBinary bool
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && (!sawReady || !sawGreeting || !sawBinary) {
		op, payload, rErr := ws.ReadFrame(2 * time.Second)
		if rErr != nil {
			t.Fatalf("read initial loopback frame: %v", rErr)
		}
		if op == 0x2 {
			sawBinary = true
			continue
		}
		if op == 0x1 {
			var m map[string]any
			if json.Unmarshal(payload, &m) == nil {
				switch m["type"] {
				case "media.ready":
					sawReady = true
				case "utterance":
					if m["role"] == "ai" {
						sawGreeting = true
					}
				}
			}
		}
	}
	if !sawReady || !sawGreeting || !sawBinary {
		t.Fatalf("missing initial loopback frames: ready=%v greeting=%v binary=%v", sawReady, sawGreeting, sawBinary)
	}

	// Send real 8kHz mono PCM16 frames (320 bytes = 20ms).
	rawUplink := pcm16ToBytes(genSinePCM(8000, 3200, 320.0, 3500.0))
	for off := 0; off+320 <= len(rawUplink); off += 320 {
		if err := ws.SendFrame(0x2, rawUplink[off:off+320]); err != nil {
			t.Fatalf("send 8kHz PCM frame: %v", err)
		}
	}
	if err := ws.SendJSON(map[string]any{"type": "barge_in"}); err != nil {
		t.Fatalf("send barge_in: %v", err)
	}
	if err := ws.SendJSON(map[string]any{
		"type":    "transcript",
		"channel": 1,
		"text":    "非常满意，问题已解决，不需要人工回电",
		"final":   true,
	}); err != nil {
		t.Fatalf("send transcript: %v", err)
	}

	var sawCallerUtter bool
	deadline = time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) && !sawCallerUtter {
		op, payload, rErr := ws.ReadFrame(2 * time.Second)
		if rErr != nil {
			t.Fatalf("read caller utterance: %v", rErr)
		}
		if op != 0x1 {
			continue
		}
		var m map[string]any
		if json.Unmarshal(payload, &m) == nil && m["type"] == "utterance" && m["role"] == "caller" {
			sawCallerUtter = true
		}
	}
	if !sawCallerUtter {
		t.Fatalf("did not receive caller utterance frame")
	}

	if err := ws.SendJSON(map[string]any{"type": "hangup"}); err != nil {
		t.Fatalf("send hangup: %v", err)
	}
	var summaryMsg map[string]any
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		op, payload, rErr := ws.ReadFrame(2 * time.Second)
		if rErr != nil {
			t.Fatalf("read summary frame: %v", rErr)
		}
		if op == 0x1 {
			var m map[string]any
			if json.Unmarshal(payload, &m) == nil && m["type"] == "summary" {
				summaryMsg = m
				break
			}
		}
	}
	if summaryMsg == nil {
		t.Fatalf("did not receive summary frame after hangup")
	}
	callID, _ := summaryMsg["call_id"].(string)
	if callID == "" || summaryMsg["seal_status"] != "verified" {
		t.Fatalf("unexpected loopback summary: %+v", summaryMsg)
	}

	// Verify sealed stereo WAV on disk via seal.VerifyWAV.
	wavPath := filepath.Join(stateDir, "recordings", sanitizeCode(callID)+".wav")
	sealPath := filepath.Join(stateDir, "recordings", sanitizeCode(callID)+".seal.json")
	wavBytes, err := os.ReadFile(wavPath)
	if err != nil {
		t.Fatalf("read loopback WAV %s: %v", wavPath, err)
	}
	sealBytes, err := os.ReadFile(sealPath)
	if err != nil {
		t.Fatalf("read loopback seal %s: %v", sealPath, err)
	}
	var meta seal.Envelope
	if err := json.Unmarshal(sealBytes, &meta); err != nil {
		t.Fatalf("unmarshal seal envelope: %v", err)
	}
	wavSecret, err := rt.Vault.DeriveSubkey("tone:subkey:wav-seal-hmac:v1", 32)
	if err != nil {
		t.Fatalf("derive wav seal subkey: %v", err)
	}
	if err := seal.VerifyWAV(wavSecret, wavBytes, meta); err != nil {
		t.Fatalf("seal.VerifyWAV failed: %v", err)
	}

	// Single-use ticket replay must fail with 401.
	replayCode, _, _ := cli.doJSON(t, http.MethodGet, "/api/v1/calls/loopback/ws?loopback_ticket="+lbtResp.Ticket, nil, false)
	if replayCode != http.StatusUnauthorized {
		t.Fatalf("replayed loopback ticket expected 401, got %d", replayCode)
	}

	// 6. POST /api/v1/users without password -> temp_password + must_change_pwd=true.
	code, _, body = cli.doJSON(t, http.MethodPost, "/api/v1/users", map[string]any{
		"login": "g16staff",
		"name":  "Gate16 Staff",
		"role":  "agent",
	}, true)
	if code != http.StatusCreated {
		t.Fatalf("create user without password failed: status=%d body=%s", code, string(body))
	}
	var userResp struct {
		ID            string `json:"id"`
		MustChangePwd bool   `json:"must_change_pwd"`
		TempPassword  string `json:"temp_password"`
	}
	if err := json.Unmarshal(body, &userResp); err != nil || userResp.ID == "" || !userResp.MustChangePwd || len(userResp.TempPassword) < 16 {
		t.Fatalf("unexpected create user response: %s", string(body))
	}

	// 7. POST /api/v1/voices/challenge (challenge & phrase) + /api/v1/voices/enroll.
	code, _, body = cli.doJSON(t, http.MethodPost, "/api/v1/voices/challenge", map[string]any{}, true)
	if code != http.StatusOK {
		t.Fatalf("voices/challenge failed: status=%d body=%s", code, string(body))
	}
	var chResp struct {
		Challenge string `json:"challenge"`
		Phrase    string `json:"phrase"`
		ExpiresIn int    `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &chResp); err != nil || chResp.Challenge == "" || chResp.Challenge != chResp.Phrase || chResp.ExpiresIn <= 0 {
		t.Fatalf("unexpected voices/challenge response: %s", string(body))
	}
	pcmEnroll := bytes.Repeat([]byte{0x05, 0x0A}, 160)
	code, _, body = cli.doJSON(t, http.MethodPost, "/api/v1/voices/enroll", map[string]any{
		"name":        "Gate16 Voice",
		"phrase":      chResp.Phrase,
		"sample_rate": 16000,
		"pcm_b64":     base64.StdEncoding.EncodeToString(pcmEnroll),
	}, true)
	if code != http.StatusOK {
		t.Fatalf("voices/enroll failed: status=%d body=%s", code, string(body))
	}
	var vcResp struct {
		ID         string `json:"id"`
		SpeakerRef string `json:"speaker_ref"`
		SealHash   string `json:"seal_hash"`
	}
	if err := json.Unmarshal(body, &vcResp); err != nil || vcResp.ID == "" || vcResp.SpeakerRef == "" || vcResp.SealHash == "" {
		t.Fatalf("unexpected voices/enroll response: %s", string(body))
	}

	// 8. POST /api/v1/entries with tags as string AND []string + POST /api/v1/entries/import with {csv_text}.
	code, _, body = cli.doJSON(t, http.MethodPost, "/api/v1/entries", map[string]any{
		"name":   "Alice StringTags",
		"phone":  "13800001111",
		"region": "上海",
		"tags":   "VIP，重点",
	}, true)
	if code != http.StatusCreated {
		t.Fatalf("entries string tags failed: status=%d body=%s", code, string(body))
	}
	var ent1 store.Entry
	if err := json.Unmarshal(body, &ent1); err != nil || ent1.Tags != "VIP,重点" {
		t.Fatalf("unexpected string tags entry: %s", string(body))
	}

	code, _, body = cli.doJSON(t, http.MethodPost, "/api/v1/entries", map[string]any{
		"name":   "Bob ArrayTags",
		"phone":  "13800002222",
		"region": "深圳",
		"tags":   []string{"复访", "高意向"},
		"note":   "需要次日跟进",
	}, true)
	if code != http.StatusCreated {
		t.Fatalf("entries array tags failed: status=%d body=%s", code, string(body))
	}
	var ent2 store.Entry
	if err := json.Unmarshal(body, &ent2); err != nil || ent2.Tags != "复访,高意向" || !strings.Contains(string(ent2.Attrs), "需要次日跟进") {
		t.Fatalf("unexpected array tags entry: %s", string(body))
	}

	code, _, body = cli.doJSON(t, http.MethodPost, "/api/v1/entries/import", map[string]any{
		"csv_text": "name,phone,region,tags\n王五,13900139000,北京,VIP\n",
	}, true)
	if code != http.StatusOK {
		t.Fatalf("entries/import csv_text failed: status=%d body=%s", code, string(body))
	}
	var impEntResp struct {
		Imported int `json:"imported"`
	}
	if err := json.Unmarshal(body, &impEntResp); err != nil || impEntResp.Imported < 1 {
		t.Fatalf("unexpected entries/import response: %s", string(body))
	}

	// 9. Dual-form Schema.Spec ([...] and {"fields":[...]}) + CSV export with UTF-8 BOM.
	code, _, body = cli.doJSON(t, http.MethodPost, "/api/v1/schemas", map[string]any{
		"id":            "sch_g16_array",
		"code":          "g16_array",
		"title":         "数组表单",
		"version":       1,
		"need_evidence": true,
		"spec":          json.RawMessage(`[{"key":"order_no","label":"工单编号","data_type":"text","required":true}]`),
	}, true)
	if code != http.StatusOK {
		t.Fatalf("put array schema failed: status=%d body=%s", code, string(body))
	}

	code, _, body = cli.doJSON(t, http.MethodPost, "/api/v1/schemas", map[string]any{
		"id":            "sch_g16_obj",
		"code":          "g16_obj",
		"title":         "对象表单",
		"version":       1,
		"need_evidence": true,
		"spec":          json.RawMessage(`{"fields":[{"key":"city_name","label":"所在城市","data_type":"text"}]}`),
	}, true)
	if code != http.StatusOK {
		t.Fatalf("put object schema failed: status=%d body=%s", code, string(body))
	}

	code, hdr, body := cli.doJSON(t, http.MethodGet, "/api/v1/records/export", nil, true)
	if code != http.StatusOK {
		t.Fatalf("records/export failed: status=%d body=%s", code, string(body))
	}
	if !strings.Contains(hdr.Get("Content-Type"), "text/csv") {
		t.Fatalf("records/export content-type=%q, want text/csv", hdr.Get("Content-Type"))
	}
	if !bytes.HasPrefix(body, []byte{0xEF, 0xBB, 0xBF}) {
		t.Fatalf("records/export missing UTF-8 BOM prefix")
	}
	csvText := string(body[3:])
	if !strings.Contains(csvText, "工单编号") || !strings.Contains(csvText, "所在城市") {
		t.Fatalf("records/export missing expanded dual-form schema columns:\n%s", csvText)
	}
}
