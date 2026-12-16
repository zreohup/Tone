package speech

import (
	"context"
	"log/slog"
	"strings"

	"vox/internal/store"
)

const (
	EngineBailianCloud = "bailian_cloud"
	EngineDoubaoCloud  = "doubao_cloud"
	EngineMOSSCloud    = "moss_cloud"
)

// VoiceLookup provides read-only tenant voice lookup operations for call-time resolution.
// *store.Store implements this interface directly.
type VoiceLookup interface {
	GetVoice(ctx context.Context, tenantID, voiceID string) (store.Voice, error)
	FindLocalFallbackVoice(ctx context.Context, tenantID, gender string, tags []string) (store.Voice, bool, error)
	FindFirstEnabledVoice(ctx context.Context, tenantID string) (store.Voice, bool, error)
}

// ResolvedCallVoice is the concrete runtime synthesis target produced for an active call or preview.
type ResolvedCallVoice struct {
	VoiceID             string `json:"voice_id"`
	SourceKind          string `json:"source_kind"`
	EngineKind          string `json:"engine_kind"`
	TargetEngine        string `json:"target_engine"`
	SpeakerRef          string `json:"speaker_ref"`
	TargetModel         string `json:"target_model,omitempty"`
	VoicePrompt         string `json:"voice_prompt,omitempty"`
	RefWAVPath          string `json:"ref_wav_path,omitempty"`
	RefTranscript       string `json:"ref_transcript,omitempty"`
	Gender              string `json:"gender,omitempty"`
	PromptWAV           []byte `json:"-"`
	Mode                string `json:"mode"`
	CrossEngineFallback bool   `json:"cross_engine_fallback,omitempty"`
	FallbackReason      string `json:"fallback_reason,omitempty"`
}

// VoiceResolveInput carries the call-time voice candidate hierarchy and active target engine.
type VoiceResolveInput struct {
	TenantID         string
	RouteVoiceID     string
	TaskVoiceID      string
	SpeechCfgVoiceID string
	TargetEngine     string
}

// VoiceResolver resolves call-time voice selections with <100ms cross-engine self-healing.
type VoiceResolver struct {
	Store VoiceLookup
	Cache *VoiceRefCache
}

// NewVoiceResolver creates a VoiceResolver backed by lookup and an in-memory VoiceRefCache.
func NewVoiceResolver(lookup VoiceLookup, cache *VoiceRefCache) *VoiceResolver {
	if cache == nil {
		cache = NewVoiceRefCache(0, 0)
	}
	return &VoiceResolver{
		Store: lookup,
		Cache: cache,
	}
}

// ResolveCallVoice resolves the active call voice using priority:
// RouteVoiceID > TaskVoiceID > SpeechCfgVoiceID > FindFirstEnabledVoice > built-in local default,
// and applies cross-engine self-healing when a cloud voice is routed to a local engine.
func (r *VoiceResolver) ResolveCallVoice(ctx context.Context, in VoiceResolveInput) ResolvedCallVoice {
	tenantID := strings.TrimSpace(in.TenantID)
	target := normalizeTargetEngine(in.TargetEngine)

	voice, found := r.selectVoice(ctx, tenantID, in)
	if !found {
		return builtinLocalVoice(target, "female", false, "")
	}

	voiceEngine := normalizeVoiceEngine(voice.EngineKind)

	// Exact match: no engine constraint, matching engine, or any local voice on local_cascade.
	if target == "" || target == voiceEngine || (isCascadeTarget(target) && isLocalVoiceEngine(voiceEngine)) {
		return r.resolveDirect(voice, voiceEngine, target)
	}

	// Cross-engine failover self-healing: cloud voice -> local engine.
	if isCloudVoiceEngine(voiceEngine) && isLocalTargetEngine(target) {
		return r.healCloudToLocal(ctx, tenantID, voice, voiceEngine, target)
	}

	// Local voice -> different specific local engine.
	if isLocalVoiceEngine(voiceEngine) && isLocalTargetEngine(target) {
		return r.healLocalToLocal(voice, voiceEngine, target)
	}

	// Any other cross-engine mismatch (e.g. local voice requested on a cloud engine or cloud A -> cloud B):
	// return direct resolution with TargetEngine set so callers can decide whether to use cloud default.
	res := r.resolveDirect(voice, voiceEngine, target)
	res.TargetEngine = target
	return res
}

