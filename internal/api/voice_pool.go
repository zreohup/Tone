package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	DefaultVoiceTicketTTL = 60 * time.Second
	DefaultVoiceSlotTTL   = 120 * time.Second
)

var (
	ErrVoiceTicketInvalid  = errors.New("api: invalid or replayed voice ticket")
	ErrVoiceTicketExpired  = errors.New("api: voice ticket expired")
	ErrVoiceTicketMismatch = errors.New("api: voice ticket tenant or call mismatch")
	ErrVoicePoolExhausted  = errors.New("api: all realtime voice tiers exhausted")
)

// ProviderTier defines a realtime voice provider tier and its cluster concurrency cap.
// Capacity <= 0 denotes an unbounded local fallback tier (e.g. local_cascade).
type ProviderTier struct {
	Kind     string
	Capacity int
	Priority int
}

// DefaultProviderTiers returns the canonical Wave 5 multi-tier realtime voice spillover order.
func DefaultProviderTiers() []ProviderTier {
	return []ProviderTier{
		{Kind: "moss_live", Capacity: 3, Priority: 1},
		{Kind: "doubao_rt", Capacity: 64, Priority: 2},
		{Kind: "bailian_rt", Capacity: 64, Priority: 3},
		{Kind: "local_cascade", Capacity: 0, Priority: 4},
	}
}

// SlotLease represents an active concurrency lease on a realtime voice provider tier.
type SlotLease struct {
	Provider   string    `json:"provider"`
	CallID     string    `json:"call_id"`
	TenantID   string    `json:"tenant_id"`
	AcquiredAt time.Time `json:"acquired_at"`
	ExpiresAt  time.Time `json:"expires_at"`
}

// CallTicket is a single-use, anti-replay, tenant+call-bound realtime voice session ticket.
type CallTicket struct {
	Ticket    string    `json:"ticket"`
	TenantID  string    `json:"tenant_id"`
	CallID    string    `json:"call_id"`
	UserID    string    `json:"user_id"`
	JTI       string    `json:"jti"`
	ExpiresAt time.Time `json:"expires_at"`
}

// LiveProfile carries ephemeral server-dispatched realtime voice configuration.
// Callers MUST invoke Clear() via defer to zeroize sensitive credentials and prompts.
type LiveProfile struct {
	DriverKind     string           `json:"driver_kind"`
	EndpointURL    string           `json:"endpoint_url"`
	Model          string           `json:"model"`
	EphemeralAuth  []byte           `json:"ephemeral_auth"`
	SystemPrompt   []byte           `json:"system_prompt"`
	VoiceID        string           `json:"voice_id"`
	Scenario       string           `json:"scenario"`
	ReplyLanguage  string           `json:"reply_language,omitempty"`
	IdleTimeoutSec int              `json:"idle_timeout_sec"`
	DeliveryLeadMS int              `json:"delivery_lead_ms,omitempty"`
	StrictCascade  bool             `json:"strict_cascade,omitempty"`
	GuardRules     []string         `json:"guard_rules,omitempty"`
	Tools          []map[string]any `json:"tools,omitempty"`
	ExpiresAt      time.Time        `json:"expires_at"`
}

// Clear zeroizes all sensitive credential and prompt byte slices in memory.
func (p *LiveProfile) Clear() {
	if p == nil {
		return
	}
	if len(p.EphemeralAuth) > 0 {
		clear(p.EphemeralAuth)
		p.EphemeralAuth = nil
	}
	if len(p.SystemPrompt) > 0 {
		clear(p.SystemPrompt)
		p.SystemPrompt = nil
	}
}

