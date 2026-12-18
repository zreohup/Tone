package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"tone/internal/seal"
	"tone/internal/speech"
)

type memVoiceHub struct {
	mu           sync.Mutex
	seq          int
	qimKey       []byte
	voices       map[string][]VoiceItem
	readyEngines map[string]bool
	createCalls  int
	previewCalls int
	lastTenantID string
}

func newMemVoiceHub() *memVoiceHub {
	sum := sha256.Sum256([]byte("tone-test-voice-hub-qim-key"))
	return &memVoiceHub{
		qimKey: sum[:],
		voices: make(map[string][]VoiceItem),
		readyEngines: map[string]bool{
			speech.EngineLocalVoxCPM: true,
			speech.EngineLocalMing:   true,
		},
	}
}

func (h *memVoiceHub) ListVoices(_ context.Context, tenantID string, in ListVoicesInput) (ListVoicesOutput, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.lastTenantID = tenantID
	var outVoices []VoiceItem
	for _, v := range h.voices[tenantID] {
		if in.EngineKind != "" && !strings.EqualFold(v.EngineKind, in.EngineKind) {
			continue
		}
		if in.SourceKind != "" && !strings.EqualFold(v.SourceKind, in.SourceKind) {
			continue
		}
		outVoices = append(outVoices, v)
	}
	return ListVoicesOutput{
		Engines: []VoiceEngineStatus{
			{EngineKind: speech.EngineLocalVoxCPM, Label: "VoxCPM2 本地高保真语音", Ready: true},
			{EngineKind: speech.EngineLocalMing, Label: "蚂蚁百灵本地轻量语音", Ready: true},
		},
		Presets: []VoicePresetSummary{
			{
				CatalogKey: speech.EngineLocalMing + ":lingguang",
				EngineKind: speech.EngineLocalMing,
				SpeakerRef: "lingguang",
				Name:       "灵光 · 温润自然女声",
				Gender:     "female",
				Lang:       "zh-CN",
			},
		},
		Voices: outVoices,
	}, nil
}

func (h *memVoiceHub) CreateVoice(_ context.Context, tenantID string, in CreateVoiceInput) (CreateVoiceOutput, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.createCalls++
	h.lastTenantID = tenantID
	h.seq++
	vid := fmt.Sprintf("vc_test_%03d", h.seq)
	eng := strings.TrimSpace(in.EngineKind)
	if eng == "" {
		eng = speech.EngineLocalVoxCPM
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		name = "热线女声"
	}

	var snrDB float64
	cleaned := false
	hasAnchor := false
	speakerRef := strings.TrimSpace(in.SpeakerRef)
	if in.SourceKind == "designed" {
		if !h.readyEngines[eng] {
			return CreateVoiceOutput{}, errors.New("voice_engine_not_configured: 语音引擎尚未配置，请先在金库中配置对应引擎的服务地址或密钥")
		}
		rawWAV := buildTestSineWAV(48000, 1.0, 320.0)
		pcm24k, _, _, err := speech.Resample24K(rawWAV, 48000)
		if err != nil {
			return CreateVoiceOutput{}, err
		}
		if !in.SkipClean {
			pcm24k = speech.CleanNoise(pcm24k)
			cleaned = true
		}
		samples := make([]int16, len(pcm24k)/2)
		for i := range samples {
			samples[i] = int16(binary.LittleEndian.Uint16(pcm24k[i*2 : i*2+2]))
		}
		snrDB = speech.ComputePCM16SNRdB(samples)
		hasAnchor = true
		speakerRef = vid
	}

	item := VoiceItem{
		ID:         vid,
		Name:       name,
		SourceKind: in.SourceKind,
		EngineKind: eng,
		SpeakerRef: speakerRef,
		Gender:     in.Gender,
		Lang:       in.Lang,
		Tags:       in.Tags,
		Enabled:    true,
		HasAnchor:  hasAnchor,
	}
	h.voices[tenantID] = append(h.voices[tenantID], item)
	return CreateVoiceOutput{
		VoiceID:    vid,
		Name:       name,
		SourceKind: in.SourceKind,
		EngineKind: eng,
		SpeakerRef: speakerRef,
		SNRdB:      snrDB,
		Cleaned:    cleaned,
		HasAnchor:  hasAnchor,
	}, nil
}

