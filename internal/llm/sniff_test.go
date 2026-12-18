package llm

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"testing"
	"time"
)

func portFromServer(t *testing.T, srv *httptest.Server) int {
	_, portStr, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatalf("split host port: %v", err)
	}
	p, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatalf("atoi port: %v", err)
	}
	return p
}

func TestSniffLocal_DiscoversChatASRTTSAndSkipsBlocked(t *testing.T) {
	strataSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"Qwen4-35B-A3B"}]}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer strataSrv.Close()

	asrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer asrSrv.Close()

	ttsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/voices" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"voices":["spk_a","spk_b"]}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer ttsSrv.Close()

	eps, err := SniffLocal(context.Background(), nil, SniffReq{
		Hosts:   []string{"127.0.0.1", "169.254.169.254"},
		Timeout: 2 * time.Second,
		Ports: []SniffPortSpec{
			{Port: portFromServer(t, strataSrv), Category: CategoryChat, Protocol: ProtocolStrataLocal, Name: "Strata"},
			{Port: portFromServer(t, asrSrv), Category: CategoryASR, Protocol: "local_asr", Name: "LocalASR"},
			{Port: portFromServer(t, ttsSrv), Category: CategoryTTS, Protocol: "local_tts", Name: "LocalTTS"},
			{Port: 5432, Category: CategoryChat, Protocol: ProtocolOpenAICompat, Name: "BlockedPG"},
			{Port: 17830, Category: CategoryChat, Protocol: ProtocolOpenAICompat, Name: "BlockedDSH"},
		},
	})
	if err != nil {
		t.Fatalf("SniffLocal failed: %v", err)
	}
	if len(eps) != 3 {
		t.Fatalf("expected 3 discovered endpoints, got %d: %+v", len(eps), eps)
	}

	byCat := make(map[string]SniffEndpoint, len(eps))
	for _, ep := range eps {
		byCat[ep.Category] = ep
	}
	if len(byCat[CategoryChat].Models) != 1 || byCat[CategoryChat].Models[0] != "Qwen4-35B-A3B" {
		t.Fatalf("unexpected strata models: %+v", byCat[CategoryChat])
	}
	if !byCat[CategoryASR].Reachable {
		t.Fatalf("expected ASR reachable")
	}
	if len(byCat[CategoryTTS].Voices) != 2 {
		t.Fatalf("expected 2 TTS voices, got %+v", byCat[CategoryTTS].Voices)
	}
	if isAllowedSniffHost("169.254.169.254") {
		t.Fatalf("cloud metadata IP must not be allowed")
	}
}

func TestDefaultSniffPorts_IncludesLocalSpeechEngines(t *testing.T) {
	ports := defaultSniffPorts()
	byPort := make(map[int]SniffPortSpec, len(ports))
	for _, p := range ports {
		byPort[p.Port] = p
	}
	for _, expected := range []int{8000, 11434, 8001, 8002, 8003, 8004, 8005, 8006, 8007, 17493} {
		if _, ok := byPort[expected]; !ok {
			t.Fatalf("expected default sniff port %d to be configured, got %+v", expected, ports)
		}
	}
	if byPort[8007].Category != CategoryRealtime || byPort[8007].Protocol != ProtocolLocalOmni {
		t.Fatalf("expected port 8007 to be realtime/local_omni, got %+v", byPort[8007])
	}
	for _, p := range []int{8002, 8003, 8004, 8005, 8006, 17493} {
		if byPort[p].Category != CategoryTTS {
			t.Fatalf("expected port %d to be TTS category, got %+v", p, byPort[p])
		}
	}
	wantProto := map[int]string{
		8002:  "local_tts",
		8003:  "local_qwen3",
		8004:  "local_moss",
		8005:  "local_ming",
		8006:  "local_voxcpm",
		17493: "openai_tts",
	}
	for port, proto := range wantProto {
		if byPort[port].Protocol != proto {
			t.Fatalf("port %d: expected protocol %q, got %q", port, proto, byPort[port].Protocol)
		}
	}
}

