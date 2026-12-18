package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

var (
	reDiagJSONSecret    = regexp.MustCompile(`(?i)"([a-z0-9_.-]*(?:key|token|secret|password|pwd|authorization)[a-z0-9_.-]*)"\s*:\s*"(?:\\.|[^"\\])*"`)
	reDiagJSONEscSecret = regexp.MustCompile(`(?i)\\"([a-z0-9_.-]*(?:key|token|secret|password|pwd|authorization)[a-z0-9_.-]*)\\"\s*:\s*\\"(?:\\\\\\"|\\\\[^"]|\\[^"\\]|[^"\\])*\\"`)
	reDiagInlineDQ      = regexp.MustCompile(`(?i)\b([a-z0-9_.-]*(?:key|token|secret|password|pwd|authorization))\s*([=:])\s*"(?:\\.|[^"\\])*"`)
	reDiagInlineSQ      = regexp.MustCompile(`(?i)\b([a-z0-9_.-]*(?:key|token|secret|password|pwd|authorization))\s*([=:])\s*'(?:\\.|[^'\\])*'`)
	reDiagBearer        = regexp.MustCompile(`(?i)\bBearer\s+(?:\[REDACTED\]|[^\s"',;&\]}\\]+)`)
	reDiagDSBot         = regexp.MustCompile(`\bdsb_live_[A-Za-z0-9_-]+`)
	reDiagSK            = regexp.MustCompile(`\bsk-[A-Za-z0-9._-]{3,}`)
	reDiagToneTok        = regexp.MustCompile(`\b(vst|vct|vrt)_[A-Za-z0-9._~+/=-]+`)
	reDiagInline        = regexp.MustCompile(`(?i)\b([a-z0-9_.-]*(?:key|token|secret|password|pwd|authorization))\s*([=:])\s*(?:Bearer\s+)?(?:(?:sk-|dsb_live_|vst_|vct_|vrt_)?\[REDACTED\]|[^\s"',;&\]}]+)`)
	reDiagIntlPhone     = regexp.MustCompile(`(\+\d{1,3})(?:[- ]?\d){3,}[- ]?(\d{4})\b`)
	reDiagCNMobile      = regexp.MustCompile(`\b(1[3-9]\d)\d{4}(\d{4})\b`)
)

// RedactText scrubs bearer/API tokens, sensitive JSON or inline key-value pairs, and phone numbers.
func RedactText(input string) string {
	if input == "" {
		return ""
	}
	s := reDiagJSONSecret.ReplaceAllString(input, `"${1}":"[REDACTED]"`)
	s = reDiagJSONEscSecret.ReplaceAllString(s, `\"${1}\":\"[REDACTED]\"`)
	s = reDiagInlineDQ.ReplaceAllString(s, `${1}${2}"[REDACTED]"`)
	s = reDiagInlineSQ.ReplaceAllString(s, `${1}${2}'[REDACTED]'`)
	s = reDiagBearer.ReplaceAllString(s, "Bearer [REDACTED]")
	s = reDiagDSBot.ReplaceAllString(s, "dsb_live_[REDACTED]")
	s = reDiagSK.ReplaceAllString(s, "sk-[REDACTED]")
	s = reDiagToneTok.ReplaceAllString(s, "${1}_[REDACTED]")
	s = reDiagInline.ReplaceAllString(s, "${1}${2}[REDACTED]")
	s = reDiagIntlPhone.ReplaceAllString(s, "${1}****${2}")
	s = reDiagCNMobile.ReplaceAllString(s, "${1}****${2}")
	return s
}

func isSensitiveDiagAttrKey(k string) bool {
	lk := strings.ToLower(strings.TrimSpace(k))
	return strings.Contains(lk, "key") ||
		strings.Contains(lk, "token") ||
		strings.Contains(lk, "secret") ||
		strings.Contains(lk, "password") ||
		strings.Contains(lk, "pwd") ||
		lk == "authorization"
}

