package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type outboxRow struct {
	ID       string
	TenantID string
	Topic    string
	Payload  map[string]any
}

type memBackend struct {
	mu        sync.Mutex
	seq       int
	routes    map[string]BindRouteInput
	schemas   map[string]PutSchemaInput
	guards    map[string]PutGuardInput
	entries   map[string][]EntryItem
	schedules map[string]ScheduleSlot
	records   map[string]SaveRecordInput
	outbox    []outboxRow
}

func newMemBackend() *memBackend {
	return &memBackend{
		routes:    make(map[string]BindRouteInput),
		schemas:   make(map[string]PutSchemaInput),
		guards:    make(map[string]PutGuardInput),
		entries:   make(map[string][]EntryItem),
		schedules: make(map[string]ScheduleSlot),
		records:   make(map[string]SaveRecordInput),
	}
}

func (b *memBackend) nextID(prefix string) string {
	b.seq++
	return fmt.Sprintf("%s-%d", prefix, b.seq)
}

func (b *memBackend) BindRoute(_ context.Context, tenantID string, in BindRouteInput) (BindRouteOutput, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	key := tenantID + "|" + in.Pattern
	b.routes[key] = in
	return BindRouteOutput{RouteID: b.nextID("rt"), Bound: true}, nil
}

func (b *memBackend) PutSchema(_ context.Context, tenantID string, in PutSchemaInput) (PutSchemaOutput, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	key := tenantID + "|" + in.Code
	b.schemas[key] = in
	return PutSchemaOutput{SchemaID: b.nextID("sch"), Version: 1}, nil
}

func (b *memBackend) PutGuard(_ context.Context, tenantID string, in PutGuardInput) (PutGuardOutput, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	key := tenantID + "|" + in.Code
	b.guards[key] = in
	return PutGuardOutput{GuardID: b.nextID("grd"), KeywordCount: len(in.Keywords)}, nil
}

func (b *memBackend) FindEntry(_ context.Context, tenantID string, in FindEntryInput) (FindEntryOutput, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	list := b.entries[tenantID]
	var matched []EntryItem
	q := strings.ToLower(in.Query)
	for _, it := range list {
		if strings.Contains(strings.ToLower(it.Content), q) || strings.Contains(strings.ToLower(it.Title), q) {
			matched = append(matched, it)
		}
	}
	return FindEntryOutput{Items: matched}, nil
}

func (b *memBackend) GetSchedule(_ context.Context, tenantID string, in GetScheduleInput) (GetScheduleOutput, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var slots []ScheduleSlot
	prefix := tenantID + "|" + in.ResourceID + "|" + in.SlotDate + "|"
	for k, v := range b.schedules {
		if !strings.HasPrefix(k, prefix) {
			continue
		}
		if in.SlotCode != "" && v.SlotCode != in.SlotCode {
			continue
		}
		slots = append(slots, v)
	}
	return GetScheduleOutput{Slots: slots}, nil
}

func (b *memBackend) PutSchedule(_ context.Context, tenantID string, in PutScheduleInput) (PutScheduleOutput, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	key := tenantID + "|" + in.ResourceID + "|" + in.SlotDate + "|" + in.SlotCode
	existing, exists := b.schedules[key]
	if exists && in.SourceRank < existing.SourceRank {
		return PutScheduleOutput{}, fmt.Errorf(
			"%w: incoming rank=%d < existing rank=%d",
			ErrScheduleRankLocked, in.SourceRank, existing.SourceRank,
		)
	}

	prevStatus := ""
	if exists {
		prevStatus = existing.Status
	}
	b.schedules[key] = ScheduleSlot{
		ResourceID: in.ResourceID,
		SlotDate:   in.SlotDate,
		SlotCode:   in.SlotCode,
		Status:     in.Status,
		Capacity:   in.Capacity,
		SourceRank: in.SourceRank,
		Reason:     in.Reason,
	}

	out := PutScheduleOutput{
		ResourceID:     in.ResourceID,
		SlotDate:       in.SlotDate,
		SlotCode:       in.SlotCode,
		PreviousStatus: prevStatus,
		Status:         in.Status,
		SourceRank:     in.SourceRank,
	}
	if prevStatus == ScheduleOpen && in.Status == ScheduleClosed {
		obID := b.nextID("ob")
		b.outbox = append(b.outbox, outboxRow{
			ID:       obID,
			TenantID: tenantID,
			Topic:    "schedule_closed",
			Payload: map[string]any{
				"resource_id":     in.ResourceID,
				"slot_date":       in.SlotDate,
				"slot_code":       in.SlotCode,
				"previous_status": ScheduleOpen,
				"status":          ScheduleClosed,
				"source_rank":     in.SourceRank,
				"group_id":        in.GroupID,
				"reason":          in.Reason,
			},
		})
		out.OutboxEnqueued = true
		out.OutboxID = obID
	}
	return out, nil
}

