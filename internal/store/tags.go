package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// ParseEntryTags splits a comma/semicolon delimited entry tags string into a deduplicated, order-preserving slice.
func ParseEntryTags(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return []string{}
	}
	replacer := strings.NewReplacer("，", ",", ";", ",", "；", ",", "\n", ",")
	parts := strings.Split(replacer.Replace(raw), ",")
	return dedupeStrings(parts)
}

// JoinEntryTags joins deduplicated tags into a canonical comma-separated string.
func JoinEntryTags(tags []string) string {
	return strings.Join(dedupeStrings(tags), ",")
}

func dedupeStrings(items []string) []string {
	if len(items) == 0 {
		return []string{}
	}
	out := make([]string, 0, len(items))
	seen := make(map[string]struct{}, len(items))
	for _, raw := range items {
		t := strings.TrimSpace(raw)
		if t == "" {
			continue
		}
		if _, ok := seen[t]; ok {
			continue
		}
		seen[t] = struct{}{}
		out = append(out, t)
	}
	return out
}

func decodeStringSliceJSON(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return []string{}
	}
	var out []string
	if err := json.Unmarshal([]byte(raw), &out); err != nil || out == nil {
		return []string{}
	}
	return dedupeStrings(out)
}

func encodeStringSliceJSON(items []string) (string, error) {
	clean := dedupeStrings(items)
	b, err := json.Marshal(clean)
	if err != nil {
		return "[]", fmt.Errorf("marshal string slice: %w", err)
	}
	return string(b), nil
}

func defaultTagSeeds() []TagDef {
	return []TagDef{
		{
			Code:      "intent_high",
			Name:      "高意向",
			GroupCode: "intent",
			Exclusive: true,
			Kind:      "preset",
			Color:     "lime",
			Criteria:  "明确表达购买、合作、预约、试用意向或要求发资料报价",
			Enabled:   true,
		},
		{
			Code:      "intent_mid",
			Name:      "考虑中",
			GroupCode: "intent",
			Exclusive: true,
			Kind:      "preset",
			Color:     "amber",
			Criteria:  "有一定兴趣但需要对比方案、商量或稍后再决定",
			Enabled:   true,
		},
		{
			Code:      "intent_low",
			Name:      "暂不需要",
			GroupCode: "intent",
			Exclusive: true,
			Kind:      "preset",
			Color:     "slate",
			Criteria:  "明确表示暂时没有需求、已有方案或暂不考虑",
			Enabled:   true,
		},
		{
			Code:      "reach_answered",
			Name:      "已接通",
			GroupCode: "reach",
			Exclusive: true,
			Kind:      "preset",
			Color:     "emerald",
			Criteria:  "通话正常接通并完成有效互动",
			Enabled:   true,
		},
		{
			Code:      "reach_missed",
			Name:      "未接通",
			GroupCode: "reach",
			Exclusive: true,
			Kind:      "preset",
			Color:     "amber",
			Criteria:  "首次外呼未接通、无人接听或占线",
			Enabled:   true,
		},
		{
			Code:      "reach_retry",
			Name:      "连续未接",
			GroupCode: "reach",
			Exclusive: true,
			Kind:      "preset",
			Color:     "orange",
			Criteria:  "连续多次外呼均未接通",
			Enabled:   true,
		},
		{
			Code:      "reach_exhausted",
			Name:      "重拨耗尽",
			GroupCode: "reach",
			Exclusive: true,
			Kind:      "preset",
			Color:     "rose",
			Criteria:  "达到最大重拨上限仍未能接通",
			Enabled:   true,
		},
		{
			Code:      "reach_short",
			Name:      "接通秒挂",
			GroupCode: "reach",
			Exclusive: true,
			Kind:      "preset",
			Color:     "rose",
			Criteria:  "接通后不足4秒且客户无有效发言即挂断",
			Enabled:   true,
		},
		{
			Code:       "opt_out",
			Name:       "要求免打扰",
			GroupCode:  "",
			Exclusive:  false,
			Kind:       "preset",
			Color:      "rose",
			Criteria:   "明确要求不要再打、退订、拉黑或投诉骚扰",
			AutoOptOut: true,
			Enabled:    true,
		},
		{
			Code:       "callback_human",
			Name:       "需人工回电",
			GroupCode:  "",
			Exclusive:  false,
			Kind:       "preset",
			Color:      "sky",
			Criteria:   "明确要求人工专员回电、重点大单对接或敏感投诉升级",
			EscalateIM: true,
			Enabled:    true,
		},
	}
}

func scanTagDef(row pgx.Row) (TagDef, error) {
	var d TagDef
	err := row.Scan(
		&d.TenantID, &d.ID, &d.DeptID, &d.Code, &d.Name,
		&d.GroupCode, &d.Exclusive, &d.Kind, &d.Color, &d.Criteria,
		&d.AutoOptOut, &d.EscalateIM, &d.HitCount, &d.Enabled,
		&d.CreatedAt, &d.UpdatedAt,
	)
	return d, err
}

