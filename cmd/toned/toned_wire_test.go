package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"tone/internal/api"
	"tone/internal/llm"
	"tone/internal/mcp"
	"tone/internal/seal"
	"tone/internal/sip"
	"tone/internal/speech"
	"tone/internal/store"
	"tone/packs"
)

func TestDeterministicSubkeysAcrossRestarts(t *testing.T) {
	t.Setenv("TONE_SEAL_KEY", "")
	t.Setenv("TONE_SEAL_KEY_PREV", "")
	t.Setenv("TONE_SEAL_KEY_FILE", "")

	stateDir := t.TempDir()
	env := map[string]string{
		"EDITION":          "onprem",
		"TONE_STATE_DIR":    stateDir,
		"TONE_SIP_REG_ADDR": "off",
	}
	cfg1, err := LoadConfig(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("LoadConfig 1: %v", err)
	}
	wantKeyFile := filepath.Join(stateDir, "secrets", "seal_secret")
	if cfg1.SealKeyFile != wantKeyFile {
		t.Fatalf("expected SealKeyFile=%q, got %q", wantKeyFile, cfg1.SealKeyFile)
	}

	rt1, err := Assemble(context.Background(), cfg1, NewLogger(&bytes.Buffer{}, slog.LevelInfo), Dependencies{
		Store:        &memRuntimeStore{},
		SkipAutoSeed: true,
	})
	if err != nil {
		t.Fatalf("Assemble 1: %v", err)
	}
	if rt1.Vault == nil {
		t.Fatal("expected rt1.Vault to be initialized")
	}
	totp1, err := rt1.Vault.DeriveSubkey(seal.PurposeTOTPAES256, 32)
	if err != nil {
		t.Fatalf("derive totp 1: %v", err)
	}
	jwtSeed1, err := rt1.Vault.DeriveSubkey(seal.PurposeJWTEd25519, ed25519.SeedSize)
	if err != nil {
		t.Fatalf("derive jwt 1: %v", err)
	}
	licSeed1, err := rt1.Vault.DeriveSubkey(seal.PurposeLicEd25519, ed25519.SeedSize)
	if err != nil {
		t.Fatalf("derive lic 1: %v", err)
	}
	if err := rt1.Close(); err != nil {
		t.Fatalf("rt1.Close: %v", err)
	}

	info, err := os.Stat(wantKeyFile)
	if err != nil {
		t.Fatalf("expected seal_secret persisted at %s: %v", wantKeyFile, err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 && perm != 0o400 {
		t.Fatalf("expected 0600/0400 permissions on seal_secret, got %04o", perm)
	}

	// Simulate daemon restart against the same TONE_STATE_DIR.
	rt2, err := Assemble(context.Background(), cfg1, NewLogger(&bytes.Buffer{}, slog.LevelInfo), Dependencies{
		Store:        &memRuntimeStore{},
		SkipAutoSeed: true,
	})
	if err != nil {
		t.Fatalf("Assemble 2: %v", err)
	}
	defer func() {
		if cErr := rt2.Close(); cErr != nil {
			t.Errorf("rt2.Close: %v", cErr)
		}
	}()

	totp2, err := rt2.Vault.DeriveSubkey(seal.PurposeTOTPAES256, 32)
	if err != nil {
		t.Fatalf("derive totp 2: %v", err)
	}
	jwtSeed2, err := rt2.Vault.DeriveSubkey(seal.PurposeJWTEd25519, ed25519.SeedSize)
	if err != nil {
		t.Fatalf("derive jwt 2: %v", err)
	}
	licSeed2, err := rt2.Vault.DeriveSubkey(seal.PurposeLicEd25519, ed25519.SeedSize)
	if err != nil {
		t.Fatalf("derive lic 2: %v", err)
	}

	if !bytes.Equal(totp1, totp2) {
		t.Fatal("TOTP subkey changed across restart")
	}
	if !bytes.Equal(jwtSeed1, jwtSeed2) {
		t.Fatal("JWT signing seed changed across restart")
	}
	if !bytes.Equal(licSeed1, licSeed2) {
		t.Fatal("License signing seed changed across restart")
	}

	// Unwritable secret path must fail closed (never silently fall back to ephemeral key).
	blocker := filepath.Join(t.TempDir(), "file-not-dir")
	if wErr := os.WriteFile(blocker, []byte("x"), 0o600); wErr != nil {
		t.Fatalf("write blocker: %v", wErr)
	}
	badCfg := cfg1
	badCfg.SealKeyFile = filepath.Join(blocker, "secrets", "seal_secret")
	if _, aErr := Assemble(context.Background(), badCfg, NewLogger(&bytes.Buffer{}, slog.LevelInfo), Dependencies{
		Store:        &memRuntimeStore{},
		SkipAutoSeed: true,
	}); aErr == nil {
		t.Fatal("expected Assemble to fail when SealKeyFile cannot be persisted")
	}
}

type memRewrapStore struct {
	mu   sync.Mutex
	rows map[string][]byte
}

func (m *memRewrapStore) ListTenantsWithDEKWrap(_ context.Context) ([]store.TenantDEKRow, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]store.TenantDEKRow, 0, len(m.rows))
	for tid, wrap := range m.rows {
		cp := make([]byte, len(wrap))
		copy(cp, wrap)
		out = append(out, store.TenantDEKRow{TenantID: tid, DEKWrap: cp})
	}
	return out, nil
}

