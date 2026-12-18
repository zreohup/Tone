package api

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"tone/internal/store"
	"tone/internal/trunk"
)

// LiveUtterance captures one recent utterance line inside LiveCallSnapshot.
type LiveUtterance struct {
	CallID  string `json:"call_id,omitempty"`
	Seq     int    `json:"seq"`
	Channel int16  `json:"channel"`
	Text    string `json:"text"`
}

// LiveCallSnapshot captures one in-flight inbound or outbound call for
// /api/v1/queues/live and call.active WSS events.
type LiveCallSnapshot struct {
	CallID         string          `json:"call_id"`
	Direction      string          `json:"direction"`
	DeptID         string          `json:"dept_id,omitempty"`
	DeptName       string          `json:"dept_name,omitempty"`
	SeatName       string          `json:"seat_name,omitempty"`
	CustomerName   string          `json:"customer_name,omitempty"`
	Phone          string          `json:"phone"`
	Purpose        string          `json:"purpose,omitempty"`
	StartedAt      time.Time       `json:"started_at"`
	DurationSec    int             `json:"duration_sec"`
	LastUtterances []LiveUtterance `json:"last_utterances,omitempty"`
	GuardHits      int             `json:"guard_hits"`
	NeedsAttention bool            `json:"needs_attention"`
	EngineMode     string          `json:"engine_mode,omitempty"`
}

// QueueLiveProvider supplies live trunk active counts, outbound dial-pool
// queue snapshots, per-queue pause/resume controls, and in-flight call snapshots.
type QueueLiveProvider interface {
	TrunkActiveCounts(ctx context.Context, trunkID string) (total, inbound, outbound int)
	QueueSnapshots(tenantID string) []trunk.QueueStat
	PauseQueue(tenantID, queueKey string)
	ResumeQueue(tenantID, queueKey string)
	ActiveCallsSnapshot(tenantID string) []LiveCallSnapshot
}

// TrunkLiveStat reports a trunk's line capacity, inbound reserve, and live lane occupancy.
type TrunkLiveStat struct {
	TrunkID        string `json:"trunk_id"`
	Name           string `json:"name"`
	MaxLines       int    `json:"max_lines"`
	InboundResv    int    `json:"inbound_resv"`
	InboundActive  int    `json:"inbound_active"`
	OutboundActive int    `json:"outbound_active"`
}

// DeptQueueStat reports live inbound/outbound concurrency and dial-pool queue metrics per department.
type DeptQueueStat struct {
	QueueKey       string `json:"queue_key"`
	DeptID         string `json:"dept_id"`
	DeptName       string `json:"dept_name,omitempty"`
	InboundActive  int    `json:"inbound_active"`
	OutboundActive int    `json:"outbound_active"`
	OutboundQueued int    `json:"outbound_queued"`
	MaxInbound     int    `json:"max_inbound,omitempty"`
	MaxOutbound    int    `json:"max_outbound,omitempty"`
	Paused         bool   `json:"paused"`
	Priority       int    `json:"priority"`
	Originated     int64  `json:"originated,omitempty"`
	Failed         int64  `json:"failed,omitempty"`
}

// SetQueueLiveProvider attaches an optional live trunk/queue/call provider to the portal.
func (p *Portal) SetQueueLiveProvider(prov QueueLiveProvider) {
	if p == nil {
		return
	}
	p.queueLiveMu.Lock()
	p.queueLive = prov
	p.queueLiveMu.Unlock()
}

func (p *Portal) getQueueLiveProvider() QueueLiveProvider {
	if p == nil {
		return nil
	}
	p.queueLiveMu.RLock()
	prov := p.queueLive
	p.queueLiveMu.RUnlock()
	return prov
}

type deptUpsertReq struct {
	ID          string   `json:"id"`
	Code        string   `json:"code"`
	Name        string   `json:"name"`
	SeatName    string   `json:"seat_name"`
	SeatRole    string   `json:"seat_role"`
	Persona     string   `json:"persona"`
	Greeting    string   `json:"greeting"`
	DialectMode string   `json:"dialect_mode"`
	Hotwords    []string `json:"hotwords"`
	VoiceID     string   `json:"voice_id"`
	AmbientKind string   `json:"ambient_kind"`
	AmbientDB   *int     `json:"ambient_db"`
	KBID        string   `json:"kb_id"`
	GroupID     string   `json:"group_id"`
	IMPolicy    string   `json:"im_policy"`
	MaxInbound  *int     `json:"max_inbound"`
	MaxOutbound *int     `json:"max_outbound"`
	Priority    *int     `json:"priority"`
	Enabled     *bool    `json:"enabled"`
}

