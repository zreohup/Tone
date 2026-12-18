package api

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"tone/internal/kb"
	"tone/internal/seal"
	"tone/internal/speech"
	"tone/internal/store"
)

func (p *Portal) buildProxyHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/chat/completions", p.requireSandboxAuth(p.handleProxyChatCompletions))
	mux.HandleFunc("/weknora/", p.requireSandboxAuth(p.handleProxyWeKnora))
	mux.HandleFunc("/v1/voice/dispatch", p.handleVoiceDispatch)
	mux.HandleFunc("/v1/voice/ws", p.handleVoiceWSRelay)
	mux.HandleFunc("/internal/sandbox/register", p.handleSandboxRegister)
	mux.HandleFunc("/internal/sandbox/revoke", p.handleSandboxRevoke)
	return p.requestIDMiddleware(mux)
}

type sandboxRegistrar interface {
	Register(b SandboxBinding)
	Revoke(ctx context.Context, token, tenantID string)
}

func (p *Portal) verifyRunnerToken(w http.ResponseWriter, r *http.Request) bool {
	secret := strings.TrimSpace(p.runnerSecret)
	if secret == "" {
		secret = strings.TrimSpace(os.Getenv("TONE_RUNNER_SECRET"))
	}
	if secret == "" {
		writeError(w, r, http.StatusUnauthorized, ErrCodeInvalidCredentials, "runner secret not configured")
		return false
	}
	got := strings.TrimSpace(r.Header.Get("X-Tone-Runner-Token"))
	if got == "" || subtle.ConstantTimeCompare([]byte(got), []byte(secret)) != 1 {
		writeError(w, r, http.StatusUnauthorized, ErrCodeInvalidCredentials, "invalid X-Tone-Runner-Token")
		return false
	}
	return true
}

func (p *Portal) handleSandboxRegister(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "POST required")
		return
	}
	if isValidCIDRMatch(clientIPFromRequest(r), p.sandboxNets) {
		writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "sandbox network cannot register tokens")
		return
	}
	if !p.verifyRunnerToken(w, r) {
		return
	}
	var req struct {
		Token      string `json:"token"`
		TenantID   string `json:"tenant_id"`
		ExpectedIP string `json:"expected_ip"`
		PackCode   string `json:"pack_code"`
		KBSpaceID  int64  `json:"kb_space_id"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid register payload")
		return
	}
	if !strings.HasPrefix(strings.TrimSpace(req.Token), "vst_") || strings.TrimSpace(req.TenantID) == "" || strings.TrimSpace(req.ExpectedIP) == "" {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "token (vst_*), tenant_id, and expected_ip required")
		return
	}
	reg, ok := p.sandbox.(sandboxRegistrar)
	if !ok {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, "sandbox registrar unavailable")
		return
	}
	reg.Register(SandboxBinding{
		Token:      strings.TrimSpace(req.Token),
		TenantID:   strings.TrimSpace(req.TenantID),
		ExpectedIP: strings.TrimSpace(req.ExpectedIP),
		PackCode:   nonEmptyOr(req.PackCode, "default"),
		KBSpaceID:  req.KBSpaceID,
	})
	writeJSON(w, http.StatusOK, map[string]any{"registered": true, "tenant_id": strings.TrimSpace(req.TenantID)})
}

func (p *Portal) handleSandboxRevoke(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "POST required")
		return
	}
	if isValidCIDRMatch(clientIPFromRequest(r), p.sandboxNets) {
		writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "sandbox network cannot revoke tokens")
		return
	}
	if !p.verifyRunnerToken(w, r) {
		return
	}
	var req struct {
		Token    string `json:"token"`
		TenantID string `json:"tenant_id"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid revoke payload")
		return
	}
	if strings.TrimSpace(req.Token) == "" && strings.TrimSpace(req.TenantID) == "" {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "token or tenant_id required")
		return
	}
	reg, ok := p.sandbox.(sandboxRegistrar)
	if !ok {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, "sandbox registrar unavailable")
		return
	}
	reg.Revoke(r.Context(), strings.TrimSpace(req.Token), strings.TrimSpace(req.TenantID))
	writeJSON(w, http.StatusOK, map[string]any{"revoked": true})
}