func (m *memRewrapStore) UpdateTenantDEKWrapCAS(_ context.Context, tenantID string, oldWrap, newWrap []byte) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.rows[tenantID]
	if !ok || !bytes.Equal(cur, oldWrap) {
		return false, nil
	}
	cp := make([]byte, len(newWrap))
	copy(cp, newWrap)
	m.rows[tenantID] = cp
	return true, nil
}

func TestCLIRewrapKeysRotation(t *testing.T) {
	oldIKM := make([]byte, 32)
	newIKM := make([]byte, 32)
	if _, err := rand.Read(oldIKM); err != nil {
		t.Fatalf("rand oldIKM: %v", err)
	}
	if _, err := rand.Read(newIKM); err != nil {
		t.Fatalf("rand newIKM: %v", err)
	}

	oldVault, err := seal.NewVault(oldIKM, nil)
	if err != nil {
		t.Fatalf("NewVault old: %v", err)
	}
	defer oldVault.Close()

	newOnlyVault, err := seal.NewVault(newIKM, nil)
	if err != nil {
		t.Fatalf("NewVault new: %v", err)
	}
	defer newOnlyVault.Close()

	rotVault, err := seal.NewVault(newIKM, oldIKM)
	if err != nil {
		t.Fatalf("NewVault rotated: %v", err)
	}
	defer rotVault.Close()

	makeDEK := func() []byte {
		b := make([]byte, 32)
		if _, rErr := rand.Read(b); rErr != nil {
			t.Fatalf("rand dek: %v", rErr)
		}
		return b
	}
	dekLocal := makeDEK()
	dekOps := makeDEK()
	dekFresh := makeDEK()

	wrapLocal, err := oldVault.WrapDEK("local", dekLocal)
	if err != nil {
		t.Fatalf("wrap local: %v", err)
	}
	wrapOps, err := oldVault.WrapDEK("ops", dekOps)
	if err != nil {
		t.Fatalf("wrap ops: %v", err)
	}
	wrapFresh, err := newOnlyVault.WrapDEK("tenant_fresh", dekFresh)
	if err != nil {
		t.Fatalf("wrap fresh: %v", err)
	}

	st := &memRewrapStore{
		rows: map[string][]byte{
			"local":        wrapLocal,
			"ops":          wrapOps,
			"tenant_fresh": wrapFresh,
		},
	}

	rep, err := rewrapTenantDEKs(context.Background(), rotVault, st)
	if err != nil {
		t.Fatalf("rewrapTenantDEKs: %v", err)
	}
	if rep.Scanned != 3 || rep.Rewrapped != 2 || rep.Unchanged != 1 {
		t.Fatalf("unexpected rewrap report: %+v", rep)
	}

	// Verify all tenants now unwrap under the new KEK alone (no prevKEK).
	for tid, wantDEK := range map[string][]byte{
		"local":        dekLocal,
		"ops":          dekOps,
		"tenant_fresh": dekFresh,
	} {
		gotDEK, uErr := newOnlyVault.UnwrapDEK(tid, st.rows[tid])
		if uErr != nil {
			t.Fatalf("unwrap %s with new KEK: %v", tid, uErr)
		}
		if !bytes.Equal(gotDEK[:], wantDEK) {
			t.Fatalf("unwrapped DEK mismatch for %s", tid)
		}
	}

	// Verify CLI flag validation and JSON output formatting.
	var out bytes.Buffer
	t.Setenv("DATABASE_URL", "")
	if cliErr := runCLI([]string{"rewrap-keys", "--json"}, &out); cliErr == nil {
		t.Fatal("expected rewrap-keys without --dsn to fail")
	}

	// Verify corrupt DEK causes non-zero error.
	st.rows["broken"] = []byte("invalid-dek")
	if _, err := rewrapTenantDEKs(context.Background(), rotVault, st); err == nil {
		t.Fatal("expected rewrapTenantDEKs to fail on corrupt dek_wrap")
	}

	// Verify JSON marshaling format matches {"scanned":N,"rewrapped":M,"unchanged":K}.
	rawJSON, err := json.Marshal(rep)
	if err != nil {
		t.Fatalf("marshal report: %v", err)
	}
	if string(rawJSON) != `{"scanned":3,"rewrapped":2,"unchanged":1}` {
		t.Fatalf("unexpected JSON report: %s", string(rawJSON))
	}
}

