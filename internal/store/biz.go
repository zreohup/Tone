package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"
)

var uuidV7Pattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// NewUUIDv7 generates a 36-character lowercase RFC 9562 UUIDv7 string.
func NewUUIDv7() string {
	var b [16]byte
	ms := uint64(time.Now().UTC().UnixMilli())
	b[0] = byte(ms >> 40)
	b[1] = byte(ms >> 32)
	b[2] = byte(ms >> 24)
	b[3] = byte(ms >> 16)
	b[4] = byte(ms >> 8)
	b[5] = byte(ms)
	if _, err := rand.Read(b[6:]); err != nil {
		binary.BigEndian.PutUint64(b[6:14], uint64(time.Now().UTC().UnixNano()))
	}
	b[6] = (b[6] & 0x0f) | 0x70
	b[8] = (b[8] & 0x3f) | 0x80

	var dst [36]byte
	hex.Encode(dst[0:8], b[0:4])
	dst[8] = '-'
	hex.Encode(dst[9:13], b[4:6])
	dst[13] = '-'
	hex.Encode(dst[14:18], b[6:8])
	dst[18] = '-'
	hex.Encode(dst[19:23], b[8:10])
	dst[23] = '-'
	hex.Encode(dst[24:36], b[10:16])
	return string(dst[:])
}

// IsUUIDv7 reports whether id is a canonical 36-char lowercase RFC 9562 UUIDv7.
func IsUUIDv7(id string) bool {
	return uuidV7Pattern.MatchString(strings.TrimSpace(id))
}

func normalizePhoneDigits(raw string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(raw) {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// buildCJKTokens splits CJK runs into overlapping bigrams and unigrams so PostgreSQL
// simple tsvector matches short Chinese terms offline without external extensions.
func buildCJKTokens(text string) string {
	var out []string
	seen := make(map[string]struct{}, 64)
	add := func(tok string) {
		if tok == "" {
			return
		}
		if _, ok := seen[tok]; ok {
			return
		}
		seen[tok] = struct{}{}
		out = append(out, tok)
	}

	var run []rune
	flush := func() {
		if len(run) == 0 {
			return
		}
		for i := 0; i < len(run); i++ {
			if i+2 <= len(run) {
				add(string(run[i : i+2]))
			}
			if i+3 <= len(run) {
				add(string(run[i : i+3]))
			}
		}
		if len(run) == 1 {
			add(string(run))
		}
		run = run[:0]
	}

	for _, r := range text {
		if unicode.Is(unicode.Han, r) {
			run = append(run, r)
		} else {
			flush()
		}
	}
	flush()
	return strings.Join(out, " ")
}

// OpsListTenants returns all tenants with live cross-tenant counts via tone_sys.sys_ops_list_tenants().
func (s *Store) OpsListTenants(ctx context.Context) ([]OpsTenantSummary, error) {
	if s == nil || s.pool == nil {
		return nil, fmt.Errorf("%w: uninitialized store", ErrInvalidArgument)
	}
	rows, err := s.pool.Query(ctx, `
		SELECT tenant_id, code, name, edition, tier, status, group_id, meta::text,
		       balance_micros, frozen_micros, credit_micros, monthly_used_micros, monthly_cap_micros,
		       kb_space_id, sip_mode, model_mode, allow_global_fallback, cred_epoch, created_at, updated_at,
		       user_count, active_device_count, route_count, kb_doc_count, kb_chunk_count,
		       inbound_call_count, outbound_call_count, today_call_count, answered_call_count,
		       record_count, open_brief_count, sched_brief_count
		FROM tone_sys.sys_ops_list_tenants()
	`)
	if err != nil {
		return nil, fmt.Errorf("ops list tenants: %w", err)
	}
	defer rows.Close()

	list := []OpsTenantSummary{}
	for rows.Next() {
		var (
			item    OpsTenantSummary
			metaRaw string
		)
		if sErr := rows.Scan(
			&item.TenantID, &item.Code, &item.Name, &item.Edition, &item.Tier, &item.Status, &item.GroupID, &metaRaw,
			&item.BalanceMicros, &item.FrozenMicros, &item.CreditMicros, &item.MonthlyUsedMicros, &item.MonthlyCapMicros,
			&item.KBSpaceID, &item.SIPMode, &item.ModelMode, &item.AllowGlobalFallback, &item.CredEpoch,
			&item.CreatedAt, &item.UpdatedAt,
			&item.UserCount, &item.ActiveDeviceCount, &item.RouteCount, &item.KBDocCount, &item.KBChunkCount,
			&item.InboundCallCount, &item.OutboundCallCount, &item.TodayCallCount, &item.AnsweredCallCount,
			&item.RecordCount, &item.OpenBriefCount, &item.SchedBriefCount,
		); sErr != nil {
			return nil, fmt.Errorf("scan ops tenant summary: %w", sErr)
		}
		item.Meta = json.RawMessage(metaRaw)
		list = append(list, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate ops tenants: %w", err)
	}
	return list, nil
}

// DueBriefTenants returns distinct tenant IDs with scheduled due briefs via tone_sys.sys_due_brief_tenants().
func (s *Store) DueBriefTenants(ctx context.Context, now time.Time) ([]string, error) {
	if s == nil || s.pool == nil {
		return nil, fmt.Errorf("%w: uninitialized store", ErrInvalidArgument)
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	rows, err := s.pool.Query(ctx, `SELECT tenant_id FROM tone_sys.sys_due_brief_tenants($1)`, now.UTC())
	if err != nil {
		return nil, fmt.Errorf("due brief tenants: %w", err)
	}
	defer rows.Close()

	out := []string{}
	for rows.Next() {
		var tid string
		if sErr := rows.Scan(&tid); sErr != nil {
			return nil, fmt.Errorf("scan due brief tenant: %w", sErr)
		}
		out = append(out, tid)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate due brief tenants: %w", err)
	}
	return out, nil
}

// UpdateTenantOps updates tenant metadata, tier, status, quota caps, or governance locks under tenant RLS scope.
func (s *Store) UpdateTenantOps(ctx context.Context, tenantID string, patch TenantOpsPatch) (Tenant, error) {
	var metaPatchJSON string
	if len(patch.MetaPatch) > 0 {
		b, err := json.Marshal(patch.MetaPatch)
		if err != nil {
			return Tenant{}, fmt.Errorf("marshal tenant meta patch: %w", err)
		}
		metaPatchJSON = string(b)
	}

	var out Tenant
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		tid := strings.TrimSpace(tenantID)
		var (
			curSIPMode   string
			curModelMode string
			curFallback  bool
		)
		if cErr := tx.QueryRow(ctx, `
			SELECT sip_mode, model_mode, allow_global_fallback
			FROM tenants
			WHERE tenant_id = $1
			FOR UPDATE
		`, tid).Scan(&curSIPMode, &curModelMode, &curFallback); cErr != nil {
			if errors.Is(cErr, pgx.ErrNoRows) {
				return ErrNotFound
			}
			return fmt.Errorf("lock tenant for ops update: %w", cErr)
		}

		nextSIPMode := curSIPMode
		if patch.SIPMode != nil {
			nextSIPMode = strings.TrimSpace(*patch.SIPMode)
		}
		nextModelMode := curModelMode
		if patch.ModelMode != nil {
			nextModelMode = strings.TrimSpace(*patch.ModelMode)
		}
		nextFallback := curFallback
		if patch.AllowGlobalFallback != nil {
			nextFallback = *patch.AllowGlobalFallback
		}

		if !nextFallback {
			if nextSIPMode == "ops_managed" {
				var cnt int
				if qErr := tx.QueryRow(ctx, `
					SELECT COUNT(*)
					FROM trunks
					WHERE tenant_id = $1 AND managed_by = 'ops' AND enabled = true
				`, tid).Scan(&cnt); qErr != nil {
					return fmt.Errorf("check ops trunks before lock: %w", qErr)
				}
				if cnt == 0 {
					return fmt.Errorf("%w: no enabled ops trunk for sip_mode=ops_managed", ErrLockWithoutResource)
				}
			}
			if nextModelMode == "ops_managed" {
				var cnt int
				if qErr := tx.QueryRow(ctx, `
					SELECT COUNT(*)
					FROM provider_creds
					WHERE tenant_id = $1 AND managed_by = 'ops' AND enabled = true
				`, tid).Scan(&cnt); qErr != nil {
					return fmt.Errorf("check ops provider_creds before lock: %w", qErr)
				}
				if cnt == 0 {
					return fmt.Errorf("%w: no enabled ops provider_cred for model_mode=ops_managed", ErrLockWithoutResource)
				}
			}
		}

		govChanged := nextSIPMode != curSIPMode || nextModelMode != curModelMode || nextFallback != curFallback

		var metaRaw string
		qErr := tx.QueryRow(ctx, `
			UPDATE tenants
			SET name = COALESCE($2, name),
			    tier = COALESCE($3, tier),
			    status = COALESCE($4, status),
			    monthly_cap_micros = COALESCE($5, monthly_cap_micros),
			    credit_micros = COALESCE($6, credit_micros),
			    meta = CASE WHEN $7 <> '' THEN meta || $7::text::jsonb ELSE meta END,
			    sip_mode = $8,
			    model_mode = $9,
			    allow_global_fallback = $10,
			    cred_epoch = CASE WHEN $11 THEN cred_epoch + 1 ELSE cred_epoch END,
			    updated_at = NOW()
			WHERE tenant_id = $1
			RETURNING tenant_id, COALESCE(code, ''), name, edition, tier, status, group_id, meta::text,
			          balance_micros, frozen_micros, credit_micros, monthly_used_micros, monthly_cap_micros,
			          kb_space_id, auth_ver, sip_mode, model_mode, allow_global_fallback, cred_epoch,
			          created_at, updated_at
		`, tid, patch.Name, patch.Tier, patch.Status,
			patch.MonthlyCapMicros, patch.CreditMicros, metaPatchJSON,
			nextSIPMode, nextModelMode, nextFallback, govChanged,
		).Scan(
			&out.TenantID, &out.Code, &out.Name, &out.Edition, &out.Tier, &out.Status, &out.GroupID, &metaRaw,
			&out.BalanceMicros, &out.FrozenMicros, &out.CreditMicros, &out.MonthlyUsedMicros, &out.MonthlyCapMicros,
			&out.KBSpaceID, &out.AuthVer, &out.SIPMode, &out.ModelMode, &out.AllowGlobalFallback, &out.CredEpoch,
			&out.CreatedAt, &out.UpdatedAt,
		)
		if errors.Is(qErr, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if qErr != nil {
			if strings.Contains(qErr.Error(), "ops_tenant_protected") {
				return fmt.Errorf("%w: %v", ErrOpsTenantProtected, qErr)
			}
			return fmt.Errorf("update tenant ops: %w", qErr)
		}
		out.Meta = json.RawMessage(metaRaw)
		if govChanged {
			if _, nErr := tx.Exec(ctx, "SELECT pg_notify($1, $2)", CredEpochNotifyChannel, tid); nErr != nil {
				return fmt.Errorf("notify cred_epoch: %w", nErr)
			}
		}
		if nextSIPMode != curSIPMode {
			if _, nErr := tx.Exec(ctx, "SELECT pg_notify($1, $2)", TrunkChangedNotifyChannel, tid); nErr != nil {
				return fmt.Errorf("notify trunk_changed: %w", nErr)
			}
		}
		return nil
	})
	return out, err
}

// UpsertKBDoc atomically persists a knowledge base document and replaces its indexed chunks.
func (s *Store) UpsertKBDoc(ctx context.Context, tenantID string, doc KBDoc, chunks []KBChunk) (KBDoc, error) {
	title := strings.TrimSpace(doc.Title)
	if title == "" {
		return KBDoc{}, fmt.Errorf("%w: kb_doc title is required", ErrInvalidArgument)
	}
	kind := strings.ToLower(strings.TrimSpace(doc.Kind))
	if kind == "" {
		kind = "markdown"
	}
	if kind != "markdown" && kind != "txt" && kind != "csv" && kind != "faq" {
		return KBDoc{}, fmt.Errorf("%w: unsupported kb_doc kind %q", ErrInvalidArgument, kind)
	}
	docID := strings.TrimSpace(doc.ID)
	if docID == "" {
		docID = "kbd_" + NewUUIDv7()
	}
	cfgJSON, err := normalizeJSONObject(doc.ChunkCfg)
	if err != nil {
		return KBDoc{}, err
	}
	idxState := strings.TrimSpace(doc.IdxState)
	if idxState == "" {
		idxState = "ready"
	}

	var out KBDoc
	err = s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		tid := strings.TrimSpace(tenantID)
		var cfgRaw string
		qErr := tx.QueryRow(ctx, `
			INSERT INTO kb_docs (
				tenant_id, id, title, kind, raw_text, chunk_cfg, chunk_cnt, idx_state
			) VALUES (
				$1, $2, $3, $4, $5, $6::text::jsonb, $7, $8
			)
			ON CONFLICT (tenant_id, id) DO UPDATE SET
				title = EXCLUDED.title,
				kind = EXCLUDED.kind,
				raw_text = EXCLUDED.raw_text,
				chunk_cfg = EXCLUDED.chunk_cfg,
				chunk_cnt = EXCLUDED.chunk_cnt,
				idx_state = EXCLUDED.idx_state,
				updated_at = NOW()
			RETURNING tenant_id, id, title, kind, raw_text, chunk_cfg::text, chunk_cnt, idx_state, created_at, updated_at
		`, tid, docID, title, kind, doc.RawText, cfgJSON, len(chunks), idxState,
		).Scan(
			&out.TenantID, &out.ID, &out.Title, &out.Kind, &out.RawText,
			&cfgRaw, &out.ChunkCnt, &out.IdxState, &out.CreatedAt, &out.UpdatedAt,
		)
		if qErr != nil {
			return fmt.Errorf("upsert kb_doc: %w", qErr)
		}
		out.ChunkCfg = json.RawMessage(cfgRaw)

		if _, dErr := tx.Exec(ctx, `DELETE FROM kb_chunks WHERE tenant_id = $1 AND doc_id = $2`, tid, out.ID); dErr != nil {
			return fmt.Errorf("clear kb_chunks: %w", dErr)
		}

		for idx, ch := range chunks {
			chunkID := strings.TrimSpace(ch.ID)
			if chunkID == "" {
				chunkID = "kbc_" + NewUUIDv7()
			}
			seq := ch.Seq
			if seq <= 0 {
				seq = idx + 1
			}
			ftsSource := strings.TrimSpace(ch.Heading + " " + ch.FAQQ + " " + ch.Content)
			extraTok := strings.TrimSpace(ch.FTSTokens)
			if extraTok == "" {
				extraTok = buildCJKTokens(ftsSource)
			}
			if extraTok != "" {
				ftsSource = ftsSource + " " + extraTok
			}
			if _, iErr := tx.Exec(ctx, `
				INSERT INTO kb_chunks (
					tenant_id, id, doc_id, seq, heading, faq_q, content, fts
				) VALUES (
					$1, $2, $3, $4, $5, $6, $7, to_tsvector('simple', $8)
				)
			`, tid, chunkID, out.ID, seq, ch.Heading, ch.FAQQ, ch.Content, ftsSource); iErr != nil {
				return fmt.Errorf("insert kb_chunk seq=%d: %w", seq, iErr)
			}
		}
		return nil
	})
	return out, err
}

// ListKBDocs lists all knowledge base documents in the tenant ordered by most recently updated.
func (s *Store) ListKBDocs(ctx context.Context, tenantID string) ([]KBDoc, error) {
	var list []KBDoc
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, `
			SELECT tenant_id, id, title, kind, raw_text, chunk_cfg::text, chunk_cnt, idx_state, created_at, updated_at
			FROM kb_docs
			WHERE tenant_id = $1
			ORDER BY updated_at DESC, id ASC
		`, strings.TrimSpace(tenantID))
		if qErr != nil {
			return fmt.Errorf("list kb_docs: %w", qErr)
		}
		defer rows.Close()

		list = []KBDoc{}
		for rows.Next() {
			var (
				doc    KBDoc
				cfgRaw string
			)
			if sErr := rows.Scan(
				&doc.TenantID, &doc.ID, &doc.Title, &doc.Kind, &doc.RawText,
				&cfgRaw, &doc.ChunkCnt, &doc.IdxState, &doc.CreatedAt, &doc.UpdatedAt,
			); sErr != nil {
				return fmt.Errorf("scan kb_doc: %w", sErr)
			}
			doc.ChunkCfg = json.RawMessage(cfgRaw)
			list = append(list, doc)
		}
		return rows.Err()
	})
	return list, err
}

