package speech

import (
	"context"
	"errors"
	"sync"
	"testing"
)

type fakeSpeechResolver struct {
	mu       sync.Mutex
	calls    int
	entries  map[string][]SpeechCred
	fallback map[string]bool
}

func (f *fakeSpeechResolver) ResolveSpeechCreds(_ context.Context, tenantID, category, _ string) ([]SpeechCred, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	key := tenantID + "|" + category
	return cloneSpeechCreds(f.entries[key]), f.fallback[key], nil
}

type fakeSpeechOpener struct {
	values map[string]string
}

func (f *fakeSpeechOpener) BorrowSecret(_ context.Context, tenantID, kind, managedBy, recordID string, _, _ []byte, fn func(plain []byte) error) error {
	raw, ok := f.values[tenantID+"|"+kind+"|"+managedBy+"|"+recordID]
	if !ok {
		return errors.New("missing speech secret")
	}
	buf := []byte(raw)
	defer clear(buf)
	return fn(buf)
}

func TestTenantSpeechRouter_WaterfallAndEpochInvalidation(t *testing.T) {
	res := &fakeSpeechResolver{
		entries: map[string][]SpeechCred{
			"t1|asr": {
				{
					ID:                  "prc_asr_t",
					TenantID:            "t1",
					Category:            CategoryASR,
					Protocol:            "local_asr",
					BaseURL:             "http://10.0.0.10:8001",
					AuthScheme:          AuthSchemeNone,
					ManagedBy:           ManagedByTenant,
					Priority:            1,
					IsDefault:           true,
					ModelMode:           ModeTenantSelf,
					AllowGlobalFallback: true,
				},
				{
					ID:                  "prc_asr_ops",
					TenantID:            "t1",
					Category:            CategoryASR,
					Protocol:            "local_asr",
					BaseURL:             "http://10.0.0.20:8001",
					AuthScheme:          AuthSchemeNone,
					ManagedBy:           ManagedByOps,
					Priority:            1,
					IsDefault:           true,
					ModelMode:           ModeTenantSelf,
					AllowGlobalFallback: true,
				},
			},
			"t1|tts": nil,
		},
		fallback: map[string]bool{"t1|asr": true, "t1|tts": true},
	}

	fbASR := NewAsrServeClient("http://127.0.0.1:8001", "")
	fbTTS := NewCosyVoiceClient("http://127.0.0.1:8002")
	router := NewTenantSpeechRouter("onprem", res, &fakeSpeechOpener{}, nil, fbASR, fbTTS)

	asr1, err := router.ResolveASR(context.Background(), "t1", "")
	if err != nil {
		t.Fatalf("ResolveASR tenant_self: %v", err)
	}
	if asr1.BaseURL != "http://10.0.0.10:8001" {
		t.Fatalf("expected tenant ASR url, got %q", asr1.BaseURL)
	}

	// Switch to ops_managed and invalidate via vox_cred_epoch hook.
	res.mu.Lock()
	for i := range res.entries["t1|asr"] {
		res.entries["t1|asr"][i].ModelMode = ModeOpsManaged
	}
	res.mu.Unlock()
	router.InvalidateTenant("t1")

	asr2, err := router.ResolveASR(context.Background(), "t1", "prc_asr_t")
	if err != nil {
		t.Fatalf("ResolveASR ops_managed: %v", err)
	}
	if asr2.BaseURL != "http://10.0.0.20:8001" {
		t.Fatalf("expected ops ASR url when locked, got %q", asr2.BaseURL)
	}

	// TTS has no tenant/ops creds -> falls back to global fallbackTTS.
	tts1, err := router.ResolveTTS(context.Background(), "t1", "")
	if err != nil {
		t.Fatalf("ResolveTTS fallback: %v", err)
	}
	if tts1.BaseURL != "http://127.0.0.1:8002" {
		t.Fatalf("expected fallback TTS url, got %q", tts1.BaseURL)
	}

	// Onprem OpenLive strictly forces local_cascade.
	sess, kind, err := router.OpenLive(context.Background(), "t1", "", LiveConfig{CallID: "call_1"}, nil)
	if err != nil {
		t.Fatalf("OpenLive onprem cascade: %v", err)
	}
	defer sess.Close()
	if kind != DriverLocalCascade {
		t.Fatalf("expected %q, got %q", DriverLocalCascade, kind)
	}
}
