package mcp

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	DefaultListenAddr = ":8090"
	MountPath         = "/mcp"

	EditionOnPrem = "onprem"
	EditionCloud  = "cloud"
	LocalTenantID = "local"

	ScheduleOpen   = "OPEN"
	ScheduleClosed = "CLOSED"

	RightEvidenceChannel = 1
)

var (
	ErrMissingTenant        = errors.New("mcp: missing authenticated tenant context")
	ErrInvalidEdition       = errors.New("mcp: edition must be onprem or cloud")
	ErrBackendRequired      = errors.New("mcp: backend implementation required")
	ErrRightChannelRequired = errors.New("mcp: save_record requires right audio channel=1 customer evidence")
	ErrInvalidEvidenceSpan  = errors.New("mcp: save_record requires 0 <= start_ms < end_ms")
	ErrScheduleRankLocked   = errors.New("mcp: put_schedule rejected by higher existing source_rank")
	ErrInvalidScheduleState = errors.New("mcp: schedule status must be OPEN or CLOSED")
)

var tenantSlugPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:-]{0,63}$`)

type tenantCtxKey struct{}

// WithTenant attaches a verified tenant ID to ctx.
func WithTenant(ctx context.Context, tenantID string) context.Context {
	return context.WithValue(ctx, tenantCtxKey{}, tenantID)
}

// TenantFromContext extracts the verified tenant ID from ctx.
func TenantFromContext(ctx context.Context) (string, bool) {
	v, ok := ctx.Value(tenantCtxKey{}).(string)
	if !ok || strings.TrimSpace(v) == "" {
		return "", false
	}
	return v, true
}

// All10Tools returns the exact ordered list of 10 registered MCP tool names.
func All10Tools() []string {
	return []string{
		"bind_route",
		"put_schema",
		"put_guard",
		"find_entry",
		"get_schedule",
		"put_schedule",
		"save_record",
		"send_sms",
		"push_alert",
		"queue_calls",
	}
}

// --- Narrow Backend contract docking internal/store (zero tenant_id leakage in tool args) ---

type BindRouteInput struct {
	Pattern    string   `json:"pattern" jsonschema:"DID or SIP route pattern"`
	Direction  string   `json:"direction,omitempty" jsonschema:"inbound or outbound"`
	PresetCode string   `json:"preset_code" jsonschema:"voice preset code"`
	GuardCode  string   `json:"guard_code,omitempty" jsonschema:"compliance guard code"`
	SchemaCode string   `json:"schema_code,omitempty" jsonschema:"extraction schema code"`
	GroupID    string   `json:"group_id,omitempty" jsonschema:"collaboration group identifier"`
	KBIDs      []string `json:"kb_ids,omitempty" jsonschema:"knowledge base identifiers"`
}

type BindRouteOutput struct {
	RouteID string `json:"route_id"`
	Bound   bool   `json:"bound"`
}

type PutSchemaInput struct {
	Code       string         `json:"code" jsonschema:"unique schema code"`
	Title      string         `json:"title" jsonschema:"human readable schema title"`
	Definition map[string]any `json:"definition" jsonschema:"JSON schema object"`
}

type PutSchemaOutput struct {
	SchemaID string `json:"schema_id"`
	Version  int    `json:"version"`
}

type PutGuardInput struct {
	Code           string   `json:"code" jsonschema:"unique guard code"`
	Action         string   `json:"action" jsonschema:"flush_transfer or hangup or warn"`
	Keywords       []string `json:"keywords" jsonschema:"red-line trigger phrases"`
	TransferTarget string   `json:"transfer_target,omitempty" jsonschema:"B2BUA bridge destination"`
	ReplyText      string   `json:"reply_text,omitempty" jsonschema:"deterministic spoken prompt"`
}

type PutGuardOutput struct {
	GuardID      string `json:"guard_id"`
	KeywordCount int    `json:"keyword_count"`
}

type FindEntryInput struct {
	Query            string   `json:"query" jsonschema:"retrieval query text"`
	KnowledgeBaseIDs []string `json:"knowledge_base_ids,omitempty" jsonschema:"scoped knowledge base IDs"`
	Limit            int      `json:"limit,omitempty" jsonschema:"maximum entries returned"`
}

type EntryItem struct {
	ID      string  `json:"id"`
	Title   string  `json:"title,omitempty"`
	Content string  `json:"content"`
	Score   float64 `json:"score"`
}

type FindEntryOutput struct {
	Items []EntryItem `json:"items"`
}

type GetScheduleInput struct {
	ResourceID string `json:"resource_id" jsonschema:"target resource identifier"`
	SlotDate   string `json:"slot_date" jsonschema:"ISO date YYYY-MM-DD"`
	SlotCode   string `json:"slot_code,omitempty" jsonschema:"optional slot code such as AM or PM"`
}

type ScheduleSlot struct {
	ResourceID string `json:"resource_id"`
	SlotDate   string `json:"slot_date"`
	SlotCode   string `json:"slot_code"`
	Status     string `json:"status"`
	Capacity   int    `json:"capacity"`
	SourceRank int    `json:"source_rank"`
	Reason     string `json:"reason,omitempty"`
}

type GetScheduleOutput struct {
	Slots []ScheduleSlot `json:"slots"`
}

type PutScheduleInput struct {
	ResourceID string `json:"resource_id" jsonschema:"target resource identifier"`
	SlotDate   string `json:"slot_date" jsonschema:"ISO date YYYY-MM-DD"`
	SlotCode   string `json:"slot_code" jsonschema:"slot code such as AM or PM"`
	Status     string `json:"status" jsonschema:"OPEN or CLOSED"`
	Capacity   int    `json:"capacity,omitempty" jsonschema:"available slot capacity"`
	SourceRank int    `json:"source_rank" jsonschema:"authority precedence rank 1..5"`
	Reason     string `json:"reason,omitempty" jsonschema:"change reason"`
	GroupID    string `json:"group_id,omitempty" jsonschema:"notification group ID on OPEN to CLOSED"`
}

type PutScheduleOutput struct {
	ResourceID     string `json:"resource_id"`
	SlotDate       string `json:"slot_date"`
	SlotCode       string `json:"slot_code"`
	PreviousStatus string `json:"previous_status,omitempty"`
	Status         string `json:"status"`
	SourceRank     int    `json:"source_rank"`
	OutboxEnqueued bool   `json:"outbox_enqueued"`
	OutboxID       string `json:"outbox_id,omitempty"`
}

type SaveRecordInput struct {
	CallID      string         `json:"call_id" jsonschema:"active call UUID"`
	SchemaCode  string         `json:"schema_code" jsonschema:"extraction schema code"`
	Payload     map[string]any `json:"payload" jsonschema:"structured extracted fields"`
	Channel     int            `json:"channel" jsonschema:"audio track index; must be 1 for customer right channel"`
	StartMS     int64          `json:"start_ms" jsonschema:"evidence start offset in milliseconds"`
	EndMS       int64          `json:"end_ms" jsonschema:"evidence end offset in milliseconds"`
	Quote       string         `json:"quote,omitempty" jsonschema:"verbatim customer transcript span"`
	UtteranceSeq int            `json:"utterance_seq,omitempty" jsonschema:"zero-based utterance sequence index on right channel"`
	UtteranceID  string         `json:"utterance_id,omitempty" jsonschema:"utterance UUID"`
}

type SaveRecordOutput struct {
	RecordID string `json:"record_id"`
	Channel  int    `json:"channel"`
}

type SendSMSInput struct {
	Recipient      string            `json:"recipient" jsonschema:"destination phone number"`
	TemplateCode   string            `json:"template_code" jsonschema:"approved SMS template identifier"`
	Params         map[string]string `json:"params,omitempty" jsonschema:"template variables"`
	IdempotencyKey string            `json:"idempotency_key,omitempty" jsonschema:"deduplication key"`
}

type SendSMSOutput struct {
	OutboxID string `json:"outbox_id"`
	Status   string `json:"status"`
}

type PushAlertInput struct {
	GroupID        string         `json:"group_id" jsonschema:"destination ds-bot group identifier"`
	Severity       string         `json:"severity" jsonschema:"info or warning or critical"`
	Summary        string         `json:"summary" jsonschema:"concise alert headline"`
	CallID         string         `json:"call_id,omitempty" jsonschema:"related call UUID"`
	Detail         map[string]any `json:"detail,omitempty" jsonschema:"structured alert metadata"`
	IdempotencyKey string         `json:"idempotency_key,omitempty" jsonschema:"deduplication key"`
}

type PushAlertOutput struct {
	OutboxID string `json:"outbox_id"`
	Status   string `json:"status"`
}

type CallTarget struct {
	Phone     string         `json:"phone" jsonschema:"destination E.164 or national number"`
	Variables map[string]any `json:"variables,omitempty" jsonschema:"per-callee script variables"`
}

type QueueCallsInput struct {
	RoutePattern   string       `json:"route_pattern" jsonschema:"outbound route pattern"`
	Targets        []CallTarget `json:"targets" jsonschema:"batch of outbound call targets"`
	IdempotencyKey string       `json:"idempotency_key,omitempty" jsonschema:"batch deduplication key"`
}

type QueueCallsOutput struct {
	BatchOutboxID string `json:"batch_outbox_id"`
	QueuedCount   int    `json:"queued_count"`
}

// Backend is the narrow storage & domain execution port behind the 10 stateless MCP tools.
// Every method receives tenantID resolved exclusively from the HTTP authentication layer.
type Backend interface {
	BindRoute(ctx context.Context, tenantID string, in BindRouteInput) (BindRouteOutput, error)
	PutSchema(ctx context.Context, tenantID string, in PutSchemaInput) (PutSchemaOutput, error)
	PutGuard(ctx context.Context, tenantID string, in PutGuardInput) (PutGuardOutput, error)
	FindEntry(ctx context.Context, tenantID string, in FindEntryInput) (FindEntryOutput, error)
	GetSchedule(ctx context.Context, tenantID string, in GetScheduleInput) (GetScheduleOutput, error)
	PutSchedule(ctx context.Context, tenantID string, in PutScheduleInput) (PutScheduleOutput, error)
	SaveRecord(ctx context.Context, tenantID string, in SaveRecordInput) (SaveRecordOutput, error)
	SendSMS(ctx context.Context, tenantID string, in SendSMSInput) (SendSMSOutput, error)
	PushAlert(ctx context.Context, tenantID string, in PushAlertInput) (PushAlertOutput, error)
	QueueCalls(ctx context.Context, tenantID string, in QueueCallsInput) (QueueCallsOutput, error)
}

// Config configures the stateless MCP Streamable HTTP gateway.
type Config struct {
	Edition        string
	Backend        Backend
	TenantHeader   string
	BearerToken    string
	TenantResolver func(r *http.Request) (string, error)
	InjectContext  func(ctx context.Context, tenantID string) context.Context
	ExtractContext func(ctx context.Context) (string, bool)
}

// Gateway mounts the official stateless MCP Streamable HTTP handler with HTTP tenant middleware.
type Gateway struct {
	edition        string
	backend        Backend
	tenantHeader   string
	bearerToken    string
	tenantResolver func(r *http.Request) (string, error)
	injectCtx      func(ctx context.Context, tenantID string) context.Context
	extractCtx     func(ctx context.Context) (string, bool)

	localServer   *mcp.Server
	tenantServers sync.Map // map[string]*mcp.Server
	streamHandler *mcp.StreamableHTTPHandler
	mux           *http.ServeMux
}

// NewGateway constructs a stateless MCP gateway ready to serve :8090/mcp.
func NewGateway(cfg Config) (*Gateway, error) {
	if cfg.Backend == nil {
		return nil, ErrBackendRequired
	}
	ed := strings.ToLower(strings.TrimSpace(cfg.Edition))
	if ed == "" {
		ed = EditionOnPrem
	}
	if ed != EditionOnPrem && ed != EditionCloud {
		return nil, ErrInvalidEdition
	}
	hdr := strings.TrimSpace(cfg.TenantHeader)
	if hdr == "" {
		hdr = "X-Tenant-ID"
	}

	g := &Gateway{
		edition:        ed,
		backend:        cfg.Backend,
		tenantHeader:   hdr,
		bearerToken:    strings.TrimSpace(cfg.BearerToken),
		tenantResolver: cfg.TenantResolver,
		injectCtx:      cfg.InjectContext,
		extractCtx:     cfg.ExtractContext,
	}

	g.localServer = g.buildMCPServer(LocalTenantID)
	g.streamHandler = mcp.NewStreamableHTTPHandler(
		func(r *http.Request) *mcp.Server {
			tid := g.readTenant(r.Context(), "")
			if tid == "" || tid == LocalTenantID {
				return g.localServer
			}
			if cached, ok := g.tenantServers.Load(tid); ok {
				return cached.(*mcp.Server)
			}
			created := g.buildMCPServer(tid)
			actual, _ := g.tenantServers.LoadOrStore(tid, created)
			return actual.(*mcp.Server)
		},
		&mcp.StreamableHTTPOptions{
			Stateless: true,
		},
	)

	mux := http.NewServeMux()
	mux.Handle(MountPath, g.authMiddleware(g.streamHandler))
	mux.Handle(MountPath+"/", g.authMiddleware(g.streamHandler))
	g.mux = mux
	return g, nil
}

// Handler returns the HTTP mux mounting /mcp.
func (g *Gateway) Handler() http.Handler {
	return g.mux
}

func (g *Gateway) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if g.bearerToken != "" {
			gotAuth := strings.TrimSpace(r.Header.Get("Authorization"))
			wantAuth := "Bearer " + g.bearerToken
			if subtle.ConstantTimeCompare([]byte(gotAuth), []byte(wantAuth)) != 1 {
				http.Error(w, "unauthorized bearer credential", http.StatusUnauthorized)
				return
			}
		}

		tenantID, err := g.resolveRequestTenant(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusUnauthorized)
			return
		}
		ctx := g.writeTenant(r.Context(), tenantID)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (g *Gateway) resolveRequestTenant(r *http.Request) (string, error) {
	if g.edition == EditionOnPrem {
		return LocalTenantID, nil
	}
	if g.tenantResolver != nil {
		tid, err := g.tenantResolver(r)
		if err != nil {
			return "", err
		}
		tid = strings.TrimSpace(tid)
		if !tenantSlugPattern.MatchString(tid) {
			return "", ErrMissingTenant
		}
		return tid, nil
	}
	tid := strings.TrimSpace(r.Header.Get(g.tenantHeader))
	if tid == "" {
		tid = strings.TrimSpace(r.Header.Get("X-Org-ID"))
	}
	if !tenantSlugPattern.MatchString(tid) {
		return "", ErrMissingTenant
	}
	return tid, nil
}

func (g *Gateway) writeTenant(ctx context.Context, tenantID string) context.Context {
	ctx = WithTenant(ctx, tenantID)
	if g.injectCtx != nil {
		ctx = g.injectCtx(ctx, tenantID)
	}
	return ctx
}

func (g *Gateway) readTenant(ctx context.Context, boundFallback string) string {
	if g.extractCtx != nil {
		if tid, ok := g.extractCtx(ctx); ok && strings.TrimSpace(tid) != "" {
			return strings.TrimSpace(tid)
		}
	}
	if tid, ok := TenantFromContext(ctx); ok {
		return tid
	}
	return strings.TrimSpace(boundFallback)
}

func (g *Gateway) prepareToolContext(ctx context.Context, boundTenant string) (context.Context, string, error) {
	tid := g.readTenant(ctx, boundTenant)
	if tid == "" {
		return ctx, "", ErrMissingTenant
	}
	return g.writeTenant(ctx, tid), tid, nil
}

func (g *Gateway) buildMCPServer(boundTenant string) *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{
		Name:    "vox-mcp",
		Version: "3.0.0",
	}, nil)

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "bind_route",
		Description: "Bind a SIP or DID route pattern to preset, guard, schema, and collaboration group.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in BindRouteInput) (*mcp.CallToolResult, BindRouteOutput, error) {
		ctx, tid, err := g.prepareToolContext(ctx, boundTenant)
		if err != nil {
			return nil, BindRouteOutput{}, err
		}
		if strings.TrimSpace(in.Pattern) == "" || strings.TrimSpace(in.PresetCode) == "" {
			return nil, BindRouteOutput{}, errors.New("mcp: pattern and preset_code are required")
		}
		out, err := g.backend.BindRoute(ctx, tid, in)
		return nil, out, err
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "put_schema",
		Description: "Create or update a structured extraction schema.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in PutSchemaInput) (*mcp.CallToolResult, PutSchemaOutput, error) {
		ctx, tid, err := g.prepareToolContext(ctx, boundTenant)
		if err != nil {
			return nil, PutSchemaOutput{}, err
		}
		if strings.TrimSpace(in.Code) == "" || len(in.Definition) == 0 {
			return nil, PutSchemaOutput{}, errors.New("mcp: code and definition are required")
		}
		out, err := g.backend.PutSchema(ctx, tid, in)
		return nil, out, err
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "put_guard",
		Description: "Create or update red-line compliance phrases and action policy.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in PutGuardInput) (*mcp.CallToolResult, PutGuardOutput, error) {
		ctx, tid, err := g.prepareToolContext(ctx, boundTenant)
		if err != nil {
			return nil, PutGuardOutput{}, err
		}
		if strings.TrimSpace(in.Code) == "" || strings.TrimSpace(in.Action) == "" || len(in.Keywords) == 0 {
			return nil, PutGuardOutput{}, errors.New("mcp: code, action, and keywords are required")
		}
		out, err := g.backend.PutGuard(ctx, tid, in)
		return nil, out, err
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "find_entry",
		Description: "Search knowledge base entries matching the query.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in FindEntryInput) (*mcp.CallToolResult, FindEntryOutput, error) {
		ctx, tid, err := g.prepareToolContext(ctx, boundTenant)
		if err != nil {
			return nil, FindEntryOutput{}, err
		}
		if strings.TrimSpace(in.Query) == "" {
			return nil, FindEntryOutput{}, errors.New("mcp: query is required")
		}
		out, err := g.backend.FindEntry(ctx, tid, in)
		if out.Items == nil {
			out.Items = []EntryItem{}
		}
		return nil, out, err
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "get_schedule",
		Description: "Query availability schedule slots for a resource and date.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in GetScheduleInput) (*mcp.CallToolResult, GetScheduleOutput, error) {
		ctx, tid, err := g.prepareToolContext(ctx, boundTenant)
		if err != nil {
			return nil, GetScheduleOutput{}, err
		}
		if strings.TrimSpace(in.ResourceID) == "" || strings.TrimSpace(in.SlotDate) == "" {
			return nil, GetScheduleOutput{}, errors.New("mcp: resource_id and slot_date are required")
		}
		out, err := g.backend.GetSchedule(ctx, tid, in)
		if out.Slots == nil {
			out.Slots = []ScheduleSlot{}
		}
		return nil, out, err
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "put_schedule",
		Description: "Update a resource schedule slot with source_rank precedence and OPEN->CLOSED outbox notification.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in PutScheduleInput) (*mcp.CallToolResult, PutScheduleOutput, error) {
		ctx, tid, err := g.prepareToolContext(ctx, boundTenant)
		if err != nil {
			return nil, PutScheduleOutput{}, err
		}
		status := strings.ToUpper(strings.TrimSpace(in.Status))
		if status != ScheduleOpen && status != ScheduleClosed {
			return nil, PutScheduleOutput{}, ErrInvalidScheduleState
		}
		if strings.TrimSpace(in.ResourceID) == "" || strings.TrimSpace(in.SlotDate) == "" || strings.TrimSpace(in.SlotCode) == "" {
			return nil, PutScheduleOutput{}, errors.New("mcp: resource_id, slot_date, and slot_code are required")
		}
		if in.SourceRank <= 0 {
			return nil, PutScheduleOutput{}, errors.New("mcp: source_rank must be positive")
		}
		in.Status = status
		out, err := g.backend.PutSchedule(ctx, tid, in)
		return nil, out, err
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "save_record",
		Description: "Save structured call record locked to right-channel (channel=1) customer raw audio evidence.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in SaveRecordInput) (*mcp.CallToolResult, SaveRecordOutput, error) {
		ctx, tid, err := g.prepareToolContext(ctx, boundTenant)
		if err != nil {
			return nil, SaveRecordOutput{}, err
		}
		if in.Channel != RightEvidenceChannel {
			return nil, SaveRecordOutput{}, fmt.Errorf("%w: got channel=%d", ErrRightChannelRequired, in.Channel)
		}
		if in.StartMS < 0 || in.EndMS <= in.StartMS {
			return nil, SaveRecordOutput{}, ErrInvalidEvidenceSpan
		}
		if strings.TrimSpace(in.CallID) == "" || strings.TrimSpace(in.SchemaCode) == "" {
			return nil, SaveRecordOutput{}, errors.New("mcp: call_id and schema_code are required")
		}
		out, err := g.backend.SaveRecord(ctx, tid, in)
		return nil, out, err
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "send_sms",
		Description: "Enqueue a transactional SMS notification in the outbox.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in SendSMSInput) (*mcp.CallToolResult, SendSMSOutput, error) {
		ctx, tid, err := g.prepareToolContext(ctx, boundTenant)
		if err != nil {
			return nil, SendSMSOutput{}, err
		}
		if strings.TrimSpace(in.Recipient) == "" || strings.TrimSpace(in.TemplateCode) == "" {
			return nil, SendSMSOutput{}, errors.New("mcp: recipient and template_code are required")
		}
		out, err := g.backend.SendSMS(ctx, tid, in)
		return nil, out, err
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "push_alert",
		Description: "Enqueue an operational alert to a collaboration group via the outbox.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in PushAlertInput) (*mcp.CallToolResult, PushAlertOutput, error) {
		ctx, tid, err := g.prepareToolContext(ctx, boundTenant)
		if err != nil {
			return nil, PushAlertOutput{}, err
		}
		if strings.TrimSpace(in.GroupID) == "" || strings.TrimSpace(in.Summary) == "" {
			return nil, PushAlertOutput{}, errors.New("mcp: group_id and summary are required")
		}
		out, err := g.backend.PushAlert(ctx, tid, in)
		return nil, out, err
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "queue_calls",
		Description: "Enqueue a batch of outbound calls into the transactional outbox.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in QueueCallsInput) (*mcp.CallToolResult, QueueCallsOutput, error) {
		ctx, tid, err := g.prepareToolContext(ctx, boundTenant)
		if err != nil {
			return nil, QueueCallsOutput{}, err
		}
		if strings.TrimSpace(in.RoutePattern) == "" || len(in.Targets) == 0 {
			return nil, QueueCallsOutput{}, errors.New("mcp: route_pattern and non-empty targets are required")
		}
		out, err := g.backend.QueueCalls(ctx, tid, in)
		return nil, out, err
	})

	return srv
}
