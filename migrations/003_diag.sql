-- 003_diag.sql: Multi-tenant diagnostics incident persistence with strict RLS isolation.

CREATE TABLE IF NOT EXISTS public.diag_incidents (
    tenant_id     TEXT NOT NULL DEFAULT 'local',
    id            TEXT NOT NULL DEFAULT public.tone_id7(),
    fingerprint   TEXT NOT NULL,
    source        TEXT NOT NULL DEFAULT 'server',
    severity      TEXT NOT NULL DEFAULT 'warn' CHECK (severity IN ('info', 'warn', 'critical')),
    status        TEXT NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'resolved')),
    component     TEXT NOT NULL,
    error_code    TEXT NOT NULL,
    summary       TEXT NOT NULL,
    detail        TEXT NOT NULL DEFAULT '',
    logs          JSONB NOT NULL DEFAULT '[]'::jsonb,
    client_ip     TEXT NOT NULL DEFAULT '',
    node_or_host  TEXT NOT NULL DEFAULT '',
    device_id     TEXT NOT NULL DEFAULT '',
    device_kind   TEXT NOT NULL DEFAULT '',
    fp_prefix     TEXT NOT NULL DEFAULT '',
    user_id       TEXT NOT NULL DEFAULT '',
    occurrences   INT NOT NULL DEFAULT 1,
    dispatched_at TIMESTAMPTZ,
    dsbot_pending BOOLEAN NOT NULL DEFAULT false,
    thread_key    TEXT NOT NULL DEFAULT '',
    first_seen_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_seen_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    resolved_at   TIMESTAMPTZ,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, id)
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_diag_open_fingerprint
    ON public.diag_incidents (tenant_id, fingerprint) WHERE status = 'open';
CREATE INDEX IF NOT EXISTS idx_diag_tenant_status_seen
    ON public.diag_incidents (tenant_id, status, last_seen_at DESC);

ALTER TABLE public.diag_incidents ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.diag_incidents FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS diag_incidents_rls ON public.diag_incidents;
CREATE POLICY diag_incidents_rls ON public.diag_incidents
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

ALTER TABLE public.diag_incidents OWNER TO tone_migrator;
GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE public.diag_incidents TO tone_app;
