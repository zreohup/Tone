package api

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"tone/internal/store"
)

type botWireReq struct {
	Endpoint string         `json:"endpoint"`
	Payload  map[string]any `json:"payload"`
}

var (
	botAuditorAllow = map[string]bool{
		"state":        true,
		"hello":        true,
		"earlier":      true,
		"room-chat":    true,
		"group-rows":   true,
		"group-search": true,
	}

	botAgentExtra = map[string]bool{
		"notices":             true,
		"chat":                true,
		"room-progress":       true,
		"send":                true,
		"stop-chat":           true,
		"file-download":       true,
		"image":               true,
		"markdown-image":      true,
		"stage-image":         true,
		"stage-file":          true,
		"file-text":           true,
		"exchange":            true,
		"exchange-text":       true,
		"session-mentions":    true,
		"room-" + "to" + "do": true,
		"answer-question":     true,
		"view-reply":          true,
		"dismiss-question":    true,
		"dismiss-view":        true,
		"btw-delete":          true,
		"side-new":            true,
		"side-ask":            true,
		"side-cancel":         true,
		"side-close":          true,
		"avatar":              true,
		"background-picture":  true,
		"presets":             true,
		"efforts":             true,
		"thinking":            true,
		"run-stats":           true,
		"group-relay-replies": true,
		"changes-check":       true,
	}

	botSupervisorExtra = map[string]bool{
		"create-room":       true,
		"update-room":       true,
		"delete-room":       true,
		"goal-draft":        true,
		"goal-control":      true,
		"approval-answer":   true,
		"stop-room-work":    true,
		"stop-member-work":  true,
		"abandon-work":      true,
		"resume-work":       true,
		"cancel-work":       true,
		"resume-room-pause": true,
		"resume":            true,
		"new-part":          true,
		"recover-session":   true,
		"task-note":         true,
		"task-cancel":       true,
		"section-save":      true,
		"section-order":     true,
		"section-delete":    true,
	}

	botOrgAdminExtra = map[string]bool{
		"create-bot":          true,
		"update-bot":          true,
		"delete-bot":          true,
		"duplicate-bot":       true,
		"private-release":     true,
		"set-main":            true,
		"set-prefs":           true,
		"set-flags":           true,
		"add-agent":           true,
		"agent-chat":          true,
		"agent-session":       true,
		"agent-adopt":         true,
		"agent-archive":       true,
		"agent-rename":        true,
		"session-fork":        true,
		"remove-agent":        true,
		"stop-agent":          true,
		"stop-subagent":       true,
		"avatar-library":      true,
		"avatar-import":       true,
		"avatar-delete":       true,
		"background-add":      true,
		"set-chat-background": true,
		"usage":               true,
		"usage-summary":       true,
		"schedules":           true,
		"schedule-enable":     true,
		"schedule-create":     true,
		"schedule-delete":     true,
		"schedule-pause":      true,
		"memory-view":         true,
		"memory-ask":          true,
		"memory-pin":          true,
		"memory-tidy-undo":    true,
		"memory-layer":        true,
		"memory-move":         true,
		"memory-forget":       true,
		"memory-history":      true,
		"memory-restore":      true,
		"memory-edit":         true,
		"memory-add":          true,
		"learning-answer":     true,
		"speech-catalog":      true,
		"speech-configure":    true,
		"speech-prepare":      true,
		"speech-cancel":       true,
		"speech-transcribe":   true,
	}

	botModelEndpoints = map[string]bool{
		"models":          true,
		"providers":       true,
		"provider-key":    true,
		"provider-add":    true,
		"provider-models": true,
		"provider-detail": true,
		"provider-save":   true,
		"provider-remove": true,
	}

	botModelSecretEndpoints = map[string]bool{
		"secret-set":    true,
		"secret-update": true,
		"secret-delete": true,
	}

	botExactBlacklist = map[string]bool{
		"api-set":             true,
		"api-audit":           true,
		"api-audit-clear":     true,
		"folders":             true,
		"team-workspace":      true,
		"chatgpt":             true,
		"chatgpt-sign-in":     true,
		"chatgpt-cancel":      true,
		"chatgpt-sign-out":    true,
		"chatgpt-models":      true,
		"capability-save":     true,
		"capability-delete":   true,
		"capability-approve":  true,
		"bot-capability":      true,
		"release-notes-claim": true,
		"repo-stars":          true,
		"dsh-update-install":  true,
		"local-agents":        true,
	}

	botBlacklistPrefixes = []string{
		"api-token-",
		"folder-",
		"secret-",
		"local-agent-",
		"connector-",
		"mail-",
		"im-",
		"cloud-auth-",
		"phone-",
		"update-",
		"dsh-update-",
		"computer-",
		"workspace-",
		"terminal-",
		"engine-",
		"browser-",
		"deepseek-",
	}

	botRoomScopedEndpoints = map[string]bool{
		"send":              true,
		"room-progress":     true,
		"room-chat":         true,
		"group-rows":        true,
		"group-search":        true,
		"room-" + "to" + "do": true,
		"update-room":         true,
		"delete-room":       true,
		"goal-draft":        true,
		"goal-control":      true,
		"stop-room-work":    true,
		"stop-member-work":  true,
		"resume-room-pause": true,
	}
)