func (r *VoiceResolver) selectVoice(ctx context.Context, tenantID string, in VoiceResolveInput) (store.Voice, bool) {
	if r == nil || r.Store == nil {
		return store.Voice{}, false
	}
	candidates := []string{
		strings.TrimSpace(in.RouteVoiceID),
		strings.TrimSpace(in.TaskVoiceID),
		strings.TrimSpace(in.SpeechCfgVoiceID),
	}
	seen := make(map[string]struct{}, len(candidates))
	for _, id := range candidates {
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		v, err := r.Store.GetVoice(ctx, tenantID, id)
		if err == nil && v.Enabled {
			return v, true
		}
	}
	v, ok, err := r.Store.FindFirstEnabledVoice(ctx, tenantID)
	if err == nil && ok && v.Enabled {
		return v, true
	}
	return store.Voice{}, false
}

func (r *VoiceResolver) resolveDirect(voice store.Voice, voiceEngine, target string) ResolvedCallVoice {
	effectiveTarget := target
	if effectiveTarget == "" {
		effectiveTarget = voiceEngine
	}
	transcript := voiceTranscript(voice)
	res := ResolvedCallVoice{
		VoiceID:       voice.ID,
		SourceKind:    strings.TrimSpace(voice.SourceKind),
		EngineKind:    voiceEngine,
		TargetEngine:  effectiveTarget,
		SpeakerRef:    strings.TrimSpace(voice.SpeakerRef),
		TargetModel:   strings.TrimSpace(voice.TargetModel),
		VoicePrompt:   strings.TrimSpace(voice.VoicePrompt),
		RefWAVPath:    strings.TrimSpace(voice.RefWAVPath),
		RefTranscript: transcript,
		Gender:        normalizeVoiceGender(voice.Gender),
	}

	if isCloudVoiceEngine(voiceEngine) {
		res.Mode = "cloud"
		return res
	}

	var promptWAV []byte
	if res.RefWAVPath != "" {
		if wav, ok := r.loadCachedWAV(voice, transcript); ok {
			promptWAV = wav
			res.PromptWAV = wav
		}
	}

	switch voiceEngine {
	case EngineLocalQwen3:
		if len(promptWAV) > 0 {
			res.Mode = "qwen3_clone"
		} else {
			res.Mode = "qwen3_preset"
			if res.SpeakerRef == "" {
				res.SpeakerRef = defaultQwen3Speaker(res.Gender)
			}
		}
		if res.TargetModel == "" {
			res.TargetModel = qwen3CustomVoiceModel
		}
	case EngineLocalMOSS:
		if len(promptWAV) > 0 {
			res.Mode = "moss_clone"
		} else {
			res.Mode = "moss_preset"
			if res.SpeakerRef == "" {
				res.SpeakerRef = defaultMOSSSpeaker(res.Gender)
			}
		}
		if res.TargetModel == "" {
			res.TargetModel = defaultMOSSModel
		}
	default:
		res.EngineKind = EngineLocalCosy
		if effectiveTarget == "" {
			res.TargetEngine = EngineLocalCosy
		}
		if len(promptWAV) > 0 {
			res.Mode = "zero_shot"
		} else if res.VoicePrompt != "" {
			res.Mode = "instruct"
			if res.SpeakerRef == "" {
				res.SpeakerRef = defaultCosySpeaker(res.Gender)
			}
		} else {
			res.Mode = "sft"
			if res.SpeakerRef == "" {
				res.SpeakerRef = defaultCosySpeaker(res.Gender)
			}
		}
	}
	return res
}

