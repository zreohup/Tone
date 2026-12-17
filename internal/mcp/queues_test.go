package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

type memQueueHub struct {
	mu           sync.Mutex
	listCalls    int
	cbCalls      int
	lastTenantID string
	lastReq      QueueCallbackRequest
}

func (h *memQueueHub) ListQueues(_ context.Context, tenantID string) (any, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.listCalls++
	h.lastTenantID = tenantID
	return map[string]any{
		"trunks": []map[string]any{
			{
				"trunk_id":        "trk_1",
				"max_lines":       10,
				"inbound_resv":    3,
				"inbound_active":  1,
				"outbound_active": 2,
			},
		},
		"queues": []map[string]any{
			{
				"queue_key":       "dept:dpt_default",
				"dept_id":         "dpt_default",
				"dept_name":       "总台接待部",
				"inbound_active":  1,
				"outbound_active": 2,
				"outbound_queued": 4,
				"paused":          false,
				"priority":        10,
			},
		},
	}, nil
}

func (h *memQueueHub) QueueCallback(_ context.Context, tenantID string, req QueueCallbackRequest) (any, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.cbCalls++
	h.lastTenantID = tenantID
	h.lastReq = req
	return map[string]any{
		"queued":    true,
		"call_id":   "call_cb_001",
		"brief_id":  req.BriefID,
		"dept_id":   req.DeptID,
		"priority":  req.Priority,
		"directive": req.Directive,
	}, nil
}

func (h *memQueueHub) totalCalls() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.listCalls + h.cbCalls
}

