package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"vox/internal/outbox"
	"vox/internal/store"
)

const defaultDiagBotInstructions = `你是 Vox 系统的只读故障运维专员，负责分析 vox.diag 自动上报的组件自检异常与客户端运行故障事件。
请结合 UTC 时间、客户端源 IP、节点主机名、设备码（device_id 与硬件指纹前缀）、组件名、错误码、累计次数（occurrences）与脱敏日志快照定位根因，输出分步只读核查建议与最小化配置修复方案。严禁执行任何未授权写操作或输出明文凭据。`

// DiagProbe represents a single runtime diagnostic probe outcome.
type DiagProbe struct {
	Name      string `json:"name"`
	Status    string `json:"status"` // "ok" | "warn" | "critical"
	LatencyMS int64  `json:"latency_ms"`
	ErrorCode string `json:"error_code,omitempty"`
	Detail    string `json:"detail"`
}

// DiagRunResult captures a full diagnostic execution snapshot.
type DiagRunResult struct {
	CheckedAt   time.Time            `json:"checked_at"`
	Probes      []DiagProbe          `json:"probes"`
	Logs        []store.DiagLogEntry `json:"logs,omitempty"`
	DiagGroupID string               `json:"diag_group_id,omitempty"`
}

func defaultDiagHostname() string {
	if node := strings.TrimSpace(os.Getenv("VOX_NODE_ID")); node != "" {
		return node
	}
	if h, err := os.Hostname(); err == nil && strings.TrimSpace(h) != "" {
		return strings.TrimSpace(h)
	}
	return "vox-node"
}

func (p *Portal) opsTenantID() string {
	if p == nil {
		return "ops"
	}
	if p.edition == EditionOnPrem {
		return "local"
	}
	if strings.TrimSpace(p.opsTID) != "" {
		return strings.TrimSpace(p.opsTID)
	}
	return "ops"
}

// OpsTenantID returns the authoritative tenant scope for host-level diagnostics.
func (p *Portal) OpsTenantID() string {
	return p.opsTenantID()
}

func (p *Portal) diagBotSpec() outbox.EnsureGroupSpec {
	spec := p.cfg.DiagBotSpec
	if strings.TrimSpace(spec.LogicalID) == "" {
		spec.LogicalID = "grp_sys_diag"
	}
	if strings.TrimSpace(spec.Role) == "" {
		spec.Role = "sys_diag"
	}
	if strings.TrimSpace(spec.GroupName) == "" {
		spec.GroupName = "系统自检与故障运维群"
	}
	if strings.TrimSpace(spec.BotName) == "" {
		spec.BotName = "系统运维专员"
	}
	if strings.TrimSpace(spec.CompanionBotName) == "" {
		spec.CompanionBotName = "系统巡检协同助手"
	}
	if strings.TrimSpace(spec.Instructions) == "" {
		spec.Instructions = defaultDiagBotInstructions
	}
	return spec
}

func (p *Portal) cachedDiagGroupID(tenantID string) string {
	tid := strings.TrimSpace(tenantID)
	if p == nil || tid == "" {
		return ""
	}
	p.diagCacheMu.RLock()
	gid := p.diagGroupCache[tid]
	p.diagCacheMu.RUnlock()
	return gid
}

func (p *Portal) setCachedDiagGroupID(tenantID, groupID string) {
	tid := strings.TrimSpace(tenantID)
	gid := strings.TrimSpace(groupID)
	if p == nil || tid == "" || gid == "" {
		return
	}
	p.diagCacheMu.Lock()
	p.diagGroupCache[tid] = gid
	p.diagCacheMu.Unlock()
}

func (p *Portal) resolveDiagGroupID(ctx context.Context, tenantID string) string {
	tid := strings.TrimSpace(tenantID)
	if tid == "" {
		return ""
	}
	if gid := p.cachedDiagGroupID(tid); gid != "" {
		return gid
	}
	if p.store != nil {
		if t, err := p.store.GetTenant(ctx, tid); err == nil && len(t.Meta) > 0 {
			var meta map[string]any
			if jErr := json.Unmarshal(t.Meta, &meta); jErr == nil {
				if gid, ok := meta["diag_group_id"].(string); ok && strings.TrimSpace(gid) != "" {
					p.setCachedDiagGroupID(tid, gid)
					return strings.TrimSpace(gid)
				}
			}
		}
	} else if p.diagMem != nil {
		if gid := p.diagMem.getDiagGroupID(tid); gid != "" {
			p.setCachedDiagGroupID(tid, gid)
			return gid
		}
	}
	return ""
}

func (p *Portal) mergeTenantMeta(ctx context.Context, tenantID string, patch map[string]any, setGroupID string) error {
	tid := strings.TrimSpace(tenantID)
	if tid == "" {
		return store.ErrEmptyTenant
	}
	if p.store != nil {
		return p.store.MergeTenantMeta(ctx, tid, p.edition, patch, setGroupID)
	}
	if p.diagMem != nil {
		p.diagMem.mergeTenantMeta(tid, patch)
	}
	return nil
}

func (p *Portal) triggerEnsureSysDiagGroupAsync(tenantID string) {
	tid := strings.TrimSpace(tenantID)
	if p == nil || tid == "" {
		return
	}
	if p.cfg.DiagGroupProvider == nil && p.runner == nil && p.botClient == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
		defer cancel()
		if _, err := p.EnsureSysDiagGroup(ctx, tid); err != nil {
			return
		}
	}()
}

// EnsureSysDiagGroup idempotently resolves or provisions grp_sys_diag and persists diag_group_id.
func (p *Portal) EnsureSysDiagGroup(ctx context.Context, tenantID string) (string, error) {
	tid := strings.TrimSpace(tenantID)
	if tid == "" {
		return "", store.ErrEmptyTenant
	}
	if gid := p.resolveDiagGroupID(ctx, tid); gid != "" {
		return gid, nil
	}
	val, err, _ := p.diagSF.Do("ensure:"+tid, func() (any, error) {
		if gid := p.resolveDiagGroupID(ctx, tid); gid != "" {
			return gid, nil
		}
		spec := p.diagBotSpec()
		if p.cfg.DiagGroupProvider != nil {
			gid, gErr := p.cfg.DiagGroupProvider(ctx, tid)
			if gErr != nil {
				return "", gErr
			}
			gid = strings.TrimSpace(gid)
			if gid == "" {
				return "", errors.New("api: diag group provider returned empty id")
			}
			p.setCachedDiagGroupID(tid, gid)
			if mErr := p.mergeTenantMeta(ctx, tid, map[string]any{
				"diag_group_id":      gid,
				"diag_seed_group_id": spec.LogicalID,
				"diag_group_name":    spec.GroupName,
				"diag_bot_name":      spec.BotName,
			}, ""); mErr != nil {
				return "", mErr
			}
			return gid, nil
		}
		if p.edition == EditionCloud {
			return p.ensureCloudSysDiagGroupLocked(ctx, tid, spec)
		}
		if p.botClient == nil {
			return "", errors.New("api: ds-bot client not configured")
		}
		res, eErr := p.botClient.EnsureGroup(ctx, spec)
		if eErr != nil {
			return "", eErr
		}
		gid := strings.TrimSpace(res.Group.ID)
		if gid == "" {
			return "", errors.New("api: ds-bot returned empty diag group id")
		}
		p.setCachedDiagGroupID(tid, gid)
		if mErr := p.mergeTenantMeta(ctx, tid, map[string]any{
			"diag_group_id":      gid,
			"diag_bot_id":        res.Bot.ID,
			"diag_seed_group_id": spec.LogicalID,
			"diag_group_name":    spec.GroupName,
			"diag_bot_name":      spec.BotName,
		}, ""); mErr != nil {
			return "", mErr
		}
		return gid, nil
	})
	if err != nil {
		return "", err
	}
	gid, _ := val.(string)
	return gid, nil
}

