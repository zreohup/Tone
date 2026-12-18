package mcp

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"tone/internal/kb"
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

	DefaultApprovalTTL = 30 * time.Minute
	TurnHeader         = "X-Tone-Turn-Source"
	TurnCallIDHeader   = "X-Tone-Call-ID"
	TurnUntrustedVoice = "untrusted_voice"
)

var (
	ErrMissingTenant        = errors.New("mcp: missing authenticated tenant context")
	ErrInvalidEdition       = errors.New("mcp: edition must be onprem or cloud")
	ErrBackendRequired      = errors.New("mcp: backend implementation required")
	ErrRightChannelRequired = errors.New("mcp: save_record requires right audio channel=1 customer evidence")
	ErrInvalidEvidenceSpan  = errors.New("mcp: save_record requires 0 <= start_ms < end_ms")
	ErrScheduleRankLocked   = errors.New("mcp: put_schedule rejected by higher existing source_rank")
	ErrInvalidScheduleState = errors.New("mcp: schedule status must be OPEN or CLOSED")
	ErrApprovalRequired     = errors.New("403 mcp_approval_required")
	ErrApprovalNotFound     = errors.New("mcp: pending approval not found")
	ErrApprovalExpired      = errors.New("mcp: pending approval expired")
	ErrApprovalForbidden    = errors.New("mcp: supervisor or org_admin role required to confirm")
)

var tenantSlugPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:-]{0,63}$`)

type tenantCtxKey struct{}
type untrustedCtxKey struct{}

// TurnMeta carries untrusted turn attribution injected by HTTP middleware or caller context.
type TurnMeta struct {
	Untrusted bool
	Source    string
	CallID    string
}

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

// WithUntrustedTurn marks ctx as executing inside an untrusted external voice-triggered turn.
func WithUntrustedTurn(ctx context.Context, source, callID string) context.Context {
	return context.WithValue(ctx, untrustedCtxKey{}, TurnMeta{
		Untrusted: true,
		Source:    strings.TrimSpace(source),
		CallID:    strings.TrimSpace(callID),
	})
}

// UntrustedTurnFromContext reports whether ctx originates from an untrusted external event.
func UntrustedTurnFromContext(ctx context.Context) (TurnMeta, bool) {
	v, ok := ctx.Value(untrustedCtxKey{}).(TurnMeta)
	return v, ok && v.Untrusted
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
	CallID       string         `json:"call_id" jsonschema:"active call UUID"`
	SchemaCode   string         `json:"schema_code" jsonschema:"extraction schema code"`
	Payload      map[string]any `json:"payload" jsonschema:"structured extracted fields"`
	Channel      int            `json:"channel" jsonschema:"audio track index; must be 1 for customer right channel"`
	StartMS      int64          `json:"start_ms" jsonschema:"evidence start offset in milliseconds"`
	EndMS        int64          `json:"end_ms" jsonschema:"evidence end offset in milliseconds"`
	Quote        string         `json:"quote,omitempty" jsonschema:"verbatim customer transcript span"`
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

// SandboxBinding binds a dynamic vst_<tid>_<nonce> token to a tenant and sandbox IP.
type SandboxBinding struct {
	Token      string
	TenantID   string
	ExpectedIP string
}

// PendingApproval captures an intercepted high-risk MCP call awaiting supervisor/org_admin confirmation.
type PendingApproval struct {
	ID          string          `json:"id"`
	TenantID    string          `json:"tenant_id"`
	ToolName    string          `json:"tool_name"`
	CallID      string          `json:"call_id,omitempty"`
	Source      string          `json:"source,omitempty"`
	ArgsJSON    json.RawMessage `json:"args_json"`
	Status      string          `json:"status"`
	CreatedAt   time.Time       `json:"created_at"`
	ExpiresAt   time.Time       `json:"expires_at"`
	ConfirmedBy string          `json:"confirmed_by,omitempty"`
	AuthFactor  string          `json:"auth_factor,omitempty"`
	ConfirmedAt *time.Time      `json:"confirmed_at,omitempty"`
}

// SandboxAuthorizer resolves a Bearer vst_ token and its expected source sandbox IP.
type SandboxAuthorizer func(r *http.Request, bearerToken string) (tenantID string, expectedIP string, ok bool)

// Config configures the stateless MCP Streamable HTTP gateway.
type Config struct {
	Edition           string
	Backend           Backend
	VoiceHub          VoiceHub
	CallHub           CallHub
	QueueHub          QueueHub
	TagHub            TagHub
	HybridKB          *kb.HybridRetriever
	TenantHeader      string
	BearerToken       string
	RequireDualFactor bool
	SandboxAuthorizer SandboxAuthorizer
	RemoteIPFunc      func(r *http.Request) string
	ApprovalTTL       time.Duration
	Now               func() time.Time
	OnApprovalCreated func(ctx context.Context, approval PendingApproval)
	TenantResolver    func(r *http.Request) (string, error)
	InjectContext     func(ctx context.Context, tenantID string) context.Context
	ExtractContext    func(ctx context.Context) (string, bool)
}

// Gateway mounts the official stateless MCP Streamable HTTP handler with HTTP tenant middleware.
type Gateway struct {
	edition           string
	backend           Backend
	hybridKB          *kb.HybridRetriever
	tenantHeader      string
	bearerToken       string
	requireDualFactor bool
	sandboxAuth       SandboxAuthorizer
	remoteIPFn        func(r *http.Request) string
	approvalTTL       time.Duration
	nowFn             func() time.Time
	onApprovalCreated func(ctx context.Context, approval PendingApproval)
	tenantResolver    func(r *http.Request) (string, error)
	injectCtx         func(ctx context.Context, tenantID string) context.Context
	extractCtx        func(ctx context.Context) (string, bool)

	sbMu      sync.RWMutex
	sandboxes map[string]SandboxBinding
	aprMu     sync.Mutex
	approvals map[string]*PendingApproval

	voiceHubMu    sync.RWMutex
	voiceHub      VoiceHub
	callHub       CallHub
	queueHub      QueueHub
	tagHub        TagHub
	localServer   *mcp.Server
	tenantServers sync.Map // map[string]*mcp.Server
	streamHandler *mcp.StreamableHTTPHandler
	mux           *http.ServeMux
}

// GenerateSandboxToken creates a dynamic vst_<tid>_<24B_base64url> token.
func GenerateSandboxToken(tenantID string) (string, error) {
	tid := strings.TrimSpace(tenantID)
	if !tenantSlugPattern.MatchString(tid) {
		return "", ErrMissingTenant
	}
	raw := make([]byte, 24)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("mcp: generate sandbox token: %w", err)
	}
	return "vst_" + tid + "_" + base64.RawURLEncoding.EncodeToString(raw), nil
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
	aprTTL := cfg.ApprovalTTL
	if aprTTL <= 0 {
		aprTTL = DefaultApprovalTTL
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	remoteIPFn := cfg.RemoteIPFunc
	if remoteIPFn == nil {
		remoteIPFn = extractRemoteIP
	}

	g := &Gateway{
		edition:           ed,
		backend:           cfg.Backend,
		hybridKB:          cfg.HybridKB,
		tenantHeader:      hdr,
		bearerToken:       strings.TrimSpace(cfg.BearerToken),
		requireDualFactor: cfg.RequireDualFactor,
		sandboxAuth:       cfg.SandboxAuthorizer,
		remoteIPFn:        remoteIPFn,
		approvalTTL:       aprTTL,
		nowFn:             nowFn,
		onApprovalCreated: cfg.OnApprovalCreated,
		tenantResolver:    cfg.TenantResolver,
		injectCtx:         cfg.InjectContext,
		extractCtx:        cfg.ExtractContext,
		sandboxes:         make(map[string]SandboxBinding),
		approvals:         make(map[string]*PendingApproval),
		voiceHub:          cfg.VoiceHub,
		callHub:           cfg.CallHub,
		queueHub:          cfg.QueueHub,
		tagHub:            cfg.TagHub,
	}

	g.localServer = g.buildMCPServer(LocalTenantID, cfg.VoiceHub != nil, cfg.CallHub != nil, cfg.QueueHub != nil, cfg.TagHub != nil)
	g.streamHandler = mcp.NewStreamableHTTPHandler(
		func(r *http.Request) *mcp.Server {
			tid := g.readTenant(r.Context(), "")
			if tid == "" || tid == LocalTenantID {
				g.voiceHubMu.RLock()
				srv := g.localServer
				g.voiceHubMu.RUnlock()
				return srv
			}
			if cached, ok := g.tenantServers.Load(tid); ok {
				return cached.(*mcp.Server)
			}
			g.voiceHubMu.RLock()
			hasVH := g.voiceHub != nil
			hasCH := g.callHub != nil
			hasQH := g.queueHub != nil
			hasTH := g.tagHub != nil
			g.voiceHubMu.RUnlock()
			created := g.buildMCPServer(tid, hasVH, hasCH, hasQH, hasTH)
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
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	g.mux = mux
	return g, nil
}

// SetVoiceHub attaches an optional VoiceHub exposing list_voices, create_voice, and preview_voice.
// Passing nil removes the voice tools while preserving any other attached hubs.
func (g *Gateway) SetVoiceHub(h VoiceHub) {
	if g == nil {
		return
	}
	g.voiceHubMu.Lock()
	g.voiceHub = h
	g.localServer = g.buildMCPServer(LocalTenantID, g.voiceHub != nil, g.callHub != nil, g.queueHub != nil, g.tagHub != nil)
	g.tenantServers.Range(func(key, _ any) bool {
		g.tenantServers.Delete(key)
		return true
	})
	g.voiceHubMu.Unlock()
}

// SetCallHub attaches an optional CallHub exposing list_briefs, update_brief, get_call, steer_call, and transfer_call.
// Passing nil removes the call loop tools while preserving any other attached hubs.
func (g *Gateway) SetCallHub(h CallHub) {
	if g == nil {
		return
	}
	g.voiceHubMu.Lock()
	g.callHub = h
	g.localServer = g.buildMCPServer(LocalTenantID, g.voiceHub != nil, g.callHub != nil, g.queueHub != nil, g.tagHub != nil)
	g.tenantServers.Range(func(key, _ any) bool {
		g.tenantServers.Delete(key)
		return true
	})
	g.voiceHubMu.Unlock()
}

// SetQueueHub attaches an optional QueueHub exposing list_queues and queue_callback.
// Passing nil removes the queue tools while preserving any other attached hubs.
func (g *Gateway) SetQueueHub(h QueueHub) {
	if g == nil {
		return
	}
	g.voiceHubMu.Lock()
	g.queueHub = h
	g.localServer = g.buildMCPServer(LocalTenantID, g.voiceHub != nil, g.callHub != nil, g.queueHub != nil, g.tagHub != nil)
	g.tenantServers.Range(func(key, _ any) bool {
		g.tenantServers.Delete(key)
		return true
	})
	g.voiceHubMu.Unlock()
}

// SetTagHub attaches an optional TagHub exposing list_tags, tag_customer, and queue_by_tags.
// Passing nil removes the tag tools while preserving any other attached hubs.
func (g *Gateway) SetTagHub(h TagHub) {
	if g == nil {
		return
	}
	g.voiceHubMu.Lock()
	g.tagHub = h
	g.localServer = g.buildMCPServer(LocalTenantID, g.voiceHub != nil, g.callHub != nil, g.queueHub != nil, g.tagHub != nil)
	g.tenantServers.Range(func(key, _ any) bool {
		g.tenantServers.Delete(key)
		return true
	})
	g.voiceHubMu.Unlock()
}

// RegisterSandbox registers a dynamic vst_ token bound to tenantID and expectedIP.
func (g *Gateway) RegisterSandbox(token, tenantID, expectedIP string) error {
	tok := strings.TrimSpace(token)
	tid := strings.TrimSpace(tenantID)
	ip := strings.TrimSpace(expectedIP)
	if !strings.HasPrefix(tok, "vst_") || !tenantSlugPattern.MatchString(tid) || net.ParseIP(ip) == nil {
		return errors.New("mcp: invalid sandbox binding parameters")
	}
	g.sbMu.Lock()
	g.sandboxes[tok] = SandboxBinding{
		Token:      tok,
		TenantID:   tid,
		ExpectedIP: ip,
	}
	g.sbMu.Unlock()
	return nil
}

// RevokeSandbox removes a sandbox token binding.
func (g *Gateway) RevokeSandbox(token string) {
	g.sbMu.Lock()
	delete(g.sandboxes, strings.TrimSpace(token))
	g.sbMu.Unlock()
}

// Handler returns the HTTP mux mounting /mcp and /healthz.
func (g *Gateway) Handler() http.Handler {
	return g.mux
}

func (g *Gateway) lookupSandbox(token string) (SandboxBinding, bool) {
	g.sbMu.RLock()
	defer g.sbMu.RUnlock()
	if len(g.sandboxes) == 0 {
		return SandboxBinding{}, false
	}
	var matched SandboxBinding
	var found bool
	for k, v := range g.sandboxes {
		if subtle.ConstantTimeCompare([]byte(token), []byte(k)) == 1 {
			matched = v
			found = true
		}
	}
	return matched, found
}

func (g *Gateway) hasSandboxMode() bool {
	if g.requireDualFactor || g.sandboxAuth != nil {
		return true
	}
	g.sbMu.RLock()
	n := len(g.sandboxes)
	g.sbMu.RUnlock()
	return n > 0
}

func (g *Gateway) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawAuth := strings.TrimSpace(r.Header.Get("Authorization"))
		bearer := ""
		if len(rawAuth) > 7 && strings.EqualFold(rawAuth[:7], "Bearer ") {
			bearer = strings.TrimSpace(rawAuth[7:])
		}

		var tenantID string
		if g.hasSandboxMode() {
			if !strings.HasPrefix(bearer, "vst_") {
				http.Error(w, "unauthorized vst sandbox token", http.StatusUnauthorized)
				return
			}
			remoteIP := normalizeIP(g.remoteIPFn(r))
			var expectedIP string
			var ok bool
			if g.sandboxAuth != nil {
				tenantID, expectedIP, ok = g.sandboxAuth(r, bearer)
			} else {
				var sb SandboxBinding
				sb, ok = g.lookupSandbox(bearer)
				tenantID = sb.TenantID
				expectedIP = sb.ExpectedIP
			}
			if !ok || !tenantSlugPattern.MatchString(strings.TrimSpace(tenantID)) {
				http.Error(w, "unauthorized sandbox credential", http.StatusUnauthorized)
				return
			}
			if remoteIP == "" || subtle.ConstantTimeCompare([]byte(remoteIP), []byte(normalizeIP(expectedIP))) != 1 {
				http.Error(w, "sandbox source ip mismatch", http.StatusUnauthorized)
				return
			}
		} else {
			if g.bearerToken != "" {
				wantAuth := "Bearer " + g.bearerToken
				if subtle.ConstantTimeCompare([]byte(rawAuth), []byte(wantAuth)) != 1 {
					http.Error(w, "unauthorized bearer credential", http.StatusUnauthorized)
					return
				}
			}
			var err error
			tenantID, err = g.resolveRequestTenant(r)
			if err != nil {
				http.Error(w, err.Error(), http.StatusUnauthorized)
				return
			}
		}

		ctx := g.writeTenant(r.Context(), tenantID)
		if src := strings.TrimSpace(r.Header.Get(TurnHeader)); src != "" {
			if strings.EqualFold(src, TurnUntrustedVoice) || strings.HasPrefix(strings.ToLower(src), "untrusted") {
				ctx = WithUntrustedTurn(ctx, src, r.Header.Get(TurnCallIDHeader))
			}
		}
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func extractRemoteIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err == nil {
		return host
	}
	return strings.TrimSpace(r.RemoteAddr)
}

func normalizeIP(raw string) string {
	ip := net.ParseIP(strings.TrimSpace(raw))
	if ip == nil {
		return ""
	}
	return ip.String()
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

func (g *Gateway) enqueuePendingApproval(ctx context.Context, tenantID, toolName string, args any) (PendingApproval, error) {
	rawArgs, err := json.Marshal(args)
	if err != nil {
		return PendingApproval{}, fmt.Errorf("mcp: marshal approval args: %w", err)
	}
	idBytes := make([]byte, 8)
	if _, rErr := rand.Read(idBytes); rErr != nil {
		return PendingApproval{}, fmt.Errorf("mcp: generate approval id: %w", rErr)
	}
	now := g.nowFn().UTC()
	meta, _ := UntrustedTurnFromContext(ctx)
	apr := &PendingApproval{
		ID:        "apr_" + hex.EncodeToString(idBytes),
		TenantID:  tenantID,
		ToolName:  toolName,
		CallID:    meta.CallID,
		Source:    meta.Source,
		ArgsJSON:  rawArgs,
		Status:    "pending",
		CreatedAt: now,
		ExpiresAt: now.Add(g.approvalTTL),
	}
	g.aprMu.Lock()
	g.approvals[tenantID+"|"+apr.ID] = apr
	g.aprMu.Unlock()

	if g.onApprovalCreated != nil {
		g.onApprovalCreated(ctx, *apr)
	}
	return *apr, nil
}

// ListApprovals returns approval requests for tenantID, marking expired entries cleanly.
func (g *Gateway) ListApprovals(tenantID string) []PendingApproval {
	now := g.nowFn().UTC()
	g.aprMu.Lock()
	defer g.aprMu.Unlock()
	out := make([]PendingApproval, 0)
	prefix := strings.TrimSpace(tenantID) + "|"
	for k, apr := range g.approvals {
		if !strings.HasPrefix(k, prefix) {
			continue
		}
		if apr.Status == "pending" && !now.Before(apr.ExpiresAt) {
			apr.Status = "expired"
		}
		out = append(out, *apr)
	}
	return out
}

// ConfirmApproval verifies supervisor/org_admin role and 30m TTL, then executes the deferred tool.
func (g *Gateway) ConfirmApproval(ctx context.Context, tenantID, approvalID, actorID, actorRole, authFactor string) (PendingApproval, any, error) {
	role := strings.TrimSpace(actorRole)
	if role != "supervisor" && role != "org_admin" {
		return PendingApproval{}, nil, ErrApprovalForbidden
	}
	tid := strings.TrimSpace(tenantID)
	aid := strings.TrimSpace(approvalID)
	key := tid + "|" + aid

	g.aprMu.Lock()
	apr, ok := g.approvals[key]
	if !ok {
		g.aprMu.Unlock()
		return PendingApproval{}, nil, ErrApprovalNotFound
	}
	now := g.nowFn().UTC()
	if apr.Status == "pending" && !now.Before(apr.ExpiresAt) {
		apr.Status = "expired"
	}
	if apr.Status == "expired" {
		g.aprMu.Unlock()
		return *apr, nil, ErrApprovalExpired
	}
	if apr.Status != "pending" {
		snap := *apr
		g.aprMu.Unlock()
		return snap, nil, fmt.Errorf("mcp: approval already %s", snap.Status)
	}
	apr.Status = "approved"
	apr.ConfirmedBy = strings.TrimSpace(actorID)
	apr.AuthFactor = strings.TrimSpace(authFactor)
	apr.ConfirmedAt = &now
	snap := *apr
	g.aprMu.Unlock()

	execCtx := g.writeTenant(ctx, tid)
	switch snap.ToolName {
	case "queue_calls":
		var in QueueCallsInput
		if err := json.Unmarshal(snap.ArgsJSON, &in); err != nil {
			return snap, nil, err
		}
		out, err := g.backend.QueueCalls(execCtx, tid, in)
		return snap, out, err
	case "put_schedule":
		var in PutScheduleInput
		if err := json.Unmarshal(snap.ArgsJSON, &in); err != nil {
			return snap, nil, err
		}
		out, err := g.backend.PutSchedule(execCtx, tid, in)
		return snap, out, err
	case "send_sms":
		var in SendSMSInput
		if err := json.Unmarshal(snap.ArgsJSON, &in); err != nil {
			return snap, nil, err
		}
		out, err := g.backend.SendSMS(execCtx, tid, in)
		return snap, out, err
	default:
		return snap, nil, fmt.Errorf("mcp: unsupported deferred tool %q", snap.ToolName)
	}
}

func isBatchSMS(in SendSMSInput) bool {
	if strings.ContainsAny(in.Recipient, ",;") {
		return true
	}
	if len(in.Params) > 0 {
		if v := strings.TrimSpace(in.Params["batch"]); v == "true" || v == "1" {
			return true
		}
		if strings.TrimSpace(in.Params["recipients"]) != "" {
			return true
		}
		if cntStr := strings.TrimSpace(in.Params["count"]); cntStr != "" {
			if n, err := strconv.Atoi(cntStr); err == nil && n > 1 {
				return true
			}
		}
	}
	return false
}

func (g *Gateway) buildMCPServer(boundTenant string, withVoiceHub, withCallHub, withQueueHub, withTagHub bool) *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{
		Name:    "tone-mcp",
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
		out, err := g.findEntryMerged(ctx, tid, in)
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
		if _, untrusted := UntrustedTurnFromContext(ctx); untrusted {
			apr, aErr := g.enqueuePendingApproval(ctx, tid, "put_schedule", in)
			if aErr != nil {
				return nil, PutScheduleOutput{}, aErr
			}
			return nil, PutScheduleOutput{}, fmt.Errorf("%w: approval_id=%s expires_at=%s", ErrApprovalRequired, apr.ID, apr.ExpiresAt.Format(time.RFC3339))
		}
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
		if _, untrusted := UntrustedTurnFromContext(ctx); untrusted && isBatchSMS(in) {
			apr, aErr := g.enqueuePendingApproval(ctx, tid, "send_sms", in)
			if aErr != nil {
				return nil, SendSMSOutput{}, aErr
			}
			return nil, SendSMSOutput{}, fmt.Errorf("%w: approval_id=%s expires_at=%s", ErrApprovalRequired, apr.ID, apr.ExpiresAt.Format(time.RFC3339))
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
		if _, untrusted := UntrustedTurnFromContext(ctx); untrusted {
			apr, aErr := g.enqueuePendingApproval(ctx, tid, "queue_calls", in)
			if aErr != nil {
				return nil, QueueCallsOutput{}, aErr
			}
			return nil, QueueCallsOutput{}, fmt.Errorf("%w: approval_id=%s expires_at=%s", ErrApprovalRequired, apr.ID, apr.ExpiresAt.Format(time.RFC3339))
		}
		out, err := g.backend.QueueCalls(ctx, tid, in)
		return nil, out, err
	})

	if withVoiceHub {
		g.registerVoiceTools(srv, boundTenant)
	}
	if withCallHub {
		g.registerCallTools(srv, boundTenant)
	}
	if withQueueHub {
		g.registerQueueTools(srv, boundTenant)
	}
	if withTagHub {
		g.registerTagTools(srv, boundTenant)
	}

	return srv
}

// InvokeTool executes any of the 10 registered MCP tools in-process under tenantID,
// preserving UntrustedTurnFromContext approval locks on high-risk actions.
func (g *Gateway) InvokeTool(ctx context.Context, tenantID, toolName string, rawArgs json.RawMessage) (string, error) {
	ctx, tid, err := g.prepareToolContext(ctx, strings.TrimSpace(tenantID))
	if err != nil {
		return "", err
	}
	if len(rawArgs) == 0 {
		rawArgs = json.RawMessage("{}")
	}
	_, untrusted := UntrustedTurnFromContext(ctx)
	marshalOut := func(v any, callErr error) (string, error) {
		if callErr != nil {
			return "", callErr
		}
		b, mErr := json.Marshal(v)
		if mErr != nil {
			return "", mErr
		}
		return string(b), nil
	}

	switch strings.TrimSpace(toolName) {
	case "bind_route":
		var in BindRouteInput
		if err := json.Unmarshal(rawArgs, &in); err != nil {
			return "", fmt.Errorf("mcp: decode bind_route: %w", err)
		}
		if untrusted {
			apr, aErr := g.enqueuePendingApproval(ctx, tid, "bind_route", in)
			if aErr != nil {
				return "", aErr
			}
			return "", fmt.Errorf("%w: approval_id=%s expires_at=%s", ErrApprovalRequired, apr.ID, apr.ExpiresAt.Format(time.RFC3339))
		}
		return marshalOut(g.backend.BindRoute(ctx, tid, in))

	case "put_schema":
		var in PutSchemaInput
		if err := json.Unmarshal(rawArgs, &in); err != nil {
			return "", fmt.Errorf("mcp: decode put_schema: %w", err)
		}
		if untrusted {
			apr, aErr := g.enqueuePendingApproval(ctx, tid, "put_schema", in)
			if aErr != nil {
				return "", aErr
			}
			return "", fmt.Errorf("%w: approval_id=%s expires_at=%s", ErrApprovalRequired, apr.ID, apr.ExpiresAt.Format(time.RFC3339))
		}
		return marshalOut(g.backend.PutSchema(ctx, tid, in))

	case "put_guard":
		var in PutGuardInput
		if err := json.Unmarshal(rawArgs, &in); err != nil {
			return "", fmt.Errorf("mcp: decode put_guard: %w", err)
		}
		if untrusted {
			apr, aErr := g.enqueuePendingApproval(ctx, tid, "put_guard", in)
			if aErr != nil {
				return "", aErr
			}
			return "", fmt.Errorf("%w: approval_id=%s expires_at=%s", ErrApprovalRequired, apr.ID, apr.ExpiresAt.Format(time.RFC3339))
		}
		return marshalOut(g.backend.PutGuard(ctx, tid, in))

	case "find_entry":
		var in FindEntryInput
		if err := json.Unmarshal(rawArgs, &in); err != nil {
			return "", fmt.Errorf("mcp: decode find_entry: %w", err)
		}
		out, callErr := g.findEntryMerged(ctx, tid, in)
		return marshalOut(out, callErr)

	case "get_schedule":
		var in GetScheduleInput
		if err := json.Unmarshal(rawArgs, &in); err != nil {
			return "", fmt.Errorf("mcp: decode get_schedule: %w", err)
		}
		out, callErr := g.backend.GetSchedule(ctx, tid, in)
		if out.Slots == nil {
			out.Slots = []ScheduleSlot{}
		}
		return marshalOut(out, callErr)

	case "put_schedule":
		var in PutScheduleInput
		if err := json.Unmarshal(rawArgs, &in); err != nil {
			return "", fmt.Errorf("mcp: decode put_schedule: %w", err)
		}
		in.Status = strings.ToUpper(strings.TrimSpace(in.Status))
		if in.Status != ScheduleOpen && in.Status != ScheduleClosed {
			return "", ErrInvalidScheduleState
		}
		if untrusted {
			apr, aErr := g.enqueuePendingApproval(ctx, tid, "put_schedule", in)
			if aErr != nil {
				return "", aErr
			}
			return "", fmt.Errorf("%w: approval_id=%s expires_at=%s", ErrApprovalRequired, apr.ID, apr.ExpiresAt.Format(time.RFC3339))
		}
		return marshalOut(g.backend.PutSchedule(ctx, tid, in))

	case "save_record":
		var in SaveRecordInput
		if err := json.Unmarshal(rawArgs, &in); err != nil {
			return "", fmt.Errorf("mcp: decode save_record: %w", err)
		}
		if in.Channel != RightEvidenceChannel {
			return "", fmt.Errorf("%w: got channel=%d", ErrRightChannelRequired, in.Channel)
		}
		if in.StartMS < 0 || in.EndMS <= in.StartMS {
			return "", ErrInvalidEvidenceSpan
		}
		return marshalOut(g.backend.SaveRecord(ctx, tid, in))

	case "send_sms":
		var in SendSMSInput
		if err := json.Unmarshal(rawArgs, &in); err != nil {
			return "", fmt.Errorf("mcp: decode send_sms: %w", err)
		}
		if untrusted && isBatchSMS(in) {
			apr, aErr := g.enqueuePendingApproval(ctx, tid, "send_sms", in)
			if aErr != nil {
				return "", aErr
			}
			return "", fmt.Errorf("%w: approval_id=%s expires_at=%s", ErrApprovalRequired, apr.ID, apr.ExpiresAt.Format(time.RFC3339))
		}
		return marshalOut(g.backend.SendSMS(ctx, tid, in))

	case "push_alert":
		var in PushAlertInput
		if err := json.Unmarshal(rawArgs, &in); err != nil {
			return "", fmt.Errorf("mcp: decode push_alert: %w", err)
		}
		return marshalOut(g.backend.PushAlert(ctx, tid, in))

	case "queue_calls":
		var in QueueCallsInput
		if err := json.Unmarshal(rawArgs, &in); err != nil {
			return "", fmt.Errorf("mcp: decode queue_calls: %w", err)
		}
		if untrusted {
			apr, aErr := g.enqueuePendingApproval(ctx, tid, "queue_calls", in)
			if aErr != nil {
				return "", aErr
			}
			return "", fmt.Errorf("%w: approval_id=%s expires_at=%s", ErrApprovalRequired, apr.ID, apr.ExpiresAt.Format(time.RFC3339))
		}
		return marshalOut(g.backend.QueueCalls(ctx, tid, in))

	case "list_voices":
		var in ListVoicesInput
		if err := json.Unmarshal(rawArgs, &in); err != nil {
			return "", fmt.Errorf("mcp: decode list_voices: %w", err)
		}
		return marshalOut(g.execListVoices(ctx, tid, in))

	case "create_voice":
		var in CreateVoiceInput
		if err := json.Unmarshal(rawArgs, &in); err != nil {
			return "", fmt.Errorf("mcp: decode create_voice: %w", err)
		}
		return marshalOut(g.execCreateVoice(ctx, tid, in))

	case "preview_voice":
		var in PreviewVoiceInput
		if err := json.Unmarshal(rawArgs, &in); err != nil {
			return "", fmt.Errorf("mcp: decode preview_voice: %w", err)
		}
		return marshalOut(g.execPreviewVoice(ctx, tid, in))

	case "list_briefs":
		var in ListBriefsInput
		if err := json.Unmarshal(rawArgs, &in); err != nil {
			return "", fmt.Errorf("mcp: decode list_briefs: %w", err)
		}
		return marshalOut(g.execListBriefs(ctx, tid, in))

	case "update_brief":
		var in UpdateBriefInput
		if err := json.Unmarshal(rawArgs, &in); err != nil {
			return "", fmt.Errorf("mcp: decode update_brief: %w", err)
		}
		return marshalOut(g.execUpdateBrief(ctx, tid, in))

	case "get_call":
		var in GetCallInput
		if err := json.Unmarshal(rawArgs, &in); err != nil {
			return "", fmt.Errorf("mcp: decode get_call: %w", err)
		}
		return marshalOut(g.execGetCall(ctx, tid, in))

	case "steer_call":
		var in SteerCallInput
		if err := json.Unmarshal(rawArgs, &in); err != nil {
			return "", fmt.Errorf("mcp: decode steer_call: %w", err)
		}
		return marshalOut(g.execSteerCall(ctx, tid, in))

	case "transfer_call":
		var in TransferCallInput
		if err := json.Unmarshal(rawArgs, &in); err != nil {
			return "", fmt.Errorf("mcp: decode transfer_call: %w", err)
		}
		return marshalOut(g.execTransferCall(ctx, tid, in))

	case "list_queues":
		return marshalOut(g.execListQueues(ctx, tid))

	case "queue_callback":
		var in QueueCallbackRequest
		if err := json.Unmarshal(rawArgs, &in); err != nil {
			return "", fmt.Errorf("mcp: decode queue_callback: %w", err)
		}
		return marshalOut(g.execQueueCallback(ctx, tid, in))

	case "list_tags":
		var in ListTagsInput
		if err := json.Unmarshal(rawArgs, &in); err != nil {
			return "", fmt.Errorf("mcp: decode list_tags: %w", err)
		}
		return marshalOut(g.execListTags(ctx, tid, in))

	case "tag_customer":
		var in TagCustomerInput
		if err := json.Unmarshal(rawArgs, &in); err != nil {
			return "", fmt.Errorf("mcp: decode tag_customer: %w", err)
		}
		return marshalOut(g.execTagCustomer(ctx, tid, in))

	case "queue_by_tags":
		var in QueueByTagsInput
		if err := json.Unmarshal(rawArgs, &in); err != nil {
			return "", fmt.Errorf("mcp: decode queue_by_tags: %w", err)
		}
		return marshalOut(g.execQueueByTags(ctx, tid, in))

	default:
		return "", fmt.Errorf("mcp: unknown tool %q", toolName)
	}
}

func (g *Gateway) findEntryMerged(ctx context.Context, tid string, in FindEntryInput) (FindEntryOutput, error) {
	out, err := g.backend.FindEntry(ctx, tid, in)
	if out.Items == nil {
		out.Items = []EntryItem{}
	}
	if g.hybridKB == nil {
		return out, err
	}
	limit := in.Limit
	if limit <= 0 {
		limit = 8
	}
	res, kErr := g.hybridKB.Search(ctx, kb.HybridSearchRequest{
		TenantID:         tid,
		Query:            in.Query,
		Limit:            limit,
		KnowledgeBaseIDs: in.KnowledgeBaseIDs,
	})
	if kErr != nil || len(res.Hits) == 0 {
		return out, err
	}
	seen := make(map[string]struct{}, len(out.Items)+len(res.Hits))
	for _, it := range out.Items {
		seen[it.ID] = struct{}{}
	}
	for _, h := range res.Hits {
		if _, dup := seen[h.ID]; dup {
			continue
		}
		seen[h.ID] = struct{}{}
		title := h.DocTitle
		if h.Heading != "" {
			title = strings.TrimSpace(title + " " + h.Heading)
		}
		out.Items = append(out.Items, EntryItem{
			ID:      h.ID,
			Title:   title,
			Content: h.Content,
			Score:   h.Score,
		})
	}
	if len(out.Items) > limit {
		out.Items = out.Items[:limit]
	}
	return out, nil
}
