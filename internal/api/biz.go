package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"vox/internal/kb"
	"vox/internal/store"
)

func maskPhoneDigits(raw string) string {
	s := strings.TrimSpace(raw)
	if len(s) < 7 {
		if s == "" {
			return ""
		}
		return "****"
	}
	return s[:3] + "****" + s[len(s)-4:]
}

func (p *Portal) checkTenantSupportGrant(ctx context.Context, tenantID, code string) bool {
	c := strings.TrimSpace(code)
	if c == "" || p.kv == nil {
		return false
	}
	if _, ok, err := p.kv.Get(ctx, "vox:support_grant:"+tenantID+":tenant:"+c); err == nil && ok {
		return true
	}
	return false
}

func (p *Portal) handleSupportGrants(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if r.Method != http.MethodPost {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "POST required")
		return
	}
	if ac.Claims.Role != "org_admin" {
		writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "org_admin required to issue support grant")
		return
	}
	var req struct {
		CallID   string `json:"call_id"`
		TTLHours int    `json:"ttl_hours"`
	}
	if len(ac.RawBody) > 0 {
		_ = json.Unmarshal(ac.RawBody, &req)
	}
	ttlHours := req.TTLHours
	if ttlHours <= 0 || ttlHours > 4 {
		ttlHours = 4
	}
	ttl := time.Duration(ttlHours) * time.Hour
	var rnd [6]byte
	_, _ = rand.Read(rnd[:])
	code := "SG-" + strings.ToUpper(hex.EncodeToString(rnd[:]))
	if p.kv != nil {
		_ = p.kv.Set(r.Context(), "vox:support_grant:"+ac.Claims.TID+":tenant:"+code, ac.Claims.UID, ttl)
		if cid := strings.TrimSpace(req.CallID); cid != "" {
			_ = p.kv.Set(r.Context(), "vox:support_grant:"+ac.Claims.TID+":"+cid+":"+code, ac.Claims.UID, ttl)
		}
	}
	if p.store != nil {
		_ = p.store.AppendAudit(r.Context(), ac.Claims.TID, store.AuditEntry{
			ActorID:    ac.Claims.UID,
			ActorRole:  ac.Claims.Role,
			DeviceID:   ac.Claims.DID,
			AuthFactor: ac.AuthFactor,
			Action:     "tenant.support_grant_issue",
			TargetKind: "tenant",
			TargetID:   ac.Claims.TID,
			IPAddr:     clientIPFromRequest(r),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"code":       code,
		"tenant_id":  ac.Claims.TID,
		"expires_at": p.nowFn().UTC().Add(ttl).Format(time.RFC3339),
		"ttl_sec":    int(ttl.Seconds()),
	})
}

func (p *Portal) handleSupportGrantsSubroute(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if r.Method != http.MethodDelete && r.Method != http.MethodPost {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "DELETE required")
		return
	}
	if ac.Claims.Role != "org_admin" {
		writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "org_admin required")
		return
	}
	code := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/v1/support-grants/"), "/")
	if code == "" {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "grant code required")
		return
	}
	if p.kv != nil {
		_ = p.kv.Del(r.Context(), "vox:support_grant:"+ac.Claims.TID+":tenant:"+code)
	}
	if p.store != nil {
		_ = p.store.AppendAudit(r.Context(), ac.Claims.TID, store.AuditEntry{
			ActorID:    ac.Claims.UID,
			ActorRole:  ac.Claims.Role,
			DeviceID:   ac.Claims.DID,
			AuthFactor: ac.AuthFactor,
			Action:     "tenant.support_grant_revoke",
			TargetKind: "tenant",
			TargetID:   code,
			IPAddr:     clientIPFromRequest(r),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"revoked": true, "code": code})
}

