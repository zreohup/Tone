package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

const voiceSelectCols = `tenant_id, id, name, speaker_ref, phrase, seal_hash, snr_db::float8, enabled,
	role, embedding, cosine_min, auth_doc_hash,
	source_kind, engine_kind, target_model, voice_prompt, preview_text,
	ref_wav_path, ref_transcript, gender, lang, tags, fallback_id, meta::text, created_at`

type voiceScanner interface {
	Scan(dest ...any) error
}

func scanVoice(sc voiceScanner) (Voice, error) {
	var (
		v       Voice
		metaStr string
	)
	err := sc.Scan(
		&v.TenantID, &v.ID, &v.Name, &v.SpeakerRef, &v.Phrase, &v.SealHash, &v.SNRdB, &v.Enabled,
		&v.Role, &v.Embedding, &v.CosineMin, &v.AuthDocHash,
		&v.SourceKind, &v.EngineKind, &v.TargetModel, &v.VoicePrompt, &v.PreviewText,
		&v.RefWAVPath, &v.RefTranscript, &v.Gender, &v.Lang, &v.Tags, &v.FallbackID, &metaStr, &v.CreatedAt,
	)
	if err != nil {
		return Voice{}, err
	}
	if v.Tags == nil {
		v.Tags = []string{}
	}
	if strings.TrimSpace(metaStr) == "" {
		metaStr = "{}"
	}
	v.Meta = json.RawMessage(metaStr)
	return v, nil
}

func newVoiceID() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate voice id: %w", err)
	}
	return "vc_" + hex.EncodeToString(b[:]), nil
}

// GetVoice fetches a single voice by tenant_id and voice id under RLS.
func (s *Store) GetVoice(ctx context.Context, tenantID, voiceID string) (Voice, error) {
	vid := strings.TrimSpace(voiceID)
	if vid == "" {
		return Voice{}, fmt.Errorf("%w: voice id is required", ErrInvalidArgument)
	}
	var out Voice
	err := s.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `
			SELECT `+voiceSelectCols+`
			FROM voices
			WHERE tenant_id = $1 AND id = $2
		`, strings.TrimSpace(tenantID), vid)
		v, qErr := scanVoice(row)
		if errors.Is(qErr, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if qErr != nil {
			return fmt.Errorf("get voice: %w", qErr)
		}
		out = v
		return nil
	})
	return out, err
}

// AdoptPresetVoice idempotently adopts a preset voice keyed by (tenant_id, engine_kind, speaker_ref).
// If an existing preset row matches, it is returned unchanged; otherwise a new vc_... row is created.
func (s *Store) AdoptPresetVoice(ctx context.Context, tenantID string, in Voice) (Voice, error) {
	tid := strings.TrimSpace(tenantID)
	if tid == "" {
		return Voice{}, ErrEmptyTenant
	}
	speakerRef := strings.TrimSpace(in.SpeakerRef)
	if speakerRef == "" {
		return Voice{}, fmt.Errorf("%w: preset speaker_ref is required", ErrInvalidArgument)
	}
	engineKind := strings.TrimSpace(in.EngineKind)
	if engineKind == "" {
		engineKind = "local_cosy"
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		name = speakerRef
	}
	role := strings.TrimSpace(in.Role)
	if role == "" {
		role = "tts_clone"
	}
	cosMin := in.CosineMin
	if cosMin <= 0 {
		cosMin = 0.78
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
	err = s.WithTx(ctx, tid, func(tx pgx.Tx) error {
		lockKey := tid + "|" + engineKind + "|" + speakerRef
		if _, lErr := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, lockKey); lErr != nil {
			return fmt.Errorf("lock preset voice: %w", lErr)
		}

		existingRow := tx.QueryRow(ctx, `
			SELECT `+voiceSelectCols+`
			FROM voices
			WHERE tenant_id = $1
			  AND source_kind = 'preset'
			  AND engine_kind = $2
			  AND speaker_ref = $3
			ORDER BY created_at ASC, id ASC
			LIMIT 1
		`, tid, engineKind, speakerRef)
		existing, qErr := scanVoice(existingRow)
		if qErr == nil {
			out = existing
			return nil
		}
		if !errors.Is(qErr, pgx.ErrNoRows) {
			return fmt.Errorf("lookup preset voice: %w", qErr)
		}

		vid := strings.TrimSpace(in.ID)
		if vid == "" {
			genID, idErr := newVoiceID()
			if idErr != nil {
				return idErr
			}
			vid = genID
		}

		insertedRow := tx.QueryRow(ctx, `
			INSERT INTO voices (
				tenant_id, id, name, speaker_ref, phrase, seal_hash, snr_db, enabled,
				role, embedding, cosine_min, auth_doc_hash,
				source_kind, engine_kind, target_model, voice_prompt, preview_text,
				ref_wav_path, ref_transcript, gender, lang, tags, fallback_id, meta
			) VALUES (
				$1, $2, $3, $4, $5, $6, $7::float8, true,
				$8, $9, $10, $11,
				'preset', $12, $13, $14, $15,
				$16, $17, $18, $19, $20, $21, $22::text::jsonb
			)
			RETURNING `+voiceSelectCols,
			tid, vid, name, speakerRef, in.Phrase, in.SealHash, in.SNRdB,
			role, in.Embedding, cosMin, in.AuthDocHash,
			engineKind, in.TargetModel, in.VoicePrompt, in.PreviewText,
			in.RefWAVPath, in.RefTranscript, gender, lang, tags, in.FallbackID, metaJSON,
		)
		v, iErr := scanVoice(insertedRow)
		if iErr != nil {
			return fmt.Errorf("adopt preset voice: %w", iErr)
		}
		out = v
		return nil
	})
	return out, err
}