// GetKBDoc returns a knowledge base document and its ordered chunks.
func (s *Store) GetKBDoc(ctx context.Context, tenantID, docID string) (KBDoc, []KBChunk, error) {
	var (
		doc    KBDoc
		chunks []KBChunk
	)
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		tid := strings.TrimSpace(tenantID)
		did := strings.TrimSpace(docID)
		var cfgRaw string
		qErr := tx.QueryRow(ctx, `
			SELECT tenant_id, id, title, kind, raw_text, chunk_cfg::text, chunk_cnt, idx_state, created_at, updated_at
			FROM kb_docs
			WHERE tenant_id = $1 AND id = $2
		`, tid, did).Scan(
			&doc.TenantID, &doc.ID, &doc.Title, &doc.Kind, &doc.RawText,
			&cfgRaw, &doc.ChunkCnt, &doc.IdxState, &doc.CreatedAt, &doc.UpdatedAt,
		)
		if errors.Is(qErr, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if qErr != nil {
			return fmt.Errorf("get kb_doc: %w", qErr)
		}
		doc.ChunkCfg = json.RawMessage(cfgRaw)

		rows, cErr := tx.Query(ctx, `
			SELECT tenant_id, id, doc_id, seq, heading, faq_q, content, created_at
			FROM kb_chunks
			WHERE tenant_id = $1 AND doc_id = $2
			ORDER BY seq ASC
		`, tid, did)
		if cErr != nil {
			return fmt.Errorf("list kb_chunks for doc: %w", cErr)
		}
		defer rows.Close()

		chunks = []KBChunk{}
		for rows.Next() {
			var ch KBChunk
			if sErr := rows.Scan(
				&ch.TenantID, &ch.ID, &ch.DocID, &ch.Seq, &ch.Heading, &ch.FAQQ, &ch.Content, &ch.CreatedAt,
			); sErr != nil {
				return fmt.Errorf("scan kb_chunk: %w", sErr)
			}
			chunks = append(chunks, ch)
		}
		return rows.Err()
	})
	return doc, chunks, err
}

// ListKBChunks lists chunks for a specific doc (or all docs when docID is empty).
func (s *Store) ListKBChunks(ctx context.Context, tenantID, docID string) ([]KBChunk, error) {
	var list []KBChunk
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, `
			SELECT tenant_id, id, doc_id, seq, heading, faq_q, content, created_at
			FROM kb_chunks
			WHERE tenant_id = $1 AND ($2 = '' OR doc_id = $2)
			ORDER BY doc_id ASC, seq ASC
			LIMIT 500
		`, strings.TrimSpace(tenantID), strings.TrimSpace(docID))
		if qErr != nil {
			return fmt.Errorf("list kb_chunks: %w", qErr)
		}
		defer rows.Close()

		list = []KBChunk{}
		for rows.Next() {
			var ch KBChunk
			if sErr := rows.Scan(
				&ch.TenantID, &ch.ID, &ch.DocID, &ch.Seq, &ch.Heading, &ch.FAQQ, &ch.Content, &ch.CreatedAt,
			); sErr != nil {
				return fmt.Errorf("scan kb_chunk: %w", sErr)
			}
			list = append(list, ch)
		}
		return rows.Err()
	})
	return list, err
}

// DeleteKBDoc deletes a knowledge base document and cascades to its chunks.
func (s *Store) DeleteKBDoc(ctx context.Context, tenantID, docID string) error {
	return s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		tag, qErr := tx.Exec(ctx, `
			DELETE FROM kb_docs
			WHERE tenant_id = $1 AND id = $2
		`, strings.TrimSpace(tenantID), strings.TrimSpace(docID))
		if qErr != nil {
			return fmt.Errorf("delete kb_doc: %w", qErr)
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// SearchKBChunks performs 100% offline PostgreSQL native hybrid retrieval combining
// ts_rank_cd full-text search, pg_trgm word_similarity, and short-term ILIKE boosting.
func (s *Store) SearchKBChunks(ctx context.Context, tenantID, query string, limit int) ([]KBChunkHit, error) {
	kw := strings.TrimSpace(query)
	if kw == "" {
		return []KBChunkHit{}, nil
	}
	if limit <= 0 {
		limit = 8
	}
	if limit > 50 {
		limit = 50
	}

	likePat := "%" + escapeLike(kw) + "%"
	ftsQuery := kw
	if cjk := buildCJKTokens(kw); cjk != "" {
		ftsQuery = kw + " " + cjk
	}

	var hits []KBChunkHit
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, `
			WITH q AS (
				SELECT
					$2::text AS raw_kw,
					$3::text AS like_pat,
					websearch_to_tsquery('simple', $4) AS tsq,
					plainto_tsquery('simple', $2) AS plain_tsq
			),
			scored AS (
				SELECT
					c.tenant_id,
					c.id,
					c.doc_id,
					c.seq,
					c.heading,
					c.faq_q,
					c.content,
					c.created_at,
					d.title AS doc_title,
					d.kind AS doc_kind,
					(
						COALESCE(ts_rank_cd(c.fts, q.tsq), 0) * 1.4
						+ COALESCE(ts_rank_cd(c.fts, q.plain_tsq), 0) * 1.2
						+ GREATEST(
							word_similarity(q.raw_kw, c.heading || ' ' || c.faq_q || ' ' || c.content),
							similarity(q.raw_kw, c.faq_q)
						) * 1.1
						+ CASE WHEN c.faq_q ILIKE q.like_pat ESCAPE '\' THEN 0.85 ELSE 0 END
						+ CASE WHEN c.heading ILIKE q.like_pat ESCAPE '\' THEN 0.65 ELSE 0 END
						+ CASE WHEN c.content ILIKE q.like_pat ESCAPE '\' THEN 0.50 ELSE 0 END
					)::float8 AS score
				FROM kb_chunks c
				JOIN kb_docs d ON d.tenant_id = c.tenant_id AND d.id = c.doc_id
				CROSS JOIN q
				WHERE c.tenant_id = $1
				  AND (
					  c.fts @@ q.tsq
					  OR c.fts @@ q.plain_tsq
					  OR (c.heading || ' ' || c.faq_q || ' ' || c.content) ILIKE q.like_pat ESCAPE '\'
					  OR word_similarity(q.raw_kw, c.heading || ' ' || c.faq_q || ' ' || c.content) >= 0.25
				  )
			)
			SELECT tenant_id, id, doc_id, seq, heading, faq_q, content, created_at,
			       doc_title, doc_kind, score
			FROM scored
			WHERE score > 0
			ORDER BY score DESC, seq ASC
			LIMIT $5
		`, strings.TrimSpace(tenantID), kw, likePat, ftsQuery, limit)
		if qErr != nil {
			return fmt.Errorf("search kb_chunks: %w", qErr)
		}
		defer rows.Close()

		hits = []KBChunkHit{}
		for rows.Next() {
			var h KBChunkHit
			if sErr := rows.Scan(
				&h.TenantID, &h.ID, &h.DocID, &h.Seq, &h.Heading, &h.FAQQ, &h.Content, &h.CreatedAt,
				&h.DocTitle, &h.DocKind, &h.Score,
			); sErr != nil {
				return fmt.Errorf("scan kb_chunk hit: %w", sErr)
			}
			h.Source = "pg_hybrid"
			hits = append(hits, h)
		}
		return rows.Err()
	})
	return hits, err
}

