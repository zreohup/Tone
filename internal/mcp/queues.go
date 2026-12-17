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
	// DefaultCallbackPriority is the express-lane priority for IM-directed callbacks.
	DefaultCallbackPriority = 90
)

var (
	// ErrQueueHubDisabled is returned when queue tools are invoked without a QueueHub attached.
	ErrQueueHubDisabled = errors.New("mcp: queue hub not configured")
)

// ListQueuesInput takes no tenant_id; organization scope is injected solely from HTTP context.
type ListQueuesInput struct{}

// QueueCallbackRequest carries IM supervisor callback parameters with zero tenant_id.
type QueueCallbackRequest struct {
	BriefID   string `json:"brief_id,omitempty" jsonschema:"optional follow-up brief identifier to update"`
	EntryID   string `json:"entry_id,omitempty" jsonschema:"optional customer entry identifier"`
	Phone     string `json:"phone,omitempty" jsonschema:"target phone number to call back"`
	DeptID    string `json:"dept_id,omitempty" jsonschema:"optional target department identifier"`
	Directive string `json:"directive" jsonschema:"supervisor instruction or callback reason"`
	Priority  int    `json:"priority,omitempty" jsonschema:"queue dispatch priority 1..100, defaults to 90"`
}

// QueueHub is the orthogonal tenant-isolated queue inspection and express callback port.
// Every method receives tenantID derived exclusively from the authenticated HTTP context.
type QueueHub interface {
	ListQueues(ctx context.Context, tenantID string) (any, error)
	QueueCallback(ctx context.Context, tenantID string, req QueueCallbackRequest) (any, error)
}

func (g *Gateway) getQueueHub() QueueHub {
	g.voiceHubMu.RLock()
	h := g.queueHub
	g.voiceHubMu.RUnlock()
	return h
}

func (g *Gateway) registerQueueTools(srv *mcp.Server, boundTenant string) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_queues",
		Description: "List live department inbound/outbound queue concurrency, queued counts, and pause status. Blocked on untrusted voice turns.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ ListQueuesInput) (*mcp.CallToolResult, any, error) {
		ctx, tid, err := g.prepareToolContext(ctx, boundTenant)
		if err != nil {
			return nil, nil, err
		}
		out, err := g.execListQueues(ctx, tid)
		if err != nil {
			return nil, nil, err
		}
		res, err := encodeQueueToolResult(out)
		return res, nil, err
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "queue_callback",
		Description: "Record a supervisor IM directive on a brief and enqueue a high-priority outbound callback. Blocked on untrusted voice turns.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in QueueCallbackRequest) (*mcp.CallToolResult, any, error) {
		ctx, tid, err := g.prepareToolContext(ctx, boundTenant)
		if err != nil {
			return nil, nil, err
		}
		out, err := g.execQueueCallback(ctx, tid, in)
		if err != nil {
			return nil, nil, err
		}
		res, err := encodeQueueToolResult(out)
		return res, nil, err
	})
}

func encodeQueueToolResult(v any) (*mcp.CallToolResult, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("mcp: encode queue tool result: %w", err)
	}
	return &mcp.CallToolResult{
		Content: []mcp.Content{
			&mcp.TextContent{Text: string(b)},
		},
	}, nil
}

func (g *Gateway) execListQueues(ctx context.Context, tid string) (any, error) {
	if _, untrusted := UntrustedTurnFromContext(ctx); untrusted {
		return nil, fmt.Errorf("%w: list_queues is forbidden during untrusted voice turns", ErrApprovalRequired)
	}
	hub := g.getQueueHub()
	if hub == nil {
		return nil, ErrQueueHubDisabled
	}
	return hub.ListQueues(ctx, tid)
}

func (g *Gateway) execQueueCallback(ctx context.Context, tid string, in QueueCallbackRequest) (any, error) {
	if _, untrusted := UntrustedTurnFromContext(ctx); untrusted {
		return nil, fmt.Errorf("%w: queue_callback is forbidden during untrusted voice turns", ErrApprovalRequired)
	}
	hub := g.getQueueHub()
	if hub == nil {
		return nil, ErrQueueHubDisabled
	}
	in.BriefID = strings.TrimSpace(in.BriefID)
	in.EntryID = strings.TrimSpace(in.EntryID)
	in.Phone = strings.TrimSpace(in.Phone)
	in.DeptID = strings.TrimSpace(in.DeptID)
	in.Directive = strings.TrimSpace(in.Directive)
	if in.Directive == "" {
		return nil, errors.New("mcp: directive is required")
	}
	if in.BriefID == "" && in.EntryID == "" && in.Phone == "" {
		return nil, errors.New("mcp: at least one of brief_id, entry_id, or phone is required")
	}
	if in.Priority <= 0 {
		in.Priority = DefaultCallbackPriority
	} else if in.Priority > 100 {
		in.Priority = 100
	}
	return hub.QueueCallback(ctx, tid, in)
}