func scrubDiagLogs(logs []DiagLogEntry) []DiagLogEntry {
	if len(logs) == 0 {
		return []DiagLogEntry{}
	}
	out := make([]DiagLogEntry, 0, len(logs))
	for _, entry := range logs {
		cleaned := DiagLogEntry{
			TimeUTC: strings.TrimSpace(entry.TimeUTC),
			Level:   strings.TrimSpace(entry.Level),
			Source:  RedactText(strings.TrimSpace(entry.Source)),
			Message: RedactText(entry.Message),
		}
		if len(entry.Attrs) > 0 {
			cleaned.Attrs = make(map[string]string, len(entry.Attrs))
			for k, v := range entry.Attrs {
				if isSensitiveDiagAttrKey(k) {
					cleaned.Attrs[k] = "[REDACTED]"
				} else {
					cleaned.Attrs[k] = RedactText(v)
				}
			}
		}
		out = append(out, cleaned)
	}
	return out
}

// ComputeDiagFingerprint returns the lowercase SHA-256 hex fingerprint for deduplication.
func ComputeDiagFingerprint(tenantID, deviceOrNode, component, errorCode string) string {
	raw := strings.TrimSpace(tenantID) + "|" +
		strings.TrimSpace(deviceOrNode) + "|" +
		strings.TrimSpace(component) + "|" +
		strings.TrimSpace(errorCode)
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func normalizeDiagSeverity(sev string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(sev))
	if s == "" {
		return "warn", nil
	}
	switch s {
	case "info", "warn", "critical":
		return s, nil
	default:
		return "", fmt.Errorf("%w: invalid diag severity %q", ErrInvalidArgument, sev)
	}
}

func scanDiagIncident(row pgx.Row) (DiagIncident, error) {
	var (
		inc     DiagIncident
		logsRaw string
	)
	if err := row.Scan(
		&inc.TenantID, &inc.ID, &inc.Fingerprint, &inc.Source, &inc.Severity, &inc.Status,
		&inc.Component, &inc.ErrorCode, &inc.Summary, &inc.Detail, &logsRaw,
		&inc.ClientIP, &inc.NodeOrHost, &inc.DeviceID, &inc.DeviceKind, &inc.FPPrefix,
		&inc.UserID, &inc.Occurrences, &inc.DispatchedAt, &inc.DSBotPending, &inc.ThreadKey,
		&inc.FirstSeenAt, &inc.LastSeenAt, &inc.AckedAt, &inc.AckedBy, &inc.ResolvedAt,
		&inc.CreatedAt, &inc.UpdatedAt,
	); err != nil {
		return DiagIncident{}, err
	}
	if strings.TrimSpace(logsRaw) != "" {
		if uErr := json.Unmarshal([]byte(logsRaw), &inc.Logs); uErr != nil {
			return DiagIncident{}, fmt.Errorf("unmarshal diag logs: %w", uErr)
		}
	}
	if inc.Logs == nil {
		inc.Logs = []DiagLogEntry{}
	}
	return inc, nil
}

