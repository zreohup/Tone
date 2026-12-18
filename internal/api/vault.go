package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"tone/internal/llm"
	"tone/internal/seal"
	"tone/internal/sip"
	"tone/internal/speech"
	"tone/internal/store"
	"tone/internal/tenant"
)

type vaultOpener struct {
	v *seal.Vault
}

func (o vaultOpener) BorrowSecret(_ context.Context, tenantID, kind, managedBy, recordID string, dekWrap, cipher []byte, fn func(plain []byte) error) error {
	if o.v == nil {
		return seal.ErrVaultKeyMissing
	}
	return o.v.BorrowSecret(dekWrap, seal.CredAAD{
		TenantID:  tenantID,
		Kind:      kind,
		ManagedBy: managedBy,
		RecordID:  recordID,
	}, cipher, fn)
}

func isValidProviderProtocol(protocol string) bool {
	switch strings.ToLower(strings.TrimSpace(protocol)) {
	case "openai_compat", "anthropic_compat", "strata_local",
		"doubao_rt", "bailian_rt", "moss_live", "minimax_tts",
		"local_asr", "local_tts", "local_qwen3", "local_moss",
		"local_ming", "local_voxcpm", "openai_tts", llm.ProtocolLocalOmni:
		return true
	default:
		return false
	}
}

func normalizeLocalOmniExtraMap(in map[string]any) (map[string]any, error) {
	out := make(map[string]any, len(in)+4)
	for k, v := range in {
		out[k] = v
	}

	transport := speech.OmniTransportAuto
	if raw, ok := out["transport"]; ok && raw != nil {
		s, ok := raw.(string)
		if !ok {
			return nil, errors.New("local_omni extra_cfg.transport must be a string")
		}
		v := strings.ToLower(strings.TrimSpace(s))
		if v != "" {
			switch v {
			case speech.OmniTransportAuto, speech.OmniTransportWSRealtime, speech.OmniTransportHTTPAudio:
				transport = v
			default:
				return nil, errors.New("local_omni extra_cfg.transport must be auto, ws_realtime, or http_audio")
			}
		}
	}
	out["transport"] = transport

	voiceOut := speech.OmniVoiceOutAuto
	if raw, ok := out["voice_out"]; ok && raw != nil {
		s, ok := raw.(string)
		if !ok {
			return nil, errors.New("local_omni extra_cfg.voice_out must be a string")
		}
		v := strings.ToLower(strings.TrimSpace(s))
		if v != "" {
			switch v {
			case speech.OmniVoiceOutAuto, speech.OmniVoiceOutNativeAudio, speech.OmniVoiceOutHybridTTS:
				voiceOut = v
			default:
				return nil, errors.New("local_omni extra_cfg.voice_out must be auto, native_audio, or hybrid_tts")
			}
		}
	}
	out["voice_out"] = voiceOut

	sampleRate := 16000
	if raw, ok := out["sample_rate"]; ok && raw != nil {
		var parsed int
		switch v := raw.(type) {
		case float64:
			parsed = int(v)
		case int:
			parsed = v
		case int64:
			parsed = int(v)
		case json.Number:
			n, err := v.Int64()
			if err != nil {
				return nil, errors.New("local_omni extra_cfg.sample_rate must be 16000 or 24000")
			}
			parsed = int(n)
		case string:
			trimmed := strings.TrimSpace(v)
			if trimmed != "" {
				n, err := strconv.Atoi(trimmed)
				if err != nil {
					return nil, errors.New("local_omni extra_cfg.sample_rate must be 16000 or 24000")
				}
				parsed = n
			}
		default:
			return nil, errors.New("local_omni extra_cfg.sample_rate must be 16000 or 24000")
		}
		if parsed != 0 {
			if parsed != 16000 && parsed != 24000 {
				return nil, errors.New("local_omni extra_cfg.sample_rate must be 16000 or 24000")
			}
			sampleRate = parsed
		}
	}
	out["sample_rate"] = sampleRate

	if raw, ok := out["omni_voice"]; ok && raw != nil {
		s, ok := raw.(string)
		if !ok {
			return nil, errors.New("local_omni extra_cfg.omni_voice must be a string")
		}
		trimmed := strings.TrimSpace(s)
		if trimmed != "" {
			out["omni_voice"] = trimmed
		} else {
			delete(out, "omni_voice")
		}
	}
	return out, nil
}

func normalizeLocalOmniExtraCfg(raw json.RawMessage) (json.RawMessage, error) {
	m := map[string]any{}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed != "" && trimmed != "null" {
		if err := json.Unmarshal(raw, &m); err != nil {
			return nil, errors.New("local_omni extra_cfg must be a JSON object")
		}
	}
	norm, err := normalizeLocalOmniExtraMap(m)
	if err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(norm)
	if err != nil {
		return nil, err
	}
	return encoded, nil
}

func isCloudProviderProtocol(protocol string) bool {
	switch strings.ToLower(strings.TrimSpace(protocol)) {
	case "doubao_rt", "bailian_rt", "moss_live", "minimax_tts":
		return true
	default:
		return false
	}
}

func isVoiceHubTTSProtocol(protocol string) bool {
	switch strings.ToLower(strings.TrimSpace(protocol)) {
	case "local_voxcpm", "local_ming", "openai_tts", "minimax_tts",
		"local_qwen3", "local_moss", "local_tts":
		return true
	default:
		return false
	}
}

func extraStringMap(m map[string]any) map[string]string {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		if s, ok := v.(string); ok {
			out[k] = strings.TrimSpace(s)
		}
	}
	return out
}

func probeHTTPVoicesEndpoint(ctx context.Context, client *http.Client, baseURL, apiKey string) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(baseURL, "/")+"/v1/voices", nil)
	if err != nil {
		return false
	}
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer func() {
		if cErr := resp.Body.Close(); cErr != nil {
			return
		}
	}()
	return resp.StatusCode >= 200 && resp.StatusCode < 300
}

