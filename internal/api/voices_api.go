package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"tone/internal/seal"
	"tone/internal/speech"
	"tone/internal/store"
)

const (
	errCodeCloudBlockedOnPrem       = "cloud_blocked_onprem"
	errCodeRateLimited              = "rate_limited"
	ErrCodeVoiceEngineNotConfigured = "voice_engine_not_configured"
	ErrCodeVoicePreviewFailed       = "voice_preview_failed"

	voiceDesignSessionTTLSec = 900
	voiceDesignSessionTTL    = 15 * time.Minute
	voicePreviewMaxRunes     = 120
	voicePreviewRateLimitMin = 15
	voicePromptMinRunes      = 8
	voicePromptMaxRunes      = 400
	voiceDesignTextMinRunes  = 6
	voiceDesignTextMaxRunes  = 180
)

var errVoiceEngineNotConfigured = errors.New("语音引擎尚未配置，请先在金库中配置对应语音引擎的服务地址或密钥")

func voiceEngineNotConfiguredErr(_ string) error {
	return errVoiceEngineNotConfigured
}

func writeVoiceSynthError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, speech.ErrCloudBlockedOnPrem) {
		writeError(w, r, http.StatusForbidden, errCodeCloudBlockedOnPrem, err.Error())
		return
	}
	if errors.Is(err, speech.ErrMingModeConflict) {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, err.Error())
		return
	}
	if errors.Is(err, errVoiceEngineNotConfigured) {
		writeError(w, r, http.StatusUnprocessableEntity, ErrCodeVoiceEngineNotConfigured, err.Error())
		return
	}
	writeError(w, r, http.StatusBadGateway, ErrCodeVoicePreviewFailed, err.Error())
}

var voiceImpersonationBlocklist = []string{
	"习近平",
	"特朗普",
	"川普",
	"拜登",
	"普京",
	"马斯克",
	"雷军",
	"马云",
	"刘德华",
	"周杰伦",
	"郭德纲",
	"林志玲",
	"taylor swift",
	"elon musk",
	"donald trump",
	"joe biden",
	"barack obama",
	"xi jinping",
	"vladimir putin",
	"jay chou",
	"模仿名人",
	"仿冒明星",
	"impersonate",
}

type voiceDesignStoredCand struct {
	Index       int     `json:"index"`
	RawWAVB64   string  `json:"raw_wav_b64"`
	SampleRate  int     `json:"sample_rate"`
	DurationMS  int     `json:"duration_ms"`
	SNRdB       float64 `json:"snr_db"`
	SpeakerRef  string  `json:"speaker_ref"`
	TargetModel string  `json:"target_model"`
}

type voiceDesignSession struct {
	Token       string                  `json:"token"`
	TenantID    string                  `json:"tenant_id"`
	EngineKind  string                  `json:"engine_kind"`
	VoicePrompt string                  `json:"voice_prompt"`
	PreviewText string                  `json:"preview_text"`
	Gender      string                  `json:"gender"`
	Lang        string                  `json:"lang"`
	TargetModel string                  `json:"target_model"`
	Meta        json.RawMessage         `json:"meta,omitempty"`
	CreatedAt   time.Time               `json:"created_at"`
	Candidates  []voiceDesignStoredCand `json:"candidates"`
}

type voiceDesignPublicCand struct {
	Index         int     `json:"index"`
	SampleRate    int     `json:"sample_rate"`
	DurationMS    int     `json:"duration_ms"`
	SNRdB         float64 `json:"snr_db"`
	SpeakerRef    string  `json:"speaker_ref,omitempty"`
	TargetModel   string  `json:"target_model,omitempty"`
	PreviewWAVB64 string  `json:"preview_wav_b64"`
}

func (p *Portal) isOnPremNetMode() bool {
	if strings.EqualFold(strings.TrimSpace(p.edition), EditionOnPrem) {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(os.Getenv("TONE_NET_MODE")), EditionOnPrem)
}

func isCloudVoiceEngine(engine string) bool {
	switch strings.ToLower(strings.TrimSpace(engine)) {
	case "moss_cloud", "doubao_cloud", "bailian_cloud", "minimax_cloud":
		return true
	default:
		return false
	}
}

func isLocalVoiceEngine(engine string) bool {
	switch strings.ToLower(strings.TrimSpace(engine)) {
	case "local_qwen3", "local_moss", "local_cosy", "local_ming", "local_voxcpm", "openai_tts":
		return true
	default:
		return false
	}
}

func isValidVoiceEngine(engine string) bool {
	return isLocalVoiceEngine(engine) || isCloudVoiceEngine(engine)
}

