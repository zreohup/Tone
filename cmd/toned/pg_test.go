package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/jackc/pgx/v5/pgxpool"

	"tone/internal/mcp"
	"tone/internal/seed"
	"tone/internal/store"
)

type roundTripHeaders struct {
	headers map[string]string
	base    http.RoundTripper
}

func (rt *roundTripHeaders) RoundTrip(req *http.Request) (*http.Response, error) {
	cloned := req.Clone(req.Context())
	for k, v := range rt.headers {
		cloned.Header.Set(k, v)
	}
	next := rt.base
	if next == nil {
		next = http.DefaultTransport
	}
	return next.RoundTrip(cloned)
}

func TestLivePostgresMCPAndPacksEndToEnd(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("TONE_TEST_PG_DSN"))
	if dsn == "" {
		t.Skip("TONE_TEST_PG_DSN is not set; skipping end-to-end Postgres + MCP + Packs test")
	}

	ctx := context.Background()
	adminPool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("open admin pool: %v", err)
	}
	t.Cleanup(func() { adminPool.Close() })

	if err := store.Migrate(ctx, adminPool); err != nil {
		t.Fatalf("store.Migrate: %v", err)
	}
	const roleName = "tone_e2e_app"
	const rolePass = "tone_e2e_secret_2026"
	if err := store.EnsureAppRole(ctx, adminPool, roleName, rolePass); err != nil {
		t.Fatalf("store.EnsureAppRole: %v", err)
	}

	appCfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	appCfg.ConnConfig.User = roleName
	appCfg.ConnConfig.Password = rolePass
	appPool, err := pgxpool.NewWithConfig(ctx, appCfg)
	if err != nil {
		t.Fatalf("open app pool: %v", err)
	}
	t.Cleanup(func() { appPool.Close() })

	pgStore, err := store.New(appPool)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}

	// Clean e2e tenant fixtures
	for _, tid := range []string{"e2e_alpha", "e2e_beta", "e2e_pack"} {
		tx, bErr := adminPool.Begin(ctx)
		if bErr != nil {
			t.Fatalf("begin cleanup: %v", bErr)
		}
		if _, sErr := tx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true)", tid); sErr != nil {
			t.Fatalf("set_config cleanup: %v", sErr)
		}
		for _, tbl := range []string{"outbox", "briefs", "records", "utterances", "calls", "schedules", "resources", "entries", "routes", "guards", "schemas", "voices", "speech_cfg", "trunks", "tenants"} {
			if _, dErr := tx.Exec(ctx, "DELETE FROM "+tbl+" WHERE tenant_id = $1", tid); dErr != nil {
				t.Fatalf("delete %s: %v", tbl, dErr)
			}
		}
		if cErr := tx.Commit(ctx); cErr != nil {
			t.Fatalf("commit cleanup: %v", cErr)
		}
	}

	adapter := newPGStore(pgStore, nil, "cloud")

	// 1. Dynamically discover and seed every pack under packs/* into real PostgreSQL under RLS
	loader, err := seed.NewLoader(adapter)
	if err != nil {
		t.Fatalf("seed.NewLoader: %v", err)
	}
	packsRoot := filepath.Join("..", "..", "packs")
	packEntries, rErr := os.ReadDir(packsRoot)
	if rErr != nil {
		t.Fatalf("ReadDir(%s): %v", packsRoot, rErr)
	}
	loadedPacks := 0
	for _, entry := range packEntries {
		if !entry.IsDir() {
			continue
		}
		packRel := filepath.Join(packsRoot, entry.Name())
		rep, lErr := loader.LoadDir(ctx, "e2e_pack", packRel)
		loadedPacks++
		if lErr != nil {
			t.Fatalf("LoadDir(%s): %v", packRel, lErr)
		}
		if rep.SchemasUpserted == 0 || rep.GuardsUpserted == 0 || rep.RoutesUpserted == 0 {
			t.Fatalf("expected non-zero seeded assets for %s, got %+v", packRel, rep)
		}
	}
	if loadedPacks < 2 {
		t.Fatalf("expected at least 2 industry packs loaded, got %d", loadedPacks)
	}

	// 2. Boot cloud MCP HTTP server backed by real NOBYPASSRLS PostgreSQL
	var logBuf bytes.Buffer
	rt, err := Assemble(ctx, Config{
		Edition:         "cloud",
		PlatformGateway: "https://platform.example.com/v1",
		TenantHeader:    "X-Tenant-ID",
		SealKeyFile:     filepath.Join(t.TempDir(), "seal_secret"),
	}, NewLogger(&logBuf, slog.LevelInfo), Dependencies{
		Store:        adapter,
		SkipAutoSeed: true,
	})
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	srv := httptest.NewServer(rt.MCPGateway.Handler())
	defer srv.Close()

	// Seed Tenant A and Tenant B entries & call utterances directly into PG
	for _, tid := range []string{"e2e_alpha", "e2e_beta"} {
		if _, err := pgStore.UpsertTenant(ctx, store.Tenant{TenantID: tid, Name: tid, Edition: "cloud"}); err != nil {
			t.Fatalf("UpsertTenant(%s): %v", tid, err)
		}
	}
	if _, err := pgStore.UpsertEntry(ctx, "e2e_alpha", store.Entry{
		ID: "ent_a1", Name: "Alpha Contact", Phone: "13811110001", Tags: "alpha_only",
	}); err != nil {
		t.Fatalf("UpsertEntry alpha: %v", err)
	}
	if _, err := pgStore.UpsertEntry(ctx, "e2e_beta", store.Entry{
		ID: "ent_b1", Name: "Beta Contact", Phone: "13822220002", Tags: "beta_only",
	}); err != nil {
		t.Fatalf("UpsertEntry beta: %v", err)
	}

	connectTenantMCP := func(tid string) *sdkmcp.ClientSession {
		cli := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "e2e-cli", Version: "1.0.0"}, nil)
		sess, cErr := cli.Connect(ctx, &sdkmcp.StreamableClientTransport{
			Endpoint: srv.URL + mcp.MountPath,
			HTTPClient: &http.Client{
				Transport: &roundTripHeaders{headers: map[string]string{"X-Tenant-ID": tid}},
			},
		}, nil)
		if cErr != nil {
			t.Fatalf("connect MCP (%s): %v", tid, cErr)
		}
		t.Cleanup(func() {
			if closeErr := sess.Close(); closeErr != nil {
				t.Logf("close MCP session (%s): %v", tid, closeErr)
			}
		})
		return sess
	}

	alphaSess := connectTenantMCP("e2e_alpha")
	betaSess := connectTenantMCP("e2e_beta")

	// Iron Test 1 over HTTP MCP + PG17 RLS: Tenant A cannot see Tenant B entries
	findRes, err := alphaSess.CallTool(ctx, &sdkmcp.CallToolParams{
		Name:      "find_entry",
		Arguments: map[string]any{"query": "Contact"},
	})
	if err != nil || findRes.IsError {
		t.Fatalf("find_entry alpha failed: res=%+v err=%v", findRes, err)
	}
	rawJSON, mErr := json.Marshal(findRes.StructuredContent)
	if mErr != nil {
		t.Fatalf("marshal structured content: %v", mErr)
	}
	if !strings.Contains(string(rawJSON), "Alpha Contact") || strings.Contains(string(rawJSON), "Beta Contact") {
		t.Fatalf("RLS breach over MCP find_entry! alpha saw: %s", string(rawJSON))
	}

	findBetaFromAlpha, err := alphaSess.CallTool(ctx, &sdkmcp.CallToolParams{
		Name:      "find_entry",
		Arguments: map[string]any{"query": "beta_only"},
	})
	if err != nil || findBetaFromAlpha.IsError {
		t.Fatalf("find_entry beta_only from alpha failed: %v", err)
	}
	rawEmpty, mErr := json.Marshal(findBetaFromAlpha.StructuredContent)
	if mErr != nil {
		t.Fatalf("marshal empty content: %v", mErr)
	}
	if strings.Contains(string(rawEmpty), "Beta Contact") {
		t.Fatalf("RLS breach! alpha saw beta_only entry: %s", string(rawEmpty))
	}

	// Verify beta sees only Beta Contact
	findBeta, err := betaSess.CallTool(ctx, &sdkmcp.CallToolParams{
		Name:      "find_entry",
		Arguments: map[string]any{"query": "Contact"},
	})
	if err != nil || findBeta.IsError {
		t.Fatalf("find_entry beta failed: %v", err)
	}
	rawBeta, mErr := json.Marshal(findBeta.StructuredContent)
	if mErr != nil {
		t.Fatalf("marshal beta content: %v", mErr)
	}
	if !strings.Contains(string(rawBeta), "Beta Contact") || strings.Contains(string(rawBeta), "Alpha Contact") {
		t.Fatalf("RLS breach! beta saw: %s", string(rawBeta))
	}

	// Iron Test 2 over HTTP MCP + PG17 Trigger: save_record right-channel (channel=1) evidence lock
	if _, err := alphaSess.CallTool(ctx, &sdkmcp.CallToolParams{
		Name: "put_schema",
		Arguments: map[string]any{
			"code":       "callback_confirm",
			"title":      "Callback Confirmation",
			"definition": map[string]any{"type": "object"},
		},
	}); err != nil {
		t.Fatalf("put_schema: %v", err)
	}
	if _, err := pgStore.CreateCall(ctx, "e2e_alpha", store.Call{
		ID: "call_e2e_1", Direction: "outbound", Caller: "1000", Callee: "13811110001", Status: "answered",
	}); err != nil {
		t.Fatalf("CreateCall: %v", err)
	}
	// seq=0 is AI left track (channel=0); seq=1 is Customer right track (channel=1)
	if _, err := pgStore.AppendUtterance(ctx, "e2e_alpha", store.Utterance{
		CallID: "call_e2e_1", Seq: 0, Channel: 0, StartMS: 0, EndMS: 1200, Text: "Do you confirm Tuesday?",
	}); err != nil {
		t.Fatalf("AppendUtterance seq=0: %v", err)
	}
	if _, err := pgStore.AppendUtterance(ctx, "e2e_alpha", store.Utterance{
		CallID: "call_e2e_1", Seq: 1, Channel: 1, StartMS: 1300, EndMS: 2400, Text: "Yes, confirmed for Tuesday.",
	}); err != nil {
		t.Fatalf("AppendUtterance seq=1: %v", err)
	}

	// 2a. Explicit channel=0 must error and reject
	badCh0, err := alphaSess.CallTool(ctx, &sdkmcp.CallToolParams{
		Name: "save_record",
		Arguments: map[string]any{
			"call_id":       "call_e2e_1",
			"schema_code":   "callback_confirm",
			"payload":       map[string]any{"confirmed": true},
			"channel":       0,
			"utterance_seq": 0,
			"start_ms":      0,
			"end_ms":        1200,
		},
	})
	if err == nil && (badCh0 == nil || !badCh0.IsError) {
		t.Fatal("expected save_record with channel=0 to be rejected")
	}

	// 2b. Spoofed channel=1 pointing to left-channel utterance_seq=0 must ALSO be rejected by DB check!
	spoofedSeq0, err := alphaSess.CallTool(ctx, &sdkmcp.CallToolParams{
		Name: "save_record",
		Arguments: map[string]any{
			"call_id":       "call_e2e_1",
			"schema_code":   "callback_confirm",
			"payload":       map[string]any{"confirmed": true},
			"channel":       1,
			"utterance_seq": 0,
			"start_ms":      0,
			"end_ms":        1200,
		},
	})
	if err == nil && (spoofedSeq0 == nil || !spoofedSeq0.IsError) {
		t.Fatal("expected save_record referencing channel=0 utterance_seq=0 to be rejected by PG evidence lock")
	}

	// 2c. Genuine right-channel (channel=1) utterance_seq=1 succeeds!
	goodSeq1, err := alphaSess.CallTool(ctx, &sdkmcp.CallToolParams{
		Name: "save_record",
		Arguments: map[string]any{
			"call_id":       "call_e2e_1",
			"schema_code":   "callback_confirm",
			"payload":       map[string]any{"confirmed": true},
			"channel":       1,
			"utterance_seq": 1,
			"start_ms":      1300,
			"end_ms":        2400,
			"quote":         "Yes, confirmed for Tuesday.",
		},
	})
	if err != nil || goodSeq1.IsError {
		t.Fatalf("expected genuine channel=1 utterance_seq=1 save_record to succeed, got res=%+v err=%v", goodSeq1, err)
	}

	// Iron Test 3 over HTTP MCP + PG17 FOR UPDATE: put_schedule source_rank lock & OPEN->CLOSED outbox enqueue
	if _, err := pgStore.UpsertResource(ctx, "e2e_alpha", store.Resource{
		ID: "res_room_1", Kind: "desk", Code: "res_room_1", Name: "Service Desk 1", Capacity: 10, Active: true,
	}); err != nil {
		t.Fatalf("UpsertResource: %v", err)
	}
	openSlot, err := alphaSess.CallTool(ctx, &sdkmcp.CallToolParams{
		Name: "put_schedule",
		Arguments: map[string]any{
			"resource_id": "res_room_1",
			"slot_date":   "2026-12-20",
			"slot_code":   "AM",
			"status":      "OPEN",
			"capacity":    10,
			"source_rank": 1,
		},
	})
	if err != nil || openSlot.IsError {
		t.Fatalf("put_schedule initial OPEN failed: res=%+v err=%v", openSlot, err)
	}

	closeSlot, err := alphaSess.CallTool(ctx, &sdkmcp.CallToolParams{
		Name: "put_schedule",
		Arguments: map[string]any{
			"resource_id": "res_room_1",
			"slot_date":   "2026-12-20",
			"slot_code":   "AM",
			"status":      "CLOSED",
			"capacity":    0,
			"source_rank": 3,
			"reason":      "emergency shutdown",
		},
	})
	if err != nil || closeSlot.IsError {
		t.Fatalf("put_schedule rank=3 CLOSED failed: res=%+v err=%v", closeSlot, err)
	}
	closeBytes, mErr := json.Marshal(closeSlot.StructuredContent)
	if mErr != nil {
		t.Fatalf("marshal closeSlot: %v", mErr)
	}
	if !strings.Contains(string(closeBytes), `"outbox_enqueued":true`) {
		t.Fatalf("expected OPEN->CLOSED transition to enqueue outbox automatically, got: %s", string(closeBytes))
	}

	// Rank=2 external sync must NOT overwrite rank=3 emergency lock
	rank2Attempt, err := alphaSess.CallTool(ctx, &sdkmcp.CallToolParams{
		Name: "put_schedule",
		Arguments: map[string]any{
			"resource_id": "res_room_1",
			"slot_date":   "2026-12-20",
			"slot_code":   "AM",
			"status":      "OPEN",
			"capacity":    10,
			"source_rank": 2,
		},
	})
	if err == nil && (rank2Attempt == nil || !rank2Attempt.IsError) {
		t.Fatal("expected rank=2 sync to be blocked by existing rank=3 lock")
	}
}
