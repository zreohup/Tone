package api

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"tone/internal/mcp"
	"tone/internal/outbox"
	"tone/internal/store"
	"tone/internal/tenant"
)

func (p *Portal) handleCallsSubroute(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/v1/calls/")
	parts := strings.SplitN(strings.Trim(rest, "/"), "/", 2)
	if len(parts) != 2 || parts[0] == "" {
		writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "invalid call route")
		return
	}
	callID, action := parts[0], parts[1]

	switch action {
	case "claim":
		p.handleCallClaim(w, r, ac, callID)
	case "detail":
		p.handleCallDetail(w, r, ac, callID)
	case "stream":
		p.handleCallStream(w, r, ac, callID)
	case "record":
		p.handleCallRecord(w, r, ac, callID)
	case "unlock-gate":
		p.handleCallUnlockGate(w, r, ac, callID)
	case "grant-support":
		p.handleCallGrantSupport(w, r, ac, callID)
	case "export-evidence":
		p.handleCallExportEvidence(w, r, ac, callID)
	case "voice-ticket":
		p.handleCallVoiceTicket(w, r, ac, callID)
	default:
		writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "unknown call action")
	}
}

func (p *Portal) checkCallPrivacyAccess(r *http.Request, ac *authCtx, callID string) bool {
	if ac.Claims.Role != "super_admin" {
		return true
	}
	code := strings.TrimSpace(r.Header.Get("X-Tone-Support-Grant"))
	if code == "" {
		code = strings.TrimSpace(r.URL.Query().Get("support_grant"))
	}
	if code == "" || p.kv == nil {
		return false
	}
	if _, ok, err := p.kv.Get(r.Context(), "tone:support_grant:"+ac.Claims.TID+":"+callID+":"+code); err == nil && ok {
		return true
	}
	return p.checkTenantSupportGrant(r.Context(), ac.Claims.TID, code)
}

func (p *Portal) handleCallClaim(w http.ResponseWriter, r *http.Request, ac *authCtx, callID string) {
	if r.Method != http.MethodPost {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "POST required")
		return
	}
	if ac.Claims.Role == "auditor" || ac.Claims.Role == "super_admin" {
		writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "role cannot claim calls")
		return
	}
	canonicalID := strings.TrimSpace(callID)
	switchID := canonicalID
	if p.store != nil {
		if call, cErr := p.store.GetCallByAnyID(r.Context(), ac.Claims.TID, canonicalID); cErr == nil {
			if strings.TrimSpace(call.ID) != "" {
				canonicalID = strings.TrimSpace(call.ID)
				switchID = canonicalID
			}
			if ext := strings.TrimSpace(call.ExtCallID); ext != "" {
				switchID = ext
			}
		} else if !errors.Is(cErr, store.ErrNotFound) {
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, cErr.Error())
			return
		}
	}
	won, err := p.seats.ClaimCall(r.Context(), canonicalID, ac.Claims.UID, 30*time.Second)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
		return
	}
	if !won {
		writeError(w, r, http.StatusConflict, ErrCodeConflict, "call already claimed")
		return
	}
	if err := p.media.DisconnectAI(switchID); err != nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
		return
	}
	if err := p.media.BridgeCall(r.Context(), ac.Claims.TID, switchID, ac.Claims.UID); err != nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
		return
	}
	p.hub.EmitGuardClaimed(ac.Claims.TID, canonicalID, ac.Claims.UID)
	if p.store != nil {
		_ = p.store.AppendAudit(r.Context(), ac.Claims.TID, store.AuditEntry{
			ActorID:    ac.Claims.UID,
			ActorRole:  ac.Claims.Role,
			DeviceID:   ac.Claims.DID,
			AuthFactor: ac.AuthFactor,
			Action:     "call.claim",
			TargetKind: "call",
			TargetID:   canonicalID,
			IPAddr:     clientIPFromRequest(r),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"claimed":        true,
		"call_id":        canonicalID,
		"switch_call_id": switchID,
		"claimed_by":     ac.Claims.UID,
	})
}

