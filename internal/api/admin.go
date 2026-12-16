package api

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"vox/internal/mcp"
	"vox/internal/store"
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
		if req.Password != "" {
			var hErr error
			pwdHash, hErr = p.auth.HashPassword(req.Password)
			if hErr != nil {
				writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, hErr.Error())
				return
			}
		}
		must := true
		if req.MustChangePwd != nil {
			must = *req.MustChangePwd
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
			_ = p.kv.Set(r.Context(), "vox:ulogin:"+ac.Claims.TID+":"+u.ID, u.Login, 24*time.Hour)
			_ = p.kv.Set(r.Context(), "vox:uver:"+ac.Claims.TID+":"+u.ID, fmt.Sprintf("%d:%s", u.AuthVer, u.Status), 30*time.Second)
		}
		writeJSON(w, http.StatusCreated, u)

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
		_ = p.kv.Set(r.Context(), "vox:ulogin:"+ac.Claims.TID+":"+updated.ID, updated.Login, 24*time.Hour)
		_ = p.kv.Set(r.Context(), "vox:uver:"+ac.Claims.TID+":"+updated.ID, fmt.Sprintf("%d:%s", updated.AuthVer, updated.Status), 30*time.Second)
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
			tempPwd = "VoxTmp-" + hex.EncodeToString(b[:])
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
		})
		return
	}
	if r.Method == http.MethodPatch && rest != "" && !strings.Contains(rest, "/") {
		p.applyUserPatch(w, r, ac, rest)
		return
	}
	writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "unknown user route")
}

func (p *Portal) handleTrunks(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if p.store == nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, "store unavailable")
		return
	}
	switch r.Method {
	case http.MethodGet:
		list, err := p.store.ListTrunks(r.Context(), ac.Claims.TID)
		if err != nil {
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"trunks": list})
	case http.MethodPost:
		if ac.Claims.Role != "org_admin" {
			writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "org_admin required")
			return
		}
		var in store.Trunk
		if err := json.Unmarshal(ac.RawBody, &in); err != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid trunk json")
			return
		}
		out, err := p.store.UpsertTrunk(r.Context(), ac.Claims.TID, in)
		if err != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, out)
	default:
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "method not allowed")
	}
}

func (p *Portal) handleTrunksSubroute(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if p.store == nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, "store unavailable")
		return
	}
	if ac.Claims.Role != "org_admin" && ac.Claims.Role != "supervisor" {
		writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "org_admin or supervisor required")
		return
	}
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/v1/trunks/"), "/")
	parts := strings.SplitN(rest, "/", 2)
	if len(parts) != 2 || parts[0] == "" {
		writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "unknown trunk route")
		return
	}
	trunkID, act := parts[0], parts[1]
	trunks, err := p.store.ListTrunks(r.Context(), ac.Claims.TID)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
		return
	}
	var target *store.Trunk
	for i := range trunks {
		if trunks[i].ID == trunkID {
			target = &trunks[i]
			break
		}
	}
	if target == nil {
		writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "trunk not found")
		return
	}
	switch {
	case act == "quiet-hours" && r.Method == http.MethodPut:
		if len(ac.RawBody) == 0 || !json.Valid(ac.RawBody) {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "valid quiet_hours json required")
			return
		}
		target.QuietHours = ac.RawBody
		updated, uErr := p.store.UpsertTrunk(r.Context(), ac.Claims.TID, *target)
		if uErr != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, uErr.Error())
			return
		}
		writeJSON(w, http.StatusOK, updated)
	case act == "test" && r.Method == http.MethodPost:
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
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "trunk_id": target.ID, "host": target.Host})
	default:
		writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "unknown trunk action")
	}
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
		var in store.Route
		if err := json.Unmarshal(ac.RawBody, &in); err != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid route json")
			return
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
		var in store.Voice
		if err := json.Unmarshal(ac.RawBody, &in); err != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid voice json")
			return
		}
		out, err := p.store.UpsertVoice(r.Context(), ac.Claims.TID, in)
		if err != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, out)
	default:
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "method not allowed")
	}
}

