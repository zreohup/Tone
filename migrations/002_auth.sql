-- 002_auth.sql: Four-role RLS kernel, co-located monthly partitioning,
-- 4 governance tables (users, devices, licenses, audits), and tone_sys narrow routines.

-- 1. Four-role minimal privilege hierarchy
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = 'tone_migrator') THEN
        CREATE ROLE tone_migrator WITH NOLOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS;
    ELSE
        ALTER ROLE tone_migrator WITH NOLOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS;
    END IF;

    IF NOT EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = 'tone_definer') THEN
        CREATE ROLE tone_definer WITH NOLOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS;
    ELSE
        ALTER ROLE tone_definer WITH NOLOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS;
    END IF;

    IF NOT EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = 'tone_sys') THEN
        CREATE ROLE tone_sys WITH NOLOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION BYPASSRLS;
    ELSE
        ALTER ROLE tone_sys WITH NOLOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION BYPASSRLS;
    END IF;

    IF NOT EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = 'tone_app') THEN
        CREATE ROLE tone_app WITH LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS;
    ELSE
        ALTER ROLE tone_app WITH LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS;
    END IF;
END
$$;

CREATE SCHEMA IF NOT EXISTS tone_parts AUTHORIZATION tone_migrator;
REVOKE ALL ON SCHEMA tone_parts FROM PUBLIC;
REVOKE ALL ON SCHEMA tone_parts FROM tone_app;
GRANT tone_migrator TO tone_sys;
GRANT USAGE, CREATE ON SCHEMA tone_parts TO tone_sys;

CREATE SCHEMA IF NOT EXISTS tone_sys AUTHORIZATION tone_sys;
REVOKE ALL ON SCHEMA tone_sys FROM PUBLIC;
GRANT USAGE ON SCHEMA tone_sys TO tone_app;

-- Pure SQL/PLpgSQL RFC 9562 UUIDv7 generator (lowercase 36-char TEXT)
CREATE OR REPLACE FUNCTION public.tone_id7() RETURNS TEXT
LANGUAGE plpgsql VOLATILE AS $$
DECLARE
    unix_ms BIGINT;
    b BYTEA;
    hex_str TEXT;
BEGIN
    unix_ms := FLOOR(EXTRACT(EPOCH FROM clock_timestamp()) * 1000)::BIGINT;
    b := uuid_send(gen_random_uuid());
    b := set_byte(b, 0, ((unix_ms >> 40) & 255)::INT);
    b := set_byte(b, 1, ((unix_ms >> 32) & 255)::INT);
    b := set_byte(b, 2, ((unix_ms >> 24) & 255)::INT);
    b := set_byte(b, 3, ((unix_ms >> 16) & 255)::INT);
    b := set_byte(b, 4, ((unix_ms >> 8) & 255)::INT);
    b := set_byte(b, 5, (unix_ms & 255)::INT);
    b := set_byte(b, 6, ((get_byte(b, 6) & 15) | 112));
    b := set_byte(b, 8, ((get_byte(b, 8) & 63) | 128));
    hex_str := encode(b, 'hex');
    RETURN substr(hex_str, 1, 8) || '-' ||
           substr(hex_str, 9, 4) || '-' ||
           substr(hex_str, 13, 4) || '-' ||
           substr(hex_str, 17, 4) || '-' ||
           substr(hex_str, 21, 12);
END;
$$;

CREATE OR REPLACE FUNCTION public.tone_id7_bound(ts TIMESTAMPTZ) RETURNS TEXT
LANGUAGE sql IMMUTABLE STRICT AS $$
    SELECT substr(lpad(to_hex(FLOOR(EXTRACT(EPOCH FROM ts) * 1000)::BIGINT), 12, '0'), 1, 8) || '-' ||
           substr(lpad(to_hex(FLOOR(EXTRACT(EPOCH FROM ts) * 1000)::BIGINT), 12, '0'), 9, 4) ||
           '-7000-8000-000000000000';
$$;

-- 2. In-place additive extensions to existing non-partitioned tables
ALTER TABLE tenants ADD COLUMN IF NOT EXISTS code TEXT;
ALTER TABLE tenants ADD COLUMN IF NOT EXISTS balance_micros BIGINT NOT NULL DEFAULT 0;
ALTER TABLE tenants ADD COLUMN IF NOT EXISTS frozen_micros BIGINT NOT NULL DEFAULT 0;
ALTER TABLE tenants ADD COLUMN IF NOT EXISTS credit_micros BIGINT NOT NULL DEFAULT 0;
ALTER TABLE tenants ADD COLUMN IF NOT EXISTS monthly_used_micros BIGINT NOT NULL DEFAULT 0;
ALTER TABLE tenants ADD COLUMN IF NOT EXISTS monthly_cap_micros BIGINT NOT NULL DEFAULT 0;
ALTER TABLE tenants ADD COLUMN IF NOT EXISTS kb_space_id BIGINT NOT NULL DEFAULT 0;
ALTER TABLE tenants ADD COLUMN IF NOT EXISTS dek_wrap BYTEA;
ALTER TABLE tenants ADD COLUMN IF NOT EXISTS auth_ver INT NOT NULL DEFAULT 1;
ALTER TABLE tenants ADD COLUMN IF NOT EXISTS auth_cfg JSONB NOT NULL DEFAULT '{}'::jsonb;

CREATE UNIQUE INDEX IF NOT EXISTS idx_tenants_code_unique ON tenants (code) WHERE code IS NOT NULL;
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'chk_tenants_micros') THEN
        ALTER TABLE tenants ADD CONSTRAINT chk_tenants_micros
            CHECK (frozen_micros >= 0 AND balance_micros + credit_micros >= frozen_micros);
    END IF;
END
$$;

ALTER TABLE trunks ADD COLUMN IF NOT EXISTS auth_user TEXT;
ALTER TABLE trunks ADD COLUMN IF NOT EXISTS secret_enc BYTEA;
CREATE UNIQUE INDEX IF NOT EXISTS idx_trunks_auth_user_unique ON trunks (auth_user) WHERE auth_user IS NOT NULL;

ALTER TABLE voices ADD COLUMN IF NOT EXISTS role TEXT NOT NULL DEFAULT 'tts_clone';
ALTER TABLE voices ADD COLUMN IF NOT EXISTS embedding BYTEA;
ALTER TABLE voices ADD COLUMN IF NOT EXISTS cosine_min REAL NOT NULL DEFAULT 0.78;
ALTER TABLE voices ADD COLUMN IF NOT EXISTS auth_doc_hash TEXT NOT NULL DEFAULT '';
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'chk_voices_role') THEN
        ALTER TABLE voices ADD CONSTRAINT chk_voices_role CHECK (role IN ('tts_clone', 'verify_subject'));
    END IF;
END
$$;

ALTER TABLE schemas ADD COLUMN IF NOT EXISTS review_sig TEXT NOT NULL DEFAULT '';

