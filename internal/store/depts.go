package store

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// ErrDeptInUse is returned when attempting to delete a department still bound to enabled routes.
var ErrDeptInUse = errors.New("store: dept in use")

// DeptInUseError carries the bound route names for HTTP 409 Chinese conflict responses.
type DeptInUseError struct {
	DeptID string
	Routes []string
}

func (e *DeptInUseError) Error() string {
	if len(e.Routes) == 0 {
		return "该部门仍绑定启用中的号码路由，请先解除路由绑定后再删除"
	}
	return fmt.Sprintf("该部门仍绑定启用中的号码路由（%s），请先解除路由绑定后再删除", strings.Join(e.Routes, "、"))
}

func (e *DeptInUseError) Unwrap() error {
	return ErrDeptInUse
}

type deptScanner interface {
	Scan(dest ...any) error
}

const deptSelectCols = `
	tenant_id, id, code, name, seat_name, seat_role, persona, greeting,
	dialect_mode, hotwords::text, voice_id, ambient_kind, ambient_db,
	kb_id, group_id, im_policy, max_inbound, max_outbound, priority,
	enabled, created_at, updated_at
`

func scanDept(sc deptScanner) (Dept, error) {
	var (
		d      Dept
		hwRaw  string
	)
	if err := sc.Scan(
		&d.TenantID, &d.ID, &d.Code, &d.Name, &d.SeatName, &d.SeatRole, &d.Persona, &d.Greeting,
		&d.DialectMode, &hwRaw, &d.VoiceID, &d.AmbientKind, &d.AmbientDB,
		&d.KBID, &d.GroupID, &d.IMPolicy, &d.MaxInbound, &d.MaxOutbound, &d.Priority,
		&d.Enabled, &d.CreatedAt, &d.UpdatedAt,
	); err != nil {
		return Dept{}, err
	}
	hw, err := unmarshalStringSlice(hwRaw)
	if err != nil {
		return Dept{}, fmt.Errorf("unmarshal dept hotwords: %w", err)
	}
	d.Hotwords = hw
	return d, nil
}

func normalizeDeptInput(in Dept) (Dept, string, error) {
	code := strings.TrimSpace(in.Code)
	name := strings.TrimSpace(in.Name)
	if code == "" || name == "" {
		return Dept{}, "", fmt.Errorf("%w: dept code and name are required", ErrInvalidArgument)
	}
	out := in
	out.Code = code
	out.Name = name
	out.ID = strings.TrimSpace(in.ID)
	out.SeatName = strings.TrimSpace(in.SeatName)
	if out.SeatName == "" {
		out.SeatName = "值班专员"
	}
	out.SeatRole = strings.TrimSpace(in.SeatRole)
	if out.SeatRole == "" {
		out.SeatRole = "接待专员"
	}
	out.DialectMode = strings.TrimSpace(in.DialectMode)
	if out.DialectMode == "" {
		out.DialectMode = "mandarin_clear"
	}
	switch out.DialectMode {
	case "mandarin_clear", "match_dialect", "escalate_heavy":
	default:
		return Dept{}, "", fmt.Errorf("%w: invalid dialect_mode %q", ErrInvalidArgument, out.DialectMode)
	}

	out.AmbientKind = strings.TrimSpace(in.AmbientKind)
	if out.AmbientKind == "" {
		out.AmbientKind = "office_desk"
	}
	switch out.AmbientKind {
	case "none", "hall_soft", "office_desk", "room_warm":
	default:
		return Dept{}, "", fmt.Errorf("%w: invalid ambient_kind %q", ErrInvalidArgument, out.AmbientKind)
	}

	if out.AmbientDB == 0 {
		out.AmbientDB = -40
	}
	if out.AmbientDB < -56 || out.AmbientDB > -24 {
		return Dept{}, "", fmt.Errorf("%w: ambient_db must be between -56 and -24", ErrInvalidArgument)
	}

	out.IMPolicy = strings.TrimSpace(in.IMPolicy)
	if out.IMPolicy == "" {
		out.IMPolicy = "actionable"
	}
	switch out.IMPolicy {
	case "off", "urgent_only", "actionable", "all":
	default:
		return Dept{}, "", fmt.Errorf("%w: invalid im_policy %q", ErrInvalidArgument, out.IMPolicy)
	}

	if out.MaxInbound < 0 || out.MaxOutbound < 0 {
		return Dept{}, "", fmt.Errorf("%w: max_inbound and max_outbound must be >= 0", ErrInvalidArgument)
	}
	if out.Priority == 0 {
		out.Priority = 10
	}
	if out.Priority < 1 || out.Priority > 100 {
		return Dept{}, "", fmt.Errorf("%w: priority must be between 1 and 100", ErrInvalidArgument)
	}

	out.VoiceID = strings.TrimSpace(in.VoiceID)
	out.KBID = strings.TrimSpace(in.KBID)
	out.GroupID = strings.TrimSpace(in.GroupID)

	hwJSON, err := marshalStringSlice(in.Hotwords)
	if err != nil {
		return Dept{}, "", err
	}
	return out, hwJSON, nil
}

