package store

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

var (
	reAuditBearer = regexp.MustCompile(`(?i)\bBearer\s+[^\s"',;\]}]+`)
	reAuditDSBot  = regexp.MustCompile(`\bdsb_live_[A-Za-z0-9_-]+`)
	reAuditSK     = regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{4,}`)
)

func scrubAuditDetail(raw json.RawMessage) (string, error) {
	norm, err := normalizeJSONObject(raw)
	if err != nil {
		return "", err
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(norm), &obj); err != nil {
		return norm, nil
	}
	scrubMap(obj)
	b, err := json.Marshal(obj)
	if err != nil {
		return "", fmt.Errorf("marshal audit detail: %w", err)
	}
	return string(b), nil
}

func scrubMap(m map[string]any) {
	for k, v := range m {
		lk := strings.ToLower(k)
		if strings.Contains(lk, "key") || strings.Contains(lk, "token") ||
			strings.Contains(lk, "secret") || strings.Contains(lk, "password") ||
			strings.Contains(lk, "pwd") || lk == "authorization" {
			m[k] = "[REDACTED]"
			continue
		}
		switch tv := v.(type) {
		case string:
			s := reAuditBearer.ReplaceAllString(tv, "Bearer [REDACTED]")
			s = reAuditDSBot.ReplaceAllString(s, "dsb_live_[REDACTED]")
			s = reAuditSK.ReplaceAllString(s, "sk-[REDACTED]")
			m[k] = s
		case map[string]any:
			scrubMap(tv)
		}
	}
}

func appendAuditTx(ctx context.Context, tx pgx.Tx, tid string, in AuditEntry) error {
	actorID := strings.TrimSpace(in.ActorID)
	if actorID == "" {
		actorID = "system"
	}
	actorRole := strings.TrimSpace(in.ActorRole)
	if actorRole == "" {
		actorRole = "system"
	}
	authFactor := strings.TrimSpace(in.AuthFactor)
	if authFactor == "" {
		authFactor = "pop"
	}
	detailStr, err := scrubAuditDetail(in.Detail)
	if err != nil {
		return err
	}

	var prevHash []byte
	qErr := tx.QueryRow(ctx, `
		SELECT row_hash
		FROM audits
		WHERE tenant_id = $1
		ORDER BY id DESC
		LIMIT 1
		FOR UPDATE
	`, tid).Scan(&prevHash)
	if errors.Is(qErr, pgx.ErrNoRows) {
		prevHash = []byte{}
	} else if qErr != nil {
		return fmt.Errorf("read prev audit hash: %w", qErr)
	}
	if prevHash == nil {
		prevHash = []byte{}
	}

	var id string
	if strings.TrimSpace(in.ID) != "" {
		id = strings.TrimSpace(in.ID)
	} else if idErr := tx.QueryRow(ctx, "SELECT public.tone_id7()").Scan(&id); idErr != nil {
		return fmt.Errorf("generate audit id: %w", idErr)
	}

	h := sha256.New()
	h.Write(prevHash)
	h.Write([]byte("|"))
	h.Write([]byte(tid))
	h.Write([]byte("|"))
	h.Write([]byte(id))
	h.Write([]byte("|"))
	h.Write([]byte(actorID))
	h.Write([]byte("|"))
	h.Write([]byte(actorRole))
	h.Write([]byte("|"))
	h.Write([]byte(authFactor))
	h.Write([]byte("|"))
	h.Write([]byte(in.Action))
	h.Write([]byte("|"))
	h.Write([]byte(in.TargetKind))
	h.Write([]byte("|"))
	h.Write([]byte(in.TargetID))
	h.Write([]byte("|"))
	h.Write([]byte(detailStr))
	rowHash := h.Sum(nil)

	if _, iErr := tx.Exec(ctx, `
		INSERT INTO audits (
			tenant_id, id, actor_id, actor_role, device_id, auth_factor,
			action, target_kind, target_id, ip_addr, detail, prev_hash, row_hash
		) VALUES (
			$1, $2, $3, $4, $5, $6,
			$7, $8, $9, $10, $11::text::jsonb, $12, $13
		)
	`, tid, id, actorID, actorRole, in.DeviceID, authFactor,
		in.Action, in.TargetKind, in.TargetID, in.IPAddr, detailStr, prevHash, rowHash,
	); iErr != nil {
		return fmt.Errorf("insert audit: %w", iErr)
	}
	return nil
}

// AuthLookup locates an authentication candidate via tone_sys.sys_auth_lookup before RLS scoping.
func (s *Store) AuthLookup(ctx context.Context, tenantCodeOrID, login string) (AuthCandidate, error) {
	if s == nil || s.pool == nil {
		return AuthCandidate{}, fmt.Errorf("%w: uninitialized store", ErrInvalidArgument)
	}
	tc := strings.TrimSpace(tenantCodeOrID)
	lg := strings.TrimSpace(login)
	if tc == "" || lg == "" {
		return AuthCandidate{}, fmt.Errorf("%w: tenant and login are required", ErrInvalidArgument)
	}

	var out AuthCandidate
	err := s.pool.QueryRow(ctx, `
		SELECT tenant_id, user_id, pwd_hash, role, status, auth_ver,
		       must_change_pwd, totp_enc, locked_until, edition,
		       tenant_status, allowed_rooms, user_name
		FROM tone_sys.sys_auth_lookup($1, $2)
	`, tc, lg).Scan(
		&out.TenantID, &out.UserID, &out.PwdHash, &out.Role, &out.Status,
		&out.AuthVer, &out.MustChangePwd, &out.TOTPEnc, &out.LockedUntil,
		&out.Edition, &out.TenantStatus, &out.AllowedRooms, &out.UserName,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return AuthCandidate{}, ErrNotFound
	}
	if err != nil {
		return AuthCandidate{}, fmt.Errorf("auth lookup: %w", err)
	}
	if out.AllowedRooms == nil {
		out.AllowedRooms = []string{}
	}
	return out, nil
}

// RecordAuthFailure increments per-user failed login count and locks only user_id at 5 failures.
func (s *Store) RecordAuthFailure(ctx context.Context, tenantID, userID string, lockDur time.Duration) (int, error) {
	if s == nil || s.pool == nil {
		return 0, fmt.Errorf("%w: uninitialized store", ErrInvalidArgument)
	}
	tid := strings.TrimSpace(tenantID)
	uid := strings.TrimSpace(userID)
	if tid == "" || uid == "" {
		return 0, fmt.Errorf("%w: tenant_id and user_id are required", ErrInvalidArgument)
	}
	sec := int(lockDur.Seconds())
	if sec <= 0 {
		sec = 900
	}
	var cnt int
	if err := s.pool.QueryRow(ctx,
		`SELECT tone_sys.sys_auth_record_failure($1, $2, $3)`,
		tid, uid, sec,
	).Scan(&cnt); err != nil {
		return 0, fmt.Errorf("record auth failure: %w", err)
	}
	return cnt, nil
}

// BootstrapFirstAdmin atomically seeds the first org_admin and initial license when users table is empty.
func (s *Store) BootstrapFirstAdmin(ctx context.Context, tenantID string, admin User, lic License) error {
	tid := strings.TrimSpace(tenantID)
	if tid == "" {
		return ErrEmptyTenant
	}
	if strings.TrimSpace(admin.Login) == "" || strings.TrimSpace(admin.Name) == "" {
		return fmt.Errorf("%w: admin login and name required", ErrInvalidArgument)
	}
	if strings.TrimSpace(lic.SerialNo) == "" {
		return fmt.Errorf("%w: license serial_no required", ErrInvalidArgument)
	}

	return s.WithTx(ctx, tid, func(tx pgx.Tx) error {
		var userCnt int
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM users WHERE tenant_id = $1`, tid).Scan(&userCnt); err != nil {
			return fmt.Errorf("check bootstrap user count: %w", err)
		}
		if userCnt > 0 {
			return ErrAlreadyBootstrapped
		}

		profile := strings.TrimSpace(lic.Profile)
		if profile == "" {
			profile = "baremetal"
		}
		status := strings.TrimSpace(lic.Status)
		if status == "" {
			status = "active"
		}
		packs := lic.Packs
		if len(packs) == 0 {
			packs = []string{"default"}
		}
		maxDev := lic.MaxDevices
		if maxDev < 1 {
			maxDev = 10
		}
		maxSeats := lic.MaxSeats
		if maxSeats < 1 {
			maxSeats = 5
		}
		maxLines := lic.MaxLines
		if maxLines < 1 {
			maxLines = 30
		}
		rawBlob := lic.RawBlob
		if rawBlob == nil {
			rawBlob = []byte{}
		}
		sig := lic.SigEd25519
		if sig == nil {
			sig = []byte{}
		}
		issuedAt := lic.IssuedAt
		if issuedAt.IsZero() {
			issuedAt = time.Now().UTC()
		}
		expiresAt := lic.ExpiresAt
		if expiresAt.IsZero() {
			expiresAt = issuedAt.Add(365 * 24 * time.Hour)
		}

		var licID string
		if err := tx.QueryRow(ctx, `
			INSERT INTO licenses (
				tenant_id, serial_no, profile, tag16, max_devices, vdi_slots,
				max_seats, max_lines, packs, raw_blob, sig_ed25519,
				issued_at, expires_at, grace_until, status
			) VALUES (
				$1, $2, $3, $4, $5, $6,
				$7, $8, $9, $10, $11,
				$12, $13, $14, $15
			)
			RETURNING id
		`, tid, lic.SerialNo, profile, lic.Tag16, maxDev, lic.VDISlots,
			maxSeats, maxLines, packs, rawBlob, sig,
			issuedAt, expiresAt, lic.GraceUntil, status,
		).Scan(&licID); err != nil {
			return fmt.Errorf("bootstrap insert license: %w", err)
		}

		var adminID string
		if err := tx.QueryRow(ctx, `
			INSERT INTO users (
				tenant_id, login, email, name, pwd_hash, role,
				totp_enc, must_change_pwd, allowed_rooms, status
			) VALUES (
				$1, $2, $3, $4, $5, 'org_admin',
				$6, $7, COALESCE($8, ARRAY[]::TEXT[]), 'active'
			)
			RETURNING id
		`, tid, strings.TrimSpace(admin.Login), strings.TrimSpace(admin.Email),
			strings.TrimSpace(admin.Name), admin.PwdHash, admin.TOTPEnc,
			admin.MustChangePwd, admin.AllowedRooms,
		).Scan(&adminID); err != nil {
			return fmt.Errorf("bootstrap insert org_admin: %w", err)
		}

		return appendAuditTx(ctx, tx, tid, AuditEntry{
			ActorID:    adminID,
			ActorRole:  "org_admin",
			AuthFactor: "bootstrap_token",
			Action:     "auth.bootstrap",
			TargetKind: "tenant",
			TargetID:   tid,
			Detail:     json.RawMessage(fmt.Sprintf(`{"license_id":%q,"admin_login":%q}`, licID, admin.Login)),
		})
	})
}

