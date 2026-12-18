-- 006_tenant_vault.sql: Wave 9 tenant governance locks, ops self-lock protection,
-- trunk reverse-reg/probe extensions, 23rd RLS table (provider_creds), and
-- tone_sys narrow routines (#12 sys_resolve_provider_cred, #13 sys_touch_sip_registration).

-- 1. public.tenants governance lock & credential cache epoch extensions
ALTER TABLE public.tenants
    ADD COLUMN IF NOT EXISTS sip_mode TEXT NOT NULL DEFAULT 'tenant_self',
    ADD COLUMN IF NOT EXISTS model_mode TEXT NOT NULL DEFAULT 'tenant_self',
    ADD COLUMN IF NOT EXISTS allow_global_fallback BOOLEAN NOT NULL DEFAULT true,
    ADD COLUMN IF NOT EXISTS cred_epoch BIGINT NOT NULL DEFAULT 1;

DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'chk_tenants_sip_mode') THEN
        ALTER TABLE public.tenants ADD CONSTRAINT chk_tenants_sip_mode
            CHECK (sip_mode IN ('ops_managed', 'tenant_self'));
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'chk_tenants_model_mode') THEN
        ALTER TABLE public.tenants ADD CONSTRAINT chk_tenants_model_mode
            CHECK (model_mode IN ('ops_managed', 'tenant_self'));
    END IF;
END
$$;

-- Hard defense against self-locking or deleting the 'ops' control-plane tenant
CREATE OR REPLACE FUNCTION public.protect_ops_tenant()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        IF OLD.tenant_id = 'ops' THEN
            RAISE EXCEPTION 'ops_tenant_protected: cannot delete ops tenant' USING ERRCODE = 'P0001';
        END IF;
        RETURN OLD;
    END IF;

    IF TG_OP = 'UPDATE' THEN
        IF OLD.tenant_id = 'ops' AND (NEW.tenant_id <> 'ops' OR NEW.status <> 'active') THEN
            RAISE EXCEPTION 'ops_tenant_protected: ops tenant must remain active' USING ERRCODE = 'P0001';
        END IF;
        RETURN NEW;
    END IF;

    RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS trg_protect_ops_tenant ON public.tenants;
CREATE TRIGGER trg_protect_ops_tenant
    BEFORE UPDATE OR DELETE ON public.tenants
    FOR EACH ROW
    EXECUTE FUNCTION public.protect_ops_tenant();

-- 2. public.trunks write-only hint, active probe, and reverse registration extensions
ALTER TABLE public.trunks
    ADD COLUMN IF NOT EXISTS secret_hint TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS managed_by TEXT NOT NULL DEFAULT 'tenant',
    ADD COLUMN IF NOT EXISTS probe_status TEXT NOT NULL DEFAULT 'unknown',
    ADD COLUMN IF NOT EXISTS probe_rtt_ms INT,
    ADD COLUMN IF NOT EXISTS probe_detail TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS probe_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS reg_source_addr TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS reg_contact_uri TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS reg_user_agent TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS last_reg_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS reg_expires_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS config_rev BIGINT NOT NULL DEFAULT 1;

DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'chk_trunks_managed_by') THEN
        ALTER TABLE public.trunks ADD CONSTRAINT chk_trunks_managed_by
            CHECK (managed_by IN ('ops', 'tenant'));
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'chk_trunks_mode') THEN
        ALTER TABLE public.trunks ADD CONSTRAINT chk_trunks_mode
            CHECK (mode IN ('static', 'register', 'byoc_tls', 'platform_pool', 'reverse_reg'));
    END IF;
END
$$;

UPDATE public.trunks
   SET secret_hint = '••••••••'
 WHERE secret_enc IS NOT NULL
   AND octet_length(secret_enc) > 0
   AND secret_hint = '';