func isPermanentBotBlacklist(ep, role, edition string) bool {
	if botExactBlacklist[ep] {
		return true
	}
	if edition == EditionOnPrem && role == "org_admin" && botModelSecretEndpoints[ep] {
		return false
	}
	for _, pfx := range botBlacklistPrefixes {
		if strings.HasPrefix(ep, pfx) {
			return true
		}
	}
	return false
}

func checkNoDuplicateEndpointKey(raw []byte) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return errors.New("expected top-level json object")
	}
	endpointCount := 0
	for dec.More() {
		ktok, kErr := dec.Token()
		if kErr != nil {
			return kErr
		}
		key, isStr := ktok.(string)
		if !isStr {
			return errors.New("expected string key")
		}
		if key == "endpoint" {
			endpointCount++
			if endpointCount > 1 {
				return errors.New("duplicate top-level endpoint key detected")
			}
		}
		var discard json.RawMessage
		if vErr := dec.Decode(&discard); vErr != nil {
			return vErr
		}
	}
	endTok, err := dec.Token()
	if err != nil {
		return err
	}
	if endDelim, ok := endTok.(json.Delim); !ok || endDelim != '}' {
		return errors.New("malformed json object closing")
	}
	return nil
}

func checkBotEndpointPolicy(ep, role, edition string) (int, string, bool) {
	if isPermanentBotBlacklist(ep, role, edition) {
		return http.StatusForbidden, ErrCodeForbidden, false
	}
	if botModelEndpoints[ep] || botModelSecretEndpoints[ep] {
		if role != "org_admin" {
			return http.StatusForbidden, ErrCodeForbidden, false
		}
		if edition == EditionCloud {
			return http.StatusForbidden, ErrCodeManagedByCloudGateway, false
		}
		return 0, "", true
	}

	switch role {
	case "auditor":
		if botAuditorAllow[ep] {
			return 0, "", true
		}
	case "agent":
		if botAuditorAllow[ep] || botAgentExtra[ep] {
			return 0, "", true
		}
	case "supervisor":
		if botAuditorAllow[ep] || botAgentExtra[ep] || botSupervisorExtra[ep] {
			return 0, "", true
		}
	case "org_admin":
		if botAuditorAllow[ep] || botAgentExtra[ep] || botSupervisorExtra[ep] || botOrgAdminExtra[ep] {
			return 0, "", true
		}
	}
	return http.StatusForbidden, ErrCodeForbidden, false
}