// VoiceProviderConfig holds server-side upstream realtime voice provider settings loaded from env/config.
// Zero third-party domains or API keys are hardcoded in Go source.
type VoiceProviderConfig struct {
	Kind           string            `json:"kind"`
	UpstreamURL    string            `json:"upstream_url"`
	Model          string            `json:"model,omitempty"`
	APIKey         []byte            `json:"-"`
	Headers        map[string]string `json:"headers,omitempty"`
	VoiceID        string            `json:"voice_id,omitempty"`
	Scenario       string            `json:"scenario,omitempty"`
	ReplyLanguage  string            `json:"reply_language,omitempty"`
	IdleTimeoutSec int               `json:"idle_timeout_sec,omitempty"`
	DeliveryLeadMS int               `json:"delivery_lead_ms,omitempty"`
	SystemPrompt   []byte            `json:"-"`
	GuardRules     []string          `json:"guard_rules,omitempty"`
	Tools          []map[string]any  `json:"tools,omitempty"`
	StrictCascade  bool              `json:"strict_cascade,omitempty"`
}

// Clear zeroizes sensitive upstream key and prompt buffers on a provider config copy.
func (c *VoiceProviderConfig) Clear() {
	if c == nil {
		return
	}
	if len(c.APIKey) > 0 {
		clear(c.APIKey)
		c.APIKey = nil
	}
	if len(c.SystemPrompt) > 0 {
		clear(c.SystemPrompt)
		c.SystemPrompt = nil
	}
}

func cloneVoiceProviderConfig(in VoiceProviderConfig) VoiceProviderConfig {
	out := in
	if len(in.APIKey) > 0 {
		out.APIKey = append([]byte(nil), in.APIKey...)
	}
	if len(in.SystemPrompt) > 0 {
		out.SystemPrompt = append([]byte(nil), in.SystemPrompt...)
	}
	if len(in.Headers) > 0 {
		out.Headers = make(map[string]string, len(in.Headers))
		for k, val := range in.Headers {
			out.Headers[k] = val
		}
	}
	if len(in.GuardRules) > 0 {
		out.GuardRules = append([]string(nil), in.GuardRules...)
	}
	if len(in.Tools) > 0 {
		out.Tools = append([]map[string]any(nil), in.Tools...)
	}
	return out
}

// VoiceVault stores server-only upstream voice provider configs and tenant scoped keys in memory.
type VoiceVault struct {
	mu               sync.RWMutex
	providers        map[string]VoiceProviderConfig
	tenantScopedKeys map[string]string
}

// NewVoiceVault creates an empty in-memory VoiceVault.
func NewVoiceVault() *VoiceVault {
	return &VoiceVault{
		providers:        make(map[string]VoiceProviderConfig),
		tenantScopedKeys: make(map[string]string),
	}
}

// LoadVoiceVaultFromEnv populates a VoiceVault from TONE_VOICE_VAULT_JSON and TONE_TENANT_SCOPED_KEYS.
func LoadVoiceVaultFromEnv() *VoiceVault {
	vv := NewVoiceVault()
	if raw := strings.TrimSpace(os.Getenv("TONE_VOICE_VAULT_JSON")); raw != "" {
		type envProv struct {
			Kind           string            `json:"kind"`
			UpstreamURL    string            `json:"upstream_url"`
			Model          string            `json:"model"`
			APIKey         string            `json:"api_key"`
			Headers        map[string]string `json:"headers"`
			VoiceID        string            `json:"voice_id"`
			Scenario       string            `json:"scenario"`
			ReplyLanguage  string            `json:"reply_language"`
			IdleTimeoutSec int               `json:"idle_timeout_sec"`
			DeliveryLeadMS int               `json:"delivery_lead_ms"`
			SystemPrompt   string            `json:"system_prompt"`
			GuardRules     []string          `json:"guard_rules"`
			Tools          []map[string]any  `json:"tools"`
			StrictCascade  bool              `json:"strict_cascade"`
		}
		var list []envProv
		if err := json.Unmarshal([]byte(raw), &list); err == nil {
			for _, p := range list {
				if strings.TrimSpace(p.Kind) == "" {
					continue
				}
				vv.SetProvider(VoiceProviderConfig{
					Kind:           strings.TrimSpace(p.Kind),
					UpstreamURL:    strings.TrimSpace(p.UpstreamURL),
					Model:          strings.TrimSpace(p.Model),
					APIKey:         []byte(strings.TrimSpace(p.APIKey)),
					Headers:        p.Headers,
					VoiceID:        strings.TrimSpace(p.VoiceID),
					Scenario:       strings.TrimSpace(p.Scenario),
					ReplyLanguage:  strings.TrimSpace(p.ReplyLanguage),
					IdleTimeoutSec: p.IdleTimeoutSec,
					DeliveryLeadMS: p.DeliveryLeadMS,
					SystemPrompt:   []byte(p.SystemPrompt),
					GuardRules:     p.GuardRules,
					Tools:          p.Tools,
					StrictCascade:  p.StrictCascade,
				})
			}
		}
	}
	if rawKeys := strings.TrimSpace(os.Getenv("TONE_TENANT_SCOPED_KEYS")); rawKeys != "" {
		var m map[string]string
		if err := json.Unmarshal([]byte(rawKeys), &m); err == nil {
			for tid, key := range m {
				vv.SetTenantKey(tid, key)
			}
		} else {
			for _, part := range strings.Split(rawKeys, ",") {
				kv := strings.SplitN(strings.TrimSpace(part), "=", 2)
				if len(kv) == 2 {
					vv.SetTenantKey(kv[0], kv[1])
				}
			}
		}
	}
	return vv
}

