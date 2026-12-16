-- 004_diag_ack.sql: Add acked status, acked_at/acked_by metadata, and active fingerprint index.

ALTER TABLE public.diag_incidents
    ADD COLUMN IF NOT EXISTS acked_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS acked_by TEXT NOT NULL DEFAULT '';

DO $$
DECLARE
    con_name TEXT;
BEGIN
    FOR con_name IN
        SELECT c.conname
        FROM pg_catalog.pg_constraint c
        JOIN pg_catalog.pg_class t ON t.oid = c.conrelid
        JOIN pg_catalog.pg_namespace n ON n.oid = t.relnamespace
        WHERE n.nspname = 'public'
          AND t.relname = 'diag_incidents'
          AND c.contype = 'c'
          AND pg_get_constraintdef(c.oid) ILIKE '%status%'
    LOOP
        EXECUTE format('ALTER TABLE public.diag_incidents DROP CONSTRAINT %I', con_name);
    END LOOP;
    ALTER TABLE public.diag_incidents
        ADD CONSTRAINT diag_incidents_status_check
        CHECK (status IN ('open', 'acked', 'resolved'));
END
$$;

DROP INDEX IF EXISTS public.idx_diag_open_fingerprint;
CREATE UNIQUE INDEX IF NOT EXISTS idx_diag_open_fingerprint
    ON public.diag_incidents (tenant_id, fingerprint)
    WHERE status IN ('open', 'acked');
