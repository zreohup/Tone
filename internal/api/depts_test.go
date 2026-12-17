package api

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"vox/internal/outbox"
	"vox/internal/seal"
	"vox/internal/store"
	"vox/internal/trunk"
)

type testQueueLive struct {
	mu           sync.Mutex
	trunkCounts  map[string][3]int
	queueStats   []trunk.QueueStat
	activeByTID  map[string][]LiveCallSnapshot
	pausedKeys   map[string]bool
	pauseCalls   []string
	resumeCalls  []string
}

func newTestQueueLive() *testQueueLive {
	return &testQueueLive{
		trunkCounts: make(map[string][3]int),
		activeByTID: make(map[string][]LiveCallSnapshot),
		pausedKeys:  make(map[string]bool),
	}
}

func (f *testQueueLive) TrunkActiveCounts(_ context.Context, trunkID string) (total, inbound, outbound int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.trunkCounts[trunkID]
	return c[0], c[1], c[2]
}

func (f *testQueueLive) QueueSnapshots() []trunk.QueueStat {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]trunk.QueueStat, len(f.queueStats))
	for i, q := range f.queueStats {
		q.Paused = f.pausedKeys[q.QueueKey]
		out[i] = q
	}
	return out
}

func (f *testQueueLive) PauseQueue(queueKey string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pausedKeys[queueKey] = true
	f.pauseCalls = append(f.pauseCalls, queueKey)
}

func (f *testQueueLive) ResumeQueue(queueKey string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pausedKeys[queueKey] = false
	f.resumeCalls = append(f.resumeCalls, queueKey)
}

func (f *testQueueLive) ActiveCallsSnapshot(tenantID string) []LiveCallSnapshot {
	f.mu.Lock()
	defer f.mu.Unlock()
	src := f.activeByTID[tenantID]
	out := make([]LiveCallSnapshot, len(src))
	copy(out, src)
	return out
}

