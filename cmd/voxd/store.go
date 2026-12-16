package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"vox/internal/kb"
	"vox/internal/llm"
	"vox/internal/mcp"
	"vox/internal/outbox"
	"vox/internal/seal"
	"vox/internal/seed"
	"vox/internal/sip"
	"vox/internal/speech"
	"vox/internal/store"
	"vox/internal/tenant"
)

var recordIDSeq atomic.Uint64

// pgStore bridges PostgreSQL 17 RLS *store.Store to mcp.Backend, outbox.Store, and seed.Store.
type pgStore struct {
	pg      *store.Store
	kbCli   *kb.Client
	edition string
}

// newPGStore creates a PostgreSQL-backed RuntimeStore implementation.
func newPGStore(pg *store.Store, kbCli *kb.Client, edition string) *pgStore {
	return &pgStore{
		pg:      pg,
		kbCli:   kbCli,
		edition: edition,
	}
}

func (a *pgStore) Close() {
	if a.pg != nil {
		a.pg.Close()
	}
}

// PGStore returns the underlying PostgreSQL RLS *store.Store when configured.
func (a *pgStore) PGStore() *store.Store {
	if a == nil {
		return nil
	}
	return a.pg
}

func (a *pgStore) BindRoute(ctx context.Context, tenantID string, in mcp.BindRouteInput) (mcp.BindRouteOutput, error) {
	dir := strings.ToLower(strings.TrimSpace(in.Direction))
	if dir == "" {
		dir = "inbound"
	}
	kbID := ""
	if len(in.KBIDs) > 0 {
		kbID = strings.Join(in.KBIDs, ",")
	}
	code := sanitizeCode(in.Pattern)
	rt, err := a.pg.BindRoute(ctx, tenantID, store.Route{
		ID:        code,
		Code:      code,
		Name:      in.Pattern,
		Direction: dir,
		DID:       in.Pattern,
		SpeechID:  in.PresetCode,
		SchemaID:  in.SchemaCode,
		KBID:      kbID,
		GroupID:   in.GroupID,
		Enabled:   true,
	})
	if err != nil {
		return mcp.BindRouteOutput{}, err
	}
	return mcp.BindRouteOutput{RouteID: rt.ID, Bound: rt.Enabled}, nil
}

func (a *pgStore) PutSchema(ctx context.Context, tenantID string, in mcp.PutSchemaInput) (mcp.PutSchemaOutput, error) {
	rawSpec, err := json.Marshal(in.Definition)
	if err != nil {
		return mcp.PutSchemaOutput{}, fmt.Errorf("marshal schema definition: %w", err)
	}
	title := strings.TrimSpace(in.Title)
	if title == "" {
		title = in.Code
	}
	sch, err := a.pg.PutSchema(ctx, tenantID, store.Schema{
		ID:           in.Code,
		Code:         in.Code,
		Title:        title,
		Version:      1,
		Spec:         rawSpec,
		NeedEvidence: true,
	})
	if err != nil {
		return mcp.PutSchemaOutput{}, err
	}
	return mcp.PutSchemaOutput{SchemaID: sch.ID, Version: sch.Version}, nil
}

func (a *pgStore) PutGuard(ctx context.Context, tenantID string, in mcp.PutGuardInput) (mcp.PutGuardOutput, error) {
	grd, err := a.pg.PutGuard(ctx, tenantID, store.Guard{
		ID:         in.Code,
		Code:       in.Code,
		Phrases:    in.Keywords,
		Action:     in.Action,
		Reply:      in.ReplyText,
		TransferTo: in.TransferTarget,
		Enabled:    true,
	})
	if err != nil {
		return mcp.PutGuardOutput{}, err
	}
	return mcp.PutGuardOutput{GuardID: grd.ID, KeywordCount: len(grd.Phrases)}, nil
}

