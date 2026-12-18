package speech

import (
	"bufio"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"tone/internal/llm"
	"tone/internal/seal"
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

	// Switch to ops_managed and invalidate via tone_cred_epoch hook.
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

	// Onprem OpenLive without local_omni credentials forces local_cascade.
	sess, kind, err := router.OpenLive(context.Background(), "t1", "", LiveConfig{CallID: "call_1"}, nil)
	if err != nil {
		t.Fatalf("OpenLive onprem cascade: %v", err)
	}
	defer sess.Close()
	if kind != DriverLocalCascade {
		t.Fatalf("expected %q, got %q", DriverLocalCascade, kind)
	}
}

func startTestOmniWSServer() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key"))
		if key == "" {
			http.Error(w, "missing ws key", http.StatusBadRequest)
			return
		}
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "no hijack", http.StatusInternalServerError)
			return
		}
		conn, rw, err := hj.Hijack()
		if err != nil {
			return
		}
		defer conn.Close()

		sum := sha1.Sum([]byte(key + wsGUID))
		accept := base64.StdEncoding.EncodeToString(sum[:])
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + accept + "\r\n\r\n")
		_ = rw.Flush()

		ws := &wsClient{conn: conn, br: bufio.NewReader(rw)}
		for {
			_, payload, rErr := ws.readFrame()
			if rErr != nil {
				return
			}
			var req map[string]any
			if json.Unmarshal(payload, &req) == nil && req["type"] == "session.update" {
				ack, _ := json.Marshal(map[string]any{"type": "session.updated"})
				_ = writeTestWSFrame(conn, wsOpText, ack)
			}
		}
	}))
}

func TestTenantSpeechRouter_OnPremLocalOmniZeroASR(t *testing.T) {
	omniSrv := startTestOmniWSServer()
	defer omniSrv.Close()
	wsURL := "ws" + strings.TrimPrefix(omniSrv.URL, "http") + "/v1/realtime"

	res := &fakeSpeechResolver{
		entries: map[string][]SpeechCred{
			"t_native|realtime": {
				{
					ID:                  "prc_omni_1",
					TenantID:            "t_native",
					Category:            CategoryRealtime,
					Protocol:            llm.ProtocolLocalOmni,
					BaseURL:             wsURL,
					ModelName:           "qwen3-omni-30b",
					AuthScheme:          AuthSchemeNone,
					ManagedBy:           ManagedByTenant,
					Priority:            1,
					IsDefault:           true,
					ModelMode:           ModeTenantSelf,
					AllowGlobalFallback: false,
					ExtraCfg: map[string]any{
						"transport": "ws_realtime",
						"voice_out": "native_audio",
					},
				},
			},
			"t_hybrid|realtime": {
				{
					ID:                  "prc_omni_2",
					TenantID:            "t_hybrid",
					Category:            CategoryRealtime,
					Protocol:            llm.ProtocolLocalOmni,
					BaseURL:             wsURL,
					ModelName:           "qwen3-omni-30b",
					AuthScheme:          AuthSchemeNone,
					ManagedBy:           ManagedByTenant,
					Priority:            1,
					IsDefault:           true,
					ModelMode:           ModeTenantSelf,
					AllowGlobalFallback: false,
					ExtraCfg: map[string]any{
						"transport": "auto",
						"voice_out": "auto",
					},
				},
			},
			"t_hybrid|tts": {
				{
					ID:         "prc_tts_1",
					TenantID:   "t_hybrid",
					Category:   CategoryTTS,
					Protocol:   ProtocolLocalTTS,
					BaseURL:    "http://127.0.0.1:8002",
					AuthScheme: AuthSchemeNone,
					ManagedBy:  ManagedByTenant,
					Priority:   1,
					IsDefault:  true,
					ModelMode:  ModeTenantSelf,
				},
			},
		},
		fallback: map[string]bool{
			"t_native|realtime": false,
			"t_hybrid|realtime": false,
		},
	}

	// Zero ASR credentials and nil fallbackASR/fallbackTTS.
	router := NewTenantSpeechRouter("onprem", res, &fakeSpeechOpener{}, nil, nil, nil)

	ok, mode := router.HasLocalOmni(context.Background(), "t_native")
	if !ok || mode != "local_omni_native" {
		t.Fatalf("HasLocalOmni(t_native) = (%v, %q), want (true, local_omni_native)", ok, mode)
	}

	sess, kind, err := router.OpenLive(context.Background(), "t_native", "", LiveConfig{CallID: "call_omni_native"}, nil)
	if err != nil {
		t.Fatalf("OpenLive onprem local_omni native: %v", err)
	}
	if kind != DriverLocalOmni {
		_ = sess.Close()
		t.Fatalf("expected %q, got %q", DriverLocalOmni, kind)
	}
	_ = sess.Close()

	// Hybrid TTS mode with zero ASR credential.
	ok, mode = router.HasLocalOmni(context.Background(), "t_hybrid")
	if !ok || mode != "local_omni_hybrid" {
		t.Fatalf("HasLocalOmni(t_hybrid) = (%v, %q), want (true, local_omni_hybrid)", ok, mode)
	}

	sessHybrid, kindHybrid, err := router.OpenLive(context.Background(), "t_hybrid", "", LiveConfig{CallID: "call_omni_hybrid"}, nil)
	if err != nil {
		t.Fatalf("OpenLive onprem local_omni hybrid: %v", err)
	}
	if kindHybrid != DriverLocalOmni {
		_ = sessHybrid.Close()
		t.Fatalf("expected %q, got %q", DriverLocalOmni, kindHybrid)
	}
	_ = sessHybrid.Close()

	// StrictCascade must still force local_cascade even when local_omni is present.
	sessCascade, kindCascade, err := router.OpenLive(context.Background(), "t_native", "", LiveConfig{
		CallID:        "call_strict",
		StrictCascade: true,
	}, nil)
	if err != nil {
		t.Fatalf("OpenLive StrictCascade: %v", err)
	}
	defer sessCascade.Close()
	if kindCascade != DriverLocalCascade {
		t.Fatalf("expected %q for StrictCascade, got %q", DriverLocalCascade, kindCascade)
	}
}