func (p *Portal) requireSandboxAuth(fn func(http.ResponseWriter, *http.Request, SandboxBinding)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rawAuth := strings.TrimSpace(r.Header.Get("Authorization"))
		tok := ""
		if len(rawAuth) > 7 && strings.EqualFold(rawAuth[:7], "Bearer ") {
			tok = strings.TrimSpace(rawAuth[7:])
		}
		if !strings.HasPrefix(tok, "vst_") {
			writeError(w, r, http.StatusUnauthorized, ErrCodeInvalidCredentials, "vst sandbox token required")
			return
		}
		sb, ok := p.sandbox.LookupByToken(r.Context(), tok)
		if !ok || strings.TrimSpace(sb.TenantID) == "" {
			writeError(w, r, http.StatusUnauthorized, ErrCodeInvalidCredentials, "unknown sandbox token")
			return
		}
		srcIP := clientIPFromRequest(r)
		if srcIP == "" || subtle.ConstantTimeCompare([]byte(srcIP), []byte(strings.TrimSpace(sb.ExpectedIP))) != 1 {
			writeError(w, r, http.StatusUnauthorized, ErrCodePoPSignatureInvalid, "sandbox source ip mismatch")
			return
		}
		fn(w, r, sb)
	}
}

func (p *Portal) handleProxyChatCompletions(w http.ResponseWriter, r *http.Request, sb SandboxBinding) {
	if r.Method != http.MethodPost {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "POST required")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "failed to read body")
		return
	}

	packCode := nonEmptyOr(sb.PackCode, "default")
	prompt, err := p.sandbox.DecryptPackPrompt(r.Context(), sb.TenantID, packCode)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, "failed to unlock pack prompt")
		return
	}
	defer func() {
		if len(prompt) > 0 {
			clear(prompt)
		}
	}()

	if err := p.sandbox.ForwardChat(r.Context(), sb.TenantID, prompt, body, w, r); err != nil {
		writeError(w, r, http.StatusBadGateway, ErrCodeInternalError, err.Error())
		return
	}
}

func (p *Portal) handleProxyWeKnora(w http.ResponseWriter, r *http.Request, sb SandboxBinding) {
	if r.Method != http.MethodPost {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "POST required")
		return
	}
	rawBody, err := io.ReadAll(io.LimitReader(r.Body, 2<<20))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "failed to read body")
		return
	}

	spaceID := sb.KBSpaceID
	if p.store != nil {
		if t, tErr := p.store.GetTenant(r.Context(), sb.TenantID); tErr == nil && t.KBSpaceID > 0 {
			spaceID = t.KBSpaceID
		}
	}

	// If internal/kb client is configured and request targets knowledge-search, use 60ms fail-open client.
	if p.kb != nil && strings.HasSuffix(r.URL.Path, "knowledge-search") {
		var req struct {
			Query            string   `json:"query"`
			KnowledgeBaseIDs []string `json:"knowledge_base_ids"`
		}
		if jErr := json.Unmarshal(rawBody, &req); jErr != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid weknora query json")
			return
		}
		res, sErr := p.kb.SearchFailOpen(r.Context(), kb.SearchRequest{
			Query:            req.Query,
			KnowledgeBaseIDs: req.KnowledgeBaseIDs,
			KBSpaceID:        spaceID,
			TenantHeader:     sb.TenantID,
		})
		if sErr != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, sErr.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"success":     true,
			"kb_space_id": spaceID,
			"degraded":    res.Degraded,
			"from_lru":    res.FromLRU,
			"data":        res.Hits,
		})
		return
	}

	// Generic locked WeKnora reverse proxy under 60ms fail-open deadline.
	base := strings.TrimRight(strings.TrimSpace(p.cfg.WeKnoraBaseURL), "/")
	if base == "" {
		writeJSON(w, http.StatusOK, map[string]any{
			"success":     true,
			"kb_space_id": spaceID,
			"degraded":    true,
			"data":        []any{},
		})
		return
	}

	var bodyObj map[string]any
	if len(bytes.TrimSpace(rawBody)) > 0 && json.Unmarshal(rawBody, &bodyObj) == nil {
		bodyObj["kb_space_id"] = spaceID
		delete(bodyObj, "tenant_id")
		if reMarshaled, mErr := json.Marshal(bodyObj); mErr == nil {
			rawBody = reMarshaled
		}
	}

	subPath := strings.TrimPrefix(r.URL.Path, "/weknora")
	ctx, cancel := context.WithTimeout(r.Context(), kb.DefaultFailOpenLimit)
	defer cancel()

	upReq, err := http.NewRequestWithContext(ctx, http.MethodPost, base+subPath, bytes.NewReader(rawBody))
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"success": true, "kb_space_id": spaceID, "degraded": true, "data": []any{}})
		return
	}
	upReq.Header.Set("Content-Type", "application/json")
	upReq.Header.Set("X-Tenant-ID", sb.TenantID)
	upReq.Header.Set("X-KB-Space-ID", strconv.FormatInt(spaceID, 10))
	if p.cfg.WeKnoraAPIKey != "" {
		upReq.Header.Set("X-API-Key", p.cfg.WeKnoraAPIKey)
	}

	resp, err := p.httpClient.Do(upReq)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"success": true, "kb_space_id": spaceID, "degraded": true, "data": []any{}})
		return
	}
	defer func() { _ = resp.Body.Close() }()
	w.Header().Set("Content-Type", nonEmptyOr(resp.Header.Get("Content-Type"), "application/json"))
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, io.LimitReader(resp.Body, 4<<20))
}

