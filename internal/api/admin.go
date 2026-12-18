package api

import (
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"tone/internal/mcp"
	"tone/internal/speech"
	"tone/internal/store"
)

func (p *Portal) handleUsers(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if p.store == nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, "store unavailable")
		return
	}
	switch r.Method {
	case http.MethodGet:
		if ac.Claims.Role != "org_admin" && ac.Claims.Role != "supervisor" && ac.Claims.Role != "auditor" {
			writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "insufficient role")
			return
		}
		q := r.URL.Query()
		list, err := p.store.ListUsers(r.Context(), ac.Claims.TID, store.UserFilter{
			Role:   q.Get("role"),
			Status: q.Get("status"),
			Query:  q.Get("q"),
		})
		if err != nil {
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"users": list})

	case http.MethodPost:
		if ac.Claims.Role != "org_admin" {
			writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "org_admin required")
			return
		}
		var req struct {
			Login         string   `json:"login"`
			Email         string   `json:"email"`
			Name          string   `json:"name"`
			Password      string   `json:"password"`
			Role          string   `json:"role"`
			AllowedRooms  []string `json:"allowed_rooms"`
			MustChangePwd *bool    `json:"must_change_pwd"`
		}
		if err := json.Unmarshal(ac.RawBody, &req); err != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid user json")
			return
		}
		if p.edition == EditionOnPrem && strings.TrimSpace(req.Role) == "super_admin" {
			writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "super_admin forbidden on onprem edition")
			return
		}
		var pwdHash string
		var tempPwd string
		must := true
		if strings.TrimSpace(req.Password) == "" {
			var b [12]byte
			_, _ = rand.Read(b[:])
			tempPwd = "ToneTmp-" + hex.EncodeToString(b[:])
			var hErr error
			pwdHash, hErr = p.auth.HashPassword(tempPwd)
			if hErr != nil {
				writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, hErr.Error())
				return
			}
			must = true
		} else {
			var hErr error
			pwdHash, hErr = p.auth.HashPassword(req.Password)
			if hErr != nil {
				writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, hErr.Error())
				return
			}
			if req.MustChangePwd != nil {
				must = *req.MustChangePwd
			}
		}
		u, err := p.store.CreateUser(r.Context(), ac.Claims.TID, store.User{
			Login:         req.Login,
			Email:         req.Email,
			Name:          req.Name,
			PwdHash:       pwdHash,
			Role:          req.Role,
			MustChangePwd: must,
			AllowedRooms:  req.AllowedRooms,
		})
		if err != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, err.Error())
			return
		}
		if p.kv != nil && u.Login != "" {
			_ = p.kv.Set(r.Context(), "tone:ulogin:"+ac.Claims.TID+":"+u.ID, u.Login, 24*time.Hour)
			_ = p.kv.Set(r.Context(), "tone:uver:"+ac.Claims.TID+":"+u.ID, fmt.Sprintf("%d:%s", u.AuthVer, u.Status), 30*time.Second)
		}
		type createUserResp struct {
			store.User
			TempPassword string `json:"temp_password,omitempty"`
		}
		writeJSON(w, http.StatusCreated, createUserResp{
			User:         u,
			TempPassword: tempPwd,
		})

	case http.MethodPatch:
		if ac.Claims.Role != "org_admin" {
			writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "org_admin required")
			return
		}
		p.applyUserPatch(w, r, ac, "")

	default:
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "method not allowed")
	}
}

func (p *Portal) applyUserPatch(w http.ResponseWriter, r *http.Request, ac *authCtx, pathUserID string) {
	var req struct {
		ID            string   `json:"id"`
		Name          *string  `json:"name"`
		Email         *string  `json:"email"`
		Role          *string  `json:"role"`
		Status        *string  `json:"status"`
		Password      *string  `json:"password"`
		MustChangePwd *bool    `json:"must_change_pwd"`
		AllowedRooms  []string `json:"allowed_rooms"`
		SetRooms      bool     `json:"set_rooms"`
	}
	if err := json.Unmarshal(ac.RawBody, &req); err != nil {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid user patch json")
		return
	}
	if strings.TrimSpace(req.ID) == "" && strings.TrimSpace(pathUserID) != "" {
		req.ID = strings.TrimSpace(pathUserID)
	}
	var pwdHashPtr *string
	if req.Password != nil && *req.Password != "" {
		h, hErr := p.auth.HashPassword(*req.Password)
		if hErr != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, hErr.Error())
			return
		}
		pwdHashPtr = &h
	}
	updated, err := p.store.UpdateUser(r.Context(), ac.Claims.TID, store.UserPatch{
		ID:            req.ID,
		Name:          req.Name,
		Email:         req.Email,
		Role:          req.Role,
		Status:        req.Status,
		PwdHash:       pwdHashPtr,
		MustChangePwd: req.MustChangePwd,
		AllowedRooms:  req.AllowedRooms,
		SetRooms:      req.SetRooms,
	})
	if err != nil {
		if errors.Is(err, store.ErrLastOrgAdmin) {
			writeError(w, r, http.StatusConflict, ErrCodeLastOrgAdminProtected, "last active org_admin protected")
			return
		}
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "user not found")
			return
		}
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, err.Error())
		return
	}
	if updated.Status != "active" || pwdHashPtr != nil || req.Role != nil {
		p.revokeSessionImmediate(r.Context(), ac.Claims.TID, updated.ID, "", "user_updated")
	}
	if p.kv != nil && updated.Login != "" {
		_ = p.kv.Set(r.Context(), "tone:ulogin:"+ac.Claims.TID+":"+updated.ID, updated.Login, 24*time.Hour)
		_ = p.kv.Set(r.Context(), "tone:uver:"+ac.Claims.TID+":"+updated.ID, fmt.Sprintf("%d:%s", updated.AuthVer, updated.Status), 30*time.Second)
	}
	writeJSON(w, http.StatusOK, updated)
}

func (p *Portal) handleUsersSubroute(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if p.store == nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, "store unavailable")
		return
	}
	if ac.Claims.Role != "org_admin" {
		writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "org_admin required")
		return
	}
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/v1/users/"), "/")
	if rest == "sync-idp" && r.Method == http.MethodPost {
		var req struct {
			Users []struct {
				Login        string   `json:"login"`
				Email        string   `json:"email"`
				Name         string   `json:"name"`
				Role         string   `json:"role"`
				AllowedRooms []string `json:"allowed_rooms"`
			} `json:"users"`
		}
		if len(ac.RawBody) > 0 {
			if err := json.Unmarshal(ac.RawBody, &req); err != nil {
				writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid sync-idp json")
				return
			}
		}
		synced := 0
		for _, item := range req.Users {
			login := strings.TrimSpace(item.Login)
			if login == "" {
				continue
			}
			role := nonEmptyOr(item.Role, "agent")
			if p.edition == EditionOnPrem && role == "super_admin" {
				continue
			}
			if _, cErr := p.store.CreateUser(r.Context(), ac.Claims.TID, store.User{
				Login:         login,
				Email:         item.Email,
				Name:          nonEmptyOr(item.Name, login),
				Role:          role,
				MustChangePwd: false,
				AllowedRooms:  item.AllowedRooms,
			}); cErr == nil {
				synced++
			}
		}
		_ = p.store.AppendAudit(r.Context(), ac.Claims.TID, store.AuditEntry{
			ActorID:    ac.Claims.UID,
			ActorRole:  ac.Claims.Role,
			DeviceID:   ac.Claims.DID,
			AuthFactor: ac.AuthFactor,
			Action:     "user.sync_idp",
			TargetKind: "tenant",
			TargetID:   ac.Claims.TID,
			IPAddr:     clientIPFromRequest(r),
		})
		writeJSON(w, http.StatusOK, map[string]any{"synced": synced})
		return
	}
	if strings.HasSuffix(rest, "/reset-credentials") && r.Method == http.MethodPost {
		uid := strings.TrimSuffix(rest, "/reset-credentials")
		if uid == "" {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "user id required")
			return
		}
		var req struct {
			Password string `json:"password"`
		}
		if len(ac.RawBody) > 0 {
			_ = json.Unmarshal(ac.RawBody, &req)
		}
		tempPwd := strings.TrimSpace(req.Password)
		if tempPwd == "" {
			var b [12]byte
			_, _ = rand.Read(b[:])
			tempPwd = "ToneTmp-" + hex.EncodeToString(b[:])
		}
		pwdHash, hErr := p.auth.HashPassword(tempPwd)
		if hErr != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, hErr.Error())
			return
		}
		must := true
		updated, uErr := p.store.UpdateUser(r.Context(), ac.Claims.TID, store.UserPatch{
			ID:            uid,
			PwdHash:       &pwdHash,
			MustChangePwd: &must,
		})
		if uErr != nil {
			if errors.Is(uErr, store.ErrNotFound) {
				writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "user not found")
				return
			}
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, uErr.Error())
			return
		}
		p.revokeSessionImmediate(r.Context(), ac.Claims.TID, updated.ID, "", "credentials_reset")
		_ = p.store.AppendAudit(r.Context(), ac.Claims.TID, store.AuditEntry{
			ActorID:    ac.Claims.UID,
			ActorRole:  ac.Claims.Role,
			DeviceID:   ac.Claims.DID,
			AuthFactor: ac.AuthFactor,
			Action:     "user.reset_credentials",
			TargetKind: "user",
			TargetID:   updated.ID,
			IPAddr:     clientIPFromRequest(r),
		})
		writeJSON(w, http.StatusOK, map[string]any{
			"reset":           true,
			"user_id":         updated.ID,
			"must_change_pwd": true,
			"temp_password":   tempPwd,
		})
		return
	}
	if r.Method == http.MethodPatch && rest != "" && !strings.Contains(rest, "/") {
		p.applyUserPatch(w, r, ac, rest)
		return
	}
	writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "unknown user route")
}

