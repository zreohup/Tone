package speech

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"strconv"
	"strings"

	"tone/internal/store"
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
	Gender              string         `json:"gender,omitempty"`
	Meta                map[string]any `json:"meta,omitempty"`
	PromptWAV           []byte         `json:"-"`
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
	CloudTTSReady    bool
	OnPrem           bool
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
	onPrem := in.OnPrem || isVoiceNetModeOnPrem()

	// Air-gapped / onprem guard: never emit cloud voices or leak cloud IDs when on-prem is enforced.
	if onPrem && isCloudVoiceEngine(voiceEngine) {
		healTarget := target
		if !isLocalTargetEngine(healTarget) {
			healTarget = DriverLocalCascade
		}
		return r.healCloudToLocal(ctx, tenantID, voice, voiceEngine, healTarget)
	}

	// Cloud TTS voice (e.g. minimax_cloud) on local_cascade when cloud TTS is ready and not on-prem:
	// preserve the cloud TTS identity so CascadeDriver synthesizes with the real cloud voice.
	if isCascadeTarget(target) && isCloudTTSEngine(voiceEngine) && in.CloudTTSReady && !onPrem {
		return r.resolveDirect(voice, voiceEngine, voiceEngine)
	}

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
		Meta:          parseVoiceMeta(voice.Meta),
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
	case EngineLocalVoxCPM:
		if len(promptWAV) > 0 {
			res.Mode = "voxcpm_clone"
		} else if res.VoicePrompt != "" {
			res.Mode = "voxcpm_design"
		} else {
			res.Mode = "voxcpm_preset"
			if res.SpeakerRef == "" {
				res.SpeakerRef = defaultVoxCPMSpeaker(res.Gender)
			}
		}
		if res.TargetModel == "" {
			res.TargetModel = toneCPMDefaultModel
		}
	case EngineLocalMing:
		if len(promptWAV) > 0 {
			res.Mode = "ming_clone"
		} else if strings.EqualFold(metaString(res.Meta, "ming_mode"), "freeform") {
			res.Mode = "ming_freeform"
		} else if res.VoicePrompt != "" {
			res.Mode = "ming_design"
		} else {
			res.Mode = "ming_preset"
			if res.SpeakerRef == "" {
				res.SpeakerRef = defaultMingSpeaker(res.Gender)
			}
		}
		if res.TargetModel == "" {
			res.TargetModel = mingDefaultModel
		}
	case EngineOpenAITTS:
		if len(promptWAV) > 0 {
			res.Mode = "openai_clone"
		} else {
			res.Mode = "openai_preset"
			if res.SpeakerRef == "" {
				res.SpeakerRef = defaultOpenAITTSSpeaker(res.Gender)
			}
		}
		if res.TargetModel == "" {
			res.TargetModel = defaultOpenAITTSModel
		}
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
				Mode:                localCloneMode(localEngine),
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
				Mode:                localCloneMode(localEngine),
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
	case EngineLocalVoxCPM:
		return ResolvedCallVoice{
			SourceKind:          "preset",
			EngineKind:          EngineLocalVoxCPM,
			TargetEngine:        EngineLocalVoxCPM,
			SpeakerRef:          defaultVoxCPMSpeaker(g),
			TargetModel:         toneCPMDefaultModel,
			Gender:              g,
			Mode:                "voxcpm_preset",
			CrossEngineFallback: fallback,
			FallbackReason:      reason,
		}
	case EngineLocalMing:
		return ResolvedCallVoice{
			SourceKind:          "preset",
			EngineKind:          EngineLocalMing,
			TargetEngine:        EngineLocalMing,
			SpeakerRef:          defaultMingSpeaker(g),
			TargetModel:         mingDefaultModel,
			Gender:              g,
			Mode:                "ming_preset",
			CrossEngineFallback: fallback,
			FallbackReason:      reason,
		}
	case EngineOpenAITTS:
		return ResolvedCallVoice{
			SourceKind:          "preset",
			EngineKind:          EngineOpenAITTS,
			TargetEngine:        EngineOpenAITTS,
			SpeakerRef:          defaultOpenAITTSSpeaker(g),
			TargetModel:         defaultOpenAITTSModel,
			Gender:              g,
			Mode:                "openai_preset",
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
	case EngineLocalCosy, "cosy", "local_tts":
		return EngineLocalCosy
	case EngineLocalQwen3, "qwen3":
		return EngineLocalQwen3
	case EngineLocalMOSS:
		return EngineLocalMOSS
	case EngineLocalMing, "ming":
		return EngineLocalMing
	case EngineLocalVoxCPM, "voxcpm":
		return EngineLocalVoxCPM
	case EngineOpenAITTS, "openai":
		return EngineOpenAITTS
	case "cascade", DriverLocalCascade:
		return DriverLocalCascade
	case EngineBailianCloud, DriverBailianRT:
		return EngineBailianCloud
	case EngineDoubaoCloud, DriverDoubaoRT:
		return EngineDoubaoCloud
	case EngineMOSSCloud, DriverMOSSLive:
		return EngineMOSSCloud
	case EngineMiniMaxCloud, "minimax_tts", "minimax":
		return EngineMiniMaxCloud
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
	case EngineBailianCloud, EngineDoubaoCloud, EngineMOSSCloud, EngineMiniMaxCloud:
		return true
	default:
		return false
	}
}

