package api

import (
	"crypto/rand"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"tone/internal/store"
)

type flexTags struct {
	set   bool
	value string
}

func (f *flexTags) UnmarshalJSON(data []byte) error {
	f.set = true
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		f.value = ""
		return nil
	}
	var s string
	if err := json.Unmarshal(data, &s); err == nil {
		f.value = normalizeTagsString(s)
		return nil
	}
	var arr []string
	if err := json.Unmarshal(data, &arr); err == nil {
		f.value = normalizeTagsSlice(arr)
		return nil
	}
	return fmt.Errorf("tags must be string or string array")
}

func normalizeTagsString(raw string) string {
	parts := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == '，'
	})
	return normalizeTagsSlice(parts)
}

func normalizeTagsSlice(items []string) string {
	seen := make(map[string]struct{}, len(items))
	out := make([]string, 0, len(items))
	for _, it := range items {
		for _, sub := range strings.FieldsFunc(it, func(r rune) bool { return r == ',' || r == '，' }) {
			if s := strings.TrimSpace(sub); s != "" {
				if _, dup := seen[s]; !dup {
					seen[s] = struct{}{}
					out = append(out, s)
				}
			}
		}
	}
	return strings.Join(out, ",")
}

func mergeEntryNote(attrs json.RawMessage, note string) json.RawMessage {
	obj := map[string]any{}
	if len(attrs) > 0 && json.Valid(attrs) {
		var parsed map[string]any
		if json.Unmarshal(attrs, &parsed) == nil && parsed != nil {
			obj = parsed
		}
	}
	obj["note"] = strings.TrimSpace(note)
	b, err := json.Marshal(obj)
	if err != nil {
		return attrs
	}
	return json.RawMessage(b)
}

func (p *Portal) handleEntries(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if p.store == nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, "store unavailable")
		return
	}
	switch r.Method {
	case http.MethodGet:
		q := r.URL.Query()
		limit, _ := strconv.Atoi(strings.TrimSpace(q.Get("limit")))
		if limit <= 0 || limit > 500 {
			limit = 100
		}
		excludeOptOut := strings.EqualFold(strings.TrimSpace(q.Get("exclude_opt_out")), "true") ||
			strings.EqualFold(strings.TrimSpace(q.Get("opt_out")), "false")
		includeTags := store.ParseEntryTags(q.Get("include_tags"))
		excludeTags := store.ParseEntryTags(q.Get("exclude_tags"))
		if len(includeTags) > 0 || len(excludeTags) > 0 {
			list, err := p.store.FindEntriesByTags(r.Context(), ac.Claims.TID, includeTags, excludeTags, excludeOptOut, limit)
			if err != nil {
				writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
				return
			}
			if list == nil {
				list = []store.Entry{}
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"items":   list,
				"entries": list,
				"total":   len(list),
			})
			return
		}
		list, err := p.store.FindEntries(r.Context(), ac.Claims.TID, store.EntryQuery{
			Query:         strings.TrimSpace(q.Get("q")),
			Region:        strings.TrimSpace(q.Get("region")),
			ExcludeOptOut: excludeOptOut,
			Limit:         limit,
		})
		if err != nil {
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
			return
		}
		if list == nil {
			list = []store.Entry{}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"entries": list,
			"items":   list,
			"total":   len(list),
		})

	case http.MethodPost:
		if ac.Claims.Role != "org_admin" && ac.Claims.Role != "supervisor" {
			writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "org_admin or supervisor required")
			return
		}
		var req struct {
			ID       string          `json:"id"`
			ExtID    string          `json:"ext_id"`
			Name     string          `json:"name"`
			Phone    string          `json:"phone"`
			Region   string          `json:"region"`
			Tags     flexTags        `json:"tags"`
			Note     *string         `json:"note"`
			Attrs    json.RawMessage `json:"attrs"`
			OptOut   bool            `json:"opt_out"`
			Timezone string          `json:"timezone"`
			GateMode string          `json:"gate_mode"`
			VoiceID  string          `json:"voice_id"`
		}
		if err := json.Unmarshal(ac.RawBody, &req); err != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid entry json")
			return
		}
		in := store.Entry{
			ID:       strings.TrimSpace(req.ID),
			ExtID:    strings.TrimSpace(req.ExtID),
			Name:     strings.TrimSpace(req.Name),
			Phone:    strings.TrimSpace(req.Phone),
			Region:   strings.TrimSpace(req.Region),
			Tags:     req.Tags.value,
			Attrs:    req.Attrs,
			OptOut:   req.OptOut,
			Timezone: strings.TrimSpace(req.Timezone),
			GateMode: strings.TrimSpace(req.GateMode),
			VoiceID:  strings.TrimSpace(req.VoiceID),
		}
		if req.Note != nil {
			in.Attrs = mergeEntryNote(in.Attrs, *req.Note)
		}
		if in.Phone == "" && in.Name == "" {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "phone or name required")
			return
		}
		if in.ID == "" {
			var b [8]byte
			_, _ = rand.Read(b[:])
			in.ID = "ent_" + hex.EncodeToString(b[:])
		}
		saved, err := p.store.UpsertEntry(r.Context(), ac.Claims.TID, in)
		if err != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusCreated, saved)

	default:
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "GET or POST required")
	}
}