// UpsertDiagIncident atomically inserts or merges an open diagnostic incident under tenant RLS,
// enforcing server-side RedactText and computing cooldown-aware dispatch eligibility.
func (s *Store) UpsertDiagIncident(ctx context.Context, tenantID string, in DiagIncident, cooldown time.Duration) (DiagIncidentUpsertResult, error) {
	tid := strings.TrimSpace(tenantID)
	if tid == "" {
		return DiagIncidentUpsertResult{}, ErrEmptyTenant
	}
	component := strings.TrimSpace(in.Component)
	errorCode := strings.TrimSpace(in.ErrorCode)
	summary := RedactText(strings.TrimSpace(in.Summary))
	if component == "" || errorCode == "" || summary == "" {
		return DiagIncidentUpsertResult{}, fmt.Errorf("%w: component, error_code, and summary are required", ErrInvalidArgument)
	}
	source := strings.TrimSpace(in.Source)
	if source == "" {
		source = "server"
	}
	severity, err := normalizeDiagSeverity(in.Severity)
	if err != nil {
		return DiagIncidentUpsertResult{}, err
	}
	detail := RedactText(in.Detail)
	scrubbedLogs := scrubDiagLogs(in.Logs)
	logsBytes, err := json.Marshal(scrubbedLogs)
	if err != nil {
		return DiagIncidentUpsertResult{}, fmt.Errorf("marshal diag logs: %w", err)
	}
	logsJSON := string(logsBytes)

	deviceID := strings.TrimSpace(in.DeviceID)
	nodeOrHost := strings.TrimSpace(in.NodeOrHost)
	deviceOrNode := deviceID
	if deviceOrNode == "" {
		deviceOrNode = nodeOrHost
	}
	fp := strings.TrimSpace(in.Fingerprint)
	if fp == "" {
		fp = ComputeDiagFingerprint(tid, deviceOrNode, component, errorCode)
	}
	threadKey := strings.TrimSpace(in.ThreadKey)
	if threadKey == "" {
		threadKey = "diag:" + fp
	}

	if cooldown < 0 {
		cooldown = 0
	}
	cooldownMS := cooldown.Milliseconds()

	var out DiagIncidentUpsertResult
	err = s.WithTx(ctx, tid, func(tx pgx.Tx) error {
		var existingID string
		selErr := tx.QueryRow(ctx, `
			SELECT id
			FROM diag_incidents
			WHERE tenant_id = $1 AND fingerprint = $2 AND status IN ('open', 'acked')
			FOR UPDATE
		`, tid, fp).Scan(&existingID)

		if selErr != nil && !errors.Is(selErr, pgx.ErrNoRows) {
			return fmt.Errorf("lock open diag incident: %w", selErr)
		}

		if errors.Is(selErr, pgx.ErrNoRows) {
			var (
				logsRaw string
				xmaxVal int64
			)
			qErr := tx.QueryRow(ctx, `
				INSERT INTO diag_incidents (
					tenant_id, id, fingerprint, source, severity, status,
					component, error_code, summary, detail, logs,
					client_ip, node_or_host, device_id, device_kind, fp_prefix,
					user_id, occurrences, dispatched_at, dsbot_pending, thread_key,
					first_seen_at, last_seen_at
				) VALUES (
					$1, COALESCE(NULLIF($2, ''), public.tone_id7()), $3, $4, $5, 'open',
					$6, $7, $8, $9, $10::text::jsonb,
					$11, $12, $13, $14, $15,
					$16, 1, NOW(), $17, $18,
					NOW(), NOW()
				)
				ON CONFLICT (tenant_id, fingerprint) WHERE status IN ('open', 'acked') DO UPDATE SET
					severity = CASE
						WHEN diag_incidents.severity = 'critical' OR EXCLUDED.severity = 'critical' THEN 'critical'
						WHEN diag_incidents.severity = 'warn' OR EXCLUDED.severity = 'warn' THEN 'warn'
						ELSE 'info'
					END,
					summary = EXCLUDED.summary,
					detail = CASE WHEN EXCLUDED.detail <> '' THEN EXCLUDED.detail ELSE diag_incidents.detail END,
					logs = CASE WHEN jsonb_array_length(EXCLUDED.logs) > 0 THEN EXCLUDED.logs ELSE diag_incidents.logs END,
					client_ip = CASE WHEN EXCLUDED.client_ip <> '' THEN EXCLUDED.client_ip ELSE diag_incidents.client_ip END,
					node_or_host = CASE WHEN EXCLUDED.node_or_host <> '' THEN EXCLUDED.node_or_host ELSE diag_incidents.node_or_host END,
					device_id = CASE WHEN EXCLUDED.device_id <> '' THEN EXCLUDED.device_id ELSE diag_incidents.device_id END,
					device_kind = CASE WHEN EXCLUDED.device_kind <> '' THEN EXCLUDED.device_kind ELSE diag_incidents.device_kind END,
					fp_prefix = CASE WHEN EXCLUDED.fp_prefix <> '' THEN EXCLUDED.fp_prefix ELSE diag_incidents.fp_prefix END,
					user_id = CASE WHEN EXCLUDED.user_id <> '' THEN EXCLUDED.user_id ELSE diag_incidents.user_id END,
					occurrences = diag_incidents.occurrences + 1,
					dispatched_at = CASE
						WHEN diag_incidents.status = 'acked' THEN diag_incidents.dispatched_at
						WHEN diag_incidents.dispatched_at IS NULL
						  OR diag_incidents.dispatched_at <= NOW() - ($19::bigint * INTERVAL '1 millisecond')
						THEN NOW()
						ELSE diag_incidents.dispatched_at
					END,
					last_seen_at = NOW(),
					updated_at = NOW()
				RETURNING tenant_id, id, fingerprint, source, severity, status,
				          component, error_code, summary, detail, logs::text,
				          client_ip, node_or_host, device_id, device_kind, fp_prefix,
				          user_id, occurrences, dispatched_at, dsbot_pending, thread_key,
				          first_seen_at, last_seen_at, acked_at, acked_by, resolved_at, created_at, updated_at,
				          xmax::text::bigint
			`,
				tid, strings.TrimSpace(in.ID), fp, source, severity,
				component, errorCode, summary, detail, logsJSON,
				strings.TrimSpace(in.ClientIP), nodeOrHost, deviceID,
				strings.TrimSpace(in.DeviceKind), strings.TrimSpace(in.FPPrefix),
				strings.TrimSpace(in.UserID), in.DSBotPending, threadKey,
				cooldownMS,
			).Scan(
				&out.Incident.TenantID, &out.Incident.ID, &out.Incident.Fingerprint, &out.Incident.Source,
				&out.Incident.Severity, &out.Incident.Status, &out.Incident.Component, &out.Incident.ErrorCode,
				&out.Incident.Summary, &out.Incident.Detail, &logsRaw, &out.Incident.ClientIP,
				&out.Incident.NodeOrHost, &out.Incident.DeviceID, &out.Incident.DeviceKind, &out.Incident.FPPrefix,
				&out.Incident.UserID, &out.Incident.Occurrences, &out.Incident.DispatchedAt, &out.Incident.DSBotPending,
				&out.Incident.ThreadKey, &out.Incident.FirstSeenAt, &out.Incident.LastSeenAt,
				&out.Incident.AckedAt, &out.Incident.AckedBy, &out.Incident.ResolvedAt,
				&out.Incident.CreatedAt, &out.Incident.UpdatedAt, &xmaxVal,
			)
			if qErr != nil {
				return fmt.Errorf("upsert diag incident: %w", qErr)
			}
			if uErr := json.Unmarshal([]byte(logsRaw), &out.Incident.Logs); uErr != nil {
				return fmt.Errorf("unmarshal diag logs: %w", uErr)
			}
			if out.Incident.Logs == nil {
				out.Incident.Logs = []DiagLogEntry{}
			}
			out.Created = xmaxVal == 0
			out.ShouldDispatch = out.Incident.Status == "open" && (out.Created || cooldownMS == 0)
			return nil
		}

		var logsRaw string
		qErr := tx.QueryRow(ctx, `
			WITH prev AS (
				SELECT id, status, dispatched_at
				FROM diag_incidents
				WHERE tenant_id = $1 AND id = $2
			)
			UPDATE diag_incidents d
			SET severity = CASE
					WHEN d.severity = 'critical' OR $3 = 'critical' THEN 'critical'
					WHEN d.severity = 'warn' OR $3 = 'warn' THEN 'warn'
					ELSE 'info'
				END,
				summary = $4,
				detail = CASE WHEN $5 <> '' THEN $5 ELSE d.detail END,
				logs = CASE WHEN jsonb_array_length($6::text::jsonb) > 0 THEN $6::text::jsonb ELSE d.logs END,
				client_ip = CASE WHEN $7 <> '' THEN $7 ELSE d.client_ip END,
				node_or_host = CASE WHEN $8 <> '' THEN $8 ELSE d.node_or_host END,
				device_id = CASE WHEN $9 <> '' THEN $9 ELSE d.device_id END,
				device_kind = CASE WHEN $10 <> '' THEN $10 ELSE d.device_kind END,
				fp_prefix = CASE WHEN $11 <> '' THEN $11 ELSE d.fp_prefix END,
				user_id = CASE WHEN $12 <> '' THEN $12 ELSE d.user_id END,
				occurrences = d.occurrences + 1,
				dispatched_at = CASE
					WHEN p.status = 'acked' THEN d.dispatched_at
					WHEN p.dispatched_at IS NULL
					  OR p.dispatched_at <= NOW() - ($13::bigint * INTERVAL '1 millisecond')
					THEN NOW()
					ELSE d.dispatched_at
				END,
				last_seen_at = NOW(),
				updated_at = NOW()
			FROM prev p
			WHERE d.tenant_id = $1 AND d.id = p.id
			RETURNING d.tenant_id, d.id, d.fingerprint, d.source, d.severity, d.status,
			          d.component, d.error_code, d.summary, d.detail, d.logs::text,
			          d.client_ip, d.node_or_host, d.device_id, d.device_kind, d.fp_prefix,
			          d.user_id, d.occurrences, d.dispatched_at, d.dsbot_pending, d.thread_key,
			          d.first_seen_at, d.last_seen_at, d.acked_at, d.acked_by, d.resolved_at,
			          d.created_at, d.updated_at,
			          (p.status = 'open' AND (p.dispatched_at IS NULL OR p.dispatched_at <= NOW() - ($13::bigint * INTERVAL '1 millisecond'))) AS should_dispatch
		`,
			tid, existingID, severity, summary, detail, logsJSON,
			strings.TrimSpace(in.ClientIP), nodeOrHost, deviceID,
			strings.TrimSpace(in.DeviceKind), strings.TrimSpace(in.FPPrefix),
			strings.TrimSpace(in.UserID), cooldownMS,
		).Scan(
			&out.Incident.TenantID, &out.Incident.ID, &out.Incident.Fingerprint, &out.Incident.Source,
			&out.Incident.Severity, &out.Incident.Status, &out.Incident.Component, &out.Incident.ErrorCode,
			&out.Incident.Summary, &out.Incident.Detail, &logsRaw, &out.Incident.ClientIP,
			&out.Incident.NodeOrHost, &out.Incident.DeviceID, &out.Incident.DeviceKind, &out.Incident.FPPrefix,
			&out.Incident.UserID, &out.Incident.Occurrences, &out.Incident.DispatchedAt, &out.Incident.DSBotPending,
			&out.Incident.ThreadKey, &out.Incident.FirstSeenAt, &out.Incident.LastSeenAt,
			&out.Incident.AckedAt, &out.Incident.AckedBy, &out.Incident.ResolvedAt,
			&out.Incident.CreatedAt, &out.Incident.UpdatedAt, &out.ShouldDispatch,
		)
		if qErr != nil {
			return fmt.Errorf("update diag incident: %w", qErr)
		}
		if uErr := json.Unmarshal([]byte(logsRaw), &out.Incident.Logs); uErr != nil {
			return fmt.Errorf("unmarshal diag logs: %w", uErr)
		}
		if out.Incident.Logs == nil {
			out.Incident.Logs = []DiagLogEntry{}
		}
		out.Created = false
		return nil
	})
	return out, err
}