// CreateUser creates a tenant user account inside RLS transaction scope.
func (s *Store) CreateUser(ctx context.Context, tenantID string, in User) (User, error) {
	login := strings.TrimSpace(in.Login)
	name := strings.TrimSpace(in.Name)
	role := strings.TrimSpace(in.Role)
	if login == "" || name == "" || role == "" {
		return User{}, fmt.Errorf("%w: login, name, and role are required", ErrInvalidArgument)
	}
	status := strings.TrimSpace(in.Status)
	if status == "" {
		status = "active"
	}
	rooms := in.AllowedRooms
	if rooms == nil {
		rooms = []string{}
	}

	var out User
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		tid := strings.TrimSpace(tenantID)
		qErr := tx.QueryRow(ctx, `
			INSERT INTO users (
				tenant_id, login, email, name, pwd_hash, role,
				totp_enc, must_change_pwd, allowed_rooms, status
			) VALUES (
				$1, $2, $3, $4, $5, $6,
				$7, $8, $9, $10
			)
			RETURNING tenant_id, id, login, email, name, pwd_hash, role, totp_enc,
			          must_change_pwd, allowed_rooms, status, auth_ver, failed_cnt,
			          locked_until, last_login_at, created_at, updated_at
		`, tid, login, strings.TrimSpace(in.Email), name, in.PwdHash, role,
			in.TOTPEnc, in.MustChangePwd, rooms, status,
		).Scan(
			&out.TenantID, &out.ID, &out.Login, &out.Email, &out.Name, &out.PwdHash,
			&out.Role, &out.TOTPEnc, &out.MustChangePwd, &out.AllowedRooms,
			&out.Status, &out.AuthVer, &out.FailedCnt, &out.LockedUntil,
			&out.LastLoginAt, &out.CreatedAt, &out.UpdatedAt,
		)
		if qErr != nil {
			return fmt.Errorf("create user: %w", qErr)
		}
		if out.AllowedRooms == nil {
			out.AllowedRooms = []string{}
		}
		return nil
	})
	return out, err
}

// UpdateUser updates user profile, role, credentials, or status, bumping auth_ver and clearing
// device refresh tokens on credential change or suspension while protecting the last active org_admin.
func (s *Store) UpdateUser(ctx context.Context, tenantID string, in UserPatch) (User, error) {
	uid := strings.TrimSpace(in.ID)
	if uid == "" {
		return User{}, fmt.Errorf("%w: user id is required", ErrInvalidArgument)
	}

	var out User
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		tid := strings.TrimSpace(tenantID)
		var cur User
		if qErr := tx.QueryRow(ctx, `
			SELECT tenant_id, id, login, email, name, pwd_hash, role, totp_enc,
			       must_change_pwd, allowed_rooms, status, auth_ver, failed_cnt,
			       locked_until, last_login_at, created_at, updated_at
			FROM users
			WHERE tenant_id = $1 AND id = $2
			FOR UPDATE
		`, tid, uid).Scan(
			&cur.TenantID, &cur.ID, &cur.Login, &cur.Email, &cur.Name, &cur.PwdHash,
			&cur.Role, &cur.TOTPEnc, &cur.MustChangePwd, &cur.AllowedRooms,
			&cur.Status, &cur.AuthVer, &cur.FailedCnt, &cur.LockedUntil,
			&cur.LastLoginAt, &cur.CreatedAt, &cur.UpdatedAt,
		); qErr != nil {
			if errors.Is(qErr, pgx.ErrNoRows) {
				return ErrNotFound
			}
			return fmt.Errorf("lock user: %w", qErr)
		}

		nextName := cur.Name
		if in.Name != nil {
			nextName = strings.TrimSpace(*in.Name)
		}
		nextEmail := cur.Email
		if in.Email != nil {
			nextEmail = strings.TrimSpace(*in.Email)
		}
		nextRole := cur.Role
		if in.Role != nil {
			nextRole = strings.TrimSpace(*in.Role)
		}
		nextStatus := cur.Status
		if in.Status != nil {
			nextStatus = strings.TrimSpace(*in.Status)
		}
		nextPwd := cur.PwdHash
		pwdChanged := false
		if in.PwdHash != nil {
			nextPwd = *in.PwdHash
			pwdChanged = true
		}
		nextTOTP := cur.TOTPEnc
		if in.TOTPEnc != nil {
			nextTOTP = in.TOTPEnc
			pwdChanged = true
		}
		nextMust := cur.MustChangePwd
		if in.MustChangePwd != nil {
			nextMust = *in.MustChangePwd
		}
		nextRooms := cur.AllowedRooms
		if in.SetRooms {
			nextRooms = in.AllowedRooms
			if nextRooms == nil {
				nextRooms = []string{}
			}
		}

		if cur.Role == "org_admin" && cur.Status == "active" &&
			(nextRole != "org_admin" || nextStatus != "active") {
			var otherAdmins int
			if cErr := tx.QueryRow(ctx, `
				SELECT COUNT(*)
				FROM users
				WHERE tenant_id = $1 AND role = 'org_admin' AND status = 'active' AND id <> $2
			`, tid, uid).Scan(&otherAdmins); cErr != nil {
				return fmt.Errorf("count remaining org_admins: %w", cErr)
			}
			if otherAdmins == 0 {
				return ErrLastOrgAdmin
			}
		}

		revokeSessions := pwdChanged || nextStatus != "active" || nextRole != cur.Role
		nextAuthVer := cur.AuthVer
		if revokeSessions {
			nextAuthVer++
		}
		nextFailed := cur.FailedCnt
		nextLocked := cur.LockedUntil
		if nextStatus == "active" && cur.Status == "locked" {
			nextFailed = 0
			nextLocked = nil
		}

		if uErr := tx.QueryRow(ctx, `
			UPDATE users
			SET name = $3,
			    email = $4,
			    role = $5,
			    status = $6,
			    pwd_hash = $7,
			    totp_enc = $8,
			    must_change_pwd = $9,
			    allowed_rooms = $10,
			    auth_ver = $11,
			    failed_cnt = $12,
			    locked_until = $13,
			    updated_at = NOW()
			WHERE tenant_id = $1 AND id = $2
			RETURNING tenant_id, id, login, email, name, pwd_hash, role, totp_enc,
			          must_change_pwd, allowed_rooms, status, auth_ver, failed_cnt,
			          locked_until, last_login_at, created_at, updated_at
		`, tid, uid, nextName, nextEmail, nextRole, nextStatus, nextPwd, nextTOTP,
			nextMust, nextRooms, nextAuthVer, nextFailed, nextLocked,
		).Scan(
			&out.TenantID, &out.ID, &out.Login, &out.Email, &out.Name, &out.PwdHash,
			&out.Role, &out.TOTPEnc, &out.MustChangePwd, &out.AllowedRooms,
			&out.Status, &out.AuthVer, &out.FailedCnt, &out.LockedUntil,
			&out.LastLoginAt, &out.CreatedAt, &out.UpdatedAt,
		); uErr != nil {
			return fmt.Errorf("update user: %w", uErr)
		}

		if revokeSessions {
			if _, dErr := tx.Exec(ctx, `
				UPDATE devices
				SET rt_sha256 = NULL,
				    active_user_id = CASE WHEN $3 <> 'active' THEN NULL ELSE active_user_id END,
				    sess_ver = sess_ver + 1,
				    updated_at = NOW()
				WHERE tenant_id = $1 AND active_user_id = $2
			`, tid, uid, nextStatus); dErr != nil {
				return fmt.Errorf("clear user device sessions: %w", dErr)
			}
		}
		if out.AllowedRooms == nil {
			out.AllowedRooms = []string{}
		}
		return nil
	})
	return out, err
}

