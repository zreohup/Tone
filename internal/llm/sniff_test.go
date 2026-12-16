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
	for _, expected := range []int{8000, 11434, 8001, 8002, 8003, 8004} {
		if _, ok := byPort[expected]; !ok {
			t.Fatalf("expected default sniff port %d to be configured, got %+v", expected, ports)
		}
	}
	if byPort[8002].Category != CategoryTTS || byPort[8003].Category != CategoryTTS || byPort[8004].Category != CategoryTTS {
		t.Fatalf("expected 8002/8003/8004 to be TTS category: %+v", byPort)
	}
	if byPort[8003].Protocol != "local_qwen3" || byPort[8004].Protocol != "local_moss" {
		t.Fatalf("unexpected protocols for 8003/8004: 8003=%s 8004=%s", byPort[8003].Protocol, byPort[8004].Protocol)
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