// FindLocalFallbackVoice selects an enabled local-capable voice (local_voxcpm, local_ming,
// local_qwen3, local_moss, local_cosy, or openai_tts) matching the requested gender (when non-empty)
// ranked by highest tags overlap, then engine priority.
func (s *Store) FindLocalFallbackVoice(ctx context.Context, tenantID, gender string, tags []string) (Voice, bool, error) {
	tid := strings.TrimSpace(tenantID)
	g := strings.TrimSpace(gender)
	if tags == nil {
		tags = []string{}
	}

	var (
		out   Voice
		found bool
	)
	err := s.WithTx(ctx, tid, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `
			SELECT `+voiceSelectCols+`
			FROM voices
			WHERE tenant_id = $1
			  AND enabled = true
			  AND engine_kind IN ('local_voxcpm', 'local_ming', 'local_qwen3', 'local_moss', 'local_cosy', 'openai_tts')
			  AND ($2 = '' OR gender = $2)
			ORDER BY
				(
					SELECT COUNT(*)
					FROM unnest(tags) AS t
					WHERE t = ANY($3::text[])
				) DESC,
				CASE engine_kind
					WHEN 'local_voxcpm' THEN 0
					WHEN 'local_ming' THEN 1
					WHEN 'local_qwen3' THEN 2
					WHEN 'local_moss' THEN 3
					WHEN 'local_cosy' THEN 4
					WHEN 'openai_tts' THEN 5
					ELSE 6
				END ASC,
				created_at ASC,
				id ASC
			LIMIT 1
		`, tid, g, tags)
		v, qErr := scanVoice(row)
		if errors.Is(qErr, pgx.ErrNoRows) {
			found = false
			return nil
		}
		if qErr != nil {
			return fmt.Errorf("find local fallback voice: %w", qErr)
		}
		out = v
		found = true
		return nil
	})
	return out, found, err
}

// VoiceWithRefs pairs a voice with active route names and speech configs referencing it.
type VoiceWithRefs struct {
	Voice
	RouteNames  []string `json:"route_names"`
	SpeechNames []string `json:"speech_names"`
}