func (r *VoiceResolver) healCloudToLocal(ctx context.Context, tenantID string, voice store.Voice, voiceEngine, target string) ResolvedCallVoice {
	gender := normalizeVoiceGender(voice.Gender)
	transcript := voiceTranscript(voice)

	// 1. Local backup reference anchor -> zero_shot preserving the same voice timbre.
	if refPath := strings.TrimSpace(voice.RefWAVPath); refPath != "" {
		if wav, ok := r.loadCachedWAV(voice, transcript); ok {
			localEngine := concreteLocalEngine(target, EngineLocalCosy)
			res := ResolvedCallVoice{
				VoiceID:             voice.ID,
				SourceKind:          strings.TrimSpace(voice.SourceKind),
				EngineKind:          localEngine,
				TargetEngine:        target,
				SpeakerRef:          "",
				TargetModel:         "",
				VoicePrompt:         strings.TrimSpace(voice.VoicePrompt),
				RefWAVPath:          refPath,
				RefTranscript:       transcript,
				Gender:              gender,
				PromptWAV:           wav,
				Mode:                "zero_shot",
				CrossEngineFallback: true,
				FallbackReason:      "local_ref_anchor",
			}
			logCrossEngineFallback(tenantID, voice.ID, voiceEngine, target, res)
			return res
		}
	}

	// 2. Explicit fallback_id -> load if enabled and local.
	if fbID := strings.TrimSpace(voice.FallbackID); fbID != "" && r != nil && r.Store != nil {
		if fb, err := r.Store.GetVoice(ctx, tenantID, fbID); err == nil && fb.Enabled {
			fbEngine := normalizeVoiceEngine(fb.EngineKind)
			if isLocalVoiceEngine(fbEngine) {
				res := r.resolveForLocalTarget(fb, fbEngine, target)
				res.CrossEngineFallback = true
				res.FallbackReason = "fallback_id"
				logCrossEngineFallback(tenantID, voice.ID, voiceEngine, target, res)
				return res
			}
		}
	}

	// 3. Tenant local fallback matching gender + tags overlap.
	if r != nil && r.Store != nil {
		if fb, ok, err := r.Store.FindLocalFallbackVoice(ctx, tenantID, gender, voice.Tags); err == nil && ok && fb.Enabled {
			fbEngine := normalizeVoiceEngine(fb.EngineKind)
			if isLocalVoiceEngine(fbEngine) {
				res := r.resolveForLocalTarget(fb, fbEngine, target)
				res.CrossEngineFallback = true
				res.FallbackReason = "local_gender_tags"
				logCrossEngineFallback(tenantID, voice.ID, voiceEngine, target, res)
				return res
			}
		}
	}

	// 4. Built-in same-gender local preset (Serena for female/neutral, Uncle_Fu for male).
	res := builtinLocalVoice(target, gender, true, "builtin_local_preset")
	logCrossEngineFallback(tenantID, voice.ID, voiceEngine, target, res)
	return res
}

func (r *VoiceResolver) healLocalToLocal(voice store.Voice, voiceEngine, target string) ResolvedCallVoice {
	gender := normalizeVoiceGender(voice.Gender)
	transcript := voiceTranscript(voice)
	if refPath := strings.TrimSpace(voice.RefWAVPath); refPath != "" {
		if wav, ok := r.loadCachedWAV(voice, transcript); ok {
			localEngine := concreteLocalEngine(target, EngineLocalCosy)
			mode := "zero_shot"
			if localEngine == EngineLocalQwen3 {
				mode = "qwen3_clone"
			} else if localEngine == EngineLocalMOSS {
				mode = "moss_clone"
			}
			res := ResolvedCallVoice{
				VoiceID:             voice.ID,
				SourceKind:          strings.TrimSpace(voice.SourceKind),
				EngineKind:          localEngine,
				TargetEngine:        target,
				SpeakerRef:          "",
				VoicePrompt:         strings.TrimSpace(voice.VoicePrompt),
				RefWAVPath:          refPath,
				RefTranscript:       transcript,
				Gender:              gender,
				PromptWAV:           wav,
				Mode:                mode,
				CrossEngineFallback: true,
				FallbackReason:      "local_ref_anchor",
			}
			logCrossEngineFallback(voice.TenantID, voice.ID, voiceEngine, target, res)
			return res
		}
	}
	res := builtinLocalVoice(target, gender, true, "builtin_local_preset")
	logCrossEngineFallback(voice.TenantID, voice.ID, voiceEngine, target, res)
	return res
}

func (r *VoiceResolver) resolveForLocalTarget(fb store.Voice, fbEngine, target string) ResolvedCallVoice {
	if isCascadeTarget(target) || target == fbEngine {
		return r.resolveDirect(fb, fbEngine, target)
	}
	return r.healLocalToLocal(fb, fbEngine, target)
}

func (r *VoiceResolver) loadCachedWAV(voice store.Voice, transcript string) ([]byte, bool) {
	if r == nil || r.Cache == nil {
		return nil, false
	}
	refPath := strings.TrimSpace(voice.RefWAVPath)
	if refPath == "" {
		return nil, false
	}
	entry, _, err := r.Cache.GetOrLoad(voice.TenantID, voice.ID, refPath, voice.SealHash, transcript)
	if err != nil || len(entry.WAVBytes) == 0 {
		return nil, false
	}
	return entry.WAVBytes, true
}