func TestSniffLocal_SpeechEnginesCapabilitiesAndVoices(t *testing.T) {
	cosySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/voices":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"voices":["cosy_zh_f","cosy_zh_m"]}`))
		case "/inference_zero_shot":
			w.WriteHeader(http.StatusMethodNotAllowed)
		default:
			http.NotFound(w, r)
		}
	}))
	defer cosySrv.Close()

	qwenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/voices":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"voices":[{"id":"Serena","name":"Serena"},{"id":"Vivian"},{"speaker_ref":"Uncle_Fu"}]}`))
		case "/v1/voice-design":
			w.WriteHeader(http.StatusMethodNotAllowed)
		default:
			http.NotFound(w, r)
		}
	}))
	defer qwenSrv.Close()

	mossSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/speakers":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"speakers":["moss_warm_f","moss_steady_m"]}`))
		case "/v1/voice/generations":
			w.WriteHeader(http.StatusMethodNotAllowed)
		default:
			http.NotFound(w, r)
		}
	}))
	defer mossSrv.Close()

	eps, err := SniffLocal(context.Background(), nil, SniffReq{
		Hosts:   []string{"127.0.0.1"},
		Timeout: 2 * time.Second,
		Ports: []SniffPortSpec{
			{Port: portFromServer(t, cosySrv), Category: CategoryTTS, Protocol: "local_tts", Name: "CosyVoice3"},
			{Port: portFromServer(t, qwenSrv), Category: CategoryTTS, Protocol: "local_qwen3", Name: "Qwen3-TTS"},
			{Port: portFromServer(t, mossSrv), Category: CategoryTTS, Protocol: "local_moss", Name: "OpenMOSS"},
		},
	})
	if err != nil {
		t.Fatalf("SniffLocal failed: %v", err)
	}
	if len(eps) != 3 {
		t.Fatalf("expected 3 TTS endpoints, got %d: %+v", len(eps), eps)
	}

	byName := make(map[string]SniffEndpoint, len(eps))
	for _, ep := range eps {
		byName[ep.Name] = ep
	}

	cosy := byName["CosyVoice3"]
	if !slices.Equal(cosy.Voices, []string{"cosy_zh_f", "cosy_zh_m"}) {
		t.Fatalf("unexpected CosyVoice3 voices: %+v", cosy.Voices)
	}
	if !slices.Contains(cosy.Capabilities, "preset") || !slices.Contains(cosy.Capabilities, "zero_shot") {
		t.Fatalf("expected CosyVoice3 preset+zero_shot capabilities, got %+v", cosy.Capabilities)
	}

	qwen := byName["Qwen3-TTS"]
	if !slices.Equal(qwen.Voices, []string{"Serena", "Vivian", "Uncle_Fu"}) {
		t.Fatalf("unexpected Qwen3-TTS voices: %+v", qwen.Voices)
	}
	if !slices.Contains(qwen.Capabilities, "preset") || !slices.Contains(qwen.Capabilities, "voice_design") {
		t.Fatalf("expected Qwen3-TTS preset+voice_design capabilities, got %+v", qwen.Capabilities)
	}

	moss := byName["OpenMOSS"]
	if !slices.Equal(moss.Voices, []string{"moss_warm_f", "moss_steady_m"}) {
		t.Fatalf("unexpected OpenMOSS voices: %+v", moss.Voices)
	}
	if !slices.Contains(moss.Capabilities, "preset") || !slices.Contains(moss.Capabilities, "voice_design") {
		t.Fatalf("expected OpenMOSS preset+voice_design capabilities, got %+v", moss.Capabilities)
	}
}