ALTER TABLE guards ADD COLUMN IF NOT EXISTS phase TEXT NOT NULL DEFAULT 'partial_asr';
ALTER TABLE guards ADD COLUMN IF NOT EXISTS aliases JSONB NOT NULL DEFAULT '[]'::jsonb;
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'chk_guards_phase') THEN
        ALTER TABLE guards ADD CONSTRAINT chk_guards_phase CHECK (phase IN ('partial_asr', 'final_asr', 'llm_out'));
    END IF;
END
$$;

ALTER TABLE routes ADD COLUMN IF NOT EXISTS did_verified BOOLEAN NOT NULL DEFAULT false;
ALTER TABLE routes ADD COLUMN IF NOT EXISTS daily_limit INT NOT NULL DEFAULT 0;
ALTER TABLE routes ADD COLUMN IF NOT EXISTS cooldown_until TIMESTAMPTZ;
CREATE UNIQUE INDEX IF NOT EXISTS idx_routes_verified_inbound_did
    ON routes (did)
    WHERE direction = 'inbound' AND did_verified = true AND enabled = true;

ALTER TABLE entries ADD COLUMN IF NOT EXISTS timezone TEXT NOT NULL DEFAULT 'Asia/Shanghai';
ALTER TABLE entries ADD COLUMN IF NOT EXISTS gate_mode TEXT NOT NULL DEFAULT 'open';
ALTER TABLE entries ADD COLUMN IF NOT EXISTS voice_id TEXT;
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'chk_entries_gate_mode') THEN
        ALTER TABLE entries ADD CONSTRAINT chk_entries_gate_mode CHECK (gate_mode IN ('open', 'voiceprint'));
    END IF;
END
$$;

ALTER TABLE briefs ADD COLUMN IF NOT EXISTS entry_id TEXT;
ALTER TABLE briefs ADD COLUMN IF NOT EXISTS kind TEXT NOT NULL DEFAULT 'postcall';
ALTER TABLE briefs ADD COLUMN IF NOT EXISTS claimed_by TEXT;
ALTER TABLE briefs ADD COLUMN IF NOT EXISTS claimed_until TIMESTAMPTZ;
ALTER TABLE briefs ADD COLUMN IF NOT EXISTS resolved_at TIMESTAMPTZ;
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'chk_briefs_kind') THEN
        ALTER TABLE briefs ADD CONSTRAINT chk_briefs_kind CHECK (kind IN ('precall', 'postcall'));
    END IF;
END
$$;

ALTER TABLE outbox ADD COLUMN IF NOT EXISTS leased_until TIMESTAMPTZ;
ALTER TABLE outbox DROP CONSTRAINT IF EXISTS outbox_status_check;
ALTER TABLE outbox ADD CONSTRAINT outbox_status_check CHECK (status IN ('pending', 'leased', 'sent', 'failed'));

-- 3 & 4. Idempotent shadow-swap of calls & utterances into co-located RANGE partitions
DO $$
DECLARE
    v_relkind "char";
BEGIN
    SELECT c.relkind
      INTO v_relkind
      FROM pg_catalog.pg_class c
      JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
     WHERE n.nspname = 'public' AND c.relname = 'calls';

    IF v_relkind = 'r' THEN
        ALTER TABLE utterances DROP CONSTRAINT IF EXISTS utterances_tenant_id_call_id_fkey;
        ALTER TABLE records DROP CONSTRAINT IF EXISTS records_tenant_id_call_id_fkey;
        ALTER TABLE briefs DROP CONSTRAINT IF EXISTS briefs_tenant_id_call_id_fkey;
        DROP TRIGGER IF EXISTS trg_records_evidence ON records;

        ALTER TABLE calls RENAME TO calls_heap;
        ALTER TABLE utterances RENAME TO utterances_heap;

        ALTER INDEX IF EXISTS calls_pkey RENAME TO calls_heap_pkey;
        ALTER INDEX IF EXISTS utterances_pkey RENAME TO utterances_heap_pkey;
        ALTER INDEX IF EXISTS idx_calls_tenant_created RENAME TO idx_calls_heap_created;
        ALTER INDEX IF EXISTS idx_utterances_text_trgm RENAME TO idx_utterances_heap_trgm;

        CREATE TABLE public.calls (
            tenant_id       TEXT NOT NULL DEFAULT 'local',
            id              TEXT NOT NULL DEFAULT public.tone_id7(),
            route_id        TEXT,
            trunk_id        TEXT,
            entry_id        TEXT,
            direction       TEXT NOT NULL CHECK (direction IN ('inbound', 'outbound')),
            caller          TEXT NOT NULL,
            callee          TEXT NOT NULL,
            status          TEXT NOT NULL DEFAULT 'queued',
            started_at      TIMESTAMPTZ,
            answered_at     TIMESTAMPTZ,
            ended_at        TIMESTAMPTZ,
            duration_sec    INT NOT NULL DEFAULT 0,
            wav_path        TEXT NOT NULL DEFAULT '',
            seal_hash       TEXT NOT NULL DEFAULT '',
            hangup_cause    TEXT NOT NULL DEFAULT '',
            meta            JSONB NOT NULL DEFAULT '{}'::jsonb,
            wm_tag32        INT NOT NULL DEFAULT 0,
            gate_state      TEXT NOT NULL DEFAULT 'open' CHECK (gate_state IN ('open', 'locked', 'verified')),
            protected_meta  JSONB NOT NULL DEFAULT '{}'::jsonb,
            lease_id        TEXT NOT NULL DEFAULT '',
            lease_renewed_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
            reserved_micros BIGINT NOT NULL DEFAULT 0,
            cost_micros     BIGINT NOT NULL DEFAULT 0,
            seal_bits       BIGINT NOT NULL DEFAULT 0,
            seal_manifest   JSONB NOT NULL DEFAULT '{}'::jsonb,
            created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
            PRIMARY KEY (tenant_id, id),
            FOREIGN KEY (tenant_id, route_id) REFERENCES routes(tenant_id, id) ON DELETE RESTRICT,
            FOREIGN KEY (tenant_id, trunk_id) REFERENCES trunks(tenant_id, id) ON DELETE RESTRICT,
            FOREIGN KEY (tenant_id, entry_id) REFERENCES entries(tenant_id, id) ON DELETE SET NULL
        ) PARTITION BY RANGE (id);

        CREATE INDEX idx_calls_tenant_created ON public.calls (tenant_id, created_at DESC);
        CREATE INDEX idx_calls_tenant_wm_tag ON public.calls (tenant_id, wm_tag32);

        ALTER TABLE public.calls ENABLE ROW LEVEL SECURITY;
        ALTER TABLE public.calls FORCE ROW LEVEL SECURITY;
        CREATE POLICY calls_rls ON public.calls
            USING (tenant_id = current_setting('app.tenant_id', true))
            WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

        CREATE TABLE tone_parts.calls_default PARTITION OF public.calls DEFAULT;
        ALTER TABLE tone_parts.calls_default OWNER TO tone_migrator;
        ALTER TABLE tone_parts.calls_default ENABLE ROW LEVEL SECURITY;
        ALTER TABLE tone_parts.calls_default FORCE ROW LEVEL SECURITY;
        CREATE POLICY calls_default_rls ON tone_parts.calls_default
            USING (tenant_id = current_setting('app.tenant_id', true))
            WITH CHECK (tenant_id = current_setting('app.tenant_id', true));
        GRANT SELECT, INSERT, UPDATE, DELETE ON tone_parts.calls_default TO tone_sys;

        CREATE TABLE public.utterances (
            tenant_id   TEXT NOT NULL DEFAULT 'local',
            call_id     TEXT NOT NULL,
            seq         INT NOT NULL CHECK (seq >= 0),
            channel     SMALLINT NOT NULL CHECK (channel IN (0, 1)),
            start_ms    INT NOT NULL CHECK (start_ms >= 0),
            end_ms      INT NOT NULL CHECK (end_ms >= start_ms),
            text        TEXT NOT NULL,
            confidence  NUMERIC(4,3) NOT NULL DEFAULT 1.000,
            audio_hash  TEXT NOT NULL DEFAULT '',
            speaker     TEXT NOT NULL DEFAULT '',
            interrupted BOOLEAN NOT NULL DEFAULT false,
            created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
            PRIMARY KEY (tenant_id, call_id, seq)
        ) PARTITION BY RANGE (call_id);

        CREATE INDEX idx_utterances_text_trgm ON public.utterances USING GIN (text gin_trgm_ops);

        ALTER TABLE public.utterances ENABLE ROW LEVEL SECURITY;
        ALTER TABLE public.utterances FORCE ROW LEVEL SECURITY;
        CREATE POLICY utterances_rls ON public.utterances
            USING (tenant_id = current_setting('app.tenant_id', true))
            WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

        CREATE TABLE tone_parts.utterances_default PARTITION OF public.utterances DEFAULT;
        ALTER TABLE tone_parts.utterances_default OWNER TO tone_migrator;
        ALTER TABLE tone_parts.utterances_default ENABLE ROW LEVEL SECURITY;
        ALTER TABLE tone_parts.utterances_default FORCE ROW LEVEL SECURITY;
        CREATE POLICY utterances_default_rls ON tone_parts.utterances_default
            USING (tenant_id = current_setting('app.tenant_id', true))
            WITH CHECK (tenant_id = current_setting('app.tenant_id', true));
        GRANT SELECT, INSERT, UPDATE, DELETE ON tone_parts.utterances_default TO tone_sys;
    END IF;