func (p *Portal) probeVoiceSpeech(
	ctx context.Context,
	client *http.Client,
	category, protocol, baseURL, modelName, authScheme, authHeader string,
	extraCfg map[string]any,
	secret []byte,
) (bool, int64, string) {
	proto := strings.ToLower(strings.TrimSpace(protocol))
	if p.isOnPremNetMode() && isCloudProviderProtocol(proto) {
		return false, 0, speech.ErrCloudBlockedOnPrem.Error()
	}
	target := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	apiKey := ""
	if !strings.EqualFold(authScheme, "none") && len(secret) > 0 {
		apiKey = strings.TrimSpace(string(secret))
	}
	extraStr := extraStringMap(extraCfg)
	spk := ""
	if extraStr != nil {
		spk = nonEmptyOr(extraStr["speaker_id"], extraStr["speaker_ref"])
	}
	start := time.Now()
	switch proto {
	case "local_voxcpm":
		cli := speech.NewVoxCPMClient(target, apiKey, client)
		if wav, err := cli.SynthesizeWAV(ctx, speech.VoxCPMRequest{
			Text:       "您好",
			SpeakerRef: spk,
			Steps:      speech.VoxCPMStepsCall,
		}); err == nil && len(wav) >= 44 {
			return true, time.Since(start).Milliseconds(), "ok"
		} else if probeHTTPVoicesEndpoint(ctx, client, target, apiKey) {
			return true, time.Since(start).Milliseconds(), "voices endpoint ready"
		} else {
			return false, time.Since(start).Milliseconds(), err.Error()
		}

	case "local_ming":
		cli := speech.NewMingClient(target, apiKey, client)
		if wav, err := cli.SynthesizeWAV(ctx, speech.MingRequest{
			Text:       "您好",
			SpeakerRef: nonEmptyOr(spk, "lingguang"),
			Model:      modelName,
		}); err == nil && len(wav) >= 44 {
			return true, time.Since(start).Milliseconds(), "ok"
		} else if probeHTTPVoicesEndpoint(ctx, client, target, apiKey) {
			return true, time.Since(start).Milliseconds(), "voices endpoint ready"
		} else {
			return false, time.Since(start).Milliseconds(), err.Error()
		}

	case "openai_tts":
		cli := speech.NewOpenAISpeechClient(target, apiKey, client)
		if wav, err := cli.SynthesizeWAV(ctx, speech.OpenAISpeechRequest{
			Text:  "您好",
			Voice: nonEmptyOr(spk, "alloy"),
			Model: modelName,
		}); err == nil && len(wav) >= 44 {
			return true, time.Since(start).Milliseconds(), "ok"
		} else if probeHTTPVoicesEndpoint(ctx, client, target, apiKey) {
			return true, time.Since(start).Milliseconds(), "voices endpoint ready"
		} else {
			return false, time.Since(start).Milliseconds(), err.Error()
		}

	case "local_qwen3":
		cli := speech.NewQwen3TTSClient(target, apiKey, client)
		if wav, err := cli.SynthesizeWAV(ctx, speech.Qwen3TTSRequest{
			Mode:       "preset",
			Text:       "您好",
			SpeakerRef: nonEmptyOr(spk, "Serena"),
			Model:      modelName,
		}); err == nil && len(wav) >= 44 {
			return true, time.Since(start).Milliseconds(), "ok"
		} else if probeHTTPVoicesEndpoint(ctx, client, target, apiKey) {
			return true, time.Since(start).Milliseconds(), "voices endpoint ready"
		} else {
			return false, time.Since(start).Milliseconds(), err.Error()
		}

	case "local_moss":
		cli := speech.NewMOSSLocalClient(target, apiKey, client)
		if wav, err := cli.SynthesizeWAV(ctx, speech.MOSSLocalTTSRequest{
			Text:       "您好",
			SpeakerRef: nonEmptyOr(spk, "moss_default"),
			Model:      modelName,
		}); err == nil && len(wav) >= 44 {
			return true, time.Since(start).Milliseconds(), "ok"
		} else if probeHTTPVoicesEndpoint(ctx, client, target, apiKey) {
			return true, time.Since(start).Milliseconds(), "voices endpoint ready"
		} else {
			return false, time.Since(start).Milliseconds(), err.Error()
		}

	case "minimax_tts":
		cli := speech.NewCloudVoiceClient(p.edition, client)
		cred := speech.CloudVoiceCred{
			BaseURL:     target,
			APIKey:      apiKey,
			TargetModel: modelName,
			Extra:       extraStr,
		}
		if wav, err := cli.PreviewCloudVoice(ctx, speech.EngineMiniMaxCloud, cred, nonEmptyOr(spk, "female-shaonv"), modelName, "您好"); err == nil && len(wav) >= 44 {
			return true, time.Since(start).Milliseconds(), "ok"
		} else {
			return false, time.Since(start).Milliseconds(), err.Error()
		}

	default:
		return speech.ProbeSpeech(ctx, client, category, proto, target, modelName, authScheme, authHeader, extraCfg, secret)
	}
}

func (p *Portal) probeStoredVoiceSpeech(
	ctx context.Context,
	client *http.Client,
	opener vaultOpener,
	tid string,
	env store.ProviderCredEnvelope,
	extraMap map[string]any,
) (bool, int64, string) {
	if strings.EqualFold(env.AuthScheme, "none") || len(env.SecretEnc) == 0 {
		return p.probeVoiceSpeech(ctx, client, env.Category, env.Protocol, env.BaseURL, env.ModelName, env.AuthScheme, env.AuthHeader, extraMap, nil)
	}
	var (
		ok        bool
		latencyMS int64
		detail    string
	)
	err := opener.BorrowSecret(ctx, tid, "cred:"+env.Category, env.ManagedBy, env.CredID, env.DEKWrap, env.SecretEnc, func(plain []byte) error {
		buf := make([]byte, len(plain))
		copy(buf, plain)
		defer clear(buf)
		ok, latencyMS, detail = p.probeVoiceSpeech(ctx, client, env.Category, env.Protocol, env.BaseURL, env.ModelName, env.AuthScheme, env.AuthHeader, extraMap, buf)
		return nil
	})
	if err != nil {
		return false, 0, err.Error()
	}
	return ok, latencyMS, detail
}

func redactOpsCredForTenant(c store.ProviderCred) store.ProviderCred {
	if c.ManagedBy != "ops" {
		return c
	}
	c.BaseURL = ""
	c.ModelName = ""
	c.AuthHeader = ""
	c.SecretHint = ""
	c.ExtraCfg = json.RawMessage(`{}`)
	return c
}

