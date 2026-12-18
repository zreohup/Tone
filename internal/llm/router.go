package llm

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"tone/internal/tenant"
)

const (
	CategoryChat     = "chat"
	CategoryRealtime = "realtime"
	CategoryASR      = "asr"
	CategoryTTS      = "tts"

	ProtocolOpenAICompat    = "openai_compat"
	ProtocolAnthropicCompat = "anthropic_compat"
	ProtocolStrataLocal     = "strata_local"

	AuthSchemeNone     = "none"
	AuthSchemeBearer   = "bearer"
	AuthSchemeHeader   = "header"
	AuthSchemeAKSKJSON = "aksk_json"

	ManagedByOps    = "ops"
	ManagedByTenant = "tenant"

	ModeOpsManaged = "ops_managed"
	ModeTenantSelf = "tenant_self"

	defaultCredCacheTTL = 5 * time.Minute
)

var (
	ErrNoCredsConfigured = errors.New("llm: no tenant credentials and global fallback disabled")
	ErrSecretOpenerNil   = errors.New("llm: secret opener required for authenticated credential")
)

type credIDCtxKey struct{}

// WithCredID binds an explicit route-level provider credential ID onto ctx (Tier 1).
func WithCredID(ctx context.Context, credID string) context.Context {
	trimmed := strings.TrimSpace(credID)
	if trimmed == "" {
		return ctx
	}
	return context.WithValue(ctx, credIDCtxKey{}, trimmed)
}

// CredIDFrom extracts an explicit route-level provider credential ID from ctx.
func CredIDFrom(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v, _ := ctx.Value(credIDCtxKey{}).(string)
	return v
}

// CredEntry represents an encrypted provider credential envelope resolved from PG.
// Plaintext secrets are never stored in CredEntry or cached in memory.
type CredEntry struct {
	ID                  string
	TenantID            string
	Category            string
	Protocol            string
	Name                string
	BaseURL             string
	ModelName           string
	AuthScheme          string
	AuthHeader          string
	ExtraCfg            map[string]any
	SecretEnc           []byte
	ManagedBy           string
	Priority            int
	IsDefault           bool
	DEKWrap             []byte
	ModelMode           string
	AllowGlobalFallback bool
	CredEpoch           int64
}

// CredResolver resolves ordered encrypted credentials for a tenant and category
// (typically backed by tone_sys.sys_resolve_provider_cred).
type CredResolver interface {
	ResolveProviderCreds(ctx context.Context, tenantID, category, explicitCredID string) ([]CredEntry, bool, error)
}

// SecretOpener transiently unseals a credential secret for the duration of fn
// and zeroes all plaintext buffers before returning.
type SecretOpener interface {
	BorrowSecret(ctx context.Context, tenantID, kind, managedBy, recordID string, dekWrap, cipher []byte, fn func(plain []byte) error) error
}

// TenantRouterConfig configures a multi-tenant 4-tier gated dynamic LLM router.
type TenantRouterConfig struct {
	Edition       string
	Resolver      CredResolver
	Opener        SecretOpener
	Fallback      Source
	HTTPClient    *http.Client
	FirstTokenSLA time.Duration
	CacheTTL      time.Duration
}

type credCacheKey struct {
	tenantID string
	category string
	credID   string
}

type credCacheVal struct {
	entries       []CredEntry
	allowFallback bool
	fetchedAt     time.Time
}

// TenantRouter implements Source with 4-tier governance-locked resolution,
// tone_cred_epoch hot invalidation, transient secret borrowing, zero-thinking
// enforcement, 400ms primary->backup failover, and streaming brand scrubbing.
type TenantRouter struct {
	edition       string
	resolver      CredResolver
	opener        SecretOpener
	fallback      Source
	client        *http.Client
	ownsClient    bool
	firstTokenSLA time.Duration
	cacheTTL      time.Duration

	mu     sync.RWMutex
	cache  map[credCacheKey]credCacheVal
	closed atomic.Bool
}

var _ Source = (*TenantRouter)(nil)