type countingCredResolver struct {
	llmCalls    atomic.Int32
	speechCalls atomic.Int32
}

func (c *countingCredResolver) ResolveProviderCreds(_ context.Context, tenantID, category, _ string) ([]llm.CredEntry, bool, error) {
	c.llmCalls.Add(1)
	return []llm.CredEntry{{
		ID:                  "cred_" + tenantID,
		TenantID:            tenantID,
		Category:            category,
		Protocol:            llm.ProtocolOpenAICompat,
		BaseURL:             "http://127.0.0.1:8000/v1",
		ModelName:           "qwen-test",
		AuthScheme:          llm.AuthSchemeNone,
		ManagedBy:           llm.ManagedByTenant,
		AllowGlobalFallback: true,
	}}, true, nil
}

func (c *countingCredResolver) ResolveSpeechCreds(_ context.Context, tenantID, category, _ string) ([]speech.SpeechCred, bool, error) {
	c.speechCalls.Add(1)
	return []speech.SpeechCred{{
		ID:                  "scred_" + tenantID,
		TenantID:            tenantID,
		Category:            category,
		Protocol:            speech.DriverLocalCascade,
		BaseURL:             "http://127.0.0.1:9001",
		AuthScheme:          speech.AuthSchemeNone,
		ManagedBy:           speech.ManagedByTenant,
		AllowGlobalFallback: true,
	}}, true, nil
}

