package api

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"

	"vox/internal/kb"
)

func (p *Portal) buildProxyHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/chat/completions", p.requireSandboxAuth(p.handleProxyChatCompletions))
	mux.HandleFunc("/weknora/", p.requireSandboxAuth(p.handleProxyWeKnora))
	return p.requestIDMiddleware(mux)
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
