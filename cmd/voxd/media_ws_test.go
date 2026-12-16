package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"vox/internal/llm"
	"vox/internal/seal"
	"vox/internal/speech"
	"vox/internal/store"
)

type wsTestClient struct {
	conn net.Conn
	br   *bufio.Reader
}

func dialTestWS(t *testing.T, httpURL string) *wsTestClient {
	addr := strings.TrimPrefix(httpURL, "http://")
	path := "/"
	if idx := strings.IndexByte(addr, '/'); idx >= 0 {
		path = addr[idx:]
		addr = addr[:idx]
	}
	conn, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		t.Fatalf("dial ws tcp: %v", err)
	}
	keyBytes := make([]byte, 16)
	if _, rErr := rand.Read(keyBytes); rErr != nil {
		_ = conn.Close()
		t.Fatalf("rand ws key: %v", rErr)
	}
	wsKey := base64.StdEncoding.EncodeToString(keyBytes)
	req := "GET " + path + " HTTP/1.1\r\n" +
		"Host: " + addr + "\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Key: " + wsKey + "\r\n" +
		"Sec-WebSocket-Version: 13\r\n\r\n"
	if _, wErr := conn.Write([]byte(req)); wErr != nil {
		_ = conn.Close()
		t.Fatalf("write ws upgrade: %v", wErr)
	}
	br := bufio.NewReader(conn)
	resp, rErr := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if rErr != nil {
		_ = conn.Close()
		t.Fatalf("read ws upgrade response: %v", rErr)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		_ = conn.Close()
		t.Fatalf("expected 101 Switching Protocols, got %d", resp.StatusCode)
	}
	return &wsTestClient{conn: conn, br: br}
}

func (c *wsTestClient) Close() error {
	return c.conn.Close()
}

func (c *wsTestClient) SendFrame(op byte, payload []byte) error {
	var hdr [14]byte
	hdr[0] = 0x80 | (op & 0x0F)
	n := len(payload)
	hlen := 2
	switch {
	case n <= 125:
		hdr[1] = 0x80 | byte(n)
	case n <= 65535:
		hdr[1] = 0x80 | 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(n))
		hlen = 4
	default:
		hdr[1] = 0x80 | 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(n))
		hlen = 10
	}
	mask := [4]byte{0x12, 0x34, 0x56, 0x78}
	copy(hdr[hlen:hlen+4], mask[:])
	hlen += 4
	masked := make([]byte, n)
	for i := 0; i < n; i++ {
		masked[i] = payload[i] ^ mask[i%4]
	}
	if _, err := c.conn.Write(hdr[:hlen]); err != nil {
		return err
	}
	if n > 0 {
		_, err := c.conn.Write(masked)
		return err
	}
	return nil
}

func (c *wsTestClient) SendJSON(v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return c.SendFrame(0x1, raw)
}