func TestDeptsCRUDConflictAndAudits(t *testing.T) {
	t.Setenv("VOX_SEAL_KEY_FILE", filepath.Join(t.TempDir(), "seal_secret"))
	st := openBizTestStore(t)
	ctx := context.Background()

	vault, err := seal.EnsureOrLoadVault(filepath.Join(t.TempDir(), "seal_secret"))
	if err != nil {
		t.Fatalf("EnsureOrLoadVault: %v", err)
	}
	kv := NewMemKV(time.Now)
	p, err := NewPortal(Config{
		Edition: EditionOnPrem,
		Vault:   vault,
		Store:   st,
		KV:      kv,
	})
	if err != nil {
		t.Fatalf("NewPortal: %v", err)
	}
	defer p.Hub().Close()

	suffix := store.NewUUIDv7()[24:]
	tid := "t_dqcrud_" + suffix
	pwdHash, _ := p.auth.HashPassword("StrongPass#2026")
	login := "adm_" + suffix
	if _, err := st.ProvisionTenant(ctx, "init_dqcrud", store.Tenant{
		TenantID: tid,
		Code:     "dqcrud_" + suffix,
		Name:     "组织_" + suffix,
		Edition:  EditionOnPrem,
		Tier:     "standard",
		Status:   "active",
	}, login, "Admin", pwdHash); err != nil {
		t.Fatalf("ProvisionTenant: %v", err)
	}
	if _, err := st.TopupTenant(ctx, tid, 1_000_000_000); err != nil {
		t.Fatalf("TopupTenant: %v", err)
	}
	users, err := st.ListUsers(ctx, tid, store.UserFilter{Limit: 10})
	if err != nil || len(users) == 0 {
		t.Fatalf("ListUsers: %v (len=%d)", err, len(users))
	}
	u := users[0]
	mustChange := false
	if _, err := st.UpdateUser(ctx, tid, store.UserPatch{ID: u.ID, MustChangePwd: &mustChange}); err != nil {
		t.Fatalf("clear must_change_pwd: %v", err)
	}
	priv, pubDER, pubB64, fp := genDeviceKeypair(t)
	chSig := signChallengeDER(t, priv, "dqcrud_"+suffix+"|"+u.Login+"|"+fp)
	rrLogin := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/auth/login", "", nil, "", map[string]any{
		"tenant_code":        "dqcrud_" + suffix,
		"login":              u.Login,
		"password":           "StrongPass#2026",
		"client_mode":        "web_session",
		"device_pub_der_b64": pubB64,
		"fp_sha256_hex":      fp,
		"challenge_sig_b64":  chSig,
	}, nil)
	if rrLogin.Code != http.StatusOK {
		t.Fatalf("web_session login status=%d body=%s", rrLogin.Code, rrLogin.Body.String())
	}
	var loginResp struct {
		AccessToken string `json:"access_token"`
		DeviceID    string `json:"device_id"`
	}
	if err := json.Unmarshal(rrLogin.Body.Bytes(), &loginResp); err != nil {
		t.Fatalf("unmarshal login: %v", err)
	}
	toks := struct{ AccessToken string }{AccessToken: loginResp.AccessToken}
	connID := "ws_test_" + suffix
	if cl, cErr := p.auth.VerifyJWT(ctx, toks.AccessToken); cErr == nil {
		_ = kv.Set(ctx, "vox:wss_grace:"+cl.TID+":"+cl.UID+":"+cl.DID, connID+"|", 60*time.Second)
		_ = kv.Set(ctx, "vox:devpub:"+cl.TID+":"+cl.DID, base64.StdEncoding.EncodeToString(pubDER), time.Hour)
	}

	// 1. GET /api/v1/depts ensures default dept exists.
	rrList := doJSONReq(t, p.Handler(), http.MethodGet, "/api/v1/depts", toks.AccessToken, priv, connID, nil, nil)
	if rrList.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/depts status=%d body=%s", rrList.Code, rrList.Body.String())
	}
	var listResp struct {
		Depts []store.Dept `json:"depts"`
	}
	if err := json.Unmarshal(rrList.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("unmarshal depts: %v", err)
	}
	if len(listResp.Depts) != 1 || listResp.Depts[0].Code != "default" {
		t.Fatalf("expected default dept ensured, got %+v", listResp.Depts)
	}

	// 2. Validation failures on POST /api/v1/depts.
	badCases := []map[string]any{
		{"code": "bad1", "name": "Bad1", "dialect_mode": "unknown"},
		{"code": "bad2", "name": "Bad2", "ambient_kind": "rain"},
		{"code": "bad3", "name": "Bad3", "ambient_db": -10},
		{"code": "bad4", "name": "Bad4", "im_policy": "never"},
		{"code": "bad5", "name": "Bad5", "priority": 101},
	}
	for _, bc := range badCases {
		rrBad := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/depts", toks.AccessToken, priv, connID, bc, nil)
		if rrBad.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for %v, got %d body=%s", bc, rrBad.Code, rrBad.Body.String())
		}
	}

	// 3. POST /api/v1/depts creates department and writes dept.upsert audit.
	rrCreate := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/depts", toks.AccessToken, priv, connID, map[string]any{
		"code":         "cb_" + suffix,
		"name":         "客户回访部",
		"seat_name":    "林悦",
		"seat_role":    "回访专员",
		"dialect_mode": "mandarin_clear",
		"ambient_kind": "office_desk",
		"ambient_db":   -38,
		"im_policy":    "actionable",
		"max_inbound":  4,
		"max_outbound": 12,
		"priority":     25,
	}, nil)
	if rrCreate.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/depts status=%d body=%s", rrCreate.Code, rrCreate.Body.String())
	}
	var created store.Dept
	if err := json.Unmarshal(rrCreate.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal created dept: %v", err)
	}
	if created.ID == "" || created.SeatName != "林悦" || created.AmbientDB != -38 || created.Priority != 25 {
		t.Fatalf("unexpected created dept: %+v", created)
	}

	// 4. PUT /api/v1/depts/{id} updates department.
	rrPut := doJSONReq(t, p.Handler(), http.MethodPut, "/api/v1/depts/"+created.ID, toks.AccessToken, priv, connID, map[string]any{
		"code":         created.Code,
		"name":         "客户回访部",
		"seat_name":    "陈默",
		"ambient_kind": "room_warm",
		"ambient_db":   -42,
		"im_policy":    "urgent_only",
		"priority":     35,
	}, nil)
	if rrPut.Code != http.StatusOK {
		t.Fatalf("PUT /api/v1/depts/%s status=%d body=%s", created.ID, rrPut.Code, rrPut.Body.String())
	}
	var updated store.Dept
	if err := json.Unmarshal(rrPut.Body.Bytes(), &updated); err != nil {
		t.Fatalf("unmarshal updated dept: %v", err)
	}
	if updated.SeatName != "陈默" || updated.AmbientDB != -42 || updated.IMPolicy != "urgent_only" {
		t.Fatalf("unexpected updated dept: %+v", updated)
	}

	// 5. POST /api/v1/routes persists dept_id and GET /api/v1/routes returns it.
	routeName := "回访专线_" + suffix
	rrRoute := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/routes", toks.AccessToken, priv, connID, map[string]any{
		"code":      "rt_" + suffix,
		"name":      routeName,
		"direction": "inbound",
		"did":       "0108888" + suffix[:4],
		"dept_id":   created.ID,
		"enabled":   true,
	}, nil)
	if rrRoute.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/routes status=%d body=%s", rrRoute.Code, rrRoute.Body.String())
	}
	var rtOut store.Route
	if err := json.Unmarshal(rrRoute.Body.Bytes(), &rtOut); err != nil {
		t.Fatalf("unmarshal route: %v", err)
	}
	if rtOut.DeptID != created.ID {
		t.Fatalf("route.dept_id=%q, want %q", rtOut.DeptID, created.ID)
	}

	rrRoutes := doJSONReq(t, p.Handler(), http.MethodGet, "/api/v1/routes", toks.AccessToken, priv, connID, nil, nil)
	if rrRoutes.Code != http.StatusOK || !strings.Contains(rrRoutes.Body.String(), created.ID) {
		t.Fatalf("GET /api/v1/routes did not persist dept_id: code=%d body=%s", rrRoutes.Code, rrRoutes.Body.String())
	}

	// 6. DELETE /api/v1/depts/{id} returns 409 Conflict with Chinese message naming the bound route.
	rrDel409 := doJSONReq(t, p.Handler(), http.MethodDelete, "/api/v1/depts/"+created.ID, toks.AccessToken, priv, connID, nil, nil)
	if rrDel409.Code != http.StatusConflict {
		t.Fatalf("expected 409 on bound dept delete, got %d body=%s", rrDel409.Code, rrDel409.Body.String())
	}
	if !strings.Contains(rrDel409.Body.String(), routeName) {
		t.Fatalf("expected 409 body to include bound route name %q, got %s", routeName, rrDel409.Body.String())
	}

	// 7. Disable route, then DELETE succeeds and writes dept.delete audit.
	rrDis := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/routes", toks.AccessToken, priv, connID, map[string]any{
		"id":        rtOut.ID,
		"code":      rtOut.Code,
		"name":      rtOut.Name,
		"direction": rtOut.Direction,
		"did":       rtOut.DID,
		"dept_id":   created.ID,
		"enabled":   false,
	}, nil)
	if rrDis.Code != http.StatusOK {
		t.Fatalf("disable route status=%d body=%s", rrDis.Code, rrDis.Body.String())
	}

	rrDelOK := doJSONReq(t, p.Handler(), http.MethodDelete, "/api/v1/depts/"+created.ID, toks.AccessToken, priv, connID, nil, nil)
	if rrDelOK.Code != http.StatusOK {
		t.Fatalf("DELETE /api/v1/depts/%s status=%d body=%s", created.ID, rrDelOK.Code, rrDelOK.Body.String())
	}

	audits, err := st.ListAudits(ctx, tid, store.AuditFilter{Limit: 50})
	if err != nil {
		t.Fatalf("ListAudits: %v", err)
	}
	var sawUpsert, sawDelete bool
	for _, a := range audits {
		if a.Action == "dept.upsert" && a.TargetID == created.ID {
			sawUpsert = true
		}
		if a.Action == "dept.delete" && a.TargetID == created.ID {
			sawDelete = true
		}
	}
	if !sawUpsert || !sawDelete {
		t.Fatalf("missing dept audits: upsert=%v delete=%v", sawUpsert, sawDelete)
	}
}