// EnsureDefaultTags idempotently seeds the baseline global tag dictionary for a tenant.
func (s *Store) EnsureDefaultTags(ctx context.Context, tenantID string) ([]TagDef, error) {
	seeds := defaultTagSeeds()
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		tid := strings.TrimSpace(tenantID)
		for _, d := range seeds {
			tagID := "tag_" + NewUUIDv7()
			if _, iErr := tx.Exec(ctx, `
				INSERT INTO tag_defs (
					tenant_id, id, dept_id, code, name, group_code, exclusive,
					kind, color, criteria, auto_opt_out, escalate_im, enabled
				) VALUES (
					$1, $2, '', $3, $4, $5, $6,
					$7, $8, $9, $10, $11, $12
				)
				ON CONFLICT (tenant_id, dept_id, name) DO NOTHING
			`, tid, tagID, d.Code, d.Name, d.GroupCode, d.Exclusive,
				d.Kind, d.Color, d.Criteria, d.AutoOptOut, d.EscalateIM, d.Enabled); iErr != nil {
				return fmt.Errorf("seed default tag %s: %w", d.Name, iErr)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return s.ListTagDefs(ctx, tenantID, "global", "preset")
}

// UpsertTagDef creates or updates a global or department-scoped tag definition.
func (s *Store) UpsertTagDef(ctx context.Context, tenantID string, in TagDef) (TagDef, error) {
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return TagDef{}, fmt.Errorf("%w: tag name is required", ErrInvalidArgument)
	}
	deptID := strings.TrimSpace(in.DeptID)
	kind := strings.TrimSpace(in.Kind)
	if kind == "" {
		kind = "preset"
	}
	if kind != "preset" && kind != "candidate" {
		return TagDef{}, fmt.Errorf("%w: invalid tag kind %q", ErrInvalidArgument, kind)
	}
	color := strings.TrimSpace(in.Color)
	if color == "" {
		if kind == "candidate" {
			color = "amber"
		} else {
			color = "lime"
		}
	}
	code := strings.TrimSpace(in.Code)
	if code == "" {
		code = "tag_" + NewUUIDv7()[24:]
	}
	groupCode := strings.TrimSpace(in.GroupCode)
	criteria := strings.TrimSpace(in.Criteria)
	id := strings.TrimSpace(in.ID)

	var out TagDef
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		tid := strings.TrimSpace(tenantID)
		if id != "" {
			var exists bool
			if eErr := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM tag_defs WHERE tenant_id = $1 AND id = $2)`, tid, id).Scan(&exists); eErr != nil {
				return fmt.Errorf("check tag_def id: %w", eErr)
			}
			if exists {
				row, uErr := scanTagDef(tx.QueryRow(ctx, `
					UPDATE tag_defs
					SET dept_id = $3,
					    code = $4,
					    name = $5,
					    group_code = $6,
					    exclusive = $7,
					    kind = $8,
					    color = $9,
					    criteria = $10,
					    auto_opt_out = $11,
					    escalate_im = $12,
					    enabled = $13,
					    updated_at = NOW()
					WHERE tenant_id = $1 AND id = $2
					RETURNING tenant_id, id, dept_id, code, name, group_code, exclusive,
					          kind, color, criteria, auto_opt_out, escalate_im, hit_count, enabled,
					          created_at, updated_at
				`, tid, id, deptID, code, name, groupCode, in.Exclusive,
					kind, color, criteria, in.AutoOptOut, in.EscalateIM, in.Enabled))
				if uErr != nil {
					return fmt.Errorf("update tag_def: %w", uErr)
				}
				out = row
				return nil
			}
		} else {
			id = "tag_" + NewUUIDv7()
		}

		row, qErr := scanTagDef(tx.QueryRow(ctx, `
			INSERT INTO tag_defs (
				tenant_id, id, dept_id, code, name, group_code, exclusive,
				kind, color, criteria, auto_opt_out, escalate_im, enabled
			) VALUES (
				$1, $2, $3, $4, $5, $6, $7,
				$8, $9, $10, $11, $12, $13
			)
			ON CONFLICT (tenant_id, dept_id, name) DO UPDATE SET
				code = EXCLUDED.code,
				group_code = EXCLUDED.group_code,
				exclusive = EXCLUDED.exclusive,
				kind = EXCLUDED.kind,
				color = EXCLUDED.color,
				criteria = EXCLUDED.criteria,
				auto_opt_out = EXCLUDED.auto_opt_out,
				escalate_im = EXCLUDED.escalate_im,
				enabled = EXCLUDED.enabled,
				updated_at = NOW()
			RETURNING tenant_id, id, dept_id, code, name, group_code, exclusive,
			          kind, color, criteria, auto_opt_out, escalate_im, hit_count, enabled,
			          created_at, updated_at
		`, tid, id, deptID, code, name, groupCode, in.Exclusive,
			kind, color, criteria, in.AutoOptOut, in.EscalateIM, in.Enabled))
		if qErr != nil {
			return fmt.Errorf("upsert tag_def: %w", qErr)
		}
		out = row
		return nil
	})
	return out, err
}

// GetTagDef fetches a single tag definition by ID within the tenant.
func (s *Store) GetTagDef(ctx context.Context, tenantID, id string) (TagDef, error) {
	key := strings.TrimSpace(id)
	if key == "" {
		return TagDef{}, fmt.Errorf("%w: tag id is required", ErrInvalidArgument)
	}
	var out TagDef
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		tid := strings.TrimSpace(tenantID)
		row, qErr := scanTagDef(tx.QueryRow(ctx, `
			SELECT tenant_id, id, dept_id, code, name, group_code, exclusive,
			       kind, color, criteria, auto_opt_out, escalate_im, hit_count, enabled,
			       created_at, updated_at
			FROM tag_defs
			WHERE tenant_id = $1 AND id = $2
		`, tid, key))
		if qErr != nil {
			if errors.Is(qErr, pgx.ErrNoRows) {
				return ErrNotFound
			}
			return fmt.Errorf("get tag_def: %w", qErr)
		}
		out = row
		return nil
	})
	return out, err
}

// ListTagDefs returns tag definitions filtered by department scope and kind.
// When deptID is empty or "all", all scopes are returned; when deptID is "global",
// only global tags (dept_id = ”) are returned; otherwise global + deptID tags are returned.
func (s *Store) ListTagDefs(ctx context.Context, tenantID, deptID, kind string) ([]TagDef, error) {
	scope := strings.TrimSpace(deptID)
	k := strings.TrimSpace(kind)
	if k == "all" {
		k = ""
	}
	var list []TagDef
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		tid := strings.TrimSpace(tenantID)
		var (
			rows pgx.Rows
			qErr error
		)
		switch {
		case scope == "" || scope == "all":
			rows, qErr = tx.Query(ctx, `
				SELECT tenant_id, id, dept_id, code, name, group_code, exclusive,
				       kind, color, criteria, auto_opt_out, escalate_im, hit_count, enabled,
				       created_at, updated_at
				FROM tag_defs
				WHERE tenant_id = $1
				  AND ($2 = '' OR kind = $2)
				ORDER BY kind ASC, hit_count DESC, name ASC
			`, tid, k)
		case scope == "global":
			rows, qErr = tx.Query(ctx, `
				SELECT tenant_id, id, dept_id, code, name, group_code, exclusive,
				       kind, color, criteria, auto_opt_out, escalate_im, hit_count, enabled,
				       created_at, updated_at
				FROM tag_defs
				WHERE tenant_id = $1
				  AND dept_id = ''
				  AND ($2 = '' OR kind = $2)
				ORDER BY kind ASC, hit_count DESC, name ASC
			`, tid, k)
		default:
			rows, qErr = tx.Query(ctx, `
				SELECT tenant_id, id, dept_id, code, name, group_code, exclusive,
				       kind, color, criteria, auto_opt_out, escalate_im, hit_count, enabled,
				       created_at, updated_at
				FROM tag_defs
				WHERE tenant_id = $1
				  AND dept_id IN ('', $2)
				  AND ($3 = '' OR kind = $3)
				ORDER BY kind ASC, hit_count DESC, name ASC
			`, tid, scope, k)
		}
		if qErr != nil {
			return fmt.Errorf("list tag_defs: %w", qErr)
		}
		defer rows.Close()

		list = []TagDef{}
		for rows.Next() {
			var d TagDef
			if sErr := rows.Scan(
				&d.TenantID, &d.ID, &d.DeptID, &d.Code, &d.Name,
				&d.GroupCode, &d.Exclusive, &d.Kind, &d.Color, &d.Criteria,
				&d.AutoOptOut, &d.EscalateIM, &d.HitCount, &d.Enabled,
				&d.CreatedAt, &d.UpdatedAt,
			); sErr != nil {
				return fmt.Errorf("scan tag_def: %w", sErr)
			}
			list = append(list, d)
		}
		return rows.Err()
	})
	return list, err
}

// DeleteTagDef deletes a tag definition by ID within the tenant.
func (s *Store) DeleteTagDef(ctx context.Context, tenantID, id string) error {
	key := strings.TrimSpace(id)
	if key == "" {
		return fmt.Errorf("%w: tag id is required", ErrInvalidArgument)
	}
	return s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `DELETE FROM tag_defs WHERE tenant_id = $1 AND id = $2`, strings.TrimSpace(tenantID), key)
		if err != nil {
			return fmt.Errorf("delete tag_def: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// GetEntry returns a single entry (including locked_tags) by ID within the tenant.
func (s *Store) GetEntry(ctx context.Context, tenantID, entryID string) (Entry, error) {
	eid := strings.TrimSpace(entryID)
	if eid == "" {
		return Entry{}, fmt.Errorf("%w: entry id is required", ErrInvalidArgument)
	}
	var out Entry
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		var (
			lockedRaw string
			attrsRaw  string
		)
		qErr := tx.QueryRow(ctx, `
			SELECT tenant_id, id, ext_id, name, phone, region, tags, locked_tags::text, attrs::text,
			       opt_out, timezone, gate_mode, COALESCE(voice_id, ''), created_at, updated_at
			FROM entries
			WHERE tenant_id = $1 AND id = $2
		`, strings.TrimSpace(tenantID), eid).Scan(
			&out.TenantID, &out.ID, &out.ExtID, &out.Name, &out.Phone,
			&out.Region, &out.Tags, &lockedRaw, &attrsRaw,
			&out.OptOut, &out.Timezone, &out.GateMode, &out.VoiceID, &out.CreatedAt, &out.UpdatedAt,
		)
		if qErr != nil {
			if errors.Is(qErr, pgx.ErrNoRows) {
				return ErrNotFound
			}
			return fmt.Errorf("get entry: %w", qErr)
		}
		out.LockedTags = decodeStringSliceJSON(lockedRaw)
		out.Attrs = json.RawMessage(attrsRaw)
		return nil
	})
	return out, err
}

// ApplyCustomerTags atomically applies tag additions, removals, exclusive-group replacements,
// lock/unlock mutations, candidate registration, opt-out triggers, hit_count increments,
// and tag_events timeline logging inside a single RLS transaction.
func (s *Store) ApplyCustomerTags(ctx context.Context, tenantID string, in TagApplyInput) (TagApplyResult, error) {
	entryID := strings.TrimSpace(in.EntryID)
	if entryID == "" {
		return TagApplyResult{}, fmt.Errorf("%w: entry_id is required", ErrInvalidArgument)
	}
	actorKind := strings.TrimSpace(in.ActorKind)
	if actorKind == "" {
		actorKind = "manual"
	}
	deptID := strings.TrimSpace(in.DeptID)
	candidates := dedupeStrings(in.CandidateNames)

	var out TagApplyResult
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		tid := strings.TrimSpace(tenantID)

		// 1. Idempotently insert candidate tags into tag_defs.
		candidateSet := make(map[string]struct{}, len(candidates))
		for _, cn := range candidates {
			candidateSet[cn] = struct{}{}
			tagID := "tag_" + NewUUIDv7()
			code := "cand_" + NewUUIDv7()[24:]
			if _, iErr := tx.Exec(ctx, `
				INSERT INTO tag_defs (
					tenant_id, id, dept_id, code, name, group_code, exclusive,
					kind, color, criteria, auto_opt_out, escalate_im, enabled
				) VALUES (
					$1, $2, $3, $4, $5, '', false,
					'candidate', 'amber', '', false, false, true
				)
				ON CONFLICT (tenant_id, dept_id, name) DO NOTHING
			`, tid, tagID, deptID, code, cn); iErr != nil {
				return fmt.Errorf("insert candidate tag %s: %w", cn, iErr)
			}
		}

		// 2. Lock and read the target entry.
		var (
			tagsRaw      string
			lockedRaw    string
			existingOut  bool
		)
		if qErr := tx.QueryRow(ctx, `
			SELECT tags, locked_tags::text, opt_out
			FROM entries
			WHERE tenant_id = $1 AND id = $2
			FOR UPDATE
		`, tid, entryID).Scan(&tagsRaw, &lockedRaw, &existingOut); qErr != nil {
			if errors.Is(qErr, pgx.ErrNoRows) {
				return ErrNotFound
			}
			return fmt.Errorf("lock entry %s: %w", entryID, qErr)
		}

		currentTags := ParseEntryTags(tagsRaw)
		origLocked := decodeStringSliceJSON(lockedRaw)
		lockedList := append([]string(nil), origLocked...)
		lockedSet := make(map[string]struct{}, len(lockedList))
		for _, lt := range lockedList {
			lockedSet[lt] = struct{}{}
		}

		// Apply unlock / lock changes.
		for _, ul := range dedupeStrings(in.UnlockTags) {
			delete(lockedSet, ul)
		}
		for _, lk := range dedupeStrings(in.LockTags) {
			lockedSet[lk] = struct{}{}
		}
		rebuildLocked := func() []string {
			next := make([]string, 0, len(lockedSet))
			seen := make(map[string]struct{}, len(lockedSet))
			for _, lt := range origLocked {
				if _, ok := lockedSet[lt]; ok {
					next = append(next, lt)
					seen[lt] = struct{}{}
				}
			}
			for _, lk := range dedupeStrings(in.LockTags) {
				if _, ok := lockedSet[lk]; ok {
					if _, dup := seen[lk]; !dup {
						next = append(next, lk)
						seen[lk] = struct{}{}
					}
				}
			}
			return next
		}

		// 3. Load effective tag definitions (dept overrides global on same name).
		defsByName := make(map[string]TagDef)
		var (
			defRows pgx.Rows
			dErr    error
		)
		if deptID != "" {
			defRows, dErr = tx.Query(ctx, `
				SELECT tenant_id, id, dept_id, code, name, group_code, exclusive,
				       kind, color, criteria, auto_opt_out, escalate_im, hit_count, enabled,
				       created_at, updated_at
				FROM tag_defs
				WHERE tenant_id = $1 AND enabled = true AND dept_id IN ('', $2)
				ORDER BY CASE WHEN dept_id = '' THEN 0 ELSE 1 END ASC
			`, tid, deptID)
		} else {
			defRows, dErr = tx.Query(ctx, `
				SELECT tenant_id, id, dept_id, code, name, group_code, exclusive,
				       kind, color, criteria, auto_opt_out, escalate_im, hit_count, enabled,
				       created_at, updated_at
				FROM tag_defs
				WHERE tenant_id = $1 AND enabled = true
				ORDER BY CASE WHEN dept_id = '' THEN 0 ELSE 1 END ASC
			`, tid)
		}
		if dErr != nil {
			return fmt.Errorf("load tag_defs: %w", dErr)
		}
		for defRows.Next() {
			var d TagDef
			if sErr := defRows.Scan(
				&d.TenantID, &d.ID, &d.DeptID, &d.Code, &d.Name,
				&d.GroupCode, &d.Exclusive, &d.Kind, &d.Color, &d.Criteria,
				&d.AutoOptOut, &d.EscalateIM, &d.HitCount, &d.Enabled,
				&d.CreatedAt, &d.UpdatedAt,
			); sErr != nil {
				defRows.Close()
				return fmt.Errorf("scan tag_def: %w", sErr)
			}
			defsByName[d.Name] = d
		}
		defRows.Close()
		if rErr := defRows.Err(); rErr != nil {
			return fmt.Errorf("iterate tag_defs: %w", rErr)
		}

		// 4. Apply removals (respecting locked_tags unless ForceUnlock).
		removedTags := []string{}
		for _, rm := range dedupeStrings(in.RemoveTags) {
			idx := indexOfString(currentTags, rm)
			if idx < 0 {
				continue
			}
			if _, isLocked := lockedSet[rm]; isLocked && !in.ForceUnlock {
				continue
			}
			currentTags = append(currentTags[:idx], currentTags[idx+1:]...)
			removedTags = append(removedTags, rm)
			if in.ForceUnlock {
				delete(lockedSet, rm)
			}
		}

		// 5. Apply additions (explicit AddTags + CandidateNames) with exclusive-group replacement & lock guard.
		addQueue := dedupeStrings(append(append([]string(nil), in.AddTags...), candidates...))
		addedTags := []string{}
		replacedTags := []TagReplacement{}
		appliedCandidates := []string{}
		hitDefIDs := []string{}
		autoOptOut := false
		shouldEscalateIM := false

		for _, tagName := range addQueue {
			if indexOfString(currentTags, tagName) >= 0 {
				continue
			}
			def, hasDef := defsByName[tagName]

			if hasDef && def.GroupCode != "" && def.Exclusive {
				var sameGroup []string
				lockedBlock := false
				for _, cur := range currentTags {
					if cur == tagName {
						continue
					}
					curDef, curHasDef := defsByName[cur]
					if curHasDef && curDef.GroupCode == def.GroupCode {
						if _, isLocked := lockedSet[cur]; isLocked && !in.ForceUnlock {
							lockedBlock = true
							break
						}
						sameGroup = append(sameGroup, cur)
					}
				}
				if lockedBlock {
					continue
				}
				for _, oldTag := range sameGroup {
					if idx := indexOfString(currentTags, oldTag); idx >= 0 {
						currentTags = append(currentTags[:idx], currentTags[idx+1:]...)
					}
					if in.ForceUnlock {
						delete(lockedSet, oldTag)
					}
					replacedTags = append(replacedTags, TagReplacement{
						Old:       oldTag,
						New:       tagName,
						GroupCode: def.GroupCode,
					})
				}
			}

			currentTags = append(currentTags, tagName)
			addedTags = append(addedTags, tagName)
			if _, isCand := candidateSet[tagName]; isCand || (hasDef && def.Kind == "candidate") {
				appliedCandidates = append(appliedCandidates, tagName)
			}
			if hasDef {
				hitDefIDs = append(hitDefIDs, def.ID)
				if def.AutoOptOut {
					autoOptOut = true
				}
				if def.EscalateIM {
					shouldEscalateIM = true
				}
			}
		}

		finalLocked := rebuildLocked()
		lockedChanged := !stringSlicesEqual(origLocked, finalLocked)
		newOptOut := existingOut || autoOptOut
		hasTagMutation := len(addedTags) > 0 || len(replacedTags) > 0 || len(removedTags) > 0

		if hasTagMutation || lockedChanged || (newOptOut != existingOut) {
			lockedJSON, lErr := encodeStringSliceJSON(finalLocked)
			if lErr != nil {
				return lErr
			}
			if _, uErr := tx.Exec(ctx, `
				UPDATE entries
				SET tags = $3,
				    locked_tags = $4::text::jsonb,
				    opt_out = $5,
				    updated_at = NOW()
				WHERE tenant_id = $1 AND id = $2
			`, tid, entryID, JoinEntryTags(currentTags), lockedJSON, newOptOut); uErr != nil {
				return fmt.Errorf("update entry tags: %w", uErr)
			}
		}

		for _, defID := range dedupeStrings(hitDefIDs) {
			if _, hErr := tx.Exec(ctx, `
				UPDATE tag_defs
				SET hit_count = hit_count + 1, updated_at = NOW()
				WHERE tenant_id = $1 AND id = $2
			`, tid, defID); hErr != nil {
				return fmt.Errorf("increment tag hit_count: %w", hErr)
			}
		}

		var eventID string
		if hasTagMutation {
			eventID = "tev_" + NewUUIDv7()
			addedJSON, mErr := encodeStringSliceJSON(addedTags)
			if mErr != nil {
				return mErr
			}
			removedJSON, mErr := encodeStringSliceJSON(removedTags)
			if mErr != nil {
				return mErr
			}
			afterJSON, mErr := encodeStringSliceJSON(currentTags)
			if mErr != nil {
				return mErr
			}
			replacedBytes, mErr := json.Marshal(replacedTags)
			if mErr != nil {
				return fmt.Errorf("marshal replaced_tags: %w", mErr)
			}

			if _, eErr := tx.Exec(ctx, `
				INSERT INTO tag_events (
					tenant_id, id, entry_id, call_id, dept_id, actor_kind, actor_name,
					added_tags, replaced_tags, removed_tags, after_tags,
					utterance_seq, quote, reason
				) VALUES (
					$1, $2, $3, $4, $5, $6, $7,
					$8::text::jsonb, $9::text::jsonb, $10::text::jsonb, $11::text::jsonb,
					$12, $13, $14
				)
			`, tid, eventID, entryID, strings.TrimSpace(in.CallID), deptID, actorKind, strings.TrimSpace(in.ActorName),
				addedJSON, string(replacedBytes), removedJSON, afterJSON,
				in.UtteranceSeq, strings.TrimSpace(in.Quote), strings.TrimSpace(in.Reason)); eErr != nil {
				return fmt.Errorf("insert tag_event: %w", eErr)
			}
		}

		out = TagApplyResult{
			EntryID:          entryID,
			CurrentTags:      currentTags,
			AddedTags:        addedTags,
			ReplacedTags:     replacedTags,
			RemovedTags:      removedTags,
			CandidateTags:    appliedCandidates,
			LockedTags:       finalLocked,
			AutoOptedOut:     autoOptOut,
			ShouldEscalateIM: shouldEscalateIM,
			EventID:          eventID,
		}
		return nil
	})
	return out, err
}

// ListTagEvents returns the reverse-chronological tag mutation timeline for a customer entry.
func (s *Store) ListTagEvents(ctx context.Context, tenantID, entryID string, limit int) ([]TagEvent, error) {
	eid := strings.TrimSpace(entryID)
	if eid == "" {
		return nil, fmt.Errorf("%w: entry_id is required", ErrInvalidArgument)
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}

	var list []TagEvent
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, `
			SELECT tenant_id, id, entry_id, call_id, dept_id, actor_kind, actor_name,
			       added_tags::text, replaced_tags::text, removed_tags::text, after_tags::text,
			       utterance_seq, quote, reason, created_at
			FROM tag_events
			WHERE tenant_id = $1 AND entry_id = $2
			ORDER BY created_at DESC, id DESC
			LIMIT $3
		`, strings.TrimSpace(tenantID), eid, limit)
		if qErr != nil {
			return fmt.Errorf("list tag_events: %w", qErr)
		}
		defer rows.Close()

		list = []TagEvent{}
		for rows.Next() {
			var (
				ev          TagEvent
				addedRaw    string
				replacedRaw string
				removedRaw  string
				afterRaw    string
			)
			if sErr := rows.Scan(
				&ev.TenantID, &ev.ID, &ev.EntryID, &ev.CallID, &ev.DeptID, &ev.ActorKind, &ev.ActorName,
				&addedRaw, &replacedRaw, &removedRaw, &afterRaw,
				&ev.UtteranceSeq, &ev.Quote, &ev.Reason, &ev.CreatedAt,
			); sErr != nil {
				return fmt.Errorf("scan tag_event: %w", sErr)
			}
			ev.AddedTags = decodeStringSliceJSON(addedRaw)
			ev.RemovedTags = decodeStringSliceJSON(removedRaw)
			ev.AfterTags = decodeStringSliceJSON(afterRaw)
			ev.ReplacedTags = []TagReplacement{}
			if strings.TrimSpace(replacedRaw) != "" {
				var reps []TagReplacement
				if uErr := json.Unmarshal([]byte(replacedRaw), &reps); uErr == nil && reps != nil {
					ev.ReplacedTags = reps
				}
			}
			list = append(list, ev)
		}
		return rows.Err()
	})
	return list, err
}

// PromoteCandidateTag upgrades a candidate tag into an enabled preset tag definition.
func (s *Store) PromoteCandidateTag(ctx context.Context, tenantID, tagID string, in TagPromoteInput) (TagDef, error) {
	key := strings.TrimSpace(tagID)
	if key == "" {
		return TagDef{}, fmt.Errorf("%w: tag_id is required", ErrInvalidArgument)
	}
	var out TagDef
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		tid := strings.TrimSpace(tenantID)
		cur, qErr := scanTagDef(tx.QueryRow(ctx, `
			SELECT tenant_id, id, dept_id, code, name, group_code, exclusive,
			       kind, color, criteria, auto_opt_out, escalate_im, hit_count, enabled,
			       created_at, updated_at
			FROM tag_defs
			WHERE tenant_id = $1 AND id = $2
			FOR UPDATE
		`, tid, key))
		if qErr != nil {
			if errors.Is(qErr, pgx.ErrNoRows) {
				return ErrNotFound
			}
			return fmt.Errorf("lock tag_def for promote: %w", qErr)
		}

		deptID := cur.DeptID
		if in.DeptID != nil {
			deptID = strings.TrimSpace(*in.DeptID)
		}
		name := cur.Name
		if v := strings.TrimSpace(in.Name); v != "" {
			name = v
		}
		code := cur.Code
		if v := strings.TrimSpace(in.Code); v != "" {
			code = v
		}
		groupCode := cur.GroupCode
		if v := strings.TrimSpace(in.GroupCode); v != "" {
			groupCode = v
		}
		exclusive := cur.Exclusive
		if in.Exclusive != nil {
			exclusive = *in.Exclusive
		}
		color := cur.Color
		if v := strings.TrimSpace(in.Color); v != "" {
			color = v
		} else if color == "" || color == "amber" {
			color = "lime"
		}
		criteria := cur.Criteria
		if v := strings.TrimSpace(in.Criteria); v != "" {
			criteria = v
		}
		autoOptOut := cur.AutoOptOut
		if in.AutoOptOut != nil {
			autoOptOut = *in.AutoOptOut
		}
		escalateIM := cur.EscalateIM
		if in.EscalateIM != nil {
			escalateIM = *in.EscalateIM
		}

		updated, uErr := scanTagDef(tx.QueryRow(ctx, `
			UPDATE tag_defs
			SET dept_id = $3,
			    code = $4,
			    name = $5,
			    group_code = $6,
			    exclusive = $7,
			    kind = 'preset',
			    color = $8,
			    criteria = $9,
			    auto_opt_out = $10,
			    escalate_im = $11,
			    enabled = true,
			    updated_at = NOW()
			WHERE tenant_id = $1 AND id = $2
			RETURNING tenant_id, id, dept_id, code, name, group_code, exclusive,
			          kind, color, criteria, auto_opt_out, escalate_im, hit_count, enabled,
			          created_at, updated_at
		`, tid, key, deptID, code, name, groupCode, exclusive, color, criteria, autoOptOut, escalateIM))
		if uErr != nil {
			return fmt.Errorf("promote tag_def: %w", uErr)
		}
		out = updated
		return nil
	})
	return out, err
}

// MergeTagDefs merges sourceID into targetID, rewriting all historical customer entries,
// recording tag_merge timeline events, accumulating hit_count, and removing sourceID.
func (s *Store) MergeTagDefs(ctx context.Context, tenantID, sourceID, targetID, actorName string) (int, error) {
	srcID := strings.TrimSpace(sourceID)
	dstID := strings.TrimSpace(targetID)
	if srcID == "" || dstID == "" || srcID == dstID {
		return 0, fmt.Errorf("%w: distinct source_id and target_id are required", ErrInvalidArgument)
	}
	actor := strings.TrimSpace(actorName)

	var updatedCount int
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		tid := strings.TrimSpace(tenantID)
		src, sErr := scanTagDef(tx.QueryRow(ctx, `
			SELECT tenant_id, id, dept_id, code, name, group_code, exclusive,
			       kind, color, criteria, auto_opt_out, escalate_im, hit_count, enabled,
			       created_at, updated_at
			FROM tag_defs
			WHERE tenant_id = $1 AND id = $2
			FOR UPDATE
		`, tid, srcID))
		if sErr != nil {
			if errors.Is(sErr, pgx.ErrNoRows) {
				return ErrNotFound
			}
			return fmt.Errorf("lock source tag_def: %w", sErr)
		}
		dst, dErr := scanTagDef(tx.QueryRow(ctx, `
			SELECT tenant_id, id, dept_id, code, name, group_code, exclusive,
			       kind, color, criteria, auto_opt_out, escalate_im, hit_count, enabled,
			       created_at, updated_at
			FROM tag_defs
			WHERE tenant_id = $1 AND id = $2
			FOR UPDATE
		`, tid, dstID))
		if dErr != nil {
			if errors.Is(dErr, pgx.ErrNoRows) {
				return ErrNotFound
			}
			return fmt.Errorf("lock target tag_def: %w", dErr)
		}

		type entryRow struct {
			id      string
			tags    string
			locked  string
			optOut  bool
		}
		likePat := "%" + escapeLike(src.Name) + "%"
		rows, qErr := tx.Query(ctx, `
			SELECT id, tags, locked_tags::text, opt_out
			FROM entries
			WHERE tenant_id = $1 AND tags ILIKE $2 ESCAPE '\'
			FOR UPDATE
		`, tid, likePat)
		if qErr != nil {
			return fmt.Errorf("scan entries for tag merge: %w", qErr)
		}
		var candidates []entryRow
		for rows.Next() {
			var r entryRow
			if scErr := rows.Scan(&r.id, &r.tags, &r.locked, &r.optOut); scErr != nil {
				rows.Close()
				return fmt.Errorf("scan entry for tag merge: %w", scErr)
			}
			candidates = append(candidates, r)
		}
		rows.Close()
		if rErr := rows.Err(); rErr != nil {
			return fmt.Errorf("iterate entries for tag merge: %w", rErr)
		}

		for _, row := range candidates {
			curTags := ParseEntryTags(row.tags)
			if indexOfString(curTags, src.Name) < 0 {
				continue
			}
			hadDst := indexOfString(curTags, dst.Name) >= 0
			nextTags := make([]string, 0, len(curTags))
			seen := make(map[string]struct{}, len(curTags))
			for _, t := range curTags {
				val := t
				if val == src.Name {
					val = dst.Name
				}
				if _, dup := seen[val]; dup {
					continue
				}
				seen[val] = struct{}{}
				nextTags = append(nextTags, val)
			}

			curLocked := decodeStringSliceJSON(row.locked)
			nextLocked := make([]string, 0, len(curLocked))
			seenLock := make(map[string]struct{}, len(curLocked))
			for _, lt := range curLocked {
				val := lt
				if val == src.Name {
					val = dst.Name
				}
				if _, dup := seenLock[val]; dup {
					continue
				}
				seenLock[val] = struct{}{}
				nextLocked = append(nextLocked, val)
			}
			lockedJSON, lErr := encodeStringSliceJSON(nextLocked)
			if lErr != nil {
				return lErr
			}

			newOptOut := row.optOut || dst.AutoOptOut
			if _, uErr := tx.Exec(ctx, `
				UPDATE entries
				SET tags = $3,
				    locked_tags = $4::text::jsonb,
				    opt_out = $5,
				    updated_at = NOW()
				WHERE tenant_id = $1 AND id = $2
			`, tid, row.id, JoinEntryTags(nextTags), lockedJSON, newOptOut); uErr != nil {
				return fmt.Errorf("rewrite entry %s tags during merge: %w", row.id, uErr)
			}

			added := []string{}
			if !hadDst {
				added = []string{dst.Name}
			}
			addedJSON, aErr := encodeStringSliceJSON(added)
			if aErr != nil {
				return aErr
			}
			afterJSON, fErr := encodeStringSliceJSON(nextTags)
			if fErr != nil {
				return fErr
			}
			repBytes, mErr := json.Marshal([]TagReplacement{{
				Old:       src.Name,
				New:       dst.Name,
				GroupCode: dst.GroupCode,
			}})
			if mErr != nil {
				return fmt.Errorf("marshal merge replaced_tags: %w", mErr)
			}

			eventID := "tev_" + NewUUIDv7()
			reason := fmt.Sprintf("标签合并：%s -> %s", src.Name, dst.Name)
			if _, eErr := tx.Exec(ctx, `
				INSERT INTO tag_events (
					tenant_id, id, entry_id, call_id, dept_id, actor_kind, actor_name,
					added_tags, replaced_tags, removed_tags, after_tags, quote, reason
				) VALUES (
					$1, $2, $3, '', $4, 'tag_merge', $5,
					$6::text::jsonb, $7::text::jsonb, '[]'::jsonb, $8::text::jsonb, '', $9
				)
			`, tid, eventID, row.id, dst.DeptID, actor, addedJSON, string(repBytes), afterJSON, reason); eErr != nil {
				return fmt.Errorf("insert tag_merge event: %w", eErr)
			}
			updatedCount++
		}

		hitDelta := src.HitCount
		if hitDelta < int64(updatedCount) {
			hitDelta = int64(updatedCount)
		}
		if _, hErr := tx.Exec(ctx, `
			UPDATE tag_defs
			SET hit_count = hit_count + $3, updated_at = NOW()
			WHERE tenant_id = $1 AND id = $2
		`, tid, dst.ID, hitDelta); hErr != nil {
			return fmt.Errorf("accumulate target tag hit_count: %w", hErr)
		}
		if _, delErr := tx.Exec(ctx, `
			DELETE FROM tag_defs WHERE tenant_id = $1 AND id = $2
		`, tid, src.ID); delErr != nil {
			return fmt.Errorf("delete merged source tag_def: %w", delErr)
		}
		return nil
	})
	return updatedCount, err
}

// FindEntriesByTags returns customer entries matching all includeTags and none of excludeTags.
func (s *Store) FindEntriesByTags(ctx context.Context, tenantID string, includeTags, excludeTags []string, excludeOptOut bool, limit int) ([]Entry, error) {
	inc := dedupeStrings(includeTags)
	exc := dedupeStrings(excludeTags)
	if limit <= 0 {
		limit = 200
	}
	if limit > 2000 {
		limit = 2000
	}

	var list []Entry
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		matched, qErr := findEntriesByTagsTx(ctx, tx, strings.TrimSpace(tenantID), inc, exc, excludeOptOut, limit)
		if qErr != nil {
			return qErr
		}
		list = matched
		return nil
	})
	return list, err
}

func findEntriesByTagsTx(ctx context.Context, tx pgx.Tx, tid string, includeTags, excludeTags []string, excludeOptOut bool, limit int) ([]Entry, error) {
	inc := dedupeStrings(includeTags)
	exc := dedupeStrings(excludeTags)
	rows, err := tx.Query(ctx, `
		SELECT tenant_id, id, ext_id, name, phone, region, tags, locked_tags::text, attrs::text,
		       opt_out, timezone, gate_mode, COALESCE(voice_id, ''), created_at, updated_at
		FROM entries
		WHERE tenant_id = $1
		  AND (NOT $2 OR opt_out = false)
		ORDER BY updated_at DESC, id ASC
	`, tid, excludeOptOut)
	if err != nil {
		return nil, fmt.Errorf("query entries by tags: %w", err)
	}
	defer rows.Close()

	list := []Entry{}
	for rows.Next() {
		var (
			item      Entry
			lockedRaw string
			attrsRaw  string
		)
		if sErr := rows.Scan(
			&item.TenantID, &item.ID, &item.ExtID, &item.Name, &item.Phone,
			&item.Region, &item.Tags, &lockedRaw, &attrsRaw,
			&item.OptOut, &item.Timezone, &item.GateMode, &item.VoiceID, &item.CreatedAt, &item.UpdatedAt,
		); sErr != nil {
			return nil, fmt.Errorf("scan entry by tags: %w", sErr)
		}
		tagSet := make(map[string]struct{})
		for _, t := range ParseEntryTags(item.Tags) {
			tagSet[t] = struct{}{}
		}
		ok := true
		for _, req := range inc {
			if _, has := tagSet[req]; !has {
				ok = false
				break
			}
		}
		if !ok {
			continue
		}
		for _, ex := range exc {
			if _, has := tagSet[ex]; has {
				ok = false
				break
			}
		}
		if !ok {
			continue
		}
		item.LockedTags = decodeStringSliceJSON(lockedRaw)
		item.Attrs = json.RawMessage(attrsRaw)
		list = append(list, item)
		if limit > 0 && len(list) >= limit {
			break
		}
	}
	if rErr := rows.Err(); rErr != nil {
		return nil, fmt.Errorf("iterate entries by tags: %w", rErr)
	}
	return list, nil
}

func indexOfString(items []string, target string) int {
	for i, v := range items {
		if v == target {
			return i
		}
	}
	return -1
}

func stringSlicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