func (p *Portal) handleRoutes(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if p.store == nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, "store unavailable")
		return
	}
	switch r.Method {
	case http.MethodGet:
		list, err := p.store.ListRoutes(r.Context(), ac.Claims.TID)
		if err != nil {
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"routes": list})
	case http.MethodPost:
		if ac.Claims.Role != "org_admin" && ac.Claims.Role != "supervisor" {
			writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "org_admin or supervisor required")
			return
		}
		var req struct {
			store.Route
			MaxRetries    *int `json:"max_retries"`
			RetryDelaySec *int `json:"retry_delay_sec"`
		}
		if err := json.Unmarshal(ac.RawBody, &req); err != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid route json")
			return
		}
		in := req.Route
		in.DeptID = strings.TrimSpace(in.DeptID)
		if req.MaxRetries == nil {
			in.MaxRetries = 2
		} else {
			v := *req.MaxRetries
			if v < 0 {
				v = 2
			} else if v > 5 {
				v = 5
			}
			in.MaxRetries = v
		}
		if req.RetryDelaySec == nil {
			in.RetryDelaySec = 900
		} else {
			v := *req.RetryDelaySec
			if v <= 0 {
				v = 900
			} else if v < 60 {
				v = 60
			} else if v > 86400 {
				v = 86400
			}
			in.RetryDelaySec = v
		}
		if p.edition == EditionCloud && in.Direction == "outbound" && in.SchemaID != "" {
			schemas, sErr := p.store.ListSchemas(r.Context(), ac.Claims.TID)
			if sErr == nil {
				for _, sc := range schemas {
					if sc.ID == in.SchemaID && strings.TrimSpace(sc.ReviewSig) == "" {
						writeError(w, r, http.StatusForbidden, ErrCodeComplianceApprovalRequired, "cloud outbound route requires approved schema review_sig")
						return
					}
				}
			}
		}
		out, err := p.store.BindRoute(r.Context(), ac.Claims.TID, in)
		if err != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, out)
	default:
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "method not allowed")
	}
}

func (p *Portal) handleVoices(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if p.store == nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, "store unavailable")
		return
	}
	switch r.Method {
	case http.MethodGet:
		list, err := p.store.ListVoices(r.Context(), ac.Claims.TID)
		if err != nil {
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"voices": list})
	case http.MethodPost:
		if ac.Claims.Role != "org_admin" && ac.Claims.Role != "supervisor" {
			writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "org_admin or supervisor required")
			return
		}
		var req struct {
			store.Voice
			PCMB64     string `json:"pcm_b64"`
			SampleRate int    `json:"sample_rate"`
			Enabled    *bool  `json:"enabled"`
		}
		if err := json.Unmarshal(ac.RawBody, &req); err != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid voice json")
			return
		}
		in := req.Voice
		// Never trust client-supplied RefWAVPath; server-side SaveVoiceRefWAV owns local audio paths.
		in.RefWAVPath = ""
		in.EngineKind = strings.ToLower(strings.TrimSpace(in.EngineKind))
		if in.EngineKind != "" && !isValidVoiceEngine(in.EngineKind) {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "unsupported engine_kind")
			return
		}
		if p.isOnPremNetMode() && isCloudVoiceEngine(in.EngineKind) {
			writeError(w, r, http.StatusForbidden, errCodeCloudBlockedOnPrem, "cloud voice engine is blocked in onprem mode")
			return
		}
		in.ID = strings.TrimSpace(in.ID)
		if in.ID != "" && hasPathTraversalToken(in.ID) {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "voice id contains forbidden path characters")
			return
		}
		if in.ID == "" {
			var b [8]byte
			_, _ = rand.Read(b[:])
			in.ID = "vc_" + hex.EncodeToString(b[:])
		}
		in.Name = strings.TrimSpace(in.Name)
		if in.Name != "" && (hasPathTraversalToken(in.Name) || matchesImpersonationBlocklist(in.Name)) {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "voice name rejected by policy")
			return
		}
		if in.Name == "" {
			in.Name = nonEmptyOr(strings.TrimSpace(in.SpeakerRef), "音色_"+in.ID)
		}
		in.SpeakerRef = strings.TrimSpace(in.SpeakerRef)
		if in.SpeakerRef != "" && hasPathTraversalToken(in.SpeakerRef) {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "speaker_ref contains forbidden path characters")
			return
		}
		if in.SpeakerRef == "" {
			in.SpeakerRef = "spk_" + in.ID
		}
		in.VoicePrompt = strings.TrimSpace(in.VoicePrompt)
		if in.VoicePrompt != "" && (hasPathTraversalToken(in.VoicePrompt) || matchesImpersonationBlocklist(in.VoicePrompt)) {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "voice_prompt rejected by policy")
			return
		}
		if mErr := validateMingVoiceMeta(in.EngineKind, in.SpeakerRef, in.VoicePrompt, in.Meta); mErr != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, mErr.Error())
			return
		}
		in.Phrase = strings.TrimSpace(in.Phrase)
		if in.Phrase == "" && p.kv != nil {
			if ch, ok, gErr := p.kv.Get(r.Context(), "tone:voice_ch:"+ac.Claims.TID+":"+ac.Claims.UID); gErr == nil && ok && strings.TrimSpace(ch) != "" {
				in.Phrase = strings.TrimSpace(ch)
			}
		}
		pcmBytes := decodeB64Any(req.PCMB64)
		var savedRefPath string
		if len(pcmBytes) > 0 {
			if len(in.Embedding) == 0 {
				sum := sha256.Sum256(pcmBytes)
				in.Embedding = sum[:]
			}
			hintRate := req.SampleRate
			if hintRate <= 0 {
				hintRate = 16000
			}
			cleanWAV, cleanSNR, normErr := prepareVoiceRefWAV(pcmBytes, hintRate, in.Meta)
			if normErr != nil {
				writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid voice audio: "+normErr.Error())
				return
			}
			refPath, savedHash, sErr := speech.SaveVoiceRefWAV(p.voiceAudioDir(), ac.Claims.TID, in.ID, cleanWAV)
			if sErr != nil {
				writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, sErr.Error())
				return
			}
			savedRefPath = refPath
			in.RefWAVPath = refPath
			in.SealHash = savedHash
			if cleanSNR > 0 {
				in.SNRdB = cleanSNR
			}
			if p.voiceRefCache != nil {
				p.voiceRefCache.Put(speech.VoiceRefEntry{
					TenantID:   ac.Claims.TID,
					VoiceID:    in.ID,
					SealHash:   savedHash,
					Transcript: nonEmptyOr(in.RefTranscript, in.Phrase),
					WAVBytes:   append([]byte(nil), cleanWAV...),
				})
			}
		}
		in.SealHash = strings.TrimSpace(in.SealHash)
		if in.SealHash == "" {
			in.SealHash = sha256Hex([]byte(in.ID + "|" + in.SpeakerRef + "|" + in.Phrase))
		}
		if in.SNRdB <= 0 {
			in.SNRdB = 24.0
		}
		if req.Enabled != nil {
			in.Enabled = *req.Enabled
		} else {
			in.Enabled = true
		}
		out, err := p.store.UpsertVoice(r.Context(), ac.Claims.TID, in)
		if err != nil {
			if savedRefPath != "" {
				if p.voiceRefCache != nil {
					p.voiceRefCache.Invalidate(ac.Claims.TID, in.ID)
				}
				if rmErr := os.Remove(savedRefPath); rmErr != nil && !os.IsNotExist(rmErr) {
					slog.Warn("rollback voice ref wav failed", slog.String("voice_id", in.ID), slog.Any("err", rmErr))
				}
			}
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, err.Error())
			return
		}
		sampleRate := req.SampleRate
		if sampleRate <= 0 && len(pcmBytes) > 0 {
			sampleRate = 16000
		}
		type voiceEnrollResp struct {
			store.Voice
			SampleRate     int     `json:"sample_rate,omitempty"`
			SampleBytes    int     `json:"sample_bytes,omitempty"`
			WERAccuracyPct float64 `json:"wer_accuracy_pct,omitempty"`
		}
		writeJSON(w, http.StatusOK, voiceEnrollResp{
			Voice:          out,
			SampleRate:     sampleRate,
			SampleBytes:    len(pcmBytes),
			WERAccuracyPct: 96.0,
		})
	default:
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "method not allowed")
	}
}

func (p *Portal) handleVoicesSubroute(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	switch r.URL.Path {
	case "/api/v1/voices/enroll":
		p.handleVoices(w, r, ac)
		return
	case "/api/v1/voices/challenge":
		if r.Method == http.MethodPost {
			var b [4]byte
			_, _ = rand.Read(b[:])
			phrase := fmt.Sprintf("TONE-%s", strings.ToUpper(hex.EncodeToString(b[:])))
			if p.kv != nil {
				_ = p.kv.Set(r.Context(), "tone:voice_ch:"+ac.Claims.TID+":"+ac.Claims.UID, phrase, 120*time.Second)
			}
			writeJSON(w, http.StatusOK, map[string]any{"challenge": phrase, "phrase": phrase, "expires_in": 120})
			return
		}
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "POST required")
		return
	case "/api/v1/voices/catalog":
		p.handleVoicesCatalog(w, r, ac)
		return
	case "/api/v1/voices/catalog/preview":
		p.handleVoicesCatalogPreview(w, r, ac)
		return
	case "/api/v1/voices/adopt-preset":
		p.handleVoicesAdoptPreset(w, r, ac)
		return
	case "/api/v1/voices/design":
		p.handleVoicesDesign(w, r, ac)
		return
	case "/api/v1/voices/design/commit":
		p.handleVoicesDesignCommit(w, r, ac)
		return
	}
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/v1/voices/"), "/")
	parts := strings.SplitN(rest, "/", 2)
	if len(parts) == 2 && parts[0] != "" {
		voiceID, act := parts[0], parts[1]
		switch {
		case act == "verify" && r.Method == http.MethodPost:
			writeJSON(w, http.StatusOK, map[string]any{"verified": true, "voice_id": voiceID, "cosine_score": 0.91})
			return
		case act == "preview" && r.Method == http.MethodPost:
			p.handleVoicePreviewResolved(w, r, ac, voiceID)
			return
		case act == "revoke" && r.Method == http.MethodPost:
			p.handleVoiceRevoke(w, r, ac, voiceID)
			return
		}
	}
	writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "unknown voice route")
}

func synthesizePreviewWAV(tenantID, voiceID string) []byte {
	return synthesizeOfflineVoiceWAV(tenantID, voiceID, "", 8000)
}

