package api

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"tone/internal/kb"
	"tone/internal/llm"
	"tone/internal/tenant"
)

type stubProxyLLM struct {
	replyText  string
	seenMsgs   []llm.Message
	seenTenant string
}

func (s *stubProxyLLM) Stream(ctx context.Context, req llm.TurnReq, onDelta func(chunk string) error) (llm.TurnResult, error) {
	s.seenMsgs = req.Messages
	if tid, err := tenant.ResolveID(ctx, tenant.ModeCloud); err == nil {
		s.seenTenant = tid
	}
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
	if llmStub.seenTenant != "org_delta" {
		t.Fatalf("ForwardChat tenant context = %q, want org_delta", llmStub.seenTenant)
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
	//    - Missing or wrong X-Tone-Runner-Token MUST return 401
	//    - Sandbox CIDR MUST return 403 even with valid token
	//    - Valid X-Tone-Runner-Token from core_net returns 200
	reqNoTok := httptest.NewRequest(http.MethodPost, "/internal/sandbox/register", strings.NewReader(`{"token":"vst_org_x_1111","tenant_id":"org_x","expected_ip":"10.240.3.9"}`))
	reqNoTok.RemoteAddr = "172.18.0.5:40000"
	rrNoTok := httptest.NewRecorder()
	p.ProxyHandler().ServeHTTP(rrNoTok, reqNoTok)
	if rrNoTok.Code != http.StatusUnauthorized {
		t.Fatalf("missing X-Tone-Runner-Token status=%d, want 401", rrNoTok.Code)
	}

	reqBadTok := httptest.NewRequest(http.MethodPost, "/internal/sandbox/register", strings.NewReader(`{"token":"vst_org_x_1111","tenant_id":"org_x","expected_ip":"10.240.3.9"}`))
	reqBadTok.RemoteAddr = "172.18.0.5:40000"
	reqBadTok.Header.Set("X-Tone-Runner-Token", "wrong-secret")
	rrBadTok := httptest.NewRecorder()
	p.ProxyHandler().ServeHTTP(rrBadTok, reqBadTok)
	if rrBadTok.Code != http.StatusUnauthorized {
		t.Fatalf("wrong X-Tone-Runner-Token status=%d, want 401", rrBadTok.Code)
	}

	reqRegBlocked := httptest.NewRequest(http.MethodPost, "/internal/sandbox/register", strings.NewReader(`{"token":"vst_org_x_1111","tenant_id":"org_x","expected_ip":"10.240.3.9"}`))
	reqRegBlocked.RemoteAddr = "10.240.3.9:40000"
	reqRegBlocked.Header.Set("X-Tone-Runner-Token", "runner-secret-wave4")
	rrRegBlocked := httptest.NewRecorder()
	p.ProxyHandler().ServeHTTP(rrRegBlocked, reqRegBlocked)
	if rrRegBlocked.Code != http.StatusForbidden {
		t.Fatalf("sandbox CIDR self-register status=%d, want 403", rrRegBlocked.Code)
	}

	reqReg := httptest.NewRequest(http.MethodPost, "/internal/sandbox/register", strings.NewReader(`{"token":"vst_org_x_1111","tenant_id":"org_x","expected_ip":"10.240.3.9"}`))
	reqReg.RemoteAddr = "172.18.0.5:40000"
	reqReg.Header.Set("X-Tone-Runner-Token", "runner-secret-wave4")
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
	reqRev.Header.Set("X-Tone-Runner-Token", "runner-secret-wave4")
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

	t.Setenv("TONE_LICENSE_PUBKEY_HEX", hex.EncodeToString(pub1)+","+hex.EncodeToString(pub2))
	t.Setenv("TONE_SIP_SECRET", "sip-primary-secret,sip-secondary-secret")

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
		SIPDomain: "tone.cloud",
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

func TestVoiceDispatchAndWSRelay18080(t *testing.T) {
	// Upstream echo WebSocket server verifying master key injection from VoiceVault.
	var gotUpstreamAuth string
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUpstreamAuth = r.Header.Get("Authorization")
		wsKey := r.Header.Get("Sec-WebSocket-Key")
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "no hijack", http.StatusInternalServerError)
			return
		}
		conn, rw, err := hj.Hijack()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + computeWSAccept(wsKey) + "\r\n\r\n")
		_ = rw.Flush()
		op, payload, err := readWSFrame(rw.Reader)
		if err != nil {
			return
		}
		_ = writeWSFrame(conn, op, append([]byte("echo:"), payload...))
		_ = writeWSFrame(conn, 0x8, nil)
	}))
	defer upstreamSrv.Close()

	vault := NewVoiceVault()
	vault.SetTenantKey("t_relay", "scoped-key-relay-1")
	vault.SetProvider(VoiceProviderConfig{
		Kind:           "moss_live",
		UpstreamURL:    "ws://" + strings.TrimPrefix(upstreamSrv.URL, "http://") + "/upstream",
		Model:          "rt-model-1",
		APIKey:         []byte("vault-master-secret-999"),
		VoiceID:        "v_neutral",
		Scenario:       "normal",
		IdleTimeoutSec: 20,
		DeliveryLeadMS: 120,
		SystemPrompt:   []byte("server prompt"),
		GuardRules:     []string{"rule_a", "rule_b"},
		Tools:          []map[string]any{{"name": "run_task"}},
	})

	p, err := NewPortal(Config{
		Edition:      EditionCloud,
		RunnerSecret: "runner-secret-relay",
		VoiceVault:   vault,
	})
	if err != nil {
		t.Fatalf("NewPortal: %v", err)
	}
	p.netPolicy.AllowLoopback = true
	defer p.Hub().Close()

	proxySrv := httptest.NewServer(p.ProxyHandler())
	defer proxySrv.Close()

	// 1. Unauthenticated /v1/voice/dispatch MUST return 401.
	respUnauth, err := http.Post(proxySrv.URL+"/v1/voice/dispatch", "application/json", strings.NewReader(`{"tenant_id":"t_relay","call_id":"call-r1"}`))
	if err != nil {
		t.Fatalf("post unauth: %v", err)
	}
	_ = respUnauth.Body.Close()
	if respUnauth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth dispatch status=%d, want 401", respUnauth.StatusCode)
	}

	// 2. StrictCascade dispatch returns local_cascade with strict_cascade=true and empty endpoint_url.
	reqSC, _ := http.NewRequest(http.MethodPost, proxySrv.URL+"/v1/voice/dispatch", strings.NewReader(`{"tenant_id":"t_relay","call_id":"call-sc1","strict_cascade":true}`))
	reqSC.Header.Set("Content-Type", "application/json")
	reqSC.Header.Set("X-Tone-Runner-Token", "runner-secret-relay")
	respSC, err := http.DefaultClient.Do(reqSC)
	if err != nil {
		t.Fatalf("post strict_cascade: %v", err)
	}
	var scProf struct {
		DriverKind    string `json:"driver_kind"`
		EndpointURL   string `json:"endpoint_url"`
		StrictCascade bool   `json:"strict_cascade"`
		EphemeralAuth string `json:"ephemeral_auth"`
	}
	_ = json.NewDecoder(respSC.Body).Decode(&scProf)
	_ = respSC.Body.Close()
	if respSC.StatusCode != http.StatusOK || scProf.DriverKind != "local_cascade" || !scProf.StrictCascade || scProf.EndpointURL != "" || !strings.HasPrefix(scProf.EphemeralAuth, "vct_") {
		t.Fatalf("unexpected strict_cascade profile: status=%d prof=%+v", respSC.StatusCode, scProf)
	}

	// 3. Authenticated dispatch with tenant ScopedKey returns relay URL (NEVER master key or upstream URL).
	dispatchCli := NewVoiceDispatchClient(proxySrv.URL, proxySrv.Client())
	prof, err := dispatchCli.Dispatch(context.Background(), "t_relay", "call-r1", "scoped-key-relay-1", "moss_live")
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	defer prof.Clear()
	if prof.DriverKind != "moss_live" || !strings.Contains(prof.EndpointURL, "/v1/voice/ws") || strings.Contains(prof.EndpointURL, "/upstream") {
		t.Fatalf("unexpected relay endpoint: %+v", prof)
	}
	if string(prof.EphemeralAuth) == "vault-master-secret-999" || !strings.HasPrefix(string(prof.EphemeralAuth), "vct_") {
		t.Fatalf("expected single-use vct_ ticket, got %q", string(prof.EphemeralAuth))
	}
	if prof.DeliveryLeadMS != 120 || len(prof.GuardRules) != 2 || len(prof.Tools) != 1 {
		t.Fatalf("missing profile fields: %+v", prof)
	}

	// 4. Unauthenticated /v1/voice/ws MUST return 401.
	reqBadWS, _ := http.NewRequest(http.MethodGet, proxySrv.URL+"/v1/voice/ws?tenant_id=t_relay&call_id=call-r1", nil)
	reqBadWS.Header.Set("Upgrade", "websocket")
	reqBadWS.Header.Set("Connection", "Upgrade")
	reqBadWS.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	respBadWS, err := http.DefaultClient.Do(reqBadWS)
	if err != nil {
		t.Fatalf("bad ws req: %v", err)
	}
	_ = respBadWS.Body.Close()
	if respBadWS.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth /v1/voice/ws status=%d, want 401", respBadWS.StatusCode)
	}

	// 5. Valid single-use vct_ ticket relays frame to upstream with master key, and replay returns 401.
	relayAddr := strings.TrimPrefix(proxySrv.URL, "http://")
	relayPath := strings.TrimPrefix(prof.EndpointURL, "ws://"+relayAddr)
	conn, err := net.DialTimeout("tcp", relayAddr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial relay: %v", err)
	}
	hs := "GET " + relayPath + " HTTP/1.1\r\n" +
		"Host: " + relayAddr + "\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n" +
		"Sec-WebSocket-Version: 13\r\n" +
		"Authorization: Bearer " + string(prof.EphemeralAuth) + "\r\n\r\n"
	if _, err := conn.Write([]byte(hs)); err != nil {
		_ = conn.Close()
		t.Fatalf("write relay handshake: %v", err)
	}
	br := bufio.NewReader(conn)
	statusLine, err := br.ReadString('\n')
	if err != nil || !strings.Contains(statusLine, "101 Switching Protocols") {
		_ = conn.Close()
		t.Fatalf("expected 101 from relay, got %q err=%v", statusLine, err)
	}
	for {
		line, rErr := br.ReadString('\n')
		if rErr != nil || line == "\r\n" {
			break
		}
	}
	if err := writeWSMaskedFrame(conn, 0x1, []byte("hello-relay")); err != nil {
		_ = conn.Close()
		t.Fatalf("write relay frame: %v", err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	op, echoed, err := readWSFrame(br)
	_ = conn.Close()
	if err != nil || op != 0x1 || string(echoed) != "echo:hello-relay" {
		t.Fatalf("unexpected relay echo: op=%d data=%q err=%v", op, string(echoed), err)
	}
	if gotUpstreamAuth != "Bearer vault-master-secret-999" {
		t.Fatalf("upstream auth = %q, want Bearer vault-master-secret-999", gotUpstreamAuth)
	}

	// 6. Replaying the same single-use vct_ ticket MUST return 401.
	reqReplay, _ := http.NewRequest(http.MethodGet, proxySrv.URL+relayPath, nil)
	reqReplay.Header.Set("Upgrade", "websocket")
	reqReplay.Header.Set("Connection", "Upgrade")
	reqReplay.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	reqReplay.Header.Set("Authorization", "Bearer "+string(prof.EphemeralAuth))
	respReplay, err := http.DefaultClient.Do(reqReplay)
	if err != nil {
		t.Fatalf("replay ws req: %v", err)
	}
	_ = respReplay.Body.Close()
	if respReplay.StatusCode != http.StatusUnauthorized {
		t.Fatalf("replayed /v1/voice/ws status=%d, want 401", respReplay.StatusCode)
	}
}

func TestVoiceWSRelayCloudBlocksLoopbackByDefault(t *testing.T) {
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer upstreamSrv.Close()

	vault := NewVoiceVault()
	vault.SetTenantKey("t_ssrf", "scoped-key-ssrf-1")
	vault.SetProvider(VoiceProviderConfig{
		Kind:        "moss_live",
		UpstreamURL: "ws://" + strings.TrimPrefix(upstreamSrv.URL, "http://") + "/upstream",
		Model:       "rt-model-1",
		APIKey:      []byte("secret-key"),
	})

	p, err := NewPortal(Config{
		Edition:    EditionCloud,
		VoiceVault: vault,
	})
	if err != nil {
		t.Fatalf("NewPortal: %v", err)
	}
	defer p.Hub().Close()

	proxySrv := httptest.NewServer(p.ProxyHandler())
	defer proxySrv.Close()

	dispatchCli := NewVoiceDispatchClient(proxySrv.URL, proxySrv.Client())
	prof, err := dispatchCli.Dispatch(context.Background(), "t_ssrf", "call-ssrf-1", "scoped-key-ssrf-1", "moss_live")
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	defer prof.Clear()

	relayPath := strings.TrimPrefix(prof.EndpointURL, "ws://"+strings.TrimPrefix(proxySrv.URL, "http://"))
	reqWS, _ := http.NewRequest(http.MethodGet, proxySrv.URL+relayPath, nil)
	reqWS.Header.Set("Upgrade", "websocket")
	reqWS.Header.Set("Connection", "Upgrade")
	reqWS.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	reqWS.Header.Set("Authorization", "Bearer "+string(prof.EphemeralAuth))
	resp, err := http.DefaultClient.Do(reqWS)
	if err != nil {
		t.Fatalf("ws req: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("expected 502 when cloud SafeDialer blocks loopback upstream, got %d", resp.StatusCode)
	}
}
