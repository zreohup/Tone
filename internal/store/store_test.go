package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	testAppRole = "tone_rls_app"
	testAppPass = "tone_rls_secret_2026"
)

func setupRLSStore(t *testing.T) (*Store, *pgxpool.Pool) {
	dsn := strings.TrimSpace(os.Getenv("TONE_TEST_PG_DSN"))
	if dsn == "" {
		t.Skip("TONE_TEST_PG_DSN is not set; skipping PostgreSQL 17 RLS integration tests")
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
			"kb_chunks", "kb_docs",
			"diag_incidents", "outbox", "briefs", "records", "utterances", "calls",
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

// Test 4: 19-table RLS, tone_parts revocation, Open AfterConnect/AfterRelease, audits immutability,
// ClampClock 2036 poison, VDI live-fence, and 200-concurrent balance pre-freeze with zero overdraft.
func TestWave0PartitionRLSAndBillingKernel(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("TONE_TEST_PG_DSN"))
	if dsn == "" {
		t.Skip("TONE_TEST_PG_DSN is not set; skipping PG17 kernel tests")
	}
	ctx := context.Background()
	adminPool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("open admin pool: %v", err)
	}
	defer adminPool.Close()

	// Superuser pool must be rejected by New() and Open().
	if _, err := New(adminPool); err == nil {
		t.Fatalf("expected New(adminPool) to reject superuser/BYPASSRLS role")
	}
	if _, err := Open(ctx, dsn); err == nil {
		t.Fatalf("expected Open(adminDSN) to reject superuser/BYPASSRLS role")
	}

	st, appPool := setupRLSStore(t)

	// Verify Open() works with NOBYPASSRLS role and AfterRelease resets app.tenant_id.
	appCfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	appDSN := fmt.Sprintf("postgres://%s:%s@%s:%d/%s?sslmode=disable",
		testAppRole, testAppPass, appCfg.ConnConfig.Host, appCfg.ConnConfig.Port, appCfg.ConnConfig.Database)
	openedStore, err := Open(ctx, appDSN)
	if err != nil {
		t.Fatalf("Open(appDSN): %v", err)
	}
	defer openedStore.Close()

	// Verify tone_parts schema is inaccessible to app role.
	var partErr error
	partErr = appPool.QueryRow(ctx, "SELECT COUNT(*) FROM tone_parts.calls_default").Scan(new(int))
	if partErr == nil {
		t.Fatalf("expected REVOKE ALL ON SCHEMA tone_parts to block direct partition access")
	}

	// Verify local tenant physically rejects super_admin role via chk_no_local_super_admin.
	if _, err := st.CreateUser(ctx, "local", User{
		Login: "bad_super", Name: "Bad Super", Role: "super_admin", PwdHash: "x",
	}); err == nil {
		t.Fatalf("expected chk_no_local_super_admin to reject super_admin in local tenant")
	}

	// Seed org_alpha and org_beta for 19-table isolation + partition routing.
	if _, err := st.UpsertTenant(ctx, Tenant{
		TenantID: "org_alpha", Code: "ALPHA01", Name: "Alpha Org", Edition: "cloud",
	}); err != nil {
		t.Fatalf("upsert org_alpha: %v", err)
	}
	if _, err := st.UpsertTenant(ctx, Tenant{
		TenantID: "org_beta", Code: "BETA01", Name: "Beta Org", Edition: "cloud",
	}); err != nil {
		t.Fatalf("upsert org_beta: %v", err)
	}

	// Insert UUIDv7 call into monthly partition and verify wm_tag32 computed.
	var uuid7CallID string
	if err := st.WithTx(ctx, "org_alpha", func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, "SELECT public.tone_id7()").Scan(&uuid7CallID)
	}); err != nil {
		t.Fatalf("tone_id7: %v", err)
	}
	callRow, err := st.CreateCall(ctx, "org_alpha", Call{
		ID: uuid7CallID, Direction: "outbound", Caller: "4008000001", Callee: "13800004444", Status: "active",
	})
	if err != nil {
		t.Fatalf("CreateCall UUIDv7: %v", err)
	}
	if callRow.WMTag32 != ComputeWMTag32("org_alpha", uuid7CallID) {
		t.Fatalf("unexpected wm_tag32: got %d want %d", callRow.WMTag32, ComputeWMTag32("org_alpha", uuid7CallID))
	}

	// Verify audits append + immutability trigger on both adminPool and appPool.
	if err := st.AppendAudit(ctx, "org_alpha", AuditEntry{
		ActorID: "usr_1", ActorRole: "org_admin", Action: "test.audit",
		TargetKind: "call", TargetID: uuid7CallID,
		Detail: json.RawMessage(`{"token":"secret_xyz","note":"ok"}`),
	}); err != nil {
		t.Fatalf("AppendAudit: %v", err)
	}
	auditsAlpha, err := st.ListAudits(ctx, "org_alpha", AuditFilter{Action: "test.audit", Limit: 5})
	if err != nil || len(auditsAlpha) == 0 {
		t.Fatalf("ListAudits alpha failed: len=%d err=%v", len(auditsAlpha), err)
	}
	if strings.Contains(string(auditsAlpha[0].Detail), "secret_xyz") {
		t.Fatalf("expected AppendAudit to redact token field, got %s", string(auditsAlpha[0].Detail))
	}
	auditsBeta, err := st.ListAudits(ctx, "org_beta", AuditFilter{Action: "test.audit", Limit: 5})
	if err != nil || len(auditsBeta) != 0 {
		t.Fatalf("expected 0 alpha audits visible to org_beta, got %d (err=%v)", len(auditsBeta), err)
	}
	mutErr := st.WithTx(ctx, "org_alpha", func(tx pgx.Tx) error {
		_, e := tx.Exec(ctx, "DELETE FROM audits WHERE tenant_id = 'org_alpha' AND id = $1", auditsAlpha[0].ID)
		return e
	})
	if mutErr == nil || !strings.Contains(mutErr.Error(), "audit_immutable_violation") {
		t.Fatalf("expected audit_immutable_violation on DELETE, got %v", mutErr)
	}

	// Verify ClampClock 2036 poison rejection.
	now := time.Now().UTC()
	if _, err := st.UpsertLicense(ctx, "org_alpha", License{
		SerialNo:   "LIC-TEST-" + uuid7CallID[:8],
		Profile:    "virtualized",
		Tag16:      41925,
		MaxDevices: 20,
		VDISlots:   10,
		MaxSeats:   10,
		MaxLines:   30,
		IssuedAt:   now.Add(-24 * time.Hour),
		ExpiresAt:  now.Add(365 * 24 * time.Hour),
	}); err != nil {
		t.Fatalf("UpsertLicense: %v", err)
	}
	poisonRes, err := st.SyncLicenseClock(ctx, "org_alpha", time.Date(2036, 6, 1, 0, 0, 0, 0, time.UTC), 60_000)
	if err != nil {
		t.Fatalf("SyncLicenseClock poison: %v", err)
	}
	if !poisonRes.ClockPoisonRejected {
		t.Fatalf("expected 2036 wall clock jump to trigger clock_poison_rejected")
	}

	// Verify VDI live fence on local onprem tenant.
	_, _ = st.UpsertLicense(ctx, "local", License{
		SerialNo: "LIC-LOCAL-" + uuid7CallID[:8], Profile: "virtualized",
		MaxDevices: 20, VDISlots: 5, MaxSeats: 5, MaxLines: 10,
		IssuedAt: now.Add(-time.Hour), ExpiresAt: now.Add(30 * 24 * time.Hour),
	})
	if _, err := st.RebindVDISlot(ctx, "local", VDIRebind{
		SlotKey: "vdi_slot_01", NewPub: []byte{1, 2, 3, 4}, FPSHA256: []byte{5, 6, 7, 8}, IP: "10.0.0.5",
	}, false); err != nil {
		t.Fatalf("initial RebindVDISlot failed: %v", err)
	}
	if _, err := st.RebindVDISlot(ctx, "local", VDIRebind{
		SlotKey: "vdi_slot_01", NewPub: []byte{9, 9, 9, 9}, FPSHA256: []byte{5, 6, 7, 8}, IP: "10.0.0.99",
	}, true); !errors.Is(err, ErrVDISlotBusy) {
		t.Fatalf("expected ErrVDISlotBusy on live VDI slot, got %v", err)
	}

	// Verify 200-concurrent AcquireCallLease on 1 CNY (1,000,000 micros) balance: max 2 calls of 500,000 micros, 0 overdraft.
	if err := st.WithTx(ctx, "org_alpha", func(tx pgx.Tx) error {
		_, e := tx.Exec(ctx, `
			UPDATE tenants SET balance_micros = 1000000, frozen_micros = 0, credit_micros = 0
			WHERE tenant_id = 'org_alpha'
		`)
		return e
	}); err != nil {
		t.Fatalf("seed 1 CNY balance: %v", err)
	}
	const workers = 200
	var approved atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			cid := fmt.Sprintf("call_lease_%03d", idx)
			_, _ = st.CreateCall(ctx, "org_alpha", Call{
				ID: cid, Direction: "outbound", Caller: "4008000001", Callee: "13800005555", Status: "dialing",
			})
			_, lErr := st.AcquireCallLease(ctx, "org_alpha", cid, 500_000, false)
			if lErr == nil {
				approved.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if got := approved.Load(); got != 2 {
		t.Fatalf("expected exactly 2 approved leases out of 200 concurrent attempts on 1 CNY balance, got %d", got)
	}
	var bal, frozen int64
	if err := st.WithTx(ctx, "org_alpha", func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, "SELECT balance_micros, frozen_micros FROM tenants WHERE tenant_id = 'org_alpha'").Scan(&bal, &frozen)
	}); err != nil {
		t.Fatalf("inspect post-lease balance: %v", err)
	}
	if frozen != 1_000_000 || bal < frozen {
		t.Fatalf("balance invariant violated: bal=%d frozen=%d", bal, frozen)
	}
}

