package store

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	testAppRole = "vox_rls_app"
	testAppPass = "vox_rls_secret_2026"
)

func setupRLSStore(t *testing.T) (*Store, *pgxpool.Pool) {
	dsn := strings.TrimSpace(os.Getenv("VOX_TEST_PG_DSN"))
	if dsn == "" {
		t.Skip("VOX_TEST_PG_DSN is not set; skipping PostgreSQL 17 RLS integration tests")
	}

	ctx := context.Background()
	adminPool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("open admin pool: %v", err)
	}
	t.Cleanup(func() {
		adminPool.Close()
	})

	if err := Migrate(ctx, adminPool); err != nil {
		t.Fatalf("migrate schema: %v", err)
	}
	if err := EnsureAppRole(ctx, adminPool, testAppRole, testAppPass); err != nil {
		t.Fatalf("ensure app role: %v", err)
	}

	// Clean previous test tenant fixtures deterministically under admin connection.
	cleanupTenants := []string{"org_alpha", "org_beta"}
	for _, tid := range cleanupTenants {
		cleanTx, bErr := adminPool.Begin(ctx)
		if bErr != nil {
			t.Fatalf("begin cleanup tx: %v", bErr)
		}
		if _, sErr := cleanTx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true)", tid); sErr != nil {
			t.Fatalf("set cleanup tenant: %v", abortTx(ctx, cleanTx, sErr))
		}
		tables := []string{
			"outbox", "briefs", "records", "utterances", "calls",
			"schedules", "resources", "entries", "routes",
			"guards", "schemas", "voices", "speech_cfg", "trunks", "tenants",
		}
		for _, tbl := range tables {
			if _, dErr := cleanTx.Exec(ctx, "DELETE FROM "+tbl+" WHERE tenant_id = $1", tid); dErr != nil {
				t.Fatalf("cleanup %s for %s: %v", tbl, tid, abortTx(ctx, cleanTx, dErr))
			}
		}
		if cErr := cleanTx.Commit(ctx); cErr != nil {
			t.Fatalf("commit cleanup tx: %v", cErr)
		}
	}

	appCfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse dsn for app role: %v", err)
	}
	appCfg.ConnConfig.User = testAppRole
	appCfg.ConnConfig.Password = testAppPass

	appPool, err := pgxpool.NewWithConfig(ctx, appCfg)
	if err != nil {
		t.Fatalf("open app pool as %s: %v", testAppRole, err)
	}
	t.Cleanup(func() {
		appPool.Close()
	})

	var (
		activeUser string
		isSuper    bool
		bypassRLS  bool
	)
	if err := appPool.QueryRow(ctx, `
		SELECT rolname, rolsuper, rolbypassrls
		FROM pg_catalog.pg_roles
		WHERE rolname = current_user
	`).Scan(&activeUser, &isSuper, &bypassRLS); err != nil {
		t.Fatalf("inspect app role flags: %v", err)
	}
	if activeUser != testAppRole || isSuper || bypassRLS {
		t.Fatalf("expected non-superuser NOBYPASSRLS role %s, got user=%s super=%v bypass=%v",
			testAppRole, activeUser, isSuper, bypassRLS)
	}

	st, err := New(appPool)
	if err != nil {
		t.Fatalf("init store: %v", err)
	}
	return st, appPool
}

