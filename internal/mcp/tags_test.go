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

type memTagHub struct {
	mu           sync.Mutex
	listCalls    int
	tagCalls     int
	queueCalls   int
	lastTenantID string
	lastList     ListTagsInput
	lastTag      TagCustomerInput
	lastQueue    QueueByTagsInput
}

func (h *memTagHub) ListTags(_ context.Context, tenantID string, in ListTagsInput) (any, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.listCalls++
	h.lastTenantID = tenantID
	h.lastList = in
	return map[string]any{
		"tags": []map[string]any{
			{
				"id":        "tag_001",
				"dept_id":   in.DeptID,
				"name":      "高意向",
				"kind":      "preset",
				"hit_count": 12,
			},
		},
		"entries": []map[string]any{
			{
				"entry_id": "ent_001",
				"phone":    "13800138000",
				"tags":     []string{"高意向"},
			},
		},
	}, nil
}

func (h *memTagHub) TagCustomer(_ context.Context, tenantID string, in TagCustomerInput) (any, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.tagCalls++
	h.lastTenantID = tenantID
	h.lastTag = in
	return map[string]any{
		"ok":            true,
		"action":        in.Action,
		"entry_id":      in.EntryID,
		"tag_id":        in.TagID,
		"target_tag_id": in.TargetTagID,
		"added_tags":    in.AddTags,
		"locked_tags":   in.LockTags,
	}, nil
}

func (h *memTagHub) QueueByTags(_ context.Context, tenantID string, in QueueByTagsInput) (any, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.queueCalls++
	h.lastTenantID = tenantID
	h.lastQueue = in
	return map[string]any{
		"batch_id":     "bat_tags_001",
		"queued_count": 5,
		"dept_id":      in.DeptID,
		"priority":     in.Priority,
		"directive":    in.Directive,
		"include_tags": in.IncludeTags,
		"exclude_tags": in.ExcludeTags,
	}, nil
}

func (h *memTagHub) totalCalls() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.listCalls + h.tagCalls + h.queueCalls
}