func (p *Portal) handleEntriesSubroute(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if p.store == nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, "store unavailable")
		return
	}
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/v1/entries/"), "/")
	if rest == "import" && r.Method == http.MethodPost {
		p.handleEntriesImport(w, r, ac)
		return
	}
	if strings.HasSuffix(rest, "/tags") {
		entryID := strings.TrimSuffix(rest, "/tags")
		if entryID != "" && !strings.Contains(entryID, "/") {
			p.handleEntryTags(w, r, ac, entryID)
			return
		}
	}
	if rest == "" || strings.Contains(rest, "/") {
		writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "unknown entry route")
		return
	}
	if ac.Claims.Role != "org_admin" && ac.Claims.Role != "supervisor" {
		writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "org_admin or supervisor required")
		return
	}
	entryID := rest
	existingList, err := p.store.FindEntries(r.Context(), ac.Claims.TID, store.EntryQuery{Limit: 500})
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
		return
	}
	var target *store.Entry
	for i := range existingList {
		if existingList[i].ID == entryID {
			target = &existingList[i]
			break
		}
	}
	if target == nil {
		writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "entry not found")
		return
	}

	switch r.Method {
	case http.MethodPatch, http.MethodPut:
		var patch struct {
			ExtID    *string         `json:"ext_id"`
			Name     *string         `json:"name"`
			Phone    *string         `json:"phone"`
			Region   *string         `json:"region"`
			Tags     flexTags        `json:"tags"`
			Note     *string         `json:"note"`
			Attrs    json.RawMessage `json:"attrs"`
			OptOut   *bool           `json:"opt_out"`
			Timezone *string         `json:"timezone"`
		}
		if err := json.Unmarshal(ac.RawBody, &patch); err != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid entry patch json")
			return
		}
		if patch.ExtID != nil {
			target.ExtID = strings.TrimSpace(*patch.ExtID)
		}
		if patch.Name != nil {
			target.Name = strings.TrimSpace(*patch.Name)
		}
		if patch.Phone != nil {
			target.Phone = strings.TrimSpace(*patch.Phone)
		}
		if patch.Region != nil {
			target.Region = strings.TrimSpace(*patch.Region)
		}
		if patch.Tags.set {
			target.Tags = patch.Tags.value
		}
		if len(patch.Attrs) > 0 && json.Valid(patch.Attrs) {
			target.Attrs = patch.Attrs
		}
		if patch.Note != nil {
			target.Attrs = mergeEntryNote(target.Attrs, *patch.Note)
		}
		if patch.OptOut != nil {
			target.OptOut = *patch.OptOut
		}
		if patch.Timezone != nil {
			target.Timezone = strings.TrimSpace(*patch.Timezone)
		}
		saved, uErr := p.store.UpsertEntry(r.Context(), ac.Claims.TID, *target)
		if uErr != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, uErr.Error())
			return
		}
		writeJSON(w, http.StatusOK, saved)

	case http.MethodDelete:
		target.OptOut = true
		if !strings.Contains(target.Tags, "archived") {
			if target.Tags == "" {
				target.Tags = "archived"
			} else {
				target.Tags = target.Tags + ",archived"
			}
		}
		saved, uErr := p.store.UpsertEntry(r.Context(), ac.Claims.TID, *target)
		if uErr != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, uErr.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "entry": saved})

	default:
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "PATCH or DELETE required")
	}
}

