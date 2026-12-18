package speech

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func makeTestCloudWAV(sampleRate, durationMS int) []byte {
	n := sampleRate * durationMS / 1000
	pcm := make([]int16, n)
	for i := 0; i < n; i++ {
		val := math.Sin(2 * math.Pi * 440 * float64(i) / float64(sampleRate))
		pcm[i] = int16(val * 12000)
	}
	return EncodeMonoWAV(pcm, sampleRate)
}

func TestCloudBuiltinVoices(t *testing.T) {
	bailian := BailianBuiltinVoices()
	if len(bailian) != 9 {
		t.Fatalf("expected 9 bailian builtin voices, got %d", len(bailian))
	}
	wantBailian := map[string]bool{
		"longxiaochun_v2": true,
		"longwan_v2":      true,
		"longcheng_v2":    true,
		"longhua_v2":      true,
		"longshu_v2":      true,
		"Cherry":          true,
		"Serena":          true,
		"Ethan":           true,
		"Chelsie":         true,
	}
	for _, v := range bailian {
		if !wantBailian[v.SpeakerRef] {
			t.Errorf("unexpected bailian builtin speaker %q", v.SpeakerRef)
		}
		delete(wantBailian, v.SpeakerRef)
		if v.EngineKind != "bailian_cloud" {
			t.Errorf("expected engine_kind bailian_cloud, got %q", v.EngineKind)
		}
	}
	if len(wantBailian) != 0 {
		t.Errorf("missing bailian builtin voices: %v", wantBailian)
	}

	doubao := DoubaoBuiltinVoices()
	if len(doubao) < 7 {
		t.Fatalf("expected at least 7 doubao builtin voices, got %d", len(doubao))
	}
	var hasSichuan, hasCantonese, hasBilingualEN bool
	for _, v := range doubao {
		if v.EngineKind != "doubao_cloud" {
			t.Errorf("expected engine_kind doubao_cloud, got %q", v.EngineKind)
		}
		for _, tag := range v.Tags {
			if tag == "四川话" {
				hasSichuan = true
			}
			if tag == "粤语" {
				hasCantonese = true
			}
			if tag == "英文" || tag == "双语" {
				hasBilingualEN = true
			}
		}
	}
	if !hasSichuan || !hasCantonese || !hasBilingualEN {
		t.Errorf("doubao builtins missing regional/bilingual coverage: sichuan=%v cantonese=%v en=%v", hasSichuan, hasCantonese, hasBilingualEN)
	}

	moss := MOSSCloudBuiltinVoices()
	if len(moss) < 3 {
		t.Fatalf("expected curated moss cloud builtin voices, got %d", len(moss))
	}
	for _, v := range moss {
		if v.EngineKind != "moss_cloud" {
			t.Errorf("expected engine_kind moss_cloud, got %q", v.EngineKind)
		}
	}

	minimax := MiniMaxBuiltinVoices()
	if len(minimax) != 5 {
		t.Fatalf("expected 5 minimax builtin voices, got %d", len(minimax))
	}
	wantMiniMax := map[string]bool{
		"male-qn-qingse":   true,
		"female-shaonv":    true,
		"female-yujie":     true,
		"presenter_male":   true,
		"presenter_female": true,
	}
	for _, v := range minimax {
		if !wantMiniMax[v.SpeakerRef] {
			t.Errorf("unexpected minimax builtin speaker %q", v.SpeakerRef)
		}
		delete(wantMiniMax, v.SpeakerRef)
		if v.EngineKind != EngineMiniMaxCloud {
			t.Errorf("expected engine_kind %s, got %q", EngineMiniMaxCloud, v.EngineKind)
		}
	}
	if len(wantMiniMax) != 0 {
		t.Errorf("missing minimax builtin voices: %v", wantMiniMax)
	}
}