// Test 1: Physical multi-tenant RLS isolation under NOBYPASSRLS connection pool.
func TestMultiTenantRLSIsolation(t *testing.T) {
	st, appPool := setupRLSStore(t)
	ctx := context.Background()

	// Verify pre-seeded 'local' tenant is visible only inside 'local' context.
	var localCount int
	if err := st.WithTx(ctx, "local", func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, "SELECT COUNT(*) FROM tenants").Scan(&localCount)
	}); err != nil {
		t.Fatalf("query local tenant: %v", err)
	}
	if localCount != 1 {
		t.Fatalf("expected 1 tenant row in local scope, got %d", localCount)
	}

	if _, err := st.UpsertTenant(ctx, Tenant{
		TenantID: "org_alpha",
		Name:     "Organization Alpha",
		Edition:  "cloud",
		Tier:     "enterprise",
		Status:   "active",
	}); err != nil {
		t.Fatalf("upsert org_alpha: %v", err)
	}
	if _, err := st.UpsertTenant(ctx, Tenant{
		TenantID: "org_beta",
		Name:     "Organization Beta",
		Edition:  "cloud",
		Tier:     "standard",
		Status:   "active",
	}); err != nil {
		t.Fatalf("upsert org_beta: %v", err)
	}

	if _, err := st.UpsertEntry(ctx, "org_alpha", Entry{
		ID:     "ent_alpha_01",
		ExtID:  "member_01",
		Name:   "Alpha Member",
		Phone:  "13800001111",
		Region: "east",
		Tags:   "vip,priority",
	}); err != nil {
		t.Fatalf("upsert org_alpha entry: %v", err)
	}
	if _, err := st.UpsertEntry(ctx, "org_beta", Entry{
		ID:     "ent_beta_01",
		ExtID:  "member_02",
		Name:   "Beta Member",
		Phone:  "13800002222",
		Region: "west",
		Tags:   "vip,regular",
	}); err != nil {
		t.Fatalf("upsert org_beta entry: %v", err)
	}

	// Cross-tenant read check via FindEntries (pg_trgm + ILIKE).
	alphaEntries, err := st.FindEntries(ctx, "org_alpha", EntryQuery{Query: "Member"})
	if err != nil {
		t.Fatalf("find org_alpha entries: %v", err)
	}
	if len(alphaEntries) != 1 || alphaEntries[0].ID != "ent_alpha_01" {
		t.Fatalf("org_alpha isolation breach: got %+v", alphaEntries)
	}

	betaEntries, err := st.FindEntries(ctx, "org_beta", EntryQuery{Query: "Member"})
	if err != nil {
		t.Fatalf("find org_beta entries: %v", err)
	}
	if len(betaEntries) != 1 || betaEntries[0].ID != "ent_beta_01" {
		t.Fatalf("org_beta isolation breach: got %+v", betaEntries)
	}

	// Unscoped raw connection query without app.tenant_id must see 0 rows across RLS tables.
	var unscopedEntries int
	if err := appPool.QueryRow(ctx, "SELECT COUNT(*) FROM entries").Scan(&unscopedEntries); err != nil {
		t.Fatalf("unscoped count entries: %v", err)
	}
	if unscopedEntries != 0 {
		t.Fatalf("expected 0 visible entries without app.tenant_id, got %d", unscopedEntries)
	}

	// Forged cross-tenant INSERT inside org_alpha tx targeting org_beta must be blocked by RLS WITH CHECK.
	forgeErr := st.WithTx(ctx, "org_alpha", func(tx pgx.Tx) error {
		_, execErr := tx.Exec(ctx, `
			INSERT INTO entries (tenant_id, id, name, phone)
			VALUES ('org_beta', 'forged_entry', 'Forged Name', '13999999999')
		`)
		return execErr
	})
	if forgeErr == nil {
		t.Fatalf("expected PostgreSQL RLS WITH CHECK to reject cross-tenant forged insert")
	}

	// Verify trunk, speech_cfg, voice, schema, guard, route, call, and brief assets isolate cleanly.
	if _, err := st.UpsertTrunk(ctx, "org_alpha", Trunk{
		ID: "trk_01", Name: "Alpha SIP", Mode: "register", Host: "sip.alpha.internal", Enabled: true,
	}); err != nil {
		t.Fatalf("upsert trunk: %v", err)
	}
	if _, err := st.UpsertSpeechCfg(ctx, "org_alpha", SpeechCfg{
		ID: "sp_01", Code: "default_zh", Name: "Default Speech", IsDefault: true,
		ASRKind: "streaming", ASRURL: "http://asr.internal:17003",
		TTSKind: "streaming", TTSURL: "http://tts.internal:50000",
	}); err != nil {
		t.Fatalf("upsert speech_cfg: %v", err)
	}
	if _, err := st.UpsertVoice(ctx, "org_alpha", Voice{
		ID: "vc_01", Name: "Standard Voice", SpeakerRef: "spk_ref_01", SNRdB: 32.5, Enabled: true,
	}); err != nil {
		t.Fatalf("upsert voice: %v", err)
	}
	if _, err := st.PutSchema(ctx, "org_alpha", Schema{
		ID: "sc_01", Code: "intake_form", Title: "Intake Schema", Version: 1,
		Spec: json.RawMessage(`{"type":"object"}`), NeedEvidence: true,
	}); err != nil {
		t.Fatalf("put schema: %v", err)
	}
	if _, err := st.PutGuard(ctx, "org_alpha", Guard{
		ID: "gd_01", Code: "escalate_rule", Phrases: []string{"supervisor"}, Action: "transfer", Enabled: true,
	}); err != nil {
		t.Fatalf("put guard: %v", err)
	}
	if _, err := st.BindRoute(ctx, "org_alpha", Route{
		ID: "rt_01", Code: "inbound_main", Name: "Main Inbound", Direction: "inbound", DID: "4008000001",
		TrunkID: "trk_01", SpeechID: "sp_01", SchemaID: "sc_01", VoiceID: "vc_01", Enabled: true,
	}); err != nil {
		t.Fatalf("bind route: %v", err)
	}
	if _, err := st.CreateCall(ctx, "org_alpha", Call{
		ID: "call_iso_01", RouteID: "rt_01", TrunkID: "trk_01", EntryID: "ent_alpha_01",
		Direction: "inbound", Caller: "13800001111", Callee: "4008000001", Status: "completed",
	}); err != nil {
		t.Fatalf("create call: %v", err)
	}
	if _, err := st.SaveBrief(ctx, "org_alpha", Brief{
		ID: "br_01", CallID: "call_iso_01", Title: "Session Summary", Summary: "Confirmed subscription renewal",
		Tags: []string{"confirmed"},
	}); err != nil {
		t.Fatalf("save brief: %v", err)
	}

	betaCalls, err := st.ListCalls(ctx, "org_beta", CallFilter{})
	if err != nil {
		t.Fatalf("list org_beta calls: %v", err)
	}
	if len(betaCalls) != 0 {
		t.Fatalf("expected 0 calls visible to org_beta, got %d", len(betaCalls))
	}
}