func (p *Portal) handleDepts(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if p.store == nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, "store unavailable")
		return
	}
	switch r.Method {
	case http.MethodGet:
		if _, err := p.store.EnsureDefaultDept(r.Context(), ac.Claims.TID); err != nil {
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
			return
		}
		list, err := p.store.ListDepts(r.Context(), ac.Claims.TID)
		if err != nil {
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
			return
		}
		if list == nil {
			list = []store.Dept{}
		}
		writeJSON(w, http.StatusOK, map[string]any{"depts": list})

	case http.MethodPost:
		p.upsertDeptHandler(w, r, ac, "")

	default:
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "GET or POST required")
	}
}

func (p *Portal) handleDeptsSubroute(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if p.store == nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, "store unavailable")
		return
	}
	deptID := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/v1/depts/"), "/")
	if deptID == "" || strings.Contains(deptID, "/") {
		writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "invalid dept route")
		return
	}
	switch r.Method {
	case http.MethodGet:
		dpt, err := p.store.GetDept(r.Context(), ac.Claims.TID, deptID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "dept not found")
				return
			}
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, dpt)

	case http.MethodPut, http.MethodPatch:
		p.upsertDeptHandler(w, r, ac, deptID)

	case http.MethodDelete:
		if ac.Claims.Role != "org_admin" && ac.Claims.Role != "supervisor" {
			writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "org_admin or supervisor required")
			return
		}
		if err := p.store.DeleteDept(r.Context(), ac.Claims.TID, deptID); err != nil {
			if errors.Is(err, store.ErrDeptInUse) {
				writeError(w, r, http.StatusConflict, ErrCodeConflict, err.Error())
				return
			}
			if errors.Is(err, store.ErrNotFound) {
				writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "dept not found")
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
			Action:     "dept.delete",
			TargetKind: "dept",
			TargetID:   deptID,
			IPAddr:     clientIPFromRequest(r),
		})
		writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": deptID})

	default:
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "method not allowed")
	}
}