func (p *Portal) handleCallDetail(w http.ResponseWriter, r *http.Request, ac *authCtx, callID string) {
	if r.Method != http.MethodGet {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "GET required")
		return
	}
	if !p.checkCallPrivacyAccess(r, ac, callID) {
		writeError(w, r, http.StatusForbidden, ErrCodeTenantPrivacyProtected, "4h tenant support grant required for super_admin")
		return
	}
	if p.store == nil {
		writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "call not found")
		return
	}
	call, err := p.store.GetCallByAnyID(r.Context(), ac.Claims.TID, callID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "call not found")
			return
		}
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
		return
	}
	utterances, err := p.store.ListCallUtterances(r.Context(), ac.Claims.TID, call.ID)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
		return
	}
	records, err := p.store.ListRecords(r.Context(), ac.Claims.TID, call.ID)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
		return
	}

	// Zero-byte physical stripping of protected_meta while gate_state == 'locked'.
	if call.GateState == "locked" {
		call.ProtectedMeta = nil
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"call":       call,
		"utterances": utterances,
		"records":    records,
	})
}

func (p *Portal) handleCallStream(w http.ResponseWriter, r *http.Request, ac *authCtx, callID string) {
	if r.Method != http.MethodGet {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "GET required")
		return
	}
	if !p.checkCallPrivacyAccess(r, ac, callID) {
		writeError(w, r, http.StatusForbidden, ErrCodeTenantPrivacyProtected, "4h tenant support grant required for super_admin")
		return
	}

	chunkIdx := 0
	if rawChunk := strings.TrimSpace(r.URL.Query().Get("chunk")); rawChunk != "" {
		v, err := strconv.Atoi(rawChunk)
		if err != nil || v < 0 {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid chunk index")
			return
		}
		chunkIdx = v
	}

	foc := strings.TrimSpace(r.Header.Get("X-Tone-Focused"))
	if foc == "" {
		foc = strings.TrimSpace(r.Header.Get("X-Tone-Window-Focused"))
	}
	wailsFocused := foc == "1" || strings.EqualFold(foc, "true")
	var call store.Call
	if p.store != nil {
		var err error
		call, err = p.store.GetCall(r.Context(), ac.Claims.TID, callID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "call not found")
				return
			}
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
			return
		}
	} else {
		dur := 30
		if dStr := r.URL.Query().Get("dur"); dStr != "" {
			if d, err := strconv.Atoi(dStr); err == nil && d >= 0 {
				dur = d
			}
		}
		call = store.Call{ID: callID, DurationSec: dur}
	}

	cid := nonEmptyOr(p.hub.ActiveConnID(ac.Claims.UID, ac.Claims.DID), "stream_"+ac.Claims.DID)
	streamKey, err := p.streamGuard.AuthorizeChunk(r.Context(), ac.Claims.TID, ac.Claims.UID, cid, callID, call.DurationSec, chunkIdx, wailsFocused)
	if err != nil {
		var se *StreamError
		if errors.As(err, &se) {
			writeError(w, r, se.Status, se.Code, se.Message)
			return
		}
		writeError(w, r, http.StatusTooManyRequests, ErrCodeAudioRateFrozen, err.Error())
		return
	}
	defer clear(streamKey)

	chunkBuf := p.readAudioChunk(call.WAVPath, chunkIdx)
	block, err := aes.NewCipher(streamKey)
	if err != nil {
		clear(chunkBuf)
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
		return
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		clear(chunkBuf)
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
		return
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, rErr := rand.Read(nonce); rErr != nil {
		clear(chunkBuf)
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, rErr.Error())
		return
	}
	ct := gcm.Seal(nil, nonce, chunkBuf, nil)
	clear(chunkBuf)

	keyB64 := base64.StdEncoding.EncodeToString(streamKey)
	nonceB64 := base64.StdEncoding.EncodeToString(nonce)
	w.Header().Set("X-Tone-Stream-Key", keyB64)
	w.Header().Set("X-Tone-Chunk-Nonce", nonceB64)
	writeJSON(w, http.StatusOK, map[string]any{
		"call_id":        callID,
		"chunk_idx":      chunkIdx,
		"chunk_bytes":    StreamChunkBytes,
		"alg":            "AES-256-GCM",
		"nonce_b64":      nonceB64,
		"ciphertext_b64": base64.StdEncoding.EncodeToString(ct),
		"stream_key_b64": keyB64,
	})
}