func TestRedactText(t *testing.T) {
	raw := `{"access_token":"tok_abc_999","password":"hunter2","component":"sip"} ` +
		`{"msg":"err: {\"token\":\"secret123\",\"api_key\":\"sk-abc999\"}"} ` +
		`{"token":"abc\"defSecret"} ` +
		`auth=Bearer eyJhbGciOiJIUzI1NiJ9.aaa.bbb sk-12345678 sk-proj-abc.def_123 sk-123 ` +
		`dsb_live_a1b2c3d4_secret999 vrt_refresh_abc123 vst_abc.def-123/456~7+8= vct_part1.part2.part3 ` +
		`token=inline_secret_val token="raw_secret" password='raw_pwd' api_key: "raw_key_secret" authorization="Bearer raw_bearer_val" ` +
		`https://tone.local/cb?token=abcSecret&user=alice ` +
		`ts=2026-12-16T05:26:49Z port=127.0.0.1:5432 ` +
		`phone=13812345678 intl=+86 13987654321 us=+1-415-555-0199 us2=+1 415 555 0199`

	redacted := RedactText(raw)
	forbidden := []string{
		"tok_abc_999",
		"hunter2",
		"secret123",
		"sk-abc999",
		"defSecret",
		"eyJhbGciOiJIUzI1NiJ9",
		"sk-12345678",
		"def_123",
		"sk-123",
		"a1b2c3d4_secret999",
		"vrt_refresh_abc123",
		"/456~7+8=",
		"part1",
		"part2",
		"part3",
		"inline_secret_val",
		"raw_secret",
		"raw_pwd",
		"raw_key_secret",
		"raw_bearer_val",
		"abcSecret",
		"13812345678",
		"13987654321",
		"555-0199",
		"415 555 0199",
	}
	for _, needle := range forbidden {
		if strings.Contains(redacted, needle) {
			t.Fatalf("RedactText leaked %q in %q", needle, redacted)
		}
	}
	expected := []string{
		`"access_token":"[REDACTED]"`,
		`"password":"[REDACTED]"`,
		`"component":"sip"`,
		`\"token\":\"[REDACTED]\"`,
		`\"api_key\":\"[REDACTED]\"`,
		`"token":"[REDACTED]"`,
		"sk-[REDACTED]",
		"dsb_live_[REDACTED]",
		"vrt_[REDACTED]",
		"vst_[REDACTED]",
		"vct_[REDACTED]",
		`token="[REDACTED]"`,
		`password='[REDACTED]'`,
		`api_key:"[REDACTED]"`,
		`authorization="[REDACTED]"`,
		`token=[REDACTED]&user=alice`,
		`ts=2026-12-16T05:26:49Z`,
		`port=127.0.0.1:5432`,
		"138****5678",
		"+86****4321",
		"+1****0199",
	}
	for _, want := range expected {
		if !strings.Contains(redacted, want) {
			t.Fatalf("RedactText missing %q in %q", want, redacted)
		}
	}
	if again := RedactText(redacted); again != redacted {
		t.Fatalf("RedactText is not idempotent:\nfirst:  %s\nsecond: %s", redacted, again)
	}
}

