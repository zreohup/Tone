package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	_ "time/tzdata"

	"github.com/jackc/pgx/v5"

	"tone/internal/api"
	"tone/internal/mcp"
	"tone/internal/outbox"
	"tone/internal/seal"
	"tone/internal/sip"
	"tone/internal/speech"
	"tone/internal/store"
	"tone/internal/tenant"
	"tone/internal/trunk"
)

var (
	errCallNotActive      = errors.New("toned: active call not found for tenant")
	errDutyPhoneForbidden = errors.New("toned: duty phone target is not registered in tenant whitelist")
)

type callSessionSteerer interface {
	SteerCall(ctx context.Context, tenantID, callID, directive string, speakNow bool) error
	HasActiveCall(tenantID, callID string) bool
	ResolveSwitchUUID(tenantID, idOrExt string) (string, bool)
}

type callEventBroadcaster interface {
	EmitCallSteered(tenantID, callID, directive string, speakNow bool)
	EmitCallTransfer(tenantID, callID, mode, target, reason, summary string)
}

type callHandoffBridge interface {
	DisconnectAI(callID string) error
	BridgeCall(ctx context.Context, tenantID, callID, agentUserID string) error
	OverflowCall(ctx context.Context, req sip.OverflowRequest) (sip.OverflowResult, error)
}

// toneCallHub implements mcp.CallHub for tenant-isolated follow-up briefs,
// call inspection, in-call strategy steering, and verified human handoff.
type toneCallHub struct {
	pgStore *store.Store
	mediaWS callSessionSteerer
	bridge  callHandoffBridge
	hub     callEventBroadcaster
	logger  *slog.Logger
}

func (h *toneCallHub) ListBriefs(ctx context.Context, tenantID string, in mcp.ListBriefsInput) (mcp.ListBriefsOutput, error) {
	if h == nil || h.pgStore == nil {
		return mcp.ListBriefsOutput{}, errors.New("toned: postgres store unavailable")
	}
	limit := in.Limit
	if limit <= 0 {
		limit = 20
	}
	if limit > 200 {
		limit = 200
	}
	fetchLimit := limit
	kw := strings.ToLower(strings.TrimSpace(in.Query))
	if kw != "" && fetchLimit < 200 {
		fetchLimit = 200
	}

	rows, err := h.pgStore.ListBriefsFiltered(ctx, tenantID, store.BriefFilter{
		Status:  strings.TrimSpace(in.Status),
		Level:   strings.TrimSpace(in.Level),
		EntryID: strings.TrimSpace(in.EntryID),
		DueOnly: in.DueOnly,
		Limit:   fetchLimit,
	})
	if err != nil {
		return mcp.ListBriefsOutput{}, err
	}

	entryByID := loadEntryIndex(ctx, h.pgStore, tenantID)
	callCache := make(map[string]store.Call, len(rows))
	items := make([]mcp.BriefItem, 0, minInt(len(rows), limit))

	for _, b := range rows {
		var custName, phone, resolution string
		if b.EntryID != "" {
			if ent, ok := entryByID[b.EntryID]; ok {
				custName = ent.Name
				phone = ent.Phone
			}
		}
		if b.CallID != "" {
			c, cached := callCache[b.CallID]
			if !cached {
				if loaded, cErr := h.pgStore.GetCallByAnyID(ctx, tenantID, b.CallID); cErr == nil {
					c = loaded
					callCache[b.CallID] = c
				}
			}
			if c.ID != "" {
				resolution = c.Resolution
				if phone == "" {
					phone = resolveCallPhone(c)
				}
				if custName == "" && c.EntryID != "" {
					if ent, ok := entryByID[c.EntryID]; ok {
						custName = ent.Name
						if phone == "" {
							phone = ent.Phone
						}
					}
				}
			}
		}

		item := mcp.BriefItem{
			ID:           b.ID,
			CallID:       b.CallID,
			EntryID:      b.EntryID,
			RecordID:     b.RecordID,
			CustomerName: custName,
			Phone:        phone,
			Resolution:   resolution,
			Title:        b.Title,
			Summary:      b.Summary,
			Level:        b.Level,
			Status:       b.Status,
			OutcomeTag:   b.OutcomeTag,
			LatestNote:   b.LatestNote,
			Tags:         b.Tags,
			AutoCallback: b.AutoCallback,
		}
		if b.RemindAt != nil {
			item.RemindAt = b.RemindAt.UTC().Format(time.RFC3339)
		}
		if !b.UpdatedAt.IsZero() {
			item.UpdatedAt = b.UpdatedAt.UTC().Format(time.RFC3339)
		}

		if kw != "" && !briefMatchesQuery(item, kw) {
			continue
		}
		items = append(items, item)
		if len(items) >= limit {
			break
		}
	}
	return mcp.ListBriefsOutput{Items: items, Total: len(items)}, nil
}

func (h *toneCallHub) UpdateBrief(ctx context.Context, tenantID string, in mcp.UpdateBriefInput) (mcp.UpdateBriefOutput, error) {
	if h == nil || h.pgStore == nil {
		return mcp.UpdateBriefOutput{}, errors.New("toned: postgres store unavailable")
	}
	briefID := strings.TrimSpace(in.BriefID)
	if briefID == "" {
		return mcp.UpdateBriefOutput{}, errors.New("toned: brief_id is required")
	}

	var remindAt *time.Time
	if raw := strings.TrimSpace(in.RemindAt); raw != "" {
		parsed, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			parsed, err = time.Parse(time.RFC3339, raw)
			if err != nil {
				return mcp.UpdateBriefOutput{}, fmt.Errorf("toned: invalid remind_at timestamp %q: %w", raw, err)
			}
		}
		utc := parsed.UTC()
		remindAt = &utc
	}

	updated, err := h.pgStore.UpdateBriefFollowup(ctx, tenantID, briefID, store.BriefFollowupInput{
		ActorID:      "ds-bot",
		ActorName:    "协同助理",
		Status:       strings.TrimSpace(in.Status),
		OutcomeTag:   strings.TrimSpace(in.OutcomeTag),
		Intent:       strings.TrimSpace(in.Intent),
		Note:         strings.TrimSpace(in.Note),
		RemindAt:     remindAt,
		AutoCallback: in.AutoCallback,
		Resolve:      in.Resolve,
	})
	if err != nil {
		return mcp.UpdateBriefOutput{}, err
	}

	out := mcp.UpdateBriefOutput{
		BriefID:      updated.ID,
		Status:       updated.Status,
		OutcomeTag:   updated.OutcomeTag,
		LatestNote:   updated.LatestNote,
		AutoCallback: updated.AutoCallback,
		Resolved:     updated.Status == "resolved" || updated.ResolvedAt != nil,
	}
	if updated.RemindAt != nil {
		out.RemindAt = updated.RemindAt.UTC().Format(time.RFC3339)
	}
	return out, nil
}

func (h *toneCallHub) GetCall(ctx context.Context, tenantID string, in mcp.GetCallInput) (mcp.GetCallOutput, error) {
	if h == nil || h.pgStore == nil {
		return mcp.GetCallOutput{}, errors.New("toned: postgres store unavailable")
	}
	entryByID := loadEntryIndex(ctx, h.pgStore, tenantID)
	callID := strings.TrimSpace(in.CallID)

	if callID != "" {
		c, err := h.pgStore.GetCallByAnyID(ctx, tenantID, callID)
		if err != nil {
			return mcp.GetCallOutput{}, err
		}
		utts, uErr := h.pgStore.ListUtterances(ctx, tenantID, c.ID)
		if uErr != nil && h.logger != nil {
			h.logger.Warn("list call utterances failed", slog.String("call_id", c.ID), slog.Any("err", uErr))
		}
		recs, rErr := h.pgStore.ListRecords(ctx, tenantID, c.ID)
		if rErr != nil && h.logger != nil {
			h.logger.Warn("list call records failed", slog.String("call_id", c.ID), slog.Any("err", rErr))
		}
		briefs, bErr := h.pgStore.ListBriefsFiltered(ctx, tenantID, store.BriefFilter{
			CallID: c.ID,
			Limit:  1,
		})
		if bErr != nil && h.logger != nil {
			h.logger.Warn("list call briefs failed", slog.String("call_id", c.ID), slog.Any("err", bErr))
		}

		custName, phone := resolveCustomerInfo(c, entryByID)
		detail := &mcp.CallDetail{
			CallID:       c.ID,
			EntryID:      c.EntryID,
			BatchID:      c.BatchID,
			Direction:    c.Direction,
			Caller:       c.Caller,
			Callee:       c.Callee,
			CustomerName: custName,
			Phone:        phone,
			Status:       c.Status,
			Resolution:   c.Resolution,
			DurationSec:  c.DurationSec,
			Summary:      c.Summary,
			SealHash:     c.SealHash,
			Utterances:   make([]mcp.CallUtterance, 0, len(utts)),
		}
		if c.StartedAt != nil {
			detail.StartedAt = c.StartedAt.UTC().Format(time.RFC3339)
		}
		if c.EndedAt != nil {
			detail.EndedAt = c.EndedAt.UTC().Format(time.RFC3339)
		}
		if len(briefs) > 0 {
			detail.BriefID = briefs[0].ID
		}
		if len(recs) > 0 {
			latest := recs[len(recs)-1]
			detail.RecordID = latest.ID
			if len(latest.Data) > 0 {
				fields := map[string]any{}
				if jErr := json.Unmarshal(latest.Data, &fields); jErr == nil && len(fields) > 0 {
					detail.Fields = fields
				}
			}
		}
		for _, u := range utts {
			detail.Utterances = append(detail.Utterances, mcp.CallUtterance{
				Seq:         u.Seq,
				Channel:     int(u.Channel),
				Speaker:     u.Speaker,
				StartMS:     u.StartMS,
				EndMS:       u.EndMS,
				Text:        u.Text,
				Interrupted: u.Interrupted,
			})
		}
		return mcp.GetCallOutput{Call: detail}, nil
	}

	limit := in.Limit
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	calls, err := h.pgStore.ListCalls(ctx, tenantID, store.CallFilter{Limit: limit})
	if err != nil {
		return mcp.GetCallOutput{}, err
	}
	summaries := make([]mcp.CallSummary, 0, len(calls))
	for _, c := range calls {
		custName, phone := resolveCustomerInfo(c, entryByID)
		s := mcp.CallSummary{
			CallID:       c.ID,
			EntryID:      c.EntryID,
			BatchID:      c.BatchID,
			Direction:    c.Direction,
			Caller:       c.Caller,
			Callee:       c.Callee,
			CustomerName: custName,
			Phone:        phone,
			Status:       c.Status,
			Resolution:   c.Resolution,
			DurationSec:  c.DurationSec,
			Summary:      c.Summary,
		}
		if c.StartedAt != nil {
			s.StartedAt = c.StartedAt.UTC().Format(time.RFC3339)
		}
		if c.EndedAt != nil {
			s.EndedAt = c.EndedAt.UTC().Format(time.RFC3339)
		}
		summaries = append(summaries, s)
	}
	return mcp.GetCallOutput{Calls: summaries}, nil
}

func (h *toneCallHub) SteerCall(ctx context.Context, tenantID string, in mcp.SteerCallInput) (mcp.SteerCallOutput, error) {
	if h == nil || h.mediaWS == nil {
		return mcp.SteerCallOutput{}, errors.New("toned: media websocket server unavailable")
	}
	callID := strings.TrimSpace(in.CallID)
	directive := strings.TrimSpace(in.Directive)
	if callID == "" || directive == "" {
		return mcp.SteerCallOutput{}, errors.New("toned: call_id and directive are required")
	}
	if err := h.mediaWS.SteerCall(ctx, tenantID, callID, directive, in.SpeakNow); err != nil {
		return mcp.SteerCallOutput{}, err
	}
	if h.hub != nil {
		h.hub.EmitCallSteered(tenantID, callID, directive, in.SpeakNow)
	}
	h.writeCallAudit(ctx, tenantID, "call.steer", callID, map[string]any{
		"directive": directive,
		"speak_now": in.SpeakNow,
	})
	return mcp.SteerCallOutput{
		CallID:   callID,
		Applied:  true,
		SpeakNow: in.SpeakNow,
		Status:   "applied",
	}, nil
}