// NewTenantRouter constructs a 4-tier dynamic router for chat/voice completions.
func NewTenantRouter(cfg TenantRouterConfig) *TenantRouter {
	sla := cfg.FirstTokenSLA
	if sla <= 0 {
		sla = DefaultFirstTokenSLA
	}
	ttl := cfg.CacheTTL
	if ttl <= 0 {
		ttl = defaultCredCacheTTL
	}
	client := cfg.HTTPClient
	ownsClient := false
	if client == nil {
		client = &http.Client{}
		ownsClient = true
	}
	return &TenantRouter{
		edition:       strings.ToLower(strings.TrimSpace(cfg.Edition)),
		resolver:      cfg.Resolver,
		opener:        cfg.Opener,
		fallback:      cfg.Fallback,
		client:        client,
		ownsClient:    ownsClient,
		firstTokenSLA: sla,
		cacheTTL:      ttl,
		cache:         make(map[credCacheKey]credCacheVal),
	}
}

// InvalidateTenant evicts all cached encrypted credential envelopes for tenantID
// (triggered by PG LISTEN tone_cred_epoch notifications).
func (r *TenantRouter) InvalidateTenant(tenantID string) {
	if r == nil {
		return
	}
	tid := strings.TrimSpace(tenantID)
	if tid == "" {
		r.InvalidateAll()
		return
	}
	r.mu.Lock()
	for k := range r.cache {
		if k.tenantID == tid {
			delete(r.cache, k)
		}
	}
	r.mu.Unlock()
}

// InvalidateAll clears all cached encrypted credential envelopes.
func (r *TenantRouter) InvalidateAll() {
	if r == nil {
		return
	}
	r.mu.Lock()
	clear(r.cache)
	r.mu.Unlock()
}

// Close releases resources owned by TenantRouter without closing caller-owned HTTP clients.
func (r *TenantRouter) Close() error {
	if r == nil {
		return nil
	}
	if !r.closed.Swap(true) {
		r.InvalidateAll()
		if r.ownsClient && r.client != nil {
			r.client.CloseIdleConnections()
		}
	}
	return nil
}

// ResolveChain returns the governance-gated ordered credential chain for (tenantID, category, explicitCredID)
// and whether Tier-4 global fallback is permitted.
func (r *TenantRouter) ResolveChain(ctx context.Context, tenantID, category, explicitCredID string) ([]CredEntry, bool, error) {
	if r == nil || r.closed.Load() {
		return nil, false, ErrSourceClosed
	}
	tid := strings.TrimSpace(tenantID)
	cat := strings.ToLower(strings.TrimSpace(category))
	if cat == "" {
		cat = CategoryChat
	}
	cid := strings.TrimSpace(explicitCredID)
	if r.resolver == nil || tid == "" {
		return nil, true, nil
	}

	key := credCacheKey{tenantID: tid, category: cat, credID: cid}
	now := time.Now()
	r.mu.RLock()
	cached, ok := r.cache[key]
	r.mu.RUnlock()
	if ok && now.Sub(cached.fetchedAt) < r.cacheTTL {
		return cloneCredEntries(cached.entries), cached.allowFallback, nil
	}

	rawEntries, allowFallback, err := r.resolver.ResolveProviderCreds(ctx, tid, cat, cid)
	if err != nil {
		return nil, false, err
	}
	gated := gateAndOrderCreds(rawEntries, cid)
	if len(rawEntries) > 0 {
		allowFallback = rawEntries[0].AllowGlobalFallback
	}

	r.mu.Lock()
	r.cache[key] = credCacheVal{
		entries:       cloneCredEntries(gated),
		allowFallback: allowFallback,
		fetchedAt:     now,
	}
	r.mu.Unlock()
	return gated, allowFallback, nil
}

// Stream resolves the tenant's 4-tier chat route chain, borrows plaintext secrets
// transiently to execute the streaming turn (zero-thinking, 400ms failover, ScrubText),
// and falls back to the Tier-4 global Source when permitted.
func (r *TenantRouter) Stream(ctx context.Context, req TurnReq, onDelta func(chunk string) error) (TurnResult, error) {
	if r == nil || r.closed.Load() {
		return TurnResult{}, ErrSourceClosed
	}
	if err := ctx.Err(); err != nil {
		return TurnResult{}, err
	}
	if len(req.Messages) == 0 {
		return TurnResult{}, ErrEmptyMessages
	}

	tid := tenantIDFromCtx(ctx, r.edition)
	explicitID := CredIDFrom(ctx)
	entries, allowFallback, err := r.ResolveChain(ctx, tid, CategoryChat, explicitID)
	if err != nil {
		return TurnResult{}, err
	}

	if len(entries) > 0 {
		res, execErr := r.streamWithCreds(ctx, entries, req, onDelta)
		if execErr == nil {
			return res, nil
		}
		var cbErr callbackAbortError
		if errors.As(execErr, &cbErr) {
			return TurnResult{}, cbErr.cause
		}
		var committedErr committedStreamError
		if errors.As(execErr, &committedErr) {
			return TurnResult{}, committedErr.cause
		}
		if ctx.Err() != nil || !allowFallback || r.fallback == nil {
			return TurnResult{}, execErr
		}
	}

	if !allowFallback {
		return TurnResult{}, ErrNoCredsConfigured
	}
	if r.fallback == nil {
		return TurnResult{}, ErrNoAvailableRoute
	}
	return r.fallback.Stream(ctx, req, onDelta)
}