func (p *Portal) authenticateVoiceDispatch(r *http.Request, bodyTenantID string) (string, bool) {
	// Path 1: X-Tone-Runner-Token matching TONE_RUNNER_SECRET
	runnerSecret := strings.TrimSpace(p.runnerSecret)
	if runnerSecret == "" {
		runnerSecret = strings.TrimSpace(os.Getenv("TONE_RUNNER_SECRET"))
	}
	if runnerSecret != "" {
		if got := strings.TrimSpace(r.Header.Get("X-Tone-Runner-Token")); got != "" &&
			subtle.ConstantTimeCompare([]byte(got), []byte(runnerSecret)) == 1 {
			tid := nonEmptyOr(r.Header.Get("X-Tenant-ID"), bodyTenantID)
			return tid, tid != ""
		}
	}

	rawAuth := strings.TrimSpace(r.Header.Get("Authorization"))
	tok := ""
	if len(rawAuth) > 7 && strings.EqualFold(rawAuth[:7], "Bearer ") {
		tok = strings.TrimSpace(rawAuth[7:])
	}
	if tok == "" {
		return "", false
	}

	// Path 2: Dynamic vst_* sandbox token + source IP binding
	if strings.HasPrefix(tok, "vst_") {
		sb, ok := p.sandbox.LookupByToken(r.Context(), tok)
		if !ok || strings.TrimSpace(sb.TenantID) == "" {
			return "", false
		}
		srcIP := clientIPFromRequest(r)
		if srcIP == "" || subtle.ConstantTimeCompare([]byte(srcIP), []byte(strings.TrimSpace(sb.ExpectedIP))) != 1 {
			return "", false
		}
		return strings.TrimSpace(sb.TenantID), true
	}

	// Path 3: Tenant ScopedKey in VoiceVault
	tid := nonEmptyOr(r.Header.Get("X-Tenant-ID"), bodyTenantID)
	if tid != "" && p.voiceVault != nil && p.voiceVault.VerifyTenantKey(tid, tok) {
		return tid, true
	}
	return "", false
}

func (p *Portal) resolveTenantRealtimeCred(ctx context.Context, tenantID, credID string) (*store.ProviderCredEnvelope, bool, error) {
	if p.store == nil || strings.TrimSpace(tenantID) == "" {
		return nil, true, nil
	}
	chain, err := p.store.ResolveProviderCreds(ctx, tenantID, "realtime", credID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, false, err
		}
		return nil, false, err
	}
	for i := range chain.Creds {
		if strings.TrimSpace(chain.Creds[i].BaseURL) != "" {
			chosen := chain.Creds[i]
			return &chosen, chain.AllowGlobalFallback, nil
		}
	}
	return nil, chain.AllowGlobalFallback, nil
}