// UpsertDept creates or updates a department profile under tenant RLS.
func (s *Store) UpsertDept(ctx context.Context, tenantID string, in Dept) (Dept, error) {
	norm, hwJSON, err := normalizeDeptInput(in)
	if err != nil {
		return Dept{}, err
	}

	var out Dept
	err = s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		tid := strings.TrimSpace(tenantID)
		if norm.ID != "" {
			var exists bool
			if eErr := tx.QueryRow(ctx, `
				SELECT EXISTS(SELECT 1 FROM public.depts WHERE tenant_id = $1 AND id = $2)
			`, tid, norm.ID).Scan(&exists); eErr != nil {
				return fmt.Errorf("check dept existence: %w", eErr)
			}
			if exists {
				row := tx.QueryRow(ctx, `
					UPDATE public.depts
					SET code = $3,
					    name = $4,
					    seat_name = $5,
					    seat_role = $6,
					    persona = $7,
					    greeting = $8,
					    dialect_mode = $9,
					    hotwords = $10::text::jsonb,
					    voice_id = $11,
					    ambient_kind = $12,
					    ambient_db = $13,
					    kb_id = $14,
					    group_id = $15,
					    im_policy = $16,
					    max_inbound = $17,
					    max_outbound = $18,
					    priority = $19,
					    enabled = $20,
					    updated_at = NOW()
					WHERE tenant_id = $1 AND id = $2
					RETURNING `+deptSelectCols,
					tid, norm.ID, norm.Code, norm.Name, norm.SeatName, norm.SeatRole, norm.Persona, norm.Greeting,
					norm.DialectMode, hwJSON, norm.VoiceID, norm.AmbientKind, norm.AmbientDB,
					norm.KBID, norm.GroupID, norm.IMPolicy, norm.MaxInbound, norm.MaxOutbound, norm.Priority,
					norm.Enabled,
				)
				var sErr error
				out, sErr = scanDept(row)
				if sErr != nil {
					return fmt.Errorf("update dept: %w", sErr)
				}
				return nil
			}
		}

		id := norm.ID
		if id == "" {
			if norm.Code == "default" {
				id = "dpt_default"
			} else {
				id = "dpt_" + NewUUIDv7()
			}
		}

		row := tx.QueryRow(ctx, `
			INSERT INTO public.depts (
				tenant_id, id, code, name, seat_name, seat_role, persona, greeting,
				dialect_mode, hotwords, voice_id, ambient_kind, ambient_db,
				kb_id, group_id, im_policy, max_inbound, max_outbound, priority, enabled
			) VALUES (
				$1, $2, $3, $4, $5, $6, $7, $8,
				$9, $10::text::jsonb, $11, $12, $13,
				$14, $15, $16, $17, $18, $19, $20
			)
			ON CONFLICT (tenant_id, code) DO UPDATE SET
				name = EXCLUDED.name,
				seat_name = EXCLUDED.seat_name,
				seat_role = EXCLUDED.seat_role,
				persona = EXCLUDED.persona,
				greeting = EXCLUDED.greeting,
				dialect_mode = EXCLUDED.dialect_mode,
				hotwords = EXCLUDED.hotwords,
				voice_id = EXCLUDED.voice_id,
				ambient_kind = EXCLUDED.ambient_kind,
				ambient_db = EXCLUDED.ambient_db,
				kb_id = EXCLUDED.kb_id,
				group_id = EXCLUDED.group_id,
				im_policy = EXCLUDED.im_policy,
				max_inbound = EXCLUDED.max_inbound,
				max_outbound = EXCLUDED.max_outbound,
				priority = EXCLUDED.priority,
				enabled = EXCLUDED.enabled,
				updated_at = NOW()
			RETURNING `+deptSelectCols,
			tid, id, norm.Code, norm.Name, norm.SeatName, norm.SeatRole, norm.Persona, norm.Greeting,
			norm.DialectMode, hwJSON, norm.VoiceID, norm.AmbientKind, norm.AmbientDB,
			norm.KBID, norm.GroupID, norm.IMPolicy, norm.MaxInbound, norm.MaxOutbound, norm.Priority, norm.Enabled,
		)
		var sErr error
		out, sErr = scanDept(row)
		if sErr != nil {
			return fmt.Errorf("upsert dept: %w", sErr)
		}
		return nil
	})
	return out, err
}