func TestTenantSpeechRouter_OnPremBlocksPublicOmniAndCloudRealtime(t *testing.T) {
	res := &fakeSpeechResolver{
		entries: map[string][]SpeechCred{
			"t_pub|realtime": {
				{
					ID:                  "prc_omni_pub",
					TenantID:            "t_pub",
					Category:            CategoryRealtime,
					Protocol:            llm.ProtocolLocalOmni,
					BaseURL:             "https://8.8.8.8:8007/v1/realtime",
					AuthScheme:          AuthSchemeNone,
					ManagedBy:           ManagedByTenant,
					Priority:            1,
					IsDefault:           true,
					ModelMode:           ModeTenantSelf,
					AllowGlobalFallback: false,
				},
			},
			"t_port|realtime": {
				{
					ID:                  "prc_omni_port",
					TenantID:            "t_port",
					Category:            CategoryRealtime,
					Protocol:            llm.ProtocolLocalOmni,
					BaseURL:             "http://127.0.0.1:5432",
					AuthScheme:          AuthSchemeNone,
					ManagedBy:           ManagedByTenant,
					Priority:            1,
					IsDefault:           true,
					ModelMode:           ModeTenantSelf,
					AllowGlobalFallback: false,
				},
			},
			"t_cloud|realtime": {
				{
					ID:                  "prc_doubao",
					TenantID:            "t_cloud",
					Category:            CategoryRealtime,
					Protocol:            DriverDoubaoRT,
					BaseURL:             "wss://openspeech.bytedance.com/api/v3/realtime/dialogue",
					AuthScheme:          AuthSchemeNone,
					ManagedBy:           ManagedByTenant,
					Priority:            1,
					IsDefault:           true,
					ModelMode:           ModeTenantSelf,
					AllowGlobalFallback: false,
				},
			},
		},
	}

	router := NewTenantSpeechRouter("onprem", res, &fakeSpeechOpener{}, nil, nil, nil)

	if ok, mode := router.HasLocalOmni(context.Background(), "t_pub"); ok || mode != "" {
		t.Fatalf("expected public IP local_omni rejected by HasLocalOmni, got (%v, %q)", ok, mode)
	}
	if _, _, err := router.OpenLive(context.Background(), "t_pub", "", LiveConfig{CallID: "call_pub"}, nil); !errors.Is(err, seal.ErrSSRFBlocked) {
		t.Fatalf("expected ErrSSRFBlocked for https://8.8.8.8:8007, got %v", err)
	}

	if _, _, err := router.OpenLive(context.Background(), "t_port", "", LiveConfig{CallID: "call_port"}, nil); !errors.Is(err, seal.ErrPortBlocked) {
		t.Fatalf("expected ErrPortBlocked for port 5432, got %v", err)
	}

	if _, _, err := router.OpenLive(context.Background(), "t_cloud", "", LiveConfig{CallID: "call_cloud"}, nil); !errors.Is(err, ErrOnPremCloudBlocked) {
		t.Fatalf("expected ErrOnPremCloudBlocked for doubao_rt on onprem, got %v", err)
	}

	// Verify LiveRouter.Open directly skips cloud drivers on onprem and falls back to local_cascade when local_omni fails.
	live := NewLiveRouter("onprem")
	sess, kind, err := live.Open(context.Background(), []LiveConfig{
		{DriverKind: DriverDoubaoRT, EndpointURL: "wss://openspeech.bytedance.com/api/v3/realtime/dialogue"},
		{DriverKind: DriverLocalOmni, EndpointURL: "ws://127.0.0.1:1/v1/realtime"},
		{DriverKind: DriverLocalCascade, CallID: "call_fb"},
	}, nil)
	if err != nil {
		t.Fatalf("LiveRouter.Open onprem fallback: %v", err)
	}
	defer sess.Close()
	if kind != DriverLocalCascade {
		t.Fatalf("expected fallback to %q, got %q", DriverLocalCascade, kind)
	}
}