func (a *pgStore) FindEntry(ctx context.Context, tenantID string, in mcp.FindEntryInput) (mcp.FindEntryOutput, error) {
	limit := in.Limit
	if limit <= 0 {
		limit = 8
	}
	seen := make(map[string]struct{}, limit*2)
	items := make([]mcp.EntryItem, 0, limit)

	// 1. Self-contained PG hybrid KB (with optional WeKnora RRF fusion when configured).
	if a.pg != nil || a.kbCli != nil {
		retriever := kb.NewHybridRetriever(a.pg, a.kbCli)
		if res, kErr := retriever.Search(ctx, kb.HybridSearchRequest{
			TenantID:         tenantID,
			Query:            in.Query,
			Limit:            limit,
			KnowledgeBaseIDs: in.KnowledgeBaseIDs,
		}); kErr == nil {
			for _, h := range res.Hits {
				if _, dup := seen[h.ID]; dup {
					continue
				}
				seen[h.ID] = struct{}{}
				title := h.DocTitle
				if h.Heading != "" {
					title = strings.TrimSpace(title + " " + h.Heading)
				}
				items = append(items, mcp.EntryItem{
					ID:      h.ID,
					Title:   title,
					Content: h.Content,
					Score:   h.Score,
				})
			}
		}
	}

	// 2. Customer directory entries under tenant RLS.
	if a.pg != nil {
		entries, err := a.pg.FindEntries(ctx, tenantID, store.EntryQuery{
			Query: in.Query,
			Limit: limit,
		})
		if err != nil && len(items) == 0 {
			return mcp.FindEntryOutput{}, err
		}
		for _, e := range entries {
			if _, dup := seen[e.ID]; dup {
				continue
			}
			seen[e.ID] = struct{}{}
			items = append(items, mcp.EntryItem{
				ID:      e.ID,
				Title:   e.Name,
				Content: strings.TrimSpace(e.Phone + " " + e.Tags),
				Score:   1.0,
			})
		}
	}

	if len(items) > limit {
		items = items[:limit]
	}
	return mcp.FindEntryOutput{Items: items}, nil
}

func (a *pgStore) GetSchedule(ctx context.Context, tenantID string, in mcp.GetScheduleInput) (mcp.GetScheduleOutput, error) {
	rows, err := a.pg.GetSchedules(ctx, tenantID, store.ScheduleFilter{
		ResourceID: in.ResourceID,
		FromDate:   in.SlotDate,
		ToDate:     in.SlotDate,
	})
	if err != nil {
		return mcp.GetScheduleOutput{}, err
	}
	slots := make([]mcp.ScheduleSlot, 0, len(rows))
	for _, r := range rows {
		if in.SlotCode != "" && r.SlotWindow != in.SlotCode {
			continue
		}
		slots = append(slots, mcp.ScheduleSlot{
			ResourceID: r.ResourceID,
			SlotDate:   r.SlotDate,
			SlotCode:   r.SlotWindow,
			Status:     r.Status,
			Capacity:   r.QuotaTotal,
			SourceRank: r.SourceRank,
			Reason:     r.Reason,
		})
	}
	return mcp.GetScheduleOutput{Slots: slots}, nil
}

func (a *pgStore) PutSchedule(ctx context.Context, tenantID string, in mcp.PutScheduleInput) (mcp.PutScheduleOutput, error) {
	rank := in.SourceRank
	if rank > 3 {
		rank = 3
	}
	res, err := a.pg.PutSchedule(ctx, tenantID, store.Schedule{
		ResourceID: in.ResourceID,
		SlotDate:   in.SlotDate,
		SlotWindow: in.SlotCode,
		Status:     in.Status,
		QuotaTotal: in.Capacity,
		SourceRank: rank,
		Reason:     in.Reason,
	})
	if err != nil {
		if errors.Is(err, store.ErrRankLocked) {
			return mcp.PutScheduleOutput{}, fmt.Errorf("%w: %v", mcp.ErrScheduleRankLocked, err)
		}
		return mcp.PutScheduleOutput{}, err
	}
	out := mcp.PutScheduleOutput{
		ResourceID: res.Schedule.ResourceID,
		SlotDate:   res.Schedule.SlotDate,
		SlotCode:   res.Schedule.SlotWindow,
		Status:     res.Schedule.Status,
		SourceRank: res.Schedule.SourceRank,
	}
	if res.OutboxID > 0 {
		out.OutboxEnqueued = true
		out.OutboxID = strconv.FormatInt(res.OutboxID, 10)
	}
	return out, nil
}

