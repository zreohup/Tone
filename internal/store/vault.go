package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	CredEpochNotifyChannel    = "tone_cred_epoch"
	TrunkChangedNotifyChannel = "tone_trunk_changed"
)

// EnsureDEKWrap atomically claims tenants.dek_wrap if unset, returning the winning wrapped DEK.
func (s *Store) EnsureDEKWrap(ctx context.Context, tenantID string, candidate []byte) ([]byte, bool, error) {
	if len(candidate) == 0 {
		return nil, false, fmt.Errorf("%w: empty candidate dek_wrap", ErrInvalidArgument)
	}
	var (
		effective []byte
		created   bool
	)
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		tid := strings.TrimSpace(tenantID)
		tag, uErr := tx.Exec(ctx, `
			UPDATE tenants
			SET dek_wrap = $2,
			    updated_at = NOW()
			WHERE tenant_id = $1
			  AND (dek_wrap IS NULL OR octet_length(dek_wrap) = 0)
		`, tid, candidate)
		if uErr != nil {
			return fmt.Errorf("claim tenant dek_wrap: %w", uErr)
		}
		if tag.RowsAffected() > 0 {
			effective = append([]byte(nil), candidate...)
			created = true
			return nil
		}

		var existing []byte
		qErr := tx.QueryRow(ctx, `
			SELECT dek_wrap
			FROM tenants
			WHERE tenant_id = $1
		`, tid).Scan(&existing)
		if errors.Is(qErr, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if qErr != nil {
			return fmt.Errorf("read existing tenant dek_wrap: %w", qErr)
		}
		effective = existing
		created = false
		return nil
	})
	return effective, created, err
}

// GetTenantDEKWrap reads the wrapped DEK for tenantID under RLS scope.
func (s *Store) GetTenantDEKWrap(ctx context.Context, tenantID string) ([]byte, error) {
	var dek []byte
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		qErr := tx.QueryRow(ctx, `
			SELECT dek_wrap
			FROM tenants
			WHERE tenant_id = $1
		`, strings.TrimSpace(tenantID)).Scan(&dek)
		if errors.Is(qErr, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if qErr != nil {
			return fmt.Errorf("get tenant dek_wrap: %w", qErr)
		}
		return nil
	})
	return dek, err
}

// ListTenantsWithDEKWrap returns all tenants (including 'local' and 'ops') that have a non-empty dek_wrap.
// It discovers business tenants via tone_sys.sys_ops_list_tenants and reads each tenant's dek_wrap under RLS.
func (s *Store) ListTenantsWithDEKWrap(ctx context.Context) ([]TenantDEKRow, error) {
	if s == nil || s.pool == nil {
		return nil, fmt.Errorf("%w: uninitialized store", ErrInvalidArgument)
	}
	listed, err := s.OpsListTenants(ctx)
	if err != nil {
		return nil, fmt.Errorf("list tenants for dek_wrap: %w", err)
	}

	seen := make(map[string]struct{}, len(listed)+2)
	ids := make([]string, 0, len(listed)+2)
	addID := func(tid string) {
		tid = strings.TrimSpace(tid)
		if tid == "" {
			return
		}
		if _, ok := seen[tid]; ok {
			return
		}
		seen[tid] = struct{}{}
		ids = append(ids, tid)
	}
	for _, t := range listed {
		addID(t.TenantID)
	}
	addID("local")
	addID("ops")

	out := make([]TenantDEKRow, 0, len(ids))
	for _, tid := range ids {
		dek, gErr := s.GetTenantDEKWrap(ctx, tid)
		if errors.Is(gErr, ErrNotFound) {
			continue
		}
		if gErr != nil {
			return nil, fmt.Errorf("read dek_wrap for tenant %s: %w", tid, gErr)
		}
		if len(dek) == 0 {
			continue
		}
		out = append(out, TenantDEKRow{
			TenantID: tid,
			DEKWrap:  dek,
		})
	}
	return out, nil
}