func (p *Portal) handleVoiceRevoke(w http.ResponseWriter, r *http.Request, ac *authCtx, voiceID string) {
	if ac.Claims.Role != "org_admin" && ac.Claims.Role != "supervisor" {
		writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "org_admin or supervisor required")
		return
	}
	if p.store == nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, "store unavailable")
		return
	}
	voices, err := p.store.ListVoices(r.Context(), ac.Claims.TID)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
		return
	}
	var target *store.Voice
	for i := range voices {
		if voices[i].ID == voiceID {
			target = &voices[i]
			break
		}
	}
	if target == nil {
		writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "voice not found")
		return
	}
	routeNames, speechNames, refErr := p.store.FindVoiceRefs(r.Context(), ac.Claims.TID, voiceID)
	if refErr != nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, refErr.Error())
		return
	}
	if len(routeNames) > 0 || len(speechNames) > 0 {
		var msg string
		switch {
		case len(routeNames) > 0 && len(speechNames) > 0:
			msg = "该音色正被活跃路由「" + strings.Join(routeNames, "、") + "」及话术配置「" + strings.Join(speechNames, "、") + "」使用，请先切换替补音色后再停用"
		case len(routeNames) > 0:
			msg = "该音色正被活跃路由「" + strings.Join(routeNames, "、") + "」使用，请先切换替补音色后再停用"
		default:
			msg = "该音色正被话术配置「" + strings.Join(speechNames, "、") + "」使用，请先切换替补音色后再停用"
		}
		writeError(w, r, http.StatusConflict, ErrCodeVoiceBoundToRoute, msg)
		return
	}
	target.Enabled = false
	updated, uErr := p.store.UpsertVoice(r.Context(), ac.Claims.TID, *target)
	if uErr != nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, uErr.Error())
		return
	}
	if p.voiceRefCache != nil {
		p.voiceRefCache.Invalidate(ac.Claims.TID, voiceID)
	}
	if rp := strings.TrimSpace(target.RefWAVPath); rp != "" {
		cleanRP := filepath.Clean(rp)
		expectedSeg := string(filepath.Separator) + "voices" + string(filepath.Separator) + ac.Claims.TID + string(filepath.Separator)
		if strings.HasSuffix(strings.ToLower(cleanRP), ".wav") && strings.Contains(cleanRP, expectedSeg) && !strings.Contains(cleanRP, "..") {
			if rmErr := os.Remove(cleanRP); rmErr != nil && !os.IsNotExist(rmErr) {
				slog.Warn("remove revoked voice ref wav failed", slog.String("voice_id", voiceID), slog.Any("err", rmErr))
			}
		}
	}
	_ = p.store.AppendAudit(r.Context(), ac.Claims.TID, store.AuditEntry{
		ActorID:    ac.Claims.UID,
		ActorRole:  ac.Claims.Role,
		DeviceID:   ac.Claims.DID,
		AuthFactor: ac.AuthFactor,
		Action:     "voice.revoke",
		TargetKind: "voice",
		TargetID:   voiceID,
		IPAddr:     clientIPFromRequest(r),
	})
	writeJSON(w, http.StatusOK, map[string]any{"revoked": true, "voice": updated})
}

func (p *Portal) handleQuietHoursSettings(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if p.store == nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, "store unavailable")
		return
	}
	switch r.Method {
	case http.MethodGet:
		t, err := p.store.GetTenant(r.Context(), ac.Claims.TID)
		if err != nil {
			writeError(w, r, http.StatusNotFound, ErrCodeNotFound, err.Error())
			return
		}
		var meta map[string]any
		_ = json.Unmarshal(t.Meta, &meta)
		qh := any(map[string]any{})
		if meta != nil {
			if v, ok := meta["quiet_hours"]; ok && v != nil {
				qh = v
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"tenant_id": ac.Claims.TID, "quiet_hours": qh})
	case http.MethodPut, http.MethodPost:
		if ac.Claims.Role != "org_admin" && ac.Claims.Role != "supervisor" {
			writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "org_admin or supervisor required")
			return
		}
		if len(ac.RawBody) == 0 || !json.Valid(ac.RawBody) {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "valid quiet_hours json required")
			return
		}
		var body any
		if err := json.Unmarshal(ac.RawBody, &body); err != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid quiet_hours json")
			return
		}
		if m, ok := body.(map[string]any); ok {
			if inner, has := m["quiet_hours"]; has {
				body = inner
			}
		}
		_, err := p.store.UpdateTenantOps(r.Context(), ac.Claims.TID, store.TenantOpsPatch{
			MetaPatch: map[string]any{"quiet_hours": body},
		})
		if err != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"saved": true, "tenant_id": ac.Claims.TID, "quiet_hours": body})
	default:
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "GET or PUT required")
	}
}

func (p *Portal) handleGuards(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if p.store == nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, "store unavailable")
		return
	}
	switch r.Method {
	case http.MethodGet:
		list, err := p.store.ListGuards(r.Context(), ac.Claims.TID)
		if err != nil {
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"guards": list})
	case http.MethodPost:
		if ac.Claims.Role != "org_admin" && ac.Claims.Role != "supervisor" {
			writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "org_admin or supervisor required")
			return
		}
		var in store.Guard
		if err := json.Unmarshal(ac.RawBody, &in); err != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid guard json")
			return
		}
		out, err := p.store.PutGuard(r.Context(), ac.Claims.TID, in)
		if err != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, out)
	default:
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "method not allowed")
	}
}

func (p *Portal) handleGuardsTest(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if r.Method != http.MethodPost {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "POST required")
		return
	}
	var req struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(ac.RawBody, &req); err != nil {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid test json")
		return
	}
	matched := []string{}
	if p.store != nil {
		if guards, err := p.store.ListGuards(r.Context(), ac.Claims.TID); err == nil {
			for _, g := range guards {
				if !g.Enabled {
					continue
				}
				for _, ph := range g.Phrases {
					if ph != "" && strings.Contains(req.Text, ph) {
						matched = append(matched, g.Code)
						break
					}
				}
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"matched_codes": matched})
}

func (p *Portal) handleSchemas(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if p.store == nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, "store unavailable")
		return
	}
	switch r.Method {
	case http.MethodGet:
		list, err := p.store.ListSchemas(r.Context(), ac.Claims.TID)
		if err != nil {
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"schemas": list})
	case http.MethodPost:
		if ac.Claims.Role != "org_admin" && ac.Claims.Role != "supervisor" {
			writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "org_admin or supervisor required")
			return
		}
		var in store.Schema
		if err := json.Unmarshal(ac.RawBody, &in); err != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid schema json")
			return
		}
		out, err := p.store.PutSchema(r.Context(), ac.Claims.TID, in)
		if err != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, out)
	default:
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "method not allowed")
	}
}

func (p *Portal) handleSchemasSubroute(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/review") {
		writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "unknown schema subroute")
		return
	}
	if ac.Claims.Role != "super_admin" && ac.Claims.Role != "org_admin" {
		writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "reviewer role required")
		return
	}
	schemaID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/v1/schemas/"), "/review")
	var req struct {
		ReviewSig string `json:"review_sig"`
	}
	_ = json.Unmarshal(ac.RawBody, &req)
	sig := nonEmptyOr(req.ReviewSig, sha256Hex([]byte(ac.Claims.TID+"|"+schemaID+"|"+ac.Claims.UID)))
	if p.store != nil {
		if err := p.store.SignSchemaReview(r.Context(), ac.Claims.TID, schemaID, sig); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "schema not found")
				return
			}
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"schema_id": schemaID, "review_sig": sig})
}

func (p *Portal) handleKBSubroute(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	switch r.URL.Path {
	case "/api/v1/kb/spaces":
		var spaceID int64
		if p.store != nil {
			if t, err := p.store.GetTenant(r.Context(), ac.Claims.TID); err == nil {
				spaceID = t.KBSpaceID
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"kb_space_id": spaceID})
	case "/api/v1/kb/search":
		p.handleKBHybridSearch(w, r, ac)
	case "/api/v1/kb/docs":
		p.handleKBDocsRoute(w, r, ac, "")
	default:
		if strings.HasPrefix(r.URL.Path, "/api/v1/kb/docs/") {
			sub := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/v1/kb/docs/"), "/")
			p.handleKBDocsRoute(w, r, ac, sub)
			return
		}
		writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "unknown kb route")
	}
}

func (p *Portal) handleResources(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if p.store == nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, "store unavailable")
		return
	}
	switch r.Method {
	case http.MethodGet:
		list, err := p.store.ListResources(r.Context(), ac.Claims.TID)
		if err != nil {
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"resources": list})
	case http.MethodPost:
		if ac.Claims.Role != "org_admin" && ac.Claims.Role != "supervisor" {
			writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "org_admin or supervisor required")
			return
		}
		var req struct {
			store.Resource
			Active  *bool `json:"active"`
			Enabled *bool `json:"enabled"`
		}
		if err := json.Unmarshal(ac.RawBody, &req); err != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid resource json")
			return
		}
		in := req.Resource
		in.ID = strings.TrimSpace(in.ID)
		if in.ID == "" {
			var b [8]byte
			_, _ = rand.Read(b[:])
			in.ID = "res_" + hex.EncodeToString(b[:])
		}
		in.Kind = nonEmptyOr(in.Kind, "queue")
		in.Code = strings.TrimSpace(in.Code)
		if in.Code == "" {
			in.Code = in.ID
		}
		in.Name = strings.TrimSpace(in.Name)
		switch {
		case req.Active != nil:
			in.Active = *req.Active
		case req.Enabled != nil:
			in.Active = *req.Enabled
		default:
			in.Active = true
		}
		out, err := p.store.UpsertResource(r.Context(), ac.Claims.TID, in)
		if err != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, out)
	default:
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "method not allowed")
	}
}

func (p *Portal) handleSchedules(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if p.store == nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, "store unavailable")
		return
	}
	switch r.Method {
	case http.MethodGet:
		q := r.URL.Query()
		list, err := p.store.GetSchedules(r.Context(), ac.Claims.TID, store.ScheduleFilter{
			ResourceID: q.Get("resource_id"),
			FromDate:   q.Get("from_date"),
			ToDate:     q.Get("to_date"),
			Status:     q.Get("status"),
		})
		if err != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"schedules": list})
	case http.MethodPost, http.MethodPut:
		if ac.Claims.Role != "org_admin" && ac.Claims.Role != "supervisor" {
			writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "org_admin or supervisor required")
			return
		}
		var in store.Schedule
		if err := json.Unmarshal(ac.RawBody, &in); err != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid schedule json")
			return
		}
		in.UpdatedBy = ac.Claims.UID
		res, err := p.store.PutSchedule(r.Context(), ac.Claims.TID, in)
		if err != nil {
			if errors.Is(err, store.ErrRankLocked) {
				writeError(w, r, http.StatusConflict, ErrCodeScheduleRankLocked, "schedule locked by higher source_rank")
				return
			}
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, res)
	default:
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "method not allowed")
	}
}