// ListSpeechCfgs lists all speech configuration profiles for the tenant.
func (s *Store) ListSpeechCfgs(ctx context.Context, tenantID string) ([]SpeechCfg, error) {
	var list []SpeechCfg
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, `
			SELECT tenant_id, id, code, name, is_default, asr_kind, asr_url,
			       tts_kind, tts_url, speed::float8, silence_ms, barge_ms, hotwords::text,
			       voice_id, system_prompt, greeting, soothing_text, objective, strict_cascade,
			       created_at, updated_at
			FROM speech_cfg
			WHERE tenant_id = $1
			ORDER BY is_default DESC, updated_at DESC, id ASC
		`, strings.TrimSpace(tenantID))
		if qErr != nil {
			return fmt.Errorf("list speech_cfg: %w", qErr)
		}
		defer rows.Close()

		list = []SpeechCfg{}
		for rows.Next() {
			var (
				item        SpeechCfg
				hotwordsRaw string
			)
			if sErr := rows.Scan(
				&item.TenantID, &item.ID, &item.Code, &item.Name, &item.IsDefault, &item.ASRKind, &item.ASRURL,
				&item.TTSKind, &item.TTSURL, &item.Speed, &item.SilenceMS, &item.BargeMS, &hotwordsRaw,
				&item.VoiceID, &item.SystemPrompt, &item.Greeting, &item.SoothingText, &item.Objective, &item.StrictCascade,
				&item.CreatedAt, &item.UpdatedAt,
			); sErr != nil {
				return fmt.Errorf("scan speech_cfg: %w", sErr)
			}
			parsed, uErr := unmarshalStringSlice(hotwordsRaw)
			if uErr != nil {
				return uErr
			}
			item.Hotwords = parsed
			list = append(list, item)
		}
		return rows.Err()
	})
	return list, err
}

// GetSpeechCfg fetches a speech config by ID or code, or returns the tenant default when idOrCode is empty.
func (s *Store) GetSpeechCfg(ctx context.Context, tenantID, idOrCode string) (SpeechCfg, error) {
	var out SpeechCfg
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		var (
			hotwordsRaw string
			qErr        error
		)
		key := strings.TrimSpace(idOrCode)
		if key == "" {
			qErr = tx.QueryRow(ctx, `
				SELECT tenant_id, id, code, name, is_default, asr_kind, asr_url,
				       tts_kind, tts_url, speed::float8, silence_ms, barge_ms, hotwords::text,
				       voice_id, system_prompt, greeting, soothing_text, objective, strict_cascade,
				       created_at, updated_at
				FROM speech_cfg
				WHERE tenant_id = $1
				ORDER BY is_default DESC, updated_at DESC, id ASC
				LIMIT 1
			`, strings.TrimSpace(tenantID)).Scan(
				&out.TenantID, &out.ID, &out.Code, &out.Name, &out.IsDefault, &out.ASRKind, &out.ASRURL,
				&out.TTSKind, &out.TTSURL, &out.Speed, &out.SilenceMS, &out.BargeMS, &hotwordsRaw,
				&out.VoiceID, &out.SystemPrompt, &out.Greeting, &out.SoothingText, &out.Objective, &out.StrictCascade,
				&out.CreatedAt, &out.UpdatedAt,
			)
		} else {
			qErr = tx.QueryRow(ctx, `
				SELECT tenant_id, id, code, name, is_default, asr_kind, asr_url,
				       tts_kind, tts_url, speed::float8, silence_ms, barge_ms, hotwords::text,
				       voice_id, system_prompt, greeting, soothing_text, objective, strict_cascade,
				       created_at, updated_at
				FROM speech_cfg
				WHERE tenant_id = $1 AND (id = $2 OR code = $2)
				LIMIT 1
			`, strings.TrimSpace(tenantID), key).Scan(
				&out.TenantID, &out.ID, &out.Code, &out.Name, &out.IsDefault, &out.ASRKind, &out.ASRURL,
				&out.TTSKind, &out.TTSURL, &out.Speed, &out.SilenceMS, &out.BargeMS, &hotwordsRaw,
				&out.VoiceID, &out.SystemPrompt, &out.Greeting, &out.SoothingText, &out.Objective, &out.StrictCascade,
				&out.CreatedAt, &out.UpdatedAt,
			)
		}
		if errors.Is(qErr, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if qErr != nil {
			return fmt.Errorf("get speech_cfg: %w", qErr)
		}
		parsed, uErr := unmarshalStringSlice(hotwordsRaw)
		if uErr != nil {
			return uErr
		}
		out.Hotwords = parsed
		return nil
	})
	return out, err
}

// GetRoute returns a single route with all Wave 8 prompt/extraction fields by ID or code.
func (s *Store) GetRoute(ctx context.Context, tenantID, idOrCode string) (Route, error) {
	var r Route
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		qErr := tx.QueryRow(ctx, `
			SELECT tenant_id, id, code, name, direction, did,
			       COALESCE(trunk_id, ''), dept_id, COALESCE(speech_id, ''), COALESCE(schema_id, ''), COALESCE(voice_id, ''),
			       kb_id, group_id, greeting, system_prompt, soothing_text, auto_extract,
			       enabled, did_verified, daily_limit, cooldown_until, max_retries, retry_delay_sec, created_at, updated_at
			FROM routes
			WHERE tenant_id = $1 AND (id = $2 OR code = $2)
			LIMIT 1
		`, strings.TrimSpace(tenantID), strings.TrimSpace(idOrCode)).Scan(
			&r.TenantID, &r.ID, &r.Code, &r.Name, &r.Direction, &r.DID,
			&r.TrunkID, &r.DeptID, &r.SpeechID, &r.SchemaID, &r.VoiceID,
			&r.KBID, &r.GroupID, &r.Greeting, &r.SystemPrompt, &r.SoothingText, &r.AutoExtract,
			&r.Enabled, &r.DIDVerified, &r.DailyLimit, &r.CooldownUntil, &r.MaxRetries, &r.RetryDelaySec, &r.CreatedAt, &r.UpdatedAt,
		)
		if errors.Is(qErr, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if qErr != nil {
			return fmt.Errorf("get route: %w", qErr)
		}
		return nil
	})
	return r, err
}

// ListRoutesRich lists all routes including Wave 8 system_prompt, soothing_text, and auto_extract fields.
func (s *Store) ListRoutesRich(ctx context.Context, tenantID string) ([]Route, error) {
	var list []Route
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, `
			SELECT tenant_id, id, code, name, direction, did,
			       COALESCE(trunk_id, ''), dept_id, COALESCE(speech_id, ''), COALESCE(schema_id, ''), COALESCE(voice_id, ''),
			       kb_id, group_id, greeting, system_prompt, soothing_text, auto_extract,
			       enabled, did_verified, daily_limit, cooldown_until, max_retries, retry_delay_sec, created_at, updated_at
			FROM routes
			WHERE tenant_id = $1
			ORDER BY code ASC
		`, strings.TrimSpace(tenantID))
		if qErr != nil {
			return fmt.Errorf("list routes rich: %w", qErr)
		}
		defer rows.Close()
		list = []Route{}
		for rows.Next() {
			var r Route
			if sErr := rows.Scan(
				&r.TenantID, &r.ID, &r.Code, &r.Name, &r.Direction, &r.DID,
				&r.TrunkID, &r.DeptID, &r.SpeechID, &r.SchemaID, &r.VoiceID,
				&r.KBID, &r.GroupID, &r.Greeting, &r.SystemPrompt, &r.SoothingText, &r.AutoExtract,
				&r.Enabled, &r.DIDVerified, &r.DailyLimit, &r.CooldownUntil, &r.MaxRetries, &r.RetryDelaySec, &r.CreatedAt, &r.UpdatedAt,
			); sErr != nil {
				return fmt.Errorf("scan route rich: %w", sErr)
			}
			list = append(list, r)
		}
		return rows.Err()
	})
	return list, err
}

// EnsureEntryByPhone matches an existing contact by normalized phone or auto-creates one with an ent_<uuidv7> ID.
// When fallbackName is empty, "来电客户", or "外呼客户", it formats "<prefix>-<last4>".
func (s *Store) EnsureEntryByPhone(ctx context.Context, tenantID, phone, fallbackName string) (Entry, bool, error) {
	var (
		out     Entry
		created bool
	)
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		fb := strings.TrimSpace(fallbackName)
		preferredName := fb
		prefix := "来电客户"
		if fb == "" || fb == "来电客户" || fb == "外呼客户" {
			preferredName = ""
			if fb != "" {
				prefix = fb
			}
		}
		var eErr error
		out, created, eErr = ensureEntryTx(ctx, tx, tenantID, "", phone, preferredName, prefix)
		if eErr != nil {
			return eErr
		}
		var lockedRaw string
		if lErr := tx.QueryRow(ctx, `SELECT locked_tags::text FROM entries WHERE tenant_id = $1 AND id = $2`, strings.TrimSpace(tenantID), out.ID).Scan(&lockedRaw); lErr == nil {
			out.LockedTags = decodeStringSliceJSON(lockedRaw)
		} else {
			out.LockedTags = []string{}
		}
		return nil
	})
	return out, created, err
}