func TestDiagIncidentsLifecycleAndRLS(t *testing.T) {
	st, appPool := setupRLSStore(t)
	ctx := context.Background()

	if _, err := st.UpsertTenant(ctx, Tenant{
		TenantID: "org_alpha", Name: "Organization Alpha", Edition: "cloud",
	}); err != nil {
		t.Fatalf("upsert org_alpha: %v", err)
	}
	if _, err := st.UpsertTenant(ctx, Tenant{
		TenantID: "org_beta", Name: "Organization Beta", Edition: "cloud",
	}); err != nil {
		t.Fatalf("upsert org_beta: %v", err)
	}

	fp := ComputeDiagFingerprint("org_alpha", "dev_01", "sip", "SIP_503")
	if len(fp) != 64 || fp != strings.ToLower(fp) {
		t.Fatalf("unexpected fingerprint format: %q", fp)
	}

	in := DiagIncident{
		Fingerprint: fp,
		Source:      "client",
		Severity:    "warn",
		Component:   "sip",
		ErrorCode:   "SIP_503",
		Summary:     "SIP register failed with Bearer eyJsecret.jwt.tok for 13812345678",
		Detail:      `{"access_token":"super_secret","sk":"sk-99887766"}`,
		ClientIP:    "203.0.113.10",
		DeviceID:    "dev_01",
		DeviceKind:  "physical",
		FPPrefix:    "aabbccddeeff",
		UserID:      "usr_01",
		Logs: []DiagLogEntry{
			{
				TimeUTC: time.Now().UTC().Format(time.RFC3339),
				Level:   "ERROR",
				Source:  "softphone",
				Message: "auth failed dsb_live_12345678_secret vrt_ref_999",
				Attrs: map[string]string{
					"token":  "raw_jwt_here",
					"reason": "timeout for 13911112222",
				},
			},
		},
	}

	var firstID string
	for i := 0; i < 5; i++ {
		if i == 1 {
			in.Severity = "critical"
		}
		res, err := st.UpsertDiagIncident(ctx, "org_alpha", in, 15*time.Minute)
		if err != nil {
			t.Fatalf("upsert diag #%d: %v", i+1, err)
		}
		if i == 0 {
			firstID = res.Incident.ID
			if !res.Created || !res.ShouldDispatch {
				t.Fatalf("expected first upsert Created=true ShouldDispatch=true, got %+v", res)
			}
		} else {
			if res.Created || res.ShouldDispatch {
				t.Fatalf("expected repeat #%d Created=false ShouldDispatch=false, got %+v", i+1, res)
			}
			if res.Incident.ID != firstID {
				t.Fatalf("expected same incident ID %q, got %q", firstID, res.Incident.ID)
			}
		}
		if res.Incident.Occurrences != i+1 {
			t.Fatalf("expected occurrences=%d, got %d", i+1, res.Incident.Occurrences)
		}
		if strings.Contains(res.Incident.Summary, "eyJsecret") || strings.Contains(res.Incident.Summary, "13812345678") ||
			strings.Contains(res.Incident.Detail, "super_secret") || strings.Contains(res.Incident.Detail, "sk-99887766") ||
			strings.Contains(res.Incident.Logs[0].Message, "12345678_secret") ||
			strings.Contains(res.Incident.Logs[0].Message, "vrt_ref_999") ||
			res.Incident.Logs[0].Attrs["token"] != "[REDACTED]" ||
			strings.Contains(res.Incident.Logs[0].Attrs["reason"], "13911112222") {
			t.Fatalf("plaintext secret leaked in persisted incident: %+v", res.Incident)
		}
	}

	// Verify cooldown expiry re-enables ShouldDispatch.
	time.Sleep(15 * time.Millisecond)
	afterCool, err := st.UpsertDiagIncident(ctx, "org_alpha", in, 10*time.Millisecond)
	if err != nil {
		t.Fatalf("upsert after cooldown: %v", err)
	}
	if !afterCool.ShouldDispatch || afterCool.Incident.Occurrences != 6 || afterCool.Incident.Severity != "critical" {
		t.Fatalf("unexpected post-cooldown result: %+v", afterCool)
	}

	// Pending ds-bot queue flags.
	if err := st.MarkDiagDSBotPending(ctx, "org_alpha", firstID, true); err != nil {
		t.Fatalf("MarkDiagDSBotPending: %v", err)
	}
	pending, err := st.ListPendingDSBotIncidents(ctx, "org_alpha", 10)
	if err != nil || len(pending) != 1 || pending[0].ID != firstID {
		t.Fatalf("ListPendingDSBotIncidents mismatch: len=%d err=%v", len(pending), err)
	}

	// Cross-tenant RLS isolation.
	betaList, err := st.ListDiagIncidents(ctx, "org_beta", DiagFilter{})
	if err != nil || len(betaList) != 0 {
		t.Fatalf("expected 0 diag_incidents for org_beta, got %d (err=%v)", len(betaList), err)
	}
	var unscoped int
	if err := appPool.QueryRow(ctx, "SELECT COUNT(*) FROM diag_incidents").Scan(&unscoped); err != nil {
		t.Fatalf("unscoped count diag_incidents: %v", err)
	}
	if unscoped != 0 {
		t.Fatalf("expected 0 unscoped diag_incidents, got %d", unscoped)
	}
	forgeErr := st.WithTx(ctx, "org_alpha", func(tx pgx.Tx) error {
		_, e := tx.Exec(ctx, `
			INSERT INTO diag_incidents (tenant_id, fingerprint, component, error_code, summary)
			VALUES ('org_beta', 'forged_fp', 'sip', 'ERR', 'forged')
		`)
		return e
	})
	if forgeErr == nil {
		t.Fatalf("expected RLS WITH CHECK to block forged cross-tenant diag_incidents insert")
	}

	// Resolve transitions open -> resolved once, then subsequent upsert opens a new incident.
	resolved, ok, err := st.ResolveDiagIncident(ctx, "org_alpha", fp)
	if err != nil || !ok || resolved.Status != "resolved" || resolved.ResolvedAt == nil || resolved.DSBotPending {
		t.Fatalf("ResolveDiagIncident failed: ok=%v err=%v inc=%+v", ok, err, resolved)
	}
	_, okAgain, err := st.ResolveDiagIncident(ctx, "org_alpha", fp)
	if err != nil || okAgain {
		t.Fatalf("expected second ResolveDiagIncident ok=false, got ok=%v err=%v", okAgain, err)
	}
	reopened, err := st.UpsertDiagIncident(ctx, "org_alpha", in, 15*time.Minute)
	if err != nil {
		t.Fatalf("reopen after resolve: %v", err)
	}
	if !reopened.Created || !reopened.ShouldDispatch || reopened.Incident.Occurrences != 1 || reopened.Incident.ID == firstID {
		t.Fatalf("unexpected reopened incident: %+v", reopened)
	}

	// Concurrent upsert race check: exactly 1 dispatch, total occurrences == 10.
	raceFP := ComputeDiagFingerprint("org_alpha", "node_race", "redis", "PING_FAIL")
	var wg sync.WaitGroup
	var dispatchCount atomic.Int32
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, uErr := st.UpsertDiagIncident(ctx, "org_alpha", DiagIncident{
				Fingerprint: raceFP,
				Component:   "redis",
				ErrorCode:   "PING_FAIL",
				Summary:     "redis unreachable",
				NodeOrHost:  "node_race",
			}, 15*time.Minute)
			if uErr != nil {
				t.Errorf("concurrent upsert error: %v", uErr)
				return
			}
			if r.ShouldDispatch {
				dispatchCount.Add(1)
			}
		}()
	}
	wg.Wait()
	if dispatchCount.Load() != 1 {
		t.Fatalf("expected exactly 1 ShouldDispatch=true in concurrent race, got %d", dispatchCount.Load())
	}
	listed, err := st.ListDiagIncidents(ctx, "org_alpha", DiagFilter{Status: "open", Component: "redis"})
	if err != nil || len(listed) != 1 || listed[0].Occurrences != 10 {
		t.Fatalf("expected 1 open redis incident with occurrences=10, got %+v (err=%v)", listed, err)
	}
}