END
$$;

ALTER TABLE public.calls ADD COLUMN IF NOT EXISTS lease_renewed_at TIMESTAMPTZ NOT NULL DEFAULT NOW();

-- 5. Four new governance tables: users, devices, licenses, audits
CREATE TABLE IF NOT EXISTS public.users (
    tenant_id       TEXT NOT NULL DEFAULT 'local' REFERENCES tenants(tenant_id) ON DELETE CASCADE,
    id              TEXT NOT NULL DEFAULT ('usr_' || public.tone_id7()),
    login           TEXT NOT NULL,
    email           TEXT NOT NULL DEFAULT '',
    name            TEXT NOT NULL,
    pwd_hash        TEXT NOT NULL DEFAULT '',
    role            TEXT NOT NULL CHECK (role IN ('super_admin', 'org_admin', 'supervisor', 'agent', 'auditor')),
    totp_enc        BYTEA,
    must_change_pwd BOOLEAN NOT NULL DEFAULT true,
    allowed_rooms   TEXT[] NOT NULL DEFAULT ARRAY[]::TEXT[],
    status          TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'locked', 'disabled')),
    auth_ver        INT NOT NULL DEFAULT 1,
    failed_cnt      SMALLINT NOT NULL DEFAULT 0,
    locked_until    TIMESTAMPTZ,
    last_login_at   TIMESTAMPTZ,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, id),
    UNIQUE (tenant_id, login),
    CONSTRAINT chk_no_local_super_admin CHECK (NOT (tenant_id = 'local' AND role = 'super_admin'))
);

ALTER TABLE public.users ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.users FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS users_rls ON public.users;
CREATE POLICY users_rls ON public.users
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

CREATE TABLE IF NOT EXISTS public.devices (
    tenant_id       TEXT NOT NULL DEFAULT 'local' REFERENCES tenants(tenant_id) ON DELETE CASCADE,
    id              TEXT NOT NULL DEFAULT ('dev_' || public.tone_id7()),
    kind            TEXT NOT NULL DEFAULT 'physical' CHECK (kind IN ('physical', 'vdi_ephemeral')),
    slot_key        TEXT NOT NULL,
    active_user_id  TEXT,
    label           TEXT NOT NULL DEFAULT '',
    os_info         TEXT NOT NULL DEFAULT '',
    pub_key         BYTEA NOT NULL,
    fp_sha256       BYTEA NOT NULL,
    rt_sha256       BYTEA,
    last_ip         TEXT NOT NULL DEFAULT '',
    sess_ver        INT NOT NULL DEFAULT 1,
    status          TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'active', 'revoked')),
    approved_by     TEXT NOT NULL DEFAULT '',
    last_seen_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    revoked_at      TIMESTAMPTZ,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, id),
    UNIQUE (tenant_id, slot_key),
    UNIQUE (tenant_id, pub_key),
    FOREIGN KEY (tenant_id, active_user_id) REFERENCES public.users(tenant_id, id) ON DELETE SET NULL
);

ALTER TABLE public.devices ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.devices FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS devices_rls ON public.devices;
CREATE POLICY devices_rls ON public.devices
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

CREATE TABLE IF NOT EXISTS public.licenses (
    tenant_id       TEXT NOT NULL DEFAULT 'local' REFERENCES tenants(tenant_id) ON DELETE CASCADE,
    id              TEXT NOT NULL DEFAULT ('lic_' || public.tone_id7()),
    serial_no       TEXT NOT NULL UNIQUE,
    profile         TEXT NOT NULL DEFAULT 'baremetal' CHECK (profile IN ('baremetal', 'virtualized', 'cloud')),
    tag16           INT NOT NULL DEFAULT 0 CHECK (tag16 BETWEEN 0 AND 65535),
    max_devices     INT NOT NULL DEFAULT 10 CHECK (max_devices >= 1),
    vdi_slots       INT NOT NULL DEFAULT 0 CHECK (vdi_slots >= 0 AND vdi_slots <= max_devices),
    max_seats       INT NOT NULL DEFAULT 5 CHECK (max_seats >= 1 AND max_seats <= max_devices),
    max_lines       INT NOT NULL DEFAULT 30 CHECK (max_lines >= 1),
    packs           TEXT[] NOT NULL DEFAULT ARRAY['default']::TEXT[],
    raw_blob        BYTEA NOT NULL,
    sig_ed25519     BYTEA NOT NULL,
    issued_at       TIMESTAMPTZ NOT NULL,
    expires_at      TIMESTAMPTZ NOT NULL,
    grace_until     TIMESTAMPTZ,
    max_seen_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    clock_skew      BOOLEAN NOT NULL DEFAULT false,
    status          TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'grace', 'restricted', 'revoked')),
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, id)
);

