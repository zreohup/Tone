package speech

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tone/internal/seal"
	"tone/internal/store"
)

type hubCredResolver struct {
	mu       sync.RWMutex
	entries  map[string][]SpeechCred
	fallback map[string]bool
}

func (r *hubCredResolver) ResolveSpeechCreds(_ context.Context, tenantID, category, _ string) ([]SpeechCred, bool, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	key := tenantID + "|" + category
	return cloneSpeechCreds(r.entries[key]), r.fallback[key], nil
}

type hubVaultOpener struct {
	vault *seal.Vault
}

func (o *hubVaultOpener) BorrowSecret(
	_ context.Context,
	tenantID, kind, managedBy, recordID string,
	dekWrap, cipher []byte,
	fn func(plain []byte) error,
) error {
	return o.vault.BorrowSecret(dekWrap, seal.CredAAD{
		TenantID:  tenantID,
		Kind:      kind,
		ManagedBy: managedBy,
		RecordID:  recordID,
	}, cipher, fn)
}

type hubVoiceLookup struct {
	voices map[string]store.Voice
	order  []string
}

func (l *hubVoiceLookup) GetVoice(_ context.Context, tenantID, voiceID string) (store.Voice, error) {
	v, ok := l.voices[tenantID+"|"+voiceID]
	if !ok {
		return store.Voice{}, store.ErrNotFound
	}
	return v, nil
}

func (l *hubVoiceLookup) FindLocalFallbackVoice(_ context.Context, tenantID, gender string, _ []string) (store.Voice, bool, error) {
	for _, id := range l.order {
		v, ok := l.voices[tenantID+"|"+id]
		if !ok || !v.Enabled || !isLocalVoiceEngine(normalizeVoiceEngine(v.EngineKind)) {
			continue
		}
		if gender == "" || strings.EqualFold(v.Gender, gender) {
			return v, true, nil
		}
	}
	return store.Voice{}, false, nil
}

func (l *hubVoiceLookup) FindFirstEnabledVoice(_ context.Context, tenantID string) (store.Voice, bool, error) {
	for _, id := range l.order {
		v, ok := l.voices[tenantID+"|"+id]
		if ok && v.Enabled {
			return v, true, nil
		}
	}
	return store.Voice{}, false, nil
}

func makeHubSineWAV(sampleRate int, freqHz float64, durationMS int) []byte {
	n := sampleRate * durationMS / 1000
	samples := make([]int16, n)
	for i := 0; i < n; i++ {
		angle := 2.0 * math.Pi * freqHz * float64(i) / float64(sampleRate)
		samples[i] = int16(12000.0 * math.Sin(angle))
	}
	return EncodeMonoWAV(samples, sampleRate)
}

func collectNonSilent8kFrames(t *testing.T, sess LiveSession, text string) (int, int, int16) {
	if err := sess.SpeakSoothing(text); err != nil {
		t.Fatalf("SpeakSoothing(%q): %v", text, err)
	}

	timer := time.NewTimer(4 * time.Second)
	defer timer.Stop()

	var (
		frameCount   int
		totalSamples int
		peakAbs      int16
	)
	for {
		select {
		case ev, ok := <-sess.Events():
			if !ok {
				return frameCount, totalSamples, peakAbs
			}
			if ev.Kind == LiveEventError {
				t.Fatalf("unexpected live error event: %v", ev.Err)
			}
			if ev.Kind == LiveEventAudio && len(ev.PCM8k) > 0 {
				frameCount++
				totalSamples += len(ev.PCM8k)
				for _, s := range ev.PCM8k {
					v := s
					if v < 0 {
						if v == math.MinInt16 {
							v = math.MaxInt16
						} else {
							v = -v
						}
					}
					if v > peakAbs {
						peakAbs = v
					}
				}
				if frameCount >= 2 && peakAbs > 200 {
					return frameCount, totalSamples, peakAbs
				}
			}
		case <-timer.C:
			return frameCount, totalSamples, peakAbs
		}
	}
}