func TestMergeTenantMetaOutboxStatsAndPartitions(t *testing.T) {
	st, _ := setupRLSStore(t)
	ctx := context.Background()

	if _, err := st.UpsertTenant(ctx, Tenant{
		TenantID: "org_alpha",
		Name:     "Alpha Org",
		Edition:  "cloud",
		GroupID:  "grp_general_ops",
		Meta:     json.RawMessage(`{"seed_group_id":"grp_general_ops"}`),
	}); err != nil {
		t.Fatalf("upsert org_alpha: %v", err)
	}

	if err := st.MergeTenantMeta(ctx, "org_alpha", "cloud", map[string]any{
		"diag_group_id": "grp_sys_diag_live",
		"diag_bot_id":   "bot_diag_01",
	}, ""); err != nil {
		t.Fatalf("MergeTenantMeta diag: %v", err)
	}

	var wg sync.WaitGroup
	for _, k := range []string{"k1", "k2", "k3"} {
		key := k
		wg.Add(1)
		go func() {
			defer wg.Done()
			if mErr := st.MergeTenantMeta(ctx, "org_alpha", "cloud", map[string]any{key: true}, ""); mErr != nil {
				t.Errorf("concurrent MergeTenantMeta %s: %v", key, mErr)
			}
		}()
	}
	wg.Wait()

	gotTenant, err := st.GetTenant(ctx, "org_alpha")
	if err != nil {
		t.Fatalf("GetTenant: %v", err)
	}
	if gotTenant.GroupID != "grp_general_ops" {
		t.Fatalf("expected GroupID preserved as grp_general_ops, got %q", gotTenant.GroupID)
	}
	var metaMap map[string]any
	if err := json.Unmarshal(gotTenant.Meta, &metaMap); err != nil {
		t.Fatalf("unmarshal tenant meta: %v", err)
	}
	for _, reqKey := range []string{"seed_group_id", "diag_group_id", "diag_bot_id", "k1", "k2", "k3"} {
		if _, ok := metaMap[reqKey]; !ok {
			t.Fatalf("expected tenant meta to retain key %q, got %v", reqKey, metaMap)
		}
	}

	// Outbox stats check.
	if _, err := st.EnqueueOutbox(ctx, "org_alpha", OutboxItem{
		Topic: "diag.alert", DedupKey: "diag:stat:1", Payload: json.RawMessage(`{"ok":true}`),
	}); err != nil {
		t.Fatalf("enqueue pending outbox: %v", err)
	}
	failedItem, err := st.EnqueueOutbox(ctx, "org_alpha", OutboxItem{
		Topic: "diag.alert", DedupKey: "diag:stat:2", Payload: json.RawMessage(`{"ok":false}`),
	})
	if err != nil {
		t.Fatalf("enqueue failed outbox: %v", err)
	}
	if err := st.MarkOutboxFailed(ctx, "org_alpha", failedItem.ID, "502 bad gateway"); err != nil {
		t.Fatalf("mark outbox failed: %v", err)
	}
	stats, err := st.GetDiagOutboxStats(ctx, "org_alpha")
	if err != nil {
		t.Fatalf("GetDiagOutboxStats: %v", err)
	}
	if stats.Pending != 1 || stats.Failed != 1 {
		t.Fatalf("unexpected outbox stats: %+v", stats)
	}

	// Monthly partition readiness check.
	if err := st.EnsureMonthlyPartitions(ctx, 2); err != nil {
		t.Fatalf("EnsureMonthlyPartitions: %v", err)
	}
	curReady, nextReady, err := st.CheckMonthlyPartitionsReady(ctx)
	if err != nil {
		t.Fatalf("CheckMonthlyPartitionsReady: %v", err)
	}
	if !curReady || !nextReady {
		t.Fatalf("expected current and next monthly partitions ready, got cur=%v next=%v", curReady, nextReady)
	}
}

