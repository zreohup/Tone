package store

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
)

const (
	tempInboundPrefix  = "来电客户-"
	tempOutboundPrefix = "外呼客户-"
)

// QueuedCallItem represents an outbound call claimed for dialing or crash recovery.
type QueuedCallItem struct {
	TenantID  string          `json:"tenant_id"`
	CallID    string          `json:"call_id"`
	BatchID   string          `json:"batch_id,omitempty"`
	RouteID   string          `json:"route_id,omitempty"`
	TrunkID   string          `json:"trunk_id,omitempty"`
	EntryID   string          `json:"entry_id,omitempty"`
	DeptID    string          `json:"dept_id,omitempty"`
	QueueKey  string          `json:"queue_key,omitempty"`
	Priority  int             `json:"priority,omitempty"`
	Caller    string          `json:"caller"`
	Callee    string          `json:"callee"`
	AttemptNo int             `json:"attempt_no"`
	Meta      json.RawMessage `json:"meta"`
	CreatedAt time.Time       `json:"created_at"`
}

func defaultEntryName(prefix, digits string) string {
	p := strings.TrimSpace(prefix)
	if p == "" {
		p = "来电客户"
	}
	suffix := digits
	if len(suffix) > 4 {
		suffix = suffix[len(suffix)-4:]
	}
	if suffix == "" {
		suffix = "0000"
	}
	return p + "-" + suffix
}

func ensureEntryTx(ctx context.Context, tx pgx.Tx, tenantID, hintEntryID, phone, preferredName, defaultPrefix string) (Entry, bool, error) {
	tid := strings.TrimSpace(tenantID)
	rawPhone := strings.TrimSpace(phone)
	digits := normalizePhoneDigits(rawPhone)
	if digits == "" {
		return Entry{}, false, fmt.Errorf("%w: valid phone number is required", ErrInvalidArgument)
	}

	scanRow := func(row pgx.Row) (Entry, error) {
		var (
			e        Entry
			attrsRaw string
		)
		if err := row.Scan(
			&e.TenantID, &e.ID, &e.ExtID, &e.Name, &e.Phone, &e.Region, &e.Tags,
			&attrsRaw, &e.OptOut, &e.Timezone, &e.GateMode, &e.VoiceID, &e.CreatedAt, &e.UpdatedAt,
		); err != nil {
			return Entry{}, err
		}
		e.Attrs = json.RawMessage(attrsRaw)
		return e, nil
	}

	if eid := strings.TrimSpace(hintEntryID); eid != "" {
		e, err := scanRow(tx.QueryRow(ctx, `
			SELECT tenant_id, id, ext_id, name, phone, region, tags, attrs::text, opt_out,
			       timezone, gate_mode, COALESCE(voice_id, ''), created_at, updated_at
			FROM entries
			WHERE tenant_id = $1 AND id = $2
			LIMIT 1
		`, tid, eid))
		if err == nil {
			return e, false, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return Entry{}, false, fmt.Errorf("lookup entry by id: %w", err)
		}
	}

	e, err := scanRow(tx.QueryRow(ctx, `
		SELECT tenant_id, id, ext_id, name, phone, region, tags, attrs::text, opt_out,
		       timezone, gate_mode, COALESCE(voice_id, ''), created_at, updated_at
		FROM entries
		WHERE tenant_id = $1
		  AND (phone = $2 OR regexp_replace(phone, '[^0-9]', '', 'g') = $3)
		ORDER BY updated_at DESC, id ASC
		LIMIT 1
	`, tid, rawPhone, digits))
	if err == nil {
		return e, false, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return Entry{}, false, fmt.Errorf("lookup entry by phone: %w", err)
	}

	name := strings.TrimSpace(preferredName)
	if name == "" {
		name = defaultEntryName(defaultPrefix, digits)
	}
	newID := "ent_" + NewUUIDv7()
	created, err := scanRow(tx.QueryRow(ctx, `
		INSERT INTO entries (
			tenant_id, id, ext_id, name, phone, region, tags, attrs, opt_out, timezone, gate_mode
		) VALUES (
			$1, $2, '', $3, $4, '', '', '{}'::jsonb, false, 'Asia/Shanghai', 'open'
		)
		RETURNING tenant_id, id, ext_id, name, phone, region, tags, attrs::text, opt_out,
		          timezone, gate_mode, COALESCE(voice_id, ''), created_at, updated_at
	`, tid, newID, name, digits))
	if err != nil {
		return Entry{}, false, fmt.Errorf("create entry for phone: %w", err)
	}
	return created, true, nil
}

