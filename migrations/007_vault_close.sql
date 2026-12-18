-- 007_vault_close.sql: Wave 10 tone_sys narrow routines (#14 sys_resolve_cred_chain, #15 sys_resolve_sip_reg).
-- Zero new public tables; keeps 23 forced-RLS tables intact.

-- 1. tone_sys narrow function #14: sys_resolve_cred_chain
--    LEFT JOIN from public.tenants ensures governance headers (model_mode,
--    allow_global_fallback, cred_epoch, dek_wrap) are always returned even when
--    zero provider_creds rows match, closing the empty-creds INNER JOIN bypass.
CREATE OR REPLACE FUNCTION tone_sys.sys_resolve_cred_chain(
    p_tenant_id TEXT,
    p_category  TEXT,
    p_cred_id   TEXT DEFAULT NULL
)
RETURNS TABLE (
    model_mode            TEXT,
    allow_global_fallback BOOLEAN,
    cred_epoch            BIGINT,
    dek_wrap              BYTEA,
    cred_id               TEXT,
    category              TEXT,
    protocol              TEXT,
    name                  TEXT,
    base_url              TEXT,
    model_name            TEXT,
    auth_scheme           TEXT,
    auth_header           TEXT,
    extra_cfg             JSONB,
    secret_enc            BYTEA,
    secret_hint           TEXT,
    managed_by            TEXT,
    priority              SMALLINT,
    is_default            BOOLEAN,
    updated_at            TIMESTAMPTZ
)
LANGUAGE sql
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
    SELECT
        t.model_mode,
        t.allow_global_fallback,
        t.cred_epoch,
        t.dek_wrap,
        c.id AS cred_id,
        c.category,
        c.protocol,
        c.name,
        c.base_url,
        c.model_name,
        c.auth_scheme,
        c.auth_header,
        c.extra_cfg,
        c.secret_enc,
        c.secret_hint,
        c.managed_by,
        c.priority,
        c.is_default,
        c.updated_at
    FROM public.tenants t
    LEFT JOIN public.provider_creds c
      ON c.tenant_id = t.tenant_id
     AND c.category = p_category
     AND c.enabled = true
     AND (
         t.model_mode = 'tenant_self'
         OR c.managed_by = 'ops'
     )
    WHERE t.tenant_id = p_tenant_id
      AND t.status = 'active'
    ORDER BY
        CASE
            WHEN c.id IS NULL THEN 9
            WHEN COALESCE(p_cred_id, '') <> '' AND c.id = p_cred_id THEN 0
            WHEN t.model_mode = 'tenant_self' AND c.managed_by = 'tenant' THEN 1
            ELSE 2
        END ASC,
        c.is_default DESC NULLS LAST,
        c.priority ASC NULLS LAST,
        c.updated_at DESC NULLS LAST,
        c.id ASC NULLS LAST;
$$;
ALTER FUNCTION tone_sys.sys_resolve_cred_chain(TEXT, TEXT, TEXT) OWNER TO tone_sys;
REVOKE ALL ON FUNCTION tone_sys.sys_resolve_cred_chain(TEXT, TEXT, TEXT) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION tone_sys.sys_resolve_cred_chain(TEXT, TEXT, TEXT) TO tone_app;

-- 2. tone_sys narrow function #15: sys_resolve_sip_reg
--    Resolves reverse_reg SIP trunk envelope metadata (including managed_by and
--    tenant dek_wrap) so sip.Registrar can build full seal.CredAAD for transient
--    secret verification under tenant sip_mode governance.
CREATE OR REPLACE FUNCTION tone_sys.sys_resolve_sip_reg(p_auth_user TEXT)
RETURNS TABLE (
    tenant_id  TEXT,
    trunk_id   TEXT,
    managed_by TEXT,
    auth_user  TEXT,
    secret_enc BYTEA,
    dek_wrap   BYTEA,
    enabled    BOOLEAN
)
LANGUAGE sql
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
    SELECT
        tr.tenant_id,
        tr.id AS trunk_id,
        tr.managed_by,
        tr.auth_user,
        tr.secret_enc,
        t.dek_wrap,
        tr.enabled
    FROM public.trunks tr
    JOIN public.tenants t
      ON t.tenant_id = tr.tenant_id
    WHERE tr.auth_user = p_auth_user
      AND tr.mode = 'reverse_reg'
      AND t.status = 'active'
      AND (
          t.sip_mode = 'tenant_self'
          OR tr.managed_by = 'ops'
      )
    ORDER BY tr.enabled DESC, tr.updated_at DESC
    LIMIT 1;
$$;
ALTER FUNCTION tone_sys.sys_resolve_sip_reg(TEXT) OWNER TO tone_sys;
REVOKE ALL ON FUNCTION tone_sys.sys_resolve_sip_reg(TEXT) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION tone_sys.sys_resolve_sip_reg(TEXT) TO tone_app;