// Routes returns the active route metadata visible for the tenant in ctx.
func (r *TenantRouter) Routes(ctx context.Context) ([]RouteMeta, error) {
	if r == nil || r.closed.Load() {
		return nil, ErrSourceClosed
	}
	tid := tenantIDFromCtx(ctx, r.edition)
	explicitID := CredIDFrom(ctx)
	entries, allowFallback, err := r.ResolveChain(ctx, tid, CategoryChat, explicitID)
	if err != nil {
		return nil, err
	}

	out := make([]RouteMeta, 0, len(entries))
	for i, e := range entries {
		provider := strings.TrimSpace(e.Name)
		if provider == "" {
			provider = e.Protocol
		}
		out = append(out, RouteMeta{
			Provider: provider,
			Model:    e.ModelName,
			BaseURL:  e.BaseURL,
			Backup:   i > 0,
		})
	}
	if allowFallback && r.fallback != nil {
		fbRoutes, fbErr := r.fallback.Routes(ctx)
		if fbErr == nil {
			for _, fr := range fbRoutes {
				if len(out) > 0 {
					fr.Backup = true
				}
				out = append(out, fr)
			}
		} else if len(out) == 0 {
			return nil, fbErr
		}
	}
	if len(out) == 0 {
		return nil, ErrNoAvailableRoute
	}
	return out, nil
}

func (r *TenantRouter) streamWithCreds(
	ctx context.Context,
	entries []CredEntry,
	req TurnReq,
	onDelta func(chunk string) error,
) (TurnResult, error) {
	limit := len(entries)
	if limit > 2 {
		limit = 2
	}
	selected := entries[:limit]

	var res TurnResult
	err := r.borrowAndBuildTargets(ctx, selected, 0, make([]routeTarget, 0, limit), func(targets []routeTarget) error {
		var turnErr error
		res, turnErr = executeTurn(ctx, r.client, r.firstTokenSLA, targets, req, onDelta)
		return turnErr
	})
	return res, err
}

func (r *TenantRouter) borrowAndBuildTargets(
	ctx context.Context,
	entries []CredEntry,
	idx int,
	acc []routeTarget,
	run func(targets []routeTarget) error,
) error {
	if idx >= len(entries) {
		return run(acc)
	}
	entry := entries[idx]
	declaredAPI := protocolToLLMAPI(entry.Protocol)
	effAPI, endpoint, err := resolveEndpoint(entry.BaseURL, declaredAPI)
	if err != nil {
		return err
	}
	provider := strings.TrimSpace(entry.Name)
	if provider == "" {
		provider = entry.Protocol
	}
	buildTarget := func(secret []byte) routeTarget {
		headers := buildAuthHeaders(entry.AuthScheme, entry.AuthHeader, secret)
		if effAPI == apiAnthropicMessages {
			if _, ok := headers["anthropic-version"]; !ok {
				headers["anthropic-version"] = anthropicAPIVersion
			}
		}
		return routeTarget{
			meta: RouteMeta{
				Provider: provider,
				Model:    entry.ModelName,
				BaseURL:  entry.BaseURL,
				Backup:   idx > 0,
			},
			api:      effAPI,
			endpoint: endpoint,
			headers:  headers,
		}
	}

	if strings.EqualFold(entry.AuthScheme, AuthSchemeNone) || len(entry.SecretEnc) == 0 {
		target := buildTarget(nil)
		return r.borrowAndBuildTargets(ctx, entries, idx+1, append(acc, target), run)
	}
	if r.opener == nil {
		return ErrSecretOpenerNil
	}
	kind := "cred:" + entry.Category
	return r.opener.BorrowSecret(ctx, entry.TenantID, kind, entry.ManagedBy, entry.ID, entry.DEKWrap, entry.SecretEnc, func(plain []byte) error {
		target := buildTarget(plain)
		defer zeroHeaderMap(target.headers)
		return r.borrowAndBuildTargets(ctx, entries, idx+1, append(acc, target), run)
	})
}

