package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"vox/internal/kb"
	"vox/internal/mcp"
	"vox/internal/outbox"
	"vox/internal/seed"
	"vox/internal/store"
	"vox/internal/tenant"
)

var recordIDSeq atomic.Uint64

// PGStoreAdapter bridges PostgreSQL 17 RLS *store.Store to mcp.Backend, outbox.Store, and seed.Store.
type PGStoreAdapter struct {
	pg      *store.Store
	kbCli   *kb.Client
	edition string
}

// NewPGStoreAdapter creates a PostgreSQL-backed UnifiedStore implementation.
func NewPGStoreAdapter(pg *store.Store, kbCli *kb.Client, edition string) *PGStoreAdapter {
	return &PGStoreAdapter{
		pg:      pg,
		kbCli:   kbCli,
		edition: edition,
	}
}

func (a *PGStoreAdapter) Close() {
	if a.pg != nil {
		a.pg.Close()
	}
}

// PGStore returns the underlying PostgreSQL RLS *store.Store when configured.
func (a *PGStoreAdapter) PGStore() *store.Store {
	if a == nil {
		return nil
	}
	return a.pg
}

func (a *PGStoreAdapter) BindRoute(ctx context.Context, tenantID string, in mcp.BindRouteInput) (mcp.BindRouteOutput, error) {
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

func (a *PGStoreAdapter) PutSchema(ctx context.Context, tenantID string, in mcp.PutSchemaInput) (mcp.PutSchemaOutput, error) {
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

func (a *PGStoreAdapter) PutGuard(ctx context.Context, tenantID string, in mcp.PutGuardInput) (mcp.PutGuardOutput, error) {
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

func (a *PGStoreAdapter) FindEntry(ctx context.Context, tenantID string, in mcp.FindEntryInput) (mcp.FindEntryOutput, error) {
	if a.kbCli != nil && len(in.KnowledgeBaseIDs) > 0 {
		hits, err := a.kbCli.Search(ctx, kb.SearchRequest{
			Query:            in.Query,
			KnowledgeBaseIDs: in.KnowledgeBaseIDs,
		})
		if err != nil {
			return mcp.FindEntryOutput{}, err
		}
		items := make([]mcp.EntryItem, 0, len(hits))
		for _, h := range hits {
			items = append(items, mcp.EntryItem{
				ID:      h.ID,
				Title:   h.KnowledgeTitle,
				Content: h.Content,
				Score:   h.Score,
			})
		}
		return mcp.FindEntryOutput{Items: items}, nil
	}

	entries, err := a.pg.FindEntries(ctx, tenantID, store.EntryQuery{
		Query: in.Query,
		Limit: in.Limit,
	})
	if err != nil {
		return mcp.FindEntryOutput{}, err
	}
	items := make([]mcp.EntryItem, 0, len(entries))
	for _, e := range entries {
		items = append(items, mcp.EntryItem{
			ID:      e.ID,
			Title:   e.Name,
			Content: e.Phone + " " + e.Tags,
			Score:   1.0,
		})
	}
	return mcp.FindEntryOutput{Items: items}, nil
}

func (a *PGStoreAdapter) GetSchedule(ctx context.Context, tenantID string, in mcp.GetScheduleInput) (mcp.GetScheduleOutput, error) {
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

func (a *PGStoreAdapter) PutSchedule(ctx context.Context, tenantID string, in mcp.PutScheduleInput) (mcp.PutScheduleOutput, error) {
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

func (a *PGStoreAdapter) SaveRecord(ctx context.Context, tenantID string, in mcp.SaveRecordInput) (mcp.SaveRecordOutput, error) {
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

func (a *PGStoreAdapter) SendSMS(ctx context.Context, tenantID string, in mcp.SendSMSInput) (mcp.SendSMSOutput, error) {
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

func (a *PGStoreAdapter) PushAlert(ctx context.Context, tenantID string, in mcp.PushAlertInput) (mcp.PushAlertOutput, error) {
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

func (a *PGStoreAdapter) QueueCalls(ctx context.Context, tenantID string, in mcp.QueueCallsInput) (mcp.QueueCallsOutput, error) {
	raw, err := json.Marshal(in)
	if err != nil {
		return mcp.QueueCallsOutput{}, err
	}
	dedup := strings.TrimSpace(in.IdempotencyKey)
	if dedup == "" {
		dedup = fmt.Sprintf("calls:%s:%d", sanitizeCode(in.RoutePattern), recordIDSeq.Add(1))
	}
	for idx, tgt := range in.Targets {
		callID := fmt.Sprintf("%s_%d", dedup, idx+1)
		var metaBytes []byte
		if len(tgt.Variables) > 0 {
			mBytes, mErr := json.Marshal(tgt.Variables)
			if mErr != nil {
				return mcp.QueueCallsOutput{}, mErr
			}
			metaBytes = mBytes
		}
		if _, cErr := a.pg.CreateCall(ctx, tenantID, store.Call{
			ID:        callID,
			Direction: "outbound",
			Caller:    in.RoutePattern,
			Callee:    tgt.Phone,
			Status:    "queued",
			Meta:      metaBytes,
		}); cErr != nil {
			return mcp.QueueCallsOutput{}, cErr
		}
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
		QueuedCount:   len(in.Targets),
	}, nil
}

func (a *PGStoreAdapter) ClaimPendingOutbox(ctx context.Context, limit int) ([]outbox.Record, error) {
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

func (a *PGStoreAdapter) MarkOutboxSent(ctx context.Context, tenantID, outboxID string) error {
	id, err := strconv.ParseInt(outboxID, 10, 64)
	if err != nil {
		return fmt.Errorf("parse outbox id %q: %w", outboxID, err)
	}
	return a.pg.MarkOutboxSent(ctx, tenantID, id)
}

func (a *PGStoreAdapter) MarkOutboxFailed(ctx context.Context, tenantID, outboxID, reason string, _ time.Time) error {
	id, err := strconv.ParseInt(outboxID, 10, 64)
	if err != nil {
		return fmt.Errorf("parse outbox id %q: %w", outboxID, err)
	}
	return a.pg.MarkOutboxFailed(ctx, tenantID, id, reason)
}

func (a *PGStoreAdapter) UpsertSpeechCfg(ctx context.Context, tenantID string, cfg seed.SpeechCfg) error {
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

func (a *PGStoreAdapter) UpsertSchema(ctx context.Context, tenantID string, spec seed.SchemaSpec) error {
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

func (a *PGStoreAdapter) UpsertGuard(ctx context.Context, tenantID string, spec seed.GuardSpec) error {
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

func (a *PGStoreAdapter) UpsertResource(ctx context.Context, tenantID string, spec seed.ResourceSpec) error {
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

func (a *PGStoreAdapter) UpsertSchedule(ctx context.Context, tenantID string, spec seed.ScheduleSpec) (bool, error) {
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

func (a *PGStoreAdapter) UpsertRoute(ctx context.Context, tenantID string, spec seed.RouteSpec) error {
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

func (a *PGStoreAdapter) UpsertGroup(ctx context.Context, tenantID string, spec seed.GroupSpec) error {
	metaBytes, err := json.Marshal(map[string]any{
		"seed_group_id":   spec.ID,
		"seed_group_name": spec.Name,
		"bot_name":        spec.BotName,
	})
	if err != nil {
		return err
	}
	_, err = a.pg.UpsertTenant(ctx, store.Tenant{
		TenantID: tenantID,
		Name:     tenantID,
		Edition:  a.edition,
		GroupID:  spec.ID,
		Meta:     metaBytes,
	})
	return err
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

// --- In-memory fallback UnifiedStore for standalone unit assembly when DATABASE_URL is omitted ---

type outboxState struct {
	rec    outbox.Record
	status string
	nextAt time.Time
}

type localUnifiedStore struct {
	mu        sync.Mutex
	seq       int
	kbCli     *kb.Client
	speech    map[string]seed.SpeechCfg
	schemas   map[string]mcp.PutSchemaInput
	guards    map[string]mcp.PutGuardInput
	resources map[string]seed.ResourceSpec
	schedules map[string]mcp.ScheduleSlot
	routes    map[string]mcp.BindRouteInput
	groups    map[string]seed.GroupSpec
	records   map[string]mcp.SaveRecordInput
	outboxLog []*outboxState
}

func newLocalUnifiedStore(kbCli *kb.Client) *localUnifiedStore {
	return &localUnifiedStore{
		kbCli:     kbCli,
		speech:    make(map[string]seed.SpeechCfg),
		schemas:   make(map[string]mcp.PutSchemaInput),
		guards:    make(map[string]mcp.PutGuardInput),
		resources: make(map[string]seed.ResourceSpec),
		schedules: make(map[string]mcp.ScheduleSlot),
		routes:    make(map[string]mcp.BindRouteInput),
		groups:    make(map[string]seed.GroupSpec),
		records:   make(map[string]mcp.SaveRecordInput),
	}
}

func (s *localUnifiedStore) Close() {
	s.mu.Lock()
	s.outboxLog = nil
	s.mu.Unlock()
}

func (s *localUnifiedStore) nextID(prefix string) string {
	s.seq++
	return fmt.Sprintf("%s-%d", prefix, s.seq)
}

func (s *localUnifiedStore) enqueueLocked(tenantID, topic, idem string, payload any) (string, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	id := s.nextID("ob")
	if idem == "" {
		idem = id
	}
	s.outboxLog = append(s.outboxLog, &outboxState{
		rec: outbox.Record{
			ID:             id,
			TenantID:       tenantID,
			Topic:          topic,
			IdempotencyKey: idem,
			Payload:        raw,
		},
		status: "PENDING",
	})
	return id, nil
}

func (s *localUnifiedStore) BindRoute(_ context.Context, tenantID string, in mcp.BindRouteInput) (mcp.BindRouteOutput, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.routes[tenantID+"|"+in.Pattern] = in
	return mcp.BindRouteOutput{RouteID: s.nextID("rt"), Bound: true}, nil
}

func (s *localUnifiedStore) PutSchema(_ context.Context, tenantID string, in mcp.PutSchemaInput) (mcp.PutSchemaOutput, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.schemas[tenantID+"|"+in.Code] = in
	return mcp.PutSchemaOutput{SchemaID: s.nextID("sch"), Version: 1}, nil
}

func (s *localUnifiedStore) PutGuard(_ context.Context, tenantID string, in mcp.PutGuardInput) (mcp.PutGuardOutput, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.guards[tenantID+"|"+in.Code] = in
	return mcp.PutGuardOutput{GuardID: s.nextID("grd"), KeywordCount: len(in.Keywords)}, nil
}

func (s *localUnifiedStore) FindEntry(ctx context.Context, _ string, in mcp.FindEntryInput) (mcp.FindEntryOutput, error) {
	if s.kbCli != nil && len(in.KnowledgeBaseIDs) > 0 {
		hits, err := s.kbCli.Search(ctx, kb.SearchRequest{
			Query:            in.Query,
			KnowledgeBaseIDs: in.KnowledgeBaseIDs,
		})
		if err != nil {
			return mcp.FindEntryOutput{}, err
		}
		items := make([]mcp.EntryItem, 0, len(hits))
		for _, h := range hits {
			items = append(items, mcp.EntryItem{
				ID:      h.ID,
				Title:   h.KnowledgeTitle,
				Content: h.Content,
				Score:   h.Score,
			})
		}
		return mcp.FindEntryOutput{Items: items}, nil
	}
	return mcp.FindEntryOutput{Items: []mcp.EntryItem{}}, nil
}

func (s *localUnifiedStore) GetSchedule(_ context.Context, tenantID string, in mcp.GetScheduleInput) (mcp.GetScheduleOutput, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	prefix := tenantID + "|" + in.ResourceID + "|" + in.SlotDate + "|"
	var out []mcp.ScheduleSlot
	for k, v := range s.schedules {
		if !strings.HasPrefix(k, prefix) {
			continue
		}
		if in.SlotCode != "" && v.SlotCode != in.SlotCode {
			continue
		}
		out = append(out, v)
	}
	return mcp.GetScheduleOutput{Slots: out}, nil
}

func (s *localUnifiedStore) PutSchedule(_ context.Context, tenantID string, in mcp.PutScheduleInput) (mcp.PutScheduleOutput, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := tenantID + "|" + in.ResourceID + "|" + in.SlotDate + "|" + in.SlotCode
	existing, exists := s.schedules[key]
	if exists && in.SourceRank < existing.SourceRank {
		return mcp.PutScheduleOutput{}, mcp.ErrScheduleRankLocked
	}
	prev := ""
	if exists {
		prev = existing.Status
	}
	s.schedules[key] = mcp.ScheduleSlot{
		ResourceID: in.ResourceID,
		SlotDate:   in.SlotDate,
		SlotCode:   in.SlotCode,
		Status:     in.Status,
		Capacity:   in.Capacity,
		SourceRank: in.SourceRank,
		Reason:     in.Reason,
	}
	out := mcp.PutScheduleOutput{
		ResourceID:     in.ResourceID,
		SlotDate:       in.SlotDate,
		SlotCode:       in.SlotCode,
		PreviousStatus: prev,
		Status:         in.Status,
		SourceRank:     in.SourceRank,
	}
	if prev == mcp.ScheduleOpen && in.Status == mcp.ScheduleClosed {
		obID, err := s.enqueueLocked(tenantID, outbox.TopicScheduleClosed, "", map[string]any{
			"group_id":    in.GroupID,
			"resource_id": in.ResourceID,
			"slot_date":   in.SlotDate,
			"slot_code":   in.SlotCode,
			"summary":     "schedule transitioned OPEN to CLOSED",
		})
		if err != nil {
			return mcp.PutScheduleOutput{}, err
		}
		out.OutboxEnqueued = true
		out.OutboxID = obID
	}
	return out, nil
}

func (s *localUnifiedStore) SaveRecord(_ context.Context, tenantID string, in mcp.SaveRecordInput) (mcp.SaveRecordOutput, error) {
	if in.Channel != mcp.RightEvidenceChannel {
		return mcp.SaveRecordOutput{}, mcp.ErrRightChannelRequired
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	id := s.nextID("rec")
	s.records[tenantID+"|"+id] = in
	return mcp.SaveRecordOutput{RecordID: id, Channel: in.Channel}, nil
}

func (s *localUnifiedStore) SendSMS(_ context.Context, tenantID string, in mcp.SendSMSInput) (mcp.SendSMSOutput, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, err := s.enqueueLocked(tenantID, outbox.TopicSMS, in.IdempotencyKey, in)
	if err != nil {
		return mcp.SendSMSOutput{}, err
	}
	return mcp.SendSMSOutput{OutboxID: id, Status: "PENDING"}, nil
}

func (s *localUnifiedStore) PushAlert(_ context.Context, tenantID string, in mcp.PushAlertInput) (mcp.PushAlertOutput, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, err := s.enqueueLocked(tenantID, outbox.TopicAlertEvent, in.IdempotencyKey, map[string]any{
		"group_id": in.GroupID,
		"summary":  in.Summary,
		"payload":  in.Detail,
	})
	if err != nil {
		return mcp.PushAlertOutput{}, err
	}
	return mcp.PushAlertOutput{OutboxID: id, Status: "PENDING"}, nil
}

func (s *localUnifiedStore) QueueCalls(_ context.Context, tenantID string, in mcp.QueueCallsInput) (mcp.QueueCallsOutput, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, err := s.enqueueLocked(tenantID, outbox.TopicCallQueue, in.IdempotencyKey, in)
	if err != nil {
		return mcp.QueueCallsOutput{}, err
	}
	return mcp.QueueCallsOutput{BatchOutboxID: id, QueuedCount: len(in.Targets)}, nil
}

func (s *localUnifiedStore) ClaimPendingOutbox(_ context.Context, limit int) ([]outbox.Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	var claimed []outbox.Record
	for _, item := range s.outboxLog {
		if len(claimed) >= limit {
			break
		}
		if item.status != "PENDING" || (!item.nextAt.IsZero() && now.Before(item.nextAt)) {
			continue
		}
		item.status = "INFLIGHT"
		claimed = append(claimed, item.rec)
	}
	return claimed, nil
}

func (s *localUnifiedStore) MarkOutboxSent(_ context.Context, tenantID, outboxID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, item := range s.outboxLog {
		if item.rec.ID == outboxID && item.rec.TenantID == tenantID {
			item.status = "SENT"
			return nil
		}
	}
	return store.ErrNotFound
}

func (s *localUnifiedStore) MarkOutboxFailed(_ context.Context, tenantID, outboxID, _ string, nextAttemptAt time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, item := range s.outboxLog {
		if item.rec.ID == outboxID && item.rec.TenantID == tenantID {
			item.status = "PENDING"
			item.rec.Attempts++
			item.nextAt = nextAttemptAt
			return nil
		}
	}
	return store.ErrNotFound
}

func (s *localUnifiedStore) UpsertSpeechCfg(_ context.Context, tenantID string, cfg seed.SpeechCfg) error {
	s.mu.Lock()
	s.speech[tenantID+"|"+cfg.Code] = cfg
	s.mu.Unlock()
	return nil
}

func (s *localUnifiedStore) UpsertSchema(_ context.Context, tenantID string, spec seed.SchemaSpec) error {
	s.mu.Lock()
	s.schemas[tenantID+"|"+spec.Code] = mcp.PutSchemaInput{
		Code:       spec.Code,
		Title:      spec.Title,
		Definition: spec.ParsedDefinition,
	}
	s.mu.Unlock()
	return nil
}

func (s *localUnifiedStore) UpsertGuard(_ context.Context, tenantID string, spec seed.GuardSpec) error {
	s.mu.Lock()
	s.guards[tenantID+"|"+spec.Code] = mcp.PutGuardInput{
		Code:           spec.Code,
		Action:         spec.Action,
		Keywords:       spec.Keywords,
		TransferTarget: spec.TransferTarget,
		ReplyText:      spec.ReplyText,
	}
	s.mu.Unlock()
	return nil
}

func (s *localUnifiedStore) UpsertResource(_ context.Context, tenantID string, spec seed.ResourceSpec) error {
	s.mu.Lock()
	s.resources[tenantID+"|"+spec.ID] = spec
	s.mu.Unlock()
	return nil
}

func (s *localUnifiedStore) UpsertSchedule(_ context.Context, tenantID string, spec seed.ScheduleSpec) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := tenantID + "|" + spec.ResourceID + "|" + spec.SlotDate + "|" + spec.SlotCode
	existing, exists := s.schedules[key]
	if exists && existing.SourceRank > spec.SourceRank {
		return false, nil
	}
	s.schedules[key] = mcp.ScheduleSlot{
		ResourceID: spec.ResourceID,
		SlotDate:   spec.SlotDate,
		SlotCode:   spec.SlotCode,
		Status:     spec.Status,
		Capacity:   spec.Capacity,
		SourceRank: spec.SourceRank,
	}
	return true, nil
}

func (s *localUnifiedStore) UpsertRoute(_ context.Context, tenantID string, spec seed.RouteSpec) error {
	s.mu.Lock()
	s.routes[tenantID+"|"+spec.Pattern] = mcp.BindRouteInput{
		Pattern:    spec.Pattern,
		Direction:  spec.Direction,
		PresetCode: spec.PresetCode,
		GuardCode:  spec.GuardCode,
		SchemaCode: spec.SchemaCode,
		GroupID:    spec.GroupID,
		KBIDs:      spec.KBIDs,
	}
	s.mu.Unlock()
	return nil
}

func (s *localUnifiedStore) UpsertGroup(_ context.Context, tenantID string, spec seed.GroupSpec) error {
	s.mu.Lock()
	s.groups[tenantID+"|"+spec.ID] = spec
	s.mu.Unlock()
	return nil
}