ALTER TABLE public.licenses ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.licenses FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS licenses_rls ON public.licenses;
CREATE POLICY licenses_rls ON public.licenses
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

CREATE TABLE IF NOT EXISTS public.audits (
    tenant_id       TEXT NOT NULL DEFAULT 'local',
    id              TEXT NOT NULL DEFAULT public.tone_id7(),
    actor_id        TEXT NOT NULL,
    actor_role      TEXT NOT NULL,
    device_id       TEXT NOT NULL DEFAULT '',
    auth_factor     TEXT NOT NULL DEFAULT 'pop',
    action          TEXT NOT NULL,
    target_kind     TEXT NOT NULL,
    target_id       TEXT NOT NULL DEFAULT '',
    ip_addr         TEXT NOT NULL DEFAULT '',
    detail          JSONB NOT NULL DEFAULT '{}'::jsonb,
    prev_hash       BYTEA NOT NULL DEFAULT '\x'::bytea,
    row_hash        BYTEA NOT NULL DEFAULT '\x'::bytea,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, id)
) PARTITION BY RANGE (id);

CREATE INDEX IF NOT EXISTS idx_audits_tenant_created ON public.audits (tenant_id, created_at DESC);

ALTER TABLE public.audits ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.audits FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS audits_rls ON public.audits;
CREATE POLICY audits_rls ON public.audits
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_catalog.pg_class c
        JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
        WHERE n.nspname = 'tone_parts' AND c.relname = 'audits_default'
    ) THEN
        CREATE TABLE tone_parts.audits_default PARTITION OF public.audits DEFAULT;
    END IF;
    ALTER TABLE tone_parts.audits_default OWNER TO tone_migrator;
    ALTER TABLE tone_parts.audits_default ENABLE ROW LEVEL SECURITY;
    ALTER TABLE tone_parts.audits_default FORCE ROW LEVEL SECURITY;
    DROP POLICY IF EXISTS audits_default_rls ON tone_parts.audits_default;
    CREATE POLICY audits_default_rls ON tone_parts.audits_default
        USING (tenant_id = current_setting('app.tenant_id', true))
        WITH CHECK (tenant_id = current_setting('app.tenant_id', true));
    GRANT SELECT, INSERT, UPDATE, DELETE ON tone_parts.audits_default TO tone_sys;
END
$$;

CREATE OR REPLACE FUNCTION public.deny_audit_mutation() RETURNS TRIGGER
LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'audit_immutable_violation: UPDATE and DELETE on audits are physically forbidden';
END;
$$;

DROP TRIGGER IF EXISTS trg_audits_immutable ON public.audits;
CREATE TRIGGER trg_audits_immutable
    BEFORE UPDATE OR DELETE ON public.audits
    FOR EACH ROW EXECUTE FUNCTION public.deny_audit_mutation();

-- 6. Nine tone_sys SECURITY DEFINER controlled routines (owned by tone_sys)

-- 6.9 Monthly co-located partition factory (with default-partition drain & reinsert)
CREATE OR REPLACE FUNCTION tone_sys.sys_ensure_monthly_partitions(p_months_ahead INT DEFAULT 3)
RETURNS INT
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
DECLARE
    m INT;
    m_start TIMESTAMP;
    m_end TIMESTAMP;
    v_low TEXT;
    v_high TEXT;
    v_suffix TEXT;
    v_tbl TEXT;
    v_part_col TEXT;
    v_part_name TEXT;
    v_created INT := 0;
    v_exists BOOLEAN;
BEGIN
    SET CONSTRAINTS ALL DEFERRED;

    IF p_months_ahead < 0 THEN
        p_months_ahead := 0;
    END IF;

    FOR m IN -1 .. p_months_ahead LOOP
        m_start := date_trunc('month', NOW() AT TIME ZONE 'UTC') + (m || ' months')::interval;
        m_end := m_start + INTERVAL '1 month';
        v_low := public.tone_id7_bound(m_start AT TIME ZONE 'UTC');
        v_high := public.tone_id7_bound(m_end AT TIME ZONE 'UTC');
        v_suffix := to_char(m_start, 'YYYY_MM');

        FOR v_tbl, v_part_col IN
            VALUES ('calls', 'id'), ('utterances', 'call_id'), ('audits', 'id')
        LOOP
            v_part_name := v_tbl || '_' || v_suffix;
            SELECT EXISTS (
                SELECT 1
                FROM pg_catalog.pg_class c
                JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
                WHERE n.nspname = 'tone_parts' AND c.relname = v_part_name
            ) INTO v_exists;

            IF NOT v_exists THEN
                EXECUTE format('DROP TABLE IF EXISTS pg_temp._moved_%I', v_tbl);
                EXECUTE format(
                    'CREATE TEMP TABLE _moved_%I ON COMMIT DROP AS ' ||
                    'WITH d AS (DELETE FROM tone_parts.%I WHERE %I >= $1 AND %I < $2 RETURNING *) SELECT * FROM d',
                    v_tbl, v_tbl || '_default', v_part_col, v_part_col
                ) USING v_low, v_high;

                EXECUTE format(
                    'CREATE TABLE tone_parts.%I PARTITION OF public.%I FOR VALUES FROM (%L) TO (%L)',
                    v_part_name, v_tbl, v_low, v_high
                );
                EXECUTE format('ALTER TABLE tone_parts.%I OWNER TO tone_migrator', v_part_name);
                EXECUTE format('ALTER TABLE tone_parts.%I ENABLE ROW LEVEL SECURITY', v_part_name);
                EXECUTE format('ALTER TABLE tone_parts.%I FORCE ROW LEVEL SECURITY', v_part_name);
                EXECUTE format(
                    'CREATE POLICY %I ON tone_parts.%I USING (tenant_id = current_setting(''app.tenant_id'', true)) WITH CHECK (tenant_id = current_setting(''app.tenant_id'', true))',
                    v_part_name || '_rls', v_part_name
                );

                EXECUTE format('INSERT INTO public.%I SELECT * FROM pg_temp._moved_%I', v_tbl, v_tbl);
                EXECUTE format('DROP TABLE IF EXISTS pg_temp._moved_%I', v_tbl);
                v_created := v_created + 1;
            END IF;
        END LOOP;
    END LOOP;

    RETURN v_created;
END;
$$;
ALTER FUNCTION tone_sys.sys_ensure_monthly_partitions(INT) OWNER TO tone_sys;

