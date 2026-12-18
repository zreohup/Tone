package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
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

	"tone/internal/api"
	"tone/internal/mcp"
	"tone/internal/outbox"
	"tone/internal/sip"
	"tone/internal/store"
	"tone/internal/tenant"
	"tone/internal/trunk"
	"tone/packs"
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

func (m *memCallSteerer) ResolveSwitchUUID(tenantID, idOrExt string) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if owner, ok := m.active[idOrExt]; ok && owner == tenantID {
		return idOrExt, true
	}
	return "", false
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
	dsn := strings.TrimSpace(os.Getenv("TONE_TEST_PG_DSN"))
	if dsn == "" {
		t.Skip("TONE_TEST_PG_DSN is not set; skipping PG call-loop integration test")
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
	const roleName = "tone_loop_test_app"
	const rolePass = "tone_loop_test_secret_2026"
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

func TestToneCallHubSteerTransferWhitelistAndAudit(t *testing.T) {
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
	hub := &toneCallHub{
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
	for _, key := range []string{"custom", "voice-studio", "call-ops", "tone-mcp"} {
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
				"ws://toned:8090/internal/media/ws", "tok_secret_123",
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
		"api_on_answer='uuid_audio_stream call_out_1 start ws://toned:8090/internal/media/ws?",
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

func TestConcurrentCallQueueAndRecoverQueuedCallsSingleDialPG(t *testing.T) {
	pg := openCallLoopTestPG(t)
	ctx := context.Background()

	suffix := store.NewUUIDv7()[24:]
	tid := "t_cas_" + suffix
	if _, err := pg.UpsertTenant(ctx, store.Tenant{
		TenantID: tid,
		Name:     "CAS Single Dial Org",
		Edition:  "onprem",
		Status:   "active",
	}); err != nil {
		t.Fatalf("UpsertTenant: %v", err)
	}
	rt, err := pg.BindRoute(ctx, tid, store.Route{
		ID:            "rt_cas_" + suffix,
		Code:          "rt_cas_" + suffix,
		Name:          "CAS Outbound Route",
		Direction:     "outbound",
		DID:           "01088881001",
		Enabled:       true,
		MaxRetries:    2,
		RetryDelaySec: 300,
	})
	if err != nil {
		t.Fatalf("BindRoute: %v", err)
	}

	enq, err := pg.EnqueueOutboundCall(ctx, tid, store.OutboundEnqueueReq{
		Phone:        "13800138111",
		CustomerName: "并发测试客户",
		RouteID:      rt.ID,
		AttemptNo:    1,
		DedupKey:     "cas_race_" + suffix,
	})
	if err != nil {
		t.Fatalf("EnqueueOutboundCall: %v", err)
	}

	// Read the outbox record created by EnqueueOutboundCall.
	var rawPayload []byte
	if err := pg.WithTx(ctx, tid, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT payload::text
			FROM outbox
			WHERE tenant_id = $1 AND topic = 'call_queue' AND dedup_key = $2
			LIMIT 1
		`, tid, "cas_race_"+suffix).Scan(&rawPayload)
	}); err != nil {
		t.Fatalf("load outbox call_queue row: %v", err)
	}

	var (
		mu       sync.Mutex
		dialHits = map[string]int{}
		dialCh   = make(chan string, 4)
	)
	pool := trunk.NewDialPool(trunk.DialPoolConfig{
		Workers:  4,
		QueueCap: 32,
	}, trunk.DialHooks{
		Originate: func(_ context.Context, task trunk.DialTask) error {
			mu.Lock()
			dialHits[task.CallID]++
			mu.Unlock()
			if task.CallID == enq.CallID {
				dialCh <- task.CallID
			}
			return nil
		},
	})
	poolCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	pool.Start(poolCtx)
	defer func() {
		dCtx, dCancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = pool.Drain(dCtx)
		dCancel()
	}()

	startBarrier := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-startBarrier
		if err := enqueueCallQueueIntoDialPool(ctx, outbox.Record{
			ID:             "ob_cas_" + suffix,
			TenantID:       tid,
			Topic:          outbox.TopicCallQueue,
			IdempotencyKey: "cas_race_" + suffix,
			Payload:        rawPayload,
		}, pg, pool, nil, nil); err != nil {
			t.Errorf("enqueueCallQueueIntoDialPool: %v", err)
		}
	}()
	go func() {
		defer wg.Done()
		<-startBarrier
		if _, err := recoverQueuedCalls(ctx, pg, pool, nil); err != nil {
			t.Errorf("recoverQueuedCalls: %v", err)
		}
	}()
	close(startBarrier)
	wg.Wait()

	select {
	case cid := <-dialCh:
		if cid != enq.CallID {
			t.Fatalf("unexpected originated call_id %q", cid)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for CAS single dial")
	}

	// Drain pool to ensure no second originate was queued.
	drainCtx, dCancel := context.WithTimeout(context.Background(), 2*time.Second)
	_ = pool.Drain(drainCtx)
	dCancel()

	mu.Lock()
	hits := dialHits[enq.CallID]
	mu.Unlock()
	if hits != 1 {
		t.Fatalf("expected exactly 1 originate for %s under concurrent enqueue+recover, got %d", enq.CallID, hits)
	}

	callRow, err := pg.GetCallByAnyID(ctx, tid, enq.CallID)
	if err != nil {
		t.Fatalf("GetCallByAnyID: %v", err)
	}
	if callRow.Status != "dialing" {
		t.Fatalf("expected call status 'dialing' after CAS claim, got %q", callRow.Status)
	}
}

func TestUnansweredOutboundAutoRetrySchedulingPG(t *testing.T) {
	pg := openCallLoopTestPG(t)
	ctx := context.Background()

	suffix := store.NewUUIDv7()[24:]
	tid := "t_retry_auto_" + suffix
	if _, err := pg.UpsertTenant(ctx, store.Tenant{
		TenantID: tid,
		Name:     "Auto Retry Org",
		Edition:  "onprem",
		Status:   "active",
		GroupID:  "grp_retry_" + suffix,
	}); err != nil {
		t.Fatalf("UpsertTenant: %v", err)
	}
	rt, err := pg.BindRoute(ctx, tid, store.Route{
		ID:            "rt_retry_" + suffix,
		Code:          "rt_retry_" + suffix,
		Name:          "Retry Route",
		Direction:     "outbound",
		DID:           "01088882001",
		Enabled:       true,
		MaxRetries:    2,
		RetryDelaySec: 300,
	})
	if err != nil {
		t.Fatalf("BindRoute: %v", err)
	}

	// Path A: DialPool OnSettled with attempt_no=1, max_retries=2, retry_delay_sec=300.
	enqA, err := pg.EnqueueOutboundCall(ctx, tid, store.OutboundEnqueueReq{
		Phone:        "13800138222",
		CustomerName: "未接重呼客户",
		RouteID:      rt.ID,
		AttemptNo:    1,
		DedupKey:     "retry_a_" + suffix,
	})
	if err != nil {
		t.Fatalf("EnqueueOutboundCall A: %v", err)
	}

	pool := newRuntimeDialPool(dialPoolDeps{
		PGStore: pg,
		// MediaBridge nil forces Originate failure -> OnSettled unanswered path.
	})
	poolCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	pool.Start(poolCtx)
	if err := pool.Submit(poolCtx, trunk.DialTask{
		TenantID:      tid,
		CallID:        enqA.CallID,
		RouteID:       rt.ID,
		EntryID:       enqA.EntryID,
		Phone:         "13800138222",
		Name:          "未接重呼客户",
		AttemptNo:     1,
		MaxRetries:    2,
		RetryDelaySec: 300,
	}); err != nil {
		t.Fatalf("pool.Submit: %v", err)
	}
	dCtx, dCancel := context.WithTimeout(context.Background(), 3*time.Second)
	_ = pool.Drain(dCtx)
	dCancel()

	callA, err := pg.GetCallByAnyID(ctx, tid, enqA.CallID)
	if err != nil {
		t.Fatalf("GetCallByAnyID A: %v", err)
	}
	if callA.Status != "failed" || callA.Resolution != "unanswered" {
		t.Fatalf("expected failed/unanswered for call A, got %s/%s", callA.Status, callA.Resolution)
	}

	briefsA, err := pg.ListBriefsFiltered(ctx, tid, store.BriefFilter{CallID: enqA.CallID, Limit: 5})
	if err != nil {
		t.Fatalf("ListBriefsFiltered A: %v", err)
	}
	if len(briefsA) != 1 {
		t.Fatalf("expected 1 scheduled retry brief for call A, got %d", len(briefsA))
	}
	brA := briefsA[0]
	if brA.Status != "scheduled" || !brA.AutoCallback || brA.RemindAt == nil {
		t.Fatalf("expected scheduled auto_callback brief with remind_at, got %+v", brA)
	}
	if !strings.Contains(brA.LatestNote, "attempt_no=2") {
		t.Fatalf("expected attempt_no=2 in brief latest_note, got %q", brA.LatestNote)
	}

	var evRawA []byte
	if err := pg.WithTx(ctx, tid, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT payload::text
			FROM outbox
			WHERE tenant_id = $1 AND topic = 'call_completed' AND dedup_key = $2
			LIMIT 1
		`, tid, "call_done:"+enqA.CallID).Scan(&evRawA)
	}); err != nil {
		t.Fatalf("query call_completed outbox A: %v", err)
	}
	var evA outbox.CallCompletedEvent
	if err := json.Unmarshal(evRawA, &evA); err != nil {
		t.Fatalf("unmarshal call_completed A: %v", err)
	}
	if evA.AutoScheduledAt == "" {
		t.Fatalf("expected non-empty auto_scheduled_at in call_completed event, got %+v", evA)
	}
	if evA.AutoScheduledAt != brA.RemindAt.UTC().Format(time.RFC3339) {
		t.Fatalf("auto_scheduled_at mismatch: ev=%q brief=%q", evA.AutoScheduledAt, brA.RemindAt.UTC().Format(time.RFC3339))
	}

	// Path B: settleUnansweredOutboundLeg when attempt_no > max_retries (attempt_no=3, max_retries=2) must NOT schedule.
	enqB, err := pg.EnqueueOutboundCall(ctx, tid, store.OutboundEnqueueReq{
		Phone:        "13800138223",
		CustomerName: "重试耗尽客户",
		RouteID:      rt.ID,
		AttemptNo:    3,
		DedupKey:     "retry_b_" + suffix,
	})
	if err != nil {
		t.Fatalf("EnqueueOutboundCall B: %v", err)
	}
	settleUnansweredOutboundLeg(ctx, pg, tid, enqB.CallID, &sip.Event{
		Headers: map[string]string{
			"Caller-Destination-Number": "13800138223",
			"Hangup-Cause":              "NO_ANSWER",
			"variable_tone_entry_id":     enqB.EntryID,
			"variable_tone_route_id":     rt.ID,
		},
	}, nil)

	briefsB, err := pg.ListBriefsFiltered(ctx, tid, store.BriefFilter{CallID: enqB.CallID, Limit: 5})
	if err != nil {
		t.Fatalf("ListBriefsFiltered B: %v", err)
	}
	for _, br := range briefsB {
		if br.Status == "scheduled" || br.AutoCallback || br.RemindAt != nil {
			t.Fatalf("expected 0 scheduled retry briefs when attempt_no(3) > max_retries(2), got %+v", br)
		}
	}
	if len(briefsB) != 1 || briefsB[0].Status != "open" || briefsB[0].OutcomeTag != "retries_exhausted" {
		t.Fatalf("expected 1 open retries_exhausted brief when retries exhausted, got %+v", briefsB)
	}

	// Path C: Aborted batch via AbortBatchCalls (stored as JSON array in tenants.meta["batches"])
	// with kv == nil must NOT schedule a retry brief when an in-flight dialing leg hangs up unanswered.
	bat, err := pg.CreateBatch(ctx, tid, store.BatchCreate{
		Name:    "急停回归批次",
		Source:  "manual",
		RouteID: rt.ID,
		Targets: []store.BatchTarget{
			{Phone: "13800138224", Name: "急停客户"},
		},
	})
	if err != nil {
		t.Fatalf("CreateBatch C: %v", err)
	}
	batchCalls, err := pg.ListCalls(ctx, tid, store.CallFilter{BatchID: bat.ID, Limit: 5})
	if err != nil || len(batchCalls) != 1 {
		t.Fatalf("ListCalls C: err=%v len=%d", err, len(batchCalls))
	}
	callC := batchCalls[0]
	claimedC, err := pg.ClaimCallForDial(ctx, tid, callC.ID)
	if err != nil || !claimedC {
		t.Fatalf("ClaimCallForDial C: claimed=%v err=%v", claimedC, err)
	}
	if _, err := pg.AbortBatchCalls(ctx, tid, bat.ID); err != nil {
		t.Fatalf("AbortBatchCalls C: %v", err)
	}
	settleUnansweredOutboundLeg(ctx, pg, tid, callC.ID, &sip.Event{
		Headers: map[string]string{
			"Caller-Destination-Number": "13800138224",
			"Hangup-Cause":              "NO_ANSWER",
			"variable_tone_entry_id":     callC.EntryID,
			"variable_tone_batch_id":     bat.ID,
			"variable_tone_route_id":     rt.ID,
		},
	}, nil)

	briefsC, err := pg.ListBriefsFiltered(ctx, tid, store.BriefFilter{CallID: callC.ID, Limit: 5})
	if err != nil {
		t.Fatalf("ListBriefsFiltered C: %v", err)
	}
	if len(briefsC) != 0 {
		t.Fatalf("expected 0 retry briefs after AbortBatchCalls with kv==nil, got %d", len(briefsC))
	}
	var evRawC []byte
	if err := pg.WithTx(ctx, tid, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT payload::text
			FROM outbox
			WHERE tenant_id = $1 AND topic = 'call_completed' AND dedup_key = $2
			LIMIT 1
		`, tid, "call_done:"+callC.ID).Scan(&evRawC)
	}); err != nil {
		t.Fatalf("query call_completed outbox C: %v", err)
	}
	var evC outbox.CallCompletedEvent
	if err := json.Unmarshal(evRawC, &evC); err != nil {
		t.Fatalf("unmarshal call_completed C: %v", err)
	}
	if evC.AutoScheduledAt != "" {
		t.Fatalf("expected empty auto_scheduled_at for aborted batch leg, got %q", evC.AutoScheduledAt)
	}
}

func TestDueBriefPatrolToDialPoolOriginateE2EPG(t *testing.T) {
	pg := openCallLoopTestPG(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	suffix := store.NewUUIDv7()[24:]
	tid := "t_patrol_" + suffix
	if _, err := pg.UpsertTenant(ctx, store.Tenant{
		TenantID:            tid,
		Name:                "Patrol E2E Org",
		Edition:             "onprem",
		Status:              "active",
		GroupID:             "grp_patrol_" + suffix,
		AllowGlobalFallback: true,
	}); err != nil {
		t.Fatalf("UpsertTenant: %v", err)
	}
	rt, err := pg.BindRoute(ctx, tid, store.Route{
		ID:            "rt_patrol_" + suffix,
		Code:          "rt_patrol_" + suffix,
		Name:          "Patrol Outbound Route",
		Direction:     "outbound",
		DID:           "01088883001",
		Enabled:       true,
		MaxRetries:    2,
		RetryDelaySec: 300,
	})
	if err != nil {
		t.Fatalf("BindRoute: %v", err)
	}
	ent, _, err := pg.EnsureEntryByPhone(ctx, tid, "13800138333", "定时回拨客户")
	if err != nil {
		t.Fatalf("EnsureEntryByPhone: %v", err)
	}
	origCallID := store.NewUUIDv7()
	if _, err := pg.CreateCall(ctx, tid, store.Call{
		ID:        origCallID,
		RouteID:   rt.ID,
		EntryID:   ent.ID,
		Direction: "outbound",
		Caller:    rt.DID,
		Callee:    "13800138333",
		Status:    "failed",
	}); err != nil {
		t.Fatalf("CreateCall: %v", err)
	}

	dueAt := time.Now().UTC().Add(-1 * time.Minute)
	if _, err := pg.CreateBrief(ctx, tid, store.Brief{
		ID:           "brf_patrol_" + suffix,
		CallID:       origCallID,
		EntryID:      ent.ID,
		Kind:         "postcall",
		Title:        "到期自动回拨测试",
		Summary:      "客户预约回电",
		Level:        "info",
		Tags:         []string{"auto_retry", "attempt:2"},
		Status:       "scheduled",
		LatestNote:   "未接通自动排期重呼（attempt_no=2）",
		RemindAt:     &dueAt,
		AutoCallback: true,
	}); err != nil {
		t.Fatalf("CreateBrief: %v", err)
	}

	// Start mock ESL TCP server capturing originate commands.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen esl: %v", err)
	}
	defer func() { _ = ln.Close() }()

	origCmdCh := make(chan string, 4)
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
			if strings.Contains(chunk, "auth ") {
				_, _ = conn.Write([]byte("Content-Type: command/reply\nReply-Text: +OK accepted\n\n"))
			} else if strings.Contains(chunk, "event ") {
				_, _ = conn.Write([]byte("Content-Type: command/reply\nReply-Text: +OK event listener enabled\n\n"))
			} else if strings.Contains(chunk, "api originate") {
				origCmdCh <- chunk
				_, _ = conn.Write([]byte("Content-Type: api/response\nContent-Length: 14\n\n+OK call-uuid\n"))
			}
		}
	}()

	eslCli, err := sip.DialESL(ctx, ln.Addr().String(), "ClueCon")
	if err != nil {
		t.Fatalf("DialESL: %v", err)
	}
	defer func() { _ = eslCli.Close() }()

	mediaBridge := newToneMediaBridge(toneMediaConfig{
		ESL:   eslCli,
		Store: pg,
	})
	pool := newRuntimeDialPool(dialPoolDeps{
		PGStore:        pg,
		MediaBridge:    mediaBridge,
		MediaWSBaseURL: "ws://127.0.0.1:8090/internal/media/ws",
		MediaToken:     "tok_patrol_" + suffix,
	})
	pool.Start(ctx)
	defer func() {
		dCtx, dCancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = pool.Drain(dCtx)
		dCancel()
	}()

	rtObj := &Runtime{PGStore: pg}
	fired, err := rtObj.RunDueBriefPatrolOnce(ctx, time.Now().UTC())
	if err != nil {
		t.Fatalf("RunDueBriefPatrolOnce: %v", err)
	}
	if fired < 1 {
		t.Fatalf("expected >=1 fired due brief, got %d", fired)
	}

	// Relay the pending call_queue outbox row via outbox.Relay -> enqueueCallQueueIntoDialPool -> DialPool -> ESL.
	relay, err := outbox.NewRelay(outbox.RelayConfig{
		Store:     newPGStore(pg, nil, string(tenant.ModeCloud)),
		BatchSize: 50,
		CallQueueHandler: func(qCtx context.Context, rec outbox.Record) error {
			if rec.TenantID != tid {
				return nil
			}
			return enqueueCallQueueIntoDialPool(qCtx, rec, pg, pool, nil, nil)
		},
	})
	if err != nil {
		t.Fatalf("outbox.NewRelay: %v", err)
	}
	relay.RegisterTopic(outbox.TopicAlertEvent, func(_ context.Context, _ outbox.Record) error {
		return nil
	})
	relay.RegisterTopic(outbox.TopicCallCompleted, func(_ context.Context, _ outbox.Record) error {
		return nil
	})
	if err := relay.DrainOnce(tenant.WithID(ctx, tid)); err != nil {
		t.Fatalf("relay.DrainOnce: %v", err)
	}

	select {
	case cmd := <-origCmdCh:
		if !strings.Contains(cmd, "13800138333") {
			t.Fatalf("expected originate command for 13800138333, got:\n%s", cmd)
		}
		if !strings.Contains(cmd, "api_on_answer='uuid_audio_stream ") {
			t.Fatalf("expected api_on_answer uuid_audio_stream in originate command, got:\n%s", cmd)
		}
		if strings.Contains(cmd, "call_id=&") || !strings.Contains(cmd, "call_id=") {
			t.Fatalf("expected real UUIDv7 call_id in originate command, got:\n%s", cmd)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("timed out waiting for RunDueBriefPatrolOnce -> Relay -> DialPool -> ESL Originate")
	}
}

func TestTransferCallESLSupervisorDualIDSeatAndDutyPhonePG(t *testing.T) {
	pg := openCallLoopTestPG(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	suffix := store.NewUUIDv7()[24:]
	tid := "t_xfer_" + suffix
	const dutyPhone = "13900139111"

	tenantMeta, _ := json.Marshal(map[string]any{
		"duty_phones": []string{dutyPhone},
	})
	if _, err := pg.UpsertTenant(ctx, store.Tenant{
		TenantID: tid,
		Name:     "DualID Transfer Org",
		Edition:  "onprem",
		Status:   "active",
		Meta:     tenantMeta,
	}); err != nil {
		t.Fatalf("UpsertTenant: %v", err)
	}

	ent, _, err := pg.EnsureEntryByPhone(ctx, tid, "13800138444", "转接测试客户")
	if err != nil {
		t.Fatalf("EnsureEntryByPhone: %v", err)
	}
	dbCallID := store.NewUUIDv7()
	fsUUID := "550e8400-e29b-41d4-a716-" + suffix
	if _, err := pg.CreateCall(ctx, tid, store.Call{
		ID:        dbCallID,
		ExtCallID: fsUUID,
		EntryID:   ent.ID,
		Direction: "inbound",
		Caller:    "13800138444",
		Callee:    "01088884001",
		Status:    "active",
		Summary:   "双通道ID转接验证",
	}); err != nil {
		t.Fatalf("CreateCall: %v", err)
	}

	// Start mock ESL TCP server for ESLSupervisor mode (deps.ESLClient == nil).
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
		var writeMu sync.Mutex
		writeRaw := func(s string) {
			writeMu.Lock()
			_, _ = conn.Write([]byte(s))
			writeMu.Unlock()
		}
		writeEventPlain := func(inner string) {
			writeRaw("Content-Type: text/event-plain\nContent-Length: " + itoaTest(len(inner)) + "\n\n" + inner)
		}
		writeRaw("Content-Type: auth/request\n\n")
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
			switch {
			case strings.Contains(chunk, "auth "):
				writeRaw("Content-Type: command/reply\nReply-Text: +OK accepted\n\n")
			case strings.Contains(chunk, "event "):
				writeRaw("Content-Type: command/reply\nReply-Text: +OK event listener enabled\n\n")
			case strings.Contains(chunk, "api uuid_break "):
				writeRaw("Content-Type: api/response\nContent-Length: 4\n\n+OK\n")
			case strings.Contains(chunk, "api uuid_broadcast "):
				writeRaw("Content-Type: api/response\nContent-Length: 4\n\n+OK\n")
			case strings.Contains(chunk, "api uuid_bridge "):
				writeRaw("Content-Type: api/response\nContent-Length: 4\n\n+OK\n")
			case strings.Contains(chunk, "api originate "):
				legB := "legb-uuid-" + suffix
				respBody := "+OK " + legB + "\n"
				writeRaw("Content-Type: api/response\nContent-Length: " + itoaTest(len(respBody)) + "\n\n" + respBody)
				if strings.Contains(chunk, "emergency_redline_overflow=true") {
					go func(bUUID string) {
						time.Sleep(25 * time.Millisecond)
						writeEventPlain("Event-Name: CHANNEL_ANSWER\nUnique-ID: " + bUUID + "\n\n")
						time.Sleep(25 * time.Millisecond)
						writeEventPlain("Event-Name: DTMF\nUnique-ID: " + bUUID + "\nDTMF-Digit: 1\n\n")
					}(legB)
				}
			}
		}
	}()

	eslSup := sip.NewSupervisor(sip.SupervisorConfig{
		Addr:     ln.Addr().String(),
		Password: "ClueCon",
	})
	supCtx, supCancel := context.WithCancel(ctx)
	defer supCancel()
	go func() { _ = eslSup.Run(supCtx) }()
	defer func() { _ = eslSup.Close() }()

	deadline := time.Now().Add(3 * time.Second)
	for !eslSup.Connected() && time.Now().Before(deadline) {
		time.Sleep(15 * time.Millisecond)
	}
	if !eslSup.Connected() {
		t.Fatal("ESLSupervisor failed to connect to mock ESL TCP server")
	}

	// Production ESLSupervisor mode: ESL is nil, only Supervisor is provided!
	mediaBridge := newToneMediaBridge(toneMediaConfig{
		ESL:        nil,
		Supervisor: eslSup,
		Store:      pg,
		SIPDomain:  "tone.local",
	})
	mws := newMediaWSServer(mediaWSConfig{
		Bridge:  mediaBridge,
		PGStore: pg,
	})
	mediaBridge.AttachMediaWS(mws)
	broadcaster := &memEventBroadcaster{}

	hub := &toneCallHub{
		pgStore: pg,
		mediaWS: mws,
		bridge:  mediaBridge,
		hub:     broadcaster,
	}

	// 1. TransferCall(mode="seat") passing canonical DB UUIDv7 must send FreeSWITCH UUIDv4 in uuid_break + uuid_bridge.
	mws.activeLive.Store(fsUUID, &liveCallHandle{
		tenantID: tid,
		callID:   fsUUID,
		dbCallID: dbCallID,
	})
	seatOut, err := hub.TransferCall(ctx, tid, mcp.TransferCallInput{
		CallID: dbCallID,
		Mode:   mcp.TransferModeSeat,
		Target: "agent_01",
		Reason: "专席接管",
	})
	if err != nil {
		t.Fatalf("TransferCall(seat): %v", err)
	}
	if seatOut.CallID != dbCallID || seatOut.Status != "bridged" || !seatOut.Transferred {
		t.Fatalf("unexpected seat TransferCall output: %+v", seatOut)
	}

	// 2. TransferCall(mode="duty_phone") in ESLSupervisor mode (ESL == nil) must send FreeSWITCH UUIDv4 in uuid_break + uuid_bridge.
	mws.activeLive.Store(fsUUID, &liveCallHandle{
		tenantID: tid,
		callID:   fsUUID,
		dbCallID: dbCallID,
	})
	dutyOut, err := hub.TransferCall(ctx, tid, mcp.TransferCallInput{
		CallID: dbCallID,
		Mode:   mcp.TransferModeDutyPhone,
		Target: dutyPhone,
		Reason: "值班手机外溢",
	})
	if err != nil {
		t.Fatalf("TransferCall(duty_phone): %v", err)
	}
	if dutyOut.CallID != dbCallID || dutyOut.Status != "overflow_bridged" || !dutyOut.Transferred {
		t.Fatalf("unexpected duty_phone TransferCall output: %+v", dutyOut)
	}

	// Verify ESL received the real FreeSWITCH UUIDv4 (and NOT the DB UUIDv7) in uuid_break and uuid_bridge.
	cmdMu.Lock()
	joined := strings.Join(cmds, "\n")
	cmdMu.Unlock()
	if !strings.Contains(joined, "api uuid_break "+fsUUID) {
		t.Fatalf("expected api uuid_break %s in ESL commands, got:\n%s", fsUUID, joined)
	}
	if !strings.Contains(joined, "api uuid_bridge "+fsUUID+" ") {
		t.Fatalf("expected api uuid_bridge %s in ESL commands, got:\n%s", fsUUID, joined)
	}
	if strings.Contains(joined, "api uuid_break "+dbCallID) || strings.Contains(joined, "api uuid_bridge "+dbCallID) {
		t.Fatalf("ESL commands must NOT use DB UUIDv7 %s instead of FreeSWITCH UUIDv4 %s; got:\n%s", dbCallID, fsUUID, joined)
	}

	// Verify WSHub handoff cards and audits kept canonical DB UUIDv7.
	if len(broadcaster.transfers) != 2 || broadcaster.transfers[0].CallID != dbCallID || broadcaster.transfers[1].CallID != dbCallID {
		t.Fatalf("expected WSHub handoff cards with canonical DB call ID %s, got %+v", dbCallID, broadcaster.transfers)
	}
}

func itoaTest(n int) string {
	if n == 0 {
		return "0"
	}
	var digits [20]byte
	i := len(digits)
	for n > 0 {
		i--
		digits[i] = byte('0' + n%10)
		n /= 10
	}
	return string(digits[i:])
}

type memLiveCallSnapProvider struct {
	calls map[string][]api.LiveCallSnapshot
}

func (m *memLiveCallSnapProvider) ActiveCallsSnapshot(tenantID string) []api.LiveCallSnapshot {
	if m == nil {
		return nil
	}
	return m.calls[tenantID]
}

type captureQuotaGate struct {
	mu    sync.Mutex
	quota trunk.TrunkQuota
	calls int
}

func (g *captureQuotaGate) ReserveOutbound(_ context.Context, _, _, _, _ string, q trunk.TrunkQuota, _ time.Time) (trunk.Decision, error) {
	g.mu.Lock()
	g.quota = q
	g.calls++
	g.mu.Unlock()
	return trunk.Decision{Allowed: true}, nil
}

func (g *captureQuotaGate) ReleaseCall(_ context.Context, _, _ string) error {
	return nil
}

func TestToneQueueHubCallbackBriefAuditAndDialPoolPG(t *testing.T) {
	pg := openCallLoopTestPG(t)
	ctx := context.Background()
	suffix := store.NewUUIDv7()[24:]
	tid := "org_qcb_" + suffix
	if _, err := pg.UpsertTenant(ctx, store.Tenant{
		TenantID: tid,
		Name:     "Queue Callback Test Org",
		Edition:  "cloud",
		Status:   "active",
	}); err != nil {
		t.Fatalf("UpsertTenant: %v", err)
	}

	dept, err := pg.UpsertDept(ctx, tid, store.Dept{
		Code:        "aftersales_" + suffix,
		Name:        "售后保障部",
		SeatName:    "林悦",
		SeatRole:    "售后专员",
		DialectMode: "mandarin_clear",
		AmbientKind: "office_desk",
		AmbientDB:   -40,
		IMPolicy:    "actionable",
		MaxInbound:  4,
		MaxOutbound: 5,
		Priority:    20,
		Enabled:     true,
	})
	if err != nil {
		t.Fatalf("UpsertDept: %v", err)
	}

	trunkID := "trk_qcb_" + suffix
	if _, err := pg.UpsertTrunk(ctx, tid, store.Trunk{
		ID:          trunkID,
		Name:        "测试外线中继",
		Mode:        "register",
		Host:        "sip.example.test",
		Port:        5060,
		Transport:   "udp",
		Callers:     []string{"01088881234"},
		CPSLimit:    8,
		MaxLines:    10,
		InboundResv: 3,
		RetryCap24h: 3,
		Enabled:     true,
	}); err != nil {
		t.Fatalf("UpsertTrunk: %v", err)
	}

	if _, err := pg.BindRoute(ctx, tid, store.Route{
		ID:        "rt_qcb_" + suffix,
		Code:      "rt_qcb_" + suffix,
		Name:      "售后外呼路由",
		Direction: "outbound",
		DID:       "01088881234",
		TrunkID:   trunkID,
		DeptID:    dept.ID,
		Enabled:   true,
	}); err != nil {
		t.Fatalf("BindRoute: %v", err)
	}

	entryID := "ent_qcb_" + suffix
	if _, err := pg.UpsertEntry(ctx, tid, store.Entry{
		ID:    entryID,
		Name:  "赵先生",
		Phone: "13800138999",
	}); err != nil {
		t.Fatalf("UpsertEntry: %v", err)
	}

	origCallID := store.NewUUIDv7()
	briefID := "brf_qcb_" + suffix
	if err := pg.WithTx(ctx, tid, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.calls (tenant_id, id, route_id, trunk_id, entry_id, dept_id, direction, caller, callee, status, resolution)
			VALUES ($1, $2, $3, $4, $5, $6, 'inbound', '13800138999', '01088881234', 'ended', 'human_takeover')
		`, tid, origCallID, "rt_qcb_"+suffix, trunkID, entryID, dept.ID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO public.briefs (tenant_id, id, call_id, entry_id, dept_id, title, summary, level, status)
			VALUES ($1, $2, $3, $4, $5, '客户改期申请', '客户申请将服务改期至明早九点', 'warn', 'open')
		`, tid, briefID, origCallID, entryID, dept.ID)
		return err
	}); err != nil {
		t.Fatalf("seed call & brief: %v", err)
	}

	dispatchedCh := make(chan trunk.DialTask, 4)
	pool := trunk.NewDialPool(trunk.DialPoolConfig{
		Workers:     2,
		QueueCap:    16,
		BaseBackoff: 10 * time.Millisecond,
		MaxBackoff:  50 * time.Millisecond,
	}, trunk.DialHooks{
		Reserve: func(_ context.Context, _ trunk.DialTask) (trunk.Decision, error) {
			return trunk.Decision{Allowed: true}, nil
		},
		Originate: func(_ context.Context, task trunk.DialTask) error {
			dispatchedCh <- task
			return nil
		},
	})
	poolCtx, poolCancel := context.WithCancel(ctx)
	defer poolCancel()
	pool.Start(poolCtx)
	defer func() {
		dCtx, dCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer dCancel()
		_ = pool.Drain(dCtx)
	}()

	qhub := &toneQueueHub{
		pgStore:  pg,
		dialPool: pool,
		mediaWS: &memLiveCallSnapProvider{
			calls: map[string][]api.LiveCallSnapshot{
				tid: {
					{CallID: origCallID, Direction: "inbound", DeptID: dept.ID, DeptName: dept.Name, SeatName: dept.SeatName},
				},
			},
		},
	}

	directive := "同意改期到明早九点，请立即回电告知携带原件"
	rawRes, err := qhub.QueueCallback(ctx, tid, mcp.QueueCallbackRequest{
		BriefID:   briefID,
		EntryID:   entryID,
		DeptID:    dept.ID,
		Directive: directive,
	})
	if err != nil {
		t.Fatalf("QueueCallback: %v", err)
	}
	resMap, ok := rawRes.(map[string]any)
	if !ok {
		t.Fatalf("unexpected QueueCallback result type: %T", rawRes)
	}
	if resMap["queued"] != true || resMap["priority"] != mcp.DefaultCallbackPriority {
		t.Fatalf("unexpected QueueCallback result: %+v", resMap)
	}
	newCallID, _ := resMap["call_id"].(string)
	if newCallID == "" {
		t.Fatalf("expected non-empty call_id in result: %+v", resMap)
	}

	// 1. Verify DialPool dispatched the priority=90 callback task with dept metadata & callback_reason.
	select {
	case task := <-dispatchedCh:
		if task.CallID != newCallID {
			t.Fatalf("dispatched CallID = %q, want %q", task.CallID, newCallID)
		}
		if task.Priority != 90 {
			t.Fatalf("dispatched Priority = %d, want 90", task.Priority)
		}
		if task.DeptID != dept.ID || task.QueueKey != "dept:"+dept.ID {
			t.Fatalf("dispatched DeptID=%q QueueKey=%q, want %q / %q", task.DeptID, task.QueueKey, dept.ID, "dept:"+dept.ID)
		}
		if task.DeptMaxOutbound != 5 {
			t.Fatalf("dispatched DeptMaxOutbound = %d, want 5", task.DeptMaxOutbound)
		}
		if task.Variables["callback_reason"] != directive {
			t.Fatalf("dispatched callback_reason = %q, want %q", task.Variables["callback_reason"], directive)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for DialPool to dispatch queue_callback task")
	}

	// 2. Verify briefs timeline was updated with supervisor directive.
	briefs, err := pg.ListBriefsFiltered(ctx, tid, store.BriefFilter{EntryID: entryID, Limit: 5})
	if err != nil {
		t.Fatalf("ListBriefsFiltered: %v", err)
	}
	if len(briefs) == 0 || briefs[0].LatestNote != directive || briefs[0].Status != "in_progress" {
		t.Fatalf("brief not updated as expected: %+v", briefs)
	}

	// 3. Verify public.audits recorded queue.callback.
	var auditCount int
	if err := pg.WithTx(ctx, tid, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT COUNT(*) FROM public.audits WHERE tenant_id = $1 AND action = 'queue.callback' AND target_id = $2
		`, tid, newCallID).Scan(&auditCount)
	}); err != nil {
		t.Fatalf("query queue.callback audit: %v", err)
	}
	if auditCount != 1 {
		t.Fatalf("queue.callback audit count = %d, want 1", auditCount)
	}

	// 4. Verify ListQueues returns trunks (with InboundResv) and dept queues (with live inbound count)
	// AND strictly excludes foreign-tenant queues present in the shared DialPool.
	foreignTID := "org_foreign_" + suffix
	foreignDeptID := "dpt_foreign_" + suffix
	foreignQueueKey := "dept:" + foreignDeptID
	pool.PauseTenantQueue(foreignTID, foreignQueueKey)
	if err := pool.Submit(ctx, trunk.DialTask{
		TenantID: foreignTID,
		CallID:   "call_foreign_" + suffix,
		DeptID:   foreignDeptID,
		QueueKey: foreignQueueKey,
		Priority: 10,
		Phone:    "13900990000",
	}); err != nil {
		t.Fatalf("submit foreign queue task: %v", err)
	}

	listRaw, err := qhub.ListQueues(ctx, tid)
	if err != nil {
		t.Fatalf("ListQueues: %v", err)
	}
	listMap, ok := listRaw.(map[string]any)
	if !ok {
		t.Fatalf("unexpected ListQueues type: %T", listRaw)
	}
	trunksList, _ := listMap["trunks"].([]api.TrunkLiveStat)
	if len(trunksList) != 1 || trunksList[0].InboundResv != 3 || trunksList[0].MaxLines != 10 {
		t.Fatalf("unexpected ListQueues trunks: %+v", trunksList)
	}
	queuesList, _ := listMap["queues"].([]api.DeptQueueStat)
	if len(queuesList) != 1 || queuesList[0].DeptID != dept.ID || queuesList[0].InboundActive != 1 {
		t.Fatalf("unexpected ListQueues queues (foreign leak check): %+v", queuesList)
	}
	for _, q := range queuesList {
		if q.DeptID == foreignDeptID || q.QueueKey == foreignQueueKey {
			t.Fatalf("cross-tenant leak detected in ListQueues: %+v", q)
		}
	}
	pool.ResumeTenantQueue(foreignTID, foreignQueueKey)
}