func (a *pgStore) SaveRecord(ctx context.Context, tenantID string, in mcp.SaveRecordInput) (mcp.SaveRecordOutput, error) {
	if in.Channel != mcp.RightEvidenceChannel {
		return mcp.SaveRecordOutput{}, mcp.ErrRightChannelRequired
	}
	rawPayload, err := json.Marshal(in.Payload)
	if err != nil {
		return mcp.SaveRecordOutput{}, fmt.Errorf("marshal record payload: %w", err)
	}
	recID := fmt.Sprintf("rec_%s_%d", in.CallID, recordIDSeq.Add(1))
	saved, err := a.pg.SaveRecord(ctx, tenantID, store.Record{
		ID:       recID,
		CallID:   in.CallID,
		SchemaID: in.SchemaCode,
		Data:     rawPayload,
		Evidence: []store.EvidenceItem{
			{
				Field:        "primary",
				UtteranceSeq: in.UtteranceSeq,
				Quote:        in.Quote,
			},
		},
	})
	if err != nil {
		if errors.Is(err, store.ErrLeftChannelEvidence) {
			return mcp.SaveRecordOutput{}, fmt.Errorf("%w: %v", mcp.ErrRightChannelRequired, err)
		}
		return mcp.SaveRecordOutput{}, err
	}
	return mcp.SaveRecordOutput{
		RecordID: saved.ID,
		Channel:  mcp.RightEvidenceChannel,
	}, nil
}

func (a *pgStore) SendSMS(ctx context.Context, tenantID string, in mcp.SendSMSInput) (mcp.SendSMSOutput, error) {
	raw, err := json.Marshal(in)
	if err != nil {
		return mcp.SendSMSOutput{}, err
	}
	dedup := strings.TrimSpace(in.IdempotencyKey)
	if dedup == "" {
		dedup = fmt.Sprintf("sms:%s:%d", in.TemplateCode, recordIDSeq.Add(1))
	}
	ob, err := a.pg.EnqueueOutbox(ctx, tenantID, store.OutboxItem{
		Topic:    outbox.TopicSMS,
		DedupKey: dedup,
		Payload:  raw,
	})
	if err != nil {
		return mcp.SendSMSOutput{}, err
	}
	return mcp.SendSMSOutput{OutboxID: strconv.FormatInt(ob.ID, 10), Status: ob.Status}, nil
}

func (a *pgStore) PushAlert(ctx context.Context, tenantID string, in mcp.PushAlertInput) (mcp.PushAlertOutput, error) {
	raw, err := json.Marshal(map[string]any{
		"group_id": in.GroupID,
		"severity": in.Severity,
		"summary":  in.Summary,
		"call_id":  in.CallID,
		"payload":  in.Detail,
	})
	if err != nil {
		return mcp.PushAlertOutput{}, err
	}
	dedup := strings.TrimSpace(in.IdempotencyKey)
	if dedup == "" {
		dedup = fmt.Sprintf("alert:%s:%d", in.GroupID, recordIDSeq.Add(1))
	}
	ob, err := a.pg.EnqueueOutbox(ctx, tenantID, store.OutboxItem{
		Topic:    outbox.TopicAlertEvent,
		GroupID:  in.GroupID,
		DedupKey: dedup,
		Payload:  raw,
	})
	if err != nil {
		return mcp.PushAlertOutput{}, err
	}
	return mcp.PushAlertOutput{OutboxID: strconv.FormatInt(ob.ID, 10), Status: ob.Status}, nil
}