// SetProvider registers or updates an upstream voice provider in server memory.
func (v *VoiceVault) SetProvider(cfg VoiceProviderConfig) {
	if v == nil || strings.TrimSpace(cfg.Kind) == "" {
		return
	}
	v.mu.Lock()
	v.providers[strings.TrimSpace(cfg.Kind)] = cloneVoiceProviderConfig(cfg)
	v.mu.Unlock()
}

// GetProvider returns a deep copy of the configured upstream voice provider.
func (v *VoiceVault) GetProvider(kind string) (VoiceProviderConfig, bool) {
	if v == nil {
		return VoiceProviderConfig{}, false
	}
	v.mu.RLock()
	cfg, ok := v.providers[strings.TrimSpace(kind)]
	v.mu.RUnlock()
	if !ok {
		return VoiceProviderConfig{}, false
	}
	return cloneVoiceProviderConfig(cfg), true
}

// FirstProvider returns any configured upstream provider as a fallback when no specific tier matches.
func (v *VoiceVault) FirstProvider() (VoiceProviderConfig, bool) {
	if v == nil {
		return VoiceProviderConfig{}, false
	}
	v.mu.RLock()
	defer v.mu.RUnlock()
	for _, cfg := range v.providers {
		return cloneVoiceProviderConfig(cfg), true
	}
	return VoiceProviderConfig{}, false
}

// SetTenantKey binds a tenant-scoped dispatch credential in memory.
func (v *VoiceVault) SetTenantKey(tenantID, scopedKey string) {
	tid := strings.TrimSpace(tenantID)
	key := strings.TrimSpace(scopedKey)
	if v == nil || tid == "" || key == "" {
		return
	}
	v.mu.Lock()
	v.tenantScopedKeys[tid] = key
	v.mu.Unlock()
}