// EnsureCloudSysDiagGroup wakes the tenant sandbox and idempotently provisions grp_sys_diag over /api/bot.
func (p *Portal) EnsureCloudSysDiagGroup(ctx context.Context, tenantID string) (string, error) {
	tid := strings.TrimSpace(tenantID)
	if tid == "" {
		return "", store.ErrEmptyTenant
	}
	if gid := p.resolveDiagGroupID(ctx, tid); gid != "" {
		return gid, nil
	}
	val, err, _ := p.diagSF.Do("ensure:"+tid, func() (any, error) {
		if gid := p.resolveDiagGroupID(ctx, tid); gid != "" {
			return gid, nil
		}
		return p.ensureCloudSysDiagGroupLocked(ctx, tid, p.diagBotSpec())
	})
	if err != nil {
		return "", err
	}
	gid, _ := val.(string)
	return gid, nil
}

func (p *Portal) resolveCloudBotURL(ctx context.Context, tenantID string) (string, error) {
	if p.runner != nil {
		sb, err := p.runner.Wake(ctx, tenantID)
		if err != nil {
			return "", fmt.Errorf("api: wake sandbox for %s: %w", tenantID, err)
		}
		if strings.TrimSpace(sb.IP) != "" {
			port := sb.Port
			if port <= 0 {
				port = 3080
			}
			return fmt.Sprintf("http://%s:%d/api/bot", strings.TrimSpace(sb.IP), port), nil
		}
	}
	if base := strings.TrimRight(strings.TrimSpace(p.cfg.DSBotWebBaseURL), "/"); base != "" && p.runner == nil {
		return base + "/api/bot", nil
	}
	return "", errors.New("api: cloud sandbox runner unavailable")
}