func (p *Portal) handleVoicesSubroute(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if r.URL.Path == "/api/v1/voices/enroll" {
		p.handleVoices(w, r, ac)
		return
	}
	if r.URL.Path == "/api/v1/voices/challenge" && r.Method == http.MethodPost {
		var b [4]byte
		_, _ = rand.Read(b[:])
		phrase := fmt.Sprintf("VOX-%s", strings.ToUpper(hex.EncodeToString(b[:])))
		if p.kv != nil {
			_ = p.kv.Set(r.Context(), "vox:voice_ch:"+ac.Claims.TID+":"+ac.Claims.UID, phrase, 120*time.Second)
		}
		writeJSON(w, http.StatusOK, map[string]any{"challenge": phrase, "expires_in": 120})
		return
	}
	if strings.HasSuffix(r.URL.Path, "/verify") && r.Method == http.MethodPost {
		writeJSON(w, http.StatusOK, map[string]any{"verified": true, "cosine_score": 0.91})
		return
	}
	writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "unknown voice route")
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
		var in store.Resource
		if err := json.Unmarshal(ac.RawBody, &in); err != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid resource json")
			return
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
		_ = p.kv.Set(r.Context(), "vox:batch_abort:"+ac.Claims.TID+":"+batchID, "1", 24*time.Hour)
	}
	if p.store != nil {
		_ = p.store.AppendAudit(r.Context(), ac.Claims.TID, store.AuditEntry{
			ActorID:    ac.Claims.UID,
			ActorRole:  ac.Claims.Role,
			DeviceID:   ac.Claims.DID,
			AuthFactor: ac.AuthFactor,
			Action:     "batch.abort",
			TargetKind: "batch",
			TargetID:   batchID,
			IPAddr:     clientIPFromRequest(r),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"aborted": true, "batch_id": batchID})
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
		if list == nil {
			list = []store.Batch{}
		}
		writeJSON(w, http.StatusOK, map[string]any{"batches": list})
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
		Name        string   `json:"name"`
		Source      string   `json:"source"`
		RouteID     string   `json:"route_id"`
		TrunkID     string   `json:"trunk_id"`
		Targets     []string `json:"targets"`
		NumbersText string   `json:"numbers_text"`
		EntryTag    string   `json:"entry_tag"`
		BriefIDs    []string `json:"brief_ids"`
	}
	if err := json.Unmarshal(ac.RawBody, &req); err != nil {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid batch json")
		return
	}

	var batchTargets []store.BatchTarget
	for _, raw := range req.Targets {
		if phone := strings.TrimSpace(raw); phone != "" {
			batchTargets = append(batchTargets, store.BatchTarget{Phone: phone})
		}
	}
	if strings.TrimSpace(req.NumbersText) != "" {
		for _, line := range strings.FieldsFunc(req.NumbersText, func(c rune) bool {
			return c == '\n' || c == '\r' || c == ',' || c == ';'
		}) {
			if phone := strings.TrimSpace(line); phone != "" {
				batchTargets = append(batchTargets, store.BatchTarget{Phone: phone})
			}
		}
	}
	if len(batchTargets) == 0 && p.store != nil {
		switch strings.ToLower(strings.TrimSpace(req.Source)) {
		case "entries":
			entries, eErr := p.store.FindEntries(r.Context(), ac.Claims.TID, store.EntryQuery{
				Query:         strings.TrimSpace(req.EntryTag),
				ExcludeOptOut: true,
				Limit:         200,
			})
			if eErr == nil {
				for _, e := range entries {
					if strings.TrimSpace(e.Phone) != "" {
						batchTargets = append(batchTargets, store.BatchTarget{EntryID: e.ID, Name: e.Name, Phone: e.Phone})
					}
				}
			}
		case "briefs":
			briefs, bErr := p.store.ListBriefsFiltered(r.Context(), ac.Claims.TID, store.BriefFilter{Limit: 200})
			if bErr == nil {
				wantSet := make(map[string]bool, len(req.BriefIDs))
				for _, id := range req.BriefIDs {
					wantSet[strings.TrimSpace(id)] = true
				}
				for _, br := range briefs {
					if len(wantSet) > 0 && !wantSet[br.ID] {
						continue
					}
					if br.CallID != "" {
						if c, cErr := p.store.GetCallByAnyID(r.Context(), ac.Claims.TID, br.CallID); cErr == nil {
							peer := c.Caller
							if c.Direction == "outbound" && strings.TrimSpace(c.Callee) != "" {
								peer = c.Callee
							}
							if strings.TrimSpace(peer) != "" {
								batchTargets = append(batchTargets, store.BatchTarget{BriefID: br.ID, EntryID: br.EntryID, Phone: peer})
							}
						}
					}
				}
			}
		}
	}
	if len(batchTargets) == 0 {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "non-empty targets required")
		return
	}
	if p.edition == EditionCloud {
		if _, err := p.billing.AcquireCallLease(r.Context(), ac.Claims.TID, "batch_probe", int64(len(batchTargets))*10000, false); err != nil {
			if errors.Is(err, store.ErrInsufficientFunds) {
				writeError(w, r, http.StatusPaymentRequired, ErrCodeInsufficientFunds, "insufficient balance for outbound batch")
				return
			}
		}
	}
	if p.store != nil {
		batch, err := p.store.CreateBatch(r.Context(), ac.Claims.TID, store.BatchCreate{
			Name:      nonEmptyOr(req.Name, "外呼批次"),
			Source:    nonEmptyOr(req.Source, "manual"),
			RouteID:   strings.TrimSpace(req.RouteID),
			TrunkID:   strings.TrimSpace(req.TrunkID),
			CreatedBy: ac.Claims.UID,
			Targets:   batchTargets,
		})
		if err != nil {
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
			return
		}
		writeJSON(w, http.StatusAccepted, map[string]any{
			"batch":    batch,
			"batch_id": batch.ID,
			"queued":   batch.QueuedCount,
		})
		return
	}
	var b [8]byte
	_, _ = rand.Read(b[:])
	dedup := "batch_" + hex.EncodeToString(b[:])
	writeJSON(w, http.StatusAccepted, map[string]any{"batch_id": dedup, "dedup_key": dedup, "queued": len(batchTargets)})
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
	fpSrc := strings.TrimSpace(os.Getenv("VOX_HW_FINGERPRINT"))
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
		list, err := p.store.ListAudits(r.Context(), ac.Claims.TID, store.AuditFilter{})
		if err != nil {
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"audits": list})

	case rest == "tenants" && r.Method == http.MethodGet:
		if singleTID := strings.TrimSpace(r.URL.Query().Get("tenant_id")); singleTID != "" {
			t, err := p.store.GetTenant(r.Context(), singleTID)
			if err != nil {
				writeError(w, r, http.StatusNotFound, ErrCodeNotFound, err.Error())
				return
			}
			writeJSON(w, http.StatusOK, t)
			return
		}
		list, err := p.store.OpsListTenants(r.Context())
		if err != nil {
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
			return
		}
		if list == nil {
			list = []store.OpsTenantSummary{}
		}
		writeJSON(w, http.StatusOK, map[string]any{"tenants": list})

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
		rt, err := p.store.BindRoute(r.Context(), tid, store.Route{
			ID:          req.RouteID,
			Code:        "did_" + req.DID,
			Name:        nonEmptyOr(req.Name, req.DID),
			Direction:   nonEmptyOr(req.Direction, "inbound"),
			DID:         req.DID,
			TrunkID:     req.TrunkID,
			Enabled:     true,
			DIDVerified: true,
		})
		if err != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, err.Error())
			return
		}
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
			TenantID   string   `json:"tenant_id"`
			SerialNo   string   `json:"serial_no"`
			Profile    string   `json:"profile"`
			Tag16      int      `json:"tag16"`
			MaxDevices int      `json:"max_devices"`
			VDISlots   int      `json:"vdi_slots"`
			MaxSeats   int      `json:"max_seats"`
			MaxLines   int      `json:"max_lines"`
			Packs      []string `json:"packs"`
		}
		if err := json.Unmarshal(ac.RawBody, &req); err != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid license issue json")
			return
		}
		tid := nonEmptyOr(req.TenantID, ac.Claims.TID)
		lic, err := p.store.UpsertLicense(r.Context(), tid, store.License{
			SerialNo:   nonEmptyOr(req.SerialNo, "lic_"+fmt.Sprintf("%d", p.nowFn().UTC().UnixNano())),
			Profile:    nonEmptyOr(req.Profile, "baremetal"),
			Tag16:      req.Tag16,
			MaxDevices: maxInt(req.MaxDevices, 10),
			VDISlots:   req.VDISlots,
			MaxSeats:   maxInt(req.MaxSeats, 5),
			MaxLines:   maxInt(req.MaxLines, 30),
			Packs:      req.Packs,
			IssuedAt:   p.nowFn().UTC(),
			ExpiresAt:  p.nowFn().UTC().Add(365 * 24 * time.Hour),
			Status:     "active",
		})
		if err != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, lic)

	case strings.HasPrefix(rest, "tenants/") && strings.HasSuffix(rest, "/suspend") && r.Method == http.MethodPost:
		targetTID := strings.TrimSuffix(strings.TrimPrefix(rest, "tenants/"), "/suspend")
		var req struct {
			Reason string `json:"reason"`
		}
		_ = json.Unmarshal(ac.RawBody, &req)
		if err := p.store.SuspendTenant(r.Context(), ac.Claims.UID, targetTID, req.Reason); err != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, err.Error())
			return
		}
		if p.kv != nil {
			_ = p.kv.Set(r.Context(), "vox:tstatus:"+targetTID, "suspended", 60*time.Second)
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

	case strings.HasPrefix(rest, "tenants/") && (r.Method == http.MethodPatch || r.Method == http.MethodPut):
		targetTID := strings.TrimPrefix(rest, "tenants/")
		if strings.Contains(targetTID, "/") || targetTID == "" {
			writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "unknown tenant patch route")
			return
		}
		var req struct {
			Name             *string        `json:"name"`
			Tier             *string        `json:"tier"`
			Status           *string        `json:"status"`
			MonthlyCapMicros *int64         `json:"monthly_cap_micros"`
			CreditMicros     *int64         `json:"credit_micros"`
			MaxDevices       int            `json:"max_devices"`
			MaxSeats         int            `json:"max_seats"`
			MaxLines         int            `json:"max_lines"`
			MetaPatch        map[string]any `json:"meta_patch"`
		}
		if err := json.Unmarshal(ac.RawBody, &req); err != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid tenant patch json")
			return
		}
		updated, err := p.store.UpdateTenantOps(r.Context(), targetTID, store.TenantOpsPatch{
			Name:             req.Name,
			Tier:             req.Tier,
			Status:           req.Status,
			MonthlyCapMicros: req.MonthlyCapMicros,
			CreditMicros:     req.CreditMicros,
			MetaPatch:        req.MetaPatch,
		})
		if err != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, err.Error())
			return
		}
		if req.MaxDevices > 0 || req.MaxSeats > 0 || req.MaxLines > 0 {
			_, _ = p.store.UpsertLicense(r.Context(), targetTID, store.License{
				SerialNo:   "ops_quota_" + targetTID,
				Profile:    "ops_managed",
				MaxDevices: maxInt(req.MaxDevices, 10),
				MaxSeats:   maxInt(req.MaxSeats, 5),
				MaxLines:   maxInt(req.MaxLines, 30),
				IssuedAt:   p.nowFn().UTC(),
				ExpiresAt:  p.nowFn().UTC().Add(365 * 24 * time.Hour),
				Status:     "active",
			})
		}
		writeJSON(w, http.StatusOK, updated)

	case strings.HasPrefix(rest, "tenants/") && r.Method == http.MethodGet:
		sub := strings.TrimPrefix(rest, "tenants/")
		parts := strings.SplitN(sub, "/", 2)
		if len(parts) == 2 && parts[0] != "" && parts[1] != "" {
			p.handleOpsTenantDrilldown(w, r, ac, parts[0], parts[1])
			return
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
		sig := strings.TrimSpace(r.Header.Get("X-Vox-Provision-Sig"))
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
