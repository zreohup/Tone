package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"vox/internal/api"
	"vox/internal/mcp"
	"vox/internal/outbox"
	"vox/internal/seal"
	"vox/internal/sip"
	"vox/internal/store"
	"vox/internal/tenant"
	"vox/internal/trunk"
)

var (
	errCallNotActive      = errors.New("voxd: active call not found for tenant")
	errDutyPhoneForbidden = errors.New("voxd: duty phone target is not registered in tenant whitelist")
)

type callSessionSteerer interface {
	SteerCall(ctx context.Context, tenantID, callID, directive string, speakNow bool) error
	HasActiveCall(tenantID, callID string) bool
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

// voxCallHub implements mcp.CallHub for tenant-isolated follow-up briefs,
// call inspection, in-call strategy steering, and verified human handoff.
type voxCallHub struct {
	pgStore *store.Store
	mediaWS callSessionSteerer
	bridge  callHandoffBridge
	hub     callEventBroadcaster
	logger  *slog.Logger
}

func (h *voxCallHub) ListBriefs(ctx context.Context, tenantID string, in mcp.ListBriefsInput) (mcp.ListBriefsOutput, error) {
	if h == nil || h.pgStore == nil {
		return mcp.ListBriefsOutput{}, errors.New("voxd: postgres store unavailable")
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

func (h *voxCallHub) UpdateBrief(ctx context.Context, tenantID string, in mcp.UpdateBriefInput) (mcp.UpdateBriefOutput, error) {
	if h == nil || h.pgStore == nil {
		return mcp.UpdateBriefOutput{}, errors.New("voxd: postgres store unavailable")
	}
	briefID := strings.TrimSpace(in.BriefID)
	if briefID == "" {
		return mcp.UpdateBriefOutput{}, errors.New("voxd: brief_id is required")
	}

	var remindAt *time.Time
	if raw := strings.TrimSpace(in.RemindAt); raw != "" {
		parsed, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			parsed, err = time.Parse(time.RFC3339, raw)
			if err != nil {
				return mcp.UpdateBriefOutput{}, fmt.Errorf("voxd: invalid remind_at timestamp %q: %w", raw, err)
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

func (h *voxCallHub) GetCall(ctx context.Context, tenantID string, in mcp.GetCallInput) (mcp.GetCallOutput, error) {
	if h == nil || h.pgStore == nil {
		return mcp.GetCallOutput{}, errors.New("voxd: postgres store unavailable")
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

func (h *voxCallHub) SteerCall(ctx context.Context, tenantID string, in mcp.SteerCallInput) (mcp.SteerCallOutput, error) {
	if h == nil || h.mediaWS == nil {
		return mcp.SteerCallOutput{}, errors.New("voxd: media websocket server unavailable")
	}
	callID := strings.TrimSpace(in.CallID)
	directive := strings.TrimSpace(in.Directive)
	if callID == "" || directive == "" {
		return mcp.SteerCallOutput{}, errors.New("voxd: call_id and directive are required")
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

func (h *voxCallHub) TransferCall(ctx context.Context, tenantID string, in mcp.TransferCallInput) (mcp.TransferCallOutput, error) {
	if h == nil || h.mediaWS == nil {
		return mcp.TransferCallOutput{}, errors.New("voxd: media websocket server unavailable")
	}
	callID := strings.TrimSpace(in.CallID)
	mode := strings.ToLower(strings.TrimSpace(in.Mode))
	target := strings.TrimSpace(in.Target)
	reason := strings.TrimSpace(in.Reason)

	if callID == "" {
		return mcp.TransferCallOutput{}, errors.New("voxd: call_id is required")
	}
	if mode != mcp.TransferModeSeat && mode != mcp.TransferModeDutyPhone {
		return mcp.TransferCallOutput{}, mcp.ErrInvalidTransferMode
	}
	if !h.mediaWS.HasActiveCall(tenantID, callID) {
		return mcp.TransferCallOutput{}, fmt.Errorf("%w: %s", errCallNotActive, callID)
	}

	// Enforce duty-phone whitelist BEFORE disconnecting AI to prevent toll-fraud to arbitrary external numbers.
	if mode == mcp.TransferModeDutyPhone {
		if target == "" {
			return mcp.TransferCallOutput{}, errors.New("voxd: target phone is required for duty_phone transfer")
		}
		if h.pgStore == nil {
			return mcp.TransferCallOutput{}, errors.New("voxd: postgres store required to validate duty phone")
		}
		allowed, err := h.pgStore.IsDutyPhoneAllowed(ctx, tenantID, target)
		if err != nil {
			return mcp.TransferCallOutput{}, fmt.Errorf("voxd: validate duty phone: %w", err)
		}
		if !allowed {
			h.writeCallAudit(ctx, tenantID, "call.transfer.denied", callID, map[string]any{
				"mode":   mode,
				"target": target,
				"reason": "duty_phone_not_in_whitelist",
			})
			return mcp.TransferCallOutput{}, errDutyPhoneForbidden
		}
	}

	// 1. Sever active AI voice session (<35ms).
	if h.bridge != nil {
		if dErr := h.bridge.DisconnectAI(callID); dErr != nil && h.logger != nil {
			h.logger.Warn("disconnect ai during transfer failed", slog.String("call_id", callID), slog.Any("err", dErr))
		}
	}

	// 2. Mark call resolution as human_takeover and build handoff summary.
	summary := reason
	if h.pgStore != nil {
		if c, cErr := h.pgStore.GetCallByAnyID(ctx, tenantID, callID); cErr == nil {
			if strings.TrimSpace(c.Summary) != "" && summary != "" {
				summary = reason + " | " + strings.TrimSpace(c.Summary)
			} else if strings.TrimSpace(c.Summary) != "" {
				summary = strings.TrimSpace(c.Summary)
			}
			if sErr := h.pgStore.SettleOutboundCall(ctx, tenantID, c.ID, "active", "human_takeover"); sErr != nil && h.logger != nil {
				h.logger.Warn("mark human_takeover failed", slog.String("call_id", c.ID), slog.Any("err", sErr))
			}
		} else if sErr := h.pgStore.SettleOutboundCall(ctx, tenantID, callID, "active", "human_takeover"); sErr != nil && !errors.Is(sErr, store.ErrNotFound) && h.logger != nil {
			h.logger.Warn("mark human_takeover failed", slog.String("call_id", callID), slog.Any("err", sErr))
		}
	}

	// 3. Broadcast handoff card to /workspace/phone.
	if h.hub != nil {
		h.hub.EmitCallTransfer(tenantID, callID, mode, target, reason, summary)
	}

	// 4. Execute seat bridge / slide-claim broadcast or duty_phone overflow.
	status := "ringing_seats"
	transferred := true
	switch mode {
	case mcp.TransferModeSeat:
		if target != "" {
			if h.bridge == nil {
				return mcp.TransferCallOutput{}, errors.New("voxd: media bridge unavailable for seat transfer")
			}
			if bErr := h.bridge.BridgeCall(ctx, tenantID, callID, target); bErr != nil {
				h.writeCallAudit(ctx, tenantID, "call.transfer", callID, map[string]any{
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
			return mcp.TransferCallOutput{}, errors.New("voxd: media bridge unavailable for duty_phone overflow")
		}
		res, oErr := h.bridge.OverflowCall(ctx, sip.OverflowRequest{
			TenantID:   tenantID,
			CallID:     callID,
			LegAUUID:   callID,
			DutyPhones: []string{target},
		})
		if oErr != nil {
			h.writeCallAudit(ctx, tenantID, "call.transfer", callID, map[string]any{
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

	h.writeCallAudit(ctx, tenantID, "call.transfer", callID, map[string]any{
		"mode":        mode,
		"target":      target,
		"reason":      reason,
		"status":      status,
		"transferred": transferred,
	})
	return mcp.TransferCallOutput{
		CallID:      callID,
		Mode:        mode,
		Target:      target,
		Status:      status,
		Transferred: transferred,
	}, nil
}

func (h *voxCallHub) writeCallAudit(ctx context.Context, tenantID, action, callID string, detail map[string]any) {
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
		return 0, fmt.Errorf("voxd: query queued call tenants: %w", err)
	}
	recovered := 0
	for _, tid := range tenants {
		if ctx.Err() != nil {
			return recovered, ctx.Err()
		}
		for {
			items, cErr := pgSt.ClaimQueuedCalls(ctx, tid, 50)
			if cErr != nil {
				return recovered, fmt.Errorf("voxd: claim queued calls for %s: %w", tid, cErr)
			}
			if len(items) == 0 {
				break
			}
			for _, it := range items {
				maxRetries, retryDelaySec := loadRouteRetryPolicy(ctx, pgSt, tid, it.RouteID)
				task := dialTaskFromQueuedItem(it, maxRetries, retryDelaySec)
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

func dialTaskFromQueuedItem(it store.QueuedCallItem, maxRetries, retryDelaySec int) trunk.DialTask {
	if maxRetries <= 0 {
		maxRetries = 2
	}
	if retryDelaySec <= 0 {
		retryDelaySec = 900
	}
	vars, custName := extractMetaVariables(it.Meta)
	return trunk.DialTask{
		TenantID:      strings.TrimSpace(it.TenantID),
		BatchID:       strings.TrimSpace(it.BatchID),
		CallID:        strings.TrimSpace(it.CallID),
		RouteID:       strings.TrimSpace(it.RouteID),
		TrunkID:       strings.TrimSpace(it.TrunkID),
		EntryID:       strings.TrimSpace(it.EntryID),
		Phone:         strings.TrimSpace(it.Callee),
		Name:          custName,
		AttemptNo:     it.AttemptNo,
		MaxRetries:    maxRetries,
		RetryDelaySec: retryDelaySec,
		Variables:     vars,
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
		if mr > 0 {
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
				return errors.New("voxd: no enabled tenant trunk and global fallback disabled")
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
	MediaBridge    *voxMediaBridge
	Metrics        *voxMetrics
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
			key := "vox:batch_abort:" + strings.TrimSpace(tenantID) + ":" + strings.TrimSpace(batchID)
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
				return errors.New("voxd: media bridge unavailable for outbound call")
			}
			activeESL := deps.MediaBridge.activeESL()
			if activeESL == nil {
				return errors.New("voxd: esl disconnected for outbound call")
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
			evPayload, mErr := json.Marshal(outbox.CallCompletedEvent{
				CallID:       task.CallID,
				EntryID:      task.EntryID,
				BatchID:      task.BatchID,
				Direction:    "outbound",
				Phone:        task.Phone,
				CustomerName: task.Name,
				DurationSec:  0,
				Resolution:   dbResolution,
				Summary:      strings.TrimSpace(reason),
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
	Targets        []callQueueTargetRecord `json:"targets"`
}

type callQueueTargetRecord struct {
	CallID    string         `json:"call_id"`
	EntryID   string         `json:"entry_id"`
	BriefID   string         `json:"brief_id"`
	Name      string         `json:"name"`
	Phone     string         `json:"phone"`
	Variables map[string]any `json:"variables"`
}

func enqueueCallQueueIntoDialPool(ctx context.Context, rec outbox.Record, pgSt *store.Store, pool *trunk.DialPool, metrics *voxMetrics, logger *slog.Logger) error {
	if metrics != nil {
		if low, freeB, ratio := metrics.CheckDiskLowSpace(); low {
			if logger != nil {
				logger.Warn("disk low-space guard rejecting bulk outbound batch",
					slog.Uint64("free_bytes", freeB),
					slog.Float64("free_pct", ratio*100.0),
					slog.String("outbox_id", rec.ID),
				)
			}
			return errors.New("voxd: bulk outbound paused due to low disk space")
		}
	}
	if pool == nil {
		return errors.New("voxd: dial pool not initialized")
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

		task := trunk.DialTask{
			TenantID:      tid,
			BatchID:       batchID,
			CallID:        callID,
			RouteID:       routeRef,
			TrunkID:       reqTrunkID,
			EntryID:       entryID,
			Phone:         phone,
			Name:          strings.TrimSpace(tgt.Name),
			AttemptNo:     1,
			MaxRetries:    maxRetries,
			RetryDelaySec: retryDelaySec,
			Variables:     strVars,
		}
		if err := pool.Submit(ctx, task); err != nil {
			return fmt.Errorf("submit dial task %s: %w", callID, err)
		}
	}
	return nil
}

// settleUnansweredOutboundLeg settles an unanswered or failed outbound leg on ESL CHANNEL_HANGUP_COMPLETE
// and enqueues TopicCallCompleted so ds-bot receives the hangup outcome.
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
	cause := strings.TrimSpace(ev.Header("Hangup-Cause"))
	summary := "外呼未接通"
	if cause != "" {
		summary = "外呼未接通（" + cause + "）"
	}
	payload, mErr := json.Marshal(outbox.CallCompletedEvent{
		CallID:      callID,
		EntryID:     strings.TrimSpace(ev.Header("variable_vox_entry_id")),
		BatchID:     strings.TrimSpace(ev.Header("variable_vox_batch_id")),
		Direction:   "outbound",
		Phone:       phone,
		DurationSec: 0,
		Resolution:  "unanswered",
		Summary:     summary,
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

func resolveInternalMediaWSURL(explicit string) string {
	if v := strings.TrimSpace(explicit); v != "" {
		return v
	}
	if envURL := strings.TrimSpace(os.Getenv("VOX_MEDIA_WS_URL")); envURL != "" {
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