func TestCascadeHub(t *testing.T) {
	t.Setenv("TONE_VOXCPM_TTS_URL", "")
	t.Setenv("TONE_MING_TTS_URL", "")
	t.Setenv("TONE_COSY_TTS_URL", "")
	t.Setenv("TONE_QWEN3_TTS_URL", "")
	t.Setenv("TONE_MOSS_LOCAL_TTS_URL", "")
	t.Setenv("TONE_OPENAI_TTS_URL", "")
	t.Setenv("TONE_NET_MODE", "")

	const tenantID = "ten_cascade_hub"
	masterKey := make([]byte, 32)
	rawDEK := make([]byte, 32)
	for i := range masterKey {
		masterKey[i] = byte(0x31 + i)
		rawDEK[i] = byte(0x71 + i)
	}
	vault, err := seal.NewVault(masterKey, nil)
	if err != nil {
		t.Fatalf("NewVault: %v", err)
	}
	defer vault.Close()

	dekWrap, err := vault.WrapDEK(tenantID, rawDEK)
	if err != nil {
		t.Fatalf("WrapDEK: %v", err)
	}
	sealCred := func(id, secret string) []byte {
		ct, sErr := vault.SealSecret(dekWrap, seal.CredAAD{
			TenantID:  tenantID,
			Kind:      "cred:tts",
			ManagedBy: ManagedByTenant,
			RecordID:  id,
		}, []byte(secret))
		if sErr != nil {
			t.Fatalf("SealSecret(%s): %v", id, sErr)
		}
		return ct
	}

	wav48k := makeHubSineWAV(48000, 440.0, 240)
	wav44k := makeHubSineWAV(44100, 520.0, 240)
	wav32k := makeHubSineWAV(32000, 610.0, 240)

	var (
		voxcpmHits     atomic.Int32
		voxcpmBadPath  atomic.Int32
		voxcpmBadAuth  atomic.Int32
		mingHits       atomic.Int32
		mingBadPath    atomic.Int32
		mingBadAuth    atomic.Int32
		minimaxHits    atomic.Int32
		minimaxBadPath atomic.Int32
		minimaxBadAuth atomic.Int32
		cosyHits       atomic.Int32
	)

	voxcpmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		voxcpmHits.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/v1/audio/speech" {
			voxcpmBadPath.Add(1)
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		if r.Header.Get("Authorization") != "Bearer voxcpm-vault-secret" {
			voxcpmBadAuth.Add(1)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "audio/wav")
		_, _ = w.Write(wav48k)
	}))
	defer voxcpmSrv.Close()

	mingSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mingHits.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/v1/audio/speech" {
			mingBadPath.Add(1)
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		if r.Header.Get("Authorization") != "Bearer ming-vault-secret" {
			mingBadAuth.Add(1)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "audio/wav")
		_, _ = w.Write(wav44k)
	}))
	defer mingSrv.Close()

	minimaxSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		minimaxHits.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/v1/t2a_v2" {
			minimaxBadPath.Add(1)
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		if r.Header.Get("Authorization") != "Bearer minimax-vault-secret" {
			minimaxBadAuth.Add(1)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"audio":       hex.EncodeToString(wav32k),
				"sample_rate": 32000,
			},
			"extra_info": map[string]any{
				"audio_sample_rate": 32000,
			},
			"base_resp": map[string]any{
				"status_code": 0,
				"status_msg":  "success",
			},
		})
	}))
	defer minimaxSrv.Close()

	cosySpySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		cosyHits.Add(1)
		http.Error(w, "poison cosy spy hit", http.StatusInternalServerError)
	}))
	defer cosySpySrv.Close()

	resolver := &hubCredResolver{
		entries: map[string][]SpeechCred{
			tenantID + "|" + CategoryTTS: {
				{
					ID:                  "prc_voxcpm",
					TenantID:            tenantID,
					Category:            CategoryTTS,
					Protocol:            ProtocolLocalVoxCPM,
					BaseURL:             voxcpmSrv.URL,
					AuthScheme:          AuthSchemeBearer,
					SecretEnc:           sealCred("prc_voxcpm", "voxcpm-vault-secret"),
					ManagedBy:           ManagedByTenant,
					Priority:            1,
					IsDefault:           true,
					DEKWrap:             dekWrap,
					ModelMode:           ModeTenantSelf,
					AllowGlobalFallback: false,
				},
				{
					ID:                  "prc_ming",
					TenantID:            tenantID,
					Category:            CategoryTTS,
					Protocol:            ProtocolLocalMing,
					BaseURL:             mingSrv.URL,
					ModelName:           "inclusionAI/Ming-3.0-tts",
					AuthScheme:          AuthSchemeBearer,
					SecretEnc:           sealCred("prc_ming", "ming-vault-secret"),
					ManagedBy:           ManagedByTenant,
					Priority:            2,
					DEKWrap:             dekWrap,
					ModelMode:           ModeTenantSelf,
					AllowGlobalFallback: false,
				},
				{
					ID:                  "prc_minimax",
					TenantID:            tenantID,
					Category:            CategoryTTS,
					Protocol:            ProtocolMiniMaxTTS,
					BaseURL:             minimaxSrv.URL,
					ModelName:           "speech-2.8-hd",
					AuthScheme:          AuthSchemeBearer,
					SecretEnc:           sealCred("prc_minimax", "minimax-vault-secret"),
					ManagedBy:           ManagedByTenant,
					Priority:            3,
					DEKWrap:             dekWrap,
					ModelMode:           ModeTenantSelf,
					AllowGlobalFallback: false,
				},
				{
					ID:                  "prc_cosy_poison",
					TenantID:            tenantID,
					Category:            CategoryTTS,
					Protocol:            ProtocolLocalTTS,
					BaseURL:             cosySpySrv.URL,
					AuthScheme:          AuthSchemeNone,
					ManagedBy:           ManagedByTenant,
					Priority:            99,
					DEKWrap:             dekWrap,
					ModelMode:           ModeTenantSelf,
					AllowGlobalFallback: false,
				},
			},
		},
		fallback: map[string]bool{
			tenantID + "|" + CategoryTTS: false,
		},
	}

	opener := &hubVaultOpener{vault: vault}
	lookup := &hubVoiceLookup{
		voices: map[string]store.Voice{
			tenantID + "|voice_voxcpm": {
				ID:         "voice_voxcpm",
				TenantID:   tenantID,
				Name:       "晴岚女声",
				SourceKind: "preset",
				EngineKind: EngineLocalVoxCPM,
				SpeakerRef: "voxcpm_warm_female",
				Gender:     "female",
				Lang:       "zh-CN",
				Enabled:    true,
			},
			tenantID + "|voice_ming": {
				ID:          "voice_ming",
				TenantID:    tenantID,
				Name:        "灵光女声",
				SourceKind:  "preset",
				EngineKind:  EngineLocalMing,
				SpeakerRef:  "lingguang",
				TargetModel: "inclusionAI/Ming-3.0-tts",
				Gender:      "female",
				Lang:        "zh-CN",
				Enabled:     true,
			},
			tenantID + "|voice_minimax": {
				ID:          "voice_minimax",
				TenantID:    tenantID,
				Name:        "元气女声",
				SourceKind:  "preset",
				EngineKind:  EngineMiniMaxCloud,
				SpeakerRef:  "female-shaonv",
				TargetModel: "speech-2.8-hd",
				Gender:      "female",
				Lang:        "zh-CN",
				FallbackID:  "voice_voxcpm",
				Enabled:     true,
			},
		},
		order: []string{"voice_voxcpm", "voice_ming", "voice_minimax"},
	}
	vr := NewVoiceResolver(lookup, NewVoiceRefCache(16, 4<<20))

	newRouter := func(edition string) *TenantSpeechRouter {
		rt := NewTenantSpeechRouter(edition, resolver, opener, &http.Client{Timeout: 5 * time.Second}, nil, NewCosyVoiceClient(cosySpySrv.URL))
		rt.LiveRouter().Register(NewCascadeDriver().WithVoiceResolver(vr))
		return rt
	}

	resetCounters := func() {
		voxcpmHits.Store(0)
		voxcpmBadPath.Store(0)
		voxcpmBadAuth.Store(0)
		mingHits.Store(0)
		mingBadPath.Store(0)
		mingBadAuth.Store(0)
		minimaxHits.Store(0)
		minimaxBadPath.Store(0)
		minimaxBadAuth.Store(0)
		cosyHits.Store(0)
	}

	t.Run("vault_voxcpm_live_call", func(t *testing.T) {
		resetCounters()
		rt := newRouter("onprem")
		sess, kind, err := rt.OpenLive(context.Background(), tenantID, "", LiveConfig{
			CallID:        "call_voxcpm_1",
			TenantID:      tenantID,
			VoiceID:       "voice_voxcpm",
			StrictCascade: true,
		}, nil)
		if err != nil {
			t.Fatalf("OpenLive voxcpm: %v", err)
		}
		defer sess.Close()
		if kind != DriverLocalCascade {
			t.Fatalf("expected %q, got %q", DriverLocalCascade, kind)
		}

		frames, samples, peak := collectNonSilent8kFrames(t, sess, "您好，欢迎致电服务中心。")
		if frames == 0 || samples == 0 || peak <= 200 {
			t.Fatalf("expected non-silent 8kHz PCM16 frames from VoxCPM2, got frames=%d samples=%d peak=%d", frames, samples, peak)
		}
		if voxcpmHits.Load() < 1 {
			t.Fatalf("expected voxcpmHits >= 1, got %d", voxcpmHits.Load())
		}
		if voxcpmBadPath.Load() != 0 || voxcpmBadAuth.Load() != 0 {
			t.Fatalf("unexpected voxcpm errors: badPath=%d badAuth=%d", voxcpmBadPath.Load(), voxcpmBadAuth.Load())
		}
		if cosyHits.Load() != 0 {
			t.Fatalf("expected cosyHits == 0, got %d", cosyHits.Load())
		}
	})

	t.Run("vault_ming_live_call", func(t *testing.T) {
		resetCounters()
		rt := newRouter("onprem")
		sess, kind, err := rt.OpenLive(context.Background(), tenantID, "", LiveConfig{
			CallID:        "call_ming_1",
			TenantID:      tenantID,
			VoiceID:       "voice_ming",
			StrictCascade: true,
		}, nil)
		if err != nil {
			t.Fatalf("OpenLive ming: %v", err)
		}
		defer sess.Close()
		if kind != DriverLocalCascade {
			t.Fatalf("expected %q, got %q", DriverLocalCascade, kind)
		}

		frames, samples, peak := collectNonSilent8kFrames(t, sess, "您好，正在为您查询订单进度。")
		if frames == 0 || samples == 0 || peak <= 200 {
			t.Fatalf("expected non-silent 8kHz PCM16 frames from Ming-3.0, got frames=%d samples=%d peak=%d", frames, samples, peak)
		}
		if mingHits.Load() < 1 {
			t.Fatalf("expected mingHits >= 1, got %d", mingHits.Load())
		}
		if mingBadPath.Load() != 0 || mingBadAuth.Load() != 0 {
			t.Fatalf("unexpected ming errors: badPath=%d badAuth=%d", mingBadPath.Load(), mingBadAuth.Load())
		}
		if cosyHits.Load() != 0 {
			t.Fatalf("expected cosyHits == 0, got %d", cosyHits.Load())
		}
	})

	t.Run("vault_minimax_cloud_cascade_call", func(t *testing.T) {
		resetCounters()
		t.Setenv("TONE_NET_MODE", "")
		rt := newRouter("cloud")
		sess, kind, err := rt.OpenLive(context.Background(), tenantID, "", LiveConfig{
			CallID:        "call_minimax_1",
			TenantID:      tenantID,
			VoiceID:       "voice_minimax",
			StrictCascade: true,
		}, nil)
		if err != nil {
			t.Fatalf("OpenLive minimax cloud: %v", err)
		}
		defer sess.Close()
		if kind != DriverLocalCascade {
			t.Fatalf("expected %q, got %q", DriverLocalCascade, kind)
		}

		frames, samples, peak := collectNonSilent8kFrames(t, sess, "您好，您的预约信息已经确认。")
		if frames == 0 || samples == 0 || peak <= 200 {
			t.Fatalf("expected non-silent 8kHz PCM16 frames from MiniMax, got frames=%d samples=%d peak=%d", frames, samples, peak)
		}
		if minimaxHits.Load() < 1 {
			t.Fatalf("expected minimaxHits >= 1, got %d", minimaxHits.Load())
		}
		if minimaxBadPath.Load() != 0 || minimaxBadAuth.Load() != 0 {
			t.Fatalf("unexpected minimax errors: badPath=%d badAuth=%d", minimaxBadPath.Load(), minimaxBadAuth.Load())
		}
		if cosyHits.Load() != 0 {
			t.Fatalf("expected cosyHits == 0, got %d", cosyHits.Load())
		}
	})

	t.Run("onprem_minimax_zero_http_fallback", func(t *testing.T) {
		resetCounters()
		t.Setenv("TONE_NET_MODE", "onprem")
		rt := newRouter("cloud")
		sess, kind, err := rt.OpenLive(context.Background(), tenantID, "", LiveConfig{
			CallID:        "call_minimax_onprem_1",
			TenantID:      tenantID,
			VoiceID:       "voice_minimax",
			StrictCascade: true,
		}, nil)
		if err != nil {
			t.Fatalf("OpenLive minimax onprem fallback: %v", err)
		}
		defer sess.Close()
		if kind != DriverLocalCascade {
			t.Fatalf("expected %q, got %q", DriverLocalCascade, kind)
		}

		frames, samples, peak := collectNonSilent8kFrames(t, sess, "您好，当前内网本地音色已自动接管。")
		if frames == 0 || samples == 0 || peak <= 200 {
			t.Fatalf("expected non-silent 8kHz PCM16 fallback frames, got frames=%d samples=%d peak=%d", frames, samples, peak)
		}
		if minimaxHits.Load() != 0 {
			t.Fatalf("expected 0 HTTP hits to MiniMax under TONE_NET_MODE=onprem, got %d", minimaxHits.Load())
		}
		if voxcpmHits.Load()+mingHits.Load() < 1 {
			t.Fatalf("expected local VoxCPM2 or Ming fallback hit >= 1, got voxcpm=%d ming=%d", voxcpmHits.Load(), mingHits.Load())
		}
		if cosyHits.Load() != 0 {
			t.Fatalf("expected cosyHits == 0, got %d", cosyHits.Load())
		}
	})
}