func isCloudTTSEngine(engine string) bool {
	return engine == EngineMiniMaxCloud
}

func isVoiceNetModeOnPrem() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv("TONE_NET_MODE")), "onprem")
}

func isLocalVoiceEngine(engine string) bool {
	switch engine {
	case EngineLocalCosy, EngineLocalQwen3, EngineLocalMOSS, EngineLocalMing, EngineLocalVoxCPM, EngineOpenAITTS:
		return true
	default:
		return false
	}
}

func localCloneMode(localEngine string) string {
	switch localEngine {
	case EngineLocalQwen3:
		return "qwen3_clone"
	case EngineLocalMOSS:
		return "moss_clone"
	case EngineLocalVoxCPM:
		return "voxcpm_clone"
	case EngineLocalMing:
		return "ming_clone"
	case EngineOpenAITTS:
		return "openai_clone"
	default:
		return "zero_shot"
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

func defaultVoxCPMSpeaker(gender string) string {
	if gender == "male" {
		return "voxcpm_steady_male"
	}
	return "voxcpm_warm_female"
}

func defaultMingSpeaker(_ string) string {
	return "lingguang"
}

func defaultOpenAITTSSpeaker(gender string) string {
	switch gender {
	case "male":
		return "onyx"
	case "neutral":
		return "alloy"
	default:
		return "nova"
	}
}

func parseVoiceMeta(raw json.RawMessage) map[string]any {
	if len(raw) == 0 {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil || len(m) == 0 {
		return nil
	}
	return m
}

func metaString(meta map[string]any, key string) string {
	if len(meta) == 0 {
		return ""
	}
	v, ok := meta[key]
	if !ok || v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return strings.TrimSpace(s)
	}
	return ""
}

func metaFloat(meta map[string]any, key string) float64 {
	if len(meta) == 0 {
		return 0
	}
	v, ok := meta[key]
	if !ok || v == nil {
		return 0
	}
	switch n := v.(type) {
	case float64:
		return n
	case float32:
		return float64(n)
	case int:
		return float64(n)
	case int64:
		return float64(n)
	case string:
		if parsed, err := strconv.ParseFloat(strings.TrimSpace(n), 64); err == nil {
			return parsed
		}
	}
	return 0
}

func metaInt(meta map[string]any, key string) int {
	if len(meta) == 0 {
		return 0
	}
	v, ok := meta[key]
	if !ok || v == nil {
		return 0
	}
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	case string:
		if parsed, err := strconv.Atoi(strings.TrimSpace(n)); err == nil {
			return parsed
		}
	}
	return 0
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
