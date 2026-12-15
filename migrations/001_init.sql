CREATE EXTENSION IF NOT EXISTS pg_trgm;

-- 1. tenants
CREATE TABLE IF NOT EXISTS tenants (
    tenant_id TEXT NOT NULL DEFAULT 'local' PRIMARY KEY,
    name TEXT NOT NULL,
    edition TEXT NOT NULL DEFAULT 'onprem',
    tier TEXT NOT NULL DEFAULT 'standard',
    status TEXT NOT NULL DEFAULT 'active',
    group_id TEXT NOT NULL DEFAULT '',
    meta JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- 2. trunks
CREATE TABLE IF NOT EXISTS trunks (
    tenant_id TEXT NOT NULL DEFAULT 'local',
    id TEXT NOT NULL,
    name TEXT NOT NULL,
    mode TEXT NOT NULL,
    host TEXT NOT NULL,
    port INT NOT NULL DEFAULT 5060,
    transport TEXT NOT NULL DEFAULT 'udp',
    callers JSONB NOT NULL DEFAULT '[]'::jsonb,
    region TEXT NOT NULL DEFAULT '',
    cps_limit INT NOT NULL DEFAULT 5,
    max_lines INT NOT NULL DEFAULT 30,
    retry_cap_24h INT NOT NULL DEFAULT 3,
    null_cool_sec INT NOT NULL DEFAULT 86400,
    quiet_hours JSONB NOT NULL DEFAULT '[]'::jsonb,
    enabled BOOLEAN NOT NULL DEFAULT true,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, id)
);

-- 3. speech_cfg
CREATE TABLE IF NOT EXISTS speech_cfg (
    tenant_id TEXT NOT NULL DEFAULT 'local',
    id TEXT NOT NULL,
    code TEXT NOT NULL,
    name TEXT NOT NULL,
    is_default BOOLEAN NOT NULL DEFAULT false,
    asr_kind TEXT NOT NULL,
    asr_url TEXT NOT NULL,
    tts_kind TEXT NOT NULL,
    tts_url TEXT NOT NULL,
    speed NUMERIC(4,2) NOT NULL DEFAULT 1.00,
    silence_ms INT NOT NULL DEFAULT 600,
    barge_ms INT NOT NULL DEFAULT 160,
    hotwords JSONB NOT NULL DEFAULT '[]'::jsonb,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, id),
    UNIQUE (tenant_id, code)
);

-- 4. voices
CREATE TABLE IF NOT EXISTS voices (
    tenant_id TEXT NOT NULL DEFAULT 'local',
    id TEXT NOT NULL,
    name TEXT NOT NULL,
    speaker_ref TEXT NOT NULL,
    phrase TEXT NOT NULL DEFAULT '',
    seal_hash TEXT NOT NULL DEFAULT '',
    snr_db NUMERIC(5,2) NOT NULL DEFAULT 0,
    enabled BOOLEAN NOT NULL DEFAULT true,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, id)
);

-- 5. schemas
CREATE TABLE IF NOT EXISTS schemas (
    tenant_id TEXT NOT NULL DEFAULT 'local',
    id TEXT NOT NULL,
    code TEXT NOT NULL,
    title TEXT NOT NULL,
    version INT NOT NULL DEFAULT 1,
    spec JSONB NOT NULL,
    need_evidence BOOLEAN NOT NULL DEFAULT true,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, id),
    UNIQUE (tenant_id, code, version)
);

-- 6. guards
CREATE TABLE IF NOT EXISTS guards (
    tenant_id TEXT NOT NULL DEFAULT 'local',
    id TEXT NOT NULL,
    code TEXT NOT NULL,
    phrases JSONB NOT NULL DEFAULT '[]'::jsonb,
    pattern TEXT NOT NULL DEFAULT '',
    action TEXT NOT NULL,
    reply TEXT NOT NULL DEFAULT '',
    transfer_to TEXT NOT NULL DEFAULT '',
    enabled BOOLEAN NOT NULL DEFAULT true,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, id),
    UNIQUE (tenant_id, code)
);