func isValidRealName(raw string) bool {
	name := strings.TrimSpace(raw)
	if name == "" {
		return false
	}
	if strings.HasPrefix(name, tempInboundPrefix) || strings.HasPrefix(name, tempOutboundPrefix) {
		return false
	}
	n := utf8.RuneCountInString(name)
	if n < 2 || n > 12 {
		return false
	}
	hasLetter := false
	for _, r := range name {
		switch {
		case unicode.Is(unicode.Han, r) || unicode.IsLetter(r):
			hasLetter = true
		case r == '·' || r == ' ':
		default:
			return false
		}
	}
	return hasLetter
}

func isTempEntryName(name, phone string) bool {
	cur := strings.TrimSpace(name)
	if cur == "" {
		return true
	}
	if strings.HasPrefix(cur, tempInboundPrefix) || strings.HasPrefix(cur, tempOutboundPrefix) {
		return true
	}
	phoneDigits := normalizePhoneDigits(phone)
	curDigits := normalizePhoneDigits(cur)
	if cur == strings.TrimSpace(phone) || (phoneDigits != "" && curDigits == phoneDigits && len(curDigits) >= 4) {
		return true
	}
	return false
}

// UpgradeEntryName replaces a system-generated temporary contact name with a verified real name.
// Human-maintained names are strictly preserved and never overwritten.
func (s *Store) UpgradeEntryName(ctx context.Context, tenantID, entryID, realName string) (bool, error) {
	eid := strings.TrimSpace(entryID)
	cleaned := strings.TrimSpace(realName)
	if eid == "" || !isValidRealName(cleaned) {
		return false, nil
	}

	var upgraded bool
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		tid := strings.TrimSpace(tenantID)
		var curName, curPhone string
		qErr := tx.QueryRow(ctx, `
			SELECT name, phone
			FROM entries
			WHERE tenant_id = $1 AND id = $2
			FOR UPDATE
		`, tid, eid).Scan(&curName, &curPhone)
		if errors.Is(qErr, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if qErr != nil {
			return fmt.Errorf("lock entry for name upgrade: %w", qErr)
		}
		if !isTempEntryName(curName, curPhone) {
			upgraded = false
			return nil
		}
		if _, uErr := tx.Exec(ctx, `
			UPDATE entries
			SET name = $3, updated_at = NOW()
			WHERE tenant_id = $1 AND id = $2
		`, tid, eid, cleaned); uErr != nil {
			return fmt.Errorf("upgrade entry name: %w", uErr)
		}
		upgraded = true
		return nil
	})
	return upgraded, err
}

// AbortBatchCalls atomically cancels all queued calls in the batch and marks the batch aborted in tenants.meta.
func (s *Store) AbortBatchCalls(ctx context.Context, tenantID, batchID string) (int64, error) {
	bid := strings.TrimSpace(batchID)
	if bid == "" {
		return 0, fmt.Errorf("%w: batch_id is required", ErrInvalidArgument)
	}

	var canceled int64
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		tid := strings.TrimSpace(tenantID)
		tag, uErr := tx.Exec(ctx, `
			UPDATE calls
			SET status = 'canceled',
			    resolution = 'failed',
			    ended_at = NOW()
			WHERE tenant_id = $1
			  AND (batch_id = $2 OR meta->>'batch_id' = $2)
			  AND status = 'queued'
		`, tid, bid)
		if uErr != nil {
			return fmt.Errorf("abort batch queued calls: %w", uErr)
		}
		canceled = tag.RowsAffected()

		var metaRaw string
		if qErr := tx.QueryRow(ctx, `SELECT meta::text FROM tenants WHERE tenant_id = $1 FOR UPDATE`, tid).Scan(&metaRaw); qErr != nil {
			if errors.Is(qErr, pgx.ErrNoRows) {
				return ErrNotFound
			}
			return fmt.Errorf("lock tenant meta for batch abort: %w", qErr)
		}
		metaMap := map[string]any{}
		if strings.TrimSpace(metaRaw) != "" {
			if mErr := json.Unmarshal([]byte(metaRaw), &metaMap); mErr != nil {
				return fmt.Errorf("unmarshal tenant meta: %w", mErr)
			}
		}
		if existing, ok := metaMap["batches"]; ok {
			b, mErr := json.Marshal(existing)
			if mErr == nil {
				var items []batchMetaItem
				if uErr := json.Unmarshal(b, &items); uErr == nil {
					changed := false
					for i := range items {
						if items[i].ID == bid {
							items[i].Status = "aborted"
							changed = true
						}
					}
					if changed {
						metaMap["batches"] = items
						updated, mErr := json.Marshal(metaMap)
						if mErr != nil {
							return fmt.Errorf("marshal aborted tenant meta: %w", mErr)
						}
						if _, sErr := tx.Exec(ctx, `
							UPDATE tenants SET meta = $2::text::jsonb, updated_at = NOW() WHERE tenant_id = $1
						`, tid, string(updated)); sErr != nil {
							return fmt.Errorf("save aborted batch meta: %w", sErr)
						}
					}
				}
			}
		}
		return nil
	})
	return canceled, err
}

