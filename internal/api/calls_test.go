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

	"tone/internal/outbox"
	"tone/internal/store"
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
	_ = kv.Set(context.Background(), "tone:wss_grace:"+tenantID+":"+authResp.User.ID+":"+authResp.Device.ID, connID+"|192.168.10.20", time.Minute)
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
	_ = kv.Set(context.Background(), "tone:devpub:local:dev_ws_cl1", base64.StdEncoding.EncodeToString(pubDER), time.Hour)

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
		"X-Tone-PoP: " + popHdr + "\r\n\r\n"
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
	t.Setenv("TONE_SEAL_KEY_FILE", filepath.Join(t.TempDir(), "seal_secret"))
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
	if flagVal, ok, _ := kv.Get(ctx, "tone:batch_abort:"+tid+":"+batchResp.BatchID); !ok || flagVal != "1" {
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

type spyClaimMedia struct {
	mu           sync.Mutex
	disconnected []string
	bridged      []string
}

func (s *spyClaimMedia) DisconnectAI(callID string) error {
	s.mu.Lock()
	s.disconnected = append(s.disconnected, callID)
	s.mu.Unlock()
	return nil
}

func (s *spyClaimMedia) BridgeCall(_ context.Context, _, callID, _ string) error {
	s.mu.Lock()
	s.bridged = append(s.bridged, callID)
	s.mu.Unlock()
	return nil
}

func (s *spyClaimMedia) KickSIPUser(context.Context, string, string, string) error {
	return nil
}

func (s *spyClaimMedia) IssueRTCCreds(context.Context, string, string, string, time.Duration) (RTCCreds, error) {
	return RTCCreds{}, nil
}

func TestWave131BatchesRoutesStatsAndClaim(t *testing.T) {
	t.Setenv("TONE_SEAL_KEY_FILE", filepath.Join(t.TempDir(), "seal_secret"))
	st := openBizTestStore(t)
	ctx := context.Background()
	kv := NewMemKV(time.Now)
	media := &spyClaimMedia{}

	p, err := NewPortal(Config{
		Edition: EditionOnPrem,
		Store:   st,
		KV:      kv,
		Media:   media,
	})
	if err != nil {
		t.Fatalf("NewPortal: %v", err)
	}
	defer p.Hub().Close()

	suffix := store.NewUUIDv7()[24:]
	tid := "w131_" + suffix
	pwdHash, err := p.auth.HashPassword("Wave131#2026")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	if _, err := st.ProvisionTenant(ctx, "init_"+suffix, store.Tenant{
		TenantID: tid,
		Code:     tid,
		Name:     "Wave131 Org " + suffix,
		Edition:  EditionOnPrem,
		Status:   "active",
	}, "admin_"+suffix, "Org Admin", pwdHash); err != nil {
		t.Fatalf("ProvisionTenant: %v", err)
	}

	adminLogin := "w131adm_" + suffix
	if _, err := st.CreateUser(ctx, tid, store.User{
		Login:         adminLogin,
		Name:          "Wave131 Admin",
		Role:          "org_admin",
		PwdHash:       pwdHash,
		Status:        "active",
		MustChangePwd: false,
	}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	adminCID := "ws_w131_" + suffix
	adminTok, adminPriv := loginWebSession(t, p, kv, tid, tid, adminLogin, "Wave131#2026", adminCID)

	tr, err := st.UpsertTrunk(ctx, tid, store.Trunk{
		ID:       "trk_" + suffix,
		Name:     "Wave131 Trunk",
		Mode:     "register",
		Host:     "10.10.0.20",
		Port:     5060,
		Callers:  []string{"01088887777"},
		MaxLines: 8,
		CPSLimit: 5,
		Enabled:  true,
	})
	if err != nil {
		t.Fatalf("UpsertTrunk: %v", err)
	}

	// 1. POST /api/v1/routes validates/clamps & persists max_retries and retry_delay_sec; GET returns them.
	// 1a. Omitted retry fields -> defaults (2, 900).
	rrRtDef := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/routes", adminTok, adminPriv, adminCID, map[string]any{
		"code":      "rt_def_" + suffix,
		"name":      "默认重呼路由",
		"direction": "outbound",
		"did":       "01088887777",
		"trunk_id":  tr.ID,
		"enabled":   true,
	}, nil)
	if rrRtDef.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/routes default failed: %d %s", rrRtDef.Code, rrRtDef.Body.String())
	}
	var rtDef store.Route
	if err := json.Unmarshal(rrRtDef.Body.Bytes(), &rtDef); err != nil {
		t.Fatalf("unmarshal default route: %v", err)
	}
	if rtDef.MaxRetries != 2 || rtDef.RetryDelaySec != 900 {
		t.Fatalf("expected default retry policy (2, 900), got (%d, %d)", rtDef.MaxRetries, rtDef.RetryDelaySec)
	}

	// 1b. Out-of-bounds values -> clamped (99 -> 5, 10 -> 60).
	rrRtClamp := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/routes", adminTok, adminPriv, adminCID, map[string]any{
		"code":            "rt_clamp_" + suffix,
		"name":            "限幅重呼路由",
		"direction":       "outbound",
		"did":             "01088887777",
		"trunk_id":        tr.ID,
		"enabled":         true,
		"max_retries":     99,
		"retry_delay_sec": 10,
	}, nil)
	if rrRtClamp.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/routes clamp failed: %d %s", rrRtClamp.Code, rrRtClamp.Body.String())
	}
	var rtClamp store.Route
	if err := json.Unmarshal(rrRtClamp.Body.Bytes(), &rtClamp); err != nil {
		t.Fatalf("unmarshal clamped route: %v", err)
	}
	if rtClamp.MaxRetries != 5 || rtClamp.RetryDelaySec != 60 {
		t.Fatalf("expected clamped retry policy (5, 60), got (%d, %d)", rtClamp.MaxRetries, rtClamp.RetryDelaySec)
	}

	// 1c. Explicit 0 retries + upper clamp (100000 -> 86400).
	rrRtZero := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/routes", adminTok, adminPriv, adminCID, map[string]any{
		"code":            "rt_zero_" + suffix,
		"name":            "关闭重呼路由",
		"direction":       "outbound",
		"did":             "01088887777",
		"trunk_id":        tr.ID,
		"enabled":         true,
		"max_retries":     0,
		"retry_delay_sec": 100000,
	}, nil)
	if rrRtZero.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/routes zero failed: %d %s", rrRtZero.Code, rrRtZero.Body.String())
	}
	var rtZero store.Route
	if err := json.Unmarshal(rrRtZero.Body.Bytes(), &rtZero); err != nil {
		t.Fatalf("unmarshal zero route: %v", err)
	}
	if rtZero.MaxRetries != 0 || rtZero.RetryDelaySec != 86400 {
		t.Fatalf("expected (0, 86400), got (%d, %d)", rtZero.MaxRetries, rtZero.RetryDelaySec)
	}

	// Verify GET /api/v1/routes returns persisted retry policy fields.
	rrRtList := doJSONReq(t, p.Handler(), http.MethodGet, "/api/v1/routes", adminTok, adminPriv, adminCID, nil, nil)
	if rrRtList.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/routes failed: %d %s", rrRtList.Code, rrRtList.Body.String())
	}
	var rtListResp struct {
		Routes []store.Route `json:"routes"`
	}
	if err := json.Unmarshal(rrRtList.Body.Bytes(), &rtListResp); err != nil {
		t.Fatalf("unmarshal routes list: %v", err)
	}
	gotByCode := make(map[string]store.Route, len(rtListResp.Routes))
	for _, r := range rtListResp.Routes {
		gotByCode[r.Code] = r
	}
	if gotByCode[rtDef.Code].MaxRetries != 2 || gotByCode[rtDef.Code].RetryDelaySec != 900 ||
		gotByCode[rtClamp.Code].MaxRetries != 5 || gotByCode[rtClamp.Code].RetryDelaySec != 60 ||
		gotByCode[rtZero.Code].MaxRetries != 0 || gotByCode[rtZero.Code].RetryDelaySec != 86400 {
		t.Fatalf("GET /api/v1/routes retry policy mismatch: %+v", gotByCode)
	}

	// 2. POST /api/v1/batches across all 3 sources (manual, entries with entry_tag, briefs with brief_ids) skipping opt_out.
	entVIP1, err := st.UpsertEntry(ctx, tid, store.Entry{
		ID:    "ent_vip1_" + suffix,
		Name:  "陈女士",
		Phone: "13811110001",
		Tags:  "vip,高意向",
	})
	if err != nil {
		t.Fatalf("UpsertEntry vip1: %v", err)
	}
	entVIPOptOut, err := st.UpsertEntry(ctx, tid, store.Entry{
		ID:     "ent_vip_opt_" + suffix,
		Name:   "退订高意向",
		Phone:  "13811110002",
		Tags:   "vip,高意向",
		OptOut: true,
	})
	if err != nil {
		t.Fatalf("UpsertEntry vip opt_out: %v", err)
	}
	entOther, err := st.UpsertEntry(ctx, tid, store.Entry{
		ID:    "ent_other_" + suffix,
		Name:  "普通客户",
		Phone: "13811110003",
		Tags:  "普通",
	})
	if err != nil {
		t.Fatalf("UpsertEntry other: %v", err)
	}

	// 2a. source=manual (numbers_text + opt_out skipped)
	rrMan := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/batches", adminTok, adminPriv, adminCID, map[string]any{
		"name":         "手动号码批次",
		"source":       "manual",
		"route_id":     rtDef.ID,
		"trunk_id":     tr.ID,
		"numbers_text": "13811110009\n" + entVIPOptOut.Phone,
	}, nil)
	if rrMan.Code != http.StatusAccepted {
		t.Fatalf("manual batch failed: %d %s", rrMan.Code, rrMan.Body.String())
	}
	var manResp struct {
		BatchID       string `json:"batch_id"`
		Queued        int64  `json:"queued"`
		SkippedOptOut int64  `json:"skipped_opt_out"`
	}
	if err := json.Unmarshal(rrMan.Body.Bytes(), &manResp); err != nil {
		t.Fatalf("unmarshal manual batch: %v", err)
	}
	if manResp.Queued != 1 || manResp.SkippedOptOut != 1 {
		t.Fatalf("manual batch expected queued=1 skipped_opt_out=1, got %+v", manResp)
	}

	// 2b. source=entries with entry_tag (never expects targets; skips opt_out & non-matching tags)
	rrEnt := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/batches", adminTok, adminPriv, adminCID, map[string]any{
		"name":      "档案标签批次",
		"source":    "entries",
		"route_id":  rtDef.ID,
		"trunk_id":  tr.ID,
		"entry_tag": "高意向",
	}, nil)
	if rrEnt.Code != http.StatusAccepted {
		t.Fatalf("entries batch failed: %d %s", rrEnt.Code, rrEnt.Body.String())
	}
	var entResp struct {
		BatchID string `json:"batch_id"`
		Queued  int64  `json:"queued"`
	}
	if err := json.Unmarshal(rrEnt.Body.Bytes(), &entResp); err != nil {
		t.Fatalf("unmarshal entries batch: %v", err)
	}
	if entResp.Queued != 1 {
		t.Fatalf("entries batch expected queued=1 (vip1 only, opt_out skipped), got %+v", entResp)
	}
	entCalls, err := st.ListCalls(ctx, tid, store.CallFilter{BatchID: entResp.BatchID, Limit: 10})
	if err != nil || len(entCalls) != 1 || entCalls[0].Callee != entVIP1.Phone || entCalls[0].EntryID != entVIP1.ID {
		t.Fatalf("entries batch calls mismatch: len=%d err=%v calls=%+v", len(entCalls), err, entCalls)
	}

	// 2c. source=briefs with brief_ids -> joins entry phone, entry_id, latest_note -> variables["callback_reason"]
	seedCallID := store.NewUUIDv7()
	if _, err := st.CreateCall(ctx, tid, store.Call{
		ID:        seedCallID,
		Direction: "inbound",
		Caller:    entVIP1.Phone,
		Callee:    "01088887777",
		EntryID:   entVIP1.ID,
		Status:    "completed",
	}); err != nil {
		t.Fatalf("CreateCall seed brief: %v", err)
	}
	brOpen, err := st.CreateBrief(ctx, tid, store.Brief{
		ID:         "br_open_" + suffix,
		CallID:     seedCallID,
		EntryID:    entVIP1.ID,
		Title:      "回访确认合同细节",
		Summary:    "客户希望次日复核条款",
		LatestNote: "请重点核对第三期付款节点",
		Level:      "high",
		Status:     "open",
	})
	if err != nil {
		t.Fatalf("CreateBrief open: %v", err)
	}
	brOptOut, err := st.CreateBrief(ctx, tid, store.Brief{
		ID:         "br_opt_" + suffix,
		CallID:     seedCallID,
		EntryID:    entVIPOptOut.ID,
		Title:      "退订客户待办",
		Summary:    "不应拨打",
		LatestNote: "已退订",
		Level:      "normal",
		Status:     "open",
	})
	if err != nil {
		t.Fatalf("CreateBrief opt_out: %v", err)
	}
	now := time.Now().UTC()
	if _, err := st.CreateBrief(ctx, tid, store.Brief{
		ID:         "br_done_" + suffix,
		CallID:     seedCallID,
		EntryID:    entOther.ID,
		Title:      "已办结待办",
		Summary:    "已解决",
		Level:      "normal",
		Status:     "resolved",
		ResolvedAt: &now,
	}); err != nil {
		t.Fatalf("CreateBrief resolved: %v", err)
	}

	rrBr := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/batches", adminTok, adminPriv, adminCID, map[string]any{
		"name":      "待办回访批次",
		"source":    "briefs",
		"route_id":  rtDef.ID,
		"trunk_id":  tr.ID,
		"brief_ids": []string{brOpen.ID, brOptOut.ID},
	}, nil)
	if rrBr.Code != http.StatusAccepted {
		t.Fatalf("briefs batch failed: %d %s", rrBr.Code, rrBr.Body.String())
	}
	var brResp struct {
		BatchID string `json:"batch_id"`
		Queued  int64  `json:"queued"`
	}
	if err := json.Unmarshal(rrBr.Body.Bytes(), &brResp); err != nil {
		t.Fatalf("unmarshal briefs batch: %v", err)
	}
	if brResp.Queued != 1 {
		t.Fatalf("briefs batch expected queued=1 (opt_out brief skipped), got %+v", brResp)
	}
	brCalls, err := st.ListCalls(ctx, tid, store.CallFilter{BatchID: brResp.BatchID, Limit: 10})
	if err != nil || len(brCalls) != 1 {
		t.Fatalf("briefs batch calls mismatch: len=%d err=%v", len(brCalls), err)
	}
	if brCalls[0].Callee != entVIP1.Phone || brCalls[0].EntryID != entVIP1.ID {
		t.Fatalf("briefs batch call target mismatch: %+v", brCalls[0])
	}
	if !strings.Contains(string(brCalls[0].Meta), "请重点核对第三期付款节点") {
		t.Fatalf("expected brief latest_note in call meta callback_reason, got %s", string(brCalls[0].Meta))
	}

	// 3. POST /api/v1/calls/{id}/claim on inbound call with id=UUIDv7 and ext_call_id=UUIDv4
	// invokes DisconnectAI & BridgeCall with real FreeSWITCH UUIDv4.
	inbDBID := store.NewUUIDv7()
	inbExtUUIDv4 := "550e8400-e29b-41d4-a716-446655440000"
	if _, err := st.CreateCall(ctx, tid, store.Call{
		ID:        inbDBID,
		ExtCallID: inbExtUUIDv4,
		Direction: "inbound",
		Caller:    "13811119999",
		Callee:    "01088887777",
		Status:    "active",
	}); err != nil {
		t.Fatalf("CreateCall inbound dual-id: %v", err)
	}

	rrClaim := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/calls/"+inbDBID+"/claim", adminTok, adminPriv, adminCID, nil, nil)
	if rrClaim.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/calls/{uuidv7}/claim failed: %d %s", rrClaim.Code, rrClaim.Body.String())
	}
	var claimResp struct {
		Claimed      bool   `json:"claimed"`
		CallID       string `json:"call_id"`
		SwitchCallID string `json:"switch_call_id"`
	}
	if err := json.Unmarshal(rrClaim.Body.Bytes(), &claimResp); err != nil {
		t.Fatalf("unmarshal claim resp: %v", err)
	}
	if !claimResp.Claimed || claimResp.CallID != inbDBID || claimResp.SwitchCallID != inbExtUUIDv4 {
		t.Fatalf("unexpected claim response: %+v", claimResp)
	}
	media.mu.Lock()
	gotDisc := append([]string(nil), media.disconnected...)
	gotBridge := append([]string(nil), media.bridged...)
	media.mu.Unlock()
	if len(gotDisc) != 1 || gotDisc[0] != inbExtUUIDv4 {
		t.Fatalf("expected DisconnectAI(%s), got %v", inbExtUUIDv4, gotDisc)
	}
	if len(gotBridge) != 1 || gotBridge[0] != inbExtUUIDv4 {
		t.Fatalf("expected BridgeCall(%s), got %v", inbExtUUIDv4, gotBridge)
	}

	// Second claim using FreeSWITCH UUIDv4 must collide on the same canonical UUIDv7 lock -> 409.
	rrClaimDup := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/calls/"+inbExtUUIDv4+"/claim", adminTok, adminPriv, adminCID, nil, nil)
	if rrClaimDup.Code != http.StatusConflict {
		t.Fatalf("expected 409 on duplicate claim via ext_call_id, got %d %s", rrClaimDup.Code, rrClaimDup.Body.String())
	}

	// 4. GET /api/v1/calls/stats returns SQL-aggregated counts beyond 1,000 rows without any 1,000-row cap.
	bigTargets := make([]store.BatchTarget, 0, 1005)
	for i := 0; i < 1005; i++ {
		bigTargets = append(bigTargets, store.BatchTarget{
			Phone: "1370000" + string(rune('0'+(i/1000)%10)) + string(rune('0'+(i/100)%10)) + string(rune('0'+(i/10)%10)) + string(rune('0'+i%10)),
		})
	}
	if _, err := st.CreateBatch(ctx, tid, store.BatchCreate{
		Name:    "千级SQL聚合压测批次",
		Source:  "manual",
		RouteID: rtDef.ID,
		TrunkID: tr.ID,
		Targets: bigTargets,
	}); err != nil {
		t.Fatalf("CreateBatch 1005: %v", err)
	}
	for _, seed := range []store.Call{
		{ID: store.NewUUIDv7(), Direction: "outbound", Caller: "01088887777", Callee: "13799990001", Status: "dialing"},
		{ID: store.NewUUIDv7(), Direction: "outbound", Caller: "01088887777", Callee: "13799990002", Status: "canceled"},
		{ID: store.NewUUIDv7(), Direction: "outbound", Caller: "01088887777", Callee: "13799990003", Status: "failed", Resolution: "unanswered"},
	} {
		if _, err := st.CreateCall(ctx, tid, seed); err != nil {
			t.Fatalf("CreateCall stats seed: %v", err)
		}
	}

	rrStats := doJSONReq(t, p.Handler(), http.MethodGet, "/api/v1/calls/stats", adminTok, adminPriv, adminCID, nil, nil)
	if rrStats.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/calls/stats failed: %d %s", rrStats.Code, rrStats.Body.String())
	}
	var statsResp struct {
		QueuedCalls     int64 `json:"queued_calls"`
		DialingCalls    int64 `json:"dialing_calls"`
		CanceledCalls   int64 `json:"canceled_calls"`
		UnansweredCalls int64 `json:"unanswered_calls"`
	}
	if err := json.Unmarshal(rrStats.Body.Bytes(), &statsResp); err != nil {
		t.Fatalf("unmarshal stats: %v", err)
	}
	// 1 (manual) + 1 (entries) + 1 (briefs) + 1005 (big batch) = 1008 queued (> 1000!)
	if statsResp.QueuedCalls != 1008 || statsResp.DialingCalls != 1 || statsResp.CanceledCalls != 1 || statsResp.UnansweredCalls != 1 {
		t.Fatalf("expected SQL-aggregated stats (1008, 1, 1, 1), got %+v", statsResp)
	}
}