-- 7. routes
CREATE TABLE IF NOT EXISTS routes (
    tenant_id TEXT NOT NULL DEFAULT 'local',
    id TEXT NOT NULL,
    code TEXT NOT NULL,
    name TEXT NOT NULL,
    direction TEXT NOT NULL CHECK (direction IN ('inbound', 'outbound')),
    did TEXT NOT NULL,
    trunk_id TEXT,
    speech_id TEXT,
    schema_id TEXT,
    voice_id TEXT,
    kb_id TEXT NOT NULL DEFAULT '',
    group_id TEXT NOT NULL DEFAULT '',
    greeting TEXT NOT NULL DEFAULT '',
    enabled BOOLEAN NOT NULL DEFAULT true,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, id),
    UNIQUE (tenant_id, code),
    FOREIGN KEY (tenant_id, trunk_id) REFERENCES trunks(tenant_id, id) ON DELETE RESTRICT,
    FOREIGN KEY (tenant_id, speech_id) REFERENCES speech_cfg(tenant_id, id) ON DELETE RESTRICT,
    FOREIGN KEY (tenant_id, schema_id) REFERENCES schemas(tenant_id, id) ON DELETE RESTRICT,
    FOREIGN KEY (tenant_id, voice_id) REFERENCES voices(tenant_id, id) ON DELETE RESTRICT
);

-- 8. entries
CREATE TABLE IF NOT EXISTS entries (
    tenant_id TEXT NOT NULL DEFAULT 'local',
    id TEXT NOT NULL,
    ext_id TEXT NOT NULL DEFAULT '',
    name TEXT NOT NULL,
    phone TEXT NOT NULL,
    region TEXT NOT NULL DEFAULT '',
    tags TEXT NOT NULL DEFAULT '',
    attrs JSONB NOT NULL DEFAULT '{}'::jsonb,
    opt_out BOOLEAN NOT NULL DEFAULT false,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, id)
);

-- 9. resources
CREATE TABLE IF NOT EXISTS resources (
    tenant_id TEXT NOT NULL DEFAULT 'local',
    id TEXT NOT NULL,
    parent_id TEXT,
    kind TEXT NOT NULL,
    code TEXT NOT NULL,
    name TEXT NOT NULL,
    capacity INT NOT NULL DEFAULT 1,
    meta JSONB NOT NULL DEFAULT '{}'::jsonb,
    active BOOLEAN NOT NULL DEFAULT true,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, id),
    UNIQUE (tenant_id, code)
);

-- 10. schedules
CREATE TABLE IF NOT EXISTS schedules (
    tenant_id TEXT NOT NULL DEFAULT 'local',
    id TEXT NOT NULL,
    resource_id TEXT NOT NULL,
    slot_date DATE NOT NULL,
    slot_window TEXT NOT NULL,
    status TEXT NOT NULL DEFAULT 'OPEN' CHECK (status IN ('OPEN', 'CLOSED', 'PAUSED')),
    quota_total INT NOT NULL DEFAULT 0,
    quota_used INT NOT NULL DEFAULT 0,
    source_rank INT NOT NULL DEFAULT 1 CHECK (source_rank BETWEEN 1 AND 3),
    reason TEXT NOT NULL DEFAULT '',
    updated_by TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, id),
    UNIQUE (tenant_id, resource_id, slot_date, slot_window),
    FOREIGN KEY (tenant_id, resource_id) REFERENCES resources(tenant_id, id) ON DELETE CASCADE
);

-- 11. calls
CREATE TABLE IF NOT EXISTS calls (
    tenant_id TEXT NOT NULL DEFAULT 'local',
    id TEXT NOT NULL,
    route_id TEXT,
    trunk_id TEXT,
    entry_id TEXT,
    direction TEXT NOT NULL CHECK (direction IN ('inbound', 'outbound')),
    caller TEXT NOT NULL,
    callee TEXT NOT NULL,
    status TEXT NOT NULL DEFAULT 'queued',
    started_at TIMESTAMPTZ,
    answered_at TIMESTAMPTZ,
    ended_at TIMESTAMPTZ,
    duration_sec INT NOT NULL DEFAULT 0,
    wav_path TEXT NOT NULL DEFAULT '',
    seal_hash TEXT NOT NULL DEFAULT '',
    hangup_cause TEXT NOT NULL DEFAULT '',
    meta JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, id)
);

-- 12. utterances
CREATE TABLE IF NOT EXISTS utterances (
    tenant_id TEXT NOT NULL DEFAULT 'local',
    call_id TEXT NOT NULL,
    seq INT NOT NULL CHECK (seq >= 0),
    channel SMALLINT NOT NULL CHECK (channel IN (0, 1)),
    start_ms INT NOT NULL CHECK (start_ms >= 0),
    end_ms INT NOT NULL CHECK (end_ms >= start_ms),
    text TEXT NOT NULL,
    confidence NUMERIC(4,3) NOT NULL DEFAULT 1.000,
    audio_hash TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, call_id, seq),
    FOREIGN KEY (tenant_id, call_id) REFERENCES calls(tenant_id, id) ON DELETE CASCADE
);