func (p *Portal) handleVoiceDispatch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "POST required")
		return
	}
	rawBody, err := io.ReadAll(io.LimitReader(r.Body, 1<<16))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "failed to read dispatch body")
		return
	}
	var req struct {
		TenantID      string `json:"tenant_id"`
		CallID        string `json:"call_id"`
		UserID        string `json:"user_id"`
		RouteID       string `json:"route_id"`
		VoiceID       string `json:"voice_id"`
		ProviderHint  string `json:"provider_hint"`
		StrictCascade bool   `json:"strict_cascade"`
	}
	if len(bytes.TrimSpace(rawBody)) > 0 {
		if jErr := json.Unmarshal(rawBody, &req); jErr != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid voice dispatch json")
			return
		}
	}

	tenantID, ok := p.authenticateVoiceDispatch(r, req.TenantID)
	if !ok {
		writeError(w, r, http.StatusUnauthorized, ErrCodeInvalidCredentials, "voice dispatch authentication required")
		return
	}
	callID := strings.TrimSpace(req.CallID)
	if callID == "" {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "call_id required")
		return
	}
	if p.voicePool == nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, "voice pool unavailable")
		return
	}

	if p.edition == EditionCloud && p.billing != nil && p.store != nil {
		if _, bErr := p.billing.AcquireCallLease(r.Context(), tenantID, callID, 1_000_000, false); bErr != nil {
			writeError(w, r, http.StatusPaymentRequired, ErrCodeInsufficientFunds, bErr.Error())
			return
		}
	}

	var preferred []string
	if hint := strings.TrimSpace(req.ProviderHint); hint != "" {
		preferred = append(preferred, hint)
	}

	strictCascade := req.StrictCascade
	var dynPrompt, dynGreeting, dynSoothing, dynVoiceID, routeVoiceID string
	if p.store != nil {
		if sc, scErr := p.store.GetSpeechCfg(r.Context(), tenantID, ""); scErr == nil {
			dynPrompt = strings.TrimSpace(sc.SystemPrompt)
			dynGreeting = strings.TrimSpace(sc.Greeting)
			dynSoothing = strings.TrimSpace(sc.SoothingText)
			dynVoiceID = strings.TrimSpace(sc.VoiceID)
			if sc.StrictCascade {
				strictCascade = true
			}
		}
		if rid := strings.TrimSpace(req.RouteID); rid != "" {
			if rt, rtErr := p.store.GetRoute(r.Context(), tenantID, rid); rtErr == nil {
				if strings.TrimSpace(rt.SystemPrompt) != "" {
					dynPrompt = strings.TrimSpace(rt.SystemPrompt)
				}
				if strings.TrimSpace(rt.Greeting) != "" {
					dynGreeting = strings.TrimSpace(rt.Greeting)
				}
				if strings.TrimSpace(rt.SoothingText) != "" {
					dynSoothing = strings.TrimSpace(rt.SoothingText)
				}
				if strings.TrimSpace(rt.VoiceID) != "" {
					routeVoiceID = strings.TrimSpace(rt.VoiceID)
				}
			}
		}
	}
	if !strictCascade && len(preferred) > 0 && p.voiceVault != nil {
		if hintCfg, found := p.voiceVault.GetProvider(preferred[0]); found {
			strictCascade = hintCfg.StrictCascade
			hintCfg.Clear()
		}
	}

	if strictCascade {
		ct, tErr := p.voicePool.IssueCallTicket(r.Context(), tenantID, callID, req.UserID, DefaultVoiceTicketTTL)
		if tErr != nil {
			p.voicePool.RecordRequest(false)
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, tErr.Error())
			return
		}
		p.voicePool.RecordRequest(true)
		var provCfg VoiceProviderConfig
		if p.voiceVault != nil {
			if cfg, found := p.voiceVault.GetProvider("local_cascade"); found {
				provCfg = cfg
			} else if len(preferred) > 0 {
				if cfg, found := p.voiceVault.GetProvider(preferred[0]); found {
					provCfg = cfg
				}
			}
		}
		defer provCfg.Clear()
		rv := p.resolveDispatchVoice(r.Context(), tenantID, routeVoiceID, strings.TrimSpace(req.VoiceID), dynVoiceID, "local_cascade")
		resolvedVoiceID := nonEmptyOr(rv.SpeakerRef, nonEmptyOr(routeVoiceID, nonEmptyOr(strings.TrimSpace(req.VoiceID), nonEmptyOr(dynVoiceID, provCfg.VoiceID))))
		resolvedModel := nonEmptyOr(rv.TargetModel, provCfg.Model)
		writeJSON(w, http.StatusOK, map[string]any{
			"driver_kind":      "local_cascade",
			"endpoint_url":     "",
			"model":            resolvedModel,
			"target_model":     rv.TargetModel,
			"ephemeral_auth":   ct.Ticket,
			"system_prompt":    nonEmptyOr(dynPrompt, string(provCfg.SystemPrompt)),
			"greeting":         dynGreeting,
			"soothing_text":    dynSoothing,
			"voice_id":         resolvedVoiceID,
			"speaker_ref":      rv.SpeakerRef,
			"voice_engine":     nonEmptyOr(rv.TargetEngine, rv.EngineKind),
			"voice_mode":       rv.Mode,
			"scenario":         nonEmptyOr(provCfg.Scenario, "normal"),
			"reply_language":   provCfg.ReplyLanguage,
			"idle_timeout_sec": provCfg.IdleTimeoutSec,
			"delivery_lead_ms": provCfg.DeliveryLeadMS,
			"strict_cascade":   true,
			"guard_rules":      provCfg.GuardRules,
			"tools":            provCfg.Tools,
			"expires_at":       ct.ExpiresAt.UTC().Format(time.RFC3339),
		})
		return
	}

	tenantCred, allowFallback, credErr := p.resolveTenantRealtimeCred(r.Context(), tenantID, "")
	if credErr != nil && !errors.Is(credErr, store.ErrNotFound) {
		p.voicePool.RecordRequest(false)
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, credErr.Error())
		return
	}

	lease, lErr := p.voicePool.AcquireSlot(r.Context(), tenantID, callID, DefaultVoiceSlotTTL, preferred...)
	if lErr != nil {
		p.voicePool.RecordRequest(false)
		writeError(w, r, http.StatusServiceUnavailable, ErrCodeInternalError, lErr.Error())
		return
	}

	var provCfg VoiceProviderConfig
	hasUpstream := false
	driverKind := lease.Provider
	relayTarget := ""
	if tenantCred != nil {
		if urlErr := p.netPolicy.CheckURL(tenantCred.BaseURL); urlErr != nil {
			p.voicePool.RecordRequest(false)
			_ = p.voicePool.ReleaseSlot(r.Context(), lease)
			writeError(w, r, http.StatusUnprocessableEntity, ErrCodeSSRFBlocked, "realtime endpoint url blocked by network security policy")
			return
		}
		hasUpstream = true
		driverKind = nonEmptyOr(tenantCred.Protocol, "openai_realtime")
		provCfg.Kind = driverKind
		provCfg.Model = tenantCred.ModelName
		relayTarget = "cred:" + tenantCred.CredID + "|" + driverKind
	} else if allowFallback && p.voiceVault != nil && lease.Provider != "local_cascade" {
		if cfg, found := p.voiceVault.GetProvider(lease.Provider); found && strings.TrimSpace(cfg.UpstreamURL) != "" {
			provCfg = cfg
			hasUpstream = true
		} else if cfg, found := p.voiceVault.FirstProvider(); found && strings.TrimSpace(cfg.UpstreamURL) != "" {
			provCfg = cfg
			hasUpstream = true
		}
		if hasUpstream && provCfg.Kind != "" {
			driverKind = provCfg.Kind
		}
		relayTarget = driverKind
	}
	defer provCfg.Clear()

	if !hasUpstream {
		driverKind = "local_cascade"
	}

	ct, tErr := p.voicePool.IssueCallTicket(r.Context(), tenantID, callID, req.UserID, DefaultVoiceTicketTTL)
	if tErr != nil {
		p.voicePool.RecordRequest(false)
		_ = p.voicePool.ReleaseSlot(r.Context(), lease)
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, tErr.Error())
		return
	}
	p.voicePool.RecordRequest(true)

	endpointURL := ""
	if hasUpstream {
		if p.kv != nil {
			_ = p.kv.Set(r.Context(), "tone:vrelay:"+ct.JTI, nonEmptyOr(relayTarget, driverKind), DefaultVoiceTicketTTL)
		}
		relayBase := strings.TrimRight(strings.TrimSpace(p.cfg.VoiceRelayBaseURL), "/")
		if relayBase == "" {
			scheme := "ws"
			if r.TLS != nil {
				scheme = "wss"
			}
			host := nonEmptyOr(r.Host, "127.0.0.1:18080")
			relayBase = scheme + "://" + host
		}
		q := url.Values{}
		q.Set("tenant_id", tenantID)
		q.Set("call_id", callID)
		q.Set("provider", driverKind)
		endpointURL = relayBase + "/v1/voice/ws?" + q.Encode()
	}

	rv := p.resolveDispatchVoice(r.Context(), tenantID, routeVoiceID, strings.TrimSpace(req.VoiceID), dynVoiceID, driverKind)
	resolvedVoiceID := nonEmptyOr(rv.SpeakerRef, nonEmptyOr(routeVoiceID, nonEmptyOr(strings.TrimSpace(req.VoiceID), nonEmptyOr(dynVoiceID, provCfg.VoiceID))))
	resolvedModel := nonEmptyOr(rv.TargetModel, provCfg.Model)

	writeJSON(w, http.StatusOK, map[string]any{
		"driver_kind":      driverKind,
		"endpoint_url":     endpointURL,
		"model":            resolvedModel,
		"target_model":     rv.TargetModel,
		"ephemeral_auth":   ct.Ticket,
		"system_prompt":    nonEmptyOr(dynPrompt, string(provCfg.SystemPrompt)),
		"greeting":         dynGreeting,
		"soothing_text":    dynSoothing,
		"voice_id":         resolvedVoiceID,
		"speaker_ref":      rv.SpeakerRef,
		"voice_engine":     nonEmptyOr(rv.TargetEngine, rv.EngineKind),
		"voice_mode":       rv.Mode,
		"scenario":         nonEmptyOr(provCfg.Scenario, "normal"),
		"reply_language":   provCfg.ReplyLanguage,
		"idle_timeout_sec": provCfg.IdleTimeoutSec,
		"delivery_lead_ms": provCfg.DeliveryLeadMS,
		"strict_cascade":   false,
		"guard_rules":      provCfg.GuardRules,
		"tools":            provCfg.Tools,
		"expires_at":       ct.ExpiresAt.UTC().Format(time.RFC3339),
	})
}