func (h *toneCallHub) TransferCall(ctx context.Context, tenantID string, in mcp.TransferCallInput) (mcp.TransferCallOutput, error) {
	if h == nil || h.mediaWS == nil {
		return mcp.TransferCallOutput{}, errors.New("toned: media websocket server unavailable")
	}
	callID := strings.TrimSpace(in.CallID)
	mode := strings.ToLower(strings.TrimSpace(in.Mode))
	target := strings.TrimSpace(in.Target)
	reason := strings.TrimSpace(in.Reason)

	if callID == "" {
		return mcp.TransferCallOutput{}, errors.New("toned: call_id is required")
	}
	if mode != mcp.TransferModeSeat && mode != mcp.TransferModeDutyPhone {
		return mcp.TransferCallOutput{}, mcp.ErrInvalidTransferMode
	}
	if !h.mediaWS.HasActiveCall(tenantID, callID) {
		return mcp.TransferCallOutput{}, fmt.Errorf("%w: %s", errCallNotActive, callID)
	}

	// Resolve both the canonical DB call ID (UUIDv7) and real FreeSWITCH channel UUID (e.g. inbound UUIDv4).
	canonicalCallID := callID
	switchUUID := ""
	if resolved, ok := h.mediaWS.ResolveSwitchUUID(tenantID, callID); ok && strings.TrimSpace(resolved) != "" {
		switchUUID = strings.TrimSpace(resolved)
	}
	var dbCall store.Call
	var hasDBCall bool
	if h.pgStore != nil {
		if c, cErr := h.pgStore.GetCallByAnyID(ctx, tenantID, callID); cErr == nil {
			dbCall = c
			hasDBCall = true
			if strings.TrimSpace(c.ID) != "" {
				canonicalCallID = strings.TrimSpace(c.ID)
			}
			if switchUUID == "" && strings.TrimSpace(c.ExtCallID) != "" {
				switchUUID = strings.TrimSpace(c.ExtCallID)
			}
		}
	}
	if switchUUID == "" {
		switchUUID = callID
	}

	// Enforce duty-phone whitelist BEFORE disconnecting AI to prevent toll-fraud to arbitrary external numbers.
	if mode == mcp.TransferModeDutyPhone {
		if target == "" {
			return mcp.TransferCallOutput{}, errors.New("toned: target phone is required for duty_phone transfer")
		}
		if h.pgStore == nil {
			return mcp.TransferCallOutput{}, errors.New("toned: postgres store required to validate duty phone")
		}
		allowed, err := h.pgStore.IsDutyPhoneAllowed(ctx, tenantID, target)
		if err != nil {
			return mcp.TransferCallOutput{}, fmt.Errorf("toned: validate duty phone: %w", err)
		}
		if !allowed {
			h.writeCallAudit(ctx, tenantID, "call.transfer.denied", canonicalCallID, map[string]any{
				"mode":   mode,
				"target": target,
				"reason": "duty_phone_not_in_whitelist",
			})
			return mcp.TransferCallOutput{}, errDutyPhoneForbidden
		}
	}

	// 1. Sever active AI voice session (<35ms) using the real FreeSWITCH channel UUID.
	if h.bridge != nil {
		if dErr := h.bridge.DisconnectAI(switchUUID); dErr != nil && h.logger != nil {
			h.logger.Warn("disconnect ai during transfer failed", slog.String("call_id", canonicalCallID), slog.String("switch_uuid", switchUUID), slog.Any("err", dErr))
		}
	}

	// 2. Mark call resolution as human_takeover and build handoff summary using canonical DB call ID.
	summary := reason
	if h.pgStore != nil {
		if hasDBCall {
			if strings.TrimSpace(dbCall.Summary) != "" && summary != "" {
				summary = reason + " | " + strings.TrimSpace(dbCall.Summary)
			} else if strings.TrimSpace(dbCall.Summary) != "" {
				summary = strings.TrimSpace(dbCall.Summary)
			}
		}
		if sErr := h.pgStore.SettleOutboundCall(ctx, tenantID, canonicalCallID, "active", "human_takeover"); sErr != nil && !errors.Is(sErr, store.ErrNotFound) && h.logger != nil {
			h.logger.Warn("mark human_takeover failed", slog.String("call_id", canonicalCallID), slog.Any("err", sErr))
		}
	}

	// 3. Broadcast handoff card to /workspace/phone with canonical DB call ID.
	if h.hub != nil {
		h.hub.EmitCallTransfer(tenantID, canonicalCallID, mode, target, reason, summary)
	}

	// 4. Execute seat bridge / slide-claim broadcast or duty_phone overflow using FreeSWITCH channel UUID.
	status := "ringing_seats"
	transferred := true
	switch mode {
	case mcp.TransferModeSeat:
		if target != "" {
			if h.bridge == nil {
				return mcp.TransferCallOutput{}, errors.New("toned: media bridge unavailable for seat transfer")
			}
			if bErr := h.bridge.BridgeCall(ctx, tenantID, switchUUID, target); bErr != nil {
				h.writeCallAudit(ctx, tenantID, "call.transfer", canonicalCallID, map[string]any{
					"mode":   mode,
					"target": target,
					"reason": reason,
					"status": "bridge_failed",
					"error":  bErr.Error(),
				})
				return mcp.TransferCallOutput{}, bErr
			}
			status = "bridged"
		}
	case mcp.TransferModeDutyPhone:
		if h.bridge == nil {
			return mcp.TransferCallOutput{}, errors.New("toned: media bridge unavailable for duty_phone overflow")
		}
		res, oErr := h.bridge.OverflowCall(ctx, sip.OverflowRequest{
			TenantID:   tenantID,
			CallID:     canonicalCallID,
			LegAUUID:   switchUUID,
			DutyPhones: []string{target},
		})
		if oErr != nil {
			h.writeCallAudit(ctx, tenantID, "call.transfer", canonicalCallID, map[string]any{
				"mode":   mode,
				"target": target,
				"reason": reason,
				"status": "overflow_failed",
				"error":  oErr.Error(),
			})
			return mcp.TransferCallOutput{}, oErr
		}
		transferred = res.Bridged
		if res.Bridged {
			status = "overflow_bridged"
		} else {
			status = "overflow_dispatched"
		}
	}

	h.writeCallAudit(ctx, tenantID, "call.transfer", canonicalCallID, map[string]any{
		"mode":        mode,
		"target":      target,
		"reason":      reason,
		"status":      status,
		"transferred": transferred,
	})
	return mcp.TransferCallOutput{
		CallID:      canonicalCallID,
		Mode:        mode,
		Target:      target,
		Status:      status,
		Transferred: transferred,
	}, nil
}

func (h *toneCallHub) writeCallAudit(ctx context.Context, tenantID, action, callID string, detail map[string]any) {
	if h == nil || h.pgStore == nil {
		return
	}
	raw, err := json.Marshal(detail)
	if err != nil {
		return
	}
	if aErr := h.pgStore.AppendAudit(ctx, tenantID, store.AuditEntry{
		ActorID:    "ds-bot",
		ActorRole:  "bot",
		AuthFactor: "mcp",
		Action:     action,
		TargetKind: "call",
		TargetID:   callID,
		Detail:     raw,
	}); aErr != nil && h.logger != nil {
		h.logger.Warn("append call audit failed",
			slog.String("action", action),
			slog.String("call_id", callID),
			slog.Any("err", aErr),
		)
	}
}

// recoverQueuedCalls scans active tenants for stranded queued outbound calls on startup
// and submits them into DialPool for crash-safe continuation.
func recoverQueuedCalls(ctx context.Context, pgSt *store.Store, pool *trunk.DialPool, logger *slog.Logger) (int, error) {
	if pgSt == nil || pool == nil {
		return 0, nil
	}
	tenants, err := pgSt.QueuedCallTenants(ctx)
	if err != nil {
		return 0, fmt.Errorf("toned: query queued call tenants: %w", err)
	}
	recovered := 0
	for _, tid := range tenants {
		if ctx.Err() != nil {
			return recovered, ctx.Err()
		}
		for {
			items, cErr := pgSt.ClaimQueuedCalls(ctx, tid, 50)
			if cErr != nil {
				return recovered, fmt.Errorf("toned: claim queued calls for %s: %w", tid, cErr)
			}
			if len(items) == 0 {
				break
			}
			deptsByID := loadDeptIndex(ctx, pgSt, tid)
			for _, it := range items {
				maxRetries, retryDelaySec := loadRouteRetryPolicy(ctx, pgSt, tid, it.RouteID)
				deptMaxOut := 0
				if d, ok := deptsByID[strings.TrimSpace(it.DeptID)]; ok {
					deptMaxOut = d.MaxOutbound
				}
				task := dialTaskFromQueuedItem(it, maxRetries, retryDelaySec, deptMaxOut)
				if sErr := pool.Submit(ctx, task); sErr != nil {
					if logger != nil {
						logger.Warn("submit recovered queued call failed",
							slog.String("tenant_id", tid),
							slog.String("call_id", it.CallID),
							slog.Any("err", sErr),
						)
					}
					return recovered, sErr
				}
				recovered++
			}
		}
	}
	if recovered > 0 && logger != nil {
		logger.Info("recovered stranded queued outbound calls", slog.Int("count", recovered))
	}
	return recovered, nil
}

func dialTaskFromQueuedItem(it store.QueuedCallItem, maxRetries, retryDelaySec, deptMaxOutbound int) trunk.DialTask {
	if maxRetries < 0 {
		maxRetries = 2
	}
	if retryDelaySec <= 0 {
		retryDelaySec = 900
	}
	attemptNo := it.AttemptNo
	if attemptNo <= 0 {
		attemptNo = 1
	}
	vars, custName := extractMetaVariables(it.Meta)
	deptID := strings.TrimSpace(it.DeptID)
	if deptID == "" && vars["dept_id"] != "" {
		deptID = strings.TrimSpace(vars["dept_id"])
	}
	queueKey := strings.TrimSpace(it.QueueKey)
	if queueKey == "" && deptID != "" {
		queueKey = "dept:" + deptID
	}
	return trunk.DialTask{
		TenantID:        strings.TrimSpace(it.TenantID),
		BatchID:         strings.TrimSpace(it.BatchID),
		CallID:          strings.TrimSpace(it.CallID),
		RouteID:         strings.TrimSpace(it.RouteID),
		TrunkID:         strings.TrimSpace(it.TrunkID),
		EntryID:         strings.TrimSpace(it.EntryID),
		DeptID:          deptID,
		QueueKey:        queueKey,
		Priority:        it.Priority,
		DeptMaxOutbound: deptMaxOutbound,
		Phone:           strings.TrimSpace(it.Callee),
		Name:            custName,
		AttemptNo:       attemptNo,
		MaxRetries:      maxRetries,
		RetryDelaySec:   retryDelaySec,
		Variables:       vars,
	}
}

func loadRouteRetryPolicy(ctx context.Context, pgSt *store.Store, tenantID, routeRef string) (int, int) {
	const (
		defaultMaxRetries    = 2
		defaultRetryDelaySec = 900
	)
	ref := strings.TrimSpace(routeRef)
	if pgSt == nil || ref == "" {
		return defaultMaxRetries, defaultRetryDelaySec
	}
	if rt, err := pgSt.GetRoute(ctx, tenantID, ref); err == nil {
		maxRetries := rt.MaxRetries
		if maxRetries < 0 {
			maxRetries = 0
		}
		if maxRetries > 5 {
			maxRetries = 5
		}
		retryDelaySec := rt.RetryDelaySec
		if retryDelaySec <= 0 {
			retryDelaySec = defaultRetryDelaySec
		}
		return maxRetries, retryDelaySec
	}
	maxRetries := defaultMaxRetries
	retryDelaySec := defaultRetryDelaySec
	if err := pgSt.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		var mr, rd int
		if qErr := tx.QueryRow(ctx, `
			SELECT max_retries, retry_delay_sec
			FROM routes
			WHERE tenant_id = $1 AND (id = $2 OR code = $2 OR did = $2)
			LIMIT 1
		`, strings.TrimSpace(tenantID), ref).Scan(&mr, &rd); qErr != nil {
			return qErr
		}
		if mr >= 0 {
			maxRetries = mr
		}
		if rd > 0 {
			retryDelaySec = rd
		}
		return nil
	}); err != nil {
		return defaultMaxRetries, defaultRetryDelaySec
	}
	return maxRetries, retryDelaySec
}