func TestToneQueueLiveSnapshotsPauseResumeAndInboundResvPG(t *testing.T) {
	pg := openCallLoopTestPG(t)
	ctx := context.Background()
	suffix := store.NewUUIDv7()[24:]
	tid := "org_qlv_" + suffix
	if _, err := pg.UpsertTenant(ctx, store.Tenant{
		TenantID: tid,
		Name:     "Queue Live Test Org",
		Edition:  "cloud",
		Status:   "active",
	}); err != nil {
		t.Fatalf("UpsertTenant: %v", err)
	}

	trunkID := "trk_qlv_" + suffix
	if _, err := pg.UpsertTrunk(ctx, tid, store.Trunk{
		ID:          trunkID,
		Name:        "预留测试中继",
		Mode:        "register",
		Host:        "sip.example.test",
		Port:        5060,
		Transport:   "udp",
		Callers:     []string{"02166668888"},
		CPSLimit:    6,
		MaxLines:    12,
		InboundResv: 4,
		RetryCap24h: 3,
		Enabled:     true,
	}); err != nil {
		t.Fatalf("UpsertTrunk: %v", err)
	}

	// 1. Verify toneQueueLive exposes QueueSnapshots, PauseQueue/ResumeQueue, and ActiveCallsSnapshot.
	pool := trunk.NewDialPool(trunk.DialPoolConfig{Workers: 1, QueueCap: 16}, trunk.DialHooks{})
	if err := pool.Submit(ctx, trunk.DialTask{
		TenantID: tid,
		CallID:   "call_a_1",
		DeptID:   "dpt_a",
		QueueKey: "dept:dpt_a",
		Priority: 10,
		Phone:    "13800001111",
	}); err != nil {
		t.Fatalf("Submit dpt_a: %v", err)
	}
	if err := pool.Submit(ctx, trunk.DialTask{
		TenantID: tid,
		CallID:   "call_b_1",
		DeptID:   "dpt_b",
		QueueKey: "dept:dpt_b",
		Priority: 20,
		Phone:    "13800002222",
	}); err != nil {
		t.Fatalf("Submit dpt_b: %v", err)
	}

	live := &toneQueueLive{
		dialPool: pool,
		mediaWS: &memLiveCallSnapProvider{
			calls: map[string][]api.LiveCallSnapshot{
				tid: {
					{CallID: "call_live_1", Direction: "inbound", DeptID: "dpt_a", Phone: "13900001111"},
				},
			},
		},
	}

	snaps := live.QueueSnapshots(tid)
	if len(snaps) != 2 {
		t.Fatalf("QueueSnapshots len = %d, want 2", len(snaps))
	}
	live.PauseQueue(tid, "dept:dpt_a")
	pausedSnaps := live.QueueSnapshots(tid)
	for _, s := range pausedSnaps {
		if s.QueueKey == "dept:dpt_a" && !s.Paused {
			t.Fatalf("expected dept:dpt_a to be paused: %+v", s)
		}
		if s.QueueKey == "dept:dpt_b" && s.Paused {
			t.Fatalf("expected dept:dpt_b to remain unpaused: %+v", s)
		}
	}
	live.ResumeQueue(tid, "dept:dpt_a")
	resumedSnaps := live.QueueSnapshots(tid)
	for _, s := range resumedSnaps {
		if s.QueueKey == "dept:dpt_a" && s.Paused {
			t.Fatalf("expected dept:dpt_a to be resumed: %+v", s)
		}
	}

	activeCalls := live.ActiveCallsSnapshot(tid)
	if len(activeCalls) != 1 || activeCalls[0].CallID != "call_live_1" {
		t.Fatalf("unexpected ActiveCallsSnapshot: %+v", activeCalls)
	}

	// 2. Verify newRuntimeDialPool propagates Trunk.InboundResv into TrunkQuota on ReserveOutbound.
	qGate := &captureQuotaGate{}
	rtPool := newRuntimeDialPool(dialPoolDeps{
		PGStore:    pg,
		TrunkTable: sip.NewTrunkTable(nil),
		leaseGate:  qGate,
	})
	rtCtx, rtCancel := context.WithCancel(ctx)
	defer rtCancel()
	rtPool.Start(rtCtx)
	if err := rtPool.Submit(ctx, trunk.DialTask{
		TenantID: tid,
		CallID:   "call_resv_" + suffix,
		TrunkID:  trunkID,
		Phone:    "13800003333",
	}); err != nil {
		t.Fatalf("rtPool.Submit: %v", err)
	}
	dCtx, dCancel := context.WithTimeout(ctx, 2*time.Second)
	defer dCancel()
	_ = rtPool.Drain(dCtx)

	qGate.mu.Lock()
	gotQuota := qGate.quota
	gotCalls := qGate.calls
	qGate.mu.Unlock()
	if gotCalls == 0 {
		t.Fatal("expected ReserveOutbound to be called")
	}
	if gotQuota.MaxLines != 12 || gotQuota.InboundResv != 4 || gotQuota.MaxTrunkCPS != 6 {
		t.Fatalf("propagated TrunkQuota = %+v, want MaxLines=12 InboundResv=4 MaxTrunkCPS=6", gotQuota)
	}
}