-- 3. 23rd RLS table: public.provider_creds
CREATE TABLE IF NOT EXISTS public.provider_creds (
    tenant_id    TEXT NOT NULL DEFAULT 'local' REFERENCES public.tenants(tenant_id) ON DELETE CASCADE,
    id           TEXT NOT NULL DEFAULT ('prc_' || public.tone_id7()),
    category     TEXT NOT NULL CHECK (category IN ('chat', 'realtime', 'asr', 'tts')),
    protocol     TEXT NOT NULL CHECK (protocol IN (
        'openai_compat', 'anthropic_compat', 'strata_local',
        'doubao_rt', 'bailian_rt', 'moss_live', 'local_asr', 'local_tts'
    )),
    name         TEXT NOT NULL,
    base_url     TEXT NOT NULL,
    model_name   TEXT NOT NULL DEFAULT '',
    auth_scheme  TEXT NOT NULL DEFAULT 'bearer' CHECK (auth_scheme IN ('none', 'bearer', 'header', 'aksk_json')),
    auth_header  TEXT NOT NULL DEFAULT 'Authorization',
    extra_cfg    JSONB NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(extra_cfg) = 'object'),
    secret_enc   BYTEA,
    secret_hint  TEXT NOT NULL DEFAULT '',
    enc_ver      SMALLINT NOT NULL DEFAULT 1,
    managed_by   TEXT NOT NULL DEFAULT 'tenant' CHECK (managed_by IN ('ops', 'tenant')),
    priority     SMALLINT NOT NULL DEFAULT 1 CHECK (priority BETWEEN 1 AND 20),
    is_default   BOOLEAN NOT NULL DEFAULT false,
    enabled      BOOLEAN NOT NULL DEFAULT true,
    probe_status TEXT NOT NULL DEFAULT 'unknown',
    probe_rtt_ms INT,
    probe_detail TEXT NOT NULL DEFAULT '',
    probe_at     TIMESTAMPTZ,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, id),
    CONSTRAINT chk_provider_creds_secret CHECK (
        (auth_scheme = 'none' AND secret_enc IS NULL)
        OR (auth_scheme <> 'none' AND secret_enc IS NOT NULL AND octet_length(secret_enc) >= 29)
    )
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_provider_creds_default
    ON public.provider_creds (tenant_id, category, managed_by)
    WHERE is_default = true AND enabled = true;

CREATE INDEX IF NOT EXISTS idx_provider_creds_lookup
    ON public.provider_creds (tenant_id, category, enabled, priority ASC);

ALTER TABLE public.provider_creds OWNER TO tone_migrator;
ALTER TABLE public.provider_creds ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.provider_creds FORCE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS provider_creds_rls ON public.provider_creds;
CREATE POLICY provider_creds_rls ON public.provider_creds
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''));

GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE public.provider_creds TO tone_app;
GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE public.provider_creds TO tone_sys;

-- 4. Partition-friendly fallback index for non-UUID external call ID lookups
CREATE INDEX IF NOT EXISTS idx_calls_tenant_ext_id_desc
    ON public.calls (tenant_id, ext_call_id, id DESC)
    WHERE ext_call_id <> '';