// ClaimQueuedCalls atomically promotes up to limit queued outbound calls to dialing using FOR UPDATE SKIP LOCKED.
func (s *Store) ClaimQueuedCalls(ctx context.Context, tenantID string, limit int) ([]QueuedCallItem, error) {
	if limit <= 0 {
		limit = 20
	}
	if limit > 200 {
		limit = 200
	}

	var list []QueuedCallItem
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		tid := strings.TrimSpace(tenantID)
		rows, qErr := tx.Query(ctx, `
			WITH picked AS (
				SELECT tenant_id, id
				FROM calls
				WHERE tenant_id = $1
				  AND direction = 'outbound'
				  AND status = 'queued'
				ORDER BY priority DESC, created_at ASC, id ASC
				LIMIT $2
				FOR UPDATE SKIP LOCKED
			)
			UPDATE calls c
			SET status = 'dialing',
			    started_at = COALESCE(c.started_at, NOW())
			FROM picked p
			WHERE c.tenant_id = p.tenant_id
			  AND c.id = p.id
			RETURNING c.tenant_id, c.id, c.batch_id, COALESCE(c.route_id, ''), COALESCE(c.trunk_id, ''),
			          COALESCE(c.entry_id, ''), c.dept_id, c.queue_key, c.priority,
			          c.caller, c.callee, c.attempt_no, c.meta::text, c.created_at
		`, tid, limit)
		if qErr != nil {
			return fmt.Errorf("claim queued calls: %w", qErr)
		}
		defer rows.Close()

		list = []QueuedCallItem{}
		for rows.Next() {
			var (
				it      QueuedCallItem
				metaRaw string
			)
			if sErr := rows.Scan(
				&it.TenantID, &it.CallID, &it.BatchID, &it.RouteID, &it.TrunkID,
				&it.EntryID, &it.DeptID, &it.QueueKey, &it.Priority,
				&it.Caller, &it.Callee, &it.AttemptNo, &metaRaw, &it.CreatedAt,
			); sErr != nil {
				return fmt.Errorf("scan claimed call: %w", sErr)
			}
			it.Meta = json.RawMessage(metaRaw)
			list = append(list, it)
		}
		return rows.Err()
	})
	return list, err
}

// normalizeRouteRetry clamps route retry policy to valid bounds (max_retries: 0..5 default 2 if <0; retry_delay_sec: 60..86400 default 900 if <=0).
func normalizeRouteRetry(maxRetries, retryDelaySec int) (int, int) {
	if maxRetries < 0 {
		maxRetries = 2
	} else if maxRetries > 5 {
		maxRetries = 5
	}
	if retryDelaySec <= 0 {
		retryDelaySec = 900
	} else if retryDelaySec < 60 {
		retryDelaySec = 60
	} else if retryDelaySec > 86400 {
		retryDelaySec = 86400
	}
	return maxRetries, retryDelaySec
}