func (p *Portal) handleBotProxy(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if r.Method != http.MethodPost {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "POST required")
		return
	}
	if err := checkNoDuplicateEndpointKey(ac.RawBody); err != nil {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, err.Error())
		return
	}

	var req botWireReq
	if err := json.Unmarshal(ac.RawBody, &req); err != nil {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid bot request json")
		return
	}
	req.Endpoint = strings.TrimSpace(req.Endpoint)
	if req.Endpoint == "" {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "endpoint is required")
		return
	}
	if req.Payload == nil {
		req.Payload = make(map[string]any)
	}

	status, code, ok := checkBotEndpointPolicy(req.Endpoint, ac.Claims.Role, p.edition)
	if !ok {
		writeError(w, r, status, code, fmt.Sprintf("endpoint %q denied for role %s", req.Endpoint, ac.Claims.Role))
		return
	}

	_ = p.resolveDiagGroupID(r.Context(), ac.Claims.TID)
	roomSet := makeRoomSet(ac.AllowedRooms)
	if botRoomScopedEndpoints[req.Endpoint] {
		rid := extractRoomIDFromPayload(req.Payload)
		if rid == "" && req.Endpoint == "send" {
			writeError(w, r, http.StatusForbidden, ErrCodeRoomAccessDenied, "roomId or sessionId required")
			return
		}
		if rid != "" && !p.isBotRoomAuthorized(ac.Claims.TID, rid, ac.Claims.Role, roomSet, false) {
			writeError(w, r, http.StatusForbidden, ErrCodeRoomAccessDenied, "access denied to target room")
			return
		}
	}

	if req.Endpoint == "file-download" || req.Endpoint == "image" || req.Endpoint == "markdown-image" {
		if rid := extractRoomID(req.Payload, false); rid != "" && !p.isBotRoomAuthorized(ac.Claims.TID, rid, ac.Claims.Role, roomSet, false) {
			writeError(w, r, http.StatusForbidden, ErrCodeRoomAccessDenied, "access denied to attachment room")
			return
		}
		sig, _ := req.Payload["sig"].(string)
		attID, _ := req.Payload["attachmentId"].(string)
		rid := extractRoomID(req.Payload, false)
		expStr := fmt.Sprint(req.Payload["exp"])
		if strings.TrimSpace(sig) == "" || !p.verifyAttachmentSig(attID, rid, expStr, sig) {
			writeError(w, r, http.StatusForbidden, ErrCodeRoomAccessDenied, "invalid or missing attachment signature")
			return
		}
	}

	// Real-name stamp injection on send.
	if req.Endpoint == "send" {
		if rawText, hasText := req.Payload["text"].(string); hasText && strings.TrimSpace(rawText) != "" {
			stamp := fmt.Sprintf("[%s (%s) · %s] ", ac.UserName, ac.UserLogin, roleDisplayName(ac.Claims.Role))
			req.Payload["text"] = stamp + rawText
		}
	}

	if req.Endpoint == "delete-room" && p.store != nil {
		rid := extractRoomIDFromPayload(req.Payload)
		_ = p.store.AppendAudit(r.Context(), ac.Claims.TID, store.AuditEntry{
			ActorID:    ac.Claims.UID,
			ActorRole:  ac.Claims.Role,
			DeviceID:   ac.Claims.DID,
			AuthFactor: ac.AuthFactor,
			Action:     "bot.delete_room",
			TargetKind: "room",
			TargetID:   rid,
			IPAddr:     clientIPFromRequest(r),
		})
	}

	upstreamURL := strings.TrimRight(p.cfg.DSBotWebBaseURL, "/") + "/api/bot"
	if p.edition == EditionCloud && p.runner != nil {
		sb, wErr := p.runner.Wake(r.Context(), ac.Claims.TID)
		if wErr != nil {
			writeError(w, r, http.StatusBadGateway, ErrCodeInternalError, "sandbox wake failed")
			return
		}
		if sb.IP != "" {
			port := sb.Port
			if port <= 0 {
				port = 3080
			}
			upstreamURL = fmt.Sprintf("http://%s:%d/api/bot", sb.IP, port)
		}
		if p.cachedDiagGroupID(ac.Claims.TID) == "" {
			tid := ac.Claims.TID
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				if _, gErr := p.EnsureSysDiagGroup(ctx, tid); gErr != nil {
					return
				}
			}()
		}
	}

	cleanWire, err := json.Marshal(req)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, "marshal clean bot request")
		return
	}

	upReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost, upstreamURL, bytes.NewReader(cleanWire))
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, "build upstream bot request")
		return
	}
	upReq.Header.Set("Content-Type", "application/json")
	upReq.Header.Set("Accept", "application/json")

	resp, err := p.httpClient.Do(upReq)
	if err != nil {
		writeError(w, r, http.StatusBadGateway, ErrCodeInternalError, "upstream bot gateway unreachable")
		return
	}
	rawResp, readErr := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	_ = resp.Body.Close()
	if readErr != nil {
		writeError(w, r, http.StatusBadGateway, ErrCodeInternalError, "read upstream bot response")
		return
	}

	var parsedResp map[string]any
	if len(bytes.TrimSpace(rawResp)) > 0 && json.Unmarshal(rawResp, &parsedResp) == nil {
		p.pruneBotOutbound(parsedResp, req.Endpoint, ac.Claims.TID, ac.Claims.Role, ac.Claims.UID, roomSet)
		p.rewriteAttachmentURLs(parsedResp, "")
		outBytes, mErr := json.Marshal(parsedResp)
		if mErr == nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(resp.StatusCode)
			_, _ = w.Write(outBytes)
			return
		}
	}

	w.Header().Set("Content-Type", nonEmptyOr(resp.Header.Get("Content-Type"), "application/json"))
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(rawResp)
}