// UpdateTenantDEKWrapCAS atomically replaces a tenant's wrapped DEK if the stored bytes match oldWrap.
func (s *Store) UpdateTenantDEKWrapCAS(ctx context.Context, tenantID string, oldWrap, newWrap []byte) (bool, error) {
	tid := strings.TrimSpace(tenantID)
	if tid == "" {
		return false, ErrEmptyTenant
	}
	if len(oldWrap) == 0 || len(newWrap) == 0 {
		return false, fmt.Errorf("%w: oldWrap and newWrap must be non-empty", ErrInvalidArgument)
	}
	var updated bool
	err := s.WithTx(ctx, tid, func(tx pgx.Tx) error {
		tag, uErr := tx.Exec(ctx, `
			UPDATE tenants
			SET dek_wrap = $3,
			    updated_at = NOW()
			WHERE tenant_id = $1
			  AND dek_wrap = $2
		`, tid, oldWrap, newWrap)
		if uErr != nil {
			return fmt.Errorf("cas update tenant dek_wrap: %w", uErr)
		}
		updated = tag.RowsAffected() > 0
		return nil
	})
	return updated, err
}

func isOpsCaller(role string) bool {
	return strings.TrimSpace(role) == "super_admin"
}

func bumpCredEpochTx(ctx context.Context, tx pgx.Tx, tid string) error {
	if _, err := tx.Exec(ctx, `
		UPDATE tenants
		SET cred_epoch = cred_epoch + 1,
		    updated_at = NOW()
		WHERE tenant_id = $1
	`, tid); err != nil {
		return fmt.Errorf("bump tenant cred_epoch: %w", err)
	}
	if _, err := tx.Exec(ctx, "SELECT pg_notify($1, $2)", CredEpochNotifyChannel, tid); err != nil {
		return fmt.Errorf("notify cred_epoch: %w", err)
	}
	return nil
}

type credScanner interface {
	Scan(dest ...any) error
}

func scanProviderCredPublic(sc credScanner) (ProviderCred, error) {
	var (
		c        ProviderCred
		extraRaw string
	)
	if err := sc.Scan(
		&c.TenantID, &c.ID, &c.Category, &c.Protocol, &c.Name, &c.BaseURL, &c.ModelName,
		&c.AuthScheme, &c.AuthHeader, &extraRaw, &c.HasSecret, &c.SecretHint, &c.EncVer,
		&c.ManagedBy, &c.Priority, &c.IsDefault, &c.Enabled,
		&c.ProbeStatus, &c.ProbeRTTMS, &c.ProbeDetail, &c.ProbeAt,
		&c.CreatedAt, &c.UpdatedAt,
	); err != nil {
		return ProviderCred{}, err
	}
	c.ExtraCfg = json.RawMessage(extraRaw)
	return c, nil
}

