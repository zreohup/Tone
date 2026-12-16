package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestProbeChat_TTFTCompatRetryAndSecretClear(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		if _, hasExt := body["chat_template_kwargs"]; hasExt && n == 1 {
			http.Error(w, "unknown field chat_template_kwargs", http.StatusUnprocessableEntity)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()

	secret := []byte("sk-probe-secret-123456")
	res := ProbeChat(context.Background(), srv.Client(), ProbeReq{
		Protocol:   ProtocolOpenAICompat,
		BaseURL:    srv.URL,
		ModelName:  "strict-model",
		AuthScheme: AuthSchemeBearer,
		Secret:     secret,
	})
	if !res.OK {
		t.Fatalf("expected probe OK after strict retry, got %+v", res)
	}
	if res.CompatMode != CompatModeStrictOpenAI {
		t.Fatalf("expected CompatMode=%q, got %q", CompatModeStrictOpenAI, res.CompatMode)
	}
	if attempts.Load() != 2 {
		t.Fatalf("expected 2 attempts (initial + strict retry), got %d", attempts.Load())
	}
	for i, b := range secret {
		if b != 0 {
			t.Fatalf("secret byte %d was not cleared after ProbeChat", i)
		}
	}
}

func TestProbeStoredChat_BorrowsSecret(t *testing.T) {
	var gotAuth atomic.Value
	srv := startTestSSEServer(t, "pong", 0, func(r *http.Request, _ map[string]any) {
		gotAuth.Store(r.Header.Get("Authorization"))
	})
	defer srv.Close()

	opener := &fakeSecretOpener{
		values: map[string]string{
			"t1|cred:chat|tenant|prc_9": "sk-stored-999",
		},
	}
	res := ProbeStoredChat(context.Background(), srv.Client(), opener, CredEntry{
		ID:         "prc_9",
		TenantID:   "t1",
		Category:   CategoryChat,
		Protocol:   ProtocolOpenAICompat,
		BaseURL:    srv.URL,
		ModelName:  "m-fast",
		AuthScheme: AuthSchemeBearer,
		SecretEnc:  []byte("cipher"),
		ManagedBy:  ManagedByTenant,
	})
	if !res.OK {
		t.Fatalf("expected stored chat probe OK, got %+v", res)
	}
	if got, _ := gotAuth.Load().(string); got != "Bearer sk-stored-999" {
		t.Fatalf("unexpected auth header: %q", got)
	}
}