func TestNotifyInvalidationAndTrunkHotReload(t *testing.T) {
	resolver := &countingCredResolver{}
	llmRouter := llm.NewTenantRouter(llm.TenantRouterConfig{
		Edition:  "onprem",
		Resolver: resolver,
	})
	defer func() {
		if err := llmRouter.Close(); err != nil {
			t.Errorf("llmRouter.Close: %v", err)
		}
	}()

	speechRouter := speech.NewTenantSpeechRouter("onprem", resolver, nil, nil, nil, nil)

	var trunkRev atomic.Int64
	trunkRev.Store(1)
	trunkTable := sip.NewTrunkTable(func(_ context.Context, tenantID string) ([]sip.TrunkSnapshot, error) {
		return []sip.TrunkSnapshot{{
			TenantID:  tenantID,
			TrunkID:   "trk_1",
			Mode:      "static",
			Host:      "10.0.0.5",
			Port:      5060,
			Transport: "udp",
			ConfigRev: trunkRev.Load(),
			Enabled:   true,
		}}, nil
	})

	rt := &Runtime{
		LLMRouter:    llmRouter,
		SpeechRouter: speechRouter,
		TrunkTable:   trunkTable,
	}

	ctx := context.Background()
	if _, _, err := llmRouter.ResolveChain(ctx, "tenant_a", llm.CategoryChat, ""); err != nil {
		t.Fatalf("llm ResolveChain a1: %v", err)
	}
	if _, _, err := llmRouter.ResolveChain(ctx, "tenant_a", llm.CategoryChat, ""); err != nil {
		t.Fatalf("llm ResolveChain a2 (cached): %v", err)
	}
	if resolver.llmCalls.Load() != 1 {
		t.Fatalf("expected 1 cached llm resolve call, got %d", resolver.llmCalls.Load())
	}

	if _, _, err := speechRouter.ResolveChain(ctx, "tenant_a", speech.CategoryTTS, ""); err != nil {
		t.Fatalf("speech ResolveChain a1: %v", err)
	}
	if _, _, err := speechRouter.ResolveChain(ctx, "tenant_a", speech.CategoryTTS, ""); err != nil {
		t.Fatalf("speech ResolveChain a2 (cached): %v", err)
	}
	if resolver.speechCalls.Load() != 1 {
		t.Fatalf("expected 1 cached speech resolve call, got %d", resolver.speechCalls.Load())
	}

	// Simulate PG LISTEN tone_cred_epoch notification for tenant_a.
	rt.HandleCredEpochNotify("tenant_a")

	if _, _, err := llmRouter.ResolveChain(ctx, "tenant_a", llm.CategoryChat, ""); err != nil {
		t.Fatalf("llm ResolveChain a3 (post-invalidate): %v", err)
	}
	if _, _, err := speechRouter.ResolveChain(ctx, "tenant_a", speech.CategoryTTS, ""); err != nil {
		t.Fatalf("speech ResolveChain a3 (post-invalidate): %v", err)
	}
	if resolver.llmCalls.Load() != 2 || resolver.speechCalls.Load() != 2 {
		t.Fatalf("expected cache eviction on tone_cred_epoch (llm=%d speech=%d)", resolver.llmCalls.Load(), resolver.speechCalls.Load())
	}

	// Simulate PG LISTEN tone_trunk_changed notification.
	if err := rt.HandleTrunkChangedNotify(ctx, "tenant_a"); err != nil {
		t.Fatalf("HandleTrunkChangedNotify v1: %v", err)
	}
	snap, ok := trunkTable.Resolve("tenant_a", "trk_1")
	if !ok || snap.ConfigRev != 1 {
		t.Fatalf("expected rev 1 trunk snapshot, got ok=%v rev=%d", ok, snap.ConfigRev)
	}
	trunkRev.Store(2)
	if err := rt.HandleTrunkChangedNotify(ctx, "tenant_a"); err != nil {
		t.Fatalf("HandleTrunkChangedNotify v2: %v", err)
	}
	snap, ok = trunkTable.Resolve("tenant_a", "trk_1")
	if !ok || snap.ConfigRev != 2 {
		t.Fatalf("expected rev 2 trunk snapshot after notify, got ok=%v rev=%d", ok, snap.ConfigRev)
	}
}