func (c *wsTestClient) ReadFrame(timeout time.Duration) (byte, []byte, error) {
	if err := c.conn.SetReadDeadline(time.Now().Add(timeout)); err != nil {
		return 0, nil, err
	}
	hdr := make([]byte, 2)
	if _, err := io.ReadFull(c.br, hdr); err != nil {
		return 0, nil, err
	}
	op := hdr[0] & 0x0F
	length := uint64(hdr[1] & 0x7F)
	switch length {
	case 126:
		ext := make([]byte, 2)
		if _, err := io.ReadFull(c.br, ext); err != nil {
			return 0, nil, err
		}
		length = uint64(binary.BigEndian.Uint16(ext))
	case 127:
		ext := make([]byte, 8)
		if _, err := io.ReadFull(c.br, ext); err != nil {
			return 0, nil, err
		}
		length = binary.BigEndian.Uint64(ext)
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(c.br, payload); err != nil {
		return 0, nil, err
	}
	return op, payload, nil
}

func genSinePCM(sampleRate, numSamples int, freqHz float64, amp float64) []int16 {
	out := make([]int16, numSamples)
	for i := 0; i < numSamples; i++ {
		v := amp * math.Sin(2.0*math.Pi*freqHz*float64(i)/float64(sampleRate))
		out[i] = int16(math.Round(v))
	}
	return out
}

func TestLoopback8kPCMRoundtripAndHangupSummary(t *testing.T) {
	audioDir := t.TempDir()
	sealSecret := bytes.Repeat([]byte{0x42}, 32)
	qimKey := bytes.Repeat([]byte{0x24}, 32)

	srv := newMediaWSServer(mediaWSConfig{
		Edition:     "onprem",
		AudioDir:    audioDir,
		SealSecret:  sealSecret,
		QIMKey:      qimKey,
		TenantTag16: 0x1357,
		Logger:      NewLogger(&bytes.Buffer{}, slog.LevelError),
	})
	ts := httptest.NewServer(srv.LoopbackHandler())
	defer ts.Close()

	callID := "loop_8k_test_1"
	ws := dialTestWS(t, ts.URL+"/?call_id="+callID+"&sample_rate=8000")
	defer func() { _ = ws.Close() }()

	// Expect media.ready, Turn-0 greeting utterance, and offline synthesized binary PCM frames.
	var sawReady, sawGreetingUtter, sawBinaryAudio bool
	var maxAudioAbs int16
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) && (!sawReady || !sawGreetingUtter || !sawBinaryAudio) {
		op, payload, err := ws.ReadFrame(2 * time.Second)
		if err != nil {
			t.Fatalf("read initial loopback frames: %v", err)
		}
		if op == 0x2 {
			sawBinaryAudio = true
			for _, s := range bytesToPCM16(payload) {
				if s < 0 {
					s = -s
				}
				if s > maxAudioAbs {
					maxAudioAbs = s
				}
			}
			continue
		}
		if op == 0x1 {
			var m map[string]any
			if jErr := json.Unmarshal(payload, &m); jErr != nil {
				t.Fatalf("invalid json frame: %v", jErr)
			}
			switch m["type"] {
			case "media.ready":
				sawReady = true
			case "utterance":
				if m["role"] == "ai" && int(m["channel"].(float64)) == 0 && strings.TrimSpace(m["text"].(string)) != "" {
					sawGreetingUtter = true
				}
			}
		}
	}
	if !sawReady || !sawGreetingUtter || !sawBinaryAudio {
		t.Fatalf("missing initial loopback events: ready=%v greeting=%v audio=%v", sawReady, sawGreetingUtter, sawBinaryAudio)
	}
	if maxAudioAbs < 500 {
		t.Fatalf("expected audible offline loopback PCM amplitude >= 500, got %d", maxAudioAbs)
	}

	// Send 1 second of 8kHz PCM16 uplink in 20ms frames (160 samples = 320 bytes).
	uplink := genSinePCM(8000, 8000, 300.0, 4000.0)
	rawUplink := pcm16ToBytes(uplink)
	for off := 0; off < len(rawUplink); off += 320 {
		if err := ws.SendFrame(0x2, rawUplink[off:off+320]); err != nil {
			t.Fatalf("send 8k pcm frame: %v", err)
		}
	}

	// Send caller transcript and verify caller + AI utterance frames.
	if err := ws.SendJSON(map[string]any{
		"type":    "transcript",
		"channel": 1,
		"text":    "我叫张三，电话13800138000，预约明天下午维修",
		"final":   true,
	}); err != nil {
		t.Fatalf("send transcript: %v", err)
	}

	var sawCallerUtter, sawAIReply bool
	deadline = time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) && (!sawCallerUtter || !sawAIReply) {
		op, payload, err := ws.ReadFrame(2 * time.Second)
		if err != nil {
			t.Fatalf("read transcript reply frames: %v", err)
		}
		if op != 0x1 {
			continue
		}
		var m map[string]any
		if json.Unmarshal(payload, &m) != nil {
			continue
		}
		if m["type"] == "utterance" {
			if m["role"] == "caller" && int(m["channel"].(float64)) == 1 {
				sawCallerUtter = true
			}
			if m["role"] == "ai" && int(m["channel"].(float64)) == 0 {
				sawAIReply = true
			}
		}
	}
	if !sawCallerUtter || !sawAIReply {
		t.Fatalf("expected caller and ai utterances, got caller=%v ai=%v", sawCallerUtter, sawAIReply)
	}

	// Send hangup control frame and verify summary with seal_status=="verified" before WS close.
	if err := ws.SendJSON(map[string]any{"type": "hangup"}); err != nil {
		t.Fatalf("send hangup: %v", err)
	}

	var summaryMsg map[string]any
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		op, payload, err := ws.ReadFrame(2 * time.Second)
		if err != nil {
			t.Fatalf("read summary frame: %v", err)
		}
		if op == 0x1 {
			var m map[string]any
			if json.Unmarshal(payload, &m) == nil && m["type"] == "summary" {
				summaryMsg = m
				break
			}
		}
	}
	if summaryMsg == nil {
		t.Fatalf("did not receive summary frame before close")
	}
	if summaryMsg["call_id"] != callID {
		t.Fatalf("expected call_id=%s, got %v", callID, summaryMsg["call_id"])
	}
	if summaryMsg["seal_status"] != "verified" {
		t.Fatalf("expected seal_status=verified, got %v", summaryMsg["seal_status"])
	}
	fields, _ := summaryMsg["fields"].(map[string]any)
	if len(fields) == 0 {
		t.Fatalf("expected non-empty extracted fields in summary, got %v", summaryMsg["fields"])
	}

	// Independently verify sealed stereo WAV on disk via seal.VerifyWAV.
	wavPath := filepath.Join(audioDir, sanitizeCode(callID)+".wav")
	sealPath := filepath.Join(audioDir, sanitizeCode(callID)+".seal.json")
	wavBytes, err := os.ReadFile(wavPath)
	if err != nil {
		t.Fatalf("read wav file: %v", err)
	}
	sealBytes, err := os.ReadFile(sealPath)
	if err != nil {
		t.Fatalf("read seal file: %v", err)
	}
	var env seal.Envelope
	if err := json.Unmarshal(sealBytes, &env); err != nil {
		t.Fatalf("unmarshal seal envelope: %v", err)
	}
	if err := seal.VerifyWAV(sealSecret, wavBytes, env); err != nil {
		t.Fatalf("VerifyWAV failed: %v", err)
	}
}