// GetDept returns a single department by ID or code under tenant RLS.
func (s *Store) GetDept(ctx context.Context, tenantID, idOrCode string) (Dept, error) {
	key := strings.TrimSpace(idOrCode)
	if key == "" {
		return Dept{}, ErrNotFound
	}
	var out Dept
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `
			SELECT `+deptSelectCols+`
			FROM public.depts
			WHERE tenant_id = $1 AND (id = $2 OR code = $2)
			LIMIT 1
		`, strings.TrimSpace(tenantID), key)
		var sErr error
		out, sErr = scanDept(row)
		if errors.Is(sErr, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if sErr != nil {
			return fmt.Errorf("get dept: %w", sErr)
		}
		return nil
	})
	return out, err
}

// ListDepts returns all departments for a tenant ordered by priority DESC, code ASC.
func (s *Store) ListDepts(ctx context.Context, tenantID string) ([]Dept, error) {
	var list []Dept
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, `
			SELECT `+deptSelectCols+`
			FROM public.depts
			WHERE tenant_id = $1
			ORDER BY priority DESC, code ASC
		`, strings.TrimSpace(tenantID))
		if qErr != nil {
			return fmt.Errorf("list depts: %w", qErr)
		}
		defer rows.Close()

		list = []Dept{}
		for rows.Next() {
			d, sErr := scanDept(rows)
			if sErr != nil {
				return fmt.Errorf("scan dept: %w", sErr)
			}
			list = append(list, d)
		}
		return rows.Err()
	})
	return list, err
}

// DeleteDept removes a department if no enabled routes reference it.
// Returns *DeptInUseError (wrapping ErrDeptInUse) when bound to enabled routes.
func (s *Store) DeleteDept(ctx context.Context, tenantID, idOrCode string) error {
	key := strings.TrimSpace(idOrCode)
	if key == "" {
		return fmt.Errorf("%w: dept id is required", ErrInvalidArgument)
	}
	return s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		tid := strings.TrimSpace(tenantID)
		var deptID, deptCode string
		qErr := tx.QueryRow(ctx, `
			SELECT id, code
			FROM public.depts
			WHERE tenant_id = $1 AND (id = $2 OR code = $2)
			FOR UPDATE
		`, tid, key).Scan(&deptID, &deptCode)
		if errors.Is(qErr, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if qErr != nil {
			return fmt.Errorf("lock dept for delete: %w", qErr)
		}

		rows, rErr := tx.Query(ctx, `
			SELECT name
			FROM public.routes
			WHERE tenant_id = $1
			  AND enabled = true
			  AND (dept_id = $2 OR dept_id = $3)
			ORDER BY code ASC
		`, tid, deptID, deptCode)
		if rErr != nil {
			return fmt.Errorf("check routes bound to dept: %w", rErr)
		}
		var bound []string
		for rows.Next() {
			var rName string
			if sErr := rows.Scan(&rName); sErr != nil {
				rows.Close()
				return fmt.Errorf("scan bound route: %w", sErr)
			}
			bound = append(bound, rName)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()

		if len(bound) > 0 {
			return &DeptInUseError{DeptID: deptID, Routes: bound}
		}
		if deptCode == "default" {
			return fmt.Errorf("%w: 默认总台部门不可删除", ErrInvalidArgument)
		}

		tag, dErr := tx.Exec(ctx, `
			DELETE FROM public.depts
			WHERE tenant_id = $1 AND id = $2
		`, tid, deptID)
		if dErr != nil {
			return fmt.Errorf("delete dept: %w", dErr)
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// EnsureDefaultDept idempotently creates or retrieves the tenant's built-in 'default' department.
func (s *Store) EnsureDefaultDept(ctx context.Context, tenantID string) (Dept, error) {
	var out Dept
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		tid := strings.TrimSpace(tenantID)
		if _, iErr := tx.Exec(ctx, `
			INSERT INTO public.depts (
				tenant_id, id, code, name, seat_name, seat_role,
				dialect_mode, hotwords, ambient_kind, ambient_db,
				im_policy, max_inbound, max_outbound, priority, enabled
			) VALUES (
				$1, 'dpt_default', 'default', '默认总台', '值班专员', '接待专员',
				'mandarin_clear', '[]'::jsonb, 'office_desk', -40,
				'actionable', 0, 8, 10, true
			)
			ON CONFLICT (tenant_id, code) DO NOTHING
		`, tid); iErr != nil {
			return fmt.Errorf("ensure default dept insert: %w", iErr)
		}

		row := tx.QueryRow(ctx, `
			SELECT `+deptSelectCols+`
			FROM public.depts
			WHERE tenant_id = $1 AND code = 'default'
			LIMIT 1
		`, tid)
		var sErr error
		out, sErr = scanDept(row)
		if sErr != nil {
			return fmt.Errorf("ensure default dept select: %w", sErr)
		}
		return nil
	})
	return out, err
}