// ListUsers retrieves tenant users filtered by role, status, and keyword.
func (s *Store) ListUsers(ctx context.Context, tenantID string, filter UserFilter) ([]User, error) {
	limit := filter.Limit
	if limit <= 0 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}
	kw := strings.TrimSpace(filter.Query)
	likePat := ""
	if kw != "" {
		likePat = "%" + escapeLike(kw) + "%"
	}

	var list []User
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, `
			SELECT tenant_id, id, login, email, name, pwd_hash, role, totp_enc,
			       must_change_pwd, allowed_rooms, status, auth_ver, failed_cnt,
			       locked_until, last_login_at, created_at, updated_at
			FROM users
			WHERE tenant_id = $1
			  AND ($2 = '' OR role = $2)
			  AND ($3 = '' OR status = $3)
			  AND ($4 = '' OR login ILIKE $4 ESCAPE '\' OR name ILIKE $4 ESCAPE '\')
			ORDER BY created_at DESC, id ASC
			LIMIT $5
		`, strings.TrimSpace(tenantID), strings.TrimSpace(filter.Role),
			strings.TrimSpace(filter.Status), likePat, limit,
		)
		if qErr != nil {
			return fmt.Errorf("list users: %w", qErr)
		}
		defer rows.Close()

		list = []User{}
		for rows.Next() {
			var u User
			if sErr := rows.Scan(
				&u.TenantID, &u.ID, &u.Login, &u.Email, &u.Name, &u.PwdHash,
				&u.Role, &u.TOTPEnc, &u.MustChangePwd, &u.AllowedRooms,
				&u.Status, &u.AuthVer, &u.FailedCnt, &u.LockedUntil,
				&u.LastLoginAt, &u.CreatedAt, &u.UpdatedAt,
			); sErr != nil {
				return fmt.Errorf("scan user: %w", sErr)
			}
			if u.AllowedRooms == nil {
				u.AllowedRooms = []string{}
			}
			list = append(list, u)
		}
		return rows.Err()
	})
	return list, err
}

// VerifyDevice inspects device status and public key via tone_sys.sys_device_verify.
func (s *Store) VerifyDevice(ctx context.Context, tenantID, deviceID string) (Device, error) {
	if s == nil || s.pool == nil {
		return Device{}, fmt.Errorf("%w: uninitialized store", ErrInvalidArgument)
	}
	tid := strings.TrimSpace(tenantID)
	did := strings.TrimSpace(deviceID)
	if tid == "" || did == "" {
		return Device{}, fmt.Errorf("%w: tenant_id and device_id required", ErrInvalidArgument)
	}

	out := Device{TenantID: tid, ID: did}
	err := s.pool.QueryRow(ctx, `
		SELECT kind, slot_key, active_user_id, pub_key, rt_sha256, sess_ver, status, fp_sha256, last_ip
		FROM tone_sys.sys_device_verify($1, $2)
	`, tid, did).Scan(
		&out.Kind, &out.SlotKey, &out.ActiveUserID, &out.PubKey,
		&out.RTSHA256, &out.SessVer, &out.Status, &out.FPSHA256, &out.LastIP,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return Device{}, ErrNotFound
	}
	if err != nil {
		return Device{}, fmt.Errorf("verify device: %w", err)
	}
	return out, nil
}

// EnrollPhysicalDevice enrolls a physical terminal inside max_devices quota, optionally replacing an idle device.
func (s *Store) EnrollPhysicalDevice(ctx context.Context, tenantID string, in DeviceEnroll) (Device, error) {
	if strings.TrimSpace(in.SlotKey) == "" || len(in.PubKey) == 0 || len(in.FPSHA256) == 0 {
		return Device{}, fmt.Errorf("%w: slot_key, pub_key, and fp_sha256 required", ErrInvalidArgument)
	}
	kind := strings.TrimSpace(in.Kind)
	if kind == "" {
		kind = "physical"
	}
	status := strings.TrimSpace(in.Status)
	if status == "" {
		status = "active"
	}

	var out Device
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		tid := strings.TrimSpace(tenantID)
		maxDev := 10000
		var licMax int
		if lErr := tx.QueryRow(ctx, `
			SELECT max_devices FROM licenses WHERE tenant_id = $1 ORDER BY created_at DESC LIMIT 1 FOR UPDATE
		`, tid).Scan(&licMax); lErr == nil {
			maxDev = licMax
		} else if !errors.Is(lErr, pgx.ErrNoRows) {
			return fmt.Errorf("read license max_devices: %w", lErr)
		}

		if repID := strings.TrimSpace(in.ReplaceDeviceID); repID != "" {
			tag, rErr := tx.Exec(ctx, `
				UPDATE devices
				SET status = 'revoked',
				    active_user_id = NULL,
				    rt_sha256 = NULL,
				    sess_ver = sess_ver + 1,
				    revoked_at = NOW(),
				    updated_at = NOW()
				WHERE tenant_id = $1 AND id = $2 AND status <> 'revoked'
			`, tid, repID)
			if rErr != nil {
				return fmt.Errorf("revoke replaced device: %w", rErr)
			}
			if tag.RowsAffected() == 0 {
				return ErrNotFound
			}
		}

		var existingID string
		exErr := tx.QueryRow(ctx, `
			SELECT id FROM devices WHERE tenant_id = $1 AND slot_key = $2 FOR UPDATE
		`, tid, strings.TrimSpace(in.SlotKey)).Scan(&existingID)
		if exErr != nil && !errors.Is(exErr, pgx.ErrNoRows) {
			return fmt.Errorf("check existing device slot: %w", exErr)
		}

		if existingID == "" && status == "active" {
			var activeCnt int
			if cErr := tx.QueryRow(ctx, `
				SELECT COUNT(*) FROM devices WHERE tenant_id = $1 AND status = 'active'
			`, tid).Scan(&activeCnt); cErr != nil {
				return fmt.Errorf("count active devices: %w", cErr)
			}
			if activeCnt >= maxDev {
				return ErrDeviceQuota
			}
		}

		qErr := tx.QueryRow(ctx, `
			INSERT INTO devices (
				tenant_id, kind, slot_key, label, os_info, pub_key, fp_sha256,
				last_ip, status, approved_by
			) VALUES (
				$1, $2, $3, $4, $5, $6, $7,
				$8, $9, $10
			)
			ON CONFLICT (tenant_id, slot_key) DO UPDATE SET
				kind = EXCLUDED.kind,
				label = EXCLUDED.label,
				os_info = EXCLUDED.os_info,
				pub_key = EXCLUDED.pub_key,
				fp_sha256 = EXCLUDED.fp_sha256,
				last_ip = EXCLUDED.last_ip,
				status = EXCLUDED.status,
				approved_by = EXCLUDED.approved_by,
				sess_ver = devices.sess_ver + 1,
				revoked_at = NULL,
				last_seen_at = NOW(),
				updated_at = NOW()
			RETURNING tenant_id, id, kind, slot_key, COALESCE(active_user_id, ''), label, os_info,
			          pub_key, fp_sha256, rt_sha256, last_ip, sess_ver, status, approved_by,
			          last_seen_at, revoked_at, created_at, updated_at
		`, tid, kind, strings.TrimSpace(in.SlotKey), in.Label, in.OSInfo,
			in.PubKey, in.FPSHA256, in.LastIP, status, in.ApprovedBy,
		).Scan(
			&out.TenantID, &out.ID, &out.Kind, &out.SlotKey, &out.ActiveUserID,
			&out.Label, &out.OSInfo, &out.PubKey, &out.FPSHA256, &out.RTSHA256,
			&out.LastIP, &out.SessVer, &out.Status, &out.ApprovedBy,
			&out.LastSeenAt, &out.RevokedAt, &out.CreatedAt, &out.UpdatedAt,
		)
		if qErr != nil {
			return fmt.Errorf("enroll device: %w", qErr)
		}

		return appendAuditTx(ctx, tx, tid, AuditEntry{
			ActorID:    in.ApprovedBy,
			ActorRole:  "org_admin",
			DeviceID:   out.ID,
			Action:     "device.enroll",
			TargetKind: "device",
			TargetID:   out.ID,
			IPAddr:     in.LastIP,
			Detail:     json.RawMessage(fmt.Sprintf(`{"kind":%q,"status":%q,"replaced":%q}`, kind, status, in.ReplaceDeviceID)),
		})
	})
	return out, err
}