-- 5. Update tone_sys.sys_ops_list_tenants() and sys_due_brief_tenants() to exclude 'ops'
--    and surface governance columns.
DROP FUNCTION IF EXISTS tone_sys.sys_ops_list_tenants();
CREATE OR REPLACE FUNCTION tone_sys.sys_ops_list_tenants()
RETURNS TABLE (
    tenant_id             TEXT,
    code                  TEXT,
    name                  TEXT,
    edition               TEXT,
    tier                  TEXT,
    status                TEXT,
    group_id              TEXT,
    meta                  JSONB,
    balance_micros        BIGINT,
    frozen_micros         BIGINT,
    credit_micros         BIGINT,
    monthly_used_micros   BIGINT,
    monthly_cap_micros    BIGINT,
    kb_space_id           BIGINT,
    sip_mode              TEXT,
    model_mode            TEXT,
    allow_global_fallback BOOLEAN,
    cred_epoch            BIGINT,
    created_at            TIMESTAMPTZ,
    updated_at            TIMESTAMPTZ,
    user_count            BIGINT,
    active_device_count   BIGINT,
    route_count           BIGINT,
    kb_doc_count          BIGINT,
    kb_chunk_count        BIGINT,
    inbound_call_count    BIGINT,
    outbound_call_count   BIGINT,
    today_call_count      BIGINT,
    answered_call_count   BIGINT,
    record_count          BIGINT,
    open_brief_count      BIGINT,
    sched_brief_count     BIGINT
)
LANGUAGE sql
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
    SELECT
        t.tenant_id,
        COALESCE(t.code, '') AS code,
        t.name,
        t.edition,
        t.tier,
        t.status,
        t.group_id,
        t.meta,
        t.balance_micros,
        t.frozen_micros,
        t.credit_micros,
        t.monthly_used_micros,
        t.monthly_cap_micros,
        t.kb_space_id,
        t.sip_mode,
        t.model_mode,
        t.allow_global_fallback,
        t.cred_epoch,
        t.created_at,
        t.updated_at,
        COALESCE(u.cnt, 0) AS user_count,
        COALESCE(d.cnt, 0) AS active_device_count,
        COALESCE(r.cnt, 0) AS route_count,
        COALESCE(kd.cnt, 0) AS kb_doc_count,
        COALESCE(kc.cnt, 0) AS kb_chunk_count,
        COALESCE(c.inbound_cnt, 0) AS inbound_call_count,
        COALESCE(c.outbound_cnt, 0) AS outbound_call_count,
        COALESCE(c.today_cnt, 0) AS today_call_count,
        COALESCE(c.answered_cnt, 0) AS answered_call_count,
        COALESCE(rec.cnt, 0) AS record_count,
        COALESCE(br.open_cnt, 0) AS open_brief_count,
        COALESCE(br.sched_cnt, 0) AS sched_brief_count
    FROM public.tenants t
    LEFT JOIN (
        SELECT tenant_id, COUNT(*)::bigint AS cnt
        FROM public.users
        GROUP BY tenant_id
    ) u ON u.tenant_id = t.tenant_id
    LEFT JOIN (
        SELECT tenant_id, COUNT(*)::bigint AS cnt
        FROM public.devices
        WHERE status = 'active'
        GROUP BY tenant_id
    ) d ON d.tenant_id = t.tenant_id
    LEFT JOIN (
        SELECT tenant_id, COUNT(*)::bigint AS cnt
        FROM public.routes
        GROUP BY tenant_id
    ) r ON r.tenant_id = t.tenant_id
    LEFT JOIN (
        SELECT tenant_id, COUNT(*)::bigint AS cnt
        FROM public.kb_docs
        GROUP BY tenant_id
    ) kd ON kd.tenant_id = t.tenant_id
    LEFT JOIN (
        SELECT tenant_id, COUNT(*)::bigint AS cnt
        FROM public.kb_chunks
        GROUP BY tenant_id
    ) kc ON kc.tenant_id = t.tenant_id
    LEFT JOIN (
        SELECT
            tenant_id,
            COUNT(*) FILTER (WHERE direction = 'inbound')::bigint AS inbound_cnt,
            COUNT(*) FILTER (WHERE direction = 'outbound')::bigint AS outbound_cnt,
            COUNT(*) FILTER (WHERE created_at >= date_trunc('day', NOW()))::bigint AS today_cnt,
            COUNT(*) FILTER (WHERE answered_at IS NOT NULL OR duration_sec > 0 OR status IN ('completed', 'answered', 'active'))::bigint AS answered_cnt
        FROM public.calls
        GROUP BY tenant_id
    ) c ON c.tenant_id = t.tenant_id
    LEFT JOIN (
        SELECT tenant_id, COUNT(*)::bigint AS cnt
        FROM public.records
        GROUP BY tenant_id
    ) rec ON rec.tenant_id = t.tenant_id
    LEFT JOIN (
        SELECT
            tenant_id,
            COUNT(*) FILTER (WHERE resolved_at IS NULL AND status IN ('open', 'in_progress'))::bigint AS open_cnt,
            COUNT(*) FILTER (WHERE resolved_at IS NULL AND status = 'scheduled')::bigint AS sched_cnt
        FROM public.briefs
        GROUP BY tenant_id
    ) br ON br.tenant_id = t.tenant_id
    WHERE t.tenant_id <> 'ops'
    ORDER BY t.created_at ASC, t.tenant_id ASC;
$$;
ALTER FUNCTION tone_sys.sys_ops_list_tenants() OWNER TO tone_sys;
REVOKE ALL ON FUNCTION tone_sys.sys_ops_list_tenants() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION tone_sys.sys_ops_list_tenants() TO tone_app;

CREATE OR REPLACE FUNCTION tone_sys.sys_due_brief_tenants(p_now TIMESTAMPTZ DEFAULT NOW())
RETURNS TABLE (tenant_id TEXT)
LANGUAGE sql
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
    SELECT DISTINCT b.tenant_id
    FROM public.briefs b
    JOIN public.tenants t ON t.tenant_id = b.tenant_id
    WHERE t.status = 'active'
      AND t.tenant_id <> 'ops'
      AND b.status = 'scheduled'
      AND b.remind_at IS NOT NULL
      AND b.remind_at <= COALESCE(p_now, NOW())
      AND b.remind_fired_at IS NULL
    ORDER BY b.tenant_id ASC;
$$;
ALTER FUNCTION tone_sys.sys_due_brief_tenants(TIMESTAMPTZ) OWNER TO tone_sys;
REVOKE ALL ON FUNCTION tone_sys.sys_due_brief_tenants(TIMESTAMPTZ) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION tone_sys.sys_due_brief_tenants(TIMESTAMPTZ) TO tone_app;