func extractMetaVariables(raw json.RawMessage) (map[string]string, string) {
	if len(raw) == 0 {
		return nil, ""
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil || len(m) == 0 {
		return nil, ""
	}
	out := map[string]string{}
	if sub, ok := m["variables"].(map[string]any); ok {
		for k, v := range sub {
			if s := stringifyAny(v); s != "" {
				out[k] = s
			}
		}
	}
	if reason := stringifyAny(m["callback_reason"]); reason != "" && out["callback_reason"] == "" {
		out["callback_reason"] = reason
	}
	if briefID := stringifyAny(m["brief_id"]); briefID != "" && out["brief_id"] == "" {
		out["brief_id"] = briefID
	}
	custName := firstNonEmpty(stringifyAny(m["customer_name"]), stringifyAny(m["target_name"]))
	if len(out) == 0 {
		return nil, custName
	}
	return out, custName
}

// originateWithMedia originates an outbound call leg via ESL with api_on_answer
// uuid_audio_stream parameters attached so answered legs automatically connect to /internal/media/ws.
func originateWithMedia(
	ctx context.Context,
	esl *sip.ESLClient,
	pgSt *store.Store,
	vault *seal.Vault,
	table *sip.TrunkTable,
	mediaWSBaseURL string,
	mediaToken string,
	task trunk.DialTask,
	routePattern string,
	routeDID string,
	snap sip.TrunkSnapshot,
	trMeta store.Trunk,
	hasSnap bool,
	logger *slog.Logger,
) error {
	tid := strings.TrimSpace(task.TenantID)
	if tid == "" {
		tid = tenant.LocalID
	}
	wsBaseURL := resolveInternalMediaWSURL(mediaWSBaseURL)
	routeRef := firstNonEmpty(task.RouteID, routePattern)

	if !hasSnap {
		if pgSt != nil {
			if ten, err := pgSt.GetTenant(ctx, tid); err == nil && !ten.AllowGlobalFallback {
				return errors.New("toned: no enabled tenant trunk and global fallback disabled")
			}
		}
		params := sip.MediaStreamParams{
			CallID:    task.CallID,
			TenantID:  tid,
			Direction: sip.DefaultMediaDirection,
			Caller:    strings.TrimSpace(routeDID),
			Callee:    task.Phone,
			RouteID:   routeRef,
			TrunkID:   firstNonEmpty(task.TrunkID, sanitizeCode(routeRef)),
			EntryID:   task.EntryID,
			BatchID:   task.BatchID,
			DeptID:    task.DeptID,
			Token:     mediaToken,
		}
		vars := sip.BuildOutboundDialVars(map[string]string{
			"ignore_early_media": "true",
		}, wsBaseURL, params)
		_, err := esl.Originate(ctx, vars, "sofia/gateway/default/"+task.Phone, "&park()")
		return err
	}

	callerID := strings.TrimSpace(routeDID)
	if callerID == "" || !sip.ValidateCallerID(snap.Callers, callerID) {
		if len(snap.Callers) > 0 {
			callerID = snap.Callers[0]
		} else {
			callerID = ""
		}
	}

	params := sip.MediaStreamParams{
		CallID:    task.CallID,
		TenantID:  tid,
		Direction: sip.DefaultMediaDirection,
		Caller:    callerID,
		Callee:    task.Phone,
		RouteID:   routeRef,
		TrunkID:   snap.TrunkID,
		EntryID:   task.EntryID,
		BatchID:   task.BatchID,
		DeptID:    task.DeptID,
		Token:     mediaToken,
	}

	dialWithSecret := func(secret []byte) error {
		legVars, dialTarget, bErr := table.BuildOutboundLeg(snap, task.Phone, callerID, secret)
		if bErr != nil {
			return bErr
		}
		legVars["ignore_early_media"] = "true"
		vars := sip.BuildOutboundDialVars(legVars, wsBaseURL, params)
		_, oErr := esl.Originate(ctx, vars, dialTarget, "&park()")
		if oErr != nil && logger != nil {
			logger.Warn("outbound dynamic originate failed",
				slog.String("call_id", task.CallID),
				slog.String("target", sip.RedactESLCommand(dialTarget)),
				slog.Any("vars", sip.RedactDialVars(vars)),
				slog.String("err", sip.RedactESLCommand(oErr.Error())),
			)
		}
		return oErr
	}

	if !trMeta.HasSecret || strings.TrimSpace(snap.AuthUser) == "" {
		return dialWithSecret(nil)
	}
	if pgSt == nil || vault == nil {
		return seal.ErrVaultKeyMissing
	}

	var (
		secretEnc []byte
		dekWrap   []byte
		managedBy = strings.TrimSpace(trMeta.ManagedBy)
	)
	if strings.EqualFold(strings.TrimSpace(snap.Mode), "reverse_reg") {
		regCred, rErr := pgSt.ResolveSIPRegistration(ctx, snap.AuthUser)
		if rErr != nil {
			return fmt.Errorf("resolve reverse_reg trunk secret: %w", rErr)
		}
		secretEnc = regCred.SecretEnc
		dekWrap = regCred.DEKWrap
		if regCred.ManagedBy != "" {
			managedBy = regCred.ManagedBy
		}
	} else {
		_, _, enc, _, rErr := pgSt.ResolveSIPTrunk(ctx, snap.AuthUser)
		if rErr != nil {
			return fmt.Errorf("resolve sip trunk secret: %w", rErr)
		}
		secretEnc = enc
		wrap, wErr := pgSt.GetTenantDEKWrap(ctx, tid)
		if wErr != nil {
			return fmt.Errorf("resolve tenant dek_wrap for trunk: %w", wErr)
		}
		dekWrap = wrap
	}
	if managedBy == "" {
		managedBy = "tenant"
	}
	return vault.BorrowSecret(dekWrap, seal.CredAAD{
		TenantID:  tid,
		Kind:      "trunk",
		ManagedBy: managedBy,
		RecordID:  snap.TrunkID,
	}, secretEnc, dialWithSecret)
}

type trunkLeaseGate interface {
	ReserveOutbound(ctx context.Context, trunkID, routeID, callID, callee string, quota trunk.TrunkQuota, now time.Time) (trunk.Decision, error)
	ReleaseCall(ctx context.Context, trunkID, callID string) error
}

type dialPoolDeps struct {
	PGStore        *store.Store
	KV             api.KVStore
	Vault          *seal.Vault
	TrunkTable     *sip.TrunkTable
	TrunkGate      *trunk.RedisGate
	leaseGate      trunkLeaseGate
	MediaBridge    *toneMediaBridge
	Metrics        *toneMetrics
	MediaWSBaseURL string
	MediaToken     string
	Logger         *slog.Logger
}

func newRuntimeDialPool(deps dialPoolDeps) *trunk.DialPool {
	var gate trunkLeaseGate
	if deps.leaseGate != nil {
		gate = deps.leaseGate
	} else if deps.TrunkGate != nil {
		gate = deps.TrunkGate
	}
	var reservedTrunks sync.Map
	return trunk.NewDialPool(trunk.DialPoolConfig{
		Workers:     8,
		QueueCap:    1024,
		BaseBackoff: 120 * time.Millisecond,
		MaxBackoff:  1000 * time.Millisecond,
	}, trunk.DialHooks{
		IsDiskLow: func() bool {
			if deps.Metrics == nil {
				return false
			}
			low, _, _ := deps.Metrics.CheckDiskLowSpace()
			return low
		},
		IsBatchAborted: func(ctx context.Context, tenantID, batchID string) (bool, error) {
			if deps.KV == nil || strings.TrimSpace(batchID) == "" {
				return false, nil
			}
			key := "tone:batch_abort:" + strings.TrimSpace(tenantID) + ":" + strings.TrimSpace(batchID)
			val, ok, err := deps.KV.Get(ctx, key)
			if err != nil {
				return false, err
			}
			return ok && strings.TrimSpace(val) != "", nil
		},
		IsOptOut: func(ctx context.Context, tenantID, entryID, phone string) (bool, error) {
			if deps.PGStore == nil {
				return false, nil
			}
			query := strings.TrimSpace(phone)
			entries, err := deps.PGStore.FindEntries(ctx, tenantID, store.EntryQuery{
				Query: query,
				Limit: 10,
			})
			if err != nil {
				return false, err
			}
			targetDigits := digitsOnly(phone)
			for _, ent := range entries {
				if (entryID != "" && ent.ID == entryID) || (targetDigits != "" && digitsOnly(ent.Phone) == targetDigits) {
					if ent.OptOut {
						return true, nil
					}
				}
			}
			return false, nil
		},
		Reserve: func(ctx context.Context, task trunk.DialTask) (trunk.Decision, error) {
			if gate == nil {
				return trunk.Decision{Allowed: true}, nil
			}
			snap, trMeta, hasSnap := resolveOutboundTrunk(ctx, deps.PGStore, deps.TrunkTable, task.TenantID, task.TrunkID)
			gateTrunkID := firstNonEmpty(task.TrunkID, sanitizeCode(task.RouteID))
			if hasSnap {
				gateTrunkID = snap.TrunkID
			}
			quota := trunk.TrunkQuota{
				MaxLines:       30,
				MaxTrunkCPS:    10,
				MaxNumberCPS:   1,
				MaxAttempts24h: 3,
			}
			if hasSnap && trMeta.MaxLines > 0 {
				quota.MaxLines = trMeta.MaxLines
			}
			if hasSnap && trMeta.InboundResv > 0 {
				quota.InboundResv = trMeta.InboundResv
			}
			if hasSnap && trMeta.CPSLimit > 0 {
				quota.MaxTrunkCPS = trMeta.CPSLimit
			}
			if hasSnap && trMeta.RetryCap24h > 0 {
				quota.MaxAttempts24h = trMeta.RetryCap24h
			}
			routeKey := firstNonEmpty(task.RouteID, "default")
			dec, rErr := gate.ReserveOutbound(ctx, gateTrunkID, routeKey, task.CallID, task.Phone, quota, time.Now())
			if rErr == nil && dec.Allowed && strings.TrimSpace(task.CallID) != "" {
				reservedTrunks.Store(task.CallID, gateTrunkID)
			}
			return dec, rErr
		},
		Release: func(ctx context.Context, trunkID, callID string) error {
			if gate == nil {
				return nil
			}
			effectiveTrunkID := strings.TrimSpace(trunkID)
			if val, ok := reservedTrunks.LoadAndDelete(callID); ok {
				if resolved, ok := val.(string); ok && strings.TrimSpace(resolved) != "" {
					effectiveTrunkID = strings.TrimSpace(resolved)
				}
			}
			if effectiveTrunkID == "" {
				return nil
			}
			return gate.ReleaseCall(ctx, effectiveTrunkID, callID)
		},
		Originate: func(ctx context.Context, task trunk.DialTask) error {
			if deps.MediaBridge == nil {
				return errors.New("toned: media bridge unavailable for outbound call")
			}
			activeESL := deps.MediaBridge.activeESL()
			if activeESL == nil {
				return errors.New("toned: esl disconnected for outbound call")
			}
			var route store.Route
			if deps.PGStore != nil && strings.TrimSpace(task.RouteID) != "" {
				if rtRow, rErr := deps.PGStore.GetRoute(ctx, task.TenantID, task.RouteID); rErr == nil {
					route = rtRow
				}
			}
			reqTrunkID := firstNonEmpty(task.TrunkID, route.TrunkID)
			snap, trMeta, hasSnap := resolveOutboundTrunk(ctx, deps.PGStore, deps.TrunkTable, task.TenantID, reqTrunkID)
			return originateWithMedia(
				ctx,
				activeESL,
				deps.PGStore,
				deps.Vault,
				deps.TrunkTable,
				deps.MediaWSBaseURL,
				deps.MediaToken,
				task,
				firstNonEmpty(task.RouteID, route.ID),
				route.DID,
				snap,
				trMeta,
				hasSnap,
				deps.Logger,
			)
		},
		OnSettled: func(ctx context.Context, task trunk.DialTask, status trunk.DialStatus, reason string) {
			if status != trunk.DialStatusOriginated && strings.TrimSpace(task.CallID) != "" {
				reservedTrunks.Delete(task.CallID)
			}
			if status == trunk.DialStatusOriginated || deps.PGStore == nil || strings.TrimSpace(task.CallID) == "" {
				return
			}
			dbStatus := "failed"
			dbResolution := "unanswered"
			if status == trunk.DialStatusCanceled {
				dbStatus = "canceled"
				dbResolution = "failed"
			}
			if sErr := deps.PGStore.SettleOutboundCall(ctx, task.TenantID, task.CallID, dbStatus, dbResolution); sErr != nil && !errors.Is(sErr, store.ErrNotFound) && deps.Logger != nil {
				deps.Logger.Warn("settle outbound call failed",
					slog.String("call_id", task.CallID),
					slog.String("status", dbStatus),
					slog.Any("err", sErr),
				)
			}
			if status == trunk.DialStatusCanceled {
				return
			}
			retryRes := scheduleUnansweredRetry(ctx, deps.PGStore, deps.KV, unansweredRetryInput{
				TenantID:       task.TenantID,
				CallID:         task.CallID,
				EntryID:        task.EntryID,
				BriefID:        task.Variables["brief_id"],
				BatchID:        task.BatchID,
				RouteID:        task.RouteID,
				TrunkID:        task.TrunkID,
				DeptID:         task.DeptID,
				Phone:          task.Phone,
				CustomerName:   task.Name,
				CallbackReason: task.Variables["callback_reason"],
				Reason:         strings.TrimSpace(reason),
				AttemptNo:      task.AttemptNo,
				MaxRetries:     task.MaxRetries,
				RetryDelaySec:  task.RetryDelaySec,
			}, time.Now(), deps.Logger)
			briefID := retryRes.BriefID
			autoScheduledAt := retryRes.AutoScheduledAt
			resolvedEntryID := firstNonEmpty(retryRes.EntryID, task.EntryID)
			resolvedDeptID := firstNonEmpty(retryRes.DeptID, task.DeptID)
			tagRes, replacedTags := applyUnansweredSignalTags(
				ctx,
				deps.PGStore,
				task.TenantID,
				task.CallID,
				resolvedEntryID,
				resolvedDeptID,
				retryRes.AttemptNo,
				retryRes.Exhausted,
				deps.Logger,
			)
			if autoScheduledAt == "" && retryRes.Exhausted && !retryRes.OptedOut && !retryRes.BatchAborted {
				briefID = escalateExhaustedUnanswered(
					ctx,
					deps.PGStore,
					task.TenantID,
					task.CallID,
					firstNonEmpty(retryRes.BatchID, task.BatchID),
					briefID,
					firstNonEmpty(retryRes.RouteID, task.RouteID),
					resolvedDeptID,
					firstNonEmpty(retryRes.Phone, task.Phone),
					firstNonEmpty(retryRes.CustomerName, task.Name),
					firstNonEmpty(retryRes.CallbackReason, task.Variables["callback_reason"]),
					retryRes.AttemptNo,
					retryRes.MaxRetries,
					tagRes,
					replacedTags,
					deps.Logger,
				)
			}
			evPayload, mErr := json.Marshal(outbox.CallCompletedEvent{
				CallID:          task.CallID,
				EntryID:         resolvedEntryID,
				BriefID:         briefID,
				BatchID:         task.BatchID,
				Direction:       "outbound",
				Phone:           task.Phone,
				CustomerName:    task.Name,
				DurationSec:     0,
				Resolution:      dbResolution,
				Summary:         strings.TrimSpace(reason),
				AutoScheduledAt: autoScheduledAt,
				CurrentTags:     tagRes.CurrentTags,
				AddedTags:       tagRes.AddedTags,
				ReplacedTags:    replacedTags,
				CandidateTags:   tagRes.CandidateTags,
			})
			if mErr != nil {
				return
			}
			if eErr := deps.PGStore.EnqueueCallCompleted(ctx, task.TenantID, task.CallID, evPayload); eErr != nil && deps.Logger != nil {
				deps.Logger.Warn("enqueue outbound call_completed failed",
					slog.String("call_id", task.CallID),
					slog.Any("err", eErr),
				)
			}
		},
	})
}

type callQueuePayload struct {
	RoutePattern   string                  `json:"route_pattern"`
	IdempotencyKey string                  `json:"idempotency_key"`
	CallID         string                  `json:"call_id"`
	BatchID        string                  `json:"batch_id"`
	TrunkID        string                  `json:"trunk_id"`
	RouteID        string                  `json:"route_id"`
	DeptID         string                  `json:"dept_id"`
	QueueKey       string                  `json:"queue_key"`
	Priority       int                     `json:"priority"`
	AttemptNo      int                     `json:"attempt_no"`
	Targets        []callQueueTargetRecord `json:"targets"`
}

type callQueueTargetRecord struct {
	CallID    string         `json:"call_id"`
	EntryID   string         `json:"entry_id"`
	BriefID   string         `json:"brief_id"`
	DeptID    string         `json:"dept_id"`
	QueueKey  string         `json:"queue_key"`
	Priority  int            `json:"priority"`
	Name      string         `json:"name"`
	Phone     string         `json:"phone"`
	AttemptNo int            `json:"attempt_no"`
	Variables map[string]any `json:"variables"`
}

func enqueueCallQueueIntoDialPool(ctx context.Context, rec outbox.Record, pgSt *store.Store, pool *trunk.DialPool, metrics *toneMetrics, logger *slog.Logger) error {
	if metrics != nil {
		if low, freeB, ratio := metrics.CheckDiskLowSpace(); low {
			if logger != nil {
				logger.Warn("disk low-space guard rejecting bulk outbound batch",
					slog.Uint64("free_bytes", freeB),
					slog.Float64("free_pct", ratio*100.0),
					slog.String("outbox_id", rec.ID),
				)
			}
			return errors.New("toned: bulk outbound paused due to low disk space")
		}
	}
	if pool == nil {
		return errors.New("toned: dial pool not initialized")
	}

	var batch callQueuePayload
	if err := json.Unmarshal(rec.Payload, &batch); err != nil {
		return fmt.Errorf("decode call_queue payload: %w", err)
	}
	tid := strings.TrimSpace(rec.TenantID)
	if tid == "" {
		tid = tenant.LocalID
	}
	routeRef := firstNonEmpty(batch.RouteID, batch.RoutePattern)
	var route store.Route
	if pgSt != nil && routeRef != "" {
		if rtRow, rErr := pgSt.GetRoute(ctx, tid, routeRef); rErr == nil {
			route = rtRow
		}
	}
	maxRetries, retryDelaySec := loadRouteRetryPolicy(ctx, pgSt, tid, firstNonEmpty(route.ID, routeRef))
	deptsByID := loadDeptIndex(ctx, pgSt, tid)

	for idx, tgt := range batch.Targets {
		phone := strings.TrimSpace(tgt.Phone)
		if phone == "" {
			continue
		}
		callID := strings.TrimSpace(tgt.CallID)
		if callID == "" && idx == 0 && strings.TrimSpace(batch.CallID) != "" {
			callID = strings.TrimSpace(batch.CallID)
		}
		if callID == "" {
			if cidRaw, ok := tgt.Variables["call_id"].(string); ok && strings.TrimSpace(cidRaw) != "" {
				callID = strings.TrimSpace(cidRaw)
			}
		}
		if callID == "" {
			callID = fmt.Sprintf("%s_%d", rec.IdempotencyKey, idx+1)
		}

		reqTrunkID := firstNonEmpty(batch.TrunkID, route.TrunkID)
		if tidRaw, ok := tgt.Variables["trunk_id"].(string); ok && strings.TrimSpace(tidRaw) != "" {
			reqTrunkID = strings.TrimSpace(tidRaw)
		}
		entryID := strings.TrimSpace(tgt.EntryID)
		if entryID == "" {
			if eidRaw, ok := tgt.Variables["entry_id"].(string); ok {
				entryID = strings.TrimSpace(eidRaw)
			}
		}
		batchID := strings.TrimSpace(batch.BatchID)
		if batchID == "" {
			if bidRaw, ok := tgt.Variables["batch_id"].(string); ok {
				batchID = strings.TrimSpace(bidRaw)
			}
		}

		strVars := make(map[string]string, len(tgt.Variables)+1)
		for k, v := range tgt.Variables {
			if s := stringifyAny(v); s != "" {
				strVars[k] = s
			}
		}
		if tgt.BriefID != "" && strVars["brief_id"] == "" {
			strVars["brief_id"] = strings.TrimSpace(tgt.BriefID)
		}

		attemptNo := tgt.AttemptNo
		if attemptNo <= 0 {
			attemptNo = batch.AttemptNo
		}
		if attemptNo <= 0 {
			if rawAttempt, ok := tgt.Variables["attempt_no"]; ok {
				if parsed, pErr := strconv.Atoi(stringifyAny(rawAttempt)); pErr == nil && parsed > 0 {
					attemptNo = parsed
				}
			}
		}
		if attemptNo <= 0 {
			attemptNo = 1
		}

		// Atomic CAS queued -> dialing before entering DialPool to prevent restart double-dialing
		// and update live dialing_count in admin batch telemetry.
		if pgSt != nil {
			claimed, cErr := pgSt.ClaimCallForDial(ctx, tid, callID)
			if cErr != nil {
				return fmt.Errorf("claim call %s for dial: %w", callID, cErr)
			}
			if !claimed {
				if logger != nil {
					logger.Info("skip call_queue target already claimed or canceled",
						slog.String("tenant_id", tid),
						slog.String("call_id", callID),
					)
				}
				continue
			}
		}

		deptID := firstNonEmpty(tgt.DeptID, batch.DeptID, route.DeptID, strVars["dept_id"])
		queueKey := firstNonEmpty(tgt.QueueKey, batch.QueueKey, strVars["queue_key"])
		if queueKey == "" {
			if deptID != "" {
				queueKey = "dept:" + deptID
			} else if batchID != "" {
				queueKey = "batch:" + batchID
			}
		}
		priority := tgt.Priority
		if priority <= 0 {
			priority = batch.Priority
		}
		if priority <= 0 && strVars["priority"] != "" {
			if parsed, pErr := strconv.Atoi(strVars["priority"]); pErr == nil && parsed > 0 {
				priority = parsed
			}
		}
		deptMaxOut := 0
		if deptID != "" {
			if d, ok := deptsByID[deptID]; ok {
				deptMaxOut = d.MaxOutbound
				if priority <= 0 && d.Priority > 0 {
					priority = d.Priority
				}
			}
		}

		task := trunk.DialTask{
			TenantID:        tid,
			BatchID:         batchID,
			CallID:          callID,
			RouteID:         routeRef,
			TrunkID:         reqTrunkID,
			EntryID:         entryID,
			DeptID:          deptID,
			QueueKey:        queueKey,
			Priority:        priority,
			DeptMaxOutbound: deptMaxOut,
			Phone:           phone,
			Name:            strings.TrimSpace(tgt.Name),
			AttemptNo:       attemptNo,
			MaxRetries:      maxRetries,
			RetryDelaySec:   retryDelaySec,
			Variables:       strVars,
		}
		if err := pool.Submit(ctx, task); err != nil {
			return fmt.Errorf("submit dial task %s: %w", callID, err)
		}
	}
	return nil
}

// settleUnansweredOutboundLeg settles an unanswered or failed outbound leg on ESL CHANNEL_HANGUP_COMPLETE,
// schedules an automatic retry brief when permitted by route policy, and enqueues TopicCallCompleted.
func settleUnansweredOutboundLeg(ctx context.Context, pgSt *store.Store, tenantID, callID string, ev *sip.Event, logger *slog.Logger) {
	if pgSt == nil || strings.TrimSpace(callID) == "" || ev == nil {
		return
	}
	tid := strings.TrimSpace(tenantID)
	if tid == "" {
		tid = tenant.LocalID
	}
	if sErr := pgSt.SettleOutboundCall(ctx, tid, callID, "failed", "unanswered"); sErr != nil && !errors.Is(sErr, store.ErrNotFound) && logger != nil {
		logger.Warn("settle unanswered outbound call failed",
			slog.String("call_id", callID),
			slog.Any("err", sErr),
		)
	}
	phone := firstNonEmpty(
		ev.Header("Caller-Destination-Number"),
		ev.Header("variable_dialed_user"),
		ev.Header("variable_sip_to_user"),
	)
	entryID := strings.TrimSpace(ev.Header("variable_tone_entry_id"))
	batchID := strings.TrimSpace(ev.Header("variable_tone_batch_id"))
	routeID := strings.TrimSpace(ev.Header("variable_tone_route_id"))
	trunkID := strings.TrimSpace(ev.Header("variable_tone_trunk_id"))
	deptID := strings.TrimSpace(ev.Header("variable_tone_dept_id"))
	cause := strings.TrimSpace(ev.Header("Hangup-Cause"))
	summary := "外呼未接通"
	if cause != "" {
		summary = "外呼未接通（" + cause + "）"
	}

	retryRes := scheduleUnansweredRetry(ctx, pgSt, nil, unansweredRetryInput{
		TenantID: tid,
		CallID:   callID,
		EntryID:  entryID,
		BatchID:  batchID,
		RouteID:  routeID,
		TrunkID:  trunkID,
		DeptID:   deptID,
		Phone:    phone,
		Reason:   summary,
	}, time.Now(), logger)
	briefID := retryRes.BriefID
	autoScheduledAt := retryRes.AutoScheduledAt
	resolvedEntryID := firstNonEmpty(retryRes.EntryID, entryID)
	resolvedDeptID := firstNonEmpty(retryRes.DeptID, deptID)
	tagRes, replacedTags := applyUnansweredSignalTags(
		ctx,
		pgSt,
		tid,
		callID,
		resolvedEntryID,
		resolvedDeptID,
		retryRes.AttemptNo,
		retryRes.Exhausted,
		logger,
	)
	if autoScheduledAt == "" && retryRes.Exhausted && !retryRes.OptedOut && !retryRes.BatchAborted {
		briefID = escalateExhaustedUnanswered(
			ctx,
			pgSt,
			tid,
			callID,
			firstNonEmpty(retryRes.BatchID, batchID),
			briefID,
			firstNonEmpty(retryRes.RouteID, routeID),
			resolvedDeptID,
			firstNonEmpty(retryRes.Phone, phone),
			retryRes.CustomerName,
			retryRes.CallbackReason,
			retryRes.AttemptNo,
			retryRes.MaxRetries,
			tagRes,
			replacedTags,
			logger,
		)
	}

	payload, mErr := json.Marshal(outbox.CallCompletedEvent{
		CallID:          callID,
		EntryID:         resolvedEntryID,
		BriefID:         briefID,
		BatchID:         batchID,
		Direction:       "outbound",
		Phone:           phone,
		DurationSec:     0,
		Resolution:      "unanswered",
		Summary:         summary,
		AutoScheduledAt: autoScheduledAt,
		CurrentTags:     tagRes.CurrentTags,
		AddedTags:       tagRes.AddedTags,
		ReplacedTags:    replacedTags,
		CandidateTags:   tagRes.CandidateTags,
	})
	if mErr != nil {
		return
	}
	if eErr := pgSt.EnqueueCallCompleted(ctx, tid, callID, payload); eErr != nil && logger != nil {
		logger.Warn("enqueue unanswered call_completed failed",
			slog.String("call_id", callID),
			slog.Any("err", eErr),
		)
	}
}

type unansweredRetryInput struct {
	TenantID       string
	CallID         string
	EntryID        string
	BriefID        string
	BatchID        string
	RouteID        string
	TrunkID        string
	DeptID         string
	Phone          string
	CustomerName   string
	CallbackReason string
	Reason         string
	AttemptNo      int
	MaxRetries     int
	RetryDelaySec  int
}

type unansweredRetryResult struct {
	EntryID         string
	BriefID         string
	AutoScheduledAt string
	BatchID         string
	RouteID         string
	DeptID          string
	Phone           string
	CustomerName    string
	CallbackReason  string
	AttemptNo       int
	MaxRetries      int
	Exhausted       bool
	BatchAborted    bool
	OptedOut        bool
}

func scheduleUnansweredRetry(ctx context.Context, pgSt *store.Store, kv api.KVStore, in unansweredRetryInput, now time.Time, logger *slog.Logger) unansweredRetryResult {
	res := unansweredRetryResult{
		BriefID:        strings.TrimSpace(in.BriefID),
		BatchID:        strings.TrimSpace(in.BatchID),
		RouteID:        strings.TrimSpace(in.RouteID),
		DeptID:         strings.TrimSpace(in.DeptID),
		Phone:          strings.TrimSpace(in.Phone),
		CustomerName:   strings.TrimSpace(in.CustomerName),
		CallbackReason: strings.TrimSpace(in.CallbackReason),
		AttemptNo:      in.AttemptNo,
		MaxRetries:     in.MaxRetries,
	}
	if pgSt == nil || strings.TrimSpace(in.CallID) == "" {
		return res
	}
	tid := strings.TrimSpace(in.TenantID)
	if tid == "" {
		tid = tenant.LocalID
	}
	cid := strings.TrimSpace(in.CallID)
	entryID := strings.TrimSpace(in.EntryID)
	briefID := res.BriefID
	batchID := res.BatchID
	routeID := res.RouteID
	trunkID := strings.TrimSpace(in.TrunkID)
	deptID := res.DeptID
	phone := res.Phone
	custName := res.CustomerName
	callbackReason := res.CallbackReason
	attemptNo := in.AttemptNo

	// Enrich missing fields and authoritative attempt_no from public.calls.
	var metaRaw string
	_ = pgSt.WithTx(ctx, tid, func(tx pgx.Tx) error {
		var (
			dbAttempt int
			dbRoute   string
			dbTrunk   string
			dbEntry   string
			dbBatch   string
			dbDept    string
			dbCallee  string
		)
		if qErr := tx.QueryRow(ctx, `
			SELECT COALESCE(attempt_no, 1), COALESCE(route_id, ''), COALESCE(trunk_id, ''),
			       COALESCE(entry_id, ''), COALESCE(batch_id, ''), COALESCE(dept_id, ''), callee, meta::text
			FROM calls
			WHERE tenant_id = $1 AND id = $2
			LIMIT 1
		`, tid, cid).Scan(&dbAttempt, &dbRoute, &dbTrunk, &dbEntry, &dbBatch, &dbDept, &dbCallee, &metaRaw); qErr != nil {
			return qErr
		}
		if attemptNo <= 0 && dbAttempt > 0 {
			attemptNo = dbAttempt
		}
		if routeID == "" {
			routeID = strings.TrimSpace(dbRoute)
		}
		if trunkID == "" {
			trunkID = strings.TrimSpace(dbTrunk)
		}
		if entryID == "" {
			entryID = strings.TrimSpace(dbEntry)
		}
		if batchID == "" {
			batchID = strings.TrimSpace(dbBatch)
		}
		if deptID == "" {
			deptID = strings.TrimSpace(dbDept)
		}
		if phone == "" {
			phone = strings.TrimSpace(dbCallee)
		}
		return nil
	})
	if metaRaw != "" {
		vars, metaName := extractMetaVariables(json.RawMessage(metaRaw))
		if briefID == "" && vars["brief_id"] != "" {
			briefID = strings.TrimSpace(vars["brief_id"])
		}
		if custName == "" && metaName != "" {
			custName = metaName
		}
		if callbackReason == "" && vars["callback_reason"] != "" {
			callbackReason = strings.TrimSpace(vars["callback_reason"])
		}
		if deptID == "" && vars["dept_id"] != "" {
			deptID = strings.TrimSpace(vars["dept_id"])
		}
	}
	if attemptNo <= 0 {
		attemptNo = 1
	}
	res.EntryID = entryID
	res.BriefID = briefID
	res.BatchID = batchID
	res.RouteID = routeID
	res.DeptID = deptID
	res.Phone = phone
	res.CustomerName = custName
	res.CallbackReason = callbackReason
	res.AttemptNo = attemptNo

	// Guard 1: Check batch abort in Redis KV or tenants.meta.
	if batchID != "" {
		if kv != nil {
			if val, ok, err := kv.Get(ctx, "tone:batch_abort:"+tid+":"+batchID); err == nil && ok && strings.TrimSpace(val) != "" {
				res.BatchAborted = true
				return res
			}
		}
		if isBatchAbortedInDB(ctx, pgSt, tid, batchID) {
			res.BatchAborted = true
			return res
		}
	}

	// Guard 2: Check opt_out on entry or phone.
	var entryTimezone string
	optedOut := false
	_ = pgSt.WithTx(ctx, tid, func(tx pgx.Tx) error {
		if entryID != "" {
			var oo bool
			var tz string
			if qErr := tx.QueryRow(ctx, `
				SELECT opt_out, COALESCE(timezone, '')
				FROM entries
				WHERE tenant_id = $1 AND id = $2
				LIMIT 1
			`, tid, entryID).Scan(&oo, &tz); qErr == nil {
				optedOut = oo
				entryTimezone = strings.TrimSpace(tz)
				return nil
			}
		}
		if phone != "" {
			digits := digitsOnly(phone)
			var oo bool
			var tz, eid string
			if qErr := tx.QueryRow(ctx, `
				SELECT id, opt_out, COALESCE(timezone, '')
				FROM entries
				WHERE tenant_id = $1
				  AND (phone = $2 OR regexp_replace(phone, '[^0-9]', '', 'g') = $3)
				ORDER BY updated_at DESC, id ASC
				LIMIT 1
			`, tid, phone, digits).Scan(&eid, &oo, &tz); qErr == nil {
				if entryID == "" {
					entryID = eid
					res.EntryID = eid
				}
				optedOut = oo
				entryTimezone = strings.TrimSpace(tz)
			}
		}
		return nil
	})
	if optedOut {
		res.OptedOut = true
		return res
	}

	// Guard 3: Check route retry policy.
	maxRetries := in.MaxRetries
	retryDelaySec := in.RetryDelaySec
	if maxRetries == 0 && retryDelaySec == 0 {
		maxRetries, retryDelaySec = loadRouteRetryPolicy(ctx, pgSt, tid, routeID)
	} else if retryDelaySec <= 0 {
		_, retryDelaySec = loadRouteRetryPolicy(ctx, pgSt, tid, routeID)
	}
	res.MaxRetries = maxRetries
	if maxRetries <= 0 || attemptNo > maxRetries {
		res.Exhausted = true
		return res
	}

	loc := loadRetryLocation(entryTimezone)
	quietHours := loadTrunkQuietHours(ctx, pgSt, tid, trunkID)
	if now.IsZero() {
		now = time.Now()
	}
	nextAt := deferOutOfQuietHours(now.Add(time.Duration(retryDelaySec)*time.Second), loc, quietHours)
	nextAtUTC := nextAt.UTC()
	nextAttempt := attemptNo + 1

	reason := strings.TrimSpace(in.Reason)
	if reason == "" {
		reason = "外呼未接通"
	}
	retryNote := fmt.Sprintf("未接通自动排期重呼（第 %d 次尝试，attempt_no=%d，原因：%s）", nextAttempt, nextAttempt, reason)
	retrySummary := fmt.Sprintf("%s；已按路由重呼策略预约第 %d 次自动回拨（attempt_no=%d）", reason, nextAttempt, nextAttempt)

	// Update existing brief if referenced or linked to this call, else create a new scheduled brief.
	if briefID == "" {
		if existing, bErr := pgSt.ListBriefsFiltered(ctx, tid, store.BriefFilter{CallID: cid, Limit: 1}); bErr == nil && len(existing) > 0 {
			briefID = existing[0].ID
		}
	}
	autoCB := true
	if briefID != "" {
		updated, uErr := pgSt.UpdateBriefFollowup(ctx, tid, briefID, store.BriefFollowupInput{
			ActorID:      "tone-retry",
			ActorName:    "自动重呼",
			Status:       "scheduled",
			OutcomeTag:   "unanswered",
			Note:         retryNote,
			RemindAt:     &nextAtUTC,
			AutoCallback: &autoCB,
		})
		if uErr == nil {
			res.BriefID = updated.ID
			res.AutoScheduledAt = nextAtUTC.Format(time.RFC3339)
			return res
		}
		if !errors.Is(uErr, store.ErrNotFound) {
			if logger != nil {
				logger.Warn("update retry brief failed", slog.String("call_id", cid), slog.String("brief_id", briefID), slog.Any("err", uErr))
			}
			res.BriefID = briefID
			return res
		}
	}

	newBriefID := "brf_retry_" + cid
	created, cErr := pgSt.CreateBrief(ctx, tid, store.Brief{
		ID:           newBriefID,
		CallID:       cid,
		EntryID:      entryID,
		DeptID:       deptID,
		Kind:         "postcall",
		Title:        "未接通自动重呼",
		Summary:      retrySummary,
		Level:        "info",
		Tags:         []string{"auto_retry", fmt.Sprintf("attempt:%d", nextAttempt)},
		Status:       "scheduled",
		OutcomeTag:   "unanswered",
		LatestNote:   retryNote,
		RemindAt:     &nextAtUTC,
		AutoCallback: true,
	})
	if cErr != nil {
		if logger != nil {
			logger.Warn("create retry brief failed", slog.String("call_id", cid), slog.Any("err", cErr))
		}
		res.BriefID = ""
		return res
	}
	res.BriefID = created.ID
	res.AutoScheduledAt = nextAtUTC.Format(time.RFC3339)
	return res
}

// escalateExhaustedUnanswered evaluates external IM escalation when an unanswered outbound call
// exhausts its retry budget, ensuring actionable callbacks notify supervisors while cold bulk batches
// under "actionable" policy do not spam IM.
func escalateExhaustedUnanswered(
	ctx context.Context,
	pgSt *store.Store,
	tid, callID, batchID, briefID, routeID, deptID, phone, customerName, callbackReason string,
	attemptNo, maxRetries int,
	tagRes store.TagApplyResult,
	replacedTags []string,
	logger *slog.Logger,
) string {
	if pgSt == nil || strings.TrimSpace(callID) == "" {
		return strings.TrimSpace(briefID)
	}
	tid = strings.TrimSpace(tid)
	if tid == "" {
		tid = tenant.LocalID
	}
	cid := strings.TrimSpace(callID)
	batchID = strings.TrimSpace(batchID)
	briefID = strings.TrimSpace(briefID)
	routeID = strings.TrimSpace(routeID)
	deptID = strings.TrimSpace(deptID)
	phone = strings.TrimSpace(phone)
	customerName = strings.TrimSpace(customerName)
	callbackReason = strings.TrimSpace(callbackReason)

	entryID := ""
	if c, cErr := pgSt.GetCallByAnyID(ctx, tid, cid); cErr == nil {
		entryID = strings.TrimSpace(c.EntryID)
		if deptID == "" {
			deptID = strings.TrimSpace(c.DeptID)
		}
		if routeID == "" {
			routeID = strings.TrimSpace(c.RouteID)
		}
		if batchID == "" {
			batchID = strings.TrimSpace(c.BatchID)
		}
		if phone == "" {
			phone = resolveCallPhone(c)
		}
	}

	var route store.Route
	if routeID != "" {
		if rt, rErr := pgSt.GetRoute(ctx, tid, routeID); rErr == nil {
			route = rt
			if deptID == "" {
				deptID = strings.TrimSpace(rt.DeptID)
			}
		}
	}

	var dpt store.Dept
	if deptID != "" {
		if loaded, dErr := pgSt.GetDept(ctx, tid, deptID); dErr == nil {
			dpt = loaded
		}
	}
	if dpt.ID == "" {
		if defDept, dErr := pgSt.EnsureDefaultDept(ctx, tid); dErr == nil {
			dpt = defDept
		}
	}
	if deptID == "" {
		deptID = strings.TrimSpace(dpt.ID)
	}

	if !outbox.ShouldFlagRetriesExhausted(dpt.IMPolicy, briefID, callbackReason, batchID) {
		return briefID
	}

	shouldEsc, triggerKind := outbox.ShouldEscalateToIM(outbox.EscalationInput{
		IMPolicy:         dpt.IMPolicy,
		Resolution:       "unanswered",
		OutcomeTag:       "retries_exhausted",
		RetriesExhausted: true,
		TagEscalated:     tagRes.ShouldEscalateIM,
		Direction:        "outbound",
		DurationSec:      0,
	})
	if !shouldEsc {
		return briefID
	}

	groupID := firstNonEmpty(route.GroupID, dpt.GroupID)
	if groupID == "" {
		if ten, tErr := pgSt.GetTenant(ctx, tid); tErr == nil {
			groupID = strings.TrimSpace(ten.GroupID)
		}
	}

	if customerName == "" && entryID != "" {
		entryByID := loadEntryIndex(ctx, pgSt, tid)
		if ent, ok := entryByID[entryID]; ok {
			customerName = strings.TrimSpace(ent.Name)
			if phone == "" {
				phone = strings.TrimSpace(ent.Phone)
			}
		}
	}

	attemptsText := fmt.Sprintf("已尝试 %d 次外呼（重呼上限 %d 次）仍未接通", attemptNo, maxRetries)
	if attemptNo <= 0 {
		attemptsText = "外呼重拨次数已耗尽仍未接通"
	}
	summary := attemptsText
	if callbackReason != "" {
		summary = callbackReason + "；" + attemptsText
	}

	if briefID == "" {
		if existing, bErr := pgSt.ListBriefsFiltered(ctx, tid, store.BriefFilter{CallID: cid, Limit: 1}); bErr == nil && len(existing) > 0 {
			briefID = strings.TrimSpace(existing[0].ID)
		}
	}

	autoCB := false
	reused := false
	if briefID != "" {
		updated, uErr := pgSt.UpdateBriefFollowup(ctx, tid, briefID, store.BriefFollowupInput{
			ActorID:      "tone-retry",
			ActorName:    "重拨耗尽提醒",
			Status:       "open",
			OutcomeTag:   "retries_exhausted",
			Note:         summary,
			AutoCallback: &autoCB,
		})
		if uErr == nil {
			briefID = updated.ID
			reused = true
		} else if !errors.Is(uErr, store.ErrNotFound) && logger != nil {
			logger.Warn("update retries_exhausted brief failed", slog.String("call_id", cid), slog.String("brief_id", briefID), slog.Any("err", uErr))
			reused = true
		}
	}
	if !reused {
		newBriefID := "brf_esc_" + cid
		created, cErr := pgSt.CreateBrief(ctx, tid, store.Brief{
			ID:           newBriefID,
			CallID:       cid,
			EntryID:      entryID,
			DeptID:       deptID,
			Kind:         "postcall",
			Title:        "外呼重拨耗尽待跟进",
			Summary:      summary,
			Level:        "warn",
			Tags:         []string{"retries_exhausted"},
			Status:       "open",
			OutcomeTag:   "retries_exhausted",
			LatestNote:   summary,
			AutoCallback: false,
		})
		if cErr == nil {
			briefID = created.ID
		} else if logger != nil {
			logger.Warn("create retries_exhausted brief failed", slog.String("call_id", cid), slog.Any("err", cErr))
		}
	}

	escEv := outbox.EscalationEvent{
		CallID:        cid,
		BriefID:       briefID,
		DeptID:        deptID,
		DeptName:      strings.TrimSpace(dpt.Name),
		SeatName:      strings.TrimSpace(dpt.SeatName),
		GroupID:       groupID,
		CustomerName:  customerName,
		Phone:         phone,
		Direction:     "outbound",
		Purpose:       callbackReason,
		Reason:        attemptsText,
		TriggerKind:   triggerKind,
		Summary:       summary,
		CurrentTags:   tagRes.CurrentTags,
		AddedTags:     tagRes.AddedTags,
		ReplacedTags:  replacedTags,
		CandidateTags: tagRes.CandidateTags,
	}
	if rawEsc, mErr := json.Marshal(escEv); mErr == nil {
		if _, qErr := pgSt.EnqueueOutbox(ctx, tid, store.OutboxItem{
			Topic:    outbox.TopicCallEscalate,
			GroupID:  groupID,
			DedupKey: "im_esc:" + cid,
			Payload:  rawEsc,
		}); qErr != nil && logger != nil {
			logger.Warn("enqueue retries_exhausted call_escalate failed",
				slog.String("call_id", cid),
				slog.Any("err", qErr),
			)
		}
	}
	return briefID
}

func isBatchAbortedEntry(entry map[string]any) bool {
	if entry == nil {
		return false
	}
	if flag, ok := entry["aborted"].(bool); ok && flag {
		return true
	}
	if st, ok := entry["status"].(string); ok && strings.EqualFold(strings.TrimSpace(st), "aborted") {
		return true
	}
	return false
}

func isBatchAbortedInDB(ctx context.Context, pgSt *store.Store, tenantID, batchID string) bool {
	bid := strings.TrimSpace(batchID)
	if pgSt == nil || bid == "" {
		return false
	}
	aborted := false
	_ = pgSt.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		var metaRaw string
		if qErr := tx.QueryRow(ctx, `SELECT meta::text FROM tenants WHERE tenant_id = $1`, strings.TrimSpace(tenantID)).Scan(&metaRaw); qErr != nil {
			return qErr
		}
		if strings.TrimSpace(metaRaw) == "" {
			return nil
		}
		var m map[string]any
		if json.Unmarshal([]byte(metaRaw), &m) != nil {
			return nil
		}
		switch batches := m["batches"].(type) {
		case []any:
			for _, raw := range batches {
				item, ok := raw.(map[string]any)
				if !ok {
					continue
				}
				if id, ok := item["id"].(string); ok && strings.TrimSpace(id) == bid && isBatchAbortedEntry(item) {
					aborted = true
					return nil
				}
			}
		case map[string]any:
			if entry, ok := batches[bid].(map[string]any); ok && isBatchAbortedEntry(entry) {
				aborted = true
			}
		}
		return nil
	})
	return aborted
}

