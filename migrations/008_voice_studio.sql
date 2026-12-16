-- 008_voice_studio.sql: Wave 11 Voice Studio lossless schema evolution on public.voices.
-- Zero new public tables; keeps 23 forced-RLS tables intact.

-- 1. Add tri-modal voice studio columns to public.voices (all idempotent).
ALTER TABLE public.voices ADD COLUMN IF NOT EXISTS source_kind TEXT NOT NULL DEFAULT 'cloned';
ALTER TABLE public.voices ADD COLUMN IF NOT EXISTS engine_kind TEXT NOT NULL DEFAULT 'local_cosy';
ALTER TABLE public.voices ADD COLUMN IF NOT EXISTS target_model TEXT NOT NULL DEFAULT '';
ALTER TABLE public.voices ADD COLUMN IF NOT EXISTS voice_prompt TEXT NOT NULL DEFAULT '';
ALTER TABLE public.voices ADD COLUMN IF NOT EXISTS preview_text TEXT NOT NULL DEFAULT '';
ALTER TABLE public.voices ADD COLUMN IF NOT EXISTS ref_wav_path TEXT NOT NULL DEFAULT '';
ALTER TABLE public.voices ADD COLUMN IF NOT EXISTS ref_transcript TEXT NOT NULL DEFAULT '';
ALTER TABLE public.voices ADD COLUMN IF NOT EXISTS gender TEXT NOT NULL DEFAULT 'female';
ALTER TABLE public.voices ADD COLUMN IF NOT EXISTS lang TEXT NOT NULL DEFAULT 'zh-CN';
ALTER TABLE public.voices ADD COLUMN IF NOT EXISTS tags TEXT[] NOT NULL DEFAULT '{}';
ALTER TABLE public.voices ADD COLUMN IF NOT EXISTS fallback_id TEXT NOT NULL DEFAULT '';
ALTER TABLE public.voices ADD COLUMN IF NOT EXISTS meta JSONB NOT NULL DEFAULT '{}'::jsonb;

-- 2. Backward-compatibility data migration BEFORE adding voices_source_integrity_chk:
--    Reclassify legacy rows lacking cloned evidence (empty auth_doc_hash or snr_db < 15.0)
--    to 'preset' and guarantee non-empty speaker_ref (falling back to id if blank).
UPDATE public.voices
SET
    source_kind = 'preset',
    speaker_ref = CASE WHEN length(trim(speaker_ref)) = 0 THEN id ELSE speaker_ref END
WHERE source_kind = 'cloned'
  AND (length(trim(auth_doc_hash)) = 0 OR snr_db < 15.0);

-- 3. Enum and tri-modal source integrity constraints (idempotent).
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'voices_source_kind_chk') THEN
        ALTER TABLE public.voices
            ADD CONSTRAINT voices_source_kind_chk
            CHECK (source_kind IN ('preset', 'designed', 'cloned'));
    END IF;

    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'voices_engine_kind_chk') THEN
        ALTER TABLE public.voices
            ADD CONSTRAINT voices_engine_kind_chk
            CHECK (engine_kind IN ('local_cosy', 'local_qwen3', 'local_moss', 'moss_cloud', 'doubao_cloud', 'bailian_cloud'));
    END IF;

    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'voices_gender_chk') THEN
        ALTER TABLE public.voices
            ADD CONSTRAINT voices_gender_chk
            CHECK (gender IN ('female', 'male', 'neutral'));
    END IF;

    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'voices_source_integrity_chk') THEN
        ALTER TABLE public.voices
            ADD CONSTRAINT voices_source_integrity_chk
            CHECK (
                (source_kind = 'cloned' AND length(trim(auth_doc_hash)) > 0 AND snr_db >= 15.0)
                OR (source_kind = 'preset' AND length(trim(speaker_ref)) > 0)
                OR (source_kind = 'designed' AND length(trim(voice_prompt)) > 0 AND (length(trim(speaker_ref)) > 0 OR length(trim(ref_wav_path)) > 0))
            );
    END IF;
END $$;

-- 4. Composite lookup index for voice catalog, fallback resolution, and studio listing.
CREATE INDEX IF NOT EXISTS idx_voices_tenant_source_engine
    ON public.voices (tenant_id, enabled, source_kind, engine_kind);
