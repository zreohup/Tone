package store

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
)

const OutboxNotifyChannel = "tone_outbox"

var outboxSeq atomic.Uint64

func nullIfEmpty(v string) *string {
	var empty *string
	trimmed := strings.TrimSpace(v)
	if trimmed == "" {
		return empty
	}
	return &trimmed
}

func normalizeJSONObject(raw json.RawMessage) (string, error) {
	if len(strings.TrimSpace(string(raw))) == 0 {
		return "{}", nil
	}
	if !json.Valid(raw) {
		return "", fmt.Errorf("%w: malformed json payload", ErrInvalidArgument)
	}
	return string(raw), nil
}

func normalizeJSONArray(raw json.RawMessage) (string, error) {
	if len(strings.TrimSpace(string(raw))) == 0 {
		return "[]", nil
	}
	if !json.Valid(raw) {
		return "", fmt.Errorf("%w: malformed json array", ErrInvalidArgument)
	}
	return string(raw), nil
}

func marshalStringSlice(items []string) (string, error) {
	if items == nil {
		items = []string{}
	}
	b, err := json.Marshal(items)
	if err != nil {
		return "", fmt.Errorf("marshal string slice: %w", err)
	}
	return string(b), nil
}

func unmarshalStringSlice(raw string) ([]string, error) {
	if strings.TrimSpace(raw) == "" {
		return []string{}, nil
	}
	var out []string
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil, fmt.Errorf("unmarshal string slice: %w", err)
	}
	if out == nil {
		out = []string{}
	}
	return out, nil
}

func escapeLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

// UpsertTenant creates or updates a tenant metadata row under its own RLS context.
func (s *Store) UpsertTenant(ctx context.Context, in Tenant) (Tenant, error) {
	tid := strings.TrimSpace(in.TenantID)
	if tid == "" {
		return Tenant{}, ErrEmptyTenant
	}
	if strings.TrimSpace(in.Name) == "" {
		return Tenant{}, fmt.Errorf("%w: tenant name is required", ErrInvalidArgument)
	}
	edition := strings.TrimSpace(in.Edition)
	if edition == "" {
		edition = "onprem"
	}
	tier := strings.TrimSpace(in.Tier)
	if tier == "" {
		tier = "standard"
	}
	status := strings.TrimSpace(in.Status)
	if status == "" {
		status = "active"
	}
	metaJSON, err := normalizeJSONObject(in.Meta)
	if err != nil {
		return Tenant{}, err
	}

	var out Tenant
	err = s.WithTx(ctx, tid, func(tx pgx.Tx) error {
		var metaStr string
		qErr := tx.QueryRow(ctx, `
			INSERT INTO tenants (tenant_id, name, edition, tier, status, group_id, meta)
			VALUES ($1, $2, $3, $4, $5, $6, $7::text::jsonb)
			ON CONFLICT (tenant_id) DO UPDATE SET
				name = EXCLUDED.name,
				edition = EXCLUDED.edition,
				tier = EXCLUDED.tier,
				status = EXCLUDED.status,
				group_id = EXCLUDED.group_id,
				meta = EXCLUDED.meta,
				updated_at = NOW()
			RETURNING tenant_id, name, edition, tier, status, group_id, meta::text,
			          sip_mode, model_mode, allow_global_fallback, cred_epoch, created_at, updated_at
		`, tid, in.Name, edition, tier, status, in.GroupID, metaJSON).Scan(
			&out.TenantID, &out.Name, &out.Edition, &out.Tier, &out.Status,
			&out.GroupID, &metaStr, &out.SIPMode, &out.ModelMode, &out.AllowGlobalFallback,
			&out.CredEpoch, &out.CreatedAt, &out.UpdatedAt,
		)
		if qErr != nil {
			return fmt.Errorf("upsert tenant: %w", qErr)
		}
		out.Meta = json.RawMessage(metaStr)
		return nil
	})
	return out, err
}

// UpsertTrunk creates or updates a SIP trunk with rate-control and cooldown parameters.
func (s *Store) UpsertTrunk(ctx context.Context, tenantID string, in Trunk) (Trunk, error) {
	return s.UpsertTrunkAs(ctx, tenantID, in, "super_admin")
}

// UpsertTrunkAs creates or updates a SIP trunk while enforcing sip_mode and managed_by governance locks.
func (s *Store) UpsertTrunkAs(ctx context.Context, tenantID string, in Trunk, callerRole string) (Trunk, error) {
	mode := strings.TrimSpace(in.Mode)
	host := strings.TrimSpace(in.Host)
	if strings.TrimSpace(in.ID) == "" || strings.TrimSpace(in.Name) == "" || mode == "" {
		return Trunk{}, fmt.Errorf("%w: trunk id, name, and mode are required", ErrInvalidArgument)
	}
	if mode != "reverse_reg" && host == "" {
		return Trunk{}, fmt.Errorf("%w: trunk host is required unless mode is reverse_reg", ErrInvalidArgument)
	}
	managedBy := strings.TrimSpace(in.ManagedBy)
	if managedBy == "" {
		if isOpsCaller(callerRole) {
			managedBy = "tenant"
		} else {
			managedBy = "tenant"
		}
	}
	if !isOpsCaller(callerRole) && managedBy == "ops" {
		return Trunk{}, ErrOpsManagedLocked
	}
	port := in.Port
	if port <= 0 {
		port = 5060
	}
	transport := strings.TrimSpace(in.Transport)
	if transport == "" {
		transport = "udp"
	}
	cps := in.CPSLimit
	if cps <= 0 {
		cps = 5
	}
	maxLines := in.MaxLines
	if maxLines <= 0 {
		maxLines = 30
	}
	inboundResv := in.InboundResv
	if inboundResv < 0 {
		return Trunk{}, fmt.Errorf("%w: inbound_resv must be >= 0", ErrInvalidArgument)
	}
	retryCap := in.RetryCap24h
	if retryCap <= 0 {
		retryCap = 3
	}
	nullCool := in.NullCoolSec
	if nullCool <= 0 {
		nullCool = 86400
	}
	callersJSON, err := marshalStringSlice(in.Callers)
	if err != nil {
		return Trunk{}, err
	}
	quietJSON, err := normalizeJSONArray(in.QuietHours)
	if err != nil {
		return Trunk{}, err
	}

	var out Trunk
	err = s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		tid := strings.TrimSpace(tenantID)
		if !isOpsCaller(callerRole) {
			var sipMode string
			if mErr := tx.QueryRow(ctx, `SELECT sip_mode FROM tenants WHERE tenant_id = $1`, tid).Scan(&sipMode); mErr != nil {
				if errors.Is(mErr, pgx.ErrNoRows) {
					return ErrNotFound
				}
				return fmt.Errorf("read tenant sip_mode: %w", mErr)
			}
			if sipMode == "ops_managed" {
				return ErrOpsManagedLocked
			}
		}

		var (
			existingManagedBy string
			existingAuthUser  string
			existingSecret    []byte
			existingHint      string
		)
		exErr := tx.QueryRow(ctx, `
			SELECT managed_by, COALESCE(auth_user, ''), secret_enc, secret_hint
			FROM trunks
			WHERE tenant_id = $1 AND id = $2
			FOR UPDATE
		`, tid, strings.TrimSpace(in.ID)).Scan(&existingManagedBy, &existingAuthUser, &existingSecret, &existingHint)
		if exErr == nil {
			if !isOpsCaller(callerRole) && existingManagedBy == "ops" {
				return ErrOpsManagedLocked
			}
			managedBy = existingManagedBy
		} else if !errors.Is(exErr, pgx.ErrNoRows) {
			return fmt.Errorf("lock trunk: %w", exErr)
		}

		authUser := strings.TrimSpace(in.AuthUser)
		if authUser == "" {
			authUser = existingAuthUser
		}
		secretEnc := in.SecretEnc
		secretHint := in.SecretHint
		if len(secretEnc) == 0 {
			secretEnc = existingSecret
			if secretHint == "" {
				secretHint = existingHint
			}
		}

		row := tx.QueryRow(ctx, `
			INSERT INTO trunks (
				tenant_id, id, name, mode, host, port, transport, callers,
				region, cps_limit, max_lines, inbound_resv, retry_cap_24h, null_cool_sec, quiet_hours,
				enabled, auth_user, secret_enc, secret_hint, managed_by
			) VALUES (
				$1, $2, $3, $4, $5, $6, $7, $8::text::jsonb,
				$9, $10, $11, $12, $13, $14, $15::text::jsonb,
				$16, $17, $18, $19, $20
			)
			ON CONFLICT (tenant_id, id) DO UPDATE SET
				name = EXCLUDED.name,
				mode = EXCLUDED.mode,
				host = EXCLUDED.host,
				port = EXCLUDED.port,
				transport = EXCLUDED.transport,
				callers = EXCLUDED.callers,
				region = EXCLUDED.region,
				cps_limit = EXCLUDED.cps_limit,
				max_lines = EXCLUDED.max_lines,
				inbound_resv = EXCLUDED.inbound_resv,
				retry_cap_24h = EXCLUDED.retry_cap_24h,
				null_cool_sec = EXCLUDED.null_cool_sec,
				quiet_hours = EXCLUDED.quiet_hours,
				enabled = EXCLUDED.enabled,
				auth_user = EXCLUDED.auth_user,
				secret_enc = EXCLUDED.secret_enc,
				secret_hint = EXCLUDED.secret_hint,
				config_rev = trunks.config_rev + 1,
				updated_at = NOW()
			RETURNING tenant_id, id, name, mode, host, port, transport, callers::text,
			          region, cps_limit, max_lines, inbound_resv, retry_cap_24h, null_cool_sec, quiet_hours::text,
			          enabled, COALESCE(auth_user, ''),
			          (secret_enc IS NOT NULL AND octet_length(secret_enc) > 0) AS has_secret,
			          secret_hint, managed_by,
			          probe_status, probe_rtt_ms, probe_detail, probe_at,
			          reg_source_addr, reg_contact_uri, reg_user_agent, last_reg_at, reg_expires_at,
			          config_rev, created_at, updated_at
		`, tid, strings.TrimSpace(in.ID), in.Name, mode, host, port, transport, callersJSON,
			in.Region, cps, maxLines, inboundResv, retryCap, nullCool, quietJSON,
			in.Enabled, nullIfEmpty(authUser), secretEnc, secretHint, managedBy,
		)
		var sErr error
		out, sErr = scanTrunkPublic(row)
		if sErr != nil {
			return fmt.Errorf("upsert trunk: %w", sErr)
		}
		if _, nErr := tx.Exec(ctx, "SELECT pg_notify($1, $2)", TrunkChangedNotifyChannel, tid); nErr != nil {
			return fmt.Errorf("notify trunk changed: %w", nErr)
		}
		return nil
	})
	return out, err
}

