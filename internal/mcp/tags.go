package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	// DefaultTagQueuePriority is the default dispatch priority for tag-targeted outbound batches.
	DefaultTagQueuePriority = 50
)

var (
	// ErrTagHubDisabled is returned when tag tools are invoked without a TagHub attached.
	ErrTagHubDisabled = errors.New("mcp: tag hub not configured")
)

// ListTagsInput queries tag definitions, tag-matched customers, or a customer's tag timeline.
// Organization scope is injected solely from the authenticated HTTP context (zero tenant_id).
type ListTagsInput struct {
	DeptID      string   `json:"dept_id,omitempty" jsonschema:"optional department identifier; empty queries global or all"`
	Kind        string   `json:"kind,omitempty" jsonschema:"optional tag kind filter: preset, candidate, or all"`
	IncludeTags []string `json:"include_tags,omitempty" jsonschema:"optional tags that matching customers must have"`
	ExcludeTags []string `json:"exclude_tags,omitempty" jsonschema:"optional tags that matching customers must not have"`
	EntryID     string   `json:"entry_id,omitempty" jsonschema:"optional customer entry identifier to inspect tag timeline"`
	Phone       string   `json:"phone,omitempty" jsonschema:"optional customer phone number to inspect tag timeline"`
	Limit       int      `json:"limit,omitempty" jsonschema:"maximum items to return"`
}

// TagCustomerInput mutates customer tags/locks or promotes/merges candidate tag definitions.
// Organization scope is injected solely from the authenticated HTTP context (zero tenant_id).
type TagCustomerInput struct {
	Action      string   `json:"action,omitempty" jsonschema:"operation: tag (default), promote, or merge"`
	EntryID     string   `json:"entry_id,omitempty" jsonschema:"customer entry identifier"`
	Phone       string   `json:"phone,omitempty" jsonschema:"customer phone number"`
	AddTags     []string `json:"add_tags,omitempty" jsonschema:"tags to add to the customer"`
	RemoveTags  []string `json:"remove_tags,omitempty" jsonschema:"tags to remove from the customer"`
	LockTags    []string `json:"lock_tags,omitempty" jsonschema:"tags to lock against automatic overwrite"`
	UnlockTags  []string `json:"unlock_tags,omitempty" jsonschema:"tags to unlock"`
	TagID       string   `json:"tag_id,omitempty" jsonschema:"source tag definition ID for promote or merge"`
	TargetTagID string   `json:"target_tag_id,omitempty" jsonschema:"target preset tag definition ID for merge"`
	DeptID      string   `json:"dept_id,omitempty" jsonschema:"department scope for promote; empty for global"`
	GroupCode   string   `json:"group_code,omitempty" jsonschema:"optional exclusive group code for promote"`
	Exclusive   bool     `json:"exclusive,omitempty" jsonschema:"whether tags in group_code are mutually exclusive"`
	AutoOptOut  bool     `json:"auto_opt_out,omitempty" jsonschema:"automatically mark customer opt_out when tag matches"`
	EscalateIM  bool     `json:"escalate_im,omitempty" jsonschema:"automatically escalate to IM when tag matches"`
	Reason      string   `json:"reason,omitempty" jsonschema:"audit reason for tagging, locking, promoting, or merging"`
}

// QueueByTagsInput enqueues opted-in customers matching tag filters into a department outbound pool.
// Organization scope is injected solely from the authenticated HTTP context (zero tenant_id).
type QueueByTagsInput struct {
	IncludeTags []string `json:"include_tags" jsonschema:"tags that target customers must have"`
	ExcludeTags []string `json:"exclude_tags,omitempty" jsonschema:"tags that target customers must not have"`
	DeptID      string   `json:"dept_id,omitempty" jsonschema:"optional target department identifier"`
	Directive   string   `json:"directive" jsonschema:"outbound callback objective or supervisor directive"`
	Priority    int      `json:"priority,omitempty" jsonschema:"queue dispatch priority 1..100, defaults to 50"`
	Limit       int      `json:"limit,omitempty" jsonschema:"optional maximum number of customers to enqueue"`
}

// TagHub is the orthogonal tenant-isolated customer tagging and tag-targeted dialing port.
// Every method receives tenantID derived exclusively from the authenticated HTTP context.
type TagHub interface {
	ListTags(ctx context.Context, tenantID string, in ListTagsInput) (any, error)
	TagCustomer(ctx context.Context, tenantID string, in TagCustomerInput) (any, error)
	QueueByTags(ctx context.Context, tenantID string, in QueueByTagsInput) (any, error)
}

func (g *Gateway) getTagHub() TagHub {
	g.voiceHubMu.RLock()
	h := g.tagHub
	g.voiceHubMu.RUnlock()
	return h
}

func (g *Gateway) registerTagTools(srv *mcp.Server, boundTenant string) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_tags",
		Description: "List global/department tag definitions, search customers by include/exclude tags, or inspect a customer's tag change timeline. Blocked on untrusted voice turns.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in ListTagsInput) (*mcp.CallToolResult, any, error) {
		ctx, tid, err := g.prepareToolContext(ctx, boundTenant)
		if err != nil {
			return nil, nil, err
		}
		out, err := g.execListTags(ctx, tid, in)
		if err != nil {
			return nil, nil, err
		}
		res, err := encodeTagToolResult(out)
		return res, nil, err
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "tag_customer",
		Description: "Add, remove, lock, or unlock tags on a customer, or promote/merge candidate tag definitions. Blocked on untrusted voice turns.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in TagCustomerInput) (*mcp.CallToolResult, any, error) {
		ctx, tid, err := g.prepareToolContext(ctx, boundTenant)
		if err != nil {
			return nil, nil, err
		}
		out, err := g.execTagCustomer(ctx, tid, in)
		if err != nil {
			return nil, nil, err
		}
		res, err := encodeTagToolResult(out)
		return res, nil, err
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "queue_by_tags",
		Description: "Select opted-in customers matching include/exclude tags and enqueue a department outbound dial batch. Blocked on untrusted voice turns.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in QueueByTagsInput) (*mcp.CallToolResult, any, error) {
		ctx, tid, err := g.prepareToolContext(ctx, boundTenant)
		if err != nil {
			return nil, nil, err
		}
		out, err := g.execQueueByTags(ctx, tid, in)
		if err != nil {
			return nil, nil, err
		}
		res, err := encodeTagToolResult(out)
		return res, nil, err
	})
}