// UpsertCallTrack ensures a call row exists with a valid RFC 9562 UUIDv7 primary key,
// mapping non-UUIDv7 external session IDs into ext_call_id and nulling missing FK references.
func (s *Store) UpsertCallTrack(ctx context.Context, tenantID string, in Call) (Call, error) {
	if strings.TrimSpace(in.Caller) == "" || strings.TrimSpace(in.Callee) == "" {
		return Call{}, fmt.Errorf("%w: call caller and callee are required", ErrInvalidArgument)
	}
	direction := strings.TrimSpace(in.Direction)
	if direction == "" {
		direction = "inbound"
	}
	if direction != "inbound" && direction != "outbound" {
		return Call{}, fmt.Errorf("%w: call direction must be inbound or outbound", ErrInvalidArgument)
	}
	status := strings.TrimSpace(in.Status)
	if status == "" {
		status = "active"
	}
	resolution := strings.TrimSpace(in.Resolution)
	if resolution == "" {
		resolution = "ai_auto"
	}
	gateState := strings.TrimSpace(in.GateState)
	if gateState == "" {
		gateState = "open"
	}
	metaJSON, err := normalizeJSONObject(in.Meta)
	if err != nil {
		return Call{}, err
	}
	protJSON, err := normalizeJSONObject(in.ProtectedMeta)
	if err != nil {
		return Call{}, err
	}
	sealJSON, err := normalizeJSONObject(in.SealManifest)
	if err != nil {
		return Call{}, err
	}

	rawID := strings.TrimSpace(in.ID)
	extID := strings.TrimSpace(in.ExtCallID)
	callID := rawID
	if !IsUUIDv7(callID) {
		if extID == "" && rawID != "" {
			extID = rawID
		}
		callID = ""
	}

	var out Call
	err = s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		tid := strings.TrimSpace(tenantID)
		if callID == "" && extID != "" {
			var existingID string
			fErr := tx.QueryRow(ctx, `
				SELECT id FROM calls
				WHERE tenant_id = $1 AND ext_call_id = $2
				ORDER BY created_at DESC
				LIMIT 1
			`, tid, extID).Scan(&existingID)
			if fErr == nil {
				callID = existingID
			} else if !errors.Is(fErr, pgx.ErrNoRows) {
				return fmt.Errorf("lookup call by ext_call_id: %w", fErr)
			}
		}
		if callID == "" {
			callID = NewUUIDv7()
		}

		// Verify optional foreign keys exist in tenant scope; null out missing refs to prevent call drops.
		routeID := strings.TrimSpace(in.RouteID)
		deptID := strings.TrimSpace(in.DeptID)
		if routeID != "" {
			var rDeptID string
			if rErr := tx.QueryRow(ctx, `SELECT dept_id FROM routes WHERE tenant_id = $1 AND id = $2`, tid, routeID).Scan(&rDeptID); rErr != nil {
				routeID = ""
			} else if deptID == "" && strings.TrimSpace(rDeptID) != "" {
				deptID = strings.TrimSpace(rDeptID)
			}
		}
		trunkID := strings.TrimSpace(in.TrunkID)
		if trunkID != "" {
			var ok bool
			if tErr := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM trunks WHERE tenant_id = $1 AND id = $2)`, tid, trunkID).Scan(&ok); tErr != nil || !ok {
				trunkID = ""
			}
		}
		priority := in.Priority
		if priority <= 0 {
			priority = 10
		}
		queueKey := strings.TrimSpace(in.QueueKey)
		entryID := strings.TrimSpace(in.EntryID)
		if entryID != "" {
			var ok bool
			if eErr := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM entries WHERE tenant_id = $1 AND id = $2)`, tid, entryID).Scan(&ok); eErr != nil || !ok {
				entryID = ""
			}
		}

		wmTag := in.WMTag32
		if wmTag == 0 {
			sum := sha256.Sum256([]byte(tid + "|" + callID))
			wmTag = int32(binary.BigEndian.Uint32(sum[0:4]))
		}

		var metaRaw, protRaw, sealRaw string
		qErr := tx.QueryRow(ctx, `
			INSERT INTO calls (
				tenant_id, id, ext_call_id, batch_id, route_id, trunk_id, entry_id, dept_id, queue_key, priority, direction, caller, callee,
				status, resolution, guard_hits, ai_turns, cust_turns, summary,
				started_at, answered_at, ended_at, duration_sec,
				wav_path, seal_hash, hangup_cause, meta,
				wm_tag32, gate_state, protected_meta, lease_id, reserved_micros, cost_micros, seal_bits, seal_manifest
			) VALUES (
				$1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13,
				$14, $15, $16, $17, $18, $19,
				$20, $21, $22, $23,
				$24, $25, $26, $27::text::jsonb,
				$28, $29, $30::text::jsonb, $31, $32, $33, $34, $35::text::jsonb
			)
			ON CONFLICT (tenant_id, id) DO UPDATE SET
				ext_call_id = CASE WHEN EXCLUDED.ext_call_id <> '' THEN EXCLUDED.ext_call_id ELSE calls.ext_call_id END,
				batch_id = CASE WHEN EXCLUDED.batch_id <> '' THEN EXCLUDED.batch_id ELSE calls.batch_id END,
				route_id = COALESCE(EXCLUDED.route_id, calls.route_id),
				trunk_id = COALESCE(EXCLUDED.trunk_id, calls.trunk_id),
				entry_id = COALESCE(EXCLUDED.entry_id, calls.entry_id),
				dept_id = CASE WHEN EXCLUDED.dept_id <> '' THEN EXCLUDED.dept_id ELSE calls.dept_id END,
				queue_key = CASE WHEN EXCLUDED.queue_key <> '' THEN EXCLUDED.queue_key ELSE calls.queue_key END,
				priority = CASE WHEN EXCLUDED.priority > 0 THEN EXCLUDED.priority ELSE calls.priority END,
				status = EXCLUDED.status,
				answered_at = COALESCE(EXCLUDED.answered_at, calls.answered_at),
				meta = calls.meta || EXCLUDED.meta
			RETURNING tenant_id, id, ext_call_id, batch_id, COALESCE(route_id, ''), COALESCE(trunk_id, ''), COALESCE(entry_id, ''),
			          dept_id, queue_key, priority,
			          direction, caller, callee, status, resolution, guard_hits, ai_turns, cust_turns, summary,
			          started_at, answered_at, ended_at,
			          duration_sec, wav_path, seal_hash, hangup_cause, meta::text,
			          wm_tag32, gate_state, protected_meta::text, lease_id, reserved_micros, cost_micros, seal_bits, seal_manifest::text,
			          created_at
		`, tid, callID, extID, in.BatchID, nullIfEmpty(routeID), nullIfEmpty(trunkID), nullIfEmpty(entryID),
			deptID, queueKey, priority,
			direction, in.Caller, in.Callee, status, resolution, in.GuardHits, in.AITurns, in.CustTurns, in.Summary,
			in.StartedAt, in.AnsweredAt, in.EndedAt, in.DurationSec,
			in.WAVPath, in.SealHash, in.HangupCause, metaJSON,
			wmTag, gateState, protJSON, in.LeaseID, in.ReservedMicros, in.CostMicros, in.SealBits, sealJSON,
		).Scan(
			&out.TenantID, &out.ID, &out.ExtCallID, &out.BatchID, &out.RouteID, &out.TrunkID, &out.EntryID,
			&out.DeptID, &out.QueueKey, &out.Priority,
			&out.Direction, &out.Caller, &out.Callee, &out.Status, &out.Resolution, &out.GuardHits, &out.AITurns, &out.CustTurns, &out.Summary,
			&out.StartedAt, &out.AnsweredAt, &out.EndedAt, &out.DurationSec,
			&out.WAVPath, &out.SealHash, &out.HangupCause, &metaRaw,
			&out.WMTag32, &out.GateState, &protRaw, &out.LeaseID, &out.ReservedMicros, &out.CostMicros, &out.SealBits, &sealRaw,
			&out.CreatedAt,
		)
		if qErr != nil {
			return fmt.Errorf("upsert call track: %w", qErr)
		}
		out.Meta = json.RawMessage(metaRaw)
		out.ProtectedMeta = json.RawMessage(protRaw)
		out.SealManifest = json.RawMessage(sealRaw)
		return nil
	})
	return out, err
}

// GetCallByAnyID fetches a call by canonical UUIDv7 id or external ext_call_id with all Wave 8 columns.
func (s *Store) GetCallByAnyID(ctx context.Context, tenantID, idOrExt string) (Call, error) {
	key := strings.TrimSpace(idOrExt)
	if key == "" {
		return Call{}, ErrNotFound
	}
	var out Call
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		var metaRaw, protRaw, sealRaw string
		qErr := tx.QueryRow(ctx, `
			SELECT tenant_id, id, ext_call_id, batch_id, COALESCE(route_id, ''), COALESCE(trunk_id, ''), COALESCE(entry_id, ''),
			       dept_id, queue_key, priority,
			       direction, caller, callee, status, resolution, guard_hits, ai_turns, cust_turns, summary,
			       started_at, answered_at, ended_at,
			       duration_sec, wav_path, seal_hash, hangup_cause, meta::text,
			       wm_tag32, gate_state, protected_meta::text, lease_id, reserved_micros, cost_micros, seal_bits, seal_manifest::text,
			       created_at
			FROM calls
			WHERE tenant_id = $1 AND (id = $2 OR (ext_call_id <> '' AND ext_call_id = $2))
			ORDER BY created_at DESC
			LIMIT 1
		`, strings.TrimSpace(tenantID), key).Scan(
			&out.TenantID, &out.ID, &out.ExtCallID, &out.BatchID, &out.RouteID, &out.TrunkID, &out.EntryID,
			&out.DeptID, &out.QueueKey, &out.Priority,
			&out.Direction, &out.Caller, &out.Callee, &out.Status, &out.Resolution, &out.GuardHits, &out.AITurns, &out.CustTurns, &out.Summary,
			&out.StartedAt, &out.AnsweredAt, &out.EndedAt, &out.DurationSec,
			&out.WAVPath, &out.SealHash, &out.HangupCause, &metaRaw,
			&out.WMTag32, &out.GateState, &protRaw, &out.LeaseID, &out.ReservedMicros, &out.CostMicros, &out.SealBits, &sealRaw,
			&out.CreatedAt,
		)
		if errors.Is(qErr, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if qErr != nil {
			return fmt.Errorf("get call by any id: %w", qErr)
		}
		out.Meta = json.RawMessage(metaRaw)
		out.ProtectedMeta = json.RawMessage(protRaw)
		out.SealManifest = json.RawMessage(sealRaw)
		return nil
	})
	return out, err
}

// FinalizeCall updates post-hangup call metadata, seal manifest, turn counters, resolution, and summary.
func (s *Store) FinalizeCall(ctx context.Context, tenantID, callID string, in CallFinalizeInput) (Call, error) {
	manJSON, err := normalizeJSONObject(in.SealManifest)
	if err != nil {
		return Call{}, err
	}
	endedAt := in.EndedAt
	if endedAt == nil {
		now := time.Now().UTC()
		endedAt = &now
	}

	var out Call
	err = s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		var metaRaw, protRaw, sealRaw string
		qErr := tx.QueryRow(ctx, `
			UPDATE calls
			SET status = CASE WHEN $3 <> '' THEN $3 ELSE status END,
			    ended_at = COALESCE($4, ended_at, NOW()),
			    duration_sec = CASE WHEN $5 > 0 THEN $5 ELSE duration_sec END,
			    wav_path = CASE WHEN $6 <> '' THEN $6 ELSE wav_path END,
			    seal_hash = CASE WHEN $7 <> '' THEN $7 ELSE seal_hash END,
			    seal_bits = CASE WHEN $8 <> 0 THEN $8 ELSE seal_bits END,
			    seal_manifest = CASE WHEN $9 <> '{}' THEN $9::text::jsonb ELSE seal_manifest END,
			    hangup_cause = CASE WHEN $10 <> '' THEN $10 ELSE hangup_cause END,
			    resolution = CASE WHEN $11 <> '' THEN $11 ELSE resolution END,
			    guard_hits = GREATEST(guard_hits, $12),
			    ai_turns = GREATEST(ai_turns, $13),
			    cust_turns = GREATEST(cust_turns, $14),
			    summary = CASE WHEN $15 <> '' THEN $15 ELSE summary END
			WHERE tenant_id = $1 AND (id = $2 OR (ext_call_id <> '' AND ext_call_id = $2))
			RETURNING tenant_id, id, ext_call_id, batch_id, COALESCE(route_id, ''), COALESCE(trunk_id, ''), COALESCE(entry_id, ''),
			          dept_id, queue_key, priority,
			          direction, caller, callee, status, resolution, guard_hits, ai_turns, cust_turns, summary,
			          started_at, answered_at, ended_at,
			          duration_sec, wav_path, seal_hash, hangup_cause, meta::text,
			          wm_tag32, gate_state, protected_meta::text, lease_id, reserved_micros, cost_micros, seal_bits, seal_manifest::text,
			          created_at
		`, strings.TrimSpace(tenantID), strings.TrimSpace(callID), in.Status, endedAt, in.DurationSec,
			in.WAVPath, in.SealHash, in.SealBits, manJSON, in.HangupCause,
			in.Resolution, in.GuardHits, in.AITurns, in.CustTurns, in.Summary,
		).Scan(
			&out.TenantID, &out.ID, &out.ExtCallID, &out.BatchID, &out.RouteID, &out.TrunkID, &out.EntryID,
			&out.DeptID, &out.QueueKey, &out.Priority,
			&out.Direction, &out.Caller, &out.Callee, &out.Status, &out.Resolution, &out.GuardHits, &out.AITurns, &out.CustTurns, &out.Summary,
			&out.StartedAt, &out.AnsweredAt, &out.EndedAt, &out.DurationSec,
			&out.WAVPath, &out.SealHash, &out.HangupCause, &metaRaw,
			&out.WMTag32, &out.GateState, &protRaw, &out.LeaseID, &out.ReservedMicros, &out.CostMicros, &out.SealBits, &sealRaw,
			&out.CreatedAt,
		)
		if errors.Is(qErr, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if qErr != nil {
			return fmt.Errorf("finalize call: %w", qErr)
		}
		out.Meta = json.RawMessage(metaRaw)
		out.ProtectedMeta = json.RawMessage(protRaw)
		out.SealManifest = json.RawMessage(sealRaw)
		return nil
	})
	return out, err
}