func logCrossEngineFallback(tenantID, origVoiceID, origEngine, targetEngine string, res ResolvedCallVoice) {
	slog.Info("voice_cross_engine_fallback",
		"tenant_id", tenantID,
		"orig_voice_id", origVoiceID,
		"orig_engine", origEngine,
		"target_engine", targetEngine,
		"resolved_voice_id", res.VoiceID,
		"resolved_engine", res.EngineKind,
		"resolved_mode", res.Mode,
		"resolved_speaker_ref", res.SpeakerRef,
		"fallback_reason", res.FallbackReason,
	)
}

func builtinLocalVoice(target, gender string, fallback bool, reason string) ResolvedCallVoice {
	g := normalizeVoiceGender(gender)
	switch target {
	case EngineLocalCosy:
		return ResolvedCallVoice{
			SourceKind:          "preset",
			EngineKind:          EngineLocalCosy,
			TargetEngine:        EngineLocalCosy,
			SpeakerRef:          defaultCosySpeaker(g),
			TargetModel:         "Fun-CosyVoice3",
			Gender:              g,
			Mode:                "sft",
			CrossEngineFallback: fallback,
			FallbackReason:      reason,
		}
	case EngineLocalMOSS:
		return ResolvedCallVoice{
			SourceKind:          "preset",
			EngineKind:          EngineLocalMOSS,
			TargetEngine:        EngineLocalMOSS,
			SpeakerRef:          defaultMOSSSpeaker(g),
			TargetModel:         defaultMOSSModel,
			Gender:              g,
			Mode:                "moss_preset",
			CrossEngineFallback: fallback,
			FallbackReason:      reason,
		}
	default:
		effectiveTarget := target
		if effectiveTarget == "" {
			effectiveTarget = EngineLocalQwen3
		}
		return ResolvedCallVoice{
			SourceKind:          "preset",
			EngineKind:          EngineLocalQwen3,
			TargetEngine:        effectiveTarget,
			SpeakerRef:          defaultQwen3Speaker(g),
			TargetModel:         qwen3CustomVoiceModel,
			Gender:              g,
			Mode:                "qwen3_preset",
			CrossEngineFallback: fallback,
			FallbackReason:      reason,
		}
	}
}

func normalizeTargetEngine(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return ""
	case EngineLocalCosy, "cosy":
		return EngineLocalCosy
	case EngineLocalQwen3, "qwen3":
		return EngineLocalQwen3
	case EngineLocalMOSS:
		return EngineLocalMOSS
	case "cascade", DriverLocalCascade:
		return DriverLocalCascade
	case EngineBailianCloud, DriverBailianRT:
		return EngineBailianCloud
	case EngineDoubaoCloud, DriverDoubaoRT:
		return EngineDoubaoCloud
	case EngineMOSSCloud, DriverMOSSLive:
		return EngineMOSSCloud
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

func normalizeVoiceEngine(raw string) string {
	norm := normalizeTargetEngine(raw)
	if norm == "" || norm == DriverLocalCascade {
		return EngineLocalCosy
	}
	return norm
}

func isCloudVoiceEngine(engine string) bool {
	switch engine {
	case EngineBailianCloud, EngineDoubaoCloud, EngineMOSSCloud:
		return true
	default:
		return false
	}
}

func isLocalVoiceEngine(engine string) bool {
	switch engine {
	case EngineLocalCosy, EngineLocalQwen3, EngineLocalMOSS:
		return true
	default:
		return false
	}
}

func isCascadeTarget(target string) bool {
	return target == DriverLocalCascade || target == "cascade"
}

func isLocalTargetEngine(target string) bool {
	return isLocalVoiceEngine(target) || isCascadeTarget(target)
}

func concreteLocalEngine(target, defaultEngine string) string {
	if isLocalVoiceEngine(target) {
		return target
	}
	return defaultEngine
}

func normalizeVoiceGender(gender string) string {
	switch strings.ToLower(strings.TrimSpace(gender)) {
	case "male", "m":
		return "male"
	case "neutral":
		return "neutral"
	default:
		return "female"
	}
}

func defaultQwen3Speaker(gender string) string {
	if gender == "male" {
		return "Uncle_Fu"
	}
	return "Serena"
}

func defaultMOSSSpeaker(gender string) string {
	if gender == "male" {
		return "moss_steady_m"
	}
	return "moss_warm_f"
}

func defaultCosySpeaker(gender string) string {
	if gender == "male" {
		return "中文男"
	}
	return "中文女"
}

func voiceTranscript(v store.Voice) string {
	if t := strings.TrimSpace(v.RefTranscript); t != "" {
		return t
	}
	if t := strings.TrimSpace(v.PreviewText); t != "" {
		return t
	}
	return strings.TrimSpace(v.Phrase)
}