func (p *Portal) handleOpsTenantDrilldown(w http.ResponseWriter, r *http.Request, ac *authCtx, targetTID, section string) {
	if r.Method != http.MethodGet {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "GET required")
		return
	}
	grantCode := strings.TrimSpace(r.Header.Get("X-Vox-Support-Grant"))
	if grantCode == "" {
		grantCode = strings.TrimSpace(r.URL.Query().Get("support_grant"))
	}
	grantActive := p.checkTenantSupportGrant(r.Context(), targetTID, grantCode)
	masked := !grantActive

	_ = p.store.AppendAudit(r.Context(), targetTID, store.AuditEntry{
		ActorID:    ac.Claims.UID,
		ActorRole:  ac.Claims.Role,
		DeviceID:   ac.Claims.DID,
		AuthFactor: ac.AuthFactor,
		Action:     "ops.drilldown." + section,
		TargetKind: "tenant",
		TargetID:   targetTID,
		IPAddr:     clientIPFromRequest(r),
	})

	switch section {
	case "overview":
		t, err := p.store.GetTenant(r.Context(), targetTID)
		if err != nil {
			writeError(w, r, http.StatusNotFound, ErrCodeNotFound, err.Error())
			return
		}
		stats, _ := p.store.GetCallStats(r.Context(), targetTID, nil, nil)
		writeJSON(w, http.StatusOK, map[string]any{
			"tenant_id":    targetTID,
			"masked":       masked,
			"grant_active": grantActive,
			"tenant":       t,
			"stats":        stats,
		})
	case "stats":
		stats, err := p.store.GetCallStats(r.Context(), targetTID, nil, nil)
		if err != nil {
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"tenant_id":    targetTID,
			"masked":       masked,
			"grant_active": grantActive,
			"stats":        stats,
		})
	case "calls":
		list, err := p.store.ListCalls(r.Context(), targetTID, store.CallFilter{Limit: 100})
		if err != nil {
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
			return
		}
		if masked {
			for i := range list {
				list[i].Caller = maskPhoneDigits(list[i].Caller)
				list[i].Callee = maskPhoneDigits(list[i].Callee)
				list[i].ProtectedMeta = nil
				list[i].WAVPath = ""
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"tenant_id":    targetTID,
			"masked":       masked,
			"grant_active": grantActive,
			"calls":        list,
		})
	case "records":
		list, err := p.store.ListRecordsFiltered(r.Context(), targetTID, store.RecordFilter{Limit: 100})
		if err != nil {
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
			return
		}
		if masked {
			for i := range list {
				list[i].Data = json.RawMessage(`{"masked":true}`)
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"tenant_id":    targetTID,
			"masked":       masked,
			"grant_active": grantActive,
			"records":      list,
		})
	case "briefs":
		list, err := p.store.ListBriefsFiltered(r.Context(), targetTID, store.BriefFilter{Limit: 100})
		if err != nil {
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
			return
		}
		if masked {
			for i := range list {
				list[i].Summary = store.RedactText(list[i].Summary)
				list[i].LatestNote = store.RedactText(list[i].LatestNote)
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"tenant_id":    targetTID,
			"masked":       masked,
			"grant_active": grantActive,
			"briefs":       list,
		})
	case "users":
		list, err := p.store.ListUsers(r.Context(), targetTID, store.UserFilter{Limit: 200})
		if err != nil {
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"tenant_id":    targetTID,
			"masked":       masked,
			"grant_active": grantActive,
			"users":        list,
		})
	case "devices":
		list, err := p.store.ListDevices(r.Context(), targetTID)
		if err != nil {
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"tenant_id":    targetTID,
			"masked":       masked,
			"grant_active": grantActive,
			"devices":      list,
		})
	case "routes":
		list, err := p.store.ListRoutesRich(r.Context(), targetTID)
		if err != nil {
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"tenant_id":    targetTID,
			"masked":       masked,
			"grant_active": grantActive,
			"routes":       list,
		})
	case "kb":
		docs, err := p.store.ListKBDocs(r.Context(), targetTID)
		if err != nil {
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
			return
		}
		if masked {
			for i := range docs {
				docs[i].RawText = ""
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"tenant_id":    targetTID,
			"masked":       masked,
			"grant_active": grantActive,
			"docs":         docs,
		})
	default:
		writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "unknown ops drilldown section")
	}
}

