package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"tone/internal/store"
)

type tagUpsertReq struct {
	ID         string `json:"id"`
	DeptID     string `json:"dept_id"`
	Code       string `json:"code"`
	Name       string `json:"name"`
	GroupCode  string `json:"group_code"`
	Exclusive  *bool  `json:"exclusive"`
	Kind       string `json:"kind"`
	Color      string `json:"color"`
	Criteria   string `json:"criteria"`
	AutoOptOut *bool  `json:"auto_opt_out"`
	EscalateIM *bool  `json:"escalate_im"`
	Enabled    *bool  `json:"enabled"`
}

func (p *Portal) handleTags(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if p.store == nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, "store unavailable")
		return
	}
	switch r.Method {
	case http.MethodGet:
		if _, err := p.store.EnsureDefaultTags(r.Context(), ac.Claims.TID); err != nil {
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
			return
		}
		q := r.URL.Query()
		deptID := strings.TrimSpace(q.Get("dept_id"))
		kind := strings.TrimSpace(q.Get("kind"))
		includeGlobal := !strings.EqualFold(strings.TrimSpace(q.Get("include_global")), "false")
		enabledOnly := strings.EqualFold(strings.TrimSpace(q.Get("enabled_only")), "true")

		list, err := p.store.ListTagDefs(r.Context(), ac.Claims.TID, deptID, kind)
		if err != nil {
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
			return
		}
		filtered := make([]store.TagDef, 0, len(list))
		for _, item := range list {
			if !includeGlobal && deptID != "" && deptID != "all" && deptID != "global" && item.DeptID == "" {
				continue
			}
			if enabledOnly && !item.Enabled {
				continue
			}
			filtered = append(filtered, item)
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"tags":  filtered,
			"items": filtered,
		})

	case http.MethodPost:
		p.upsertTagHandler(w, r, ac, "")

	default:
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "GET or POST required")
	}
}

func (p *Portal) handleTagsSubroute(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if p.store == nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, "store unavailable")
		return
	}
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/v1/tags/"), "/")
	if rest == "" {
		writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "invalid tag route")
		return
	}

	if strings.HasSuffix(rest, "/promote") {
		tagID := strings.TrimSuffix(rest, "/promote")
		if tagID == "" || strings.Contains(tagID, "/") {
			writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "invalid tag promote route")
			return
		}
		p.handleTagPromote(w, r, ac, tagID)
		return
	}
	if strings.HasSuffix(rest, "/merge") {
		tagID := strings.TrimSuffix(rest, "/merge")
		if tagID == "" || strings.Contains(tagID, "/") {
			writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "invalid tag merge route")
			return
		}
		p.handleTagMerge(w, r, ac, tagID)
		return
	}
	if strings.Contains(rest, "/") {
		writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "invalid tag route")
		return
	}

	tagID := rest
	switch r.Method {
	case http.MethodGet:
		def, err := p.store.GetTagDef(r.Context(), ac.Claims.TID, tagID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "tag not found")
				return
			}
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, def)

	case http.MethodPut, http.MethodPatch:
		p.upsertTagHandler(w, r, ac, tagID)

	case http.MethodDelete:
		if ac.Claims.Role != "org_admin" && ac.Claims.Role != "supervisor" {
			writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "org_admin or supervisor required")
			return
		}
		if err := p.store.DeleteTagDef(r.Context(), ac.Claims.TID, tagID); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "tag not found")
				return
			}
			if errors.Is(err, store.ErrInvalidArgument) {
				writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, err.Error())
				return
			}
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
			return
		}
		_ = p.store.AppendAudit(r.Context(), ac.Claims.TID, store.AuditEntry{
			ActorID:    ac.Claims.UID,
			ActorRole:  ac.Claims.Role,
			DeviceID:   ac.Claims.DID,
			AuthFactor: ac.AuthFactor,
			Action:     "tag.delete",
			TargetKind: "tag_def",
			TargetID:   tagID,
			IPAddr:     clientIPFromRequest(r),
		})
		writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": tagID})

	default:
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "method not allowed")
	}
}