-- 6. tone_sys narrow function #12: sys_resolve_provider_cred
CREATE OR REPLACE FUNCTION tone_sys.sys_resolve_provider_cred(
    p_tenant_id TEXT,
    p_category  TEXT,
    p_cred_id   TEXT DEFAULT NULL
)
RETURNS TABLE (
    cred_id               TEXT,
    category              TEXT,
    protocol              TEXT,
    base_url              TEXT,
    model_name            TEXT,
    auth_scheme           TEXT,
    auth_header           TEXT,
    extra_cfg             JSONB,
    secret_enc            BYTEA,
    managed_by            TEXT,
    dek_wrap              BYTEA,
    allow_global_fallback BOOLEAN
)
LANGUAGE sql
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
    SELECT
        c.id AS cred_id,
        c.category,
        c.protocol,
        c.base_url,
        c.model_name,
        c.auth_scheme,
        c.auth_header,
        c.extra_cfg,
        c.secret_enc,
        c.managed_by,
        t.dek_wrap,
        t.allow_global_fallback
    FROM public.tenants t
    JOIN public.provider_creds c
      ON c.tenant_id = t.tenant_id
    WHERE t.tenant_id = p_tenant_id
      AND t.status = 'active'
      AND c.category = p_category
      AND c.enabled = true
      AND (
          t.model_mode = 'tenant_self'
          OR c.managed_by = 'ops'
      )
    ORDER BY
        CASE
            WHEN COALESCE(p_cred_id, '') <> '' AND c.id = p_cred_id THEN 0
            WHEN t.model_mode = 'tenant_self' AND c.managed_by = 'tenant' THEN 1
            ELSE 2
        END ASC,
        c.is_default DESC,
        c.priority ASC,
        c.updated_at DESC,
        c.id ASC;
$$;
ALTER FUNCTION tone_sys.sys_resolve_provider_cred(TEXT, TEXT, TEXT) OWNER TO tone_sys;
REVOKE ALL ON FUNCTION tone_sys.sys_resolve_provider_cred(TEXT, TEXT, TEXT) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION tone_sys.sys_resolve_provider_cred(TEXT, TEXT, TEXT) TO tone_app;

-- 7. tone_sys narrow function #13: sys_touch_sip_registration
CREATE OR REPLACE FUNCTION tone_sys.sys_touch_sip_registration(
    p_tenant_id   TEXT,
    p_trunk_id    TEXT,
    p_source_addr TEXT,
    p_contact_uri TEXT,
    p_user_agent  TEXT,
    p_expires_sec INT
)
RETURNS BOOLEAN
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
DECLARE
    v_prev_addr TEXT;
    v_prev_reg  TIMESTAMPTZ;
    v_exp_sec   INT;
    v_src       TEXT;
    v_contact   TEXT;
    v_ua        TEXT;
BEGIN
    SELECT reg_source_addr, last_reg_at
      INTO v_prev_addr, v_prev_reg
      FROM public.trunks
     WHERE tenant_id = p_tenant_id
       AND id = p_trunk_id
       AND enabled = true
     FOR UPDATE;

    IF NOT FOUND THEN
        RETURN false;
    END IF;

    v_exp_sec := GREATEST(COALESCE(p_expires_sec, 60), 10);
    v_src := COALESCE(p_source_addr, '');
    v_contact := COALESCE(p_contact_uri, '');
    v_ua := COALESCE(p_user_agent, '');

    UPDATE public.trunks
       SET reg_source_addr = v_src,
           reg_contact_uri = v_contact,
           reg_user_agent = v_ua,
           last_reg_at = NOW(),
           reg_expires_at = NOW() + make_interval(secs => v_exp_sec),
           config_rev = CASE
               WHEN v_prev_reg IS NULL OR v_prev_addr IS DISTINCT FROM v_src
                   THEN config_rev + 1
               ELSE config_rev
           END,
           updated_at = NOW()
     WHERE tenant_id = p_tenant_id
       AND id = p_trunk_id;

    IF v_prev_reg IS NULL OR v_prev_addr IS DISTINCT FROM v_src THEN
        PERFORM pg_notify('tone_trunk_changed', p_tenant_id);
    END IF;

    RETURN true;
END;
$$;
ALTER FUNCTION tone_sys.sys_touch_sip_registration(TEXT, TEXT, TEXT, TEXT, TEXT, INT) OWNER TO tone_sys;
REVOKE ALL ON FUNCTION tone_sys.sys_touch_sip_registration(TEXT, TEXT, TEXT, TEXT, TEXT, INT) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION tone_sys.sys_touch_sip_registration(TEXT, TEXT, TEXT, TEXT, TEXT, INT) TO tone_app;