func (a *pgStore) QueueCalls(ctx context.Context, tenantID string, in mcp.QueueCallsInput) (mcp.QueueCallsOutput, error) {
	dedup := strings.TrimSpace(in.IdempotencyKey)
	if dedup == "" {
		dedup = fmt.Sprintf("calls:%s:%d", sanitizeCode(in.RoutePattern), recordIDSeq.Add(1))
	}
	batchID := "bat_" + store.NewUUIDv7()
	queuedTargets := make([]callQueueTargetRecord, 0, len(in.Targets))
	for _, tgt := range in.Targets {
		phone := strings.TrimSpace(tgt.Phone)
		if phone == "" {
			continue
		}
		nameHint := firstNonEmpty(stringifyAny(tgt.Variables["name"]), stringifyAny(tgt.Variables["customer_name"]))
		fallbackName := nameHint
		if fallbackName == "" {
			fallbackName = "外呼客户"
		}
		ent, _, eErr := a.pg.EnsureEntryByPhone(ctx, tenantID, phone, fallbackName)
		if eErr != nil {
			return mcp.QueueCallsOutput{}, eErr
		}
		if ent.OptOut {
			continue
		}

		callID := store.NewUUIDv7()
		if cidRaw := stringifyAny(tgt.Variables["call_id"]); cidRaw != "" {
			callID = cidRaw
		}
		metaObj := map[string]any{
			"batch_id":      batchID,
			"customer_name": ent.Name,
		}
		if len(tgt.Variables) > 0 {
			metaObj["variables"] = tgt.Variables
			if reason := stringifyAny(tgt.Variables["callback_reason"]); reason != "" {
				metaObj["callback_reason"] = reason
			}
			if briefID := stringifyAny(tgt.Variables["brief_id"]); briefID != "" {
				metaObj["brief_id"] = briefID
			}
		}
		metaBytes, mErr := json.Marshal(metaObj)
		if mErr != nil {
			return mcp.QueueCallsOutput{}, mErr
		}
		if _, cErr := a.pg.CreateCall(ctx, tenantID, store.Call{
			ID:        callID,
			BatchID:   batchID,
			EntryID:   ent.ID,
			Direction: "outbound",
			Caller:    firstNonEmpty(in.RoutePattern, "outbound_pool"),
			Callee:    phone,
			Status:    "queued",
			Meta:      metaBytes,
		}); cErr != nil {
			return mcp.QueueCallsOutput{}, cErr
		}
		queuedTargets = append(queuedTargets, callQueueTargetRecord{
			CallID:    callID,
			EntryID:   ent.ID,
			BriefID:   stringifyAny(tgt.Variables["brief_id"]),
			Name:      ent.Name,
			Phone:     phone,
			Variables: tgt.Variables,
		})
	}
	if len(queuedTargets) == 0 {
		return mcp.QueueCallsOutput{
			BatchOutboxID: "",
			QueuedCount:   0,
		}, nil
	}
	raw, err := json.Marshal(callQueuePayload{
		RoutePattern:   in.RoutePattern,
		IdempotencyKey: dedup,
		BatchID:        batchID,
		Targets:        queuedTargets,
	})
	if err != nil {
		return mcp.QueueCallsOutput{}, err
	}
	ob, err := a.pg.EnqueueOutbox(ctx, tenantID, store.OutboxItem{
		Topic:    outbox.TopicCallQueue,
		DedupKey: dedup,
		Payload:  raw,
	})
	if err != nil {
		return mcp.QueueCallsOutput{}, err
	}
	return mcp.QueueCallsOutput{
		BatchOutboxID: strconv.FormatInt(ob.ID, 10),
		QueuedCount:   len(queuedTargets),
	}, nil
}