// UpsertProviderCred creates or updates an encrypted provider credential while enforcing
// ops_managed locks, partial unique defaults, and write-only return projections.
func (s *Store) UpsertProviderCred(ctx context.Context, tenantID string, in ProviderCred, callerRole string) (ProviderCred, error) {
	cat := strings.TrimSpace(in.Category)
	proto := strings.TrimSpace(in.Protocol)
	name := strings.TrimSpace(in.Name)
	baseURL := strings.TrimSpace(in.BaseURL)
	if cat == "" || proto == "" || name == "" || baseURL == "" {
		return ProviderCred{}, fmt.Errorf("%w: category, protocol, name, and base_url are required", ErrInvalidArgument)
	}
	authScheme := strings.TrimSpace(in.AuthScheme)
	if authScheme == "" {
		authScheme = "bearer"
	}
	authHeader := strings.TrimSpace(in.AuthHeader)
	if authHeader == "" {
		authHeader = "Authorization"
	}
	managedBy := strings.TrimSpace(in.ManagedBy)
	if managedBy == "" {
		if isOpsCaller(callerRole) {
			managedBy = "ops"
		} else {
			managedBy = "tenant"
		}
	}
	if !isOpsCaller(callerRole) && managedBy == "ops" {
		return ProviderCred{}, ErrOpsManagedLocked
	}
	priority := in.Priority
	if priority < 1 {
		priority = 1
	}
	if priority > 20 {
		priority = 20
	}
	encVer := in.EncVer
	if encVer <= 0 {
		encVer = 1
	}
	extraJSON, err := normalizeJSONObject(in.ExtraCfg)
	if err != nil {
		return ProviderCred{}, err
	}
	credID := strings.TrimSpace(in.ID)
	if credID == "" {
		credID = "prc_" + NewUUIDv7()
	}

	var out ProviderCred
	err = s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		tid := strings.TrimSpace(tenantID)
		if !isOpsCaller(callerRole) {
			var modelMode string
			if mErr := tx.QueryRow(ctx, `SELECT model_mode FROM tenants WHERE tenant_id = $1`, tid).Scan(&modelMode); mErr != nil {
				if errors.Is(mErr, pgx.ErrNoRows) {
					return ErrNotFound
				}
				return fmt.Errorf("read tenant model_mode: %w", mErr)
			}
			if modelMode == "ops_managed" {
				return ErrOpsManagedLocked
			}
		}

		var (
			existingManagedBy string
			existingSecret    []byte
			existingHint      string
		)
		exErr := tx.QueryRow(ctx, `
			SELECT managed_by, secret_enc, secret_hint
			FROM provider_creds
			WHERE tenant_id = $1 AND id = $2
			FOR UPDATE
		`, tid, credID).Scan(&existingManagedBy, &existingSecret, &existingHint)
		if exErr == nil {
			if !isOpsCaller(callerRole) && existingManagedBy == "ops" {
				return ErrOpsManagedLocked
			}
			managedBy = existingManagedBy
		} else if !errors.Is(exErr, pgx.ErrNoRows) {
			return fmt.Errorf("lock provider_cred: %w", exErr)
		}

		secretEnc := in.SecretEnc
		secretHint := in.SecretHint
		if authScheme == "none" {
			secretEnc = nil
			secretHint = ""
		} else if len(secretEnc) == 0 {
			secretEnc = existingSecret
			if secretHint == "" {
				secretHint = existingHint
			}
		}

		if in.IsDefault && in.Enabled {
			if _, cErr := tx.Exec(ctx, `
				UPDATE provider_creds
				SET is_default = false, updated_at = NOW()
				WHERE tenant_id = $1
				  AND category = $2
				  AND managed_by = $3
				  AND id <> $4
				  AND is_default = true
				  AND enabled = true
			`, tid, cat, managedBy, credID); cErr != nil {
				return fmt.Errorf("clear previous default provider_cred: %w", cErr)
			}
		}

		row := tx.QueryRow(ctx, `
			INSERT INTO provider_creds (
				tenant_id, id, category, protocol, name, base_url, model_name,
				auth_scheme, auth_header, extra_cfg, secret_enc, secret_hint, enc_ver,
				managed_by, priority, is_default, enabled
			) VALUES (
				$1, $2, $3, $4, $5, $6, $7,
				$8, $9, $10::text::jsonb, $11, $12, $13,
				$14, $15, $16, $17
			)
			ON CONFLICT (tenant_id, id) DO UPDATE SET
				category = EXCLUDED.category,
				protocol = EXCLUDED.protocol,
				name = EXCLUDED.name,
				base_url = EXCLUDED.base_url,
				model_name = EXCLUDED.model_name,
				auth_scheme = EXCLUDED.auth_scheme,
				auth_header = EXCLUDED.auth_header,
				extra_cfg = EXCLUDED.extra_cfg,
				secret_enc = EXCLUDED.secret_enc,
				secret_hint = EXCLUDED.secret_hint,
				enc_ver = EXCLUDED.enc_ver,
				priority = EXCLUDED.priority,
				is_default = EXCLUDED.is_default,
				enabled = EXCLUDED.enabled,
				updated_at = NOW()
			RETURNING tenant_id, id, category, protocol, name, base_url, model_name,
			          auth_scheme, auth_header, extra_cfg::text,
			          (secret_enc IS NOT NULL AND octet_length(secret_enc) > 0) AS has_secret,
			          secret_hint, enc_ver, managed_by, priority, is_default, enabled,
			          probe_status, probe_rtt_ms, probe_detail, probe_at,
			          created_at, updated_at
		`, tid, credID, cat, proto, name, baseURL, strings.TrimSpace(in.ModelName),
			authScheme, authHeader, extraJSON, secretEnc, secretHint, encVer,
			managedBy, priority, in.IsDefault, in.Enabled,
		)
		var sErr error
		out, sErr = scanProviderCredPublic(row)
		if sErr != nil {
			return fmt.Errorf("upsert provider_cred: %w", sErr)
		}
		return bumpCredEpochTx(ctx, tx, tid)
	})
	return out, err
}