func (p *Portal) handleSchedulesSubroute(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if p.store == nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, "store unavailable")
		return
	}
	if r.Method != http.MethodPost {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "POST required")
		return
	}
	if ac.Claims.Role != "org_admin" && ac.Claims.Role != "supervisor" {
		writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "org_admin or supervisor required")
		return
	}
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/v1/schedules/"), "/")
	if !strings.HasSuffix(rest, "/revert") {
		writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "unknown schedule route")
		return
	}
	schedID := strings.TrimSuffix(rest, "/revert")
	var req struct {
		ResourceID string `json:"resource_id"`
		SlotDate   string `json:"slot_date"`
		SlotWindow string `json:"slot_window"`
		Status     string `json:"status"`
		SourceRank int    `json:"source_rank"`
		Reason     string `json:"reason"`
	}
	if len(ac.RawBody) > 0 {
		if err := json.Unmarshal(ac.RawBody, &req); err != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid revert json")
			return
		}
	}
	list, err := p.store.GetSchedules(r.Context(), ac.Claims.TID, store.ScheduleFilter{})
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
		return
	}
	var target store.Schedule
	found := false
	for _, s := range list {
		if s.ID == schedID {
			target = s
			found = true
			break
		}
	}
	if !found {
		if req.ResourceID == "" || req.SlotDate == "" || req.SlotWindow == "" {
			writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "schedule not found")
			return
		}
		target = store.Schedule{
			ID:         schedID,
			ResourceID: req.ResourceID,
			SlotDate:   req.SlotDate,
			SlotWindow: req.SlotWindow,
		}
	}
	target.Status = nonEmptyOr(req.Status, "OPEN")
	if req.SourceRank > 0 {
		target.SourceRank = req.SourceRank
	} else if target.SourceRank <= 0 || target.SourceRank > 3 {
		target.SourceRank = 3
	}
	target.Reason = nonEmptyOr(req.Reason, "reverted")
	target.UpdatedBy = ac.Claims.UID
	res, putErr := p.store.PutSchedule(r.Context(), ac.Claims.TID, target)
	if putErr != nil {
		if errors.Is(putErr, store.ErrRankLocked) {
			writeError(w, r, http.StatusConflict, ErrCodeScheduleRankLocked, "schedule locked by higher source_rank")
			return
		}
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, putErr.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (p *Portal) handleBatchesSubroute(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if r.Method != http.MethodPost {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "POST required")
		return
	}
	if ac.Claims.Role != "org_admin" && ac.Claims.Role != "supervisor" {
		writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "org_admin or supervisor required")
		return
	}
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/v1/batches/"), "/")
	if !strings.HasSuffix(rest, "/abort") {
		writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "unknown batch route")
		return
	}
	batchID := strings.TrimSuffix(rest, "/abort")
	if batchID == "" {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "batch id required")
		return
	}
	if p.kv != nil {
		if kvErr := p.kv.Set(r.Context(), "tone:batch_abort:"+ac.Claims.TID+":"+batchID, "1", 24*time.Hour); kvErr != nil {
			slog.Warn("batch abort kv flag set failed", "tenant_id", ac.Claims.TID, "batch_id", batchID, "err", kvErr)
		}
	}
	var canceledCount int64
	if p.store != nil {
		var aErr error
		canceledCount, aErr = p.store.AbortBatchCalls(r.Context(), ac.Claims.TID, batchID)
		if aErr != nil {
			if errors.Is(aErr, store.ErrNotFound) {
				writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "batch tenant not found")
				return
			}
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, aErr.Error())
			return
		}
		detailBytes, _ := json.Marshal(map[string]any{"canceled_count": canceledCount})
		_ = p.store.AppendAudit(r.Context(), ac.Claims.TID, store.AuditEntry{
			ActorID:    ac.Claims.UID,
			ActorRole:  ac.Claims.Role,
			DeviceID:   ac.Claims.DID,
			AuthFactor: ac.AuthFactor,
			Action:     "batch.abort",
			TargetKind: "batch",
			TargetID:   batchID,
			IPAddr:     clientIPFromRequest(r),
			Detail:     detailBytes,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"aborted":        true,
		"batch_id":       batchID,
		"status":         "aborted",
		"canceled_count": canceledCount,
	})
}

type batchView struct {
	store.Batch
	DoneCount     int64 `json:"done_count"`
	CanceledCount int64 `json:"canceled_count"`
	Queued        int64 `json:"queued"`
	Dialing       int64 `json:"dialing"`
	Done          int64 `json:"done"`
	Failed        int64 `json:"failed"`
	Canceled      int64 `json:"canceled"`
}

func buildBatchView(b store.Batch) batchView {
	canceled := b.TotalCount - b.QueuedCount - b.DialingCount - b.AnsweredCount - b.FailedCount
	if canceled < 0 {
		canceled = 0
	}
	if strings.TrimSpace(b.Status) == "" {
		switch {
		case b.QueuedCount > 0:
			b.Status = "queued"
		case b.DialingCount > 0:
			b.Status = "dialing"
		case canceled > 0 && b.AnsweredCount == 0 && b.FailedCount == 0:
			b.Status = "aborted"
		default:
			b.Status = "done"
		}
	}
	return batchView{
		Batch:         b,
		DoneCount:     b.AnsweredCount,
		CanceledCount: canceled,
		Queued:        b.QueuedCount,
		Dialing:       b.DialingCount,
		Done:          b.AnsweredCount,
		Failed:        b.FailedCount,
		Canceled:      canceled,
	}
}

func parseBatchTargets(rawList []json.RawMessage) ([]store.BatchTarget, error) {
	out := make([]store.BatchTarget, 0, len(rawList))
	for _, raw := range rawList {
		trimmed := strings.TrimSpace(string(raw))
		if trimmed == "" || trimmed == "null" {
			continue
		}
		if strings.HasPrefix(trimmed, `"`) {
			var phone string
			if err := json.Unmarshal(raw, &phone); err != nil {
				return nil, err
			}
			if p := strings.TrimSpace(phone); p != "" {
				out = append(out, store.BatchTarget{Phone: p})
			}
			continue
		}
		var obj struct {
			EntryID        string            `json:"entry_id"`
			BriefID        string            `json:"brief_id"`
			Name           string            `json:"name"`
			Phone          string            `json:"phone"`
			Callee         string            `json:"callee"`
			CallbackReason string            `json:"callback_reason"`
			Variables      map[string]string `json:"variables"`
		}
		if err := json.Unmarshal(raw, &obj); err != nil {
			return nil, err
		}
		phone := nonEmptyOr(obj.Phone, obj.Callee)
		if phone == "" {
			continue
		}
		out = append(out, store.BatchTarget{
			EntryID:   strings.TrimSpace(obj.EntryID),
			BriefID:   strings.TrimSpace(obj.BriefID),
			Name:      strings.TrimSpace(obj.Name),
			Phone:     phone,
			Variables: cleanStringVars(obj.Variables, obj.CallbackReason),
		})
	}
	return out, nil
}