func (p *Portal) readAudioChunk(wavPath string, chunkIdx int) []byte {
	buf := make([]byte, StreamChunkBytes)
	clean := filepath.Clean(strings.TrimSpace(wavPath))
	if clean != "" && clean != "." && p.cfg.AudioBaseDir != "" {
		base := filepath.Clean(p.cfg.AudioBaseDir)
		full := filepath.Join(base, filepath.Base(clean))
		if f, err := os.Open(full); err == nil {
			defer func() { _ = f.Close() }()
			off := int64(chunkIdx) * StreamChunkBytes
			n, _ := f.ReadAt(buf, off)
			if n > 0 && n < StreamChunkBytes {
				return buf[:n]
			}
			return buf
		}
	}
	return buf
}

func (p *Portal) handleCallRecord(w http.ResponseWriter, r *http.Request, ac *authCtx, callID string) {
	if r.Method != http.MethodPost {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "POST required")
		return
	}
	if p.store == nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, "store unavailable")
		return
	}
	var req struct {
		ID       string               `json:"id"`
		SchemaID string               `json:"schema_id"`
		EntryID  string               `json:"entry_id"`
		Data     json.RawMessage      `json:"data"`
		Evidence []store.EvidenceItem `json:"evidence"`
	}
	if err := json.Unmarshal(ac.RawBody, &req); err != nil {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid record json")
		return
	}
	recID := strings.TrimSpace(req.ID)
	if recID == "" {
		var b [8]byte
		_, _ = rand.Read(b[:])
		recID = "rec_" + hex.EncodeToString(b[:])
	}
	saved, err := p.store.SaveRecord(r.Context(), ac.Claims.TID, store.Record{
		ID:       recID,
		CallID:   callID,
		SchemaID: req.SchemaID,
		EntryID:  req.EntryID,
		Data:     req.Data,
		Evidence: req.Evidence,
	})
	if err != nil {
		if errors.Is(err, store.ErrLeftChannelEvidence) {
			writeError(w, r, http.StatusUnprocessableEntity, ErrCodeRightChannelEvidenceReq, "right channel (channel=1) customer evidence required")
			return
		}
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, saved)
}

func (p *Portal) handleCallUnlockGate(w http.ResponseWriter, r *http.Request, ac *authCtx, callID string) {
	if r.Method != http.MethodPost {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "POST required")
		return
	}
	if p.store == nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, "store unavailable")
		return
	}
	var req struct {
		UtteranceSeq int `json:"utterance_seq"`
	}
	if err := json.Unmarshal(ac.RawBody, &req); err != nil {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid unlock-gate json")
		return
	}
	if err := p.store.UnlockCallGate(r.Context(), ac.Claims.TID, callID, req.UtteranceSeq, ac.Claims.UID); err != nil {
		if errors.Is(err, store.ErrLeftChannelEvidence) {
			writeError(w, r, http.StatusUnprocessableEntity, ErrCodeRightChannelEvidenceReq, "channel=1 right-channel utterance_seq required")
			return
		}
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "call not found")
			return
		}
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"call_id": callID, "gate_state": "verified"})
}

func (p *Portal) handleCallGrantSupport(w http.ResponseWriter, r *http.Request, ac *authCtx, callID string) {
	if r.Method != http.MethodPost {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "POST required")
		return
	}
	if ac.Claims.Role != "org_admin" {
		writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "org_admin required to grant 4h support access")
		return
	}
	var b [12]byte
	_, _ = rand.Read(b[:])
	grant := "sg_" + hex.EncodeToString(b[:])
	if p.kv != nil {
		_ = p.kv.Set(r.Context(), "tone:support_grant:"+ac.Claims.TID+":"+callID+":"+grant, ac.Claims.UID, 4*time.Hour)
	}
	if p.store != nil {
		_ = p.store.AppendAudit(r.Context(), ac.Claims.TID, store.AuditEntry{
			ActorID:    ac.Claims.UID,
			ActorRole:  ac.Claims.Role,
			DeviceID:   ac.Claims.DID,
			AuthFactor: ac.AuthFactor,
			Action:     "call.grant_support",
			TargetKind: "call",
			TargetID:   callID,
			IPAddr:     clientIPFromRequest(r),
			Detail:     json.RawMessage(`{"ttl_hours":4}`),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"support_grant": grant, "expires_in": 14400})
}

