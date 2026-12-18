package api

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"tone/internal/store"
)

type spyMediaBridge struct {
	mu     sync.Mutex
	events []string
}

func (s *spyMediaBridge) BridgeCall(_ context.Context, _, callID, _ string) error {
	s.mu.Lock()
	s.events = append(s.events, "bridge:"+callID)
	s.mu.Unlock()
	return nil
}

func (s *spyMediaBridge) DisconnectAI(callID string) error {
	s.mu.Lock()
	s.events = append(s.events, "disconnect_ai:"+callID)
	s.mu.Unlock()
	return nil
}

func (s *spyMediaBridge) KickSIPUser(_ context.Context, _, _, _ string) error { return nil }

func (s *spyMediaBridge) IssueRTCCreds(_ context.Context, _, _, _ string, _ time.Duration) (RTCCreds, error) {
	return RTCCreds{}, nil
}

func TestVoicePoolSingleUseTicketsAndHTTP(t *testing.T) {
	now := time.Now().UTC()
	kv := NewMemKV(func() time.Time { return now })
	p, err := NewPortal(Config{
		Edition: EditionCloud,
		KV:      kv,
		Now:     func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewPortal: %v", err)
	}
	defer p.Hub().Close()

	priv, pubDER, _, _ := genDeviceKeypair(t)
	pubSum := sha256.Sum256(pubDER)
	jkt := base64.RawURLEncoding.EncodeToString(pubSum[:])
	_ = kv.Set(context.Background(), "tone:devpub:t_alpha:dev_1", base64.StdEncoding.EncodeToString(pubDER), time.Hour)
	_ = kv.Set(context.Background(), "tone:wss_grace:t_alpha:usr_1:dev_1", "ws_vt_1|192.168.10.20", 5*time.Second)

	toks, err := p.auth.IssueTokens(context.Background(), store.AuthCandidate{
		TenantID: "t_alpha",
		UserID:   "usr_1",
		Role:     "agent",
		AuthVer:  1,
	}, store.Device{ID: "dev_1", SessVer: 1, PubKey: pubDER}, jkt, "full")
	if err != nil {
		t.Fatalf("IssueTokens: %v", err)
	}

	// Issue via POST /api/v1/calls/:id/voice-ticket
	rr := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/calls/call-vt-1/voice-ticket", toks.AccessToken, priv, "ws_vt_1", nil, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("voice-ticket status=%d body=%s", rr.Code, rr.Body.String())
	}
	var resp struct {
		Ticket   string `json:"ticket"`
		TenantID string `json:"tenant_id"`
		CallID   string `json:"call_id"`
		TTLSec   int    `json:"ttl_sec"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if !strings.HasPrefix(resp.Ticket, "vct_") || resp.TenantID != "t_alpha" || resp.CallID != "call-vt-1" || resp.TTLSec != 60 {
		t.Fatalf("unexpected voice ticket response: %+v", resp)
	}

	// Consume succeeds once
	consumed, err := p.VoicePool().ConsumeCallTicket(context.Background(), "t_alpha", "call-vt-1", resp.Ticket)
	if err != nil || consumed.CallID != "call-vt-1" || consumed.TenantID != "t_alpha" {
		t.Fatalf("ConsumeCallTicket first use failed: res=%+v err=%v", consumed, err)
	}
	// Replay MUST fail closed
	if _, err := p.VoicePool().ConsumeCallTicket(context.Background(), "t_alpha", "call-vt-1", resp.Ticket); !errors.Is(err, ErrVoiceTicketInvalid) {
		t.Fatalf("expected ErrVoiceTicketInvalid on replay, got %v", err)
	}

	// Cross-tenant attempt MUST fail closed and burn the ticket
	ct2, err := p.VoicePool().IssueCallTicket(context.Background(), "t_alpha", "call-vt-2", "usr_1", 60*time.Second)
	if err != nil {
		t.Fatalf("IssueCallTicket 2: %v", err)
	}
	if _, err := p.VoicePool().ConsumeCallTicket(context.Background(), "t_beta", "call-vt-2", ct2.Ticket); !errors.Is(err, ErrVoiceTicketMismatch) {
		t.Fatalf("expected ErrVoiceTicketMismatch on cross-tenant, got %v", err)
	}
	if _, err := p.VoicePool().ConsumeCallTicket(context.Background(), "t_alpha", "call-vt-2", ct2.Ticket); !errors.Is(err, ErrVoiceTicketInvalid) {
		t.Fatalf("expected burned ticket after cross-tenant probe, got %v", err)
	}

	// Expiry MUST fail closed
	ct3, err := p.VoicePool().IssueCallTicket(context.Background(), "t_alpha", "call-vt-3", "usr_1", 10*time.Second)
	if err != nil {
		t.Fatalf("IssueCallTicket 3: %v", err)
	}
	now = now.Add(15 * time.Second)
	if _, err := p.VoicePool().ConsumeCallTicket(context.Background(), "t_alpha", "call-vt-3", ct3.Ticket); !errors.Is(err, ErrVoiceTicketInvalid) && !errors.Is(err, ErrVoiceTicketExpired) {
		t.Fatalf("expected expired/invalid ticket error, got %v", err)
	}
}

func TestVoicePoolRedisLuaSpilloverAndTicketReplay(t *testing.T) {
	rc := NewRedisClient("127.0.0.1:6379", "", 15)
	if err := rc.Ping(context.Background()); err != nil {
		t.Skipf("local redis unavailable: %v", err)
	}
	defer func() { _ = rc.Close() }()

	suffix := newConnID()
	tierA := "moss_" + suffix
	tierB := "doubao_" + suffix
	tiers := []ProviderTier{
		{Kind: tierA, Capacity: 3, Priority: 1},
		{Kind: tierB, Capacity: 10, Priority: 2},
		{Kind: "local_cascade", Capacity: 0, Priority: 3},
	}
	t.Cleanup(func() {
		ctx := context.Background()
		_ = rc.Del(ctx, "tone:vpool:"+tierA, "tone:vpool:"+tierB)
	})

	vp := NewVoicePool(rc, tiers...)
	ctx := context.Background()

	// Fill tierA cap=3
	var leases []SlotLease
	for i := 1; i <= 3; i++ {
		l, err := vp.AcquireSlot(ctx, "t_lua", "call_"+string(rune('0'+i)), 60*time.Second)
		if err != nil || l.Provider != tierA {
			t.Fatalf("slot %d expected %s, got %+v err=%v", i, tierA, l, err)
		}
		leases = append(leases, l)
	}

	// 4th concurrent call spills over to tierB
	l4, err := vp.AcquireSlot(ctx, "t_lua", "call_4", 60*time.Second)
	if err != nil || l4.Provider != tierB {
		t.Fatalf("slot 4 expected spillover %s, got %+v err=%v", tierB, l4, err)
	}

	// Release one slot from tierA -> 5th call acquires tierA
	if err := vp.ReleaseSlot(ctx, leases[0]); err != nil {
		t.Fatalf("ReleaseSlot: %v", err)
	}
	l5, err := vp.AcquireSlot(ctx, "t_lua", "call_5", 60*time.Second)
	if err != nil || l5.Provider != tierA {
		t.Fatalf("slot 5 expected reclaimed %s, got %+v err=%v", tierA, l5, err)
	}

	// Redis Lua atomic GET+DEL single-use ticket check
	ct, err := vp.IssueCallTicket(ctx, "t_lua", "call_5", "u_1", 30*time.Second)
	if err != nil {
		t.Fatalf("IssueCallTicket redis: %v", err)
	}
	if _, err := vp.ConsumeCallTicket(ctx, "t_lua", "call_5", ct.Ticket); err != nil {
		t.Fatalf("ConsumeCallTicket redis first: %v", err)
	}
	if _, err := vp.ConsumeCallTicket(ctx, "t_lua", "call_5", ct.Ticket); !errors.Is(err, ErrVoiceTicketInvalid) {
		t.Fatalf("ConsumeCallTicket redis replay expected ErrVoiceTicketInvalid, got %v", err)
	}
}

func TestVoiceDispatchProfileClearAndDisconnectAIBeforeBridge(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/voice/dispatch" || r.Header.Get("X-Tenant-ID") != "t_cloud" {
			http.Error(w, "bad dispatch request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"driver_kind":"moss_live",
			"endpoint_url":"wss://gateway.example.internal/ws",
			"model":"rt-v1",
			"ephemeral_auth":"secret-ephemeral-token-xyz",
			"system_prompt":"confidential system instructions",
			"voice_id":"v_1",
			"scenario":"normal",
			"idle_timeout_sec":15
		}`))
	}))
	defer srv.Close()

	client := NewVoiceDispatchClient(srv.URL, srv.Client())
	prof, err := client.Dispatch(context.Background(), "t_cloud", "call-disp-1", "tk-1", "moss_live")
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	authBacking := prof.EphemeralAuth
	promptBacking := prof.SystemPrompt
	if string(authBacking) != "secret-ephemeral-token-xyz" || string(promptBacking) != "confidential system instructions" {
		t.Fatalf("unexpected profile secrets: %q %q", string(authBacking), string(promptBacking))
	}

	// LiveProfile.Clear() must zeroize underlying memory bytes
	prof.Clear()
	for i, b := range authBacking {
		if b != 0 {
			t.Fatalf("EphemeralAuth byte %d not zeroed: %d", i, b)
		}
	}
	for i, b := range promptBacking {
		if b != 0 {
			t.Fatalf("SystemPrompt byte %d not zeroed: %d", i, b)
		}
	}

	// Verify handleCallClaim invokes DisconnectAI strictly BEFORE BridgeCall
	spy := &spyMediaBridge{}
	kv := NewMemKV(time.Now)
	p, err := NewPortal(Config{
		Edition: EditionCloud,
		KV:      kv,
		Media:   spy,
	})
	if err != nil {
		t.Fatalf("NewPortal: %v", err)
	}
	defer p.Hub().Close()

	priv, pubDER, _, _ := genDeviceKeypair(t)
	pubSum := sha256.Sum256(pubDER)
	jkt := base64.RawURLEncoding.EncodeToString(pubSum[:])
	_ = kv.Set(context.Background(), "tone:devpub:t_cloud:dev_c1", base64.StdEncoding.EncodeToString(pubDER), time.Hour)
	_ = kv.Set(context.Background(), "tone:wss_grace:t_cloud:usr_c1:dev_c1", "ws_claim_1|192.168.10.20", 5*time.Second)

	toks, err := p.auth.IssueTokens(context.Background(), store.AuthCandidate{
		TenantID: "t_cloud",
		UserID:   "usr_c1",
		Role:     "agent",
		AuthVer:  1,
	}, store.Device{ID: "dev_c1", SessVer: 1, PubKey: pubDER}, jkt, "full")
	if err != nil {
		t.Fatalf("IssueTokens: %v", err)
	}

	rr := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/calls/call-takeover-9/claim", toks.AccessToken, priv, "ws_claim_1", nil, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("claim status=%d body=%s", rr.Code, rr.Body.String())
	}
	spy.mu.Lock()
	events := append([]string(nil), spy.events...)
	spy.mu.Unlock()
	if len(events) != 2 || events[0] != "disconnect_ai:call-takeover-9" || events[1] != "bridge:call-takeover-9" {
		t.Fatalf("expected DisconnectAI before BridgeCall, got %v", events)
	}
}