// Test 2: SaveRecord dual-layer right-channel (channel == 1) customer audio evidence lock.
func TestSaveRecordRightChannelLock(t *testing.T) {
	st, _ := setupRLSStore(t)
	ctx := context.Background()

	if _, err := st.UpsertTenant(ctx, Tenant{
		TenantID: "org_alpha", Name: "Organization Alpha", Edition: "cloud",
	}); err != nil {
		t.Fatalf("upsert org_alpha: %v", err)
	}
	schemaRow, err := st.PutSchema(ctx, "org_alpha", Schema{
		ID:           "schema_confirm_v1",
		Code:         "order_confirm",
		Title:        "Order Confirmation",
		Version:      1,
		Spec:         json.RawMessage(`{"type":"object","properties":{"confirmed":{"type":"boolean"}}}`),
		NeedEvidence: true,
	})
	if err != nil {
		t.Fatalf("put schema: %v", err)
	}
	callRow, err := st.CreateCall(ctx, "org_alpha", Call{
		ID:        "call_ev_01",
		Direction: "outbound",
		Caller:    "4008000001",
		Callee:    "13800003333",
		Status:    "answered",
	})
	if err != nil {
		t.Fatalf("create call: %v", err)
	}

	// seq=0 is channel=0 (AI synthesized left channel).
	if _, err := st.AppendUtterance(ctx, "org_alpha", Utterance{
		CallID:  callRow.ID,
		Seq:     0,
		Channel: 0,
		StartMS: 0,
		EndMS:   1400,
		Text:    "Hello, would you like to confirm schedule slot A?",
	}); err != nil {
		t.Fatalf("append channel=0 utterance: %v", err)
	}
	// seq=1 is channel=1 (raw customer audio right channel).
	if _, err := st.AppendUtterance(ctx, "org_alpha", Utterance{
		CallID:  callRow.ID,
		Seq:     1,
		Channel: 1,
		StartMS: 1500,
		EndMS:   2600,
		Text:    "Yes, please confirm slot A for Thursday morning.",
	}); err != nil {
		t.Fatalf("append channel=1 utterance: %v", err)
	}

	// Case A: Referencing channel=0 must fail with ErrLeftChannelEvidence.
	_, err = st.SaveRecord(ctx, "org_alpha", Record{
		ID:       "rec_bad_left",
		CallID:   callRow.ID,
		SchemaID: schemaRow.ID,
		Data:     json.RawMessage(`{"confirmed":true}`),
		Evidence: []EvidenceItem{{Field: "confirmed", UtteranceSeq: 0, Quote: "confirm"}},
	})
	if !errors.Is(err, ErrLeftChannelEvidence) {
		t.Fatalf("expected ErrLeftChannelEvidence when referencing channel=0, got %v", err)
	}

	// Case B: Empty evidence must fail with ErrLeftChannelEvidence.
	_, err = st.SaveRecord(ctx, "org_alpha", Record{
		ID:       "rec_bad_empty",
		CallID:   callRow.ID,
		SchemaID: schemaRow.ID,
		Data:     json.RawMessage(`{"confirmed":true}`),
		Evidence: nil,
	})
	if !errors.Is(err, ErrLeftChannelEvidence) {
		t.Fatalf("expected ErrLeftChannelEvidence on empty evidence, got %v", err)
	}

	// Case C: Non-existent utterance_seq must fail with ErrLeftChannelEvidence.
	_, err = st.SaveRecord(ctx, "org_alpha", Record{
		ID:       "rec_bad_missing",
		CallID:   callRow.ID,
		SchemaID: schemaRow.ID,
		Data:     json.RawMessage(`{"confirmed":true}`),
		Evidence: []EvidenceItem{{Field: "confirmed", UtteranceSeq: 99}},
	})
	if !errors.Is(err, ErrLeftChannelEvidence) {
		t.Fatalf("expected ErrLeftChannelEvidence on missing utterance_seq, got %v", err)
	}

	// Case D: Direct SQL INSERT bypassing Go precheck must still be blocked by check_record_evidence() trigger.
	rawTriggerErr := st.WithTx(ctx, "org_alpha", func(tx pgx.Tx) error {
		_, execErr := tx.Exec(ctx, `
			INSERT INTO records (tenant_id, id, call_id, schema_id, data, evidence)
			VALUES ('org_alpha', 'rec_raw_bypass', $1, $2, '{"confirmed":true}'::jsonb, '[{"utterance_seq":0}]'::jsonb)
		`, callRow.ID, schemaRow.ID)
		return execErr
	})
	if rawTriggerErr == nil || !strings.Contains(rawTriggerErr.Error(), "right_channel_evidence_required") {
		t.Fatalf("expected PostgreSQL trigger right_channel_evidence_required error, got %v", rawTriggerErr)
	}

	// Case E: Referencing channel=1 customer utterance succeeds.
	saved, err := st.SaveRecord(ctx, "org_alpha", Record{
		ID:       "rec_valid_right",
		CallID:   callRow.ID,
		SchemaID: schemaRow.ID,
		Data:     json.RawMessage(`{"confirmed":true}`),
		Evidence: []EvidenceItem{{Field: "confirmed", UtteranceSeq: 1, Quote: "Yes, please confirm slot A"}},
	})
	if err != nil {
		t.Fatalf("expected valid channel=1 SaveRecord to succeed, got %v", err)
	}
	if saved.ID != "rec_valid_right" || len(saved.Evidence) != 1 || saved.Evidence[0].UtteranceSeq != 1 {
		t.Fatalf("unexpected saved record: %+v", saved)
	}
}

