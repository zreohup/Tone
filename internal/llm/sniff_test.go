package llm

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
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
