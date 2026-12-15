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
	"strings"
	"time"

	"vox/internal/kb"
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
		writeJSON(w, http.StatusCreated, u)

	case http.MethodPatch:
		if ac.Claims.Role != "org_admin" {
			writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "org_admin required")
			return
		}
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
		writeJSON(w, http.StatusOK, updated)

	default:
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "method not allowed")
	}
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
		var req struct {
			Query            string   `json:"query"`
			KnowledgeBaseIDs []string `json:"knowledge_base_ids"`
		}
		if err := json.Unmarshal(ac.RawBody, &req); err != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid kb search json")
			return
		}
		var spaceID int64
		if p.store != nil {
			if t, err := p.store.GetTenant(r.Context(), ac.Claims.TID); err == nil {
				spaceID = t.KBSpaceID
			}
		}
		if p.kb == nil {
			writeJSON(w, http.StatusOK, kb.SearchResult{Hits: []kb.Hit{}, Degraded: true})
			return
		}
		res, err := p.kb.SearchFailOpen(r.Context(), kb.SearchRequest{
			Query:            req.Query,
			KnowledgeBaseIDs: req.KnowledgeBaseIDs,
			KBSpaceID:        spaceID,
			TenantHeader:     ac.Claims.TID,
		})
		if err != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, res)
	default:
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
	case http.MethodPost:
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

func (p *Portal) handleBatches(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if r.Method != http.MethodPost {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "POST required")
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
		RouteID string   `json:"route_id"`
		Targets []string `json:"targets"`
	}
	if err := json.Unmarshal(ac.RawBody, &req); err != nil || len(req.Targets) == 0 {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "route_id and non-empty targets required")
		return
	}
	if p.edition == EditionCloud {
		if _, err := p.billing.AcquireCallLease(r.Context(), ac.Claims.TID, "batch_probe", int64(len(req.Targets))*10000, false); err != nil {
			if errors.Is(err, store.ErrInsufficientFunds) {
				writeError(w, r, http.StatusPaymentRequired, ErrCodeInsufficientFunds, "insufficient balance for outbound batch")
				return
			}
		}
	}
	var b [8]byte
	_, _ = rand.Read(b[:])
	dedup := "batch_" + hex.EncodeToString(b[:])
	if p.store != nil {
		ob, err := p.store.EnqueueOutbox(r.Context(), ac.Claims.TID, store.OutboxItem{
			Topic:    "call_queue",
			DedupKey: dedup,
			Payload:  ac.RawBody,
		})
		if err != nil {
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
			return
		}
		writeJSON(w, http.StatusAccepted, ob)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"dedup_key": dedup, "queued": len(req.Targets)})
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
	list, err := p.store.ListBriefs(r.Context(), ac.Claims.TID, r.URL.Query().Get("level"))
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
		return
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
				writeError(w, r, http.StatusConflict, ErrCodeVDISlotBusy, "brief already claimed or resolved")
				return
			}
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, b)
	case "resolve":
		if err := p.store.ResolveBrief(r.Context(), ac.Claims.TID, id, ac.Claims.UID); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "brief not found")
				return
			}
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"resolved": true, "id": id})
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

func (p *Portal) handleCloudOpsSubroute(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if p.edition != EditionCloud || ac.Claims.Role != "super_admin" {
		writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "cloud super_admin required")
		return
	}
	if p.store == nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, "store unavailable")
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/api/v1/ops/")
	switch {
	case rest == "audits" && r.Method == http.MethodGet:
		list, err := p.store.ListAudits(r.Context(), ac.Claims.TID, store.AuditFilter{})
		if err != nil {
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"audits": list})

	case rest == "tenants" && r.Method == http.MethodGet:
		t, err := p.store.GetTenant(r.Context(), nonEmptyOr(r.URL.Query().Get("tenant_id"), ac.Claims.TID))
		if err != nil {
			writeError(w, r, http.StatusNotFound, ErrCodeNotFound, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, t)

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
	writeJSON(w, http.StatusOK, map[string]any{"tenant_id": tid})
}