func TestLoopback16kDownsampleNoDoubleUpsample(t *testing.T) {
	audioDir := t.TempDir()
	sealSecret := bytes.Repeat([]byte{0x55}, 32)

	srv := newMediaWSServer(mediaWSConfig{
		Edition:    "onprem",
		AudioDir:   audioDir,
		SealSecret: sealSecret,
		Logger:     NewLogger(&bytes.Buffer{}, slog.LevelError),
	})
	ts := httptest.NewServer(srv.LoopbackHandler())
	defer ts.Close()

	callID := "loop_16k_test_1"
	ws := dialTestWS(t, ts.URL+"/?call_id="+callID+"&sample_rate=16000")
	defer func() { _ = ws.Close() }()

	// Wait for media.ready.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		op, payload, err := ws.ReadFrame(2 * time.Second)
		if err != nil {
			t.Fatalf("read ready: %v", err)
		}
		if op == 0x1 {
			var m map[string]any
			if json.Unmarshal(payload, &m) == nil && m["type"] == "media.ready" {
				break
			}
		}
	}

	// Send exactly 1.0 second of 16kHz PCM16 audio (16000 samples = 32000 bytes).
	// If correctly downsampled 2:1, right channel gets 8000 samples (1.0s at 8kHz), NOT 16000 (2.0s).
	pcm16k := genSinePCM(16000, 16000, 400.0, 3000.0)
	raw16 := pcm16ToBytes(pcm16k)
	for off := 0; off < len(raw16); off += 640 {
		if err := ws.SendFrame(0x2, raw16[off:off+640]); err != nil {
			t.Fatalf("send 16k pcm frame: %v", err)
		}
	}

	if err := ws.SendJSON(map[string]any{"type": "hangup"}); err != nil {
		t.Fatalf("send hangup: %v", err)
	}

	var gotSummary bool
	deadline = time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		op, payload, err := ws.ReadFrame(2 * time.Second)
		if err != nil {
			t.Fatalf("read summary: %v", err)
		}
		if op == 0x1 {
			var m map[string]any
			if json.Unmarshal(payload, &m) == nil && m["type"] == "summary" {
				if m["seal_status"] != "verified" {
					t.Fatalf("expected verified seal_status, got %v", m["seal_status"])
				}
				gotSummary = true
				break
			}
		}
	}
	if !gotSummary {
		t.Fatalf("expected summary frame after hangup")
	}

	wavBytes, err := os.ReadFile(filepath.Join(audioDir, sanitizeCode(callID)+".wav"))
	if err != nil {
		t.Fatalf("read wav: %v", err)
	}
	pcmStereo, err := seal.ParseStereoWAV(wavBytes)
	if err != nil {
		t.Fatalf("parse stereo wav: %v", err)
	}
	totalSamples := len(pcmStereo) / seal.BytesPerFrameSample
	// 1.0s at 8kHz = 8000 samples (must NOT be 16000 samples from un-downsampled 16kHz).
	if totalSamples != 8000 {
		t.Fatalf("expected 8000 stereo samples (1.0s @ 8kHz) after 16k->8k downsample, got %d", totalSamples)
	}
}

