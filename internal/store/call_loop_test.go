package store

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestCallLoopMigrationAndRLSInvariants(t *testing.T) {
	_, _ = setupRLSStore(t)
	ctx := context.Background()

	adminPool, err := pgxpool.New(ctx, strings.TrimSpace(os.Getenv("TONE_TEST_PG_DSN")))
	if err != nil {
		t.Fatalf("open admin pool: %v", err)
	}
	defer adminPool.Close()

	if err := Migrate(ctx, adminPool); err != nil {
		t.Fatalf("idempotent migrate: %v", err)
	}

	var migCnt, pubTables, rlsEnabled, rlsForced int
	if err := adminPool.QueryRow(ctx, `SELECT COUNT(*) FROM tone_parts.schema_migrations`).Scan(&migCnt); err != nil {
		t.Fatalf("count migrations: %v", err)
	}
	if migCnt != 13 {
		t.Fatalf("expected 13 migrations, got %d", migCnt)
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
	if pubTables != 26 || rlsEnabled != 26 || rlsForced != 26 {
		t.Fatalf("expected 26/26/26 RLS tables, got %d/%d/%d", pubTables, rlsEnabled, rlsForced)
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
			has_function_privilege('tone_app', 'tone_sys.sys_queued_call_tenants()', 'EXECUTE'),
			has_function_privilege('public', 'tone_sys.sys_queued_call_tenants()', 'EXECUTE')
		FROM pg_catalog.pg_proc p
		JOIN pg_catalog.pg_namespace n ON n.oid = p.pronamespace
		WHERE n.nspname = 'tone_sys' AND p.proname = 'sys_queued_call_tenants'
	`).Scan(&secDef, &ownerName, &canApp, &canPub); err != nil {
		t.Fatalf("inspect sys_queued_call_tenants: %v", err)
	}
	if !secDef || ownerName != "tone_sys" || !canApp || canPub {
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

func TestEnqueueOutboundCallAndConcurrentClaimCAS(t *testing.T) {
	st, _ := setupRLSStore(t)
	ctx := context.Background()
	tid := "org_eq_" + NewUUIDv7()[24:]

	if _, err := st.UpsertTenant(ctx, Tenant{
		TenantID: tid,
		Code:     tid,
		Name:     "单事务外呼机构",
		Edition:  "cloud",
		Tier:     "pro",
		Status:   "active",
		Meta:     json.RawMessage(`{}`),
	}); err != nil {
		t.Fatalf("upsert tenant: %v", err)
	}

	trunkID := "trk_" + NewUUIDv7()[24:]
	if _, err := st.UpsertTrunk(ctx, tid, Trunk{
		ID:        trunkID,
		Name:      "外呼主中继",
		Mode:      "register",
		Host:      "10.0.0.10",
		Port:      5060,
		Transport: "udp",
		Callers:   []string{"01088886666"},
		CPSLimit:  5,
		MaxLines:  8,
		Enabled:   true,
	}); err != nil {
		t.Fatalf("upsert trunk: %v", err)
	}

	routeID := "rt_" + NewUUIDv7()[24:]
	if _, err := st.BindRoute(ctx, tid, Route{
		ID:            routeID,
		Code:          "out_default_" + NewUUIDv7()[24:],
		Name:          "默认外呼路由",
		Direction:     "outbound",
		DID:           "01088887777",
		TrunkID:       trunkID,
		Enabled:       true,
		MaxRetries:    3,
		RetryDelaySec: 600,
	}); err != nil {
		t.Fatalf("bind outbound route: %v", err)
	}

	optOutEnt, err := st.UpsertEntry(ctx, tid, Entry{
		ID:     "ent_" + NewUUIDv7(),
		Name:   "禁呼客户",
		Phone:  "13811110000",
		OptOut: true,
	})
	if err != nil {
		t.Fatalf("upsert opt_out entry: %v", err)
	}

	// 1. Opt-out customer is cleanly skipped without inserting call or outbox
	skipRes, err := st.EnqueueOutboundCall(ctx, tid, OutboundEnqueueReq{
		Phone:  "138-1111-0000",
		Reason: "回访确认",
	})
	if err != nil {
		t.Fatalf("EnqueueOutboundCall opt_out: %v", err)
	}
	if !skipRes.SkippedOptOut || skipRes.EntryID != optOutEnt.ID || skipRes.CallID != "" {
		t.Fatalf("expected skipped opt_out result, got %+v", skipRes)
	}
	var callCnt, outboxCnt int
	if err := st.WithTx(ctx, tid, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM calls WHERE tenant_id = $1`, tid).Scan(&callCnt); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT COUNT(*) FROM outbox WHERE tenant_id = $1`, tid).Scan(&outboxCnt)
	}); err != nil || callCnt != 0 || outboxCnt != 0 {
		t.Fatalf("expected 0 calls and 0 outbox after opt_out skip, got calls=%d outbox=%d err=%v", callCnt, outboxCnt, err)
	}

	// 2. Atomic single-tx enqueue creates entry + calls(queued, UUIDv7) + outbox(call_queue)
	res, err := st.EnqueueOutboundCall(ctx, tid, OutboundEnqueueReq{
		Phone:        "139-2222-3333",
		CustomerName: "赵敏",
		BatchID:      "bat_single_1",
		BriefID:      "brf_single_1",
		Reason:       "到期自动回访",
		AttemptNo:    2,
		Variables:    map[string]string{"order_no": "ORD-9001"},
	})
	if err != nil {
		t.Fatalf("EnqueueOutboundCall: %v", err)
	}
	if res.SkippedOptOut || !IsUUIDv7(res.CallID) || !strings.HasPrefix(res.EntryID, "ent_") {
		t.Fatalf("unexpected enqueue result: %+v", res)
	}
	if res.RouteID != routeID || res.TrunkID != trunkID || res.Caller != "01088887777" {
		t.Fatalf("expected auto-resolved route/trunk/caller, got %+v", res)
	}

	var (
		dbStatus    string
		dbDirection string
		dbAttemptNo int
		dbMetaRaw   string
	)
	if err := st.WithTx(ctx, tid, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT status, direction, attempt_no, meta::text
			FROM calls
			WHERE tenant_id = $1 AND id = $2
		`, tid, res.CallID).Scan(&dbStatus, &dbDirection, &dbAttemptNo, &dbMetaRaw)
	}); err != nil {
		t.Fatalf("query inserted call: %v", err)
	}
	if dbStatus != "queued" || dbDirection != "outbound" || dbAttemptNo != 2 {
		t.Fatalf("unexpected db call row: status=%s dir=%s attempt=%d", dbStatus, dbDirection, dbAttemptNo)
	}
	if !strings.Contains(dbMetaRaw, "ORD-9001") || !strings.Contains(dbMetaRaw, "brf_single_1") || !strings.Contains(dbMetaRaw, "到期自动回访") {
		t.Fatalf("expected call meta to contain variables/brief_id/reason, got %s", dbMetaRaw)
	}

	obItems, err := st.ClaimOutbox(ctx, tid, 10, 30*time.Second)
	if err != nil || len(obItems) != 1 {
		t.Fatalf("expected 1 outbox call_queue item, got %d err=%v", len(obItems), err)
	}
	if obItems[0].Topic != "call_queue" || obItems[0].DedupKey != "call_q:"+res.CallID {
		t.Fatalf("unexpected outbox record: %+v", obItems[0])
	}
	var obPayload struct {
		CallID    string            `json:"call_id"`
		Phone     string            `json:"phone"`
		EntryID   string            `json:"entry_id"`
		RouteID   string            `json:"route_id"`
		TrunkID   string            `json:"trunk_id"`
		Caller    string            `json:"caller"`
		BatchID   string            `json:"batch_id"`
		BriefID   string            `json:"brief_id"`
		AttemptNo int               `json:"attempt_no"`
		Reason    string            `json:"reason"`
		Variables map[string]string `json:"variables"`
	}
	if err := json.Unmarshal(obItems[0].Payload, &obPayload); err != nil {
		t.Fatalf("unmarshal outbox payload: %v", err)
	}
	if obPayload.CallID != res.CallID || obPayload.EntryID != res.EntryID || obPayload.RouteID != routeID ||
		obPayload.TrunkID != trunkID || obPayload.Caller != "01088887777" || obPayload.AttemptNo != 2 ||
		obPayload.BatchID != "bat_single_1" || obPayload.BriefID != "brf_single_1" ||
		obPayload.Reason != "到期自动回访" || obPayload.Variables["order_no"] != "ORD-9001" {
		t.Fatalf("unexpected outbox payload: %+v", obPayload)
	}

	// 3. Concurrent ClaimCallForDial (8 goroutines racing on the same call_id): exactly 1 winner
	const racers = 8
	startCh := make(chan struct{})
	var (
		wg      sync.WaitGroup
		wins    atomic.Int32
		errCnt  atomic.Int32
		lastErr atomic.Value
	)
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-startCh
			ok, cErr := st.ClaimCallForDial(ctx, tid, res.CallID)
			if cErr != nil {
				errCnt.Add(1)
				lastErr.Store(cErr)
				return
			}
			if ok {
				wins.Add(1)
			}
		}()
	}
	close(startCh)
	wg.Wait()

	if errCnt.Load() != 0 {
		t.Fatalf("ClaimCallForDial race errors=%d last=%v", errCnt.Load(), lastErr.Load())
	}
	if wins.Load() != 1 {
		t.Fatalf("expected exactly 1 CAS winner out of %d racers, got %d", racers, wins.Load())
	}

	if ok, err := st.ClaimCallForDial(ctx, tid, res.CallID); err != nil || ok {
		t.Fatalf("expected second ClaimCallForDial to return false, got ok=%v err=%v", ok, err)
	}
	if err := st.WithTx(ctx, tid, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT status FROM calls WHERE tenant_id = $1 AND id = $2`, tid, res.CallID).Scan(&dbStatus)
	}); err != nil || dbStatus != "dialing" {
		t.Fatalf("expected status=dialing after CAS claim, got %s err=%v", dbStatus, err)
	}
}

func TestRouteRetryPolicyRoundTripAndClamping(t *testing.T) {
	st, _ := setupRLSStore(t)
	ctx := context.Background()
	tid := "org_rt_" + NewUUIDv7()[24:]

	if _, err := st.UpsertTenant(ctx, Tenant{
		TenantID: tid,
		Code:     tid,
		Name:     "路由重试策略机构",
		Edition:  "cloud",
		Tier:     "pro",
		Status:   "active",
		Meta:     json.RawMessage(`{}`),
	}); err != nil {
		t.Fatalf("upsert tenant: %v", err)
	}

	cases := []struct {
		code       string
		inRetries  int
		inDelay    int
		wantRetry  int
		wantDelay  int
	}{
		{"rt_exact", 4, 1800, 4, 1800},
		{"rt_default", -1, 0, 2, 900},
		{"rt_clamp_hi", 9, 999999, 5, 86400},
		{"rt_zero_lo", 0, 15, 0, 60},
	}

	for _, tc := range cases {
		bound, err := st.BindRoute(ctx, tid, Route{
			ID:            tc.code + "_" + NewUUIDv7()[24:],
			Code:          tc.code,
			Name:          "路由-" + tc.code,
			Direction:     "outbound",
			DID:           "01060001000",
			Enabled:       true,
			MaxRetries:    tc.inRetries,
			RetryDelaySec: tc.inDelay,
		})
		if err != nil {
			t.Fatalf("BindRoute(%s): %v", tc.code, err)
		}
		if bound.MaxRetries != tc.wantRetry || bound.RetryDelaySec != tc.wantDelay {
			t.Fatalf("BindRoute(%s) got (%d,%d), want (%d,%d)", tc.code, bound.MaxRetries, bound.RetryDelaySec, tc.wantRetry, tc.wantDelay)
		}

		got, err := st.GetRoute(ctx, tid, bound.ID)
		if err != nil {
			t.Fatalf("GetRoute(%s): %v", tc.code, err)
		}
		if got.MaxRetries != tc.wantRetry || got.RetryDelaySec != tc.wantDelay {
			t.Fatalf("GetRoute(%s) got (%d,%d), want (%d,%d)", tc.code, got.MaxRetries, got.RetryDelaySec, tc.wantRetry, tc.wantDelay)
		}
	}

	listPlain, err := st.ListRoutes(ctx, tid)
	if err != nil || len(listPlain) != len(cases) {
		t.Fatalf("ListRoutes: len=%d err=%v", len(listPlain), err)
	}
	listRich, err := st.ListRoutesRich(ctx, tid)
	if err != nil || len(listRich) != len(cases) {
		t.Fatalf("ListRoutesRich: len=%d err=%v", len(listRich), err)
	}

	wantByCode := map[string][2]int{
		"rt_exact":    {4, 1800},
		"rt_default":  {2, 900},
		"rt_clamp_hi": {5, 86400},
		"rt_zero_lo":  {0, 60},
	}
	for _, r := range listPlain {
		want := wantByCode[r.Code]
		if r.MaxRetries != want[0] || r.RetryDelaySec != want[1] {
			t.Fatalf("ListRoutes(%s) got (%d,%d), want (%d,%d)", r.Code, r.MaxRetries, r.RetryDelaySec, want[0], want[1])
		}
	}
	for _, r := range listRich {
		want := wantByCode[r.Code]
		if r.MaxRetries != want[0] || r.RetryDelaySec != want[1] {
			t.Fatalf("ListRoutesRich(%s) got (%d,%d), want (%d,%d)", r.Code, r.MaxRetries, r.RetryDelaySec, want[0], want[1])
		}
	}
}

func TestGetCallStatsSQLAggregationOver1000Rows(t *testing.T) {
	st, _ := setupRLSStore(t)
	ctx := context.Background()
	tid := "org_st_" + NewUUIDv7()[24:]

	if _, err := st.UpsertTenant(ctx, Tenant{
		TenantID: tid,
		Code:     tid,
		Name:     "千单聚合机构",
		Edition:  "cloud",
		Tier:     "pro",
		Status:   "active",
		Meta:     json.RawMessage(`{}`),
	}); err != nil {
		t.Fatalf("upsert tenant: %v", err)
	}

	const (
		nQueued          = 300
		nDialing         = 200
		nCanceled        = 150
		nUnanswered      = 250
		nFailedBlankRes  = 50
		nCompleted       = 100
		totalRows        = nQueued + nDialing + nCanceled + nUnanswered + nFailedBlankRes + nCompleted
	)

	ids := make([]string, 0, totalRows)
	statuses := make([]string, 0, totalRows)
	resolutions := make([]string, 0, totalRows)
	durations := make([]int32, 0, totalRows)

	appendBatch := func(n int, status, resolution string, dur int32) {
		for i := 0; i < n; i++ {
			ids = append(ids, NewUUIDv7())
			statuses = append(statuses, status)
			resolutions = append(resolutions, resolution)
			durations = append(durations, dur)
		}
	}
	appendBatch(nQueued, "queued", "ai_auto", 0)
	appendBatch(nDialing, "dialing", "ai_auto", 0)
	appendBatch(nCanceled, "canceled", "failed", 0)
	appendBatch(nUnanswered, "failed", "unanswered", 0)
	appendBatch(nFailedBlankRes, "failed", "", 0)
	appendBatch(nCompleted, "completed", "ai_auto", 42)

	if err := st.WithTx(ctx, tid, func(tx pgx.Tx) error {
		_, iErr := tx.Exec(ctx, `
			INSERT INTO public.calls (
				tenant_id, id, direction, caller, callee, status, resolution, duration_sec, meta, wm_tag32, gate_state
			)
			SELECT $1, u.id, 'outbound', '01099990000', '13900001111', u.status, u.resolution, u.dur, '{}'::jsonb, 0, 'open'
			FROM unnest($2::text[], $3::text[], $4::text[], $5::int[]) AS u(id, status, resolution, dur)
		`, tid, ids, statuses, resolutions, durations)
		return iErr
	}); err != nil {
		t.Fatalf("bulk insert %d calls: %v", totalRows, err)
	}

	stats, err := st.GetCallStats(ctx, tid, nil, nil)
	if err != nil {
		t.Fatalf("GetCallStats: %v", err)
	}
	if stats.TotalCalls != totalRows {
		t.Fatalf("TotalCalls = %d, want %d", stats.TotalCalls, totalRows)
	}
	if stats.QueuedCalls != nQueued {
		t.Fatalf("QueuedCalls = %d, want %d", stats.QueuedCalls, nQueued)
	}
	if stats.DialingCalls != nDialing {
		t.Fatalf("DialingCalls = %d, want %d", stats.DialingCalls, nDialing)
	}
	if stats.CanceledCalls != nCanceled {
		t.Fatalf("CanceledCalls = %d, want %d", stats.CanceledCalls, nCanceled)
	}
	if stats.UnansweredCalls != nUnanswered+nFailedBlankRes {
		t.Fatalf("UnansweredCalls = %d, want %d", stats.UnansweredCalls, nUnanswered+nFailedBlankRes)
	}
	if stats.AnsweredCalls != nCompleted {
		t.Fatalf("AnsweredCalls = %d, want %d", stats.AnsweredCalls, nCompleted)
	}
}