func loadTrunkQuietHours(ctx context.Context, pgSt *store.Store, tenantID, trunkID string) []byte {
	if pgSt == nil {
		return nil
	}
	var raw string
	_ = pgSt.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		tid := strings.TrimSpace(tenantID)
		if id := strings.TrimSpace(trunkID); id != "" {
			if qErr := tx.QueryRow(ctx, `SELECT quiet_hours::text FROM trunks WHERE tenant_id = $1 AND id = $2 LIMIT 1`, tid, id).Scan(&raw); qErr == nil {
				return nil
			}
		}
		return tx.QueryRow(ctx, `
			SELECT quiet_hours::text
			FROM trunks
			WHERE tenant_id = $1 AND enabled = true
			ORDER BY updated_at DESC, id ASC
			LIMIT 1
		`, tid).Scan(&raw)
	})
	return []byte(strings.TrimSpace(raw))
}

func loadRetryLocation(tzName string) *time.Location {
	if name := strings.TrimSpace(tzName); name != "" {
		if loc, err := time.LoadLocation(name); err == nil {
			return loc
		}
	}
	if loc, err := time.LoadLocation("Asia/Shanghai"); err == nil {
		return loc
	}
	return time.FixedZone("CST", 8*3600)
}

type retryQuietWindow struct {
	startMin int
	endMin   int
}