func TestCascadeHubWarmMemoryAndSteerDirective(t *testing.T) {
	var asrTurn atomic.Int32
	asrTexts := []string{"请问明天几点可以办理", "好的帮我登记吧"}
	asrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, br, ok := upgradeTestWS(w, r)
		if !ok {
			return
		}
		defer conn.Close()
		_ = writeTestWSFrame(conn, wsOpText, []byte(`{"type":"ready"}`))
		idx := int(asrTurn.Add(1)) - 1
		txt := "默认话术"
		if idx < len(asrTexts) {
			txt = asrTexts[idx]
		}
		for {
			op, pl, err := readTestWSFrame(br)
			if err != nil {
				return
			}
			if op == wsOpText && strings.Contains(string(pl), "end") {
				_ = writeTestWSFrame(conn, wsOpText, []byte(`{"done":true,"text":"`+txt+`"}`))
				return
			}
		}
	}))
	defer asrSrv.Close()

	var (
		mu       sync.Mutex
		seenMem  [][]MemoryTurn
	)
	rt := NewTenantSpeechRouter("onprem", nil, nil, nil, nil, nil)
	warm := []MemoryTurn{
		{Role: "assistant", Text: "您好，请问有什么可以帮您？"},
	}
	sess, kind, err := rt.OpenLive(context.Background(), "ten_hub_mem", "", LiveConfig{
		CallID:        "call_hub_mem_1",
		TenantID:      "ten_hub_mem",
		StrictCascade: true,
		ASR:           NewAsrServeClient(asrSrv.URL, ""),
		Responder: func(ctx context.Context, transcript string) (string, error) {
			mu.Lock()
			seenMem = append(seenMem, MemoryTurnsFromContext(ctx))
			mu.Unlock()
			if strings.Contains(transcript, "几点") {
				return "明天上午九点到下午五点都可以办理。", nil
			}
			return "已为您登记明天上午十点。", nil
		},
	}, warm)
	if err != nil || kind != DriverLocalCascade {
		t.Fatalf("OpenLive failed: kind=%q err=%v", kind, err)
	}
	defer sess.Close()

	driveTurn := func(wantReply string) {
		if err := sess.SendPCM16k(synthTonePCM(256, 12000)); err != nil {
			t.Fatalf("SendPCM16k voiced: %v", err)
		}
		silence := make([]int16, 256)
		for i := 0; i < cascadeSilenceFlushCount; i++ {
			if err := sess.SendPCM16k(silence); err != nil {
				t.Fatalf("SendPCM16k silence: %v", err)
			}
		}
		dl := time.After(3 * time.Second)
		for {
			select {
			case ev := <-sess.Events():
				if ev.Kind == LiveEventTranscript && ev.Channel == 0 && ev.Final && ev.Text == wantReply {
					return
				}
			case <-dl:
				t.Fatalf("timeout waiting for reply %q", wantReply)
			}
		}
	}

	// Turn 1 should receive warm memory from OpenLive.
	driveTurn("明天上午九点到下午五点都可以办理。")

	// Mid-call steer_call(speak_now=false) injects system directive.
	if err := sess.InjectMemory([]MemoryTurn{{Role: "system", Text: "引导客户预约明天上午十点"}}); err != nil {
		t.Fatalf("InjectMemory: %v", err)
	}

	// Turn 2 should receive warm memory + Turn 1 user/assistant + system directive.
	driveTurn("已为您登记明天上午十点。")

	mu.Lock()
	defer mu.Unlock()
	if len(seenMem) != 2 {
		t.Fatalf("expected 2 responder calls, got %d", len(seenMem))
	}
	if len(seenMem[0]) != 1 || seenMem[0][0].Role != "assistant" || seenMem[0][0].Text != "您好，请问有什么可以帮您？" {
		t.Fatalf("turn 1 warm memory mismatch: %+v", seenMem[0])
	}
	if len(seenMem[1]) != 4 {
		t.Fatalf("expected 4 memory turns on turn 2, got %d: %+v", len(seenMem[1]), seenMem[1])
	}
	if seenMem[1][1].Role != "user" || seenMem[1][1].Text != "请问明天几点可以办理" {
		t.Fatalf("turn 2 user turn mismatch: %+v", seenMem[1][1])
	}
	if seenMem[1][2].Role != "assistant" || seenMem[1][2].Text != "明天上午九点到下午五点都可以办理。" {
		t.Fatalf("turn 2 assistant turn mismatch: %+v", seenMem[1][2])
	}
	if seenMem[1][3].Role != "system" || seenMem[1][3].Text != "引导客户预约明天上午十点" {
		t.Fatalf("turn 2 system directive mismatch: %+v", seenMem[1][3])
	}
}