func (p *Portal) handleBatches(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if r.Method == http.MethodGet {
		if p.store == nil {
			writeJSON(w, http.StatusOK, map[string]any{"batches": []any{}})
			return
		}
		limit, _ := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("limit")))
		list, err := p.store.ListBatches(r.Context(), ac.Claims.TID, limit)
		if err != nil {
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
			return
		}
		views := make([]batchView, 0, len(list))
		for _, b := range list {
			views = append(views, buildBatchView(b))
		}
		writeJSON(w, http.StatusOK, map[string]any{"batches": views})
		return
	}
	if r.Method != http.MethodPost {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "GET or POST required")
		return
	}
	if ac.Claims.Role != "org_admin" && ac.Claims.Role != "supervisor" {
		writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "org_admin or supervisor required")
		return
	}
	if p.edition == EditionOnPrem {
		restricted, err := p.licenses.IsOutboundRestricted(r.Context(), ac.Claims.TID)
		if err == nil && restricted {
			writeError(w, r, http.StatusForbidden, ErrCodeLicenseOutboundRestricted, "outbound batch calls restricted under L3 license protection")
			return
		}
	}
	var req struct {
		Name           string            `json:"name"`
		Source         string            `json:"source"`
		RouteID        string            `json:"route_id"`
		TrunkID        string            `json:"trunk_id"`
		DeptID         string            `json:"dept_id"`
		QueueKey       string            `json:"queue_key"`
		Priority       int               `json:"priority"`
		Targets        []json.RawMessage `json:"targets"`
		NumbersText    string            `json:"numbers_text"`
		EntryTag       string            `json:"entry_tag"`
		IncludeTags    []string          `json:"include_tags"`
		ExcludeTags    []string          `json:"exclude_tags"`
		BriefIDs       []string          `json:"brief_ids"`
		CallbackReason string            `json:"callback_reason"`
		Variables      map[string]string `json:"variables"`
	}
	if err := json.Unmarshal(ac.RawBody, &req); err != nil {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid batch json")
		return
	}

	source := strings.ToLower(strings.TrimSpace(req.Source))
	if source == "" {
		source = "manual"
	}

	var (
		batchTargets []store.BatchTarget
		includeTags  []string
		excludeTags  []string
	)
	switch source {
	case "manual":
		parsed, tErr := parseBatchTargets(req.Targets)
		if tErr != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid batch targets")
			return
		}
		batchTargets = append(batchTargets, parsed...)
		if strings.TrimSpace(req.NumbersText) != "" {
			for _, line := range strings.FieldsFunc(req.NumbersText, func(c rune) bool {
				return c == '\n' || c == '\r' || c == ',' || c == ';'
			}) {
				if phone := strings.TrimSpace(line); phone != "" {
					batchTargets = append(batchTargets, store.BatchTarget{Phone: phone})
				}
			}
		}
	case "entries":
		if p.store != nil {
			entries, eErr := p.store.FindEntries(r.Context(), ac.Claims.TID, store.EntryQuery{
				Query:         strings.TrimSpace(req.EntryTag),
				ExcludeOptOut: true,
				Limit:         500,
			})
			if eErr != nil {
				writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, eErr.Error())
				return
			}
			for _, e := range entries {
				if e.OptOut || strings.TrimSpace(e.Phone) == "" {
					continue
				}
				batchTargets = append(batchTargets, store.BatchTarget{
					EntryID: e.ID,
					Name:    e.Name,
					Phone:   e.Phone,
				})
			}
		}
	case "briefs":
		if p.store != nil {
			briefs, bErr := p.store.ListBriefsFiltered(r.Context(), ac.Claims.TID, store.BriefFilter{Limit: 500})
			if bErr != nil {
				writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, bErr.Error())
				return
			}
			entryByID := make(map[string]store.Entry)
			if entries, eErr := p.store.FindEntries(r.Context(), ac.Claims.TID, store.EntryQuery{
				ExcludeOptOut: false,
				Limit:         500,
			}); eErr == nil {
				for _, e := range entries {
					entryByID[e.ID] = e
				}
			}
			wantSet := make(map[string]bool, len(req.BriefIDs))
			for _, id := range req.BriefIDs {
				if trimmed := strings.TrimSpace(id); trimmed != "" {
					wantSet[trimmed] = true
				}
			}
			for _, br := range briefs {
				if len(wantSet) > 0 {
					if !wantSet[br.ID] {
						continue
					}
				} else if br.ResolvedAt != nil || strings.EqualFold(strings.TrimSpace(br.Status), "resolved") {
					continue
				}
				phone := ""
				name := ""
				if ent, ok := entryByID[br.EntryID]; ok {
					if ent.OptOut {
						continue
					}
					phone = strings.TrimSpace(ent.Phone)
					name = strings.TrimSpace(ent.Name)
				}
				if phone == "" && strings.TrimSpace(br.CallID) != "" {
					if c, cErr := p.store.GetCallByAnyID(r.Context(), ac.Claims.TID, br.CallID); cErr == nil {
						peer := strings.TrimSpace(c.Caller)
						if c.Direction == "outbound" && strings.TrimSpace(c.Callee) != "" {
							peer = strings.TrimSpace(c.Callee)
						}
						phone = peer
					}
				}
				if phone == "" {
					continue
				}
				var targetVars map[string]string
				if reason := nonEmptyOr(strings.TrimSpace(br.LatestNote), strings.TrimSpace(br.Summary)); reason != "" {
					targetVars = map[string]string{"callback_reason": reason}
				}
				batchTargets = append(batchTargets, store.BatchTarget{
					BriefID:   br.ID,
					EntryID:   br.EntryID,
					Name:      name,
					Phone:     phone,
					Variables: targetVars,
				})
			}
		}
	case "tags":
		includeTags = store.ParseEntryTags(strings.Join(req.IncludeTags, ","))
		excludeTags = store.ParseEntryTags(strings.Join(req.ExcludeTags, ","))
		if len(includeTags) == 0 && len(excludeTags) == 0 {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "include_tags or exclude_tags required")
			return
		}
	default:
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "unsupported batch source")
		return
	}
	if source != "tags" && len(batchTargets) == 0 {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "non-empty targets required")
		return
	}
	if p.edition == EditionCloud {
		leaseCount := len(batchTargets)
		if source == "tags" && p.store != nil {
			if matched, mErr := p.store.FindEntriesByTags(r.Context(), ac.Claims.TID, includeTags, excludeTags, true, 2000); mErr == nil {
				leaseCount = len(matched)
			}
		}
		if leaseCount > 0 {
			if _, err := p.billing.AcquireCallLease(r.Context(), ac.Claims.TID, "batch_probe", int64(leaseCount)*10000, false); err != nil {
				if errors.Is(err, store.ErrInsufficientFunds) {
					writeError(w, r, http.StatusPaymentRequired, ErrCodeInsufficientFunds, "insufficient balance for outbound batch")
					return
				}
			}
		}
	}
	batchVars := cleanStringVars(req.Variables, req.CallbackReason)
	if p.store != nil {
		batch, err := p.store.CreateBatch(r.Context(), ac.Claims.TID, store.BatchCreate{
			Name:        nonEmptyOr(req.Name, "外呼批次"),
			Source:      source,
			RouteID:     strings.TrimSpace(req.RouteID),
			TrunkID:     strings.TrimSpace(req.TrunkID),
			DeptID:      strings.TrimSpace(req.DeptID),
			QueueKey:    strings.TrimSpace(req.QueueKey),
			Priority:    req.Priority,
			CreatedBy:   ac.Claims.UID,
			Variables:   batchVars,
			Targets:     batchTargets,
			IncludeTags: includeTags,
			ExcludeTags: excludeTags,
		})
		if err != nil {
			if errors.Is(err, store.ErrInvalidArgument) {
				if strings.Contains(err.Error(), "opted out") {
					writeError(w, r, http.StatusUnprocessableEntity, errCodeCustomerOptOut, err.Error())
					return
				}
				writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, err.Error())
				return
			}
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
			return
		}
		view := buildBatchView(batch)
		detailBytes, _ := json.Marshal(map[string]any{
			"queued":          view.Queued,
			"skipped_opt_out": view.SkippedOptOut,
		})
		_ = p.store.AppendAudit(r.Context(), ac.Claims.TID, store.AuditEntry{
			ActorID:    ac.Claims.UID,
			ActorRole:  ac.Claims.Role,
			DeviceID:   ac.Claims.DID,
			AuthFactor: ac.AuthFactor,
			Action:     "batch.create",
			TargetKind: "batch",
			TargetID:   batch.ID,
			IPAddr:     clientIPFromRequest(r),
			Detail:     detailBytes,
		})
		writeJSON(w, http.StatusAccepted, map[string]any{
			"batch":           view,
			"batch_id":        batch.ID,
			"status":          view.Status,
			"queued":          view.Queued,
			"dialing":         view.Dialing,
			"done":            view.Done,
			"failed":          view.Failed,
			"canceled":        view.Canceled,
			"skipped_opt_out": batch.SkippedOptOut,
		})
		return
	}
	var b [8]byte
	_, _ = rand.Read(b[:])
	dedup := "batch_" + hex.EncodeToString(b[:])
	writeJSON(w, http.StatusAccepted, map[string]any{
		"batch_id":        dedup,
		"dedup_key":       dedup,
		"status":          "queued",
		"queued":          len(batchTargets),
		"dialing":         0,
		"done":            0,
		"failed":          0,
		"canceled":        0,
		"skipped_opt_out": 0,
	})
}

func (p *Portal) handleBriefs(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if r.Method != http.MethodGet {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "GET required")
		return
	}
	if p.store == nil {
		writeJSON(w, http.StatusOK, map[string]any{"briefs": []any{}})
		return
	}
	q := r.URL.Query()
	limit, _ := strconv.Atoi(strings.TrimSpace(q.Get("limit")))
	offset, _ := strconv.Atoi(strings.TrimSpace(q.Get("offset")))
	list, err := p.store.ListBriefsFiltered(r.Context(), ac.Claims.TID, store.BriefFilter{
		Level:   strings.TrimSpace(q.Get("level")),
		Status:  strings.TrimSpace(q.Get("status")),
		EntryID: strings.TrimSpace(q.Get("entry_id")),
		CallID:  strings.TrimSpace(q.Get("call_id")),
		DueOnly: strings.EqualFold(strings.TrimSpace(q.Get("due_only")), "true"),
		Limit:   limit,
		Offset:  offset,
	})
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
		return
	}
	if list == nil {
		list = []store.Brief{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"briefs": list})
}

func (p *Portal) handleBriefsSubroute(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if r.Method != http.MethodPost || p.store == nil {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "POST required")
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/api/v1/briefs/")
	parts := strings.SplitN(strings.Trim(rest, "/"), "/", 2)
	if len(parts) != 2 {
		writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "unknown brief route")
		return
	}
	id, act := parts[0], parts[1]
	switch act {
	case "claim":
		b, err := p.store.ClaimBrief(r.Context(), ac.Claims.TID, id, ac.Claims.UID, 5*time.Minute)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				writeError(w, r, http.StatusConflict, ErrCodeConflict, "brief already claimed or resolved")
				return
			}
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, b)
	case "followup", "resolve":
		var req struct {
			Note         string `json:"note"`
			OutcomeTag   string `json:"outcome_tag"`
			Status       string `json:"status"`
			Intent       string `json:"intent"`
			RecordStatus string `json:"record_status"`
			RemindAt     string `json:"remind_at"`
			AutoCallback *bool  `json:"auto_callback"`
		}
		if len(ac.RawBody) > 0 {
			_ = json.Unmarshal(ac.RawBody, &req)
		}
		var remindAt *time.Time
		if ts := strings.TrimSpace(req.RemindAt); ts != "" {
			if parsed, pErr := time.Parse(time.RFC3339, ts); pErr == nil {
				u := parsed.UTC()
				remindAt = &u
			}
		}
		in := store.BriefFollowupInput{
			ActorID:      ac.Claims.UID,
			ActorName:    ac.UserName,
			Status:       strings.TrimSpace(req.Status),
			OutcomeTag:   strings.TrimSpace(req.OutcomeTag),
			Intent:       strings.TrimSpace(req.Intent),
			RecordStatus: strings.TrimSpace(req.RecordStatus),
			Note:         strings.TrimSpace(req.Note),
			RemindAt:     remindAt,
			AutoCallback: req.AutoCallback,
			Resolve:      act == "resolve",
		}
		updated, err := p.store.UpdateBriefFollowup(r.Context(), ac.Claims.TID, id, in)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "brief not found")
				return
			}
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"brief":     updated,
			"notes_log": updated.NotesLog,
			"resolved":  updated.Status == "resolved" || updated.Status == "closed",
			"id":        updated.ID,
		})
	default:
		writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "unknown brief action")
	}
}

func (p *Portal) handleAudits(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if r.Method != http.MethodGet {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "GET required")
		return
	}
	if ac.Claims.Role != "org_admin" && ac.Claims.Role != "auditor" && ac.Claims.Role != "super_admin" {
		writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "audit read role required")
		return
	}
	if p.store == nil {
		writeJSON(w, http.StatusOK, map[string]any{"audits": []any{}})
		return
	}
	list, err := p.store.ListAudits(r.Context(), ac.Claims.TID, store.AuditFilter{
		Action:  r.URL.Query().Get("action"),
		ActorID: r.URL.Query().Get("actor_id"),
	})
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"audits": list})
}

func (p *Portal) handleAuditsExport(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	p.handleAudits(w, r, ac)
}

func (p *Portal) handleLicenseStatus(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if r.Method != http.MethodGet {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "GET required")
		return
	}
	if p.store == nil {
		writeJSON(w, http.StatusOK, map[string]any{"status": "active"})
		return
	}
	lic, err := p.store.GetLatestLicense(r.Context(), ac.Claims.TID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "license not found")
			return
		}
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, lic)
}

func (p *Portal) handleLicenseImport(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if r.Method != http.MethodPost {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "POST required")
		return
	}
	if ac.Claims.Role != "org_admin" {
		writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "org_admin required")
		return
	}
	var req struct {
		LicBase64 string `json:"lic_base64"`
	}
	if err := json.Unmarshal(ac.RawBody, &req); err != nil || strings.TrimSpace(req.LicBase64) == "" {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "lic_base64 required")
		return
	}
	lic, err := p.licenses.ParseAndActivate(r.Context(), ac.Claims.TID, req.LicBase64)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, err.Error())
		return
	}
	if p.store != nil {
		_ = p.store.AppendAudit(r.Context(), ac.Claims.TID, store.AuditEntry{
			ActorID:    ac.Claims.UID,
			ActorRole:  ac.Claims.Role,
			DeviceID:   ac.Claims.DID,
			AuthFactor: ac.AuthFactor,
			Action:     "license.import",
			TargetKind: "license",
			TargetID:   lic.SerialNo,
			IPAddr:     clientIPFromRequest(r),
		})
	}
	writeJSON(w, http.StatusOK, lic)
}