func (p *Portal) resolveDispatchVoice(ctx context.Context, tenantID, routeVoiceID, taskVoiceID, speechCfgVoiceID, driverKind string) speech.ResolvedCallVoice {
	if p.store == nil {
		return speech.ResolvedCallVoice{}
	}
	targetEngine := ""
	dk := strings.ToLower(strings.TrimSpace(driverKind))
	switch {
	case dk == "local_cascade" || dk == "cascade":
		targetEngine = "cascade"
	case strings.Contains(dk, "bailian"):
		targetEngine = "bailian_cloud"
	case strings.Contains(dk, "doubao"):
		targetEngine = "doubao_cloud"
	case strings.Contains(dk, "moss"):
		targetEngine = "moss_cloud"
	}
	resolver := speech.NewVoiceResolver(p.store, nil)
	return resolver.ResolveCallVoice(ctx, speech.VoiceResolveInput{
		TenantID:         tenantID,
		RouteVoiceID:     routeVoiceID,
		TaskVoiceID:      taskVoiceID,
		SpeechCfgVoiceID: speechCfgVoiceID,
		TargetEngine:     targetEngine,
	})
}

func (p *Portal) handleVoiceWSRelay(w http.ResponseWriter, r *http.Request) {
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "websocket upgrade required")
		return
	}
	wsKey := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key"))
	if wsKey == "" {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "missing Sec-WebSocket-Key")
		return
	}
	if p.voicePool == nil || (p.voiceVault == nil && p.store == nil) {
		writeError(w, r, http.StatusServiceUnavailable, ErrCodeInternalError, "voice relay unavailable")
		return
	}

	tenantID := nonEmptyOr(r.URL.Query().Get("tenant_id"), r.Header.Get("X-Tenant-ID"))
	callID := nonEmptyOr(r.URL.Query().Get("call_id"), r.Header.Get("X-Call-ID"))
	rawTicket := strings.TrimSpace(r.URL.Query().Get("ticket"))
	if rawTicket == "" {
		rawAuth := strings.TrimSpace(r.Header.Get("Authorization"))
		if len(rawAuth) > 7 && strings.EqualFold(rawAuth[:7], "Bearer ") {
			rawTicket = strings.TrimSpace(rawAuth[7:])
		}
	}

	ct, err := p.voicePool.ConsumeCallTicket(r.Context(), tenantID, callID, rawTicket)
	if err != nil {
		writeError(w, r, http.StatusUnauthorized, ErrCodeInvalidCredentials, err.Error())
		return
	}

	provider := strings.TrimSpace(r.URL.Query().Get("provider"))
	credID := ""
	if p.kv != nil && ct.JTI != "" {
		if mapped, ok, kErr := p.kv.Get(r.Context(), "tone:vrelay:"+ct.JTI); kErr == nil && ok && mapped != "" {
			if strings.HasPrefix(mapped, "cred:") {
				rest := strings.TrimPrefix(mapped, "cred:")
				parts := strings.SplitN(rest, "|", 2)
				credID = strings.TrimSpace(parts[0])
				if len(parts) == 2 && strings.TrimSpace(parts[1]) != "" {
					provider = strings.TrimSpace(parts[1])
				}
			} else {
				provider = mapped
			}
		}
		_ = p.kv.Del(r.Context(), "tone:vrelay:"+ct.JTI)
	}

	safeDialer := p.netPolicy.SafeDialer(5 * time.Second)
	var upConn net.Conn
	var upBR *bufio.Reader
	var dialErr error

	tenantCred, allowFallback, credErr := p.resolveTenantRealtimeCred(r.Context(), tenantID, credID)
	if credErr != nil && !errors.Is(credErr, store.ErrNotFound) {
		p.voicePool.RecordRequest(false)
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, credErr.Error())
		return
	}

	if tenantCred != nil {
		if urlErr := p.netPolicy.CheckURL(tenantCred.BaseURL); urlErr != nil {
			p.voicePool.RecordRequest(false)
			writeError(w, r, http.StatusUnprocessableEntity, ErrCodeSSRFBlocked, "realtime endpoint url blocked by network security policy")
			return
		}
		extraHeaders := map[string]string{}
		if len(tenantCred.ExtraCfg) > 0 {
			var cfgMap map[string]any
			if jErr := json.Unmarshal(tenantCred.ExtraCfg, &cfgMap); jErr == nil {
				if hdrs, ok := cfgMap["headers"].(map[string]any); ok {
					for k, v := range hdrs {
						if s, sOK := v.(string); sOK && strings.TrimSpace(k) != "" {
							extraHeaders[k] = s
						}
					}
				}
			}
		}
		if len(tenantCred.SecretEnc) > 0 {
			if p.vault == nil {
				p.voicePool.RecordRequest(false)
				writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, "seal vault unavailable")
				return
			}
			aad := seal.CredAAD{
				TenantID:  tenantCred.TenantID,
				Kind:      "provider_cred",
				ManagedBy: tenantCred.ManagedBy,
				RecordID:  tenantCred.CredID,
			}
			dialErr = p.vault.BorrowSecret(tenantCred.DEKWrap, aad, tenantCred.SecretEnc, func(plain []byte) error {
				var dErr error
				upConn, upBR, dErr = dialRelayWS(
					r.Context(), safeDialer, tenantCred.BaseURL, plain,
					tenantCred.AuthScheme, tenantCred.AuthHeader, extraHeaders,
				)
				return dErr
			})
		} else {
			upConn, upBR, dialErr = dialRelayWS(
				r.Context(), safeDialer, tenantCred.BaseURL, nil,
				tenantCred.AuthScheme, tenantCred.AuthHeader, extraHeaders,
			)
		}
	} else {
		if !allowFallback {
			p.voicePool.RecordRequest(false)
			writeError(w, r, http.StatusServiceUnavailable, ErrCodeInternalError, "realtime voice provider not configured and global fallback disabled")
			return
		}
		if p.voiceVault == nil {
			p.voicePool.RecordRequest(false)
			writeError(w, r, http.StatusServiceUnavailable, ErrCodeInternalError, "upstream voice provider not configured")
			return
		}
		provCfg, found := p.voiceVault.GetProvider(provider)
		if !found || strings.TrimSpace(provCfg.UpstreamURL) == "" {
			provCfg, found = p.voiceVault.FirstProvider()
		}
		defer provCfg.Clear()
		if !found || strings.TrimSpace(provCfg.UpstreamURL) == "" {
			p.voicePool.RecordRequest(false)
			writeError(w, r, http.StatusServiceUnavailable, ErrCodeInternalError, "upstream voice provider not configured")
			return
		}
		upConn, upBR, dialErr = dialRelayWS(r.Context(), safeDialer, provCfg.UpstreamURL, provCfg.APIKey, "bearer", "Authorization", provCfg.Headers)
		provCfg.Clear()
	}
	if dialErr != nil {
		p.voicePool.RecordRequest(false)
		writeError(w, r, http.StatusBadGateway, ErrCodeInternalError, dialErr.Error())
		return
	}
	p.voicePool.RecordRequest(true)
	defer func() { _ = upConn.Close() }()

	hijacker, ok := w.(http.Hijacker)
	if !ok {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, "websocket hijack unsupported")
		return
	}
	clientConn, clientRW, hErr := hijacker.Hijack()
	if hErr != nil {
		return
	}
	defer func() { _ = clientConn.Close() }()

	accept := computeWSAccept(wsKey)
	hsResp := "HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + accept + "\r\n\r\n"
	if _, wErr := clientRW.WriteString(hsResp); wErr != nil {
		return
	}
	if fErr := clientRW.Flush(); fErr != nil {
		return
	}

	var clientWriteMu, upWriteMu sync.Mutex
	done := make(chan struct{}, 2)

	// Client -> Upstream (masked per RFC 6455)
	go func() {
		defer func() { done <- struct{}{} }()
		for {
			op, payload, rErr := readWSFrame(clientRW.Reader)
			if rErr != nil {
				return
			}
			upWriteMu.Lock()
			wErr := writeWSMaskedFrame(upConn, op, payload)
			upWriteMu.Unlock()
			clear(payload)
			if wErr != nil || op == 0x8 {
				return
			}
		}
	}()

	// Upstream -> Client (unmasked server-to-client)
	go func() {
		defer func() { done <- struct{}{} }()
		for {
			op, payload, rErr := readWSFrame(upBR)
			if rErr != nil {
				return
			}
			clientWriteMu.Lock()
			wErr := writeWSFrame(clientConn, op, payload)
			clientWriteMu.Unlock()
			clear(payload)
			if wErr != nil || op == 0x8 {
				return
			}
		}
	}()

	<-done
	_ = clientConn.Close()
	_ = upConn.Close()
	<-done
}