-- 6.1 Auth lookup & per-user failure counter (never locks shared NAT IP)
CREATE OR REPLACE FUNCTION tone_sys.sys_auth_lookup(p_tenant_code TEXT, p_login TEXT)
RETURNS TABLE (
    tenant_id       TEXT,
    user_id         TEXT,
    pwd_hash        TEXT,
    role            TEXT,
    status          TEXT,
    auth_ver        INT,
    must_change_pwd BOOLEAN,
    totp_enc        BYTEA,
    locked_until    TIMESTAMPTZ,
    edition         TEXT,
    tenant_status   TEXT,
    allowed_rooms   TEXT[],
    user_name       TEXT
)
LANGUAGE sql
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
    SELECT t.tenant_id, u.id, u.pwd_hash, u.role, u.status, u.auth_ver,
           u.must_change_pwd, u.totp_enc, u.locked_until, t.edition,
           t.status, u.allowed_rooms, u.name
      FROM public.tenants t
      JOIN public.users u ON u.tenant_id = t.tenant_id
     WHERE (t.tenant_id = p_tenant_code OR t.code = p_tenant_code)
       AND u.login = p_login
     LIMIT 1;
$$;
ALTER FUNCTION tone_sys.sys_auth_lookup(TEXT, TEXT) OWNER TO tone_sys;

CREATE OR REPLACE FUNCTION tone_sys.sys_auth_record_failure(p_tenant_id TEXT, p_user_id TEXT, p_lock_sec INT DEFAULT 900)
RETURNS INT
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
DECLARE
    v_cnt INT;
    v_lock TIMESTAMPTZ;
BEGIN
    UPDATE public.users
       SET failed_cnt = failed_cnt + 1,
           locked_until = CASE
               WHEN failed_cnt + 1 >= 5 THEN NOW() + (GREATEST(p_lock_sec, 60) || ' seconds')::interval
               ELSE locked_until
           END,
           status = CASE WHEN failed_cnt + 1 >= 5 THEN 'locked' ELSE status END,
           updated_at = NOW()
     WHERE tenant_id = p_tenant_id AND id = p_user_id
     RETURNING failed_cnt, locked_until INTO v_cnt, v_lock;

    IF NOT FOUND THEN
        RETURN 0;
    END IF;

    INSERT INTO public.audits (tenant_id, id, actor_id, actor_role, auth_factor, action, target_kind, target_id, detail)
    VALUES (
        p_tenant_id, public.tone_id7(), p_user_id, 'system', 'system_definer',
        'auth.login_failure', 'user', p_user_id,
        jsonb_build_object('failed_cnt', v_cnt, 'locked_until', v_lock)
    );

    RETURN v_cnt;
END;
$$;
ALTER FUNCTION tone_sys.sys_auth_record_failure(TEXT, TEXT, INT) OWNER TO tone_sys;

-- 6.2 Device verification lookup
CREATE OR REPLACE FUNCTION tone_sys.sys_device_verify(p_tenant_id TEXT, p_device_id TEXT)
RETURNS TABLE (
    kind           TEXT,
    slot_key       TEXT,
    active_user_id TEXT,
    pub_key        BYTEA,
    rt_sha256      BYTEA,
    sess_ver       INT,
    status         TEXT,
    fp_sha256      BYTEA,
    last_ip        TEXT
)
LANGUAGE sql
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
    SELECT d.kind, d.slot_key, COALESCE(d.active_user_id, ''), d.pub_key,
           d.rt_sha256, d.sess_ver, d.status, d.fp_sha256, d.last_ip
      FROM public.devices d
     WHERE d.tenant_id = p_tenant_id AND d.id = p_device_id
     LIMIT 1;
$$;
ALTER FUNCTION tone_sys.sys_device_verify(TEXT, TEXT) OWNER TO tone_sys;

-- 6.3 Ephemeral VDI slot atomic rebind with live fence
CREATE OR REPLACE FUNCTION tone_sys.sys_vdi_rebind_slot(
    p_tenant_id    TEXT,
    p_slot_key     TEXT,
    p_new_pub      BYTEA,
    p_fp           BYTEA,
    p_ip           TEXT,
    p_is_slot_live BOOLEAN
)
RETURNS TABLE (
    device_id TEXT,
    sess_ver  INT,
    status    TEXT
)
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
DECLARE
    v_edition   TEXT;
    v_max_dev   INT := 10000;
    v_vdi_slots INT := 10000;
    v_existing  public.devices%ROWTYPE;
    v_vdi_cnt   INT;
    v_all_cnt   INT;
    v_dev_id    TEXT;
    v_sess_ver  INT;
    v_status    TEXT;
BEGIN
    SELECT t.edition INTO v_edition FROM public.tenants t WHERE t.tenant_id = p_tenant_id;
    IF v_edition = 'cloud' THEN
        RAISE EXCEPTION 'vdi_pool_disabled_on_cloud: ephemeral VDI is prohibited in cloud edition';
    END IF;

    SELECT l.max_devices, l.vdi_slots
      INTO v_max_dev, v_vdi_slots
      FROM public.licenses l
     WHERE l.tenant_id = p_tenant_id
     ORDER BY l.created_at DESC
     LIMIT 1
     FOR UPDATE;

    IF FOUND AND v_vdi_slots <= 0 THEN
        RAISE EXCEPTION 'vdi_pool_disabled_on_cloud: license has zero vdi_slots';
    END IF;

    SELECT *
      INTO v_existing
      FROM public.devices d
     WHERE d.tenant_id = p_tenant_id AND d.slot_key = p_slot_key
     FOR UPDATE;

    IF p_is_slot_live THEN
        INSERT INTO public.audits (tenant_id, id, actor_id, actor_role, device_id, auth_factor, action, target_kind, target_id, ip_addr, detail)
        VALUES (
            p_tenant_id, public.tone_id7(), 'vdi_probe', 'system', COALESCE(v_existing.id, ''),
            'system_definer', 'vdi.slot_busy_conflict', 'device_slot', p_slot_key, p_ip,
            jsonb_build_object('existing_device_id', COALESCE(v_existing.id, ''), 'source_ip', p_ip)
        );
        RAISE EXCEPTION 'vdi_slot_busy: active session or heartbeat holds slot %', p_slot_key;
    END IF;

    IF FOUND THEN
        UPDATE public.devices
           SET kind = 'vdi_ephemeral',
               pub_key = p_new_pub,
               fp_sha256 = p_fp,
               rt_sha256 = NULL,
               active_user_id = NULL,
               sess_ver = devices.sess_ver + 1,
               last_ip = p_ip,
               status = 'active',
               last_seen_at = NOW(),
               updated_at = NOW()
         WHERE tenant_id = p_tenant_id AND id = v_existing.id
         RETURNING id, devices.sess_ver, devices.status INTO v_dev_id, v_sess_ver, v_status;
    ELSE
        SELECT COUNT(*) FILTER (WHERE d.kind = 'vdi_ephemeral' AND d.status = 'active'),
               COUNT(*) FILTER (WHERE d.status = 'active')
          INTO v_vdi_cnt, v_all_cnt
          FROM public.devices d
         WHERE d.tenant_id = p_tenant_id;

        IF v_vdi_cnt >= v_vdi_slots OR v_all_cnt >= v_max_dev THEN
            RAISE EXCEPTION 'device_quota_exceeded: active=%/% vdi=%/%', v_all_cnt, v_max_dev, v_vdi_cnt, v_vdi_slots;
        END IF;

        INSERT INTO public.devices (
            tenant_id, kind, slot_key, pub_key, fp_sha256, last_ip, status, approved_by
        ) VALUES (
            p_tenant_id, 'vdi_ephemeral', p_slot_key, p_new_pub, p_fp, p_ip, 'active', 'vdi_pool_seal'
        )
        RETURNING id, devices.sess_ver, devices.status INTO v_dev_id, v_sess_ver, v_status;
    END IF;

    INSERT INTO public.audits (tenant_id, id, actor_id, actor_role, device_id, auth_factor, action, target_kind, target_id, ip_addr, detail)
    VALUES (
        p_tenant_id, public.tone_id7(), 'vdi_pool_seal', 'system', v_dev_id,
        'system_definer', 'vdi.slot_rebind', 'device', v_dev_id, p_ip,
        jsonb_build_object('slot_key', p_slot_key)
    );

    RETURN QUERY SELECT v_dev_id, v_sess_ver, v_status;