func (a *pgStore) ClaimPendingOutbox(ctx context.Context, limit int) ([]outbox.Record, error) {
	tid := tenant.LocalID
	if a.edition == string(tenant.ModeCloud) {
		if resolved, err := tenant.ResolveID(ctx, tenant.ModeCloud); err == nil && resolved != "" {
			tid = resolved
		} else {
			return nil, nil
		}
	}
	items, err := a.pg.ClaimOutbox(ctx, tid, limit, 30*time.Second)
	if err != nil {
		return nil, err
	}
	recs := make([]outbox.Record, 0, len(items))
	for _, it := range items {
		recs = append(recs, outbox.Record{
			ID:             strconv.FormatInt(it.ID, 10),
			TenantID:       it.TenantID,
			Topic:          it.Topic,
			IdempotencyKey: it.DedupKey,
			Payload:        it.Payload,
			Attempts:       it.Attempts,
		})
	}
	return recs, nil
}

func (a *pgStore) MarkOutboxSent(ctx context.Context, tenantID, outboxID string) error {
	id, err := strconv.ParseInt(outboxID, 10, 64)
	if err != nil {
		return fmt.Errorf("parse outbox id %q: %w", outboxID, err)
	}
	return a.pg.MarkOutboxSent(ctx, tenantID, id)
}

func (a *pgStore) MarkOutboxFailed(ctx context.Context, tenantID, outboxID, reason string, _ time.Time) error {
	id, err := strconv.ParseInt(outboxID, 10, 64)
	if err != nil {
		return fmt.Errorf("parse outbox id %q: %w", outboxID, err)
	}
	return a.pg.MarkOutboxFailed(ctx, tenantID, id, reason)
}

func (a *pgStore) UpsertSpeechCfg(ctx context.Context, tenantID string, cfg seed.SpeechCfg) error {
	bargeMS := 160
	if !cfg.BargeIn {
		bargeMS = 10000
	}
	_, err := a.pg.UpsertSpeechCfg(ctx, tenantID, store.SpeechCfg{
		ID:        cfg.Code,
		Code:      cfg.Code,
		Name:      cfg.Code,
		IsDefault: true,
		ASRKind:   "asrserve",
		ASRURL:    "http://127.0.0.1:8001",
		TTSKind:   "cosyvoice",
		TTSURL:    "http://127.0.0.1:8002",
		Speed:     1.0,
		SilenceMS: cfg.VADHangoverMS,
		BargeMS:   bargeMS,
	})
	return err
}

func (a *pgStore) UpsertSchema(ctx context.Context, tenantID string, spec seed.SchemaSpec) error {
	_, err := a.pg.PutSchema(ctx, tenantID, store.Schema{
		ID:           spec.Code,
		Code:         spec.Code,
		Title:        spec.Title,
		Version:      1,
		Spec:         json.RawMessage(spec.SchemaJSON),
		NeedEvidence: spec.RequireRightChannel,
	})
	return err
}

func (a *pgStore) UpsertGuard(ctx context.Context, tenantID string, spec seed.GuardSpec) error {
	_, err := a.pg.PutGuard(ctx, tenantID, store.Guard{
		ID:         spec.Code,
		Code:       spec.Code,
		Phrases:    spec.Keywords,
		Action:     spec.Action,
		Reply:      spec.ReplyText,
		TransferTo: spec.TransferTarget,
		Enabled:    true,
	})
	return err
}

func (a *pgStore) UpsertResource(ctx context.Context, tenantID string, spec seed.ResourceSpec) error {
	_, err := a.pg.UpsertResource(ctx, tenantID, store.Resource{
		ID:       spec.ID,
		Kind:     spec.Kind,
		Code:     spec.ID,
		Name:     spec.Name,
		Capacity: spec.Capacity,
		Active:   true,
	})
	return err
}