// UpsertSpeechCfg creates or updates an ASR/TTS speech configuration profile.
func (s *Store) UpsertSpeechCfg(ctx context.Context, tenantID string, in SpeechCfg) (SpeechCfg, error) {
	if strings.TrimSpace(in.ID) == "" || strings.TrimSpace(in.Code) == "" || strings.TrimSpace(in.Name) == "" {
		return SpeechCfg{}, fmt.Errorf("%w: speech_cfg id, code, and name are required", ErrInvalidArgument)
	}
	asrKind := strings.TrimSpace(in.ASRKind)
	if asrKind == "" {
		asrKind = "local"
	}
	asrURL := strings.TrimSpace(in.ASRURL)
	if asrURL == "" {
		asrURL = "http://127.0.0.1:8001"
	}
	ttsKind := strings.TrimSpace(in.TTSKind)
	if ttsKind == "" {
		ttsKind = "local"
	}
	ttsURL := strings.TrimSpace(in.TTSURL)
	if ttsURL == "" {
		ttsURL = "http://127.0.0.1:8002"
	}
	speed := in.Speed
	if speed <= 0 {
		speed = 1.00
	}
	silenceMS := in.SilenceMS
	if silenceMS <= 0 {
		silenceMS = 600
	}
	bargeMS := in.BargeMS
	if bargeMS <= 0 {
		bargeMS = 160
	}
	hotwordsJSON, err := marshalStringSlice(in.Hotwords)
	if err != nil {
		return SpeechCfg{}, err
	}

	var out SpeechCfg
	err = s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		tid := strings.TrimSpace(tenantID)
		if in.IsDefault {
			if _, cErr := tx.Exec(ctx, `
				UPDATE speech_cfg
				SET is_default = false, updated_at = NOW()
				WHERE tenant_id = $1 AND id <> $2 AND is_default = true
			`, tid, in.ID); cErr != nil {
				return fmt.Errorf("clear previous default speech_cfg: %w", cErr)
			}
		}

		var hotwordsRaw string
		qErr := tx.QueryRow(ctx, `
			INSERT INTO speech_cfg (
				tenant_id, id, code, name, is_default, asr_kind, asr_url,
				tts_kind, tts_url, speed, silence_ms, barge_ms, hotwords,
				voice_id, system_prompt, greeting, soothing_text, objective, strict_cascade
			) VALUES (
				$1, $2, $3, $4, $5, $6, $7,
				$8, $9, $10::float8, $11, $12, $13::text::jsonb,
				$14, $15, $16, $17, $18, $19
			)
			ON CONFLICT (tenant_id, id) DO UPDATE SET
				code = EXCLUDED.code,
				name = EXCLUDED.name,
				is_default = EXCLUDED.is_default,
				asr_kind = EXCLUDED.asr_kind,
				asr_url = EXCLUDED.asr_url,
				tts_kind = EXCLUDED.tts_kind,
				tts_url = EXCLUDED.tts_url,
				speed = EXCLUDED.speed,
				silence_ms = EXCLUDED.silence_ms,
				barge_ms = EXCLUDED.barge_ms,
				hotwords = EXCLUDED.hotwords,
				voice_id = EXCLUDED.voice_id,
				system_prompt = EXCLUDED.system_prompt,
				greeting = EXCLUDED.greeting,
				soothing_text = EXCLUDED.soothing_text,
				objective = EXCLUDED.objective,
				strict_cascade = EXCLUDED.strict_cascade,
				updated_at = NOW()
			RETURNING tenant_id, id, code, name, is_default, asr_kind, asr_url,
			          tts_kind, tts_url, speed::float8, silence_ms, barge_ms, hotwords::text,
			          voice_id, system_prompt, greeting, soothing_text, objective, strict_cascade,
			          created_at, updated_at
		`, tid, in.ID, in.Code, in.Name, in.IsDefault, asrKind, asrURL,
			ttsKind, ttsURL, speed, silenceMS, bargeMS, hotwordsJSON,
			in.VoiceID, in.SystemPrompt, in.Greeting, in.SoothingText, in.Objective, in.StrictCascade,
		).Scan(
			&out.TenantID, &out.ID, &out.Code, &out.Name, &out.IsDefault, &out.ASRKind, &out.ASRURL,
			&out.TTSKind, &out.TTSURL, &out.Speed, &out.SilenceMS, &out.BargeMS, &hotwordsRaw,
			&out.VoiceID, &out.SystemPrompt, &out.Greeting, &out.SoothingText, &out.Objective, &out.StrictCascade,
			&out.CreatedAt, &out.UpdatedAt,
		)
		if qErr != nil {
			return fmt.Errorf("upsert speech_cfg: %w", qErr)
		}
		parsedHotwords, uErr := unmarshalStringSlice(hotwordsRaw)
		if uErr != nil {
			return uErr
		}
		out.Hotwords = parsedHotwords
		return nil
	})
	return out, err
}

// UpsertVoice creates or updates a voice speaker reference row.
func (s *Store) UpsertVoice(ctx context.Context, tenantID string, in Voice) (Voice, error) {
	if strings.TrimSpace(in.ID) == "" || strings.TrimSpace(in.Name) == "" {
		return Voice{}, fmt.Errorf("%w: voice id and name are required", ErrInvalidArgument)
	}

	sourceKind := strings.TrimSpace(in.SourceKind)
	if sourceKind == "" {
		if strings.TrimSpace(in.AuthDocHash) == "" && strings.TrimSpace(in.SpeakerRef) != "" {
			sourceKind = "preset"
		} else {
			sourceKind = "cloned"
		}
	}
	if sourceKind == "designed" {
		if strings.TrimSpace(in.SpeakerRef) == "" && strings.TrimSpace(in.RefWAVPath) == "" {
			return Voice{}, fmt.Errorf("%w: designed voice requires speaker_ref or ref_wav_path", ErrInvalidArgument)
		}
	} else if strings.TrimSpace(in.SpeakerRef) == "" {
		return Voice{}, fmt.Errorf("%w: voice id, name, and speaker_ref are required", ErrInvalidArgument)
	}

	role := strings.TrimSpace(in.Role)
	if role == "" {
		role = "tts_clone"
	}
	cosMin := in.CosineMin
	if cosMin <= 0 {
		cosMin = 0.78
	}
	engineKind := strings.TrimSpace(in.EngineKind)
	if engineKind == "" {
		engineKind = "local_cosy"
	}
	gender := strings.TrimSpace(in.Gender)
	if gender == "" {
		gender = "female"
	}
	lang := strings.TrimSpace(in.Lang)
	if lang == "" {
		lang = "zh-CN"
	}
	tags := in.Tags
	if tags == nil {
		tags = []string{}
	}
	metaJSON, err := normalizeJSONObject(in.Meta)
	if err != nil {
		return Voice{}, err
	}

	var out Voice
	err = s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `
			INSERT INTO voices (
				tenant_id, id, name, speaker_ref, phrase, seal_hash, snr_db, enabled,
				role, embedding, cosine_min, auth_doc_hash,
				source_kind, engine_kind, target_model, voice_prompt, preview_text,
				ref_wav_path, ref_transcript, gender, lang, tags, fallback_id, meta
			) VALUES (
				$1, $2, $3, $4, $5, $6, $7::float8, $8,
				$9, $10, $11, $12,
				$13, $14, $15, $16, $17,
				$18, $19, $20, $21, $22, $23, $24::text::jsonb
			)
			ON CONFLICT (tenant_id, id) DO UPDATE SET
				name = EXCLUDED.name,
				speaker_ref = EXCLUDED.speaker_ref,
				phrase = EXCLUDED.phrase,
				seal_hash = EXCLUDED.seal_hash,
				snr_db = EXCLUDED.snr_db,
				enabled = EXCLUDED.enabled,
				role = EXCLUDED.role,
				embedding = COALESCE(EXCLUDED.embedding, voices.embedding),
				cosine_min = EXCLUDED.cosine_min,
				auth_doc_hash = CASE WHEN EXCLUDED.auth_doc_hash <> '' THEN EXCLUDED.auth_doc_hash ELSE voices.auth_doc_hash END,
				source_kind = EXCLUDED.source_kind,
				engine_kind = EXCLUDED.engine_kind,
				target_model = EXCLUDED.target_model,
				voice_prompt = EXCLUDED.voice_prompt,
				preview_text = EXCLUDED.preview_text,
				ref_wav_path = EXCLUDED.ref_wav_path,
				ref_transcript = EXCLUDED.ref_transcript,
				gender = EXCLUDED.gender,
				lang = EXCLUDED.lang,
				tags = EXCLUDED.tags,
				fallback_id = EXCLUDED.fallback_id,
				meta = EXCLUDED.meta
			RETURNING `+voiceSelectCols,
			strings.TrimSpace(tenantID), in.ID, in.Name, in.SpeakerRef, in.Phrase, in.SealHash, in.SNRdB, in.Enabled,
			role, in.Embedding, cosMin, in.AuthDocHash,
			sourceKind, engineKind, in.TargetModel, in.VoicePrompt, in.PreviewText,
			in.RefWAVPath, in.RefTranscript, gender, lang, tags, in.FallbackID, metaJSON,
		)
		v, qErr := scanVoice(row)
		if qErr != nil {
			return fmt.Errorf("upsert voice: %w", qErr)
		}
		out = v
		return nil
	})
	return out, err
}