func (p *Portal) handleEntriesImport(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if ac.Claims.Role != "org_admin" && ac.Claims.Role != "supervisor" {
		writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "org_admin or supervisor required")
		return
	}
	csvText := strings.TrimPrefix(string(ac.RawBody), "\xef\xbb\xbf")
	if strings.HasPrefix(strings.TrimSpace(csvText), "{") {
		var payload struct {
			CSV     string `json:"csv"`
			CSVText string `json:"csv_text"`
		}
		if err := json.Unmarshal(ac.RawBody, &payload); err != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid csv import json")
			return
		}
		csvText = strings.TrimPrefix(nonEmptyOr(payload.CSV, payload.CSVText), "\xef\xbb\xbf")
	}
	if strings.TrimSpace(csvText) == "" {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "empty csv payload")
		return
	}

	cr := csv.NewReader(strings.NewReader(csvText))
	cr.FieldsPerRecord = -1
	header, err := cr.Read()
	if err != nil {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid csv header")
		return
	}
	colIdx := map[string]int{"phone": -1, "name": -1, "region": -1, "tags": -1, "ext_id": -1, "note": -1}
	hasHeader := false
	for i, rawCol := range header {
		col := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(rawCol, "\xef\xbb\xbf")))
		switch col {
		case "phone", "mobile", "tel", "手机号", "电话", "联系电话":
			colIdx["phone"] = i
			hasHeader = true
		case "name", "客户姓名", "姓名", "联系人":
			colIdx["name"] = i
			hasHeader = true
		case "region", "地区", "区域", "城市":
			colIdx["region"] = i
			hasHeader = true
		case "tags", "tag", "标签":
			colIdx["tags"] = i
			hasHeader = true
		case "ext_id", "外部编号", "编号":
			colIdx["ext_id"] = i
			hasHeader = true
		case "note", "notes", "remark", "备注":
			colIdx["note"] = i
			hasHeader = true
		}
	}
	var rows [][]string
	if !hasHeader {
		colIdx["name"] = 0
		colIdx["phone"] = 1
		colIdx["tags"] = 2
		colIdx["note"] = 3
		rows = append(rows, header)
	}
	for {
		rec, rErr := cr.Read()
		if rErr == io.EOF {
			break
		}
		if rErr != nil {
			continue
		}
		rows = append(rows, rec)
		if len(rows) >= 2000 {
			break
		}
	}

	fieldVal := func(row []string, key string) string {
		idx := colIdx[key]
		if idx < 0 || idx >= len(row) {
			return ""
		}
		return strings.TrimSpace(row[idx])
	}

	imported := 0
	skipped := 0
	var errs []string
	for idx, row := range rows {
		phone := fieldVal(row, "phone")
		name := fieldVal(row, "name")
		if phone == "" {
			skipped++
			continue
		}
		var b [8]byte
		_, _ = rand.Read(b[:])
		var attrs json.RawMessage
		if note := fieldVal(row, "note"); note != "" {
			attrs = mergeEntryNote(nil, note)
		}
		_, uErr := p.store.UpsertEntry(r.Context(), ac.Claims.TID, store.Entry{
			ID:     "ent_" + hex.EncodeToString(b[:]),
			ExtID:  fieldVal(row, "ext_id"),
			Name:   nonEmptyOr(name, phone),
			Phone:  phone,
			Region: fieldVal(row, "region"),
			Tags:   normalizeTagsString(fieldVal(row, "tags")),
			Attrs:  attrs,
		})
		if uErr != nil {
			skipped++
			if len(errs) < 20 {
				errs = append(errs, fmt.Sprintf("第 %d 行导入失败", idx+2))
			}
			continue
		}
		imported++
	}
	if errs == nil {
		errs = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"imported": imported,
		"skipped":  skipped,
		"errors":   errs,
	})
}