func TestSIPRegistrarUDPAndTCPListeners(t *testing.T) {
	keyHex := hex.EncodeToString(bytes.Repeat([]byte{0x42}, 32))
	t.Setenv("TONE_SEAL_KEY", keyHex)

	cfg, err := LoadConfig(func(k string) string {
		switch k {
		case "EDITION":
			return "onprem"
		case "TONE_SIP_REG_ADDR":
			return "127.0.0.1:0"
		default:
			return ""
		}
	})
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	rt, err := Assemble(context.Background(), cfg, NewLogger(&bytes.Buffer{}, slog.LevelInfo), Dependencies{
		Store:        &memRuntimeStore{},
		SkipAutoSeed: true,
	})
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	defer func() {
		if cErr := rt.Close(); cErr != nil {
			t.Errorf("rt.Close: %v", cErr)
		}
	}()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	udpAddr, tcpAddr, err := rt.StartSIPRegistrar(ctx)
	if err != nil {
		t.Fatalf("StartSIPRegistrar: %v", err)
	}
	if udpAddr == "" || tcpAddr == "" {
		t.Fatalf("expected bound UDP and TCP addresses, got udp=%q tcp=%q", udpAddr, tcpAddr)
	}

	rawReg := "REGISTER sip:tone.internal SIP/2.0\r\n" +
		"Via: SIP/2.0/UDP 127.0.0.1:5090;branch=z9hG4bK-test-1;rport\r\n" +
		"From: <sip:gw_demo_01@tone.internal>;tag=abc123\r\n" +
		"To: <sip:gw_demo_01@tone.internal>\r\n" +
		"Call-ID: reg-test-001\r\n" +
		"CSeq: 1 REGISTER\r\n" +
		"Contact: <sip:gw_demo_01@127.0.0.1:5090>\r\n" +
		"Content-Length: 0\r\n\r\n"

	// 1. UDP REGISTER -> 401 Digest challenge
	uConn, err := net.DialTimeout("udp", udpAddr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial udp %s: %v", udpAddr, err)
	}
	defer func() {
		_ = uConn.Close()
	}()
	_ = uConn.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := uConn.Write([]byte(rawReg)); err != nil {
		t.Fatalf("udp write: %v", err)
	}
	uBuf := make([]byte, 4096)
	un, err := uConn.Read(uBuf)
	if err != nil {
		t.Fatalf("udp read: %v", err)
	}
	if !strings.Contains(string(uBuf[:un]), "401 Unauthorized") || !strings.Contains(string(uBuf[:un]), "WWW-Authenticate: Digest") {
		t.Fatalf("unexpected UDP REGISTER reply:\n%s", string(uBuf[:un]))
	}

	// 2. TCP REGISTER -> 401 Digest challenge
	tConn, err := net.DialTimeout("tcp", tcpAddr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial tcp %s: %v", tcpAddr, err)
	}
	defer func() {
		_ = tConn.Close()
	}()
	_ = tConn.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := tConn.Write([]byte(rawReg)); err != nil {
		t.Fatalf("tcp write: %v", err)
	}
	tBuf := make([]byte, 4096)
	tn, err := tConn.Read(tBuf)
	if err != nil && !errors.Is(err, os.ErrDeadlineExceeded) && tn == 0 {
		t.Fatalf("tcp read: %v", err)
	}
	if !strings.Contains(string(tBuf[:tn]), "401 Unauthorized") || !strings.Contains(string(tBuf[:tn]), "WWW-Authenticate: Digest") {
		t.Fatalf("unexpected TCP REGISTER reply:\n%s", string(tBuf[:tn]))
	}
}

