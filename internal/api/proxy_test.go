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
	sbGate := NewDefaultSandboxGate(llmStub, nil)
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
}
