package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"vox/internal/mcp"
	"vox/internal/outbox"
	"vox/internal/sip"
	"vox/internal/store"
	"vox/internal/trunk"
	"vox/packs"
)

type recordedSteerEvent struct {
	TenantID  string
	CallID    string
	Directive string
	SpeakNow  bool
}

type recordedTransferEvent struct {
	TenantID string
	CallID   string
	Mode     string
	Target   string
	Reason   string
	Summary  string
}

type memCallSteerer struct {
	mu          sync.Mutex
	active      map[string]string // callID -> tenantID
	steered     []recordedSteerEvent
	steerErr    error
}

func (m *memCallSteerer) SteerCall(_ context.Context, tenantID, callID, directive string, speakNow bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.steerErr != nil {
		return m.steerErr
	}
	if owner, ok := m.active[callID]; !ok || owner != tenantID {
		return errCallNotActive
	}
	m.steered = append(m.steered, recordedSteerEvent{
		TenantID:  tenantID,
		CallID:    callID,
		Directive: directive,
		SpeakNow:  speakNow,
	})
	return nil
}

func (m *memCallSteerer) HasActiveCall(tenantID, callID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	owner, ok := m.active[callID]
	return ok && owner == tenantID
}

type memEventBroadcaster struct {
	mu        sync.Mutex
	steered   []recordedSteerEvent
	transfers []recordedTransferEvent
}

func (m *memEventBroadcaster) EmitCallSteered(tenantID, callID, directive string, speakNow bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.steered = append(m.steered, recordedSteerEvent{
		TenantID:  tenantID,
		CallID:    callID,
		Directive: directive,
		SpeakNow:  speakNow,
	})
}

func (m *memEventBroadcaster) EmitCallTransfer(tenantID, callID, mode, target, reason, summary string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.transfers = append(m.transfers, recordedTransferEvent{
		TenantID: tenantID,
		CallID:   callID,
		Mode:     mode,
		Target:   target,
		Reason:   reason,
		Summary:  summary,
	})
}

type memHandoffBridge struct {
	mu           sync.Mutex
	disconnected []string
	bridged      []string
	overflowed   []sip.OverflowRequest
	overflowRes  sip.OverflowResult
}

func (m *memHandoffBridge) DisconnectAI(callID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.disconnected = append(m.disconnected, callID)
	return nil
}

func (m *memHandoffBridge) BridgeCall(_ context.Context, tenantID, callID, agentUserID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.bridged = append(m.bridged, tenantID+":"+callID+"->"+agentUserID)
	return nil
}

func (m *memHandoffBridge) OverflowCall(_ context.Context, req sip.OverflowRequest) (sip.OverflowResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.overflowed = append(m.overflowed, req)
	res := m.overflowRes
	if res.DutyPhone == "" && len(req.DutyPhones) > 0 {
		res.DutyPhone = req.DutyPhones[0]
	}
	return res, nil
}