func (h *memVoiceHub) PreviewVoice(_ context.Context, tenantID string, in PreviewVoiceInput) (PreviewVoiceOutput, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.previewCalls++
	h.lastTenantID = tenantID

	eng := strings.TrimSpace(in.EngineKind)
	if eng == "" && in.VoiceID != "" {
		for _, v := range h.voices[tenantID] {
			if v.ID == in.VoiceID {
				eng = v.EngineKind
				break
			}
		}
	}
	if eng == "" {
		eng = speech.EngineLocalVoxCPM
	}
	if !h.readyEngines[eng] {
		return PreviewVoiceOutput{}, errors.New("voice_engine_not_configured: 语音引擎尚未配置，请先在金库中配置对应引擎的服务地址或密钥")
	}

	pcm8k := make([]int16, seal.SampleRate8k)
	for i := range pcm8k {
		t := float64(i) / float64(seal.SampleRate8k)
		pcm8k[i] = int16(math.Round(6000.0 * math.Sin(2.0*math.Pi*440.0*t)))
	}
	tagSum := sha256.Sum256([]byte(tenantID))
	tag16 := binary.BigEndian.Uint16(tagSum[:2])
	subj := in.VoiceID
	if subj == "" {
		subj = in.EngineKind + ":" + in.SpeakerRef
	}
	wmSum := sha256.Sum256([]byte(tenantID + "|" + subj))
	wm32 := int32(binary.BigEndian.Uint32(wmSum[:4]))
	if err := seal.EmbedLeftQIM(pcm8k, h.qimKey, tag16, wm32); err != nil {
		return PreviewVoiceOutput{}, err
	}
	wmWAV := speech.EncodeMonoWAV(pcm8k, seal.SampleRate8k)
	return PreviewVoiceOutput{
		VoiceID:     in.VoiceID,
		EngineKind:  in.EngineKind,
		AudioWAVB64: base64.StdEncoding.EncodeToString(wmWAV),
		DurationMS:  1000,
		SampleRate:  seal.SampleRate8k,
		Watermarked: true,
	}, nil
}

func buildTestSineWAV(sampleRate int, sec, freq float64) []byte {
	n := int(float64(sampleRate) * sec)
	pcm := make([]int16, n)
	for i := 0; i < n; i++ {
		t := float64(i) / float64(sampleRate)
		pcm[i] = int16(math.Round(8000.0 * math.Sin(2.0*math.Pi*freq*t)))
	}
	return speech.EncodeMonoWAV(pcm, sampleRate)
}

func TestVoiceToolsZeroTenantIDOnInputs(t *testing.T) {
	inputTypes := []reflect.Type{
		reflect.TypeOf(ListVoicesInput{}),
		reflect.TypeOf(CreateVoiceInput{}),
		reflect.TypeOf(PreviewVoiceInput{}),
	}
	for _, typ := range inputTypes {
		for i := 0; i < typ.NumField(); i++ {
			f := typ.Field(i)
			lowerName := strings.ToLower(f.Name)
			jsonTag := strings.ToLower(f.Tag.Get("json"))
			if strings.Contains(lowerName, "tenant") || strings.Contains(jsonTag, "tenant_id") || strings.Contains(jsonTag, "tenant") {
				t.Fatalf("forbidden tenant field found on %s.%s (json=%q)", typ.Name(), f.Name, f.Tag.Get("json"))
			}
		}
	}
}