// UpsertResource creates or updates a schedulable organizational resource.
func (s *Store) UpsertResource(ctx context.Context, tenantID string, in Resource) (Resource, error) {
	if strings.TrimSpace(in.ID) == "" || strings.TrimSpace(in.Kind) == "" ||
		strings.TrimSpace(in.Code) == "" || strings.TrimSpace(in.Name) == "" {
		return Resource{}, fmt.Errorf("%w: resource id, kind, code, and name are required", ErrInvalidArgument)
	}
	capVal := in.Capacity
	if capVal <= 0 {
		capVal = 1
	}
	metaJSON, err := normalizeJSONObject(in.Meta)
	if err != nil {
		return Resource{}, err
	}

	var out Resource
	err = s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		var metaRaw string
		qErr := tx.QueryRow(ctx, `
			INSERT INTO resources (
				tenant_id, id, parent_id, kind, code, name, capacity, meta, active
			) VALUES (
				$1, $2, $3, $4, $5, $6, $7, $8::text::jsonb, $9
			)
			ON CONFLICT (tenant_id, id) DO UPDATE SET
				parent_id = EXCLUDED.parent_id,
				kind = EXCLUDED.kind,
				code = EXCLUDED.code,
				name = EXCLUDED.name,
				capacity = EXCLUDED.capacity,
				meta = EXCLUDED.meta,
				active = EXCLUDED.active,
				updated_at = NOW()
			RETURNING tenant_id, id, COALESCE(parent_id, ''), kind, code, name, capacity, meta::text, active, created_at, updated_at
		`, strings.TrimSpace(tenantID), in.ID, nullIfEmpty(in.ParentID), in.Kind, in.Code, in.Name, capVal, metaJSON, in.Active,
		).Scan(
			&out.TenantID, &out.ID, &out.ParentID, &out.Kind, &out.Code,
			&out.Name, &out.Capacity, &metaRaw, &out.Active, &out.CreatedAt, &out.UpdatedAt,
		)
		if qErr != nil {
			return fmt.Errorf("upsert resource: %w", qErr)
		}
		out.Meta = json.RawMessage(metaRaw)
		return nil
	})
	return out, err
}

type rawSchemaFieldSpec struct {
	Key            string   `json:"key"`
	Label          string   `json:"label"`
	Type           string   `json:"type"`
	DataType       string   `json:"data_type"`
	DataTypeCamel  string   `json:"dataType"`
	Required       bool     `json:"required"`
	NeedEvidence   bool     `json:"need_evidence"`
	NeedEvidCamel  bool     `json:"needEvidence"`
	Options        []string `json:"options"`
	Pattern        string   `json:"pattern"`
}

func parseSchemaFieldList(raw json.RawMessage) ([]SchemaFieldSpec, bool) {
	var elems []json.RawMessage
	if err := json.Unmarshal(raw, &elems); err != nil {
		return nil, false
	}
	fields := make([]SchemaFieldSpec, 0, len(elems))
	for _, elem := range elems {
		trimmed := strings.TrimSpace(string(elem))
		if trimmed == "" || trimmed == "null" {
			continue
		}
		if strings.HasPrefix(trimmed, `"`) {
			var key string
			if err := json.Unmarshal(elem, &key); err == nil {
				key = strings.TrimSpace(key)
				if key != "" {
					fields = append(fields, SchemaFieldSpec{
						Key:      key,
						Label:    key,
						DataType: "text",
					})
				}
			}
			continue
		}
		var rf rawSchemaFieldSpec
		if err := json.Unmarshal(elem, &rf); err != nil {
			continue
		}
		key := strings.TrimSpace(rf.Key)
		label := strings.TrimSpace(rf.Label)
		if key == "" && label == "" {
			continue
		}
		if label == "" {
			label = key
		}
		if key == "" {
			key = label
		}
		dt := strings.TrimSpace(rf.DataType)
		if dt == "" {
			dt = strings.TrimSpace(rf.DataTypeCamel)
		}
		typ := strings.TrimSpace(rf.Type)
		if dt == "" {
			if typ != "" {
				dt = typ
			} else {
				dt = "text"
			}
		}
		fields = append(fields, SchemaFieldSpec{
			Key:          key,
			Label:        label,
			Type:         typ,
			DataType:     dt,
			Required:     rf.Required,
			NeedEvidence: rf.NeedEvidence || rf.NeedEvidCamel,
			Options:      rf.Options,
			Pattern:      strings.TrimSpace(rf.Pattern),
		})
	}
	return fields, true
}

// NormalizeSchemaSpec parses both top-level array `[...]` and object `{"fields":[...]}`
// schema specs into the canonical `{"fields":[...]}` representation while preserving
// non-field legacy JSON Schema objects intact.
func NormalizeSchemaSpec(raw json.RawMessage) (json.RawMessage, []SchemaFieldSpec) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || !json.Valid([]byte(trimmed)) {
		return json.RawMessage(`{"fields":[]}`), nil
	}

	if strings.HasPrefix(trimmed, "[") {
		fields, ok := parseSchemaFieldList([]byte(trimmed))
		if !ok {
			return json.RawMessage(`{"fields":[]}`), nil
		}
		canonical, err := json.Marshal(struct {
			Fields []SchemaFieldSpec `json:"fields"`
		}{Fields: fields})
		if err != nil {
			return json.RawMessage(`{"fields":[]}`), fields
		}
		return json.RawMessage(canonical), fields
	}

	if strings.HasPrefix(trimmed, "{") {
		var obj map[string]json.RawMessage
		if err := json.Unmarshal([]byte(trimmed), &obj); err != nil {
			return json.RawMessage(trimmed), nil
		}
		rawFields, hasFields := obj["fields"]
		if !hasFields {
			return json.RawMessage(trimmed), nil
		}
		fields, ok := parseSchemaFieldList(rawFields)
		if !ok {
			return json.RawMessage(trimmed), nil
		}
		if len(obj) == 1 {
			canonical, mErr := json.Marshal(struct {
				Fields []SchemaFieldSpec `json:"fields"`
			}{Fields: fields})
			if mErr != nil {
				return json.RawMessage(trimmed), fields
			}
			return json.RawMessage(canonical), fields
		}
		fieldsBytes, mErr := json.Marshal(fields)
		if mErr != nil {
			return json.RawMessage(trimmed), fields
		}
		obj["fields"] = json.RawMessage(fieldsBytes)
		canonical, mErr := json.Marshal(obj)
		if mErr != nil {
			return json.RawMessage(trimmed), fields
		}
		return json.RawMessage(canonical), fields
	}

	return json.RawMessage(`{"fields":[]}`), nil
}

// PutSchema registers or updates a versioned structured extraction schema.
func (s *Store) PutSchema(ctx context.Context, tenantID string, in Schema) (Schema, error) {
	code := strings.TrimSpace(in.Code)
	if code == "" || strings.TrimSpace(in.Title) == "" {
		return Schema{}, fmt.Errorf("%w: schema code and title are required", ErrInvalidArgument)
	}
	ver := in.Version
	if ver <= 0 {
		ver = 1
	}
	id := strings.TrimSpace(in.ID)
	if id == "" {
		id = fmt.Sprintf("%s_v%d", code, ver)
	}
	if len(strings.TrimSpace(string(in.Spec))) == 0 || !json.Valid(in.Spec) {
		return Schema{}, fmt.Errorf("%w: valid non-empty schema spec json is required", ErrInvalidArgument)
	}
	normSpec, _ := NormalizeSchemaSpec(in.Spec)

	var out Schema
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		var specRaw string
		qErr := tx.QueryRow(ctx, `
			INSERT INTO schemas (
				tenant_id, id, code, title, version, spec, need_evidence
			) VALUES (
				$1, $2, $3, $4, $5, $6::text::jsonb, $7
			)
			ON CONFLICT (tenant_id, code, version) DO UPDATE SET
				title = EXCLUDED.title,
				spec = EXCLUDED.spec,
				need_evidence = EXCLUDED.need_evidence,
				updated_at = NOW()
			RETURNING tenant_id, id, code, title, version, spec::text, need_evidence, created_at, updated_at
		`, strings.TrimSpace(tenantID), id, code, in.Title, ver, string(normSpec), in.NeedEvidence,
		).Scan(
			&out.TenantID, &out.ID, &out.Code, &out.Title, &out.Version,
			&specRaw, &out.NeedEvidence, &out.CreatedAt, &out.UpdatedAt,
		)
		if qErr != nil {
			return fmt.Errorf("put schema: %w", qErr)
		}
		out.Spec = json.RawMessage(specRaw)
		return nil
	})
	return out, err
}