type fakeBargeDriver struct {
	canceled atomic.Int64
}

func (d *fakeBargeDriver) Kind() string { return speech.DriverLocalCascade }

func (d *fakeBargeDriver) Dial(_ context.Context, _ speech.LiveConfig) (speech.LiveSession, error) {
	return &fakeBargeSession{
		canceled: &d.canceled,
		events:   make(chan speech.LiveEvent, 32),
	}, nil
}

type fakeBargeSession struct {
	canceled *atomic.Int64
	events   chan speech.LiveEvent
	closed   atomic.Bool
}

func (s *fakeBargeSession) Kind() string                                     { return speech.DriverLocalCascade }
func (s *fakeBargeSession) SendPCM16k(_ []int16) error                       { return nil }
func (s *fakeBargeSession) SendPlaybackReceipt(_ speech.PlaybackReceipt) error { return nil }
func (s *fakeBargeSession) InjectMemory(_ []speech.MemoryTurn) error         { return nil }
func (s *fakeBargeSession) InjectToolResult(_, _ string, _ bool) error       { return nil }
func (s *fakeBargeSession) Events() <-chan speech.LiveEvent                  { return s.events }
func (s *fakeBargeSession) SpeakSoothing(text string) error {
	if s.closed.Load() {
		return speech.ErrSessionClosed
	}
	s.events <- speech.LiveEvent{
		Kind:    speech.LiveEventAudio,
		PCM8k:   genSinePCM(8000, 8000, 440.0, 3000.0),
		RunID:   "r1",
		TurnID:  "t1",
		ChunkID: "c1",
	}
	s.events <- speech.LiveEvent{
		Kind:    speech.LiveEventTranscript,
		Channel: 0,
		Text:    text,
		Final:   true,
	}
	return nil
}
func (s *fakeBargeSession) CancelResponse(_, _ string, _ int64) error {
	s.canceled.Add(1)
	return nil
}
func (s *fakeBargeSession) Close() error {
	if s.closed.CompareAndSwap(false, true) {
		close(s.events)
	}
	return nil
}

func TestLoopbackBargeInFlushesPacerAndCancels(t *testing.T) {
	drv := &fakeBargeDriver{}
	lr := speech.NewLiveRouter("onprem")
	lr.Register(drv)

	srv := newMediaWSServer(mediaWSConfig{
		Edition:    "onprem",
		LiveRouter: lr,
		Logger:     NewLogger(&bytes.Buffer{}, slog.LevelError),
	})
	ts := httptest.NewServer(srv.LoopbackHandler())
	defer ts.Close()

	ws := dialTestWS(t, ts.URL+"/?call_id=loop_barge_1&sample_rate=8000")
	defer func() { _ = ws.Close() }()

	// Wait until at least one binary audio frame is emitted so pacer is actively playing.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		op, _, err := ws.ReadFrame(2 * time.Second)
		if err != nil {
			t.Fatalf("read before barge_in: %v", err)
		}
		if op == 0x2 {
			break
		}
	}

	if err := ws.SendJSON(map[string]any{"type": "barge_in"}); err != nil {
		t.Fatalf("send barge_in: %v", err)
	}

	var gotAck bool
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		op, payload, err := ws.ReadFrame(2 * time.Second)
		if err != nil {
			t.Fatalf("read barge_in ack: %v", err)
		}
		if op == 0x1 {
			var m map[string]any
			if json.Unmarshal(payload, &m) == nil && m["type"] == "barge_in" {
				gotAck = true
				break
			}
		}
	}
	if !gotAck {
		t.Fatalf("expected barge_in ack frame")
	}
	if drv.canceled.Load() < 1 {
		t.Fatalf("expected active LiveSession.CancelResponse to be invoked on barge_in")
	}
}