func (b *memBackend) SaveRecord(_ context.Context, tenantID string, in SaveRecordInput) (SaveRecordOutput, error) {
	if in.Channel != RightEvidenceChannel {
		return SaveRecordOutput{}, ErrRightChannelRequired
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	id := b.nextID("rec")
	b.records[tenantID+"|"+id] = in
	return SaveRecordOutput{RecordID: id, Channel: in.Channel}, nil
}

func (b *memBackend) SendSMS(_ context.Context, tenantID string, in SendSMSInput) (SendSMSOutput, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	id := b.nextID("ob")
	b.outbox = append(b.outbox, outboxRow{
		ID:       id,
		TenantID: tenantID,
		Topic:    "sms",
		Payload:  map[string]any{"recipient": in.Recipient, "template_code": in.TemplateCode},
	})
	return SendSMSOutput{OutboxID: id, Status: "PENDING"}, nil
}

func (b *memBackend) PushAlert(_ context.Context, tenantID string, in PushAlertInput) (PushAlertOutput, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	id := b.nextID("ob")
	b.outbox = append(b.outbox, outboxRow{
		ID:       id,
		TenantID: tenantID,
		Topic:    "alert_event",
		Payload:  map[string]any{"group_id": in.GroupID, "severity": in.Severity, "summary": in.Summary},
	})
	return PushAlertOutput{OutboxID: id, Status: "PENDING"}, nil
}

func (b *memBackend) QueueCalls(_ context.Context, tenantID string, in QueueCallsInput) (QueueCallsOutput, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	id := b.nextID("ob")
	b.outbox = append(b.outbox, outboxRow{
		ID:       id,
		TenantID: tenantID,
		Topic:    "call_queue",
		Payload:  map[string]any{"route_pattern": in.RoutePattern, "count": len(in.Targets)},
	})
	return QueueCallsOutput{BatchOutboxID: id, QueuedCount: len(in.Targets)}, nil
}

type headerTransport struct {
	headers map[string]string
	base    http.RoundTripper
}

func (t *headerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	cloned := req.Clone(req.Context())
	for k, v := range t.headers {
		cloned.Header.Set(k, v)
	}
	rt := t.base
	if rt == nil {
		rt = http.DefaultTransport
	}
	return rt.RoundTrip(cloned)
}

func connectTestClient(ctx context.Context, t *testing.T, endpoint string, headers map[string]string) *mcp.ClientSession {
	client := mcp.NewClient(&mcp.Implementation{
		Name:    "tone-e2e-client",
		Version: "3.0.0",
	}, nil)
	transport := &mcp.StreamableClientTransport{
		Endpoint: endpoint,
		HTTPClient: &http.Client{
			Transport: &headerTransport{headers: headers},
		},
	}
	session, err := client.Connect(ctx, transport, nil)
	if err != nil {
		t.Fatalf("MCP client Connect(%s) failed: %v", endpoint, err)
	}
	t.Cleanup(func() {
		if closeErr := session.Close(); closeErr != nil {
			t.Logf("session close notice: %v", closeErr)
		}
	})
	return session
}

func TestZeroTenantIDOnInputStructs(t *testing.T) {
	inputTypes := []reflect.Type{
		reflect.TypeOf(BindRouteInput{}),
		reflect.TypeOf(PutSchemaInput{}),
		reflect.TypeOf(PutGuardInput{}),
		reflect.TypeOf(FindEntryInput{}),
		reflect.TypeOf(GetScheduleInput{}),
		reflect.TypeOf(PutScheduleInput{}),
		reflect.TypeOf(SaveRecordInput{}),
		reflect.TypeOf(SendSMSInput{}),
		reflect.TypeOf(PushAlertInput{}),
		reflect.TypeOf(QueueCallsInput{}),
		reflect.TypeOf(CallTarget{}),
	}
	for _, typ := range inputTypes {
		for i := 0; i < typ.NumField(); i++ {
			f := typ.Field(i)
			lowerName := strings.ToLower(f.Name)
			jsonTag := strings.ToLower(f.Tag.Get("json"))
			if strings.Contains(lowerName, "tenant") || strings.Contains(jsonTag, "tenant_id") || strings.Contains(jsonTag, "tenant") {
				t.Fatalf("forbidden tenant field found on %s.%s (json=%q)", typ.Name(), f.Name, f.Tag.Get("json"))
			}
		}
	}
}

func TestMCPStreamableHTTPAll10ToolsAndInvariants(t *testing.T) {
	backend := newMemBackend()
	backend.entries[LocalTenantID] = []EntryItem{
		{ID: "ent-1", Title: "Refund SLA", Content: "Standard refund processing takes 3 business days.", Score: 0.96},
	}

	gw, err := NewGateway(Config{
		Edition: EditionOnPrem,
		Backend: backend,
	})
	if err != nil {
		t.Fatalf("NewGateway onprem: %v", err)
	}

	srv := httptest.NewServer(gw.Handler())
	defer srv.Close()

	ctx := context.Background()
	session := connectTestClient(ctx, t, srv.URL+MountPath, map[string]string{
		"X-Tenant-ID": "spoofed_external_org",
	})

	toolsRes, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools error: %v", err)
	}
	var gotNames []string
	for _, tool := range toolsRes.Tools {
		gotNames = append(gotNames, tool.Name)
		schemaBytes, marshalErr := json.Marshal(tool.InputSchema)
		if marshalErr != nil {
			t.Fatalf("marshal InputSchema for %s: %v", tool.Name, marshalErr)
		}
		if strings.Contains(strings.ToLower(string(schemaBytes)), "tenant_id") {
			t.Fatalf("tool %s InputSchema leaked tenant_id: %s", tool.Name, string(schemaBytes))
		}
	}
	slices.Sort(gotNames)
	wantNames := slices.Clone(All10Tools())
	slices.Sort(wantNames)
	if !slices.Equal(gotNames, wantNames) {
		t.Fatalf("registered tools = %v, want exact 10 %v", gotNames, wantNames)
	}

	// 1. bind_route
	mustCallOK(ctx, t, session, "bind_route", map[string]any{
		"pattern":     "^6001$",
		"direction":   "inbound",
		"preset_code": "default_voice",
		"guard_code":  "redline_core",
		"schema_code": "intake_v1",
		"group_id":    "grp-ops",
	})

	// 2. put_schema
	mustCallOK(ctx, t, session, "put_schema", map[string]any{
		"code":  "intake_v1",
		"title": "Service Intake Record",
		"definition": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"confirmed": map[string]any{"type": "boolean"},
			},
		},
	})

	// 3. put_guard
	mustCallOK(ctx, t, session, "put_guard", map[string]any{
		"code":            "redline_core",
		"action":          "flush_transfer",
		"keywords":        []string{"投诉工信部", "立即转人工"},
		"transfer_target": "sofia/internal/1000@127.0.0.1",
	})

	// 4. find_entry
	entryRaw := mustCallOK(ctx, t, session, "find_entry", map[string]any{
		"query": "refund",
	})
	if !strings.Contains(entryRaw, "ent-1") {
		t.Fatalf("find_entry output = %s, expected ent-1 from local tenant", entryRaw)
	}

	// 5 & 6. put_schedule + get_schedule
	mustCallOK(ctx, t, session, "put_schedule", map[string]any{
		"resource_id": "res-bay-01",
		"slot_date":   "2026-12-15",
		"slot_code":   "AM",
		"status":      "OPEN",
		"capacity":    12,
		"source_rank": 2,
		"group_id":    "grp-ops",
	})
	if got := len(backend.outbox); got != 0 {
		t.Fatalf("outbox len after initial OPEN = %d, want 0", got)
	}

	// OPEN -> CLOSED with source_rank=3 auto-enqueues outbox event.
	closeRaw := mustCallOK(ctx, t, session, "put_schedule", map[string]any{
		"resource_id": "res-bay-01",
		"slot_date":   "2026-12-15",
		"slot_code":   "AM",
		"status":      "CLOSED",
		"capacity":    0,
		"source_rank": 3,
		"reason":      "facility maintenance",
		"group_id":    "grp-ops",
	})
	if !strings.Contains(closeRaw, `"outbox_enqueued":true`) {
		t.Fatalf("expected outbox_enqueued:true on OPEN->CLOSED, got %s", closeRaw)
	}
	if len(backend.outbox) != 1 || backend.outbox[0].Topic != "schedule_closed" || backend.outbox[0].TenantID != LocalTenantID {
		t.Fatalf("unexpected outbox after OPEN->CLOSED: %+v", backend.outbox)
	}

	// source_rank=2 attempt to overwrite source_rank=3 MUST be rejected.
	mustCallRejected(ctx, t, session, "put_schedule", map[string]any{
		"resource_id": "res-bay-01",
		"slot_date":   "2026-12-15",
		"slot_code":   "AM",
		"status":      "OPEN",
		"capacity":    10,
		"source_rank": 2,
	})

	schedRaw := mustCallOK(ctx, t, session, "get_schedule", map[string]any{
		"resource_id": "res-bay-01",
		"slot_date":   "2026-12-15",
	})
	if !strings.Contains(schedRaw, `"status":"CLOSED"`) || !strings.Contains(schedRaw, `"source_rank":3`) {
		t.Fatalf("get_schedule must remain CLOSED at rank=3, got %s", schedRaw)
	}

	// 7. save_record: channel=0 MUST be rejected; channel=1 MUST succeed.
	mustCallRejected(ctx, t, session, "save_record", map[string]any{
		"call_id":     "0193c5a0-0000-7000-8000-000000000001",
		"schema_code": "intake_v1",
		"payload":     map[string]any{"confirmed": true},
		"channel":     0,
		"start_ms":    1200,
		"end_ms":      2600,
		"quote":       "synthesized left track attempt",
	})
	if len(backend.records) != 0 {
		t.Fatalf("save_record channel=0 must not persist records, got %d", len(backend.records))
	}

	recRaw := mustCallOK(ctx, t, session, "save_record", map[string]any{
		"call_id":     "0193c5a0-0000-7000-8000-000000000001",
		"schema_code": "intake_v1",
		"payload":     map[string]any{"confirmed": true},
		"channel":     1,
		"start_ms":    1200,
		"end_ms":      2600,
		"quote":       "confirmed for Tuesday morning",
	})
	if !strings.Contains(recRaw, `"channel":1`) || len(backend.records) != 1 {
		t.Fatalf("save_record channel=1 failed to persist: %s", recRaw)
	}

	// 8. send_sms
	mustCallOK(ctx, t, session, "send_sms", map[string]any{
		"recipient":       "+8613800138000",
		"template_code":   "TPL_CONFIRM_01",
		"params":          map[string]string{"date": "2026-12-15"},
		"idempotency_key": "sms-idem-1",
	})

	// 9. push_alert
	mustCallOK(ctx, t, session, "push_alert", map[string]any{
		"group_id": "grp-ops",
		"severity": "critical",
		"summary":  "urgent customer callback needed",
		"call_id":  "0193c5a0-0000-7000-8000-000000000001",
	})

	// 10. queue_calls
	qRaw := mustCallOK(ctx, t, session, "queue_calls", map[string]any{
		"route_pattern": "^6001$",
		"targets": []map[string]any{
			{"phone": "+8613900139001", "variables": map[string]any{"slot": "AM"}},
			{"phone": "+8613900139002", "variables": map[string]any{"slot": "PM"}},
		},
	})
	if !strings.Contains(qRaw, `"queued_count":2`) {
		t.Fatalf("queue_calls unexpected response: %s", qRaw)
	}

	if _, ok := backend.routes["local|^6001$"]; !ok {
		t.Fatalf("onprem route was not stored under tenant 'local': %+v", backend.routes)
	}
}