// PutGuard creates or updates a deterministic safety/routing guard rule.
func (s *Store) PutGuard(ctx context.Context, tenantID string, in Guard) (Guard, error) {
	code := strings.TrimSpace(in.Code)
	if code == "" || strings.TrimSpace(in.Action) == "" {
		return Guard{}, fmt.Errorf("%w: guard code and action are required", ErrInvalidArgument)
	}
	id := strings.TrimSpace(in.ID)
	if id == "" {
		id = code
	}
	phrasesJSON, err := marshalStringSlice(in.Phrases)
	if err != nil {
		return Guard{}, err
	}
	aliasesJSON, err := marshalStringSlice(in.Aliases)
	if err != nil {
		return Guard{}, err
	}
	phase := strings.TrimSpace(in.Phase)
	if phase == "" {
		phase = "partial_asr"
	}

	var out Guard
	err = s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		var phrasesRaw, aliasesRaw string
		qErr := tx.QueryRow(ctx, `
			INSERT INTO guards (
				tenant_id, id, code, phrases, pattern, action, reply, transfer_to, enabled, phase, aliases
			) VALUES (
				$1, $2, $3, $4::text::jsonb, $5, $6, $7, $8, $9, $10, $11::text::jsonb
			)
			ON CONFLICT (tenant_id, code) DO UPDATE SET
				phrases = EXCLUDED.phrases,
				pattern = EXCLUDED.pattern,
				action = EXCLUDED.action,
				reply = EXCLUDED.reply,
				transfer_to = EXCLUDED.transfer_to,
				enabled = EXCLUDED.enabled,
				phase = EXCLUDED.phase,
				aliases = EXCLUDED.aliases,
				updated_at = NOW()
			RETURNING tenant_id, id, code, phrases::text, pattern, action, reply, transfer_to, enabled, phase, aliases::text, created_at, updated_at
		`, strings.TrimSpace(tenantID), id, code, phrasesJSON, in.Pattern, in.Action, in.Reply, in.TransferTo, in.Enabled, phase, aliasesJSON,
		).Scan(
			&out.TenantID, &out.ID, &out.Code, &phrasesRaw, &out.Pattern,
			&out.Action, &out.Reply, &out.TransferTo, &out.Enabled, &out.Phase, &aliasesRaw, &out.CreatedAt, &out.UpdatedAt,
		)
		if qErr != nil {
			return fmt.Errorf("put guard: %w", qErr)
		}
		parsedPhrases, uErr := unmarshalStringSlice(phrasesRaw)
		if uErr != nil {
			return uErr
		}
		parsedAliases, aErr := unmarshalStringSlice(aliasesRaw)
		if aErr != nil {
			return aErr
		}
		out.Phrases = parsedPhrases
		out.Aliases = parsedAliases
		return nil
	})
	return out, err
}

// BindRoute creates or updates an inbound/outbound call route bound to tenant-owned assets.
func (s *Store) BindRoute(ctx context.Context, tenantID string, in Route) (Route, error) {
	code := strings.TrimSpace(in.Code)
	if code == "" || strings.TrimSpace(in.Name) == "" || strings.TrimSpace(in.DID) == "" {
		return Route{}, fmt.Errorf("%w: route code, name, and did are required", ErrInvalidArgument)
	}
	if in.Direction != "inbound" && in.Direction != "outbound" {
		return Route{}, fmt.Errorf("%w: direction must be inbound or outbound", ErrInvalidArgument)
	}
	id := strings.TrimSpace(in.ID)
	if id == "" {
		id = code
	}
	maxRetries, retryDelaySec := normalizeRouteRetry(in.MaxRetries, in.RetryDelaySec)

	var out Route
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		qErr := tx.QueryRow(ctx, `
			INSERT INTO routes (
				tenant_id, id, code, name, direction, did,
				trunk_id, dept_id, speech_id, schema_id, voice_id,
				kb_id, group_id, greeting, system_prompt, soothing_text, auto_extract, enabled,
				max_retries, retry_delay_sec
			) VALUES (
				$1, $2, $3, $4, $5, $6,
				$7, $8, $9, $10, $11,
				$12, $13, $14, $15, $16, $17, $18,
				$19, $20
			)
			ON CONFLICT (tenant_id, code) DO UPDATE SET
				name = EXCLUDED.name,
				direction = EXCLUDED.direction,
				did = EXCLUDED.did,
				trunk_id = EXCLUDED.trunk_id,
				dept_id = EXCLUDED.dept_id,
				speech_id = EXCLUDED.speech_id,
				schema_id = EXCLUDED.schema_id,
				voice_id = EXCLUDED.voice_id,
				kb_id = EXCLUDED.kb_id,
				group_id = EXCLUDED.group_id,
				greeting = EXCLUDED.greeting,
				system_prompt = EXCLUDED.system_prompt,
				soothing_text = EXCLUDED.soothing_text,
				auto_extract = EXCLUDED.auto_extract,
				enabled = EXCLUDED.enabled,
				max_retries = EXCLUDED.max_retries,
				retry_delay_sec = EXCLUDED.retry_delay_sec,
				updated_at = NOW()
			RETURNING tenant_id, id, code, name, direction, did,
			          COALESCE(trunk_id, ''), dept_id, COALESCE(speech_id, ''), COALESCE(schema_id, ''), COALESCE(voice_id, ''),
			          kb_id, group_id, greeting, system_prompt, soothing_text, auto_extract, enabled,
			          max_retries, retry_delay_sec, created_at, updated_at
		`, strings.TrimSpace(tenantID), id, code, in.Name, in.Direction, in.DID,
			nullIfEmpty(in.TrunkID), strings.TrimSpace(in.DeptID), nullIfEmpty(in.SpeechID), nullIfEmpty(in.SchemaID), nullIfEmpty(in.VoiceID),
			in.KBID, in.GroupID, in.Greeting, in.SystemPrompt, in.SoothingText, in.AutoExtract, in.Enabled,
			maxRetries, retryDelaySec,
		).Scan(
			&out.TenantID, &out.ID, &out.Code, &out.Name, &out.Direction, &out.DID,
			&out.TrunkID, &out.DeptID, &out.SpeechID, &out.SchemaID, &out.VoiceID,
			&out.KBID, &out.GroupID, &out.Greeting, &out.SystemPrompt, &out.SoothingText, &out.AutoExtract, &out.Enabled,
			&out.MaxRetries, &out.RetryDelaySec, &out.CreatedAt, &out.UpdatedAt,
		)
		if qErr != nil {
			return fmt.Errorf("bind route: %w", qErr)
		}
		return nil
	})
	return out, err
}

// UpsertEntry creates or updates an address-book contact entry.
func (s *Store) UpsertEntry(ctx context.Context, tenantID string, in Entry) (Entry, error) {
	if strings.TrimSpace(in.ID) == "" || strings.TrimSpace(in.Name) == "" || strings.TrimSpace(in.Phone) == "" {
		return Entry{}, fmt.Errorf("%w: entry id, name, and phone are required", ErrInvalidArgument)
	}
	attrsJSON, err := normalizeJSONObject(in.Attrs)
	if err != nil {
		return Entry{}, err
	}

	tz := strings.TrimSpace(in.Timezone)
	if tz == "" {
		tz = "Asia/Shanghai"
	}
	gm := strings.TrimSpace(in.GateMode)
	if gm == "" {
		gm = "open"
	}

	var out Entry
	err = s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		var attrsRaw string
		qErr := tx.QueryRow(ctx, `
			INSERT INTO entries (
				tenant_id, id, ext_id, name, phone, region, tags, attrs, opt_out, timezone, gate_mode, voice_id
			) VALUES (
				$1, $2, $3, $4, $5, $6, $7, $8::text::jsonb, $9, $10, $11, $12
			)
			ON CONFLICT (tenant_id, id) DO UPDATE SET
				ext_id = EXCLUDED.ext_id,
				name = EXCLUDED.name,
				phone = EXCLUDED.phone,
				region = EXCLUDED.region,
				tags = EXCLUDED.tags,
				attrs = EXCLUDED.attrs,
				opt_out = EXCLUDED.opt_out,
				timezone = EXCLUDED.timezone,
				gate_mode = EXCLUDED.gate_mode,
				voice_id = EXCLUDED.voice_id,
				updated_at = NOW()
			RETURNING tenant_id, id, ext_id, name, phone, region, tags, attrs::text, opt_out, timezone, gate_mode, COALESCE(voice_id, ''), created_at, updated_at
		`, strings.TrimSpace(tenantID), in.ID, in.ExtID, in.Name, in.Phone, in.Region, in.Tags, attrsJSON, in.OptOut, tz, gm, nullIfEmpty(in.VoiceID),
		).Scan(
			&out.TenantID, &out.ID, &out.ExtID, &out.Name, &out.Phone,
			&out.Region, &out.Tags, &attrsRaw, &out.OptOut, &out.Timezone, &out.GateMode, &out.VoiceID, &out.CreatedAt, &out.UpdatedAt,
		)
		if qErr != nil {
			return fmt.Errorf("upsert entry: %w", qErr)
		}
		out.Attrs = json.RawMessage(attrsRaw)
		return nil
	})
	return out, err
}