func redactOpsTrunkForTenant(t store.Trunk) store.Trunk {
	if t.ManagedBy != "ops" {
		return t
	}
	t.Host = ""
	t.Port = 0
	t.AuthUser = ""
	t.SecretHint = ""
	t.RegSourceAddr = ""
	t.RegContactURI = ""
	t.RegUserAgent = ""
	return t
}

func (p *Portal) handleCreds(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if p.store == nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, "store unavailable")
		return
	}
	switch r.Method {
	case http.MethodGet:
		p.listCredsForTenant(w, r, ac.Claims.TID, false)
	case http.MethodPost:
		if ac.Claims.Role != "org_admin" {
			writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "org_admin required")
			return
		}
		p.upsertCredForTenant(w, r, ac, ac.Claims.TID, "", "tenant", ac.Claims.Role)
	default:
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "GET or POST required")
	}
}

func (p *Portal) handleCredsSubroute(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if p.store == nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, "store unavailable")
		return
	}
	if ac.Claims.Role != "org_admin" {
		writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "org_admin required")
		return
	}
	credID := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/v1/creds/"), "/")
	if credID == "" || strings.Contains(credID, "/") {
		writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "unknown cred route")
		return
	}
	switch r.Method {
	case http.MethodPatch, http.MethodPut:
		p.upsertCredForTenant(w, r, ac, ac.Claims.TID, credID, "tenant", ac.Claims.Role)
	case http.MethodDelete:
		p.deleteCredForTenant(w, r, ac, ac.Claims.TID, credID, ac.Claims.Role)
	default:
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "PATCH or DELETE required")
	}
}

func (p *Portal) handleOpsTenantCreds(w http.ResponseWriter, r *http.Request, ac *authCtx, targetTID, tail string) {
	credID := strings.Trim(tail, "/")
	switch {
	case credID == "" && r.Method == http.MethodGet:
		p.listCredsForTenant(w, r, targetTID, true)
	case credID == "" && r.Method == http.MethodPost:
		p.upsertCredForTenant(w, r, ac, targetTID, "", "ops", "super_admin")
	case credID != "" && !strings.Contains(credID, "/") && (r.Method == http.MethodPatch || r.Method == http.MethodPut):
		p.upsertCredForTenant(w, r, ac, targetTID, credID, "ops", "super_admin")
	case credID != "" && !strings.Contains(credID, "/") && r.Method == http.MethodDelete:
		p.deleteCredForTenant(w, r, ac, targetTID, credID, "super_admin")
	default:
		writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "unknown ops tenant cred route")
	}
}

func (p *Portal) listCredsForTenant(w http.ResponseWriter, r *http.Request, tid string, isOps bool) {
	cat := strings.TrimSpace(r.URL.Query().Get("category"))
	list, err := p.store.ListProviderCreds(r.Context(), tid, cat)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
		return
	}
	if list == nil {
		list = []store.ProviderCred{}
	}
	if !isOps {
		for i := range list {
			list[i] = redactOpsCredForTenant(list[i])
		}
	}
	modelMode := tenant.DomainTenantSelf
	allowFallback := true
	if t, tErr := p.store.GetTenant(r.Context(), tid); tErr == nil {
		if t.ModelMode != "" {
			modelMode = t.ModelMode
		}
		allowFallback = t.AllowGlobalFallback
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"creds":                 list,
		"model_mode":            modelMode,
		"allow_global_fallback": allowFallback,
	})
}

type credUpsertReq struct {
	ID         string          `json:"id"`
	Category   string          `json:"category"`
	Protocol   string          `json:"protocol"`
	Name       string          `json:"name"`
	BaseURL    string          `json:"base_url"`
	ModelName  string          `json:"model_name"`
	AuthScheme string          `json:"auth_scheme"`
	AuthHeader string          `json:"auth_header"`
	ExtraCfg   json.RawMessage `json:"extra_cfg"`
	Secret     string          `json:"secret"`
	Priority   int16           `json:"priority"`
	IsDefault  *bool           `json:"is_default"`
	Enabled    *bool           `json:"enabled"`
}