func (p *Portal) callSandboxBotRPC(ctx context.Context, upstreamURL, endpoint string, payload map[string]any) (map[string]any, error) {
	if payload == nil {
		payload = map[string]any{}
	}
	bodyBytes, err := json.Marshal(botWireReq{
		Endpoint: endpoint,
		Payload:  payload,
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, upstreamURL, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	hc := p.httpClient
	if hc == nil {
		hc = &http.Client{Timeout: 10 * time.Second}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	closeErr := resp.Body.Close()
	if readErr != nil {
		return nil, readErr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("api: sandbox /api/bot %s http=%d body=%s", endpoint, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var env map[string]any
	if len(bytes.TrimSpace(raw)) == 0 {
		return map[string]any{}, nil
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("api: decode /api/bot %s response: %w", endpoint, err)
	}
	if okVal, hasOK := env["ok"].(bool); hasOK && !okVal {
		errMsg, _ := env["error"].(string)
		if errMsg == "" {
			errMsg = fmt.Sprintf("sandbox /api/bot %s failed", endpoint)
		}
		return nil, errors.New(errMsg)
	}
	if valMap, ok := env["value"].(map[string]any); ok {
		return valMap, nil
	}
	if dataMap, ok := env["data"].(map[string]any); ok {
		return dataMap, nil
	}
	return env, nil
}

func (p *Portal) ensureCloudSysDiagGroupLocked(ctx context.Context, tenantID string, spec outbox.EnsureGroupSpec) (string, error) {
	upstreamURL, err := p.resolveCloudBotURL(ctx, tenantID)
	if err != nil {
		return "", err
	}

	stateMap, err := p.callSandboxBotRPC(ctx, upstreamURL, "state", map[string]any{})
	if err != nil {
		return "", err
	}

	type botEntry struct {
		ID      string
		Name    string
		IsMain  bool
		Private bool
	}
	var bots []botEntry
	if rawBots, ok := stateMap["bots"].([]any); ok {
		for _, item := range rawBots {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			id, _ := m["id"].(string)
			name, _ := m["name"].(string)
			isMain, _ := m["isMain"].(bool)
			priv, _ := m["private"].(bool)
			if !priv {
				priv, _ = m["isPrivate"].(bool)
			}
			if strings.TrimSpace(id) != "" {
				bots = append(bots, botEntry{
					ID:      strings.TrimSpace(id),
					Name:    strings.TrimSpace(name),
					IsMain:  isMain,
					Private: priv,
				})
			}
		}
	}

	var matchedBotID string
	for _, b := range bots {
		if !b.Private && b.Name == strings.TrimSpace(spec.BotName) {
			matchedBotID = b.ID
			break
		}
	}
	if matchedBotID == "" {
		createdBot, cErr := p.callSandboxBotRPC(ctx, upstreamURL, "create-bot", map[string]any{
			"name":         strings.TrimSpace(spec.BotName),
			"role":         strings.TrimSpace(spec.BotRole),
			"instructions": spec.Instructions,
		})
		if cErr != nil {
			return "", cErr
		}
		matchedBotID, _ = createdBot["id"].(string)
		matchedBotID = strings.TrimSpace(matchedBotID)
		if matchedBotID == "" {
			return "", errors.New("api: sandbox create-bot returned empty id")
		}
	}

	if rawRooms, ok := stateMap["rooms"].([]any); ok {
		for _, item := range rawRooms {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			rid, _ := m["id"].(string)
			rname, _ := m["name"].(string)
			if strings.TrimSpace(rname) == strings.TrimSpace(spec.GroupName) && strings.TrimSpace(rid) != "" {
				gid := strings.TrimSpace(rid)
				p.setCachedDiagGroupID(tenantID, gid)
				if mErr := p.mergeTenantMeta(ctx, tenantID, map[string]any{
					"diag_group_id":      gid,
					"diag_bot_id":        matchedBotID,
					"diag_seed_group_id": spec.LogicalID,
					"diag_group_name":    spec.GroupName,
					"diag_bot_name":      spec.BotName,
				}, ""); mErr != nil {
					return "", mErr
				}
				return gid, nil
			}
		}
	}

	companionID := ""
	for _, b := range bots {
		if b.Private || b.ID == matchedBotID {
			continue
		}
		if b.IsMain {
			companionID = b.ID
			break
		}
		if companionID == "" {
			companionID = b.ID
		}
	}
	if companionID == "" {
		compName := strings.TrimSpace(spec.CompanionBotName)
		if compName == "" {
			compName = "系统巡检协同助手"
		}
		compBot, cErr := p.callSandboxBotRPC(ctx, upstreamURL, "create-bot", map[string]any{
			"name": compName,
		})
		if cErr != nil {
			return "", cErr
		}
		companionID, _ = compBot["id"].(string)
		companionID = strings.TrimSpace(companionID)
		if companionID == "" {
			return "", errors.New("api: sandbox create-bot companion returned empty id")
		}
	}

	roomPayload := map[string]any{
		"name":    strings.TrimSpace(spec.GroupName),
		"members": []string{matchedBotID, companionID},
		"admin":   matchedBotID,
	}
	if strings.TrimSpace(spec.Section) != "" {
		roomPayload["section"] = strings.TrimSpace(spec.Section)
	}
	createdRoom, err := p.callSandboxBotRPC(ctx, upstreamURL, "create-room", roomPayload)
	if err != nil {
		return "", err
	}
	gid, _ := createdRoom["id"].(string)
	gid = strings.TrimSpace(gid)
	if gid == "" {
		return "", errors.New("api: sandbox create-room returned empty id")
	}

	p.setCachedDiagGroupID(tenantID, gid)
	if mErr := p.mergeTenantMeta(ctx, tenantID, map[string]any{
		"diag_group_id":      gid,
		"diag_bot_id":        matchedBotID,
		"diag_seed_group_id": spec.LogicalID,
		"diag_group_name":    spec.GroupName,
		"diag_bot_name":      spec.BotName,
	}, ""); mErr != nil {
		return "", mErr
	}
	return gid, nil
}

// SendCloudSysDiagEvent posts a diagnostic message into the tenant sandbox's grp_sys_diag room via /api/bot send.
func (p *Portal) SendCloudSysDiagEvent(ctx context.Context, tenantID, groupID, text, requestID string) error {
	tid := strings.TrimSpace(tenantID)
	gid := strings.TrimSpace(groupID)
	msgText := strings.TrimSpace(text)
	if tid == "" || gid == "" || msgText == "" {
		return errors.New("api: tenant_id, group_id, and text are required")
	}
	upstreamURL, err := p.resolveCloudBotURL(ctx, tid)
	if err != nil {
		return err
	}
	payload := map[string]any{
		"sessionId": gid,
		"text":      msgText,
	}
	if strings.TrimSpace(requestID) != "" {
		payload["requestId"] = strings.TrimSpace(requestID)
	}
	_, callErr := p.callSandboxBotRPC(ctx, upstreamURL, "send", payload)
	return callErr
}

// ReportIncident persists/deduplicates an incident and executes dual-route notification + ds-bot dispatch.
func (p *Portal) ReportIncident(ctx context.Context, tenantID string, in store.DiagIncident) (store.DiagIncidentUpsertResult, error) {
	tid := strings.TrimSpace(tenantID)
	if tid == "" {
		tid = p.opsTenantID()
	}
	if strings.TrimSpace(in.NodeOrHost) == "" {
		in.NodeOrHost = p.hostAnchor
	}
	in = sanitizeIncidentInput(in)

	res, err := p.upsertDiagIncident(ctx, tid, in)
	if err != nil {
		return store.DiagIncidentUpsertResult{}, err
	}

	if res.ShouldDispatch {
		occurredAt := res.Incident.LastSeenAt
		if occurredAt.IsZero() {
			occurredAt = p.nowFn().UTC()
		}
		p.emitIncidentWSAlert(res.Incident, occurredAt)
		if dErr := p.dispatchIncidentToDSBot(ctx, res.Incident, occurredAt); dErr != nil {
			if mErr := p.markDiagDSBotPending(ctx, tid, res.Incident.ID, true); mErr == nil {
				res.Incident.DSBotPending = true
			}
		} else if res.Incident.DSBotPending {
			if mErr := p.markDiagDSBotPending(ctx, tid, res.Incident.ID, false); mErr == nil {
				res.Incident.DSBotPending = false
			}
		}
	}
	return res, nil
}

func (p *Portal) emitIncidentWSAlert(inc store.DiagIncident, occurredAt time.Time) {
	if p.hub == nil {
		return
	}
	payload := map[string]any{
		"incident_id":  inc.ID,
		"tenant_id":    inc.TenantID,
		"fingerprint":  inc.Fingerprint,
		"source":       inc.Source,
		"severity":     inc.Severity,
		"status":       inc.Status,
		"component":    inc.Component,
		"error_code":   inc.ErrorCode,
		"summary":      inc.Summary,
		"client_ip":    inc.ClientIP,
		"node_or_host": inc.NodeOrHost,
		"device_id":    inc.DeviceID,
		"device_kind":  inc.DeviceKind,
		"fp_prefix":    inc.FPPrefix,
		"occurrences":  inc.Occurrences,
		"thread_key":   inc.ThreadKey,
		"occurred_utc": occurredAt.UTC().Format(time.RFC3339),
		"last_seen_at": inc.LastSeenAt.UTC().Format(time.RFC3339),
	}
	if p.edition == EditionCloud && inc.TenantID == p.opsTenantID() {
		p.hub.EmitInfraDiagAlert(payload)
		return
	}
	p.hub.EmitDiagAlert(inc.TenantID, payload)
}

func (p *Portal) emitResolvedWSAlert(inc store.DiagIncident) {
	if p.hub == nil {
		return
	}
	resolvedAt := p.nowFn().UTC()
	if inc.ResolvedAt != nil {
		resolvedAt = inc.ResolvedAt.UTC()
	}
	payload := map[string]any{
		"incident_id":  inc.ID,
		"tenant_id":    inc.TenantID,
		"fingerprint":  inc.Fingerprint,
		"source":       inc.Source,
		"severity":     inc.Severity,
		"status":       "resolved",
		"component":    inc.Component,
		"error_code":   inc.ErrorCode,
		"summary":      inc.Summary,
		"node_or_host": inc.NodeOrHost,
		"thread_key":   inc.ThreadKey,
		"resolved_at":  resolvedAt.Format(time.RFC3339),
	}
	if p.edition == EditionCloud && inc.TenantID == p.opsTenantID() {
		p.hub.EmitInfraDiagResolved(payload)
		return
	}
	p.hub.EmitDiagResolved(inc.TenantID, payload)
}

func (p *Portal) dispatchIncidentToDSBot(ctx context.Context, inc store.DiagIncident, occurredAt time.Time) error {
	dCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()

	groupID, err := p.EnsureSysDiagGroup(dCtx, inc.TenantID)
	if err != nil || strings.TrimSpace(groupID) == "" {
		if err == nil {
			err = errors.New("api: grp_sys_diag unavailable")
		}
		return err
	}

	body := formatDiagEventMarkdown(inc, occurredAt)
	idemKey := fmt.Sprintf("diag:%s:%d", inc.ID, inc.Occurrences)

	if p.edition == EditionCloud {
		return p.SendCloudSysDiagEvent(dCtx, inc.TenantID, groupID, body, idemKey)
	}
	if p.botClient == nil {
		return errors.New("api: ds-bot client unavailable")
	}
	_, err = p.botClient.IngestEvent(dCtx, outbox.EventRequest{
		Source:    "vox.diag",
		Type:      "diag.incident",
		EventID:   idemKey,
		ThreadKey: inc.ThreadKey,
		Title:     fmt.Sprintf("[%s] %s · %s", strings.ToUpper(inc.Severity), inc.Component, inc.ErrorCode),
		Summary:   inc.Summary,
		Body:      body,
		Payload: map[string]any{
			"incident_id":  inc.ID,
			"tenant_id":    inc.TenantID,
			"fingerprint":  inc.Fingerprint,
			"severity":     inc.Severity,
			"component":    inc.Component,
			"error_code":   inc.ErrorCode,
			"client_ip":    inc.ClientIP,
			"node_or_host": inc.NodeOrHost,
			"device_id":    inc.DeviceID,
			"device_kind":  inc.DeviceKind,
			"fp_prefix":    inc.FPPrefix,
			"occurrences":  inc.Occurrences,
			"occurred_utc": occurredAt.UTC().Format(time.RFC3339),
			"logs":         inc.Logs,
		},
		Target: outbox.EventTarget{Kind: "group", ID: groupID},
	}, idemKey)
	return err
}

func (p *Portal) dispatchResolvedToDSBot(ctx context.Context, inc store.DiagIncident) error {
	dCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()

	groupID := p.resolveDiagGroupID(dCtx, inc.TenantID)
	if groupID == "" {
		var err error
		groupID, err = p.EnsureSysDiagGroup(dCtx, inc.TenantID)
		if err != nil || strings.TrimSpace(groupID) == "" {
			return errors.New("api: grp_sys_diag unavailable for recovery")
		}
	}

	resolvedAt := p.nowFn().UTC()
	if inc.ResolvedAt != nil {
		resolvedAt = inc.ResolvedAt.UTC()
	}
	title := "[已自愈恢复] " + inc.Component
	summary := fmt.Sprintf("[已自愈恢复] 组件 %s (%s) 已恢复健康", inc.Component, inc.ErrorCode)
	body := fmt.Sprintf("### %s\n- **状态**: `resolved`\n- **UTC 时间**: `%s`\n- **租户**: `%s`\n- **节点**: `%s`\n- **错误码**: `%s`\n- **话题串**: `%s`\n- **摘要**: %s",
		title, resolvedAt.Format(time.RFC3339), inc.TenantID, nonEmptyOr(inc.NodeOrHost, p.hostAnchor), inc.ErrorCode, inc.ThreadKey, summary)
	idemKey := fmt.Sprintf("diag-resolved:%s:%d", inc.ID, resolvedAt.Unix())

	if p.edition == EditionCloud {
		return p.SendCloudSysDiagEvent(dCtx, inc.TenantID, groupID, body, idemKey)
	}
	if p.botClient == nil {
		return errors.New("api: ds-bot client unavailable")
	}
	_, err := p.botClient.IngestEvent(dCtx, outbox.EventRequest{
		Source:    "vox.diag",
		Type:      "diag.resolved",
		EventID:   idemKey,
		ThreadKey: inc.ThreadKey,
		Title:     title,
		Summary:   summary,
		Body:      body,
		Payload: map[string]any{
			"incident_id":  inc.ID,
			"tenant_id":    inc.TenantID,
			"fingerprint":  inc.Fingerprint,
			"component":    inc.Component,
			"error_code":   inc.ErrorCode,
			"status":       "resolved",
			"resolved_utc": resolvedAt.Format(time.RFC3339),
		},
		Target: outbox.EventTarget{Kind: "group", ID: groupID},
	}, idemKey)
	return err
}

func formatDiagEventMarkdown(inc store.DiagIncident, occurredAt time.Time) string {
	var b strings.Builder
	fmt.Fprintf(&b, "### [Vox 故障告警] %s · %s\n", inc.Component, inc.ErrorCode)
	fmt.Fprintf(&b, "- **UTC 时间**: `%s`\n", occurredAt.UTC().Format(time.RFC3339))
	fmt.Fprintf(&b, "- **级别**: `%s` · **来源**: `%s` · **累计次数**: `%d`\n", inc.Severity, inc.Source, inc.Occurrences)
	fmt.Fprintf(&b, "- **租户**: `%s` · **来源 IP**: `%s` · **节点**: `%s`\n",
		inc.TenantID, nonEmptyOr(inc.ClientIP, "-"), nonEmptyOr(inc.NodeOrHost, "-"))
	devLine := nonEmptyOr(inc.DeviceID, "-")
	if inc.DeviceKind != "" {
		devLine += " (" + inc.DeviceKind + ")"
	}
	if inc.FPPrefix != "" {
		devLine += " fp:" + inc.FPPrefix
	}
	fmt.Fprintf(&b, "- **设备码**: `%s`\n", devLine)
	fmt.Fprintf(&b, "- **摘要**: %s\n", store.RedactText(inc.Summary))
	if strings.TrimSpace(inc.Detail) != "" {
		fmt.Fprintf(&b, "- **详情**: %s\n", store.RedactText(inc.Detail))
	}
	if len(inc.Logs) > 0 {
		b.WriteString("\n**脱敏日志快照**:\n```text\n")
		for _, entry := range inc.Logs {
			line := fmt.Sprintf("%s [%s] %s %s",
				strings.TrimSpace(entry.TimeUTC),
				nonEmptyOr(entry.Level, "INFO"),
				store.RedactText(entry.Source),
				store.RedactText(entry.Message),
			)
			if len(entry.Attrs) > 0 {
				keys := make([]string, 0, len(entry.Attrs))
				for k := range entry.Attrs {
					keys = append(keys, k)
				}
				sort.Strings(keys)
				var pairs []string
				for _, k := range keys {
					val := store.RedactText(entry.Attrs[k])
					if isSensitiveAttrKey(k) {
						val = "[REDACTED]"
					}
					pairs = append(pairs, k+"="+val)
				}
				line += " {" + strings.Join(pairs, ", ") + "}"
			}
			b.WriteString(strings.TrimSpace(line) + "\n")
		}
		b.WriteString("```\n")
	}
	return b.String()
}

// FlushPendingDSBot drains dsbot_pending incidents once grp_sys_diag is reachable.
func (p *Portal) FlushPendingDSBot(ctx context.Context, tenantID string) error {
	tid := strings.TrimSpace(tenantID)
	if tid == "" {
		tid = p.opsTenantID()
	}
	pending, err := p.listPendingDSBotIncidents(ctx, tid, 50)
	if err != nil || len(pending) == 0 {
		return err
	}
	if _, gErr := p.EnsureSysDiagGroup(ctx, tid); gErr != nil {
		return gErr
	}
	for _, inc := range pending {
		occurredAt := inc.LastSeenAt
		if occurredAt.IsZero() {
			occurredAt = p.nowFn().UTC()
		}
		if dErr := p.dispatchIncidentToDSBot(ctx, inc, occurredAt); dErr != nil {
			return dErr
		}
		if mErr := p.markDiagDSBotPending(ctx, tid, inc.ID, false); mErr != nil {
			return mErr
		}
	}
	return nil
}

// RecordProbeResults persists probe health state, opens incidents on warn/critical,
// resolves open server incidents on recovery, and drains pending ds-bot events when healthy.
func (p *Portal) RecordProbeResults(ctx context.Context, tenantID string, probes []DiagProbe, logs []store.DiagLogEntry) error {
	tid := strings.TrimSpace(tenantID)
	if tid == "" {
		tid = p.opsTenantID()
	}

	copied := make([]DiagProbe, len(probes))
	copy(copied, probes)
	p.diagProbesMu.Lock()
	p.diagLastProbes[tid] = copied
	p.diagLastCheck[tid] = p.nowFn().UTC()
	p.diagProbesMu.Unlock()

	dsbotHealthy := false
	for _, probe := range probes {
		if probe.Name == "dsbot" && strings.EqualFold(strings.TrimSpace(probe.Status), "ok") {
			dsbotHealthy = true
			break
		}
	}

	var firstErr error
	if dsbotHealthy {
		if fErr := p.FlushPendingDSBot(ctx, tid); fErr != nil && firstErr == nil {
			firstErr = fErr
		}
	}

	for _, probe := range probes {
		status := strings.ToLower(strings.TrimSpace(probe.Status))
		switch status {
		case "warn", "critical":
			errCode := nonEmptyOr(probe.ErrorCode, probe.Name+"_"+status)
			summary := nonEmptyOr(probe.Detail, fmt.Sprintf("组件 %s 巡检异常 (%s)", probe.Name, status))
			if _, rErr := p.ReportIncident(ctx, tid, store.DiagIncident{
				Source:     "server",
				Severity:   status,
				Component:  probe.Name,
				ErrorCode:  errCode,
				Summary:    summary,
				Detail:     probe.Detail,
				Logs:       logs,
				NodeOrHost: p.hostAnchor,
			}); rErr != nil && firstErr == nil {
				firstErr = rErr
			}

		case "ok":
			p.resolveRecoveredProbe(ctx, tid, probe)
		}
	}
	return firstErr
}

func (p *Portal) resolveRecoveredProbe(ctx context.Context, tenantID string, probe DiagProbe) {
	seenFP := make(map[string]bool)
	tryResolveFP := func(fp string) {
		if fp == "" || seenFP[fp] {
			return
		}
		seenFP[fp] = true
		inc, transitioned, err := p.resolveDiagIncident(ctx, tenantID, fp)
		if err != nil || !transitioned {
			return
		}
		p.emitResolvedWSAlert(inc)
		if dErr := p.dispatchResolvedToDSBot(ctx, inc); dErr != nil {
			return
		}
	}

	if strings.TrimSpace(probe.ErrorCode) != "" {
		tryResolveFP(store.ComputeDiagFingerprint(tenantID, p.hostAnchor, probe.Name, probe.ErrorCode))
	}

	openList, err := p.listDiagIncidents(ctx, tenantID, store.DiagFilter{
		Status:    "open",
		Component: probe.Name,
		Limit:     100,
	})
	if err != nil {
		return
	}
	for _, inc := range openList {
		if inc.Source != "server" {
			continue
		}
		if inc.NodeOrHost != "" && p.hostAnchor != "" && inc.NodeOrHost != p.hostAnchor {
			continue
		}
		tryResolveFP(inc.Fingerprint)
	}
}

type diagReportReq struct {
	Source     string               `json:"source"`
	Severity   string               `json:"severity"`
	Component  string               `json:"component"`
	ErrorCode  string               `json:"error_code"`
	Summary    string               `json:"summary"`
	Detail     string               `json:"detail"`
	Logs       []store.DiagLogEntry `json:"logs"`
	DeviceID   string               `json:"device_id"`
	DeviceKind string               `json:"device_kind"`
	FPPrefix   string               `json:"fp_prefix"`
	TenantCode string               `json:"tenant_code"`
	TenantID   string               `json:"tenant_id"`
}

func (p *Portal) handleDiagReport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "POST required")
		return
	}

	var (
		tenantID   string
		userID     string
		deviceID   string
		deviceKind string
		fpPrefix   string
		authed     bool
		rawBody    []byte
	)

	rawAuth := strings.TrimSpace(r.Header.Get("Authorization"))
	if rawAuth != "" {
		if len(rawAuth) <= 7 || !strings.EqualFold(rawAuth[:7], "Bearer ") || strings.TrimSpace(rawAuth[7:]) == "" {
			writeError(w, r, http.StatusUnauthorized, ErrCodeInvalidCredentials, "malformed authorization header")
			return
		}
		tok := strings.TrimSpace(rawAuth[7:])
		claims, err := p.auth.VerifyJWT(r.Context(), tok)
		if err != nil {
			writeError(w, r, http.StatusUnauthorized, ErrCodeSessionRevoked, "invalid or expired token")
			return
		}
		dev, _, _, _, errStatus, errCode, ok := p.loadDeviceAndCheckVersions(r.Context(), claims)
		if !ok {
			writeError(w, r, errStatus, errCode, "session invalid or device revoked")
			return
		}
		var rErr error
		rawBody, rErr = io.ReadAll(io.LimitReader(r.Body, 4<<20))
		if rErr != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "failed to read request body")
			return
		}
		activeCID := p.hub.ActiveConnID(claims.UID, claims.DID)
		if popErr := p.auth.CheckPoP(r.Context(), r, claims, dev, rawBody, activeCID, true); popErr != nil {
			var pe *PoPError
			if errors.As(popErr, &pe) {
				writeError(w, r, pe.Status, pe.Code, pe.Message)
				return
			}
			writeError(w, r, http.StatusUnauthorized, ErrCodePoPSignatureInvalid, popErr.Error())
			return
		}
		authed = true
		tenantID = claims.TID
		userID = claims.UID
		deviceID = claims.DID
		deviceKind = dev.Kind
		if len(dev.FPSHA256) > 0 {
			fpHex := fmt.Sprintf("%x", dev.FPSHA256)
			if len(fpHex) > 12 {
				fpHex = fpHex[:12]
			}
			fpPrefix = fpHex
		}
	} else {
		clientIP := clientIPFromRequest(r)
		if p.kv != nil {
			cnt, kErr := p.kv.IncrWithWindow(r.Context(), "vox:diag_preauth:"+clientIP, time.Minute)
			if kErr == nil && cnt > 20 {
				writeError(w, r, http.StatusTooManyRequests, "rate_limited", "pre-auth diagnostic rate limit exceeded")
				return
			}
		}
		tenantID = "local"
		if p.edition == EditionCloud {
			tenantID = p.opsTenantID()
		}
		var rErr error
		rawBody, rErr = io.ReadAll(io.LimitReader(r.Body, 4<<20))
		if rErr != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "failed to read request body")
			return
		}
	}

	var req diagReportReq
	if len(bytes.TrimSpace(rawBody)) == 0 || json.Unmarshal(rawBody, &req) != nil {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid diag report json")
		return
	}
	component := strings.TrimSpace(req.Component)
	errorCode := strings.TrimSpace(req.ErrorCode)
	summary := store.RedactText(strings.TrimSpace(req.Summary))
	if component == "" || errorCode == "" || summary == "" {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "component, error_code, and summary are required")
		return
	}
	sev := strings.ToLower(strings.TrimSpace(req.Severity))
	if sev == "" {
		sev = "warn"
	}
	if sev != "info" && sev != "warn" && sev != "critical" {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid severity")
		return
	}

	src := strings.ToLower(strings.TrimSpace(req.Source))
	if src != "voxapp" && src != "web" && src != "client" {
		src = "client"
	}

	detail := store.RedactText(strings.TrimSpace(req.Detail))
	if !authed {
		claimedTenant := nonEmptyOr(req.TenantCode, req.TenantID)
		if claimedTenant != "" {
			note := "untrusted_tenant_hint=" + store.RedactText(claimedTenant)
			if detail != "" {
				detail += " | " + note
			} else {
				detail = note
			}
		}
		deviceKind = nonEmptyOr(req.DeviceKind, "preauth")
		fpPrefix = sanitizeFPPrefix(req.FPPrefix)
		deviceID = strings.TrimSpace(req.DeviceID)
		if deviceID == "" {
			if fpPrefix != "" {
				deviceID = "preauth:" + fpPrefix
			} else {
				deviceID = "preauth"
			}
		}
	} else {
		if deviceKind == "" {
			deviceKind = strings.TrimSpace(req.DeviceKind)
		}
		if fpPrefix == "" {
			fpPrefix = sanitizeFPPrefix(req.FPPrefix)
		}
	}

	res, err := p.ReportIncident(r.Context(), tenantID, store.DiagIncident{
		Source:     src,
		Severity:   sev,
		Component:  component,
		ErrorCode:  errorCode,
		Summary:    summary,
		Detail:     detail,
		Logs:       scrubDiagLogSlice(req.Logs),
		ClientIP:   clientIPFromRequest(r),
		NodeOrHost: p.hostAnchor,
		DeviceID:   deviceID,
		DeviceKind: deviceKind,
		FPPrefix:   fpPrefix,
		UserID:     userID,
	})
	if err != nil {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"incident":      res.Incident,
		"created":       res.Created,
		"dispatched":    res.ShouldDispatch,
		"dsbot_pending": res.Incident.DSBotPending,
		"occurred_utc":  p.nowFn().UTC().Format(time.RFC3339),
	})
}

