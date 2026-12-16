-- 009_voice_hub.sql: Align public.voices and public.provider_creds across 5 OSS + 4 Cloud + 1 openai_tts slot.
-- Zero new public tables; keeps 23 forced-RLS tables intact.

ALTER TABLE public.voices DROP CONSTRAINT IF EXISTS voices_engine_kind_chk;
ALTER TABLE public.voices ADD CONSTRAINT voices_engine_kind_chk
  CHECK (engine_kind IN (
    'local_cosy',
    'local_qwen3',
    'local_moss',
    'local_ming',
    'local_voxcpm',
    'openai_tts',
    'moss_cloud',
    'doubao_cloud',
    'bailian_cloud',
    'minimax_cloud'
  ));

-- Expand provider_creds.protocol constraint if present so every new local/cloud speech engine can be stored and probed in Vault.
DO $$
DECLARE
  con_name TEXT;
BEGIN
  FOR con_name IN
    SELECT c.conname
    FROM pg_constraint c
    JOIN pg_class t ON t.oid = c.conrelid
    JOIN pg_namespace n ON n.oid = t.relnamespace
    WHERE n.nspname = 'public'
      AND t.relname = 'provider_creds'
      AND c.contype = 'c'
      AND pg_get_constraintdef(c.oid) ILIKE '%protocol%'
  LOOP
    EXECUTE format('ALTER TABLE public.provider_creds DROP CONSTRAINT %I', con_name);
  END LOOP;
END $$;

ALTER TABLE public.provider_creds ADD CONSTRAINT provider_creds_protocol_chk
  CHECK (protocol IN (
    'openai_compat',
    'anthropic_compat',
    'strata_local',
    'doubao_rt',
    'bailian_rt',
    'moss_live',
    'minimax_tts',
    'local_asr',
    'local_tts',
    'local_qwen3',
    'local_moss',
    'local_ming',
    'local_voxcpm',
    'openai_tts'
  ));