// RebindVDISlot rebinds an ephemeral VDI slot via tone_sys.sys_vdi_rebind_slot, rejecting live slots with ErrVDISlotBusy.
func (s *Store) RebindVDISlot(ctx context.Context, tenantID string, in VDIRebind, isSlotLive bool) (Device, error) {
	tid := strings.TrimSpace(tenantID)
	if tid == "" {
		return Device{}, ErrEmptyTenant
	}
	if strings.TrimSpace(in.SlotKey) == "" || len(in.NewPub) == 0 || len(in.FPSHA256) == 0 {
		return Device{}, fmt.Errorf("%w: slot_key, new_pub, and fp_sha256 required", ErrInvalidArgument)
	}

	var devID string
	var sessVer int
	var status string
	err := s.WithTx(ctx, tid, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT device_id, sess_ver, status
			FROM tone_sys.sys_vdi_rebind_slot($1, $2, $3, $4, $5, $6)
		`, tid, strings.TrimSpace(in.SlotKey), in.NewPub, in.FPSHA256, in.IP, isSlotLive).Scan(
			&devID, &sessVer, &status,
		)
	})
	if err != nil {
		if strings.Contains(err.Error(), "vdi_slot_busy") {
			_ = s.AppendAudit(ctx, tid, AuditEntry{
				ActorID:    "vdi_probe",
				ActorRole:  "system",
				AuthFactor: "system_definer",
				Action:     "vdi.slot_busy_conflict",
				TargetKind: "device_slot",
				TargetID:   in.SlotKey,
				IPAddr:     in.IP,
				Detail:     json.RawMessage(fmt.Sprintf(`{"slot_key":%q,"source_ip":%q}`, in.SlotKey, in.IP)),
			})
			return Device{}, fmt.Errorf("%w: %v", ErrVDISlotBusy, err)
		}
		if strings.Contains(err.Error(), "device_quota_exceeded") {
			return Device{}, fmt.Errorf("%w: %v", ErrDeviceQuota, err)
		}
		return Device{}, fmt.Errorf("rebind vdi slot: %w", err)
	}
	return s.VerifyDevice(ctx, tid, devID)
}

// BindDeviceSession atomically binds active_user_id and refresh token hash to a device and returns new sess_ver.
func (s *Store) BindDeviceSession(ctx context.Context, tenantID, deviceID, userID string, rtSHA256 []byte, ip string) (int, error) {
	did := strings.TrimSpace(deviceID)
	uid := strings.TrimSpace(userID)
	if did == "" || uid == "" || len(rtSHA256) == 0 {
		return 0, fmt.Errorf("%w: device_id, user_id, and rt_sha256 required", ErrInvalidArgument)
	}
	var sessVer int
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		tid := strings.TrimSpace(tenantID)
		var status string
		if qErr := tx.QueryRow(ctx, `
			SELECT status FROM devices WHERE tenant_id = $1 AND id = $2 FOR UPDATE
		`, tid, did).Scan(&status); qErr != nil {
			if errors.Is(qErr, pgx.ErrNoRows) {
				return ErrNotFound
			}
			return fmt.Errorf("lock device session: %w", qErr)
		}
		if status == "revoked" {
			return ErrDeviceRevoked
		}
		if status != "active" {
			return fmt.Errorf("%w: device status %s is not active", ErrInvalidArgument, status)
		}

		if uErr := tx.QueryRow(ctx, `
			UPDATE devices
			SET active_user_id = $3,
			    rt_sha256 = $4,
			    last_ip = CASE WHEN $5 <> '' THEN $5 ELSE last_ip END,
			    sess_ver = sess_ver + 1,
			    last_seen_at = NOW(),
			    updated_at = NOW()
			WHERE tenant_id = $1 AND id = $2
			RETURNING sess_ver
		`, tid, did, uid, rtSHA256, ip).Scan(&sessVer); uErr != nil {
			return fmt.Errorf("bind device session: %w", uErr)
		}

		if _, lErr := tx.Exec(ctx, `
			UPDATE users
			SET failed_cnt = 0,
			    locked_until = NULL,
			    last_login_at = NOW(),
			    updated_at = NOW()
			WHERE tenant_id = $1 AND id = $2
		`, tid, uid); lErr != nil {
			return fmt.Errorf("update user last_login_at: %w", lErr)
		}
		return nil
	})
	return sessVer, err
}

// ClearDeviceSession clears active_user_id and rt_sha256 and increments sess_ver on lock/logout/kick.
func (s *Store) ClearDeviceSession(ctx context.Context, tenantID, deviceID string) error {
	did := strings.TrimSpace(deviceID)
	if did == "" {
		return fmt.Errorf("%w: device_id required", ErrInvalidArgument)
	}
	return s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE devices
			SET active_user_id = NULL,
			    rt_sha256 = NULL,
			    sess_ver = sess_ver + 1,
			    updated_at = NOW()
			WHERE tenant_id = $1 AND id = $2
		`, strings.TrimSpace(tenantID), did)
		if err != nil {
			return fmt.Errorf("clear device session: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// RevokeDevice marks a device revoked, clears session credentials, and records an audit event.
func (s *Store) RevokeDevice(ctx context.Context, tenantID, deviceID, actorID string) error {
	did := strings.TrimSpace(deviceID)
	if did == "" {
		return fmt.Errorf("%w: device_id required", ErrInvalidArgument)
	}
	return s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		tid := strings.TrimSpace(tenantID)
		tag, err := tx.Exec(ctx, `
			UPDATE devices
			SET status = 'revoked',
			    active_user_id = NULL,
			    rt_sha256 = NULL,
			    sess_ver = sess_ver + 1,
			    revoked_at = NOW(),
			    updated_at = NOW()
			WHERE tenant_id = $1 AND id = $2
		`, tid, did)
		if err != nil {
			return fmt.Errorf("revoke device: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return appendAuditTx(ctx, tx, tid, AuditEntry{
			ActorID:    actorID,
			ActorRole:  "org_admin",
			DeviceID:   did,
			Action:     "device.revoke",
			TargetKind: "device",
			TargetID:   did,
		})
	})
}

// ListDevices lists all devices enrolled under the tenant.
func (s *Store) ListDevices(ctx context.Context, tenantID string) ([]Device, error) {
	var list []Device
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, `
			SELECT tenant_id, id, kind, slot_key, COALESCE(active_user_id, ''), label, os_info,
			       pub_key, fp_sha256, rt_sha256, last_ip, sess_ver, status, approved_by,
			       last_seen_at, revoked_at, created_at, updated_at
			FROM devices
			WHERE tenant_id = $1
			ORDER BY last_seen_at DESC, id ASC
		`, strings.TrimSpace(tenantID))
		if qErr != nil {
			return fmt.Errorf("list devices: %w", qErr)
		}
		defer rows.Close()

		list = []Device{}
		for rows.Next() {
			var d Device
			if sErr := rows.Scan(
				&d.TenantID, &d.ID, &d.Kind, &d.SlotKey, &d.ActiveUserID,
				&d.Label, &d.OSInfo, &d.PubKey, &d.FPSHA256, &d.RTSHA256,
				&d.LastIP, &d.SessVer, &d.Status, &d.ApprovedBy,
				&d.LastSeenAt, &d.RevokedAt, &d.CreatedAt, &d.UpdatedAt,
			); sErr != nil {
				return fmt.Errorf("scan device: %w", sErr)
			}
			list = append(list, d)
		}
		return rows.Err()
	})
	return list, err
}

// UpsertLicense inserts or updates a hardware-bound license certificate row.
func (s *Store) UpsertLicense(ctx context.Context, tenantID string, in License) (License, error) {
	if strings.TrimSpace(in.SerialNo) == "" {
		return License{}, fmt.Errorf("%w: serial_no required", ErrInvalidArgument)
	}
	profile := strings.TrimSpace(in.Profile)
	if profile == "" {
		profile = "baremetal"
	}
	status := strings.TrimSpace(in.Status)
	if status == "" {
		status = "active"
	}
	packs := in.Packs
	if len(packs) == 0 {
		packs = []string{"default"}
	}
	rawBlob := in.RawBlob
	if rawBlob == nil {
		rawBlob = []byte{}
	}
	sig := in.SigEd25519
	if sig == nil {
		sig = []byte{}
	}
	maxDev := in.MaxDevices
	if maxDev < 1 {
		maxDev = 10
	}
	maxSeats := in.MaxSeats
	if maxSeats < 1 {
		maxSeats = 5
	}
	maxLines := in.MaxLines
	if maxLines < 1 {
		maxLines = 30
	}

	var out License
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		tid := strings.TrimSpace(tenantID)
		qErr := tx.QueryRow(ctx, `
			INSERT INTO licenses (
				tenant_id, serial_no, profile, tag16, max_devices, vdi_slots,
				max_seats, max_lines, packs, raw_blob, sig_ed25519,
				issued_at, expires_at, grace_until, status
			) VALUES (
				$1, $2, $3, $4, $5, $6,
				$7, $8, $9, $10, $11,
				$12, $13, $14, $15
			)
			ON CONFLICT (serial_no) DO UPDATE SET
				profile = EXCLUDED.profile,
				tag16 = EXCLUDED.tag16,
				max_devices = EXCLUDED.max_devices,
				vdi_slots = EXCLUDED.vdi_slots,
				max_seats = EXCLUDED.max_seats,
				max_lines = EXCLUDED.max_lines,
				packs = EXCLUDED.packs,
				raw_blob = EXCLUDED.raw_blob,
				sig_ed25519 = EXCLUDED.sig_ed25519,
				issued_at = EXCLUDED.issued_at,
				expires_at = EXCLUDED.expires_at,
				grace_until = EXCLUDED.grace_until,
				status = EXCLUDED.status,
				updated_at = NOW()
			RETURNING tenant_id, id, serial_no, profile, tag16, max_devices, vdi_slots,
			          max_seats, max_lines, packs, raw_blob, sig_ed25519,
			          issued_at, expires_at, grace_until, max_seen_at, clock_skew, status,
			          created_at, updated_at
		`, tid, strings.TrimSpace(in.SerialNo), profile, in.Tag16, maxDev, in.VDISlots,
			maxSeats, maxLines, packs, rawBlob, sig,
			in.IssuedAt, in.ExpiresAt, in.GraceUntil, status,
		).Scan(
			&out.TenantID, &out.ID, &out.SerialNo, &out.Profile, &out.Tag16,
			&out.MaxDevices, &out.VDISlots, &out.MaxSeats, &out.MaxLines,
			&out.Packs, &out.RawBlob, &out.SigEd25519, &out.IssuedAt,
			&out.ExpiresAt, &out.GraceUntil, &out.MaxSeenAt, &out.ClockSkew,
			&out.Status, &out.CreatedAt, &out.UpdatedAt,
		)
		if qErr != nil {
			return fmt.Errorf("upsert license: %w", qErr)
		}
		return nil
	})
	return out, err
}