func (w retryQuietWindow) contains(minuteOfDay int) bool {
	if w.startMin == w.endMin {
		return false
	}
	if w.startMin < w.endMin {
		return minuteOfDay >= w.startMin && minuteOfDay < w.endMin
	}
	return minuteOfDay >= w.startMin || minuteOfDay < w.endMin
}

func deferOutOfQuietHours(target time.Time, loc *time.Location, quietHours []byte) time.Time {
	if loc == nil {
		loc = loadRetryLocation("")
	}
	windows := parseRetryQuietWindows(quietHours)
	if len(windows) == 0 {
		return target.In(loc)
	}
	cur := target.In(loc)
	maxSteps := len(windows)*2 + 4
	for step := 0; step < maxSteps; step++ {
		mod := cur.Hour()*60 + cur.Minute()
		shifted := false
		for _, w := range windows {
			if !w.contains(mod) {
				continue
			}
			dayShift := 0
			if w.startMin > w.endMin && mod >= w.startMin {
				dayShift = 1
			}
			endHour := w.endMin / 60
			endMin := w.endMin % 60
			next := cur.AddDate(0, 0, dayShift)
			cur = time.Date(next.Year(), next.Month(), next.Day(), endHour, endMin, 0, 0, loc)
			if cur.Minute()%15 != 0 || cur.Second() != 0 || cur.Nanosecond() != 0 {
				rem := 15 - (cur.Minute() % 15)
				if cur.Minute()%15 == 0 {
					rem = 15
				}
				base := time.Date(cur.Year(), cur.Month(), cur.Day(), cur.Hour(), cur.Minute(), 0, 0, loc)
				cur = base.Add(time.Duration(rem) * time.Minute)
			}
			shifted = true
			break
		}
		if !shifted {
			break
		}
	}
	return cur
}