func TestAll10ToolsUnchangedAndVoiceHubAdds3Tools(t *testing.T) {
	if got := len(All10Tools()); got != 10 {
		t.Fatalf("All10Tools() len = %d, want 10", got)
	}

	backend := newMemBackend()
	gw, err := NewGateway(Config{
		Edition: EditionOnPrem,
		Backend: backend,
	})
	if err != nil {
		t.Fatalf("NewGateway: %v", err)
	}

	// Without VoiceHub: exact 10 tools and InvokeTool returns ErrVoiceHubDisabled.
	if _, err := gw.InvokeTool(context.Background(), LocalTenantID, "list_voices", nil); !errors.Is(err, ErrVoiceHubDisabled) {
		t.Fatalf("list_voices without hub err = %v, want ErrVoiceHubDisabled", err)
	}

	hub := newMemVoiceHub()
	gw.SetVoiceHub(hub)

	srv := httptest.NewServer(gw.Handler())
	defer srv.Close()

	ctx := context.Background()
	session := connectTestClient(ctx, t, srv.URL+MountPath, map[string]string{
		"X-Tenant-ID": "spoofed_org",
	})

	toolsRes, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools error: %v", err)
	}
	var gotNames []string
	for _, tool := range toolsRes.Tools {
		gotNames = append(gotNames, tool.Name)
		schemaBytes, mErr := json.Marshal(tool.InputSchema)
		if mErr != nil {
			t.Fatalf("marshal InputSchema for %s: %v", tool.Name, mErr)
		}
		if strings.Contains(strings.ToLower(string(schemaBytes)), "tenant_id") {
			t.Fatalf("tool %s InputSchema leaked tenant_id: %s", tool.Name, string(schemaBytes))
		}
	}
	slices.Sort(gotNames)
	wantNames := append(slices.Clone(All10Tools()), "list_voices", "create_voice", "preview_voice")
	slices.Sort(wantNames)
	if !slices.Equal(gotNames, wantNames) {
		t.Fatalf("registered tools with VoiceHub = %v, want 13 tools %v", gotNames, wantNames)
	}

	// 1. create_voice (preset)
	presetRaw := mustCallOK(ctx, t, session, "create_voice", map[string]any{
		"source_kind": "preset",
		"engine_kind": speech.EngineLocalMing,
		"speaker_ref": "lingguang",
		"name":        "灵光热线女声",
	})
	var presetOut CreateVoiceOutput
	if err := json.Unmarshal([]byte(presetRaw), &presetOut); err != nil {
		t.Fatalf("unmarshal presetOut: %v", err)
	}
	if presetOut.VoiceID == "" || presetOut.SourceKind != "preset" {
		t.Fatalf("unexpected presetOut: %+v", presetOut)
	}

	// 2. create_voice (designed -> Resample24K + CleanNoise + persisted anchor)
	designRaw := mustCallOK(ctx, t, session, "create_voice", map[string]any{
		"source_kind":  "designed",
		"engine_kind":  speech.EngineLocalVoxCPM,
		"name":         "政企客服女声",
		"voice_prompt": "30岁左右亲和沉稳女声，标准普通话，吐字清晰，语速适中",
		"preview_text": "您好，欢迎致电综合服务热线，请问有什么可以帮您？",
		"gender":       "female",
		"lang":         "zh-CN",
	})
	var designOut CreateVoiceOutput
	if err := json.Unmarshal([]byte(designRaw), &designOut); err != nil {
		t.Fatalf("unmarshal designOut: %v", err)
	}
	if designOut.VoiceID == "" || !designOut.Cleaned || !designOut.HasAnchor {
		t.Fatalf("expected cleaned designed voice with local anchor, got %+v", designOut)
	}

	// 3. list_voices returns engines, presets, and both created voices scoped to LocalTenantID.
	listRaw := mustCallOK(ctx, t, session, "list_voices", map[string]any{})
	var listOut ListVoicesOutput
	if err := json.Unmarshal([]byte(listRaw), &listOut); err != nil {
		t.Fatalf("unmarshal listOut: %v", err)
	}
	if len(listOut.Engines) < 2 || len(listOut.Presets) < 1 || len(listOut.Voices) != 2 {
		t.Fatalf("unexpected listOut: engines=%d presets=%d voices=%d", len(listOut.Engines), len(listOut.Presets), len(listOut.Voices))
	}
	if hub.lastTenantID != LocalTenantID {
		t.Fatalf("expected onprem tenant %q (ignoring spoofed header), got %q", LocalTenantID, hub.lastTenantID)
	}

	// 4. preview_voice returns base64 WAV with verifiable 51-bit BCH watermark.
	prevRaw := mustCallOK(ctx, t, session, "preview_voice", map[string]any{
		"voice_id": designOut.VoiceID,
		"text":     "您好，欢迎致电综合服务热线。",
	})
	var prevOut PreviewVoiceOutput
	if err := json.Unmarshal([]byte(prevRaw), &prevOut); err != nil {
		t.Fatalf("unmarshal prevOut: %v", err)
	}
	if !prevOut.Watermarked || prevOut.DurationMS < 1000 || prevOut.AudioWAVB64 == "" {
		t.Fatalf("unexpected preview output: %+v", prevOut)
	}
	wavBytes, err := base64.StdEncoding.DecodeString(prevOut.AudioWAVB64)
	if err != nil {
		t.Fatalf("decode preview base64: %v", err)
	}
	pcm8k, sr, err := speech.DecodeMonoWAV(wavBytes)
	if err != nil || sr != seal.SampleRate8k {
		t.Fatalf("DecodeMonoWAV err=%v sr=%d", err, sr)
	}
	tagSum := sha256.Sum256([]byte(LocalTenantID))
	wantTag16 := binary.BigEndian.Uint16(tagSum[:2])
	_, gotTag16, _, _, err := seal.ExtractLeftQIM(pcm8k, hub.qimKey, wantTag16)
	if err != nil || gotTag16 != wantTag16 {
		t.Fatalf("ExtractLeftQIM failed: err=%v gotTag16=%d wantTag16=%d", err, gotTag16, wantTag16)
	}
}