func (p *Portal) handleBotFile(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if r.Method != http.MethodGet {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "GET required")
		return
	}
	attID := strings.TrimPrefix(r.URL.Path, "/api/bot/file/")
	attID = strings.TrimSpace(attID)
	if attID == "" {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "attachment id required")
		return
	}
	q := r.URL.Query()
	rid := strings.TrimSpace(q.Get("rid"))
	expStr := strings.TrimSpace(q.Get("exp"))
	sig := strings.TrimSpace(q.Get("sig"))
	if !p.verifyAttachmentSig(attID, rid, expStr, sig) {
		writeError(w, r, http.StatusForbidden, ErrCodeRoomAccessDenied, "invalid or expired attachment signature")
		return
	}
	_ = p.resolveDiagGroupID(r.Context(), ac.Claims.TID)
	roomSet := makeRoomSet(ac.AllowedRooms)
	if rid != "" && !p.isBotRoomAuthorized(ac.Claims.TID, rid, ac.Claims.Role, roomSet, false) {
		writeError(w, r, http.StatusForbidden, ErrCodeRoomAccessDenied, "room attachment access denied")
		return
	}

	upstreamURL := strings.TrimRight(p.cfg.DSBotWebBaseURL, "/") + "/api/bot"
	if p.edition == EditionCloud && p.runner != nil {
		sb, wErr := p.runner.Wake(r.Context(), ac.Claims.TID)
		if wErr != nil {
			writeError(w, r, http.StatusBadGateway, ErrCodeInternalError, "sandbox wake failed")
			return
		}
		if sb.IP != "" {
			port := sb.Port
			if port <= 0 {
				port = 3080
			}
			upstreamURL = fmt.Sprintf("http://%s:%d/api/bot", sb.IP, port)
		}
		if p.cachedDiagGroupID(ac.Claims.TID) == "" {
			tid := ac.Claims.TID
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				if _, gErr := p.EnsureSysDiagGroup(ctx, tid); gErr != nil {
					return
				}
			}()
		}
	}
	payload, _ := json.Marshal(botWireReq{
		Endpoint: "file-download",
		Payload: map[string]any{
			"attachmentId": attID,
			"roomId":       rid,
		},
	})
	upReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost, upstreamURL, bytes.NewReader(payload))
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, "build file request")
		return
	}
	upReq.Header.Set("Content-Type", "application/json")
	resp, err := p.httpClient.Do(upReq)
	if err != nil {
		writeError(w, r, http.StatusBadGateway, ErrCodeInternalError, "upstream file fetch failed")
		return
	}
	defer func() { _ = resp.Body.Close() }()
	for k, vals := range resp.Header {
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, io.LimitReader(resp.Body, 16<<20))
}

func makeRoomSet(rooms []string) map[string]bool {
	set := make(map[string]bool, len(rooms))
	for _, r := range rooms {
		trimmed := strings.TrimSpace(r)
		if trimmed != "" {
			set[trimmed] = true
		}
	}
	return set
}

func extractRoomIDFromPayload(payload map[string]any) string {
	return extractRoomID(payload, true)
}

