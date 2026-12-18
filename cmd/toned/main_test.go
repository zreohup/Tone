package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"tone/internal/store"
)

func openMainTestPG(t *testing.T) *store.Store {
	dsn := strings.TrimSpace(os.Getenv("TONE_TEST_PG_DSN"))
	if dsn == "" {
		t.Skip("TONE_TEST_PG_DSN is not set; skipping PG brief patrol test")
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
	const roleName = "tone_main_test_app"
	const rolePass = "tone_main_test_secret_2026"
	if err := store.EnsureAppRole(ctx, adminPool, roleName, rolePass); err != nil {
		t.Fatalf("store.EnsureAppRole: %v", err)
	}
	parsedDSN, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse pg dsn: %v", err)
	}
	parsedDSN.User = url.UserPassword(roleName, rolePass)
	pg, err := store.Open(ctx, parsedDSN.String())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { pg.Close() })
	return pg
}

func TestRunDueBriefPatrolInheritsDeptAndPriority60PG(t *testing.T) {
	pg := openMainTestPG(t)
	ctx := context.Background()
	tid := "t_cb_" + store.NewUUIDv7()[24:]

	if _, err := pg.UpsertTenant(ctx, store.Tenant{
		TenantID: tid,
		Name:     "Callback Dept Test Tenant",
		Edition:  "onprem",
		GroupID:  "grp_cb_ops",
		Status:   "active",
	}); err != nil {
		t.Fatalf("UpsertTenant: %v", err)
	}

	for _, d := range []store.Dept{
		{ID: "dpt_vip", Code: "vip", Name: "贵宾专线部", Priority: 40, Enabled: true},
		{ID: "dpt_prev", Code: "prev", Name: "客户回访部", Priority: 25, Enabled: true},
		{ID: "dpt_route", Code: "route", Name: "渠道外呼部", Priority: 20, Enabled: true},
	} {
		if _, err := pg.UpsertDept(ctx, tid, d); err != nil {
			t.Fatalf("UpsertDept(%s): %v", d.ID, err)
		}
	}

	if _, err := pg.BindRoute(ctx, tid, store.Route{
		ID:        "rt_cb_route",
		Code:      "rt_cb_route",
		Name:      "渠道外呼专线",
		Direction: "outbound",
		DID:       "4009001100",
		DeptID:    "dpt_route",
		GroupID:   "grp_cb_ops",
		Enabled:   true,
	}); err != nil {
		t.Fatalf("BindRoute: %v", err)
	}

	now := time.Now().UTC()
	dueAt := now.Add(-2 * time.Minute)

	// Case 1: brief.DeptID is explicitly set to dpt_vip.
	callVIPID := store.NewUUIDv7()
	if _, err := pg.CreateCall(ctx, tid, store.Call{
		ID:        callVIPID,
		Direction: "inbound",
		Caller:    "13800138101",
		Callee:    "4009001100",
		Status:    "completed",
	}); err != nil {
		t.Fatalf("CreateCall(vip): %v", err)
	}
	if _, err := pg.SaveBrief(ctx, tid, store.Brief{
		ID:           "br_vip_" + store.NewUUIDv7()[24:],
		CallID:       callVIPID,
		DeptID:       "dpt_vip",
		Status:       "scheduled",
		Title:        "贵宾预约回拨",
		Summary:      "客户预约下午回电确认方案",
		LatestNote:   "请用贵宾专线人设回拨",
		RemindAt:     &dueAt,
		AutoCallback: true,
	}); err != nil {
		t.Fatalf("SaveBrief(vip): %v", err)
	}

	// Case 2: brief.DeptID is empty, falls back to prevCall.DeptID (dpt_prev).
	callPrevID := store.NewUUIDv7()
	if _, err := pg.CreateCall(ctx, tid, store.Call{
		ID:        callPrevID,
		DeptID:    "dpt_prev",
		Direction: "inbound",
		Caller:    "13800138102",
		Callee:    "4009001100",
		Status:    "completed",
	}); err != nil {
		t.Fatalf("CreateCall(prev): %v", err)
	}
	if _, err := pg.SaveBrief(ctx, tid, store.Brief{
		ID:           "br_prev_" + store.NewUUIDv7()[24:],
		CallID:       callPrevID,
		Status:       "scheduled",
		Title:        "原通话部门回拨",
		Summary:      "客户希望稍后再次联系",
		LatestNote:   "继承原话单部门",
		RemindAt:     &dueAt,
		AutoCallback: true,
	}); err != nil {
		t.Fatalf("SaveBrief(prev): %v", err)
	}

	// Case 3: brief.DeptID and prevCall.DeptID are empty, falls back to route.DeptID (dpt_route).
	callRouteID := store.NewUUIDv7()
	if _, err := pg.CreateCall(ctx, tid, store.Call{
		ID:        callRouteID,
		RouteID:   "rt_cb_route",
		Direction: "outbound",
		Caller:    "4009001100",
		Callee:    "13800138103",
		Status:    "no_answer",
	}); err != nil {
		t.Fatalf("CreateCall(route): %v", err)
	}
	if _, err := pg.SaveBrief(ctx, tid, store.Brief{
		ID:           "br_route_" + store.NewUUIDv7()[24:],
		CallID:       callRouteID,
		Status:       "scheduled",
		Title:        "路由部门兜底回拨",
		Summary:      "首呼未接，预约再次外呼",
		LatestNote:   "继承外呼路由归属部门",
		RemindAt:     &dueAt,
		AutoCallback: true,
	}); err != nil {
		t.Fatalf("SaveBrief(route): %v", err)
	}

	var logBuf bytes.Buffer
	rt := &Runtime{
		PGStore: pg,
		Logger:  NewLogger(&logBuf, slog.LevelInfo),
	}

	fired, err := rt.RunDueBriefPatrolOnce(ctx, now)
	if err != nil {
		t.Fatalf("RunDueBriefPatrolOnce: %v", err)
	}
	if fired < 3 {
		t.Fatalf("expected at least 3 fired briefs, got %d", fired)
	}

	calls, err := pg.ListCalls(ctx, tid, store.CallFilter{
		Direction: "outbound",
		Status:    "queued",
		Limit:     20,
	})
	if err != nil {
		t.Fatalf("ListCalls: %v", err)
	}

	byCallee := make(map[string]store.Call, len(calls))
	for _, c := range calls {
		byCallee[c.Callee] = c
	}

	want := map[string]string{
		"13800138101": "dpt_vip",
		"13800138102": "dpt_prev",
		"13800138103": "dpt_route",
	}
	for callee, wantDept := range want {
		got, ok := byCallee[callee]
		if !ok {
			t.Fatalf("missing queued outbound callback call for %s (got %d queued calls; logs: %s)", callee, len(calls), logBuf.String())
		}
		if got.DeptID != wantDept {
			t.Errorf("callee %s: dept_id = %q, want %q", callee, got.DeptID, wantDept)
		}
		wantQueue := "dept:" + wantDept
		if got.QueueKey != wantQueue {
			t.Errorf("callee %s: queue_key = %q, want %q", callee, got.QueueKey, wantQueue)
		}
		if got.Priority != 60 {
			t.Errorf("callee %s: priority = %d, want 60", callee, got.Priority)
		}
		var meta struct {
			Variables map[string]string `json:"variables"`
		}
		if err := json.Unmarshal(got.Meta, &meta); err != nil {
			t.Fatalf("callee %s: unmarshal meta %s: %v", callee, string(got.Meta), err)
		}
		if meta.Variables["dept_id"] != wantDept {
			t.Errorf("callee %s: meta.variables.dept_id = %q, want %q", callee, meta.Variables["dept_id"], wantDept)
		}
	}
}
