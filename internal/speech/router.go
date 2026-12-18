package speech

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"tone/internal/llm"
	"tone/internal/seal"
)

const (
	CategoryRealtime = "realtime"
	CategoryASR      = "asr"
	CategoryTTS      = "tts"

	ManagedByOps    = "ops"
	ManagedByTenant = "tenant"

	ModeOpsManaged = "ops_managed"
	ModeTenantSelf = "tenant_self"

	AuthSchemeNone     = "none"
	AuthSchemeBearer   = "bearer"
	AuthSchemeHeader   = "header"
	AuthSchemeAKSKJSON = "aksk_json"

	ProtocolLocalTTS    = "local_tts"
	ProtocolLocalQwen3  = "local_qwen3"
	ProtocolLocalMOSS   = "local_moss"
	ProtocolLocalMing   = "local_ming"
	ProtocolLocalVoxCPM = "local_voxcpm"
	ProtocolOpenAITTS   = "openai_tts"
	ProtocolMiniMaxTTS  = "minimax_tts"

	defaultSpeechCacheTTL = 5 * time.Minute
)

var (
	ErrNoSpeechCreds      = errors.New("speech: no tenant speech credentials and global fallback disabled")
	ErrOpenerMissing      = errors.New("speech: secret opener required for authenticated credential")
	ErrOnPremCloudBlocked = errors.New("speech: cloud realtime protocol blocked in onprem edition")
)