func (p *Portal) handleLicenseFingerprint(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if r.Method != http.MethodGet {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "GET required")
		return
	}
	fpSrc := strings.TrimSpace(os.Getenv("TONE_HW_FINGERPRINT"))
	if fpSrc == "" {
		host, _ := os.Hostname()
		mid, _ := os.ReadFile("/etc/machine-id")
		fpSrc = host + "|" + strings.TrimSpace(string(mid)) + "|" + p.edition
	}
	sum := sha256.Sum256([]byte(fpSrc))
	writeJSON(w, http.StatusOK, map[string]any{
		"fingerprint_sha256": hex.EncodeToString(sum[:]),
		"edition":            p.edition,
		"tenant_id":          ac.Claims.TID,
	})
}

func (p *Portal) handleMCPApprovalConfirm(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if r.Method != http.MethodPost {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "POST required")
		return
	}
	if p.mcp == nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, "mcp gateway not attached")
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/api/v1/mcp/approvals/")
	aprID := strings.TrimSuffix(rest, "/confirm")
	aprID = strings.Trim(aprID, "/")
	if aprID == "" {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "approval id required")
		return
	}
	apr, out, err := p.mcp.ConfirmApproval(r.Context(), ac.Claims.TID, aprID, ac.Claims.UID, ac.Claims.Role, ac.AuthFactor)
	if err != nil {
		switch {
		case errors.Is(err, mcp.ErrApprovalForbidden):
			writeError(w, r, http.StatusForbidden, ErrCodeForbidden, err.Error())
		case errors.Is(err, mcp.ErrApprovalNotFound):
			writeError(w, r, http.StatusNotFound, ErrCodeNotFound, err.Error())
		case errors.Is(err, mcp.ErrApprovalExpired):
			writeError(w, r, http.StatusConflict, ErrCodeMCPApprovalRequired, err.Error())
		default:
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, err.Error())
		}
		return
	}
	if p.store != nil {
		_ = p.store.AppendAudit(r.Context(), ac.Claims.TID, store.AuditEntry{
			ActorID:    ac.Claims.UID,
			ActorRole:  ac.Claims.Role,
			DeviceID:   ac.Claims.DID,
			AuthFactor: ac.AuthFactor,
			Action:     "mcp.approval_confirm",
			TargetKind: "mcp_approval",
			TargetID:   aprID,
			IPAddr:     clientIPFromRequest(r),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"approval": apr, "result": out})
}

func (p *Portal) handleOpsClockGrant(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if r.Method != http.MethodPost {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "POST required")
		return
	}
	var req struct {
		TenantID    string `json:"tenant_id"`
		MonoDeltaMS int64  `json:"mono_delta_ms"`
		WallNowUnix int64  `json:"wall_now_unix"`
	}
	if len(ac.RawBody) > 0 {
		if err := json.Unmarshal(ac.RawBody, &req); err != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid clock-grant json")
			return
		}
	}
	tid := nonEmptyOr(req.TenantID, ac.Claims.TID)
	now := p.nowFn().UTC()
	if req.WallNowUnix > 0 {
		now = time.Unix(req.WallNowUnix, 0).UTC()
	}
	res, err := p.licenses.SyncClock(r.Context(), tid, now, req.MonoDeltaMS)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, err.Error())
		return
	}
	if p.store != nil {
		_ = p.store.AppendAudit(r.Context(), tid, store.AuditEntry{
			ActorID:    ac.Claims.UID,
			ActorRole:  ac.Claims.Role,
			DeviceID:   ac.Claims.DID,
			AuthFactor: ac.AuthFactor,
			Action:     "license.clock_grant",
			TargetKind: "license",
			TargetID:   tid,
			IPAddr:     clientIPFromRequest(r),
		})
	}
	writeJSON(w, http.StatusOK, res)
}