// InsertUtterance persists an utterance turn (including kind) idempotently.
func (s *Store) InsertUtterance(ctx context.Context, tenantID string, in Utterance) (Utterance, error) {
	return s.AppendUtterance(ctx, tenantID, in)
}

// ListCallUtterances returns all utterances for a call (resolved by id or ext_call_id) including kind.
func (s *Store) ListCallUtterances(ctx context.Context, tenantID, callIDOrExt string) ([]Utterance, error) {
	var list []Utterance
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		tid := strings.TrimSpace(tenantID)
		key := strings.TrimSpace(callIDOrExt)
		resolvedID := key
		if !IsUUIDv7(key) && key != "" {
			var found string
			if fErr := tx.QueryRow(ctx, `
				SELECT id FROM calls
				WHERE tenant_id = $1 AND (id = $2 OR ext_call_id = $2)
				ORDER BY created_at DESC LIMIT 1
			`, tid, key).Scan(&found); fErr == nil {
				resolvedID = found
			}
		}

		rows, qErr := tx.Query(ctx, `
			SELECT tenant_id, call_id, seq, channel, kind, start_ms, end_ms, text, confidence::float8, audio_hash, speaker, interrupted, created_at
			FROM utterances
			WHERE tenant_id = $1 AND call_id = $2
			ORDER BY seq ASC
		`, tid, resolvedID)
		if qErr != nil {
			return fmt.Errorf("list call utterances: %w", qErr)
		}
		defer rows.Close()

		list = []Utterance{}
		for rows.Next() {
			var u Utterance
			if sErr := rows.Scan(
				&u.TenantID, &u.CallID, &u.Seq, &u.Channel, &u.Kind, &u.StartMS, &u.EndMS,
				&u.Text, &u.Confidence, &u.AudioHash, &u.Speaker, &u.Interrupted, &u.CreatedAt,
			); sErr != nil {
				return fmt.Errorf("scan call utterance: %w", sErr)
			}
			list = append(list, u)
		}
		return rows.Err()
	})
	return list, err
}

// GetCallStats computes tenant call KPIs along with daily and hourly trend series.
func (s *Store) GetCallStats(ctx context.Context, tenantID string, from, to *time.Time) (CallStats, error) {
	var out CallStats
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		tid := strings.TrimSpace(tenantID)
		qErr := tx.QueryRow(ctx, `
			SELECT
				COUNT(*)::bigint AS total_calls,
				COUNT(*) FILTER (WHERE direction = 'inbound')::bigint AS inbound_calls,
				COUNT(*) FILTER (WHERE direction = 'outbound')::bigint AS outbound_calls,
				COUNT(*) FILTER (WHERE answered_at IS NOT NULL OR duration_sec > 0 OR status IN ('completed', 'answered', 'active'))::bigint AS answered_calls,
				COUNT(*) FILTER (WHERE status = 'queued')::bigint AS queued_calls,
				COUNT(*) FILTER (WHERE status = 'dialing')::bigint AS dialing_calls,
				COUNT(*) FILTER (WHERE status = 'canceled')::bigint AS canceled_calls,
				COUNT(*) FILTER (WHERE resolution = 'unanswered' OR (status = 'failed' AND resolution IN ('', 'unanswered')))::bigint AS unanswered_calls,
				COALESCE(AVG(duration_sec) FILTER (WHERE duration_sec > 0), 0)::float8 AS avg_duration_sec,
				COUNT(*) FILTER (WHERE resolution = 'ai_auto')::bigint AS ai_auto_count,
				COUNT(*) FILTER (WHERE resolution = 'human_takeover')::bigint AS takeover_count,
				COUNT(*) FILTER (WHERE resolution = 'guard_intercepted' OR guard_hits > 0)::bigint AS guard_intercepted
			FROM calls
			WHERE tenant_id = $1
			  AND ($2::timestamptz IS NULL OR created_at >= $2)
			  AND ($3::timestamptz IS NULL OR created_at <= $3)
		`, tid, from, to).Scan(
			&out.TotalCalls, &out.InboundCalls, &out.OutboundCalls, &out.AnsweredCalls,
			&out.QueuedCalls, &out.DialingCalls, &out.CanceledCalls, &out.UnansweredCalls,
			&out.AvgDurationSec, &out.AIAutoCount, &out.TakeoverCount, &out.GuardIntercepted,
		)
		if qErr != nil {
			return fmt.Errorf("aggregate call stats: %w", qErr)
		}

		if out.TotalCalls > 0 {
			out.AnswerRate = float64(out.AnsweredCalls) / float64(out.TotalCalls)
			out.AIAutoRate = float64(out.AIAutoCount) / float64(out.TotalCalls)
			out.TakeoverRate = float64(out.TakeoverCount) / float64(out.TotalCalls)
			out.GuardRate = float64(out.GuardIntercepted) / float64(out.TotalCalls)
		}

		if rErr := tx.QueryRow(ctx, `
			SELECT COUNT(*)::bigint
			FROM records
			WHERE tenant_id = $1
			  AND ($2::timestamptz IS NULL OR created_at >= $2)
			  AND ($3::timestamptz IS NULL OR created_at <= $3)
		`, tid, from, to).Scan(&out.RecordCount); rErr != nil {
			return fmt.Errorf("count stats records: %w", rErr)
		}

		if bErr := tx.QueryRow(ctx, `
			SELECT
				COUNT(*) FILTER (WHERE resolved_at IS NULL AND status IN ('open', 'in_progress'))::bigint,
				COUNT(*) FILTER (WHERE resolved_at IS NULL AND status = 'scheduled')::bigint
			FROM briefs
			WHERE tenant_id = $1
		`, tid).Scan(&out.OpenBriefCount, &out.SchedBriefCount); bErr != nil {
			return fmt.Errorf("count stats briefs: %w", bErr)
		}

		dailyRows, dErr := tx.Query(ctx, `
			SELECT
				TO_CHAR(date_trunc('day', c.created_at), 'YYYY-MM-DD') AS bucket,
				COUNT(*)::bigint AS total,
				COUNT(*) FILTER (WHERE c.direction = 'inbound')::bigint AS inbound,
				COUNT(*) FILTER (WHERE c.direction = 'outbound')::bigint AS outbound,
				COUNT(*) FILTER (WHERE c.answered_at IS NOT NULL OR c.duration_sec > 0 OR c.status IN ('completed', 'answered', 'active'))::bigint AS answered,
				COUNT(*) FILTER (WHERE c.resolution = 'ai_auto')::bigint AS ai_auto,
				COALESCE(SUM(rc.cnt), 0)::bigint AS records
			FROM calls c
			LEFT JOIN (
				SELECT call_id, COUNT(*)::bigint AS cnt
				FROM records
				WHERE tenant_id = $1
				GROUP BY call_id
			) rc ON rc.call_id = c.id
			WHERE c.tenant_id = $1
			  AND c.created_at >= COALESCE($2, NOW() - INTERVAL '14 days')
			  AND ($3::timestamptz IS NULL OR c.created_at <= $3)
			GROUP BY 1
			ORDER BY 1 ASC
		`, tid, from, to)
		if dErr != nil {
			return fmt.Errorf("daily call trend: %w", dErr)
		}
		defer dailyRows.Close()
		out.DailyTrend = []CallTrendPoint{}
		for dailyRows.Next() {
			var pt CallTrendPoint
			if sErr := dailyRows.Scan(&pt.Bucket, &pt.Total, &pt.Inbound, &pt.Outbound, &pt.Answered, &pt.AIAuto, &pt.Records); sErr != nil {
				return fmt.Errorf("scan daily trend: %w", sErr)
			}
			out.DailyTrend = append(out.DailyTrend, pt)
		}
		if err := dailyRows.Err(); err != nil {
			return fmt.Errorf("iterate daily trend: %w", err)
		}

		hourlyRows, hErr := tx.Query(ctx, `
			SELECT
				TO_CHAR(date_trunc('hour', c.created_at), 'YYYY-MM-DD HH24:00') AS bucket,
				COUNT(*)::bigint AS total,
				COUNT(*) FILTER (WHERE c.direction = 'inbound')::bigint AS inbound,
				COUNT(*) FILTER (WHERE c.direction = 'outbound')::bigint AS outbound,
				COUNT(*) FILTER (WHERE c.answered_at IS NOT NULL OR c.duration_sec > 0 OR c.status IN ('completed', 'answered', 'active'))::bigint AS answered,
				COUNT(*) FILTER (WHERE c.resolution = 'ai_auto')::bigint AS ai_auto,
				COALESCE(SUM(rc.cnt), 0)::bigint AS records
			FROM calls c
			LEFT JOIN (
				SELECT call_id, COUNT(*)::bigint AS cnt
				FROM records
				WHERE tenant_id = $1
				GROUP BY call_id
			) rc ON rc.call_id = c.id
			WHERE c.tenant_id = $1
			  AND c.created_at >= COALESCE($2, NOW() - INTERVAL '24 hours')
			  AND ($3::timestamptz IS NULL OR c.created_at <= $3)
			GROUP BY 1
			ORDER BY 1 ASC
		`, tid, from, to)
		if hErr != nil {
			return fmt.Errorf("hourly call trend: %w", hErr)
		}
		defer hourlyRows.Close()
		out.HourlyTrend = []CallTrendPoint{}
		for hourlyRows.Next() {
			var pt CallTrendPoint
			if sErr := hourlyRows.Scan(&pt.Bucket, &pt.Total, &pt.Inbound, &pt.Outbound, &pt.Answered, &pt.AIAuto, &pt.Records); sErr != nil {
				return fmt.Errorf("scan hourly trend: %w", sErr)
			}
			out.HourlyTrend = append(out.HourlyTrend, pt)
		}
		return hourlyRows.Err()
	})
	return out, err
}