// SyncLicenseClock runs ClampClock monotonic validation via tone_sys.sys_sync_license.
func (s *Store) SyncLicenseClock(ctx context.Context, tenantID string, wallNow time.Time, monoDeltaMS int64) (ClockSyncResult, error) {
	tid := strings.TrimSpace(tenantID)
	if tid == "" {
		return ClockSyncResult{}, ErrEmptyTenant
	}
	var out ClockSyncResult
	err := s.WithTx(ctx, tid, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT status, clock_skew, clock_poison_rejected, grace_until, expires_at, max_seen_at
			FROM tone_sys.sys_sync_license($1, $2, $3)
		`, tid, wallNow.UTC(), monoDeltaMS).Scan(
			&out.Status, &out.ClockSkew, &out.ClockPoisonRejected,
			&out.GraceUntil, &out.ExpiresAt, &out.MaxSeenAt,
		)
	})
	if err != nil {
		return ClockSyncResult{}, fmt.Errorf("sync license clock: %w", err)
	}
	return out, nil
}

// AcquireCallLease atomically reserves reserveMicros under row lock on tenants.
func (s *Store) AcquireCallLease(ctx context.Context, tenantID, callID string, reserveMicros int64, emergencyExemption bool) (LeaseReceipt, error) {
	if strings.TrimSpace(callID) == "" || reserveMicros < 0 {
		return LeaseReceipt{}, fmt.Errorf("%w: valid call_id and non-negative reserve_micros required", ErrInvalidArgument)
	}
	var out LeaseReceipt
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		tid := strings.TrimSpace(tenantID)
		var bal, frozen, credit, used, capMicros int64
		if qErr := tx.QueryRow(ctx, `
			SELECT balance_micros, frozen_micros, credit_micros, monthly_used_micros, monthly_cap_micros
			FROM tenants
			WHERE tenant_id = $1
			FOR UPDATE
		`, tid).Scan(&bal, &frozen, &credit, &used, &capMicros); qErr != nil {
			if errors.Is(qErr, pgx.ErrNoRows) {
				return ErrNotFound
			}
			return fmt.Errorf("lock tenant balance: %w", qErr)
		}

		if !emergencyExemption {
			if capMicros > 0 && used+reserveMicros > capMicros {
				return ErrInsufficientFunds
			}
			if bal+credit-frozen < reserveMicros {
				return ErrInsufficientFunds
			}
		}

		newCredit := credit
		if emergencyExemption && bal+newCredit-frozen < reserveMicros {
			newCredit = frozen + reserveMicros - bal
		}
		if uErr := tx.QueryRow(ctx, `
			UPDATE tenants
			SET frozen_micros = frozen_micros + $2,
			    credit_micros = $3,
			    updated_at = NOW()
			WHERE tenant_id = $1
			RETURNING balance_micros, frozen_micros
		`, tid, reserveMicros, newCredit).Scan(&out.BalanceMicros, &out.FrozenMicros); uErr != nil {
			return fmt.Errorf("freeze tenant micros: %w", uErr)
		}

		if _, cErr := tx.Exec(ctx, `
			UPDATE calls
			SET reserved_micros = reserved_micros + $3,
			    lease_id = CASE WHEN lease_id = '' THEN $2 ELSE lease_id END,
			    lease_renewed_at = NOW()
			WHERE tenant_id = $1 AND id = $2
		`, tid, callID, reserveMicros); cErr != nil {
			return fmt.Errorf("record call reserved_micros: %w", cErr)
		}
		out.TenantID = tid
		out.CallID = callID
		out.ReservedMicros = reserveMicros
		return nil
	})
	return out, err
}

// RenewCallLease increments the reserved micro-balance for an active call under row lock.
func (s *Store) RenewCallLease(ctx context.Context, tenantID, callID string, addMicros int64, emergencyExemption bool) error {
	_, err := s.AcquireCallLease(ctx, tenantID, callID, addMicros, emergencyExemption)
	return err
}

// SettleCallLease settles actualMicros against the call's reservedMicros and tenant frozen_micros.
func (s *Store) SettleCallLease(ctx context.Context, tenantID, callID string, actualMicros int64) error {
	if strings.TrimSpace(callID) == "" || actualMicros < 0 {
		return fmt.Errorf("%w: valid call_id and non-negative actual_micros required", ErrInvalidArgument)
	}
	return s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		tid := strings.TrimSpace(tenantID)
		var bal, frozen, credit int64
		if qErr := tx.QueryRow(ctx, `
			SELECT balance_micros, frozen_micros, credit_micros
			FROM tenants
			WHERE tenant_id = $1
			FOR UPDATE
		`, tid).Scan(&bal, &frozen, &credit); qErr != nil {
			return fmt.Errorf("lock tenant settle: %w", qErr)
		}

		var reserved int64
		if cErr := tx.QueryRow(ctx, `
			SELECT reserved_micros
			FROM calls
			WHERE tenant_id = $1 AND id = $2
			FOR UPDATE
		`, tid, callID).Scan(&reserved); cErr != nil {
			if errors.Is(cErr, pgx.ErrNoRows) {
				return ErrNotFound
			}
			return fmt.Errorf("lock call settle: %w", cErr)
		}

		nextFrozen := frozen - reserved
		if nextFrozen < 0 {
			nextFrozen = 0
		}
		nextBal := bal - actualMicros
		nextCredit := credit
		if nextBal+nextCredit < nextFrozen {
			nextCredit = nextFrozen - nextBal
		}

		if _, tErr := tx.Exec(ctx, `
			UPDATE tenants
			SET balance_micros = $2,
			    frozen_micros = $3,
			    credit_micros = $4,
			    monthly_used_micros = monthly_used_micros + $5,
			    updated_at = NOW()
			WHERE tenant_id = $1
		`, tid, nextBal, nextFrozen, nextCredit, actualMicros); tErr != nil {
			return fmt.Errorf("settle tenant micros: %w", tErr)
		}

		if _, uErr := tx.Exec(ctx, `
			UPDATE calls
			SET reserved_micros = 0,
			    cost_micros = cost_micros + $3
			WHERE tenant_id = $1 AND id = $2
		`, tid, callID, actualMicros); uErr != nil {
			return fmt.Errorf("settle call cost: %w", uErr)
		}
		return nil
	})
}

// AppendAudit writes a hash-chained, scrubbed audit record inside tenant RLS scope.
func (s *Store) AppendAudit(ctx context.Context, tenantID string, in AuditEntry) error {
	if strings.TrimSpace(in.Action) == "" || strings.TrimSpace(in.TargetKind) == "" {
		return fmt.Errorf("%w: audit action and target_kind required", ErrInvalidArgument)
	}
	return s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		return appendAuditTx(ctx, tx, strings.TrimSpace(tenantID), in)
	})
}

// ListAudits queries immutable hash-chained audit logs within the tenant.
func (s *Store) ListAudits(ctx context.Context, tenantID string, filter AuditFilter) ([]AuditEntry, error) {
	limit := filter.Limit
	if limit <= 0 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}
	offset := filter.Offset
	if offset < 0 {
		offset = 0
	}
	var list []AuditEntry
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, `
			SELECT tenant_id, id, actor_id, actor_role, device_id, auth_factor,
			       action, target_kind, target_id, ip_addr, detail::text,
			       prev_hash, row_hash, created_at
			FROM audits
			WHERE tenant_id = $1
			  AND ($2 = '' OR action = $2)
			  AND ($3 = '' OR actor_id = $3)
			ORDER BY id DESC
			LIMIT $4 OFFSET $5
		`, strings.TrimSpace(tenantID), strings.TrimSpace(filter.Action),
			strings.TrimSpace(filter.ActorID), limit, offset,
		)
		if qErr != nil {
			return fmt.Errorf("list audits: %w", qErr)
		}
		defer rows.Close()

		list = []AuditEntry{}
		for rows.Next() {
			var (
				a         AuditEntry
				detailRaw string
			)
			if sErr := rows.Scan(
				&a.TenantID, &a.ID, &a.ActorID, &a.ActorRole, &a.DeviceID, &a.AuthFactor,
				&a.Action, &a.TargetKind, &a.TargetID, &a.IPAddr, &detailRaw,
				&a.PrevHash, &a.RowHash, &a.CreatedAt,
			); sErr != nil {
				return fmt.Errorf("scan audit: %w", sErr)
			}
			a.Detail = json.RawMessage(detailRaw)
			list = append(list, a)
		}
		return rows.Err()
	})
	return list, err
}

// EnsureMonthlyPartitions creates t-1..t+monthsAhead co-located monthly partitions and RLS policies.
func (s *Store) EnsureMonthlyPartitions(ctx context.Context, monthsAhead int) error {
	if s == nil || s.pool == nil {
		return fmt.Errorf("%w: uninitialized store", ErrInvalidArgument)
	}
	var created int
	if err := s.pool.QueryRow(ctx,
		`SELECT tone_sys.sys_ensure_monthly_partitions($1)`,
		monthsAhead,
	).Scan(&created); err != nil {
		return fmt.Errorf("ensure monthly partitions: %w", err)
	}
	return nil
}

// ComputeWMTag32 deterministically derives the 32-bit call watermark tag from tenant_id and call_id.
func ComputeWMTag32(tenantID, callID string) int32 {
	sum := sha256.Sum256([]byte(strings.TrimSpace(tenantID) + "|" + strings.TrimSpace(callID)))
	return int32(binary.BigEndian.Uint32(sum[0:4]))
}

// GetTenant returns the single tenant row within its RLS scope.
func (s *Store) GetTenant(ctx context.Context, tenantID string) (Tenant, error) {
	var out Tenant
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		var metaStr, cfgStr string
		qErr := tx.QueryRow(ctx, `
			SELECT tenant_id, COALESCE(code, ''), name, edition, tier, status, group_id, meta::text,
			       balance_micros, frozen_micros, credit_micros, monthly_used_micros, monthly_cap_micros,
			       kb_space_id, dek_wrap, auth_ver, auth_cfg::text,
			       sip_mode, model_mode, allow_global_fallback, cred_epoch,
			       created_at, updated_at
			FROM tenants
			WHERE tenant_id = $1
		`, strings.TrimSpace(tenantID)).Scan(
			&out.TenantID, &out.Code, &out.Name, &out.Edition, &out.Tier, &out.Status,
			&out.GroupID, &metaStr, &out.BalanceMicros, &out.FrozenMicros, &out.CreditMicros,
			&out.MonthlyUsedMicros, &out.MonthlyCapMicros, &out.KBSpaceID, &out.DEKWrap,
			&out.AuthVer, &cfgStr,
			&out.SIPMode, &out.ModelMode, &out.AllowGlobalFallback, &out.CredEpoch,
			&out.CreatedAt, &out.UpdatedAt,
		)
		if errors.Is(qErr, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if qErr != nil {
			return fmt.Errorf("get tenant: %w", qErr)
		}
		out.Meta = json.RawMessage(metaStr)
		out.AuthCfg = json.RawMessage(cfgStr)
		return nil
	})
	return out, err
}

// TopupTenant adds positive micro-units to balance_micros under row lock.
func (s *Store) TopupTenant(ctx context.Context, tenantID string, addMicros int64) (Tenant, error) {
	if addMicros <= 0 {
		return Tenant{}, fmt.Errorf("%w: topup add_micros must be > 0", ErrInvalidArgument)
	}
	if err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE tenants
			SET balance_micros = balance_micros + $2,
			    updated_at = NOW()
			WHERE tenant_id = $1
		`, strings.TrimSpace(tenantID), addMicros)
		if err != nil {
			return fmt.Errorf("topup tenant: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return nil
	}); err != nil {
		return Tenant{}, err
	}
	return s.GetTenant(ctx, tenantID)
}