func (p *Portal) upsertTagHandler(w http.ResponseWriter, r *http.Request, ac *authCtx, pathID string) {
	if ac.Claims.Role != "org_admin" && ac.Claims.Role != "supervisor" {
		writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "org_admin or supervisor required")
		return
	}
	var req tagUpsertReq
	if err := json.Unmarshal(ac.RawBody, &req); err != nil {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid tag json")
		return
	}

	targetID := nonEmptyOr(strings.TrimSpace(pathID), strings.TrimSpace(req.ID))
	in := store.TagDef{
		ID:        targetID,
		DeptID:    strings.TrimSpace(req.DeptID),
		Code:      strings.TrimSpace(req.Code),
		Name:      strings.TrimSpace(req.Name),
		GroupCode: strings.TrimSpace(req.GroupCode),
		Kind:      strings.TrimSpace(req.Kind),
		Color:     strings.TrimSpace(req.Color),
		Criteria:  strings.TrimSpace(req.Criteria),
		Enabled:   true,
	}

	if pathID != "" {
		existing, err := p.store.GetTagDef(r.Context(), ac.Claims.TID, pathID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "tag not found")
				return
			}
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
			return
		}
		if in.Name == "" {
			in.Name = existing.Name
		}
		if in.Code == "" {
			in.Code = existing.Code
		}
		if in.Kind == "" {
			in.Kind = existing.Kind
		}
		if in.Color == "" {
			in.Color = existing.Color
		}
		in.Exclusive = existing.Exclusive
		in.AutoOptOut = existing.AutoOptOut
		in.EscalateIM = existing.EscalateIM
		in.Enabled = existing.Enabled
	}

	if req.Exclusive != nil {
		in.Exclusive = *req.Exclusive
	}
	if req.AutoOptOut != nil {
		in.AutoOptOut = *req.AutoOptOut
	}
	if req.EscalateIM != nil {
		in.EscalateIM = *req.EscalateIM
	}
	if req.Enabled != nil {
		in.Enabled = *req.Enabled
	}
	if in.Name == "" {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "tag name is required")
		return
	}

	saved, err := p.store.UpsertTagDef(r.Context(), ac.Claims.TID, in)
	if err != nil {
		if errors.Is(err, store.ErrInvalidArgument) {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, err.Error())
			return
		}
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
		return
	}

	detailBytes, _ := json.Marshal(map[string]any{
		"name":         saved.Name,
		"dept_id":      saved.DeptID,
		"kind":         saved.Kind,
		"group_code":   saved.GroupCode,
		"exclusive":    saved.Exclusive,
		"auto_opt_out": saved.AutoOptOut,
		"escalate_im":  saved.EscalateIM,
	})
	_ = p.store.AppendAudit(r.Context(), ac.Claims.TID, store.AuditEntry{
		ActorID:    ac.Claims.UID,
		ActorRole:  ac.Claims.Role,
		DeviceID:   ac.Claims.DID,
		AuthFactor: ac.AuthFactor,
		Action:     "tag.upsert",
		TargetKind: "tag_def",
		TargetID:   saved.ID,
		IPAddr:     clientIPFromRequest(r),
		Detail:     detailBytes,
	})

	status := http.StatusOK
	if r.Method == http.MethodPost && pathID == "" {
		status = http.StatusCreated
	}
	writeJSON(w, status, saved)
}

func (p *Portal) handleTagPromote(w http.ResponseWriter, r *http.Request, ac *authCtx, tagID string) {
	if r.Method != http.MethodPost {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "POST required")
		return
	}
	if ac.Claims.Role != "org_admin" && ac.Claims.Role != "supervisor" {
		writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "org_admin or supervisor required")
		return
	}
	var req store.TagPromoteInput
	if len(strings.TrimSpace(string(ac.RawBody))) > 0 {
		if err := json.Unmarshal(ac.RawBody, &req); err != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid tag promote json")
			return
		}
	}
	promoted, err := p.store.PromoteCandidateTag(r.Context(), ac.Claims.TID, tagID, req)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "tag not found")
			return
		}
		if errors.Is(err, store.ErrInvalidArgument) {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, err.Error())
			return
		}
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
		return
	}
	detailBytes, _ := json.Marshal(map[string]any{
		"name":         promoted.Name,
		"dept_id":      promoted.DeptID,
		"group_code":   promoted.GroupCode,
		"exclusive":    promoted.Exclusive,
		"auto_opt_out": promoted.AutoOptOut,
		"escalate_im":  promoted.EscalateIM,
	})
	_ = p.store.AppendAudit(r.Context(), ac.Claims.TID, store.AuditEntry{
		ActorID:    ac.Claims.UID,
		ActorRole:  ac.Claims.Role,
		DeviceID:   ac.Claims.DID,
		AuthFactor: ac.AuthFactor,
		Action:     "tag.promote",
		TargetKind: "tag_def",
		TargetID:   promoted.ID,
		IPAddr:     clientIPFromRequest(r),
		Detail:     detailBytes,
	})
	writeJSON(w, http.StatusOK, promoted)
}

