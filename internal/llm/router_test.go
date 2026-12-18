package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tone/internal/tenant"
)

type fakeCredResolver struct {
	mu       sync.Mutex
	calls    int
	entries  map[string][]CredEntry
	fallback map[string]bool
}

func (f *fakeCredResolver) ResolveProviderCreds(_ context.Context, tenantID, category, _ string) ([]CredEntry, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	key := tenantID + "|" + category
	return cloneCredEntries(f.entries[key]), f.fallback[key], nil
}

type fakeSecretOpener struct {
	mu     sync.Mutex
	values map[string]string
	calls  int
}

func (f *fakeSecretOpener) BorrowSecret(_ context.Context, tenantID, kind, managedBy, recordID string, _, _ []byte, fn func(plain []byte) error) error {
	f.mu.Lock()
	f.calls++
	raw, ok := f.values[tenantID+"|"+kind+"|"+managedBy+"|"+recordID]
	f.mu.Unlock()
	if !ok {
		return errors.New("secret not found")
	}
	buf := []byte(raw)
	defer clear(buf)
	return fn(buf)
}

type fakeFallbackSource struct {
	reply string
	calls atomic.Int32
}

func (f *fakeFallbackSource) Stream(_ context.Context, _ TurnReq, onDelta func(chunk string) error) (TurnResult, error) {
	f.calls.Add(1)
	if onDelta != nil {
		if err := onDelta(f.reply); err != nil {
			return TurnResult{}, err
		}
	}
	return TurnResult{
		Text: f.reply,
		Route: RouteMeta{
			Provider: "global-fallback",
			Model:    "fallback-model",
		},
	}, nil
}

func (f *fakeFallbackSource) Routes(_ context.Context) ([]RouteMeta, error) {
	return []RouteMeta{{Provider: "global-fallback", Model: "fallback-model"}}, nil
}

func (f *fakeFallbackSource) Close() error { return nil }

func startTestSSEServer(t *testing.T, reply string, delay time.Duration, inspect func(req *http.Request, body map[string]any)) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		if inspect != nil {
			inspect(r, body)
		}
		if delay > 0 {
			timer := time.NewTimer(delay)
			defer timer.Stop()
			select {
			case <-timer.C:
			case <-r.Context().Done():
				return
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		chunk := map[string]any{
			"choices": []map[string]any{
				{"delta": map[string]any{"content": reply}},
			},
		}
		raw, _ := json.Marshal(chunk)
		_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", raw)
		if flusher != nil {
			flusher.Flush()
		}
	}))
}

func TestTenantRouter_FourTierWaterfallAndOpsManagedLock(t *testing.T) {
	var tenantAuthGot atomic.Value
	var opsAuthGot atomic.Value
	var sawZeroThinking atomic.Bool

	tenantSrv := startTestSSEServer(t, "tenant-reply DeepSeek", 0, func(r *http.Request, body map[string]any) {
		tenantAuthGot.Store(r.Header.Get("Authorization"))
		if body["reasoning_effort"] == "none" {
			if kw, ok := body["chat_template_kwargs"].(map[string]any); ok && kw["enable_thinking"] == false {
				sawZeroThinking.Store(true)
			}
		}
	})
	defer tenantSrv.Close()

	opsSrv := startTestSSEServer(t, "ops-reply Qwen", 0, func(r *http.Request, _ map[string]any) {
		opsAuthGot.Store(r.Header.Get("Authorization"))
	})
	defer opsSrv.Close()

	resolver := &fakeCredResolver{
		entries: map[string][]CredEntry{
			"t1|chat": {
				{
					ID:                  "prc_tenant",
					TenantID:            "t1",
					Category:            CategoryChat,
					Protocol:            ProtocolOpenAICompat,
					Name:                "tenant-llm",
					BaseURL:             tenantSrv.URL,
					ModelName:           "m-tenant",
					AuthScheme:          AuthSchemeBearer,
					SecretEnc:           []byte("enc-tenant"),
					ManagedBy:           ManagedByTenant,
					Priority:            1,
					IsDefault:           true,
					ModelMode:           ModeTenantSelf,
					AllowGlobalFallback: true,
				},
				{
					ID:                  "prc_ops",
					TenantID:            "t1",
					Category:            CategoryChat,
					Protocol:            ProtocolOpenAICompat,
					Name:                "ops-llm",
					BaseURL:             opsSrv.URL,
					ModelName:           "m-ops",
					AuthScheme:          AuthSchemeBearer,
					SecretEnc:           []byte("enc-ops"),
					ManagedBy:           ManagedByOps,
					Priority:            1,
					IsDefault:           true,
					ModelMode:           ModeTenantSelf,
					AllowGlobalFallback: true,
				},
			},
		},
		fallback: map[string]bool{"t1|chat": true},
	}
	opener := &fakeSecretOpener{
		values: map[string]string{
			"t1|cred:chat|tenant|prc_tenant": "sk-tenant-secret",
			"t1|cred:chat|ops|prc_ops":       "sk-ops-secret",
		},
	}
	fb := &fakeFallbackSource{reply: "fallback-reply"}
	router := NewTenantRouter(TenantRouterConfig{
		Edition:  "cloud",
		Resolver: resolver,
		Opener:   opener,
		Fallback: fb,
	})
	defer router.Close()

	ctx := tenant.WithID(context.Background(), "t1")
	res, err := router.Stream(ctx, TurnReq{Messages: []Message{{Role: "user", Content: "hello"}}}, nil)
	if err != nil {
		t.Fatalf("tenant_self stream failed: %v", err)
	}
	if strings.Contains(res.Text, "DeepSeek") {
		t.Fatalf("brand token not scrubbed: %q", res.Text)
	}
	if !strings.Contains(res.Text, "tenant-reply") {
		t.Fatalf("expected tenant route, got %q", res.Text)
	}
	if got, _ := tenantAuthGot.Load().(string); got != "Bearer sk-tenant-secret" {
		t.Fatalf("unexpected tenant auth header: %q", got)
	}
	if !sawZeroThinking.Load() {
		t.Fatalf("expected reasoning_effort=none and enable_thinking=false in request")
	}

	// Switch tenant to ops_managed and trigger tone_cred_epoch hot invalidation.
	resolver.mu.Lock()
	for i := range resolver.entries["t1|chat"] {
		resolver.entries["t1|chat"][i].ModelMode = ModeOpsManaged
	}
	resolver.mu.Unlock()
	router.InvalidateTenant("t1")

	// Even when route explicitly references prc_tenant, ops_managed gate must skip it and use prc_ops.
	ctxExplicit := WithCredID(ctx, "prc_tenant")
	res2, err := router.Stream(ctxExplicit, TurnReq{Messages: []Message{{Role: "user", Content: "hello"}}}, nil)
	if err != nil {
		t.Fatalf("ops_managed stream failed: %v", err)
	}
	if !strings.Contains(res2.Text, "ops-reply") || strings.Contains(res2.Text, "Qwen") {
		t.Fatalf("expected scrubbed ops reply, got %q", res2.Text)
	}
	if got, _ := opsAuthGot.Load().(string); got != "Bearer sk-ops-secret" {
		t.Fatalf("unexpected ops auth header: %q", got)
	}
}