// FindEntries searches entries within the tenant using GIN-accelerated pg_trgm (%) similarity and ILIKE matching.
func (s *Store) FindEntries(ctx context.Context, tenantID string, q EntryQuery) ([]Entry, error) {
	limit := q.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}
	kw := strings.TrimSpace(q.Query)
	region := strings.TrimSpace(q.Region)

	var list []Entry
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		tid := strings.TrimSpace(tenantID)
		var (
			rows pgx.Rows
			qErr error
		)
		if kw == "" {
			rows, qErr = tx.Query(ctx, `
				SELECT tenant_id, id, ext_id, name, phone, region, tags, attrs::text, opt_out, timezone, gate_mode, COALESCE(voice_id, ''), created_at, updated_at
				FROM entries
				WHERE tenant_id = $1
				  AND ($2 = '' OR region = $2)
				  AND (NOT $3 OR opt_out = false)
				ORDER BY updated_at DESC, id ASC
				LIMIT $4
			`, tid, region, q.ExcludeOptOut, limit)
		} else {
			likePat := "%" + escapeLike(kw) + "%"
			rows, qErr = tx.Query(ctx, `
				SELECT tenant_id, id, ext_id, name, phone, region, tags, attrs::text, opt_out, timezone, gate_mode, COALESCE(voice_id, ''), created_at, updated_at
				FROM entries
				WHERE tenant_id = $1
				  AND ($2 = '' OR region = $2)
				  AND (NOT $3 OR opt_out = false)
				  AND (
				      name ILIKE $4 ESCAPE '\'
				      OR phone ILIKE $4 ESCAPE '\'
				      OR tags ILIKE $4 ESCAPE '\'
				      OR name % $5
				      OR phone % $5
				      OR tags % $5
				  )
				ORDER BY GREATEST(
					similarity(name, $5),
					similarity(phone, $5),
					similarity(tags, $5)
				) DESC, updated_at DESC, id ASC
				LIMIT $6
			`, tid, region, q.ExcludeOptOut, likePat, kw, limit)
		}
		if qErr != nil {
			return fmt.Errorf("find entries: %w", qErr)
		}
		defer rows.Close()

		list = []Entry{}
		for rows.Next() {
			var (
				item     Entry
				attrsRaw string
			)
			if sErr := rows.Scan(
				&item.TenantID, &item.ID, &item.ExtID, &item.Name, &item.Phone,
				&item.Region, &item.Tags, &attrsRaw, &item.OptOut, &item.Timezone, &item.GateMode, &item.VoiceID, &item.CreatedAt, &item.UpdatedAt,
			); sErr != nil {
				return fmt.Errorf("scan entry: %w", sErr)
			}
			item.Attrs = json.RawMessage(attrsRaw)
			list = append(list, item)
		}
		if rErr := rows.Err(); rErr != nil {
			return fmt.Errorf("iterate entries: %w", rErr)
		}
		return nil
	})
	return list, err
}

// GetSchedules lists tenant schedule slots filtered by resource, date range, and status.
func (s *Store) GetSchedules(ctx context.Context, tenantID string, filter ScheduleFilter) ([]Schedule, error) {
	if filter.FromDate != "" {
		if _, err := time.Parse("2006-01-02", filter.FromDate); err != nil {
			return nil, fmt.Errorf("%w: invalid from_date %q", ErrInvalidArgument, filter.FromDate)
		}
	}
	if filter.ToDate != "" {
		if _, err := time.Parse("2006-01-02", filter.ToDate); err != nil {
			return nil, fmt.Errorf("%w: invalid to_date %q", ErrInvalidArgument, filter.ToDate)
		}
	}

	var list []Schedule
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, `
			SELECT tenant_id, id, resource_id, TO_CHAR(slot_date, 'YYYY-MM-DD'), slot_window,
			       status, quota_total, quota_used, source_rank, reason, updated_by, created_at, updated_at
			FROM schedules
			WHERE tenant_id = $1
			  AND ($2 = '' OR resource_id = $2)
			  AND ($3 = '' OR slot_date >= NULLIF($3, '')::date)
			  AND ($4 = '' OR slot_date <= NULLIF($4, '')::date)
			  AND ($5 = '' OR status = $5)
			ORDER BY slot_date ASC, slot_window ASC, id ASC
		`, strings.TrimSpace(tenantID), strings.TrimSpace(filter.ResourceID),
			strings.TrimSpace(filter.FromDate), strings.TrimSpace(filter.ToDate), strings.TrimSpace(filter.Status),
		)
		if qErr != nil {
			return fmt.Errorf("get schedules: %w", qErr)
		}
		defer rows.Close()

		list = []Schedule{}
		for rows.Next() {
			var item Schedule
			if sErr := rows.Scan(
				&item.TenantID, &item.ID, &item.ResourceID, &item.SlotDate, &item.SlotWindow,
				&item.Status, &item.QuotaTotal, &item.QuotaUsed, &item.SourceRank,
				&item.Reason, &item.UpdatedBy, &item.CreatedAt, &item.UpdatedAt,
			); sErr != nil {
				return fmt.Errorf("scan schedule: %w", sErr)
			}
			list = append(list, item)
		}
		if rErr := rows.Err(); rErr != nil {
			return fmt.Errorf("iterate schedules: %w", rErr)
		}
		return nil
	})
	return list, err
}

// PutSchedule upserts a resource slot while enforcing source_rank precedence under FOR UPDATE
// and atomically enqueuing a schedule.closed outbox event whenever status transitions OPEN -> CLOSED.
func (s *Store) PutSchedule(ctx context.Context, tenantID string, in Schedule) (PutScheduleResult, error) {
	resID := strings.TrimSpace(in.ResourceID)
	slotDate := strings.TrimSpace(in.SlotDate)
	slotWin := strings.TrimSpace(in.SlotWindow)
	if resID == "" || slotDate == "" || slotWin == "" {
		return PutScheduleResult{}, fmt.Errorf("%w: resource_id, slot_date, and slot_window are required", ErrInvalidArgument)
	}
	if _, err := time.Parse("2006-01-02", slotDate); err != nil {
		return PutScheduleResult{}, fmt.Errorf("%w: slot_date must be YYYY-MM-DD", ErrInvalidArgument)
	}
	status := strings.TrimSpace(in.Status)
	if status == "" {
		status = "OPEN"
	}
	if status != "OPEN" && status != "CLOSED" && status != "PAUSED" {
		return PutScheduleResult{}, fmt.Errorf("%w: invalid schedule status %q", ErrInvalidArgument, status)
	}
	rank := in.SourceRank
	if rank == 0 {
		rank = 1
	}
	if rank < 1 || rank > 3 {
		return PutScheduleResult{}, fmt.Errorf("%w: source_rank %d must be between 1 and 3", ErrInvalidArgument, rank)
	}
	id := strings.TrimSpace(in.ID)
	if id == "" {
		id = fmt.Sprintf("sch_%s_%s_%s", resID, slotDate, slotWin)
	}

	var out PutScheduleResult
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		tid := strings.TrimSpace(tenantID)
		var (
			existingStatus string
			existingRank   int
			hasExisting    bool
		)
		lockErr := tx.QueryRow(ctx, `
			SELECT status, source_rank
			FROM schedules
			WHERE tenant_id = $1 AND resource_id = $2 AND slot_date = $3::date AND slot_window = $4
			FOR UPDATE
		`, tid, resID, slotDate, slotWin).Scan(&existingStatus, &existingRank)
		if lockErr == nil {
			hasExisting = true
			if existingRank > rank {
				return fmt.Errorf("%w: existing rank %d rejects rank %d", ErrRankLocked, existingRank, rank)
			}
		} else if !errors.Is(lockErr, pgx.ErrNoRows) {
			return fmt.Errorf("lock schedule slot: %w", lockErr)
		}

		qErr := tx.QueryRow(ctx, `
			INSERT INTO schedules (
				tenant_id, id, resource_id, slot_date, slot_window,
				status, quota_total, quota_used, source_rank, reason, updated_by
			) VALUES (
				$1, $2, $3, $4::date, $5,
				$6, $7, $8, $9, $10, $11
			)
			ON CONFLICT (tenant_id, resource_id, slot_date, slot_window) DO UPDATE SET
				status = EXCLUDED.status,
				quota_total = EXCLUDED.quota_total,
				quota_used = EXCLUDED.quota_used,
				source_rank = EXCLUDED.source_rank,
				reason = EXCLUDED.reason,
				updated_by = EXCLUDED.updated_by,
				updated_at = NOW()
			RETURNING tenant_id, id, resource_id, TO_CHAR(slot_date, 'YYYY-MM-DD'), slot_window,
			          status, quota_total, quota_used, source_rank, reason, updated_by, created_at, updated_at
		`, tid, id, resID, slotDate, slotWin,
			status, in.QuotaTotal, in.QuotaUsed, rank, in.Reason, in.UpdatedBy,
		).Scan(
			&out.Schedule.TenantID, &out.Schedule.ID, &out.Schedule.ResourceID,
			&out.Schedule.SlotDate, &out.Schedule.SlotWindow, &out.Schedule.Status,
			&out.Schedule.QuotaTotal, &out.Schedule.QuotaUsed, &out.Schedule.SourceRank,
			&out.Schedule.Reason, &out.Schedule.UpdatedBy, &out.Schedule.CreatedAt, &out.Schedule.UpdatedAt,
		)
		if qErr != nil {
			return fmt.Errorf("upsert schedule: %w", qErr)
		}

		if hasExisting && existingStatus == "OPEN" && out.Schedule.Status == "CLOSED" {
			payloadBytes, mErr := json.Marshal(map[string]any{
				"schedule_id": out.Schedule.ID,
				"resource_id": out.Schedule.ResourceID,
				"slot_date":   out.Schedule.SlotDate,
				"slot_window": out.Schedule.SlotWindow,
				"prev_status": existingStatus,
				"status":      out.Schedule.Status,
				"source_rank": out.Schedule.SourceRank,
				"reason":      out.Schedule.Reason,
				"updated_by":  out.Schedule.UpdatedBy,
			})
			if mErr != nil {
				return fmt.Errorf("marshal schedule.closed payload: %w", mErr)
			}
			seq := outboxSeq.Add(1)
			dedupKey := fmt.Sprintf("schedule.closed:%s:%s:%s:%d:%d",
				out.Schedule.ResourceID, out.Schedule.SlotDate, out.Schedule.SlotWindow,
				time.Now().UTC().UnixNano(), seq,
			)
			if oErr := tx.QueryRow(ctx, `
				INSERT INTO outbox (tenant_id, topic, group_id, dedup_key, payload, status)
				VALUES ($1, 'schedule.closed', '', $2, $3::text::jsonb, 'pending')
				RETURNING id
			`, tid, dedupKey, string(payloadBytes)).Scan(&out.OutboxID); oErr != nil {
				return fmt.Errorf("enqueue schedule.closed outbox: %w", oErr)
			}
			if _, nErr := tx.Exec(ctx, "SELECT pg_notify($1, $2)", OutboxNotifyChannel, tid); nErr != nil {
				return fmt.Errorf("notify schedule.closed outbox: %w", nErr)
			}
		}
		return nil
	})
	return out, err
}