func firstTrunkCaller(callersRaw string) string {
	var callers []string
	if strings.TrimSpace(callersRaw) == "" {
		return ""
	}
	if err := json.Unmarshal([]byte(callersRaw), &callers); err != nil {
		return ""
	}
	for _, c := range callers {
		if trimmed := strings.TrimSpace(c); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// EnqueueOutboundCall atomically ensures the contact entry (skipping opt-out), resolves outbound route/trunk/caller,
// inserts a queued UUIDv7 outbound call, enqueues a call_queue outbox event, and triggers pg_notify in one RLS transaction.
func (s *Store) EnqueueOutboundCall(ctx context.Context, tenantID string, req OutboundEnqueueReq) (OutboundEnqueueResult, error) {
	phone := strings.TrimSpace(req.Phone)
	if normalizePhoneDigits(phone) == "" {
		return OutboundEnqueueResult{}, fmt.Errorf("%w: valid phone number is required", ErrInvalidArgument)
	}
	attemptNo := req.AttemptNo
	if attemptNo < 1 {
		attemptNo = 1
	}
	batchID := strings.TrimSpace(req.BatchID)
	briefID := strings.TrimSpace(req.BriefID)
	reason := strings.TrimSpace(req.Reason)

	var out OutboundEnqueueResult
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		tid := strings.TrimSpace(tenantID)

		ent, _, eErr := ensureEntryTx(ctx, tx, tid, req.EntryID, phone, req.CustomerName, "外呼客户")
		if eErr != nil {
			return fmt.Errorf("ensure outbound entry: %w", eErr)
		}
		if ent.OptOut {
			out = OutboundEnqueueResult{
				EntryID:       ent.ID,
				SkippedOptOut: true,
			}
			return nil
		}

		routeID := strings.TrimSpace(req.RouteID)
		trunkID := strings.TrimSpace(req.TrunkID)
		deptID := strings.TrimSpace(req.DeptID)
		caller := strings.TrimSpace(req.Caller)

		if routeID != "" {
			var rID, rTrunk, rDID, rDept string
			qErr := tx.QueryRow(ctx, `
				SELECT id, COALESCE(trunk_id, ''), did, dept_id
				FROM routes
				WHERE tenant_id = $1 AND (id = $2 OR code = $2)
				LIMIT 1
			`, tid, routeID).Scan(&rID, &rTrunk, &rDID, &rDept)
			if qErr == nil {
				routeID = rID
				if trunkID == "" {
					trunkID = rTrunk
				}
				if caller == "" {
					caller = strings.TrimSpace(rDID)
				}
				if deptID == "" {
					deptID = strings.TrimSpace(rDept)
				}
			} else if errors.Is(qErr, pgx.ErrNoRows) {
				routeID = ""
			} else {
				return fmt.Errorf("lookup outbound route: %w", qErr)
			}
		}

		if routeID == "" {
			var rID, rTrunk, rDID, rDept string
			qErr := tx.QueryRow(ctx, `
				SELECT id, COALESCE(trunk_id, ''), did, dept_id
				FROM routes
				WHERE tenant_id = $1
				  AND enabled = true
				  AND direction = 'outbound'
				ORDER BY updated_at DESC, id ASC
				LIMIT 1
			`, tid).Scan(&rID, &rTrunk, &rDID, &rDept)
			if qErr == nil {
				routeID = rID
				if trunkID == "" {
					trunkID = rTrunk
				}
				if caller == "" {
					caller = strings.TrimSpace(rDID)
				}
				if deptID == "" {
					deptID = strings.TrimSpace(rDept)
				}
			} else if !errors.Is(qErr, pgx.ErrNoRows) {
				return fmt.Errorf("resolve default outbound route: %w", qErr)
			}
		}

		if trunkID != "" {
			var tID, callersRaw string
			qErr := tx.QueryRow(ctx, `
				SELECT id, callers::text
				FROM trunks
				WHERE tenant_id = $1 AND id = $2
				LIMIT 1
			`, tid, trunkID).Scan(&tID, &callersRaw)
			if qErr == nil {
				trunkID = tID
				if caller == "" {
					caller = firstTrunkCaller(callersRaw)
				}
			} else if errors.Is(qErr, pgx.ErrNoRows) {
				trunkID = ""
			} else {
				return fmt.Errorf("lookup outbound trunk: %w", qErr)
			}
		}

		if trunkID == "" {
			var tID, callersRaw string
			qErr := tx.QueryRow(ctx, `
				SELECT id, callers::text
				FROM trunks
				WHERE tenant_id = $1 AND enabled = true
				ORDER BY updated_at DESC, id ASC
				LIMIT 1
			`, tid).Scan(&tID, &callersRaw)
			if qErr == nil {
				trunkID = tID
				if caller == "" {
					caller = firstTrunkCaller(callersRaw)
				}
			} else if !errors.Is(qErr, pgx.ErrNoRows) {
				return fmt.Errorf("resolve default outbound trunk: %w", qErr)
			}
		}

		if caller == "" {
			caller = "outbound_pool"
		}

		priority := req.Priority
		if priority <= 0 {
			if batchID != "" {
				if deptID != "" {
					var dPrio int
					if dErr := tx.QueryRow(ctx, `SELECT priority FROM depts WHERE tenant_id = $1 AND (id = $2 OR code = $2) LIMIT 1`, tid, deptID).Scan(&dPrio); dErr == nil && dPrio > 0 {
						priority = dPrio
					}
				}
				if priority <= 0 {
					priority = 10
				}
			} else {
				priority = 30
			}
		}
		queueKey := strings.TrimSpace(req.QueueKey)
		if queueKey == "" {
			if deptID != "" {
				queueKey = "dept:" + deptID
			} else if batchID != "" {
				queueKey = "batch:" + batchID
			} else {
				queueKey = "dept:default"
			}
		}

		custName := strings.TrimSpace(req.CustomerName)
		if custName == "" {
			custName = ent.Name
		}

		vars := make(map[string]string, len(req.Variables)+2)
		for k, v := range req.Variables {
			tk := strings.TrimSpace(k)
			tv := strings.TrimSpace(v)
			if tk != "" && tv != "" {
				vars[tk] = tv
			}
		}
		if reason != "" && vars["callback_reason"] == "" {
			vars["callback_reason"] = reason
		}
		if briefID != "" && vars["brief_id"] == "" {
			vars["brief_id"] = briefID
		}

		callID := NewUUIDv7()
		metaObj := map[string]any{
			"customer_name": custName,
			"target_name":   custName,
			"attempt_no":    attemptNo,
			"dept_id":       deptID,
			"queue_key":     queueKey,
			"priority":      priority,
		}
		if batchID != "" {
			metaObj["batch_id"] = batchID
		}
		if briefID != "" {
			metaObj["brief_id"] = briefID
		}
		if reason != "" {
			metaObj["reason"] = reason
			metaObj["callback_reason"] = reason
		}
		if len(vars) > 0 {
			metaObj["variables"] = vars
		}
		metaBytes, mErr := json.Marshal(metaObj)
		if mErr != nil {
			return fmt.Errorf("marshal outbound call meta: %w", mErr)
		}

		sum := sha256.Sum256([]byte(tid + "|" + callID))
		wmTag := int32(binary.BigEndian.Uint32(sum[0:4]))

		if _, iErr := tx.Exec(ctx, `
			INSERT INTO public.calls (
				tenant_id, id, batch_id, route_id, trunk_id, entry_id, dept_id, queue_key, priority,
				direction, caller, callee, status, resolution, attempt_no, meta, wm_tag32, gate_state
			) VALUES (
				$1, $2, $3, $4, $5, $6, $7, $8, $9,
				'outbound', $10, $11, 'queued', 'ai_auto', $12, $13::text::jsonb, $14, 'open'
			)
		`, tid, callID, batchID, nullIfEmpty(routeID), nullIfEmpty(trunkID), ent.ID, deptID, queueKey, priority,
			caller, phone, attemptNo, string(metaBytes), wmTag); iErr != nil {
			return fmt.Errorf("insert outbound call: %w", iErr)
		}

		dedupKey := strings.TrimSpace(req.DedupKey)
		if dedupKey == "" {
			dedupKey = "call_q:" + callID
		}
		routePattern := routeID
		if routePattern == "" {
			routePattern = trunkID
		}

		var outVars map[string]string
		if len(vars) > 0 {
			outVars = vars
		}
		payloadObj := map[string]any{
			"call_id":         callID,
			"phone":           phone,
			"entry_id":        ent.ID,
			"route_id":        routeID,
			"trunk_id":        trunkID,
			"dept_id":         deptID,
			"queue_key":       queueKey,
			"priority":        priority,
			"caller":          caller,
			"batch_id":        batchID,
			"brief_id":        briefID,
			"attempt_no":      attemptNo,
			"variables":       outVars,
			"reason":          reason,
			"route_pattern":   routePattern,
			"idempotency_key": dedupKey,
			"targets": []batchOutboxTarget{{
				CallID:    callID,
				EntryID:   ent.ID,
				BriefID:   briefID,
				Phone:     phone,
				Name:      custName,
				Variables: outVars,
			}},
		}
		payloadBytes, pErr := json.Marshal(payloadObj)
		if pErr != nil {
			return fmt.Errorf("marshal call_queue payload: %w", pErr)
		}

		if _, obErr := tx.Exec(ctx, `
			INSERT INTO public.outbox (
				tenant_id, topic, group_id, dedup_key, payload, status, next_at
			) VALUES (
				$1, 'call_queue', '', $2, $3::text::jsonb, 'pending', NOW()
			)
			ON CONFLICT (tenant_id, dedup_key) DO UPDATE SET
				updated_at = outbox.updated_at
		`, tid, dedupKey, string(payloadBytes)); obErr != nil {
			return fmt.Errorf("enqueue call_queue outbox: %w", obErr)
		}

		if _, nErr := tx.Exec(ctx, "SELECT pg_notify($1, $2)", OutboxNotifyChannel, tid); nErr != nil {
			return fmt.Errorf("notify call_queue outbox: %w", nErr)
		}

		out = OutboundEnqueueResult{
			CallID:   callID,
			EntryID:  ent.ID,
			RouteID:  routeID,
			TrunkID:  trunkID,
			DeptID:   deptID,
			QueueKey: queueKey,
			Priority: priority,
			Caller:   caller,
		}
		return nil
	})
	return out, err
}

