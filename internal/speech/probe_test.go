package speech

import (
	"bufio"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestProbeSpeech_ASRTTSAndRealtime(t *testing.T) {
	// 1. ASR offline probe server
	asrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/transcribe" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"text":""}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer asrSrv.Close()

	secret := []byte("asr-token-xyz")
	ok, _, detail := ProbeSpeech(context.Background(), asrSrv.Client(), CategoryASR, "local_asr", asrSrv.URL, "", AuthSchemeBearer, "Authorization", nil, secret)
	if !ok {
		t.Fatalf("expected ASR probe OK, got detail=%q", detail)
	}
	for i, b := range secret {
		if b != 0 {
			t.Fatalf("secret byte %d not cleared", i)
		}
	}

	// 2. TTS first-chunk probe server
	ttsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/inference_sft" {
			w.WriteHeader(http.StatusOK)
			chunk := make([]byte, 960)
			chunk[0] = 0x10
			_, _ = w.Write(chunk)
			return
		}
		http.NotFound(w, r)
	}))
	defer ttsSrv.Close()

	ok, _, detail = ProbeSpeech(context.Background(), ttsSrv.Client(), CategoryTTS, "local_tts", ttsSrv.URL, "spk_01", AuthSchemeNone, "", nil, nil)
	if !ok {
		t.Fatalf("expected TTS probe OK, got detail=%q", detail)
	}

	// 3. Realtime MOSS WS handshake probe server
	rtSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key"))
		if key == "" {
			http.Error(w, "missing ws key", http.StatusBadRequest)
			return
		}
		hj, okHijack := w.(http.Hijacker)
		if !okHijack {
			http.Error(w, "no hijack", http.StatusInternalServerError)
			return
		}
		conn, rw, err := hj.Hijack()
		if err != nil {
			return
		}
		defer conn.Close()

		sum := sha1.Sum([]byte(key + wsGUID))
		accept := base64.StdEncoding.EncodeToString(sum[:])
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + accept + "\r\n\r\n")
		_ = rw.Flush()

		ws := &wsClient{conn: conn, br: bufio.NewReader(rw)}
		_, payload, rErr := ws.readFrame()
		if rErr != nil {
			return
		}
		var req map[string]any
		if json.Unmarshal(payload, &req) == nil && req["type"] == "attach_session" {
			ack, _ := json.Marshal(map[string]any{"type": "session_attached"})
			// Server-to-client unmasked text frame
			frame := append([]byte{0x81, byte(len(ack))}, ack...)
			_, _ = conn.Write(frame)
		}
	}))
	defer rtSrv.Close()

	rtSecret := []byte("rt-ephemeral-token")
	ok, _, detail = ProbeSpeech(context.Background(), rtSrv.Client(), CategoryRealtime, DriverMOSSLive, rtSrv.URL, "", AuthSchemeBearer, "Authorization", nil, rtSecret)
	if !ok {
		t.Fatalf("expected realtime probe OK, got detail=%q", detail)
	}
	for i, b := range rtSecret {
		if b != 0 {
			t.Fatalf("rtSecret byte %d not cleared", i)
		}
	}
}