func (p *Portal) handleSpeechConfigs(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if p.store == nil {
		writeJSON(w, http.StatusOK, map[string]any{"configs": []any{}})
		return
	}
	switch r.Method {
	case http.MethodGet:
		list, err := p.store.ListSpeechCfgs(r.Context(), ac.Claims.TID)
		if err != nil {
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
			return
		}
		if list == nil {
			list = []store.SpeechCfg{}
		}
		writeJSON(w, http.StatusOK, map[string]any{"configs": list})
	case http.MethodPost, http.MethodPut:
		if ac.Claims.Role != "org_admin" && ac.Claims.Role != "supervisor" {
			writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "org_admin or supervisor required")
			return
		}
		var in store.SpeechCfg
		if err := json.Unmarshal(ac.RawBody, &in); err != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid speech config json")
			return
		}
		in.Code = nonEmptyOr(in.Code, "default")
		in.ID = nonEmptyOr(in.ID, "sc_"+in.Code)
		in.Name = nonEmptyOr(in.Name, in.Code)
		saved, err := p.store.UpsertSpeechCfg(r.Context(), ac.Claims.TID, in)
		if err != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, saved)
	default:
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "GET or POST required")
	}
}

func (p *Portal) handleCallsList(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if r.Method != http.MethodGet {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "GET required")
		return
	}
	if p.store == nil {
		writeJSON(w, http.StatusOK, map[string]any{"calls": []any{}})
		return
	}
	q := r.URL.Query()
	limit, _ := strconv.Atoi(strings.TrimSpace(q.Get("limit")))
	offset, _ := strconv.Atoi(strings.TrimSpace(q.Get("offset")))
	list, err := p.store.ListCalls(r.Context(), ac.Claims.TID, store.CallFilter{
		Direction:  strings.TrimSpace(q.Get("direction")),
		Status:     strings.TrimSpace(q.Get("status")),
		BatchID:    strings.TrimSpace(q.Get("batch_id")),
		Resolution: strings.TrimSpace(q.Get("resolution")),
		Query:      strings.TrimSpace(q.Get("q")),
		Limit:      limit,
		Offset:     offset,
	})
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
		return
	}
	if list == nil {
		list = []store.Call{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"calls": list})
}

func (p *Portal) handleCallsStats(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if r.Method != http.MethodGet {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "GET required")
		return
	}
	if p.store == nil {
		writeJSON(w, http.StatusOK, store.CallStats{
			DailyTrend:  []store.CallTrendPoint{},
			HourlyTrend: []store.CallTrendPoint{},
		})
		return
	}
	var from, to *time.Time
	if daysStr := strings.TrimSpace(r.URL.Query().Get("days")); daysStr != "" {
		if d, err := strconv.Atoi(daysStr); err == nil && d > 0 && d <= 365 {
			t0 := p.nowFn().UTC().AddDate(0, 0, -d)
			from = &t0
		}
	}
	stats, err := p.store.GetCallStats(r.Context(), ac.Claims.TID, from, to)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, stats)
}

func (p *Portal) handleRecords(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if r.Method != http.MethodGet {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "GET required")
		return
	}
	if p.store == nil {
		writeJSON(w, http.StatusOK, map[string]any{"records": []any{}})
		return
	}
	q := r.URL.Query()
	limit, _ := strconv.Atoi(strings.TrimSpace(q.Get("limit")))
	offset, _ := strconv.Atoi(strings.TrimSpace(q.Get("offset")))
	list, err := p.store.ListRecordsFiltered(r.Context(), ac.Claims.TID, store.RecordFilter{
		CallID:   strings.TrimSpace(q.Get("call_id")),
		SchemaID: strings.TrimSpace(q.Get("schema_id")),
		EntryID:  strings.TrimSpace(q.Get("entry_id")),
		Status:   strings.TrimSpace(q.Get("status")),
		Intent:   strings.TrimSpace(q.Get("intent")),
		Query:    strings.TrimSpace(q.Get("q")),
		Limit:    limit,
		Offset:   offset,
	})
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
		return
	}
	if list == nil {
		list = []store.Record{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"records": list})
}

