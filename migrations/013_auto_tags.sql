-- 013_auto_tags.sql: Two-tier customer tag definitions (global + dept), customer tag timeline events,
-- and locked_tags protection on entries (26/26/26 forced-RLS tables).

CREATE TABLE IF NOT EXISTS public.tag_defs (
    tenant_id    TEXT NOT NULL DEFAULT 'local',
    id           TEXT NOT NULL DEFAULT ('tag_' || public.tone_id7()),
    dept_id      TEXT NOT NULL DEFAULT '',
    code         TEXT NOT NULL,
    name         TEXT NOT NULL,
    group_code   TEXT NOT NULL DEFAULT '',
    exclusive    BOOLEAN NOT NULL DEFAULT false,
    kind         TEXT NOT NULL DEFAULT 'preset'
                 CHECK (kind IN ('preset', 'candidate')),
    color        TEXT NOT NULL DEFAULT 'lime',
    criteria     TEXT NOT NULL DEFAULT '',
    auto_opt_out BOOLEAN NOT NULL DEFAULT false,
    escalate_im  BOOLEAN NOT NULL DEFAULT false,
    hit_count    BIGINT NOT NULL DEFAULT 0,
    enabled      BOOLEAN NOT NULL DEFAULT true,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, id),
    UNIQUE (tenant_id, dept_id, name),
    FOREIGN KEY (tenant_id) REFERENCES public.tenants(tenant_id) ON DELETE CASCADE
);

ALTER TABLE public.tag_defs ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.tag_defs FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS tag_defs_rls ON public.tag_defs;
CREATE POLICY tag_defs_rls ON public.tag_defs
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

CREATE INDEX IF NOT EXISTS idx_tag_defs_scope
    ON public.tag_defs (tenant_id, dept_id, kind, enabled, hit_count DESC);

CREATE TABLE IF NOT EXISTS public.tag_events (
    tenant_id     TEXT NOT NULL DEFAULT 'local',
    id            TEXT NOT NULL DEFAULT ('tev_' || public.tone_id7()),
    entry_id      TEXT NOT NULL,
    call_id       TEXT NOT NULL DEFAULT '',
    dept_id       TEXT NOT NULL DEFAULT '',
    actor_kind    TEXT NOT NULL
                  CHECK (actor_kind IN ('postcall_auto', 'rule_signal', 'dsbot_im', 'manual', 'tag_merge')),
    actor_name    TEXT NOT NULL DEFAULT '',
    added_tags    JSONB NOT NULL DEFAULT '[]'::jsonb,
    replaced_tags JSONB NOT NULL DEFAULT '[]'::jsonb,
    removed_tags  JSONB NOT NULL DEFAULT '[]'::jsonb,
    after_tags    JSONB NOT NULL DEFAULT '[]'::jsonb,
    utterance_seq INT,
    quote         TEXT NOT NULL DEFAULT '',
    reason        TEXT NOT NULL DEFAULT '',
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, id),
    FOREIGN KEY (tenant_id) REFERENCES public.tenants(tenant_id) ON DELETE CASCADE
);

ALTER TABLE public.tag_events ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.tag_events FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS tag_events_rls ON public.tag_events;
CREATE POLICY tag_events_rls ON public.tag_events
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

CREATE INDEX IF NOT EXISTS idx_tag_events_entry
    ON public.tag_events (tenant_id, entry_id, created_at DESC, id DESC);

ALTER TABLE public.entries
    ADD COLUMN IF NOT EXISTS locked_tags JSONB NOT NULL DEFAULT '[]'::jsonb;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = 'tone_migrator') THEN
        ALTER TABLE public.tag_defs OWNER TO tone_migrator;
        ALTER TABLE public.tag_events OWNER TO tone_migrator;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = 'tone_app') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE public.tag_defs TO tone_app;
        GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE public.tag_events TO tone_app;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = 'tone_sys') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE public.tag_defs TO tone_sys;
        GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE public.tag_events TO tone_sys;
    END IF;
END
$$;