func (p *Portal) upsertCredForTenant(w http.ResponseWriter, r *http.Request, ac *authCtx, tid, pathID, managedBy, callerRole string) {
	var req credUpsertReq
	if err := json.Unmarshal(ac.RawBody, &req); err != nil {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid provider cred json")
		return
	}
	if managedBy != "ops" {
		if t, tErr := p.store.GetTenant(r.Context(), tid); tErr == nil && t.ModelMode == tenant.DomainOpsManaged {
			writeError(w, r, http.StatusConflict, ErrCodeCredLockedByOps, "model credentials locked by platform ops")
			return
		}
	}
	if len(req.ExtraCfg) > 0 {
		if err := seal.ValidateExtraCfg(req.ExtraCfg); err != nil {
			writeError(w, r, http.StatusUnprocessableEntity, ErrCodeSensitiveExtraCfg, "extra_cfg contains sensitive key")
			return
		}
	}

	credID := nonEmptyOr(pathID, req.ID)
	var existing *store.ProviderCred
	if credID != "" {
		if cur, err := p.store.GetProviderCred(r.Context(), tid, credID); err == nil {
			existing = &cur
		}
	}
	if existing != nil && existing.ManagedBy == "ops" && callerRole != "super_admin" {
		writeError(w, r, http.StatusConflict, ErrCodeCredLockedByOps, "ops-managed credential cannot be modified by tenant")
		return
	}

	var in store.ProviderCred
	if existing != nil {
		in = *existing
	} else {
		if credID == "" {
			var b [8]byte
			_, _ = rand.Read(b[:])
			credID = "prc_" + hex.EncodeToString(b[:])
		}
		in.ID = credID
		in.ManagedBy = managedBy
		in.AuthScheme = "bearer"
		in.AuthHeader = "Authorization"
		in.Priority = 1
		in.Enabled = true
	}
	if strings.TrimSpace(req.Category) != "" {
		in.Category = strings.TrimSpace(req.Category)
	}
	if strings.TrimSpace(req.Protocol) != "" {
		in.Protocol = strings.ToLower(strings.TrimSpace(req.Protocol))
	}
	if strings.TrimSpace(req.Name) != "" {
		in.Name = strings.TrimSpace(req.Name)
	}
	newBaseURL := in.BaseURL
	if strings.TrimSpace(req.BaseURL) != "" {
		newBaseURL = strings.TrimSpace(req.BaseURL)
	}
	if strings.TrimSpace(req.ModelName) != "" {
		in.ModelName = strings.TrimSpace(req.ModelName)
	}
	if strings.TrimSpace(req.AuthScheme) != "" {
		in.AuthScheme = strings.TrimSpace(req.AuthScheme)
	}
	newAuthHeader := in.AuthHeader
	if strings.TrimSpace(req.AuthHeader) != "" {
		newAuthHeader = strings.TrimSpace(req.AuthHeader)
	}
	if len(req.ExtraCfg) > 0 {
		in.ExtraCfg = req.ExtraCfg
	}
	if req.Priority > 0 {
		in.Priority = req.Priority
	}
	if req.IsDefault != nil {
		in.IsDefault = *req.IsDefault
	}
	if req.Enabled != nil {
		in.Enabled = *req.Enabled
	}

	if newBaseURL == "" || in.Category == "" || in.Protocol == "" || in.Name == "" {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "category, protocol, name, and base_url required")
		return
	}
	if !isValidProviderProtocol(in.Protocol) {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "unsupported provider protocol: "+in.Protocol)
		return
	}
	if in.Protocol == llm.ProtocolLocalOmni {
		if !strings.EqualFold(in.Category, "realtime") {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "local_omni requires category realtime")
			return
		}
		if err := p.netPolicy.CheckLocalOmniURL(newBaseURL); err != nil {
			writeError(w, r, http.StatusUnprocessableEntity, ErrCodeSSRFBlocked, "local_omni endpoint url blocked by network security policy")
			return
		}
		normExtra, err := normalizeLocalOmniExtraCfg(in.ExtraCfg)
		if err != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, err.Error())
			return
		}
		in.ExtraCfg = normExtra
	} else {
		if err := p.netPolicy.CheckURL(newBaseURL); err != nil {
			writeError(w, r, http.StatusUnprocessableEntity, ErrCodeSSRFBlocked, "endpoint url blocked by network security policy")
			return
		}
	}

	plainSecret := strings.TrimSpace(req.Secret)
	if existing != nil && existing.HasSecret && plainSecret == "" && in.AuthScheme != "none" {
		if seal.EndpointOriginChanged(existing.BaseURL, newBaseURL, existing.AuthHeader, newAuthHeader) {
			writeError(w, r, http.StatusUnprocessableEntity, ErrCodeSecretRequiredOnHost, "secret required when changing endpoint origin or auth header")
			return
		}
	}
	in.BaseURL = newBaseURL
	in.AuthHeader = newAuthHeader

	if in.AuthScheme == "none" {
		in.SecretEnc = nil
		in.SecretHint = ""
	} else if plainSecret != "" {
		plainBytes := []byte(plainSecret)
		defer clear(plainBytes)
		dekWrap, err := p.vault.EnsureTenantDEKWrap(r.Context(), p.store, tid)
		if err != nil {
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, "wrap tenant dek: "+err.Error())
			return
		}
		sealed, err := p.vault.SealSecret(dekWrap, seal.CredAAD{
			TenantID:  tid,
			Kind:      "cred:" + in.Category,
			ManagedBy: in.ManagedBy,
			RecordID:  in.ID,
		}, plainBytes)
		if err != nil {
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, "seal cred secret: "+err.Error())
			return
		}
		in.SecretEnc = sealed
		in.SecretHint = seal.SecretHint(plainSecret)
	} else if existing == nil || !existing.HasSecret {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "secret required for authenticated credential")
		return
	}

	saved, err := p.store.UpsertProviderCred(r.Context(), tid, in, callerRole)
	if err != nil {
		if errors.Is(err, store.ErrOpsManagedLocked) {
			writeError(w, r, http.StatusConflict, ErrCodeCredLockedByOps, "model credentials locked by platform ops")
			return
		}
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, err.Error())
		return
	}
	_ = p.store.AppendAudit(r.Context(), tid, store.AuditEntry{
		ActorID:    ac.Claims.UID,
		ActorRole:  ac.Claims.Role,
		DeviceID:   ac.Claims.DID,
		AuthFactor: ac.AuthFactor,
		Action:     "cred.upsert",
		TargetKind: "provider_cred",
		TargetID:   saved.ID,
		IPAddr:     clientIPFromRequest(r),
	})
	status := http.StatusOK
	if existing == nil {
		status = http.StatusCreated
	}
	writeJSON(w, status, saved)
}

func (p *Portal) deleteCredForTenant(w http.ResponseWriter, r *http.Request, ac *authCtx, tid, credID, callerRole string) {
	if callerRole != "super_admin" {
		if t, tErr := p.store.GetTenant(r.Context(), tid); tErr == nil && t.ModelMode == tenant.DomainOpsManaged {
			writeError(w, r, http.StatusConflict, ErrCodeCredLockedByOps, "model credentials locked by platform ops")
			return
		}
	}
	if err := p.store.DeleteProviderCred(r.Context(), tid, credID, callerRole); err != nil {
		if errors.Is(err, store.ErrOpsManagedLocked) {
			writeError(w, r, http.StatusConflict, ErrCodeCredLockedByOps, "ops-managed credential cannot be deleted")
			return
		}
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "credential not found")
			return
		}
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
		return
	}
	_ = p.store.AppendAudit(r.Context(), tid, store.AuditEntry{
		ActorID:    ac.Claims.UID,
		ActorRole:  ac.Claims.Role,
		DeviceID:   ac.Claims.DID,
		AuthFactor: ac.AuthFactor,
		Action:     "cred.delete",
		TargetKind: "provider_cred",
		TargetID:   credID,
		IPAddr:     clientIPFromRequest(r),
	})
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": credID})
}