func TestSniffLocal_SixSpeechPortsMingVoxCPMVoicebox(t *testing.T) {
	mingSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/voices":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"voices":[{"id":"lingguang"},{"id":"ming_chuan"}]}`))
		case "/v1/voice-design":
			w.WriteHeader(http.StatusMethodNotAllowed)
		default:
			http.NotFound(w, r)
		}
	}))
	defer mingSrv.Close()

	toneSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/voices":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"voices":["voxcpm_warm_female","voxcpm_steady_male"]}`))
		case "/v1/voice-design":
			w.WriteHeader(http.StatusMethodNotAllowed)
		default:
			http.NotFound(w, r)
		}
	}))
	defer toneSrv.Close()

	voiceboxSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/voices":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"voices":["alloy","nova"]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer voiceboxSrv.Close()

	eps, err := SniffLocal(context.Background(), nil, SniffReq{
		Hosts:   []string{"127.0.0.1"},
		Timeout: 2 * time.Second,
		Ports: []SniffPortSpec{
			{Port: portFromServer(t, mingSrv), Category: CategoryTTS, Protocol: "local_ming", Name: "Ming-3.0"},
			{Port: portFromServer(t, toneSrv), Category: CategoryTTS, Protocol: "local_voxcpm", Name: "VoxCPM2"},
			{Port: portFromServer(t, voiceboxSrv), Category: CategoryTTS, Protocol: "openai_tts", Name: "Voicebox"},
		},
	})
	if err != nil {
		t.Fatalf("SniffLocal failed: %v", err)
	}
	if len(eps) != 3 {
		t.Fatalf("expected 3 new speech endpoints, got %d: %+v", len(eps), eps)
	}
	byProto := make(map[string]SniffEndpoint, len(eps))
	for _, ep := range eps {
		byProto[ep.Protocol] = ep
	}
	if !slices.Equal(byProto["local_ming"].Voices, []string{"lingguang", "ming_chuan"}) || !slices.Contains(byProto["local_ming"].Capabilities, "voice_design") {
		t.Fatalf("unexpected Ming-3.0 sniff result: %+v", byProto["local_ming"])
	}
	if !slices.Equal(byProto["local_voxcpm"].Voices, []string{"voxcpm_warm_female", "voxcpm_steady_male"}) || !slices.Contains(byProto["local_voxcpm"].Capabilities, "voice_design") {
		t.Fatalf("unexpected VoxCPM2 sniff result: %+v", byProto["local_voxcpm"])
	}
	if !slices.Equal(byProto["openai_tts"].Voices, []string{"alloy", "nova"}) || !slices.Contains(byProto["openai_tts"].Capabilities, "preset") {
		t.Fatalf("unexpected Voicebox sniff result: %+v", byProto["openai_tts"])
	}
}