END;
$$;
ALTER FUNCTION tone_sys.sys_vdi_rebind_slot(TEXT, TEXT, BYTEA, BYTEA, TEXT, BOOLEAN) OWNER TO tone_sys;

-- 6.4 License ClampClock monotonic clock guard
CREATE OR REPLACE FUNCTION tone_sys.sys_sync_license(
    p_tenant_id     TEXT,
    p_wall_now      TIMESTAMPTZ,
    p_mono_delta_ms BIGINT
)
RETURNS TABLE (
    status                TEXT,
    clock_skew            BOOLEAN,
    clock_poison_rejected BOOLEAN,
    grace_until           TIMESTAMPTZ,
    expires_at            TIMESTAMPTZ,
    max_seen_at           TIMESTAMPTZ
)
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
DECLARE
    v_lic public.licenses%ROWTYPE;
    v_poison BOOLEAN := false;
    v_skew   BOOLEAN := false;
    v_status TEXT;
    v_max    TIMESTAMPTZ;
BEGIN
    SELECT *
      INTO v_lic
      FROM public.licenses l
     WHERE l.tenant_id = p_tenant_id
     ORDER BY l.created_at DESC
     LIMIT 1
     FOR UPDATE;

    IF NOT FOUND THEN
        RAISE EXCEPTION 'license_not_found: tenant % has no license row', p_tenant_id;
    END IF;

    v_status := v_lic.status;
    v_max := v_lic.max_seen_at;
    v_skew := v_lic.clock_skew;

    IF p_wall_now > v_lic.max_seen_at + (GREATEST(p_mono_delta_ms, 0) || ' milliseconds')::interval + INTERVAL '10 minutes' THEN
        v_poison := true;
        INSERT INTO public.audits (tenant_id, id, actor_id, actor_role, auth_factor, action, target_kind, target_id, detail)
        VALUES (
            p_tenant_id, public.tone_id7(), 'clamp_clock', 'system', 'system_definer',
            'license.clock_poison_rejected', 'license', v_lic.id,
            jsonb_build_object('wall_now', p_wall_now, 'max_seen_at', v_lic.max_seen_at, 'mono_delta_ms', p_mono_delta_ms)
        );
    ELSIF p_wall_now + INTERVAL '10 minutes' < v_lic.max_seen_at THEN
        v_skew := true;
        v_status := 'restricted';
        UPDATE public.licenses
           SET clock_skew = true,
               status = 'restricted',
               updated_at = NOW()
         WHERE tenant_id = p_tenant_id AND id = v_lic.id;
        INSERT INTO public.audits (tenant_id, id, actor_id, actor_role, auth_factor, action, target_kind, target_id, detail)
        VALUES (
            p_tenant_id, public.tone_id7(), 'clamp_clock', 'system', 'system_definer',
            'license.clock_rollback_restricted', 'license', v_lic.id,
            jsonb_build_object('wall_now', p_wall_now, 'max_seen_at', v_lic.max_seen_at)
        );
    ELSE
        v_max := GREATEST(v_lic.max_seen_at, p_wall_now);
        IF v_max > v_lic.expires_at + INTERVAL '30 days' THEN
            v_status := 'restricted';
        ELSIF v_max > v_lic.expires_at OR (v_lic.grace_until IS NOT NULL AND v_max <= v_lic.grace_until) THEN
            v_status := 'grace';
        ELSIF v_status <> 'revoked' THEN
            v_status := 'active';
        END IF;

        UPDATE public.licenses
           SET max_seen_at = v_max,
               status = v_status,
               updated_at = NOW()
         WHERE tenant_id = p_tenant_id AND id = v_lic.id;
    END IF;

    RETURN QUERY SELECT v_status, v_skew, v_poison, v_lic.grace_until, v_lic.expires_at, v_max;
END;
$$;
ALTER FUNCTION tone_sys.sys_sync_license(TEXT, TIMESTAMPTZ, BIGINT) OWNER TO tone_sys;

-- 6.5 Tenant provisioning and emergency fraud suspension
CREATE OR REPLACE FUNCTION tone_sys.sys_provision_tenant(
    p_actor_id       TEXT,
    p_tenant_id      TEXT,
    p_code           TEXT,
    p_name           TEXT,
    p_edition        TEXT,
    p_tier           TEXT,
    p_kb_space_id    BIGINT,
    p_dek_wrap       BYTEA,
    p_admin_login    TEXT,
    p_admin_name     TEXT,
    p_admin_pwd_hash TEXT
)
RETURNS TEXT
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
DECLARE
    v_user_id TEXT;
BEGIN
    INSERT INTO public.tenants (
        tenant_id, code, name, edition, tier, status, kb_space_id, dek_wrap
    ) VALUES (
        p_tenant_id, NULLIF(p_code, ''), p_name, p_edition, p_tier, 'active', p_kb_space_id, p_dek_wrap
    )
    ON CONFLICT (tenant_id) DO UPDATE SET
        code = COALESCE(EXCLUDED.code, tenants.code),
        name = EXCLUDED.name,
        edition = EXCLUDED.edition,
        tier = EXCLUDED.tier,
        kb_space_id = EXCLUDED.kb_space_id,
        updated_at = NOW();

    IF COALESCE(p_admin_login, '') <> '' THEN
        INSERT INTO public.users (
            tenant_id, login, name, pwd_hash, role, must_change_pwd, status
        ) VALUES (
            p_tenant_id, p_admin_login, COALESCE(NULLIF(p_admin_name, ''), p_admin_login),
            p_admin_pwd_hash, 'org_admin', true, 'active'
        )
        ON CONFLICT (tenant_id, login) DO UPDATE SET
            name = EXCLUDED.name,
            updated_at = NOW()
        RETURNING id INTO v_user_id;
    END IF;

    INSERT INTO public.audits (tenant_id, id, actor_id, actor_role, auth_factor, action, target_kind, target_id, detail)
    VALUES (
        p_tenant_id, public.tone_id7(), p_actor_id, 'super_admin', 'system_definer',
        'tenant.provision', 'tenant', p_tenant_id,
        jsonb_build_object('code', p_code, 'edition', p_edition, 'tier', p_tier, 'admin_user_id', COALESCE(v_user_id, ''))
    );

    RETURN p_tenant_id;