func TestEscalationOnRetriesExhaustedActionableVsColdBatchPG(t *testing.T) {
	pg := openCallLoopTestPG(t)
	ctx := context.Background()
	suffix := store.NewUUIDv7()[24:]
	tid := "org_esc_" + suffix
	deptGroupID := "grp_esc_dept_" + suffix

	if _, err := pg.UpsertTenant(ctx, store.Tenant{
		TenantID: tid,
		Name:     "Retries Exhausted Esc Org",
		Edition:  "cloud",
		Status:   "active",
		GroupID:  "grp_esc_ten_" + suffix,
	}); err != nil {
		t.Fatalf("UpsertTenant: %v", err)
	}
	dept, err := pg.UpsertDept(ctx, tid, store.Dept{
		ID:          "dpt_esc_" + suffix,
		Code:        "followup_" + suffix,
		Name:        "客户回访部",
		SeatName:    "陈静",
		SeatRole:    "回访专员",
		GroupID:     deptGroupID,
		IMPolicy:    "actionable",
		MaxOutbound: 6,
		Priority:    20,
		Enabled:     true,
	})
	if err != nil {
		t.Fatalf("UpsertDept: %v", err)
	}
	rt, err := pg.BindRoute(ctx, tid, store.Route{
		ID:            "rt_esc_" + suffix,
		Code:          "rt_esc_" + suffix,
		Name:          "回访外呼路由",
		Direction:     "outbound",
		DID:           "01066669901",
		DeptID:        dept.ID,
		Enabled:       true,
		MaxRetries:    2,
		RetryDelaySec: 300,
	})
	if err != nil {
		t.Fatalf("BindRoute: %v", err)
	}

	countEscalateOutbox := func(callID string) (int, string, outbox.EscalationEvent) {
		var (
			cnt     int
			groupID string
			raw     string
		)
		if qErr := pg.WithTx(ctx, tid, func(tx pgx.Tx) error {
			if err := tx.QueryRow(ctx, `
				SELECT COUNT(*)
				FROM outbox
				WHERE tenant_id = $1 AND topic = $2 AND dedup_key = $3
			`, tid, outbox.TopicCallEscalate, "im_esc:"+callID).Scan(&cnt); err != nil {
				return err
			}
			if cnt == 0 {
				return nil
			}
			return tx.QueryRow(ctx, `
				SELECT COALESCE(group_id, ''), payload::text
				FROM outbox
				WHERE tenant_id = $1 AND topic = $2 AND dedup_key = $3
				LIMIT 1
			`, tid, outbox.TopicCallEscalate, "im_esc:"+callID).Scan(&groupID, &raw)
		}); qErr != nil {
			t.Fatalf("query call_escalate outbox for %s: %v", callID, qErr)
		}
		var ev outbox.EscalationEvent
		if raw != "" {
			if uErr := json.Unmarshal([]byte(raw), &ev); uErr != nil {
				t.Fatalf("unmarshal EscalationEvent for %s: %v", callID, uErr)
			}
		}
		return cnt, groupID, ev
	}

	// 1. Cold bulk batch (batchID != "", briefID == "", callbackReason == "") under "actionable"
	// exhausting retries must NOT enqueue TopicCallEscalate (0 spam!).
	bat, err := pg.CreateBatch(ctx, tid, store.BatchCreate{
		Name:    "冷名单批量外呼",
		Source:  "manual",
		RouteID: rt.ID,
		DeptID:  dept.ID,
		Targets: []store.BatchTarget{
			{Phone: "13800139001", Name: "冷名单客户甲"},
		},
	})
	if err != nil {
		t.Fatalf("CreateBatch: %v", err)
	}
	batCalls, err := pg.ListCalls(ctx, tid, store.CallFilter{BatchID: bat.ID, Limit: 5})
	if err != nil || len(batCalls) != 1 {
		t.Fatalf("ListCalls cold batch: err=%v len=%d", err, len(batCalls))
	}
	coldCall := batCalls[0]
	if err := pg.WithTx(ctx, tid, func(tx pgx.Tx) error {
		_, uErr := tx.Exec(ctx, `UPDATE calls SET attempt_no = 3 WHERE tenant_id = $1 AND id = $2`, tid, coldCall.ID)
		return uErr
	}); err != nil {
		t.Fatalf("update cold call attempt_no: %v", err)
	}
	settleUnansweredOutboundLeg(ctx, pg, tid, coldCall.ID, &sip.Event{
		Headers: map[string]string{
			"Caller-Destination-Number": "13800139001",
			"Hangup-Cause":              "NO_ANSWER",
			"variable_tone_batch_id":     bat.ID,
			"variable_tone_route_id":     rt.ID,
			"variable_tone_dept_id":      dept.ID,
		},
	}, nil)

	if cnt, _, _ := countEscalateOutbox(coldCall.ID); cnt != 0 {
		t.Fatalf("cold bulk batch under actionable must enqueue 0 call_escalate, got %d", cnt)
	}
	coldBriefs, err := pg.ListBriefsFiltered(ctx, tid, store.BriefFilter{CallID: coldCall.ID, Limit: 5})
	if err != nil {
		t.Fatalf("ListBriefsFiltered cold: %v", err)
	}
	if len(coldBriefs) != 0 {
		t.Fatalf("cold bulk batch must not create escalation brief, got %+v", coldBriefs)
	}

	// 2. Actionable single callback (callbackReason != "", no existing brief) via settleUnansweredOutboundLeg
	// exhausting retries MUST create an open retries_exhausted brief AND enqueue TopicCallEscalate.
	actEnq, err := pg.EnqueueOutboundCall(ctx, tid, store.OutboundEnqueueReq{
		Phone:        "13800139002",
		CustomerName: "高优客户乙",
		RouteID:      rt.ID,
		DeptID:       dept.ID,
		Reason:       "核实订单改期时间",
		AttemptNo:    3,
		DedupKey:     "esc_act_single_" + suffix,
	})
	if err != nil {
		t.Fatalf("EnqueueOutboundCall actionable: %v", err)
	}
	settleUnansweredOutboundLeg(ctx, pg, tid, actEnq.CallID, &sip.Event{
		Headers: map[string]string{
			"Caller-Destination-Number": "13800139002",
			"Hangup-Cause":              "NO_ANSWER",
			"variable_tone_entry_id":     actEnq.EntryID,
			"variable_tone_route_id":     rt.ID,
			"variable_tone_dept_id":      dept.ID,
		},
	}, nil)

	cnt1, grp1, ev1 := countEscalateOutbox(actEnq.CallID)
	if cnt1 != 1 {
		t.Fatalf("actionable callback expected 1 call_escalate, got %d", cnt1)
	}
	if grp1 != deptGroupID || ev1.GroupID != deptGroupID {
		t.Fatalf("call_escalate group_id = %q/%q, want %q", grp1, ev1.GroupID, deptGroupID)
	}
	if ev1.TriggerKind != "retries_exhausted" || ev1.DeptID != dept.ID || ev1.DeptName != dept.Name || ev1.SeatName != dept.SeatName {
		t.Fatalf("unexpected EscalationEvent: %+v", ev1)
	}
	if ev1.BriefID == "" {
		t.Fatalf("expected created open brief_id in EscalationEvent, got %+v", ev1)
	}
	actBriefs, err := pg.ListBriefsFiltered(ctx, tid, store.BriefFilter{CallID: actEnq.CallID, Limit: 5})
	if err != nil || len(actBriefs) != 1 {
		t.Fatalf("ListBriefsFiltered actionable: err=%v briefs=%+v", err, actBriefs)
	}
	if actBriefs[0].ID != ev1.BriefID || actBriefs[0].Status != "open" || actBriefs[0].OutcomeTag != "retries_exhausted" || actBriefs[0].AutoCallback {
		t.Fatalf("unexpected open escalation brief: %+v", actBriefs[0])
	}

	// 3. Actionable callback linked to an existing brief (even with batchID != "") via DialPool OnSettled
	// MUST reuse the existing brief and enqueue TopicCallEscalate.
	poolCall, err := pg.EnqueueOutboundCall(ctx, tid, store.OutboundEnqueueReq{
		Phone:        "13800139003",
		CustomerName: "已建简报客户丙",
		RouteID:      rt.ID,
		DeptID:       dept.ID,
		Reason:       "合同核对回访",
		AttemptNo:    3,
		DedupKey:     "esc_pool_brief_" + suffix,
	})
	if err != nil {
		t.Fatalf("EnqueueOutboundCall pool: %v", err)
	}
	existingBrief, err := pg.CreateBrief(ctx, tid, store.Brief{
		ID:           "brf_exist_" + suffix,
		CallID:       poolCall.CallID,
		EntryID:      poolCall.EntryID,
		DeptID:       dept.ID,
		Kind:         "postcall",
		Title:        "待确认跟进单",
		Summary:      "客户预约回电核对合同",
		Level:        "warn",
		Status:       "scheduled",
		AutoCallback: true,
	})
	if err != nil {
		t.Fatalf("CreateBrief existing: %v", err)
	}

	pool := newRuntimeDialPool(dialPoolDeps{
		PGStore: pg,
		// MediaBridge nil forces Originate failure -> OnSettled unanswered path.
	})
	pCtx, pCancel := context.WithTimeout(ctx, 5*time.Second)
	defer pCancel()
	pool.Start(pCtx)
	if err := pool.Submit(pCtx, trunk.DialTask{
		TenantID:      tid,
		BatchID:       "bat_with_brief_" + suffix,
		CallID:        poolCall.CallID,
		RouteID:       rt.ID,
		EntryID:       poolCall.EntryID,
		DeptID:        dept.ID,
		Phone:         "13800139003",
		Name:          "已建简报客户丙",
		AttemptNo:     3,
		MaxRetries:    2,
		RetryDelaySec: 300,
		Variables: map[string]string{
			"brief_id":        existingBrief.ID,
			"callback_reason": "合同核对回访",
		},
	}); err != nil {
		t.Fatalf("pool.Submit: %v", err)
	}
	dCtx, dCancel := context.WithTimeout(ctx, 3*time.Second)
	_ = pool.Drain(dCtx)
	dCancel()

	cnt2, grp2, ev2 := countEscalateOutbox(poolCall.CallID)
	if cnt2 != 1 {
		t.Fatalf("OnSettled actionable brief expected 1 call_escalate, got %d", cnt2)
	}
	if grp2 != deptGroupID || ev2.TriggerKind != "retries_exhausted" || ev2.BriefID != existingBrief.ID {
		t.Fatalf("unexpected OnSettled EscalationEvent: grp=%q ev=%+v", grp2, ev2)
	}
	reusedList, err := pg.ListBriefsFiltered(ctx, tid, store.BriefFilter{Status: "open", Limit: 20})
	if err != nil {
		t.Fatalf("ListBriefsFiltered reused: %v", err)
	}
	foundReused := false
	for _, b := range reusedList {
		if b.ID == existingBrief.ID && b.OutcomeTag == "retries_exhausted" && !b.AutoCallback {
			foundReused = true
			break
		}
	}
	if !foundReused {
		t.Fatalf("expected existing brief %s to be reused as open retries_exhausted, got %+v", existingBrief.ID, reusedList)
	}
}