func TestToneVoiceHubUnconfiguredRejectsZeroFilesAndRows(t *testing.T) {
	for _, envKey := range []string{
		"TONE_VOXCPM_TTS_URL",
		"TONE_MING_TTS_URL",
		"TONE_QWEN3_TTS_URL",
		"TONE_MOSS_LOCAL_TTS_URL",
		"TONE_COSY_TTS_URL",
		"TONE_TTS_URL",
		"TONE_OPENAI_TTS_URL",
	} {
		t.Setenv(envKey, "")
	}

	audioDir := t.TempDir()
	ctx := context.Background()

	var pgStore *store.Store
	tid := "t_vhub_unconf"
	if dsn := strings.TrimSpace(os.Getenv("TONE_TEST_PG_DSN")); dsn != "" {
		adminPool, err := pgxpool.New(ctx, dsn)
		if err != nil {
			t.Fatalf("open admin pool: %v", err)
		}
		defer adminPool.Close()
		if err := store.Migrate(ctx, adminPool); err != nil {
			t.Fatalf("store.Migrate: %v", err)
		}
		const roleName = "tone_wire_test_app"
		const rolePass = "tone_wire_test_secret_2026"
		if err := store.EnsureAppRole(ctx, adminPool, roleName, rolePass); err != nil {
			t.Fatalf("EnsureAppRole: %v", err)
		}
		for _, tbl := range []string{"voices", "provider_creds"} {
			_, _ = adminPool.Exec(ctx, "DELETE FROM "+tbl+" WHERE tenant_id = $1", tid)
		}
		if _, err := adminPool.Exec(ctx, `
			INSERT INTO tenants (tenant_id, name, status)
			VALUES ($1, 'Unconf VoiceHub Org', 'active')
			ON CONFLICT (tenant_id) DO NOTHING
		`, tid); err != nil {
			t.Fatalf("ensure tenant: %v", err)
		}
		u, err := url.Parse(dsn)
		if err != nil {
			t.Fatalf("parse dsn: %v", err)
		}
		u.User = url.UserPassword(roleName, rolePass)
		st, err := store.Open(ctx, u.String())
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		defer st.Close()
		pgStore = st
	}

	hub := &toneVoiceHub{
		edition:  "onprem",
		pgStore:  pgStore,
		audioDir: audioDir,
		qimKey:   bytes.Repeat([]byte{0x11}, 32),
	}

	// PreviewVoice MUST reject unconfigured engine with voice_engine_not_configured.
	if _, err := hub.PreviewVoice(ctx, tid, mcp.PreviewVoiceInput{
		EngineKind: speech.EngineLocalVoxCPM,
		SpeakerRef: "voxcpm_warm_female",
		Text:       "未配置引擎试听测试",
	}); err == nil || !strings.Contains(err.Error(), api.ErrCodeVoiceEngineNotConfigured) {
		t.Fatalf("PreviewVoice unconfigured err = %v, want %s", err, api.ErrCodeVoiceEngineNotConfigured)
	}

	// ListVoices MUST report Ready=false for all unconfigured engines.
	listOut, err := hub.ListVoices(ctx, tid, mcp.ListVoicesInput{})
	if err != nil {
		t.Fatalf("ListVoices: %v", err)
	}
	for _, eng := range listOut.Engines {
		if eng.Ready {
			t.Fatalf("expected engine %s Ready=false when unconfigured", eng.EngineKind)
		}
	}

	if pgStore != nil {
		// CreateVoice (designed) MUST reject unconfigured engine with voice_engine_not_configured and write 0 DB rows.
		if _, err := hub.CreateVoice(ctx, tid, mcp.CreateVoiceInput{
			SourceKind:  "designed",
			EngineKind:  speech.EngineLocalVoxCPM,
			Name:        "未配置拒绝音色",
			VoicePrompt: "知性沉稳女声，标准普通话，吐字清晰",
			PreviewText: "您好，欢迎致电智能服务热线。",
		}); err == nil || !strings.Contains(err.Error(), api.ErrCodeVoiceEngineNotConfigured) {
			t.Fatalf("CreateVoice unconfigured err = %v, want %s", err, api.ErrCodeVoiceEngineNotConfigured)
		}

		rows, err := pgStore.ListVoices(ctx, tid)
		if err != nil {
			t.Fatalf("ListVoices DB check: %v", err)
		}
		if len(rows) != 0 {
			t.Fatalf("expected 0 public.voices rows on unconfigured engine, got %d", len(rows))
		}
	}

	// Walk audioDir and verify ZERO .wav files were written.
	wavCount := 0
	if walkErr := filepath.Walk(audioDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if !info.IsDir() && strings.HasSuffix(strings.ToLower(info.Name()), ".wav") {
			wavCount++
		}
		return nil
	}); walkErr != nil {
		t.Fatalf("walk audioDir: %v", walkErr)
	}
	if wavCount != 0 {
		t.Fatalf("expected 0 .wav files in audioDir on unconfigured engine, got %d", wavCount)
	}
}

