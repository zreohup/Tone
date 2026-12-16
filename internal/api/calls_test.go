package api

import (
	"bufio"
	"context"
	"crypto/ecdsa"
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
	"vox/internal/store"
)

type spyPubSubKV struct {
	*MemKV
	mu        sync.Mutex
	published []string
}

func (s *spyPubSubKV) Publish(_ context.Context, _ string, message string) error {
	s.mu.Lock()
	s.published = append(s.published, message)
	s.mu.Unlock()
	return nil
}

func (s *spyPubSubKV) Subscribe(ctx context.Context, _ string, _ func(string)) error {
	<-ctx.Done()
	return ctx.Err()
}

func (s *spyPubSubKV) waitPublishedCount(want int, timeout time.Duration) []string {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		n := len(s.published)
		if n >= want {
			out := append([]string(nil), s.published...)
			s.mu.Unlock()
			return out
		}
		s.mu.Unlock()
		time.Sleep(5 * time.Millisecond)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.published...)
}

func loginWebSession(t *testing.T, p *Portal, kv KVStore, tenantCode, tenantID, login, password, connID string) (string, *ecdsa.PrivateKey) {
	priv, _, pubB64, fp := genDeviceKeypair(t)
	sig := signChallengeDER(t, priv, tenantCode+"|"+login+"|"+fp)
	rr := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/auth/login", "", nil, "", map[string]any{
		"tenant_code":        tenantCode,
		"login":              login,
		"password":           password,
		"client_mode":        "web_session",
		"device_pub_der_b64": pubB64,
		"fp_sha256_hex":      fp,
		"challenge_sig_b64":  sig,
	}, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("web_session login %s/%s failed: %d %s", tenantCode, login, rr.Code, rr.Body.String())
	}
	var authResp struct {
		AccessToken string `json:"access_token"`
		Device      struct {
			ID string `json:"id"`
		} `json:"device"`
		User struct {
			ID string `json:"id"`
		} `json:"user"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &authResp); err != nil {
		t.Fatalf("unmarshal login response: %v", err)
	}
	_ = kv.Set(context.Background(), "vox:wss_grace:"+tenantID+":"+authResp.User.ID+":"+authResp.Device.ID, connID+"|192.168.10.20", time.Minute)
	return authResp.AccessToken, priv
}

func TestWSHubEmitCallSteeredAndTransfer(t *testing.T) {
	kv := &spyPubSubKV{MemKV: NewMemKV(time.Now)}
	p, err := NewPortal(Config{
		Edition: EditionOnPrem,
		KV:      kv,
	})
	if err != nil {
		t.Fatalf("NewPortal: %v", err)
	}
	defer p.Hub().Close()

	priv, pubDER, _, _ := genDeviceKeypair(t)
	pubSum := sha256.Sum256(pubDER)
	jkt := base64.RawURLEncoding.EncodeToString(pubSum[:])
	_ = kv.Set(context.Background(), "vox:devpub:local:dev_ws_cl1", base64.StdEncoding.EncodeToString(pubDER), time.Hour)

	toks, err := p.auth.IssueTokens(context.Background(), store.AuthCandidate{
		TenantID: "local",
		UserID:   "usr_ws_cl1",
		Role:     "agent",
		AuthVer:  1,
	}, store.Device{ID: "dev_ws_cl1", SessVer: 1, PubKey: pubDER}, jkt, "full")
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
	if _, wErr := conn.Write([]byte(hs)); wErr != nil {
		t.Fatalf("write ws handshake: %v", wErr)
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

	// Drain ws.ready
	if _, _, err := readWSFrame(br); err != nil {
		t.Fatalf("read ws.ready: %v", err)
	}

	// 1. EmitCallSteered
	p.Hub().EmitCallSteered("local", "call-steer-1", "请礼貌确认客户明早十点是否方便", true)
	op1, raw1, err := readWSFrame(br)
	if err != nil || op1 != 0x1 {
		t.Fatalf("read call.steered frame: op=%d err=%v", op1, err)
	}
	var steerMsg struct {
		Type      string `json:"type"`
		CallID    string `json:"call_id"`
		Directive string `json:"directive"`
		SpeakNow  bool   `json:"speak_now"`
	}
	if err := json.Unmarshal(raw1, &steerMsg); err != nil {
		t.Fatalf("unmarshal call.steered: %v", err)
	}
	if steerMsg.Type != "call.steered" || steerMsg.CallID != "call-steer-1" || !steerMsg.SpeakNow || steerMsg.Directive != "请礼貌确认客户明早十点是否方便" {
		t.Fatalf("unexpected call.steered payload: %s", string(raw1))
	}

	// 2. EmitCallTransfer
	p.Hub().EmitCallTransfer("local", "call-xfer-1", "seat", "usr_seat_9", "客户要求人工复核账单", "客户核对本期服务费明细并要求专席确认")
	op2, raw2, err := readWSFrame(br)
	if err != nil || op2 != 0x1 {
		t.Fatalf("read call.transfer frame: op=%d err=%v", op2, err)
	}
	var xferMsg struct {
		Type    string `json:"type"`
		CallID  string `json:"call_id"`
		Mode    string `json:"mode"`
		Target  string `json:"target"`
		Reason  string `json:"reason"`
		Summary string `json:"summary"`
	}
	if err := json.Unmarshal(raw2, &xferMsg); err != nil {
		t.Fatalf("unmarshal call.transfer: %v", err)
	}
	if xferMsg.Type != "call.transfer" || xferMsg.CallID != "call-xfer-1" || xferMsg.Mode != "seat" || xferMsg.Target != "usr_seat_9" || xferMsg.Reason != "客户要求人工复核账单" || xferMsg.Summary != "客户核对本期服务费明细并要求专席确认" {
		t.Fatalf("unexpected call.transfer payload: %s", string(raw2))
	}

	// Verify Pub/Sub fanout published both events.
	pubs := kv.waitPublishedCount(2, time.Second)
	if len(pubs) < 2 {
		t.Fatalf("expected >= 2 pubsub fanout messages, got %d", len(pubs))
	}
	joined := strings.Join(pubs, "\n")
	if !strings.Contains(joined, `"call.steered"`) || !strings.Contains(joined, `"call.transfer"`) {
		t.Fatalf("expected pubsub fanout to contain call.steered and call.transfer, got: %s", joined)
	}
}

func TestCallLoopDialBatchesAbortAndStats(t *testing.T) {
	t.Setenv("VOX_SEAL_KEY_FILE", filepath.Join(t.TempDir(), "seal_secret"))
	st := openBizTestStore(t)
	ctx := context.Background()
	kv := NewMemKV(time.Now)

	p, err := NewPortal(Config{
		Edition: EditionOnPrem,
		Store:   st,
		KV:      kv,
	})
	if err != nil {
		t.Fatalf("NewPortal: %v", err)
	}
	defer p.Hub().Close()

	suffix := newConnID()[3:9]
	tid := "cl_" + suffix
	pwdHash, err := p.auth.HashPassword("CallLoop#2026")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	if _, err := st.ProvisionTenant(ctx, "init_"+suffix, store.Tenant{
		TenantID: tid,
		Code:     tid,
		Name:     "CallLoop Org " + suffix,
		Edition:  EditionOnPrem,
		Status:   "active",
	}, "admin_"+suffix, "Org Admin", pwdHash); err != nil {
		t.Fatalf("ProvisionTenant: %v", err)
	}

	// Ensure enabled trunk and route exist for outbound dial.
	tr, err := st.UpsertTrunk(ctx, tid, store.Trunk{
		ID:       "trk_" + suffix,
		Name:     "Main SIP Trunk",
		Mode:     "register",
		Host:     "10.10.0.10",
		Port:     5060,
		Callers:  []string{"01088886666"},
		MaxLines: 8,
		CPSLimit: 5,
		Enabled:  true,
	})
	if err != nil {
		t.Fatalf("UpsertTrunk: %v", err)
	}
	rt, err := st.BindRoute(ctx, tid, store.Route{
		ID:        "rt_" + suffix,
		Code:      "rt_" + suffix,
		Name:      "Outbound Followup Route",
		DID:       "01088886666",
		Direction: "outbound",
		TrunkID:   tr.ID,
		Enabled:   true,
	})
	if err != nil {
		t.Fatalf("BindRoute: %v", err)
	}

	// Seed one opted-out customer.
	optOutPhone := "13900001111"
	if _, err := st.UpsertEntry(ctx, tid, store.Entry{
		ID:     "ent_opt_" + suffix,
		Name:   "退订客户",
		Phone:  optOutPhone,
		OptOut: true,
	}); err != nil {
		t.Fatalf("UpsertEntry opt_out: %v", err)
	}

	// Ensure ops super_admin exists.
	opsLogin := "opscl_" + suffix
	if _, err := st.ProvisionTenant(ctx, "init_ops_"+suffix, store.Tenant{
		TenantID: "ops",
		Code:     "ops",
		Name:     "Group Ops HQ",
		Edition:  EditionOnPrem,
		Status:   "active",
	}, opsLogin, "Ops Admin", pwdHash); err != nil {
		if _, uErr := st.CreateUser(ctx, "ops", store.User{
			Login:   opsLogin,
			Name:    "Ops Admin",
			Role:    "super_admin",
			PwdHash: pwdHash,
			Status:  "active",
		}); uErr != nil {
			t.Fatalf("seed ops super_admin: %v", uErr)
		}
	} else {
		users, _ := st.ListUsers(ctx, "ops", store.UserFilter{Limit: 100})
		for _, u := range users {
			if u.Login == opsLogin && u.Role != "super_admin" {
				opsLogin = "opssa_" + suffix
				_, _ = st.CreateUser(ctx, "ops", store.User{
					Login:   opsLogin,
					Name:    "Ops Super",
					Role:    "super_admin",
					PwdHash: pwdHash,
					Status:  "active",
				})
				break
			}
		}
	}

	adminLogin := "orgadmin_" + suffix
	if _, err := st.CreateUser(ctx, tid, store.User{
		Login:         adminLogin,
		Name:          "Org Admin Ready",
		Role:          "org_admin",
		PwdHash:       pwdHash,
		Status:        "active",
		MustChangePwd: false,
	}); err != nil {
		t.Fatalf("CreateUser org_admin: %v", err)
	}

	adminCID := "ws_admin_" + suffix
	opsCID := "ws_ops_" + suffix
	adminTok, adminPriv := loginWebSession(t, p, kv, tid, tid, adminLogin, "CallLoop#2026", adminCID)
	opsTok, opsPriv := loginWebSession(t, p, kv, "ops", "ops", opsLogin, "CallLoop#2026", opsCID)

	// 1. POST /api/v1/calls/dial blocks opt_out customer with 422 customer_opt_out.
	rrOptOut := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/calls/dial", adminTok, adminPriv, adminCID, map[string]any{
		"callee":          optOutPhone,
		"route_id":        rt.ID,
		"callback_reason": "核实设备巡检时间",
	}, nil)
	if rrOptOut.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 for opt_out dial, got %d: %s", rrOptOut.Code, rrOptOut.Body.String())
	}
	if !strings.Contains(rrOptOut.Body.String(), errCodeCustomerOptOut) {
		t.Fatalf("expected error code %s, got: %s", errCodeCustomerOptOut, rrOptOut.Body.String())
	}

	// 2. POST /api/v1/calls/dial succeeds with variables + callback_reason + ensured entry_id.
	dialPhone := "13800138999"
	rrDial := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/calls/dial", adminTok, adminPriv, adminCID, map[string]any{
		"callee":          dialPhone,
		"route_id":        rt.ID,
		"callback_reason": "核实周四下午设备巡检时间",
		"variables": map[string]string{
			"order_no": "ORD-2026-09",
		},
	}, nil)
	if rrDial.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/calls/dial failed: %d %s", rrDial.Code, rrDial.Body.String())
	}
	var dialResp struct {
		CallID  string `json:"call_id"`
		EntryID string `json:"entry_id"`
		Status  string `json:"status"`
	}
	if err := json.Unmarshal(rrDial.Body.Bytes(), &dialResp); err != nil {
		t.Fatalf("unmarshal dial response: %v", err)
	}
	if dialResp.CallID == "" || !strings.HasPrefix(dialResp.EntryID, "ent_") || dialResp.Status != "queued" {
		t.Fatalf("unexpected dial response: %+v", dialResp)
	}

	dialCall, err := st.GetCall(ctx, tid, dialResp.CallID)
	if err != nil {
		t.Fatalf("GetCall dial: %v", err)
	}
	if dialCall.EntryID != dialResp.EntryID {
		t.Fatalf("expected call.entry_id=%s, got %s", dialResp.EntryID, dialCall.EntryID)
	}
	var dialMeta map[string]any
	if err := json.Unmarshal(dialCall.Meta, &dialMeta); err != nil {
		t.Fatalf("unmarshal dial meta: %v", err)
	}
	if dialMeta["callback_reason"] != "核实周四下午设备巡检时间" || dialMeta["entry_id"] != dialResp.EntryID {
		t.Fatalf("dial call meta missing callback_reason/entry_id: %s", string(dialCall.Meta))
	}
	varsMap, ok := dialMeta["variables"].(map[string]any)
	if !ok || varsMap["order_no"] != "ORD-2026-09" || varsMap["callback_reason"] != "核实周四下午设备巡检时间" {
		t.Fatalf("dial call meta variables mismatch: %s", string(dialCall.Meta))
	}

	// Verify outbox call_queue payload contains entry_id, variables, callback_reason.
	outboxItems, err := st.ClaimOutbox(ctx, tid, 10, time.Minute)
	if err != nil {
		t.Fatalf("ClaimOutbox: %v", err)
	}
	foundDialOutbox := false
	for _, it := range outboxItems {
		if it.Topic == outbox.TopicCallQueue && it.DedupKey == "dial:"+dialResp.CallID {
			foundDialOutbox = true
			payloadStr := string(it.Payload)
			if !strings.Contains(payloadStr, dialResp.EntryID) || !strings.Contains(payloadStr, "ORD-2026-09") || !strings.Contains(payloadStr, "核实周四下午设备巡检时间") {
				t.Fatalf("dial outbox payload missing fields: %s", payloadStr)
			}
		}
	}
	if !foundDialOutbox {
		t.Fatalf("expected call_queue outbox item for dial:%s", dialResp.CallID)
	}

	// 3. POST /api/v1/batches with batch variables + per-target variables + opt_out skip.
	rrBatch := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/batches", adminTok, adminPriv, adminCID, map[string]any{
		"name":            "季度巡检回访批次",
		"source":          "manual",
		"route_id":        rt.ID,
		"trunk_id":        tr.ID,
		"callback_reason": "统一回访确认巡检时段",
		"variables": map[string]string{
			"campaign": "Q4-inspect",
		},
		"targets": []any{
			map[string]any{"phone": optOutPhone, "name": "退订客户"},
			map[string]any{"phone": "13800138001", "name": "张先生", "variables": map[string]string{"slot": "周四上午"}},
			"13800138002",
		},
	}, nil)
	if rrBatch.Code != http.StatusAccepted {
		t.Fatalf("POST /api/v1/batches failed: %d %s", rrBatch.Code, rrBatch.Body.String())
	}
	var batchResp struct {
		BatchID       string `json:"batch_id"`
		Status        string `json:"status"`
		Queued        int64  `json:"queued"`
		Dialing       int64  `json:"dialing"`
		Done          int64  `json:"done"`
		Failed        int64  `json:"failed"`
		Canceled      int64  `json:"canceled"`
		SkippedOptOut int64  `json:"skipped_opt_out"`
	}
	if err := json.Unmarshal(rrBatch.Body.Bytes(), &batchResp); err != nil {
		t.Fatalf("unmarshal batch response: %v", err)
	}
	if batchResp.BatchID == "" || batchResp.Queued != 2 || batchResp.SkippedOptOut != 1 || batchResp.Status != "queued" {
		t.Fatalf("unexpected batch response: %+v", batchResp)
	}

	// Verify per-target variables merged in calls.meta.
	batchCalls, err := st.ListCalls(ctx, tid, store.CallFilter{BatchID: batchResp.BatchID, Limit: 10})
	if err != nil || len(batchCalls) != 2 {
		t.Fatalf("ListCalls for batch: len=%d err=%v", len(batchCalls), err)
	}
	foundMerged := false
	for _, bc := range batchCalls {
		if bc.Callee == "13800138001" {
			s := string(bc.Meta)
			if strings.Contains(s, "Q4-inspect") && strings.Contains(s, "周四上午") && strings.Contains(s, "统一回访确认巡检时段") {
				foundMerged = true
			}
		}
	}
	if !foundMerged {
		t.Fatalf("expected merged batch+target variables in batch call meta")
	}

	// 4. POST /api/v1/batches/{id}/abort sets Redis flag + calls AbortBatchCalls -> canceled_count=2.
	rrAbort := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/batches/"+batchResp.BatchID+"/abort", adminTok, adminPriv, adminCID, nil, nil)
	if rrAbort.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/batches/{id}/abort failed: %d %s", rrAbort.Code, rrAbort.Body.String())
	}
	var abortResp struct {
		Aborted       bool   `json:"aborted"`
		BatchID       string `json:"batch_id"`
		Status        string `json:"status"`
		CanceledCount int64  `json:"canceled_count"`
	}
	if err := json.Unmarshal(rrAbort.Body.Bytes(), &abortResp); err != nil {
		t.Fatalf("unmarshal abort response: %v", err)
	}
	if !abortResp.Aborted || abortResp.Status != "aborted" || abortResp.CanceledCount != 2 {
		t.Fatalf("unexpected abort response: %+v", abortResp)
	}
	if flagVal, ok, _ := kv.Get(ctx, "vox:batch_abort:"+tid+":"+batchResp.BatchID); !ok || flagVal != "1" {
		t.Fatalf("expected Redis abort flag set, got ok=%v val=%q", ok, flagVal)
	}

	// Verify GET /api/v1/batches reflects live counts (queued=0, canceled=2, status=aborted).
	rrListBatches := doJSONReq(t, p.Handler(), http.MethodGet, "/api/v1/batches", adminTok, adminPriv, adminCID, nil, nil)
	if rrListBatches.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/batches failed: %d %s", rrListBatches.Code, rrListBatches.Body.String())
	}
	var listBatchesResp struct {
		Batches []struct {
			ID       string `json:"id"`
			Status   string `json:"status"`
			Queued   int64  `json:"queued"`
			Canceled int64  `json:"canceled"`
		} `json:"batches"`
	}
	if err := json.Unmarshal(rrListBatches.Body.Bytes(), &listBatchesResp); err != nil {
		t.Fatalf("unmarshal batches list: %v", err)
	}
	foundAborted := false
	for _, b := range listBatchesResp.Batches {
		if b.ID == batchResp.BatchID {
			foundAborted = true
			if b.Status != "aborted" || b.Queued != 0 || b.Canceled != 2 {
				t.Fatalf("expected aborted batch with queued=0 canceled=2, got %+v", b)
			}
		}
	}
	if !foundAborted {
		t.Fatalf("aborted batch %s not found in GET /api/v1/batches", batchResp.BatchID)
	}

	// 5. Seed unanswered outbound call + human_takeover call and verify /calls/stats & /ops/tenants/{tid}/overview + /stats.
	if _, err := st.CreateCall(ctx, tid, store.Call{
		ID:         store.NewUUIDv7(),
		Direction:  "outbound",
		Caller:     "01088886666",
		Callee:     "13800138088",
		Status:     "failed",
		Resolution: "unanswered",
	}); err != nil {
		t.Fatalf("CreateCall unanswered: %v", err)
	}
	if _, err := st.CreateCall(ctx, tid, store.Call{
		ID:          store.NewUUIDv7(),
		Direction:   "inbound",
		Caller:      "13800138077",
		Callee:      "01088886666",
		Status:      "completed",
		Resolution:  "human_takeover",
		DurationSec: 42,
	}); err != nil {
		t.Fatalf("CreateCall human_takeover: %v", err)
	}

	// Tenant /api/v1/calls/stats
	rrStats := doJSONReq(t, p.Handler(), http.MethodGet, "/api/v1/calls/stats", adminTok, adminPriv, adminCID, nil, nil)
	if rrStats.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/calls/stats failed: %d %s", rrStats.Code, rrStats.Body.String())
	}
	var statsResp struct {
		QueuedCalls        int64 `json:"queued_calls"`
		CanceledCalls      int64 `json:"canceled_calls"`
		UnansweredCalls    int64 `json:"unanswered_calls"`
		HumanTakeoverCount int64 `json:"human_takeover_count"`
		TakeoverCount      int64 `json:"takeover_count"`
		BatchCount         int64 `json:"batch_count"`
	}
	if err := json.Unmarshal(rrStats.Body.Bytes(), &statsResp); err != nil {
		t.Fatalf("unmarshal calls/stats: %v", err)
	}
	if statsResp.QueuedCalls != 1 || statsResp.CanceledCalls != 2 || statsResp.UnansweredCalls != 1 || statsResp.HumanTakeoverCount != 1 || statsResp.TakeoverCount != 1 || statsResp.BatchCount < 1 {
		t.Fatalf("unexpected /api/v1/calls/stats: %+v", statsResp)
	}

	// Ops /api/v1/ops/tenants/{tid}/overview
	rrOverview := doJSONReq(t, p.Handler(), http.MethodGet, "/api/v1/ops/tenants/"+tid+"/overview", opsTok, opsPriv, opsCID, nil, nil)
	if rrOverview.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/ops/tenants/%s/overview failed: %d %s", tid, rrOverview.Code, rrOverview.Body.String())
	}
	var overviewResp struct {
		Stats struct {
			QueuedCalls        int64 `json:"queued_calls"`
			CanceledCalls      int64 `json:"canceled_calls"`
			UnansweredCalls    int64 `json:"unanswered_calls"`
			HumanTakeoverCount int64 `json:"human_takeover_count"`
		} `json:"stats"`
		OutboundSummary struct {
			Batches       int64 `json:"batches"`
			Queued        int64 `json:"queued"`
			Canceled      int64 `json:"canceled"`
			Unanswered    int64 `json:"unanswered"`
			HumanTakeover int64 `json:"human_takeover"`
		} `json:"outbound_summary"`
	}
	if err := json.Unmarshal(rrOverview.Body.Bytes(), &overviewResp); err != nil {
		t.Fatalf("unmarshal ops overview: %v", err)
	}
	if overviewResp.Stats.QueuedCalls != 1 || overviewResp.Stats.CanceledCalls != 2 || overviewResp.Stats.UnansweredCalls != 1 || overviewResp.Stats.HumanTakeoverCount != 1 {
		t.Fatalf("unexpected ops overview stats: %+v", overviewResp.Stats)
	}
	if overviewResp.OutboundSummary.Queued != 1 || overviewResp.OutboundSummary.Canceled != 2 || overviewResp.OutboundSummary.Unanswered != 1 || overviewResp.OutboundSummary.HumanTakeover != 1 || overviewResp.OutboundSummary.Batches < 1 {
		t.Fatalf("unexpected ops overview outbound_summary: %+v", overviewResp.OutboundSummary)
	}
}