func (p *Portal) handleCallExportEvidence(w http.ResponseWriter, r *http.Request, ac *authCtx, callID string) {
	if r.Method != http.MethodGet {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "GET required")
		return
	}
	if ac.Claims.Role != "supervisor" && ac.Claims.Role != "auditor" {
		writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "only supervisor or auditor can export judicial evidence")
		return
	}
	if !p.checkCallPrivacyAccess(r, ac, callID) {
		writeError(w, r, http.StatusForbidden, ErrCodeTenantPrivacyProtected, "4h tenant support grant required for super_admin")
		return
	}
	if p.store == nil {
		writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "call not found")
		return
	}
	call, err := p.store.GetCall(r.Context(), ac.Claims.TID, callID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "call not found")
			return
		}
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
		return
	}
	utts, _ := p.store.ListUtterances(r.Context(), ac.Claims.TID, callID)
	recs, _ := p.store.ListRecords(r.Context(), ac.Claims.TID, callID)
	_ = p.store.AppendAudit(r.Context(), ac.Claims.TID, store.AuditEntry{
		ActorID:    ac.Claims.UID,
		ActorRole:  ac.Claims.Role,
		DeviceID:   ac.Claims.DID,
		AuthFactor: ac.AuthFactor,
		Action:     "call.export_evidence",
		TargetKind: "call",
		TargetID:   callID,
		IPAddr:     clientIPFromRequest(r),
	})
	if call.GateState == "locked" {
		call.ProtectedMeta = nil
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"format":     "tone.seal.v2",
		"call":       call,
		"utterances": utts,
		"records":    recs,
	})
}

func (p *Portal) handleSealVerify(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if r.Method != http.MethodPost {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "POST required")
		return
	}
	var req struct {
		WAVB64   string          `json:"wav_b64"`
		Manifest json.RawMessage `json:"manifest"`
	}
	if err := json.Unmarshal(ac.RawBody, &req); err != nil {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid seal verify json")
		return
	}
	wavBytes := decodeB64Any(req.WAVB64)
	res, err := p.seal.VerifyRecording(r.Context(), ac.Claims.TID, wavBytes, req.Manifest)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (p *Portal) handleCallVoiceTicket(w http.ResponseWriter, r *http.Request, ac *authCtx, callID string) {
	if r.Method != http.MethodPost {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "POST required")
		return
	}
	if ac.Claims.Role == "auditor" || ac.Claims.Role == "super_admin" {
		writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "role cannot request voice ticket")
		return
	}
	if p.voicePool == nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, "voice pool unavailable")
		return
	}
	ct, err := p.voicePool.IssueCallTicket(r.Context(), ac.Claims.TID, callID, ac.Claims.UID, DefaultVoiceTicketTTL)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ticket":     ct.Ticket,
		"tenant_id":  ct.TenantID,
		"call_id":    ct.CallID,
		"jti":        ct.JTI,
		"expires_at": ct.ExpiresAt.UTC().Format(time.RFC3339),
		"ttl_sec":    int(DefaultVoiceTicketTTL.Seconds()),
	})
}

const (
	loopbackTicketTTLSec = 60
	errCodeTrunkNotReady = "trunk_not_ready"
	errCodeCustomerOptOut = "customer_opt_out"
)

type loopbackTicketPayload struct {
	TenantID string `json:"tenant_id"`
	UserID   string `json:"user_id"`
	Role     string `json:"role"`
	RouteID  string `json:"route_id"`
}

func (p *Portal) handleCallLoopbackTicket(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if r.Method != http.MethodPost {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "POST required")
		return
	}
	if ac.Claims.Role == "auditor" {
		writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "auditor cannot request loopback ticket")
		return
	}
	if p.kv == nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, "kv store unavailable")
		return
	}
	var req struct {
		RouteID string `json:"route_id"`
	}
	if len(ac.RawBody) > 0 {
		if err := json.Unmarshal(ac.RawBody, &req); err != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid loopback ticket json")
			return
		}
	}
	routeID := nonEmptyOr(req.RouteID, r.URL.Query().Get("route_id"))

	var raw [24]byte
	if _, err := rand.Read(raw[:]); err != nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, "failed to generate loopback ticket")
		return
	}
	ticket := "lbt_" + hex.EncodeToString(raw[:])
	payload, err := json.Marshal(loopbackTicketPayload{
		TenantID: ac.Claims.TID,
		UserID:   ac.Claims.UID,
		Role:     ac.Claims.Role,
		RouteID:  routeID,
	})
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
		return
	}
	if err := p.kv.Set(r.Context(), "tone:lbt:"+ticket, string(payload), loopbackTicketTTLSec*time.Second); err != nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ticket":     ticket,
		"expires_in": loopbackTicketTTLSec,
	})
}