func (p *Portal) handleProvidersSubroute(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if r.Method != http.MethodPost {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "POST required")
		return
	}
	if ac.Claims.Role != "org_admin" && ac.Claims.Role != "supervisor" && ac.Claims.Role != "super_admin" {
		writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "admin role required")
		return
	}
	act := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/v1/providers/"), "/")
	switch act {
	case "scan":
		if p.edition != EditionOnPrem {
			writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "local compute scan is onprem only")
			return
		}
		var req struct {
			Hosts []string `json:"hosts"`
		}
		if len(ac.RawBody) > 0 {
			_ = json.Unmarshal(ac.RawBody, &req)
		}
		client := p.netPolicy.SafeHTTPClient(2500 * time.Millisecond)
		eps, err := llm.SniffLocal(r.Context(), client, llm.SniffReq{
			Hosts:   req.Hosts,
			Timeout: 2500 * time.Millisecond,
		})
		if err != nil {
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
			return
		}
		if eps == nil {
			eps = []llm.SniffEndpoint{}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"endpoints": eps,
			"items":     eps,
		})

	case "test":
		p.handleProviderTest(w, r, ac)

	default:
		writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "unknown provider action")
	}
}

func (p *Portal) handleProviderTest(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	var req struct {
		TenantID   string         `json:"tenant_id"`
		CredID     string         `json:"cred_id"`
		ID         string         `json:"id"`
		Category   string         `json:"category"`
		Protocol   string         `json:"protocol"`
		BaseURL    string         `json:"base_url"`
		ModelName  string         `json:"model_name"`
		AuthScheme string         `json:"auth_scheme"`
		AuthHeader string         `json:"auth_header"`
		ExtraCfg   map[string]any `json:"extra_cfg"`
		Secret     string         `json:"secret"`
	}
	if err := json.Unmarshal(ac.RawBody, &req); err != nil {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid provider test json")
		return
	}
	tid := ac.Claims.TID
	if ac.Claims.Role == "super_admin" && strings.TrimSpace(req.TenantID) != "" {
		tid = strings.TrimSpace(req.TenantID)
	}
	client := p.netPolicy.SafeHTTPClient(5 * time.Second)
	opener := vaultOpener{v: p.vault}

	if credID := nonEmptyOr(req.CredID, req.ID); credID != "" && p.store != nil {
		env, err := p.store.GetProviderCredSecret(r.Context(), tid, credID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "credential not found")
				return
			}
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
			return
		}
		if p.isOnPremNetMode() && isCloudProviderProtocol(env.Protocol) {
			writeError(w, r, http.StatusForbidden, errCodeCloudBlockedOnPrem, "cloud provider probe is blocked in onprem mode")
			return
		}
		probeClient := client
		if strings.EqualFold(env.Protocol, llm.ProtocolLocalOmni) {
			if err := p.netPolicy.CheckLocalOmniURL(env.BaseURL); err != nil {
				writeError(w, r, http.StatusUnprocessableEntity, ErrCodeSSRFBlocked, "local_omni endpoint url blocked by network security policy")
				return
			}
			probeClient = p.netPolicy.SafeLocalOmniClient(5 * time.Second)
		} else if err := p.netPolicy.CheckURL(env.BaseURL); err != nil {
			writeError(w, r, http.StatusUnprocessableEntity, ErrCodeSSRFBlocked, "endpoint url blocked by network security policy")
			return
		}
		var extraMap map[string]any
		if len(env.ExtraCfg) > 0 {
			_ = json.Unmarshal(env.ExtraCfg, &extraMap)
		}
		if strings.EqualFold(env.Protocol, llm.ProtocolLocalOmni) {
			normMap, err := normalizeLocalOmniExtraMap(extraMap)
			if err != nil {
				writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, err.Error())
				return
			}
			extraMap = normMap
		}
		var ok bool
		var latencyMS int64
		var detail, compat string
		if env.Category == "chat" {
			res := llm.ProbeStoredChat(r.Context(), probeClient, opener, llm.CredEntry{
				ID:         env.CredID,
				TenantID:   tid,
				Category:   env.Category,
				Protocol:   env.Protocol,
				BaseURL:    env.BaseURL,
				ModelName:  env.ModelName,
				AuthScheme: env.AuthScheme,
				AuthHeader: env.AuthHeader,
				ExtraCfg:   extraMap,
				SecretEnc:  env.SecretEnc,
				ManagedBy:  env.ManagedBy,
				DEKWrap:    env.DEKWrap,
			})
			ok, latencyMS, detail, compat = res.OK, res.FirstTokenMs, res.Detail, res.CompatMode
		} else if isVoiceHubTTSProtocol(env.Protocol) {
			ok, latencyMS, detail = p.probeStoredVoiceSpeech(r.Context(), probeClient, opener, tid, env, extraMap)
		} else {
			ok, latencyMS, detail = speech.ProbeStoredSpeech(r.Context(), probeClient, opener, speech.SpeechCred{
				ID:         env.CredID,
				TenantID:   tid,
				Category:   env.Category,
				Protocol:   env.Protocol,
				BaseURL:    env.BaseURL,
				ModelName:  env.ModelName,
				AuthScheme: env.AuthScheme,
				AuthHeader: env.AuthHeader,
				ExtraCfg:   extraMap,
				SecretEnc:  env.SecretEnc,
				ManagedBy:  env.ManagedBy,
				DEKWrap:    env.DEKWrap,
			})
		}
		statusStr := "failed"
		if ok {
			statusStr = "ok"
		}
		rtt := int(latencyMS)
		_ = p.store.UpdateProviderCredProbe(r.Context(), tid, credID, store.ProviderCredProbeUpdate{
			Status: statusStr,
			RTTMS:  &rtt,
			Detail: detail,
		})
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":             ok,
			"status":         statusStr,
			"cred_id":        credID,
			"first_token_ms": latencyMS,
			"latency_ms":     latencyMS,
			"detail":         detail,
			"compat_mode":    compat,
		})
		return
	}

	if strings.TrimSpace(req.BaseURL) == "" {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "cred_id or base_url required")
		return
	}
	proto := strings.ToLower(strings.TrimSpace(req.Protocol))
	if proto != "" && !isValidProviderProtocol(proto) {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "unsupported provider protocol: "+proto)
		return
	}
	if p.isOnPremNetMode() && isCloudProviderProtocol(proto) {
		writeError(w, r, http.StatusForbidden, errCodeCloudBlockedOnPrem, "cloud provider probe is blocked in onprem mode")
		return
	}
	cat := nonEmptyOr(req.Category, "chat")
	probeClient := client
	extraCfg := req.ExtraCfg
	if proto == llm.ProtocolLocalOmni {
		if strings.TrimSpace(req.Category) == "" {
			cat = "realtime"
		} else if !strings.EqualFold(req.Category, "realtime") {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "local_omni requires category realtime")
			return
		}
		if err := p.netPolicy.CheckLocalOmniURL(req.BaseURL); err != nil {
			writeError(w, r, http.StatusUnprocessableEntity, ErrCodeSSRFBlocked, "local_omni endpoint url blocked by network security policy")
			return
		}
		normMap, err := normalizeLocalOmniExtraMap(req.ExtraCfg)
		if err != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, err.Error())
			return
		}
		extraCfg = normMap
		probeClient = p.netPolicy.SafeLocalOmniClient(5 * time.Second)
	} else if err := p.netPolicy.CheckURL(req.BaseURL); err != nil {
		writeError(w, r, http.StatusUnprocessableEntity, ErrCodeSSRFBlocked, "endpoint url blocked by network security policy")
		return
	}
	secretBytes := []byte(strings.TrimSpace(req.Secret))
	defer clear(secretBytes)
	if cat == "chat" {
		res := llm.ProbeChat(r.Context(), probeClient, llm.ProbeReq{
			Protocol:   nonEmptyOr(proto, "openai_compat"),
			BaseURL:    strings.TrimSpace(req.BaseURL),
			ModelName:  strings.TrimSpace(req.ModelName),
			AuthScheme: nonEmptyOr(req.AuthScheme, "bearer"),
			AuthHeader: nonEmptyOr(req.AuthHeader, "Authorization"),
			ExtraCfg:   extraCfg,
			Secret:     secretBytes,
		})
		writeJSON(w, http.StatusOK, res)
		return
	}
	var (
		ok        bool
		latencyMS int64
		detail    string
	)
	if isVoiceHubTTSProtocol(proto) {
		ok, latencyMS, detail = p.probeVoiceSpeech(
			r.Context(), probeClient, cat, proto, strings.TrimSpace(req.BaseURL),
			strings.TrimSpace(req.ModelName), nonEmptyOr(req.AuthScheme, "bearer"), nonEmptyOr(req.AuthHeader, "Authorization"),
			extraCfg, secretBytes,
		)
	} else {
		ok, latencyMS, detail = speech.ProbeSpeech(
			r.Context(), probeClient, cat, proto, strings.TrimSpace(req.BaseURL),
			strings.TrimSpace(req.ModelName), nonEmptyOr(req.AuthScheme, "bearer"), nonEmptyOr(req.AuthHeader, "Authorization"),
			extraCfg, secretBytes,
		)
	}
	statusStr := "failed"
	if ok {
		statusStr = "ok"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":             ok,
		"status":         statusStr,
		"first_token_ms": latencyMS,
		"latency_ms":     latencyMS,
		"detail":         detail,
	})
}

