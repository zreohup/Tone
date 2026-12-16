package api

import (
	"context"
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
		Edition: EditionCloud,
		Sandbox: sbGate,
		KB:      kbCli,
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

	// 4. Dynamic /internal/sandbox/register and /internal/sandbox/revoke on :18080 (blocking /29 sandbox CIDR).
	reqRegBlocked := httptest.NewRequest(http.MethodPost, "/internal/sandbox/register", strings.NewReader(`{"token":"vst_org_x_1111","tenant_id":"org_x","expected_ip":"10.240.3.9"}`))
	reqRegBlocked.RemoteAddr = "10.240.3.9:40000"
	rrRegBlocked := httptest.NewRecorder()
	p.ProxyHandler().ServeHTTP(rrRegBlocked, reqRegBlocked)
	if rrRegBlocked.Code != http.StatusForbidden {
		t.Fatalf("sandbox CIDR self-register status=%d, want 403", rrRegBlocked.Code)
	}

	reqReg := httptest.NewRequest(http.MethodPost, "/internal/sandbox/register", strings.NewReader(`{"token":"vst_org_x_1111","tenant_id":"org_x","expected_ip":"10.240.3.9"}`))
	reqReg.RemoteAddr = "172.18.0.5:40000"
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

	reqRev := httptest.NewRequest(http.MethodPost, "/internal/sandbox/revoke", strings.NewReader(`{"token":"vst_org_x_1111","tenant_id":"org_x"}`))
	reqRev.RemoteAddr = "172.18.0.5:40002"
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