// UpsertRecord persists a structured extraction record (auto-generating an ID if omitted).
func (s *Store) UpsertRecord(ctx context.Context, tenantID string, in Record) (Record, error) {
	if strings.TrimSpace(in.ID) == "" {
		in.ID = "rec_" + NewUUIDv7()
	}
	return s.SaveRecord(ctx, tenantID, in)
}

// ListRecordsFiltered lists structured records across calls with status, intent, and text filters.
func (s *Store) ListRecordsFiltered(ctx context.Context, tenantID string, filter RecordFilter) ([]Record, error) {
	limit := filter.Limit
	if limit <= 0 {
		limit = 100
	}
	if limit > 1000 {
		limit = 1000
	}
	offset := filter.Offset
	if offset < 0 {
		offset = 0
	}
	likePat := ""
	if kw := strings.TrimSpace(filter.Query); kw != "" {
		likePat = "%" + escapeLike(kw) + "%"
	}

	var list []Record
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, `
			SELECT tenant_id, id, call_id, schema_id, COALESCE(entry_id, ''),
			       data::text, evidence::text, status, intent, created_at, updated_at
			FROM records
			WHERE tenant_id = $1
			  AND ($2 = '' OR call_id = $2)
			  AND ($3 = '' OR schema_id = $3)
			  AND ($4 = '' OR entry_id = $4)
			  AND ($5 = '' OR status = $5)
			  AND ($6 = '' OR intent = $6)
			  AND ($7 = '' OR data::text ILIKE $7 ESCAPE '\' OR evidence::text ILIKE $7 ESCAPE '\')
			ORDER BY updated_at DESC, created_at DESC
			LIMIT $8 OFFSET $9
		`, strings.TrimSpace(tenantID), strings.TrimSpace(filter.CallID), strings.TrimSpace(filter.SchemaID),
			strings.TrimSpace(filter.EntryID), strings.TrimSpace(filter.Status), strings.TrimSpace(filter.Intent),
			likePat, limit, offset,
		)
		if qErr != nil {
			return fmt.Errorf("list records filtered: %w", qErr)
		}
		defer rows.Close()

		list = []Record{}
		for rows.Next() {
			var (
				r              Record
				dataRaw, evRaw string
			)
			if sErr := rows.Scan(
				&r.TenantID, &r.ID, &r.CallID, &r.SchemaID, &r.EntryID,
				&dataRaw, &evRaw, &r.Status, &r.Intent, &r.CreatedAt, &r.UpdatedAt,
			); sErr != nil {
				return fmt.Errorf("scan filtered record: %w", sErr)
			}
			r.Data = json.RawMessage(dataRaw)
			if uErr := json.Unmarshal([]byte(evRaw), &r.Evidence); uErr != nil {
				return fmt.Errorf("unmarshal record evidence: %w", uErr)
			}
			list = append(list, r)
		}
		return rows.Err()
	})
	return list, err
}

// UpdateRecordStatus updates a record's CRM lifecycle status and intent level.
func (s *Store) UpdateRecordStatus(ctx context.Context, tenantID, recordID, status, intent string) (Record, error) {
	var out Record
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		var dataRaw, evRaw string
		qErr := tx.QueryRow(ctx, `
			UPDATE records
			SET status = CASE WHEN $3 <> '' THEN $3 ELSE status END,
			    intent = CASE WHEN $4 <> '' THEN $4 ELSE intent END,
			    updated_at = NOW()
			WHERE tenant_id = $1 AND id = $2
			RETURNING tenant_id, id, call_id, schema_id, COALESCE(entry_id, ''),
			          data::text, evidence::text, status, intent, created_at, updated_at
		`, strings.TrimSpace(tenantID), strings.TrimSpace(recordID), strings.TrimSpace(status), strings.TrimSpace(intent)).Scan(
			&out.TenantID, &out.ID, &out.CallID, &out.SchemaID, &out.EntryID,
			&dataRaw, &evRaw, &out.Status, &out.Intent, &out.CreatedAt, &out.UpdatedAt,
		)
		if errors.Is(qErr, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if qErr != nil {
			return fmt.Errorf("update record status: %w", qErr)
		}
		out.Data = json.RawMessage(dataRaw)
		if uErr := json.Unmarshal([]byte(evRaw), &out.Evidence); uErr != nil {
			return fmt.Errorf("unmarshal updated record evidence: %w", uErr)
		}
		return nil
	})
	return out, err
}

// CreateBrief creates or updates a follow-up brief (auto-generating an ID if omitted).
func (s *Store) CreateBrief(ctx context.Context, tenantID string, in Brief) (Brief, error) {
	if strings.TrimSpace(in.ID) == "" {
		in.ID = "brf_" + NewUUIDv7()
	}
	return s.SaveBrief(ctx, tenantID, in)
}

// ListBriefsFiltered lists briefs with full Wave 8 follow-up timeline and reminder fields.
func (s *Store) ListBriefsFiltered(ctx context.Context, tenantID string, filter BriefFilter) ([]Brief, error) {
	limit := filter.Limit
	if limit <= 0 {
		limit = 200
	}
	if limit > 500 {
		limit = 500
	}
	offset := filter.Offset
	if offset < 0 {
		offset = 0
	}

	var list []Brief
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, `
			SELECT tenant_id, id, call_id, COALESCE(entry_id, ''), record_id, dept_id, kind, title, summary, level,
			       tags::text, group_id, status, outcome_tag, latest_note, notes_log::text,
			       remind_at, remind_fired_at, auto_callback,
			       COALESCE(claimed_by, ''), claimed_until, resolved_at, created_at, updated_at
			FROM briefs
			WHERE tenant_id = $1
			  AND ($2 = '' OR level = $2)
			  AND ($3 = '' OR status = $3)
			  AND ($4 = '' OR entry_id = $4)
			  AND ($5 = '' OR call_id = $5)
			  AND (NOT $6 OR (status = 'scheduled' AND remind_at IS NOT NULL AND remind_at <= NOW() AND remind_fired_at IS NULL))
			ORDER BY updated_at DESC, created_at DESC
			LIMIT $7 OFFSET $8
		`, strings.TrimSpace(tenantID), strings.TrimSpace(filter.Level), strings.TrimSpace(filter.Status),
			strings.TrimSpace(filter.EntryID), strings.TrimSpace(filter.CallID), filter.DueOnly, limit, offset,
		)
		if qErr != nil {
			return fmt.Errorf("list briefs filtered: %w", qErr)
		}
		defer rows.Close()

		list = []Brief{}
		for rows.Next() {
			b, sErr := scanFullBrief(rows)
			if sErr != nil {
				return sErr
			}
			list = append(list, b)
		}
		return rows.Err()
	})
	return list, err
}

// UpdateBriefFollowup appends a follow-up entry to notes_log without overwriting history,
// updates reminder scheduling and resolution state, and syncs linked records.status/intent.
func (s *Store) UpdateBriefFollowup(ctx context.Context, tenantID, briefID string, in BriefFollowupInput) (Brief, error) {
	var out Brief
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		tid := strings.TrimSpace(tenantID)
		bid := strings.TrimSpace(briefID)

		var (
			curRecordID     string
			curCallID       string
			curStatus       string
			curOutcome      string
			curLatestNote   string
			curNotesRaw     string
			curRemindAt     *time.Time
			curRemindFired  *time.Time
			curAutoCallback bool
			curResolvedAt   *time.Time
		)
		qErr := tx.QueryRow(ctx, `
			SELECT record_id, call_id, status, outcome_tag, latest_note, notes_log::text,
			       remind_at, remind_fired_at, auto_callback, resolved_at
			FROM briefs
			WHERE tenant_id = $1 AND id = $2
			FOR UPDATE
		`, tid, bid).Scan(
			&curRecordID, &curCallID, &curStatus, &curOutcome, &curLatestNote, &curNotesRaw,
			&curRemindAt, &curRemindFired, &curAutoCallback, &curResolvedAt,
		)
		if errors.Is(qErr, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if qErr != nil {
			return fmt.Errorf("lock brief for followup: %w", qErr)
		}

		var notes []FollowupNote
		if curNotesRaw != "" {
			if uErr := json.Unmarshal([]byte(curNotesRaw), &notes); uErr != nil {
				return fmt.Errorf("unmarshal existing notes_log: %w", uErr)
			}
		}

		now := time.Now().UTC()
		nextStatus := strings.TrimSpace(in.Status)
		if nextStatus == "" {
			if in.Resolve {
				nextStatus = "resolved"
			} else if in.RemindAt != nil {
				nextStatus = "scheduled"
			} else if curStatus == "open" {
				nextStatus = "in_progress"
			} else {
				nextStatus = curStatus
			}
		}
		nextOutcome := strings.TrimSpace(in.OutcomeTag)
		if nextOutcome == "" {
			nextOutcome = curOutcome
		}
		nextNote := strings.TrimSpace(in.Note)
		if nextNote == "" {
			nextNote = curLatestNote
		}
		nextRemindAt := curRemindAt
		nextRemindFired := curRemindFired
		if in.RemindAt != nil {
			t := in.RemindAt.UTC()
			nextRemindAt = &t
			nextRemindFired = nil
		}
		nextAutoCB := curAutoCallback
		if in.AutoCallback != nil {
			nextAutoCB = *in.AutoCallback
		}
		nextResolvedAt := curResolvedAt
		if in.Resolve || nextStatus == "resolved" || nextStatus == "closed" {
			nextResolvedAt = &now
		} else if nextStatus == "scheduled" || nextStatus == "in_progress" || nextStatus == "open" {
			nextResolvedAt = nil
		}

		if strings.TrimSpace(in.Note) != "" || strings.TrimSpace(in.OutcomeTag) != "" || in.RemindAt != nil || in.Resolve {
			notes = append(notes, FollowupNote{
				At:         now,
				ActorID:    strings.TrimSpace(in.ActorID),
				ActorName:  strings.TrimSpace(in.ActorName),
				Note:       strings.TrimSpace(in.Note),
				OutcomeTag: strings.TrimSpace(in.OutcomeTag),
				Status:     nextStatus,
				Intent:     strings.TrimSpace(in.Intent),
				RemindAt:   in.RemindAt,
			})
		}
		notesBytes, mErr := json.Marshal(notes)
		if mErr != nil {
			return fmt.Errorf("marshal updated notes_log: %w", mErr)
		}

		row := tx.QueryRow(ctx, `
			UPDATE briefs
			SET status = $3,
			    outcome_tag = $4,
			    latest_note = $5,
			    notes_log = $6::text::jsonb,
			    remind_at = $7,
			    remind_fired_at = $8,
			    auto_callback = $9,
			    resolved_at = $10,
			    claimed_by = CASE WHEN COALESCE(claimed_by, '') = '' AND $11 <> '' THEN $11 ELSE claimed_by END,
			    updated_at = NOW()
			WHERE tenant_id = $1 AND id = $2
			RETURNING tenant_id, id, call_id, COALESCE(entry_id, ''), record_id, dept_id, kind, title, summary, level,
			          tags::text, group_id, status, outcome_tag, latest_note, notes_log::text,
			          remind_at, remind_fired_at, auto_callback,
			          COALESCE(claimed_by, ''), claimed_until, resolved_at, created_at, updated_at
		`, tid, bid, nextStatus, nextOutcome, nextNote, string(notesBytes),
			nextRemindAt, nextRemindFired, nextAutoCB, nextResolvedAt, strings.TrimSpace(in.ActorID))

		var sErr error
		out, sErr = scanFullBrief(row)
		if sErr != nil {
			return fmt.Errorf("update brief followup: %w", sErr)
		}

		// Sync linked record status/intent when provided (only auto-advance 'new' -> 'contacted' when explicit status is omitted).
		recStatus := strings.TrimSpace(in.RecordStatus)
		recIntent := strings.TrimSpace(in.Intent)
		autoContacted := recStatus == "" && (nextStatus == "in_progress" || nextStatus == "scheduled")
		if recStatus != "" || recIntent != "" || autoContacted {
			if curRecordID != "" {
				if _, uErr := tx.Exec(ctx, `
					UPDATE records
					SET status = CASE
					                 WHEN $3 <> '' THEN $3
					                 WHEN $5 AND status = 'new' THEN 'contacted'
					                 ELSE status
					             END,
					    intent = CASE WHEN $4 <> '' THEN $4 ELSE intent END,
					    updated_at = NOW()
					WHERE tenant_id = $1 AND id = $2
				`, tid, curRecordID, recStatus, recIntent, autoContacted); uErr != nil {
					return fmt.Errorf("sync linked record by id: %w", uErr)
				}
			} else if curCallID != "" {
				if _, uErr := tx.Exec(ctx, `
					UPDATE records
					SET status = CASE
					                 WHEN $3 <> '' THEN $3
					                 WHEN $5 AND status = 'new' THEN 'contacted'
					                 ELSE status
					             END,
					    intent = CASE WHEN $4 <> '' THEN $4 ELSE intent END,
					    updated_at = NOW()
					WHERE tenant_id = $1 AND call_id = $2
				`, tid, curCallID, recStatus, recIntent, autoContacted); uErr != nil {
					return fmt.Errorf("sync linked record by call_id: %w", uErr)
				}
			}
		}
		return nil
	})
	return out, err
}

