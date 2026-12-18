-- 010_call_loop.sql: Outbound attempt tracking, route retry policy, queued call recovery index & tone_sys narrow finder.
-- Zero new public tables; keeps 23 forced-RLS tables intact.

ALTER TABLE public.calls
    ADD COLUMN IF NOT EXISTS attempt_no INT NOT NULL DEFAULT 1;

ALTER TABLE public.routes
    ADD COLUMN IF NOT EXISTS max_retries INT NOT NULL DEFAULT 2,
    ADD COLUMN IF NOT EXISTS retry_delay_sec INT NOT NULL DEFAULT 900;

CREATE INDEX IF NOT EXISTS idx_calls_tenant_status
    ON public.calls (tenant_id, status, created_at ASC);

CREATE OR REPLACE FUNCTION tone_sys.sys_queued_call_tenants()
RETURNS TABLE (tenant_id TEXT)
LANGUAGE sql
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
    SELECT DISTINCT c.tenant_id
    FROM public.calls c
    JOIN public.tenants t ON t.tenant_id = c.tenant_id
    WHERE t.status = 'active'
      AND c.direction = 'outbound'
      AND c.status = 'queued'
    ORDER BY c.tenant_id ASC;
$$;

ALTER FUNCTION tone_sys.sys_queued_call_tenants() OWNER TO tone_sys;
REVOKE ALL ON FUNCTION tone_sys.sys_queued_call_tenants() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION tone_sys.sys_queued_call_tenants() TO tone_app;