// ProvisionTenant creates a tenant and initial org_admin via tone_sys.sys_provision_tenant.
func (s *Store) ProvisionTenant(ctx context.Context, actorID string, in Tenant, adminLogin, adminName, adminPwdHash string) (string, error) {
	if s == nil || s.pool == nil {
		return "", fmt.Errorf("%w: uninitialized store", ErrInvalidArgument)
	}
	tid := strings.TrimSpace(in.TenantID)
	if tid == "" || strings.TrimSpace(in.Name) == "" {
		return "", fmt.Errorf("%w: tenant_id and name required", ErrInvalidArgument)
	}
	edition := strings.TrimSpace(in.Edition)
	if edition == "" {
		edition = "cloud"
	}
	tier := strings.TrimSpace(in.Tier)
	if tier == "" {
		tier = "standard"
	}
	var outTID string
	if err := s.pool.QueryRow(ctx, `
		SELECT tone_sys.sys_provision_tenant($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
	`, actorID, tid, strings.TrimSpace(in.Code), strings.TrimSpace(in.Name),
		edition, tier, in.KBSpaceID, in.DEKWrap, adminLogin, adminName, adminPwdHash,
	).Scan(&outTID); err != nil {
		return "", fmt.Errorf("provision tenant: %w", err)
	}
	return outTID, nil
}

// SuspendTenant suspends targetTID and increments auth_ver/sess_ver via tone_sys.sys_ops_suspend_tenant.
func (s *Store) SuspendTenant(ctx context.Context, actorID, targetTID, reason string) error {
	if s == nil || s.pool == nil {
		return fmt.Errorf("%w: uninitialized store", ErrInvalidArgument)
	}
	if _, err := s.pool.Exec(ctx,
		`SELECT tone_sys.sys_ops_suspend_tenant($1, $2, $3)`,
		actorID, strings.TrimSpace(targetTID), reason,
	); err != nil {
		return fmt.Errorf("suspend tenant: %w", err)
	}
	return nil
}

// GetCall fetches a single call within tenant RLS scope using partition-pruned UUIDv7 lookup
// first, falling back to (tenant_id, ext_call_id, id DESC) when key is non-UUID or not found by id.
func (s *Store) GetCall(ctx context.Context, tenantID, callID string) (Call, error) {
	key := strings.TrimSpace(callID)
	if key == "" {
		return Call{}, ErrNotFound
	}
	var out Call
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		tid := strings.TrimSpace(tenantID)
		scanCall := func(query string, args ...any) error {
			var metaRaw, protRaw, sealRaw string
			qErr := tx.QueryRow(ctx, query, args...).Scan(
				&out.TenantID, &out.ID, &out.ExtCallID, &out.BatchID, &out.RouteID, &out.TrunkID, &out.EntryID,
				&out.DeptID, &out.QueueKey, &out.Priority,
				&out.Direction, &out.Caller, &out.Callee, &out.Status, &out.Resolution, &out.GuardHits,
				&out.AITurns, &out.CustTurns, &out.Summary,
				&out.StartedAt, &out.AnsweredAt, &out.EndedAt, &out.DurationSec,
				&out.WAVPath, &out.SealHash, &out.HangupCause, &metaRaw,
				&out.WMTag32, &out.GateState, &protRaw, &out.LeaseID, &out.ReservedMicros, &out.CostMicros, &out.SealBits, &sealRaw,
				&out.CreatedAt,
			)
			if qErr != nil {
				return qErr
			}
			out.Meta = json.RawMessage(metaRaw)
			out.ProtectedMeta = json.RawMessage(protRaw)
			out.SealManifest = json.RawMessage(sealRaw)
			return nil
		}

		const selectCols = `
			SELECT tenant_id, id, ext_call_id, batch_id, COALESCE(route_id, ''), COALESCE(trunk_id, ''), COALESCE(entry_id, ''),
			       dept_id, queue_key, priority,
			       direction, caller, callee, status, resolution, guard_hits, ai_turns, cust_turns, summary,
			       started_at, answered_at, ended_at, duration_sec,
			       wav_path, seal_hash, hangup_cause, meta::text,
			       wm_tag32, gate_state, protected_meta::text, lease_id, reserved_micros, cost_micros, seal_bits, seal_manifest::text,
			       created_at
			FROM calls
		`

		if IsUUIDv7(key) {
			qErr := scanCall(selectCols+` WHERE tenant_id = $1 AND id = $2`, tid, key)
			if qErr == nil {
				return nil
			}
			if !errors.Is(qErr, pgx.ErrNoRows) {
				return fmt.Errorf("get call by id: %w", qErr)
			}
		} else {
			qErr := scanCall(selectCols+` WHERE tenant_id = $1 AND id = $2`, tid, key)
			if qErr == nil {
				return nil
			}
			if !errors.Is(qErr, pgx.ErrNoRows) {
				return fmt.Errorf("get call by legacy id: %w", qErr)
			}
		}

		qErr := scanCall(selectCols+` WHERE tenant_id = $1 AND ext_call_id = $2 ORDER BY id DESC LIMIT 1`, tid, key)
		if errors.Is(qErr, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if qErr != nil {
			return fmt.Errorf("get call by ext_call_id: %w", qErr)
		}
		return nil
	})
	return out, err
}

// FindCallsByWMTag finds calls matching a 32-bit watermark tag within a tenant.
func (s *Store) FindCallsByWMTag(ctx context.Context, tenantID string, wmTag32 int32) ([]Call, error) {
	var list []Call
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, `
			SELECT tenant_id, id, COALESCE(route_id, ''), COALESCE(trunk_id, ''), COALESCE(entry_id, ''),
			       dept_id, queue_key, priority,
			       direction, caller, callee, status, started_at, answered_at, ended_at,
			       duration_sec, wav_path, seal_hash, hangup_cause, meta::text,
			       wm_tag32, gate_state, protected_meta::text, lease_id, reserved_micros, cost_micros, seal_bits, seal_manifest::text,
			       created_at
			FROM calls
			WHERE tenant_id = $1 AND wm_tag32 = $2
			ORDER BY created_at DESC
			LIMIT 20
		`, strings.TrimSpace(tenantID), wmTag32)
		if qErr != nil {
			return fmt.Errorf("find calls by wm_tag32: %w", qErr)
		}
		defer rows.Close()
		list = []Call{}
		for rows.Next() {
			var (
				item    Call
				metaRaw string
				protRaw string
				sealRaw string
			)
			if sErr := rows.Scan(
				&item.TenantID, &item.ID, &item.RouteID, &item.TrunkID, &item.EntryID,
				&item.DeptID, &item.QueueKey, &item.Priority,
				&item.Direction, &item.Caller, &item.Callee, &item.Status,
				&item.StartedAt, &item.AnsweredAt, &item.EndedAt, &item.DurationSec,
				&item.WAVPath, &item.SealHash, &item.HangupCause, &metaRaw,
				&item.WMTag32, &item.GateState, &protRaw, &item.LeaseID, &item.ReservedMicros, &item.CostMicros, &item.SealBits, &sealRaw,
				&item.CreatedAt,
			); sErr != nil {
				return sErr
			}
			item.Meta = json.RawMessage(metaRaw)
			item.ProtectedMeta = json.RawMessage(protRaw)
			item.SealManifest = json.RawMessage(sealRaw)
			list = append(list, item)
		}
		return rows.Err()
	})
	return list, err
}