// CreateCall inserts a new call session record.
func (s *Store) CreateCall(ctx context.Context, tenantID string, in Call) (Call, error) {
	if strings.TrimSpace(in.ID) == "" || strings.TrimSpace(in.Caller) == "" || strings.TrimSpace(in.Callee) == "" {
		return Call{}, fmt.Errorf("%w: call id, caller, and callee are required", ErrInvalidArgument)
	}
	if in.Direction != "inbound" && in.Direction != "outbound" {
		return Call{}, fmt.Errorf("%w: call direction must be inbound or outbound", ErrInvalidArgument)
	}
	status := strings.TrimSpace(in.Status)
	if status == "" {
		status = "queued"
	}
	gateState := strings.TrimSpace(in.GateState)
	if gateState == "" {
		gateState = "open"
	}
	metaJSON, err := normalizeJSONObject(in.Meta)
	if err != nil {
		return Call{}, err
	}
	protJSON, err := normalizeJSONObject(in.ProtectedMeta)
	if err != nil {
		return Call{}, err
	}
	sealJSON, err := normalizeJSONObject(in.SealManifest)
	if err != nil {
		return Call{}, err
	}

	tid := strings.TrimSpace(tenantID)
	wmTag := in.WMTag32
	if wmTag == 0 && len(in.ID) == 36 {
		sum := sha256.Sum256([]byte(tid + "|" + in.ID))
		wmTag = int32(binary.BigEndian.Uint32(sum[0:4]))
	}

	resolution := strings.TrimSpace(in.Resolution)
	if resolution == "" {
		resolution = "ai_auto"
	}
	priority := in.Priority
	if priority <= 0 {
		priority = 10
	}

	var out Call
	err = s.WithTx(ctx, tid, func(tx pgx.Tx) error {
		var metaRaw, protRaw, sealRaw string
		qErr := tx.QueryRow(ctx, `
			INSERT INTO calls (
				tenant_id, id, ext_call_id, batch_id, route_id, trunk_id, entry_id, dept_id, queue_key, priority, direction, caller, callee,
				status, resolution, guard_hits, ai_turns, cust_turns, summary,
				started_at, answered_at, ended_at, duration_sec,
				wav_path, seal_hash, hangup_cause, meta,
				wm_tag32, gate_state, protected_meta, lease_id, reserved_micros, cost_micros, seal_bits, seal_manifest
			) VALUES (
				$1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13,
				$14, $15, $16, $17, $18, $19,
				$20, $21, $22, $23,
				$24, $25, $26, $27::text::jsonb,
				$28, $29, $30::text::jsonb, $31, $32, $33, $34, $35::text::jsonb
			)
			RETURNING tenant_id, id, ext_call_id, batch_id, COALESCE(route_id, ''), COALESCE(trunk_id, ''), COALESCE(entry_id, ''),
			          dept_id, queue_key, priority,
			          direction, caller, callee, status, resolution, guard_hits, ai_turns, cust_turns, summary,
			          started_at, answered_at, ended_at,
			          duration_sec, wav_path, seal_hash, hangup_cause, meta::text,
			          wm_tag32, gate_state, protected_meta::text, lease_id, reserved_micros, cost_micros, seal_bits, seal_manifest::text,
			          created_at
		`, tid, in.ID, in.ExtCallID, in.BatchID, nullIfEmpty(in.RouteID), nullIfEmpty(in.TrunkID), nullIfEmpty(in.EntryID),
			strings.TrimSpace(in.DeptID), strings.TrimSpace(in.QueueKey), priority,
			in.Direction, in.Caller, in.Callee, status, resolution, in.GuardHits, in.AITurns, in.CustTurns, in.Summary,
			in.StartedAt, in.AnsweredAt, in.EndedAt, in.DurationSec,
			in.WAVPath, in.SealHash, in.HangupCause, metaJSON,
			wmTag, gateState, protJSON, in.LeaseID, in.ReservedMicros, in.CostMicros, in.SealBits, sealJSON,
		).Scan(
			&out.TenantID, &out.ID, &out.ExtCallID, &out.BatchID, &out.RouteID, &out.TrunkID, &out.EntryID,
			&out.DeptID, &out.QueueKey, &out.Priority,
			&out.Direction, &out.Caller, &out.Callee, &out.Status, &out.Resolution, &out.GuardHits, &out.AITurns, &out.CustTurns, &out.Summary,
			&out.StartedAt, &out.AnsweredAt, &out.EndedAt, &out.DurationSec,
			&out.WAVPath, &out.SealHash, &out.HangupCause, &metaRaw,
			&out.WMTag32, &out.GateState, &protRaw, &out.LeaseID, &out.ReservedMicros, &out.CostMicros, &out.SealBits, &sealRaw,
			&out.CreatedAt,
		)
		if qErr != nil {
			return fmt.Errorf("create call: %w", qErr)
		}
		out.Meta = json.RawMessage(metaRaw)
		out.ProtectedMeta = json.RawMessage(protRaw)
		out.SealManifest = json.RawMessage(sealRaw)
		return nil
	})
	return out, err
}

// ListCalls retrieves call logs within the tenant ordered from newest to oldest.
func (s *Store) ListCalls(ctx context.Context, tenantID string, filter CallFilter) ([]Call, error) {
	limit := filter.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}
	offset := filter.Offset
	if offset < 0 {
		offset = 0
	}
	kw := strings.TrimSpace(filter.Query)
	likePat := ""
	if kw != "" {
		likePat = "%" + escapeLike(kw) + "%"
	}

	var list []Call
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, `
			SELECT tenant_id, id, ext_call_id, batch_id, COALESCE(route_id, ''), COALESCE(trunk_id, ''), COALESCE(entry_id, ''),
			       dept_id, queue_key, priority,
			       direction, caller, callee, status, resolution, guard_hits, ai_turns, cust_turns, summary,
			       started_at, answered_at, ended_at,
			       duration_sec, wav_path, seal_hash, hangup_cause, meta::text,
			       wm_tag32, gate_state, protected_meta::text, lease_id, reserved_micros, cost_micros, seal_bits, seal_manifest::text,
			       created_at
			FROM calls
			WHERE tenant_id = $1
			  AND ($2 = '' OR status = $2)
			  AND ($3 = '' OR direction = $3)
			  AND ($4 = '' OR entry_id = $4)
			  AND ($5 = '' OR batch_id = $5)
			  AND ($6 = '' OR resolution = $6)
			  AND ($7 = '' OR caller ILIKE $7 ESCAPE '\' OR callee ILIKE $7 ESCAPE '\' OR ext_call_id ILIKE $7 ESCAPE '\' OR summary ILIKE $7 ESCAPE '\')
			  AND ($8::timestamptz IS NULL OR created_at >= $8)
			  AND ($9::timestamptz IS NULL OR created_at <= $9)
			ORDER BY created_at DESC, id DESC
			LIMIT $10 OFFSET $11
		`, strings.TrimSpace(tenantID), strings.TrimSpace(filter.Status),
			strings.TrimSpace(filter.Direction), strings.TrimSpace(filter.EntryID),
			strings.TrimSpace(filter.BatchID), strings.TrimSpace(filter.Resolution),
			likePat, filter.From, filter.To,
			limit, offset,
		)
		if qErr != nil {
			return fmt.Errorf("list calls: %w", qErr)
		}
		defer rows.Close()

		list = []Call{}
		for rows.Next() {
			var (
				item    Call
				metaRaw string
				protRaw string
				sealRaw string
			)
			if sErr := rows.Scan(
				&item.TenantID, &item.ID, &item.ExtCallID, &item.BatchID, &item.RouteID, &item.TrunkID, &item.EntryID,
				&item.DeptID, &item.QueueKey, &item.Priority,
				&item.Direction, &item.Caller, &item.Callee, &item.Status, &item.Resolution, &item.GuardHits, &item.AITurns, &item.CustTurns, &item.Summary,
				&item.StartedAt, &item.AnsweredAt, &item.EndedAt, &item.DurationSec,
				&item.WAVPath, &item.SealHash, &item.HangupCause, &metaRaw,
				&item.WMTag32, &item.GateState, &protRaw, &item.LeaseID, &item.ReservedMicros, &item.CostMicros, &item.SealBits, &sealRaw,
				&item.CreatedAt,
			); sErr != nil {
				return fmt.Errorf("scan call: %w", sErr)
			}
			item.Meta = json.RawMessage(metaRaw)
			item.ProtectedMeta = json.RawMessage(protRaw)
			item.SealManifest = json.RawMessage(sealRaw)
			list = append(list, item)
		}
		if rErr := rows.Err(); rErr != nil {
			return fmt.Errorf("iterate calls: %w", rErr)
		}
		return nil
	})
	return list, err
}