// gateAndOrderCreds enforces the 4-tier governance lock waterfall in Go in addition to SQL:
// Tier 1: explicitCredID (skipped if model_mode == ops_managed && managed_by == tenant)
// Tier 2: managed_by == tenant (only when model_mode == tenant_self), default desc, priority asc
// Tier 3: managed_by == ops, default desc, priority asc.
func gateAndOrderCreds(in []CredEntry, explicitCredID string) []CredEntry {
	if len(in) == 0 {
		return nil
	}
	mode := strings.ToLower(strings.TrimSpace(in[0].ModelMode))
	if mode == "" {
		mode = ModeTenantSelf
	}
	opsLocked := mode == ModeOpsManaged

	var tier1 []CredEntry
	var tier2 []CredEntry
	var tier3 []CredEntry

	for _, e := range in {
		managed := strings.ToLower(strings.TrimSpace(e.ManagedBy))
		if opsLocked && managed == ManagedByTenant {
			continue
		}
		if explicitCredID != "" && e.ID == explicitCredID {
			tier1 = append(tier1, e)
			continue
		}
		if managed == ManagedByOps {
			tier3 = append(tier3, e)
		} else if !opsLocked {
			tier2 = append(tier2, e)
		}
	}

	sortCredSlice(tier2)
	sortCredSlice(tier3)

	out := make([]CredEntry, 0, len(tier1)+len(tier2)+len(tier3))
	out = append(out, tier1...)
	out = append(out, tier2...)
	out = append(out, tier3...)
	return out
}

func sortCredSlice(items []CredEntry) {
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].IsDefault != items[j].IsDefault {
			return items[i].IsDefault
		}
		if items[i].Priority != items[j].Priority {
			return items[i].Priority < items[j].Priority
		}
		return items[i].ID < items[j].ID
	})
}

func protocolToLLMAPI(protocol string) string {
	switch strings.ToLower(strings.TrimSpace(protocol)) {
	case ProtocolAnthropicCompat, apiAnthropicMessages:
		return apiAnthropicMessages
	case apiOpenAIResponses:
		return apiOpenAIResponses
	default:
		return apiOpenAICompletions
	}
}

func buildAuthHeaders(authScheme, authHeader string, secret []byte) map[string]string {
	headers := make(map[string]string, 2)
	scheme := strings.ToLower(strings.TrimSpace(authScheme))
	if scheme == "" {
		scheme = AuthSchemeBearer
	}
	if scheme == AuthSchemeNone || len(secret) == 0 {
		return headers
	}
	hdrName := strings.TrimSpace(authHeader)
	if hdrName == "" {
		hdrName = "Authorization"
	}
	raw := strings.TrimSpace(string(secret))
	if raw == "" {
		return headers
	}
	switch scheme {
	case AuthSchemeHeader:
		headers[hdrName] = raw
	case AuthSchemeAKSKJSON:
		var kv map[string]string
		if err := json.Unmarshal(secret, &kv); err == nil {
			for k, v := range kv {
				if strings.TrimSpace(k) != "" && strings.TrimSpace(v) != "" {
					headers[k] = v
				}
			}
			return headers
		}
		headers[hdrName] = "Bearer " + raw
	default:
		if strings.EqualFold(hdrName, "x-api-key") {
			headers[hdrName] = raw
		} else {
			headers[hdrName] = "Bearer " + raw
		}
	}
	return headers
}

func zeroHeaderMap(m map[string]string) {
	clear(m)
}

func tenantIDFromCtx(ctx context.Context, edition string) string {
	if id, err := tenant.ResolveID(ctx, tenant.ModeCloud); err == nil && strings.TrimSpace(id) != "" {
		return strings.TrimSpace(id)
	}
	if strings.EqualFold(strings.TrimSpace(edition), string(tenant.ModeOnPrem)) {
		return tenant.LocalID
	}
	return ""
}

func cloneCredEntries(in []CredEntry) []CredEntry {
	if len(in) == 0 {
		return nil
	}
	out := make([]CredEntry, len(in))
	copy(out, in)
	return out
}