func (p *Portal) upsertDeptHandler(w http.ResponseWriter, r *http.Request, ac *authCtx, pathID string) {
	if ac.Claims.Role != "org_admin" && ac.Claims.Role != "supervisor" {
		writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "org_admin or supervisor required")
		return
	}
	var req deptUpsertReq
	if err := json.Unmarshal(ac.RawBody, &req); err != nil {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid dept json")
		return
	}

	targetID := nonEmptyOr(pathID, req.ID)
	in := store.Dept{
		ID:          targetID,
		Code:        strings.TrimSpace(req.Code),
		Name:        strings.TrimSpace(req.Name),
		SeatName:    strings.TrimSpace(req.SeatName),
		SeatRole:    strings.TrimSpace(req.SeatRole),
		Persona:     req.Persona,
		Greeting:    req.Greeting,
		DialectMode: strings.TrimSpace(req.DialectMode),
		Hotwords:    req.Hotwords,
		VoiceID:     strings.TrimSpace(req.VoiceID),
		AmbientKind: strings.TrimSpace(req.AmbientKind),
		KBID:        strings.TrimSpace(req.KBID),
		GroupID:     strings.TrimSpace(req.GroupID),
		IMPolicy:    strings.TrimSpace(req.IMPolicy),
		AmbientDB:   -40,
		MaxInbound:  0,
		MaxOutbound: 8,
		Priority:    10,
		Enabled:     true,
	}

	if targetID != "" && in.Code == "" {
		if existing, err := p.store.GetDept(r.Context(), ac.Claims.TID, targetID); err == nil {
			in.Code = existing.Code
			if in.Name == "" {
				in.Name = existing.Name
			}
		}
	}
	if in.Code == "" || in.Name == "" {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "dept code and name are required")
		return
	}

	if in.DialectMode == "" {
		in.DialectMode = "mandarin_clear"
	}
	switch in.DialectMode {
	case "mandarin_clear", "match_dialect", "escalate_heavy":
	default:
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid dialect_mode")
		return
	}

	if in.AmbientKind == "" {
		in.AmbientKind = "office_desk"
	}
	switch in.AmbientKind {
	case "none", "hall_soft", "office_desk", "room_warm":
	default:
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid ambient_kind")
		return
	}

	if req.AmbientDB != nil {
		if *req.AmbientDB < -56 || *req.AmbientDB > -24 {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "ambient_db must be between -56 and -24")
			return
		}
		in.AmbientDB = *req.AmbientDB
	}

	if in.IMPolicy == "" {
		in.IMPolicy = "actionable"
	}
	switch in.IMPolicy {
	case "off", "urgent_only", "actionable", "all":
	default:
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid im_policy")
		return
	}

	if req.MaxInbound != nil {
		if *req.MaxInbound < 0 {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "max_inbound must be >= 0")
			return
		}
		in.MaxInbound = *req.MaxInbound
	}
	if req.MaxOutbound != nil {
		if *req.MaxOutbound < 0 {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "max_outbound must be >= 0")
			return
		}
		in.MaxOutbound = *req.MaxOutbound
	}
	if req.Priority != nil {
		if *req.Priority < 1 || *req.Priority > 100 {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "priority must be between 1 and 100")
			return
		}
		in.Priority = *req.Priority
	}
	if req.Enabled != nil {
		in.Enabled = *req.Enabled
	}

	out, err := p.store.UpsertDept(r.Context(), ac.Claims.TID, in)
	if err != nil {
		if errors.Is(err, store.ErrInvalidArgument) {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, err.Error())
			return
		}
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
		return
	}
	detailBytes, _ := json.Marshal(map[string]any{
		"code":         out.Code,
		"name":         out.Name,
		"dialect_mode": out.DialectMode,
		"ambient_kind": out.AmbientKind,
		"ambient_db":   out.AmbientDB,
		"im_policy":    out.IMPolicy,
		"priority":     out.Priority,
	})
	_ = p.store.AppendAudit(r.Context(), ac.Claims.TID, store.AuditEntry{
		ActorID:    ac.Claims.UID,
		ActorRole:  ac.Claims.Role,
		DeviceID:   ac.Claims.DID,
		AuthFactor: ac.AuthFactor,
		Action:     "dept.upsert",
		TargetKind: "dept",
		TargetID:   out.ID,
		IPAddr:     clientIPFromRequest(r),
		Detail:     detailBytes,
	})
	writeJSON(w, http.StatusOK, out)
}

func (p *Portal) handleQueuesLive(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if r.Method != http.MethodGet {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "GET required")
		return
	}
	tid := ac.Claims.TID
	prov := p.getQueueLiveProvider()

	trunksOut := []TrunkLiveStat{}
	queuesOut := []DeptQueueStat{}
	activeCalls := []LiveCallSnapshot{}

	if prov != nil {
		if calls := prov.ActiveCallsSnapshot(tid); len(calls) > 0 {
			activeCalls = calls
		}
	}

	inActiveByDept := make(map[string]int)
	outActiveByDept := make(map[string]int)
	for _, c := range activeCalls {
		did := strings.TrimSpace(c.DeptID)
		if did == "" {
			continue
		}
		if strings.EqualFold(c.Direction, "inbound") {
			inActiveByDept[did]++
		} else {
			outActiveByDept[did]++
		}
	}

	if p.store != nil {
		if trunks, err := p.store.ListTrunks(r.Context(), tid); err == nil {
			for _, tr := range trunks {
				resv := clampInboundResv(tr.InboundResv, tr.MaxLines)
				var inAct, outAct int
				if prov != nil {
					_, inAct, outAct = prov.TrunkActiveCounts(r.Context(), tr.ID)
				}
				trunksOut = append(trunksOut, TrunkLiveStat{
					TrunkID:        tr.ID,
					Name:           tr.Name,
					MaxLines:       tr.MaxLines,
					InboundResv:    resv,
					InboundActive:  inAct,
					OutboundActive: outAct,
				})
			}
		}

		_, _ = p.store.EnsureDefaultDept(r.Context(), tid)
		depts, dErr := p.store.ListDepts(r.Context(), tid)
		if dErr == nil {
			deptByID := make(map[string]store.Dept, len(depts))
			for _, d := range depts {
				deptByID[d.ID] = d
			}

			seenDept := make(map[string]bool, len(depts))
			if prov != nil {
				for _, qs := range prov.QueueSnapshots(tid) {
					if qtid := strings.TrimSpace(qs.TenantID); qtid != "" && qtid != tid {
						continue
					}
					did := strings.TrimSpace(qs.DeptID)
					if did == "" && strings.HasPrefix(strings.TrimSpace(qs.QueueKey), "dept:") {
						did = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(qs.QueueKey), "dept:"))
					}
					dpt, ok := deptByID[did]
					if !ok {
						continue
					}
					inAct := 0
					if !seenDept[did] {
						inAct = inActiveByDept[did]
						seenDept[did] = true
					}
					outAct := qs.InFlight
					if outAct == 0 && outActiveByDept[did] > 0 {
						outAct = outActiveByDept[did]
					}
					qkey := strings.TrimSpace(qs.QueueKey)
					if qkey == "" {
						qkey = "dept:" + did
					}
					prio := qs.Priority
					if prio <= 0 {
						prio = dpt.Priority
					}
					queuesOut = append(queuesOut, DeptQueueStat{
						QueueKey:       qkey,
						DeptID:         did,
						DeptName:       dpt.Name,
						InboundActive:  inAct,
						OutboundActive: outAct,
						OutboundQueued: qs.Queued,
						MaxInbound:     dpt.MaxInbound,
						MaxOutbound:    dpt.MaxOutbound,
						Paused:         qs.Paused,
						Priority:       prio,
						Originated:     qs.Originated,
						Failed:         qs.Failed,
					})
				}
			}

			for _, d := range depts {
				if seenDept[d.ID] {
					continue
				}
				queuesOut = append(queuesOut, DeptQueueStat{
					QueueKey:       "dept:" + d.ID,
					DeptID:         d.ID,
					DeptName:       d.Name,
					InboundActive:  inActiveByDept[d.ID],
					OutboundActive: outActiveByDept[d.ID],
					OutboundQueued: 0,
					MaxInbound:     d.MaxInbound,
					MaxOutbound:    d.MaxOutbound,
					Paused:         false,
					Priority:       d.Priority,
				})
			}
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"trunks":       trunksOut,
		"queues":       queuesOut,
		"active_calls": activeCalls,
		"server_ts":    p.nowFn().UTC().UnixMilli(),
	})
}