func TestExtractRightChannelDualFormSchemaSpec(t *testing.T) {
	srv := newMediaWSServer(mediaWSConfig{
		Edition: "onprem",
		Logger:  NewLogger(&bytes.Buffer{}, slog.LevelError),
	})
	rightUtters := []store.Utterance{
		{Seq: 2, Channel: 1, Text: "我叫李四，电话13912345678，需要报修空调故障"},
	}
	validSeq := map[int]string{2: rightUtters[0].Text}

	arraySpec := json.RawMessage(`[
		{"key":"caller_name","label":"姓名","data_type":"text","required":true},
		{"key":"phone","label":"电话","data_type":"text","required":true},
		{"key":"intent_type","label":"类型","type":"enum","options":["咨询","报修","投诉"]}
	]`)
	objectSpec := json.RawMessage(`{"fields":[
		{"key":"caller_name","label":"姓名","data_type":"text","required":true},
		{"key":"phone","label":"电话","data_type":"text","required":true},
		{"key":"intent_type","label":"类型","type":"enum","options":["咨询","报修","投诉"]}
	]}`)

	for name, spec := range map[string]json.RawMessage{
		"array_form":  arraySpec,
		"object_form": objectSpec,
	} {
		t.Run(name, func(t *testing.T) {
			raw, evs := srv.extractRightChannelRecord(context.Background(), "local", spec, rightUtters, validSeq)
			if len(raw) == 0 || len(evs) != 3 {
				t.Fatalf("expected 3 extracted fields and evidence, got raw=%s evs=%d", string(raw), len(evs))
			}
			var got map[string]any
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Fatalf("unmarshal extracted: %v", err)
			}
			if got["caller_name"] != "李四" || got["phone"] != "13912345678" || got["intent_type"] != "报修" {
				t.Fatalf("unexpected extracted values: %+v", got)
			}
		})
	}
}

type lockedLLMCredResolver struct{}

func (lockedLLMCredResolver) ResolveProviderCreds(_ context.Context, _, _, _ string) ([]llm.CredEntry, bool, error) {
	return nil, false, nil
}

type sentinelLLMSource struct {
	called atomic.Int64
}

func (s *sentinelLLMSource) Routes(context.Context) ([]llm.RouteMeta, error) {
	s.called.Add(1)
	return []llm.RouteMeta{{Provider: "sentinel", Model: "sentinel"}}, nil
}

func (s *sentinelLLMSource) Stream(_ context.Context, _ llm.TurnReq, onDelta func(string) error) (llm.TurnResult, error) {
	s.called.Add(1)
	_ = onDelta("should-not-be-called")
	return llm.TurnResult{}, nil
}

func (s *sentinelLLMSource) Close() error { return nil }

type lockedSpeechCredResolver struct{}

func (lockedSpeechCredResolver) ResolveSpeechCreds(_ context.Context, _, _, _ string) ([]speech.SpeechCred, bool, error) {
	return nil, false, nil
}

func TestTenantSpeechAndLLMRoutersRespectNoGlobalFallback(t *testing.T) {
	sentinel := &sentinelLLMSource{}
	llmRouter := llm.NewTenantRouter(llm.TenantRouterConfig{
		Edition:  "cloud",
		Resolver: lockedLLMCredResolver{},
		Fallback: sentinel,
	})
	speechRouter := speech.NewTenantSpeechRouter(
		"onprem",
		lockedSpeechCredResolver{},
		nil,
		nil,
		speech.NewAsrServeClient("http://127.0.0.1:19991", ""),
		speech.NewCosyVoiceClient("http://127.0.0.1:19992"),
	)

	srv := newMediaWSServer(mediaWSConfig{
		Edition:      "onprem",
		LLMRouter:    llmRouter,
		SpeechRouter: speechRouter,
		Logger:       NewLogger(&bytes.Buffer{}, slog.LevelError),
	})

	// 1. LLMRouter must return ErrNoCredsConfigured without calling global fallback.
	respFn := srv.defaultCascadeResponder("t_locked", callSpeechProfile{})
	_, err := respFn(context.Background(), "你好")
	if !errors.Is(err, llm.ErrNoCredsConfigured) {
		t.Fatalf("expected llm.ErrNoCredsConfigured, got %v", err)
	}
	if sentinel.called.Load() != 0 {
		t.Fatalf("global fallback LLM must not be called when allow_global_fallback=false")
	}

	// 2. SpeechRouter must not silently fall back to global ASR/TTS when allow_global_fallback=false.
	if _, asrErr := speechRouter.ResolveASR(context.Background(), "t_locked", ""); !errors.Is(asrErr, speech.ErrNoSpeechCreds) {
		t.Fatalf("expected speech.ErrNoSpeechCreds for ASR, got %v", asrErr)
	}
	if _, ttsErr := speechRouter.ResolveTTS(context.Background(), "t_locked", ""); !errors.Is(ttsErr, speech.ErrNoSpeechCreds) {
		t.Fatalf("expected speech.ErrNoSpeechCreds for TTS, got %v", ttsErr)
	}
}
