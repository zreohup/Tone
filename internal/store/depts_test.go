package store

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestDeptQueuesMigration24TablesForcedRLS(t *testing.T) {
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
		t.Fatalf("inspect public RLS tables: %v", err)
	}
	if pubTables != 26 || rlsEnabled != 26 || rlsForced != 26 {
		t.Fatalf("expected 26/26/26 forced RLS tables, got %d/%d/%d", pubTables, rlsEnabled, rlsForced)
	}

	for _, idx := range []struct {
		table string
		name  string
	}{
		{"depts", "idx_depts_tenant_enabled"},
		{"calls", "idx_calls_tenant_queue"},
	} {
		var exists bool
		if err := adminPool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM pg_catalog.pg_indexes
				WHERE schemaname = 'public' AND tablename = $1 AND indexname = $2
			)
		`, idx.table, idx.name).Scan(&exists); err != nil || !exists {
			t.Fatalf("expected index %s on %s, got exists=%v err=%v", idx.name, idx.table, exists, err)
		}
	}

	var canDML bool
	if err := adminPool.QueryRow(ctx, `
		SELECT has_table_privilege('tone_app', 'public.depts', 'SELECT, INSERT, UPDATE, DELETE')
	`).Scan(&canDML); err != nil || !canDML {
		t.Fatalf("expected tone_app DML privileges on public.depts, got %v err=%v", canDML, err)
	}
}

func TestDeptCRUDIsolationDefaultAndInUse(t *testing.T) {
	st, _ := setupRLSStore(t)
	ctx := context.Background()

	suf := NewUUIDv7()[24:]
	tidA := "t_dqa_" + suf
	tidB := "t_dqb_" + suf

	for _, tid := range []string{tidA, tidB} {
		if _, err := st.UpsertTenant(ctx, Tenant{
			TenantID: tid,
			Code:     tid,
			Name:     "Org " + tid,
			Edition:  "cloud",
			Tier:     "pro",
			Status:   "active",
		}); err != nil {
			t.Fatalf("upsert tenant %s: %v", tid, err)
		}
	}

	// 1. EnsureDefaultDept is idempotent and creates expected defaults.
	def1, err := st.EnsureDefaultDept(ctx, tidA)
	if err != nil {
		t.Fatalf("EnsureDefaultDept first: %v", err)
	}
	if def1.Code != "default" || def1.Name != "默认总台" || def1.SeatName != "值班专员" || def1.SeatRole != "接待专员" {
		t.Fatalf("unexpected default dept: %+v", def1)
	}
	def2, err := st.EnsureDefaultDept(ctx, tidA)
	if err != nil {
		t.Fatalf("EnsureDefaultDept second: %v", err)
	}
	if def2.ID != def1.ID {
		t.Fatalf("EnsureDefaultDept not idempotent: %q vs %q", def1.ID, def2.ID)
	}

	// 2. UpsertDept, GetDept, ListDepts round-trip.
	afterSales, err := st.UpsertDept(ctx, tidA, Dept{
		Code:        "after_sales",
		Name:        "售后保障部",
		SeatName:    "林悦",
		SeatRole:    "售后专员",
		Persona:     "沉稳耐心，先核实单号再处理诉求",
		Greeting:    "您好，这里是售后保障部林悦，请问有什么可以帮您？",
		DialectMode: "match_dialect",
		Hotwords:    []string{"退换货", "质保期"},
		AmbientKind: "hall_soft",
		AmbientDB:   -38,
		KBID:        "kb_as",
		GroupID:     "grp_as",
		IMPolicy:    "urgent_only",
		MaxInbound:  6,
		MaxOutbound: 12,
		Priority:    50,
		Enabled:     true,
	})
	if err != nil {
		t.Fatalf("UpsertDept after_sales: %v", err)
	}
	if afterSales.ID == "" || afterSales.AmbientDB != -38 || len(afterSales.Hotwords) != 2 || afterSales.Priority != 50 {
		t.Fatalf("unexpected after_sales dept: %+v", afterSales)
	}

	gotByID, err := st.GetDept(ctx, tidA, afterSales.ID)
	if err != nil || gotByID.Code != "after_sales" || gotByID.SeatName != "林悦" {
		t.Fatalf("GetDept by id failed: %+v err=%v", gotByID, err)
	}
	gotByCode, err := st.GetDept(ctx, tidA, "after_sales")
	if err != nil || gotByCode.ID != afterSales.ID {
		t.Fatalf("GetDept by code failed: %+v err=%v", gotByCode, err)
	}

	listed, err := st.ListDepts(ctx, tidA)
	if err != nil || len(listed) != 2 {
		t.Fatalf("expected 2 depts for tidA, got %d err=%v", len(listed), err)
	}
	if listed[0].Code != "after_sales" || listed[1].Code != "default" {
		t.Fatalf("expected priority DESC ordering, got %q then %q", listed[0].Code, listed[1].Code)
	}

	// 3. Cross-tenant RLS isolation on depts.
	if _, err := st.GetDept(ctx, tidB, afterSales.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for cross-tenant GetDept, got %v", err)
	}
	listedB, err := st.ListDepts(ctx, tidB)
	if err != nil || len(listedB) != 0 {
		t.Fatalf("expected 0 depts for tidB, got %d err=%v", len(listedB), err)
	}
	if err := st.DeleteDept(ctx, tidB, afterSales.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for cross-tenant DeleteDept, got %v", err)
	}

	// 4. DeleteDept returns ErrDeptInUse (409) when bound to an enabled route.
	boundRoute, err := st.BindRoute(ctx, tidA, Route{
		Code:      "rt_as_" + suf,
		Name:      "售后专线",
		Direction: "inbound",
		DID:       "4008009901",
		DeptID:    afterSales.ID,
		Enabled:   true,
	})
	if err != nil {
		t.Fatalf("BindRoute with dept_id: %v", err)
	}
	delErr := st.DeleteDept(ctx, tidA, afterSales.ID)
	if !errors.Is(delErr, ErrDeptInUse) {
		t.Fatalf("expected ErrDeptInUse when enabled route bound, got %v", delErr)
	}
	var inUse *DeptInUseError
	if !errors.As(delErr, &inUse) || len(inUse.Routes) != 1 || inUse.Routes[0] != "售后专线" {
		t.Fatalf("expected DeptInUseError with route name 售后专线, got %v", delErr)
	}
	if !strings.Contains(delErr.Error(), "售后专线") {
		t.Fatalf("expected Chinese error message containing route name, got %q", delErr.Error())
	}

	// Disable the route, then DeleteDept succeeds.
	boundRoute.Enabled = false
	if _, err := st.BindRoute(ctx, tidA, boundRoute); err != nil {
		t.Fatalf("disable route: %v", err)
	}
	if err := st.DeleteDept(ctx, tidA, afterSales.ID); err != nil {
		t.Fatalf("DeleteDept after disabling route failed: %v", err)
	}

	// Deleting built-in default dept is rejected.
	if err := st.DeleteDept(ctx, tidA, "default"); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument when deleting default dept, got %v", err)
	}
}

func TestTrunkInboundResvRouteDeptAndPriorityClaim(t *testing.T) {
	st, _ := setupRLSStore(t)
	ctx := context.Background()

	suf := NewUUIDv7()[24:]
	tid := "t_dqp_" + suf
	if _, err := st.UpsertTenant(ctx, Tenant{
		TenantID: tid,
		Code:     tid,
		Name:     "Queue Org",
		Edition:  "cloud",
		Tier:     "pro",
		Status:   "active",
	}); err != nil {
		t.Fatalf("upsert tenant: %v", err)
	}

	dept, err := st.UpsertDept(ctx, tid, Dept{
		Code:        "vip_cb",
		Name:        "重点回访部",
		SeatName:    "陈晨",
		SeatRole:    "回访专员",
		MaxOutbound: 6,
		Priority:    25,
		Enabled:     true,
	})
	if err != nil {
		t.Fatalf("UpsertDept: %v", err)
	}

	// 1. Trunk inbound_resv round-trip through UpsertTrunk, GetTrunk, ListTrunks.
	trk, err := st.UpsertTrunk(ctx, tid, Trunk{
		ID:          "trk_" + suf,
		Name:        "主中继",
		Mode:        "register",
		Host:        "10.10.0.1",
		Port:        5060,
		Transport:   "udp",
		Callers:     []string{"01088880001"},
		MaxLines:    20,
		InboundResv: 6,
		Enabled:     true,
	})
	if err != nil {
		t.Fatalf("UpsertTrunk: %v", err)
	}
	if trk.InboundResv != 6 {
		t.Fatalf("expected UpsertTrunk InboundResv=6, got %d", trk.InboundResv)
	}
	gotTrk, err := st.GetTrunk(ctx, tid, trk.ID)
	if err != nil || gotTrk.InboundResv != 6 {
		t.Fatalf("GetTrunk InboundResv=6 failed: got %d err=%v", gotTrk.InboundResv, err)
	}
	trks, err := st.ListTrunks(ctx, tid)
	if err != nil || len(trks) != 1 || trks[0].InboundResv != 6 {
		t.Fatalf("ListTrunks InboundResv=6 failed: %+v err=%v", trks, err)
	}

	// 2. Route dept_id round-trip through BindRoute, GetRoute, ListRoutes, ListRoutesRich.
	rt, err := st.BindRoute(ctx, tid, Route{
		Code:      "rt_out_" + suf,
		Name:      "重点外呼路由",
		Direction: "outbound",
		DID:       "01088880001",
		TrunkID:   trk.ID,
		DeptID:    dept.ID,
		Enabled:   true,
	})
	if err != nil || rt.DeptID != dept.ID {
		t.Fatalf("BindRoute dept_id failed: %+v err=%v", rt, err)
	}
	gotRt, err := st.GetRoute(ctx, tid, rt.ID)
	if err != nil || gotRt.DeptID != dept.ID {
		t.Fatalf("GetRoute dept_id failed: %+v err=%v", gotRt, err)
	}
	rts, err := st.ListRoutes(ctx, tid)
	if err != nil || len(rts) != 1 || rts[0].DeptID != dept.ID {
		t.Fatalf("ListRoutes dept_id failed: %+v err=%v", rts, err)
	}
	richRts, err := st.ListRoutesRich(ctx, tid)
	if err != nil || len(richRts) != 1 || richRts[0].DeptID != dept.ID {
		t.Fatalf("ListRoutesRich dept_id failed: %+v err=%v", richRts, err)
	}

	// 3. Enqueue calls with priorities 10 (batch), 30 (normal), 60 (due callback), 90 (IM urgent).
	batch, err := st.CreateBatch(ctx, tid, BatchCreate{
		Name:     "常规批次",
		Source:   "phones",
		RouteID:  rt.ID,
		TrunkID:  trk.ID,
		Priority: 10,
		Targets:  []BatchTarget{{Name: "甲客户", Phone: "13900000001"}},
	})
	if err != nil || batch.DeptID != dept.ID || batch.Priority != 10 {
		t.Fatalf("CreateBatch failed: %+v err=%v", batch, err)
	}

	res30, err := st.EnqueueOutboundCall(ctx, tid, OutboundEnqueueReq{
		Phone:        "13900000002",
		CustomerName: "乙客户",
		RouteID:      rt.ID,
		Priority:     30,
	})
	if err != nil || res30.DeptID != dept.ID || res30.Priority != 30 || res30.QueueKey != "dept:"+dept.ID {
		t.Fatalf("EnqueueOutboundCall p30 failed: %+v err=%v", res30, err)
	}

	res90, err := st.EnqueueOutboundCall(ctx, tid, OutboundEnqueueReq{
		Phone:        "13900000004",
		CustomerName: "丁客户",
		RouteID:      rt.ID,
		QueueKey:     "urgent:" + dept.ID,
		Priority:     90,
	})
	if err != nil || res90.Priority != 90 || res90.QueueKey != "urgent:"+dept.ID {
		t.Fatalf("EnqueueOutboundCall p90 failed: %+v err=%v", res90, err)
	}

	res60, err := st.EnqueueOutboundCall(ctx, tid, OutboundEnqueueReq{
		Phone:        "13900000003",
		CustomerName: "丙客户",
		RouteID:      rt.ID,
		Priority:     60,
	})
	if err != nil || res60.Priority != 60 {
		t.Fatalf("EnqueueOutboundCall p60 failed: %+v err=%v", res60, err)
	}

	// Verify GetCallByAnyID and Brief dept_id round-trip.
	gotCall, err := st.GetCallByAnyID(ctx, tid, res90.CallID)
	if err != nil || gotCall.DeptID != dept.ID || gotCall.QueueKey != "urgent:"+dept.ID || gotCall.Priority != 90 {
		t.Fatalf("GetCallByAnyID queue metadata mismatch: %+v err=%v", gotCall, err)
	}
	brf, err := st.CreateBrief(ctx, tid, Brief{
		CallID:  res90.CallID,
		EntryID: res90.EntryID,
		DeptID:  dept.ID,
		Title:   "回访跟进",
		Summary: "客户确认预约时间",
		Level:   "warn",
	})
	if err != nil || brf.DeptID != dept.ID {
		t.Fatalf("CreateBrief dept_id failed: %+v err=%v", brf, err)
	}
	brfs, err := st.ListBriefs(ctx, tid, "")
	if err != nil || len(brfs) != 1 || brfs[0].DeptID != dept.ID {
		t.Fatalf("ListBriefs dept_id failed: %+v err=%v", brfs, err)
	}

	// 4. ClaimQueuedCalls must return items ordered strictly by priority DESC, created_at ASC.
	claimed, err := st.ClaimQueuedCalls(ctx, tid, 10)
	if err != nil {
		t.Fatalf("ClaimQueuedCalls: %v", err)
	}
	if len(claimed) != 4 {
		t.Fatalf("expected 4 claimed calls, got %d", len(claimed))
	}
	wantPrios := []int{90, 60, 30, 10}
	for i, want := range wantPrios {
		if claimed[i].Priority != want {
			t.Fatalf("claimed[%d].Priority = %d, want %d (full=%+v)", i, claimed[i].Priority, want, claimed)
		}
		if claimed[i].DeptID != dept.ID {
			t.Fatalf("claimed[%d].DeptID = %q, want %q", i, claimed[i].DeptID, dept.ID)
		}
		if claimed[i].QueueKey == "" {
			t.Fatalf("claimed[%d].QueueKey is empty", i)
		}
	}
}
