package mcp

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	TransferModeSeat      = "seat"
	TransferModeDutyPhone = "duty_phone"
)

var (
	// ErrCallHubDisabled is returned when call loop tools are invoked without a CallHub attached.
	ErrCallHubDisabled = errors.New("mcp: call hub not configured")
	// ErrInvalidTransferMode is returned when transfer_call mode is neither seat nor duty_phone.
	ErrInvalidTransferMode = errors.New("mcp: transfer_call mode must be seat or duty_phone")
)

// ListBriefsInput filters tenant follow-up briefs.
type ListBriefsInput struct {
	Status  string `json:"status,omitempty" jsonschema:"optional status filter: open, in_progress, scheduled, or resolved"`
	Level   string `json:"level,omitempty" jsonschema:"optional severity filter: info, warning, or critical"`
	EntryID string `json:"entry_id,omitempty" jsonschema:"optional customer entry identifier"`
	DueOnly bool   `json:"due_only,omitempty" jsonschema:"when true, return only scheduled briefs whose remind_at is due"`
	Query   string `json:"query,omitempty" jsonschema:"optional keyword matching title, summary, customer name, or phone"`
	Limit   int    `json:"limit,omitempty" jsonschema:"maximum number of briefs to return"`
}

// BriefItem summarizes a persisted follow-up brief with linked customer metadata.
type BriefItem struct {
	ID           string   `json:"id"`
	CallID       string   `json:"call_id,omitempty"`
	EntryID      string   `json:"entry_id,omitempty"`
	RecordID     string   `json:"record_id,omitempty"`
	CustomerName string   `json:"customer_name,omitempty"`
	Phone        string   `json:"phone,omitempty"`
	Resolution   string   `json:"resolution,omitempty"`
	Title        string   `json:"title"`
	Summary      string   `json:"summary"`
	Level        string   `json:"level"`
	Status       string   `json:"status"`
	OutcomeTag   string   `json:"outcome_tag,omitempty"`
	LatestNote   string   `json:"latest_note,omitempty"`
	Tags         []string `json:"tags,omitempty"`
	RemindAt     string   `json:"remind_at,omitempty"`
	AutoCallback bool     `json:"auto_callback,omitempty"`
	UpdatedAt    string   `json:"updated_at,omitempty"`
}

// ListBriefsOutput returns matching briefs for the authenticated organization.
type ListBriefsOutput struct {
	Items []BriefItem `json:"items"`
	Total int         `json:"total"`
}

// UpdateBriefInput appends a follow-up update to a brief without overwriting prior notes.
type UpdateBriefInput struct {
	BriefID      string `json:"brief_id" jsonschema:"target brief identifier"`
	Status       string `json:"status,omitempty" jsonschema:"optional status: open, in_progress, scheduled, or resolved"`
	OutcomeTag   string `json:"outcome_tag,omitempty" jsonschema:"optional outcome tag"`
	Intent       string `json:"intent,omitempty" jsonschema:"optional customer intent label"`
	Note         string `json:"note,omitempty" jsonschema:"follow-up note appended to immutable timeline"`
	RemindAt     string `json:"remind_at,omitempty" jsonschema:"optional RFC3339 callback reminder timestamp"`
	AutoCallback *bool  `json:"auto_callback,omitempty" jsonschema:"enable or disable automatic callback when remind_at is due"`
	Resolve      bool   `json:"resolve,omitempty" jsonschema:"mark the brief as resolved when true"`
}

// UpdateBriefOutput reports the updated brief state.
type UpdateBriefOutput struct {
	BriefID      string `json:"brief_id"`
	Status       string `json:"status"`
	OutcomeTag   string `json:"outcome_tag,omitempty"`
	LatestNote   string `json:"latest_note,omitempty"`
	RemindAt     string `json:"remind_at,omitempty"`
	AutoCallback bool   `json:"auto_callback"`
	Resolved     bool   `json:"resolved"`
}