// ListDueBriefs returns scheduled briefs due for reminder dispatch within a tenant.
func (s *Store) ListDueBriefs(ctx context.Context, tenantID string, now time.Time, limit int) ([]Brief, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if limit <= 0 {
		limit = 50
	}
	var list []Brief
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, `
			SELECT tenant_id, id, call_id, COALESCE(entry_id, ''), record_id, dept_id, kind, title, summary, level,
			       tags::text, group_id, status, outcome_tag, latest_note, notes_log::text,
			       remind_at, remind_fired_at, auto_callback,
			       COALESCE(claimed_by, ''), claimed_until, resolved_at, created_at, updated_at
			FROM briefs
			WHERE tenant_id = $1
			  AND status = 'scheduled'
			  AND remind_at IS NOT NULL
			  AND remind_at <= $2
			  AND remind_fired_at IS NULL
			ORDER BY remind_at ASC, id ASC
			LIMIT $3
		`, strings.TrimSpace(tenantID), now.UTC(), limit)
		if qErr != nil {
			return fmt.Errorf("list due briefs: %w", qErr)
		}
		defer rows.Close()

		list = []Brief{}
		for rows.Next() {
			b, sErr := scanFullBrief(rows)
			if sErr != nil {
				return sErr
			}
			list = append(list, b)
		}
		return rows.Err()
	})
	return list, err
}

// ClaimDueBriefs atomically claims and stamps due scheduled briefs using FOR UPDATE SKIP LOCKED
// so multi-replica callback dispatchers never double-dial the same follow-up.
func (s *Store) ClaimDueBriefs(ctx context.Context, tenantID string, now time.Time, limit int) ([]Brief, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if limit <= 0 {
		limit = 50
	}
	var list []Brief
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, `
			WITH claimed AS (
				SELECT id
				FROM briefs
				WHERE tenant_id = $1
				  AND status = 'scheduled'
				  AND remind_at IS NOT NULL
				  AND remind_at <= $2
				  AND remind_fired_at IS NULL
				ORDER BY remind_at ASC, id ASC
				LIMIT $3
				FOR UPDATE SKIP LOCKED
			)
			UPDATE briefs b
			SET remind_fired_at = $2,
			    updated_at = NOW()
			FROM claimed c
			WHERE b.tenant_id = $1 AND b.id = c.id
			RETURNING b.tenant_id, b.id, b.call_id, COALESCE(b.entry_id, ''), b.record_id, b.dept_id, b.kind, b.title, b.summary, b.level,
			          b.tags::text, b.group_id, b.status, b.outcome_tag, b.latest_note, b.notes_log::text,
			          b.remind_at, b.remind_fired_at, b.auto_callback,
			          COALESCE(b.claimed_by, ''), b.claimed_until, b.resolved_at, b.created_at, b.updated_at
		`, strings.TrimSpace(tenantID), now.UTC(), limit)
		if qErr != nil {
			return fmt.Errorf("claim due briefs: %w", qErr)
		}
		defer rows.Close()

		list = []Brief{}
		for rows.Next() {
			b, sErr := scanFullBrief(rows)
			if sErr != nil {
				return sErr
			}
			list = append(list, b)
		}
		return rows.Err()
	})
	return list, err
}

// MarkBriefReminded atomically stamps remind_fired_at so due reminders fire exactly once.
func (s *Store) MarkBriefReminded(ctx context.Context, tenantID, briefID string, firedAt time.Time) (Brief, error) {
	if firedAt.IsZero() {
		firedAt = time.Now().UTC()
	}
	var out Brief
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `
			UPDATE briefs
			SET remind_fired_at = $3,
			    updated_at = NOW()
			WHERE tenant_id = $1 AND id = $2 AND remind_fired_at IS NULL
			RETURNING tenant_id, id, call_id, COALESCE(entry_id, ''), record_id, dept_id, kind, title, summary, level,
			          tags::text, group_id, status, outcome_tag, latest_note, notes_log::text,
			          remind_at, remind_fired_at, auto_callback,
			          COALESCE(claimed_by, ''), claimed_until, resolved_at, created_at, updated_at
		`, strings.TrimSpace(tenantID), strings.TrimSpace(briefID), firedAt.UTC())
		var sErr error
		out, sErr = scanFullBrief(row)
		if errors.Is(sErr, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if sErr != nil {
			return fmt.Errorf("mark brief reminded: %w", sErr)
		}
		return nil
	})
	return out, err
}