// GetProviderCred returns a single provider credential using the write-only public projection.
func (s *Store) GetProviderCred(ctx context.Context, tenantID, id string) (ProviderCred, error) {
	var out ProviderCred
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `
			SELECT tenant_id, id, category, protocol, name, base_url, model_name,
			       auth_scheme, auth_header, extra_cfg::text,
			       (secret_enc IS NOT NULL AND octet_length(secret_enc) > 0) AS has_secret,
			       secret_hint, enc_ver, managed_by, priority, is_default, enabled,
			       probe_status, probe_rtt_ms, probe_detail, probe_at,
			       created_at, updated_at
			FROM provider_creds
			WHERE tenant_id = $1 AND id = $2
		`, strings.TrimSpace(tenantID), strings.TrimSpace(id))
		var sErr error
		out, sErr = scanProviderCredPublic(row)
		if errors.Is(sErr, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if sErr != nil {
			return fmt.Errorf("get provider_cred: %w", sErr)
		}
		return nil
	})
	return out, err
}

// GetProviderCredSecret returns the encrypted credential envelope for internal probe/runtime use.
func (s *Store) GetProviderCredSecret(ctx context.Context, tenantID, id string) (ProviderCredEnvelope, error) {
	var out ProviderCredEnvelope
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		var extraRaw string
		qErr := tx.QueryRow(ctx, `
			SELECT c.tenant_id, c.id, c.category, c.protocol, c.base_url, c.model_name,
			       c.auth_scheme, c.auth_header, c.extra_cfg::text, c.secret_enc, c.managed_by,
			       t.dek_wrap, t.allow_global_fallback
			FROM provider_creds c
			JOIN tenants t ON t.tenant_id = c.tenant_id
			WHERE c.tenant_id = $1 AND c.id = $2
		`, strings.TrimSpace(tenantID), strings.TrimSpace(id)).Scan(
			&out.TenantID, &out.CredID, &out.Category, &out.Protocol, &out.BaseURL, &out.ModelName,
			&out.AuthScheme, &out.AuthHeader, &extraRaw, &out.SecretEnc, &out.ManagedBy,
			&out.DEKWrap, &out.AllowGlobalFallback,
		)
		if errors.Is(qErr, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if qErr != nil {
			return fmt.Errorf("get provider_cred secret: %w", qErr)
		}
		out.ExtraCfg = json.RawMessage(extraRaw)
		return nil
	})
	return out, err
}

// ListProviderCreds lists tenant provider credentials using write-only projections (no secret_enc).
func (s *Store) ListProviderCreds(ctx context.Context, tenantID, category string) ([]ProviderCred, error) {
	var list []ProviderCred
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, `
			SELECT tenant_id, id, category, protocol, name, base_url, model_name,
			       auth_scheme, auth_header, extra_cfg::text,
			       (secret_enc IS NOT NULL AND octet_length(secret_enc) > 0) AS has_secret,
			       secret_hint, enc_ver, managed_by, priority, is_default, enabled,
			       probe_status, probe_rtt_ms, probe_detail, probe_at,
			       created_at, updated_at
			FROM provider_creds
			WHERE tenant_id = $1
			  AND ($2 = '' OR category = $2)
			ORDER BY category ASC, managed_by ASC, is_default DESC, priority ASC, updated_at DESC, id ASC
		`, strings.TrimSpace(tenantID), strings.TrimSpace(category))
		if qErr != nil {
			return fmt.Errorf("list provider_creds: %w", qErr)
		}
		defer rows.Close()

		list = []ProviderCred{}
		for rows.Next() {
			c, sErr := scanProviderCredPublic(rows)
			if sErr != nil {
				return fmt.Errorf("scan provider_cred: %w", sErr)
			}
			list = append(list, c)
		}
		return rows.Err()
	})
	return list, err
}