// GetCallInput requests either a single call detail (when call_id is set) or recent call summaries.
type GetCallInput struct {
	CallID string `json:"call_id,omitempty" jsonschema:"optional call UUID; when omitted, returns recent call summaries"`
	Limit  int    `json:"limit,omitempty" jsonschema:"maximum recent calls returned when call_id is omitted"`
}

// CallUtterance represents one dual-track transcript utterance on a call.
type CallUtterance struct {
	Seq         int    `json:"seq"`
	Channel     int    `json:"channel"`
	Speaker     string `json:"speaker,omitempty"`
	StartMS     int    `json:"start_ms"`
	EndMS       int    `json:"end_ms"`
	Text        string `json:"text"`
	Interrupted bool   `json:"interrupted,omitempty"`
}

// CallSummary describes a recent call record.
type CallSummary struct {
	CallID       string `json:"call_id"`
	EntryID      string `json:"entry_id,omitempty"`
	BatchID      string `json:"batch_id,omitempty"`
	Direction    string `json:"direction"`
	Caller       string `json:"caller,omitempty"`
	Callee       string `json:"callee,omitempty"`
	CustomerName string `json:"customer_name,omitempty"`
	Phone        string `json:"phone,omitempty"`
	Status       string `json:"status"`
	Resolution   string `json:"resolution,omitempty"`
	DurationSec  int    `json:"duration_sec"`
	Summary      string `json:"summary,omitempty"`
	StartedAt    string `json:"started_at,omitempty"`
	EndedAt      string `json:"ended_at,omitempty"`
}

// CallDetail returns complete call metadata, extracted fields, and dual-track utterances.
type CallDetail struct {
	CallID       string          `json:"call_id"`
	EntryID      string          `json:"entry_id,omitempty"`
	BatchID      string          `json:"batch_id,omitempty"`
	BriefID      string          `json:"brief_id,omitempty"`
	RecordID     string          `json:"record_id,omitempty"`
	Direction    string          `json:"direction"`
	Caller       string          `json:"caller,omitempty"`
	Callee       string          `json:"callee,omitempty"`
	CustomerName string          `json:"customer_name,omitempty"`
	Phone        string          `json:"phone,omitempty"`
	Status       string          `json:"status"`
	Resolution   string          `json:"resolution,omitempty"`
	DurationSec  int             `json:"duration_sec"`
	Summary      string          `json:"summary,omitempty"`
	SealHash     string          `json:"seal_hash,omitempty"`
	StartedAt    string          `json:"started_at,omitempty"`
	EndedAt      string          `json:"ended_at,omitempty"`
	Fields       map[string]any  `json:"fields,omitempty"`
	Utterances   []CallUtterance `json:"utterances,omitempty"`
}

// GetCallOutput returns either a single call detail or a list of recent calls.
type GetCallOutput struct {
	Call  *CallDetail   `json:"call,omitempty"`
	Calls []CallSummary `json:"calls,omitempty"`
}

// SteerCallInput injects a real-time directive into an active call session.
type SteerCallInput struct {
	CallID    string `json:"call_id" jsonschema:"active call UUID"`
	Directive string `json:"directive" jsonschema:"real-time guidance directive or spoken cue"`
	SpeakNow  bool   `json:"speak_now,omitempty" jsonschema:"when true, speak the cue in the next silence window"`
}

// SteerCallOutput reports whether the steering directive was applied to the live call.
type SteerCallOutput struct {
	CallID   string `json:"call_id"`
	Applied  bool   `json:"applied"`
	SpeakNow bool   `json:"speak_now"`
	Status   string `json:"status"`
}

// TransferCallInput transfers an active call to an online human seat or a registered duty phone.
type TransferCallInput struct {
	CallID string `json:"call_id" jsonschema:"active call UUID"`
	Mode   string `json:"mode" jsonschema:"transfer mode: seat or duty_phone"`
	Target string `json:"target,omitempty" jsonschema:"optional seat agent ID or registered duty phone"`
	Reason string `json:"reason,omitempty" jsonschema:"concise handoff summary shown to the human operator"`
}