func (p *Portal) handleRecordsExport(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if r.Method != http.MethodGet {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "GET required")
		return
	}
	var list []store.Record
	if p.store != nil {
		q := r.URL.Query()
		var err error
		list, err = p.store.ListRecordsFiltered(r.Context(), ac.Claims.TID, store.RecordFilter{
			Status: strings.TrimSpace(q.Get("status")),
			Intent: strings.TrimSpace(q.Get("intent")),
			Query:  strings.TrimSpace(q.Get("q")),
			Limit:  2000,
		})
		if err != nil {
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
			return
		}
	}
	if list == nil {
		list = []store.Record{}
	}
	format := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("format")))
	if format == "json" {
		writeJSON(w, http.StatusOK, map[string]any{"records": list})
		return
	}

	var buf bytes.Buffer
	buf.WriteString("\xef\xbb\xbf")
	cw := csv.NewWriter(&buf)

	type specField struct {
		Key   string `json:"key"`
		Label string `json:"label"`
	}
	schemaTitles := make(map[string]string)
	var fieldKeys []string
	fieldLabels := make(map[string]string)
	if p.store != nil {
		if schemas, sErr := p.store.ListSchemas(r.Context(), ac.Claims.TID); sErr == nil {
			for _, sc := range schemas {
				schemaTitles[sc.ID] = nonEmptyOr(sc.Title, sc.ID)
				var spec struct {
					Fields []specField `json:"fields"`
				}
				if json.Unmarshal(sc.Spec, &spec) == nil {
					for _, f := range spec.Fields {
						k := strings.TrimSpace(f.Key)
						if k == "" {
							continue
						}
						if _, exists := fieldLabels[k]; !exists {
							fieldKeys = append(fieldKeys, k)
							fieldLabels[k] = nonEmptyOr(f.Label, k)
						}
					}
				}
			}
		}
	}

	headers := []string{"记录编号", "通话编号", "表单名称", "客户档案", "状态", "意向等级", "创建时间"}
	for _, k := range fieldKeys {
		headers = append(headers, fieldLabels[k])
	}
	if len(fieldKeys) == 0 {
		headers = append(headers, "结构化摘要")
	}
	_ = cw.Write(headers)
	for _, rec := range list {
		schemaName := schemaTitles[rec.SchemaID]
		if schemaName == "" {
			schemaName = rec.SchemaID
		}
		row := []string{
			rec.ID,
			rec.CallID,
			schemaName,
			rec.EntryID,
			rec.Status,
			rec.Intent,
			rec.CreatedAt.UTC().Format(time.RFC3339),
		}
		if len(fieldKeys) > 0 {
			var parsed map[string]any
			_ = json.Unmarshal(rec.Data, &parsed)
			for _, k := range fieldKeys {
				val := ""
				if parsed != nil {
					if v, ok := parsed[k]; ok && v != nil {
						switch tv := v.(type) {
						case string:
							val = tv
						default:
							if b, mErr := json.Marshal(tv); mErr == nil {
								val = string(b)
							}
						}
					}
				}
				row = append(row, val)
			}
		} else {
			row = append(row, string(rec.Data))
		}
		_ = cw.Write(row)
	}
	cw.Flush()
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="vox-records.csv"`)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}

func (p *Portal) handleKBDocsRoute(w http.ResponseWriter, r *http.Request, ac *authCtx, subPath string) {
	var spaceID int64
	if p.store != nil {
		if t, err := p.store.GetTenant(r.Context(), ac.Claims.TID); err == nil {
			spaceID = t.KBSpaceID
		}
	}

	// /api/v1/kb/docs/{id} or /api/v1/kb/docs/{id}/reindex
	if subPath != "" {
		if strings.HasSuffix(subPath, "/reindex") && r.Method == http.MethodPost {
			if ac.Claims.Role != "org_admin" && ac.Claims.Role != "supervisor" {
				writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "org_admin or supervisor required")
				return
			}
			docID := strings.TrimSuffix(subPath, "/reindex")
			if p.store == nil {
				writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "doc not found")
				return
			}
			doc, _, err := p.store.GetKBDoc(r.Context(), ac.Claims.TID, docID)
			if err != nil {
				if errors.Is(err, store.ErrNotFound) {
					writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "kb doc not found")
					return
				}
				writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
				return
			}
			chunks := kb.ChunkDocument(doc.Kind, doc.Title, doc.RawText, kb.ChunkOptions{})
			saved, uErr := p.store.UpsertKBDoc(r.Context(), ac.Claims.TID, doc, chunks)
			if uErr != nil {
				writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, uErr.Error())
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"doc": saved, "chunk_cnt": saved.ChunkCnt})
			return
		}
		if r.Method == http.MethodDelete {
			if ac.Claims.Role != "org_admin" && ac.Claims.Role != "supervisor" {
				writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "org_admin or supervisor required")
				return
			}
			if p.store != nil {
				if err := p.store.DeleteKBDoc(r.Context(), ac.Claims.TID, subPath); err != nil {
					if errors.Is(err, store.ErrNotFound) {
						writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "kb doc not found")
						return
					}
					writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
					return
				}
			}
			writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": subPath})
			return
		}
		if r.Method == http.MethodGet && p.store != nil {
			doc, chunks, err := p.store.GetKBDoc(r.Context(), ac.Claims.TID, subPath)
			if err != nil {
				if errors.Is(err, store.ErrNotFound) {
					writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "kb doc not found")
					return
				}
				writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"doc": doc, "chunks": chunks})
			return
		}
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "method not allowed")
		return
	}

	if r.Method == http.MethodGet {
		var docs []store.KBDoc
		if p.store != nil {
			var err error
			docs, err = p.store.ListKBDocs(r.Context(), ac.Claims.TID)
			if err != nil {
				writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
				return
			}
		}
		if docs == nil {
			docs = []store.KBDoc{}
		}
		writeJSON(w, http.StatusOK, map[string]any{"kb_space_id": spaceID, "docs": docs})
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
	var req struct {
		ID      string `json:"id"`
		DocID   string `json:"doc_id"`
		Title   string `json:"title"`
		Kind    string `json:"kind"`
		RawText string `json:"raw_text"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal(ac.RawBody, &req); err != nil || strings.TrimSpace(req.Title) == "" {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "title required")
		return
	}
	rawText := nonEmptyOr(req.RawText, req.Content)
	kind := nonEmptyOr(req.Kind, "markdown")
	docID := nonEmptyOr(req.ID, req.DocID)
	chunks := kb.ChunkDocument(kind, req.Title, rawText, kb.ChunkOptions{})

	if p.store != nil {
		saved, err := p.store.UpsertKBDoc(r.Context(), ac.Claims.TID, store.KBDoc{
			ID:      docID,
			Title:   strings.TrimSpace(req.Title),
			Kind:    kind,
			RawText: rawText,
		}, chunks)
		if err != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, err.Error())
			return
		}
		_ = p.store.AppendAudit(r.Context(), ac.Claims.TID, store.AuditEntry{
			ActorID:    ac.Claims.UID,
			ActorRole:  ac.Claims.Role,
			DeviceID:   ac.Claims.DID,
			AuthFactor: ac.AuthFactor,
			Action:     "kb.doc_upsert",
			TargetKind: "kb_doc",
			TargetID:   saved.ID,
			IPAddr:     clientIPFromRequest(r),
		})
		writeJSON(w, http.StatusCreated, map[string]any{
			"doc":         saved,
			"doc_id":      saved.ID,
			"kb_space_id": spaceID,
			"title":       saved.Title,
			"chunk_cnt":   saved.ChunkCnt,
		})
		return
	}
	if docID == "" {
		var b [6]byte
		_, _ = rand.Read(b[:])
		docID = "kb_" + hex.EncodeToString(b[:])
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"doc_id":      docID,
		"kb_space_id": spaceID,
		"title":       req.Title,
		"chunk_cnt":   len(chunks),
	})
}

func (p *Portal) handleKBHybridSearch(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	var req struct {
		Query            string   `json:"query"`
		TopK             int      `json:"top_k"`
		Limit            int      `json:"limit"`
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
	limit := req.TopK
	if limit <= 0 {
		limit = req.Limit
	}
	if limit <= 0 {
		limit = 6
	}
	if p.store != nil {
		retriever := kb.NewHybridRetriever(p.store, p.kb)
		res, err := retriever.Search(r.Context(), kb.HybridSearchRequest{
			TenantID:         ac.Claims.TID,
			Query:            req.Query,
			Limit:            limit,
			KnowledgeBaseIDs: req.KnowledgeBaseIDs,
			KBSpaceID:        spaceID,
		})
		if err != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, res)
		return
	}
	if p.kb == nil {
		writeJSON(w, http.StatusOK, kb.HybridSearchResult{Hits: []store.KBChunkHit{}, Degraded: true})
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
}