// SpeechCred represents an encrypted realtime/asr/tts credential envelope resolved from PG.
type SpeechCred struct {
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

// SpeechCredResolver resolves ordered encrypted speech credentials for a tenant and category.
type SpeechCredResolver interface {
	ResolveSpeechCreds(ctx context.Context, tenantID, category, explicitCredID string) ([]SpeechCred, bool, error)
}

// SpeechSecretOpener transiently unseals a credential secret for the duration of fn.
type SpeechSecretOpener interface {
	BorrowSecret(ctx context.Context, tenantID, kind, managedBy, recordID string, dekWrap, cipher []byte, fn func(plain []byte) error) error
}

type speechCacheKey struct {
	tenantID string
	category string
	credID   string
}

type speechCacheVal struct {
	entries       []SpeechCred
	allowFallback bool
	fetchedAt     time.Time
}

// TenantSpeechRouter resolves 4-tier governance-locked realtime, ASR, and TTS endpoints
// with tone_cred_epoch hot invalidation and transient secret borrowing.
type TenantSpeechRouter struct {
	edition     string
	netPolicy   seal.NetPolicy
	live        *LiveRouter
	resolver    SpeechCredResolver
	opener      SpeechSecretOpener
	httpClient  *http.Client
	fallbackASR *AsrServeClient
	fallbackTTS *CosyVoiceClient
	cacheTTL    time.Duration

	mu    sync.RWMutex
	cache map[speechCacheKey]speechCacheVal
}

// NewTenantSpeechRouter constructs a multi-tenant speech router for realtime, ASR, and TTS channels.
func NewTenantSpeechRouter(
	edition string,
	resolver SpeechCredResolver,
	opener SpeechSecretOpener,
	httpClient *http.Client,
	fallbackASR *AsrServeClient,
	fallbackTTS *CosyVoiceClient,
) *TenantSpeechRouter {
	ed := strings.ToLower(strings.TrimSpace(edition))
	return &TenantSpeechRouter{
		edition:     ed,
		netPolicy:   seal.DefaultNetPolicy(ed),
		live:        NewLiveRouter(ed),
		resolver:    resolver,
		opener:      opener,
		httpClient:  httpClient,
		fallbackASR: fallbackASR,
		fallbackTTS: fallbackTTS,
		cacheTTL:    defaultSpeechCacheTTL,
		cache:       make(map[speechCacheKey]speechCacheVal),
	}
}

// LiveRouter returns the underlying LiveRouter so callers can register custom drivers or KB hooks.
func (r *TenantSpeechRouter) LiveRouter() *LiveRouter {
	if r == nil {
		return nil
	}
	return r.live
}

// InvalidateTenant evicts cached encrypted speech credentials for tenantID on tone_cred_epoch notify.
func (r *TenantSpeechRouter) InvalidateTenant(tenantID string) {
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

// InvalidateAll clears all cached encrypted speech credential envelopes.
func (r *TenantSpeechRouter) InvalidateAll() {
	if r == nil {
		return
	}
	r.mu.Lock()
	clear(r.cache)
	r.mu.Unlock()
}

// ResolveChain returns the governance-gated ordered speech credential list and fallback flag.
func (r *TenantSpeechRouter) ResolveChain(ctx context.Context, tenantID, category, explicitCredID string) ([]SpeechCred, bool, error) {
	if r == nil {
		return nil, false, ErrSessionClosed
	}
	tid := strings.TrimSpace(tenantID)
	cat := strings.ToLower(strings.TrimSpace(category))
	cid := strings.TrimSpace(explicitCredID)
	if r.resolver == nil || tid == "" {
		return nil, true, nil
	}

	key := speechCacheKey{tenantID: tid, category: cat, credID: cid}
	now := time.Now()
	r.mu.RLock()
	cached, ok := r.cache[key]
	r.mu.RUnlock()
	if ok && now.Sub(cached.fetchedAt) < r.cacheTTL {
		return cloneSpeechCreds(cached.entries), cached.allowFallback, nil
	}

	raw, allowFallback, err := r.resolver.ResolveSpeechCreds(ctx, tid, cat, cid)
	if err != nil {
		return nil, false, err
	}
	gated := gateAndOrderSpeechCreds(raw, cid)
	if len(raw) > 0 {
		allowFallback = raw[0].AllowGlobalFallback
	}

	r.mu.Lock()
	r.cache[key] = speechCacheVal{
		entries:       cloneSpeechCreds(gated),
		allowFallback: allowFallback,
		fetchedAt:     now,
	}
	r.mu.Unlock()
	return gated, allowFallback, nil
}

func (r *TenantSpeechRouter) isOnPrem() bool {
	if r != nil && r.edition == "onprem" {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(os.Getenv("TONE_NET_MODE")), "onprem")
}

func (r *TenantSpeechRouter) policy() seal.NetPolicy {
	if r.isOnPrem() {
		if r != nil && r.netPolicy.Edition == "onprem" && r.netPolicy.BlockedPorts != nil {
			return r.netPolicy
		}
		return seal.DefaultNetPolicy("onprem")
	}
	if r != nil && r.netPolicy.Edition != "" && r.netPolicy.BlockedPorts != nil {
		return r.netPolicy
	}
	ed := ""
	if r != nil {
		ed = r.edition
	}
	return seal.DefaultNetPolicy(ed)
}

// HasLocalOmni reports whether tenantID has at least one policy-valid local_omni realtime
// credential configured and returns its resolved voice engine mode ("local_omni_native"
// or "local_omni_hybrid").
func (r *TenantSpeechRouter) HasLocalOmni(ctx context.Context, tenantID string) (ok bool, mode string) {
	if r == nil {
		return false, ""
	}
	entries, _, err := r.ResolveChain(ctx, tenantID, CategoryRealtime, "")
	if err != nil || len(entries) == 0 {
		return false, ""
	}
	pol := r.policy()
	for _, entry := range entries {
		if !strings.EqualFold(strings.TrimSpace(entry.Protocol), llm.ProtocolLocalOmni) {
			continue
		}
		if pol.CheckLocalOmniURL(entry.BaseURL) != nil {
			continue
		}
		hasCustomVoice := r.hasTenantTTS(ctx, tenantID)
		omniCfg := ParseLocalOmniExtra(entry.ExtraCfg, entry.BaseURL, hasCustomVoice)
		if omniCfg.VoiceOut == OmniVoiceOutHybridTTS {
			return true, "local_omni_hybrid"
		}
		return true, "local_omni_native"
	}
	return false, ""
}

func (r *TenantSpeechRouter) hasTenantTTS(ctx context.Context, tenantID string) bool {
	entries, _, err := r.ResolveChain(ctx, tenantID, CategoryTTS, "")
	if err != nil || len(entries) == 0 {
		return false
	}
	for _, e := range entries {
		proto := normalizeTTSProtocol(e.Protocol)
		if !IsSupportedTTSProtocol(proto) {
			continue
		}
		if proto == ProtocolMiniMaxTTS && r.isOnPrem() {
			continue
		}
		return true
	}
	return false
}

func (r *TenantSpeechRouter) hasCascadeFallback(ctx context.Context, tenantID string, base LiveConfig) bool {
	hasASR := base.ASR != nil
	if !hasASR {
		if asr, err := r.ResolveASR(ctx, tenantID, ""); err == nil && asr != nil {
			hasASR = true
		}
	}
	hasTTS := base.TTS != nil
	if !hasTTS {
		if clients, err := r.ResolveTTSClients(ctx, tenantID, ""); err == nil && clients.PrimaryProtocol != "" {
			hasTTS = true
		}
	}
	return hasASR && hasTTS
}

// OpenLive dials the tenant's highest-priority available realtime session.
// On EDITION=onprem without StrictCascade, OpenLive allows policy-validated local_omni
// credentials (blocking public cloud realtime protocols) and falls back to local_cascade
// when no local_omni credential is configured or when local_omni dial fails with fallback enabled.
func (r *TenantSpeechRouter) OpenLive(
	ctx context.Context,
	tenantID, explicitCredID string,
	base LiveConfig,
	warm []MemoryTurn,
) (LiveSession, string, error) {
	if r == nil || r.live == nil {
		return nil, "", ErrSessionClosed
	}
	if base.StrictCascade {
		return r.openCascade(ctx, tenantID, base, warm)
	}

	pol := r.policy()
	if r.isOnPrem() {
		entries, allowFallback, err := r.ResolveChain(ctx, tenantID, CategoryRealtime, explicitCredID)
		if err != nil {
			return nil, "", err
		}
		if len(entries) == 0 {
			return r.openCascade(ctx, tenantID, base, warm)
		}

		var lastErr error
		var blockedErr error
		for _, entry := range entries {
			if !strings.EqualFold(strings.TrimSpace(entry.Protocol), llm.ProtocolLocalOmni) {
				blockedErr = fmt.Errorf("%w: %s", ErrOnPremCloudBlocked, entry.Protocol)
				slog.Warn("onprem realtime credential blocked by protocol policy",
					"tenant_id", tenantID, "cred_id", entry.ID, "protocol", entry.Protocol)
				continue
			}
			if uErr := pol.CheckLocalOmniURL(entry.BaseURL); uErr != nil {
				blockedErr = uErr
				slog.Warn("onprem local_omni credential blocked by network policy",
					"tenant_id", tenantID, "cred_id", entry.ID, "err", uErr)
				continue
			}
			sess, kind, dialErr := r.dialLocalOmniEntry(ctx, tenantID, entry, base, warm, pol)
			if dialErr == nil {
				return sess, kind, nil
			}
			lastErr = dialErr
		}

		if allowFallback && strings.TrimSpace(explicitCredID) == "" && r.hasCascadeFallback(ctx, tenantID, base) {
			return r.openCascade(ctx, tenantID, base, warm)
		}
		if lastErr != nil {
			return nil, "", lastErr
		}
		if blockedErr != nil {
			return nil, "", blockedErr
		}
		return r.openCascade(ctx, tenantID, base, warm)
	}

	entries, allowFallback, err := r.ResolveChain(ctx, tenantID, CategoryRealtime, explicitCredID)
	if err != nil {
		return nil, "", err
	}

	var lastErr error
	for _, entry := range entries {
		if strings.EqualFold(strings.TrimSpace(entry.Protocol), llm.ProtocolLocalOmni) {
			if uErr := pol.CheckLocalOmniURL(entry.BaseURL); uErr != nil {
				lastErr = uErr
				continue
			}
			sess, kind, dialErr := r.dialLocalOmniEntry(ctx, tenantID, entry, base, warm, pol)
			if dialErr == nil {
				return sess, kind, nil
			}
			lastErr = dialErr
			continue
		}
		sess, kind, dialErr := r.dialRealtimeEntry(ctx, entry, base, warm)
		if dialErr == nil {
			return sess, kind, nil
		}
		lastErr = dialErr
	}

	if allowFallback {
		return r.openCascade(ctx, tenantID, base, warm)
	}
	if lastErr != nil {
		return nil, "", lastErr
	}
	return nil, "", ErrNoSpeechCreds
}

func (r *TenantSpeechRouter) dialLocalOmniEntry(
	ctx context.Context,
	tenantID string,
	entry SpeechCred,
	base LiveConfig,
	warm []MemoryTurn,
	pol seal.NetPolicy,
) (LiveSession, string, error) {
	existingCfg, hasExisting := LocalOmniConfigFromContext(ctx)
	hasCustomVoice := strings.HasPrefix(strings.TrimSpace(base.VoiceID), "vc_") ||
		(hasExisting && existingCfg.ResolvedVoice != nil) ||
		r.hasTenantTTS(ctx, tenantID)

	omniCfg := ParseLocalOmniExtra(entry.ExtraCfg, entry.BaseURL, hasCustomVoice)
	if hasExisting {
		if omniCfg.SeatName == "" && strings.TrimSpace(existingCfg.SeatName) != "" {
			omniCfg.SeatName = strings.TrimSpace(existingCfg.SeatName)
		}
		if omniCfg.Dialect == "" && strings.TrimSpace(existingCfg.Dialect) != "" {
			omniCfg.Dialect = strings.TrimSpace(existingCfg.Dialect)
		}
		if omniCfg.ResolvedVoice == nil && existingCfg.ResolvedVoice != nil {
			cp := *existingCfg.ResolvedVoice
			omniCfg.ResolvedVoice = &cp
		}
		if existingCfg.SilenceMS > 0 && (entry.ExtraCfg == nil || entry.ExtraCfg["silence_ms"] == nil) {
			omniCfg.SilenceMS = existingCfg.SilenceMS
		}
		if existingCfg.BargeMS > 0 && (entry.ExtraCfg == nil || entry.ExtraCfg["barge_ms"] == nil) {
			omniCfg.BargeMS = existingCfg.BargeMS
		}
	}

	omniCfg.Dialer = pol.SafeLocalOmniDialer(10 * time.Second)
	omniCfg.HTTPClient = pol.SafeLocalOmniClient(30 * time.Second)

	callCtx := ctx
	if omniCfg.VoiceOut == OmniVoiceOutHybridTTS {
		if clients, err := r.ResolveTTSClients(callCtx, tenantID, ""); err == nil {
			callCtx = WithTTSClients(callCtx, clients)
			if base.TTS == nil && clients.Cosy != nil {
				base.TTS = clients.Cosy
			}
		} else {
			callCtx = WithTTSClients(callCtx, ResolvedTTSClients{
				Edition:      r.edition,
				HTTPClient:   r.httpClient,
				SecretOpener: r.opener,
			})
		}
	}
	callCtx = WithLocalOmniConfig(callCtx, omniCfg)

	omniEntry := entry
	omniEntry.Protocol = DriverLocalOmni
	return r.dialRealtimeEntry(callCtx, omniEntry, base, warm)
}

func (r *TenantSpeechRouter) dialRealtimeEntry(
	ctx context.Context,
	entry SpeechCred,
	base LiveConfig,
	warm []MemoryTurn,
) (LiveSession, string, error) {
	cfg := base
	cfg.TenantID = entry.TenantID
	cfg.DriverKind = entry.Protocol
	cfg.EndpointURL = entry.BaseURL
	if strings.TrimSpace(entry.ModelName) != "" {
		cfg.Model = entry.ModelName
	}

	dialWith := func(plain []byte) (LiveSession, string, error) {
		defer cfg.Clear()
		applySpeechAuth(&cfg, entry.AuthScheme, entry.AuthHeader, plain)
		return r.live.Open(ctx, []LiveConfig{cfg}, warm)
	}

	if strings.EqualFold(entry.AuthScheme, AuthSchemeNone) || len(entry.SecretEnc) == 0 {
		return dialWith(nil)
	}
	if r.opener == nil {
		return nil, "", ErrOpenerMissing
	}
	var sess LiveSession
	var kind string
	kindTag := "cred:" + entry.Category
	err := r.opener.BorrowSecret(ctx, entry.TenantID, kindTag, entry.ManagedBy, entry.ID, entry.DEKWrap, entry.SecretEnc, func(plain []byte) error {
		var dErr error
		sess, kind, dErr = dialWith(plain)
		return dErr
	})
	return sess, kind, err
}

func (r *TenantSpeechRouter) openCascade(ctx context.Context, tenantID string, base LiveConfig, warm []MemoryTurn) (LiveSession, string, error) {
	cfg := base
	cfg.DriverKind = DriverLocalCascade
	cfg.StrictCascade = true
	if cfg.ASR == nil {
		if asrClient, err := r.ResolveASR(ctx, tenantID, ""); err == nil {
			cfg.ASR = asrClient
		}
	}
	if clients, err := r.ResolveTTSClients(ctx, tenantID, ""); err == nil {
		ctx = WithTTSClients(ctx, clients)
		if cfg.TTS == nil && clients.Cosy != nil {
			cfg.TTS = clients.Cosy
		}
	} else {
		ctx = WithTTSClients(ctx, ResolvedTTSClients{
			Edition:      r.edition,
			HTTPClient:   r.httpClient,
			SecretOpener: r.opener,
		})
		if cfg.TTS == nil {
			if ttsClient, tErr := r.ResolveTTS(ctx, tenantID, ""); tErr == nil && ttsClient != nil {
				cfg.TTS = ttsClient
			}
		}
	}
	return r.live.Open(ctx, []LiveConfig{cfg}, warm)
}

// ResolveASR returns a per-call AsrServeClient resolved through the 4-tier governance waterfall.
func (r *TenantSpeechRouter) ResolveASR(ctx context.Context, tenantID, explicitCredID string) (*AsrServeClient, error) {
	entries, allowFallback, err := r.ResolveChain(ctx, tenantID, CategoryASR, explicitCredID)
	if err != nil {
		return nil, err
	}
	if len(entries) > 0 {
		e := entries[0]
		token := ""
		if !strings.EqualFold(e.AuthScheme, AuthSchemeNone) && len(e.SecretEnc) > 0 {
			if r.opener == nil {
				return nil, ErrOpenerMissing
			}
			kindTag := "cred:" + e.Category
			if bErr := r.opener.BorrowSecret(ctx, e.TenantID, kindTag, e.ManagedBy, e.ID, e.DEKWrap, e.SecretEnc, func(plain []byte) error {
				token = strings.TrimSpace(string(plain))
				return nil
			}); bErr != nil {
				return nil, bErr
			}
		}
		client := NewAsrServeClient(e.BaseURL, token)
		if r.httpClient != nil {
			client.HTTPClient = r.httpClient
		}
		return client, nil
	}
	if allowFallback && r.fallbackASR != nil {
		return r.fallbackASR, nil
	}
	return nil, ErrNoSpeechCreds
}

// ResolvedTTSClients holds protocol-typed TTS clients resolved for a tenant under governance.
type ResolvedTTSClients struct {
	PrimaryProtocol string
	Cosy            *CosyVoiceClient
	Qwen3           *Qwen3TTSClient
	MOSS            *MOSSLocalClient
	Ming            *MingClient
	VoxCPM          *VoxCPMClient
	OpenAITTS       *OpenAISpeechClient
	MiniMax         *SpeechCred
	Edition         string
	HTTPClient      *http.Client
	SecretOpener    SpeechSecretOpener
}

// IsSupportedTTSProtocol reports whether protocol is a recognized TTS protocol in TenantSpeechRouter.
func IsSupportedTTSProtocol(protocol string) bool {
	switch normalizeTTSProtocol(protocol) {
	case ProtocolLocalTTS, ProtocolLocalQwen3, ProtocolLocalMOSS,
		ProtocolLocalMing, ProtocolLocalVoxCPM, ProtocolOpenAITTS, ProtocolMiniMaxTTS:
		return true
	default:
		return false
	}
}

func normalizeTTSProtocol(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", ProtocolLocalTTS, EngineLocalCosy:
		return ProtocolLocalTTS
	case ProtocolLocalQwen3:
		return ProtocolLocalQwen3
	case ProtocolLocalMOSS:
		return ProtocolLocalMOSS
	case ProtocolLocalMing:
		return ProtocolLocalMing
	case ProtocolLocalVoxCPM:
		return ProtocolLocalVoxCPM
	case ProtocolOpenAITTS:
		return ProtocolOpenAITTS
	case ProtocolMiniMaxTTS, EngineMiniMaxCloud:
		return ProtocolMiniMaxTTS
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

// ResolveTTSClients resolves all configured TTS engine protocols (local_tts, local_qwen3, local_moss,
// local_ming, local_voxcpm, openai_tts, minimax_tts) for a tenant through the 4-tier governance waterfall.
func (r *TenantSpeechRouter) ResolveTTSClients(ctx context.Context, tenantID, explicitCredID string) (ResolvedTTSClients, error) {
	entries, allowFallback, err := r.ResolveChain(ctx, tenantID, CategoryTTS, explicitCredID)
	if err != nil {
		return ResolvedTTSClients{}, err
	}
	out := ResolvedTTSClients{
		Edition:      r.edition,
		HTTPClient:   r.httpClient,
		SecretOpener: r.opener,
	}
	for _, e := range entries {
		proto := normalizeTTSProtocol(e.Protocol)
		if !IsSupportedTTSProtocol(proto) {
			continue
		}
		if proto == ProtocolMiniMaxTTS && r.isOnPrem() {
			continue
		}
		if out.PrimaryProtocol == "" {
			out.PrimaryProtocol = proto
		}
		switch proto {
		case ProtocolLocalTTS:
			if out.Cosy == nil {
				c := NewCosyVoiceClient(e.BaseURL)
				if r.httpClient != nil {
					c.HTTPClient = r.httpClient
				}
				out.Cosy = c
			}
		case ProtocolLocalQwen3:
			if out.Qwen3 == nil {
				tok, bErr := r.borrowCredToken(ctx, e)
				if bErr != nil {
					return ResolvedTTSClients{}, bErr
				}
				out.Qwen3 = NewQwen3TTSClient(e.BaseURL, tok, r.httpClient)
			}
		case ProtocolLocalMOSS:
			if out.MOSS == nil {
				tok, bErr := r.borrowCredToken(ctx, e)
				if bErr != nil {
					return ResolvedTTSClients{}, bErr
				}
				out.MOSS = NewMOSSLocalClient(e.BaseURL, tok, r.httpClient)
			}
		case ProtocolLocalMing:
			if out.Ming == nil {
				tok, bErr := r.borrowCredToken(ctx, e)
				if bErr != nil {
					return ResolvedTTSClients{}, bErr
				}
				c := NewMingClient(e.BaseURL, tok, r.httpClient)
				if m := strings.TrimSpace(e.ModelName); m != "" {
					c.DefaultModel = m
				}
				out.Ming = c
			}
		case ProtocolLocalVoxCPM:
			if out.VoxCPM == nil {
				tok, bErr := r.borrowCredToken(ctx, e)
				if bErr != nil {
					return ResolvedTTSClients{}, bErr
				}
				out.VoxCPM = NewVoxCPMClient(e.BaseURL, tok, r.httpClient)
			}
		case ProtocolOpenAITTS:
			if out.OpenAITTS == nil {
				tok, bErr := r.borrowCredToken(ctx, e)
				if bErr != nil {
					return ResolvedTTSClients{}, bErr
				}
				c := NewOpenAISpeechClient(e.BaseURL, tok, r.httpClient)
				if m := strings.TrimSpace(e.ModelName); m != "" {
					c.DefaultModel = m
				}
				out.OpenAITTS = c
			}
		case ProtocolMiniMaxTTS:
			if out.MiniMax == nil {
				cp := e
				out.MiniMax = &cp
			}
		}
	}
	if out.Cosy == nil && allowFallback && r.fallbackTTS != nil {
		out.Cosy = r.fallbackTTS
		if out.PrimaryProtocol == "" {
			out.PrimaryProtocol = ProtocolLocalTTS
		}
	}
	if out.PrimaryProtocol == "" {
		return ResolvedTTSClients{}, ErrNoSpeechCreds
	}
	return out, nil
}

func (r *TenantSpeechRouter) borrowCredToken(ctx context.Context, e SpeechCred) (string, error) {
	if strings.EqualFold(e.AuthScheme, AuthSchemeNone) || len(e.SecretEnc) == 0 {
		return "", nil
	}
	if r.opener == nil {
		return "", ErrOpenerMissing
	}
	var token string
	kindTag := "cred:" + e.Category
	if err := r.opener.BorrowSecret(ctx, e.TenantID, kindTag, e.ManagedBy, e.ID, e.DEKWrap, e.SecretEnc, func(plain []byte) error {
		token = strings.TrimSpace(string(plain))
		return nil
	}); err != nil {
		return "", err
	}
	return token, nil
}

// ResolveTTS returns a per-call CosyVoiceClient resolved through the 4-tier governance waterfall.
// Only ProtocolLocalTTS entries are wrapped into CosyVoiceClient; when only non-Cosy protocols
// (local_voxcpm, local_ming, local_qwen3, local_moss, openai_tts, minimax_tts) are configured,
// ResolveTTS returns fallbackTTS when allowed or (nil, nil) so callers use ResolveTTSClients.
func (r *TenantSpeechRouter) ResolveTTS(ctx context.Context, tenantID, explicitCredID string) (*CosyVoiceClient, error) {
	entries, allowFallback, err := r.ResolveChain(ctx, tenantID, CategoryTTS, explicitCredID)
	if err != nil {
		return nil, err
	}
	var hasSupported bool
	for i := range entries {
		proto := normalizeTTSProtocol(entries[i].Protocol)
		if !IsSupportedTTSProtocol(proto) {
			continue
		}
		if proto == ProtocolMiniMaxTTS && r.isOnPrem() {
			continue
		}
		if proto == ProtocolLocalTTS {
			client := NewCosyVoiceClient(entries[i].BaseURL)
			if r.httpClient != nil {
				client.HTTPClient = r.httpClient
			}
			return client, nil
		}
		hasSupported = true
	}
	if allowFallback && r.fallbackTTS != nil {
		return r.fallbackTTS, nil
	}
	if hasSupported {
		return nil, nil
	}
	return nil, ErrNoSpeechCreds
}

func applySpeechAuth(cfg *LiveConfig, authScheme, authHeader string, plain []byte) {
	if len(plain) == 0 || strings.EqualFold(authScheme, AuthSchemeNone) {
		return
	}
	scheme := strings.ToLower(strings.TrimSpace(authScheme))
	if scheme == "" {
		scheme = AuthSchemeBearer
	}
	switch scheme {
	case AuthSchemeHeader:
		hdr := strings.TrimSpace(authHeader)
		if hdr == "" {
			hdr = "Authorization"
		}
		if cfg.Headers == nil {
			cfg.Headers = make(map[string]string, 2)
		}
		cfg.Headers[hdr] = strings.TrimSpace(string(plain))
	case AuthSchemeAKSKJSON:
		var kv map[string]string
		if err := json.Unmarshal(plain, &kv); err == nil {
			if cfg.Headers == nil {
				cfg.Headers = make(map[string]string, len(kv))
			}
			for k, v := range kv {
				if strings.TrimSpace(k) != "" && strings.TrimSpace(v) != "" {
					cfg.Headers[k] = v
				}
			}
			return
		}
		cfg.EphemeralAuth = append([]byte(nil), plain...)
	default:
		cfg.EphemeralAuth = append([]byte(nil), plain...)
	}
}

func gateAndOrderSpeechCreds(in []SpeechCred, explicitCredID string) []SpeechCred {
	if len(in) == 0 {
		return nil
	}
	mode := strings.ToLower(strings.TrimSpace(in[0].ModelMode))
	if mode == "" {
		mode = ModeTenantSelf
	}
	opsLocked := mode == ModeOpsManaged

	var tier1 []SpeechCred
	var tier2 []SpeechCred
	var tier3 []SpeechCred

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

	sortSpeechCreds(tier2)
	sortSpeechCreds(tier3)

	out := make([]SpeechCred, 0, len(tier1)+len(tier2)+len(tier3))
	out = append(out, tier1...)
	out = append(out, tier2...)
	out = append(out, tier3...)
	return out
}

func sortSpeechCreds(items []SpeechCred) {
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

func cloneSpeechCreds(in []SpeechCred) []SpeechCred {
	if len(in) == 0 {
		return nil
	}
	out := make([]SpeechCred, len(in))
	copy(out, in)
	return out
}