func (p *Portal) handleTrunks(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if p.store == nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, "store unavailable")
		return
	}
	switch r.Method {
	case http.MethodGet:
		p.listTrunksForTenant(w, r, ac.Claims.TID, false)
	case http.MethodPost:
		if ac.Claims.Role != "org_admin" {
			writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "org_admin required")
			return
		}
		p.upsertTrunkForTenant(w, r, ac, ac.Claims.TID, "", "tenant", ac.Claims.Role)
	default:
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "GET or POST required")
	}
}

func (p *Portal) handleTrunksSubroute(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if p.store == nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, "store unavailable")
		return
	}
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/v1/trunks/"), "/")
	if rest == "scan" && r.Method == http.MethodPost {
		if ac.Claims.Role != "org_admin" && ac.Claims.Role != "supervisor" {
			writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "org_admin or supervisor required")
			return
		}
		if p.edition != EditionOnPrem {
			writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "lan gateway scan is onprem only")
			return
		}
		var req struct {
			CIDR  string `json:"cidr"`
			Ports []int  `json:"ports"`
		}
		if len(ac.RawBody) > 0 {
			_ = json.Unmarshal(ac.RawBody, &req)
		}
		hits, err := sip.ScanLANGateways(r.Context(), sip.ScanRequest{
			CIDR:        strings.TrimSpace(req.CIDR),
			Ports:       req.Ports,
			DialControl: p.netPolicy.DialControl(),
		})
		if err != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, err.Error())
			return
		}
		type scanHitItem struct {
			IP         string `json:"ip"`
			Port       int    `json:"port"`
			Transport  string `json:"transport"`
			SIPCode    int    `json:"sip_code"`
			RTTMS      int    `json:"rtt_ms"`
			UserAgent  string `json:"user_agent,omitempty"`
			VendorHint string `json:"vendor_hint"`
		}
		out := make([]scanHitItem, 0, len(hits))
		for _, h := range hits {
			out = append(out, scanHitItem{
				IP:         h.IP,
				Port:       h.Port,
				Transport:  h.Transport,
				SIPCode:    h.SIPCode,
				RTTMS:      h.RTTMS,
				UserAgent:  h.UserAgent,
				VendorHint: h.VendorHint,
			})
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"gateways": out,
			"hits":     out,
		})
		return
	}

	parts := strings.SplitN(rest, "/", 2)
	if len(parts) == 1 && parts[0] != "" {
		if ac.Claims.Role != "org_admin" {
			writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "org_admin required")
			return
		}
		switch r.Method {
		case http.MethodPatch, http.MethodPut:
			p.upsertTrunkForTenant(w, r, ac, ac.Claims.TID, parts[0], "tenant", ac.Claims.Role)
		case http.MethodDelete:
			p.deleteTrunkForTenant(w, r, ac, ac.Claims.TID, parts[0], ac.Claims.Role)
		default:
			writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "PATCH or DELETE required")
		}
		return
	}

	if len(parts) != 2 || parts[0] == "" {
		writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "unknown trunk route")
		return
	}
	if ac.Claims.Role != "org_admin" && ac.Claims.Role != "supervisor" {
		writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "org_admin or supervisor required")
		return
	}
	trunkID, act := parts[0], parts[1]
	target, err := p.store.GetTrunk(r.Context(), ac.Claims.TID, trunkID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "trunk not found")
			return
		}
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
		return
	}
	switch {
	case act == "quiet-hours" && r.Method == http.MethodPut:
		if len(ac.RawBody) == 0 || !json.Valid(ac.RawBody) {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "valid quiet_hours json required")
			return
		}
		target.QuietHours = ac.RawBody
		updated, uErr := p.store.UpsertTrunkAs(r.Context(), ac.Claims.TID, target, ac.Claims.Role)
		if uErr != nil {
			if errors.Is(uErr, store.ErrOpsManagedLocked) {
				writeError(w, r, http.StatusConflict, ErrCodeSIPLockedByOps, "sip trunk locked by platform ops")
				return
			}
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, uErr.Error())
			return
		}
		writeJSON(w, http.StatusOK, updated)

	case act == "test" && r.Method == http.MethodPost:
		host := strings.TrimSpace(target.Host)
		port := target.Port
		if target.Mode == "reverse_reg" && host == "" && target.RegSourceAddr != "" {
			host = target.RegSourceAddr
		}
		res := sip.ProbeOptions(r.Context(), sip.ProbeTarget{
			Host:        host,
			Port:        port,
			Transport:   nonEmptyOr(target.Transport, "udp"),
			Timeout:     sip.DefaultProbeTimeout,
			DialControl: p.netPolicy.DialControl(),
		})
		rtt := res.RTTMS
		_ = p.store.UpdateTrunkProbe(r.Context(), ac.Claims.TID, target.ID, store.TrunkProbeUpdate{
			Status: res.Status,
			RTTMS:  &rtt,
			Detail: res.Detail,
		})
		_ = p.store.AppendAudit(r.Context(), ac.Claims.TID, store.AuditEntry{
			ActorID:    ac.Claims.UID,
			ActorRole:  ac.Claims.Role,
			DeviceID:   ac.Claims.DID,
			AuthFactor: ac.AuthFactor,
			Action:     "trunk.test",
			TargetKind: "trunk",
			TargetID:   target.ID,
			IPAddr:     clientIPFromRequest(r),
		})
		respHost := target.Host
		respPort := res.Port
		respUA := res.UserAgent
		respDetail := res.Detail
		if target.ManagedBy == "ops" && ac.Claims.Role != "super_admin" {
			respHost = ""
			respPort = 0
			respUA = ""
			if res.Reachable {
				respDetail = "平台托管线路连通正常"
			} else {
				respDetail = "平台托管线路暂不可达"
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":          res.Reachable,
			"trunk_id":    target.ID,
			"host":        respHost,
			"port":        respPort,
			"transport":   res.Transport,
			"status":      res.Status,
			"sip_code":    res.SIPCode,
			"rtt_ms":      res.RTTMS,
			"user_agent":  respUA,
			"vendor_hint": res.VendorHint,
			"detail":      respDetail,
		})
	default:
		writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "unknown trunk action")
	}
}