func TestTenantSpeechRouter_OnPremDeadLocalOmniFallsBackToCascade(t *testing.T) {
	res := &fakeSpeechResolver{
		entries: map[string][]SpeechCred{
			"t_fb|realtime": {
				{
					ID:                  "prc_omni_dead",
					TenantID:            "t_fb",
					Category:            CategoryRealtime,
					Protocol:            llm.ProtocolLocalOmni,
					BaseURL:             "ws://127.0.0.1:1/v1/realtime",
					AuthScheme:          AuthSchemeNone,
					ManagedBy:           ManagedByTenant,
					Priority:            1,
					IsDefault:           true,
					ModelMode:           ModeTenantSelf,
					AllowGlobalFallback: true,
					ExtraCfg:            map[string]any{"transport": "ws_realtime"},
				},
			},
		},
		fallback: map[string]bool{
			"t_fb|realtime": true,
			"t_fb|asr":      true,
			"t_fb|tts":      true,
		},
	}

	fbASR := NewAsrServeClient("http://127.0.0.1:8001", "")
	fbTTS := NewCosyVoiceClient("http://127.0.0.1:8002")
	router := NewTenantSpeechRouter("onprem", res, &fakeSpeechOpener{}, nil, fbASR, fbTTS)

	sess, kind, err := router.OpenLive(context.Background(), "t_fb", "", LiveConfig{CallID: "call_dead_omni"}, nil)
	if err != nil {
		t.Fatalf("expected fallback to local_cascade, got err=%v", err)
	}
	defer sess.Close()
	if kind != DriverLocalCascade {
		t.Fatalf("expected %q after dead local_omni fallback, got %q", DriverLocalCascade, kind)
	}
}