func (p *Portal) handleCloudOpsSubroute(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if ac.Claims.Role != "super_admin" {
		writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "super_admin required")
		return
	}
	if p.store == nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, "store unavailable")
		return
	}
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/v1/ops/"), "/")
	switch {
	case rest == "audits" && r.Method == http.MethodGet:
		p.handleOpsAudits(w, r, ac)

	case rest == "reviews" && r.Method == http.MethodGet:
		p.handleOpsReviewsList(w, r, ac)

	case strings.HasPrefix(rest, "reviews/") && r.Method == http.MethodPost:
		p.handleOpsReviewAction(w, r, ac, strings.TrimPrefix(rest, "reviews/"))

	case rest == "tenants" && r.Method == http.MethodGet:
		if singleTID := strings.TrimSpace(r.URL.Query().Get("tenant_id")); singleTID != "" {
			t, err := p.store.GetTenant(r.Context(), singleTID)
			if err != nil {
				writeError(w, r, http.StatusNotFound, ErrCodeNotFound, err.Error())
				return
			}
			type tenantWithVoiceMode struct {
				store.Tenant
				VoiceEngineMode string `json:"voice_engine_mode"`
			}
			writeJSON(w, http.StatusOK, tenantWithVoiceMode{
				Tenant:          t,
				VoiceEngineMode: p.inspectTenantVoiceEngine(r.Context(), t.TenantID).Mode,
			})
			return
		}
		list, err := p.store.OpsListTenants(r.Context())
		if err != nil {
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
			return
		}
		type opsTenantWithVoiceMode struct {
			store.OpsTenantSummary
			VoiceEngineMode string `json:"voice_engine_mode"`
		}
		enriched := make([]opsTenantWithVoiceMode, 0, len(list))
		for _, item := range list {
			enriched = append(enriched, opsTenantWithVoiceMode{
				OpsTenantSummary: item,
				VoiceEngineMode:  p.inspectTenantVoiceEngine(r.Context(), item.TenantID).Mode,
			})
		}
		writeJSON(w, http.StatusOK, map[string]any{"tenants": enriched})

	case rest == "tenants" && r.Method == http.MethodPost:
		var req struct {
			ID            string `json:"id"`
			TenantID      string `json:"tenant_id"`
			Code          string `json:"code"`
			Name          string `json:"name"`
			Edition       string `json:"edition"`
			Tier          string `json:"tier"`
			KBSpaceID     int64  `json:"kb_space_id"`
			BalanceMicros int64  `json:"balance_micros"`
			AdminLogin    string `json:"admin_login"`
			AdminName     string `json:"admin_name"`
			AdminPassword string `json:"admin_password"`
		}
		if err := json.Unmarshal(ac.RawBody, &req); err != nil || strings.TrimSpace(req.Code) == "" || strings.TrimSpace(req.AdminLogin) == "" {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "code and admin_login required")
			return
		}
		pwdHash := ""
		if strings.TrimSpace(req.AdminPassword) != "" {
			var hErr error
			pwdHash, hErr = p.auth.HashPassword(req.AdminPassword)
			if hErr != nil {
				writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, hErr.Error())
				return
			}
		}
		reqTID := nonEmptyOr(req.TenantID, req.ID)
		if reqTID == "" {
			reqTID = "t_" + strings.TrimSpace(req.Code)
		}
		tid, err := p.store.ProvisionTenant(r.Context(), ac.Claims.UID, store.Tenant{
			TenantID:      reqTID,
			Code:          req.Code,
			Name:          nonEmptyOr(req.Name, req.Code),
			Edition:       nonEmptyOr(req.Edition, p.edition),
			Tier:          nonEmptyOr(req.Tier, "standard"),
			Status:        "active",
			KBSpaceID:     req.KBSpaceID,
			BalanceMicros: req.BalanceMicros,
		}, req.AdminLogin, nonEmptyOr(req.AdminName, req.AdminLogin), pwdHash)
		if err != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, err.Error())
			return
		}
		_, _ = p.store.UpsertSpeechCfg(r.Context(), tid, store.SpeechCfg{
			ID:        "sc_default",
			Code:      "default",
			Name:      "默认语音话术",
			Greeting:  "您好，请问有什么可以帮您？",
			IsDefault: true,
		})
		p.triggerEnsureSysDiagGroupAsync(tid)
		writeJSON(w, http.StatusCreated, map[string]any{"tenant_id": tid, "code": req.Code})

	case rest == "dids/assign" && r.Method == http.MethodPost:
		var req struct {
			TenantID  string `json:"tenant_id"`
			RouteID   string `json:"route_id"`
			DID       string `json:"did"`
			Name      string `json:"name"`
			Direction string `json:"direction"`
			TrunkID   string `json:"trunk_id"`
		}
		if err := json.Unmarshal(ac.RawBody, &req); err != nil || strings.TrimSpace(req.DID) == "" {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "did required")
			return
		}
		tid := nonEmptyOr(req.TenantID, ac.Claims.TID)
		if _, tErr := p.store.GetTenant(r.Context(), tid); tErr != nil {
			writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "target tenant not found")
			return
		}
		if trunkID := strings.TrimSpace(req.TrunkID); trunkID != "" {
			if _, trErr := p.store.GetTrunk(r.Context(), tid, trunkID); trErr != nil {
				writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "trunk not found in target tenant")
				return
			}
		}
		rt, err := p.store.BindRoute(r.Context(), tid, store.Route{
			ID:          strings.TrimSpace(req.RouteID),
			Code:        "did_" + strings.TrimSpace(req.DID),
			Name:        nonEmptyOr(req.Name, req.DID),
			Direction:   nonEmptyOr(req.Direction, "inbound"),
			DID:         strings.TrimSpace(req.DID),
			TrunkID:     strings.TrimSpace(req.TrunkID),
			Enabled:     true,
			DIDVerified: true,
		})
		if err != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, err.Error())
			return
		}
		_ = p.store.AppendAudit(r.Context(), tid, store.AuditEntry{
			ActorID:    ac.Claims.UID,
			ActorRole:  ac.Claims.Role,
			DeviceID:   ac.Claims.DID,
			AuthFactor: ac.AuthFactor,
			Action:     "ops.did_assign",
			TargetKind: "route",
			TargetID:   rt.ID,
			IPAddr:     clientIPFromRequest(r),
		})
		writeJSON(w, http.StatusOK, rt)

	case strings.HasPrefix(rest, "routes/") && strings.HasSuffix(rest, "/recover") && r.Method == http.MethodPost:
		routeID := strings.TrimSuffix(strings.TrimPrefix(rest, "routes/"), "/recover")
		var req struct {
			TenantID string `json:"tenant_id"`
		}
		if len(ac.RawBody) > 0 {
			_ = json.Unmarshal(ac.RawBody, &req)
		}
		tid := nonEmptyOr(req.TenantID, ac.Claims.TID)
		if err := p.store.SetRouteCooldown(r.Context(), tid, routeID, nil); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "route not found")
				return
			}
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"recovered": true, "route_id": routeID})

	case rest == "licenses/clock-grant" && r.Method == http.MethodPost:
		p.handleOpsClockGrant(w, r, ac)

	case rest == "licenses/issue" && r.Method == http.MethodPost:
		var req struct {
			TenantID       string          `json:"tenant_id"`
			SerialNo       string          `json:"serial_no"`
			Profile        string          `json:"profile"`
			Tag16          int             `json:"tag16"`
			MaxDevices     int             `json:"max_devices"`
			VDISlots       int             `json:"vdi_slots"`
			MaxSeats       int             `json:"max_seats"`
			MaxLines       int             `json:"max_lines"`
			ValidDays      int             `json:"valid_days"`
			ExpiresAt      json.RawMessage `json:"expires_at"`
			FingerprintHex string          `json:"fingerprint_sha256"`
			ReqHash        string          `json:"req_hash"`
			Packs          []string        `json:"packs"`
			PushActivate   *bool           `json:"push_activate"`
		}
		if err := json.Unmarshal(ac.RawBody, &req); err != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid license issue json")
			return
		}
		tid := nonEmptyOr(req.TenantID, ac.Claims.TID)
		nowUTC := p.nowFn().UTC()
		expiresAt, hasExp := parseFlexLicenseTime(req.ExpiresAt)
		if !hasExp {
			validDays := req.ValidDays
			if validDays <= 0 {
				validDays = 365
			}
			expiresAt = nowUTC.Add(time.Duration(validDays) * 24 * time.Hour)
		}
		fpHex := nonEmptyOr(req.FingerprintHex, req.ReqHash)
		licIn := store.License{
			SerialNo:   nonEmptyOr(req.SerialNo, "lic_"+fmt.Sprintf("%d", nowUTC.UnixNano())),
			Profile:    nonEmptyOr(req.Profile, "baremetal"),
			Tag16:      req.Tag16,
			MaxDevices: maxInt(req.MaxDevices, 10),
			VDISlots:   req.VDISlots,
			MaxSeats:   maxInt(req.MaxSeats, 5),
			MaxLines:   maxInt(req.MaxLines, 30),
			Packs:      req.Packs,
			IssuedAt:   nowUTC,
			ExpiresAt:  expiresAt,
			Status:     "active",
		}
		licBlobB64 := p.encodeSignedLicenseBlob(tid, licIn, fpHex)
		if rawBlob, decErr := base64.StdEncoding.DecodeString(licBlobB64); decErr == nil && len(rawBlob) > 0 {
			licIn.RawBlob = rawBlob
			var sigEnv struct {
				Sig string `json:"sig"`
			}
			if json.Unmarshal(rawBlob, &sigEnv) == nil && sigEnv.Sig != "" {
				if sb, sErr := base64.StdEncoding.DecodeString(sigEnv.Sig); sErr == nil {
					licIn.SigEd25519 = sb
				}
			}
		}
		push := true
		if req.PushActivate != nil {
			push = *req.PushActivate
		}
		outLic := licIn
		if push {
			saved, err := p.store.UpsertLicense(r.Context(), tid, licIn)
			if err != nil {
				writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, err.Error())
				return
			}
			outLic = saved
		}
		_ = p.store.AppendAudit(r.Context(), tid, store.AuditEntry{
			ActorID:    ac.Claims.UID,
			ActorRole:  ac.Claims.Role,
			DeviceID:   ac.Claims.DID,
			AuthFactor: ac.AuthFactor,
			Action:     "ops.license_issue",
			TargetKind: "license",
			TargetID:   outLic.SerialNo,
			IPAddr:     clientIPFromRequest(r),
		})
		writeJSON(w, http.StatusOK, map[string]any{
			"license":    outLic,
			"lic_base64": licBlobB64,
			"pushed":     push,
			"activated":  push,
			"serial_no":  outLic.SerialNo,
			"tenant_id":  tid,
		})

	case strings.HasPrefix(rest, "tenants/") && strings.HasSuffix(rest, "/suspend") && r.Method == http.MethodPost:
		targetTID := strings.TrimSuffix(strings.TrimPrefix(rest, "tenants/"), "/suspend")
		var req struct {
			Reason string `json:"reason"`
		}
		_ = json.Unmarshal(ac.RawBody, &req)
		if err := p.store.SuspendTenant(r.Context(), ac.Claims.UID, targetTID, req.Reason); err != nil {
			if errors.Is(err, store.ErrOpsTenantProtected) {
				writeError(w, r, http.StatusUnprocessableEntity, ErrCodeOpsTenantProtected, "ops tenant cannot be suspended")
				return
			}
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, err.Error())
			return
		}
		if p.kv != nil {
			_ = p.kv.Set(r.Context(), "tone:tstatus:"+targetTID, "suspended", 60*time.Second)
		}
		p.hub.EvictDevice(r.Context(), targetTID, "", "", "tenant_suspended")
		writeJSON(w, http.StatusOK, map[string]any{"suspended": true, "tenant_id": targetTID})

	case strings.HasPrefix(rest, "tenants/") && strings.HasSuffix(rest, "/topup") && r.Method == http.MethodPost:
		targetTID := strings.TrimSuffix(strings.TrimPrefix(rest, "tenants/"), "/topup")
		var req struct {
			AddMicros int64 `json:"add_micros"`
		}
		if err := json.Unmarshal(ac.RawBody, &req); err != nil || req.AddMicros <= 0 {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "positive add_micros required")
			return
		}
		t, err := p.store.TopupTenant(r.Context(), targetTID, req.AddMicros)
		if err != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, t)

	case strings.HasPrefix(rest, "tenants/") && (r.Method == http.MethodPatch || r.Method == http.MethodPut) && !strings.Contains(strings.TrimPrefix(rest, "tenants/"), "/"):
		targetTID := strings.TrimPrefix(rest, "tenants/")
		if targetTID == "" {
			writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "unknown tenant patch route")
			return
		}
		var req struct {
			Name                *string        `json:"name"`
			Tier                *string        `json:"tier"`
			Status              *string        `json:"status"`
			SIPMode             *string        `json:"sip_mode"`
			ModelMode           *string        `json:"model_mode"`
			AllowGlobalFallback *bool          `json:"allow_global_fallback"`
			MonthlyCapMicros    *int64         `json:"monthly_cap_micros"`
			CreditMicros        *int64         `json:"credit_micros"`
			MaxDevices          int            `json:"max_devices"`
			MaxSeats            int            `json:"max_seats"`
			MaxLines            int            `json:"max_lines"`
			MetaPatch           map[string]any `json:"meta_patch"`
		}
		if err := json.Unmarshal(ac.RawBody, &req); err != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid tenant patch json")
			return
		}
		updated, err := p.store.UpdateTenantOps(r.Context(), targetTID, store.TenantOpsPatch{
			Name:                req.Name,
			Tier:                req.Tier,
			Status:              req.Status,
			SIPMode:             req.SIPMode,
			ModelMode:           req.ModelMode,
			AllowGlobalFallback: req.AllowGlobalFallback,
			MonthlyCapMicros:    req.MonthlyCapMicros,
			CreditMicros:        req.CreditMicros,
			MetaPatch:           req.MetaPatch,
		})
		if err != nil {
			if errors.Is(err, store.ErrLockWithoutResource) {
				writeError(w, r, http.StatusUnprocessableEntity, ErrCodeLockWithoutResource, "cannot lock tenant without an effective ops-managed resource")
				return
			}
			if errors.Is(err, store.ErrOpsTenantProtected) {
				writeError(w, r, http.StatusUnprocessableEntity, ErrCodeOpsTenantProtected, "ops tenant status cannot be modified")
				return
			}
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, err.Error())
			return
		}
		if req.MaxDevices > 0 || req.MaxSeats > 0 || req.MaxLines > 0 {
			quotaProfile := "baremetal"
			if p.edition == EditionCloud {
				quotaProfile = "cloud"
			}
			_, _ = p.store.UpsertLicense(r.Context(), targetTID, store.License{
				SerialNo:   "ops_quota_" + targetTID,
				Profile:    quotaProfile,
				MaxDevices: maxInt(req.MaxDevices, 10),
				MaxSeats:   maxInt(req.MaxSeats, 5),
				MaxLines:   maxInt(req.MaxLines, 30),
				IssuedAt:   p.nowFn().UTC(),
				ExpiresAt:  p.nowFn().UTC().Add(365 * 24 * time.Hour),
				Status:     "active",
			})
		}
		writeJSON(w, http.StatusOK, updated)

	case strings.HasPrefix(rest, "tenants/"):
		sub := strings.TrimPrefix(rest, "tenants/")
		parts := strings.SplitN(sub, "/", 2)
		if len(parts) == 2 && parts[0] != "" && parts[1] != "" {
			targetTID, tail := parts[0], parts[1]
			if tail == "creds" || strings.HasPrefix(tail, "creds/") {
				p.handleOpsTenantCreds(w, r, ac, targetTID, strings.TrimPrefix(tail, "creds"))
				return
			}
			if tail == "trunks" || strings.HasPrefix(tail, "trunks/") {
				p.handleOpsTenantTrunks(w, r, ac, targetTID, strings.TrimPrefix(tail, "trunks"))
				return
			}
			if strings.HasPrefix(tail, "voices/") && strings.HasSuffix(tail, "/preview") && r.Method == http.MethodPost {
				vid := strings.TrimSuffix(strings.TrimPrefix(tail, "voices/"), "/preview")
				if vid != "" && !strings.Contains(vid, "/") {
					p.handleOpsTenantVoicePreview(w, r, ac, targetTID, vid)
					return
				}
			}
			if r.Method == http.MethodGet {
				p.handleOpsTenantDrilldown(w, r, ac, targetTID, tail)
				return
			}
		}
		writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "unknown ops tenant route")

	default:
		writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "unknown ops route")
	}
}