-- 13. records
CREATE TABLE IF NOT EXISTS records (
    tenant_id TEXT NOT NULL DEFAULT 'local',
    id TEXT NOT NULL,
    call_id TEXT NOT NULL,
    schema_id TEXT NOT NULL,
    entry_id TEXT,
    data JSONB NOT NULL,
    evidence JSONB NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, id),
    FOREIGN KEY (tenant_id, call_id) REFERENCES calls(tenant_id, id) ON DELETE RESTRICT,
    FOREIGN KEY (tenant_id, schema_id) REFERENCES schemas(tenant_id, id) ON DELETE RESTRICT
);

-- 14. briefs
CREATE TABLE IF NOT EXISTS briefs (
    tenant_id TEXT NOT NULL DEFAULT 'local',
    id TEXT NOT NULL,
    call_id TEXT NOT NULL,
    title TEXT NOT NULL,
    summary TEXT NOT NULL,
    level TEXT NOT NULL DEFAULT 'normal',
    tags JSONB NOT NULL DEFAULT '[]'::jsonb,
    group_id TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, id),
    FOREIGN KEY (tenant_id, call_id) REFERENCES calls(tenant_id, id) ON DELETE CASCADE
);

-- 15. outbox
CREATE TABLE IF NOT EXISTS outbox (
    tenant_id TEXT NOT NULL DEFAULT 'local',
    id BIGSERIAL NOT NULL,
    topic TEXT NOT NULL,
    group_id TEXT NOT NULL DEFAULT '',
    dedup_key TEXT NOT NULL,
    payload JSONB NOT NULL,
    status TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'sent', 'failed')),
    attempts INT NOT NULL DEFAULT 0,
    next_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_err TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, id),
    UNIQUE (tenant_id, dedup_key)
);

-- Trigram GIN indexes for text retrieval
CREATE INDEX IF NOT EXISTS idx_entries_name_trgm ON entries USING GIN (name gin_trgm_ops);
CREATE INDEX IF NOT EXISTS idx_entries_phone_trgm ON entries USING GIN (phone gin_trgm_ops);
CREATE INDEX IF NOT EXISTS idx_entries_tags_trgm ON entries USING GIN (tags gin_trgm_ops);
CREATE INDEX IF NOT EXISTS idx_resources_name_trgm ON resources USING GIN (name gin_trgm_ops);
CREATE INDEX IF NOT EXISTS idx_utterances_text_trgm ON utterances USING GIN (text gin_trgm_ops);
CREATE INDEX IF NOT EXISTS idx_briefs_summary_trgm ON briefs USING GIN (summary gin_trgm_ops);