// DeleteProviderCred deletes a provider credential while enforcing ops_managed protection.
func (s *Store) DeleteProviderCred(ctx context.Context, tenantID, id, callerRole string) error {
	return s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		tid := strings.TrimSpace(tenantID)
		cid := strings.TrimSpace(id)
		if !isOpsCaller(callerRole) {
			var modelMode string
			if mErr := tx.QueryRow(ctx, `SELECT model_mode FROM tenants WHERE tenant_id = $1`, tid).Scan(&modelMode); mErr != nil {
				if errors.Is(mErr, pgx.ErrNoRows) {
					return ErrNotFound
				}
				return fmt.Errorf("read tenant model_mode: %w", mErr)
			}
			if modelMode == "ops_managed" {
				return ErrOpsManagedLocked
			}
		}

		var managedBy string
		if qErr := tx.QueryRow(ctx, `
			SELECT managed_by
			FROM provider_creds
			WHERE tenant_id = $1 AND id = $2
			FOR UPDATE
		`, tid, cid).Scan(&managedBy); qErr != nil {
			if errors.Is(qErr, pgx.ErrNoRows) {
				return ErrNotFound
			}
			return fmt.Errorf("lock provider_cred for delete: %w", qErr)
		}
		if !isOpsCaller(callerRole) && managedBy == "ops" {
			return ErrOpsManagedLocked
		}

		if _, dErr := tx.Exec(ctx, `
			DELETE FROM provider_creds
			WHERE tenant_id = $1 AND id = $2
		`, tid, cid); dErr != nil {
			return fmt.Errorf("delete provider_cred: %w", dErr)
		}
		return bumpCredEpochTx(ctx, tx, tid)
	})
}