func parseRetryQuietWindows(raw []byte) []retryQuietWindow {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "{}" || trimmed == "[]" || trimmed == "null" {
		return nil
	}
	var strList []string
	if json.Unmarshal([]byte(trimmed), &strList) == nil && len(strList) > 0 {
		return parseRetryRangeStrings(strList)
	}
	var objList []map[string]any
	if json.Unmarshal([]byte(trimmed), &objList) == nil && len(objList) > 0 {
		return parseRetryRangeObjects(objList)
	}
	var obj map[string]any
	if json.Unmarshal([]byte(trimmed), &obj) == nil && len(obj) > 0 {
		if w, ok := parseRetryRangeObject(obj); ok {
			return []retryQuietWindow{w}
		}
		for _, key := range []string{"windows", "ranges", "quiet_hours"} {
			if sub, ok := obj[key]; ok {
				if subBytes, err := json.Marshal(sub); err == nil {
					if ws := parseRetryQuietWindows(subBytes); len(ws) > 0 {
						return ws
					}
				}
			}
		}
	}
	return nil
}

func parseRetryRangeStrings(list []string) []retryQuietWindow {
	var out []retryQuietWindow
	for _, s := range list {
		parts := strings.Split(strings.TrimSpace(s), "-")
		if len(parts) != 2 {
			continue
		}
		st, ok1 := parseRetryHHMM(parts[0])
		en, ok2 := parseRetryHHMM(parts[1])
		if ok1 && ok2 && st != en {
			out = append(out, retryQuietWindow{startMin: st, endMin: en})
		}
	}
	return out
}

func parseRetryRangeObjects(list []map[string]any) []retryQuietWindow {
	var out []retryQuietWindow
	for _, item := range list {
		if w, ok := parseRetryRangeObject(item); ok {
			out = append(out, w)
		}
	}
	return out
}

func parseRetryRangeObject(m map[string]any) (retryQuietWindow, bool) {
	if st, ok1 := extractRetryMinute(m, "start_minute", "StartMinute"); ok1 {
		if en, ok2 := extractRetryMinute(m, "end_minute", "EndMinute"); ok2 && st != en {
			return retryQuietWindow{startMin: st, endMin: en}, true
		}
	}
	var startStr, endStr string
	for _, k := range []string{"start", "from", "begin"} {
		if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
			startStr = v
			break
		}
	}
	for _, k := range []string{"end", "to", "until"} {
		if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
			endStr = v
			break
		}
	}
	if startStr != "" && endStr != "" {
		st, ok1 := parseRetryHHMM(startStr)
		en, ok2 := parseRetryHHMM(endStr)
		if ok1 && ok2 && st != en {
			return retryQuietWindow{startMin: st, endMin: en}, true
		}
	}
	return retryQuietWindow{}, false
}

func extractRetryMinute(m map[string]any, keys ...string) (int, bool) {
	for _, k := range keys {
		if raw, ok := m[k]; ok {
			if f, ok := raw.(float64); ok {
				v := int(f)
				if v >= 0 && v <= 1440 {
					return v, true
				}
			}
		}
	}
	return 0, false
}

func parseRetryHHMM(raw string) (int, bool) {
	s := strings.ReplaceAll(strings.TrimSpace(raw), "：", ":")
	parts := strings.Split(s, ":")
	if len(parts) != 2 {
		return 0, false
	}
	h, err1 := strconv.Atoi(strings.TrimSpace(parts[0]))
	m, err2 := strconv.Atoi(strings.TrimSpace(parts[1]))
	if err1 != nil || err2 != nil || h < 0 || h > 24 || m < 0 || m > 59 {
		return 0, false
	}
	if h == 24 && m > 0 {
		return 0, false
	}
	return h*60 + m, true
}

func resolveInternalMediaWSURL(explicit string) string {
	if v := strings.TrimSpace(explicit); v != "" {
		return v
	}
	if envURL := strings.TrimSpace(os.Getenv("TONE_MEDIA_WS_URL")); envURL != "" {
		return envURL
	}
	return sip.DefaultMediaStreamWSURL
}

func loadEntryIndex(ctx context.Context, pgSt *store.Store, tenantID string) map[string]store.Entry {
	entries, err := pgSt.FindEntries(ctx, tenantID, store.EntryQuery{Limit: 500})
	if err != nil {
		return nil
	}
	idx := make(map[string]store.Entry, len(entries))
	for _, e := range entries {
		idx[e.ID] = e
	}
	return idx
}

func resolveCallPhone(c store.Call) string {
	if strings.EqualFold(strings.TrimSpace(c.Direction), "outbound") {
		return firstNonEmpty(c.Callee, c.Caller)
	}
	return firstNonEmpty(c.Caller, c.Callee)
}

func resolveCustomerInfo(c store.Call, entryByID map[string]store.Entry) (name, phone string) {
	if c.EntryID != "" && entryByID != nil {
		if ent, ok := entryByID[c.EntryID]; ok {
			name = ent.Name
			phone = ent.Phone
		}
	}
	if phone == "" {
		phone = resolveCallPhone(c)
	}
	return name, phone
}

func briefMatchesQuery(item mcp.BriefItem, lowerQuery string) bool {
	fields := []string{
		item.Title,
		item.Summary,
		item.CustomerName,
		item.Phone,
		item.LatestNote,
		item.OutcomeTag,
		item.ID,
		item.EntryID,
	}
	for _, f := range fields {
		if strings.Contains(strings.ToLower(f), lowerQuery) {
			return true
		}
	}
	return false
}

func stringifyAny(v any) string {
	switch val := v.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(val)
	default:
		return strings.TrimSpace(fmt.Sprint(val))
	}
}

func digitsOnly(raw string) string {
	var b strings.Builder
	for i := 0; i < len(raw); i++ {
		if raw[i] >= '0' && raw[i] <= '9' {
			b.WriteByte(raw[i])
		}
	}
	return b.String()
}

type liveCallSnapshotProvider interface {
	ActiveCallsSnapshot(tenantID string) []api.LiveCallSnapshot
}

// toneQueueLive implements api.QueueLiveProvider by aggregating RedisGate trunk occupancy,
// DialPool queue snapshots/controls, and active mediaWS call snapshots.
type toneQueueLive struct {
	trunkGate *trunk.RedisGate
	dialPool  *trunk.DialPool
	mediaWS   liveCallSnapshotProvider
}

func (p *toneQueueLive) TrunkActiveCounts(ctx context.Context, trunkID string) (total, inbound, outbound int) {
	if p == nil || p.trunkGate == nil {
		return 0, 0, 0
	}
	return p.trunkGate.TrunkActiveCounts(ctx, trunkID)
}

func (p *toneQueueLive) QueueSnapshots(tenantID string) []trunk.QueueStat {
	if p == nil || p.dialPool == nil {
		return []trunk.QueueStat{}
	}
	return p.dialPool.TenantQueueSnapshots(tenantID)
}

func (p *toneQueueLive) PauseQueue(tenantID, queueKey string) {
	if p == nil || p.dialPool == nil {
		return
	}
	p.dialPool.PauseTenantQueue(tenantID, queueKey)
}

func (p *toneQueueLive) ResumeQueue(tenantID, queueKey string) {
	if p == nil || p.dialPool == nil {
		return
	}
	p.dialPool.ResumeTenantQueue(tenantID, queueKey)
}

func (p *toneQueueLive) ActiveCallsSnapshot(tenantID string) []api.LiveCallSnapshot {
	if p == nil || p.mediaWS == nil {
		return []api.LiveCallSnapshot{}
	}
	return p.mediaWS.ActiveCallsSnapshot(tenantID)
}

// toneQueueHub implements mcp.QueueHub for tenant-isolated live queue inspection
// and high-priority IM supervisor callback dispatch.
type toneQueueHub struct {
	pgStore   *store.Store
	dialPool  *trunk.DialPool
	trunkGate *trunk.RedisGate
	mediaWS   liveCallSnapshotProvider
	logger    *slog.Logger
}