type batchMetaItem struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Source    string    `json:"source"`
	RouteID   string    `json:"route_id,omitempty"`
	TrunkID   string    `json:"trunk_id,omitempty"`
	DeptID    string    `json:"dept_id,omitempty"`
	QueueKey  string    `json:"queue_key,omitempty"`
	Priority  int       `json:"priority,omitempty"`
	CreatedBy string    `json:"created_by,omitempty"`
	Status    string    `json:"status,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

type batchOutboxTarget struct {
	CallID    string            `json:"call_id"`
	EntryID   string            `json:"entry_id"`
	BriefID   string            `json:"brief_id,omitempty"`
	Phone     string            `json:"phone"`
	Name      string            `json:"name,omitempty"`
	Variables map[string]string `json:"variables,omitempty"`
}

func mergeBatchVars(base, override map[string]string) map[string]string {
	if len(base) == 0 && len(override) == 0 {
		return nil
	}
	merged := make(map[string]string, len(base)+len(override))
	for k, v := range base {
		ks := strings.TrimSpace(k)
		if ks != "" {
			merged[ks] = strings.TrimSpace(v)
		}
	}
	for k, v := range override {
		ks := strings.TrimSpace(k)
		if ks != "" {
			merged[ks] = strings.TrimSpace(v)
		}
	}
	if len(merged) == 0 {
		return nil
	}
	return merged
}

// CreateBatch atomically ensures customer entries, inserts queued outbound calls,
// enqueues the call_queue outbox event with pg_notify, and saves batch metadata in one RLS transaction.
func (s *Store) CreateBatch(ctx context.Context, tenantID string, in BatchCreate) (Batch, error) {
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return Batch{}, fmt.Errorf("%w: batch name is required", ErrInvalidArgument)
	}
	source := strings.TrimSpace(in.Source)
	if source == "" {
		source = "phones"
	}
	if len(in.Targets) == 0 && !(source == "tags" && (len(in.IncludeTags) > 0 || len(in.ExcludeTags) > 0)) {
		return Batch{}, fmt.Errorf("%w: batch requires at least one target", ErrInvalidArgument)
	}
	batchID := strings.TrimSpace(in.ID)
	if batchID == "" {
		batchID = "bat_" + NewUUIDv7()
	}
	caller := strings.TrimSpace(in.Caller)
	if caller == "" {
		caller = "outbound_pool"
	}
	now := time.Now().UTC()

	var out Batch
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		tid := strings.TrimSpace(tenantID)

		routeID := strings.TrimSpace(in.RouteID)
		deptID := strings.TrimSpace(in.DeptID)
		if routeID != "" {
			var rDeptID string
			if rErr := tx.QueryRow(ctx, `SELECT dept_id FROM routes WHERE tenant_id = $1 AND id = $2`, tid, routeID).Scan(&rDeptID); rErr != nil {
				routeID = ""
			} else if deptID == "" && strings.TrimSpace(rDeptID) != "" {
				deptID = strings.TrimSpace(rDeptID)
			}
		}
		trunkID := strings.TrimSpace(in.TrunkID)
		if trunkID != "" {
			var ok bool
			if tErr := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM trunks WHERE tenant_id = $1 AND id = $2)`, tid, trunkID).Scan(&ok); tErr != nil || !ok {
				trunkID = ""
			}
		}
		priority := in.Priority
		if priority <= 0 && deptID != "" {
			var dPrio int
			if dErr := tx.QueryRow(ctx, `SELECT priority FROM depts WHERE tenant_id = $1 AND (id = $2 OR code = $2) LIMIT 1`, tid, deptID).Scan(&dPrio); dErr == nil && dPrio > 0 {
				priority = dPrio
			}
		}
		if priority <= 0 {
			priority = 10
		}
		queueKey := strings.TrimSpace(in.QueueKey)
		if queueKey == "" {
			if deptID != "" {
				queueKey = "dept:" + deptID
			} else {
				queueKey = "batch:" + batchID
			}
		}

		targets := in.Targets
		if source == "tags" && len(targets) == 0 {
			matchedEntries, mErr := findEntriesByTagsTx(ctx, tx, tid, in.IncludeTags, in.ExcludeTags, false, 2000)
			if mErr != nil {
				return mErr
			}
			targets = make([]BatchTarget, 0, len(matchedEntries))
			for _, ent := range matchedEntries {
				targets = append(targets, BatchTarget{
					EntryID: ent.ID,
					Name:    ent.Name,
					Phone:   ent.Phone,
				})
			}
			if len(targets) == 0 {
				return fmt.Errorf("%w: no matching entries for tag filter", ErrInvalidArgument)
			}
		}

		var (
			createdCalls  int64
			skippedOptOut int64
			outboxTargets = make([]batchOutboxTarget, 0, len(targets))
		)
		for _, tgt := range targets {
			phone := strings.TrimSpace(tgt.Phone)
			if normalizePhoneDigits(phone) == "" {
				continue
			}
			ent, _, eErr := ensureEntryTx(ctx, tx, tid, tgt.EntryID, phone, tgt.Name, "外呼客户")
			if eErr != nil {
				return fmt.Errorf("ensure entry for %s: %w", phone, eErr)
			}
			if ent.OptOut {
				skippedOptOut++
				continue
			}

			custName := strings.TrimSpace(tgt.Name)
			if custName == "" {
				custName = ent.Name
			}
			mergedVars := mergeBatchVars(in.Variables, tgt.Variables)

			callID := NewUUIDv7()
			metaObj := map[string]any{
				"batch_id":      batchID,
				"batch_name":    name,
				"batch_src":     source,
				"target_name":   custName,
				"customer_name": custName,
				"brief_id":      strings.TrimSpace(tgt.BriefID),
				"dept_id":       deptID,
				"queue_key":     queueKey,
				"priority":      priority,
			}
			if len(mergedVars) > 0 {
				metaObj["variables"] = mergedVars
				if reason := strings.TrimSpace(mergedVars["callback_reason"]); reason != "" {
					metaObj["callback_reason"] = reason
				}
			}
			metaBytes, mErr := json.Marshal(metaObj)
			if mErr != nil {
				return fmt.Errorf("marshal batch call meta: %w", mErr)
			}
			sum := sha256.Sum256([]byte(tid + "|" + callID))
			wmTag := int32(binary.BigEndian.Uint32(sum[0:4]))
			if _, iErr := tx.Exec(ctx, `
				INSERT INTO calls (
					tenant_id, id, batch_id, route_id, trunk_id, entry_id, dept_id, queue_key, priority,
					direction, caller, callee, status, resolution, attempt_no, meta, wm_tag32, gate_state
				) VALUES (
					$1, $2, $3, $4, $5, $6, $7, $8, $9,
					'outbound', $10, $11, 'queued', 'ai_auto', 1, $12::text::jsonb, $13, 'open'
				)
			`, tid, callID, batchID, nullIfEmpty(routeID), nullIfEmpty(trunkID), ent.ID, deptID, queueKey, priority,
				caller, phone, string(metaBytes), wmTag); iErr != nil {
				return fmt.Errorf("insert batch call for %s: %w", phone, iErr)
			}
			outboxTargets = append(outboxTargets, batchOutboxTarget{
				CallID:    callID,
				EntryID:   ent.ID,
				BriefID:   strings.TrimSpace(tgt.BriefID),
				Phone:     phone,
				Name:      custName,
				Variables: mergedVars,
			})
			createdCalls++
		}
		if createdCalls == 0 {
			if skippedOptOut > 0 {
				return fmt.Errorf("%w: all batch targets are opted out", ErrInvalidArgument)
			}
			return fmt.Errorf("%w: no valid target phone numbers in batch", ErrInvalidArgument)
		}

		routePattern := routeID
		if routePattern == "" {
			routePattern = trunkID
		}
		dedupKey := "batch_q:" + batchID
		outboxPayload, oErr := json.Marshal(map[string]any{
			"route_pattern":   routePattern,
			"idempotency_key": dedupKey,
			"batch_id":        batchID,
			"route_id":        routeID,
			"trunk_id":        trunkID,
			"dept_id":         deptID,
			"queue_key":       queueKey,
			"priority":        priority,
			"targets":         outboxTargets,
		})
		if oErr != nil {
			return fmt.Errorf("marshal batch outbox payload: %w", oErr)
		}
		if _, obErr := tx.Exec(ctx, `
			INSERT INTO outbox (
				tenant_id, topic, group_id, dedup_key, payload, status, next_at
			) VALUES (
				$1, 'call_queue', '', $2, $3::text::jsonb, 'pending', NOW()
			)
			ON CONFLICT (tenant_id, dedup_key) DO UPDATE SET
				updated_at = outbox.updated_at
		`, tid, dedupKey, string(outboxPayload)); obErr != nil {
			return fmt.Errorf("enqueue batch call_queue outbox: %w", obErr)
		}
		if _, nErr := tx.Exec(ctx, "SELECT pg_notify($1, $2)", OutboxNotifyChannel, tid); nErr != nil {
			return fmt.Errorf("notify batch outbox: %w", nErr)
		}

		var metaRaw string
		if qErr := tx.QueryRow(ctx, `SELECT meta::text FROM tenants WHERE tenant_id = $1 FOR UPDATE`, tid).Scan(&metaRaw); qErr != nil {
			return fmt.Errorf("lock tenant meta for batch: %w", qErr)
		}
		metaMap := map[string]any{}
		if strings.TrimSpace(metaRaw) != "" {
			if uErr := json.Unmarshal([]byte(metaRaw), &metaMap); uErr != nil {
				return fmt.Errorf("unmarshal tenant meta: %w", uErr)
			}
		}
		var batches []batchMetaItem
		if existing, ok := metaMap["batches"]; ok {
			b, mErr := json.Marshal(existing)
			if mErr == nil {
				if uErr := json.Unmarshal(b, &batches); uErr != nil {
					batches = []batchMetaItem{}
				}
			}
		}
		batches = append([]batchMetaItem{{
			ID:        batchID,
			Name:      name,
			Source:    source,
			RouteID:   routeID,
			TrunkID:   trunkID,
			DeptID:    deptID,
			QueueKey:  queueKey,
			Priority:  priority,
			CreatedBy: strings.TrimSpace(in.CreatedBy),
			Status:    "queued",
			CreatedAt: now,
		}}, batches...)
		if len(batches) > 200 {
			batches = batches[:200]
		}
		metaMap["batches"] = batches
		updatedMeta, mErr := json.Marshal(metaMap)
		if mErr != nil {
			return fmt.Errorf("marshal updated tenant meta: %w", mErr)
		}
		if _, uErr := tx.Exec(ctx, `
			UPDATE tenants SET meta = $2::text::jsonb, updated_at = NOW() WHERE tenant_id = $1
		`, tid, string(updatedMeta)); uErr != nil {
			return fmt.Errorf("save tenant batch metadata: %w", uErr)
		}

		out = Batch{
			ID:            batchID,
			Name:          name,
			Source:        source,
			RouteID:       routeID,
			TrunkID:       trunkID,
			DeptID:        deptID,
			QueueKey:      queueKey,
			Priority:      priority,
			CreatedBy:     strings.TrimSpace(in.CreatedBy),
			Status:        "queued",
			CreatedAt:     now,
			TotalCount:    createdCalls,
			QueuedCount:   createdCalls,
			SkippedOptOut: skippedOptOut,
		}
		return nil
	})
	return out, err
}

// ListBatches returns outbound batches with live progress counts aggregated from public.calls and public.records.
func (s *Store) ListBatches(ctx context.Context, tenantID string, limit int) ([]Batch, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}

	var out []Batch
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		tid := strings.TrimSpace(tenantID)
		var metaRaw string
		if qErr := tx.QueryRow(ctx, `SELECT meta::text FROM tenants WHERE tenant_id = $1`, tid).Scan(&metaRaw); qErr != nil {
			if errors.Is(qErr, pgx.ErrNoRows) {
				out = []Batch{}
				return nil
			}
			return fmt.Errorf("read tenant meta for batches: %w", qErr)
		}
		metaMap := map[string]any{}
		if strings.TrimSpace(metaRaw) != "" {
			if uErr := json.Unmarshal([]byte(metaRaw), &metaMap); uErr != nil {
				return fmt.Errorf("unmarshal tenant meta: %w", uErr)
			}
		}
		byID := make(map[string]*Batch)
		if existing, ok := metaMap["batches"]; ok {
			b, mErr := json.Marshal(existing)
			if mErr == nil {
				var items []batchMetaItem
				if uErr := json.Unmarshal(b, &items); uErr == nil {
					for _, it := range items {
						if it.ID == "" {
							continue
						}
						byID[it.ID] = &Batch{
							ID:        it.ID,
							Name:      it.Name,
							Source:    it.Source,
							RouteID:   it.RouteID,
							TrunkID:   it.TrunkID,
							DeptID:    it.DeptID,
							QueueKey:  it.QueueKey,
							Priority:  it.Priority,
							CreatedBy: it.CreatedBy,
							Status:    it.Status,
							CreatedAt: it.CreatedAt,
						}
					}
				}
			}
		}

		rows, cErr := tx.Query(ctx, `
			SELECT
				c.batch_id,
				MIN(c.created_at) AS first_at,
				COUNT(*)::bigint AS total_cnt,
				COUNT(*) FILTER (WHERE c.status = 'queued')::bigint AS queued_cnt,
				COUNT(*) FILTER (WHERE c.status IN ('dialing', 'active'))::bigint AS dialing_cnt,
				COUNT(*) FILTER (WHERE c.answered_at IS NOT NULL OR c.duration_sec > 0 OR c.status IN ('completed', 'answered'))::bigint AS answered_cnt,
				COUNT(*) FILTER (WHERE c.status IN ('failed', 'unanswered'))::bigint AS failed_cnt,
				COALESCE(SUM(rc.cnt), 0)::bigint AS record_cnt
			FROM calls c
			LEFT JOIN (
				SELECT call_id, COUNT(*)::bigint AS cnt
				FROM records
				WHERE tenant_id = $1
				GROUP BY call_id
			) rc ON rc.call_id = c.id
			WHERE c.tenant_id = $1 AND c.batch_id <> ''
			GROUP BY c.batch_id
			ORDER BY first_at DESC
			LIMIT $2
		`, tid, limit)
		if cErr != nil {
			return fmt.Errorf("aggregate call batches: %w", cErr)
		}
		defer rows.Close()

		for rows.Next() {
			var (
				bid                                           string
				firstAt                                       time.Time
				total, queued, dialing, answered, failed, rec int64
			)
			if sErr := rows.Scan(&bid, &firstAt, &total, &queued, &dialing, &answered, &failed, &rec); sErr != nil {
				return fmt.Errorf("scan call batch aggregate: %w", sErr)
			}
			b, ok := byID[bid]
			if !ok {
				b = &Batch{
					ID:        bid,
					Name:      bid,
					Source:    "calls",
					CreatedAt: firstAt,
				}
				byID[bid] = b
			}
			b.TotalCount = total
			b.QueuedCount = queued
			b.DialingCount = dialing
			b.AnsweredCount = answered
			b.FailedCount = failed
			b.RecordCount = rec
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterate call batches: %w", err)
		}

		out = make([]Batch, 0, len(byID))
		for _, b := range byID {
			out = append(out, *b)
		}
		sort.Slice(out, func(i, j int) bool {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		})
		if len(out) > limit {
			out = out[:limit]
		}
		return nil
	})
	return out, err
}

type briefScanner interface {
	Scan(dest ...any) error
}

func scanFullBrief(sc briefScanner) (Brief, error) {
	var (
		b                Brief
		tagsRaw, noteRaw string
	)
	if err := sc.Scan(
		&b.TenantID, &b.ID, &b.CallID, &b.EntryID, &b.RecordID, &b.DeptID, &b.Kind, &b.Title, &b.Summary,
		&b.Level, &tagsRaw, &b.GroupID, &b.Status, &b.OutcomeTag, &b.LatestNote, &noteRaw,
		&b.RemindAt, &b.RemindFiredAt, &b.AutoCallback,
		&b.ClaimedBy, &b.ClaimedUntil, &b.ResolvedAt, &b.CreatedAt, &b.UpdatedAt,
	); err != nil {
		return Brief{}, err
	}
	parsedTags, uErr := unmarshalStringSlice(tagsRaw)
	if uErr != nil {
		return Brief{}, uErr
	}
	b.Tags = parsedTags
	if strings.TrimSpace(noteRaw) != "" {
		if nErr := json.Unmarshal([]byte(noteRaw), &b.NotesLog); nErr != nil {
			return Brief{}, fmt.Errorf("unmarshal brief notes_log: %w", nErr)
		}
	}
	if b.NotesLog == nil {
		b.NotesLog = []FollowupNote{}
	}
	return b, nil
}