func parseVoiceMetaMap(meta json.RawMessage) map[string]any {
	if len(meta) == 0 {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal(meta, &m); err != nil {
		return nil
	}
	return m
}

func metaSkipClean(meta json.RawMessage) bool {
	m := parseVoiceMetaMap(meta)
	if m == nil {
		return false
	}
	if b, ok := m["skip_clean"].(bool); ok {
		return b
	}
	return false
}

func metaStringField(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	if s, ok := m[key].(string); ok {
		return strings.TrimSpace(s)
	}
	return ""
}

func metaFloatField(m map[string]any, key string) float64 {
	if m == nil {
		return 0
	}
	if v, ok := m[key].(float64); ok {
		return v
	}
	return 0
}

func metaIntField(m map[string]any, key string) int {
	if m == nil {
		return 0
	}
	if v, ok := m[key].(float64); ok {
		return int(v)
	}
	return 0
}

const mingFreeformPromptSentinel = "导演自由表达模式"

func validateMingVoiceMeta(engineKind, speakerRef, voicePrompt string, meta json.RawMessage) error {
	if strings.ToLower(strings.TrimSpace(engineKind)) != speech.EngineLocalMing {
		return nil
	}
	m := parseVoiceMetaMap(meta)
	if m == nil {
		return nil
	}
	mingMode := metaStringField(m, "ming_mode")
	if mingMode == "" {
		return nil
	}
	vp := strings.TrimSpace(voicePrompt)
	spk := strings.TrimSpace(speakerRef)
	if strings.EqualFold(mingMode, "freeform") {
		if vp == mingFreeformPromptSentinel {
			vp = ""
		}
		if strings.HasPrefix(spk, "vc_") {
			spk = ""
		}
	}
	return speech.ValidateMingRequest(speech.MingRequest{
		SpeakerRef:  spk,
		VoicePrompt: vp,
		MingMode:    mingMode,
		Emotion:     metaStringField(m, "emotion"),
		Dialect:     metaStringField(m, "dialect"),
	})
}

func pcm16LEToInt16(raw []byte) []int16 {
	n := len(raw) / 2
	out := make([]int16, n)
	for i := 0; i < n; i++ {
		out[i] = int16(binary.LittleEndian.Uint16(raw[i*2 : i*2+2]))
	}
	return out
}

func prepareVoiceRefWAV(raw []byte, hintRate int, meta json.RawMessage) ([]byte, float64, error) {
	if len(raw) == 0 {
		return nil, 0, errors.New("empty voice reference audio")
	}
	pcm24k, wav24k, snrDB, err := speech.Resample24K(raw, hintRate)
	if err != nil {
		return nil, 0, err
	}
	if metaSkipClean(meta) {
		return wav24k, snrDB, nil
	}
	cleaned := speech.CleanNoise(pcm24k)
	samples := pcm16LEToInt16(cleaned)
	if len(samples) == 0 {
		return wav24k, snrDB, nil
	}
	return speech.EncodeMonoWAV(samples, 24000), speech.ComputePCM16SNRdB(samples), nil
}

func hasPathTraversalToken(s string) bool {
	return strings.Contains(s, "..") || strings.Contains(s, "/") || strings.Contains(s, `\`)
}

func matchesImpersonationBlocklist(s string) bool {
	lower := strings.ToLower(strings.TrimSpace(s))
	if lower == "" {
		return false
	}
	for _, kw := range voiceImpersonationBlocklist {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}

func isMingFreeformMode(engineKind string, meta json.RawMessage) bool {
	if strings.ToLower(strings.TrimSpace(engineKind)) != speech.EngineLocalMing {
		return false
	}
	return strings.EqualFold(metaStringField(parseVoiceMetaMap(meta), "ming_mode"), "freeform")
}

func validateVoiceDesignText(previewText string) error {
	tTrim := strings.TrimSpace(previewText)
	tLen := utf8.RuneCountInString(tTrim)
	if tLen < voiceDesignTextMinRunes || tLen > voiceDesignTextMaxRunes {
		return fmt.Errorf("preview_text must be between %d and %d characters", voiceDesignTextMinRunes, voiceDesignTextMaxRunes)
	}
	return nil
}

func validateVoiceDesignPromptAndText(prompt, previewText string) error {
	pTrim := strings.TrimSpace(prompt)
	pLen := utf8.RuneCountInString(pTrim)
	if pLen < voicePromptMinRunes || pLen > voicePromptMaxRunes {
		return fmt.Errorf("voice_prompt must be between %d and %d characters", voicePromptMinRunes, voicePromptMaxRunes)
	}
	if hasPathTraversalToken(pTrim) {
		return errors.New("voice_prompt contains forbidden path characters")
	}
	if matchesImpersonationBlocklist(pTrim) {
		return errors.New("voice_prompt rejected by public-figure impersonation policy")
	}
	return validateVoiceDesignText(previewText)
}

func (p *Portal) voicePreviewQIMKey() []byte {
	if p.vault != nil {
		if k, err := p.vault.DeriveSubkey("tone:voice-preview-qim:v1", 32); err == nil && len(k) > 0 {
			return k
		}
	}
	sum := sha256.Sum256([]byte("tone:voice-preview-qim:fallback:v1|" + p.edition))
	return sum[:]
}

func voiceTenantTag16(tenantID string) uint16 {
	sum := sha256.Sum256([]byte(strings.TrimSpace(tenantID)))
	return binary.BigEndian.Uint16(sum[:2])
}

func voicePreviewWMTag32(tenantID, subject string) int32 {
	sum := sha256.Sum256([]byte(strings.TrimSpace(tenantID) + "|" + strings.TrimSpace(subject)))
	return int32(binary.BigEndian.Uint32(sum[:4]))
}

func resampleMonoTo8k(pcm []int16, srcRate int) []int16 {
	if srcRate <= 0 || srcRate == seal.SampleRate8k {
		out := make([]int16, len(pcm))
		copy(out, pcm)
		return out
	}
	if len(pcm) == 0 {
		return nil
	}
	if srcRate > seal.SampleRate8k && srcRate%seal.SampleRate8k == 0 {
		factor := srcRate / seal.SampleRate8k
		outLen := len(pcm) / factor
		out := make([]int16, outLen)
		for i := 0; i < outLen; i++ {
			var acc int32
			base := i * factor
			for j := 0; j < factor; j++ {
				acc += int32(pcm[base+j])
			}
			out[i] = int16(acc / int32(factor))
		}
		return out
	}
	outLen := int(math.Round(float64(len(pcm)) * float64(seal.SampleRate8k) / float64(srcRate)))
	if outLen <= 0 {
		return nil
	}
	out := make([]int16, outLen)
	ratio := float64(srcRate) / float64(seal.SampleRate8k)
	for i := 0; i < outLen; i++ {
		srcPos := float64(i) * ratio
		idx := int(srcPos)
		if idx >= len(pcm)-1 {
			out[i] = pcm[len(pcm)-1]
			continue
		}
		frac := srcPos - float64(idx)
		v := float64(pcm[idx])*(1.0-frac) + float64(pcm[idx+1])*frac
		out[i] = int16(math.Round(v))
	}
	return out
}

func (p *Portal) embedVoicePreviewWAV(tenantID, subject string, rawWAV []byte) ([]byte, error) {
	pcm, sr, err := speech.DecodeMonoWAV(rawWAV)
	if err != nil {
		return nil, err
	}
	pcm8k := resampleMonoTo8k(pcm, sr)
	if len(pcm8k) < seal.SampleRate8k {
		padded := make([]int16, seal.SampleRate8k)
		copy(padded, pcm8k)
		pcm8k = padded
	}
	kQIM := p.voicePreviewQIMKey()
	tag16 := voiceTenantTag16(tenantID)
	wm32 := voicePreviewWMTag32(tenantID, subject)
	if err := seal.EmbedLeftQIM(pcm8k, kQIM, tag16, wm32); err != nil {
		return nil, err
	}
	return speech.EncodeMonoWAV(pcm8k, seal.SampleRate8k), nil
}

func synthesizeOfflineVoiceWAV(tenantID, seedKey, text string, sampleRate int) []byte {
	if sampleRate <= 0 {
		sampleRate = 24000
	}
	durSamples := (sampleRate * 12) / 10 // 1.2s (>= 8000 samples when downsampled to 8kHz)
	sum := sha256.Sum256([]byte(tenantID + "|" + seedKey + "|" + text))
	baseFreq := 220.0 + float64(sum[0]%180)
	pcm := make([]int16, durSamples)
	fade := sampleRate / 20
	for i := 0; i < durSamples; i++ {
		env := 1.0
		if i < fade {
			env = float64(i) / float64(fade)
		} else if i > durSamples-fade {
			env = float64(durSamples-i) / float64(fade)
		}
		t := float64(i) / float64(sampleRate)
		sig := 0.65*math.Sin(2.0*math.Pi*baseFreq*t) + 0.35*math.Sin(2.0*math.Pi*(baseFreq*2.0)*t)
		pcm[i] = int16(math.Round(7000.0 * env * sig))
	}
	return speech.EncodeMonoWAV(pcm, sampleRate)
}

func (p *Portal) voiceAudioDir() string {
	dir := strings.TrimSpace(p.cfg.AudioBaseDir)
	if dir == "" {
		dir = strings.TrimSpace(os.Getenv("TONE_AUDIO_DIR"))
	}
	if dir == "" {
		dir = filepath.Join(os.TempDir(), "tone-recordings")
	}
	return dir
}

func (p *Portal) localEngineURL(engineKind string) string {
	switch strings.ToLower(strings.TrimSpace(engineKind)) {
	case "local_qwen3":
		return strings.TrimRight(strings.TrimSpace(os.Getenv("TONE_QWEN3_TTS_URL")), "/")
	case "local_moss":
		return strings.TrimRight(strings.TrimSpace(os.Getenv("TONE_MOSS_LOCAL_TTS_URL")), "/")
	case "local_cosy":
		return strings.TrimRight(strings.TrimSpace(os.Getenv("TONE_COSY_TTS_URL")), "/")
	case "local_ming":
		return strings.TrimRight(strings.TrimSpace(os.Getenv("TONE_MING_TTS_URL")), "/")
	case "local_voxcpm":
		return strings.TrimRight(strings.TrimSpace(os.Getenv("TONE_VOXCPM_TTS_URL")), "/")
	case "openai_tts":
		return strings.TrimRight(strings.TrimSpace(os.Getenv("TONE_OPENAI_TTS_URL")), "/")
	default:
		return ""
	}
}

func (p *Portal) resolveLocalEngineEndpoint(ctx context.Context, tenantID, engineKind string) (baseURL, apiKey string) {
	if u := p.localEngineURL(engineKind); u != "" {
		return u, ""
	}
	if p.store == nil {
		return "", ""
	}
	wantProto := strings.ToLower(strings.TrimSpace(engineKind))
	if wantProto == "local_cosy" {
		wantProto = "local_tts"
	}
	chain, err := p.store.ResolveProviderCreds(ctx, tenantID, "tts", "")
	if err != nil {
		return "", ""
	}
	for _, env := range chain.Creds {
		if strings.ToLower(strings.TrimSpace(env.Protocol)) != wantProto {
			continue
		}
		u := strings.TrimRight(strings.TrimSpace(env.BaseURL), "/")
		if u == "" {
			continue
		}
		key := ""
		if len(env.SecretEnc) > 0 && p.vault != nil && !strings.EqualFold(env.AuthScheme, "none") {
			aad := seal.CredAAD{
				TenantID:  env.TenantID,
				Kind:      "cred:" + nonEmptyOr(env.Category, "tts"),
				ManagedBy: env.ManagedBy,
				RecordID:  env.CredID,
			}
			_ = p.vault.BorrowSecret(env.DEKWrap, aad, env.SecretEnc, func(plain []byte) error {
				key = strings.TrimSpace(string(plain))
				return nil
			})
		}
		return u, key
	}
	return "", ""
}

func matchCloudEngineProtocol(engineKind, protocol, name string) bool {
	p := strings.ToLower(strings.TrimSpace(protocol))
	n := strings.ToLower(strings.TrimSpace(name))
	switch engineKind {
	case "bailian_cloud":
		return strings.Contains(p, "bailian") || strings.Contains(p, "dashscope") || strings.Contains(n, "bailian") || strings.Contains(n, "百炼")
	case "doubao_cloud":
		return strings.Contains(p, "doubao") || strings.Contains(p, "volc") || strings.Contains(n, "doubao") || strings.Contains(n, "豆包")
	case "moss_cloud":
		return strings.Contains(p, "moss") || strings.Contains(n, "moss")
	case "minimax_cloud":
		return strings.Contains(p, "minimax") || strings.Contains(n, "minimax")
	default:
		return false
	}
}

func (p *Portal) resolveCloudVoiceCred(ctx context.Context, tenantID, engineKind string) *speech.CloudVoiceCred {
	if p.store == nil {
		return nil
	}
	categories := []string{"tts", "realtime"}
	for _, cat := range categories {
		chain, err := p.store.ResolveProviderCreds(ctx, tenantID, cat, "")
		if err != nil {
			continue
		}
		for _, env := range chain.Creds {
			if !matchCloudEngineProtocol(engineKind, env.Protocol, env.CredID) {
				continue
			}
			cred := &speech.CloudVoiceCred{
				BaseURL:     strings.TrimSpace(env.BaseURL),
				TargetModel: strings.TrimSpace(env.ModelName),
				Extra:       map[string]string{},
			}
			if len(env.ExtraCfg) > 0 {
				var rawMap map[string]any
				if jErr := json.Unmarshal(env.ExtraCfg, &rawMap); jErr == nil {
					for k, v := range rawMap {
						if s, ok := v.(string); ok {
							cred.Extra[k] = s
						}
					}
					cred.AppID = cred.Extra["app_id"]
					cred.ResourceID = cred.Extra["resource_id"]
					if cred.AccessKey == "" {
						cred.AccessKey = cred.Extra["access_key"]
					}
				}
			}
			if len(env.SecretEnc) > 0 && p.vault != nil {
				aad := seal.CredAAD{
					TenantID:  env.TenantID,
					Kind:      "cred:" + nonEmptyOr(env.Category, cat),
					ManagedBy: env.ManagedBy,
					RecordID:  env.CredID,
				}
				if bErr := p.vault.BorrowSecret(env.DEKWrap, aad, env.SecretEnc, func(plain []byte) error {
					cred.APIKey = strings.TrimSpace(string(plain))
					if cred.AccessKey == "" {
						cred.AccessKey = cred.APIKey
					}
					return nil
				}); bErr != nil {
					cred.APIKey = ""
				}
			}
			return cred
		}
	}
	return nil
}

func (p *Portal) checkVoicePreviewRateLimit(ctx context.Context, tenantID string) (bool, error) {
	if p.kv == nil {
		return true, nil
	}
	key := "tone:vcatprev:rl:" + strings.TrimSpace(tenantID)
	cnt, err := p.kv.IncrWithWindow(ctx, key, time.Minute)
	if err != nil {
		return true, err
	}
	return cnt <= voicePreviewRateLimitMin, nil
}

func voiceDesignIndexKey(tenantID string) string {
	return "tone:vdesign_idx:" + strings.TrimSpace(tenantID)
}

func (p *Portal) countPendingVoiceDesigns(ctx context.Context, tenantID string) int {
	if p.kv == nil {
		return 0
	}
	raw, ok, err := p.kv.Get(ctx, voiceDesignIndexKey(tenantID))
	if err != nil || !ok || strings.TrimSpace(raw) == "" {
		return 0
	}
	var tokens []string
	if err := json.Unmarshal([]byte(raw), &tokens); err != nil {
		return 0
	}
	live := make([]string, 0, len(tokens))
	for _, tok := range tokens {
		if tok == "" {
			continue
		}
		if _, exists, gErr := p.kv.Get(ctx, voiceDesignKVKey(tenantID, tok)); gErr == nil && exists {
			live = append(live, tok)
		}
	}
	if len(live) != len(tokens) {
		if b, mErr := json.Marshal(live); mErr == nil {
			_ = p.kv.Set(ctx, voiceDesignIndexKey(tenantID), string(b), voiceDesignSessionTTL)
		}
	}
	return len(live)
}

func (p *Portal) trackPendingVoiceDesign(ctx context.Context, tenantID, token string) {
	if p.kv == nil || token == "" {
		return
	}
	var tokens []string
	if raw, ok, err := p.kv.Get(ctx, voiceDesignIndexKey(tenantID)); err == nil && ok && strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &tokens)
	}
	live := make([]string, 0, len(tokens)+1)
	for _, tok := range tokens {
		if tok == "" || tok == token {
			continue
		}
		if _, exists, gErr := p.kv.Get(ctx, voiceDesignKVKey(tenantID, tok)); gErr == nil && exists {
			live = append(live, tok)
		}
	}
	live = append(live, token)
	if b, mErr := json.Marshal(live); mErr == nil {
		_ = p.kv.Set(ctx, voiceDesignIndexKey(tenantID), string(b), voiceDesignSessionTTL)
	}
}

func (p *Portal) untrackPendingVoiceDesign(ctx context.Context, tenantID, token string) {
	if p.kv == nil || token == "" {
		return
	}
	raw, ok, err := p.kv.Get(ctx, voiceDesignIndexKey(tenantID))
	if err != nil || !ok || strings.TrimSpace(raw) == "" {
		return
	}
	var tokens []string
	if err := json.Unmarshal([]byte(raw), &tokens); err != nil {
		return
	}
	live := make([]string, 0, len(tokens))
	for _, tok := range tokens {
		if tok != "" && tok != token {
			live = append(live, tok)
		}
	}
	if b, mErr := json.Marshal(live); mErr == nil {
		_ = p.kv.Set(ctx, voiceDesignIndexKey(tenantID), string(b), voiceDesignSessionTTL)
	}
}

func voiceDesignKVKey(tenantID, token string) string {
	return "tone:vdesign:" + strings.TrimSpace(tenantID) + ":" + strings.TrimSpace(token)
}

func (p *Portal) handleVoicesCatalog(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if r.Method != http.MethodGet {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "GET required")
		return
	}
	q := r.URL.Query()
	engine := strings.ToLower(strings.TrimSpace(q.Get("engine")))
	if engine == "" {
		engine = "all"
	}
	langFilter := strings.ToLower(strings.TrimSpace(q.Get("lang")))
	genderFilter := strings.ToLower(strings.TrimSpace(q.Get("gender")))

	if engine != "all" && !isValidVoiceEngine(engine) {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "unsupported engine parameter")
		return
	}
	if p.isOnPremNetMode() && isCloudVoiceEngine(engine) {
		writeError(w, r, http.StatusForbidden, errCodeCloudBlockedOnPrem, "cloud voice catalog is blocked in onprem mode")
		return
	}

	var engines []string
	if engine == "all" {
		engines = []string{"local_voxcpm", "local_ming", "local_qwen3", "local_moss", "local_cosy", "openai_tts"}
		if !p.isOnPremNetMode() {
			engines = append(engines, "minimax_cloud", "moss_cloud", "doubao_cloud", "bailian_cloud")
		}
	} else {
		engines = []string{engine}
	}

	ctx := r.Context()
	var cloudCli *speech.CloudVoiceClient
	if !p.isOnPremNetMode() {
		cloudCli = speech.NewCloudVoiceClient(p.edition, p.netPolicy.SafeHTTPClient(15*time.Second))
	}

	items := make([]speech.VoiceCatalogItem, 0, 48)
	for _, eng := range engines {
		switch eng {
		case "local_voxcpm":
			baseURL, apiKey := p.resolveLocalEngineEndpoint(ctx, ac.Claims.TID, eng)
			if baseURL != "" {
				cli := speech.NewVoxCPMClient(baseURL, apiKey, p.httpClient)
				if list, err := cli.ListVoices(ctx); err == nil && len(list) > 0 {
					items = append(items, list...)
					continue
				}
			}
			for _, it := range speech.VoxCPMBuiltinVoices() {
				it.EngineReady = false
				items = append(items, it)
			}
		case "local_ming":
			baseURL, apiKey := p.resolveLocalEngineEndpoint(ctx, ac.Claims.TID, eng)
			if baseURL != "" {
				cli := speech.NewMingClient(baseURL, apiKey, p.httpClient)
				if list, err := cli.ListVoices(ctx); err == nil && len(list) > 0 {
					items = append(items, list...)
					continue
				}
			}
			for _, it := range speech.MingBuiltinVoices() {
				it.EngineReady = false
				items = append(items, it)
			}
		case "openai_tts":
			baseURL, apiKey := p.resolveLocalEngineEndpoint(ctx, ac.Claims.TID, eng)
			if baseURL != "" {
				cli := speech.NewOpenAISpeechClient(baseURL, apiKey, p.httpClient)
				if list, err := cli.ListVoices(ctx); err == nil && len(list) > 0 {
					items = append(items, list...)
					continue
				}
			}
			for _, it := range speech.OpenAITTSBuiltinVoices() {
				it.EngineReady = false
				items = append(items, it)
			}
		case "local_qwen3":
			baseURL, apiKey := p.resolveLocalEngineEndpoint(ctx, ac.Claims.TID, eng)
			if baseURL != "" {
				cli := speech.NewQwen3TTSClient(baseURL, apiKey, p.httpClient)
				if list, err := cli.ListVoices(ctx); err == nil && len(list) > 0 {
					items = append(items, list...)
					continue
				}
			}
			for _, it := range speech.Qwen3BuiltinVoices() {
				it.EngineReady = false
				items = append(items, it)
			}
		case "local_moss":
			baseURL, apiKey := p.resolveLocalEngineEndpoint(ctx, ac.Claims.TID, eng)
			if baseURL != "" {
				cli := speech.NewMOSSLocalClient(baseURL, apiKey, p.httpClient)
				if list, err := cli.ListVoices(ctx); err == nil && len(list) > 0 {
					items = append(items, list...)
					continue
				}
			}
			for _, it := range speech.MOSSLocalBuiltinVoices() {
				it.EngineReady = false
				items = append(items, it)
			}
		case "local_cosy":
			baseURL, _ := p.resolveLocalEngineEndpoint(ctx, ac.Claims.TID, eng)
			ready := baseURL != ""
			for _, it := range speech.CosyBuiltinVoices() {
				it.EngineReady = ready
				items = append(items, it)
			}
		case "minimax_cloud", "moss_cloud", "doubao_cloud", "bailian_cloud":
			if cloudCli == nil {
				continue
			}
			cred := p.resolveCloudVoiceCred(ctx, ac.Claims.TID, eng)
			list, err := cloudCli.ListCloudCatalog(ctx, eng, cred)
			if err != nil {
				if errors.Is(err, speech.ErrCloudBlockedOnPrem) {
					writeError(w, r, http.StatusForbidden, errCodeCloudBlockedOnPrem, err.Error())
					return
				}
				continue
			}
			items = append(items, list...)
		}
	}

	adopted := make(map[string]string)
	if p.store != nil {
		if existing, err := p.store.ListVoices(ctx, ac.Claims.TID); err == nil {
			for _, v := range existing {
				if !v.Enabled {
					continue
				}
				key := strings.ToLower(strings.TrimSpace(v.EngineKind)) + "|" + strings.TrimSpace(v.SpeakerRef)
				if _, exists := adopted[key]; !exists {
					adopted[key] = v.ID
				}
			}
		}
	}

	filtered := make([]speech.VoiceCatalogItem, 0, len(items))
	for _, it := range items {
		if langFilter != "" && !strings.HasPrefix(strings.ToLower(strings.TrimSpace(it.Lang)), langFilter) {
			continue
		}
		if genderFilter != "" && !strings.EqualFold(strings.TrimSpace(it.Gender), genderFilter) {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(it.EngineKind)) + "|" + strings.TrimSpace(it.SpeakerRef)
		if vid, ok := adopted[key]; ok {
			it.AdoptedVoiceID = vid
		}
		filtered = append(filtered, it)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"voices":  filtered,
		"edition": p.edition,
		"onprem":  p.isOnPremNetMode(),
	})
}

func (p *Portal) handleVoicesCatalogPreview(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if r.Method != http.MethodPost {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "POST required")
		return
	}
	allowed, rlErr := p.checkVoicePreviewRateLimit(r.Context(), ac.Claims.TID)
	if rlErr == nil && !allowed {
		writeError(w, r, http.StatusTooManyRequests, errCodeRateLimited, "catalog preview rate limit exceeded (15 req/min)")
		return
	}

	var req struct {
		EngineKind  string          `json:"engine_kind"`
		SpeakerRef  string          `json:"speaker_ref"`
		TargetModel string          `json:"target_model"`
		VoicePrompt string          `json:"voice_prompt"`
		Text        string          `json:"text"`
		Meta        json.RawMessage `json:"meta"`
	}
	if err := json.Unmarshal(ac.RawBody, &req); err != nil {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid catalog preview json")
		return
	}
	engineKind := strings.ToLower(strings.TrimSpace(req.EngineKind))
	speakerRef := strings.TrimSpace(req.SpeakerRef)
	if !isValidVoiceEngine(engineKind) || speakerRef == "" || hasPathTraversalToken(speakerRef) {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "valid engine_kind and speaker_ref required")
		return
	}
	if mErr := validateMingVoiceMeta(engineKind, speakerRef, req.VoicePrompt, req.Meta); mErr != nil {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, mErr.Error())
		return
	}
	text := nonEmptyOr(req.Text, "您好，欢迎体验智能语音坐席音色试听。")
	if utf8.RuneCountInString(text) > voicePreviewMaxRunes {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, fmt.Sprintf("preview text exceeds %d characters", voicePreviewMaxRunes))
		return
	}
	if p.isOnPremNetMode() && isCloudVoiceEngine(engineKind) {
		writeError(w, r, http.StatusForbidden, errCodeCloudBlockedOnPrem, "cloud voice preview is blocked in onprem mode")
		return
	}

	rawWAV, err := p.synthesizeEnginePreview(r.Context(), ac.Claims.TID, engineKind, speakerRef, strings.TrimSpace(req.TargetModel), strings.TrimSpace(req.VoicePrompt), text, nil, "", req.Meta)
	if err != nil {
		writeVoiceSynthError(w, r, err)
		return
	}

	wmWAV, err := p.embedVoicePreviewWAV(ac.Claims.TID, engineKind+":"+speakerRef, rawWAV)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
		return
	}

	w.Header().Set("Content-Type", "audio/wav")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Tone-Watermark", "bch51")
	w.WriteHeader(http.StatusOK)
	if _, wErr := w.Write(wmWAV); wErr != nil {
		return
	}
}

func (p *Portal) synthesizeEnginePreview(ctx context.Context, tenantID, engineKind, speakerRef, targetModel, voicePrompt, text string, refWAV []byte, refTranscript string, meta json.RawMessage) ([]byte, error) {
	metaMap := parseVoiceMetaMap(meta)
	switch engineKind {
	case "local_voxcpm":
		baseURL, apiKey := p.resolveLocalEngineEndpoint(ctx, tenantID, engineKind)
		if baseURL == "" {
			return nil, voiceEngineNotConfiguredErr(engineKind)
		}
		cli := speech.NewVoxCPMClient(baseURL, apiKey, p.httpClient)
		wav, err := cli.SynthesizeWAV(ctx, speech.VoxCPMRequest{
			Text:        text,
			VoicePrompt: voicePrompt,
			SpeakerRef:  speakerRef,
			RefAudioWAV: refWAV,
			RefText:     refTranscript,
			Steps:       speech.VoxCPMStepsCall,
		})
		if err != nil {
			return nil, fmt.Errorf("local_voxcpm preview failed: %w", err)
		}
		if len(wav) < 44 {
			return nil, fmt.Errorf("local_voxcpm preview returned invalid wav (%d bytes)", len(wav))
		}
		return wav, nil

	case "local_ming":
		mingMode := metaStringField(metaMap, "ming_mode")
		vp := strings.TrimSpace(voicePrompt)
		spk := strings.TrimSpace(speakerRef)
		if strings.EqualFold(mingMode, "freeform") {
			if vp == mingFreeformPromptSentinel {
				vp = ""
			}
			if strings.HasPrefix(spk, "vc_") {
				spk = ""
			}
		}
		mingReq := speech.MingRequest{
			Text:        text,
			SpeakerRef:  spk,
			VoicePrompt: vp,
			Model:       targetModel,
			MingMode:    mingMode,
			Emotion:     metaStringField(metaMap, "emotion"),
			Dialect:     metaStringField(metaMap, "dialect"),
			RefAudioWAV: refWAV,
			RefText:     refTranscript,
		}
		if err := speech.ValidateMingRequest(mingReq); err != nil {
			return nil, err
		}
		baseURL, apiKey := p.resolveLocalEngineEndpoint(ctx, tenantID, engineKind)
		if baseURL == "" {
			return nil, voiceEngineNotConfiguredErr(engineKind)
		}
		cli := speech.NewMingClient(baseURL, apiKey, p.httpClient)
		wav, err := cli.SynthesizeWAV(ctx, mingReq)
		if err != nil {
			if errors.Is(err, speech.ErrMingModeConflict) {
				return nil, err
			}
			return nil, fmt.Errorf("local_ming preview failed: %w", err)
		}
		if len(wav) < 44 {
			return nil, fmt.Errorf("local_ming preview returned invalid wav (%d bytes)", len(wav))
		}
		return wav, nil

	case "openai_tts":
		baseURL, apiKey := p.resolveLocalEngineEndpoint(ctx, tenantID, engineKind)
		if baseURL == "" {
			return nil, voiceEngineNotConfiguredErr(engineKind)
		}
		cli := speech.NewOpenAISpeechClient(baseURL, apiKey, p.httpClient)
		wav, err := cli.SynthesizeWAV(ctx, speech.OpenAISpeechRequest{
			Text:         text,
			Voice:        speakerRef,
			Model:        targetModel,
			Instructions: nonEmptyOr(metaStringField(metaMap, "instructions"), voicePrompt),
			EmoAlpha:     metaFloatField(metaMap, "emo_alpha"),
			CFMSteps:     metaIntField(metaMap, "cfm_steps"),
			RefAudioWAV:  refWAV,
			RefText:      refTranscript,
		})
		if err != nil {
			return nil, fmt.Errorf("openai_tts preview failed: %w", err)
		}
		if len(wav) < 44 {
			return nil, fmt.Errorf("openai_tts preview returned invalid wav (%d bytes)", len(wav))
		}
		return wav, nil

	case "local_qwen3":
		baseURL, apiKey := p.resolveLocalEngineEndpoint(ctx, tenantID, engineKind)
		if baseURL == "" {
			return nil, voiceEngineNotConfiguredErr(engineKind)
		}
		cli := speech.NewQwen3TTSClient(baseURL, apiKey, p.httpClient)
		mode := "preset"
		if len(refWAV) > 0 {
			mode = "clone"
		}
		wav, err := cli.SynthesizeWAV(ctx, speech.Qwen3TTSRequest{
			Mode:        mode,
			Text:        text,
			SpeakerRef:  speakerRef,
			Model:       targetModel,
			RefAudioWAV: refWAV,
			RefText:     refTranscript,
		})
		if err != nil {
			return nil, fmt.Errorf("local_qwen3 preview failed: %w", err)
		}
		if len(wav) < 44 {
			return nil, fmt.Errorf("local_qwen3 preview returned invalid wav (%d bytes)", len(wav))
		}
		return wav, nil

	case "local_moss":
		baseURL, apiKey := p.resolveLocalEngineEndpoint(ctx, tenantID, engineKind)
		if baseURL == "" {
			return nil, voiceEngineNotConfiguredErr(engineKind)
		}
		cli := speech.NewMOSSLocalClient(baseURL, apiKey, p.httpClient)
		wav, err := cli.SynthesizeWAV(ctx, speech.MOSSLocalTTSRequest{
			Text:           text,
			SpeakerRef:     speakerRef,
			ReferenceAudio: refWAV,
			ReferenceText:  refTranscript,
			Model:          targetModel,
		})
		if err != nil {
			return nil, fmt.Errorf("local_moss preview failed: %w", err)
		}
		if len(wav) < 44 {
			return nil, fmt.Errorf("local_moss preview returned invalid wav (%d bytes)", len(wav))
		}
		return wav, nil

	case "local_cosy":
		baseURL, _ := p.resolveLocalEngineEndpoint(ctx, tenantID, engineKind)
		if baseURL == "" {
			return nil, voiceEngineNotConfiguredErr(engineKind)
		}
		cli := speech.NewCosyVoiceClient(baseURL)
		mode := "sft"
		if len(refWAV) > 0 {
			mode = "zero_shot"
		}
		wav, err := cli.SynthesizeWAV(ctx, speech.TTSRequest{
			Mode:       mode,
			Text:       text,
			SpeakerID:  speakerRef,
			PromptWAV:  refWAV,
			PromptText: refTranscript,
		})
		if err != nil {
			return nil, fmt.Errorf("local_cosy preview failed: %w", err)
		}
		if len(wav) < 44 {
			return nil, fmt.Errorf("local_cosy preview returned invalid wav (%d bytes)", len(wav))
		}
		return wav, nil

	case "minimax_cloud", "moss_cloud", "doubao_cloud", "bailian_cloud":
		if p.isOnPremNetMode() {
			return nil, speech.ErrCloudBlockedOnPrem
		}
		cred := p.resolveCloudVoiceCred(ctx, tenantID, engineKind)
		if cred == nil {
			return nil, voiceEngineNotConfiguredErr(engineKind)
		}
		cli := speech.NewCloudVoiceClient(p.edition, p.netPolicy.SafeHTTPClient(30*time.Second))
		wav, err := cli.PreviewCloudVoice(ctx, engineKind, *cred, speakerRef, targetModel, text)
		if err != nil {
			return nil, err
		}
		if len(wav) < 44 {
			return nil, fmt.Errorf("%s preview returned invalid wav (%d bytes)", engineKind, len(wav))
		}
		return wav, nil

	default:
		return nil, fmt.Errorf("unsupported engine_kind: %s", engineKind)
	}
}

func lookupBuiltinCatalogMeta(engineKind, speakerRef string) (speech.VoiceCatalogItem, bool) {
	var lists [][]speech.VoiceCatalogItem
	switch engineKind {
	case "local_voxcpm":
		lists = append(lists, speech.VoxCPMBuiltinVoices())
	case "local_ming":
		lists = append(lists, speech.MingBuiltinVoices())
	case "openai_tts":
		lists = append(lists, speech.OpenAITTSBuiltinVoices())
	case "local_qwen3":
		lists = append(lists, speech.Qwen3BuiltinVoices())
	case "local_moss":
		lists = append(lists, speech.MOSSLocalBuiltinVoices())
	case "local_cosy":
		lists = append(lists, speech.CosyBuiltinVoices())
	case "minimax_cloud":
		lists = append(lists, speech.MiniMaxBuiltinVoices())
	case "bailian_cloud":
		lists = append(lists, speech.BailianBuiltinVoices())
	case "doubao_cloud":
		lists = append(lists, speech.DoubaoBuiltinVoices())
	case "moss_cloud":
		lists = append(lists, speech.MOSSCloudBuiltinVoices())
	}
	for _, list := range lists {
		for _, it := range list {
			if it.SpeakerRef == speakerRef {
				return it, true
			}
		}
	}
	return speech.VoiceCatalogItem{}, false
}

func (p *Portal) handleVoicesAdoptPreset(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if r.Method != http.MethodPost {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "POST required")
		return
	}
	if ac.Claims.Role != "org_admin" && ac.Claims.Role != "supervisor" {
		writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "org_admin or supervisor required")
		return
	}
	if p.store == nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, "store unavailable")
		return
	}

	var req struct {
		EngineKind  string   `json:"engine_kind"`
		SpeakerRef  string   `json:"speaker_ref"`
		Name        string   `json:"name"`
		TargetModel string   `json:"target_model"`
		Gender      string   `json:"gender"`
		Lang        string   `json:"lang"`
		Tags        []string `json:"tags"`
		PreviewText string   `json:"preview_text"`
		SampleText  string   `json:"sample_text"`
	}
	if err := json.Unmarshal(ac.RawBody, &req); err != nil {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid adopt-preset json")
		return
	}
	engineKind := strings.ToLower(strings.TrimSpace(req.EngineKind))
	speakerRef := strings.TrimSpace(req.SpeakerRef)
	if !isValidVoiceEngine(engineKind) || speakerRef == "" || hasPathTraversalToken(speakerRef) {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "valid engine_kind and speaker_ref required")
		return
	}
	if p.isOnPremNetMode() && isCloudVoiceEngine(engineKind) {
		writeError(w, r, http.StatusForbidden, errCodeCloudBlockedOnPrem, "cloud preset adoption is blocked in onprem mode")
		return
	}

	meta, ok := lookupBuiltinCatalogMeta(engineKind, speakerRef)
	name := nonEmptyOr(req.Name, meta.Name)
	if name == "" {
		name = speakerRef
	}
	targetModel := nonEmptyOr(req.TargetModel, meta.TargetModel)
	gender := nonEmptyOr(req.Gender, meta.Gender)
	if gender == "" {
		gender = "female"
	}
	lang := nonEmptyOr(req.Lang, meta.Lang)
	if lang == "" {
		lang = "zh-CN"
	}
	tags := req.Tags
	if len(tags) == 0 && ok {
		tags = meta.Tags
	}
	previewText := nonEmptyOr(req.PreviewText, nonEmptyOr(req.SampleText, meta.SampleText))

	out, err := p.store.AdoptPresetVoice(r.Context(), ac.Claims.TID, store.Voice{
		Name:        name,
		SpeakerRef:  speakerRef,
		SourceKind:  "preset",
		EngineKind:  engineKind,
		TargetModel: targetModel,
		PreviewText: previewText,
		Gender:      gender,
		Lang:        lang,
		Tags:        tags,
		Enabled:     true,
	})
	if err != nil {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, err.Error())
		return
	}

	if aErr := p.store.AppendAudit(r.Context(), ac.Claims.TID, store.AuditEntry{
		ActorID:    ac.Claims.UID,
		ActorRole:  ac.Claims.Role,
		DeviceID:   ac.Claims.DID,
		AuthFactor: ac.AuthFactor,
		Action:     "voice.preset.adopted",
		TargetKind: "voice",
		TargetID:   out.ID,
		IPAddr:     clientIPFromRequest(r),
	}); aErr != nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, aErr.Error())
		return
	}

	writeJSON(w, http.StatusOK, out)
}

func (p *Portal) handleVoicesDesign(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if r.Method != http.MethodPost {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "POST required")
		return
	}
	if ac.Claims.Role != "org_admin" && ac.Claims.Role != "supervisor" {
		writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "org_admin or supervisor required")
		return
	}

	var req struct {
		EngineKind  string          `json:"engine_kind"`
		VoicePrompt string          `json:"voice_prompt"`
		PreviewText string          `json:"preview_text"`
		Gender      string          `json:"gender"`
		Lang        string          `json:"lang"`
		Candidates  int             `json:"candidates"`
		TargetModel string          `json:"target_model"`
		Prefix      string          `json:"prefix"`
		Meta        json.RawMessage `json:"meta"`
	}
	if err := json.Unmarshal(ac.RawBody, &req); err != nil {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid voice design json")
		return
	}

	engineKind := strings.ToLower(strings.TrimSpace(req.EngineKind))
	if engineKind == "" {
		engineKind = "local_qwen3"
	}
	if !isValidVoiceEngine(engineKind) {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "unsupported engine_kind")
		return
	}
	if p.isOnPremNetMode() && isCloudVoiceEngine(engineKind) {
		writeError(w, r, http.StatusForbidden, errCodeCloudBlockedOnPrem, "cloud voice design is blocked in onprem mode")
		return
	}
	if mErr := validateMingVoiceMeta(engineKind, "", req.VoicePrompt, req.Meta); mErr != nil {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, mErr.Error())
		return
	}
	if isMingFreeformMode(engineKind, req.Meta) {
		if vErr := validateVoiceDesignText(req.PreviewText); vErr != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, vErr.Error())
			return
		}
	} else if vErr := validateVoiceDesignPromptAndText(req.VoicePrompt, req.PreviewText); vErr != nil {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, vErr.Error())
		return
	}
	if p.kv != nil {
		if cnt, rErr := p.kv.IncrWithWindow(r.Context(), "tone:vdesign_rl:"+ac.Claims.TID, time.Minute); rErr == nil && cnt > 10 {
			writeError(w, r, http.StatusTooManyRequests, "rate_limited", "voice design rate limit exceeded")
			return
		}
		if p.countPendingVoiceDesigns(r.Context(), ac.Claims.TID) >= 12 {
			writeError(w, r, http.StatusTooManyRequests, "rate_limited", "too many pending voice design sessions")
			return
		}
	}

	candCount := req.Candidates
	if candCount <= 0 {
		candCount = 1
	} else if candCount > 3 {
		candCount = 3
	}
	lang := nonEmptyOr(req.Lang, "zh-CN")
	gender := nonEmptyOr(req.Gender, "female")
	prompt := strings.TrimSpace(req.VoicePrompt)
	previewText := strings.TrimSpace(req.PreviewText)

	rawCands, err := p.runVoiceDesignEngine(r.Context(), ac.Claims.TID, engineKind, prompt, previewText, lang, strings.TrimSpace(req.TargetModel), strings.TrimSpace(req.Prefix), candCount, req.Meta)
	if err != nil {
		writeVoiceSynthError(w, r, err)
		return
	}

	var tokBytes [12]byte
	if _, rErr := rand.Read(tokBytes[:]); rErr != nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, "failed to allocate design token")
		return
	}
	designToken := "vd_" + hex.EncodeToString(tokBytes[:])

	stored := make([]voiceDesignStoredCand, 0, len(rawCands))
	public := make([]voiceDesignPublicCand, 0, len(rawCands))
	for i, c := range rawCands {
		wav := c.WAV24k
		if len(wav) < 44 {
			writeError(w, r, http.StatusBadGateway, ErrCodeVoicePreviewFailed, fmt.Sprintf("voice design candidate %d returned invalid wav audio", i))
			return
		}
		wmWAV, wmErr := p.embedVoicePreviewWAV(ac.Claims.TID, fmt.Sprintf("%s:%d", designToken, i), wav)
		if wmErr != nil {
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, wmErr.Error())
			return
		}
		sr := c.SampleRate
		if sr <= 0 {
			sr = 24000
		}
		durMS := c.DurationMS
		if durMS <= 0 {
			durMS = 1200
		}
		snr := c.SNRdB
		if snr <= 0 {
			if pcm, _, dErr := speech.DecodeMonoWAV(wav); dErr == nil {
				snr = speech.ComputePCM16SNRdB(pcm)
			}
		}
		stored = append(stored, voiceDesignStoredCand{
			Index:       i,
			RawWAVB64:   base64.StdEncoding.EncodeToString(wav),
			SampleRate:  sr,
			DurationMS:  durMS,
			SNRdB:       snr,
			SpeakerRef:  strings.TrimSpace(c.SpeakerRef),
			TargetModel: nonEmptyOr(c.TargetModel, req.TargetModel),
		})
		public = append(public, voiceDesignPublicCand{
			Index:         i,
			SampleRate:    seal.SampleRate8k,
			DurationMS:    durMS,
			SNRdB:         snr,
			SpeakerRef:    strings.TrimSpace(c.SpeakerRef),
			TargetModel:   nonEmptyOr(c.TargetModel, req.TargetModel),
			PreviewWAVB64: base64.StdEncoding.EncodeToString(wmWAV),
		})
	}

	sess := voiceDesignSession{
		Token:       designToken,
		TenantID:    ac.Claims.TID,
		EngineKind:  engineKind,
		VoicePrompt: prompt,
		PreviewText: previewText,
		Gender:      gender,
		Lang:        lang,
		TargetModel: strings.TrimSpace(req.TargetModel),
		Meta:        req.Meta,
		CreatedAt:   p.nowFn().UTC(),
		Candidates:  stored,
	}
	rawSess, mErr := json.Marshal(sess)
	if mErr != nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, mErr.Error())
		return
	}
	if p.kv == nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, "transient session store unavailable")
		return
	}
	if sErr := p.kv.Set(r.Context(), voiceDesignKVKey(ac.Claims.TID, designToken), string(rawSess), voiceDesignSessionTTL); sErr != nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, sErr.Error())
		return
	}
	p.trackPendingVoiceDesign(r.Context(), ac.Claims.TID, designToken)

	writeJSON(w, http.StatusOK, map[string]any{
		"design_token":   designToken,
		"engine_kind":    engineKind,
		"expires_in_sec": voiceDesignSessionTTLSec,
		"candidates":     public,
	})
}

func (p *Portal) runVoiceDesignEngine(ctx context.Context, tenantID, engineKind, prompt, previewText, lang, targetModel, prefix string, candidates int, meta json.RawMessage) ([]speech.DesignCandidate, error) {
	switch engineKind {
	case "local_voxcpm":
		baseURL, apiKey := p.resolveLocalEngineEndpoint(ctx, tenantID, engineKind)
		if baseURL == "" {
			return nil, voiceEngineNotConfiguredErr(engineKind)
		}
		cli := speech.NewVoxCPMClient(baseURL, apiKey, p.httpClient)
		list, err := cli.DesignVoice(ctx, prompt, previewText, candidates)
		if err != nil {
			return nil, fmt.Errorf("local_voxcpm voice design failed: %w", err)
		}
		if len(list) == 0 {
			return nil, errors.New("local_voxcpm voice design returned empty candidates")
		}
		return list, nil

	case "local_ming":
		baseURL, apiKey := p.resolveLocalEngineEndpoint(ctx, tenantID, engineKind)
		if baseURL == "" {
			return nil, voiceEngineNotConfiguredErr(engineKind)
		}
		cli := speech.NewMingClient(baseURL, apiKey, p.httpClient)
		if isMingFreeformMode(engineKind, meta) || strings.TrimSpace(prompt) == "" {
			metaMap := parseVoiceMetaMap(meta)
			if candidates <= 0 {
				candidates = 1
			}
			out := make([]speech.DesignCandidate, 0, candidates)
			for i := 0; i < candidates; i++ {
				wav, err := cli.SynthesizeWAV(ctx, speech.MingRequest{
					Text:     previewText,
					Model:    targetModel,
					MingMode: "freeform",
					Emotion:  metaStringField(metaMap, "emotion"),
					Dialect:  metaStringField(metaMap, "dialect"),
				})
				if err != nil {
					if errors.Is(err, speech.ErrMingModeConflict) {
						return nil, err
					}
					return nil, fmt.Errorf("local_ming freeform voice design failed: %w", err)
				}
				pcm24k, wav24k, snrDB, rErr := speech.Resample24K(wav, 0)
				if rErr != nil {
					return nil, fmt.Errorf("local_ming freeform resample failed: %w", rErr)
				}
				durMS := 0
				if len(pcm24k) > 0 {
					durMS = (len(pcm24k) / 2) * 1000 / 24000
				}
				out = append(out, speech.DesignCandidate{
					Index:       i,
					WAV24k:      wav24k,
					SampleRate:  24000,
					DurationMS:  durMS,
					SNRdB:       snrDB,
					TargetModel: targetModel,
				})
			}
			return out, nil
		}
		list, err := cli.DesignVoice(ctx, prompt, previewText, candidates)
		if err != nil {
			return nil, fmt.Errorf("local_ming voice design failed: %w", err)
		}
		if len(list) == 0 {
			return nil, errors.New("local_ming voice design returned empty candidates")
		}
		return list, nil

	case "openai_tts":
		baseURL, apiKey := p.resolveLocalEngineEndpoint(ctx, tenantID, engineKind)
		if baseURL == "" {
			return nil, voiceEngineNotConfiguredErr(engineKind)
		}
		cli := speech.NewOpenAISpeechClient(baseURL, apiKey, p.httpClient)
		list, err := cli.DesignVoice(ctx, prompt, previewText, candidates)
		if err != nil {
			return nil, fmt.Errorf("openai_tts voice design failed: %w", err)
		}
		if len(list) == 0 {
			return nil, errors.New("openai_tts voice design returned empty candidates")
		}
		return list, nil

	case "local_qwen3":
		baseURL, apiKey := p.resolveLocalEngineEndpoint(ctx, tenantID, engineKind)
		if baseURL == "" {
			return nil, voiceEngineNotConfiguredErr(engineKind)
		}
		cli := speech.NewQwen3TTSClient(baseURL, apiKey, p.httpClient)
		list, err := cli.DesignVoice(ctx, prompt, previewText, lang, candidates)
		if err != nil {
			return nil, fmt.Errorf("local_qwen3 voice design failed: %w", err)
		}
		if len(list) == 0 {
			return nil, errors.New("local_qwen3 voice design returned empty candidates")
		}
		return list, nil

	case "local_moss":
		baseURL, apiKey := p.resolveLocalEngineEndpoint(ctx, tenantID, engineKind)
		if baseURL == "" {
			return nil, voiceEngineNotConfiguredErr(engineKind)
		}
		cli := speech.NewMOSSLocalClient(baseURL, apiKey, p.httpClient)
		list, err := cli.DesignVoice(ctx, prompt, previewText, candidates)
		if err != nil {
			return nil, fmt.Errorf("local_moss voice design failed: %w", err)
		}
		if len(list) == 0 {
			return nil, errors.New("local_moss voice design returned empty candidates")
		}
		return list, nil

	case "local_cosy":
		baseURL, _ := p.resolveLocalEngineEndpoint(ctx, tenantID, engineKind)
		if baseURL == "" {
			return nil, voiceEngineNotConfiguredErr(engineKind)
		}
		return nil, errors.New("local_cosy does not support prompt voice design")

	case "minimax_cloud", "moss_cloud", "doubao_cloud", "bailian_cloud":
		if p.isOnPremNetMode() {
			return nil, speech.ErrCloudBlockedOnPrem
		}
		cred := p.resolveCloudVoiceCred(ctx, tenantID, engineKind)
		if cred == nil {
			return nil, voiceEngineNotConfiguredErr(engineKind)
		}
		cli := speech.NewCloudVoiceClient(p.edition, p.netPolicy.SafeHTTPClient(30*time.Second))
		list, err := cli.DesignCloudVoice(ctx, engineKind, *cred, speech.CloudDesignRequest{
			VoicePrompt: prompt,
			PreviewText: previewText,
			Prefix:      prefix,
			Lang:        lang,
			TargetModel: targetModel,
			Candidates:  candidates,
		})
		if err != nil {
			return nil, err
		}
		if len(list) == 0 {
			return nil, fmt.Errorf("%s voice design returned empty candidates", engineKind)
		}
		return list, nil

	default:
		return nil, fmt.Errorf("unsupported engine_kind: %s", engineKind)
	}
}

func (p *Portal) handleVoicesDesignCommit(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if r.Method != http.MethodPost {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "POST required")
		return
	}
	if ac.Claims.Role != "org_admin" && ac.Claims.Role != "supervisor" {
		writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "org_admin or supervisor required")
		return
	}
	if p.store == nil || p.kv == nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, "store or session pool unavailable")
		return
	}

	var req struct {
		DesignToken    string          `json:"design_token"`
		CandidateIndex int             `json:"candidate_index"`
		Name           string          `json:"name"`
		Gender         string          `json:"gender"`
		Lang           string          `json:"lang"`
		Tags           []string        `json:"tags"`
		FallbackID     string          `json:"fallback_id"`
		Meta           json.RawMessage `json:"meta"`
	}
	if err := json.Unmarshal(ac.RawBody, &req); err != nil {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid design commit json")
		return
	}
	token := strings.TrimSpace(req.DesignToken)
	if token == "" || hasPathTraversalToken(token) {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "valid design_token required")
		return
	}
	name := strings.TrimSpace(req.Name)
	if name != "" && (hasPathTraversalToken(name) || matchesImpersonationBlocklist(name)) {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "voice name rejected by policy")
		return
	}

	kvKey := voiceDesignKVKey(ac.Claims.TID, token)
	rawSess, found, kErr := p.kv.Get(r.Context(), kvKey)
	if kErr != nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, kErr.Error())
		return
	}
	if !found || strings.TrimSpace(rawSess) == "" {
		writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "design session not found or expired")
		return
	}

	var sess voiceDesignSession
	if jErr := json.Unmarshal([]byte(rawSess), &sess); jErr != nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, "corrupt design session")
		return
	}
	if strings.TrimSpace(sess.TenantID) != strings.TrimSpace(ac.Claims.TID) {
		writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "design session belongs to another tenant")
		return
	}
	if p.isOnPremNetMode() && isCloudVoiceEngine(sess.EngineKind) {
		writeError(w, r, http.StatusForbidden, errCodeCloudBlockedOnPrem, "cloud voice design commit is blocked in onprem mode")
		return
	}
	if req.CandidateIndex < 0 || req.CandidateIndex >= len(sess.Candidates) {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "candidate_index out of range")
		return
	}
	cand := sess.Candidates[req.CandidateIndex]
	commitMeta := req.Meta
	if len(commitMeta) == 0 {
		commitMeta = sess.Meta
	}
	if mErr := validateMingVoiceMeta(sess.EngineKind, cand.SpeakerRef, sess.VoicePrompt, commitMeta); mErr != nil {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, mErr.Error())
		return
	}
	rawWAV, decErr := base64.StdEncoding.DecodeString(cand.RawWAVB64)
	if decErr != nil || len(rawWAV) == 0 {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, "invalid stored candidate audio")
		return
	}
	cleanWAV, cleanSNR, normErr := prepareVoiceRefWAV(rawWAV, cand.SampleRate, commitMeta)
	if normErr != nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, "normalize voice reference audio: "+normErr.Error())
		return
	}
	if cleanSNR > 0 {
		cand.SNRdB = cleanSNR
	}

	var idBytes [8]byte
	if _, rErr := rand.Read(idBytes[:]); rErr != nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, "failed to allocate voice id")
		return
	}
	voiceID := "vc_" + hex.EncodeToString(idBytes[:])
	if name == "" {
		name = "设计音色_" + voiceID[3:9]
	}

	var refPath, sealHash string
	if isLocalVoiceEngine(sess.EngineKind) || sess.EngineKind == "moss_cloud" || len(cleanWAV) > 0 {
		savedPath, savedHash, sErr := speech.SaveVoiceRefWAV(p.voiceAudioDir(), ac.Claims.TID, voiceID, cleanWAV)
		if sErr != nil {
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, sErr.Error())
			return
		}
		refPath = savedPath
		sealHash = savedHash
		if p.voiceRefCache != nil {
			p.voiceRefCache.Put(speech.VoiceRefEntry{
				TenantID:   ac.Claims.TID,
				VoiceID:    voiceID,
				SealHash:   savedHash,
				Transcript: sess.PreviewText,
				WAVBytes:   append([]byte(nil), cleanWAV...),
			})
		}
	}

	speakerRef := strings.TrimSpace(cand.SpeakerRef)
	if sess.EngineKind == "moss_cloud" && speakerRef == "" && !p.isOnPremNetMode() {
		if cred := p.resolveCloudVoiceCred(r.Context(), ac.Claims.TID, "moss_cloud"); cred != nil {
			cli := speech.NewCloudVoiceClient(p.edition, p.netPolicy.SafeHTTPClient(30*time.Second))
			if regID, regErr := cli.RegisterMOSSCloudVoice(r.Context(), *cred, name, cleanWAV); regErr == nil && strings.TrimSpace(regID) != "" {
				speakerRef = strings.TrimSpace(regID)
			}
		}
	}
	if speakerRef == "" {
		speakerRef = voiceID
	}

	gender := nonEmptyOr(req.Gender, sess.Gender)
	if gender == "" {
		gender = "female"
	}
	lang := nonEmptyOr(req.Lang, sess.Lang)
	if lang == "" {
		lang = "zh-CN"
	}
	tags := req.Tags
	if tags == nil {
		tags = []string{}
	}

	voicePrompt := strings.TrimSpace(sess.VoicePrompt)
	if isMingFreeformMode(sess.EngineKind, commitMeta) && voicePrompt == "" {
		voicePrompt = mingFreeformPromptSentinel
	}

	out, err := p.store.UpsertVoice(r.Context(), ac.Claims.TID, store.Voice{
		ID:            voiceID,
		Name:          name,
		SpeakerRef:    speakerRef,
		SealHash:      sealHash,
		SNRdB:         cand.SNRdB,
		Enabled:       true,
		Role:          "tts_clone",
		SourceKind:    "designed",
		EngineKind:    sess.EngineKind,
		TargetModel:   nonEmptyOr(cand.TargetModel, sess.TargetModel),
		VoicePrompt:   voicePrompt,
		PreviewText:   sess.PreviewText,
		RefWAVPath:    refPath,
		RefTranscript: sess.PreviewText,
		Gender:        gender,
		Lang:          lang,
		Tags:          tags,
		FallbackID:    strings.TrimSpace(req.FallbackID),
		Meta:          commitMeta,
	})
	if err != nil {
		if p.voiceRefCache != nil {
			p.voiceRefCache.Invalidate(ac.Claims.TID, voiceID)
		}
		if refPath != "" {
			if rmErr := os.Remove(refPath); rmErr != nil && !os.IsNotExist(rmErr) {
				slog.Warn("rollback voice ref wav failed", slog.String("voice_id", voiceID), slog.Any("err", rmErr))
			}
		}
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, err.Error())
		return
	}

	if dErr := p.kv.Del(r.Context(), kvKey); dErr != nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, dErr.Error())
		return
	}
	p.untrackPendingVoiceDesign(r.Context(), ac.Claims.TID, token)

	if aErr := p.store.AppendAudit(r.Context(), ac.Claims.TID, store.AuditEntry{
		ActorID:    ac.Claims.UID,
		ActorRole:  ac.Claims.Role,
		DeviceID:   ac.Claims.DID,
		AuthFactor: ac.AuthFactor,
		Action:     "voice.designed.committed",
		TargetKind: "voice",
		TargetID:   out.ID,
		IPAddr:     clientIPFromRequest(r),
	}); aErr != nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, aErr.Error())
		return
	}

	writeJSON(w, http.StatusOK, out)
}

func (p *Portal) handleVoicePreviewResolved(w http.ResponseWriter, r *http.Request, ac *authCtx, voiceID string) {
	var req struct {
		Text string `json:"text"`
	}
	if len(ac.RawBody) > 0 {
		if jErr := json.Unmarshal(ac.RawBody, &req); jErr != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid preview json")
			return
		}
	}
	sampleText := nonEmptyOr(req.Text, "您好，这是音色合规水印试听示例。")
	if utf8.RuneCountInString(sampleText) > voicePreviewMaxRunes {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, fmt.Sprintf("preview text exceeds %d characters", voicePreviewMaxRunes))
		return
	}

	var (
		resolved speech.ResolvedCallVoice
		dbMeta   json.RawMessage
	)
	if p.store != nil {
		dbVoice, gErr := p.store.GetVoice(r.Context(), ac.Claims.TID, voiceID)
		if gErr != nil {
			if errors.Is(gErr, store.ErrNotFound) {
				writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "voice not found")
				return
			}
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, gErr.Error())
			return
		}
		dbMeta = dbVoice.Meta
		if p.isOnPremNetMode() && isCloudVoiceEngine(dbVoice.EngineKind) {
			writeError(w, r, http.StatusForbidden, errCodeCloudBlockedOnPrem, "cloud voice preview is blocked in onprem mode")
			return
		}
		if mErr := validateMingVoiceMeta(dbVoice.EngineKind, dbVoice.SpeakerRef, dbVoice.VoicePrompt, dbVoice.Meta); mErr != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, mErr.Error())
			return
		}
		targetEng := ""
		if p.isOnPremNetMode() {
			targetEng = "cascade"
		}
		resolver := speech.NewVoiceResolver(p.store, p.voiceRefCache)
		resolved = resolver.ResolveCallVoice(r.Context(), speech.VoiceResolveInput{
			TenantID:     ac.Claims.TID,
			RouteVoiceID: voiceID,
			TargetEngine: targetEng,
		})
	}

	eng := strings.TrimSpace(resolved.TargetEngine)
	if eng == "" || eng == "local_cascade" || eng == "cascade" {
		eng = strings.TrimSpace(resolved.EngineKind)
	}
	if eng == "" {
		eng = "local_qwen3"
	}
	spk := nonEmptyOr(resolved.SpeakerRef, voiceID)
	if p.isOnPremNetMode() && isCloudVoiceEngine(eng) {
		writeError(w, r, http.StatusForbidden, errCodeCloudBlockedOnPrem, "cloud voice preview is blocked in onprem mode")
		return
	}
	rawWAV, sErr := p.synthesizeEnginePreview(r.Context(), ac.Claims.TID, eng, spk, resolved.TargetModel, resolved.VoicePrompt, sampleText, resolved.PromptWAV, resolved.RefTranscript, dbMeta)
	if sErr != nil {
		writeVoiceSynthError(w, r, sErr)
		return
	}

	wmWAV, err := p.embedVoicePreviewWAV(ac.Claims.TID, voiceID, rawWAV)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
		return
	}

	w.Header().Set("Content-Type", "audio/wav")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Tone-Watermark", "bch51")
	w.WriteHeader(http.StatusOK)
	if _, wErr := w.Write(wmWAV); wErr != nil {
		return
	}
}