// VerifyTenantKey validates a tenant scoped credential in constant time.
func (v *VoiceVault) VerifyTenantKey(tenantID, scopedKey string) bool {
	if v == nil {
		return false
	}
	tid := strings.TrimSpace(tenantID)
	got := strings.TrimSpace(scopedKey)
	if tid == "" || got == "" {
		return false
	}
	v.mu.RLock()
	want := v.tenantScopedKeys[tid]
	v.mu.RUnlock()
	if want == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

// Clear zeroizes all stored upstream API keys and prompts in memory.
func (v *VoiceVault) Clear() {
	if v == nil {
		return
	}
	v.mu.Lock()
	for k, cfg := range v.providers {
		cfg.Clear()
		delete(v.providers, k)
	}
	for k := range v.tenantScopedKeys {
		delete(v.tenantScopedKeys, k)
	}
	v.mu.Unlock()
}

const luaAcquireVoiceSlot = `
local poolKey = KEYS[1]
local member = ARGV[1]
local nowMS = tonumber(ARGV[2])
local expMS = tonumber(ARGV[3])
local cap = tonumber(ARGV[4])

redis.call('ZREMRANGEBYSCORE', poolKey, '-inf', nowMS - 1)
local existing = redis.call('ZSCORE', poolKey, member)
if existing then
	redis.call('ZADD', poolKey, expMS, member)
	return 1
end
local cnt = redis.call('ZCARD', poolKey)
if cnt < cap then
	redis.call('ZADD', poolKey, expMS, member)
	return 1
end
return 0
`

const luaConsumeVoiceTicket = `
local val = redis.call('GET', KEYS[1])
if not val then
	return nil
end
redis.call('DEL', KEYS[1])
return val
`

// VoicePool manages Redis-backed concurrency slot leases and single-use anti-replay call tickets.
type VoicePool struct {
	kv       KVStore
	tiers    []ProviderTier
	nowFn    func() time.Time
	mu       sync.Mutex // used only for MemKV fallback when Redis Lua is unavailable
	requests atomic.Int64
	errors   atomic.Int64
}

// NewVoicePool creates a VoicePool backed by kv (or MemKV when kv is nil).
func NewVoicePool(kv KVStore, tiers ...ProviderTier) *VoicePool {
	if kv == nil {
		kv = NewMemKV(time.Now)
	}
	resolved := append([]ProviderTier(nil), tiers...)
	if len(resolved) == 0 {
		resolved = DefaultProviderTiers()
	}
	sort.SliceStable(resolved, func(i, j int) bool {
		return resolved[i].Priority < resolved[j].Priority
	})
	return &VoicePool{
		kv:    kv,
		tiers: resolved,
		nowFn: time.Now,
	}
}

// SetNow overrides the clock function for deterministic testing.
func (vp *VoicePool) SetNow(nowFn func() time.Time) {
	if nowFn != nil {
		vp.nowFn = nowFn
	}
}

// RecordRequest records a runtime voice gateway/relay outcome for health telemetry.
func (vp *VoicePool) RecordRequest(ok bool) {
	if vp == nil {
		return
	}
	vp.requests.Add(1)
	if !ok {
		vp.errors.Add(1)
	}
}

// Stats returns lock-free total request and error counters for VoicePool runtime calls.
func (vp *VoicePool) Stats() (requests int64, errs int64) {
	if vp == nil {
		return 0, 0
	}
	return vp.requests.Load(), vp.errors.Load()
}

func (vp *VoicePool) useRedisLua() bool {
	_, ok := vp.kv.(*RedisClient)
	return ok
}

func (vp *VoicePool) orderedTiers(preferred []string) []ProviderTier {
	if len(preferred) == 0 {
		return vp.tiers
	}
	out := make([]ProviderTier, 0, len(vp.tiers))
	seen := make(map[string]bool, len(vp.tiers))
	for _, want := range preferred {
		clean := strings.TrimSpace(want)
		for _, t := range vp.tiers {
			if t.Kind == clean && !seen[t.Kind] {
				out = append(out, t)
				seen[t.Kind] = true
			}
		}
	}
	for _, t := range vp.tiers {
		if !seen[t.Kind] {
			out = append(out, t)
			seen[t.Kind] = true
		}
	}
	return out
}

// AcquireSlot atomically claims a concurrency lease on the highest-priority available provider tier,
// spilling over to the next tier in milliseconds when a tier reaches capacity.
func (vp *VoicePool) AcquireSlot(ctx context.Context, tenantID, callID string, ttl time.Duration, preferred ...string) (SlotLease, error) {
	tid := strings.TrimSpace(tenantID)
	cid := strings.TrimSpace(callID)
	if tid == "" || cid == "" {
		return SlotLease{}, errors.New("api: tenant_id and call_id required for voice slot")
	}
	if ttl <= 0 {
		ttl = DefaultVoiceSlotTTL
	}
	now := vp.nowFn().UTC()
	exp := now.Add(ttl)
	nowMS := now.UnixMilli()
	expMS := exp.UnixMilli()
	member := tid + ":" + cid

	for _, tier := range vp.orderedTiers(preferred) {
		if tier.Capacity <= 0 {
			return SlotLease{
				Provider:   tier.Kind,
				CallID:     cid,
				TenantID:   tid,
				AcquiredAt: now,
				ExpiresAt:  exp,
			}, nil
		}
		poolKey := "tone:vpool:" + tier.Kind
		ok, err := vp.tryAcquireTier(ctx, poolKey, member, nowMS, expMS, tier.Capacity)
		if err != nil {
			return SlotLease{}, err
		}
		if ok {
			return SlotLease{
				Provider:   tier.Kind,
				CallID:     cid,
				TenantID:   tid,
				AcquiredAt: now,
				ExpiresAt:  exp,
			}, nil
		}
	}
	return SlotLease{}, ErrVoicePoolExhausted
}

func (vp *VoicePool) tryAcquireTier(ctx context.Context, poolKey, member string, nowMS, expMS int64, capLimit int) (bool, error) {
	if vp.useRedisLua() {
		raw, err := vp.kv.Eval(ctx, luaAcquireVoiceSlot, []string{poolKey}, member, nowMS, expMS, capLimit)
		if err != nil {
			return false, err
		}
		n, _ := raw.(int64)
		return n == 1, nil
	}

	vp.mu.Lock()
	defer vp.mu.Unlock()
	if err := vp.kv.ZRemRangeByScore(ctx, poolKey, -1e18, float64(nowMS-1)); err != nil {
		return false, err
	}
	members, err := vp.kv.ZRangeWithScores(ctx, poolKey)
	if err != nil {
		return false, err
	}
	for _, m := range members {
		if m.Member == member {
			if aErr := vp.kv.ZAdd(ctx, poolKey, member, float64(expMS)); aErr != nil {
				return false, aErr
			}
			return true, nil
		}
	}
	if len(members) >= capLimit {
		return false, nil
	}
	if err := vp.kv.ZAdd(ctx, poolKey, member, float64(expMS)); err != nil {
		return false, err
	}
	return true, nil
}

// RenewSlot extends an active SlotLease expiration.
func (vp *VoicePool) RenewSlot(ctx context.Context, lease SlotLease, ttl time.Duration) (SlotLease, error) {
	if strings.TrimSpace(lease.Provider) == "" || strings.TrimSpace(lease.TenantID) == "" || strings.TrimSpace(lease.CallID) == "" {
		return SlotLease{}, errors.New("api: invalid slot lease")
	}
	if ttl <= 0 {
		ttl = DefaultVoiceSlotTTL
	}
	now := vp.nowFn().UTC()
	exp := now.Add(ttl)
	poolKey := "tone:vpool:" + lease.Provider
	member := lease.TenantID + ":" + lease.CallID
	if err := vp.kv.ZAdd(ctx, poolKey, member, float64(exp.UnixMilli())); err != nil {
		return SlotLease{}, err
	}
	lease.ExpiresAt = exp
	return lease, nil
}

// ReleaseSlot immediately releases an active SlotLease back to the pool.
func (vp *VoicePool) ReleaseSlot(ctx context.Context, lease SlotLease) error {
	if strings.TrimSpace(lease.Provider) == "" || strings.TrimSpace(lease.TenantID) == "" || strings.TrimSpace(lease.CallID) == "" {
		return nil
	}
	poolKey := "tone:vpool:" + lease.Provider
	member := lease.TenantID + ":" + lease.CallID
	return vp.kv.ZRem(ctx, poolKey, member)
}

type storedVoiceTicket struct {
	TenantID    string `json:"tenant_id"`
	CallID      string `json:"call_id"`
	UserID      string `json:"user_id"`
	JTI         string `json:"jti"`
	ExpiresAtMS int64  `json:"expires_at_ms"`
}

// IssueCallTicket mints a single-use, short-lived, tenant+call-bound vct_ ticket
// and stores only its SHA-256 digest in Redis via SET NX PX.
func (vp *VoicePool) IssueCallTicket(ctx context.Context, tenantID, callID, userID string, ttl time.Duration) (CallTicket, error) {
	tid := strings.TrimSpace(tenantID)
	cid := strings.TrimSpace(callID)
	uid := strings.TrimSpace(userID)
	if tid == "" || cid == "" {
		return CallTicket{}, errors.New("api: tenant_id and call_id required for voice ticket")
	}
	if ttl <= 0 {
		ttl = DefaultVoiceTicketTTL
	}
	var rnd [32]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return CallTicket{}, err
	}
	var jtiBuf [8]byte
	if _, err := rand.Read(jtiBuf[:]); err != nil {
		return CallTicket{}, err
	}
	rawTicket := "vct_" + hex.EncodeToString(rnd[:])
	jti := "jti_" + hex.EncodeToString(jtiBuf[:])
	now := vp.nowFn().UTC()
	exp := now.Add(ttl)

	payload, err := json.Marshal(storedVoiceTicket{
		TenantID:    tid,
		CallID:      cid,
		UserID:      uid,
		JTI:         jti,
		ExpiresAtMS: exp.UnixMilli(),
	})
	if err != nil {
		return CallTicket{}, err
	}
	sum := sha256.Sum256([]byte(rawTicket))
	key := "tone:vticket:" + hex.EncodeToString(sum[:])
	ok, err := vp.kv.SetNX(ctx, key, string(payload), ttl)
	if err != nil {
		return CallTicket{}, err
	}
	if !ok {
		return CallTicket{}, errors.New("api: voice ticket collision")
	}
	return CallTicket{
		Ticket:    rawTicket,
		TenantID:  tid,
		CallID:    cid,
		UserID:    uid,
		JTI:       jti,
		ExpiresAt: exp,
	}, nil
}