func (p *Portal) handleDiagIncidents(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if r.Method != http.MethodGet {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "GET required")
		return
	}
	q := r.URL.Query()
	limit, _ := strconv.Atoi(strings.TrimSpace(q.Get("limit")))
	offset, _ := strconv.Atoi(strings.TrimSpace(q.Get("offset")))
	filter := store.DiagFilter{
		Status:    q.Get("status"),
		Severity:  q.Get("severity"),
		Component: q.Get("component"),
		Limit:     limit,
		Offset:    offset,
	}

	incidents, err := p.listDiagIncidents(r.Context(), ac.Claims.TID, filter)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
		return
	}

	var probes []DiagProbe
	var lastChecked time.Time
	probeTID := ac.Claims.TID

	if p.edition == EditionCloud {
		if ac.Claims.Role == "super_admin" {
			opsTID := p.opsTenantID()
			if opsTID != ac.Claims.TID {
				opsIncidents, oErr := p.listDiagIncidents(r.Context(), opsTID, filter)
				if oErr != nil {
					writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, oErr.Error())
					return
				}
				incidents = append(incidents, opsIncidents...)
				sort.SliceStable(incidents, func(i, j int) bool {
					return incidents[i].LastSeenAt.After(incidents[j].LastSeenAt)
				})
				if limit > 0 && len(incidents) > limit {
					incidents = incidents[:limit]
				}
			}
			probeTID = opsTID
			probes, lastChecked = p.getLastProbes(probeTID)
		} else {
			probes, lastChecked = p.getLastProbes(ac.Claims.TID)
		}
	} else {
		probes, lastChecked = p.getLastProbes(ac.Claims.TID)
	}

	if incidents == nil {
		incidents = []store.DiagIncident{}
	}
	if probes == nil {
		probes = []DiagProbe{}
	}

	diagGID := p.resolveDiagGroupID(r.Context(), ac.Claims.TID)
	var lastCheckedStr string
	if !lastChecked.IsZero() {
		lastCheckedStr = lastChecked.UTC().Format(time.RFC3339)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"incidents":       incidents,
		"probes":          probes,
		"diag_group_id":   diagGID,
		"last_checked_at": lastCheckedStr,
	})
}

