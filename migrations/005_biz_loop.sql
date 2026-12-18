-- 005_biz_loop.sql: Wave 8 lossless column extensions, self-contained KB RLS tables,
-- and tone_sys cross-tenant ops/reminder narrow functions (20 -> 22 RLS tables).

-- 1. Lossless column extensions on existing business tables
ALTER TABLE public.speech_cfg
    ADD COLUMN IF NOT EXISTS voice_id TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS system_prompt TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS greeting TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS soothing_text TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS objective TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS strict_cascade BOOLEAN NOT NULL DEFAULT false;

ALTER TABLE public.routes
    ADD COLUMN IF NOT EXISTS system_prompt TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS soothing_text TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS auto_extract BOOLEAN NOT NULL DEFAULT true;

ALTER TABLE public.calls
    ADD COLUMN IF NOT EXISTS ext_call_id TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS batch_id TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS resolution TEXT NOT NULL DEFAULT 'ai_auto',
    ADD COLUMN IF NOT EXISTS guard_hits INT NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS ai_turns INT NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS cust_turns INT NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS summary TEXT NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_calls_tenant_ext_id
    ON public.calls (tenant_id, ext_call_id);
CREATE INDEX IF NOT EXISTS idx_calls_tenant_batch
    ON public.calls (tenant_id, batch_id);

ALTER TABLE public.utterances
    ADD COLUMN IF NOT EXISTS kind TEXT NOT NULL DEFAULT 'speech';

ALTER TABLE public.records
    ADD COLUMN IF NOT EXISTS status TEXT NOT NULL DEFAULT 'new',
    ADD COLUMN IF NOT EXISTS intent TEXT NOT NULL DEFAULT 'medium',
    ADD COLUMN IF NOT EXISTS updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW();

ALTER TABLE public.briefs
    ADD COLUMN IF NOT EXISTS record_id TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS status TEXT NOT NULL DEFAULT 'open',
    ADD COLUMN IF NOT EXISTS outcome_tag TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS latest_note TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS notes_log JSONB NOT NULL DEFAULT '[]'::jsonb,
    ADD COLUMN IF NOT EXISTS remind_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS remind_fired_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS auto_callback BOOLEAN NOT NULL DEFAULT false,
    ADD COLUMN IF NOT EXISTS updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW();

CREATE INDEX IF NOT EXISTS idx_briefs_tenant_sched
    ON public.briefs (tenant_id, status, remind_at);

-- 2. Self-contained knowledge base RLS tables (21: kb_docs, 22: kb_chunks)
CREATE TABLE IF NOT EXISTS public.kb_docs (
    tenant_id  TEXT NOT NULL DEFAULT 'local',
    id         TEXT NOT NULL DEFAULT ('kbd_' || public.tone_id7()),
    title      TEXT NOT NULL,
    kind       TEXT NOT NULL DEFAULT 'markdown' CHECK (kind IN ('markdown', 'txt', 'csv', 'faq')),
    raw_text   TEXT NOT NULL DEFAULT '',
    chunk_cfg  JSONB NOT NULL DEFAULT '{}'::jsonb,
    chunk_cnt  INT NOT NULL DEFAULT 0,
    idx_state  TEXT NOT NULL DEFAULT 'ready',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, id)
);

CREATE INDEX IF NOT EXISTS idx_kb_docs_tenant_updated
    ON public.kb_docs (tenant_id, updated_at DESC);

ALTER TABLE public.kb_docs ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.kb_docs FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS kb_docs_rls ON public.kb_docs;
CREATE POLICY kb_docs_rls ON public.kb_docs
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

ALTER TABLE public.kb_docs OWNER TO tone_migrator;
GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE public.kb_docs TO tone_app;
GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE public.kb_docs TO tone_sys;