func (p *Portal) handleOpsTenantTrunks(w http.ResponseWriter, r *http.Request, ac *authCtx, targetTID, tail string) {
	trunkID := strings.Trim(tail, "/")
	switch {
	case trunkID == "" && r.Method == http.MethodGet:
		p.listTrunksForTenant(w, r, targetTID, true)
	case trunkID == "" && r.Method == http.MethodPost:
		p.upsertTrunkForTenant(w, r, ac, targetTID, "", "ops", "super_admin")
	case trunkID != "" && !strings.Contains(trunkID, "/") && (r.Method == http.MethodPatch || r.Method == http.MethodPut):
		p.upsertTrunkForTenant(w, r, ac, targetTID, trunkID, "ops", "super_admin")
	case trunkID != "" && !strings.Contains(trunkID, "/") && r.Method == http.MethodDelete:
		p.deleteTrunkForTenant(w, r, ac, targetTID, trunkID, "super_admin")
	default:
		writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "unknown ops tenant trunk route")
	}
}

func (p *Portal) listTrunksForTenant(w http.ResponseWriter, r *http.Request, tid string, isOps bool) {
	list, err := p.store.ListTrunks(r.Context(), tid)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
		return
	}
	if list == nil {
		list = []store.Trunk{}
	}
	if !isOps {
		for i := range list {
			list[i] = redactOpsTrunkForTenant(list[i])
		}
	}
	sipMode := tenant.DomainTenantSelf
	allowFallback := true
	if t, tErr := p.store.GetTenant(r.Context(), tid); tErr == nil {
		if t.SIPMode != "" {
			sipMode = t.SIPMode
		}
		allowFallback = t.AllowGlobalFallback
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"trunks":                list,
		"sip_mode":              sipMode,
		"allow_global_fallback": allowFallback,
	})
}

type trunkUpsertReq struct {
	ID          string          `json:"id"`
	Name        string          `json:"name"`
	Mode        string          `json:"mode"`
	Host        string          `json:"host"`
	Port        int             `json:"port"`
	Transport   string          `json:"transport"`
	Callers     []string        `json:"callers"`
	Region      string          `json:"region"`
	CPSLimit    int             `json:"cps_limit"`
	MaxLines    int             `json:"max_lines"`
	InboundResv *int            `json:"inbound_resv"`
	RetryCap24h int             `json:"retry_cap_24h"`
	NullCoolSec int             `json:"null_cool_sec"`
	QuietHours  json.RawMessage `json:"quiet_hours"`
	Enabled     *bool           `json:"enabled"`
	AuthUser    string          `json:"auth_user"`
	Secret      string          `json:"secret"`
}