// ClaimCallForDial atomically transitions a single queued call to dialing under tenant RLS.
// Returns true if this caller won the CAS transition, or false if already claimed/canceled/missing.
func (s *Store) ClaimCallForDial(ctx context.Context, tenantID, callID string) (bool, error) {
	cid := strings.TrimSpace(callID)
	if cid == "" {
		return false, fmt.Errorf("%w: call_id is required", ErrInvalidArgument)
	}
	var claimed bool
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		tag, uErr := tx.Exec(ctx, `
			UPDATE public.calls
			SET status = 'dialing',
			    started_at = COALESCE(started_at, NOW())
			WHERE tenant_id = $1
			  AND id = $2
			  AND status = 'queued'
		`, strings.TrimSpace(tenantID), cid)
		if uErr != nil {
			return fmt.Errorf("claim call for dial: %w", uErr)
		}
		claimed = tag.RowsAffected() == 1
		return nil
	})
	return claimed, err
}

// QueuedCallTenants returns active tenant IDs with queued outbound calls via tone_sys.sys_queued_call_tenants().
func (s *Store) QueuedCallTenants(ctx context.Context) ([]string, error) {
	if s == nil || s.pool == nil {
		return nil, fmt.Errorf("%w: uninitialized store", ErrInvalidArgument)
	}
	rows, err := s.pool.Query(ctx, `SELECT tenant_id FROM tone_sys.sys_queued_call_tenants()`)
	if err != nil {
		return nil, fmt.Errorf("queued call tenants: %w", err)
	}
	defer rows.Close()

	out := []string{}
	for rows.Next() {
		var tid string
		if sErr := rows.Scan(&tid); sErr != nil {
			return nil, fmt.Errorf("scan queued call tenant: %w", sErr)
		}
		out = append(out, tid)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate queued call tenants: %w", err)
	}
	return out, nil
}