// ListVoicesWithRouteRefs lists tenant voices alongside active route names and speech configs
// referencing each voice, supporting ops drilldown and 409 disable/revoke conflict checks.
func (s *Store) ListVoicesWithRouteRefs(ctx context.Context, tenantID string) ([]VoiceWithRefs, error) {
	tid := strings.TrimSpace(tenantID)
	var out []VoiceWithRefs
	err := s.WithTx(ctx, tid, func(tx pgx.Tx) error {
		vRows, qErr := tx.Query(ctx, `
			SELECT `+voiceSelectCols+`
			FROM voices
			WHERE tenant_id = $1
			ORDER BY created_at DESC, id ASC
		`, tid)
		if qErr != nil {
			return fmt.Errorf("list voices with refs: %w", qErr)
		}
		voices := []Voice{}
		for vRows.Next() {
			v, sErr := scanVoice(vRows)
			if sErr != nil {
				vRows.Close()
				return sErr
			}
			voices = append(voices, v)
		}
		if err := vRows.Err(); err != nil {
			vRows.Close()
			return err
		}
		vRows.Close()

		routeMap := make(map[string][]string)
		rRows, rErr := tx.Query(ctx, `
			SELECT COALESCE(voice_id, ''), name
			FROM routes
			WHERE tenant_id = $1
			  AND enabled = true
			  AND voice_id IS NOT NULL
			  AND voice_id <> ''
			ORDER BY name ASC, code ASC
		`, tid)
		if rErr != nil {
			return fmt.Errorf("list route voice refs: %w", rErr)
		}
		for rRows.Next() {
			var vid, rname string
			if sErr := rRows.Scan(&vid, &rname); sErr != nil {
				rRows.Close()
				return sErr
			}
			routeMap[vid] = append(routeMap[vid], rname)
		}
		if err := rRows.Err(); err != nil {
			rRows.Close()
			return err
		}
		rRows.Close()

		speechMap := make(map[string][]string)
		sRows, sErr := tx.Query(ctx, `
			SELECT voice_id, name
			FROM speech_cfg
			WHERE tenant_id = $1
			  AND voice_id <> ''
			ORDER BY is_default DESC, name ASC, code ASC
		`, tid)
		if sErr != nil {
			return fmt.Errorf("list speech voice refs: %w", sErr)
		}
		for sRows.Next() {
			var vid, sname string
			if scanErr := sRows.Scan(&vid, &sname); scanErr != nil {
				sRows.Close()
				return scanErr
			}
			speechMap[vid] = append(speechMap[vid], sname)
		}
		if err := sRows.Err(); err != nil {
			sRows.Close()
			return err
		}
		sRows.Close()

		out = make([]VoiceWithRefs, 0, len(voices))
		for _, v := range voices {
			rNames := routeMap[v.ID]
			if rNames == nil {
				rNames = []string{}
			}
			sNames := speechMap[v.ID]
			if sNames == nil {
				sNames = []string{}
			}
			out = append(out, VoiceWithRefs{
				Voice:       v,
				RouteNames:  rNames,
				SpeechNames: sNames,
			})
		}
		return nil
	})
	return out, err
}

// FindVoiceRefs returns active route names and speech config names referencing a voice.
func (s *Store) FindVoiceRefs(ctx context.Context, tenantID, voiceID string) ([]string, []string, error) {
	tid := strings.TrimSpace(tenantID)
	vid := strings.TrimSpace(voiceID)
	if vid == "" {
		return nil, nil, fmt.Errorf("%w: voice id is required", ErrInvalidArgument)
	}
	routeNames := []string{}
	speechNames := []string{}
	err := s.WithTx(ctx, tid, func(tx pgx.Tx) error {
		rRows, rErr := tx.Query(ctx, `
			SELECT name
			FROM routes
			WHERE tenant_id = $1
			  AND enabled = true
			  AND voice_id = $2
			ORDER BY name ASC, code ASC
		`, tid, vid)
		if rErr != nil {
			return fmt.Errorf("find route refs: %w", rErr)
		}
		for rRows.Next() {
			var name string
			if sErr := rRows.Scan(&name); sErr != nil {
				rRows.Close()
				return sErr
			}
			routeNames = append(routeNames, name)
		}
		if err := rRows.Err(); err != nil {
			rRows.Close()
			return err
		}
		rRows.Close()

		sRows, sErr := tx.Query(ctx, `
			SELECT name
			FROM speech_cfg
			WHERE tenant_id = $1
			  AND voice_id = $2
			ORDER BY is_default DESC, name ASC, code ASC
		`, tid, vid)
		if sErr != nil {
			return fmt.Errorf("find speech refs: %w", sErr)
		}
		for sRows.Next() {
			var name string
			if scanErr := sRows.Scan(&name); scanErr != nil {
				sRows.Close()
				return scanErr
			}
			speechNames = append(speechNames, name)
		}
		if err := sRows.Err(); err != nil {
			sRows.Close()
			return err
		}
		sRows.Close()
		return nil
	})
	return routeNames, speechNames, err
}

// FindFirstEnabledVoice returns the earliest enabled voice for the tenant, if any.
func (s *Store) FindFirstEnabledVoice(ctx context.Context, tenantID string) (Voice, bool, error) {
	tid := strings.TrimSpace(tenantID)
	var (
		out   Voice
		found bool
	)
	err := s.WithTx(ctx, tid, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `
			SELECT `+voiceSelectCols+`
			FROM voices
			WHERE tenant_id = $1
			  AND enabled = true
			ORDER BY created_at ASC, id ASC
			LIMIT 1
		`, tid)
		v, qErr := scanVoice(row)
		if errors.Is(qErr, pgx.ErrNoRows) {
			found = false
			return nil
		}
		if qErr != nil {
			return fmt.Errorf("find first enabled voice: %w", qErr)
		}
		out = v
		found = true
		return nil
	})
	return out, found, err
}