func TestCloudVoiceBlockedOnPremZeroHTTP(t *testing.T) {
	var hitCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hitCount.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	cred := CloudVoiceCred{
		BaseURL:   srv.URL,
		APIKey:    "sk-test",
		AppID:     "app-1",
		AccessKey: "ak-1",
	}
	wav := makeTestCloudWAV(24000, 100)

	cases := []struct {
		name    string
		edition string
		netMode string
	}{
		{name: "edition_onprem", edition: "onprem", netMode: ""},
		{name: "env_tone_net_mode_onprem", edition: "cloud", netMode: "onprem"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TONE_NET_MODE", tc.netMode)
			client := NewCloudVoiceClient(tc.edition, srv.Client())
			ctx := context.Background()

			for _, engine := range []string{"bailian_cloud", "doubao_cloud", "moss_cloud", EngineMiniMaxCloud} {
				if _, err := client.ListCloudCatalog(ctx, engine, &cred); !errors.Is(err, ErrCloudBlockedOnPrem) {
					t.Errorf("ListCloudCatalog(%s) err=%v, want ErrCloudBlockedOnPrem", engine, err)
				}
				if _, err := client.DesignCloudVoice(ctx, engine, cred, CloudDesignRequest{
					VoicePrompt: "知性女声",
					PreviewText: "您好",
					Candidates:  2,
				}); !errors.Is(err, ErrCloudBlockedOnPrem) {
					t.Errorf("DesignCloudVoice(%s) err=%v, want ErrCloudBlockedOnPrem", engine, err)
				}
				if _, err := client.PreviewCloudVoice(ctx, engine, cred, "spk_1", "", "您好"); !errors.Is(err, ErrCloudBlockedOnPrem) {
					t.Errorf("PreviewCloudVoice(%s) err=%v, want ErrCloudBlockedOnPrem", engine, err)
				}
			}
			if _, err := client.RegisterMOSSCloudVoice(ctx, cred, "my-voice", wav); !errors.Is(err, ErrCloudBlockedOnPrem) {
				t.Errorf("RegisterMOSSCloudVoice err=%v, want ErrCloudBlockedOnPrem", err)
			}
			if got := hitCount.Load(); got != 0 {
				t.Fatalf("expected 0 HTTP hits on onprem, got %d", got)
			}
		})
	}
}