func (p *Portal) handleDiagRun(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if r.Method != http.MethodPost {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "POST required")
		return
	}

	if p.edition == EditionCloud && ac.Claims.Role == "org_admin" {
		probes, diagGID := p.runCloudTenantProbes(r.Context(), ac.Claims.TID)
		if err := p.RecordProbeResults(r.Context(), ac.Claims.TID, probes, nil); err != nil {
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"checked_at":    p.nowFn().UTC().Format(time.RFC3339),
			"scope":         "tenant",
			"probes":        probes,
			"diag_group_id": diagGID,
		})
		return
	}

	targetTID := ac.Claims.TID
	if p.edition == EditionCloud {
		targetTID = p.opsTenantID()
	}

	var runRes DiagRunResult
	if p.cfg.DiagRunner != nil {
		res, err := p.cfg.DiagRunner(r.Context(), targetTID)
		if err != nil {
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
			return
		}
		runRes = res
	} else {
		runRes = p.runBuiltinProbes(r.Context(), targetTID)
	}

	if runRes.CheckedAt.IsZero() {
		runRes.CheckedAt = p.nowFn().UTC()
	}
	if err := p.RecordProbeResults(r.Context(), targetTID, runRes.Probes, runRes.Logs); err != nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
		return
	}
	if runRes.DiagGroupID == "" {
		runRes.DiagGroupID = p.resolveDiagGroupID(r.Context(), targetTID)
	}
	if runRes.Probes == nil {
		runRes.Probes = []DiagProbe{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"checked_at":    runRes.CheckedAt.UTC().Format(time.RFC3339),
		"scope":         "host",
		"probes":        runRes.Probes,
		"diag_group_id": runRes.DiagGroupID,
	})
}