// MarkDiagDSBotPending updates dsbot_pending for an incident inside tenant RLS scope.
func (s *Store) MarkDiagDSBotPending(ctx context.Context, tenantID, incidentID string, pending bool) error {
	id := strings.TrimSpace(incidentID)
	if id == "" {
		return fmt.Errorf("%w: incident_id is required", ErrInvalidArgument)
	}
	return s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE diag_incidents
			SET dsbot_pending = $3,
			    updated_at = NOW()
			WHERE tenant_id = $1 AND id = $2
		`, strings.TrimSpace(tenantID), id, pending)
		if err != nil {
			return fmt.Errorf("mark diag dsbot pending: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// ListPendingDSBotIncidents returns open incidents awaiting ds-bot dispatch.
func (s *Store) ListPendingDSBotIncidents(ctx context.Context, tenantID string, limit int) ([]DiagIncident, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	var list []DiagIncident
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, `
			SELECT tenant_id, id, fingerprint, source, severity, status,
			       component, error_code, summary, detail, logs::text,
			       client_ip, node_or_host, device_id, device_kind, fp_prefix,
			       user_id, occurrences, dispatched_at, dsbot_pending, thread_key,
			       first_seen_at, last_seen_at, acked_at, acked_by, resolved_at, created_at, updated_at
			FROM diag_incidents
			WHERE tenant_id = $1 AND status = 'open' AND dsbot_pending = true
			ORDER BY last_seen_at ASC, id ASC
			LIMIT $2
		`, strings.TrimSpace(tenantID), limit)
		if qErr != nil {
			return fmt.Errorf("list pending dsbot incidents: %w", qErr)
		}
		defer rows.Close()

		list = []DiagIncident{}
		for rows.Next() {
			inc, sErr := scanDiagIncident(rows)
			if sErr != nil {
				return fmt.Errorf("scan pending diag incident: %w", sErr)
			}
			list = append(list, inc)
		}
		return rows.Err()
	})
	return list, err
}

// AckDiagIncident manually transitions a diagnostic incident to "acked" or "resolved" under tenant RLS.
func (s *Store) AckDiagIncident(ctx context.Context, tenantID, incidentID, status, actorID string) (DiagIncident, error) {
	tid := strings.TrimSpace(tenantID)
	if tid == "" {
		return DiagIncident{}, ErrEmptyTenant
	}
	id := strings.TrimSpace(incidentID)
	if id == "" {
		return DiagIncident{}, fmt.Errorf("%w: incident_id is required", ErrInvalidArgument)
	}
	st := strings.ToLower(strings.TrimSpace(status))
	if st != "acked" && st != "resolved" {
		return DiagIncident{}, fmt.Errorf("%w: status must be acked or resolved", ErrInvalidArgument)
	}
	actor := strings.TrimSpace(actorID)

	var out DiagIncident
	err := s.WithTx(ctx, tid, func(tx pgx.Tx) error {
		var row pgx.Row
		if st == "acked" {
			row = tx.QueryRow(ctx, `
				UPDATE diag_incidents
				SET status = 'acked',
				    acked_at = NOW(),
				    acked_by = $3,
				    dsbot_pending = false,
				    updated_at = NOW()
				WHERE tenant_id = $1 AND id = $2
				RETURNING tenant_id, id, fingerprint, source, severity, status,
				          component, error_code, summary, detail, logs::text,
				          client_ip, node_or_host, device_id, device_kind, fp_prefix,
				          user_id, occurrences, dispatched_at, dsbot_pending, thread_key,
				          first_seen_at, last_seen_at, acked_at, acked_by, resolved_at, created_at, updated_at
			`, tid, id, actor)
		} else {
			row = tx.QueryRow(ctx, `
				UPDATE diag_incidents
				SET status = 'resolved',
				    resolved_at = NOW(),
				    acked_at = COALESCE(acked_at, NOW()),
				    acked_by = CASE WHEN $3 <> '' THEN $3 ELSE acked_by END,
				    dsbot_pending = false,
				    updated_at = NOW()
				WHERE tenant_id = $1 AND id = $2
				RETURNING tenant_id, id, fingerprint, source, severity, status,
				          component, error_code, summary, detail, logs::text,
				          client_ip, node_or_host, device_id, device_kind, fp_prefix,
				          user_id, occurrences, dispatched_at, dsbot_pending, thread_key,
				          first_seen_at, last_seen_at, acked_at, acked_by, resolved_at, created_at, updated_at
			`, tid, id, actor)
		}
		inc, sErr := scanDiagIncident(row)
		if errors.Is(sErr, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if sErr != nil {
			return fmt.Errorf("ack diag incident: %w", sErr)
		}
		out = inc
		return nil
	})
	return out, err
}

// PruneDiagIncidents deletes non-open diagnostic incidents older than retention in bounded batches under RLS.
func (s *Store) PruneDiagIncidents(ctx context.Context, tenantID string, retention time.Duration, batchLimit int) (int64, error) {
	tid := strings.TrimSpace(tenantID)
	if tid == "" {
		return 0, ErrEmptyTenant
	}
	if retention <= 0 {
		retention = 30 * 24 * time.Hour
	}
	if batchLimit <= 0 {
		batchLimit = 500
	}
	if batchLimit > 5000 {
		batchLimit = 5000
	}
	var deleted int64
	err := s.WithTx(ctx, tid, func(tx pgx.Tx) error {
		tag, dErr := tx.Exec(ctx, `
			DELETE FROM diag_incidents
			WHERE tenant_id = $1
			  AND id IN (
				SELECT id
				FROM diag_incidents
				WHERE tenant_id = $1
				  AND status <> 'open'
				  AND updated_at < NOW() - ($2::bigint * INTERVAL '1 millisecond')
				ORDER BY updated_at ASC
				LIMIT $3
			  )
		`, tid, retention.Milliseconds(), batchLimit)
		if dErr != nil {
			return fmt.Errorf("prune diag incidents: %w", dErr)
		}
		deleted = tag.RowsAffected()
		return nil
	})
	return deleted, err
}

// ResolveDiagIncident transitions a matching open incident to resolved and reports whether a transition occurred.
func (s *Store) ResolveDiagIncident(ctx context.Context, tenantID, fingerprint string) (DiagIncident, bool, error) {
	fp := strings.TrimSpace(fingerprint)
	if fp == "" {
		return DiagIncident{}, false, fmt.Errorf("%w: fingerprint is required", ErrInvalidArgument)
	}
	var (
		out         DiagIncident
		transitioned bool
	)
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `
			UPDATE diag_incidents
			SET status = 'resolved',
			    resolved_at = NOW(),
			    dsbot_pending = false,
			    updated_at = NOW()
			WHERE tenant_id = $1 AND fingerprint = $2 AND status IN ('open', 'acked')
			RETURNING tenant_id, id, fingerprint, source, severity, status,
			          component, error_code, summary, detail, logs::text,
			          client_ip, node_or_host, device_id, device_kind, fp_prefix,
			          user_id, occurrences, dispatched_at, dsbot_pending, thread_key,
			          first_seen_at, last_seen_at, acked_at, acked_by, resolved_at, created_at, updated_at
		`, strings.TrimSpace(tenantID), fp)
		inc, sErr := scanDiagIncident(row)
		if errors.Is(sErr, pgx.ErrNoRows) {
			return nil
		}
		if sErr != nil {
			return fmt.Errorf("resolve diag incident: %w", sErr)
		}
		out = inc
		transitioned = true
		return nil
	})
	return out, transitioned, err
}

// ListDiagIncidents returns diagnostic incidents matching filter within tenant RLS scope.
func (s *Store) ListDiagIncidents(ctx context.Context, tenantID string, filter DiagFilter) ([]DiagIncident, error) {
	limit := filter.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}
	offset := filter.Offset
	if offset < 0 {
		offset = 0
	}
	var list []DiagIncident
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, `
			SELECT tenant_id, id, fingerprint, source, severity, status,
			       component, error_code, summary, detail, logs::text,
			       client_ip, node_or_host, device_id, device_kind, fp_prefix,
			       user_id, occurrences, dispatched_at, dsbot_pending, thread_key,
			       first_seen_at, last_seen_at, acked_at, acked_by, resolved_at, created_at, updated_at
			FROM diag_incidents
			WHERE tenant_id = $1
			  AND ($2 = '' OR status = $2)
			  AND ($3 = '' OR severity = $3)
			  AND ($4 = '' OR component = $4)
			ORDER BY last_seen_at DESC, id DESC
			LIMIT $5 OFFSET $6
		`, strings.TrimSpace(tenantID),
			strings.TrimSpace(filter.Status),
			strings.TrimSpace(filter.Severity),
			strings.TrimSpace(filter.Component),
			limit, offset,
		)
		if qErr != nil {
			return fmt.Errorf("list diag incidents: %w", qErr)
		}
		defer rows.Close()

		list = []DiagIncident{}
		for rows.Next() {
			inc, sErr := scanDiagIncident(rows)
			if sErr != nil {
				return fmt.Errorf("scan diag incident: %w", sErr)
			}
			list = append(list, inc)
		}
		return rows.Err()
	})
	return list, err
}

// MergeTenantMeta atomically merges JSONB metadata into tenants.meta and optionally sets tenants.group_id.
func (s *Store) MergeTenantMeta(ctx context.Context, tenantID, edition string, patch map[string]any, setGroupID string) error {
	tid := strings.TrimSpace(tenantID)
	if tid == "" {
		return ErrEmptyTenant
	}
	ed := strings.TrimSpace(edition)
	if ed == "" {
		ed = "onprem"
	}
	if patch == nil {
		patch = map[string]any{}
	}
	patchBytes, err := json.Marshal(patch)
	if err != nil {
		return fmt.Errorf("marshal tenant meta patch: %w", err)
	}
	gid := strings.TrimSpace(setGroupID)
	hasGroup := gid != ""

	return s.WithTx(ctx, tid, func(tx pgx.Tx) error {
		_, qErr := tx.Exec(ctx, `
			INSERT INTO tenants (tenant_id, name, edition, group_id, meta)
			VALUES ($1, $1, $2, $3, $4::text::jsonb)
			ON CONFLICT (tenant_id) DO UPDATE SET
				group_id = CASE WHEN $5 THEN EXCLUDED.group_id ELSE tenants.group_id END,
				meta = COALESCE(tenants.meta, '{}'::jsonb) || EXCLUDED.meta,
				updated_at = NOW()
		`, tid, ed, gid, string(patchBytes), hasGroup)
		if qErr != nil {
			return fmt.Errorf("merge tenant meta: %w", qErr)
		}
		return nil
	})
}

// GetDiagOutboxStats returns per-status outbox counts within tenant RLS scope.
func (s *Store) GetDiagOutboxStats(ctx context.Context, tenantID string) (DiagOutboxStats, error) {
	var stats DiagOutboxStats
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT
				COUNT(*) FILTER (WHERE status = 'pending'),
				COUNT(*) FILTER (WHERE status = 'leased'),
				COUNT(*) FILTER (WHERE status = 'failed'),
				COUNT(*) FILTER (WHERE status = 'sent')
			FROM outbox
			WHERE tenant_id = $1
		`, strings.TrimSpace(tenantID)).Scan(&stats.Pending, &stats.Leased, &stats.Failed, &stats.Sent)
	})
	return stats, err
}