// UpdateProviderCredProbe persists active probe latency and status on a provider credential.
func (s *Store) UpdateProviderCredProbe(ctx context.Context, tenantID, id string, in ProviderCredProbeUpdate) error {
	at := in.At
	if at.IsZero() {
		at = time.Now().UTC()
	}
	status := strings.TrimSpace(in.Status)
	if status == "" {
		status = "unknown"
	}
	return s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE provider_creds
			SET probe_status = $3,
			    probe_rtt_ms = $4,
			    probe_detail = $5,
			    probe_at = $6,
			    updated_at = NOW()
			WHERE tenant_id = $1 AND id = $2
		`, strings.TrimSpace(tenantID), strings.TrimSpace(id), status, in.RTTMS, in.Detail, at.UTC())
		if err != nil {
			return fmt.Errorf("update provider_cred probe: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// ResolveProviderCreds resolves tenant governance headers and ordered candidate encrypted
// envelopes via tone_sys.sys_resolve_cred_chain (LEFT JOIN from public.tenants so governance
// flags remain accurate even when zero provider_creds rows match).
func (s *Store) ResolveProviderCreds(ctx context.Context, tenantID, category, credID string) (ProviderCredChain, error) {
	if s == nil || s.pool == nil {
		return ProviderCredChain{}, fmt.Errorf("%w: uninitialized store", ErrInvalidArgument)
	}
	tid := strings.TrimSpace(tenantID)
	cat := strings.TrimSpace(category)
	if tid == "" || cat == "" {
		return ProviderCredChain{}, fmt.Errorf("%w: tenant_id and category are required", ErrInvalidArgument)
	}
	rows, err := s.pool.Query(ctx, `
		SELECT model_mode, allow_global_fallback, cred_epoch, dek_wrap,
		       cred_id, category, protocol, name, base_url, model_name,
		       auth_scheme, auth_header, extra_cfg::text, secret_enc, secret_hint,
		       managed_by, priority, is_default, updated_at
		FROM tone_sys.sys_resolve_cred_chain($1, $2, $3)
	`, tid, cat, nullIfEmpty(credID))
	if err != nil {
		return ProviderCredChain{}, fmt.Errorf("resolve provider cred chain: %w", err)
	}
	defer rows.Close()

	chain := ProviderCredChain{
		TenantID: tid,
		Creds:    []ProviderCredEnvelope{},
	}
	foundTenant := false
	for rows.Next() {
		var (
			modelMode     string
			allowFallback bool
			credEpoch     int64
			dekWrap       []byte
			cidPtr        *string
			catPtr        *string
			protoPtr      *string
			namePtr       *string
			baseURLPtr    *string
			modelNamePtr  *string
			authSchemePtr *string
			authHeaderPtr *string
			extraRawPtr   *string
			secretEnc     []byte
			secretHintPtr *string
			managedByPtr  *string
			priorityPtr   *int16
			isDefaultPtr  *bool
			updatedAtPtr  *time.Time
		)
		if sErr := rows.Scan(
			&modelMode, &allowFallback, &credEpoch, &dekWrap,
			&cidPtr, &catPtr, &protoPtr, &namePtr, &baseURLPtr, &modelNamePtr,
			&authSchemePtr, &authHeaderPtr, &extraRawPtr, &secretEnc, &secretHintPtr,
			&managedByPtr, &priorityPtr, &isDefaultPtr, &updatedAtPtr,
		); sErr != nil {
			return ProviderCredChain{}, fmt.Errorf("scan resolved provider cred chain: %w", sErr)
		}
		if !foundTenant {
			foundTenant = true
			chain.ModelMode = modelMode
			chain.AllowGlobalFallback = allowFallback
			chain.CredEpoch = credEpoch
			if len(dekWrap) > 0 {
				chain.DEKWrap = append([]byte(nil), dekWrap...)
			}
		}
		if cidPtr == nil || strings.TrimSpace(*cidPtr) == "" {
			continue
		}
		env := ProviderCredEnvelope{
			TenantID:            tid,
			CredID:              *cidPtr,
			SecretEnc:           secretEnc,
			ModelMode:           modelMode,
			AllowGlobalFallback: allowFallback,
			CredEpoch:           credEpoch,
		}
		if len(dekWrap) > 0 {
			env.DEKWrap = append([]byte(nil), dekWrap...)
		}
		if catPtr != nil {
			env.Category = *catPtr
		}
		if protoPtr != nil {
			env.Protocol = *protoPtr
		}
		if namePtr != nil {
			env.Name = *namePtr
		}
		if baseURLPtr != nil {
			env.BaseURL = *baseURLPtr
		}
		if modelNamePtr != nil {
			env.ModelName = *modelNamePtr
		}
		if authSchemePtr != nil {
			env.AuthScheme = *authSchemePtr
		}
		if authHeaderPtr != nil {
			env.AuthHeader = *authHeaderPtr
		}
		if extraRawPtr != nil && strings.TrimSpace(*extraRawPtr) != "" {
			env.ExtraCfg = json.RawMessage(*extraRawPtr)
		} else {
			env.ExtraCfg = json.RawMessage(`{}`)
		}
		if secretHintPtr != nil {
			env.SecretHint = *secretHintPtr
		}
		if managedByPtr != nil {
			env.ManagedBy = *managedByPtr
		}
		if priorityPtr != nil {
			env.Priority = *priorityPtr
		}
		if isDefaultPtr != nil {
			env.IsDefault = *isDefaultPtr
		}
		if updatedAtPtr != nil {
			env.UpdatedAt = *updatedAtPtr
		}
		chain.Creds = append(chain.Creds, env)
	}
	if rErr := rows.Err(); rErr != nil {
		return ProviderCredChain{}, rErr
	}
	if !foundTenant {
		return ProviderCredChain{}, ErrNotFound
	}
	return chain, nil
}

// ResolveSIPRegistration resolves a reverse_reg SIP trunk credential and tenant DEK wrap
// across tenants via tone_sys.sys_resolve_sip_reg.
func (s *Store) ResolveSIPRegistration(ctx context.Context, authUser string) (SIPRegCred, error) {
	if s == nil || s.pool == nil {
		return SIPRegCred{}, fmt.Errorf("%w: uninitialized store", ErrInvalidArgument)
	}
	au := strings.TrimSpace(authUser)
	if au == "" {
		return SIPRegCred{}, fmt.Errorf("%w: auth_user is required", ErrInvalidArgument)
	}
	var out SIPRegCred
	qErr := s.pool.QueryRow(ctx, `
		SELECT tenant_id, trunk_id, managed_by, auth_user, secret_enc, dek_wrap, enabled
		FROM tone_sys.sys_resolve_sip_reg($1)
	`, au).Scan(
		&out.TenantID, &out.TrunkID, &out.ManagedBy, &out.AuthUser,
		&out.SecretEnc, &out.DEKWrap, &out.Enabled,
	)
	if errors.Is(qErr, pgx.ErrNoRows) {
		return SIPRegCred{}, ErrNotFound
	}
	if qErr != nil {
		return SIPRegCred{}, fmt.Errorf("resolve sip registration: %w", qErr)
	}
	return out, nil
}

// TouchSIPRegistration atomically refreshes reverse-registration NAT address and expiry via tone_sys.
func (s *Store) TouchSIPRegistration(ctx context.Context, in SIPRegTouchInput) (bool, error) {
	if s == nil || s.pool == nil {
		return false, fmt.Errorf("%w: uninitialized store", ErrInvalidArgument)
	}
	tid := strings.TrimSpace(in.TenantID)
	trunkID := strings.TrimSpace(in.TrunkID)
	if tid == "" || trunkID == "" {
		return false, fmt.Errorf("%w: tenant_id and trunk_id are required", ErrInvalidArgument)
	}
	expSec := in.ExpiresSec
	if expSec <= 0 {
		expSec = 60
	}
	var ok bool
	if err := s.pool.QueryRow(ctx, `
		SELECT tone_sys.sys_touch_sip_registration($1, $2, $3, $4, $5, $6)
	`, tid, trunkID, strings.TrimSpace(in.SourceAddr), strings.TrimSpace(in.ContactURI), strings.TrimSpace(in.UserAgent), expSec,
	).Scan(&ok); err != nil {
		return false, fmt.Errorf("touch sip registration: %w", err)
	}
	return ok, nil
}

// ResolveSIPTrunk resolves a SIP trunk auth record across tenants via tone_sys.sys_resolve_sip_trunk.
func (s *Store) ResolveSIPTrunk(ctx context.Context, authUser string) (tenantID, trunkID string, secretEnc []byte, enabled bool, err error) {
	if s == nil || s.pool == nil {
		return "", "", nil, false, fmt.Errorf("%w: uninitialized store", ErrInvalidArgument)
	}
	au := strings.TrimSpace(authUser)
	if au == "" {
		return "", "", nil, false, fmt.Errorf("%w: auth_user is required", ErrInvalidArgument)
	}
	qErr := s.pool.QueryRow(ctx, `
		SELECT tenant_id, trunk_id, secret_enc, enabled
		FROM tone_sys.sys_resolve_sip_trunk($1)
	`, au).Scan(&tenantID, &trunkID, &secretEnc, &enabled)
	if errors.Is(qErr, pgx.ErrNoRows) {
		return "", "", nil, false, ErrNotFound
	}
	if qErr != nil {
		return "", "", nil, false, fmt.Errorf("resolve sip trunk: %w", qErr)
	}
	return tenantID, trunkID, secretEnc, enabled, nil
}

// UpdateTrunkProbe persists RFC 3261 SIP OPTIONS probe status and latency on a trunk.
func (s *Store) UpdateTrunkProbe(ctx context.Context, tenantID, trunkID string, in TrunkProbeUpdate) error {
	at := in.At
	if at.IsZero() {
		at = time.Now().UTC()
	}
	status := strings.TrimSpace(in.Status)
	if status == "" {
		status = "unknown"
	}
	return s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE trunks
			SET probe_status = $3,
			    probe_rtt_ms = $4,
			    probe_detail = $5,
			    probe_at = $6,
			    updated_at = NOW()
			WHERE tenant_id = $1 AND id = $2
		`, strings.TrimSpace(tenantID), strings.TrimSpace(trunkID), status, in.RTTMS, in.Detail, at.UTC())
		if err != nil {
			return fmt.Errorf("update trunk probe: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return nil
	})
}