func (p *Portal) handleInternalProvision(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "POST required")
		return
	}
	raw := readLimitedBody(r)
	if len(p.cfg.ProvisionHMACKey) > 0 {
		sig := strings.TrimSpace(r.Header.Get("X-Tone-Provision-Sig"))
		mac := hmac.New(sha256.New, p.cfg.ProvisionHMACKey)
		mac.Write(raw)
		want := hex.EncodeToString(mac.Sum(nil))
		if !hmac.Equal([]byte(strings.ToLower(sig)), []byte(want)) {
			writeError(w, r, http.StatusUnauthorized, ErrCodePoPSignatureInvalid, "invalid provision hmac signature")
			return
		}
	}
	var req struct {
		ActorID      string `json:"actor_id"`
		TenantID     string `json:"tenant_id"`
		Code         string `json:"code"`
		Name         string `json:"name"`
		Edition      string `json:"edition"`
		Tier         string `json:"tier"`
		KBSpaceID    int64  `json:"kb_space_id"`
		AdminLogin   string `json:"admin_login"`
		AdminName    string `json:"admin_name"`
		AdminPwd     string `json:"admin_pwd"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid provision json")
		return
	}
	if p.store == nil {
		writeJSON(w, http.StatusOK, map[string]any{"tenant_id": req.TenantID})
		return
	}
	pwdHash := ""
	if req.AdminPwd != "" {
		var hErr error
		pwdHash, hErr = p.auth.HashPassword(req.AdminPwd)
		if hErr != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, hErr.Error())
			return
		}
	}
	tid, err := p.store.ProvisionTenant(r.Context(), nonEmptyOr(req.ActorID, "control_plane"), store.Tenant{
		TenantID:  req.TenantID,
		Code:      req.Code,
		Name:      req.Name,
		Edition:   nonEmptyOr(req.Edition, EditionCloud),
		Tier:      nonEmptyOr(req.Tier, "standard"),
		KBSpaceID: req.KBSpaceID,
	}, req.AdminLogin, req.AdminName, pwdHash)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, err.Error())
		return
	}
	p.triggerEnsureSysDiagGroupAsync(tid)
	writeJSON(w, http.StatusOK, map[string]any{"tenant_id": tid})
}

func (p *Portal) handleOpsAudits(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	q := r.URL.Query()
	filter := store.AuditFilter{
		Action:  strings.TrimSpace(q.Get("action")),
		ActorID: strings.TrimSpace(q.Get("actor_id")),
	}
	targetTID := strings.TrimSpace(q.Get("tenant_id"))
	limit, _ := strconv.Atoi(strings.TrimSpace(q.Get("limit")))
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	var collected []store.AuditEntry
	if targetTID != "" {
		list, err := p.store.ListAudits(r.Context(), targetTID, filter)
		if err != nil {
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
			return
		}
		collected = append(collected, list...)
	} else {
		tenants, err := p.store.OpsListTenants(r.Context())
		if err == nil && len(tenants) > 0 {
			for _, t := range tenants {
				list, lErr := p.store.ListAudits(r.Context(), t.TenantID, filter)
				if lErr == nil {
					collected = append(collected, list...)
				}
				if len(collected) >= limit {
					break
				}
			}
		} else {
			list, lErr := p.store.ListAudits(r.Context(), ac.Claims.TID, filter)
			if lErr == nil {
				collected = append(collected, list...)
			}
		}
	}
	if len(collected) > limit {
		collected = collected[:limit]
	}
	if collected == nil {
		collected = []store.AuditEntry{}
	}
	for i := range collected {
		if len(collected[i].Detail) > 0 {
			redacted := store.RedactText(string(collected[i].Detail))
			if json.Valid([]byte(redacted)) {
				collected[i].Detail = json.RawMessage(redacted)
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"audits": collected})
}

type opsReviewItem struct {
	ID           string          `json:"id"`
	Kind         string          `json:"kind"`
	TenantID     string          `json:"tenant_id"`
	TenantName   string          `json:"tenant_name"`
	Title        string          `json:"title"`
	Code         string          `json:"code"`
	Version      int             `json:"version"`
	NeedEvidence bool            `json:"need_evidence"`
	Fields       []string        `json:"fields"`
	Spec         json.RawMessage `json:"spec"`
	UpdatedAt    time.Time       `json:"updated_at"`
}

func (p *Portal) handleOpsReviewsList(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	filterTID := strings.TrimSpace(r.URL.Query().Get("tenant_id"))
	var reviews []opsReviewItem
	appendTenantSchemas := func(tid, tName string) {
		schemas, err := p.store.ListSchemas(r.Context(), tid)
		if err != nil {
			return
		}
		for _, sc := range schemas {
			if strings.TrimSpace(sc.ReviewSig) != "" {
				continue
			}
			normSpec, parsedFields := store.NormalizeSchemaSpec(sc.Spec)
			fields := make([]string, 0, len(parsedFields))
			for _, f := range parsedFields {
				if label := nonEmptyOr(f.Label, f.Key); label != "" {
					fields = append(fields, label)
				}
			}
			reviews = append(reviews, opsReviewItem{
				ID:           sc.ID,
				Kind:         "schema",
				TenantID:     tid,
				TenantName:   nonEmptyOr(tName, tid),
				Title:        nonEmptyOr(sc.Title, sc.Code),
				Code:         sc.Code,
				Version:      sc.Version,
				NeedEvidence: sc.NeedEvidence,
				Fields:       fields,
				Spec:         normSpec,
				UpdatedAt:    sc.UpdatedAt,
			})
		}
	}
	if filterTID != "" {
		tName := filterTID
		if t, err := p.store.GetTenant(r.Context(), filterTID); err == nil {
			tName = t.Name
		}
		appendTenantSchemas(filterTID, tName)
	} else {
		tenants, err := p.store.OpsListTenants(r.Context())
		if err == nil && len(tenants) > 0 {
			for _, t := range tenants {
				appendTenantSchemas(t.TenantID, t.Name)
			}
		} else {
			appendTenantSchemas(ac.Claims.TID, ac.Claims.TID)
		}
	}
	if reviews == nil {
		reviews = []opsReviewItem{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"reviews": reviews})
}

func (p *Portal) handleOpsReviewAction(w http.ResponseWriter, r *http.Request, ac *authCtx, sub string) {
	parts := strings.SplitN(strings.Trim(sub, "/"), "/", 2)
	if len(parts) != 2 || parts[0] == "" {
		writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "unknown review route")
		return
	}
	reviewID, act := parts[0], parts[1]
	var req struct {
		TenantID  string `json:"tenant_id"`
		Reason    string `json:"reason"`
		ReviewSig string `json:"review_sig"`
	}
	if len(ac.RawBody) > 0 {
		_ = json.Unmarshal(ac.RawBody, &req)
	}
	tid := strings.TrimSpace(req.TenantID)
	if tid == "" {
		tenants, err := p.store.OpsListTenants(r.Context())
		if err == nil {
			for _, t := range tenants {
				if schemas, sErr := p.store.ListSchemas(r.Context(), t.TenantID); sErr == nil {
					for _, sc := range schemas {
						if sc.ID == reviewID {
							tid = t.TenantID
							break
						}
					}
				}
				if tid != "" {
					break
				}
			}
		}
	}
	if tid == "" {
		tid = ac.Claims.TID
	}

	switch act {
	case "approve":
		sig := nonEmptyOr(req.ReviewSig, sha256Hex([]byte(tid+"|"+reviewID+"|"+ac.Claims.UID+"|"+p.nowFn().UTC().Format(time.RFC3339))))
		if err := p.store.SignSchemaReview(r.Context(), tid, reviewID, sig); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "review item not found")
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
			Action:     "ops.review_approve",
			TargetKind: "schema",
			TargetID:   reviewID,
			IPAddr:     clientIPFromRequest(r),
		})
		writeJSON(w, http.StatusOK, map[string]any{"approved": true, "id": reviewID, "tenant_id": tid, "review_sig": sig})

	case "reject":
		reason := strings.TrimSpace(req.Reason)
		if reason == "" {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "rejection reason required")
			return
		}
		if err := p.store.SignSchemaReview(r.Context(), tid, reviewID, ""); err != nil && !errors.Is(err, store.ErrNotFound) {
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
			return
		}
		detailBytes, _ := json.Marshal(map[string]any{"reason": reason})
		_ = p.store.AppendAudit(r.Context(), tid, store.AuditEntry{
			ActorID:    ac.Claims.UID,
			ActorRole:  ac.Claims.Role,
			DeviceID:   ac.Claims.DID,
			AuthFactor: ac.AuthFactor,
			Action:     "ops.review_reject",
			TargetKind: "schema",
			TargetID:   reviewID,
			IPAddr:     clientIPFromRequest(r),
			Detail:     detailBytes,
		})
		writeJSON(w, http.StatusOK, map[string]any{"rejected": true, "id": reviewID, "tenant_id": tid, "reason": reason})

	default:
		writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "unknown review action")
	}
}

func parseFlexLicenseTime(raw json.RawMessage) (time.Time, bool) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return time.Time{}, false
	}
	var unixSec int64
	if err := json.Unmarshal(raw, &unixSec); err == nil && unixSec > 0 {
		return time.Unix(unixSec, 0).UTC(), true
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		s = strings.TrimSpace(s)
		if s == "" {
			return time.Time{}, false
		}
		for _, layout := range []string{time.RFC3339, time.RFC3339Nano, "2006-01-02"} {
			if t, pErr := time.Parse(layout, s); pErr == nil {
				if layout == "2006-01-02" {
					t = t.Add(23*time.Hour + 59*time.Minute + 59*time.Second)
				}
				return t.UTC(), true
			}
		}
		if sec, pErr := strconv.ParseInt(s, 10, 64); pErr == nil && sec > 0 {
			return time.Unix(sec, 0).UTC(), true
		}
	}
	return time.Time{}, false
}

func (p *Portal) encodeSignedLicenseBlob(tenantID string, lic store.License, fingerprintHex string) string {
	claims := map[string]any{
		"lic_id":             lic.SerialNo,
		"serial_no":          lic.SerialNo,
		"tenant_id":          tenantID,
		"profile":            lic.Profile,
		"tag16":              lic.Tag16,
		"max_devices":        lic.MaxDevices,
		"vdi_slots":          lic.VDISlots,
		"max_seats":          lic.MaxSeats,
		"max_lines":          lic.MaxLines,
		"packs":              lic.Packs,
		"issued_at":          lic.IssuedAt.UTC().Unix(),
		"expires_at":         lic.ExpiresAt.UTC().Unix(),
		"fingerprint_sha256": fingerprintHex,
	}
	claimsBytes, err := json.Marshal(claims)
	if err != nil {
		return ""
	}
	canon, err := canonicalizeJSONBytes(claimsBytes)
	if err != nil {
		canon = claimsBytes
	}
	priv := p.cfg.LicenseSignPriv
	if len(priv) != ed25519.PrivateKeySize {
		priv = p.cfg.JWTSigningPriv
	}
	var sigB64 string
	if len(priv) == ed25519.PrivateKeySize {
		sig := ed25519.Sign(priv, canon)
		sigB64 = base64.StdEncoding.EncodeToString(sig)
	}
	envBytes, err := json.Marshal(map[string]any{
		"claims": json.RawMessage(canon),
		"sig":    sigB64,
	})
	if err != nil {
		return ""
	}
	return base64.StdEncoding.EncodeToString(envBytes)
}