func openCallLoopTestPG(t *testing.T) *store.Store {
	dsn := strings.TrimSpace(os.Getenv("VOX_TEST_PG_DSN"))
	if dsn == "" {
		t.Skip("VOX_TEST_PG_DSN is not set; skipping PG call-loop integration test")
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
	const roleName = "vox_loop_test_app"
	const rolePass = "vox_loop_test_secret_2026"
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

func TestVoxCallHubSteerTransferWhitelistAndAudit(t *testing.T) {
	pg := openCallLoopTestPG(t)
	ctx := context.Background()

	tid := "t_hub_" + store.NewUUIDv7()
	const allowedDutyPhone = "13900139000"
	const rogueExternalPhone = "19988887777"

	tenantMeta, err := json.Marshal(map[string]any{
		"duty_phones": []string{allowedDutyPhone},
	})
	if err != nil {
		t.Fatalf("marshal tenant meta: %v", err)
	}
	if _, err := pg.UpsertTenant(ctx, store.Tenant{
		TenantID: tid,
		Name:     "CallHub Test Org",
		Edition:  "onprem",
		Status:   "active",
		GroupID:  "grp_hub_1",
		Meta:     tenantMeta,
	}); err != nil {
		t.Fatalf("UpsertTenant: %v", err)
	}

	ent, _, err := pg.EnsureEntryByPhone(ctx, tid, "13800138001", "张先生")
	if err != nil {
		t.Fatalf("EnsureEntryByPhone: %v", err)
	}
	callID := store.NewUUIDv7()
	if _, err := pg.CreateCall(ctx, tid, store.Call{
		ID:        callID,
		EntryID:   ent.ID,
		Direction: "outbound",
		Caller:    "01088880000",
		Callee:    "13800138001",
		Status:    "active",
		Summary:   "设备巡检时间确认",
	}); err != nil {
		t.Fatalf("CreateCall: %v", err)
	}
	if _, err := pg.CreateBrief(ctx, tid, store.Brief{
		ID:      "brf_" + store.NewUUIDv7(),
		CallID:  callID,
		EntryID: ent.ID,
		Title:   "巡检改约跟进",
		Summary: "客户希望周四下午确认",
		Level:   "info",
		Status:  "open",
	}); err != nil {
		t.Fatalf("CreateBrief: %v", err)
	}

	steerer := &memCallSteerer{
		active: map[string]string{callID: tid},
	}
	broadcaster := &memEventBroadcaster{}
	bridge := &memHandoffBridge{
		overflowRes: sip.OverflowResult{Bridged: true, DutyPhone: allowedDutyPhone, Attempts: 1},
	}
	hub := &voxCallHub{
		pgStore: pg,
		mediaWS: steerer,
		bridge:  bridge,
		hub:     broadcaster,
	}

	// 1. ListBriefs enriches customer name & phone and filters by query.
	briefsOut, err := hub.ListBriefs(ctx, tid, mcp.ListBriefsInput{Query: "张先生", Limit: 10})
	if err != nil {
		t.Fatalf("ListBriefs: %v", err)
	}
	if briefsOut.Total != 1 || briefsOut.Items[0].CustomerName != "张先生" || briefsOut.Items[0].Phone != "13800138001" {
		t.Fatalf("unexpected ListBriefs output: %+v", briefsOut)
	}

	// 2. UpdateBrief appends follow-up note & resolves brief.
	updOut, err := hub.UpdateBrief(ctx, tid, mcp.UpdateBriefInput{
		BriefID:    briefsOut.Items[0].ID,
		OutcomeTag: "confirmed",
		Note:       "已确认周四15:00到场",
		Resolve:    true,
	})
	if err != nil {
		t.Fatalf("UpdateBrief: %v", err)
	}
	if !updOut.Resolved || updOut.Status != "resolved" || updOut.LatestNote != "已确认周四15:00到场" {
		t.Fatalf("unexpected UpdateBrief output: %+v", updOut)
	}

	// 3. GetCall single detail + recent list.
	detailOut, err := hub.GetCall(ctx, tid, mcp.GetCallInput{CallID: callID})
	if err != nil {
		t.Fatalf("GetCall(single): %v", err)
	}
	if detailOut.Call == nil || detailOut.Call.CustomerName != "张先生" || detailOut.Call.BriefID == "" {
		t.Fatalf("unexpected GetCall detail: %+v", detailOut.Call)
	}
	listOut, err := hub.GetCall(ctx, tid, mcp.GetCallInput{Limit: 5})
	if err != nil {
		t.Fatalf("GetCall(list): %v", err)
	}
	if len(listOut.Calls) == 0 || listOut.Calls[0].CallID != callID {
		t.Fatalf("unexpected GetCall list: %+v", listOut.Calls)
	}

	// 4. SteerCall succeeds for active call, emits WS event, and writes audit.
	steerOut, err := hub.SteerCall(ctx, tid, mcp.SteerCallInput{
		CallID:    callID,
		Directive: "请补充说明巡检不产生额外费用",
		SpeakNow:  true,
	})
	if err != nil {
		t.Fatalf("SteerCall: %v", err)
	}
	if !steerOut.Applied || !steerOut.SpeakNow {
		t.Fatalf("unexpected SteerCall output: %+v", steerOut)
	}
	if len(broadcaster.steered) != 1 || broadcaster.steered[0].Directive != "请补充说明巡检不产生额外费用" {
		t.Fatalf("expected 1 call.steered broadcast, got %+v", broadcaster.steered)
	}
	// Cross-tenant steer must fail.
	if _, err := hub.SteerCall(ctx, "t_other", mcp.SteerCallInput{CallID: callID, Directive: "越权"}); err == nil {
		t.Fatal("expected cross-tenant SteerCall to fail")
	}

	// 5. TransferCall(duty_phone) MUST reject arbitrary external number BEFORE DisconnectAI/OverflowCall.
	if _, err := hub.TransferCall(ctx, tid, mcp.TransferCallInput{
		CallID: callID,
		Mode:   mcp.TransferModeDutyPhone,
		Target: rogueExternalPhone,
		Reason: "尝试盗拨外部号码",
	}); !errors.Is(err, errDutyPhoneForbidden) {
		t.Fatalf("expected errDutyPhoneForbidden for unregistered number, got %v", err)
	}
	if len(bridge.disconnected) != 0 || len(bridge.overflowed) != 0 {
		t.Fatalf("rejected duty_phone transfer must not disconnect AI or call overflow: disc=%v ov=%v", bridge.disconnected, bridge.overflowed)
	}

	// 6. TransferCall(seat, target="") broadcasts slide-claim card after DisconnectAI.
	seatSlideOut, err := hub.TransferCall(ctx, tid, mcp.TransferCallInput{
		CallID: callID,
		Mode:   mcp.TransferModeSeat,
		Reason: "客户要求专席人工确认合同细节",
	})
	if err != nil {
		t.Fatalf("TransferCall(seat broadcast): %v", err)
	}
	if seatSlideOut.Status != "ringing_seats" || !seatSlideOut.Transferred {
		t.Fatalf("unexpected seat broadcast output: %+v", seatSlideOut)
	}
	if len(bridge.disconnected) != 1 || len(bridge.bridged) != 0 {
		t.Fatalf("expected DisconnectAI without direct BridgeCall: disc=%v bridged=%v", bridge.disconnected, bridge.bridged)
	}

	// 7. TransferCall(seat, target="agent_07") calls BridgeCall.
	seatDirectOut, err := hub.TransferCall(ctx, tid, mcp.TransferCallInput{
		CallID: callID,
		Mode:   mcp.TransferModeSeat,
		Target: "agent_07",
		Reason: "直连值班专席",
	})
	if err != nil {
		t.Fatalf("TransferCall(seat direct): %v", err)
	}
	if seatDirectOut.Status != "bridged" || len(bridge.bridged) != 1 {
		t.Fatalf("expected direct seat bridge: out=%+v bridged=%v", seatDirectOut, bridge.bridged)
	}

	// 8. TransferCall(duty_phone) with whitelisted duty phone succeeds via OverflowCall.
	dutyOut, err := hub.TransferCall(ctx, tid, mcp.TransferCallInput{
		CallID: callID,
		Mode:   mcp.TransferModeDutyPhone,
		Target: allowedDutyPhone,
		Reason: "紧急升级值班主管",
	})
	if err != nil {
		t.Fatalf("TransferCall(duty_phone allowed): %v", err)
	}
	if dutyOut.Status != "overflow_bridged" || !dutyOut.Transferred || len(bridge.overflowed) != 1 {
		t.Fatalf("expected allowed duty_phone overflow: out=%+v ov=%+v", dutyOut, bridge.overflowed)
	}

	// 9. Verify audit trail contains both call.steer and call.transfer entries.
	audits, err := pg.ListAudits(ctx, tid, store.AuditFilter{Limit: 20})
	if err != nil {
		t.Fatalf("ListAudits: %v", err)
	}
	var steerAudits, transferAudits int
	for _, a := range audits {
		if a.Action == "call.steer" && a.TargetID == callID {
			steerAudits++
		}
		if a.Action == "call.transfer" && a.TargetID == callID {
			transferAudits++
		}
	}
	if steerAudits < 1 || transferAudits < 3 {
		t.Fatalf("expected >=1 call.steer and >=3 call.transfer audits, got steer=%d transfer=%d", steerAudits, transferAudits)
	}
}

func TestRecoverQueuedCallsPG(t *testing.T) {
	pg := openCallLoopTestPG(t)
	ctx := context.Background()

	tid := "t_rec_" + store.NewUUIDv7()
	if _, err := pg.UpsertTenant(ctx, store.Tenant{
		TenantID: tid,
		Name:     "Recovery Test Org",
		Edition:  "onprem",
		Status:   "active",
	}); err != nil {
		t.Fatalf("UpsertTenant: %v", err)
	}

	wantCalls := map[string]bool{}
	for i := 0; i < 3; i++ {
		cid := store.NewUUIDv7()
		wantCalls[cid] = true
		metaBytes, _ := json.Marshal(map[string]any{
			"customer_name": "待恢复客户",
			"variables": map[string]string{
				"callback_reason": "重启续跑测试",
			},
		})
		if _, err := pg.CreateCall(ctx, tid, store.Call{
			ID:        cid,
			BatchID:   "bat_recover_1",
			Direction: "outbound",
			Caller:    "01088880000",
			Callee:    "1380013801" + string(rune('0'+i)),
			Status:    "queued",
			Meta:      metaBytes,
		}); err != nil {
			t.Fatalf("CreateCall #%d: %v", i, err)
		}
	}

	var mu sync.Mutex
	originated := map[string]trunk.DialTask{}
	doneCh := make(chan struct{}, len(wantCalls))

	pool := trunk.NewDialPool(trunk.DialPoolConfig{
		Workers:  4,
		QueueCap: 256,
	}, trunk.DialHooks{
		Originate: func(_ context.Context, task trunk.DialTask) error {
			mu.Lock()
			originated[task.CallID] = task
			_, wanted := wantCalls[task.CallID]
			mu.Unlock()
			if wanted {
				doneCh <- struct{}{}
			}
			return nil
		},
	})
	poolCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	pool.Start(poolCtx)
	defer func() {
		drainCtx, dCancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = pool.Drain(drainCtx)
		dCancel()
	}()

	n, err := recoverQueuedCalls(ctx, pg, pool, nil)
	if err != nil {
		t.Fatalf("recoverQueuedCalls: %v", err)
	}
	if n < 3 {
		t.Fatalf("expected at least 3 recovered calls, got %d", n)
	}

	timeout := time.NewTimer(3 * time.Second)
	defer timeout.Stop()
	for i := 0; i < 3; i++ {
		select {
		case <-doneCh:
		case <-timeout.C:
			t.Fatalf("timed out waiting for recovered calls to originate")
		}
	}

	mu.Lock()
	for cid := range wantCalls {
		task, ok := originated[cid]
		if !ok {
			t.Errorf("recovered call %s was not originated", cid)
			continue
		}
		if task.Variables["callback_reason"] != "重启续跑测试" {
			t.Errorf("call %s missing callback_reason variable: %+v", cid, task.Variables)
		}
	}
	mu.Unlock()
}

func TestSyncDSBotStateCapabilitiesCallOpsAndVoiceStudio(t *testing.T) {
	dshHome := t.TempDir()
	botDir := filepath.Join(dshHome, "bot")
	if err := os.MkdirAll(botDir, 0o750); err != nil {
		t.Fatalf("mkdir bot dir: %v", err)
	}
	seedState := `{"version":1,"bots":{"b1":{"name":"KeepMe"}},"capabilities":{"items":{"custom":{"kind":"skill"}}}}`
	if err := os.WriteFile(filepath.Join(botDir, "state.json"), []byte(seedState), 0o644); err != nil {
		t.Fatalf("write seed state.json: %v", err)
	}

	const mcpURL = "http://127.0.0.1:8090/mcp"
	if err := syncVoiceStudioSkill("", dshHome, mcpURL); err != nil {
		t.Fatalf("syncVoiceStudioSkill #1: %v", err)
	}

	for _, skill := range []string{"voice-studio", "call-ops"} {
		dst := filepath.Join(dshHome, "skills", skill, "SKILL.md")
		data, err := os.ReadFile(dst)
		if err != nil || len(data) == 0 {
			t.Fatalf("expected non-empty %s SKILL.md at %s: err=%v", skill, dst, err)
		}
	}
	if strings.TrimSpace(packs.CallOpsSkillMD) == "" {
		t.Fatal("packs.CallOpsSkillMD must be embedded")
	}

	raw, err := os.ReadFile(filepath.Join(botDir, "state.json"))
	if err != nil {
		t.Fatalf("read state.json: %v", err)
	}
	var st map[string]any
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatalf("unmarshal state.json: %v", err)
	}
	caps := st["capabilities"].(map[string]any)
	items := caps["items"].(map[string]any)
	for _, key := range []string{"custom", "voice-studio", "call-ops", "vox-mcp"} {
		if _, ok := items[key]; !ok {
			t.Fatalf("missing capabilities.items[%q] in state.json", key)
		}
	}

	// Idempotency: modify call-ops description and re-run; must not overwrite existing capability.
	items["call-ops"].(map[string]any)["description"] = "custom-call-ops-desc"
	patched, _ := json.MarshalIndent(st, "", "  ")
	if err := os.WriteFile(filepath.Join(botDir, "state.json"), patched, 0o644); err != nil {
		t.Fatalf("write patched state.json: %v", err)
	}
	if err := syncVoiceStudioSkill("", dshHome, mcpURL); err != nil {
		t.Fatalf("syncVoiceStudioSkill #2: %v", err)
	}
	raw2, _ := os.ReadFile(filepath.Join(botDir, "state.json"))
	var st2 map[string]any
	_ = json.Unmarshal(raw2, &st2)
	gotDesc := st2["capabilities"].(map[string]any)["items"].(map[string]any)["call-ops"].(map[string]any)["description"]
	if gotDesc != "custom-call-ops-desc" {
		t.Fatalf("syncVoiceStudioSkill overwrote existing call-ops capability: %v", gotDesc)
	}
}

func TestEnqueueCallQueueAndOriginateWithMedia(t *testing.T) {
	// 1. Start a local in-process TCP ESL listener to capture the exact originate command.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen esl: %v", err)
	}
	defer func() { _ = ln.Close() }()

	var (
		cmdMu sync.Mutex
		cmds  []string
	)
	go func() {
		conn, aErr := ln.Accept()
		if aErr != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = conn.Write([]byte("Content-Type: auth/request\n\n"))
		buf := make([]byte, 8192)
		for {
			n, rErr := conn.Read(buf)
			if rErr != nil {
				return
			}
			chunk := string(buf[:n])
			cmdMu.Lock()
			cmds = append(cmds, chunk)
			cmdMu.Unlock()
			if strings.Contains(chunk, "auth ") {
				_, _ = conn.Write([]byte("Content-Type: command/reply\nReply-Text: +OK accepted\n\n"))
			} else if strings.Contains(chunk, "event ") {
				_, _ = conn.Write([]byte("Content-Type: command/reply\nReply-Text: +OK event listener enabled\n\n"))
			} else if strings.Contains(chunk, "api originate") {
				_, _ = conn.Write([]byte("Content-Type: api/response\nContent-Length: 14\n\n+OK call-uuid\n"))
			}
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	eslCli, err := sip.DialESL(ctx, ln.Addr().String(), "ClueCon")
	if err != nil {
		t.Fatalf("DialESL: %v", err)
	}
	defer func() { _ = eslCli.Close() }()

	doneCh := make(chan string, 2)
	pool := trunk.NewDialPool(trunk.DialPoolConfig{
		Workers:  2,
		QueueCap: 8,
	}, trunk.DialHooks{
		Originate: func(oCtx context.Context, task trunk.DialTask) error {
			oErr := originateWithMedia(
				oCtx, eslCli, nil, nil, nil,
				"ws://voxd:8090/internal/media/ws", "tok_secret_123",
				task, "rt_out_1", "01088880000",
				sip.TrunkSnapshot{}, store.Trunk{}, false, nil,
			)
			if oErr == nil {
				doneCh <- task.CallID
			}
			return oErr
		},
	})
	pool.Start(ctx)
	defer func() {
		dCtx, dCancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = pool.Drain(dCtx)
		dCancel()
	}()

	payload, _ := json.Marshal(callQueuePayload{
		RoutePattern: "rt_out_1",
		BatchID:      "bat_media_1",
		RouteID:      "rt_out_1",
		TrunkID:      "trk_1",
		Targets: []callQueueTargetRecord{
			{
				CallID:  "call_out_1",
				EntryID: "ent_out_1",
				Phone:   "13800138099",
				Name:    "李女士",
			},
		},
	})
	if err := enqueueCallQueueIntoDialPool(ctx, outbox.Record{
		ID:             "ob_1",
		TenantID:       "local",
		Topic:          outbox.TopicCallQueue,
		IdempotencyKey: "batch_q:bat_media_1",
		Payload:        payload,
	}, nil, pool, nil, nil); err != nil {
		t.Fatalf("enqueueCallQueueIntoDialPool: %v", err)
	}

	select {
	case cid := <-doneCh:
		if cid != "call_out_1" {
			t.Fatalf("unexpected call_id %q", cid)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for DialPool originate")
	}

	cmdMu.Lock()
	joined := strings.Join(cmds, "\n")
	cmdMu.Unlock()
	for _, want := range []string{
		"api_on_answer='uuid_audio_stream call_out_1 start ws://voxd:8090/internal/media/ws?",
		"call_id=call_out_1",
		"direction=outbound",
		"tenant_id=local",
		"entry_id=ent_out_1",
		"batch_id=bat_media_1",
		"media_token=tok_secret_123",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("originate ESL command missing %q; got:\n%s", want, joined)
		}
	}
}

type memTrunkLeaseGate struct {
	mu       sync.Mutex
	reserved map[string]string
	released map[string]string
	relCh    chan string
}

func (g *memTrunkLeaseGate) ReserveOutbound(_ context.Context, trunkID, _, callID, _ string, _ trunk.TrunkQuota, _ time.Time) (trunk.Decision, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.reserved == nil {
		g.reserved = map[string]string{}
	}
	g.reserved[callID] = trunkID
	return trunk.Decision{Allowed: true}, nil
}

func (g *memTrunkLeaseGate) ReleaseCall(_ context.Context, trunkID, callID string) error {
	g.mu.Lock()
	if g.released == nil {
		g.released = map[string]string{}
	}
	g.released[callID] = trunkID
	ch := g.relCh
	g.mu.Unlock()
	if ch != nil {
		ch <- trunkID
	}
	return nil
}

func TestDialPoolReleaseUsesResolvedTrunkIDOnOriginateFail(t *testing.T) {
	gate := &memTrunkLeaseGate{relCh: make(chan string, 1)}
	pool := newRuntimeDialPool(dialPoolDeps{
		leaseGate: gate,
		// MediaBridge is nil, so Originate deterministically fails and triggers Release.
	})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	pool.Start(ctx)
	defer func() {
		dCtx, dCancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = pool.Drain(dCtx)
		dCancel()
	}()

	const cid = "call_lease_check_1"
	if err := pool.Submit(ctx, trunk.DialTask{
		TenantID: "local",
		CallID:   cid,
		RouteID:  "rt_lease_fallback",
		TrunkID:  "",
		Phone:    "13800138088",
	}); err != nil {
		t.Fatalf("pool.Submit: %v", err)
	}

	select {
	case releasedTrunk := <-gate.relCh:
		gate.mu.Lock()
		reservedTrunk := gate.reserved[cid]
		gate.mu.Unlock()
		if reservedTrunk == "" || releasedTrunk != reservedTrunk {
			t.Fatalf("lease trunk mismatch: reserved=%q released=%q", reservedTrunk, releasedTrunk)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for ReleaseCall after Originate failure")
	}
}

func TestLoadRouteRetryPolicyPG(t *testing.T) {
	pg := openCallLoopTestPG(t)
	ctx := context.Background()

	tid := "t_retry_" + store.NewUUIDv7()
	if _, err := pg.UpsertTenant(ctx, store.Tenant{
		TenantID: tid,
		Name:     "Retry Policy Org",
		Edition:  "onprem",
		Status:   "active",
	}); err != nil {
		t.Fatalf("UpsertTenant: %v", err)
	}
	rt, err := pg.BindRoute(ctx, tid, store.Route{
		ID:        "rt_retry_custom",
		Code:      "rt_retry_custom",
		Name:      "Custom Retry Route",
		Direction: "outbound",
		DID:       "01088889999",
		Enabled:   true,
	})
	if err != nil {
		t.Fatalf("BindRoute: %v", err)
	}
	if err := pg.WithTx(ctx, tid, func(tx pgx.Tx) error {
		_, uErr := tx.Exec(ctx, `UPDATE routes SET max_retries = 5, retry_delay_sec = 300 WHERE tenant_id = $1 AND id = $2`, tid, rt.ID)
		return uErr
	}); err != nil {
		t.Fatalf("update route retry columns: %v", err)
	}

	gotMax, gotDelay := loadRouteRetryPolicy(ctx, pg, tid, rt.ID)
	if gotMax != 5 || gotDelay != 300 {
		t.Fatalf("expected (5, 300), got (%d, %d)", gotMax, gotDelay)
	}

	defMax, defDelay := loadRouteRetryPolicy(ctx, pg, tid, "nonexistent_route")
	if defMax != 2 || defDelay != 900 {
		t.Fatalf("expected default (2, 900), got (%d, %d)", defMax, defDelay)
	}
}