func TestSniffLocal_DiscoversLocalOmniPortAndStrataOmniModels(t *testing.T) {
	// :8007-style dedicated local omni server with /v1/models + /v1/realtime WS upgrade hint.
	omniSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"Qwen3-Omni-30B-A3B","modalities":["text","audio"]}]}`))
		case "/v1/realtime":
			w.WriteHeader(http.StatusUpgradeRequired)
		default:
			http.NotFound(w, r)
		}
	}))
	defer omniSrv.Close()

	// :8000-style Strata OpenAI-compatible server hosting both text and Ming-flash-omni-2.0 with audio capability.
	strataOmniSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"Qwen4-35B-A3B"},{"id":"Ming-flash-omni-2.0","capabilities":["audio","text"]}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer strataOmniSrv.Close()

	// Configurable local omni port serving pure /v1/realtime without /v1/models.
	wsOnlyOmniSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/realtime" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		http.NotFound(w, r)
	}))
	defer wsOnlyOmniSrv.Close()

	// :8000-style server with non-omni name advertising audio input modality.
	audioModSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"CustomVoice-14B","input_modalities":["text","audio"]}]}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer audioModSrv.Close()

	eps, err := SniffLocal(context.Background(), nil, SniffReq{
		Hosts:         []string{"127.0.0.1"},
		Timeout:       2 * time.Second,
		LocalOmniPort: portFromServer(t, wsOnlyOmniSrv),
		Ports: []SniffPortSpec{
			{Port: portFromServer(t, omniSrv), Category: CategoryRealtime, Protocol: ProtocolLocalOmni, Name: "LocalOmni"},
			{Port: portFromServer(t, strataOmniSrv), Category: CategoryChat, Protocol: ProtocolStrataLocal, Name: "Strata"},
			{Port: portFromServer(t, audioModSrv), Category: CategoryChat, Protocol: ProtocolStrataLocal, Name: "StrataAudio"},
		},
	})
	if err != nil {
		t.Fatalf("SniffLocal failed: %v", err)
	}

	var (
		gotOmni8007    *SniffEndpoint
		gotStrataChat  *SniffEndpoint
		gotStrataOmni  *SniffEndpoint
		gotWSOnlyOmni  *SniffEndpoint
		gotAudioModRT  *SniffEndpoint
	)
	for i := range eps {
		ep := &eps[i]
		switch {
		case ep.BaseURL == omniSrv.URL && ep.Category == CategoryRealtime:
			gotOmni8007 = ep
		case ep.BaseURL == strataOmniSrv.URL && ep.Category == CategoryChat:
			gotStrataChat = ep
		case ep.BaseURL == strataOmniSrv.URL && ep.Category == CategoryRealtime:
			gotStrataOmni = ep
		case ep.BaseURL == wsOnlyOmniSrv.URL && ep.Category == CategoryRealtime:
			gotWSOnlyOmni = ep
		case ep.BaseURL == audioModSrv.URL && ep.Category == CategoryRealtime:
			gotAudioModRT = ep
		}
	}

	if gotOmni8007 == nil {
		t.Fatalf("expected :8007-style local_omni endpoint to be discovered, got %+v", eps)
	}
	if gotOmni8007.Protocol != ProtocolLocalOmni || gotOmni8007.Transport != "ws_realtime" {
		t.Fatalf("unexpected :8007 omni endpoint: %+v", gotOmni8007)
	}
	if !slices.Equal(gotOmni8007.Models, []string{"Qwen3-Omni-30B-A3B"}) {
		t.Fatalf("unexpected :8007 omni models: %+v", gotOmni8007.Models)
	}
	if !slices.Contains(gotOmni8007.Capabilities, "audio") || !slices.Contains(gotOmni8007.Capabilities, "ws_realtime") {
		t.Fatalf("unexpected :8007 omni capabilities: %+v", gotOmni8007.Capabilities)
	}

	if gotStrataChat == nil || !slices.Contains(gotStrataChat.Models, "Qwen4-35B-A3B") {
		t.Fatalf("expected Strata chat endpoint alongside omni discovery, got %+v", gotStrataChat)
	}
	if gotStrataOmni == nil {
		t.Fatalf("expected :8000-style Strata Ming-flash-omni-2.0 to emit realtime local_omni endpoint, got %+v", eps)
	}
	if gotStrataOmni.Protocol != ProtocolLocalOmni || gotStrataOmni.Transport != "http_audio" {
		t.Fatalf("unexpected Strata omni endpoint: %+v", gotStrataOmni)
	}
	if !slices.Equal(gotStrataOmni.Models, []string{"Ming-flash-omni-2.0"}) {
		t.Fatalf("expected only omni model in realtime endpoint, got %+v", gotStrataOmni.Models)
	}
	if !slices.Contains(gotStrataOmni.Capabilities, "audio") || !slices.Contains(gotStrataOmni.Capabilities, "http_audio") {
		t.Fatalf("unexpected Strata omni capabilities: %+v", gotStrataOmni.Capabilities)
	}

	if gotWSOnlyOmni == nil || gotWSOnlyOmni.Protocol != ProtocolLocalOmni || gotWSOnlyOmni.Transport != "ws_realtime" {
		t.Fatalf("expected configurable LocalOmniPort ws-only endpoint, got %+v", gotWSOnlyOmni)
	}

	if gotAudioModRT == nil || gotAudioModRT.Protocol != ProtocolLocalOmni || !slices.Equal(gotAudioModRT.Models, []string{"CustomVoice-14B"}) {
		t.Fatalf("expected audio-modality model to emit realtime local_omni endpoint, got %+v", gotAudioModRT)
	}
}