// Test 3: PutSchedule source_rank=3 lock blocks rank=2 overwrite and OPEN -> CLOSED enqueues outbox atomically.
func TestScheduleRankLockAndOutbox(t *testing.T) {
	st, _ := setupRLSStore(t)
	ctx := context.Background()

	if _, err := st.UpsertTenant(ctx, Tenant{
		TenantID: "org_alpha", Name: "Organization Alpha", Edition: "cloud",
	}); err != nil {
		t.Fatalf("upsert org_alpha: %v", err)
	}
	res, err := st.UpsertResource(ctx, "org_alpha", Resource{
		ID:       "res_01",
		Kind:     "specialist_desk",
		Code:     "resource_a",
		Name:     "Resource Alpha Desk",
		Capacity: 12,
		Active:   true,
	})
	if err != nil {
		t.Fatalf("upsert resource_a: %v", err)
	}

	// Step 1: Create initial OPEN schedule with source_rank = 1.
	openRes, err := st.PutSchedule(ctx, "org_alpha", Schedule{
		ID:         "sch_01",
		ResourceID: res.ID,
		SlotDate:   "2026-12-20",
		SlotWindow: "09:00-12:00",
		Status:     "OPEN",
		QuotaTotal: 12,
		QuotaUsed:  3,
		SourceRank: 1,
		Reason:     "baseline_roster",
		UpdatedBy:  "sync_worker",
	})
	if err != nil {
		t.Fatalf("put initial OPEN schedule: %v", err)
	}
	if openRes.OutboxID != 0 {
		t.Fatalf("expected no outbox event on initial OPEN creation, got OutboxID=%d", openRes.OutboxID)
	}

	// Step 2: Transition OPEN -> CLOSED with emergency source_rank = 3.
	closeRes, err := st.PutSchedule(ctx, "org_alpha", Schedule{
		ID:         "sch_01",
		ResourceID: res.ID,
		SlotDate:   "2026-12-20",
		SlotWindow: "09:00-12:00",
		Status:     "CLOSED",
		QuotaTotal: 12,
		QuotaUsed:  3,
		SourceRank: 3,
		Reason:     "emergency_suspension",
		UpdatedBy:  "duty_operator",
	})
	if err != nil {
		t.Fatalf("put rank=3 CLOSED schedule: %v", err)
	}
	if closeRes.OutboxID <= 0 {
		t.Fatalf("expected positive OutboxID on OPEN -> CLOSED transition, got %d", closeRes.OutboxID)
	}
	if closeRes.Schedule.Status != "CLOSED" || closeRes.Schedule.SourceRank != 3 {
		t.Fatalf("unexpected closed schedule state: %+v", closeRes.Schedule)
	}

	// Step 3: External sync with source_rank = 2 attempts to overwrite back to OPEN -> must fail with ErrRankLocked.
	_, err = st.PutSchedule(ctx, "org_alpha", Schedule{
		ID:         "sch_01",
		ResourceID: res.ID,
		SlotDate:   "2026-12-20",
		SlotWindow: "09:00-12:00",
		Status:     "OPEN",
		QuotaTotal: 15,
		QuotaUsed:  0,
		SourceRank: 2,
		Reason:     "upstream_feed_refresh",
		UpdatedBy:  "feed_adapter",
	})
	if !errors.Is(err, ErrRankLocked) {
		t.Fatalf("expected ErrRankLocked when rank=2 overwrites rank=3, got %v", err)
	}

	// Verify persisted schedule was not overwritten.
	slots, err := st.GetSchedules(ctx, "org_alpha", ScheduleFilter{
		ResourceID: res.ID,
		FromDate:   "2026-12-20",
		ToDate:     "2026-12-20",
	})
	if err != nil {
		t.Fatalf("get schedules: %v", err)
	}
	if len(slots) != 1 || slots[0].Status != "CLOSED" || slots[0].SourceRank != 3 || slots[0].QuotaTotal != 12 {
		t.Fatalf("rank=3 schedule state was unexpectedly mutated: %+v", slots)
	}

	// Step 4: Claim outbox via FOR UPDATE SKIP LOCKED and verify the schedule.closed event.
	claimed, err := st.ClaimOutbox(ctx, "org_alpha", 10, 30*time.Second)
	if err != nil {
		t.Fatalf("claim outbox: %v", err)
	}
	if len(claimed) != 1 {
		t.Fatalf("expected exactly 1 claimed outbox item, got %d", len(claimed))
	}
	if claimed[0].ID != closeRes.OutboxID || claimed[0].Topic != "schedule.closed" || claimed[0].Attempts != 1 {
		t.Fatalf("unexpected claimed outbox item: %+v", claimed[0])
	}

	if err := st.MarkOutboxSent(ctx, "org_alpha", claimed[0].ID); err != nil {
		t.Fatalf("mark outbox sent: %v", err)
	}

	// Also verify EnqueueOutbox idempotency and MarkOutboxFailed lifecycle.
	manualItem, err := st.EnqueueOutbox(ctx, "org_alpha", OutboxItem{
		Topic:    "resource.alert",
		DedupKey: "alert:res_01:01",
		Payload:  json.RawMessage(`{"resource_id":"res_01"}`),
	})
	if err != nil {
		t.Fatalf("enqueue manual outbox: %v", err)
	}
	dupItem, err := st.EnqueueOutbox(ctx, "org_alpha", OutboxItem{
		Topic:    "resource.alert",
		DedupKey: "alert:res_01:01",
		Payload:  json.RawMessage(`{"resource_id":"res_01"}`),
	})
	if err != nil {
		t.Fatalf("enqueue duplicate outbox: %v", err)
	}
	if dupItem.ID != manualItem.ID {
		t.Fatalf("expected idempotent dedup_key to return id %d, got %d", manualItem.ID, dupItem.ID)
	}
	if err := st.MarkOutboxFailed(ctx, "org_alpha", manualItem.ID, "downstream webhook timeout"); err != nil {
		t.Fatalf("mark outbox failed: %v", err)
	}
}