func TestVoiceVaultEnvLoadAndClear(t *testing.T) {
	t.Setenv("TONE_VOICE_VAULT_JSON", `[{"kind":"moss_live","upstream_url":"wss://relay.internal/ws","api_key":"k-secret-1","system_prompt":"p-secret-1","delivery_lead_ms":100}]`)
	t.Setenv("TONE_TENANT_SCOPED_KEYS", "t1=tk1,t2=tk2")
	vv := LoadVoiceVaultFromEnv()
	if !vv.VerifyTenantKey("t1", "tk1") || vv.VerifyTenantKey("t1", "wrong") {
		t.Fatal("tenant scoped key check failed")
	}
	cfg, ok := vv.GetProvider("moss_live")
	if !ok || string(cfg.APIKey) != "k-secret-1" || cfg.DeliveryLeadMS != 100 {
		t.Fatalf("unexpected vault provider: ok=%v cfg=%+v", ok, cfg)
	}
	keyBacking := cfg.APIKey
	cfg.Clear()
	for i, b := range keyBacking {
		if b != 0 {
			t.Fatalf("provider copy APIKey byte %d not zeroed", i)
		}
	}
	vv.Clear()
	if _, ok := vv.GetProvider("moss_live"); ok {
		t.Fatal("expected cleared vault to have no providers")
	}
}