func TestQueuesLivePauseResumeTrunksBatchesAndOpsOverview(t *testing.T) {
	t.Setenv("VOX_SEAL_KEY_FILE", filepath.Join(t.TempDir(), "seal_secret"))
	st := openBizTestStore(t)
	ctx := context.Background()

	vault, err := seal.EnsureOrLoadVault(filepath.Join(t.TempDir(), "seal_secret"))
	if err != nil {
		t.Fatalf("EnsureOrLoadVault: %v", err)
	}
	kv := NewMemKV(time.Now)
	p, err := NewPortal(Config{
		Edition: EditionCloud,
		Vault:   vault,
		Store:   st,
		KV:      kv,
	})
	if err != nil {
		t.Fatalf("NewPortal: %v", err)
	}
	defer p.Hub().Close()

	suffix := store.NewUUIDv7()[24:]
	tid := "t_dqql_" + suffix
	pwdHash, _ := p.auth.HashPassword("StrongPass#2026")
	login := "adm_" + suffix
	if _, err := st.ProvisionTenant(ctx, "init_dqql", store.Tenant{
		TenantID: tid,
		Code:     "dqql_" + suffix,
		Name:     "队列测试机构_" + suffix,
		Edition:       EditionCloud,
		Tier:          "standard",
		Status:        "active",
		BalanceMicros: 1_000_000_000,
	}, login, "Admin", pwdHash); err != nil {
		t.Fatalf("ProvisionTenant: %v", err)
	}
	if _, err := st.TopupTenant(ctx, tid, 1_000_000_000); err != nil {
		t.Fatalf("TopupTenant: %v", err)
	}
	users, err := st.ListUsers(ctx, tid, store.UserFilter{Limit: 10})
	if err != nil || len(users) == 0 {
		t.Fatalf("ListUsers: %v (len=%d)", err, len(users))
	}
	u := users[0]
	mustChange := false
	if _, err := st.UpdateUser(ctx, tid, store.UserPatch{ID: u.ID, MustChangePwd: &mustChange}); err != nil {
		t.Fatalf("clear must_change_pwd: %v", err)
	}
	priv, pubDER, pubB64, fp := genDeviceKeypair(t)
	chSig := signChallengeDER(t, priv, "dqql_"+suffix+"|"+u.Login+"|"+fp)
	rrLogin := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/auth/login", "", nil, "", map[string]any{
		"tenant_code":        "dqql_" + suffix,
		"login":              u.Login,
		"password":           "StrongPass#2026",
		"client_mode":        "web_session",
		"device_pub_der_b64": pubB64,
		"fp_sha256_hex":      fp,
		"challenge_sig_b64":  chSig,
	}, nil)
	if rrLogin.Code != http.StatusOK {
		t.Fatalf("web_session login status=%d body=%s", rrLogin.Code, rrLogin.Body.String())
	}
	var loginResp struct {
		AccessToken string `json:"access_token"`
		DeviceID    string `json:"device_id"`
	}
	if err := json.Unmarshal(rrLogin.Body.Bytes(), &loginResp); err != nil {
		t.Fatalf("unmarshal login: %v", err)
	}
	toks := struct{ AccessToken string }{AccessToken: loginResp.AccessToken}
	connID := "ws_test_" + suffix
	if cl, cErr := p.auth.VerifyJWT(ctx, toks.AccessToken); cErr == nil {
		_ = kv.Set(ctx, "vox:wss_grace:"+cl.TID+":"+cl.UID+":"+cl.DID, connID+"|", 60*time.Second)
		_ = kv.Set(ctx, "vox:devpub:"+cl.TID+":"+cl.DID, base64.StdEncoding.EncodeToString(pubDER), time.Hour)
	}

	// 1. Trunk inbound_resv validation & clamping.
	rrNeg := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/trunks", toks.AccessToken, priv, connID, map[string]any{
		"name":         "BadTrunk",
		"host":         "10.1.1.10",
		"max_lines":    10,
		"inbound_resv": -1,
	}, nil)
	if rrNeg.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for negative inbound_resv, got %d body=%s", rrNeg.Code, rrNeg.Body.String())
	}

	rrTrk := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/trunks", toks.AccessToken, priv, connID, map[string]any{
		"name":         "主外线_" + suffix,
		"host":         "10.1.1.20",
		"max_lines":    10,
		"inbound_resv": 15,
	}, nil)
	if rrTrk.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/trunks status=%d body=%s", rrTrk.Code, rrTrk.Body.String())
	}
	var trkResp struct {
		Trunk store.Trunk `json:"trunk"`
	}
	if err := json.Unmarshal(rrTrk.Body.Bytes(), &trkResp); err != nil {
		t.Fatalf("unmarshal trunk: %v", err)
	}
	trkOut := trkResp.Trunk
	if trkOut.InboundResv != 9 {
		t.Fatalf("expected inbound_resv clamped to 9 (< max_lines=10), got %d", trkOut.InboundResv)
	}

	// Create a department for queues & batch.
	dpt, err := st.UpsertDept(ctx, tid, store.Dept{
		Code:        "after_" + suffix,
		Name:        "售后保障部",
		SeatName:    "周晴",
		MaxInbound:  5,
		MaxOutbound: 10,
		Priority:    30,
		Enabled:     true,
	})
	if err != nil {
		t.Fatalf("UpsertDept: %v", err)
	}

	// 2. Batch creation propagates dept_id, queue_key, priority.
	qkey := "dept:" + dpt.ID
	rrBatch := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/batches", toks.AccessToken, priv, connID, map[string]any{
		"name":      "售后回访批次_" + suffix,
		"source":    "manual",
		"trunk_id":  trkOut.ID,
		"dept_id":   dpt.ID,
		"queue_key": qkey,
		"priority":  40,
		"targets":   []map[string]any{{"phone": "13800138001", "name": "张女士"}},
	}, nil)
	if rrBatch.Code != http.StatusAccepted {
		t.Fatalf("POST /api/v1/batches status=%d body=%s", rrBatch.Code, rrBatch.Body.String())
	}

	// 3. Attach QueueLiveProvider and verify GET /api/v1/queues/live.
	live := newTestQueueLive()
	live.trunkCounts[trkOut.ID] = [3]int{5, 2, 3}
	live.queueStats = []trunk.QueueStat{
		{
			QueueKey:   qkey,
			DeptID:     dpt.ID,
			Priority:   30,
			Queued:     14,
			InFlight:   3,
			Originated: 22,
			Failed:     1,
		},
		{
			QueueKey: "dept:other_tenant_dept",
			DeptID:   "other_tenant_dept",
			Priority: 10,
			Queued:   99,
		},
	}
	live.activeByTID[tid] = []LiveCallSnapshot{
		{
			CallID:         "call_in_" + suffix,
			Direction:      "inbound",
			DeptID:         dpt.ID,
			DeptName:       dpt.Name,
			SeatName:       dpt.SeatName,
			CustomerName:   "李先生",
			Phone:          "13900139000",
			Purpose:        "售后咨询",
			StartedAt:      time.Now().UTC().Add(-45 * time.Second),
			DurationSec:    45,
			NeedsAttention: true,
		},
	}
	p.SetQueueLiveProvider(live)

	rrLive := doJSONReq(t, p.Handler(), http.MethodGet, "/api/v1/queues/live", toks.AccessToken, priv, connID, nil, nil)
	if rrLive.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/queues/live status=%d body=%s", rrLive.Code, rrLive.Body.String())
	}
	var snap struct {
		Trunks      []TrunkLiveStat    `json:"trunks"`
		Queues      []DeptQueueStat    `json:"queues"`
		ActiveCalls []LiveCallSnapshot `json:"active_calls"`
	}
	if err := json.Unmarshal(rrLive.Body.Bytes(), &snap); err != nil {
		t.Fatalf("unmarshal live snapshot: %v", err)
	}
	if len(snap.Trunks) != 1 || snap.Trunks[0].InboundActive != 2 || snap.Trunks[0].OutboundActive != 3 {
		t.Fatalf("unexpected trunks live snapshot: %+v", snap.Trunks)
	}
	if len(snap.ActiveCalls) != 1 || snap.ActiveCalls[0].CallID != "call_in_"+suffix {
		t.Fatalf("unexpected active_calls: %+v", snap.ActiveCalls)
	}
	var foundDeptQueue bool
	for _, q := range snap.Queues {
		if q.DeptID == "other_tenant_dept" {
			t.Fatalf("cross-tenant queue leaked into /api/v1/queues/live: %+v", q)
		}
		if q.DeptID == dpt.ID {
			foundDeptQueue = true
			if q.InboundActive != 1 || q.OutboundActive != 3 || q.OutboundQueued != 14 {
				t.Fatalf("unexpected dept queue counts: %+v", q)
			}
		}
	}
	if !foundDeptQueue {
		t.Fatalf("missing dept queue %s in %+v", dpt.ID, snap.Queues)
	}

	// 4. Pause & Resume queue + audit checks + cross-tenant rejection.
	foreignKey := "dept:other_tenant_dept"
	rrForeignPause := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/queues/"+foreignKey+"/pause", toks.AccessToken, priv, connID, map[string]any{}, nil)
	if rrForeignPause.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for foreign queue pause, got %d body=%s", rrForeignPause.Code, rrForeignPause.Body.String())
	}
	rrForeignResume := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/queues/"+foreignKey+"/resume", toks.AccessToken, priv, connID, map[string]any{}, nil)
	if rrForeignResume.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for foreign queue resume, got %d body=%s", rrForeignResume.Code, rrForeignResume.Body.String())
	}
	live.mu.Lock()
	if len(live.pauseCalls) != 0 || len(live.resumeCalls) != 0 {
		live.mu.Unlock()
		t.Fatalf("foreign queue pause/resume must not invoke provider: pause=%v resume=%v", live.pauseCalls, live.resumeCalls)
	}
	live.mu.Unlock()

	rrPause := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/queues/"+qkey+"/pause", toks.AccessToken, priv, connID, map[string]any{}, nil)
	if rrPause.Code != http.StatusOK {
		t.Fatalf("POST pause status=%d body=%s", rrPause.Code, rrPause.Body.String())
	}
	rrResume := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/queues/"+qkey+"/resume", toks.AccessToken, priv, connID, map[string]any{}, nil)
	if rrResume.Code != http.StatusOK {
		t.Fatalf("POST resume status=%d body=%s", rrResume.Code, rrResume.Body.String())
	}

	audits, err := st.ListAudits(ctx, tid, store.AuditFilter{Limit: 50})
	if err != nil {
		t.Fatalf("ListAudits: %v", err)
	}
	var sawPause, sawResume bool
	for _, a := range audits {
		if a.Action == "queue.pause" && a.TargetID == qkey {
			sawPause = true
		}
		if a.Action == "queue.resume" && a.TargetID == qkey {
			sawResume = true
		}
	}
	if !sawPause || !sawResume {
		t.Fatalf("missing queue pause/resume audits: pause=%v resume=%v", sawPause, sawResume)
	}

	// 5. Enqueue a call_escalate outbox event and check /api/v1/ops/tenants/{id}/overview.
	if _, err := st.EnqueueOutbox(ctx, tid, store.OutboxItem{
		Topic:    outbox.TopicCallEscalate,
		DedupKey: "im_esc_test_" + suffix,
		Payload:  json.RawMessage(`{"reason":"customer_request"}`),
	}); err != nil {
		t.Fatalf("EnqueueOutbox: %v", err)
	}

	saUser, err := st.CreateUser(ctx, tid, store.User{
		Login:         "sa_" + suffix,
		Name:          "SuperAdmin",
		PwdHash:       pwdHash,
		Role:          "super_admin",
		Status:        "active",
		MustChangePwd: false,
	})
	if err != nil {
		t.Fatalf("CreateUser super_admin: %v", err)
	}
	saPriv, _, saPubB64, saFP := genDeviceKeypair(t)
	saSig := signChallengeDER(t, saPriv, "dqql_"+suffix+"|"+saUser.Login+"|"+saFP)
	rrSALogin := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/auth/login", "", nil, "", map[string]any{
		"tenant_code":        "dqql_" + suffix,
		"login":              saUser.Login,
		"password":           "StrongPass#2026",
		"client_mode":        "web_session",
		"device_pub_der_b64": saPubB64,
		"fp_sha256_hex":      saFP,
		"challenge_sig_b64":  saSig,
	}, nil)
	if rrSALogin.Code != http.StatusOK {
		t.Fatalf("super_admin login status=%d body=%s", rrSALogin.Code, rrSALogin.Body.String())
	}
	var saLoginResp struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(rrSALogin.Body.Bytes(), &saLoginResp); err != nil {
		t.Fatalf("unmarshal sa login: %v", err)
	}
	saToks := struct{ AccessToken string }{AccessToken: saLoginResp.AccessToken}

	rrOv := doJSONReq(t, p.Handler(), http.MethodGet, "/api/v1/ops/tenants/"+tid+"/overview", saToks.AccessToken, nil, "", nil, nil)
	if rrOv.Code != http.StatusOK {
		t.Fatalf("GET ops tenant overview status=%d body=%s", rrOv.Code, rrOv.Body.String())
	}
	var ov struct {
		DeptCount           int   `json:"dept_count"`
		ActiveQueues        int   `json:"active_queues"`
		QueueUtilization    int   `json:"queue_utilization"`
		QueueUtilizationPct int   `json:"queue_utilization_pct"`
		IMEscalations       int64 `json:"im_escalations"`
	}
	if err := json.Unmarshal(rrOv.Body.Bytes(), &ov); err != nil {
		t.Fatalf("unmarshal overview: %v", err)
	}
	if ov.DeptCount < 2 || ov.ActiveQueues != 1 || ov.QueueUtilization != 50 || ov.QueueUtilizationPct != 50 || ov.IMEscalations != 1 {
		t.Fatalf("unexpected ops overview queue metrics: %+v", ov)
	}
}