// AppendUtterance appends a stereo-attributed transcript turn (channel 0 = system, channel 1 = customer).
func (s *Store) AppendUtterance(ctx context.Context, tenantID string, in Utterance) (Utterance, error) {
	if strings.TrimSpace(in.CallID) == "" {
		return Utterance{}, fmt.Errorf("%w: utterance call_id is required", ErrInvalidArgument)
	}
	if in.Seq < 0 {
		return Utterance{}, fmt.Errorf("%w: utterance seq must be >= 0", ErrInvalidArgument)
	}
	if in.Channel != 0 && in.Channel != 1 {
		return Utterance{}, fmt.Errorf("%w: utterance channel must be 0 or 1", ErrInvalidArgument)
	}
	if in.StartMS < 0 || in.EndMS < in.StartMS {
		return Utterance{}, fmt.Errorf("%w: invalid utterance time bounds [%d, %d]", ErrInvalidArgument, in.StartMS, in.EndMS)
	}
	conf := in.Confidence
	if conf == 0 {
		conf = 1.000
	}
	if conf < 0 || conf > 1 {
		return Utterance{}, fmt.Errorf("%w: confidence must be within [0, 1]", ErrInvalidArgument)
	}

	kind := strings.TrimSpace(in.Kind)
	if kind == "" {
		kind = "speech"
	}

	var out Utterance
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		qErr := tx.QueryRow(ctx, `
			INSERT INTO utterances (
				tenant_id, call_id, seq, channel, kind, start_ms, end_ms, text, confidence, audio_hash, speaker, interrupted
			) VALUES (
				$1, $2, $3, $4, $5, $6, $7, $8, $9::float8, $10, $11, $12
			)
			ON CONFLICT (tenant_id, call_id, seq) DO UPDATE SET
				kind = EXCLUDED.kind,
				end_ms = EXCLUDED.end_ms,
				text = EXCLUDED.text,
				confidence = EXCLUDED.confidence,
				audio_hash = EXCLUDED.audio_hash,
				speaker = EXCLUDED.speaker,
				interrupted = EXCLUDED.interrupted
			RETURNING tenant_id, call_id, seq, channel, kind, start_ms, end_ms, text, confidence::float8, audio_hash, speaker, interrupted, created_at
		`, strings.TrimSpace(tenantID), in.CallID, in.Seq, in.Channel, kind, in.StartMS, in.EndMS, in.Text, conf, in.AudioHash, in.Speaker, in.Interrupted,
		).Scan(
			&out.TenantID, &out.CallID, &out.Seq, &out.Channel, &out.Kind,
			&out.StartMS, &out.EndMS, &out.Text, &out.Confidence, &out.AudioHash, &out.Speaker, &out.Interrupted, &out.CreatedAt,
		)
		if qErr != nil {
			return fmt.Errorf("append utterance: %w", qErr)
		}
		return nil
	})
	return out, err
}

// SaveRecord persists a structured extraction record backed by dual-layer right-channel (channel == 1)
// customer audio evidence verification (Go transaction precheck + PostgreSQL BEFORE trigger).
func (s *Store) SaveRecord(ctx context.Context, tenantID string, in Record) (Record, error) {
	if strings.TrimSpace(in.ID) == "" || strings.TrimSpace(in.CallID) == "" || strings.TrimSpace(in.SchemaID) == "" {
		return Record{}, fmt.Errorf("%w: record id, call_id, and schema_id are required", ErrInvalidArgument)
	}
	if len(in.Evidence) == 0 {
		return Record{}, fmt.Errorf("%w: empty evidence slice", ErrLeftChannelEvidence)
	}
	dataJSON, err := normalizeJSONObject(in.Data)
	if err != nil {
		return Record{}, err
	}
	evBytes, err := json.Marshal(in.Evidence)
	if err != nil {
		return Record{}, fmt.Errorf("marshal record evidence: %w", err)
	}

	var out Record
	err = s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		tid := strings.TrimSpace(tenantID)
		for _, ev := range in.Evidence {
			if ev.UtteranceSeq < 0 {
				return fmt.Errorf("%w: negative utterance_seq %d", ErrLeftChannelEvidence, ev.UtteranceSeq)
			}
			var ch int16
			uErr := tx.QueryRow(ctx, `
				SELECT channel
				FROM utterances
				WHERE tenant_id = $1 AND call_id = $2 AND seq = $3
			`, tid, in.CallID, ev.UtteranceSeq).Scan(&ch)
			if errors.Is(uErr, pgx.ErrNoRows) {
				return fmt.Errorf("%w: utterance_seq %d not found for call %s", ErrLeftChannelEvidence, ev.UtteranceSeq, in.CallID)
			}
			if uErr != nil {
				return fmt.Errorf("verify utterance evidence: %w", uErr)
			}
			if ch != 1 {
				return fmt.Errorf("%w: utterance_seq %d has channel %d", ErrLeftChannelEvidence, ev.UtteranceSeq, ch)
			}
		}

		recStatus := strings.TrimSpace(in.Status)
		if recStatus == "" {
			recStatus = "new"
		}
		recIntent := strings.TrimSpace(in.Intent)
		if recIntent == "" {
			recIntent = "medium"
		}

		var dataRaw, evRaw string
		qErr := tx.QueryRow(ctx, `
			INSERT INTO records (
				tenant_id, id, call_id, schema_id, entry_id, data, evidence, status, intent
			) VALUES (
				$1, $2, $3, $4, $5, $6::text::jsonb, $7::text::jsonb, $8, $9
			)
			ON CONFLICT (tenant_id, id) DO UPDATE SET
				call_id = EXCLUDED.call_id,
				schema_id = EXCLUDED.schema_id,
				entry_id = EXCLUDED.entry_id,
				data = EXCLUDED.data,
				evidence = EXCLUDED.evidence,
				status = EXCLUDED.status,
				intent = EXCLUDED.intent,
				updated_at = NOW()
			RETURNING tenant_id, id, call_id, schema_id, COALESCE(entry_id, ''), data::text, evidence::text, status, intent, created_at, updated_at
		`, tid, in.ID, in.CallID, in.SchemaID, nullIfEmpty(in.EntryID), dataJSON, string(evBytes), recStatus, recIntent,
		).Scan(
			&out.TenantID, &out.ID, &out.CallID, &out.SchemaID,
			&out.EntryID, &dataRaw, &evRaw, &out.Status, &out.Intent, &out.CreatedAt, &out.UpdatedAt,
		)
		if qErr != nil {
			if strings.Contains(qErr.Error(), "right_channel_evidence_required") {
				return fmt.Errorf("%w: %v", ErrLeftChannelEvidence, qErr)
			}
			return fmt.Errorf("save record: %w", qErr)
		}
		out.Data = json.RawMessage(dataRaw)
		if uErr := json.Unmarshal([]byte(evRaw), &out.Evidence); uErr != nil {
			return fmt.Errorf("unmarshal saved evidence: %w", uErr)
		}
		return nil
	})
	return out, err
}

