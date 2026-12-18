package speech

import (
	"context"
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"tone/internal/store"
)

func TestPropVoiceRefCacheConfinementAndTamper(t *testing.T) {
	rng := rand.New(rand.NewSource(2026121611))
	baseDir := t.TempDir()
	cache := NewVoiceRefCache(64, 16<<20)

	for i := 0; i < 60; i++ {
		tidA := fmt.Sprintf("org_a_%d", i)
		tidB := fmt.Sprintf("org_b_%d", i)
		vid := fmt.Sprintf("vc_%d", i)

		pcm := make([]int16, 4000)
		for s := range pcm {
			pcm[s] = int16(rng.Intn(20000) - 10000)
		}
		wav := EncodeMonoWAV(pcm, 24000)

		refPath, sealHash, err := SaveVoiceRefWAV(baseDir, tidA, vid, wav)
		if err != nil {
			t.Fatalf("iter %d: SaveVoiceRefWAV: %v", i, err)
		}

		// Cross-tenant path confinement invariant: tidB must NEVER load tidA's refPath.
		if _, _, err := cache.GetOrLoad(tidB, vid, refPath, sealHash, "hi"); err == nil {
			t.Fatalf("iter %d: cross-tenant load succeeded for %s -> %s", i, tidB, refPath)
		}

		// Traversal & non-wav paths must ALWAYS fail.
		badPaths := []string{
			"/etc/passwd",
			"/etc/passwd.wav",
			filepath.Join(baseDir, "voices", tidA, "..", tidB, vid+".wav"),
			filepath.Join(baseDir, "voices", tidA, vid+".txt"),
			filepath.Join(baseDir, "voices", tidA, "bad\x00.wav"),
		}
		for _, bp := range badPaths {
			if _, _, err := cache.GetOrLoad(tidA, vid, bp, "", "hi"); err == nil {
				t.Fatalf("iter %d: bad path accepted: %q", i, bp)
			}
		}

		// Valid load succeeds and second load hits memory cache (0 disk I/O).
		if _, hit, err := cache.GetOrLoad(tidA, vid, refPath, sealHash, "hi"); err != nil || hit {
			t.Fatalf("iter %d: first GetOrLoad err=%v hit=%v", i, err, hit)
		}
		if _, hit, err := cache.GetOrLoad(tidA, vid, refPath, sealHash, "hi"); err != nil || !hit {
			t.Fatalf("iter %d: second GetOrLoad expected hit=true, got err=%v hit=%v", i, err, hit)
		}

		// 1-bit tamper detection after cache invalidation.
		cache.Invalidate(tidA, vid)
		raw, err := os.ReadFile(refPath)
		if err != nil {
			t.Fatalf("ReadFile: %v", err)
		}
		flipIdx := 44 + rng.Intn(len(raw)-44)
		raw[flipIdx] ^= 0x01
		if err := os.WriteFile(refPath, raw, 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		if _, _, err := cache.GetOrLoad(tidA, vid, refPath, sealHash, "hi"); err == nil {
			t.Fatalf("iter %d: 1-bit tampered WAV passed sealHash check", i)
		}
	}
}

type propVoiceLookup struct {
	voice store.Voice
}

func (l *propVoiceLookup) GetVoice(_ context.Context, _, id string) (store.Voice, error) {
	if l.voice.ID == id {
		return l.voice, nil
	}
	return store.Voice{}, store.ErrNotFound
}

func (l *propVoiceLookup) FindLocalFallbackVoice(_ context.Context, _, _ string, _ []string) (store.Voice, bool, error) {
	return store.Voice{}, false, nil
}

func (l *propVoiceLookup) FindFirstEnabledVoice(_ context.Context, _ string) (store.Voice, bool, error) {
	return store.Voice{}, false, nil
}

func TestPropCrossEngineFailoverNeverLeaksCloudIDs(t *testing.T) {
	rng := rand.New(rand.NewSource(2026121612))
	cloudEngines := []string{EngineBailianCloud, EngineDoubaoCloud, EngineMOSSCloud}
	localTargets := []string{"cascade", EngineLocalCosy, EngineLocalQwen3, EngineLocalMOSS}
	genders := []string{"female", "male", "neutral"}

	for i := 0; i < 200; i++ {
		cEng := cloudEngines[rng.Intn(len(cloudEngines))]
		lTgt := localTargets[rng.Intn(len(localTargets))]
		gender := genders[rng.Intn(len(genders))]
		cloudSpeaker := fmt.Sprintf("cosyvoice-v3.5-plus-vd-prop-%d", i)
		cloudModel := fmt.Sprintf("cloud-model-secret-%d", i)

		lookup := &propVoiceLookup{
			voice: store.Voice{
				TenantID:    "t_prop",
				ID:          fmt.Sprintf("vc_cloud_%d", i),
				SourceKind:  "designed",
				EngineKind:  cEng,
				SpeakerRef:  cloudSpeaker,
				TargetModel: cloudModel,
				Gender:      gender,
				Enabled:     true,
			},
		}
		vr := NewVoiceResolver(lookup, NewVoiceRefCache(8, 2<<20))
		rv := vr.ResolveCallVoice(context.Background(), VoiceResolveInput{
			TenantID:     "t_prop",
			RouteVoiceID: lookup.voice.ID,
			TargetEngine: lTgt,
		})
		if !rv.CrossEngineFallback {
			t.Fatalf("iter %d (%s -> %s): expected CrossEngineFallback=true", i, cEng, lTgt)
		}
		if rv.SpeakerRef == cloudSpeaker {
			t.Fatalf("iter %d: cloud SpeakerRef %q leaked to local engine %s", i, cloudSpeaker, lTgt)
		}
		qReq := buildQwen3Request("你好", &rv)
		if qReq.Model == cloudModel || qReq.SpeakerRef == cloudSpeaker {
			t.Fatalf("iter %d: Qwen3 request leaked cloud model/speaker: %+v", i, qReq)
		}
		mReq := buildMOSSLocalRequest("你好", &rv)
		if mReq.Model == cloudModel || mReq.SpeakerRef == cloudSpeaker {
			t.Fatalf("iter %d: MOSSLocal request leaked cloud model/speaker: %+v", i, mReq)
		}
	}
}

func TestPropOnPremZeroCloudNetworkCalls(t *testing.T) {
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	cli := NewCloudVoiceClient("onprem", srv.Client())
	cred := CloudVoiceCred{BaseURL: srv.URL, APIKey: "sk-test", AppID: "app", AccessKey: "ak"}
	for _, eng := range []string{EngineBailianCloud, EngineDoubaoCloud, EngineMOSSCloud} {
		if _, err := cli.ListCloudCatalog(context.Background(), eng, &cred); err == nil {
			t.Fatalf("onprem ListCloudCatalog %s succeeded", eng)
		}
		if _, err := cli.DesignCloudVoice(context.Background(), eng, cred, CloudDesignRequest{
			VoicePrompt: "30岁知性稳重女声", PreviewText: "您好，这里是测试。", Candidates: 1,
		}); err == nil {
			t.Fatalf("onprem DesignCloudVoice %s succeeded", eng)
		}
		if _, err := cli.PreviewCloudVoice(context.Background(), eng, cred, "spk", "m", "你好"); err == nil {
			t.Fatalf("onprem PreviewCloudVoice %s succeeded", eng)
		}
	}
	if _, err := cli.RegisterMOSSCloudVoice(context.Background(), cred, "v", []byte("RIFF")); err == nil {
		t.Fatalf("onprem RegisterMOSSCloudVoice succeeded")
	}
	if got := hits.Load(); got != 0 {
		t.Fatalf("onprem cloud lock leaked %d outbound HTTP requests", got)
	}
}

func TestPropMonoWAVEncodeDecodeRoundtrip(t *testing.T) {
	rng := rand.New(rand.NewSource(2026121614))
	rates := []int{8000, 16000, 24000, 48000}
	for i := 0; i < 80; i++ {
		sr := rates[rng.Intn(len(rates))]
		n := 1 + rng.Intn(4096)
		in := make([]int16, n)
		for s := range in {
			in[s] = int16(rng.Intn(65536) - 32768)
		}
		wav := EncodeMonoWAV(in, sr)
		out, gotSR, err := DecodeMonoWAV(wav)
		if err != nil {
			t.Fatalf("iter %d: DecodeMonoWAV: %v", i, err)
		}
		if gotSR != sr || len(out) != len(in) {
			t.Fatalf("iter %d: meta mismatch sr=%d/%d len=%d/%d", i, gotSR, sr, len(out), len(in))
		}
		for s := range in {
			if in[s] != out[s] {
				t.Fatalf("iter %d: sample %d mismatch %d != %d", i, s, out[s], in[s])
			}
		}
	}
}

// TestPropParseCallbackTimeQuietHoursAndFutureInvariant verifies I-7 across 200 randomized
// timestamps and quiet windows, and probes Counterexample #3 ("今天上午九点再打给我" at 15:00).
func TestPropParseCallbackTimeQuietHoursAndFutureInvariant(t *testing.T) {
	rng := rand.New(rand.NewSource(2026121709))
	loc := time.FixedZone("CST", 8*3600)
	quietSpecs := [][]byte{
		[]byte(`[{"start":"22:00","end":"08:00"}]`),
		[]byte(`[{"start":"21:30","end":"09:00"},{"start":"12:00","end":"13:30"}]`),
	}
	utts := []string{
		"半小时后再打给我",
		"一小时后回电",
		"明天上午十点再打",
		"明天晚上十一点回拨",
		"下午三点联系我",
	}

	for i := 0; i < 200; i++ {
		now := time.Date(2026, 12, 1+rng.Intn(20), rng.Intn(24), rng.Intn(60), 0, 0, loc)
		qh := quietSpecs[rng.Intn(len(quietSpecs))]
		utt := utts[rng.Intn(len(utts))]
		remindAt, _, matched := ParseCallbackTime(now, loc, qh, []string{utt})
		if !matched {
			t.Fatalf("iter %d: expected match for %q at %v", i, utt, now)
		}
		wins := parseQuietWindows(qh)
		remMin := remindAt.In(loc).Hour()*60 + remindAt.In(loc).Minute()
		for _, w := range wins {
			if w.contains(remMin) {
				t.Fatalf("iter %d: remindAt %v fell inside quiet window %+v", i, remindAt, w)
			}
		}
		if remindAt.Before(now) {
			t.Fatalf("iter %d: remindAt %v is before now %v for %q", i, remindAt, now, utt)
		}
	}

	// Property I-7 future monotonicity: same-day anchor ("今天") in the past must roll forward >= now.
	afternoon := time.Date(2026, 12, 17, 15, 0, 0, 0, loc)
	remPast, _, ok := ParseCallbackTime(afternoon, loc, nil, []string{"今天上午九点再打给我"})
	if !ok || remPast.Before(afternoon) {
		t.Fatalf("I-7 future monotonicity violated: now=%v utt=%q -> ok=%v remindAt=%v",
			afternoon.Format("2006-01-02 15:04"), "今天上午九点再打给我", ok, remPast.Format("2006-01-02 15:04"))
	}
}

// TestPropCallContextAndSessionSpecInvariants verifies I-11 (zero raw braces/temp names)
// and I-12 (4-layer precedence & parameter bounds + ParseLocalOmniExtra normalization).
func TestPropCallContextAndSessionSpecInvariants(t *testing.T) {
	rng := rand.New(rand.NewSource(2026121710))
	tempNames := []string{"", "来电客户-1234", "外呼客户-9988", "张先生", "李女士"}
	tpls := []string{
		"{{name}}您好，这里是{{dept_name}}的{{seat_name}}，关于{{callback_reason}}{{unknown_slot}}。",
		"{{customer_name}}，您好！{{missing}}",
	}

	for i := 0; i < 200; i++ {
		name := tempNames[rng.Intn(len(tempNames))]
		tpl := tpls[rng.Intn(len(tpls))]
		cc := CallContext{
			CustomerName:   name,
			CallbackReason: "核实预约信息",
		}
		rendered := RenderTemplate(tpl, cc)
		if strings.ContainsAny(rendered, "{}") {
			t.Fatalf("iter %d: raw braces leaked in %q", i, rendered)
		}
		if strings.Contains(rendered, "来电客户-") || strings.Contains(rendered, "外呼客户-") {
			t.Fatalf("iter %d: temp customer name leaked in %q", i, rendered)
		}

		spec := LoadSessionSpec(SessionSpecInput{
			Tenant: TenantLayer{OrgName: "机构", VoiceID: "vc_t", GroupID: "grp_t"},
			Dept:   DeptLayer{DeptID: "dpt_1", DeptName: "回访部", SeatName: "林悦", VoiceID: "vc_d", KBID: "kb_d", GroupID: "grp_d", DialectMode: DialectMandarinClear, AmbientDB: -100 + rng.Intn(120)},
			Route:  RouteLayer{VoiceID: "vc_r", KBID: "kb_r", GroupID: "grp_r"},
			Call:   CallLayer{MetaVoiceID: "vc_c", TTSSpeed: 0.5 + rng.Float64()},
		})
		if spec.VoiceID != "vc_c" || spec.KBID != "kb_r" || spec.GroupID != "grp_r" {
			t.Fatalf("iter %d: 4-layer precedence violated: voice=%q kb=%q group=%q", i, spec.VoiceID, spec.KBID, spec.GroupID)
		}
		if spec.AmbientDB < -56 || spec.AmbientDB > -24 {
			t.Fatalf("iter %d: AmbientDB %d out of [-56, -24]", i, spec.AmbientDB)
		}
		if spec.TTSSpeed < 0.92 || spec.TTSSpeed > 1.00 {
			t.Fatalf("iter %d: mandarin_clear TTSSpeed %.2f out of [0.92, 1.00]", i, spec.TTSSpeed)
		}

		extra := map[string]any{
			"transport":   []string{"", "auto", "ws_realtime", "http_audio", "bogus"}[rng.Intn(5)],
			"voice_out":   []string{"", "auto", "native_audio", "hybrid_tts", "bogus"}[rng.Intn(5)],
			"sample_rate": []int{0, 8000, 16000, 24000, 48000}[rng.Intn(5)],
		}
		parsed := ParseLocalOmniExtra(extra, "http://10.0.0.5:8007/v1", rng.Intn(2) == 1)
		if parsed.Transport != "ws_realtime" && parsed.Transport != "http_audio" {
			t.Fatalf("iter %d: invalid normalized transport %q", i, parsed.Transport)
		}
		if parsed.VoiceOut != "native_audio" && parsed.VoiceOut != "hybrid_tts" {
			t.Fatalf("iter %d: invalid normalized voice_out %q", i, parsed.VoiceOut)
		}
		if parsed.SampleRate != 16000 && parsed.SampleRate != 24000 {
			t.Fatalf("iter %d: invalid normalized sample_rate %d", i, parsed.SampleRate)
		}
		if parsed.OmniVoice == "" {
			t.Fatalf("iter %d: empty normalized omni_voice", i)
		}
	}
}