func (p *Portal) handleCallLoopbackWS(w http.ResponseWriter, r *http.Request) {
	var tenantID, userID, role, boundRouteID string

	if lbt := strings.TrimSpace(r.URL.Query().Get("loopback_ticket")); lbt != "" {
		if !strings.HasPrefix(lbt, "lbt_") || p.kv == nil {
			writeError(w, r, http.StatusUnauthorized, ErrCodeInvalidCredentials, "invalid loopback ticket")
			return
		}
		claimed, cErr := p.kv.SetNX(r.Context(), "tone:lbt_used:"+lbt, "1", 2*loopbackTicketTTLSec*time.Second)
		if cErr != nil || !claimed {
			writeError(w, r, http.StatusUnauthorized, ErrCodeInvalidCredentials, "loopback ticket already used or expired")
			return
		}
		rawVal, ok, gErr := p.kv.Get(r.Context(), "tone:lbt:"+lbt)
		_ = p.kv.Del(r.Context(), "tone:lbt:"+lbt)
		if gErr != nil || !ok || strings.TrimSpace(rawVal) == "" {
			writeError(w, r, http.StatusUnauthorized, ErrCodeInvalidCredentials, "invalid or expired loopback ticket")
			return
		}
		var payload loopbackTicketPayload
		if err := json.Unmarshal([]byte(rawVal), &payload); err != nil || strings.TrimSpace(payload.TenantID) == "" {
			writeError(w, r, http.StatusUnauthorized, ErrCodeInvalidCredentials, "malformed loopback ticket")
			return
		}
		tenantID = payload.TenantID
		userID = payload.UserID
		role = payload.Role
		boundRouteID = strings.TrimSpace(payload.RouteID)
	} else {
		tok := extractBearer(r)
		if tok == "" {
			writeError(w, r, http.StatusUnauthorized, ErrCodeInvalidCredentials, "missing loopback_ticket or bearer token")
			return
		}
		claims, err := p.auth.VerifyJWT(r.Context(), tok)
		if err != nil {
			writeError(w, r, http.StatusUnauthorized, ErrCodeSessionRevoked, "invalid or expired token")
			return
		}
		if claims.Scope == "pwd_reset_only" {
			writeError(w, r, http.StatusForbidden, ErrCodePasswordChangeRequired, "password change required before accessing portal")
			return
		}
		_, _, _, _, errStatus, errCode, ok := p.loadDeviceAndCheckVersions(r.Context(), claims)
		if !ok {
			writeError(w, r, errStatus, errCode, "session invalid or device revoked")
			return
		}
		tenantID = claims.TID
		userID = claims.UID
		role = claims.Role
	}

	if role == "auditor" {
		writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "auditor cannot start loopback test call")
		return
	}
	target := p.cfg.LoopbackWSHandler
	if target == nil {
		target = p.cfg.MediaWSHandler
	}
	if target == nil {
		writeError(w, r, http.StatusServiceUnavailable, ErrCodeInternalError, "loopback media handler unavailable")
		return
	}
	ctx := tenant.WithID(r.Context(), tenantID)
	r2 := r.Clone(ctx)
	r2.Header.Set("X-Tenant-ID", tenantID)
	if userID != "" {
		r2.Header.Set("X-User-ID", userID)
	}
	r2.Header.Set("X-Call-Direction", "loopback_test")
	if strings.TrimSpace(r2.Header.Get("X-Caller")) == "" {
		r2.Header.Set("X-Caller", "loopback:"+nonEmptyOr(userID, "user"))
	}
	routeID := nonEmptyOr(boundRouteID, r2.URL.Query().Get("route_id"))
	if routeID != "" {
		r2.Header.Set("X-Route-ID", routeID)
	}
	target.ServeHTTP(w, r2)
}