func TestVoiceToolsSecurityRedlines(t *testing.T) {
	backend := newMemBackend()
	hub := newMemVoiceHub()
	gw, err := NewGateway(Config{
		Edition:  EditionOnPrem,
		Backend:  backend,
		VoiceHub: hub,
	})
	if err != nil {
		t.Fatalf("NewGateway: %v", err)
	}

	// HARD REDLINE 1: UntrustedTurnFromContext blocks create_voice and preview_voice via InvokeTool.
	untrustedCtx := WithUntrustedTurn(context.Background(), TurnUntrustedVoice, "call-inject-01")
	if _, err := gw.InvokeTool(untrustedCtx, LocalTenantID, "create_voice", json.RawMessage(`{"source_kind":"designed","voice_prompt":"温润女声"}`)); !errors.Is(err, ErrApprovalRequired) {
		t.Fatalf("untrusted create_voice err = %v, want ErrApprovalRequired", err)
	}
	if _, err := gw.InvokeTool(untrustedCtx, LocalTenantID, "preview_voice", json.RawMessage(`{"voice_id":"vc_1","text":"测试"}`)); !errors.Is(err, ErrApprovalRequired) {
		t.Fatalf("untrusted preview_voice err = %v, want ErrApprovalRequired", err)
	}
	if hub.createCalls != 0 || hub.previewCalls != 0 {
		t.Fatalf("untrusted turn must never reach VoiceHub: createCalls=%d previewCalls=%d", hub.createCalls, hub.previewCalls)
	}

	// HARD REDLINE 1 (HTTP transport): X-Tone-Turn-Source: untrusted_voice blocks create_voice and preview_voice.
	srv := httptest.NewServer(gw.Handler())
	defer srv.Close()
	untrustedSession := connectTestClient(context.Background(), t, srv.URL+MountPath, map[string]string{
		TurnHeader:       TurnUntrustedVoice,
		TurnCallIDHeader: "call-http-inject-02",
	})
	mustCallRejected(context.Background(), t, untrustedSession, "create_voice", map[string]any{
		"source_kind":  "designed",
		"voice_prompt": "沉稳男声，语速适中",
	})
	mustCallRejected(context.Background(), t, untrustedSession, "preview_voice", map[string]any{
		"voice_id": "vc_1",
		"text":     "测试语音",
	})
	if hub.createCalls != 0 || hub.previewCalls != 0 {
		t.Fatalf("HTTP untrusted turn must never reach VoiceHub: createCalls=%d previewCalls=%d", hub.createCalls, hub.previewCalls)
	}

	// HARD REDLINE 2: source_kind == "cloned" rejected with clear Chinese /admin/speech liveness guidance.
	for _, kind := range []string{"cloned", "clone", "CLONED"} {
		_, err := gw.InvokeTool(context.Background(), LocalTenantID, "create_voice", json.RawMessage(fmt.Sprintf(`{"source_kind":%q,"name":"真人声音"}`, kind)))
		if !errors.Is(err, ErrVoiceCloneDirect) {
			t.Fatalf("create_voice(source_kind=%q) err = %v, want ErrVoiceCloneDirect", kind, err)
		}
		if !strings.Contains(err.Error(), "/admin/speech") || !strings.Contains(err.Error(), "10 秒") {
			t.Fatalf("ErrVoiceCloneDirect missing /admin/speech or 10s liveness guidance: %q", err.Error())
		}
	}
	if hub.createCalls != 0 {
		t.Fatalf("cloned attempt must never reach VoiceHub: createCalls=%d", hub.createCalls)
	}

	// HARD REDLINE 3: Unconfigured engine rejects create_voice and preview_voice with voice_engine_not_configured and writes 0 voices.
	unconfHub := newMemVoiceHub()
	unconfHub.readyEngines = map[string]bool{}
	unconfGW, err := NewGateway(Config{
		Edition:  EditionOnPrem,
		Backend:  newMemBackend(),
		VoiceHub: unconfHub,
	})
	if err != nil {
		t.Fatalf("NewGateway unconf: %v", err)
	}
	if _, cErr := unconfGW.InvokeTool(context.Background(), LocalTenantID, "create_voice", json.RawMessage(`{"source_kind":"designed","engine_kind":"local_voxcpm","name":"未配置测试","voice_prompt":"温和沉稳客服女声，吐字清晰","preview_text":"您好，欢迎致电。"}`)); cErr == nil || !strings.Contains(cErr.Error(), "voice_engine_not_configured") {
		t.Fatalf("unconfigured create_voice err = %v, want voice_engine_not_configured", cErr)
	}
	if _, pErr := unconfGW.InvokeTool(context.Background(), LocalTenantID, "preview_voice", json.RawMessage(`{"engine_kind":"local_voxcpm","speaker_ref":"voxcpm_warm_female","text":"试听测试"}`)); pErr == nil || !strings.Contains(pErr.Error(), "voice_engine_not_configured") {
		t.Fatalf("unconfigured preview_voice err = %v, want voice_engine_not_configured", pErr)
	}
	if got := len(unconfHub.voices[LocalTenantID]); got != 0 {
		t.Fatalf("unconfigured engine wrote %d voices, want 0", got)
	}
}