func TestWSHubCallActiveEndedAndUtteranceMeta(t *testing.T) {
	kv := NewMemKV(time.Now)
	p, err := NewPortal(Config{
		Edition: EditionOnPrem,
		KV:      kv,
	})
	if err != nil {
		t.Fatalf("NewPortal: %v", err)
	}
	defer p.Hub().Close()

	suffix := store.NewUUIDv7()[24:]
	tid := "t_ws_" + suffix
	priv, pubDER, _, _ := genDeviceKeypair(t)
	pubSum := sha256.Sum256(pubDER)
	jkt := base64.RawURLEncoding.EncodeToString(pubSum[:])
	_ = kv.Set(context.Background(), "vox:devpub:"+tid+":dev_ws_"+suffix, base64.StdEncoding.EncodeToString(pubDER), time.Hour)

	toks, err := p.auth.IssueTokens(context.Background(), store.AuthCandidate{
		TenantID: tid,
		UserID:   "usr_ws_" + suffix,
		Role:     "supervisor",
		AuthVer:  1,
	}, store.Device{ID: "dev_ws_" + suffix, SessVer: 1, PubKey: pubDER}, jkt, "full")
	if err != nil {
		t.Fatalf("IssueTokens: %v", err)
	}

	srv := httptest.NewServer(p.Handler())
	defer srv.Close()

	addr := strings.TrimPrefix(srv.URL, "http://")
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial ws: %v", err)
	}
	defer func() { _ = conn.Close() }()

	popHdr := signPoPRequest(t, priv, http.MethodGet, "/api/v1/ws", "BOOTSTRAP", nil, time.Now())
	hs := "GET /api/v1/ws HTTP/1.1\r\n" +
		"Host: " + addr + "\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n" +
		"Sec-WebSocket-Version: 13\r\n" +
		"Authorization: Bearer " + toks.AccessToken + "\r\n" +
		"X-Vox-PoP: " + popHdr + "\r\n\r\n"
	if _, err := conn.Write([]byte(hs)); err != nil {
		t.Fatalf("write handshake: %v", err)
	}
	br := bufio.NewReader(conn)
	for {
		line, rErr := br.ReadString('\n')
		if rErr != nil {
			t.Fatalf("read ws header: %v", rErr)
		}
		if line == "\r\n" {
			break
		}
	}
	// Consume ws.ready
	if _, _, err := readWSFrame(br); err != nil {
		t.Fatalf("read ws.ready: %v", err)
	}

	callID := "call_ws_" + suffix
	p.Hub().EmitCallActive(tid, LiveCallSnapshot{
		CallID:         callID,
		Direction:      "inbound",
		DeptID:         "dpt_front",
		DeptName:       "总台接待部",
		SeatName:       "林悦",
		CustomerName:   "王先生",
		Phone:          "13700137000",
		Purpose:        "预约核实",
		StartedAt:      time.Now().UTC(),
		DurationSec:    3,
		NeedsAttention: false,
	})
	_, rawActive, err := readWSFrame(br)
	if err != nil {
		t.Fatalf("read call.active: %v", err)
	}
	var mActive map[string]any
	if err := json.Unmarshal(rawActive, &mActive); err != nil {
		t.Fatalf("unmarshal call.active: %v", err)
	}
	if mActive["type"] != "call.active" || mActive["call_id"] != callID || mActive["dept_name"] != "总台接待部" || mActive["seat_name"] != "林悦" {
		t.Fatalf("unexpected call.active payload: %+v", mActive)
	}

	p.Hub().EmitCallUtteranceWithMeta(tid, callID, 1, 1, "您好请问明早有空吗", CallUtteranceMeta{
		DeptID:    "dpt_front",
		DeptName:  "总台接待部",
		SeatName:  "林悦",
		Direction: "inbound",
	})
	_, rawUtt, err := readWSFrame(br)
	if err != nil {
		t.Fatalf("read call.utterance: %v", err)
	}
	var mUtt map[string]any
	if err := json.Unmarshal(rawUtt, &mUtt); err != nil {
		t.Fatalf("unmarshal call.utterance: %v", err)
	}
	if mUtt["type"] != "call.utterance" || mUtt["call_id"] != callID || mUtt["dept_id"] != "dpt_front" || mUtt["direction"] != "inbound" {
		t.Fatalf("unexpected call.utterance payload: %+v", mUtt)
	}

	p.Hub().EmitCallEnded(tid, callID)
	_, rawEnded, err := readWSFrame(br)
	if err != nil {
		t.Fatalf("read call.ended: %v", err)
	}
	var mEnded map[string]any
	if err := json.Unmarshal(rawEnded, &mEnded); err != nil {
		t.Fatalf("unmarshal call.ended: %v", err)
	}
	if mEnded["type"] != "call.ended" || mEnded["call_id"] != callID {
		t.Fatalf("unexpected call.ended payload: %+v", mEnded)
	}
}