func isValidDialCallee(raw string) bool {
	s := strings.TrimSpace(raw)
	if len(s) < 3 || len(s) > 32 {
		return false
	}
	digits := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9':
			digits++
		case c == '+' || c == '-' || c == ' ' || c == '*' || c == '#':
		default:
			return false
		}
	}
	return digits >= 3
}

func (p *Portal) handleCallDial(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if r.Method != http.MethodPost {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "POST required")
		return
	}
	if ac.Claims.Role != "org_admin" && ac.Claims.Role != "supervisor" {
		writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "org_admin or supervisor required")
		return
	}
	tid := ac.Claims.TID
	if p.edition == EditionOnPrem && p.licenses != nil {
		restricted, err := p.licenses.IsOutboundRestricted(r.Context(), tid)
		if err == nil && restricted {
			writeError(w, r, http.StatusForbidden, ErrCodeLicenseOutboundRestricted, "outbound dial restricted under L3 license protection")
			return
		}
	}

	var req struct {
		Callee         string            `json:"callee"`
		Phone          string            `json:"phone"`
		RouteID        string            `json:"route_id"`
		TrunkID        string            `json:"trunk_id"`
		DeptID         string            `json:"dept_id"`
		Priority       int               `json:"priority"`
		CallbackReason string            `json:"callback_reason"`
		Variables      map[string]string `json:"variables"`
	}
	if err := json.Unmarshal(ac.RawBody, &req); err != nil {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid dial json")
		return
	}
	callee := nonEmptyOr(req.Callee, req.Phone)
	if !isValidDialCallee(callee) {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "valid callee phone number required")
		return
	}

	dialVars := cleanStringVars(req.Variables, req.CallbackReason)
	callbackReason := strings.TrimSpace(dialVars["callback_reason"])

	routeID := strings.TrimSpace(req.RouteID)
	trunkID := strings.TrimSpace(req.TrunkID)
	deptID := strings.TrimSpace(req.DeptID)
	priority := req.Priority
	if priority <= 0 {
		priority = 30
	}
	caller := "tone"

	if p.store != nil {
		ent, _, eErr := p.store.EnsureEntryByPhone(r.Context(), tid, callee, "外呼客户")
		if eErr != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, eErr.Error())
			return
		}
		if ent.OptOut {
			writeError(w, r, http.StatusUnprocessableEntity, errCodeCustomerOptOut, "customer has opted out of outbound calls")
			return
		}

		if routeID != "" {
			rt, err := p.store.GetRoute(r.Context(), tid, routeID)
			if err != nil {
				if errors.Is(err, store.ErrNotFound) {
					writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "route not found")
					return
				}
				writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
				return
			}
			if strings.TrimSpace(rt.DID) != "" {
				caller = strings.TrimSpace(rt.DID)
			}
			if trunkID == "" && strings.TrimSpace(rt.TrunkID) != "" {
				trunkID = strings.TrimSpace(rt.TrunkID)
			}
			if deptID == "" && strings.TrimSpace(rt.DeptID) != "" {
				deptID = strings.TrimSpace(rt.DeptID)
			}
		} else if routes, rErr := p.store.ListRoutes(r.Context(), tid); rErr == nil {
			for _, rt := range routes {
				if rt.Enabled {
					routeID = rt.ID
					if strings.TrimSpace(rt.DID) != "" {
						caller = strings.TrimSpace(rt.DID)
					}
					if trunkID == "" && strings.TrimSpace(rt.TrunkID) != "" {
						trunkID = strings.TrimSpace(rt.TrunkID)
					}
					if deptID == "" && strings.TrimSpace(rt.DeptID) != "" {
						deptID = strings.TrimSpace(rt.DeptID)
					}
					break
				}
			}
		}

		var activeTrunk *store.Trunk
		if trunkID != "" {
			if tr, tErr := p.store.GetTrunk(r.Context(), tid, trunkID); tErr == nil && tr.Enabled {
				activeTrunk = &tr
			}
		} else if trunks, tErr := p.store.ListTrunks(r.Context(), tid); tErr == nil {
			for i := range trunks {
				if trunks[i].Enabled {
					activeTrunk = &trunks[i]
					break
				}
			}
		}
		if activeTrunk == nil {
			writeError(w, r, http.StatusUnprocessableEntity, errCodeTrunkNotReady, "no enabled SIP trunk configured for outbound dial")
			return
		}
		trunkID = activeTrunk.ID
		if len(activeTrunk.Callers) > 0 && strings.TrimSpace(activeTrunk.Callers[0]) != "" {
			caller = strings.TrimSpace(activeTrunk.Callers[0])
		}

		callID := store.NewUUIDv7()
		metaObj := map[string]any{
			"source":   "manual_dial",
			"trunk_id": trunkID,
			"actor_id": ac.Claims.UID,
			"entry_id": ent.ID,
		}
		if len(dialVars) > 0 {
			metaObj["variables"] = dialVars
		}
		if callbackReason != "" {
			metaObj["callback_reason"] = callbackReason
		}
		metaBytes, _ := json.Marshal(metaObj)
		qkey := ""
		if deptID != "" {
			qkey = "dept:" + deptID
		}
		created, cErr := p.store.CreateCall(r.Context(), tid, store.Call{
			ID:        callID,
			RouteID:   routeID,
			TrunkID:   trunkID,
			EntryID:   ent.ID,
			DeptID:    deptID,
			QueueKey:  qkey,
			Priority:  priority,
			Direction: "outbound",
			Caller:    caller,
			Callee:    callee,
			Status:    "queued",
			Meta:      metaBytes,
		})
		if cErr != nil {
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, cErr.Error())
			return
		}

		var targetVars map[string]any
		if len(dialVars) > 0 {
			targetVars = make(map[string]any, len(dialVars))
			for k, v := range dialVars {
				targetVars[k] = v
			}
		}
		qPayload, _ := json.Marshal(struct {
			mcp.QueueCallsInput
			CallID         string            `json:"call_id"`
			EntryID        string            `json:"entry_id"`
			TrunkID        string            `json:"trunk_id"`
			RouteID        string            `json:"route_id"`
			CallbackReason string            `json:"callback_reason,omitempty"`
			Variables      map[string]string `json:"variables,omitempty"`
		}{
			QueueCallsInput: mcp.QueueCallsInput{
				RoutePattern: nonEmptyOr(routeID, trunkID),
				Targets: []mcp.CallTarget{{
					Phone:     callee,
					Variables: targetVars,
				}},
				IdempotencyKey: "dial_" + created.ID,
			},
			CallID:         created.ID,
			EntryID:        ent.ID,
			TrunkID:        trunkID,
			RouteID:        routeID,
			CallbackReason: callbackReason,
			Variables:      dialVars,
		})
		if _, oErr := p.store.EnqueueOutbox(r.Context(), tid, store.OutboxItem{
			Topic:    outbox.TopicCallQueue,
			DedupKey: "dial:" + created.ID,
			Payload:  qPayload,
		}); oErr != nil {
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, oErr.Error())
			return
		}

		_ = p.store.AppendAudit(r.Context(), tid, store.AuditEntry{
			ActorID:    ac.Claims.UID,
			ActorRole:  ac.Claims.Role,
			DeviceID:   ac.Claims.DID,
			AuthFactor: ac.AuthFactor,
			Action:     "call.dial",
			TargetKind: "call",
			TargetID:   created.ID,
			IPAddr:     clientIPFromRequest(r),
		})
		writeJSON(w, http.StatusOK, map[string]any{
			"call_id":  created.ID,
			"entry_id": ent.ID,
			"status":   "queued",
			"route_id": routeID,
			"trunk_id": trunkID,
		})
		return
	}

	writeError(w, r, http.StatusUnprocessableEntity, errCodeTrunkNotReady, "no enabled SIP trunk configured for outbound dial")
}

func cleanStringVars(raw map[string]string, callbackReason string) map[string]string {
	out := make(map[string]string)
	for k, v := range raw {
		ck := strings.TrimSpace(k)
		cv := strings.TrimSpace(v)
		if ck != "" && cv != "" {
			out[ck] = cv
		}
	}
	if reason := strings.TrimSpace(callbackReason); reason != "" {
		out["callback_reason"] = reason
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