END;
$$;
ALTER FUNCTION tone_sys.sys_provision_tenant(TEXT, TEXT, TEXT, TEXT, TEXT, TEXT, BIGINT, BYTEA, TEXT, TEXT, TEXT) OWNER TO tone_sys;

CREATE OR REPLACE FUNCTION tone_sys.sys_ops_suspend_tenant(p_actor_id TEXT, p_target_tid TEXT, p_reason TEXT)
RETURNS VOID
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
BEGIN
    UPDATE public.tenants
       SET status = 'suspended',
           auth_ver = auth_ver + 1,
           updated_at = NOW()
     WHERE tenant_id = p_target_tid;

    IF NOT FOUND THEN
        RAISE EXCEPTION 'tenant_not_found: %', p_target_tid;
    END IF;

    UPDATE public.devices
       SET rt_sha256 = NULL,
           active_user_id = NULL,
           sess_ver = sess_ver + 1,
           updated_at = NOW()
     WHERE tenant_id = p_target_tid;

    INSERT INTO public.audits (tenant_id, id, actor_id, actor_role, auth_factor, action, target_kind, target_id, detail)
    VALUES (
        p_target_tid, public.tone_id7(), p_actor_id, 'super_admin', 'system_definer',
        'tenant.suspend', 'tenant', p_target_tid,
        jsonb_build_object('reason', p_reason)
    );

    INSERT INTO public.audits (tenant_id, id, actor_id, actor_role, auth_factor, action, target_kind, target_id, detail)
    VALUES (
        'local', public.tone_id7(), p_actor_id, 'super_admin', 'system_definer',
        'ops.tenant_suspend', 'tenant', p_target_tid,
        jsonb_build_object('target_tenant_id', p_target_tid, 'reason', p_reason)
    );
END;
$$;
ALTER FUNCTION tone_sys.sys_ops_suspend_tenant(TEXT, TEXT, TEXT) OWNER TO tone_sys;

-- 6.6 SIP trunk & inbound DID lookup before tenant context is attached
CREATE OR REPLACE FUNCTION tone_sys.sys_resolve_sip_trunk(p_auth_user TEXT)
RETURNS TABLE (
    tenant_id  TEXT,
    trunk_id   TEXT,
    secret_enc BYTEA,
    enabled    BOOLEAN
)
LANGUAGE sql
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
    SELECT k.tenant_id, k.id, k.secret_enc, k.enabled
      FROM public.trunks k
     WHERE k.auth_user = p_auth_user
     LIMIT 1;
$$;
ALTER FUNCTION tone_sys.sys_resolve_sip_trunk(TEXT) OWNER TO tone_sys;

CREATE OR REPLACE FUNCTION tone_sys.sys_resolve_inbound_did(p_did TEXT)
RETURNS TABLE (
    tenant_id TEXT,
    route_id  TEXT,
    trunk_id  TEXT,
    speech_id TEXT,
    schema_id TEXT,
    voice_id  TEXT,
    kb_id     TEXT,
    group_id  TEXT,
    greeting  TEXT
)
LANGUAGE sql
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
    SELECT r.tenant_id, r.id, COALESCE(r.trunk_id, ''), COALESCE(r.speech_id, ''),
           COALESCE(r.schema_id, ''), COALESCE(r.voice_id, ''), r.kb_id, r.group_id, r.greeting
      FROM public.routes r
     WHERE r.direction = 'inbound' AND r.did = p_did AND r.enabled = true
     ORDER BY r.did_verified DESC, r.updated_at DESC
     LIMIT 1;
$$;
ALTER FUNCTION tone_sys.sys_resolve_inbound_did(TEXT) OWNER TO tone_sys;

-- 6.7 Cross-tenant outbox lease batch claim
CREATE OR REPLACE FUNCTION tone_sys.sys_lease_outbox_batch(p_limit INT, p_lease_ms BIGINT)
RETURNS TABLE (
    tenant_id  TEXT,
    id         BIGINT,
    topic      TEXT,
    group_id   TEXT,
    dedup_key  TEXT,
    payload    JSONB,
    status     TEXT,
    attempts   INT,
    next_at    TIMESTAMPTZ,
    last_err   TEXT,
    created_at TIMESTAMPTZ,
    updated_at TIMESTAMPTZ
)
LANGUAGE sql
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
    WITH claimed AS (
        SELECT o.tenant_id, o.id
          FROM public.outbox o
          JOIN public.tenants t ON t.tenant_id = o.tenant_id
         WHERE t.status = 'active'
           AND (o.status = 'pending' OR (o.status = 'leased' AND COALESCE(o.leased_until, o.next_at) <= NOW()))
           AND o.next_at <= NOW()
         ORDER BY o.next_at ASC, o.id ASC
         LIMIT LEAST(GREATEST(p_limit, 1), 200)
         FOR UPDATE OF o SKIP LOCKED
    )
    UPDATE public.outbox o
       SET status = 'leased',
           attempts = o.attempts + 1,
           leased_until = NOW() + (GREATEST(p_lease_ms, 1000) || ' milliseconds')::interval,
           next_at = NOW() + (GREATEST(p_lease_ms, 1000) || ' milliseconds')::interval,
           updated_at = NOW()
      FROM claimed c
     WHERE o.tenant_id = c.tenant_id AND o.id = c.id
     RETURNING o.tenant_id, o.id, o.topic, o.group_id, o.dedup_key, o.payload,
               o.status, o.attempts, o.next_at, o.last_err, o.created_at, o.updated_at;
$$;
ALTER FUNCTION tone_sys.sys_lease_outbox_batch(INT, BIGINT) OWNER TO tone_sys;

-- 6.8 Expired call lease orphan reaper
CREATE OR REPLACE FUNCTION tone_sys.sys_billing_reap_expired_leases(p_stale_sec INT)
RETURNS INT
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
DECLARE
    v_rec RECORD;
    v_reaped INT := 0;
