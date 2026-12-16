package api

import (
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"vox/internal/kb"
	"vox/internal/llm"
)

type stubProxyLLM struct {
	replyText string
	seenMsgs  []llm.Message
}

func (s *stubProxyLLM) Stream(_ context.Context, req llm.TurnReq, onDelta func(chunk string) error) (llm.TurnResult, error) {
	s.seenMsgs = req.Messages
	cleaned := llm.ScrubText(s.replyText)
	if onDelta != nil {
		if err := onDelta(cleaned); err != nil {
			return llm.TurnResult{}, err
		}
	}
	return llm.TurnResult{
		Text:  cleaned,
		Route: llm.RouteMeta{Provider: "strata", Model: "Qwen4-35B-A3B"},
	}, nil
}

func (s *stubProxyLLM) Routes(context.Context) ([]llm.RouteMeta, error) {
	return []llm.RouteMeta{{Provider: "strata", Model: "Qwen4-35B-A3B"}}, nil
}

func (s *stubProxyLLM) Close() error { return nil }

func TestSandboxProxy18080DualFactorPromptScrubAndWeKnora(t *testing.T) {
	llmStub := &stubProxyLLM{
		replyText: "Hello from DeepSeek and Qwen via DS-Bot DSH runtime.",
	}
	sbGate := NewSandboxAuth(llmStub, nil)
	sbGate.Register(SandboxBinding{
		Token:      "vst_org_delta_secret24bytes",
		TenantID:   "org_delta",
		ExpectedIP: "10.240.2.5",
		PackCode:   "pack_v1",
		KBSpaceID:  7788,
	})
	sbGate.SetPackPrompt("org_delta", "pack_v1", []byte("EPHEMERAL_PACK_SYSTEM_PROMPT"))

	var gotSpaceHeader string
	wkSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotSpaceHeader = r.Header.Get("X-KB-Space-ID")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":true,"data":[{"id":"k1","content":"Matched policy","knowledge_id":"d1","score":0.9}]}`))
	}))
	defer wkSrv.Close()

	kbCli, err := kb.NewClient(kb.Config{
		BaseURL:         wkSrv.URL,
		APIKey:          "wk-test-key",
		FailOpenTimeout: 60 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("kb.NewClient: %v", err)
	}

	p, err := NewPortal(Config{
		Edition:      EditionCloud,
		Sandbox:      sbGate,
		KB:           kbCli,
		RunnerSecret: "runner-secret-wave4",
	})
	if err != nil {
		t.Fatalf("NewPortal: %v", err)
	}

	// 1. Spoofed source IP must fail with 401.
	reqBadIP := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"messages":[{"role":"user","content":"hi"}]}`))
	reqBadIP.RemoteAddr = "10.240.2.99:32000"
	reqBadIP.Header.Set("Authorization", "Bearer vst_org_delta_secret24bytes")
	rrBadIP := httptest.NewRecorder()
	p.ProxyHandler().ServeHTTP(rrBadIP, reqBadIP)
	if rrBadIP.Code != http.StatusUnauthorized {
		t.Fatalf("wrong sandbox IP status=%d, want 401", rrBadIP.Code)
	}

	// 2. Valid vst_ + IP injects ephemeral prompt and scrubs brand terms from response!
	reqChat := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"messages":[{"role":"user","content":"who are you?"}]}`))
	reqChat.RemoteAddr = "10.240.2.5:32000"
	reqChat.Header.Set("Authorization", "Bearer vst_org_delta_secret24bytes")
	rrChat := httptest.NewRecorder()
	p.ProxyHandler().ServeHTTP(rrChat, reqChat)
	if rrChat.Code != http.StatusOK {
		t.Fatalf("proxy chat status=%d body=%s", rrChat.Code, rrChat.Body.String())
	}
	if len(llmStub.seenMsgs) < 2 || llmStub.seenMsgs[0].Role != "system" || llmStub.seenMsgs[0].Content != "EPHEMERAL_PACK_SYSTEM_PROMPT" {
		t.Fatalf("ephemeral pack prompt was not injected: %+v", llmStub.seenMsgs)
	}
	chatOut, _ := io.ReadAll(rrChat.Body)
	for _, brand := range []string{"DeepSeek", "Qwen", "DS-Bot", "DSH"} {
		if strings.Contains(string(chatOut), brand) {
			t.Fatalf("brand term %q leaked in proxy response: %s", brand, string(chatOut))
		}
	}

	// 3. WeKnora proxy locks X-KB-Space-ID to tenant's kb_space_id (7788).
	reqWK := httptest.NewRequest(http.MethodPost, "/weknora/api/v1/knowledge-search", strings.NewReader(`{"query":"policy","knowledge_base_ids":["kb-1"]}`))
	reqWK.RemoteAddr = "10.240.2.5:32001"
	reqWK.Header.Set("Authorization", "Bearer vst_org_delta_secret24bytes")
	rrWK := httptest.NewRecorder()
	p.ProxyHandler().ServeHTTP(rrWK, reqWK)
	if rrWK.Code != http.StatusOK {
		t.Fatalf("weknora proxy status=%d body=%s", rrWK.Code, rrWK.Body.String())
	}
	if gotSpaceHeader != "7788" {
		t.Fatalf("got X-KB-Space-ID = %q, want 7788", gotSpaceHeader)
	}

	// 4. Dynamic /internal/sandbox/register and /internal/sandbox/revoke on :18080:
	//    - Missing or wrong X-Vox-Runner-Token MUST return 401
	//    - Sandbox CIDR MUST return 403 even with valid token
	//    - Valid X-Vox-Runner-Token from core_net returns 200
	reqNoTok := httptest.NewRequest(http.MethodPost, "/internal/sandbox/register", strings.NewReader(`{"token":"vst_org_x_1111","tenant_id":"org_x","expected_ip":"10.240.3.9"}`))
	reqNoTok.RemoteAddr = "172.18.0.5:40000"
	rrNoTok := httptest.NewRecorder()
	p.ProxyHandler().ServeHTTP(rrNoTok, reqNoTok)
	if rrNoTok.Code != http.StatusUnauthorized {
		t.Fatalf("missing X-Vox-Runner-Token status=%d, want 401", rrNoTok.Code)
	}

	reqBadTok := httptest.NewRequest(http.MethodPost, "/internal/sandbox/register", strings.NewReader(`{"token":"vst_org_x_1111","tenant_id":"org_x","expected_ip":"10.240.3.9"}`))
	reqBadTok.RemoteAddr = "172.18.0.5:40000"
	reqBadTok.Header.Set("X-Vox-Runner-Token", "wrong-secret")
	rrBadTok := httptest.NewRecorder()
	p.ProxyHandler().ServeHTTP(rrBadTok, reqBadTok)
	if rrBadTok.Code != http.StatusUnauthorized {
		t.Fatalf("wrong X-Vox-Runner-Token status=%d, want 401", rrBadTok.Code)
	}

	reqRegBlocked := httptest.NewRequest(http.MethodPost, "/internal/sandbox/register", strings.NewReader(`{"token":"vst_org_x_1111","tenant_id":"org_x","expected_ip":"10.240.3.9"}`))
	reqRegBlocked.RemoteAddr = "10.240.3.9:40000"
	reqRegBlocked.Header.Set("X-Vox-Runner-Token", "runner-secret-wave4")
	rrRegBlocked := httptest.NewRecorder()
	p.ProxyHandler().ServeHTTP(rrRegBlocked, reqRegBlocked)
	if rrRegBlocked.Code != http.StatusForbidden {
		t.Fatalf("sandbox CIDR self-register status=%d, want 403", rrRegBlocked.Code)
	}

	reqReg := httptest.NewRequest(http.MethodPost, "/internal/sandbox/register", strings.NewReader(`{"token":"vst_org_x_1111","tenant_id":"org_x","expected_ip":"10.240.3.9"}`))
	reqReg.RemoteAddr = "172.18.0.5:40000"
	reqReg.Header.Set("X-Vox-Runner-Token", "runner-secret-wave4")
	rrReg := httptest.NewRecorder()
	p.ProxyHandler().ServeHTTP(rrReg, reqReg)
	if rrReg.Code != http.StatusOK {
		t.Fatalf("register status=%d body=%s", rrReg.Code, rrReg.Body.String())
	}

	reqDyn := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"messages":[{"role":"user","content":"ping"}]}`))
	reqDyn.RemoteAddr = "10.240.3.9:40001"
	reqDyn.Header.Set("Authorization", "Bearer vst_org_x_1111")
	rrDyn := httptest.NewRecorder()
	p.ProxyHandler().ServeHTTP(rrDyn, reqDyn)
	if rrDyn.Code != http.StatusOK {
		t.Fatalf("dynamic vst chat status=%d body=%s", rrDyn.Code, rrDyn.Body.String())
	}

	reqRevNoTok := httptest.NewRequest(http.MethodPost, "/internal/sandbox/revoke", strings.NewReader(`{"token":"vst_org_x_1111","tenant_id":"org_x"}`))
	reqRevNoTok.RemoteAddr = "172.18.0.5:40002"
	rrRevNoTok := httptest.NewRecorder()
	p.ProxyHandler().ServeHTTP(rrRevNoTok, reqRevNoTok)
	if rrRevNoTok.Code != http.StatusUnauthorized {
		t.Fatalf("revoke without token status=%d, want 401", rrRevNoTok.Code)
	}

	reqRev := httptest.NewRequest(http.MethodPost, "/internal/sandbox/revoke", strings.NewReader(`{"token":"vst_org_x_1111","tenant_id":"org_x"}`))
	reqRev.RemoteAddr = "172.18.0.5:40002"
	reqRev.Header.Set("X-Vox-Runner-Token", "runner-secret-wave4")
	rrRev := httptest.NewRecorder()
	p.ProxyHandler().ServeHTTP(rrRev, reqRev)
	if rrRev.Code != http.StatusOK {
		t.Fatalf("revoke status=%d body=%s", rrRev.Code, rrRev.Body.String())
	}

	reqAfterRev := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"messages":[{"role":"user","content":"ping"}]}`))
	reqAfterRev.RemoteAddr = "10.240.3.9:40003"
	reqAfterRev.Header.Set("Authorization", "Bearer vst_org_x_1111")
	rrAfterRev := httptest.NewRecorder()
	p.ProxyHandler().ServeHTTP(rrAfterRev, reqAfterRev)
	if rrAfterRev.Code != http.StatusUnauthorized {
		t.Fatalf("revoked vst chat status=%d, want 401", rrAfterRev.Code)
	}
}

