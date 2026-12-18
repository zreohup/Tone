-- 011_dept_queues.sql: Department persona & ambient config, inbound line reservation, and multi-queue scheduling metadata.

CREATE TABLE IF NOT EXISTS public.depts (
    tenant_id     TEXT NOT NULL DEFAULT 'local',
    id            TEXT NOT NULL,
    code          TEXT NOT NULL,
    name          TEXT NOT NULL,
    seat_name     TEXT NOT NULL DEFAULT '值班专员',
    seat_role     TEXT NOT NULL DEFAULT '接待专员',
    persona       TEXT NOT NULL DEFAULT '',
    greeting      TEXT NOT NULL DEFAULT '',
    dialect_mode  TEXT NOT NULL DEFAULT 'mandarin_clear'
                  CHECK (dialect_mode IN ('mandarin_clear', 'match_dialect', 'escalate_heavy')),
    hotwords      JSONB NOT NULL DEFAULT '[]'::jsonb,
    voice_id      TEXT NOT NULL DEFAULT '',
    ambient_kind  TEXT NOT NULL DEFAULT 'office_desk'
                  CHECK (ambient_kind IN ('none', 'hall_soft', 'office_desk', 'room_warm')),
    ambient_db    INT NOT NULL DEFAULT -40 CHECK (ambient_db BETWEEN -56 AND -24),
    kb_id         TEXT NOT NULL DEFAULT '',
    group_id      TEXT NOT NULL DEFAULT '',
    im_policy     TEXT NOT NULL DEFAULT 'actionable'
                  CHECK (im_policy IN ('off', 'urgent_only', 'actionable', 'all')),
    max_inbound   INT NOT NULL DEFAULT 0 CHECK (max_inbound >= 0),
    max_outbound  INT NOT NULL DEFAULT 8 CHECK (max_outbound >= 0),
    priority      INT NOT NULL DEFAULT 10 CHECK (priority BETWEEN 1 AND 100),
    enabled       BOOLEAN NOT NULL DEFAULT true,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, id),
    UNIQUE (tenant_id, code),
    FOREIGN KEY (tenant_id) REFERENCES public.tenants(tenant_id) ON DELETE CASCADE
);

ALTER TABLE public.depts ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.depts FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS depts_rls ON public.depts;
CREATE POLICY depts_rls ON public.depts
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = 'tone_migrator') THEN
        ALTER TABLE public.depts OWNER TO tone_migrator;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = 'tone_app') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE public.depts TO tone_app;
    END IF;
END
$$;

ALTER TABLE public.trunks
    ADD COLUMN IF NOT EXISTS inbound_resv INT NOT NULL DEFAULT 4 CHECK (inbound_resv >= 0);

ALTER TABLE public.routes
    ADD COLUMN IF NOT EXISTS dept_id TEXT NOT NULL DEFAULT '';

ALTER TABLE public.calls
    ADD COLUMN IF NOT EXISTS dept_id   TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS queue_key TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS priority  INT  NOT NULL DEFAULT 10;

ALTER TABLE public.briefs
    ADD COLUMN IF NOT EXISTS dept_id TEXT NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_depts_tenant_enabled
    ON public.depts (tenant_id, enabled, priority DESC);

CREATE INDEX IF NOT EXISTS idx_calls_tenant_queue
    ON public.calls (tenant_id, status, priority DESC, queue_key, created_at ASC);