func (p *Portal) runCloudTenantProbes(ctx context.Context, tenantID string) ([]DiagProbe, string) {
	probes := make([]DiagProbe, 0, 2)

	t0 := time.Now()
	gid := p.resolveDiagGroupID(ctx, tenantID)
	if gid == "" && (p.runner != nil || p.cfg.DiagGroupProvider != nil) {
		if ensured, err := p.EnsureSysDiagGroup(ctx, tenantID); err == nil {
			gid = ensured
		} else {
			probes = append(probes, DiagProbe{
				Name:      "dsbot",
				Status:    "warn",
				LatencyMS: time.Since(t0).Milliseconds(),
				ErrorCode: "dsbot_sandbox_unready",
				Detail:    err.Error(),
			})
		}
	}
	if len(probes) == 0 {
		if gid != "" {
			probes = append(probes, DiagProbe{
				Name:      "dsbot",
				Status:    "ok",
				LatencyMS: time.Since(t0).Milliseconds(),
				Detail:    "grp_sys_diag ready: " + gid,
			})
		} else {
			probes = append(probes, DiagProbe{
				Name:      "dsbot",
				Status:    "warn",
				LatencyMS: time.Since(t0).Milliseconds(),
				ErrorCode: "dsbot_group_missing",
				Detail:    "grp_sys_diag not provisioned yet",
			})
		}
	}

	t1 := time.Now()
	if p.store != nil {
		stats, err := p.store.GetDiagOutboxStats(ctx, tenantID)
		if err != nil {
			probes = append(probes, DiagProbe{
				Name:      "outbox",
				Status:    "critical",
				LatencyMS: time.Since(t1).Milliseconds(),
				ErrorCode: "outbox_query_failed",
				Detail:    err.Error(),
			})
		} else {
			st := "ok"
			errCode := ""
			if stats.Failed > 20 || stats.Pending > 500 {
				st = "critical"
				errCode = "outbox_backlog_critical"
			} else if stats.Failed > 0 || stats.Pending > 100 {
				st = "warn"
				errCode = "outbox_backlog_warn"
			}
			probes = append(probes, DiagProbe{
				Name:      "outbox",
				Status:    st,
				LatencyMS: time.Since(t1).Milliseconds(),
				ErrorCode: errCode,
				Detail:    fmt.Sprintf("pending=%d leased=%d failed=%d sent=%d", stats.Pending, stats.Leased, stats.Failed, stats.Sent),
			})
		}
	} else {
		probes = append(probes, DiagProbe{
			Name:      "outbox",
			Status:    "ok",
			LatencyMS: time.Since(t1).Milliseconds(),
			Detail:    "in-memory store mode",
		})
	}
	return probes, gid
}