func (p *Portal) upsertTrunkForTenant(w http.ResponseWriter, r *http.Request, ac *authCtx, tid, pathID, managedBy, callerRole string) {
	var req trunkUpsertReq
	if err := json.Unmarshal(ac.RawBody, &req); err != nil {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid trunk json")
		return
	}
	if managedBy != "ops" {
		if t, tErr := p.store.GetTenant(r.Context(), tid); tErr == nil && t.SIPMode == tenant.DomainOpsManaged {
			writeError(w, r, http.StatusConflict, ErrCodeSIPLockedByOps, "sip trunks locked by platform ops")
			return
		}
	}

	trunkID := nonEmptyOr(pathID, req.ID)
	var existing *store.Trunk
	if trunkID != "" {
		if cur, err := p.store.GetTrunk(r.Context(), tid, trunkID); err == nil {
			existing = &cur
		}
	}
	if existing != nil && existing.ManagedBy == "ops" && callerRole != "super_admin" {
		writeError(w, r, http.StatusConflict, ErrCodeSIPLockedByOps, "ops-managed trunk cannot be modified by tenant")
		return
	}

	var in store.Trunk
	if existing != nil {
		in = *existing
	} else {
		if trunkID == "" {
			var b [8]byte
			_, _ = rand.Read(b[:])
			trunkID = "trk_" + hex.EncodeToString(b[:])
		}
		in.ID = trunkID
		in.ManagedBy = managedBy
		in.Mode = "static"
		in.Port = 5060
		in.Transport = "udp"
		in.InboundResv = 4
		in.Enabled = true
	}
	if strings.TrimSpace(req.Name) != "" {
		in.Name = strings.TrimSpace(req.Name)
	}
	if strings.TrimSpace(req.Mode) != "" {
		in.Mode = strings.TrimSpace(req.Mode)
	}
	newHost := in.Host
	if req.Host != "" || in.Mode == "reverse_reg" {
		newHost = strings.TrimSpace(req.Host)
	}
	newPort := in.Port
	if req.Port > 0 {
		newPort = req.Port
	}
	if strings.TrimSpace(req.Transport) != "" {
		in.Transport = strings.TrimSpace(req.Transport)
	}
	if req.Callers != nil {
		in.Callers = req.Callers
	}
	if strings.TrimSpace(req.Region) != "" {
		in.Region = strings.TrimSpace(req.Region)
	}
	if req.CPSLimit > 0 {
		in.CPSLimit = req.CPSLimit
	}
	if req.MaxLines > 0 {
		in.MaxLines = req.MaxLines
	}
	if req.InboundResv != nil {
		if *req.InboundResv < 0 {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "inbound_resv must be >= 0")
			return
		}
		in.InboundResv = *req.InboundResv
	}
	in.InboundResv = clampInboundResv(in.InboundResv, in.MaxLines)
	if req.RetryCap24h > 0 {
		in.RetryCap24h = req.RetryCap24h
	}
	if req.NullCoolSec > 0 {
		in.NullCoolSec = req.NullCoolSec
	}
	if len(req.QuietHours) > 0 && json.Valid(req.QuietHours) {
		in.QuietHours = req.QuietHours
	}
	if req.Enabled != nil {
		in.Enabled = *req.Enabled
	}
	if strings.TrimSpace(req.AuthUser) != "" {
		in.AuthUser = strings.TrimSpace(req.AuthUser)
	}

	plainSecret := strings.TrimSpace(req.Secret)
	oneTimeSecret := ""
	if in.Mode == "reverse_reg" && existing == nil && in.AuthUser == "" && plainSecret == "" {
		genUser, genSec, gErr := sip.GenerateReverseCreds(tid)
		if gErr != nil {
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, "generate reverse_reg creds")
			return
		}
		in.AuthUser = genUser
		plainSecret = genSec
		oneTimeSecret = genSec
	}

	if existing != nil && existing.HasSecret && plainSecret == "" {
		if seal.SIPTargetChanged(existing.Host, existing.Port, newHost, newPort) {
			writeError(w, r, http.StatusUnprocessableEntity, ErrCodeSecretRequiredOnHost, "secret required when changing trunk host or port")
			return
		}
	}
	in.Host = newHost
	in.Port = newPort

	if plainSecret != "" {
		plainBytes := []byte(plainSecret)
		defer clear(plainBytes)
		dekWrap, err := p.vault.EnsureTenantDEKWrap(r.Context(), p.store, tid)
		if err != nil {
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, "wrap tenant dek: "+err.Error())
			return
		}
		sealed, err := p.vault.SealSecret(dekWrap, seal.CredAAD{
			TenantID:  tid,
			Kind:      "trunk",
			ManagedBy: in.ManagedBy,
			RecordID:  in.ID,
		}, plainBytes)
		if err != nil {
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, "seal trunk secret: "+err.Error())
			return
		}
		in.SecretEnc = sealed
		in.SecretHint = seal.SecretHint(plainSecret)
	}

	saved, err := p.store.UpsertTrunkAs(r.Context(), tid, in, callerRole)
	if err != nil {
		if errors.Is(err, store.ErrOpsManagedLocked) {
			writeError(w, r, http.StatusConflict, ErrCodeSIPLockedByOps, "sip trunks locked by platform ops")
			return
		}
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, err.Error())
		return
	}
	if oneTimeSecret != "" {
		writeJSON(w, http.StatusCreated, map[string]any{
			"trunk":       saved,
			"id":          saved.ID,
			"auth_user":   saved.AuthUser,
			"auth_secret": oneTimeSecret,
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"trunk":       saved,
		"id":          saved.ID,
		"auth_user":   saved.AuthUser,
		"auth_secret": "",
	})
}

func (p *Portal) deleteTrunkForTenant(w http.ResponseWriter, r *http.Request, ac *authCtx, tid, trunkID, callerRole string) {
	if callerRole != "super_admin" {
		if t, tErr := p.store.GetTenant(r.Context(), tid); tErr == nil && t.SIPMode == tenant.DomainOpsManaged {
			writeError(w, r, http.StatusConflict, ErrCodeSIPLockedByOps, "sip trunks locked by platform ops")
			return
		}
	}
	if err := p.store.DeleteTrunk(r.Context(), tid, trunkID, callerRole); err != nil {
		if errors.Is(err, store.ErrOpsManagedLocked) {
			writeError(w, r, http.StatusConflict, ErrCodeSIPLockedByOps, "ops-managed trunk cannot be deleted")
			return
		}
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "trunk not found")
			return
		}
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
		return
	}
	_ = p.store.AppendAudit(r.Context(), tid, store.AuditEntry{
		ActorID:    ac.Claims.UID,
		ActorRole:  ac.Claims.Role,
		DeviceID:   ac.Claims.DID,
		AuthFactor: ac.AuthFactor,
		Action:     "trunk.delete",
		TargetKind: "trunk",
		TargetID:   trunkID,
		IPAddr:     clientIPFromRequest(r),
	})
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": trunkID})
}