// CheckMonthlyPartitionsReady verifies whether current and next UTC month partitions exist
// for co-located calls and audits tables in tone_parts.
func (s *Store) CheckMonthlyPartitionsReady(ctx context.Context) (currentReady bool, nextReady bool, err error) {
	if s == nil || s.pool == nil {
		return false, false, fmt.Errorf("%w: uninitialized store", ErrInvalidArgument)
	}
	qErr := s.pool.QueryRow(ctx, `
		WITH months AS (
			SELECT
				to_char(date_trunc('month', NOW() AT TIME ZONE 'UTC'), 'YYYY_MM') AS cur_ym,
				to_char(date_trunc('month', NOW() AT TIME ZONE 'UTC') + INTERVAL '1 month', 'YYYY_MM') AS nxt_ym
		)
		SELECT
			EXISTS (
				SELECT 1 FROM pg_catalog.pg_class c
				JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
				WHERE n.nspname = 'tone_parts' AND c.relname = 'calls_' || m.cur_ym
			) AND EXISTS (
				SELECT 1 FROM pg_catalog.pg_class c
				JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
				WHERE n.nspname = 'tone_parts' AND c.relname = 'audits_' || m.cur_ym
			),
			EXISTS (
				SELECT 1 FROM pg_catalog.pg_class c
				JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
				WHERE n.nspname = 'tone_parts' AND c.relname = 'calls_' || m.nxt_ym
			) AND EXISTS (
				SELECT 1 FROM pg_catalog.pg_class c
				JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
				WHERE n.nspname = 'tone_parts' AND c.relname = 'audits_' || m.nxt_ym
			)
		FROM months m
	`).Scan(&currentReady, &nextReady)
	if qErr != nil {
		return false, false, fmt.Errorf("check monthly partitions ready: %w", qErr)
	}
	return currentReady, nextReady, nil
}