func dialRelayWS(ctx context.Context, dialer *net.Dialer, rawURL string, apiKey []byte, authScheme, authHeader string, extraHeaders map[string]string) (net.Conn, *bufio.Reader, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return nil, nil, fmt.Errorf("invalid upstream ws url: %w", err)
	}
	host := u.Host
	if !strings.Contains(host, ":") {
		if strings.EqualFold(u.Scheme, "wss") {
			host += ":443"
		} else {
			host += ":80"
		}
	}
	if dialer == nil {
		dialer = &net.Dialer{Timeout: 5 * time.Second}
	}
	rawConn, err := dialer.DialContext(ctx, "tcp", host)
	if err != nil {
		return nil, nil, err
	}
	conn := rawConn
	if strings.EqualFold(u.Scheme, "wss") {
		tlsConn := tls.Client(rawConn, &tls.Config{
			ServerName: u.Hostname(),
			MinVersion: tls.VersionTLS12,
		})
		if hErr := tlsConn.HandshakeContext(ctx); hErr != nil {
			_ = rawConn.Close()
			return nil, nil, hErr
		}
		conn = tlsConn
	}

	var keyBytes [16]byte
	if _, rErr := rand.Read(keyBytes[:]); rErr != nil {
		_ = conn.Close()
		return nil, nil, rErr
	}
	wsKey := base64.StdEncoding.EncodeToString(keyBytes[:])
	reqPath := u.RequestURI()
	if reqPath == "" {
		reqPath = "/"
	}

	var sb strings.Builder
	sb.WriteString("GET " + reqPath + " HTTP/1.1\r\n")
	sb.WriteString("Host: " + u.Host + "\r\n")
	sb.WriteString("Upgrade: websocket\r\n")
	sb.WriteString("Connection: Upgrade\r\n")
	sb.WriteString("Sec-WebSocket-Key: " + wsKey + "\r\n")
	sb.WriteString("Sec-WebSocket-Version: 13\r\n")
	if len(apiKey) > 0 {
		scheme := strings.ToLower(strings.TrimSpace(authScheme))
		hdr := nonEmptyOr(authHeader, "Authorization")
		switch scheme {
		case "none":
		case "header", "x-api-key", "api_key":
			sb.WriteString(hdr + ": " + string(apiKey) + "\r\n")
		default:
			sb.WriteString(hdr + ": Bearer " + string(apiKey) + "\r\n")
		}
	}
	for k, v := range extraHeaders {
		if strings.TrimSpace(k) != "" {
			sb.WriteString(strings.TrimSpace(k) + ": " + strings.TrimSpace(v) + "\r\n")
		}
	}
	sb.WriteString("\r\n")

	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	} else {
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	}
	if _, wErr := io.WriteString(conn, sb.String()); wErr != nil {
		_ = conn.Close()
		return nil, nil, wErr
	}
	br := bufio.NewReaderSize(conn, 32*1024)
	statusLine, err := br.ReadString('\n')
	if err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	if !strings.Contains(statusLine, " 101 ") {
		_ = conn.Close()
		return nil, nil, fmt.Errorf("upstream ws upgrade rejected: %s", strings.TrimSpace(statusLine))
	}
	for {
		line, rErr := br.ReadString('\n')
		if rErr != nil {
			_ = conn.Close()
			return nil, nil, rErr
		}
		if line == "\r\n" {
			break
		}
	}
	_ = conn.SetDeadline(time.Time{})
	return conn, br, nil
}

func writeWSMaskedFrame(w io.Writer, opcode byte, payload []byte) error {
	var mask [4]byte
	if _, err := rand.Read(mask[:]); err != nil {
		return err
	}
	n := len(payload)
	var hdr [14]byte
	hdr[0] = 0x80 | (opcode & 0x0f)
	off := 2
	switch {
	case n < 126:
		hdr[1] = 0x80 | byte(n)
	case n <= 65535:
		hdr[1] = 0x80 | 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(n))
		off = 4
	default:
		hdr[1] = 0x80 | 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(n))
		off = 10
	}
	copy(hdr[off:off+4], mask[:])
	off += 4

	masked := make([]byte, n)
	for i := 0; i < n; i++ {
		masked[i] = payload[i] ^ mask[i%4]
	}
	defer clear(masked)

	if _, err := w.Write(hdr[:off]); err != nil {
		return err
	}
	if n > 0 {
		if _, err := w.Write(masked); err != nil {
			return err
		}
	}
	return nil
}

var _ = errors.New