func encodeTagToolResult(v any) (*mcp.CallToolResult, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("mcp: encode tag tool result: %w", err)
	}
	return &mcp.CallToolResult{
		Content: []mcp.Content{
			&mcp.TextContent{Text: string(b)},
		},
	}, nil
}

func cleanTagSlice(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for _, raw := range in {
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

func (g *Gateway) execListTags(ctx context.Context, tid string, in ListTagsInput) (any, error) {
	if _, untrusted := UntrustedTurnFromContext(ctx); untrusted {
		return nil, fmt.Errorf("%w: list_tags is forbidden during untrusted voice turns", ErrApprovalRequired)
	}
	hub := g.getTagHub()
	if hub == nil {
		return nil, ErrTagHubDisabled
	}
	in.DeptID = strings.TrimSpace(in.DeptID)
	in.Kind = strings.ToLower(strings.TrimSpace(in.Kind))
	if in.Kind != "" && in.Kind != "preset" && in.Kind != "candidate" && in.Kind != "all" {
		return nil, errors.New("mcp: kind must be preset, candidate, or all")
	}
	in.IncludeTags = cleanTagSlice(in.IncludeTags)
	in.ExcludeTags = cleanTagSlice(in.ExcludeTags)
	in.EntryID = strings.TrimSpace(in.EntryID)
	in.Phone = strings.TrimSpace(in.Phone)
	if in.Limit < 0 {
		in.Limit = 0
	}
	return hub.ListTags(ctx, tid, in)
}

func (g *Gateway) execTagCustomer(ctx context.Context, tid string, in TagCustomerInput) (any, error) {
	if _, untrusted := UntrustedTurnFromContext(ctx); untrusted {
		return nil, fmt.Errorf("%w: tag_customer is forbidden during untrusted voice turns", ErrApprovalRequired)
	}
	hub := g.getTagHub()
	if hub == nil {
		return nil, ErrTagHubDisabled
	}
	action := strings.ToLower(strings.TrimSpace(in.Action))
	if action == "" {
		action = "tag"
	}
	in.Action = action
	in.EntryID = strings.TrimSpace(in.EntryID)
	in.Phone = strings.TrimSpace(in.Phone)
	in.AddTags = cleanTagSlice(in.AddTags)
	in.RemoveTags = cleanTagSlice(in.RemoveTags)
	in.LockTags = cleanTagSlice(in.LockTags)
	in.UnlockTags = cleanTagSlice(in.UnlockTags)
	in.TagID = strings.TrimSpace(in.TagID)
	in.TargetTagID = strings.TrimSpace(in.TargetTagID)
	in.DeptID = strings.TrimSpace(in.DeptID)
	in.GroupCode = strings.TrimSpace(in.GroupCode)
	in.Reason = strings.TrimSpace(in.Reason)

	switch action {
	case "tag":
		if in.EntryID == "" && in.Phone == "" {
			return nil, errors.New("mcp: entry_id or phone is required for tag action")
		}
		if len(in.AddTags) == 0 && len(in.RemoveTags) == 0 && len(in.LockTags) == 0 && len(in.UnlockTags) == 0 {
			return nil, errors.New("mcp: at least one of add_tags, remove_tags, lock_tags, or unlock_tags is required")
		}
	case "promote":
		if in.TagID == "" {
			return nil, errors.New("mcp: tag_id is required for promote action")
		}
	case "merge":
		if in.TagID == "" || in.TargetTagID == "" {
			return nil, errors.New("mcp: tag_id and target_tag_id are required for merge action")
		}
	default:
		return nil, errors.New("mcp: action must be tag, promote, or merge")
	}
	return hub.TagCustomer(ctx, tid, in)
}

func (g *Gateway) execQueueByTags(ctx context.Context, tid string, in QueueByTagsInput) (any, error) {
	if _, untrusted := UntrustedTurnFromContext(ctx); untrusted {
		return nil, fmt.Errorf("%w: queue_by_tags is forbidden during untrusted voice turns", ErrApprovalRequired)
	}
	hub := g.getTagHub()
	if hub == nil {
		return nil, ErrTagHubDisabled
	}
	in.IncludeTags = cleanTagSlice(in.IncludeTags)
	in.ExcludeTags = cleanTagSlice(in.ExcludeTags)
	in.DeptID = strings.TrimSpace(in.DeptID)
	in.Directive = strings.TrimSpace(in.Directive)
	if len(in.IncludeTags) == 0 {
		return nil, errors.New("mcp: include_tags must contain at least one tag")
	}
	if in.Directive == "" {
		return nil, errors.New("mcp: directive is required")
	}
	if in.Priority <= 0 {
		in.Priority = DefaultTagQueuePriority
	} else if in.Priority > 100 {
		in.Priority = 100
	}
	if in.Limit < 0 {
		in.Limit = 0
	}
	return hub.QueueByTags(ctx, tid, in)
}