// SettleOutboundCall finalizes an outbound call's terminal status and resolution cleanly.
func (s *Store) SettleOutboundCall(ctx context.Context, tenantID, callID, status, resolution string) error {
	cid := strings.TrimSpace(callID)
	st := strings.TrimSpace(status)
	res := strings.TrimSpace(resolution)
	if cid == "" || st == "" {
		return fmt.Errorf("%w: call_id and status are required", ErrInvalidArgument)
	}
	if res == "" {
		res = "failed"
	}
	return s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE calls
			SET status = $3,
			    resolution = $4,
			    ended_at = COALESCE(ended_at, NOW())
			WHERE tenant_id = $1 AND id = $2
		`, strings.TrimSpace(tenantID), cid, st, res)
		if err != nil {
			return fmt.Errorf("settle outbound call: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// EnqueueCallCompleted idempotently enqueues a call_completed outbox event and triggers pg_notify.
func (s *Store) EnqueueCallCompleted(ctx context.Context, tenantID, callID string, payload json.RawMessage) error {
	cid := strings.TrimSpace(callID)
	if cid == "" {
		return fmt.Errorf("%w: call_id is required", ErrInvalidArgument)
	}
	payloadJSON, err := normalizeJSONObject(payload)
	if err != nil {
		return err
	}
	dedupKey := "call_done:" + cid
	return s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		tid := strings.TrimSpace(tenantID)
		if _, iErr := tx.Exec(ctx, `
			INSERT INTO outbox (
				tenant_id, topic, group_id, dedup_key, payload, status, next_at
			) VALUES (
				$1, 'call_completed', '', $2, $3::text::jsonb, 'pending', NOW()
			)
			ON CONFLICT (tenant_id, dedup_key) DO UPDATE SET
				updated_at = outbox.updated_at
		`, tid, dedupKey, payloadJSON); iErr != nil {
			return fmt.Errorf("enqueue call_completed: %w", iErr)
		}
		if _, nErr := tx.Exec(ctx, "SELECT pg_notify($1, $2)", OutboxNotifyChannel, tid); nErr != nil {
			return fmt.Errorf("notify call_completed: %w", nErr)
		}
		return nil
	})
}

// IsDutyPhoneAllowed checks whether phone matches an active admin/supervisor user phone,
// an enabled route DID, or a tenant-configured duty phone list to prevent toll-fraud transfers.
func (s *Store) IsDutyPhoneAllowed(ctx context.Context, tenantID, phone string) (bool, error) {
	digits := normalizePhoneDigits(phone)
	if len(digits) < 6 {
		return false, nil
	}

	var allowed bool
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		tid := strings.TrimSpace(tenantID)

		var matched bool
		if qErr := tx.QueryRow(ctx, `
			SELECT EXISTS(
				SELECT 1
				FROM users
				WHERE tenant_id = $1
				  AND status = 'active'
				  AND role IN ('org_admin', 'supervisor', 'super_admin')
				  AND regexp_replace(login, '[^0-9]', '', 'g') = $2
			)
		`, tid, digits).Scan(&matched); qErr != nil {
			return fmt.Errorf("check user duty phone: %w", qErr)
		}
		if matched {
			allowed = true
			return nil
		}

		if qErr := tx.QueryRow(ctx, `
			SELECT EXISTS(
				SELECT 1
				FROM routes
				WHERE tenant_id = $1
				  AND enabled = true
				  AND regexp_replace(did, '[^0-9]', '', 'g') = $2
			)
		`, tid, digits).Scan(&matched); qErr != nil {
			return fmt.Errorf("check route duty phone: %w", qErr)
		}
		if matched {
			allowed = true
			return nil
		}

		var metaRaw string
		if qErr := tx.QueryRow(ctx, `SELECT meta::text FROM tenants WHERE tenant_id = $1`, tid).Scan(&metaRaw); qErr != nil {
			if errors.Is(qErr, pgx.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("check tenant duty phone meta: %w", qErr)
		}
		metaMap := map[string]any{}
		if strings.TrimSpace(metaRaw) != "" && json.Unmarshal([]byte(metaRaw), &metaMap) == nil {
			if single, ok := metaMap["duty_phone"].(string); ok && normalizePhoneDigits(single) == digits {
				allowed = true
				return nil
			}
			for _, key := range []string{"duty_phones", "overflow_phones"} {
				rawList, ok := metaMap[key].([]any)
				if !ok {
					continue
				}
				for _, item := range rawList {
					if str, ok := item.(string); ok && normalizePhoneDigits(str) == digits {
						allowed = true
						return nil
					}
				}
			}
		}
		return nil
	})
	return allowed, err
}