func TestToneQueueLiveDualTenantDefaultDeptIsolationPG(t *testing.T) {
	pg := openCallLoopTestPG(t)
	ctx := context.Background()
	suffix := store.NewUUIDv7()[24:]
	tidA := "org_iso_a_" + suffix
	tidB := "org_iso_b_" + suffix

	for _, pair := range []struct {
		tid  string
		name string
	}{
		{tidA, "隔离租户甲"},
		{tidB, "隔离租户乙"},
	} {
		if _, err := pg.UpsertTenant(ctx, store.Tenant{
			TenantID: pair.tid,
			Name:     pair.name,
			Edition:  "cloud",
			Status:   "active",
		}); err != nil {
			t.Fatalf("UpsertTenant %s: %v", pair.tid, err)
		}
		defDept, err := pg.EnsureDefaultDept(ctx, pair.tid)
		if err != nil {
			t.Fatalf("EnsureDefaultDept %s: %v", pair.tid, err)
		}
		if defDept.ID != "dpt_default" {
			t.Fatalf("expected default dept id dpt_default for %s, got %q", pair.tid, defDept.ID)
		}
	}

	var (
		mu         sync.Mutex
		originated = map[string]int{}
		bDialed    = make(chan struct{}, 1)
		aDialed    = make(chan struct{}, 1)
	)
	pool := trunk.NewDialPool(trunk.DialPoolConfig{
		Workers:     2,
		QueueCap:    32,
		BaseBackoff: 10 * time.Millisecond,
		MaxBackoff:  30 * time.Millisecond,
	}, trunk.DialHooks{
		Originate: func(_ context.Context, task trunk.DialTask) error {
			mu.Lock()
			originated[task.TenantID]++
			mu.Unlock()
			if task.TenantID == tidB {
				select {
				case bDialed <- struct{}{}:
				default:
				}
			}
			if task.TenantID == tidA {
				select {
				case aDialed <- struct{}{}:
				default:
				}
			}
			return nil
		},
	})

	live := &toneQueueLive{dialPool: pool}
	qhub := &toneQueueHub{pgStore: pg, dialPool: pool}

	// Pause Tenant A's dept:dpt_default before starting the shared pool.
	live.PauseQueue(tidA, "dept:dpt_default")

	if err := pool.Submit(ctx, trunk.DialTask{
		TenantID: tidA,
		CallID:   "call_iso_a_" + suffix,
		DeptID:   "dpt_default",
		QueueKey: "dept:dpt_default",
		Priority: 10,
		Phone:    "13800200001",
	}); err != nil {
		t.Fatalf("Submit tidA: %v", err)
	}
	if err := pool.Submit(ctx, trunk.DialTask{
		TenantID: tidB,
		CallID:   "call_iso_b_" + suffix,
		DeptID:   "dpt_default",
		QueueKey: "dept:dpt_default",
		Priority: 10,
		Phone:    "13800200002",
	}); err != nil {
		t.Fatalf("Submit tidB: %v", err)
	}

	// Verify toneQueueLive snapshots are strictly tenant-scoped.
	snapsA := live.QueueSnapshots(tidA)
	snapsB := live.QueueSnapshots(tidB)
	if len(snapsA) != 1 || snapsA[0].TenantID != tidA || snapsA[0].QueueKey != "dept:dpt_default" || !snapsA[0].Paused || snapsA[0].Queued != 1 {
		t.Fatalf("unexpected tidA snapshots: %+v", snapsA)
	}
	if len(snapsB) != 1 || snapsB[0].TenantID != tidB || snapsB[0].QueueKey != "dept:dpt_default" || snapsB[0].Paused || snapsB[0].Queued != 1 {
		t.Fatalf("unexpected tidB snapshots: %+v", snapsB)
	}

	// Verify toneQueueHub.ListQueues for Tenant B sees unpaused dept:dpt_default with 0 leakage from Tenant A.
	rawB, err := qhub.ListQueues(ctx, tidB)
	if err != nil {
		t.Fatalf("ListQueues tidB: %v", err)
	}
	mapB, _ := rawB.(map[string]any)
	qsB, _ := mapB["queues"].([]api.DeptQueueStat)
	if len(qsB) != 1 || qsB[0].QueueKey != "dept:dpt_default" || qsB[0].Paused || qsB[0].OutboundQueued != 1 {
		t.Fatalf("unexpected ListQueues tidB: %+v", qsB)
	}

	// Start shared pool: Tenant B must dial while Tenant A remains paused.
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	pool.Start(runCtx)

	select {
	case <-bDialed:
	case <-time.After(3 * time.Second):
		t.Fatal("Tenant B dept:dpt_default was blocked by Tenant A pause")
	}

	mu.Lock()
	aCountWhilePaused := originated[tidA]
	bCountWhilePaused := originated[tidB]
	mu.Unlock()
	if aCountWhilePaused != 0 || bCountWhilePaused != 1 {
		t.Fatalf("expected tidA=0 tidB=1 while tidA paused, got tidA=%d tidB=%d", aCountWhilePaused, bCountWhilePaused)
	}

	// Resume Tenant A and confirm its queued task drains with 0 drops.
	live.ResumeQueue(tidA, "dept:dpt_default")
	select {
	case <-aDialed:
	case <-time.After(3 * time.Second):
		t.Fatal("Tenant A dept:dpt_default failed to drain after resume")
	}

	dCtx, dCancel := context.WithTimeout(ctx, 2*time.Second)
	_ = pool.Drain(dCtx)
	dCancel()

	mu.Lock()
	finalA := originated[tidA]
	finalB := originated[tidB]
	mu.Unlock()
	if finalA != 1 || finalB != 1 {
		t.Fatalf("expected final originated tidA=1 tidB=1, got tidA=%d tidB=%d", finalA, finalB)
	}
}