func TestTagToolsZeroTenantIDOnInputs(t *testing.T) {
	inputTypes := []reflect.Type{
		reflect.TypeOf(ListTagsInput{}),
		reflect.TypeOf(TagCustomerInput{}),
		reflect.TypeOf(QueueByTagsInput{}),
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

func TestTagHubOrthogonalCountsAndSecurityLock(t *testing.T) {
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

	// Without TagHub attached: all 3 tools return ErrTagHubDisabled via InvokeTool.
	if _, err := gw.InvokeTool(context.Background(), LocalTenantID, "list_tags", json.RawMessage(`{}`)); !errors.Is(err, ErrTagHubDisabled) {
		t.Fatalf("list_tags without TagHub err = %v, want ErrTagHubDisabled", err)
	}
	if _, err := gw.InvokeTool(context.Background(), LocalTenantID, "tag_customer", json.RawMessage(`{"entry_id":"ent_1","add_tags":["高意向"]}`)); !errors.Is(err, ErrTagHubDisabled) {
		t.Fatalf("tag_customer without TagHub err = %v, want ErrTagHubDisabled", err)
	}
	if _, err := gw.InvokeTool(context.Background(), LocalTenantID, "queue_by_tags", json.RawMessage(`{"include_tags":["高意向"],"directive":"回访高意向客户"}`)); !errors.Is(err, ErrTagHubDisabled) {
		t.Fatalf("queue_by_tags without TagHub err = %v, want ErrTagHubDisabled", err)
	}

	srv := httptest.NewServer(gw.Handler())
	defer srv.Close()
	ctx := context.Background()

	// 1) SetCallHub => 15 tools.
	gw.SetCallHub(newMemCallHub())
	s15 := connectTestClient(ctx, t, srv.URL+MountPath, nil)
	res15, err := s15.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools(15): %v", err)
	}
	if len(res15.Tools) != 15 {
		t.Fatalf("tools with SetCallHub = %d, want 15", len(res15.Tools))
	}

	// 2) + SetVoiceHub => 18 tools.
	gw.SetVoiceHub(newMemVoiceHub())
	s18 := connectTestClient(ctx, t, srv.URL+MountPath, nil)
	res18, err := s18.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools(18): %v", err)
	}
	if len(res18.Tools) != 18 {
		t.Fatalf("tools with SetCallHub+SetVoiceHub = %d, want 18", len(res18.Tools))
	}

	// 3) + SetQueueHub => 20 tools.
	gw.SetQueueHub(&memQueueHub{})
	s20 := connectTestClient(ctx, t, srv.URL+MountPath, nil)
	res20, err := s20.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools(20): %v", err)
	}
	if len(res20.Tools) != 20 {
		t.Fatalf("tools with CallHub+VoiceHub+QueueHub = %d, want 20", len(res20.Tools))
	}

	// 4) + SetTagHub => 23 tools with zero tenant_id in schemas.
	thub := &memTagHub{}
	gw.SetTagHub(thub)
	s23 := connectTestClient(ctx, t, srv.URL+MountPath, map[string]string{
		"X-Tenant-ID": "spoofed_org",
	})
	res23, err := s23.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools(23): %v", err)
	}
	if len(res23.Tools) != 23 {
		t.Fatalf("tools with CallHub+VoiceHub+QueueHub+TagHub = %d, want 23", len(res23.Tools))
	}
	var names []string
	for _, tool := range res23.Tools {
		names = append(names, tool.Name)
		schemaBytes, mErr := json.Marshal(tool.InputSchema)
		if mErr != nil {
			t.Fatalf("marshal InputSchema for %s: %v", tool.Name, mErr)
		}
		if strings.Contains(strings.ToLower(string(schemaBytes)), "tenant_id") {
			t.Fatalf("tool %s InputSchema leaked tenant_id: %s", tool.Name, string(schemaBytes))
		}
	}
	for _, wantName := range []string{"list_tags", "tag_customer", "queue_by_tags"} {
		if !slices.Contains(names, wantName) {
			t.Fatalf("expected %q in registered tools %v", wantName, names)
		}
	}

	// 5) Untrusted voice turns MUST be physically rejected before reaching TagHub (hubCalls == 0).
	untrustedCtx := WithUntrustedTurn(ctx, TurnUntrustedVoice, "call_untrusted_tags")
	if _, err := gw.InvokeTool(untrustedCtx, LocalTenantID, "list_tags", json.RawMessage(`{"kind":"all"}`)); !errors.Is(err, ErrApprovalRequired) {
		t.Fatalf("untrusted InvokeTool(list_tags) err = %v, want ErrApprovalRequired", err)
	}
	if _, err := gw.InvokeTool(untrustedCtx, LocalTenantID, "tag_customer", json.RawMessage(`{"entry_id":"ent_1","add_tags":["VIP"]}`)); !errors.Is(err, ErrApprovalRequired) {
		t.Fatalf("untrusted InvokeTool(tag_customer) err = %v, want ErrApprovalRequired", err)
	}
	if _, err := gw.InvokeTool(untrustedCtx, LocalTenantID, "queue_by_tags", json.RawMessage(`{"include_tags":["高意向"],"directive":"越权批量外呼"}`)); !errors.Is(err, ErrApprovalRequired) {
		t.Fatalf("untrusted InvokeTool(queue_by_tags) err = %v, want ErrApprovalRequired", err)
	}

	untrustedSess := connectTestClient(ctx, t, srv.URL+MountPath, map[string]string{
		TurnHeader:       TurnUntrustedVoice,
		TurnCallIDHeader: "call_untrusted_http_tags",
	})
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"list_tags", map[string]any{"kind": "preset"}},
		{"tag_customer", map[string]any{"entry_id": "ent_1", "add_tags": []string{"VIP"}}},
		{"queue_by_tags", map[string]any{"include_tags": []string{"高意向"}, "directive": "越权外呼"}},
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
	if got := thub.totalCalls(); got != 0 {
		t.Fatalf("TagHub was invoked %d times during untrusted turns, want 0", got)
	}

	// 6) Trusted ds-bot turns succeed on all 3 tools under LocalTenantID (ignoring spoofed header).
	listRaw := mustCallOK(ctx, t, s23, "list_tags", map[string]any{
		"dept_id":      "dpt_sales",
		"kind":         "preset",
		"include_tags": []string{"高意向", " 高意向 "},
		"exclude_tags": []string{"要求免打扰"},
		"limit":        20,
	})
	var listMap map[string]any
	if err := json.Unmarshal([]byte(listRaw), &listMap); err != nil {
		t.Fatalf("unmarshal list_tags output: %v", err)
	}
	if _, ok := listMap["tags"]; !ok {
		t.Fatalf("list_tags output missing tags key: %s", listRaw)
	}
	if thub.lastTenantID != LocalTenantID {
		t.Fatalf("list_tags tenant = %q, want %q", thub.lastTenantID, LocalTenantID)
	}
	if len(thub.lastList.IncludeTags) != 1 || thub.lastList.IncludeTags[0] != "高意向" {
		t.Fatalf("list_tags include_tags not deduplicated: %+v", thub.lastList.IncludeTags)
	}

	// tag_customer: tag + lock action.
	tagRaw := mustCallOK(ctx, t, s23, "tag_customer", map[string]any{
		"entry_id":  "ent_001",
		"add_tags":  []string{"高意向"},
		"lock_tags": []string{"高意向"},
		"reason":    "主管确认重点客户",
	})
	var tagMap map[string]any
	if err := json.Unmarshal([]byte(tagRaw), &tagMap); err != nil {
		t.Fatalf("unmarshal tag_customer output: %v", err)
	}
	if thub.lastTenantID != LocalTenantID || thub.lastTag.Action != "tag" {
		t.Fatalf("tag_customer unexpected state: tid=%q req=%+v", thub.lastTenantID, thub.lastTag)
	}

	// tag_customer: promote & merge actions via InvokeTool.
	if _, err := gw.InvokeTool(ctx, LocalTenantID, "tag_customer", json.RawMessage(`{"action":"promote","tag_id":"tag_cand_1","dept_id":"dpt_sales","group_code":"intent","exclusive":true,"escalate_im":true}`)); err != nil {
		t.Fatalf("InvokeTool(tag_customer promote): %v", err)
	}
	if thub.lastTag.Action != "promote" || thub.lastTag.TagID != "tag_cand_1" || !thub.lastTag.EscalateIM {
		t.Fatalf("unexpected promote request: %+v", thub.lastTag)
	}
	if _, err := gw.InvokeTool(ctx, LocalTenantID, "tag_customer", json.RawMessage(`{"action":"merge","tag_id":"tag_cand_2","target_tag_id":"tag_001","reason":"同义归并"}`)); err != nil {
		t.Fatalf("InvokeTool(tag_customer merge): %v", err)
	}
	if thub.lastTag.Action != "merge" || thub.lastTag.TargetTagID != "tag_001" {
		t.Fatalf("unexpected merge request: %+v", thub.lastTag)
	}

	// queue_by_tags: trusted HTTP call with default priority.
	qRaw := mustCallOK(ctx, t, s23, "queue_by_tags", map[string]any{
		"include_tags": []string{"高意向"},
		"exclude_tags": []string{"要求免打扰"},
		"dept_id":      "dpt_sales",
		"directive":    "节前集中回访高意向客户",
		"limit":        50,
	})
	var qMap map[string]any
	if err := json.Unmarshal([]byte(qRaw), &qMap); err != nil {
		t.Fatalf("unmarshal queue_by_tags output: %v", err)
	}
	if thub.lastTenantID != LocalTenantID {
		t.Fatalf("queue_by_tags tenant = %q, want %q", thub.lastTenantID, LocalTenantID)
	}
	if thub.lastQueue.Priority != DefaultTagQueuePriority {
		t.Fatalf("queue_by_tags default priority = %d, want %d", thub.lastQueue.Priority, DefaultTagQueuePriority)
	}
	if thub.lastQueue.DeptID != "dpt_sales" || thub.lastQueue.Limit != 50 {
		t.Fatalf("unexpected queue_by_tags request: %+v", thub.lastQueue)
	}

	// 7) Detaching TagHub restores tool count back to 20.
	gw.SetTagHub(nil)
	sBack := connectTestClient(ctx, t, srv.URL+MountPath, nil)
	resBack, err := sBack.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools(20 after detach): %v", err)
	}
	if len(resBack.Tools) != 20 {
		t.Fatalf("tools after SetTagHub(nil) = %d, want 20", len(resBack.Tools))
	}
}