func (p *Portal) runBuiltinProbes(ctx context.Context, tenantID string) DiagRunResult {
	probes := make([]DiagProbe, 0, 2)
	if p.store != nil {
		t0 := time.Now()
		curReady, nextReady, err := p.store.CheckMonthlyPartitionsReady(ctx)
		switch {
		case err != nil:
			probes = append(probes, DiagProbe{
				Name:      "pg",
				Status:    "critical",
				LatencyMS: time.Since(t0).Milliseconds(),
				ErrorCode: "pg_unreachable",
				Detail:    err.Error(),
			})
		case !curReady || !nextReady:
			probes = append(probes, DiagProbe{
				Name:      "pg",
				Status:    "warn",
				LatencyMS: time.Since(t0).Milliseconds(),
				ErrorCode: "pg_partition_missing",
				Detail:    fmt.Sprintf("current=%v next=%v", curReady, nextReady),
			})
		default:
			probes = append(probes, DiagProbe{
				Name:      "pg",
				Status:    "ok",
				LatencyMS: time.Since(t0).Milliseconds(),
				Detail:    "partitions ready",
			})
		}
	}
	tenantProbes, gid := p.runCloudTenantProbes(ctx, tenantID)
	probes = append(probes, tenantProbes...)
	return DiagRunResult{
		CheckedAt:   p.nowFn().UTC(),
		Probes:      probes,
		DiagGroupID: gid,
	}
}

func (p *Portal) getLastProbes(tenantID string) ([]DiagProbe, time.Time) {
	p.diagProbesMu.RLock()
	defer p.diagProbesMu.RUnlock()
	src := p.diagLastProbes[tenantID]
	out := make([]DiagProbe, len(src))
	copy(out, src)
	return out, p.diagLastCheck[tenantID]
}

// --- Store / Fallback Persistence Dispatchers ---

func (p *Portal) upsertDiagIncident(ctx context.Context, tenantID string, in store.DiagIncident) (store.DiagIncidentUpsertResult, error) {
	if p.store != nil {
		return p.store.UpsertDiagIncident(ctx, tenantID, in, p.diagCooldown)
	}
	return p.diagMem.upsertDiagIncident(tenantID, in, p.diagCooldown)
}

func (p *Portal) markDiagDSBotPending(ctx context.Context, tenantID, incidentID string, pending bool) error {
	if p.store != nil {
		return p.store.MarkDiagDSBotPending(ctx, tenantID, incidentID, pending)
	}
	return p.diagMem.markDiagDSBotPending(tenantID, incidentID, pending)
}

func (p *Portal) listPendingDSBotIncidents(ctx context.Context, tenantID string, limit int) ([]store.DiagIncident, error) {
	if p.store != nil {
		return p.store.ListPendingDSBotIncidents(ctx, tenantID, limit)
	}
	return p.diagMem.listPendingDSBotIncidents(tenantID, limit), nil
}

func (p *Portal) resolveDiagIncident(ctx context.Context, tenantID, fingerprint string) (store.DiagIncident, bool, error) {
	if p.store != nil {
		return p.store.ResolveDiagIncident(ctx, tenantID, fingerprint)
	}
	return p.diagMem.resolveDiagIncident(tenantID, fingerprint)
}

func (p *Portal) listDiagIncidents(ctx context.Context, tenantID string, filter store.DiagFilter) ([]store.DiagIncident, error) {
	if p.store != nil {
		return p.store.ListDiagIncidents(ctx, tenantID, filter)
	}
	return p.diagMem.listDiagIncidents(tenantID, filter), nil
}

// --- Sanitization Utilities ---

func sanitizeFPPrefix(raw string) string {
	clean := strings.TrimSpace(raw)
	if len(clean) > 16 {
		clean = clean[:16]
	}
	return store.RedactText(clean)
}

func isSensitiveAttrKey(k string) bool {
	lk := strings.ToLower(strings.TrimSpace(k))
	return strings.Contains(lk, "key") ||
		strings.Contains(lk, "token") ||
		strings.Contains(lk, "secret") ||
		strings.Contains(lk, "password") ||
		strings.Contains(lk, "pwd") ||
		lk == "authorization"
}

func scrubDiagLogSlice(logs []store.DiagLogEntry) []store.DiagLogEntry {
	if len(logs) == 0 {
		return []store.DiagLogEntry{}
	}
	if len(logs) > 50 {
		logs = logs[len(logs)-50:]
	}
	out := make([]store.DiagLogEntry, 0, len(logs))
	for _, entry := range logs {
		cleaned := store.DiagLogEntry{
			TimeUTC: strings.TrimSpace(entry.TimeUTC),
			Level:   strings.TrimSpace(entry.Level),
			Source:  store.RedactText(strings.TrimSpace(entry.Source)),
			Message: store.RedactText(entry.Message),
		}
		if len(entry.Attrs) > 0 {
			cleaned.Attrs = make(map[string]string, len(entry.Attrs))
			for k, v := range entry.Attrs {
				if isSensitiveAttrKey(k) {
					cleaned.Attrs[k] = "[REDACTED]"
				} else {
					cleaned.Attrs[k] = store.RedactText(v)
				}
			}
		}
		out = append(out, cleaned)
	}
	return out
}

func sanitizeIncidentInput(in store.DiagIncident) store.DiagIncident {
	in.Component = strings.TrimSpace(in.Component)
	in.ErrorCode = strings.TrimSpace(in.ErrorCode)
	in.Summary = store.RedactText(strings.TrimSpace(in.Summary))
	in.Detail = store.RedactText(strings.TrimSpace(in.Detail))
	in.Logs = scrubDiagLogSlice(in.Logs)
	in.ClientIP = strings.TrimSpace(in.ClientIP)
	in.NodeOrHost = strings.TrimSpace(in.NodeOrHost)
	in.DeviceID = strings.TrimSpace(in.DeviceID)
	in.DeviceKind = strings.TrimSpace(in.DeviceKind)
	in.FPPrefix = strings.TrimSpace(in.FPPrefix)
	in.UserID = strings.TrimSpace(in.UserID)
	return in
}

// --- Thread-Safe In-Memory Fallback Store (when Portal.store == nil in unit tests) ---

type memDiagStore struct {
	mu         sync.Mutex
	nowFn      func() time.Time
	seq        int64
	incidents  map[string]map[string]*store.DiagIncident // tenantID -> id -> incident
	tenantMeta map[string]map[string]any
}

func newMemDiagStore(nowFn func() time.Time) *memDiagStore {
	if nowFn == nil {
		nowFn = time.Now
	}
	return &memDiagStore{
		nowFn:      nowFn,
		incidents:  make(map[string]map[string]*store.DiagIncident),
		tenantMeta: make(map[string]map[string]any),
	}
}

func (m *memDiagStore) mergeTenantMeta(tenantID string, patch map[string]any) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur := m.tenantMeta[tenantID]
	if cur == nil {
		cur = make(map[string]any)
		m.tenantMeta[tenantID] = cur
	}
	for k, v := range patch {
		cur[k] = v
	}
}

func (m *memDiagStore) getDiagGroupID(tenantID string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if meta := m.tenantMeta[tenantID]; meta != nil {
		if gid, ok := meta["diag_group_id"].(string); ok {
			return strings.TrimSpace(gid)
		}
	}
	return ""
}