func TestToneTagHubListPromoteMergeAndQueueByTagsPG(t *testing.T) {
	pg := openCallLoopTestPG(t)
	ctx := context.Background()
	suffix := store.NewUUIDv7()[24:]
	tid := "org_taghub_" + suffix
	if _, err := pg.UpsertTenant(ctx, store.Tenant{
		TenantID: tid,
		Name:     "Tag Hub Test Org",
		Edition:  "onprem",
		Status:   "active",
		GroupID:  "grp_taghub_" + suffix,
	}); err != nil {
		t.Fatalf("UpsertTenant: %v", err)
	}
	dept, err := pg.UpsertDept(ctx, tid, store.Dept{
		Code:        "vip_" + suffix,
		Name:        "大客户服务部",
		SeatName:    "韩雪",
		SeatRole:    "大客户顾问",
		DialectMode: "mandarin_clear",
		AmbientKind: "office_desk",
		AmbientDB:   -40,
		IMPolicy:    "actionable",
		GroupID:     "grp_taghub_" + suffix,
		MaxInbound:  4,
		MaxOutbound: 5,
		Priority:    30,
		Enabled:     true,
	})
	if err != nil {
		t.Fatalf("UpsertDept: %v", err)
	}
	trunkID := "trk_taghub_" + suffix
	if _, err := pg.UpsertTrunk(ctx, tid, store.Trunk{
		ID:          trunkID,
		Name:        "测试外线",
		Mode:        "register",
		Host:        "sip.example.test",
		Port:        5060,
		Transport:   "udp",
		Callers:     []string{"01088885678"},
		CPSLimit:    8,
		MaxLines:    10,
		InboundResv: 2,
		RetryCap24h: 3,
		Enabled:     true,
	}); err != nil {
		t.Fatalf("UpsertTrunk: %v", err)
	}
	routeID := "rt_taghub_" + suffix
	if _, err := pg.BindRoute(ctx, tid, store.Route{
		ID:            routeID,
		Code:          routeID,
		Name:          "大客户外呼路由",
		Direction:     "outbound",
		DID:           "01088885678",
		TrunkID:       trunkID,
		DeptID:        dept.ID,
		MaxRetries:    2,
		RetryDelaySec: 600,
		Enabled:       true,
	}); err != nil {
		t.Fatalf("BindRoute: %v", err)
	}

	// Seed 3 entries for cohort filtering: e1 matches, e2 excluded by tag, e3 excluded by opt_out.
	e1, err := pg.UpsertEntry(ctx, tid, store.Entry{
		ID:    "ent_th1_" + suffix,
		Name:  "王总",
		Phone: "13800190001",
		Tags:  "高意向",
	})
	if err != nil {
		t.Fatalf("UpsertEntry e1: %v", err)
	}
	if _, err := pg.UpsertEntry(ctx, tid, store.Entry{
		ID:    "ent_th2_" + suffix,
		Name:  "李总",
		Phone: "13800190002",
		Tags:  "高意向,暂不需要",
	}); err != nil {
		t.Fatalf("UpsertEntry e2: %v", err)
	}
	if _, err := pg.UpsertEntry(ctx, tid, store.Entry{
		ID:     "ent_th3_" + suffix,
		Name:   "张总",
		Phone:  "13800190003",
		Tags:   "高意向",
		OptOut: true,
	}); err != nil {
		t.Fatalf("UpsertEntry e3: %v", err)
	}

	// Apply two candidate tags onto e1 to test promote + merge.
	if _, err := pg.ApplyCustomerTags(ctx, tid, store.TagApplyInput{
		EntryID:        e1.ID,
		DeptID:         dept.ID,
		ActorKind:      "postcall_auto",
		ActorName:      "韩雪",
		CandidateNames: []string{"异地转入", "跨省迁移"},
		Reason:         "通话自动提炼",
	}); err != nil {
		t.Fatalf("ApplyCustomerTags candidates: %v", err)
	}

	dispatchedCh := make(chan trunk.DialTask, 4)
	pool := trunk.NewDialPool(trunk.DialPoolConfig{
		Workers:     2,
		QueueCap:    16,
		BaseBackoff: 10 * time.Millisecond,
		MaxBackoff:  50 * time.Millisecond,
	}, trunk.DialHooks{
		Reserve: func(_ context.Context, _ trunk.DialTask) (trunk.Decision, error) {
			return trunk.Decision{Allowed: true}, nil
		},
		Originate: func(_ context.Context, task trunk.DialTask) error {
			dispatchedCh <- task
			return nil
		},
	})
	poolCtx, poolCancel := context.WithCancel(ctx)
	defer poolCancel()
	pool.Start(poolCtx)
	defer func() {
		dCtx, dCancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = pool.Drain(dCtx)
		dCancel()
	}()

	hub := newToneTagHub(pg, pool, nil, NewLogger(&bytes.Buffer{}, slog.LevelError))

	// 1. ListTags: candidate defs lookup.
	rawDefs, err := hub.ListTags(ctx, tid, mcp.ListTagsInput{DeptID: dept.ID, Kind: "candidate"})
	if err != nil {
		t.Fatalf("ListTags candidate defs: %v", err)
	}
	defsMap := rawDefs.(map[string]any)
	candDefs := defsMap["tags"].([]store.TagDef)
	var candA, candB store.TagDef
	for _, d := range candDefs {
		if d.Name == "异地转入" {
			candA = d
		}
		if d.Name == "跨省迁移" {
			candB = d
		}
	}
	if candA.ID == "" || candB.ID == "" {
		t.Fatalf("expected both candidate tags in ListTags, got %+v", candDefs)
	}

	// 2. TagCustomer promote candA -> preset.
	promRaw, err := hub.TagCustomer(ctx, tid, mcp.TagCustomerInput{
		Action: "promote",
		TagID:  candA.ID,
		DeptID: dept.ID,
		Reason: "主管转正高频标签",
	})
	if err != nil {
		t.Fatalf("TagCustomer promote: %v", err)
	}
	promoted := promRaw.(map[string]any)["tag"].(store.TagDef)
	if promoted.Kind != "preset" || promoted.DeptID != dept.ID {
		t.Fatalf("unexpected promoted tag: %+v", promoted)
	}

	// 3. TagCustomer merge candB -> promoted candA.
	mergeRaw, err := hub.TagCustomer(ctx, tid, mcp.TagCustomerInput{
		Action:      "merge",
		TagID:       candB.ID,
		TargetTagID: promoted.ID,
		Reason:      "合并同义候选标签",
	})
	if err != nil {
		t.Fatalf("TagCustomer merge: %v", err)
	}
	if affected := mergeRaw.(map[string]any)["affected_entries"].(int); affected != 1 {
		t.Fatalf("expected 1 affected entry on merge, got %d", affected)
	}

	// 4. TagCustomer lock 高意向 on e1 via phone.
	lockRaw, err := hub.TagCustomer(ctx, tid, mcp.TagCustomerInput{
		Action:   "tag",
		Phone:    e1.Phone,
		LockTags: []string{"高意向"},
		Reason:   "主管锁定重点意向",
	})
	if err != nil {
		t.Fatalf("TagCustomer lock: %v", err)
	}
	lockedSlice := lockRaw.(map[string]any)["locked_tags"].([]string)
	if len(lockedSlice) != 1 || lockedSlice[0] != "高意向" {
		t.Fatalf("expected locked_tags=[高意向], got %v", lockedSlice)
	}

	// 5. ListTags timeline by phone.
	tlRaw, err := hub.ListTags(ctx, tid, mcp.ListTagsInput{Phone: e1.Phone})
	if err != nil {
		t.Fatalf("ListTags timeline: %v", err)
	}
	tlMap := tlRaw.(map[string]any)
	if tlMap["mode"] != "timeline" || tlMap["total"].(int) == 0 {
		t.Fatalf("unexpected timeline response: %+v", tlMap)
	}

	// 6. QueueByTags selects ONLY non-opted-out matching e1 into DialPool.
	qRaw, err := hub.QueueByTags(ctx, tid, mcp.QueueByTagsInput{
		IncludeTags: []string{"高意向", "异地转入"},
		ExcludeTags: []string{"暂不需要"},
		DeptID:      dept.ID,
		Directive:   "大客户高意向专项回访",
		Priority:    80,
		Limit:       20,
	})
	if err != nil {
		t.Fatalf("QueueByTags: %v", err)
	}
	qMap := qRaw.(map[string]any)
	if qMap["matched_count"].(int) != 1 || qMap["queued_count"].(int) != 1 || qMap["submitted_now"].(int) != 1 {
		t.Fatalf("unexpected QueueByTags result: %+v", qMap)
	}
	select {
	case task := <-dispatchedCh:
		if task.EntryID != e1.ID || task.Phone != e1.Phone || task.DeptID != dept.ID || task.Variables["callback_reason"] != "大客户高意向专项回访" {
			t.Fatalf("unexpected dispatched DialTask: %+v", task)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for QueueByTags task to reach DialPool")
	}

	// Verify queue.by_tags audit entry persisted.
	audits, err := pg.ListAudits(ctx, tid, store.AuditFilter{Action: "queue.by_tags", Limit: 5})
	if err != nil || len(audits) == 0 {
		t.Fatalf("expected queue.by_tags audit entry, err=%v len=%d", err, len(audits))
	}

	// 7. Unanswered signal tagging progression: 未接通 -> 连续未接 -> 重拨耗尽 + EscalationEvent tags.
	e4, err := pg.UpsertEntry(ctx, tid, store.Entry{
		ID:    "ent_th4_" + suffix,
		Name:  "周女士",
		Phone: "13800190004",
	})
	if err != nil {
		t.Fatalf("UpsertEntry e4: %v", err)
	}
	runUnansweredAttempt := func(attemptNo int) string {
		cid := store.NewUUIDv7()
		metaJSON := `{"callback_reason":"专项回访","dept_id":"` + dept.ID + `"}`
		if err := pg.WithTx(ctx, tid, func(tx pgx.Tx) error {
			_, iErr := tx.Exec(ctx, `
				INSERT INTO public.calls (tenant_id, id, route_id, trunk_id, entry_id, dept_id, direction, caller, callee, status, attempt_no, meta)
				VALUES ($1, $2, $3, $4, $5, $6, 'outbound', '01088885678', $7, 'dialing', $8, $9::jsonb)
			`, tid, cid, routeID, trunkID, e4.ID, dept.ID, e4.Phone, attemptNo, metaJSON)
			return iErr
		}); err != nil {
			t.Fatalf("seed unanswered attempt %d: %v", attemptNo, err)
		}
		ev := &sip.Event{
			Headers: map[string]string{
				"Event-Name":                "CHANNEL_HANGUP_COMPLETE",
				"Caller-Destination-Number": e4.Phone,
				"variable_tone_entry_id":     e4.ID,
				"variable_tone_route_id":     routeID,
				"variable_tone_trunk_id":     trunkID,
				"variable_tone_dept_id":      dept.ID,
				"Hangup-Cause":              "NO_ANSWER",
			},
		}
		settleUnansweredOutboundLeg(ctx, pg, tid, cid, ev, NewLogger(&bytes.Buffer{}, slog.LevelError))
		return cid
	}

	_ = runUnansweredAttempt(1)
	entAfter1, err := pg.GetEntry(ctx, tid, e4.ID)
	if err != nil {
		t.Fatalf("GetEntry after attempt 1: %v", err)
	}
	if entAfter1.Tags != "未接通" {
		t.Fatalf("expected tags=未接通 after attempt 1, got %q", entAfter1.Tags)
	}

	_ = runUnansweredAttempt(2)
	entAfter2, err := pg.GetEntry(ctx, tid, e4.ID)
	if err != nil {
		t.Fatalf("GetEntry after attempt 2: %v", err)
	}
	if entAfter2.Tags != "连续未接" {
		t.Fatalf("expected tags=连续未接 after attempt 2, got %q", entAfter2.Tags)
	}

	call3ID := runUnansweredAttempt(3)
	entAfter3, err := pg.GetEntry(ctx, tid, e4.ID)
	if err != nil {
		t.Fatalf("GetEntry after attempt 3: %v", err)
	}
	if entAfter3.Tags != "重拨耗尽" {
		t.Fatalf("expected tags=重拨耗尽 after attempt 3, got %q", entAfter3.Tags)
	}

	// Verify attempt 3 enqueued both CallCompletedEvent and EscalationEvent with tag deltas.
	var sawCall3Comp, sawCall3Esc bool
	if err := pg.WithTx(ctx, tid, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, `SELECT topic, payload::text FROM outbox WHERE tenant_id = $1`, tid)
		if qErr != nil {
			return qErr
		}
		defer rows.Close()
		for rows.Next() {
			var topic, raw string
			if sErr := rows.Scan(&topic, &raw); sErr != nil {
				return sErr
			}
			if topic == outbox.TopicCallCompleted {
				var ce outbox.CallCompletedEvent
				if json.Unmarshal([]byte(raw), &ce) == nil && ce.CallID == call3ID {
					sawCall3Comp = true
					if strings.Join(ce.AddedTags, ",") != "重拨耗尽" || strings.Join(ce.ReplacedTags, ",") != "连续未接" {
						return fmt.Errorf("unexpected call3 CallCompletedEvent tags: added=%v replaced=%v", ce.AddedTags, ce.ReplacedTags)
					}
				}
			}
			if topic == outbox.TopicCallEscalate {
				var ee outbox.EscalationEvent
				if json.Unmarshal([]byte(raw), &ee) == nil && ee.CallID == call3ID {
					sawCall3Esc = true
					if strings.Join(ee.AddedTags, ",") != "重拨耗尽" || strings.Join(ee.ReplacedTags, ",") != "连续未接" {
						return fmt.Errorf("unexpected call3 EscalationEvent tags: added=%v replaced=%v", ee.AddedTags, ee.ReplacedTags)
					}
				}
			}
		}
		return rows.Err()
	}); err != nil {
		t.Fatalf("verify call3 outbox: %v", err)
	}
	if !sawCall3Comp || !sawCall3Esc {
		t.Fatalf("expected both call_completed and call_escalate for exhausted call3, got comp=%v esc=%v", sawCall3Comp, sawCall3Esc)
	}
}