func extractRoomID(payload map[string]any, allowIDFallback bool) string {
	keys := []string{"roomId", "room_id", "groupId", "group_id", "sessionId", "session_id"}
	if allowIDFallback {
		keys = append(keys, "id")
	}
	for _, k := range keys {
		if v, ok := payload[k].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func roomAuthorized(roomID, role string, roomSet map[string]bool, isPrivate bool) bool {
	if role == "org_admin" && !isPrivate {
		return true
	}
	return roomSet[roomID]
}

func (p *Portal) isBotRoomAuthorized(tenantID, roomID, role string, roomSet map[string]bool, isPrivate bool) bool {
	if role == "org_admin" && !isPrivate {
		return true
	}
	if roomID == "grp_sys_diag" {
		return false
	}
	if diagGID := p.cachedDiagGroupID(tenantID); diagGID != "" && roomID == diagGID {
		return false
	}
	return roomAuthorized(roomID, role, roomSet, isPrivate)
}

func roleDisplayName(role string) string {
	switch role {
	case "agent":
		return "一线专席"
	case "supervisor":
		return "业务主管"
	case "org_admin":
		return "机构管理员"
	case "auditor":
		return "合规审计员"
	default:
		return role
	}
}

func (p *Portal) pruneBotOutbound(obj map[string]any, endpoint, tenantID, role, uid string, roomSet map[string]bool) {
	if obj == nil {
		return
	}
	// Check ds-bot envelope {"ok":true,"value":{...}} or {"ok":true,"data":{...}} vs flat state object.
	target := obj
	if valueMap, ok := obj["value"].(map[string]any); ok {
		target = valueMap
	} else if dataMap, ok := obj["data"].(map[string]any); ok {
		target = dataMap
	}

	if endpoint == "state" || target["rooms"] != nil {
		if roomsRaw, ok := target["rooms"].([]any); ok {
			keptRooms := make([]any, 0, len(roomsRaw))
			for _, item := range roomsRaw {
				rm, ok := item.(map[string]any)
				if !ok {
					continue
				}
				rid, _ := rm["id"].(string)
				priv, _ := rm["private"].(bool)
				ownerID, _ := rm["ownerId"].(string)
				if priv && ownerID != "" && ownerID != uid {
					continue
				}
				if p.isBotRoomAuthorized(tenantID, rid, role, roomSet, priv) {
					keptRooms = append(keptRooms, rm)
				}
			}
			target["rooms"] = keptRooms
		}
		for _, sliceKey := range []string{"inbox", "notices", "exchanges"} {
			if arr, ok := target[sliceKey].([]any); ok {
				kept := make([]any, 0, len(arr))
				for _, item := range arr {
					m, ok := item.(map[string]any)
					if !ok {
						continue
					}
					rid := extractRoomID(m, false)
					if rid != "" && p.isBotRoomAuthorized(tenantID, rid, role, roomSet, false) {
						kept = append(kept, m)
					}
				}
				target[sliceKey] = kept
			}
		}
		for _, mapKey := range []string{"roomProgress", "questions", "views", "chats"} {
			if mp, ok := target[mapKey].(map[string]any); ok {
				for k, v := range mp {
					rid := k
					if sub, isMap := v.(map[string]any); isMap {
						if r2 := extractRoomID(sub, false); r2 != "" {
							rid = r2
						}
					}
					if !p.isBotRoomAuthorized(tenantID, rid, role, roomSet, mapKey == "chats") {
						delete(mp, k)
					}
				}
			}
		}
		if work, ok := target["work"].(map[string]any); ok {
			if aprs, ok := work["approvals"].([]any); ok {
				kept := make([]any, 0, len(aprs))
				for _, item := range aprs {
					m, ok := item.(map[string]any)
					if !ok {
						continue
					}
					rid := extractRoomID(m, false)
					if rid != "" && p.isBotRoomAuthorized(tenantID, rid, role, roomSet, false) {
						kept = append(kept, m)
					}
				}
				work["approvals"] = kept
			}
		}
	}
}

func (p *Portal) signAttachmentURL(attID, roomID string) string {
	exp := strconv.FormatInt(p.nowFn().UTC().Add(15*time.Minute).Unix(), 10)
	sig := p.computeAttachmentSig(attID, roomID, exp)
	return fmt.Sprintf("/api/bot/file/%s?rid=%s&exp=%s&sig=%s",
		url.PathEscape(attID), url.QueryEscape(roomID), exp, sig)
}

func (p *Portal) computeAttachmentSig(attID, roomID, exp string) string {
	mac := hmac.New(sha256.New, p.botAttachSecret)
	mac.Write([]byte(attID + "|" + roomID + "|" + exp))
	return hex.EncodeToString(mac.Sum(nil))
}

func (p *Portal) verifyAttachmentSig(attID, roomID, expStr, sig string) bool {
	expUnix, err := strconv.ParseInt(expStr, 10, 64)
	if err != nil || p.nowFn().UTC().Unix() > expUnix {
		return false
	}
	want := p.computeAttachmentSig(attID, roomID, expStr)
	return hmac.Equal([]byte(strings.ToLower(sig)), []byte(strings.ToLower(want)))
}

func (p *Portal) rewriteAttachmentURLs(v any, curRoomID string) {
	switch tv := v.(type) {
	case map[string]any:
		if r := extractRoomIDFromPayload(tv); r != "" {
			curRoomID = r
		}
		if attID, ok := tv["attachmentId"].(string); ok && strings.TrimSpace(attID) != "" {
			tv["url"] = p.signAttachmentURL(attID, curRoomID)
		}
		for _, sub := range tv {
			p.rewriteAttachmentURLs(sub, curRoomID)
		}
	case []any:
		for _, item := range tv {
			p.rewriteAttachmentURLs(item, curRoomID)
		}
	}
}