// UpdateCallSeal updates call status, duration, wav_path, seal_hash, and seal_manifest.
func (s *Store) UpdateCallSeal(ctx context.Context, tenantID, callID, status, wavPath, sealHash string, durationSec int, sealBits int64, manifest json.RawMessage) error {
	manJSON, err := normalizeJSONObject(manifest)
	if err != nil {
		return err
	}
	return s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		tag, qErr := tx.Exec(ctx, `
			UPDATE calls
			SET status = CASE WHEN $3 <> '' THEN $3 ELSE status END,
			    wav_path = CASE WHEN $4 <> '' THEN $4 ELSE wav_path END,
			    seal_hash = CASE WHEN $5 <> '' THEN $5 ELSE seal_hash END,
			    duration_sec = CASE WHEN $6 > 0 THEN $6 ELSE duration_sec END,
			    seal_bits = CASE WHEN $7 <> 0 THEN $7 ELSE seal_bits END,
			    seal_manifest = $8::text::jsonb
			WHERE tenant_id = $1 AND id = $2
		`, strings.TrimSpace(tenantID), strings.TrimSpace(callID), status, wavPath, sealHash, durationSec, sealBits, manJSON)
		if qErr != nil {
			return fmt.Errorf("update call seal: %w", qErr)
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// UnlockCallGate verifies a right-channel (channel=1) utterance and marks calls.gate_state='verified'.
func (s *Store) UnlockCallGate(ctx context.Context, tenantID, callID string, utteranceSeq int, actorID string) error {
	if utteranceSeq < 0 {
		return fmt.Errorf("%w: negative utterance_seq", ErrLeftChannelEvidence)
	}
	return s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		tid := strings.TrimSpace(tenantID)
		var ch int16
		uErr := tx.QueryRow(ctx, `
			SELECT channel FROM utterances WHERE tenant_id = $1 AND call_id = $2 AND seq = $3
		`, tid, strings.TrimSpace(callID), utteranceSeq).Scan(&ch)
		if errors.Is(uErr, pgx.ErrNoRows) || (uErr == nil && ch != 1) {
			return ErrLeftChannelEvidence
		}
		if uErr != nil {
			return fmt.Errorf("verify gate utterance: %w", uErr)
		}

		tag, cErr := tx.Exec(ctx, `
			UPDATE calls SET gate_state = 'verified' WHERE tenant_id = $1 AND id = $2
		`, tid, strings.TrimSpace(callID))
		if cErr != nil {
			return fmt.Errorf("unlock call gate: %w", cErr)
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return appendAuditTx(ctx, tx, tid, AuditEntry{
			ActorID:    actorID,
			ActorRole:  "agent",
			Action:     "call.gate_unlock",
			TargetKind: "call",
			TargetID:   callID,
			Detail:     json.RawMessage(fmt.Sprintf(`{"utterance_seq":%d}`, utteranceSeq)),
		})
	})
}

// ListUtterances lists transcript turns for a call ordered by seq ASC.
func (s *Store) ListUtterances(ctx context.Context, tenantID, callID string) ([]Utterance, error) {
	var list []Utterance
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, `
			SELECT tenant_id, call_id, seq, channel, kind, start_ms, end_ms, text, confidence::float8, audio_hash, speaker, interrupted, created_at
			FROM utterances
			WHERE tenant_id = $1 AND call_id = $2
			ORDER BY seq ASC
		`, strings.TrimSpace(tenantID), strings.TrimSpace(callID))
		if qErr != nil {
			return fmt.Errorf("list utterances: %w", qErr)
		}
		defer rows.Close()
		list = []Utterance{}
		for rows.Next() {
			var u Utterance
			if sErr := rows.Scan(
				&u.TenantID, &u.CallID, &u.Seq, &u.Channel, &u.Kind, &u.StartMS, &u.EndMS,
				&u.Text, &u.Confidence, &u.AudioHash, &u.Speaker, &u.Interrupted, &u.CreatedAt,
			); sErr != nil {
				return sErr
			}
			list = append(list, u)
		}
		return rows.Err()
	})
	return list, err
}

// ListRecords lists structured extraction records for a call.
func (s *Store) ListRecords(ctx context.Context, tenantID, callID string) ([]Record, error) {
	var list []Record
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, `
			SELECT tenant_id, id, call_id, schema_id, COALESCE(entry_id, ''), data::text, evidence::text, status, intent, created_at, updated_at
			FROM records
			WHERE tenant_id = $1 AND ($2 = '' OR call_id = $2)
			ORDER BY created_at DESC
		`, strings.TrimSpace(tenantID), strings.TrimSpace(callID))
		if qErr != nil {
			return fmt.Errorf("list records: %w", qErr)
		}
		defer rows.Close()
		list = []Record{}
		for rows.Next() {
			var (
				r              Record
				dataRaw, evRaw string
			)
			if sErr := rows.Scan(
				&r.TenantID, &r.ID, &r.CallID, &r.SchemaID, &r.EntryID, &dataRaw, &evRaw, &r.Status, &r.Intent, &r.CreatedAt, &r.UpdatedAt,
			); sErr != nil {
				return sErr
			}
			r.Data = json.RawMessage(dataRaw)
			if uErr := json.Unmarshal([]byte(evRaw), &r.Evidence); uErr != nil {
				return uErr
			}
			list = append(list, r)
		}
		return rows.Err()
	})
	return list, err
}

// ListBriefs lists post-call/pre-call briefs filtered by level.
func (s *Store) ListBriefs(ctx context.Context, tenantID, level string) ([]Brief, error) {
	var list []Brief
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, `
			SELECT tenant_id, id, call_id, COALESCE(entry_id, ''), record_id, dept_id, kind, title, summary, level,
			       tags::text, group_id, status, outcome_tag, latest_note, notes_log::text,
			       remind_at, remind_fired_at, auto_callback,
			       COALESCE(claimed_by, ''), claimed_until, resolved_at, created_at, updated_at
			FROM briefs
			WHERE tenant_id = $1 AND ($2 = '' OR level = $2)
			ORDER BY created_at DESC
			LIMIT 200
		`, strings.TrimSpace(tenantID), strings.TrimSpace(level))
		if qErr != nil {
			return fmt.Errorf("list briefs: %w", qErr)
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

// ClaimBrief claims an unresolved brief with an optimistic lease window.
func (s *Store) ClaimBrief(ctx context.Context, tenantID, briefID, agentID string, ttl time.Duration) (Brief, error) {
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	var out Brief
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		var tagsRaw string
		qErr := tx.QueryRow(ctx, `
			UPDATE briefs
			SET claimed_by = $3,
			    claimed_until = NOW() + ($4::bigint * INTERVAL '1 millisecond')
			WHERE tenant_id = $1 AND id = $2
			  AND resolved_at IS NULL
			  AND (claimed_by IS NULL OR claimed_by = '' OR claimed_by = $3 OR claimed_until < NOW())
			RETURNING tenant_id, id, call_id, COALESCE(entry_id, ''), dept_id, kind, title, summary, level,
			          tags::text, group_id, COALESCE(claimed_by, ''), claimed_until, resolved_at, created_at
		`, strings.TrimSpace(tenantID), strings.TrimSpace(briefID), strings.TrimSpace(agentID), ttl.Milliseconds()).Scan(
			&out.TenantID, &out.ID, &out.CallID, &out.EntryID, &out.DeptID, &out.Kind, &out.Title, &out.Summary,
			&out.Level, &tagsRaw, &out.GroupID, &out.ClaimedBy, &out.ClaimedUntil, &out.ResolvedAt, &out.CreatedAt,
		)
		if errors.Is(qErr, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if qErr != nil {
			return fmt.Errorf("claim brief: %w", qErr)
		}
		parsed, uErr := unmarshalStringSlice(tagsRaw)
		if uErr != nil {
			return uErr
		}
		out.Tags = parsed
		return nil
	})
	return out, err
}

// ListGuards lists configured guard rules within a tenant.
func (s *Store) ListGuards(ctx context.Context, tenantID string) ([]Guard, error) {
	var list []Guard
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, `
			SELECT tenant_id, id, code, phrases::text, pattern, action, reply, transfer_to, enabled, phase, aliases::text, created_at, updated_at
			FROM guards WHERE tenant_id = $1 ORDER BY code ASC
		`, strings.TrimSpace(tenantID))
		if qErr != nil {
			return fmt.Errorf("list guards: %w", qErr)
		}
		defer rows.Close()
		list = []Guard{}
		for rows.Next() {
			var g Guard
			var pRaw, aRaw string
			if sErr := rows.Scan(
				&g.TenantID, &g.ID, &g.Code, &pRaw, &g.Pattern, &g.Action, &g.Reply, &g.TransferTo,
				&g.Enabled, &g.Phase, &aRaw, &g.CreatedAt, &g.UpdatedAt,
			); sErr != nil {
				return sErr
			}
			var uErr error
			if g.Phrases, uErr = unmarshalStringSlice(pRaw); uErr != nil {
				return uErr
			}
			if g.Aliases, uErr = unmarshalStringSlice(aRaw); uErr != nil {
				return uErr
			}
			list = append(list, g)
		}
		return rows.Err()
	})
	return list, err
}

// ListRoutes lists configured call routes within a tenant.
func (s *Store) ListRoutes(ctx context.Context, tenantID string) ([]Route, error) {
	var list []Route
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, `
			SELECT tenant_id, id, code, name, direction, did,
			       COALESCE(trunk_id, ''), dept_id, COALESCE(speech_id, ''), COALESCE(schema_id, ''), COALESCE(voice_id, ''),
			       kb_id, group_id, greeting, system_prompt, soothing_text, auto_extract,
			       enabled, did_verified, daily_limit, cooldown_until, max_retries, retry_delay_sec, created_at, updated_at
			FROM routes WHERE tenant_id = $1 ORDER BY code ASC
		`, strings.TrimSpace(tenantID))
		if qErr != nil {
			return fmt.Errorf("list routes: %w", qErr)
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
				return sErr
			}
			list = append(list, r)
		}
		return rows.Err()
	})
	return list, err
}

// ListTrunks lists SIP trunks within a tenant using write-only public projections (no secret_enc).
func (s *Store) ListTrunks(ctx context.Context, tenantID string) ([]Trunk, error) {
	var list []Trunk
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, `
			SELECT tenant_id, id, name, mode, host, port, transport, callers::text,
			       region, cps_limit, max_lines, inbound_resv, retry_cap_24h, null_cool_sec, quiet_hours::text,
			       enabled, COALESCE(auth_user, ''),
			       (secret_enc IS NOT NULL AND octet_length(secret_enc) > 0) AS has_secret,
			       secret_hint, managed_by,
			       probe_status, probe_rtt_ms, probe_detail, probe_at,
			       reg_source_addr, reg_contact_uri, reg_user_agent, last_reg_at, reg_expires_at,
			       config_rev, created_at, updated_at
			FROM trunks WHERE tenant_id = $1 ORDER BY name ASC
		`, strings.TrimSpace(tenantID))
		if qErr != nil {
			return fmt.Errorf("list trunks: %w", qErr)
		}
		defer rows.Close()
		list = []Trunk{}
		for rows.Next() {
			t, sErr := scanTrunkPublic(rows)
			if sErr != nil {
				return sErr
			}
			list = append(list, t)
		}
		return rows.Err()
	})
	return list, err
}