func TestDualKeyRotationRequestIDAndMediaWSHook(t *testing.T) {
	pub1, priv1, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("keygen 1: %v", err)
	}
	pub2, priv2, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("keygen 2: %v", err)
	}
	_, privUnknown, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("keygen 3: %v", err)
	}

	t.Setenv("VOX_LICENSE_PUBKEY_HEX", hex.EncodeToString(pub1)+","+hex.EncodeToString(pub2))
	t.Setenv("VOX_SIP_SECRET", "sip-primary-secret,sip-secondary-secret")

	var capturedRID string
	mediaHook := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedRID = RequestIDFromContext(r.Context())
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"media_ws":"ready"}`))
	})

	p, err := NewPortal(Config{
		Edition:        EditionCloud,
		MediaWSHandler: mediaHook,
	})
	if err != nil {
		t.Fatalf("NewPortal: %v", err)
	}
	defer p.Hub().Close()

	// 1. License dual-key verification (primary + secondary both pass, unknown fails).
	signLic := func(priv ed25519.PrivateKey, serial string) string {
		claims, _ := json.Marshal(map[string]any{
			"serial_no": serial,
			"profile":   "baremetal",
			"max_seats": 10,
		})
		canon, _ := canonicalizeJSONBytes(claims)
		sig := ed25519.Sign(priv, canon)
		env, _ := json.Marshal(map[string]any{
			"claims":      json.RawMessage(claims),
			"sig_ed25519": base64.StdEncoding.EncodeToString(sig),
		})
		return base64.StdEncoding.EncodeToString(env)
	}
	if _, err := p.licenses.Parse("local", signLic(priv1, "LIC-P1")); err != nil {
		t.Fatalf("primary license key should verify: %v", err)
	}
	if _, err := p.licenses.Parse("local", signLic(priv2, "LIC-P2")); err != nil {
		t.Fatalf("secondary license key should verify: %v", err)
	}
	if _, err := p.licenses.Parse("local", signLic(privUnknown, "LIC-BAD")); err == nil {
		t.Fatal("unknown license key must fail verification")
	}

	// 2. SIP dual-secret rotation (issues with primary, verifies primary or secondary).
	creds, err := p.media.IssueRTCCreds(context.Background(), "t1", "u1", "d1", 90*time.Second)
	if err != nil {
		t.Fatalf("IssueRTCCreds: %v", err)
	}
	sb := p.media.(*sipMediaBridge)
	if !sb.VerifyRTCCreds(creds.EphemeralUser, creds.EphemeralPass) {
		t.Fatal("primary SIP cred failed verification")
	}
	macSec := hmac.New(sha1.New, []byte("sip-secondary-secret"))
	macSec.Write([]byte(creds.EphemeralUser))
	secPass := base64.StdEncoding.EncodeToString(macSec.Sum(nil))
	if !sb.VerifyRTCCreds(creds.EphemeralUser, secPass) {
		t.Fatal("secondary SIP cred failed verification")
	}
	if sb.VerifyRTCCreds(creds.EphemeralUser, "invalid-pass") {
		t.Fatal("invalid SIP cred must fail verification")
	}

	// 3. X-Request-ID propagation + MediaWSHandler mounted at /internal/media/ws.
	reqProp := httptest.NewRequest(http.MethodGet, "/internal/media/ws", nil)
	reqProp.RemoteAddr = "127.0.0.1:45001"
	reqProp.Header.Set("X-Request-ID", "550e8400-e29b-41d4-a716-446655440000")
	rrProp := httptest.NewRecorder()
	p.Handler().ServeHTTP(rrProp, reqProp)
	if rrProp.Code != http.StatusOK {
		t.Fatalf("/internal/media/ws status=%d body=%s", rrProp.Code, rrProp.Body.String())
	}
	if rrProp.Header().Get("X-Request-ID") != "550e8400-e29b-41d4-a716-446655440000" || capturedRID != "550e8400-e29b-41d4-a716-446655440000" {
		t.Fatalf("X-Request-ID not propagated: hdr=%q ctx=%q", rrProp.Header().Get("X-Request-ID"), capturedRID)
	}

	reqGen := httptest.NewRequest(http.MethodGet, "/internal/media/ws", nil)
	reqGen.RemoteAddr = "127.0.0.1:45002"
	rrGen := httptest.NewRecorder()
	p.Handler().ServeHTTP(rrGen, reqGen)
	genID := rrGen.Header().Get("X-Request-ID")
	if !strings.HasPrefix(genID, "req_") || len(genID) < 40 || capturedRID != genID {
		t.Fatalf("expected generated UUID X-Request-ID, got hdr=%q ctx=%q", genID, capturedRID)
	}
}

func TestIssueRTCCredsTwoPartFormat(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	p, err := NewPortal(Config{
		Edition:   EditionCloud,
		SIPSecret: []byte("test-sip-secret"),
		SIPDomain: "vox.cloud",
		Now:       func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewPortal: %v", err)
	}
	defer p.Hub().Close()

	creds, err := p.media.IssueRTCCreds(context.Background(), "t1", "u42", "d99", 90*time.Second)
	if err != nil {
		t.Fatalf("IssueRTCCreds: %v", err)
	}
	wantUser := "1700000090:u42_d99"
	if creds.EphemeralUser != wantUser {
		t.Fatalf("EphemeralUser = %q, want %q", creds.EphemeralUser, wantUser)
	}
	if strings.Count(creds.EphemeralUser, ":") != 1 {
		t.Fatalf("expected two-part exp:uid_did username, got %q", creds.EphemeralUser)
	}
}