// SaveBrief creates or updates a concise post-call summary brief.
func (s *Store) SaveBrief(ctx context.Context, tenantID string, in Brief) (Brief, error) {
	if strings.TrimSpace(in.ID) == "" || strings.TrimSpace(in.CallID) == "" ||
		strings.TrimSpace(in.Title) == "" || strings.TrimSpace(in.Summary) == "" {
		return Brief{}, fmt.Errorf("%w: brief id, call_id, title, and summary are required", ErrInvalidArgument)
	}
	level := strings.TrimSpace(in.Level)
	if level == "" {
		level = "normal"
	}
	kind := strings.TrimSpace(in.Kind)
	if kind == "" {
		kind = "postcall"
	}
	tagsJSON, err := marshalStringSlice(in.Tags)
	if err != nil {
		return Brief{}, err
	}

	status := strings.TrimSpace(in.Status)
	if status == "" {
		status = "open"
	}
	notesBytes, err := json.Marshal(in.NotesLog)
	if err != nil {
		return Brief{}, fmt.Errorf("marshal brief notes_log: %w", err)
	}
	if in.NotesLog == nil {
		notesBytes = []byte("[]")
	}

	var out Brief
	err = s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		var tagsRaw, notesRaw string
		qErr := tx.QueryRow(ctx, `
			INSERT INTO briefs (
				tenant_id, id, call_id, entry_id, record_id, dept_id, kind, title, summary, level, tags, group_id,
				status, outcome_tag, latest_note, notes_log, remind_at, remind_fired_at, auto_callback
			) VALUES (
				$1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11::text::jsonb, $12,
				$13, $14, $15, $16::text::jsonb, $17, $18, $19
			)
			ON CONFLICT (tenant_id, id) DO UPDATE SET
				entry_id = COALESCE(EXCLUDED.entry_id, briefs.entry_id),
				record_id = CASE WHEN EXCLUDED.record_id <> '' THEN EXCLUDED.record_id ELSE briefs.record_id END,
				dept_id = CASE WHEN EXCLUDED.dept_id <> '' THEN EXCLUDED.dept_id ELSE briefs.dept_id END,
				kind = EXCLUDED.kind,
				title = EXCLUDED.title,
				summary = EXCLUDED.summary,
				level = EXCLUDED.level,
				tags = EXCLUDED.tags,
				group_id = EXCLUDED.group_id,
				status = EXCLUDED.status,
				outcome_tag = EXCLUDED.outcome_tag,
				latest_note = EXCLUDED.latest_note,
				notes_log = CASE WHEN jsonb_array_length(EXCLUDED.notes_log) > 0 THEN EXCLUDED.notes_log ELSE briefs.notes_log END,
				remind_at = COALESCE(EXCLUDED.remind_at, briefs.remind_at),
				auto_callback = EXCLUDED.auto_callback,
				updated_at = NOW()
			RETURNING tenant_id, id, call_id, COALESCE(entry_id, ''), record_id, dept_id, kind, title, summary, level, tags::text, group_id,
			          status, outcome_tag, latest_note, notes_log::text, remind_at, remind_fired_at, auto_callback,
			          COALESCE(claimed_by, ''), claimed_until, resolved_at, created_at, updated_at
		`, strings.TrimSpace(tenantID), in.ID, in.CallID, nullIfEmpty(in.EntryID), in.RecordID, strings.TrimSpace(in.DeptID), kind, in.Title, in.Summary, level, tagsJSON, in.GroupID,
			status, in.OutcomeTag, in.LatestNote, string(notesBytes), in.RemindAt, in.RemindFiredAt, in.AutoCallback,
		).Scan(
			&out.TenantID, &out.ID, &out.CallID, &out.EntryID, &out.RecordID, &out.DeptID, &out.Kind, &out.Title,
			&out.Summary, &out.Level, &tagsRaw, &out.GroupID,
			&out.Status, &out.OutcomeTag, &out.LatestNote, &notesRaw, &out.RemindAt, &out.RemindFiredAt, &out.AutoCallback,
			&out.ClaimedBy, &out.ClaimedUntil, &out.ResolvedAt, &out.CreatedAt, &out.UpdatedAt,
		)
		if qErr != nil {
			return fmt.Errorf("save brief: %w", qErr)
		}
		parsedTags, uErr := unmarshalStringSlice(tagsRaw)
		if uErr != nil {
			return uErr
		}
		out.Tags = parsedTags
		if nErr := json.Unmarshal([]byte(notesRaw), &out.NotesLog); nErr != nil {
			return fmt.Errorf("unmarshal brief notes_log: %w", nErr)
		}
		if out.NotesLog == nil {
			out.NotesLog = []FollowupNote{}
		}
		return nil
	})
	return out, err
}

// EnqueueOutbox idempotently inserts an outbox message keyed by (tenant_id, dedup_key).
func (s *Store) EnqueueOutbox(ctx context.Context, tenantID string, in OutboxItem) (OutboxItem, error) {
	if strings.TrimSpace(in.Topic) == "" || strings.TrimSpace(in.DedupKey) == "" {
		return OutboxItem{}, fmt.Errorf("%w: outbox topic and dedup_key are required", ErrInvalidArgument)
	}
	payloadJSON, err := normalizeJSONObject(in.Payload)
	if err != nil {
		return OutboxItem{}, err
	}
	nextAt := in.NextAt
	if nextAt.IsZero() {
		nextAt = time.Now().UTC()
	}

	var out OutboxItem
	err = s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		var payloadRaw string
		qErr := tx.QueryRow(ctx, `
			INSERT INTO outbox (
				tenant_id, topic, group_id, dedup_key, payload, status, next_at
			) VALUES (
				$1, $2, $3, $4, $5::text::jsonb, 'pending', $6
			)
			ON CONFLICT (tenant_id, dedup_key) DO UPDATE SET
				updated_at = outbox.updated_at
			RETURNING tenant_id, id, topic, group_id, dedup_key, payload::text,
			          status, attempts, next_at, last_err, created_at, updated_at
		`, strings.TrimSpace(tenantID), in.Topic, in.GroupID, in.DedupKey, payloadJSON, nextAt,
		).Scan(
			&out.TenantID, &out.ID, &out.Topic, &out.GroupID, &out.DedupKey, &payloadRaw,
			&out.Status, &out.Attempts, &out.NextAt, &out.LastErr, &out.CreatedAt, &out.UpdatedAt,
		)
		if qErr != nil {
			return fmt.Errorf("enqueue outbox: %w", qErr)
		}
		out.Payload = json.RawMessage(payloadRaw)
		if _, nErr := tx.Exec(ctx, "SELECT pg_notify($1, $2)", OutboxNotifyChannel, out.TenantID); nErr != nil {
			return fmt.Errorf("notify outbox: %w", nErr)
		}
		return nil
	})
	return out, err
}

// ClaimOutbox claims ready pending outbox rows using FOR UPDATE SKIP LOCKED and advances
// next_at by leaseDur so concurrent workers never double-dispatch in-flight events.
func (s *Store) ClaimOutbox(ctx context.Context, tenantID string, batchSize int, leaseDur time.Duration) ([]OutboxItem, error) {
	if batchSize <= 0 {
		batchSize = 10
	}
	if batchSize > 200 {
		batchSize = 200
	}
	if leaseDur <= 0 {
		leaseDur = 30 * time.Second
	}
	leaseMS := leaseDur.Milliseconds()
	if leaseMS <= 0 {
		leaseMS = 1000
	}

	var list []OutboxItem
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, `
			WITH claimed AS (
				SELECT id
				FROM outbox
				WHERE tenant_id = $1
				  AND status = 'pending'
				  AND next_at <= NOW()
				ORDER BY next_at ASC, id ASC
				LIMIT $2
				FOR UPDATE SKIP LOCKED
			)
			UPDATE outbox o
			SET attempts = o.attempts + 1,
			    next_at = NOW() + ($3::bigint * INTERVAL '1 millisecond'),
			    updated_at = NOW()
			FROM claimed c
			WHERE o.tenant_id = $1 AND o.id = c.id
			RETURNING o.tenant_id, o.id, o.topic, o.group_id, o.dedup_key, o.payload::text,
			          o.status, o.attempts, o.next_at, o.last_err, o.created_at, o.updated_at
		`, strings.TrimSpace(tenantID), batchSize, leaseMS)
		if qErr != nil {
			return fmt.Errorf("claim outbox: %w", qErr)
		}
		defer rows.Close()

		list = []OutboxItem{}
		for rows.Next() {
			var (
				item       OutboxItem
				payloadRaw string
			)
			if sErr := rows.Scan(
				&item.TenantID, &item.ID, &item.Topic, &item.GroupID, &item.DedupKey, &payloadRaw,
				&item.Status, &item.Attempts, &item.NextAt, &item.LastErr, &item.CreatedAt, &item.UpdatedAt,
			); sErr != nil {
				return fmt.Errorf("scan claimed outbox: %w", sErr)
			}
			item.Payload = json.RawMessage(payloadRaw)
			list = append(list, item)
		}
		if rErr := rows.Err(); rErr != nil {
			return fmt.Errorf("iterate claimed outbox: %w", rErr)
		}
		return nil
	})
	return list, err
}

// MarkOutboxSent transitions an outbox item to status = 'sent'.
func (s *Store) MarkOutboxSent(ctx context.Context, tenantID string, id int64) error {
	if id <= 0 {
		return fmt.Errorf("%w: outbox id must be > 0", ErrInvalidArgument)
	}
	return s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		tag, qErr := tx.Exec(ctx, `
			UPDATE outbox
			SET status = 'sent',
			    last_err = '',
			    updated_at = NOW()
			WHERE tenant_id = $1 AND id = $2
		`, strings.TrimSpace(tenantID), id)
		if qErr != nil {
			return fmt.Errorf("mark outbox sent: %w", qErr)
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// MarkOutboxFailed transitions an outbox item to status = 'failed' and records lastErr.
func (s *Store) MarkOutboxFailed(ctx context.Context, tenantID string, id int64, lastErr string) error {
	if id <= 0 {
		return fmt.Errorf("%w: outbox id must be > 0", ErrInvalidArgument)
	}
	return s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		tag, qErr := tx.Exec(ctx, `
			UPDATE outbox
			SET status = 'failed',
			    last_err = $3,
			    updated_at = NOW()
			WHERE tenant_id = $1 AND id = $2
		`, strings.TrimSpace(tenantID), id, lastErr)
		if qErr != nil {
			return fmt.Errorf("mark outbox failed: %w", qErr)
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return nil
	})
}