// TransferCallOutput reports the human handoff dispatch state.
type TransferCallOutput struct {
	CallID      string `json:"call_id"`
	Mode        string `json:"mode"`
	Target      string `json:"target,omitempty"`
	Status      string `json:"status"`
	Transferred bool   `json:"transferred"`
}

// CallHub is the optional tenant-isolated call operations port attached to Gateway.
// Every method receives tenantID derived exclusively from the authenticated HTTP context.
type CallHub interface {
	ListBriefs(ctx context.Context, tenantID string, in ListBriefsInput) (ListBriefsOutput, error)
	UpdateBrief(ctx context.Context, tenantID string, in UpdateBriefInput) (UpdateBriefOutput, error)
	GetCall(ctx context.Context, tenantID string, in GetCallInput) (GetCallOutput, error)
	SteerCall(ctx context.Context, tenantID string, in SteerCallInput) (SteerCallOutput, error)
	TransferCall(ctx context.Context, tenantID string, in TransferCallInput) (TransferCallOutput, error)
}

func (g *Gateway) getCallHub() CallHub {
	g.voiceHubMu.RLock()
	h := g.callHub
	g.voiceHubMu.RUnlock()
	return h
}

func (g *Gateway) registerCallTools(srv *mcp.Server, boundTenant string) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_briefs",
		Description: "List organization follow-up briefs with customer info, callback schedule, and status. Blocked on untrusted voice turns.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in ListBriefsInput) (*mcp.CallToolResult, ListBriefsOutput, error) {
		ctx, tid, err := g.prepareToolContext(ctx, boundTenant)
		if err != nil {
			return nil, ListBriefsOutput{}, err
		}
		out, err := g.execListBriefs(ctx, tid, in)
		return nil, out, err
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "update_brief",
		Description: "Append a follow-up update, reschedule callback, or resolve a brief. Blocked on untrusted voice turns.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in UpdateBriefInput) (*mcp.CallToolResult, UpdateBriefOutput, error) {
		ctx, tid, err := g.prepareToolContext(ctx, boundTenant)
		if err != nil {
			return nil, UpdateBriefOutput{}, err
		}
		out, err := g.execUpdateBrief(ctx, tid, in)
		return nil, out, err
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "get_call",
		Description: "Retrieve a single call's full details, transcript, and extracted fields, or list recent calls. Blocked on untrusted voice turns.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in GetCallInput) (*mcp.CallToolResult, GetCallOutput, error) {
		ctx, tid, err := g.prepareToolContext(ctx, boundTenant)
		if err != nil {
			return nil, GetCallOutput{}, err
		}
		out, err := g.execGetCall(ctx, tid, in)
		return nil, out, err
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "steer_call",
		Description: "Inject a real-time strategy directive or immediate spoken cue into an active call. Blocked on untrusted voice turns.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in SteerCallInput) (*mcp.CallToolResult, SteerCallOutput, error) {
		ctx, tid, err := g.prepareToolContext(ctx, boundTenant)
		if err != nil {
			return nil, SteerCallOutput{}, err
		}
		out, err := g.execSteerCall(ctx, tid, in)
		return nil, out, err
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "transfer_call",
		Description: "Hand off an active call to an online human seat (mode=seat) or a registered duty phone (mode=duty_phone). Duty phone overflow is blocked on untrusted voice turns.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in TransferCallInput) (*mcp.CallToolResult, TransferCallOutput, error) {
		ctx, tid, err := g.prepareToolContext(ctx, boundTenant)
		if err != nil {
			return nil, TransferCallOutput{}, err
		}
		out, err := g.execTransferCall(ctx, tid, in)
		return nil, out, err
	})
}