-- Operational B-Tree indexes
CREATE INDEX IF NOT EXISTS idx_entries_tenant_phone ON entries (tenant_id, phone);
CREATE INDEX IF NOT EXISTS idx_schedules_tenant_res_date ON schedules (tenant_id, resource_id, slot_date);
CREATE INDEX IF NOT EXISTS idx_calls_tenant_created ON calls (tenant_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_outbox_tenant_claim ON outbox (tenant_id, status, next_at, id);

-- Kernel-enforced right-channel (channel = 1) customer audio evidence check on records
CREATE OR REPLACE FUNCTION check_record_evidence()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
DECLARE
    item JSONB;
    raw_seq TEXT;
    seq_val INT;
    ch_val SMALLINT;
BEGIN
    IF NEW.evidence IS NULL
       OR jsonb_typeof(NEW.evidence) <> 'array'
       OR jsonb_array_length(NEW.evidence) = 0 THEN
        RAISE EXCEPTION 'right_channel_evidence_required: evidence must be a non-empty JSON array';
    END IF;

    FOR item IN SELECT value FROM jsonb_array_elements(NEW.evidence)
    LOOP
        IF jsonb_typeof(item) <> 'object' OR NOT (item ? 'utterance_seq') THEN
            RAISE EXCEPTION 'right_channel_evidence_required: each item must contain integer utterance_seq';
        END IF;

        IF jsonb_typeof(item->'utterance_seq') <> 'number' THEN
            RAISE EXCEPTION 'right_channel_evidence_required: utterance_seq must be an integer';
        END IF;

        raw_seq := item->>'utterance_seq';
        IF raw_seq IS NULL OR raw_seq !~ '^[0-9]+$' THEN
            RAISE EXCEPTION 'right_channel_evidence_required: utterance_seq % is not a non-negative integer', COALESCE(raw_seq, 'null');
        END IF;

        seq_val := raw_seq::INT;

        SELECT u.channel
          INTO ch_val
          FROM utterances u
         WHERE u.tenant_id = NEW.tenant_id
           AND u.call_id = NEW.call_id
           AND u.seq = seq_val;

        IF NOT FOUND THEN
            RAISE EXCEPTION 'right_channel_evidence_required: utterance_seq % not found for call %', seq_val, NEW.call_id;
        END IF;

        IF ch_val <> 1 THEN
            RAISE EXCEPTION 'right_channel_evidence_required: utterance_seq % belongs to channel % (expected 1)', seq_val, ch_val;
        END IF;
    END LOOP;

    RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS trg_records_evidence ON records;
CREATE TRIGGER trg_records_evidence
    BEFORE INSERT OR UPDATE ON records
    FOR EACH ROW
    EXECUTE FUNCTION check_record_evidence();

-- Row Level Security across all 15 tables
ALTER TABLE tenants ENABLE ROW LEVEL SECURITY;
ALTER TABLE tenants FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS tenants_rls ON tenants;
CREATE POLICY tenants_rls ON tenants USING (tenant_id = current_setting('app.tenant_id', true)) WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

ALTER TABLE trunks ENABLE ROW LEVEL SECURITY;
ALTER TABLE trunks FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS trunks_rls ON trunks;
CREATE POLICY trunks_rls ON trunks USING (tenant_id = current_setting('app.tenant_id', true)) WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

ALTER TABLE routes ENABLE ROW LEVEL SECURITY;
ALTER TABLE routes FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS routes_rls ON routes;
CREATE POLICY routes_rls ON routes USING (tenant_id = current_setting('app.tenant_id', true)) WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

ALTER TABLE entries ENABLE ROW LEVEL SECURITY;
ALTER TABLE entries FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS entries_rls ON entries;
CREATE POLICY entries_rls ON entries USING (tenant_id = current_setting('app.tenant_id', true)) WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

ALTER TABLE resources ENABLE ROW LEVEL SECURITY;
ALTER TABLE resources FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS resources_rls ON resources;
CREATE POLICY resources_rls ON resources USING (tenant_id = current_setting('app.tenant_id', true)) WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

ALTER TABLE schedules ENABLE ROW LEVEL SECURITY;
ALTER TABLE schedules FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS schedules_rls ON schedules;
CREATE POLICY schedules_rls ON schedules USING (tenant_id = current_setting('app.tenant_id', true)) WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

ALTER TABLE guards ENABLE ROW LEVEL SECURITY;
ALTER TABLE guards FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS guards_rls ON guards;
CREATE POLICY guards_rls ON guards USING (tenant_id = current_setting('app.tenant_id', true)) WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

ALTER TABLE schemas ENABLE ROW LEVEL SECURITY;
ALTER TABLE schemas FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS schemas_rls ON schemas;
CREATE POLICY schemas_rls ON schemas USING (tenant_id = current_setting('app.tenant_id', true)) WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

ALTER TABLE records ENABLE ROW LEVEL SECURITY;
ALTER TABLE records FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS records_rls ON records;
CREATE POLICY records_rls ON records USING (tenant_id = current_setting('app.tenant_id', true)) WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

ALTER TABLE briefs ENABLE ROW LEVEL SECURITY;
ALTER TABLE briefs FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS briefs_rls ON briefs;
CREATE POLICY briefs_rls ON briefs USING (tenant_id = current_setting('app.tenant_id', true)) WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

ALTER TABLE speech_cfg ENABLE ROW LEVEL SECURITY;
ALTER TABLE speech_cfg FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS speech_cfg_rls ON speech_cfg;
CREATE POLICY speech_cfg_rls ON speech_cfg USING (tenant_id = current_setting('app.tenant_id', true)) WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

ALTER TABLE voices ENABLE ROW LEVEL SECURITY;
ALTER TABLE voices FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS voices_rls ON voices;
CREATE POLICY voices_rls ON voices USING (tenant_id = current_setting('app.tenant_id', true)) WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

ALTER TABLE calls ENABLE ROW LEVEL SECURITY;
ALTER TABLE calls FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS calls_rls ON calls;
CREATE POLICY calls_rls ON calls USING (tenant_id = current_setting('app.tenant_id', true)) WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

ALTER TABLE utterances ENABLE ROW LEVEL SECURITY;
ALTER TABLE utterances FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS utterances_rls ON utterances;
CREATE POLICY utterances_rls ON utterances USING (tenant_id = current_setting('app.tenant_id', true)) WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

ALTER TABLE outbox ENABLE ROW LEVEL SECURITY;
ALTER TABLE outbox FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS outbox_rls ON outbox;
CREATE POLICY outbox_rls ON outbox USING (tenant_id = current_setting('app.tenant_id', true)) WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

-- Pre-seed default 'local' tenant
SELECT set_config('app.tenant_id', 'local', true);
INSERT INTO tenants (tenant_id, name, edition, tier, status)
VALUES ('local', 'Local Edition', 'onprem', 'flagship', 'active')
ON CONFLICT (tenant_id) DO NOTHING;