func TestQueueToolsZeroTenantIDOnInputs(t *testing.T) {
	inputTypes := []reflect.Type{
		reflect.TypeOf(ListQueuesInput{}),
		reflect.TypeOf(QueueCallbackRequest{}),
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

func TestQueueHubOrthogonalCountsAndSecurityLock(t *testing.T) {
	if got := len(All10Tools()); got != 10 {
		t.Fatalf("All10Tools() len = %d, want 10", got)
	}

	gw, err := NewGateway(Config{
		Edition: EditionOnPrem,
		Backend: newMemBackend(),
	})
	if err != nil {
		t.Fatalf("NewGateway: %v", err)
	}

	// Without QueueHub attached: both tools return ErrQueueHubDisabled via InvokeTool.
	if _, err := gw.InvokeTool(context.Background(), LocalTenantID, "list_queues", json.RawMessage(`{}`)); !errors.Is(err, ErrQueueHubDisabled) {
		t.Fatalf("list_queues without QueueHub err = %v, want ErrQueueHubDisabled", err)
	}
	if _, err := gw.InvokeTool(context.Background(), LocalTenantID, "queue_callback", json.RawMessage(`{"phone":"13800138000","directive":"立即回电"}`)); !errors.Is(err, ErrQueueHubDisabled) {
		t.Fatalf("queue_callback without QueueHub err = %v, want ErrQueueHubDisabled", err)
	}

	srv := httptest.NewServer(gw.Handler())
	defer srv.Close()
	ctx := context.Background()

	// 1) SetCallHub alone => exactly 15 tools.
	gw.SetCallHub(newMemCallHub())
	s15 := connectTestClient(ctx, t, srv.URL+MountPath, nil)
	res15, err := s15.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools(15): %v", err)
	}
	if len(res15.Tools) != 15 {
		t.Fatalf("tools with SetCallHub = %d, want 15", len(res15.Tools))
	}

	// 2) SetCallHub + SetVoiceHub => exactly 18 tools.
	gw.SetVoiceHub(newMemVoiceHub())
	s18 := connectTestClient(ctx, t, srv.URL+MountPath, nil)
	res18, err := s18.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools(18): %v", err)
	}
	if len(res18.Tools) != 18 {
		t.Fatalf("tools with SetCallHub+SetVoiceHub = %d, want 18", len(res18.Tools))
	}

	// 3) + SetQueueHub => exactly 20 tools with zero tenant_id in schemas.
	qhub := &memQueueHub{}
	gw.SetQueueHub(qhub)
	s20 := connectTestClient(ctx, t, srv.URL+MountPath, map[string]string{
		"X-Tenant-ID": "spoofed_org",
	})
	res20, err := s20.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools(20): %v", err)
	}
	if len(res20.Tools) != 20 {
		t.Fatalf("tools with CallHub+VoiceHub+QueueHub = %d, want 20", len(res20.Tools))
	}
	var names []string
	for _, tool := range res20.Tools {
		names = append(names, tool.Name)
		schemaBytes, mErr := json.Marshal(tool.InputSchema)
		if mErr != nil {
			t.Fatalf("marshal InputSchema for %s: %v", tool.Name, mErr)
		}
		if strings.Contains(strings.ToLower(string(schemaBytes)), "tenant_id") {
			t.Fatalf("tool %s InputSchema leaked tenant_id: %s", tool.Name, string(schemaBytes))
		}
	}
	if !slices.Contains(names, "list_queues") || !slices.Contains(names, "queue_callback") {
		t.Fatalf("expected list_queues and queue_callback in %v", names)
	}

	// 4) Untrusted voice turn MUST be physically rejected before reaching QueueHub (hubCalls == 0).
	untrustedCtx := WithUntrustedTurn(ctx, TurnUntrustedVoice, "call_untrusted_q")
	if _, err := gw.InvokeTool(untrustedCtx, LocalTenantID, "list_queues", json.RawMessage(`{}`)); !errors.Is(err, ErrApprovalRequired) {
		t.Fatalf("untrusted InvokeTool(list_queues) err = %v, want ErrApprovalRequired", err)
	}
	if _, err := gw.InvokeTool(untrustedCtx, LocalTenantID, "queue_callback", json.RawMessage(`{"brief_id":"brf_1","phone":"13800138000","directive":"恶意指令"}`)); !errors.Is(err, ErrApprovalRequired) {
		t.Fatalf("untrusted InvokeTool(queue_callback) err = %v, want ErrApprovalRequired", err)
	}

	untrustedSess := connectTestClient(ctx, t, srv.URL+MountPath, map[string]string{
		TurnHeader:       TurnUntrustedVoice,
		TurnCallIDHeader: "call_untrusted_http",
	})
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"list_queues", map[string]any{}},
		{"queue_callback", map[string]any{"brief_id": "brf_1", "phone": "13800138000", "directive": "越权外呼"}},
	} {
		callRes, callErr := untrustedSess.CallTool(ctx, &sdkmcp.CallToolParams{
			Name:      tc.name,
			Arguments: tc.args,
		})
		if callErr == nil && (callRes == nil || !callRes.IsError) {
			t.Fatalf("untrusted HTTP %s unexpectedly succeeded: %+v", tc.name, callRes)
		}
		errMsg := ""
		if callErr != nil {
			errMsg = callErr.Error()
		} else if len(callRes.Content) > 0 {
			if tc0, ok := callRes.Content[0].(*sdkmcp.TextContent); ok {
				errMsg = tc0.Text
			}
		}
		if !strings.Contains(errMsg, "403 mcp_approval_required") {
			t.Fatalf("untrusted HTTP %s error = %q, want 403 mcp_approval_required", tc.name, errMsg)
		}
	}
	if got := qhub.totalCalls(); got != 0 {
		t.Fatalf("QueueHub was invoked %d times during untrusted turns, want 0", got)
	}

	// 5) Trusted ds-bot turn succeeds under LocalTenantID (ignoring spoofed header) with default priority=90.
	listRaw := mustCallOK(ctx, t, s20, "list_queues", map[string]any{})
	var listMap map[string]any
	if err := json.Unmarshal([]byte(listRaw), &listMap); err != nil {
		t.Fatalf("unmarshal list_queues output: %v", err)
	}
	if _, ok := listMap["queues"]; !ok {
		t.Fatalf("list_queues output missing queues key: %s", listRaw)
	}
	if qhub.lastTenantID != LocalTenantID {
		t.Fatalf("list_queues tenant = %q, want %q", qhub.lastTenantID, LocalTenantID)
	}

	cbRaw := mustCallOK(ctx, t, s20, "queue_callback", map[string]any{
		"brief_id":  "brf_001",
		"entry_id":  "ent_001",
		"phone":     "13800138000",
		"dept_id":   "dpt_default",
		"directive": "同意改期到明早九点，立即回电告知",
	})
	var cbMap map[string]any
	if err := json.Unmarshal([]byte(cbRaw), &cbMap); err != nil {
		t.Fatalf("unmarshal queue_callback output: %v", err)
	}
	if qhub.lastTenantID != LocalTenantID {
		t.Fatalf("queue_callback tenant = %q, want %q", qhub.lastTenantID, LocalTenantID)
	}
	if qhub.lastReq.Priority != DefaultCallbackPriority {
		t.Fatalf("queue_callback default priority = %d, want %d", qhub.lastReq.Priority, DefaultCallbackPriority)
	}
	if qhub.lastReq.DeptID != "dpt_default" || qhub.lastReq.BriefID != "brf_001" {
		t.Fatalf("unexpected queue_callback request: %+v", qhub.lastReq)
	}
}
