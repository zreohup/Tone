-- 012_omni_tone.sql: Add 'local_omni' to public.provider_creds protocol constraint (15 valid protocols).
-- Zero new public tables; preserves 24/24/24 forced-RLS tables intact.

ALTER TABLE public.provider_creds DROP CONSTRAINT IF EXISTS provider_creds_protocol_chk;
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
    'openai_tts',
    'local_omni'
  ));