func (p *Portal) handleTagMerge(w http.ResponseWriter, r *http.Request, ac *authCtx, sourceID string) {
	if r.Method != http.MethodPost {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "POST required")
		return
	}
	if ac.Claims.Role != "org_admin" && ac.Claims.Role != "supervisor" {
		writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "org_admin or supervisor required")
		return
	}
	var req struct {
		TargetTagID string `json:"target_tag_id"`
		TargetID    string `json:"target_id"`
	}
	if err := json.Unmarshal(ac.RawBody, &req); err != nil {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid tag merge json")
		return
	}
	targetID := nonEmptyOr(strings.TrimSpace(req.TargetTagID), strings.TrimSpace(req.TargetID))
	if targetID == "" {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "target_tag_id is required")
		return
	}

	mergedCount, err := p.store.MergeTagDefs(r.Context(), ac.Claims.TID, sourceID, targetID, ac.Claims.UID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "source or target tag not found")
			return
		}
		if errors.Is(err, store.ErrInvalidArgument) {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, err.Error())
			return
		}
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
		return
	}

	detailBytes, _ := json.Marshal(map[string]any{
		"source_tag_id":  sourceID,
		"target_tag_id":  targetID,
		"merged_entries": mergedCount,
	})
	_ = p.store.AppendAudit(r.Context(), ac.Claims.TID, store.AuditEntry{
		ActorID:    ac.Claims.UID,
		ActorRole:  ac.Claims.Role,
		DeviceID:   ac.Claims.DID,
		AuthFactor: ac.AuthFactor,
		Action:     "tag.merge",
		TargetKind: "tag_def",
		TargetID:   targetID,
		IPAddr:     clientIPFromRequest(r),
		Detail:     detailBytes,
	})

	resp := map[string]any{
		"merged":          true,
		"merged_entries":  mergedCount,
		"updated_entries": mergedCount,
	}
	if targetDef, gErr := p.store.GetTagDef(r.Context(), ac.Claims.TID, targetID); gErr == nil {
		resp["target"] = targetDef
	}
	writeJSON(w, http.StatusOK, resp)
}

func (p *Portal) handleEntryTags(w http.ResponseWriter, r *http.Request, ac *authCtx, entryID string) {
	if p.store == nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, "store unavailable")
		return
	}
	switch r.Method {
	case http.MethodGet:
		entry, err := p.store.GetEntry(r.Context(), ac.Claims.TID, entryID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "entry not found")
				return
			}
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
			return
		}
		limit, _ := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("limit")))
		events, err := p.store.ListTagEvents(r.Context(), ac.Claims.TID, entryID, limit)
		if err != nil {
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
			return
		}
		if events == nil {
			events = []store.TagEvent{}
		}
		locked := entry.LockedTags
		if locked == nil {
			locked = []string{}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"entry_id":    entry.ID,
			"entry_name":  entry.Name,
			"phone":       entry.Phone,
			"tags":        store.ParseEntryTags(entry.Tags),
			"locked_tags": locked,
			"opt_out":     entry.OptOut,
			"events":      events,
		})

	case http.MethodPost:
		if ac.Claims.Role == "auditor" {
			writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "auditor role is read-only")
			return
		}
		var req struct {
			DeptID      string   `json:"dept_id"`
			AddTags     []string `json:"add_tags"`
			RemoveTags  []string `json:"remove_tags"`
			LockTags    []string `json:"lock_tags"`
			UnlockTags  []string `json:"unlock_tags"`
			ForceUnlock bool     `json:"force_unlock"`
			Reason      string   `json:"reason"`
		}
		if err := json.Unmarshal(ac.RawBody, &req); err != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid entry tags json")
			return
		}
		res, err := p.store.ApplyCustomerTags(r.Context(), ac.Claims.TID, store.TagApplyInput{
			EntryID:     entryID,
			DeptID:      strings.TrimSpace(req.DeptID),
			ActorKind:   "manual",
			ActorName:   ac.Claims.UID,
			AddTags:     req.AddTags,
			RemoveTags:  req.RemoveTags,
			LockTags:    req.LockTags,
			UnlockTags:  req.UnlockTags,
			ForceUnlock: req.ForceUnlock,
			Reason:      strings.TrimSpace(req.Reason),
		})
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "entry not found")
				return
			}
			if errors.Is(err, store.ErrInvalidArgument) {
				writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, err.Error())
				return
			}
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
			return
		}

		detailBytes, _ := json.Marshal(map[string]any{
			"added_tags":    res.AddedTags,
			"removed_tags":  res.RemovedTags,
			"replaced_tags": res.ReplacedTags,
			"locked_tags":   res.LockedTags,
			"auto_opted_out": res.AutoOptedOut,
		})
		_ = p.store.AppendAudit(r.Context(), ac.Claims.TID, store.AuditEntry{
			ActorID:    ac.Claims.UID,
			ActorRole:  ac.Claims.Role,
			DeviceID:   ac.Claims.DID,
			AuthFactor: ac.AuthFactor,
			Action:     "entry.tags.update",
			TargetKind: "entry",
			TargetID:   entryID,
			IPAddr:     clientIPFromRequest(r),
			Detail:     detailBytes,
		})

		entry, _ := p.store.GetEntry(r.Context(), ac.Claims.TID, entryID)
		events, _ := p.store.ListTagEvents(r.Context(), ac.Claims.TID, entryID, 50)
		if events == nil {
			events = []store.TagEvent{}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"entry_id":      entryID,
			"entry_name":    entry.Name,
			"phone":         entry.Phone,
			"tags":          res.CurrentTags,
			"locked_tags":   res.LockedTags,
			"opt_out":       entry.OptOut,
			"added_tags":    res.AddedTags,
			"replaced_tags": res.ReplacedTags,
			"removed_tags":  res.RemovedTags,
			"event_id":      res.EventID,
			"events":        events,
		})

	default:
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "GET or POST required")
	}
}