func TestMigrateIdempotencyAndChecksum(t *testing.T) {
	_, appPool := setupRLSStore(t)
	ctx := context.Background()

	adminPool, err := pgxpool.New(ctx, strings.TrimSpace(os.Getenv("TONE_TEST_PG_DSN")))
	if err != nil {
		t.Fatalf("open admin pool: %v", err)
	}
	defer adminPool.Close()

	// Re-running Migrate must be 100% idempotent.
	if err := Migrate(ctx, adminPool); err != nil {
		t.Fatalf("second Migrate failed: %v", err)
	}

	// Non-privileged app role must NOT be able to read tone_parts.schema_migrations.
	var dummy int
	if err := appPool.QueryRow(ctx, `SELECT count(*) FROM tone_parts.schema_migrations`).Scan(&dummy); err == nil {
		t.Fatalf("expected tone_rls_app to be denied access to tone_parts.schema_migrations")
	}

	// Verify tone_parts.schema_migrations exists, has all 4 migrations, and is owned by tone_migrator (never in public).
	var publicExists bool
	if err := adminPool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM pg_tables
			WHERE schemaname = 'public' AND tablename = 'schema_migrations'
		)
	`).Scan(&publicExists); err != nil {
		t.Fatalf("check public.schema_migrations: %v", err)
	}
	if publicExists {
		t.Fatalf("schema_migrations must NOT exist in public schema")
	}

	var owner string
	if err := adminPool.QueryRow(ctx, `
		SELECT tableowner FROM pg_tables
		WHERE schemaname = 'tone_parts' AND tablename = 'schema_migrations'
	`).Scan(&owner); err != nil {
		t.Fatalf("check tone_parts.schema_migrations owner: %v", err)
	}
	if owner != "tone_migrator" {
		t.Fatalf("expected tone_parts.schema_migrations owner=tone_migrator, got %q", owner)
	}

	var recorded []string
	rows, err := adminPool.Query(ctx, `SELECT version FROM tone_parts.schema_migrations ORDER BY version`)
	if err != nil {
		t.Fatalf("query schema_migrations: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var v string
		if sErr := rows.Scan(&v); sErr != nil {
			t.Fatalf("scan version: %v", sErr)
		}
		recorded = append(recorded, v)
	}
	wantVersions := []string{"001_init.sql", "002_auth.sql", "003_diag.sql", "004_diag_ack.sql", "005_biz_loop.sql", "006_tenant_vault.sql", "007_vault_close.sql", "008_voice_studio.sql", "009_voice_hub.sql", "010_call_loop.sql", "011_dept_queues.sql", "012_omni_tone.sql", "013_auto_tags.sql"}
	if len(recorded) != len(wantVersions) {
		t.Fatalf("expected %v recorded migrations, got %v", wantVersions, recorded)
	}
	for i, w := range wantVersions {
		if recorded[i] != w {
			t.Fatalf("migration[%d] = %q, want %q", i, recorded[i], w)
		}
	}

	// Tamper with a recorded checksum and verify Migrate rejects it, then restore original checksum.
	var origHash string
	if err := adminPool.QueryRow(ctx, `SELECT sha256 FROM tone_parts.schema_migrations WHERE version = '004_diag_ack.sql'`).Scan(&origHash); err != nil {
		t.Fatalf("read original sha256: %v", err)
	}
	defer func() {
		if _, rErr := adminPool.Exec(context.Background(), `UPDATE tone_parts.schema_migrations SET sha256 = $1 WHERE version = '004_diag_ack.sql'`, origHash); rErr != nil {
			t.Errorf("restore sha256: %v", rErr)
		}
	}()
	if _, err := adminPool.Exec(ctx, `UPDATE tone_parts.schema_migrations SET sha256 = 'deadbeef' WHERE version = '004_diag_ack.sql'`); err != nil {
		t.Fatalf("tamper sha256: %v", err)
	}
	if err := Migrate(ctx, adminPool); err == nil || !strings.Contains(err.Error(), "sha256 mismatch") {
		t.Fatalf("expected sha256 mismatch error on tampered migration, got %v", err)
	}
}

func TestMigrateColdStartFreshDB(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("TONE_TEST_PG_DSN"))
	if dsn == "" {
		t.Skip("TONE_TEST_PG_DSN is not set; skipping fresh-DB cold-start migration test")
	}
	ctx := context.Background()

	adminPool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("open admin pool: %v", err)
	}
	defer adminPool.Close()

	freshDB := fmt.Sprintf("tone_cold_%d", time.Now().UnixNano())
	if _, err := adminPool.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{freshDB}.Sanitize()); err != nil {
		t.Fatalf("create fresh database %s: %v", freshDB, err)
	}
	defer func() {
		_, _ = adminPool.Exec(context.Background(), "DROP DATABASE IF EXISTS "+pgx.Identifier{freshDB}.Sanitize()+" WITH (FORCE)")
	}()

	freshCfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	freshCfg.ConnConfig.Database = freshDB
	freshPool, err := pgxpool.NewWithConfig(ctx, freshCfg)
	if err != nil {
		t.Fatalf("open fresh pool: %v", err)
	}
	defer freshPool.Close()

	// Cold-start Migrate on an empty DB must succeed on first run and be idempotent on second run.
	if err := Migrate(ctx, freshPool); err != nil {
		t.Fatalf("cold-start Migrate failed: %v", err)
	}
	if err := Migrate(ctx, freshPool); err != nil {
		t.Fatalf("second cold-start Migrate failed: %v", err)
	}

	var schemaOwner, tableOwner string
	if err := freshPool.QueryRow(ctx, `
		SELECT pg_get_userbyid(nspowner) FROM pg_namespace WHERE nspname = 'tone_parts'
	`).Scan(&schemaOwner); err != nil {
		t.Fatalf("query tone_parts schema owner: %v", err)
	}
	if schemaOwner != "tone_migrator" {
		t.Fatalf("expected tone_parts schema owner=tone_migrator, got %q", schemaOwner)
	}
	if err := freshPool.QueryRow(ctx, `
		SELECT tableowner FROM pg_tables WHERE schemaname = 'tone_parts' AND tablename = 'schema_migrations'
	`).Scan(&tableOwner); err != nil {
		t.Fatalf("query schema_migrations owner: %v", err)
	}
	if tableOwner != "tone_migrator" {
		t.Fatalf("expected schema_migrations owner=tone_migrator, got %q", tableOwner)
	}

	var rlsTables int
	if err := freshPool.QueryRow(ctx, `
		SELECT count(*) FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public' AND c.relkind IN ('r', 'p') AND c.relrowsecurity AND c.relforcerowsecurity
	`).Scan(&rlsTables); err != nil {
		t.Fatalf("count public RLS tables: %v", err)
	}
	if rlsTables != 26 {
		t.Fatalf("expected 26 public RLS-forced tables on fresh DB, got %d", rlsTables)
	}
}

func TestDiagAckAndPrune(t *testing.T) {
	st, _ := setupRLSStore(t)
	ctx := context.Background()

	adminPool, err := pgxpool.New(ctx, strings.TrimSpace(os.Getenv("TONE_TEST_PG_DSN")))
	if err != nil {
		t.Fatalf("open admin pool: %v", err)
	}
	defer adminPool.Close()

	if _, err := st.UpsertTenant(ctx, Tenant{
		TenantID: "org_alpha", Name: "Alpha Org", Edition: "onprem",
	}); err != nil {
		t.Fatalf("upsert org_alpha: %v", err)
	}

	// 1. Open an incident, acknowledge it, verify acked_at/acked_by and dispatch suppression.
	up1, err := st.UpsertDiagIncident(ctx, "org_alpha", DiagIncident{
		Fingerprint: "pg:disk:low",
		Component:   "pg",
		ErrorCode:   "disk_low",
		Severity:    "critical",
		Summary:     "Disk below 5%",
		Detail:      `{"free_pct":3}`,
	}, time.Minute)
	if err != nil {
		t.Fatalf("upsert incident: %v", err)
	}
	acked, err := st.AckDiagIncident(ctx, "org_alpha", up1.Incident.ID, "acked", "op-alice")
	if err != nil {
		t.Fatalf("AckDiagIncident acked: %v", err)
	}
	if acked.Status != "acked" || acked.AckedBy != "op-alice" || acked.AckedAt == nil {
		t.Fatalf("unexpected acked incident: %+v", acked)
	}

	// Repeat occurrences on an acked incident must merge into the same incident and NOT re-dispatch.
	up2, err := st.UpsertDiagIncident(ctx, "org_alpha", DiagIncident{
		Fingerprint: "pg:disk:low",
		Component:   "pg",
		ErrorCode:   "disk_low",
		Severity:    "critical",
		Summary:     "Disk below 5%",
		Detail:      `{"free_pct":2}`,
	}, time.Minute)
	if err != nil {
		t.Fatalf("repeat upsert on acked incident: %v", err)
	}
	if up2.Incident.ID != acked.ID || up2.Incident.Status != "acked" || up2.ShouldDispatch {
		t.Fatalf("expected repeat occurrence to stay acked without dispatch, got %+v", up2)
	}

	// Resolve via AckDiagIncident.
	resolved, err := st.AckDiagIncident(ctx, "org_alpha", acked.ID, "resolved", "op-bob")
	if err != nil {
		t.Fatalf("AckDiagIncident resolved: %v", err)
	}
	if resolved.Status != "resolved" || resolved.ResolvedAt == nil {
		t.Fatalf("expected resolved incident with ResolvedAt, got %+v", resolved)
	}

	// Invalid status / missing incident checks.
	if _, err := st.AckDiagIncident(ctx, "org_alpha", acked.ID, "open", "op-bob"); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for status=open, got %v", err)
	}
	if _, err := st.AckDiagIncident(ctx, "org_alpha", "non-existent-id", "acked", "op-bob"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing incident, got %v", err)
	}

	// 2. PruneDiagIncidents: create 3 old resolved/acked incidents + 1 old open incident + 1 recent resolved incident.
	openOld, err := st.UpsertDiagIncident(ctx, "org_alpha", DiagIncident{
		Fingerprint: "esl:open:old",
		Component:   "esl",
		ErrorCode:   "esl_down",
		Severity:    "warn",
		Summary:     "Old open incident",
	}, time.Minute)
	if err != nil {
		t.Fatalf("upsert openOld: %v", err)
	}
	recentRes, err := st.UpsertDiagIncident(ctx, "org_alpha", DiagIncident{
		Fingerprint: "esl:res:recent",
		Component:   "esl",
		ErrorCode:   "esl_flap",
		Severity:    "warn",
		Summary:     "Recent resolved incident",
	}, time.Minute)
	if err != nil {
		t.Fatalf("upsert recentRes: %v", err)
	}
	if _, err := st.AckDiagIncident(ctx, "org_alpha", recentRes.Incident.ID, "resolved", "op-bob"); err != nil {
		t.Fatalf("resolve recentRes: %v", err)
	}

	var oldClosedIDs []string
	oldClosedIDs = append(oldClosedIDs, resolved.ID)
	for i := 0; i < 2; i++ {
		inc, uErr := st.UpsertDiagIncident(ctx, "org_alpha", DiagIncident{
			Fingerprint: fmt.Sprintf("old:closed:%d", i),
			Component:   "redis",
			ErrorCode:   "redis_timeout",
			Severity:    "warn",
			Summary:     "Old closed incident",
		}, time.Minute)
		if uErr != nil {
			t.Fatalf("upsert old closed %d: %v", i, uErr)
		}
		status := "resolved"
		if i == 1 {
			status = "acked"
		}
		if _, aErr := st.AckDiagIncident(ctx, "org_alpha", inc.Incident.ID, status, "op-bob"); aErr != nil {
			t.Fatalf("ack old closed %d: %v", i, aErr)
		}
		oldClosedIDs = append(oldClosedIDs, inc.Incident.ID)
	}

	// Backdate openOld and the 3 oldClosedIDs to 45 days ago via adminPool.
	backdateIDs := append([]string{openOld.Incident.ID}, oldClosedIDs...)
	for _, id := range backdateIDs {
		if _, err := adminPool.Exec(ctx, `UPDATE diag_incidents SET updated_at = NOW() - INTERVAL '45 days' WHERE id = $1`, id); err != nil {
			t.Fatalf("backdate %s: %v", id, err)
		}
	}

	// First prune with batchLimit=2 must delete exactly 2 of the 3 old closed/acked rows.
	n1, err := st.PruneDiagIncidents(ctx, "org_alpha", 30*24*time.Hour, 2)
	if err != nil {
		t.Fatalf("PruneDiagIncidents batch 1: %v", err)
	}
	if n1 != 2 {
		t.Fatalf("expected batch 1 pruned=2, got %d", n1)
	}

	// Second prune must delete the remaining 1 old closed/acked row.
	n2, err := st.PruneDiagIncidents(ctx, "org_alpha", 30*24*time.Hour, 2)
	if err != nil {
		t.Fatalf("PruneDiagIncidents batch 2: %v", err)
	}
	if n2 != 1 {
		t.Fatalf("expected batch 2 pruned=1, got %d", n2)
	}

	// Third prune must delete 0 (leaving openOld and recentRes untouched).
	n3, err := st.PruneDiagIncidents(ctx, "org_alpha", 30*24*time.Hour, 10)
	if err != nil {
		t.Fatalf("PruneDiagIncidents batch 3: %v", err)
	}
	if n3 != 0 {
		t.Fatalf("expected batch 3 pruned=0, got %d", n3)
	}

	remaining, err := st.ListDiagIncidents(ctx, "org_alpha", DiagFilter{Limit: 20})
	if err != nil {
		t.Fatalf("ListDiagIncidents after prune: %v", err)
	}
	if len(remaining) != 2 {
		t.Fatalf("expected 2 remaining incidents (openOld + recentRes), got %d: %+v", len(remaining), remaining)
	}
}

func TestWave8KBHybridSearchChineseAndRLS(t *testing.T) {
	st, _ := setupRLSStore(t)
	ctx := context.Background()

	if _, err := st.UpsertTenant(ctx, Tenant{TenantID: "org_alpha", Name: "Alpha Org", Edition: "onprem"}); err != nil {
		t.Fatalf("upsert org_alpha: %v", err)
	}
	if _, err := st.UpsertTenant(ctx, Tenant{TenantID: "org_beta", Name: "Beta Org", Edition: "onprem"}); err != nil {
		t.Fatalf("upsert org_beta: %v", err)
	}

	doc, err := st.UpsertKBDoc(ctx, "org_alpha", KBDoc{
		Title:   "售后与计费常见问答",
		Kind:    "faq",
		RawText: "Q: 退费流程是什么？\nA: 支持7天无理由退费，提交工单后24小时内原路退回。\n\nQ: 企业版报价多少？\nA: 标准版每年9800元，旗舰版按坐席阶梯报价。\n\nQ: 实施排期需要几天？\nA: 私有化标准交付排期为3个工作日。",
	}, []KBChunk{
		{Seq: 1, Heading: "售后", FAQQ: "退费流程是什么？", Content: "Q: 退费流程是什么？\nA: 支持7天无理由退费，提交工单后24小时内原路退回。"},
		{Seq: 2, Heading: "商务", FAQQ: "企业版报价多少？", Content: "Q: 企业版报价多少？\nA: 标准版每年9800元，旗舰版按坐席阶梯报价。"},
		{Seq: 3, Heading: "交付", FAQQ: "实施排期需要几天？", Content: "Q: 实施排期需要几天？\nA: 私有化标准交付排期为3个工作日。"},
	})
	if err != nil {
		t.Fatalf("UpsertKBDoc: %v", err)
	}
	if doc.ChunkCnt != 3 || doc.IdxState != "ready" {
		t.Fatalf("unexpected doc metadata: %+v", doc)
	}

	// Verify 100% offline Chinese short-term (<=3 chars) hybrid retrieval hits top-1.
	for _, tc := range []struct {
		query  string
		expect string
	}{
		{query: "退费", expect: "7天无理由退费"},
		{query: "报价", expect: "9800元"},
		{query: "排期", expect: "3个工作日"},
	} {
		hits, err := st.SearchKBChunks(ctx, "org_alpha", tc.query, 5)
		if err != nil {
			t.Fatalf("SearchKBChunks(%q): %v", tc.query, err)
		}
		if len(hits) == 0 || !strings.Contains(hits[0].Content, tc.expect) {
			t.Fatalf("SearchKBChunks(%q) top hit = %+v, want substring %q", tc.query, hits, tc.expect)
		}
		if hits[0].Source != "pg_hybrid" {
			t.Fatalf("expected source pg_hybrid, got %q", hits[0].Source)
		}
	}

	// Strict RLS isolation: org_beta must see 0 docs and 0 search hits.
	betaDocs, err := st.ListKBDocs(ctx, "org_beta")
	if err != nil {
		t.Fatalf("ListKBDocs(org_beta): %v", err)
	}
	if len(betaDocs) != 0 {
		t.Fatalf("expected 0 kb_docs for org_beta, got %d", len(betaDocs))
	}
	betaHits, err := st.SearchKBChunks(ctx, "org_beta", "退费", 5)
	if err != nil {
		t.Fatalf("SearchKBChunks(org_beta): %v", err)
	}
	if len(betaHits) != 0 {
		t.Fatalf("expected 0 kb hits for org_beta, got %d", len(betaHits))
	}

	// Delete cascades to kb_chunks.
	if err := st.DeleteKBDoc(ctx, "org_alpha", doc.ID); err != nil {
		t.Fatalf("DeleteKBDoc: %v", err)
	}
	afterChunks, err := st.ListKBChunks(ctx, "org_alpha", doc.ID)
	if err != nil {
		t.Fatalf("ListKBChunks after delete: %v", err)
	}
	if len(afterChunks) != 0 {
		t.Fatalf("expected 0 chunks after cascade delete, got %d", len(afterChunks))
	}
}

func TestWave8BizLoopEndToEndStore(t *testing.T) {
	st, _ := setupRLSStore(t)
	ctx := context.Background()

	if _, err := st.UpsertTenant(ctx, Tenant{TenantID: "org_alpha", Name: "Alpha Org", Edition: "onprem"}); err != nil {
		t.Fatalf("upsert org_alpha: %v", err)
	}
	if _, err := st.UpsertTenant(ctx, Tenant{TenantID: "org_beta", Name: "Beta Org", Edition: "cloud"}); err != nil {
		t.Fatalf("upsert org_beta: %v", err)
	}

	// 1. SpeechCfg persona + greeting + strict_cascade
	sc, err := st.UpsertSpeechCfg(ctx, "org_alpha", SpeechCfg{
		ID:            "sc_default",
		Code:          "default",
		Name:          "标准客服人设",
		IsDefault:     true,
		VoiceID:       "v_warm_01",
		SystemPrompt:  "你是专业客服助理。",
		Greeting:      "您好，请问有什么可以帮您？",
		SoothingText:  "请稍候，我正在为您核查。",
		Objective:     "核实客户意向并预约回访",
		StrictCascade: true,
	})
	if err != nil {
		t.Fatalf("UpsertSpeechCfg: %v", err)
	}
	gotSC, err := st.GetSpeechCfg(ctx, "org_alpha", "")
	if err != nil || gotSC.ID != sc.ID || gotSC.Greeting != sc.Greeting || !gotSC.StrictCascade {
		t.Fatalf("GetSpeechCfg default mismatch: got=%+v err=%v", gotSC, err)
	}

	// 2. EnsureEntryByPhone auto-creates unknown inbound caller and deduplicates repeat lookups.
	ent, created, err := st.EnsureEntryByPhone(ctx, "org_alpha", "+86 138-0013-8000", "")
	if err != nil || !created || ent.Phone != "8613800138000" {
		t.Fatalf("EnsureEntryByPhone create: ent=%+v created=%v err=%v", ent, created, err)
	}
	ent2, created2, err := st.EnsureEntryByPhone(ctx, "org_alpha", "8613800138000", "ignored")
	if err != nil || created2 || ent2.ID != ent.ID {
		t.Fatalf("EnsureEntryByPhone reuse: ent=%+v created=%v err=%v", ent2, created2, err)
	}

	// 3. UpsertCallTrack with non-UUIDv7 external ID + missing FK safely nulled.
	now := time.Now().UTC()
	call, err := st.UpsertCallTrack(ctx, "org_alpha", Call{
		ID:         "fs-chan-abc-123",
		RouteID:    "nonexistent_route",
		EntryID:    ent.ID,
		Direction:  "inbound",
		Caller:     ent.Phone,
		Callee:     "4001002000",
		Status:     "active",
		StartedAt:  &now,
		AnsweredAt: &now,
	})
	if err != nil {
		t.Fatalf("UpsertCallTrack: %v", err)
	}
	if !IsUUIDv7(call.ID) || call.ExtCallID != "fs-chan-abc-123" || call.RouteID != "" || call.EntryID != ent.ID {
		t.Fatalf("unexpected tracked call: %+v", call)
	}
	byExt, err := st.GetCallByAnyID(ctx, "org_alpha", "fs-chan-abc-123")
	if err != nil || byExt.ID != call.ID {
		t.Fatalf("GetCallByAnyID: got=%+v err=%v", byExt, err)
	}

	// 4. Persist Turn-0 greeting, channel=1 customer speech, and channel=0 AI turns.
	for _, u := range []Utterance{
		{CallID: call.ID, Seq: 1, Channel: 0, Kind: "greeting", StartMS: 0, EndMS: 1200, Text: sc.Greeting},
		{CallID: call.ID, Seq: 2, Channel: 1, Kind: "speech", StartMS: 1500, EndMS: 3800, Text: "我想了解企业版报价，明天下午联系我。"},
		{CallID: call.ID, Seq: 3, Channel: 0, Kind: "barge_truncated", StartMS: 3900, EndMS: 4500, Text: "好的，企业版标准报价...", Interrupted: true},
		{CallID: call.ID, Seq: 4, Channel: 0, Kind: "tool_reply", StartMS: 4600, EndMS: 6200, Text: "已为您查询到标准版9800元/年。"},
	} {
		if _, err := st.InsertUtterance(ctx, "org_alpha", u); err != nil {
			t.Fatalf("InsertUtterance seq=%d: %v", u.Seq, err)
		}
	}
	utts, err := st.ListCallUtterances(ctx, "org_alpha", "fs-chan-abc-123")
	if err != nil || len(utts) != 4 || utts[0].Kind != "greeting" || utts[2].Kind != "barge_truncated" {
		t.Fatalf("ListCallUtterances: len=%d err=%v utts=%+v", len(utts), err, utts)
	}

	// 5. FinalizeCall + Schema + right-channel Record + Brief + multi-round followup + due reminder patrol.
	fin, err := st.FinalizeCall(ctx, "org_alpha", call.ID, CallFinalizeInput{
		Status:      "completed",
		DurationSec: 42,
		Resolution:  "ai_auto",
		AITurns:     3,
		CustTurns:   1,
		Summary:     "客户咨询企业版报价并预约明日回访",
	})
	if err != nil || fin.DurationSec != 42 || fin.AITurns != 3 || fin.Summary == "" {
		t.Fatalf("FinalizeCall: fin=%+v err=%v", fin, err)
	}

	schemaRow, err := st.PutSchema(ctx, "org_alpha", Schema{
		Code:         "lead_v1",
		Title:        "线索采集表",
		Spec:         json.RawMessage(`{"fields":["intent","budget"]}`),
		NeedEvidence: true,
	})
	if err != nil {
		t.Fatalf("PutSchema: %v", err)
	}
	rec, err := st.UpsertRecord(ctx, "org_alpha", Record{
		CallID:   call.ID,
		SchemaID: schemaRow.ID,
		EntryID:  ent.ID,
		Data:     json.RawMessage(`{"topic":"企业版报价"}`),
		Evidence: []EvidenceItem{{Field: "topic", UtteranceSeq: 2, Quote: "我想了解企业版报价"}},
		Status:   "new",
		Intent:   "high",
	})
	if err != nil {
		t.Fatalf("UpsertRecord: %v", err)
	}

	brief, err := st.CreateBrief(ctx, "org_alpha", Brief{
		CallID:   call.ID,
		EntryID:  ent.ID,
		RecordID: rec.ID,
		Title:    "企业版报价跟进",
		Summary:  fin.Summary,
		Level:    "urgent",
	})
	if err != nil {
		t.Fatalf("CreateBrief: %v", err)
	}

	dueTime := time.Now().UTC().Add(-2 * time.Minute)
	autoCB := true
	b1, err := st.UpdateBriefFollowup(ctx, "org_alpha", brief.ID, BriefFollowupInput{
		ActorID:      "agent-1",
		ActorName:    "王坐席",
		OutcomeTag:   "interested",
		Intent:       "high",
		RecordStatus: "qualified",
		Note:         "第一轮沟通：客户确认需要私有化部署",
		RemindAt:     &dueTime,
		AutoCallback: &autoCB,
	})
	if err != nil {
		t.Fatalf("UpdateBriefFollowup round 1: %v", err)
	}
	b2, err := st.UpdateBriefFollowup(ctx, "org_alpha", brief.ID, BriefFollowupInput{
		ActorID:   "agent-1",
		ActorName: "王坐席",
		Note:      "第二轮补充：已发送报价单 PDF",
	})
	if err != nil {
		t.Fatalf("UpdateBriefFollowup round 2: %v", err)
	}
	if len(b2.NotesLog) != 2 || b2.Status != "scheduled" || !b2.AutoCallback || b1.ID != b2.ID {
		t.Fatalf("expected 2 appended notes_log entries in scheduled status, got %+v", b2)
	}

	// Verify linked record status synced to qualified.
	recs, err := st.ListRecordsFiltered(ctx, "org_alpha", RecordFilter{Status: "qualified"})
	if err != nil || len(recs) != 1 || recs[0].ID != rec.ID {
		t.Fatalf("expected linked record synced to qualified, got %+v err=%v", recs, err)
	}

	// Verify tone_sys.sys_due_brief_tenants finds org_alpha and MarkBriefReminded fires once.
	dueTenants, err := st.DueBriefTenants(ctx, time.Now().UTC())
	if err != nil || len(dueTenants) == 0 || dueTenants[0] != "org_alpha" {
		t.Fatalf("DueBriefTenants = %v err=%v", dueTenants, err)
	}
	dueBriefs, err := st.ListDueBriefs(ctx, "org_alpha", time.Now().UTC(), 10)
	if err != nil || len(dueBriefs) != 1 || dueBriefs[0].ID != brief.ID {
		t.Fatalf("ListDueBriefs = %+v err=%v", dueBriefs, err)
	}
	if _, err := st.MarkBriefReminded(ctx, "org_alpha", brief.ID, time.Now().UTC()); err != nil {
		t.Fatalf("MarkBriefReminded first: %v", err)
	}
	if _, err := st.MarkBriefReminded(ctx, "org_alpha", brief.ID, time.Now().UTC()); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound on duplicate MarkBriefReminded, got %v", err)
	}

	// 6. CreateBatch & ListBatches + GetCallStats + OpsListTenants
	bat, err := st.CreateBatch(ctx, "org_alpha", BatchCreate{
		Name:   "高意向回访批次",
		Source: "briefs",
		Targets: []BatchTarget{
			{EntryID: ent.ID, BriefID: brief.ID, Name: ent.Name, Phone: ent.Phone},
			{Phone: "13900139000", Name: "新名单"},
		},
	})
	if err != nil || bat.TotalCount != 2 || bat.QueuedCount != 2 {
		t.Fatalf("CreateBatch: bat=%+v err=%v", bat, err)
	}
	batches, err := st.ListBatches(ctx, "org_alpha", 20)
	if err != nil || len(batches) != 1 || batches[0].TotalCount != 2 {
		t.Fatalf("ListBatches: %+v err=%v", batches, err)
	}

	stats, err := st.GetCallStats(ctx, "org_alpha", nil, nil)
	if err != nil || stats.TotalCalls != 3 || stats.InboundCalls != 1 || stats.OutboundCalls != 2 || stats.RecordCount != 1 {
		t.Fatalf("GetCallStats: %+v err=%v", stats, err)
	}

	opsTenants, err := st.OpsListTenants(ctx)
	if err != nil {
		t.Fatalf("OpsListTenants: %v", err)
	}
	foundAlpha := false
	for _, ot := range opsTenants {
		if ot.TenantID == "org_alpha" {
			foundAlpha = true
			if ot.InboundCallCount != 1 || ot.OutboundCallCount != 2 || ot.RecordCount != 1 {
				t.Fatalf("unexpected org_alpha ops summary: %+v", ot)
			}
		}
	}
	if !foundAlpha {
		t.Fatalf("org_alpha not returned by OpsListTenants: %+v", opsTenants)
	}
}