func (h *toneQueueHub) ListQueues(ctx context.Context, tenantID string) (any, error) {
	if h == nil || h.pgStore == nil {
		return nil, errors.New("toned: postgres store unavailable")
	}
	tid := strings.TrimSpace(tenantID)
	if tid == "" {
		tid = tenant.LocalID
	}

	trunksOut := []api.TrunkLiveStat{}
	if trList, err := h.pgStore.ListTrunks(ctx, tid); err == nil {
		for _, tr := range trList {
			var inAct, outAct int
			if h.trunkGate != nil {
				_, inAct, outAct = h.trunkGate.TrunkActiveCounts(ctx, tr.ID)
			}
			trunksOut = append(trunksOut, api.TrunkLiveStat{
				TrunkID:        tr.ID,
				Name:           tr.Name,
				MaxLines:       tr.MaxLines,
				InboundResv:    tr.InboundResv,
				InboundActive:  inAct,
				OutboundActive: outAct,
			})
		}
	}

	depts, err := h.pgStore.ListDepts(ctx, tid)
	if err != nil {
		return nil, err
	}
	inByDept := make(map[string]int)
	if h.mediaWS != nil {
		for _, ac := range h.mediaWS.ActiveCallsSnapshot(tid) {
			if strings.EqualFold(strings.TrimSpace(ac.Direction), "inbound") {
				did := strings.TrimSpace(ac.DeptID)
				if did == "" {
					did = "default"
				}
				inByDept[did]++
			}
		}
	}

	poolSnaps := map[string]trunk.QueueStat{}
	if h.dialPool != nil {
		for _, qs := range h.dialPool.TenantQueueSnapshots(tid) {
			poolSnaps[qs.QueueKey] = qs
		}
	}

	seenKeys := make(map[string]struct{}, len(depts)+len(poolSnaps))
	deptByID := make(map[string]store.Dept, len(depts))
	queuesOut := make([]api.DeptQueueStat, 0, len(depts))
	for _, d := range depts {
		deptByID[d.ID] = d
		qkey := "dept:" + d.ID
		seenKeys[qkey] = struct{}{}
		qs := poolSnaps[qkey]
		prio := d.Priority
		if qs.Priority > 0 {
			prio = qs.Priority
		}
		queuesOut = append(queuesOut, api.DeptQueueStat{
			QueueKey:       qkey,
			DeptID:         d.ID,
			DeptName:       d.Name,
			InboundActive:  inByDept[d.ID],
			OutboundActive: qs.InFlight,
			OutboundQueued: qs.Queued,
			MaxInbound:     d.MaxInbound,
			MaxOutbound:    d.MaxOutbound,
			Paused:         qs.Paused,
			Priority:       prio,
			Originated:     qs.Originated,
			Failed:         qs.Failed,
		})
	}
	for qkey, qs := range poolSnaps {
		if _, exists := seenKeys[qkey]; exists {
			continue
		}
		d, owned := deptByID[strings.TrimSpace(qs.DeptID)]
		if !owned {
			continue
		}
		queuesOut = append(queuesOut, api.DeptQueueStat{
			QueueKey:       qkey,
			DeptID:         d.ID,
			DeptName:       d.Name,
			InboundActive:  inByDept[d.ID],
			OutboundActive: qs.InFlight,
			OutboundQueued: qs.Queued,
			MaxInbound:     d.MaxInbound,
			MaxOutbound:    d.MaxOutbound,
			Paused:         qs.Paused,
			Priority:       qs.Priority,
			Originated:     qs.Originated,
			Failed:         qs.Failed,
		})
	}

	return map[string]any{
		"trunks": trunksOut,
		"queues": queuesOut,
	}, nil
}

func (h *toneQueueHub) QueueCallback(ctx context.Context, tenantID string, req mcp.QueueCallbackRequest) (any, error) {
	if h == nil || h.pgStore == nil {
		return nil, errors.New("toned: postgres store unavailable")
	}
	tid := strings.TrimSpace(tenantID)
	if tid == "" {
		tid = tenant.LocalID
	}
	directive := strings.TrimSpace(req.Directive)
	if directive == "" {
		return nil, errors.New("toned: directive is required")
	}
	priority := req.Priority
	if priority <= 0 {
		priority = mcp.DefaultCallbackPriority
	} else if priority > 100 {
		priority = 100
	}

	briefID := strings.TrimSpace(req.BriefID)
	entryID := strings.TrimSpace(req.EntryID)
	phone := strings.TrimSpace(req.Phone)
	deptID := strings.TrimSpace(req.DeptID)
	customerName := ""

	if briefID != "" {
		updated, uErr := h.pgStore.UpdateBriefFollowup(ctx, tid, briefID, store.BriefFollowupInput{
			ActorID:   "ds-bot",
			ActorName: "值班主管批示",
			Status:    "in_progress",
			Note:      directive,
		})
		if uErr != nil {
			return nil, fmt.Errorf("toned: update brief followup: %w", uErr)
		}
		if entryID == "" {
			entryID = strings.TrimSpace(updated.EntryID)
		}
		if deptID == "" {
			deptID = strings.TrimSpace(updated.DeptID)
		}
		if phone == "" && strings.TrimSpace(updated.CallID) != "" {
			if c, cErr := h.pgStore.GetCallByAnyID(ctx, tid, updated.CallID); cErr == nil {
				phone = resolveCallPhone(c)
				if entryID == "" {
					entryID = strings.TrimSpace(c.EntryID)
				}
			}
		}
	}

	if entryID != "" && (phone == "" || customerName == "") {
		entryByID := loadEntryIndex(ctx, h.pgStore, tid)
		if ent, ok := entryByID[entryID]; ok {
			if phone == "" {
				phone = strings.TrimSpace(ent.Phone)
			}
			if customerName == "" {
				customerName = strings.TrimSpace(ent.Name)
			}
		}
	}
	if phone == "" {
		return nil, errors.New("toned: phone is required for queue_callback")
	}

	deptMaxOut := 0
	if deptID == "" {
		if defDept, dErr := h.pgStore.EnsureDefaultDept(ctx, tid); dErr == nil {
			deptID = strings.TrimSpace(defDept.ID)
			deptMaxOut = defDept.MaxOutbound
		}
	} else if d, dErr := h.pgStore.GetDept(ctx, tid, deptID); dErr == nil {
		deptID = strings.TrimSpace(d.ID)
		deptMaxOut = d.MaxOutbound
	}
	if deptID == "" {
		deptID = "default"
	}
	queueKey := "dept:" + deptID

	vars := map[string]string{
		"callback_reason": directive,
		"dept_id":         deptID,
	}
	if briefID != "" {
		vars["brief_id"] = briefID
	}

	enqRes, err := h.pgStore.EnqueueOutboundCall(ctx, tid, store.OutboundEnqueueReq{
		Phone:        phone,
		CustomerName: customerName,
		EntryID:      entryID,
		DeptID:       deptID,
		QueueKey:     queueKey,
		Priority:     priority,
		BriefID:      briefID,
		Reason:       directive,
		Variables:    vars,
	})
	if err != nil {
		return nil, err
	}

	submittedNow := false
	if h.dialPool != nil && !enqRes.SkippedOptOut && strings.TrimSpace(enqRes.CallID) != "" {
		claimed, cErr := h.pgStore.ClaimCallForDial(ctx, tid, enqRes.CallID)
		if cErr == nil && claimed {
			maxRetries, retryDelaySec := loadRouteRetryPolicy(ctx, h.pgStore, tid, enqRes.RouteID)
			task := trunk.DialTask{
				TenantID:        tid,
				CallID:          enqRes.CallID,
				RouteID:         enqRes.RouteID,
				TrunkID:         enqRes.TrunkID,
				EntryID:         enqRes.EntryID,
				DeptID:          deptID,
				QueueKey:        queueKey,
				Priority:        priority,
				DeptMaxOutbound: deptMaxOut,
				Phone:           phone,
				Name:            customerName,
				AttemptNo:       1,
				MaxRetries:      maxRetries,
				RetryDelaySec:   retryDelaySec,
				Variables:       vars,
			}
			if sErr := h.dialPool.Submit(ctx, task); sErr != nil {
				if h.logger != nil {
					h.logger.Warn("immediate dial pool submit for queue_callback failed",
						slog.String("call_id", enqRes.CallID),
						slog.Any("err", sErr),
					)
				}
			} else {
				submittedNow = true
			}
		}
	}

	auditDetail, mErr := json.Marshal(map[string]any{
		"brief_id":        briefID,
		"entry_id":        enqRes.EntryID,
		"dept_id":         deptID,
		"queue_key":       queueKey,
		"priority":        priority,
		"directive":       directive,
		"skipped_opt_out": enqRes.SkippedOptOut,
		"submitted_now":   submittedNow,
	})
	if mErr == nil {
		if aErr := h.pgStore.AppendAudit(ctx, tid, store.AuditEntry{
			ActorID:    "ds-bot",
			ActorRole:  "bot",
			AuthFactor: "mcp",
			Action:     "queue.callback",
			TargetKind: "call",
			TargetID:   firstNonEmpty(enqRes.CallID, briefID),
			Detail:     auditDetail,
		}); aErr != nil && h.logger != nil {
			h.logger.Warn("append queue.callback audit failed",
				slog.String("call_id", enqRes.CallID),
				slog.Any("err", aErr),
			)
		}
	}

	return map[string]any{
		"queued":          !enqRes.SkippedOptOut,
		"skipped_opt_out": enqRes.SkippedOptOut,
		"submitted_now":   submittedNow,
		"call_id":         enqRes.CallID,
		"brief_id":        briefID,
		"entry_id":        enqRes.EntryID,
		"dept_id":         deptID,
		"queue_key":       queueKey,
		"priority":        priority,
		"directive":       directive,
	}, nil
}

func loadDeptIndex(ctx context.Context, pgSt *store.Store, tenantID string) map[string]store.Dept {
	idx := make(map[string]store.Dept)
	if pgSt == nil {
		return idx
	}
	depts, err := pgSt.ListDepts(ctx, tenantID)
	if err != nil {
		return idx
	}
	for _, d := range depts {
		idx[d.ID] = d
		if d.Code != "" {
			idx[d.Code] = d
		}
	}
	return idx
}

func extractReplacedOldNames(reps []store.TagReplacement) []string {
	if len(reps) == 0 {
		return nil
	}
	out := make([]string, 0, len(reps))
	for _, r := range reps {
		if old := strings.TrimSpace(r.Old); old != "" {
			out = append(out, old)
		}
	}
	return out
}

func applyUnansweredSignalTags(
	ctx context.Context,
	pgSt *store.Store,
	tenantID, callID, entryID, deptID string,
	attemptNo int,
	exhausted bool,
	logger *slog.Logger,
) (store.TagApplyResult, []string) {
	eid := strings.TrimSpace(entryID)
	if pgSt == nil || eid == "" {
		return store.TagApplyResult{}, nil
	}
	tid := strings.TrimSpace(tenantID)
	if tid == "" {
		tid = tenant.LocalID
	}
	if _, seedErr := pgSt.EnsureDefaultTags(ctx, tid); seedErr != nil && logger != nil {
		logger.Warn("ensure default tags for signal tagging failed", slog.String("tenant_id", tid), slog.Any("err", seedErr))
	}
	sigMatches := speech.ExtractSignalTags(speech.SignalTagInput{
		Answered:         false,
		AttemptNo:        attemptNo,
		RetriesExhausted: exhausted,
	})
	if len(sigMatches) == 0 {
		return store.TagApplyResult{}, nil
	}
	addTags := make([]string, 0, len(sigMatches))
	reason := ""
	for _, m := range sigMatches {
		if name := strings.TrimSpace(m.Name); name != "" {
			addTags = append(addTags, name)
		}
		if reason == "" && strings.TrimSpace(m.Reason) != "" {
			reason = strings.TrimSpace(m.Reason)
		}
	}
	if len(addTags) == 0 {
		return store.TagApplyResult{}, nil
	}
	res, err := pgSt.ApplyCustomerTags(ctx, tid, store.TagApplyInput{
		EntryID:   eid,
		CallID:    strings.TrimSpace(callID),
		DeptID:    strings.TrimSpace(deptID),
		ActorKind: "rule_signal",
		ActorName: "外呼规则引擎",
		AddTags:   addTags,
		Reason:    reason,
	})
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) && logger != nil {
			logger.Warn("apply unanswered signal tags failed",
				slog.String("call_id", callID),
				slog.String("entry_id", eid),
				slog.Any("err", err),
			)
		}
		return store.TagApplyResult{}, nil
	}
	return res, extractReplacedOldNames(res.ReplacedTags)
}

// toneTagHub implements mcp.TagHub for tenant-isolated tag dictionary inspection,
// customer tagging/locking, candidate promotion/merging, and tag-targeted dialing.
type toneTagHub struct {
	pgStore  *store.Store
	dialPool *trunk.DialPool
	hub      *api.WSHub
	logger   *slog.Logger
}

func newToneTagHub(pgSt *store.Store, dialPool *trunk.DialPool, hub *api.WSHub, logger *slog.Logger) *toneTagHub {
	return &toneTagHub{
		pgStore:  pgSt,
		dialPool: dialPool,
		hub:      hub,
		logger:   logger,
	}
}

func (h *toneTagHub) resolveEntryByIDOrPhone(ctx context.Context, tid, entryID, phone string) (store.Entry, error) {
	if eid := strings.TrimSpace(entryID); eid != "" {
		return h.pgStore.GetEntry(ctx, tid, eid)
	}
	ph := strings.TrimSpace(phone)
	if ph == "" {
		return store.Entry{}, fmt.Errorf("%w: entry_id or phone is required", store.ErrInvalidArgument)
	}
	candidates, err := h.pgStore.FindEntries(ctx, tid, store.EntryQuery{
		Query: ph,
		Limit: 20,
	})
	if err != nil {
		return store.Entry{}, err
	}
	targetDigits := digitsOnly(ph)
	for _, ent := range candidates {
		if strings.TrimSpace(ent.Phone) == ph || (targetDigits != "" && digitsOnly(ent.Phone) == targetDigits) {
			return h.pgStore.GetEntry(ctx, tid, ent.ID)
		}
	}
	return store.Entry{}, store.ErrNotFound
}