// ConsumeCallTicket atomically validates and deletes a single-use vct_ ticket (fail-closed on replay/expiry/mismatch).
func (vp *VoicePool) ConsumeCallTicket(ctx context.Context, tenantID, callID, rawTicket string) (CallTicket, error) {
	tid := strings.TrimSpace(tenantID)
	cid := strings.TrimSpace(callID)
	tok := strings.TrimSpace(rawTicket)
	if tid == "" || cid == "" || !strings.HasPrefix(tok, "vct_") {
		return CallTicket{}, ErrVoiceTicketInvalid
	}
	sum := sha256.Sum256([]byte(tok))
	key := "tone:vticket:" + hex.EncodeToString(sum[:])

	var rawVal string
	if vp.useRedisLua() {
		res, err := vp.kv.Eval(ctx, luaConsumeVoiceTicket, []string{key})
		if err != nil {
			return CallTicket{}, err
		}
		s, ok := res.(string)
		if !ok || s == "" {
			return CallTicket{}, ErrVoiceTicketInvalid
		}
		rawVal = s
	} else {
		vp.mu.Lock()
		v, ok, err := vp.kv.Get(ctx, key)
		if err == nil && ok {
			_ = vp.kv.Del(ctx, key)
		}
		vp.mu.Unlock()
		if err != nil {
			return CallTicket{}, err
		}
		if !ok || v == "" {
			return CallTicket{}, ErrVoiceTicketInvalid
		}
		rawVal = v
	}

	var stored storedVoiceTicket
	if err := json.Unmarshal([]byte(rawVal), &stored); err != nil {
		return CallTicket{}, ErrVoiceTicketInvalid
	}
	if vp.nowFn().UTC().UnixMilli() >= stored.ExpiresAtMS {
		return CallTicket{}, ErrVoiceTicketExpired
	}
	if subtle.ConstantTimeCompare([]byte(stored.TenantID), []byte(tid)) != 1 ||
		subtle.ConstantTimeCompare([]byte(stored.CallID), []byte(cid)) != 1 {
		return CallTicket{}, ErrVoiceTicketMismatch
	}
	return CallTicket{
		TenantID:  stored.TenantID,
		CallID:    stored.CallID,
		UserID:    stored.UserID,
		JTI:       stored.JTI,
		ExpiresAt: time.UnixMilli(stored.ExpiresAtMS).UTC(),
	}, nil
}