func TestTenantRouter_FirstTokenFailoverAndNoFallbackGate(t *testing.T) {
	slowPrimary := startTestSSEServer(t, "too-slow", 300*time.Millisecond, nil)
	defer slowPrimary.Close()
	fastBackup := startTestSSEServer(t, "fast-backup", 0, nil)
	defer fastBackup.Close()

	resolver := &fakeCredResolver{
		entries: map[string][]CredEntry{
			"t2|chat": {
				{
					ID:                  "prc_1",
					TenantID:            "t2",
					Category:            CategoryChat,
					Protocol:            ProtocolStrataLocal,
					Name:                "primary",
					BaseURL:             slowPrimary.URL,
					ModelName:           "m1",
					AuthScheme:          AuthSchemeNone,
					ManagedBy:           ManagedByTenant,
					Priority:            1,
					IsDefault:           true,
					ModelMode:           ModeTenantSelf,
					AllowGlobalFallback: false,
				},
				{
					ID:                  "prc_2",
					TenantID:            "t2",
					Category:            CategoryChat,
					Protocol:            ProtocolStrataLocal,
					Name:                "backup",
					BaseURL:             fastBackup.URL,
					ModelName:           "m2",
					AuthScheme:          AuthSchemeNone,
					ManagedBy:           ManagedByOps,
					Priority:            2,
					ModelMode:           ModeTenantSelf,
					AllowGlobalFallback: false,
				},
			},
			"t3|chat": nil,
		},
		fallback: map[string]bool{"t2|chat": false, "t3|chat": false},
	}

	fb := &fakeFallbackSource{reply: "global-should-not-run"}
	router := NewTenantRouter(TenantRouterConfig{
		Edition:       "onprem",
		Resolver:      resolver,
		Fallback:      fb,
		FirstTokenSLA: 80 * time.Millisecond,
	})
	defer router.Close()

	res, err := router.Stream(tenant.WithID(context.Background(), "t2"), TurnReq{
		Messages: []Message{{Role: "user", Content: "ping"}},
	}, nil)
	if err != nil {
		t.Fatalf("failover stream failed: %v", err)
	}
	if !res.UsedBackup || res.Text != "fast-backup" {
		t.Fatalf("expected backup failover result, got usedBackup=%v text=%q", res.UsedBackup, res.Text)
	}

	// Tenant t3 has no creds and allow_global_fallback=false -> must reject without hitting global fallback.
	_, err = router.Stream(tenant.WithID(context.Background(), "t3"), TurnReq{
		Messages: []Message{{Role: "user", Content: "ping"}},
	}, nil)
	if !errors.Is(err, ErrNoCredsConfigured) {
		t.Fatalf("expected ErrNoCredsConfigured, got %v", err)
	}
	if fb.calls.Load() != 0 {
		t.Fatalf("global fallback must not be called when disabled")
	}
}