type trunkScanner interface {
	Scan(dest ...any) error
}

func scanTrunkPublic(sc trunkScanner) (Trunk, error) {
	var (
		t          Trunk
		cRaw, qRaw string
	)
	if err := sc.Scan(
		&t.TenantID, &t.ID, &t.Name, &t.Mode, &t.Host, &t.Port, &t.Transport, &cRaw,
		&t.Region, &t.CPSLimit, &t.MaxLines, &t.InboundResv, &t.RetryCap24h, &t.NullCoolSec, &qRaw,
		&t.Enabled, &t.AuthUser, &t.HasSecret, &t.SecretHint, &t.ManagedBy,
		&t.ProbeStatus, &t.ProbeRTTMS, &t.ProbeDetail, &t.ProbeAt,
		&t.RegSourceAddr, &t.RegContactURI, &t.RegUserAgent, &t.LastRegAt, &t.RegExpiresAt,
		&t.ConfigRev, &t.CreatedAt, &t.UpdatedAt,
	); err != nil {
		return Trunk{}, err
	}
	callers, err := unmarshalStringSlice(cRaw)
	if err != nil {
		return Trunk{}, err
	}
	t.Callers = callers
	t.QuietHours = json.RawMessage(qRaw)
	return t, nil
}

// GetTrunk returns a single SIP trunk using the write-only public projection (no secret_enc).
func (s *Store) GetTrunk(ctx context.Context, tenantID, trunkID string) (Trunk, error) {
	var out Trunk
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `
			SELECT tenant_id, id, name, mode, host, port, transport, callers::text,
			       region, cps_limit, max_lines, inbound_resv, retry_cap_24h, null_cool_sec, quiet_hours::text,
			       enabled, COALESCE(auth_user, ''),
			       (secret_enc IS NOT NULL AND octet_length(secret_enc) > 0) AS has_secret,
			       secret_hint, managed_by,
			       probe_status, probe_rtt_ms, probe_detail, probe_at,
			       reg_source_addr, reg_contact_uri, reg_user_agent, last_reg_at, reg_expires_at,
			       config_rev, created_at, updated_at
			FROM trunks
			WHERE tenant_id = $1 AND id = $2
		`, strings.TrimSpace(tenantID), strings.TrimSpace(trunkID))
		var sErr error
		out, sErr = scanTrunkPublic(row)
		if errors.Is(sErr, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if sErr != nil {
			return fmt.Errorf("get trunk: %w", sErr)
		}
		return nil
	})
	return out, err
}