func TestMCPCloudHeaderTenantIsolationAndAuthRejection(t *testing.T) {
	backend := newMemBackend()
	gw, err := NewGateway(Config{
		Edition:      EditionCloud,
		Backend:      backend,
		TenantHeader: "X-Tenant-ID",
		BearerToken:  "vst_cloud_live_token_99",
	})
	if err != nil {
		t.Fatalf("NewGateway cloud: %v", err)
	}

	srv := httptest.NewServer(gw.Handler())
	defer srv.Close()

	resp, err := http.Post(srv.URL+MountPath, "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("raw post without auth: %v", err)
	}
	if closeErr := resp.Body.Close(); closeErr != nil {
		t.Fatalf("close body: %v", closeErr)
	}
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status without credentials = %d, want 401", resp.StatusCode)
	}

	ctx := context.Background()
	alphaSession := connectTestClient(ctx, t, srv.URL+MountPath, map[string]string{
		"Authorization": "Bearer vst_cloud_live_token_99",
		"X-Tenant-ID":   "org_alpha",
	})
	betaSession := connectTestClient(ctx, t, srv.URL+MountPath, map[string]string{
		"Authorization": "Bearer vst_cloud_live_token_99",
		"X-Tenant-ID":   "org_beta",
	})

	mustCallOK(ctx, t, alphaSession, "bind_route", map[string]any{
		"pattern":     "^8100$",
		"preset_code": "preset_a",
	})
	mustCallOK(ctx, t, betaSession, "bind_route", map[string]any{
		"pattern":     "^8100$",
		"preset_code": "preset_b",
	})

	if backend.routes["org_alpha|^8100$"].PresetCode != "preset_a" {
		t.Fatalf("org_alpha route missing or corrupted: %+v", backend.routes)
	}
	if backend.routes["org_beta|^8100$"].PresetCode != "preset_b" {
		t.Fatalf("org_beta route missing or corrupted: %+v", backend.routes)
	}
}