func (p *Portal) handleQueuesSubroute(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if r.Method != http.MethodPost {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "POST required")
		return
	}
	if ac.Claims.Role != "org_admin" && ac.Claims.Role != "supervisor" {
		writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "org_admin or supervisor required")
		return
	}
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/v1/queues/"), "/")
	var qkey string
	var paused bool
	var auditAction string
	switch {
	case strings.HasSuffix(rest, "/pause"):
		qkey = strings.TrimSpace(strings.TrimSuffix(rest, "/pause"))
		paused = true
		auditAction = "queue.pause"
	case strings.HasSuffix(rest, "/resume"):
		qkey = strings.TrimSpace(strings.TrimSuffix(rest, "/resume"))
		paused = false
		auditAction = "queue.resume"
	default:
		writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "unknown queue action")
		return
	}
	if qkey == "" || strings.Contains(qkey, "/") {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid queue_key")
		return
	}

	owned, err := p.queueKeyBelongsToTenant(r.Context(), ac.Claims.TID, qkey)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
		return
	}
	if !owned {
		writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "queue not found for tenant")
		return
	}

	if prov := p.getQueueLiveProvider(); prov != nil {
		if paused {
			prov.PauseQueue(ac.Claims.TID, qkey)
		} else {
			prov.ResumeQueue(ac.Claims.TID, qkey)
		}
	}
	if p.store != nil {
		_ = p.store.AppendAudit(r.Context(), ac.Claims.TID, store.AuditEntry{
			ActorID:    ac.Claims.UID,
			ActorRole:  ac.Claims.Role,
			DeviceID:   ac.Claims.DID,
			AuthFactor: ac.AuthFactor,
			Action:     auditAction,
			TargetKind: "queue",
			TargetID:   qkey,
			IPAddr:     clientIPFromRequest(r),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"queue_key": qkey,
		"paused":    paused,
	})
}