// DeleteTrunk deletes a SIP trunk while enforcing ops_managed protection and notifying listeners.
func (s *Store) DeleteTrunk(ctx context.Context, tenantID, trunkID, callerRole string) error {
	return s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		tid := strings.TrimSpace(tenantID)
		kid := strings.TrimSpace(trunkID)
		if !isOpsCaller(callerRole) {
			var sipMode string
			if mErr := tx.QueryRow(ctx, `SELECT sip_mode FROM tenants WHERE tenant_id = $1`, tid).Scan(&sipMode); mErr != nil {
				if errors.Is(mErr, pgx.ErrNoRows) {
					return ErrNotFound
				}
				return fmt.Errorf("read tenant sip_mode: %w", mErr)
			}
			if sipMode == "ops_managed" {
				return ErrOpsManagedLocked
			}
		}

		var managedBy string
		if qErr := tx.QueryRow(ctx, `
			SELECT managed_by
			FROM trunks
			WHERE tenant_id = $1 AND id = $2
			FOR UPDATE
		`, tid, kid).Scan(&managedBy); qErr != nil {
			if errors.Is(qErr, pgx.ErrNoRows) {
				return ErrNotFound
			}
			return fmt.Errorf("lock trunk for delete: %w", qErr)
		}
		if !isOpsCaller(callerRole) && managedBy == "ops" {
			return ErrOpsManagedLocked
		}

		if _, dErr := tx.Exec(ctx, `
			DELETE FROM trunks
			WHERE tenant_id = $1 AND id = $2
		`, tid, kid); dErr != nil {
			return fmt.Errorf("delete trunk: %w", dErr)
		}
		if _, nErr := tx.Exec(ctx, "SELECT pg_notify($1, $2)", TrunkChangedNotifyChannel, tid); nErr != nil {
			return fmt.Errorf("notify trunk changed: %w", nErr)
		}
		return nil
	})
}