// VoiceDispatchClient fetches ephemeral server-side LiveProfiles from PLATFORM_GATEWAY_URL.
type VoiceDispatchClient struct {
	gatewayURL string
	httpClient *http.Client
	requests   atomic.Int64
	errors     atomic.Int64
}

// NewVoiceDispatchClient constructs a control-plane realtime voice dispatch client.
func NewVoiceDispatchClient(gatewayURL string, httpClient *http.Client) *VoiceDispatchClient {
	cli := httpClient
	if cli == nil {
		cli = &http.Client{Timeout: 5 * time.Second}
	}
	return &VoiceDispatchClient{
		gatewayURL: strings.TrimRight(strings.TrimSpace(gatewayURL), "/"),
		httpClient: cli,
	}
}

// Stats returns lock-free total request and error counters for VoiceDispatchClient.
func (c *VoiceDispatchClient) Stats() (requests int64, errs int64) {
	if c == nil {
		return 0, 0
	}
	return c.requests.Load(), c.errors.Load()
}

// Dispatch requests an ephemeral LiveProfile from POST <gatewayURL>/v1/voice/dispatch.
func (c *VoiceDispatchClient) Dispatch(ctx context.Context, tenantID, callID, tenantKey, providerHint string) (*LiveProfile, error) {
	if c == nil || c.gatewayURL == "" {
		return nil, errors.New("api: platform gateway url not configured")
	}
	c.requests.Add(1)
	reqBody, err := json.Marshal(map[string]any{
		"tenant_id":     strings.TrimSpace(tenantID),
		"call_id":       strings.TrimSpace(callID),
		"provider_hint": strings.TrimSpace(providerHint),
	})
	if err != nil {
		c.errors.Add(1)
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.gatewayURL+"/v1/voice/dispatch", bytes.NewReader(reqBody))
	if err != nil {
		c.errors.Add(1)
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Tenant-ID", strings.TrimSpace(tenantID))
	if strings.TrimSpace(tenantKey) != "" {
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(tenantKey))
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		c.errors.Add(1)
		return nil, err
	}
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	closeErr := resp.Body.Close()
	if readErr != nil {
		c.errors.Add(1)
		return nil, readErr
	}
	if closeErr != nil {
		c.errors.Add(1)
		return nil, closeErr
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		c.errors.Add(1)
		return nil, fmt.Errorf("api: voice dispatch http=%d body=%s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}

	var wire struct {
		DriverKind     string           `json:"driver_kind"`
		EndpointURL    string           `json:"endpoint_url"`
		Model          string           `json:"model"`
		EphemeralAuth  string           `json:"ephemeral_auth"`
		SystemPrompt   string           `json:"system_prompt"`
		VoiceID        string           `json:"voice_id"`
		Scenario       string           `json:"scenario"`
		ReplyLanguage  string           `json:"reply_language"`
		IdleTimeoutSec int              `json:"idle_timeout_sec"`
		DeliveryLeadMS int              `json:"delivery_lead_ms"`
		StrictCascade  bool             `json:"strict_cascade"`
		GuardRules     []string         `json:"guard_rules"`
		Tools          []map[string]any `json:"tools"`
		ExpiresAt      time.Time        `json:"expires_at"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		c.errors.Add(1)
		return nil, fmt.Errorf("api: decode voice dispatch profile: %w", err)
	}
	return &LiveProfile{
		DriverKind:     wire.DriverKind,
		EndpointURL:    wire.EndpointURL,
		Model:          wire.Model,
		EphemeralAuth:  []byte(wire.EphemeralAuth),
		SystemPrompt:   []byte(wire.SystemPrompt),
		VoiceID:        wire.VoiceID,
		Scenario:       wire.Scenario,
		ReplyLanguage:  wire.ReplyLanguage,
		IdleTimeoutSec: wire.IdleTimeoutSec,
		DeliveryLeadMS: wire.DeliveryLeadMS,
		StrictCascade:  wire.StrictCascade,
		GuardRules:     wire.GuardRules,
		Tools:          wire.Tools,
		ExpiresAt:      wire.ExpiresAt,
	}, nil
}