func (h *toneTagHub) ListTags(ctx context.Context, tenantID string, in mcp.ListTagsInput) (any, error) {
	if h == nil || h.pgStore == nil {
		return nil, errors.New("toned: postgres store unavailable")
	}
	tid := strings.TrimSpace(tenantID)
	if tid == "" {
		tid = tenant.LocalID
	}
	if _, seedErr := h.pgStore.EnsureDefaultTags(ctx, tid); seedErr != nil && h.logger != nil {
		h.logger.Warn("ensure default tags in list_tags failed", slog.String("tenant_id", tid), slog.Any("err", seedErr))
	}

	if strings.TrimSpace(in.EntryID) != "" || strings.TrimSpace(in.Phone) != "" {
		ent, err := h.resolveEntryByIDOrPhone(ctx, tid, in.EntryID, in.Phone)
		if err != nil {
			return nil, err
		}
		limit := in.Limit
		if limit <= 0 {
			limit = 50
		}
		events, err := h.pgStore.ListTagEvents(ctx, tid, ent.ID, limit)
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"mode":          "timeline",
			"entry_id":      ent.ID,
			"customer_name": ent.Name,
			"phone":         ent.Phone,
			"current_tags":  store.ParseEntryTags(ent.Tags),
			"locked_tags":   ent.LockedTags,
			"opt_out":       ent.OptOut,
			"events":        events,
			"total":         len(events),
		}, nil
	}

	if len(in.IncludeTags) > 0 || len(in.ExcludeTags) > 0 {
		limit := in.Limit
		if limit <= 0 {
			limit = 100
		}
		entries, err := h.pgStore.FindEntriesByTags(ctx, tid, in.IncludeTags, in.ExcludeTags, false, limit)
		if err != nil {
			return nil, err
		}
		items := make([]map[string]any, 0, len(entries))
		for _, ent := range entries {
			items = append(items, map[string]any{
				"entry_id":    ent.ID,
				"name":        ent.Name,
				"phone":       ent.Phone,
				"tags":        store.ParseEntryTags(ent.Tags),
				"locked_tags": ent.LockedTags,
				"opt_out":     ent.OptOut,
			})
		}
		return map[string]any{
			"mode":         "entries",
			"include_tags": in.IncludeTags,
			"exclude_tags": in.ExcludeTags,
			"entries":      items,
			"total":        len(items),
		}, nil
	}

	defs, err := h.pgStore.ListTagDefs(ctx, tid, in.DeptID, in.Kind)
	if err != nil {
		return nil, err
	}
	if in.Limit > 0 && len(defs) > in.Limit {
		defs = defs[:in.Limit]
	}
	return map[string]any{
		"mode":    "defs",
		"dept_id": strings.TrimSpace(in.DeptID),
		"kind":    strings.TrimSpace(in.Kind),
		"tags":    defs,
		"total":   len(defs),
	}, nil
}

func (h *toneTagHub) TagCustomer(ctx context.Context, tenantID string, in mcp.TagCustomerInput) (any, error) {
	if h == nil || h.pgStore == nil {
		return nil, errors.New("toned: postgres store unavailable")
	}
	tid := strings.TrimSpace(tenantID)
	if tid == "" {
		tid = tenant.LocalID
	}
	action := strings.ToLower(strings.TrimSpace(in.Action))
	if action == "" {
		action = "tag"
	}

	switch action {
	case "promote":
		deptScope := strings.TrimSpace(in.DeptID)
		pIn := store.TagPromoteInput{
			DeptID:    &deptScope,
			GroupCode: strings.TrimSpace(in.GroupCode),
		}
		if in.Exclusive {
			ex := true
			pIn.Exclusive = &ex
		}
		if in.AutoOptOut {
			ao := true
			pIn.AutoOptOut = &ao
		}
		if in.EscalateIM {
			es := true
			pIn.EscalateIM = &es
		}
		promoted, err := h.pgStore.PromoteCandidateTag(ctx, tid, in.TagID, pIn)
		if err != nil {
			return nil, err
		}
		h.writeTagAudit(ctx, tid, "tag.promote", "tag_def", promoted.ID, map[string]any{
			"tag_id":       promoted.ID,
			"name":         promoted.Name,
			"dept_id":      promoted.DeptID,
			"group_code":   promoted.GroupCode,
			"exclusive":    promoted.Exclusive,
			"auto_opt_out": promoted.AutoOptOut,
			"escalate_im":  promoted.EscalateIM,
			"reason":       strings.TrimSpace(in.Reason),
		})
		return map[string]any{
			"action": "promote",
			"tag":    promoted,
		}, nil

	case "merge":
		affected, err := h.pgStore.MergeTagDefs(ctx, tid, in.TagID, in.TargetTagID, "协同批示")
		if err != nil {
			return nil, err
		}
		h.writeTagAudit(ctx, tid, "tag.merge", "tag_def", strings.TrimSpace(in.TargetTagID), map[string]any{
			"source_tag_id":    strings.TrimSpace(in.TagID),
			"target_tag_id":    strings.TrimSpace(in.TargetTagID),
			"affected_entries": affected,
			"reason":           strings.TrimSpace(in.Reason),
		})
		return map[string]any{
			"action":           "merge",
			"source_tag_id":    strings.TrimSpace(in.TagID),
			"target_tag_id":    strings.TrimSpace(in.TargetTagID),
			"affected_entries": affected,
		}, nil

	default:
		ent, err := h.resolveEntryByIDOrPhone(ctx, tid, in.EntryID, in.Phone)
		if err != nil {
			return nil, err
		}
		if _, seedErr := h.pgStore.EnsureDefaultTags(ctx, tid); seedErr != nil && h.logger != nil {
			h.logger.Warn("ensure default tags in tag_customer failed", slog.String("tenant_id", tid), slog.Any("err", seedErr))
		}
		res, err := h.pgStore.ApplyCustomerTags(ctx, tid, store.TagApplyInput{
			EntryID:     ent.ID,
			DeptID:      strings.TrimSpace(in.DeptID),
			ActorKind:   "dsbot_im",
			ActorName:   "协同批示",
			AddTags:     in.AddTags,
			RemoveTags:  in.RemoveTags,
			LockTags:    in.LockTags,
			UnlockTags:  in.UnlockTags,
			ForceUnlock: len(in.UnlockTags) > 0,
			Reason:      strings.TrimSpace(in.Reason),
		})
		if err != nil {
			return nil, err
		}
		replacedNames := extractReplacedOldNames(res.ReplacedTags)
		if h.hub != nil && (len(res.AddedTags) > 0 || len(replacedNames) > 0 || len(res.CandidateTags) > 0) {
			h.hub.EmitCallTagged(tid, "", ent.ID, res.AddedTags, replacedNames, res.CandidateTags)
		}
		h.writeTagAudit(ctx, tid, "tag.customer", "entry", ent.ID, map[string]any{
			"entry_id":       ent.ID,
			"added_tags":     res.AddedTags,
			"removed_tags":   res.RemovedTags,
			"replaced_tags":  res.ReplacedTags,
			"locked_tags":    res.LockedTags,
			"auto_opted_out": res.AutoOptedOut,
			"event_id":       res.EventID,
			"reason":         strings.TrimSpace(in.Reason),
		})
		return map[string]any{
			"action":         "tag",
			"entry_id":       res.EntryID,
			"current_tags":   res.CurrentTags,
			"added_tags":     res.AddedTags,
			"replaced_tags":  res.ReplacedTags,
			"removed_tags":   res.RemovedTags,
			"locked_tags":    res.LockedTags,
			"auto_opted_out": res.AutoOptedOut,
			"event_id":       res.EventID,
		}, nil
	}
}

func (h *toneTagHub) QueueByTags(ctx context.Context, tenantID string, in mcp.QueueByTagsInput) (any, error) {
	if h == nil || h.pgStore == nil {
		return nil, errors.New("toned: postgres store unavailable")
	}
	tid := strings.TrimSpace(tenantID)
	if tid == "" {
		tid = tenant.LocalID
	}
	directive := strings.TrimSpace(in.Directive)
	if directive == "" {
		return nil, errors.New("toned: directive is required")
	}
	if len(in.IncludeTags) == 0 {
		return nil, errors.New("toned: include_tags must contain at least one tag")
	}
	priority := in.Priority
	if priority <= 0 {
		priority = mcp.DefaultTagQueuePriority
	} else if priority > 100 {
		priority = 100
	}
	limit := in.Limit
	if limit <= 0 {
		limit = 200
	} else if limit > 2000 {
		limit = 2000
	}

	deptID := strings.TrimSpace(in.DeptID)
	deptMaxOut := 0
	if deptID == "" {
		if defDept, dErr := h.pgStore.EnsureDefaultDept(ctx, tid); dErr == nil {
			deptID = strings.TrimSpace(defDept.ID)
			deptMaxOut = defDept.MaxOutbound
		}
	} else if d, dErr := h.pgStore.GetDept(ctx, tid, deptID); dErr == nil {
		deptID = strings.TrimSpace(d.ID)
		deptMaxOut = d.MaxOutbound
	}
	if deptID == "" {
		deptID = "default"
	}
	queueKey := "dept:" + deptID

	matched, err := h.pgStore.FindEntriesByTags(ctx, tid, in.IncludeTags, in.ExcludeTags, true, limit)
	if err != nil {
		return nil, err
	}

	callIDs := make([]string, 0, len(matched))
	submittedNow := 0
	for _, ent := range matched {
		phone := strings.TrimSpace(ent.Phone)
		if digitsOnly(phone) == "" {
			continue
		}
		vars := map[string]string{
			"callback_reason": directive,
			"dept_id":         deptID,
			"source":          "tags",
		}
		enqRes, eErr := h.pgStore.EnqueueOutboundCall(ctx, tid, store.OutboundEnqueueReq{
			Phone:        phone,
			CustomerName: ent.Name,
			EntryID:      ent.ID,
			DeptID:       deptID,
			QueueKey:     queueKey,
			Priority:     priority,
			Reason:       directive,
			Variables:    vars,
		})
		if eErr != nil {
			if h.logger != nil {
				h.logger.Warn("enqueue tag-targeted outbound call failed",
					slog.String("entry_id", ent.ID),
					slog.Any("err", eErr),
				)
			}
			continue
		}
		if enqRes.SkippedOptOut || strings.TrimSpace(enqRes.CallID) == "" {
			continue
		}
		callIDs = append(callIDs, enqRes.CallID)
		if h.dialPool != nil {
			claimed, cErr := h.pgStore.ClaimCallForDial(ctx, tid, enqRes.CallID)
			if cErr == nil && claimed {
				maxRetries, retryDelaySec := loadRouteRetryPolicy(ctx, h.pgStore, tid, enqRes.RouteID)
				task := trunk.DialTask{
					TenantID:        tid,
					CallID:          enqRes.CallID,
					RouteID:         enqRes.RouteID,
					TrunkID:         enqRes.TrunkID,
					EntryID:         enqRes.EntryID,
					DeptID:          deptID,
					QueueKey:        queueKey,
					Priority:        priority,
					DeptMaxOutbound: deptMaxOut,
					Phone:           phone,
					Name:            ent.Name,
					AttemptNo:       1,
					MaxRetries:      maxRetries,
					RetryDelaySec:   retryDelaySec,
					Variables:       vars,
				}
				if sErr := h.dialPool.Submit(ctx, task); sErr != nil {
					if h.logger != nil {
						h.logger.Warn("submit tag-targeted dial task failed",
							slog.String("call_id", enqRes.CallID),
							slog.Any("err", sErr),
						)
					}
				} else {
					submittedNow++
				}
			}
		}
	}

	h.writeTagAudit(ctx, tid, "queue.by_tags", "queue", deptID, map[string]any{
		"include_tags":  in.IncludeTags,
		"exclude_tags":  in.ExcludeTags,
		"dept_id":       deptID,
		"queue_key":     queueKey,
		"priority":      priority,
		"directive":     directive,
		"matched_count": len(matched),
		"queued_count":  len(callIDs),
		"submitted_now": submittedNow,
		"call_ids":      callIDs,
	})

	return map[string]any{
		"matched_count": len(matched),
		"queued_count":  len(callIDs),
		"submitted_now": submittedNow,
		"dept_id":       deptID,
		"queue_key":     queueKey,
		"priority":      priority,
		"directive":     directive,
		"call_ids":      callIDs,
	}, nil
}

func (h *toneTagHub) writeTagAudit(ctx context.Context, tenantID, action, targetKind, targetID string, detail map[string]any) {
	if h == nil || h.pgStore == nil {
		return
	}
	raw, err := json.Marshal(detail)
	if err != nil {
		return
	}
	if aErr := h.pgStore.AppendAudit(ctx, tenantID, store.AuditEntry{
		ActorID:    "ds-bot",
		ActorRole:  "bot",
		AuthFactor: "mcp",
		Action:     action,
		TargetKind: targetKind,
		TargetID:   targetID,
		Detail:     raw,
	}); aErr != nil && h.logger != nil {
		h.logger.Warn("append tag hub audit failed",
			slog.String("action", action),
			slog.String("target_id", targetID),
			slog.Any("err", aErr),
		)
	}
}