func (a *pgStore) UpsertSchedule(ctx context.Context, tenantID string, spec seed.ScheduleSpec) (bool, error) {
	rank := spec.SourceRank
	if rank > 3 {
		rank = 3
	}
	_, err := a.pg.PutSchedule(ctx, tenantID, store.Schedule{
		ResourceID: spec.ResourceID,
		SlotDate:   spec.SlotDate,
		SlotWindow: spec.SlotCode,
		Status:     spec.Status,
		QuotaTotal: spec.Capacity,
		SourceRank: rank,
	})
	if err != nil {
		if errors.Is(err, store.ErrRankLocked) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func (a *pgStore) UpsertRoute(ctx context.Context, tenantID string, spec seed.RouteSpec) error {
	dir := strings.ToLower(strings.TrimSpace(spec.Direction))
	if dir == "" {
		dir = "inbound"
	}
	code := sanitizeCode(spec.Pattern)
	_, err := a.pg.BindRoute(ctx, tenantID, store.Route{
		ID:        code,
		Code:      code,
		Name:      spec.Pattern,
		Direction: dir,
		DID:       spec.Pattern,
		SpeechID:  spec.PresetCode,
		SchemaID:  spec.SchemaCode,
		KBID:      strings.Join(spec.KBIDs, ","),
		GroupID:   spec.GroupID,
		Enabled:   true,
	})
	return err
}

func (a *pgStore) UpsertGroup(ctx context.Context, tenantID string, spec seed.GroupSpec) error {
	if a == nil || a.pg == nil {
		return errors.New("voxd: pg store unavailable")
	}
	if strings.EqualFold(strings.TrimSpace(spec.Role), "sys_diag") || strings.TrimSpace(spec.ID) == "grp_sys_diag" {
		return a.pg.MergeTenantMeta(ctx, tenantID, a.edition, map[string]any{
			"diag_seed_group_id": spec.ID,
			"diag_group_name":    spec.Name,
			"diag_bot_name":      spec.BotName,
		}, "")
	}
	return a.pg.MergeTenantMeta(ctx, tenantID, a.edition, map[string]any{
		"seed_group_id":   spec.ID,
		"seed_group_name": spec.Name,
		"bot_name":        spec.BotName,
	}, spec.ID)
}

// MergeTenantMeta atomically merges tenant metadata JSONB without read-modify-write races.
func (a *pgStore) MergeTenantMeta(ctx context.Context, tenantID string, patch map[string]any, setGroupID string) error {
	if a == nil || a.pg == nil {
		return errors.New("voxd: pg store unavailable")
	}
	return a.pg.MergeTenantMeta(ctx, tenantID, a.edition, patch, setGroupID)
}

// GetTenant loads the single tenant row under RLS.
func (a *pgStore) GetTenant(ctx context.Context, tenantID string) (store.Tenant, error) {
	if a == nil || a.pg == nil {
		return store.Tenant{}, errors.New("voxd: pg store unavailable")
	}
	return a.pg.GetTenant(ctx, tenantID)
}

func sanitizeCode(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "route_default"
	}
	var b strings.Builder
	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' {
			b.WriteByte(c)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

// storeCredBridge adapts *store.Store.ResolveProviderCreds to llm.CredResolver and speech.SpeechCredResolver.
type storeCredBridge struct {
	pg *store.Store
}

func (b *storeCredBridge) ResolveProviderCreds(ctx context.Context, tenantID, category, explicitCredID string) ([]llm.CredEntry, bool, error) {
	if b == nil || b.pg == nil {
		return nil, true, nil
	}
	chain, err := b.pg.ResolveProviderCreds(ctx, tenantID, category, explicitCredID)
	if err != nil {
		return nil, false, err
	}
	out := make([]llm.CredEntry, 0, len(chain.Creds))
	for _, c := range chain.Creds {
		out = append(out, llm.CredEntry{
			ID:                  c.CredID,
			TenantID:            c.TenantID,
			Category:            c.Category,
			Protocol:            c.Protocol,
			Name:                c.Name,
			BaseURL:             c.BaseURL,
			ModelName:           c.ModelName,
			AuthScheme:          c.AuthScheme,
			AuthHeader:          c.AuthHeader,
			ExtraCfg:            decodeExtraCfgMap(c.ExtraCfg),
			SecretEnc:           c.SecretEnc,
			ManagedBy:           c.ManagedBy,
			Priority:            int(c.Priority),
			IsDefault:           c.IsDefault,
			DEKWrap:             nonEmptyBytes(c.DEKWrap, chain.DEKWrap),
			ModelMode:           firstNonEmpty(c.ModelMode, chain.ModelMode),
			AllowGlobalFallback: chain.AllowGlobalFallback,
			CredEpoch:           chain.CredEpoch,
		})
	}
	return out, chain.AllowGlobalFallback, nil
}

func (b *storeCredBridge) ResolveSpeechCreds(ctx context.Context, tenantID, category, explicitCredID string) ([]speech.SpeechCred, bool, error) {
	if b == nil || b.pg == nil {
		return nil, true, nil
	}
	chain, err := b.pg.ResolveProviderCreds(ctx, tenantID, category, explicitCredID)
	if err != nil {
		return nil, false, err
	}
	out := make([]speech.SpeechCred, 0, len(chain.Creds))
	for _, c := range chain.Creds {
		out = append(out, speech.SpeechCred{
			ID:                  c.CredID,
			TenantID:            c.TenantID,
			Category:            c.Category,
			Protocol:            c.Protocol,
			Name:                c.Name,
			BaseURL:             c.BaseURL,
			ModelName:           c.ModelName,
			AuthScheme:          c.AuthScheme,
			AuthHeader:          c.AuthHeader,
			ExtraCfg:            decodeExtraCfgMap(c.ExtraCfg),
			SecretEnc:           c.SecretEnc,
			ManagedBy:           c.ManagedBy,
			Priority:            int(c.Priority),
			IsDefault:           c.IsDefault,
			DEKWrap:             nonEmptyBytes(c.DEKWrap, chain.DEKWrap),
			ModelMode:           firstNonEmpty(c.ModelMode, chain.ModelMode),
			AllowGlobalFallback: chain.AllowGlobalFallback,
			CredEpoch:           chain.CredEpoch,
		})
	}
	return out, chain.AllowGlobalFallback, nil
}

// vaultSecretOpener adapts *seal.Vault.BorrowSecret to llm.SecretOpener and speech.SpeechSecretOpener.
type vaultSecretOpener struct {
	vault *seal.Vault
}

func (o *vaultSecretOpener) BorrowSecret(_ context.Context, tenantID, kind, managedBy, recordID string, dekWrap, cipher []byte, fn func(plain []byte) error) error {
	if o == nil || o.vault == nil {
		return seal.ErrVaultKeyMissing
	}
	return o.vault.BorrowSecret(dekWrap, seal.CredAAD{
		TenantID:  tenantID,
		Kind:      kind,
		ManagedBy: managedBy,
		RecordID:  recordID,
	}, cipher, fn)
}

func decodeExtraCfgMap(raw json.RawMessage) map[string]any {
	if len(raw) == 0 {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil
	}
	return m
}

func nonEmptyBytes(a, b []byte) []byte {
	if len(a) > 0 {
		return a
	}
	return b
}

func loadTenantTrunkSnapshots(ctx context.Context, pg *store.Store, tenantID string) ([]sip.TrunkSnapshot, error) {
	if pg == nil {
		return nil, nil
	}
	trunks, err := pg.ListTrunks(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	out := make([]sip.TrunkSnapshot, 0, len(trunks))
	for _, tr := range trunks {
		snap := sip.TrunkSnapshot{
			TenantID:      tr.TenantID,
			TrunkID:       tr.ID,
			Mode:          tr.Mode,
			Host:          tr.Host,
			Port:          tr.Port,
			Transport:     tr.Transport,
			AuthUser:      tr.AuthUser,
			Callers:       tr.Callers,
			RegSourceAddr: tr.RegSourceAddr,
			ConfigRev:     tr.ConfigRev,
			Enabled:       tr.Enabled,
		}
		if tr.RegExpiresAt != nil {
			snap.RegExpiresAt = *tr.RegExpiresAt
		}
		out = append(out, snap)
	}
	return out, nil
}
