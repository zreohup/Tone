package store

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestCallLoopMigrationAndRLSInvariants(t *testing.T) {
	_, _ = setupRLSStore(t)
	ctx := context.Background()

	adminPool, err := pgxpool.New(ctx, strings.TrimSpace(os.Getenv("VOX_TEST_PG_DSN")))
	if err != nil {
		t.Fatalf("open admin pool: %v", err)
	}
	defer adminPool.Close()

	if err := Migrate(ctx, adminPool); err != nil {
		t.Fatalf("idempotent migrate: %v", err)
	}

	var migCnt, pubTables, rlsEnabled, rlsForced int
	if err := adminPool.QueryRow(ctx, `SELECT COUNT(*) FROM vox_parts.schema_migrations`).Scan(&migCnt); err != nil {
		t.Fatalf("count migrations: %v", err)
	}
	if migCnt != 10 {
		t.Fatalf("expected 10 migrations, got %d", migCnt)
	}
	if err := adminPool.QueryRow(ctx, `
		SELECT
			COUNT(*),
			COUNT(*) FILTER (WHERE relrowsecurity),
			COUNT(*) FILTER (WHERE relforcerowsecurity)
		FROM pg_catalog.pg_class c
		JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public' AND c.relkind IN ('r', 'p')
	`).Scan(&pubTables, &rlsEnabled, &rlsForced); err != nil {
		t.Fatalf("inspect rls tables: %v", err)
	}
	if pubTables != 23 || rlsEnabled != 23 || rlsForced != 23 {
		t.Fatalf("expected 23/23/23 RLS tables, got %d/%d/%d", pubTables, rlsEnabled, rlsForced)
	}

	var idxExists bool
	if err := adminPool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM pg_catalog.pg_indexes
			WHERE schemaname = 'public'
			  AND tablename = 'calls'
			  AND indexname = 'idx_calls_tenant_status'
		)
	`).Scan(&idxExists); err != nil || !idxExists {
		t.Fatalf("expected idx_calls_tenant_status on public.calls, got exists=%v err=%v", idxExists, err)
	}

	var (
		secDef    bool
		ownerName string
		canApp    bool
		canPub    bool
	)
	if err := adminPool.QueryRow(ctx, `
		SELECT
			p.prosecdef,
			pg_get_userbyid(p.proowner),
			has_function_privilege('vox_app', 'vox_sys.sys_queued_call_tenants()', 'EXECUTE'),
			has_function_privilege('public', 'vox_sys.sys_queued_call_tenants()', 'EXECUTE')
		FROM pg_catalog.pg_proc p
		JOIN pg_catalog.pg_namespace n ON n.oid = p.pronamespace
		WHERE n.nspname = 'vox_sys' AND p.proname = 'sys_queued_call_tenants'
	`).Scan(&secDef, &ownerName, &canApp, &canPub); err != nil {
		t.Fatalf("inspect sys_queued_call_tenants: %v", err)
	}
	if !secDef || ownerName != "vox_sys" || !canApp || canPub {
		t.Fatalf("unexpected sys_queued_call_tenants privileges: secDef=%v owner=%s canApp=%v canPub=%v", secDef, ownerName, canApp, canPub)
	}
}

func TestCallLoopBatchEnsureUpgradeAbortClaimAndDuty(t *testing.T) {
	st, _ := setupRLSStore(t)
	ctx := context.Background()
	rawID := NewUUIDv7()
	tid := "org_lp_" + rawID[len(rawID)-12:]

	if _, err := st.UpsertTenant(ctx, Tenant{
		TenantID: tid,
		Code:     tid,
		Name:     "回访闭环机构",
		Edition:  "cloud",
		Tier:     "pro",
		Status:   "active",
		Meta:     json.RawMessage(`{"duty_phones":["139-8888-7777"]}`),
	}); err != nil {
		t.Fatalf("upsert tenant: %v", err)
	}

	// 1. EnsureEntryByPhone + OptOut entry
	optOutEnt, err := st.UpsertEntry(ctx, tid, Entry{
		ID:     "ent_" + NewUUIDv7(),
		Name:   "退订客户",
		Phone:  "13800009999",
		OptOut: true,
	})
	if err != nil {
		t.Fatalf("upsert opt_out entry: %v", err)
	}

	inEnt, created, err := st.EnsureEntryByPhone(ctx, tid, "138-0000-1234", "来电客户")
	if err != nil || !created || !strings.HasPrefix(inEnt.ID, "ent_") || inEnt.Name != "来电客户-1234" {
		t.Fatalf("EnsureEntryByPhone first call: ent=%+v created=%v err=%v", inEnt, created, err)
	}
	inEnt2, created2, err := st.EnsureEntryByPhone(ctx, tid, "13800001234", "来电客户")
	if err != nil || created2 || inEnt2.ID != inEnt.ID {
		t.Fatalf("EnsureEntryByPhone dedup: ent=%+v created=%v err=%v", inEnt2, created2, err)
	}

	// 2. UpgradeEntryName: upgrades temp name, rejects invalid/temp, protects human-maintained real name
	if ok, err := st.UpgradeEntryName(ctx, tid, inEnt.ID, "外呼客户-1234"); err != nil || ok {
		t.Fatalf("expected temp prefix rejection, got ok=%v err=%v", ok, err)
	}
	if ok, err := st.UpgradeEntryName(ctx, tid, inEnt.ID, "李明"); err != nil || !ok {
		t.Fatalf("expected UpgradeEntryName to upgrade temp name, got ok=%v err=%v", ok, err)
	}
	if ok, err := st.UpgradeEntryName(ctx, tid, inEnt.ID, "王强"); err != nil || ok {
		t.Fatalf("expected human-maintained name to be protected, got ok=%v err=%v", ok, err)
	}
	reloaded, _, err := st.EnsureEntryByPhone(ctx, tid, "13800001234", "来电客户")
	if err != nil || reloaded.Name != "李明" {
		t.Fatalf("expected preserved name 李明, got %+v err=%v", reloaded, err)
	}

	// 3. CreateBatch single-tx: skips opt_out, auto-creates ent_* for new phone, merges variables, writes outbox
	bat, err := st.CreateBatch(ctx, tid, BatchCreate{
		Name:      "周四设备巡检回访",
		Source:    "phones",
		Variables: map[string]string{"campaign": "Q4巡检", "callback_reason": "默认回访"},
		Targets: []BatchTarget{
			{Phone: optOutEnt.Phone, Name: optOutEnt.Name},
			{Phone: "13900005678", Variables: map[string]string{"callback_reason": "核实周四下午设备巡检时间"}},
			{EntryID: inEnt.ID, Phone: "13800001234"},
		},
	})
	if err != nil {
		t.Fatalf("CreateBatch: %v", err)
	}
	if bat.TotalCount != 2 || bat.QueuedCount != 2 || bat.SkippedOptOut != 1 {
		t.Fatalf("unexpected batch counts: %+v", bat)
	}

	// Verify outbox call_queue row created atomically
	outboxItems, err := st.ClaimOutbox(ctx, tid, 10, 30*time.Second)
	if err != nil || len(outboxItems) != 1 {
		t.Fatalf("expected 1 outbox call_queue item, got %d err=%v", len(outboxItems), err)
	}
	if outboxItems[0].Topic != "call_queue" || outboxItems[0].DedupKey != "batch_q:"+bat.ID {
		t.Fatalf("unexpected outbox item: %+v", outboxItems[0])
	}
	var qPayload struct {
		BatchID string `json:"batch_id"`
		Targets []struct {
			CallID    string            `json:"call_id"`
			EntryID   string            `json:"entry_id"`
			Phone     string            `json:"phone"`
			Name      string            `json:"name"`
			Variables map[string]string `json:"variables"`
		} `json:"targets"`
	}
	if err := json.Unmarshal(outboxItems[0].Payload, &qPayload); err != nil {
		t.Fatalf("unmarshal outbox payload: %v", err)
	}
	if qPayload.BatchID != bat.ID || len(qPayload.Targets) != 2 {
		t.Fatalf("unexpected outbox payload: %+v", qPayload)
	}
	for _, tgt := range qPayload.Targets {
		if !strings.HasPrefix(tgt.EntryID, "ent_") || tgt.CallID == "" {
			t.Fatalf("expected non-empty ent_* and call_id on target: %+v", tgt)
		}
		if tgt.Phone == "13900005678" {
			if tgt.Name != "外呼客户-5678" || tgt.Variables["callback_reason"] != "核实周四下午设备巡检时间" || tgt.Variables["campaign"] != "Q4巡检" {
				t.Fatalf("unexpected new target payload: %+v", tgt)
			}
		}
	}

	// 4. QueuedCallTenants + ClaimQueuedCalls + SettleOutboundCall
	containsTenant := func(list []string, target string) bool {
		for _, item := range list {
			if item == target {
				return true
			}
		}
		return false
	}
	tenants, err := st.QueuedCallTenants(ctx)
	if err != nil || !containsTenant(tenants, tid) {
		t.Fatalf("QueuedCallTenants missing %s: %v err=%v", tid, tenants, err)
	}
	claimed, err := st.ClaimQueuedCalls(ctx, tid, 1)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("ClaimQueuedCalls(1): %+v err=%v", claimed, err)
	}
	if claimed[0].AttemptNo != 1 || !strings.HasPrefix(claimed[0].EntryID, "ent_") {
		t.Fatalf("unexpected claimed call: %+v", claimed[0])
	}
	if err := st.SettleOutboundCall(ctx, tid, claimed[0].CallID, "failed", "unanswered"); err != nil {
		t.Fatalf("SettleOutboundCall: %v", err)
	}

	// 5. AbortBatchCalls cancels remaining 1 queued call and marks batch aborted
	canceled, err := st.AbortBatchCalls(ctx, tid, bat.ID)
	if err != nil || canceled != 1 {
		t.Fatalf("AbortBatchCalls: canceled=%d err=%v", canceled, err)
	}
	tenantsAfter, err := st.QueuedCallTenants(ctx)
	if err != nil || containsTenant(tenantsAfter, tid) {
		t.Fatalf("expected %s absent from queued tenants after abort, got %v err=%v", tid, tenantsAfter, err)
	}
	batches, err := st.ListBatches(ctx, tid, 10)
	if err != nil || len(batches) != 1 || batches[0].Status != "aborted" || batches[0].QueuedCount != 0 {
		t.Fatalf("expected aborted batch with 0 queued, got %+v err=%v", batches, err)
	}

	// 6. EnqueueCallCompleted idempotency
	evPayload := json.RawMessage(`{"call_id":"` + claimed[0].CallID + `","resolution":"unanswered"}`)
	if err := st.EnqueueCallCompleted(ctx, tid, claimed[0].CallID, evPayload); err != nil {
		t.Fatalf("first EnqueueCallCompleted: %v", err)
	}
	if err := st.EnqueueCallCompleted(ctx, tid, claimed[0].CallID, evPayload); err != nil {
		t.Fatalf("second idempotent EnqueueCallCompleted: %v", err)
	}
	var doneCnt int
	if err := st.WithTx(ctx, tid, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT COUNT(*) FROM outbox WHERE tenant_id = $1 AND topic = 'call_completed'`, tid).Scan(&doneCnt)
	}); err != nil || doneCnt != 1 {
		t.Fatalf("expected 1 idempotent call_completed row, got %d err=%v", doneCnt, err)
	}

	// 7. IsDutyPhoneAllowed: admin user phone, route DID, tenant meta duty_phones allowed; agent/random blocked
	if _, err := st.CreateUser(ctx, tid, User{
		Login:  "13700001111",
		Name:   "值班主管",
		Role:   "supervisor",
		Status: "active",
	}); err != nil {
		t.Fatalf("create supervisor user: %v", err)
	}
	if _, err := st.CreateUser(ctx, tid, User{
		Login:  "13700002222",
		Name:   "普通坐席",
		Role:   "agent",
		Status: "active",
	}); err != nil {
		t.Fatalf("create agent user: %v", err)
	}
	if _, err := st.BindRoute(ctx, tid, Route{
		ID:        "rt_loop_1",
		Code:      "loop_did",
		Name:      "值班热线",
		Direction: "inbound",
		DID:       "010-6666-8888",
		Enabled:   true,
	}); err != nil {
		t.Fatalf("bind route: %v", err)
	}

	for _, tc := range []struct {
		phone string
		want  bool
	}{
		{"13700001111", true},   // active supervisor login phone
		{"13988887777", true},   // tenant meta duty_phones
		{"01066668888", true},   // enabled route DID
		{"13700002222", false},  // agent role is not duty admin/supervisor
		{"18899990000", false},  // arbitrary external phone blocked
		{"123", false},          // too short
	} {
		got, err := st.IsDutyPhoneAllowed(ctx, tid, tc.phone)
		if err != nil || got != tc.want {
			t.Fatalf("IsDutyPhoneAllowed(%q) = %v, err=%v; want %v", tc.phone, got, err, tc.want)
		}
	}
}