func cloneDiagIncident(src *store.DiagIncident) store.DiagIncident {
	cp := *src
	if len(src.Logs) > 0 {
		cp.Logs = make([]store.DiagLogEntry, len(src.Logs))
		for i, l := range src.Logs {
			cp.Logs[i] = l
			if len(l.Attrs) > 0 {
				cp.Logs[i].Attrs = make(map[string]string, len(l.Attrs))
				for k, v := range l.Attrs {
					cp.Logs[i].Attrs[k] = v
				}
			}
		}
	} else {
		cp.Logs = []store.DiagLogEntry{}
	}
	return cp
}

func (m *memDiagStore) upsertDiagIncident(tenantID string, in store.DiagIncident, cooldown time.Duration) (store.DiagIncidentUpsertResult, error) {
	tid := strings.TrimSpace(tenantID)
	if tid == "" {
		return store.DiagIncidentUpsertResult{}, store.ErrEmptyTenant
	}
	in = sanitizeIncidentInput(in)
	if in.Component == "" || in.ErrorCode == "" || in.Summary == "" {
		return store.DiagIncidentUpsertResult{}, fmt.Errorf("%w: component, error_code, and summary are required", store.ErrInvalidArgument)
	}
	sev := strings.ToLower(strings.TrimSpace(in.Severity))
	if sev == "" {
		sev = "warn"
	}
	if sev != "info" && sev != "warn" && sev != "critical" {
		return store.DiagIncidentUpsertResult{}, fmt.Errorf("%w: invalid severity %q", store.ErrInvalidArgument, in.Severity)
	}
	source := nonEmptyOr(in.Source, "server")
	deviceOrNode := nonEmptyOr(in.DeviceID, in.NodeOrHost)
	fp := nonEmptyOr(in.Fingerprint, store.ComputeDiagFingerprint(tid, deviceOrNode, in.Component, in.ErrorCode))
	threadKey := nonEmptyOr(in.ThreadKey, "diag:"+fp)
	now := m.nowFn().UTC()

	m.mu.Lock()
	defer m.mu.Unlock()
	byID := m.incidents[tid]
	if byID == nil {
		byID = make(map[string]*store.DiagIncident)
		m.incidents[tid] = byID
	}

	for _, existing := range byID {
		if existing.Fingerprint == fp && existing.Status == "open" {
			if sev == "critical" || (sev == "warn" && existing.Severity == "info") {
				existing.Severity = sev
			}
			existing.Summary = in.Summary
			if in.Detail != "" {
				existing.Detail = in.Detail
			}
			if len(in.Logs) > 0 {
				existing.Logs = in.Logs
			}
			if in.ClientIP != "" {
				existing.ClientIP = in.ClientIP
			}
			if in.NodeOrHost != "" {
				existing.NodeOrHost = in.NodeOrHost
			}
			if in.DeviceID != "" {
				existing.DeviceID = in.DeviceID
			}
			if in.DeviceKind != "" {
				existing.DeviceKind = in.DeviceKind
			}
			if in.FPPrefix != "" {
				existing.FPPrefix = in.FPPrefix
			}
			if in.UserID != "" {
				existing.UserID = in.UserID
			}
			existing.Occurrences++
			existing.LastSeenAt = now
			existing.UpdatedAt = now

			shouldDispatch := existing.DispatchedAt == nil || cooldown <= 0 || !now.Before(existing.DispatchedAt.Add(cooldown))
			if shouldDispatch {
				disp := now
				existing.DispatchedAt = &disp
			}
			return store.DiagIncidentUpsertResult{
				Incident:       cloneDiagIncident(existing),
				Created:        false,
				ShouldDispatch: shouldDispatch,
			}, nil
		}
	}

	m.seq++
	id := nonEmptyOr(in.ID, fmt.Sprintf("diag_%08d", m.seq))
	disp := now
	created := &store.DiagIncident{
		TenantID:     tid,
		ID:           id,
		Fingerprint:  fp,
		Source:       source,
		Severity:     sev,
		Status:       "open",
		Component:    in.Component,
		ErrorCode:    in.ErrorCode,
		Summary:      in.Summary,
		Detail:       in.Detail,
		Logs:         in.Logs,
		ClientIP:     in.ClientIP,
		NodeOrHost:   in.NodeOrHost,
		DeviceID:     in.DeviceID,
		DeviceKind:   in.DeviceKind,
		FPPrefix:     in.FPPrefix,
		UserID:       in.UserID,
		Occurrences:  1,
		DispatchedAt: &disp,
		DSBotPending: in.DSBotPending,
		ThreadKey:    threadKey,
		FirstSeenAt:  now,
		LastSeenAt:   now,
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	byID[id] = created
	return store.DiagIncidentUpsertResult{
		Incident:       cloneDiagIncident(created),
		Created:        true,
		ShouldDispatch: true,
	}, nil
}

func (m *memDiagStore) markDiagDSBotPending(tenantID, incidentID string, pending bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	byID := m.incidents[strings.TrimSpace(tenantID)]
	if byID == nil {
		return store.ErrNotFound
	}
	inc, ok := byID[strings.TrimSpace(incidentID)]
	if !ok {
		return store.ErrNotFound
	}
	inc.DSBotPending = pending
	inc.UpdatedAt = m.nowFn().UTC()
	return nil
}

func (m *memDiagStore) listPendingDSBotIncidents(tenantID string, limit int) []store.DiagIncident {
	m.mu.Lock()
	defer m.mu.Unlock()
	if limit <= 0 {
		limit = 50
	}
	byID := m.incidents[strings.TrimSpace(tenantID)]
	out := make([]store.DiagIncident, 0)
	for _, inc := range byID {
		if inc.Status == "open" && inc.DSBotPending {
			out = append(out, cloneDiagIncident(inc))
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].LastSeenAt.Before(out[j].LastSeenAt)
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

func (m *memDiagStore) resolveDiagIncident(tenantID, fingerprint string) (store.DiagIncident, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	byID := m.incidents[strings.TrimSpace(tenantID)]
	now := m.nowFn().UTC()
	for _, inc := range byID {
		if inc.Fingerprint == fingerprint && inc.Status == "open" {
			inc.Status = "resolved"
			inc.ResolvedAt = &now
			inc.DSBotPending = false
			inc.UpdatedAt = now
			return cloneDiagIncident(inc), true, nil
		}
	}
	return store.DiagIncident{}, false, nil
}

func (m *memDiagStore) listDiagIncidents(tenantID string, filter store.DiagFilter) []store.DiagIncident {
	m.mu.Lock()
	defer m.mu.Unlock()
	byID := m.incidents[strings.TrimSpace(tenantID)]
	out := make([]store.DiagIncident, 0)
	for _, inc := range byID {
		if filter.Status != "" && inc.Status != filter.Status {
			continue
		}
		if filter.Severity != "" && inc.Severity != filter.Severity {
			continue
		}
		if filter.Component != "" && inc.Component != filter.Component {
			continue
		}
		out = append(out, cloneDiagIncident(inc))
	}
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].LastSeenAt.After(out[j].LastSeenAt)
	})
	offset := filter.Offset
	if offset < 0 {
		offset = 0
	}
	if offset >= len(out) {
		return []store.DiagIncident{}
	}
	out = out[offset:]
	limit := filter.Limit
	if limit <= 0 {
		limit = 50
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}