func (g *Gateway) execListBriefs(ctx context.Context, tid string, in ListBriefsInput) (ListBriefsOutput, error) {
	if _, untrusted := UntrustedTurnFromContext(ctx); untrusted {
		return ListBriefsOutput{}, fmt.Errorf("%w: list_briefs is forbidden during untrusted voice turns", ErrApprovalRequired)
	}
	hub := g.getCallHub()
	if hub == nil {
		return ListBriefsOutput{}, ErrCallHubDisabled
	}
	out, err := hub.ListBriefs(ctx, tid, in)
	if out.Items == nil {
		out.Items = []BriefItem{}
	}
	return out, err
}

func (g *Gateway) execUpdateBrief(ctx context.Context, tid string, in UpdateBriefInput) (UpdateBriefOutput, error) {
	if _, untrusted := UntrustedTurnFromContext(ctx); untrusted {
		return UpdateBriefOutput{}, fmt.Errorf("%w: update_brief is forbidden during untrusted voice turns", ErrApprovalRequired)
	}
	hub := g.getCallHub()
	if hub == nil {
		return UpdateBriefOutput{}, ErrCallHubDisabled
	}
	in.BriefID = strings.TrimSpace(in.BriefID)
	if in.BriefID == "" {
		return UpdateBriefOutput{}, errors.New("mcp: brief_id is required")
	}
	return hub.UpdateBrief(ctx, tid, in)
}

func (g *Gateway) execGetCall(ctx context.Context, tid string, in GetCallInput) (GetCallOutput, error) {
	if _, untrusted := UntrustedTurnFromContext(ctx); untrusted {
		return GetCallOutput{}, fmt.Errorf("%w: get_call is forbidden during untrusted voice turns", ErrApprovalRequired)
	}
	hub := g.getCallHub()
	if hub == nil {
		return GetCallOutput{}, ErrCallHubDisabled
	}
	in.CallID = strings.TrimSpace(in.CallID)
	out, err := hub.GetCall(ctx, tid, in)
	if in.CallID == "" && out.Calls == nil {
		out.Calls = []CallSummary{}
	}
	if out.Call != nil && out.Call.Utterances == nil {
		out.Call.Utterances = []CallUtterance{}
	}
	return out, err
}

func (g *Gateway) execSteerCall(ctx context.Context, tid string, in SteerCallInput) (SteerCallOutput, error) {
	if _, untrusted := UntrustedTurnFromContext(ctx); untrusted {
		return SteerCallOutput{}, fmt.Errorf("%w: steer_call is forbidden during untrusted voice turns", ErrApprovalRequired)
	}
	hub := g.getCallHub()
	if hub == nil {
		return SteerCallOutput{}, ErrCallHubDisabled
	}
	in.CallID = strings.TrimSpace(in.CallID)
	in.Directive = strings.TrimSpace(in.Directive)
	if in.CallID == "" || in.Directive == "" {
		return SteerCallOutput{}, errors.New("mcp: call_id and directive are required")
	}
	return hub.SteerCall(ctx, tid, in)
}

func (g *Gateway) execTransferCall(ctx context.Context, tid string, in TransferCallInput) (TransferCallOutput, error) {
	mode := strings.ToLower(strings.TrimSpace(in.Mode))
	if mode != TransferModeSeat && mode != TransferModeDutyPhone {
		return TransferCallOutput{}, ErrInvalidTransferMode
	}
	if _, untrusted := UntrustedTurnFromContext(ctx); untrusted && mode == TransferModeDutyPhone {
		return TransferCallOutput{}, fmt.Errorf("%w: transfer_call(mode=duty_phone) is forbidden during untrusted voice turns", ErrApprovalRequired)
	}
	hub := g.getCallHub()
	if hub == nil {
		return TransferCallOutput{}, ErrCallHubDisabled
	}
	in.CallID = strings.TrimSpace(in.CallID)
	if in.CallID == "" {
		return TransferCallOutput{}, errors.New("mcp: call_id is required")
	}
	in.Mode = mode
	in.Target = strings.TrimSpace(in.Target)
	in.Reason = strings.TrimSpace(in.Reason)
	return hub.TransferCall(ctx, tid, in)
}