// ListSchemas lists extraction schemas within a tenant.
func (s *Store) ListSchemas(ctx context.Context, tenantID string) ([]Schema, error) {
	var list []Schema
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, `
			SELECT tenant_id, id, code, title, version, spec::text, need_evidence, review_sig, created_at, updated_at
			FROM schemas WHERE tenant_id = $1 ORDER BY code ASC, version DESC
		`, strings.TrimSpace(tenantID))
		if qErr != nil {
			return fmt.Errorf("list schemas: %w", qErr)
		}
		defer rows.Close()
		list = []Schema{}
		for rows.Next() {
			var sc Schema
			var specRaw string
			if sErr := rows.Scan(
				&sc.TenantID, &sc.ID, &sc.Code, &sc.Title, &sc.Version, &specRaw,
				&sc.NeedEvidence, &sc.ReviewSig, &sc.CreatedAt, &sc.UpdatedAt,
			); sErr != nil {
				return sErr
			}
			sc.Spec = json.RawMessage(specRaw)
			list = append(list, sc)
		}
		return rows.Err()
	})
	return list, err
}

// ListVoices lists enrolled voices within a tenant.
func (s *Store) ListVoices(ctx context.Context, tenantID string) ([]Voice, error) {
	var list []Voice
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, `
			SELECT `+voiceSelectCols+`
			FROM voices WHERE tenant_id = $1 ORDER BY created_at DESC
		`, strings.TrimSpace(tenantID))
		if qErr != nil {
			return fmt.Errorf("list voices: %w", qErr)
		}
		defer rows.Close()
		list = []Voice{}
		for rows.Next() {
			v, sErr := scanVoice(rows)
			if sErr != nil {
				return sErr
			}
			list = append(list, v)
		}
		return rows.Err()
	})
	return list, err
}

// ListResources lists schedulable resources within a tenant.
func (s *Store) ListResources(ctx context.Context, tenantID string) ([]Resource, error) {
	var list []Resource
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, `
			SELECT tenant_id, id, COALESCE(parent_id, ''), kind, code, name, capacity, meta::text, active, created_at, updated_at
			FROM resources WHERE tenant_id = $1 ORDER BY code ASC
		`, strings.TrimSpace(tenantID))
		if qErr != nil {
			return fmt.Errorf("list resources: %w", qErr)
		}
		defer rows.Close()
		list = []Resource{}
		for rows.Next() {
			var r Resource
			var mRaw string
			if sErr := rows.Scan(
				&r.TenantID, &r.ID, &r.ParentID, &r.Kind, &r.Code, &r.Name, &r.Capacity, &mRaw,
				&r.Active, &r.CreatedAt, &r.UpdatedAt,
			); sErr != nil {
				return sErr
			}
			r.Meta = json.RawMessage(mRaw)
			list = append(list, r)
		}
		return rows.Err()
	})
	return list, err
}

// LeaseOutboxBatch claims pending/expired outbox items across active tenants via tone_sys.sys_lease_outbox_batch.
func (s *Store) LeaseOutboxBatch(ctx context.Context, limit int, leaseDur time.Duration) ([]OutboxItem, error) {
	if s == nil || s.pool == nil {
		return nil, fmt.Errorf("%w: uninitialized store", ErrInvalidArgument)
	}
	if limit <= 0 {
		limit = 20
	}
	if leaseDur <= 0 {
		leaseDur = 30 * time.Second
	}
	rows, err := s.pool.Query(ctx, `
		SELECT tenant_id, id, topic, group_id, dedup_key, payload::text,
		       status, attempts, next_at, last_err, created_at, updated_at
		FROM tone_sys.sys_lease_outbox_batch($1, $2)
	`, limit, leaseDur.Milliseconds())
	if err != nil {
		return nil, fmt.Errorf("lease outbox batch: %w", err)
	}
	defer rows.Close()
	out := []OutboxItem{}
	for rows.Next() {
		var (
			it         OutboxItem
			payloadRaw string
		)
		if sErr := rows.Scan(
			&it.TenantID, &it.ID, &it.Topic, &it.GroupID, &it.DedupKey, &payloadRaw,
			&it.Status, &it.Attempts, &it.NextAt, &it.LastErr, &it.CreatedAt, &it.UpdatedAt,
		); sErr != nil {
			return nil, sErr
		}
		it.Payload = json.RawMessage(payloadRaw)
		out = append(out, it)
	}
	return out, rows.Err()
}

// ReapExpiredLeases releases stale frozen micros via tone_sys.sys_billing_reap_expired_leases.
func (s *Store) ReapExpiredLeases(ctx context.Context, staleSec int) (int, error) {
	if s == nil || s.pool == nil {
		return 0, fmt.Errorf("%w: uninitialized store", ErrInvalidArgument)
	}
	var reaped int
	if err := s.pool.QueryRow(ctx,
		`SELECT tone_sys.sys_billing_reap_expired_leases($1)`,
		staleSec,
	).Scan(&reaped); err != nil {
		return 0, fmt.Errorf("reap expired leases: %w", err)
	}
	return reaped, nil
}

// CountUsers returns the number of users in the given tenant scope (0 triggers bootstrap flow).
func (s *Store) CountUsers(ctx context.Context, tenantID string) (int, error) {
	var cnt int
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT COUNT(*) FROM users WHERE tenant_id = $1`, strings.TrimSpace(tenantID)).Scan(&cnt)
	})
	return cnt, err
}

// GetLatestLicense returns the newest license row for tenantID.
func (s *Store) GetLatestLicense(ctx context.Context, tenantID string) (License, error) {
	var out License
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		qErr := tx.QueryRow(ctx, `
			SELECT tenant_id, id, serial_no, profile, tag16, max_devices, vdi_slots,
			       max_seats, max_lines, packs, raw_blob, sig_ed25519,
			       issued_at, expires_at, grace_until, max_seen_at, clock_skew, status,
			       created_at, updated_at
			FROM licenses
			WHERE tenant_id = $1
			ORDER BY created_at DESC
			LIMIT 1
		`, strings.TrimSpace(tenantID)).Scan(
			&out.TenantID, &out.ID, &out.SerialNo, &out.Profile, &out.Tag16,
			&out.MaxDevices, &out.VDISlots, &out.MaxSeats, &out.MaxLines,
			&out.Packs, &out.RawBlob, &out.SigEd25519, &out.IssuedAt,
			&out.ExpiresAt, &out.GraceUntil, &out.MaxSeenAt, &out.ClockSkew,
			&out.Status, &out.CreatedAt, &out.UpdatedAt,
		)
		if errors.Is(qErr, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return qErr
	})
	return out, err
}

// ResolveBrief marks a brief resolved by agentID.
func (s *Store) ResolveBrief(ctx context.Context, tenantID, briefID, agentID string) error {
	return s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE briefs
			SET resolved_at = NOW(),
			    claimed_by = CASE WHEN COALESCE(claimed_by, '') = '' THEN $3 ELSE claimed_by END
			WHERE tenant_id = $1 AND id = $2
		`, strings.TrimSpace(tenantID), strings.TrimSpace(briefID), strings.TrimSpace(agentID))
		if err != nil {
			return fmt.Errorf("resolve brief: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// SetRouteCooldown updates or clears routes.cooldown_until.
func (s *Store) SetRouteCooldown(ctx context.Context, tenantID, routeID string, until *time.Time) error {
	return s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE routes
			SET cooldown_until = $3,
			    updated_at = NOW()
			WHERE tenant_id = $1 AND id = $2
		`, strings.TrimSpace(tenantID), strings.TrimSpace(routeID), until)
		if err != nil {
			return fmt.Errorf("set route cooldown: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// SignSchemaReview sets schemas.review_sig for compliance approval.
func (s *Store) SignSchemaReview(ctx context.Context, tenantID, schemaID, sig string) error {
	return s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE schemas
			SET review_sig = $3,
			    updated_at = NOW()
			WHERE tenant_id = $1 AND id = $2
		`, strings.TrimSpace(tenantID), strings.TrimSpace(schemaID), sig)
		if err != nil {
			return fmt.Errorf("sign schema review: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// ResolveInboundDID resolves an inbound DID across tenants via tone_sys.sys_resolve_inbound_did.
func (s *Store) ResolveInboundDID(ctx context.Context, did string) (Route, error) {
	if s == nil || s.pool == nil {
		return Route{}, fmt.Errorf("%w: uninitialized store", ErrInvalidArgument)
	}
	var out Route
	err := s.pool.QueryRow(ctx, `
		SELECT tenant_id, route_id, trunk_id, speech_id, schema_id, voice_id, kb_id, group_id, greeting
		FROM tone_sys.sys_resolve_inbound_did($1)
	`, strings.TrimSpace(did)).Scan(
		&out.TenantID, &out.ID, &out.TrunkID, &out.SpeechID, &out.SchemaID,
		&out.VoiceID, &out.KBID, &out.GroupID, &out.Greeting,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return Route{}, ErrNotFound
	}
	if err != nil {
		return Route{}, fmt.Errorf("resolve inbound did: %w", err)
	}
	out.DID = strings.TrimSpace(did)
	out.Direction = "inbound"
	out.Enabled = true
	return out, nil
}