func TestMCPSandboxDualFactorAndUntrustedApprovalGate(t *testing.T) {
	backend := newMemBackend()
	now := time.Date(2026, 12, 15, 13, 0, 0, 0, time.UTC)
	var curRemoteIP = "10.240.1.5"
	var created []PendingApproval

	gw, err := NewGateway(Config{
		Edition:           EditionCloud,
		Backend:           backend,
		RequireDualFactor: true,
		RemoteIPFunc: func(_ *http.Request) string {
			return curRemoteIP
		},
		Now: func() time.Time { return now },
		OnApprovalCreated: func(_ context.Context, a PendingApproval) {
			created = append(created, a)
		},
	})
	if err != nil {
		t.Fatalf("NewGateway: %v", err)
	}

	tok, err := GenerateSandboxToken("org_gamma")
	if err != nil {
		t.Fatalf("GenerateSandboxToken: %v", err)
	}
	if err := gw.RegisterSandbox(tok, "org_gamma", "10.240.1.5"); err != nil {
		t.Fatalf("RegisterSandbox: %v", err)
	}

	srv := httptest.NewServer(gw.Handler())
	defer srv.Close()

	// Wrong source IP must be rejected even with valid vst_ token!
	curRemoteIP = "10.240.1.99"
	req, _ := http.NewRequest(http.MethodPost, srv.URL+MountPath, strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do spoofed IP request: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("spoofed IP status = %d, want 401", resp.StatusCode)
	}

	// Matching IP + untrusted voice turn header.
	curRemoteIP = "10.240.1.5"
	ctx := context.Background()
	session := connectTestClient(ctx, t, srv.URL+MountPath, map[string]string{
		"Authorization":  "Bearer " + tok,
		"X-Tenant-ID":    "spoofed_other_tenant",
		TurnHeader:       TurnUntrustedVoice,
		TurnCallIDHeader: "call-untrusted-01",
	})

	// Safe tool find_entry works normally under org_gamma (ignoring spoofed header).
	backend.entries["org_gamma"] = []EntryItem{{ID: "g1", Title: "FAQ", Content: "Gamma policy", Score: 0.9}}
	out := mustCallOK(ctx, t, session, "find_entry", map[string]any{"query": "Gamma"})
	if !strings.Contains(out, "g1") {
		t.Fatalf("expected g1 for org_gamma, got %s", out)
	}

	// High-risk queue_calls from untrusted voice turn MUST be intercepted into 30m approval.
	res, callErr := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "queue_calls",
		Arguments: map[string]any{
			"route_pattern": "^9001$",
			"targets":       []map[string]any{{"phone": "+8613800138001"}},
		},
	})
	if callErr == nil && (res == nil || !res.IsError) {
		t.Fatalf("expected mcp_approval_required error, got success")
	}
	if len(backend.outbox) != 0 {
		t.Fatalf("queue_calls must not execute outbox before supervisor confirmation")
	}
	if len(created) != 1 || created[0].ToolName != "queue_calls" || created[0].TenantID != "org_gamma" {
		t.Fatalf("unexpected pending approval: %+v", created)
	}

	// Batch send_sms and put_schedule from untrusted turn also intercepted.
	mustCallRejected(ctx, t, session, "send_sms", map[string]any{
		"recipient":     "+8613800000001,+8613800000002",
		"template_code": "TPL_BATCH",
	})
	mustCallRejected(ctx, t, session, "put_schedule", map[string]any{
		"resource_id": "res-1",
		"slot_date":   "2026-12-16",
		"slot_code":   "AM",
		"status":      "CLOSED",
		"source_rank": 2,
	})
	if len(created) != 3 {
		t.Fatalf("expected 3 pending approvals, got %d", len(created))
	}

	// Agent role cannot confirm!
	if _, _, err := gw.ConfirmApproval(ctx, "org_gamma", created[0].ID, "usr-agent", "agent", "pop"); !errors.Is(err, ErrApprovalForbidden) {
		t.Fatalf("agent confirm err = %v, want ErrApprovalForbidden", err)
	}

	// Supervisor confirms within 30m -> executes into outbox!
	apr, _, err := gw.ConfirmApproval(ctx, "org_gamma", created[0].ID, "usr-sup", "supervisor", "pop")
	if err != nil || apr.Status != "approved" {
		t.Fatalf("supervisor confirm failed: apr=%+v err=%v", apr, err)
	}
	if len(backend.outbox) != 1 || backend.outbox[0].TenantID != "org_gamma" || backend.outbox[0].Topic != "call_queue" {
		t.Fatalf("expected queued outbox item after confirmation, got %+v", backend.outbox)
	}

	// Expired (>30m) approval cannot be confirmed.
	now = now.Add(31 * time.Minute)
	if _, _, err := gw.ConfirmApproval(ctx, "org_gamma", created[1].ID, "usr-sup", "supervisor", "pop"); !errors.Is(err, ErrApprovalExpired) {
		t.Fatalf("expired confirm err = %v, want ErrApprovalExpired", err)
	}
}

func mustCallOK(ctx context.Context, t *testing.T, session *mcp.ClientSession, name string, args map[string]any) string {
	res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      name,
		Arguments: args,
	})
	if err != nil {
		t.Fatalf("CallTool(%s) transport error: %v", name, err)
	}
	if res.IsError {
		t.Fatalf("CallTool(%s) returned tool error: %+v", name, extractResultJSON(res))
	}
	return extractResultJSON(res)
}

func mustCallRejected(ctx context.Context, t *testing.T, session *mcp.ClientSession, name string, args map[string]any) {
	res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      name,
		Arguments: args,
	})
	if err != nil {
		return
	}
	if res == nil || !res.IsError {
		t.Fatalf("CallTool(%s) expected rejection, but succeeded with: %s", name, extractResultJSON(res))
	}
}

func extractResultJSON(res *mcp.CallToolResult) string {
	if res == nil {
		return ""
	}
	if res.StructuredContent != nil {
		if b, err := json.Marshal(res.StructuredContent); err == nil {
			return string(b)
		}
	}
	var parts []string
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			parts = append(parts, tc.Text)
		} else if b, err := json.Marshal(c); err == nil {
			parts = append(parts, string(b))
		}
	}
	return strings.Join(parts, "\n")
}