func TestCloudVoiceBailianFullFlow(t *testing.T) {
	t.Setenv("TONE_NET_MODE", "")
	sampleWAV := makeTestCloudWAV(24000, 200)
	sampleB64 := base64.StdEncoding.EncodeToString(sampleWAV)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer sk-bailian-test" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/api/v1/services/audio/tts/customization":
			var req struct {
				Model      string         `json:"model"`
				Input      map[string]any `json:"input"`
				Parameters map[string]any `json:"parameters"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if req.Model != "voice-enrollment" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			action, _ := req.Input["action"].(string)
			switch action {
			case "list_voice":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"output": map[string]any{
						"voice_list": []map[string]any{
							{"voice_id": "cosyvoice-tone-custom1", "target_model": "cosyvoice-v3.5-plus"},
						},
					},
				})
			case "create_voice":
				if req.Input["target_model"] != "cosyvoice-v3.5-plus" {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"output": map[string]any{
						"voice_id":     "cosyvoice-tone-designed42",
						"target_model": "cosyvoice-v3.5-plus",
						"preview_audio": map[string]any{
							"data":        sampleB64,
							"sample_rate": 24000,
						},
					},
				})
			default:
				w.WriteHeader(http.StatusBadRequest)
			}
		case "/api/v1/services/aigc/multimodal-generation/generation":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"output": map[string]any{
					"audio": map[string]any{
						"data": sampleB64,
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := NewCloudVoiceClient("cloud", srv.Client())
	cred := CloudVoiceCred{
		BaseURL: srv.URL,
		APIKey:  "sk-bailian-test",
	}

	// Catalog merge
	items, err := client.ListCloudCatalog(context.Background(), "bailian_cloud", &cred)
	if err != nil {
		t.Fatalf("ListCloudCatalog bailian failed: %v", err)
	}
	if len(items) != 10 {
		t.Fatalf("expected 10 bailian voices (9 builtin + 1 custom), got %d", len(items))
	}
	if !items[0].EngineReady || items[9].SpeakerRef != "cosyvoice-tone-custom1" {
		t.Fatalf("unexpected merged bailian catalog: first=%+v last=%+v", items[0], items[9])
	}

	// Design
	cands, err := client.DesignCloudVoice(context.Background(), "bailian_cloud", cred, CloudDesignRequest{
		VoicePrompt: "知性沉稳女声",
		PreviewText: "您好，请问有什么可以帮您？",
		Prefix:      "Tone_01!",
		Lang:        "zh-CN",
	})
	if err != nil {
		t.Fatalf("DesignCloudVoice bailian failed: %v", err)
	}
	if len(cands) != 1 {
		t.Fatalf("expected 1 bailian candidate, got %d", len(cands))
	}
	if cands[0].SpeakerRef != "cosyvoice-tone-designed42" || cands[0].TargetModel != "cosyvoice-v3.5-plus" {
		t.Errorf("unexpected bailian candidate metadata: %+v", cands[0])
	}
	if cands[0].DurationMS < 190 || len(cands[0].WAV24k) < 44 || string(cands[0].WAV24k[:4]) != "RIFF" {
		t.Errorf("invalid bailian preview wav: len=%d dur=%d", len(cands[0].WAV24k), cands[0].DurationMS)
	}

	// Preview
	wav, err := client.PreviewCloudVoice(context.Background(), "bailian_cloud", cred, "longxiaochun_v2", "", "您好")
	if err != nil {
		t.Fatalf("PreviewCloudVoice bailian failed: %v", err)
	}
	if len(wav) < 44 || string(wav[:4]) != "RIFF" {
		t.Fatalf("expected RIFF wav from bailian preview, got len=%d", len(wav))
	}
}

func TestCloudVoiceDoubaoFullFlow(t *testing.T) {
	t.Setenv("TONE_NET_MODE", "")
	sampleWAV := makeTestCloudWAV(24000, 180)
	sampleB64 := base64.StdEncoding.EncodeToString(sampleWAV)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-App-Id") != "doubao-app" ||
			r.Header.Get("X-Api-Access-Key") != "doubao-ak" ||
			r.Header.Get("X-Api-Resource-Id") != "volc.service_type.10029" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/api/v3/tts/voice_design":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"speaker_id": "S_doubao_design_01",
				"audio":      sampleB64,
			})
		case "/api/v3/tts/unidirectional":
			w.Header().Set("Content-Type", "audio/wav")
			_, _ = w.Write(sampleWAV)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := NewCloudVoiceClient("cloud", srv.Client())
	cred := CloudVoiceCred{
		BaseURL:   srv.URL,
		AppID:     "doubao-app",
		AccessKey: "doubao-ak",
		Extra: map[string]string{
			"custom_speakers": "S_custom_1:专属客服,S_custom_2",
		},
	}

	// Catalog merge with custom_speakers
	items, err := client.ListCloudCatalog(context.Background(), "doubao_cloud", &cred)
	if err != nil {
		t.Fatalf("ListCloudCatalog doubao failed: %v", err)
	}
	if len(items) != len(DoubaoBuiltinVoices())+2 {
		t.Fatalf("expected builtins+2 doubao voices, got %d", len(items))
	}
	last := items[len(items)-2]
	if last.SpeakerRef != "S_custom_1" || last.Name != "专属客服" || !last.EngineReady {
		t.Errorf("unexpected custom doubao speaker: %+v", last)
	}

	// Design
	cands, err := client.DesignCloudVoice(context.Background(), "doubao_cloud", cred, CloudDesignRequest{
		VoicePrompt: "温暖亲和男声",
		PreviewText: "您好，很高兴为您服务。",
	})
	if err != nil {
		t.Fatalf("DesignCloudVoice doubao failed: %v", err)
	}
	if len(cands) != 1 || cands[0].SpeakerRef != "S_doubao_design_01" {
		t.Fatalf("unexpected doubao design candidates: %+v", cands)
	}
	if len(cands[0].WAV24k) < 44 || string(cands[0].WAV24k[:4]) != "RIFF" {
		t.Errorf("expected RIFF wav from doubao design")
	}

	// Preview
	wav, err := client.PreviewCloudVoice(context.Background(), "doubao_cloud", cred, "S_doubao_design_01", "", "测试试听")
	if err != nil {
		t.Fatalf("PreviewCloudVoice doubao failed: %v", err)
	}
	if len(wav) < 44 || string(wav[:4]) != "RIFF" {
		t.Fatalf("expected RIFF wav from doubao preview")
	}
}

func TestCloudVoiceMOSSFullFlow(t *testing.T) {
	t.Setenv("TONE_NET_MODE", "")
	sampleWAV := makeTestCloudWAV(24000, 150)
	sampleB64 := base64.StdEncoding.EncodeToString(sampleWAV)

	if got := deriveMOSSHTTPBase("wss://live.moss.example/v1/realtime"); got != "https://live.moss.example" {
		t.Fatalf("deriveMOSSHTTPBase(wss) = %q, want https://live.moss.example", got)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer sk-moss-test" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/audio/voices":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{
					{"voice_id": "moss_remote_01", "name": "远端定制音色", "gender": "female", "lang": "zh-CN"},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/audio/voice/generations":
			var req struct {
				Model string `json:"model"`
				N     int    `json:"n"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Model != "moss-voice-design-2.0" || req.N != 3 {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{
					{"index": 0, "b64_json": sampleB64, "voice_id": "moss_tmp_0"},
					{"index": 1, "b64_json": sampleB64, "voice_id": "moss_tmp_1"},
					{"index": 2, "b64_json": sampleB64, "voice_id": "moss_tmp_2"},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/audio/voices":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"voice_id": "moss_perm_99",
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/audio/speech":
			w.Header().Set("Content-Type", "audio/wav")
			_, _ = w.Write(sampleWAV)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := NewCloudVoiceClient("cloud", srv.Client())
	// Pass ws:// URL with /v1/realtime suffix to verify ws->http derivation.
	wsBase := "ws://" + strings.TrimPrefix(srv.URL, "http://") + "/v1/realtime"
	cred := CloudVoiceCred{
		BaseURL: wsBase,
		APIKey:  "sk-moss-test",
	}

	// Unconfigured cred returns builtins with EngineReady=false
	unready, err := client.ListCloudCatalog(context.Background(), "moss_cloud", nil)
	if err != nil {
		t.Fatalf("ListCloudCatalog moss nil cred failed: %v", err)
	}
	if len(unready) != len(MOSSCloudBuiltinVoices()) || unready[0].EngineReady {
		t.Fatalf("expected unready moss builtins, got %+v", unready[0])
	}

	// Configured cred merges remote voices
	items, err := client.ListCloudCatalog(context.Background(), "moss_cloud", &cred)
	if err != nil {
		t.Fatalf("ListCloudCatalog moss failed: %v", err)
	}
	if len(items) != len(MOSSCloudBuiltinVoices())+1 || !items[0].EngineReady {
		t.Fatalf("expected merged ready moss voices, got len=%d ready=%v", len(items), items[0].EngineReady)
	}

	// Design 3 candidates
	cands, err := client.DesignCloudVoice(context.Background(), "moss_cloud", cred, CloudDesignRequest{
		VoicePrompt: "亲和干练女声",
		PreviewText: "您好，这里是智能客服。",
		Candidates:  3,
	})
	if err != nil {
		t.Fatalf("DesignCloudVoice moss failed: %v", err)
	}
	if len(cands) != 3 || cands[2].SpeakerRef != "moss_tmp_2" {
		t.Fatalf("expected 3 moss candidates, got %d", len(cands))
	}

	// Register permanent voice_id
	permID, err := client.RegisterMOSSCloudVoice(context.Background(), cred, "客服专属女声", cands[0].WAV24k)
	if err != nil {
		t.Fatalf("RegisterMOSSCloudVoice failed: %v", err)
	}
	if permID != "moss_perm_99" {
		t.Fatalf("expected permID moss_perm_99, got %q", permID)
	}

	// Preview
	wav, err := client.PreviewCloudVoice(context.Background(), "moss_cloud", cred, permID, "", "您好")
	if err != nil {
		t.Fatalf("PreviewCloudVoice moss failed: %v", err)
	}
	if len(wav) < 44 || string(wav[:4]) != "RIFF" {
		t.Fatalf("expected RIFF wav from moss preview")
	}
}

func TestCloudVoiceMiniMaxFullFlow(t *testing.T) {
	t.Setenv("TONE_NET_MODE", "")
	sampleWAV32k := makeTestCloudWAV(32000, 200)
	sampleHex := hex.EncodeToString(sampleWAV32k)
	sampleB64 := base64.StdEncoding.EncodeToString(sampleWAV32k)
	var designCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer sk-minimax-test" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/v1/get_voice":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"voice_generation": []map[string]any{
					{"voice_id": "ttv-voice-custom-01", "voice_name": "专属星光女声"},
				},
			})
		case "/v1/voice_design":
			var req struct {
				Prompt      string `json:"prompt"`
				PreviewText string `json:"preview_text"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Prompt == "" || req.PreviewText == "" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			n := designCalls.Add(1)
			trial := sampleHex
			if n%2 == 0 {
				trial = sampleB64
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"voice_id":    "ttv-voice-designed-88",
				"trial_audio": trial,
				"base_resp":   map[string]any{"status_code": 0, "status_msg": "success"},
			})
		case "/v1/t2a_v2":
			var req struct {
				Model        string `json:"model"`
				Text         string `json:"text"`
				VoiceSetting struct {
					VoiceID string `json:"voice_id"`
				} `json:"voice_setting"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if req.Model != "speech-2.8-hd" && req.Model != "speech-02-turbo" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if req.VoiceSetting.VoiceID == "" || req.Text == "" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"audio": sampleHex,
				},
				"extra_info": map[string]any{
					"audio_sample_rate": 32000,
				},
				"base_resp": map[string]any{"status_code": 0, "status_msg": "success"},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := NewCloudVoiceClient("cloud", srv.Client())
	cred := CloudVoiceCred{
		BaseURL: srv.URL,
		APIKey:  "sk-minimax-test",
		AppID:   "grp-01",
	}

	// Unconfigured cred returns builtins with EngineReady=false.
	unready, err := client.ListCloudCatalog(context.Background(), EngineMiniMaxCloud, nil)
	if err != nil {
		t.Fatalf("ListCloudCatalog minimax nil cred failed: %v", err)
	}
	if len(unready) != 5 || unready[0].EngineReady {
		t.Fatalf("expected 5 unready minimax builtins, got len=%d ready=%v", len(unready), unready[0].EngineReady)
	}

	// Configured cred merges remote custom voices.
	items, err := client.ListCloudCatalog(context.Background(), EngineMiniMaxCloud, &cred)
	if err != nil {
		t.Fatalf("ListCloudCatalog minimax failed: %v", err)
	}
	if len(items) != 6 || !items[0].EngineReady || items[5].SpeakerRef != "ttv-voice-custom-01" {
		t.Fatalf("unexpected merged minimax catalog: len=%d first=%+v last=%+v", len(items), items[0], items[len(items)-1])
	}

	// Design with hex trial_audio (32kHz -> normalized 24kHz).
	candsHex, err := client.DesignCloudVoice(context.Background(), EngineMiniMaxCloud, cred, CloudDesignRequest{
		VoicePrompt: "知性沉稳女声，吐字清晰",
		PreviewText: "您好，请问有什么可以帮您？",
	})
	if err != nil {
		t.Fatalf("DesignCloudVoice minimax hex failed: %v", err)
	}
	if len(candsHex) != 1 || candsHex[0].SpeakerRef != "ttv-voice-designed-88" || candsHex[0].SampleRate != 24000 {
		t.Fatalf("unexpected minimax hex candidate: %+v", candsHex)
	}
	pcmHex, srHex, err := DecodeMonoWAV(candsHex[0].WAV24k)
	if err != nil || srHex != 24000 || len(pcmHex) == 0 {
		t.Fatalf("expected 24kHz WAV from minimax hex design: sr=%d samples=%d err=%v", srHex, len(pcmHex), err)
	}

	// Design with base64 trial_audio (32kHz -> normalized 24kHz).
	candsB64, err := client.DesignCloudVoice(context.Background(), EngineMiniMaxCloud, cred, CloudDesignRequest{
		VoicePrompt: "清朗青年男声",
		PreviewText: "您好，很高兴为您服务。",
		TargetModel: "speech-02-turbo",
	})
	if err != nil {
		t.Fatalf("DesignCloudVoice minimax base64 failed: %v", err)
	}
	if len(candsB64) != 1 || candsB64[0].TargetModel != "speech-02-turbo" || candsB64[0].SampleRate != 24000 {
		t.Fatalf("unexpected minimax base64 candidate: %+v", candsB64)
	}

	// Preview with default speech-2.8-hd and explicit speech-02-turbo.
	for _, model := range []string{"", "speech-02-turbo"} {
		wav, pErr := client.PreviewCloudVoice(context.Background(), EngineMiniMaxCloud, cred, "female-yujie", model, "您好，测试试听。")
		if pErr != nil {
			t.Fatalf("PreviewCloudVoice minimax (model=%q) failed: %v", model, pErr)
		}
		pcm, sr, dErr := DecodeMonoWAV(wav)
		if dErr != nil || sr != 24000 || len(pcm) == 0 {
			t.Fatalf("expected 24kHz WAV from minimax preview (model=%q): sr=%d samples=%d err=%v", model, sr, len(pcm), dErr)
		}
	}
}