func (p *Portal) queueKeyBelongsToTenant(ctx context.Context, tid, qkey string) (bool, error) {
	if p.store == nil {
		return false, nil
	}
	if strings.HasPrefix(qkey, "dept:") {
		deptID := strings.TrimSpace(strings.TrimPrefix(qkey, "dept:"))
		if deptID == "" {
			return false, nil
		}
		if _, err := p.store.GetDept(ctx, tid, deptID); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return false, nil
			}
			return false, err
		}
		return true, nil
	}
	if strings.HasPrefix(qkey, "batch:") {
		batchID := strings.TrimSpace(strings.TrimPrefix(qkey, "batch:"))
		if batchID == "" {
			return false, nil
		}
		batches, err := p.store.ListBatches(ctx, tid, 500)
		if err != nil {
			return false, err
		}
		for _, b := range batches {
			if b.ID == batchID {
				return true, nil
			}
		}
		return false, nil
	}
	depts, err := p.store.ListDepts(ctx, tid)
	if err != nil {
		return false, err
	}
	deptSet := make(map[string]struct{}, len(depts))
	for _, d := range depts {
		deptSet[d.ID] = struct{}{}
	}
	if prov := p.getQueueLiveProvider(); prov != nil {
		for _, qs := range prov.QueueSnapshots(tid) {
			if qtid := strings.TrimSpace(qs.TenantID); qtid != "" && qtid != tid {
				continue
			}
			if strings.TrimSpace(qs.QueueKey) == qkey {
				did := strings.TrimSpace(qs.DeptID)
				if did == "" && strings.HasPrefix(strings.TrimSpace(qs.QueueKey), "dept:") {
					did = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(qs.QueueKey), "dept:"))
				}
				if _, ok := deptSet[did]; ok {
					return true, nil
				}
			}
		}
	}
	return false, nil
}

func clampInboundResv(resv, maxLines int) int {
	if resv < 0 {
		resv = 0
	}
	if maxLines > 0 && resv >= maxLines {
		resv = maxLines - 1
	}
	if resv < 0 {
		return 0
	}
	return resv
}

type opsTenantQueueMetrics struct {
	DeptCount           int
	ActiveQueues        int
	QueueUtilizationPct int
	IMEscalations       int64
}

func (p *Portal) computeOpsTenantQueueMetrics(ctx context.Context, targetTID string) opsTenantQueueMetrics {
	var m opsTenantQueueMetrics
	if p.store == nil {
		return m
	}

	deptIDs := make(map[string]struct{})
	if depts, err := p.store.ListDepts(ctx, targetTID); err == nil {
		m.DeptCount = len(depts)
		for _, d := range depts {
			deptIDs[d.ID] = struct{}{}
		}
	}

	var totalMaxLines int
	var totalActive int
	prov := p.getQueueLiveProvider()
	if trunks, err := p.store.ListTrunks(ctx, targetTID); err == nil {
		for _, tr := range trunks {
			if !tr.Enabled {
				continue
			}
			totalMaxLines += tr.MaxLines
			if prov != nil {
				tot, _, _ := prov.TrunkActiveCounts(ctx, tr.ID)
				totalActive += tot
			}
		}
	}
	if prov != nil {
		activeDepts := make(map[string]struct{})
		for _, qs := range prov.QueueSnapshots(targetTID) {
			if qtid := strings.TrimSpace(qs.TenantID); qtid != "" && qtid != targetTID {
				continue
			}
			did := strings.TrimSpace(qs.DeptID)
			if did == "" && strings.HasPrefix(strings.TrimSpace(qs.QueueKey), "dept:") {
				did = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(qs.QueueKey), "dept:"))
			}
			if _, ok := deptIDs[did]; !ok {
				continue
			}
			if qs.InFlight > 0 || qs.Queued > 0 {
				activeDepts[did] = struct{}{}
			}
		}
		calls := prov.ActiveCallsSnapshot(targetTID)
		if totalActive == 0 && len(calls) > 0 {
			totalActive = len(calls)
		}
		for _, c := range calls {
			if c.DeptID != "" {
				activeDepts[c.DeptID] = struct{}{}
			}
		}
		m.ActiveQueues = len(activeDepts)
	}
	if totalMaxLines > 0 && totalActive > 0 {
		pct := int(math.Round(float64(totalActive) * 100.0 / float64(totalMaxLines)))
		if pct > 100 {
			pct = 100
		}
		m.QueueUtilizationPct = pct
	}

	_ = p.store.WithTx(ctx, targetTID, func(tx pgx.Tx) error {
		var cnt int64
		if qErr := tx.QueryRow(ctx, `
			SELECT COUNT(*)
			FROM public.outbox
			WHERE tenant_id = $1 AND topic = 'call_escalate'
		`, strings.TrimSpace(targetTID)).Scan(&cnt); qErr != nil {
			return qErr
		}
		m.IMEscalations = cnt
		return nil
	})
	return m
}