BEGIN
    FOR v_rec IN
        SELECT c.tenant_id, c.id, c.reserved_micros
          FROM public.calls c
         WHERE c.reserved_micros > 0
           AND c.status IN ('queued', 'dialing', 'active')
           AND COALESCE(c.lease_renewed_at, c.started_at, c.created_at) < NOW() - (GREATEST(p_stale_sec, 30) || ' seconds')::interval
         FOR UPDATE OF c SKIP LOCKED
    LOOP
        UPDATE public.tenants
           SET frozen_micros = GREATEST(0, frozen_micros - v_rec.reserved_micros),
               updated_at = NOW()
         WHERE tenant_id = v_rec.tenant_id;

        UPDATE public.calls
           SET reserved_micros = 0,
               status = 'failed',
               hangup_cause = 'lease_expired',
               ended_at = NOW()
         WHERE tenant_id = v_rec.tenant_id AND id = v_rec.id;

        INSERT INTO public.audits (tenant_id, id, actor_id, actor_role, auth_factor, action, target_kind, target_id, detail)
        VALUES (
            v_rec.tenant_id, public.tone_id7(), 'lease_reaper', 'system', 'system_definer',
            'billing.lease_reaped', 'call', v_rec.id,
            jsonb_build_object('released_micros', v_rec.reserved_micros)
        );
        v_reaped := v_reaped + 1;
    END LOOP;

    RETURN v_reaped;
END;
$$;
ALTER FUNCTION tone_sys.sys_billing_reap_expired_leases(INT) OWNER TO tone_sys;

-- 7. Pre-create t-1..t+3 monthly partitions, migrate heap tables, and rebind DEFERRABLE FKs
GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE
    public.tenants, public.trunks, public.routes, public.entries, public.resources,
    public.schedules, public.guards, public.schemas, public.records, public.briefs,
    public.speech_cfg, public.voices, public.calls, public.utterances, public.outbox,
    public.users, public.devices, public.licenses, public.audits
    TO tone_sys;
GRANT USAGE ON SCHEMA public TO tone_sys;
GRANT USAGE, CREATE ON SCHEMA tone_parts TO tone_sys;
GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA tone_parts TO tone_sys;

ALTER TABLE public.calls OWNER TO tone_migrator;
ALTER TABLE public.utterances OWNER TO tone_migrator;
ALTER TABLE public.audits OWNER TO tone_migrator;

SELECT tone_sys.sys_ensure_monthly_partitions(3);

DO $$
DECLARE
    v_has_calls_heap BOOLEAN;
    v_has_utt_heap   BOOLEAN;
BEGIN
    SELECT EXISTS (
        SELECT 1 FROM pg_catalog.pg_class c
        JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
        WHERE n.nspname = 'public' AND c.relname = 'calls_heap'
    ) INTO v_has_calls_heap;

    SELECT EXISTS (
        SELECT 1 FROM pg_catalog.pg_class c
        JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
        WHERE n.nspname = 'public' AND c.relname = 'utterances_heap'
    ) INTO v_has_utt_heap;

    IF v_has_calls_heap THEN
        INSERT INTO public.calls (
            tenant_id, id, route_id, trunk_id, entry_id, direction, caller, callee,
            status, started_at, answered_at, ended_at, duration_sec, wav_path, seal_hash,
            hangup_cause, meta, created_at
        )
        SELECT
            tenant_id, id, route_id, trunk_id, entry_id, direction, caller, callee,
            status, started_at, answered_at, ended_at, duration_sec, wav_path, seal_hash,
            hangup_cause, meta, created_at
        FROM public.calls_heap;
    END IF;

    IF v_has_utt_heap THEN
        INSERT INTO public.utterances (
            tenant_id, call_id, seq, channel, start_ms, end_ms, text, confidence, audio_hash, created_at
        )
        SELECT
            tenant_id, call_id, seq, channel, start_ms, end_ms, text, confidence, audio_hash, created_at
        FROM public.utterances_heap;
    END IF;

    IF v_has_utt_heap THEN
        DROP TABLE public.utterances_heap;
    END IF;
    IF v_has_calls_heap THEN
        DROP TABLE public.calls_heap;
    END IF;

    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'utterances_tenant_id_call_id_fkey') THEN
        ALTER TABLE public.utterances
            ADD CONSTRAINT utterances_tenant_id_call_id_fkey
            FOREIGN KEY (tenant_id, call_id) REFERENCES public.calls(tenant_id, id)
            ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
    END IF;

    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'records_tenant_id_call_id_fkey') THEN
        ALTER TABLE public.records
            ADD CONSTRAINT records_tenant_id_call_id_fkey
            FOREIGN KEY (tenant_id, call_id) REFERENCES public.calls(tenant_id, id)
            ON DELETE RESTRICT DEFERRABLE INITIALLY IMMEDIATE;
    END IF;

    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'briefs_tenant_id_call_id_fkey') THEN
        ALTER TABLE public.briefs
            ADD CONSTRAINT briefs_tenant_id_call_id_fkey
            FOREIGN KEY (tenant_id, call_id) REFERENCES public.calls(tenant_id, id)
            ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
    END IF;
END
$$;

DROP TRIGGER IF EXISTS trg_records_evidence ON public.records;
CREATE TRIGGER trg_records_evidence
    BEFORE INSERT OR UPDATE ON public.records
    FOR EACH ROW
    EXECUTE FUNCTION public.check_record_evidence();

-- Ownership and least-privilege grants across all 19 tables and tone_sys
ALTER TABLE public.tenants OWNER TO tone_migrator;
ALTER TABLE public.trunks OWNER TO tone_migrator;
ALTER TABLE public.routes OWNER TO tone_migrator;
ALTER TABLE public.entries OWNER TO tone_migrator;
ALTER TABLE public.resources OWNER TO tone_migrator;
ALTER TABLE public.schedules OWNER TO tone_migrator;
ALTER TABLE public.guards OWNER TO tone_migrator;
ALTER TABLE public.schemas OWNER TO tone_migrator;
ALTER TABLE public.records OWNER TO tone_migrator;
ALTER TABLE public.briefs OWNER TO tone_migrator;
ALTER TABLE public.speech_cfg OWNER TO tone_migrator;
ALTER TABLE public.voices OWNER TO tone_migrator;
ALTER TABLE public.calls OWNER TO tone_migrator;
ALTER TABLE public.utterances OWNER TO tone_migrator;
ALTER TABLE public.outbox OWNER TO tone_migrator;
ALTER TABLE public.users OWNER TO tone_migrator;
ALTER TABLE public.devices OWNER TO tone_migrator;
ALTER TABLE public.licenses OWNER TO tone_migrator;
ALTER TABLE public.audits OWNER TO tone_migrator;

GRANT USAGE ON SCHEMA public TO tone_app;
GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE
    public.tenants, public.trunks, public.routes, public.entries, public.resources,
    public.schedules, public.guards, public.schemas, public.records, public.briefs,
    public.speech_cfg, public.voices, public.calls, public.utterances, public.outbox,
    public.users, public.devices, public.licenses, public.audits
    TO tone_app;
GRANT USAGE, SELECT, UPDATE ON ALL SEQUENCES IN SCHEMA public TO tone_app;
GRANT EXECUTE ON ALL FUNCTIONS IN SCHEMA tone_sys TO tone_app;
REVOKE ALL ON SCHEMA tone_parts FROM PUBLIC, tone_app;