CREATE TABLE IF NOT EXISTS public.kb_chunks (
    tenant_id  TEXT NOT NULL DEFAULT 'local',
    id         TEXT NOT NULL DEFAULT ('kbc_' || public.tone_id7()),
    doc_id     TEXT NOT NULL,
    seq        INT NOT NULL,
    heading    TEXT NOT NULL DEFAULT '',
    faq_q      TEXT NOT NULL DEFAULT '',
    content    TEXT NOT NULL,
    fts        tsvector,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, id),
    FOREIGN KEY (tenant_id, doc_id) REFERENCES public.kb_docs(tenant_id, id) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS idx_kb_chunks_tenant_doc
    ON public.kb_chunks (tenant_id, doc_id, seq);
CREATE INDEX IF NOT EXISTS idx_kb_chunks_fts
    ON public.kb_chunks USING GIN (fts);
CREATE INDEX IF NOT EXISTS idx_kb_chunks_trgm
    ON public.kb_chunks USING GIN ((heading || ' ' || faq_q || ' ' || content) gin_trgm_ops);

CREATE OR REPLACE FUNCTION public.kb_chunks_fill_fts()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
BEGIN
    IF NEW.fts IS NULL THEN
        NEW.fts := to_tsvector('simple', coalesce(NEW.heading, '') || ' ' || coalesce(NEW.faq_q, '') || ' ' || coalesce(NEW.content, ''));
    END IF;
    RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS trg_kb_chunks_fill_fts ON public.kb_chunks;
CREATE TRIGGER trg_kb_chunks_fill_fts
    BEFORE INSERT OR UPDATE ON public.kb_chunks
    FOR EACH ROW
    EXECUTE FUNCTION public.kb_chunks_fill_fts();

ALTER TABLE public.kb_chunks ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.kb_chunks FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS kb_chunks_rls ON public.kb_chunks;
CREATE POLICY kb_chunks_rls ON public.kb_chunks
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

ALTER TABLE public.kb_chunks OWNER TO tone_migrator;
GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE public.kb_chunks TO tone_app;
GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE public.kb_chunks TO tone_sys;

-- 3. tone_sys narrow SECURITY DEFINER functions for ops overview and due-brief patrol
CREATE OR REPLACE FUNCTION tone_sys.sys_ops_list_tenants()
RETURNS TABLE (
    tenant_id           TEXT,
    code                TEXT,
    name                TEXT,
    edition             TEXT,
    tier                TEXT,
    status              TEXT,
    group_id            TEXT,
    meta                JSONB,
    balance_micros      BIGINT,
    frozen_micros       BIGINT,
    credit_micros       BIGINT,
    monthly_used_micros BIGINT,
    monthly_cap_micros  BIGINT,
    kb_space_id         BIGINT,
    created_at          TIMESTAMPTZ,
    updated_at          TIMESTAMPTZ,
    user_count          BIGINT,
    active_device_count BIGINT,
    route_count         BIGINT,
    kb_doc_count        BIGINT,
    kb_chunk_count      BIGINT,
    inbound_call_count  BIGINT,
    outbound_call_count BIGINT,
    today_call_count    BIGINT,
    answered_call_count BIGINT,
    record_count        BIGINT,
    open_brief_count    BIGINT,
    sched_brief_count   BIGINT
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
    ORDER BY t.created_at ASC, t.tenant_id ASC;
$$;
ALTER FUNCTION tone_sys.sys_ops_list_tenants() OWNER TO tone_sys;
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
      AND b.status = 'scheduled'
      AND b.remind_at IS NOT NULL
      AND b.remind_at <= COALESCE(p_now, NOW())
      AND b.remind_fired_at IS NULL
    ORDER BY b.tenant_id ASC;
$$;
ALTER FUNCTION tone_sys.sys_due_brief_tenants(TIMESTAMPTZ) OWNER TO tone_sys;
GRANT EXECUTE ON FUNCTION tone_sys.sys_due_brief_tenants(TIMESTAMPTZ) TO tone_app;