func TestSyncVoiceStudioSkillAndBotStateCapabilities(t *testing.T) {
	dshHome := t.TempDir()
	botDir := filepath.Join(dshHome, "bot")
	if err := os.MkdirAll(botDir, 0o755); err != nil {
		t.Fatalf("mkdir bot dir: %v", err)
	}

	statePath := filepath.Join(botDir, "state.json")
	initialState := map[string]any{
		"version": 1,
		"bots": map[string]any{
			"bot_existing": map[string]any{"id": "bot_existing", "name": "Ops Assistant"},
		},
		"rooms": map[string]any{
			"room_existing": map[string]any{"id": "room_existing", "title": "General"},
		},
		"prefs": map[string]any{
			"defaultBotModel": "deepseek/deepseek-chat",
		},
		"capabilities": map[string]any{
			"items": map[string]any{
				"existing-cap": map[string]any{"name": "existing-cap", "kind": "skill"},
			},
		},
	}
	rawInit, err := json.MarshalIndent(initialState, "", "  ")
	if err != nil {
		t.Fatalf("marshal initial state: %v", err)
	}
	if err := os.WriteFile(statePath, rawInit, 0o600); err != nil {
		t.Fatalf("write initial state.json: %v", err)
	}

	// Pass empty packDir to verify embedded packs.VoiceStudioSkillMD works without CWD/packDir.
	const wantMCPURL = "http://127.0.0.1:8090/mcp"
	if err := syncVoiceStudioSkill("", dshHome, wantMCPURL); err != nil {
		t.Fatalf("syncVoiceStudioSkill #1: %v", err)
	}

	skillPath := filepath.Join(dshHome, "skills", "voice-studio", "SKILL.md")
	skillBytes, err := os.ReadFile(skillPath)
	if err != nil {
		t.Fatalf("read synced SKILL.md: %v", err)
	}
	if string(skillBytes) != packs.VoiceStudioSkillMD || strings.TrimSpace(string(skillBytes)) == "" {
		t.Fatalf("synced SKILL.md mismatch (len=%d, embedded len=%d)", len(skillBytes), len(packs.VoiceStudioSkillMD))
	}

	readState := func() map[string]any {
		raw, rErr := os.ReadFile(statePath)
		if rErr != nil {
			t.Fatalf("read state.json: %v", rErr)
		}
		var parsed map[string]any
		if jErr := json.Unmarshal(raw, &parsed); jErr != nil {
			t.Fatalf("unmarshal state.json: %v", jErr)
		}
		return parsed
	}

	st1 := readState()
	bots, _ := st1["bots"].(map[string]any)
	rooms, _ := st1["rooms"].(map[string]any)
	if _, ok := bots["bot_existing"]; !ok {
		t.Fatalf("syncVoiceStudioSkill clobbered existing bots: %+v", st1["bots"])
	}
	if _, ok := rooms["room_existing"]; !ok {
		t.Fatalf("syncVoiceStudioSkill clobbered existing rooms: %+v", st1["rooms"])
	}

	caps, _ := st1["capabilities"].(map[string]any)
	items, _ := caps["items"].(map[string]any)
	if _, ok := items["existing-cap"]; !ok {
		t.Fatalf("syncVoiceStudioSkill clobbered existing-cap: %+v", items)
	}
	vsCap, ok := items["voice-studio"].(map[string]any)
	if !ok || vsCap["kind"] != "skill" || strings.TrimSpace(vsCap["content"].(string)) == "" {
		t.Fatalf("unexpected voice-studio capability: %+v", items["voice-studio"])
	}
	mcpCap, ok := items["tone-mcp"].(map[string]any)
	if !ok || mcpCap["kind"] != "mcp" || mcpCap["transport"] != "streamable-http" || mcpCap["url"] != wantMCPURL || mcpCap["approved"] != true {
		t.Fatalf("unexpected tone-mcp capability: %+v", items["tone-mcp"])
	}

	// Idempotency check: customize tone-mcp URL, re-run syncVoiceStudioSkill, and verify it is NOT overwritten.
	mcpCap["url"] = "http://127.0.0.1:9999/mcp"
	modRaw, _ := json.MarshalIndent(st1, "", "  ")
	if err := os.WriteFile(statePath, modRaw, 0o600); err != nil {
		t.Fatalf("write modified state.json: %v", err)
	}
	if err := syncVoiceStudioSkill("", dshHome, wantMCPURL); err != nil {
		t.Fatalf("syncVoiceStudioSkill #2: %v", err)
	}
	st2 := readState()
	items2 := st2["capabilities"].(map[string]any)["items"].(map[string]any)
	if gotURL := items2["tone-mcp"].(map[string]any)["url"]; gotURL != "http://127.0.0.1:9999/mcp" {
		t.Fatalf("syncVoiceStudioSkill was not idempotent: tone-mcp url overwritten to %v", gotURL)
	}
}
