package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"tone/internal/llm"
	"tone/internal/outbox"
	"tone/internal/seal"
	"tone/internal/speech"
	"tone/internal/store"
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

func TestCallContextRenderingKnownVsUnknown(t *testing.T) {
	t.Run("known_caller_with_callback_reason", func(t *testing.T) {
		meta := mediaSessionMeta{
			Direction: "outbound",
			Caller:    "02188880000",
			Callee:    "13800138000",
			EntryID:   "ent_known_1",
			BatchID:   "bat_001",
		}
		ent := &store.Entry{
			ID:       "ent_known_1",
			Name:     "张先生",
			Phone:    "13800138000",
			Tags:     "VIP,重点客户",
			Attrs:    json.RawMessage(`{"note":"偏好下午沟通"}`),
			Timezone: "Asia/Shanghai",
		}
		callMeta := json.RawMessage(`{
			"batch_id": "bat_001",
			"variables": {
				"callback_reason": "核实周四下午设备巡检时间",
				"order_no": "ORD-2026-88"
			}
		}`)
		brief := &store.Brief{
			LatestNote: "上周已确认初步方案",
		}

		cc := buildCallContext(meta, ent, callMeta, brief)
		sp := callSpeechProfile{
			Greeting:     "{{name}}，您好！本次致电是为了{{callback_reason}}。",
			SystemPrompt: "你是客服专员，正在联系{{customer_name}}处理{{callback_reason}}（单号{{order_no}}）。",
			Objective:    "确认巡检时间",
		}
		applyCallContext(&sp, cc)
		sysPrompt := composeCallSystemPrompt(sp)

		if !strings.Contains(sp.Greeting, "张先生") || !strings.Contains(sp.Greeting, "核实周四下午设备巡检时间") {
			t.Fatalf("expected personalized greeting, got %q", sp.Greeting)
		}
		if strings.Contains(sp.Greeting, "{{") || strings.Contains(sp.Greeting, "}}") {
			t.Fatalf("greeting leaked raw template braces: %q", sp.Greeting)
		}
		for _, want := range []string{"张先生", "核实周四下午设备巡检时间", "ORD-2026-88", "上周已确认初步方案", "偏好下午沟通", "当通客户与任务背景"} {
			if !strings.Contains(sysPrompt, want) {
				t.Fatalf("expected system prompt to contain %q, got:\n%s", want, sysPrompt)
			}
		}
		if strings.Contains(sysPrompt, "{{") || strings.Contains(sysPrompt, "}}") {
			t.Fatalf("system prompt leaked raw template braces:\n%s", sysPrompt)
		}
	})

	t.Run("unknown_caller_temp_name_never_leaks", func(t *testing.T) {
		for _, tempName := range []string{"来电客户-1234", "外呼客户-5678", "13800131234", ""} {
			meta := mediaSessionMeta{
				Direction: "inbound",
				Caller:    "13800131234",
				Callee:    "02188880000",
			}
			ent := &store.Entry{
				ID:    "ent_temp_1",
				Name:  tempName,
				Phone: "13800131234",
			}
			cc := buildCallContext(meta, ent, nil, nil)
			sp := callSpeechProfile{
				Greeting:     "{{name}}，您好！请问有什么可以帮您？",
				SystemPrompt: "礼貌接待{{customer_name}}并了解诉求{{callback_reason}}。",
			}
			applyCallContext(&sp, cc)
			sysPrompt := composeCallSystemPrompt(sp)

			if !strings.HasPrefix(sp.Greeting, "您好！") {
				t.Fatalf("tempName=%q expected natural greeting starting with 您好！, got %q", tempName, sp.Greeting)
			}
			for _, forbidden := range []string{"来电客户-1234", "外呼客户-5678", "{{", "}}"} {
				if strings.Contains(sp.Greeting, forbidden) {
					t.Fatalf("tempName=%q greeting leaked %q: %q", tempName, forbidden, sp.Greeting)
				}
				if strings.Contains(sysPrompt, forbidden) {
					t.Fatalf("tempName=%q system prompt leaked %q:\n%s", tempName, forbidden, sysPrompt)
				}
			}
		}
	})
}

type steerTestSession struct {
	mu       sync.Mutex
	injected []speech.MemoryTurn
	spoken   []string
	events   chan speech.LiveEvent
	closed   atomic.Bool
}

func newSteerTestSession() *steerTestSession {
	return &steerTestSession{events: make(chan speech.LiveEvent, 8)}
}

func (s *steerTestSession) Kind() string                                     { return speech.DriverLocalCascade }
func (s *steerTestSession) SendPCM16k(_ []int16) error                       { return nil }
func (s *steerTestSession) SendPlaybackReceipt(_ speech.PlaybackReceipt) error { return nil }
func (s *steerTestSession) CancelResponse(_, _ string, _ int64) error        { return nil }
func (s *steerTestSession) InjectToolResult(_, _ string, _ bool) error       { return nil }
func (s *steerTestSession) Events() <-chan speech.LiveEvent                  { return s.events }
func (s *steerTestSession) InjectMemory(turns []speech.MemoryTurn) error {
	s.mu.Lock()
	s.injected = append(s.injected, turns...)
	s.mu.Unlock()
	return nil
}
func (s *steerTestSession) SpeakSoothing(text string) error {
	s.mu.Lock()
	s.spoken = append(s.spoken, text)
	s.mu.Unlock()
	return nil
}
func (s *steerTestSession) Close() error {
	if s.closed.CompareAndSwap(false, true) {
		close(s.events)
	}
	return nil
}

func TestSteerCallAndHasActiveCall(t *testing.T) {
	srv := newMediaWSServer(mediaWSConfig{
		Edition: "onprem",
		Logger:  NewLogger(&bytes.Buffer{}, slog.LevelError),
	})
	sess := newSteerTestSession()
	var (
		memMu     sync.Mutex
		warmMem   []speech.MemoryTurn
		lastNear  atomic.Int64
	)
	handle := &liveCallHandle{
		tenantID:   "tenant_a",
		callID:     "ext_call_steer_1",
		dbCallID:   "db_call_steer_1",
		sess:       sess,
		lastNearAt: &lastNear,
		appendMem: func(role, text string) {
			memMu.Lock()
			warmMem = append(warmMem, speech.MemoryTurn{Role: role, Text: text})
			memMu.Unlock()
		},
	}
	srv.activeLive.Store(handle.callID, handle)
	srv.activeLive.Store(handle.dbCallID, handle)

	if !srv.HasActiveCall("tenant_a", "ext_call_steer_1") {
		t.Fatalf("expected HasActiveCall true for callID")
	}
	if !srv.HasActiveCall("tenant_a", "db_call_steer_1") {
		t.Fatalf("expected HasActiveCall true for dbCallID")
	}
	if srv.HasActiveCall("tenant_b", "ext_call_steer_1") {
		t.Fatalf("expected HasActiveCall false for cross-tenant lookup")
	}
	if srv.HasActiveCall("tenant_a", "missing_call") {
		t.Fatalf("expected HasActiveCall false for missing call")
	}

	// Cross-tenant steer must be rejected.
	if err := srv.SteerCall(context.Background(), "tenant_b", "ext_call_steer_1", "越权指令", false); err == nil {
		t.Fatalf("expected cross-tenant SteerCall to fail")
	}
	// Next-turn memory injection (speakNow=false).
	if err := srv.SteerCall(context.Background(), "tenant_a", "ext_call_steer_1", "请优先确认客户可接听时间", false); err != nil {
		t.Fatalf("SteerCall(speakNow=false) failed: %v", err)
	}
	sess.mu.Lock()
	if len(sess.injected) != 1 || sess.injected[0].Role != "system" || !strings.Contains(sess.injected[0].Text, "请优先确认客户可接听时间") {
		t.Fatalf("unexpected injected memory: %+v", sess.injected)
	}
	if len(sess.spoken) != 0 {
		t.Fatalf("expected no immediate speech when speakNow=false, got %+v", sess.spoken)
	}
	sess.mu.Unlock()

	// Immediate speech injection in silence window (speakNow=true) addressed by dbCallID.
	if err := srv.SteerCall(context.Background(), "tenant_a", "db_call_steer_1", "好的，我马上为您登记明天上午回访", true); err != nil {
		t.Fatalf("SteerCall(speakNow=true) failed: %v", err)
	}
	sess.mu.Lock()
	if len(sess.spoken) != 1 || sess.spoken[0] != "好的，我马上为您登记明天上午回访" {
		t.Fatalf("unexpected spoken prompts: %+v", sess.spoken)
	}
	sess.mu.Unlock()

	memMu.Lock()
	if len(warmMem) != 2 {
		t.Fatalf("expected 2 warm memory turns recorded, got %d", len(warmMem))
	}
	memMu.Unlock()

	// After DisconnectAI, both keys are inactive and SteerCall fails.
	if err := srv.DisconnectAI("ext_call_steer_1"); err != nil {
		t.Fatalf("DisconnectAI: %v", err)
	}
	if srv.HasActiveCall("tenant_a", "ext_call_steer_1") || srv.HasActiveCall("tenant_a", "db_call_steer_1") {
		t.Fatalf("expected HasActiveCall false after DisconnectAI")
	}
	if err := srv.SteerCall(context.Background(), "tenant_a", "db_call_steer_1", "断开后测试", false); err == nil {
		t.Fatalf("expected SteerCall to fail after DisconnectAI")
	}
}

func TestExtractCustomerNameFromEvidence(t *testing.T) {
	if got := extractCustomerNameFromEvidence(map[string]any{"customer_name": "周女士"}, nil); got != "周女士" {
		t.Fatalf("expected 周女士, got %q", got)
	}
	if got := extractCustomerNameFromEvidence(map[string]any{"姓名": "陈先生"}, nil); got != "陈先生" {
		t.Fatalf("expected 陈先生, got %q", got)
	}
	if got := extractCustomerNameFromEvidence(map[string]any{"name": "来电客户-1234"}, []store.Utterance{
		{Seq: 1, Channel: 1, Text: "你好，我叫李明，想咨询设备维护"},
	}); got != "李明" {
		t.Fatalf("expected 李明 from right-channel utterance fallback, got %q", got)
	}
}

func TestFinalizeCallAndExtractEnrichmentPG(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("TONE_TEST_PG_DSN"))
	if dsn == "" {
		t.Skip("TONE_TEST_PG_DSN is not set; skipping PG finalize enrichment test")
	}
	ctx := context.Background()
	adminPool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("open admin pool: %v", err)
	}
	t.Cleanup(func() { adminPool.Close() })

	if err := store.Migrate(ctx, adminPool); err != nil {
		t.Fatalf("store.Migrate: %v", err)
	}
	const roleName = "tone_media_test_app"
	const rolePass = "tone_media_test_secret_2026"
	if err := store.EnsureAppRole(ctx, adminPool, roleName, rolePass); err != nil {
		t.Fatalf("store.EnsureAppRole: %v", err)
	}
	appCfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	appCfg.ConnConfig.User = roleName
	appCfg.ConnConfig.Password = rolePass
	appPool, err := pgxpool.NewWithConfig(ctx, appCfg)
	if err != nil {
		t.Fatalf("open app pool: %v", err)
	}
	t.Cleanup(func() { appPool.Close() })

	pg, err := store.New(appPool)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}

	tid := "t_media_" + store.NewUUIDv7()[24:]
	if _, err := pg.UpsertTenant(ctx, store.Tenant{
		TenantID: tid,
		Name:     "Media Test Org",
		Edition:  "onprem",
		Status:   "active",
		GroupID:  "grp_media_1",
	}); err != nil {
		t.Fatalf("UpsertTenant: %v", err)
	}

	srv := newMediaWSServer(mediaWSConfig{
		Edition:        "onprem",
		PGStore:        pg,
		DefaultGroupID: "grp_media_1",
		Logger:         NewLogger(&bytes.Buffer{}, slog.LevelError),
	})

	// Case 1: Stranger inbound call -> temp name upgraded to 李明, spoken callback scheduled, call_completed enqueued.
	entTemp, _, err := pg.EnsureEntryByPhone(ctx, tid, "13900006789", "来电客户")
	if err != nil {
		t.Fatalf("EnsureEntryByPhone: %v", err)
	}
	if !strings.HasPrefix(entTemp.Name, "来电客户-") {
		t.Fatalf("expected temp name, got %q", entTemp.Name)
	}
	now := time.Now().UTC()
	call1, err := pg.UpsertCallTrack(ctx, tid, store.Call{
		Direction: "inbound",
		EntryID:   entTemp.ID,
		Caller:    "13900006789",
		Callee:    "02188880000",
		Status:    "active",
		StartedAt: &now,
	})
	if err != nil {
		t.Fatalf("UpsertCallTrack: %v", err)
	}
	utters1 := []store.Utterance{
		{TenantID: tid, CallID: call1.ID, Seq: 1, Channel: 0, Text: "您好，请问有什么可以帮您？"},
		{TenantID: tid, CallID: call1.ID, Seq: 2, Channel: 1, Text: "我叫李明，我现在在开会，明天上午十点再打给我"},
	}
	srv.finalizeCallAndExtract(ctx, srv.cfg.Logger, tid, call1.ID, entTemp.ID, mediaSessionMeta{
		Direction: "inbound",
		Caller:    "13900006789",
		Callee:    "02188880000",
	}, callSpeechProfile{
		AutoExtract: true,
		GroupID:     "grp_media_1",
		Timezone:    "Asia/Shanghai",
		Context:     speech.CallContext{Direction: "inbound", CustomerID: entTemp.ID, Phone: "13900006789"},
	}, utters1, callFinalizeMeta{
		DurationSec: 42,
		Resolution:  "ai_auto",
		AITurns:     1,
		CustTurns:   1,
	})

	entries, err := pg.FindEntries(ctx, tid, store.EntryQuery{Query: "13900006789", Limit: 5})
	if err != nil || len(entries) == 0 {
		t.Fatalf("FindEntries: err=%v len=%d", err, len(entries))
	}
	if entries[0].Name != "李明" {
		t.Fatalf("expected temp entry name upgraded to 李明, got %q", entries[0].Name)
	}

	briefs, err := pg.ListBriefsFiltered(ctx, tid, store.BriefFilter{CallID: call1.ID, Limit: 5})
	if err != nil || len(briefs) == 0 {
		t.Fatalf("ListBriefsFiltered: err=%v len=%d", err, len(briefs))
	}
	if briefs[0].Status != "scheduled" || !briefs[0].AutoCallback || briefs[0].RemindAt == nil {
		t.Fatalf("expected scheduled auto_callback brief, got status=%q auto=%v remind=%v", briefs[0].Status, briefs[0].AutoCallback, briefs[0].RemindAt)
	}
	if !strings.Contains(briefs[0].LatestNote, "明天上午十点") {
		t.Fatalf("expected callback reason in brief latest_note, got %q", briefs[0].LatestNote)
	}

	outboxItems, err := pg.ClaimOutbox(ctx, tid, 10, 30*time.Second)
	if err != nil {
		t.Fatalf("ClaimOutbox: %v", err)
	}
	var foundCompleted bool
	for _, item := range outboxItems {
		if item.Topic == outbox.TopicCallCompleted {
			var ev outbox.CallCompletedEvent
			if uErr := json.Unmarshal(item.Payload, &ev); uErr != nil {
				t.Fatalf("unmarshal CallCompletedEvent: %v", uErr)
			}
			if ev.CallID == call1.ID && ev.EntryID == entTemp.ID && ev.BriefID == briefs[0].ID &&
				ev.CustomerName == "李明" && ev.AutoScheduledAt != "" && strings.Contains(ev.Transcript, "我叫李明") {
				foundCompleted = true
			}
		}
	}
	if !foundCompleted {
		t.Fatalf("expected call_completed outbox event with full structured fields, got %d items", len(outboxItems))
	}

	// Case 2: Human-entered name must NOT be overwritten.
	entHuman, err := pg.UpsertEntry(ctx, tid, store.Entry{
		ID:    "ent_human_" + store.NewUUIDv7()[24:],
		Name:  "王总",
		Phone: "13900009999",
	})
	if err != nil {
		t.Fatalf("UpsertEntry human: %v", err)
	}
	call2, err := pg.UpsertCallTrack(ctx, tid, store.Call{
		Direction: "inbound",
		EntryID:   entHuman.ID,
		Caller:    "13900009999",
		Callee:    "02188880000",
		Status:    "active",
		StartedAt: &now,
	})
	if err != nil {
		t.Fatalf("UpsertCallTrack 2: %v", err)
	}
	srv.finalizeCallAndExtract(ctx, srv.cfg.Logger, tid, call2.ID, entHuman.ID, mediaSessionMeta{
		Direction: "inbound",
		Caller:    "13900009999",
		Callee:    "02188880000",
	}, callSpeechProfile{
		AutoExtract: true,
		GroupID:     "grp_media_1",
		Context:     speech.CallContext{Direction: "inbound", CustomerID: entHuman.ID, CustomerName: "王总", Phone: "13900009999"},
	}, []store.Utterance{
		{TenantID: tid, CallID: call2.ID, Seq: 1, Channel: 1, Text: "我叫李明，请转告王总"},
	}, callFinalizeMeta{
		DurationSec: 15,
		Resolution:  "ai_auto",
		CustTurns:   1,
	})
	entries2, err := pg.FindEntries(ctx, tid, store.EntryQuery{Query: "13900009999", Limit: 5})
	if err != nil || len(entries2) == 0 {
		t.Fatalf("FindEntries 2: err=%v len=%d", err, len(entries2))
	}
	if entries2[0].Name != "王总" {
		t.Fatalf("human-entered name must not be overwritten; expected 王总, got %q", entries2[0].Name)
	}
}

func TestResolveSwitchUUIDDualIDAndTenantIsolation(t *testing.T) {
	srv := newMediaWSServer(mediaWSConfig{
		Edition: "onprem",
		Logger:  NewLogger(&bytes.Buffer{}, slog.LevelError),
	})
	tidA := "t_sw_a_" + store.NewUUIDv7()[24:]
	tidB := "t_sw_b_" + store.NewUUIDv7()[24:]
	fsUUIDv4 := "550e8400-e29b-41d4-a716-" + store.NewUUIDv7()[24:]
	dbUUIDv7 := store.NewUUIDv7()

	handle := &liveCallHandle{
		tenantID: tidA,
		callID:   fsUUIDv4,
		dbCallID: dbUUIDv7,
	}
	srv.activeLive.Store(fsUUIDv4, handle)
	srv.activeLive.Store(dbUUIDv7, handle)

	if got, ok := srv.ResolveSwitchUUID(tidA, dbUUIDv7); !ok || got != fsUUIDv4 {
		t.Fatalf("ResolveSwitchUUID(dbUUIDv7) = (%q, %v), want (%q, true)", got, ok, fsUUIDv4)
	}
	if got, ok := srv.ResolveSwitchUUID(tidA, fsUUIDv4); !ok || got != fsUUIDv4 {
		t.Fatalf("ResolveSwitchUUID(fsUUIDv4) = (%q, %v), want (%q, true)", got, ok, fsUUIDv4)
	}
	if got, ok := srv.ResolveSwitchUUID(tidB, dbUUIDv7); ok || got != "" {
		t.Fatalf("cross-tenant ResolveSwitchUUID(dbUUIDv7) = (%q, %v), want (\"\", false)", got, ok)
	}
	if got, ok := srv.ResolveSwitchUUID(tidB, fsUUIDv4); ok || got != "" {
		t.Fatalf("cross-tenant ResolveSwitchUUID(fsUUIDv4) = (%q, %v), want (\"\", false)", got, ok)
	}
	if got, ok := srv.ResolveSwitchUUID(tidA, "missing-"+store.NewUUIDv7()[24:]); ok || got != "" {
		t.Fatalf("missing ResolveSwitchUUID = (%q, %v), want (\"\", false)", got, ok)
	}

	// Verify range fallback when only the switch UUID key is indexed.
	fsUUIDv4Only := "660e8400-e29b-41d4-a716-" + store.NewUUIDv7()[24:]
	dbUUIDv7Only := store.NewUUIDv7()
	srv.activeLive.Store(fsUUIDv4Only, &liveCallHandle{
		tenantID: tidA,
		callID:   fsUUIDv4Only,
		dbCallID: dbUUIDv7Only,
	})
	if got, ok := srv.ResolveSwitchUUID(tidA, dbUUIDv7Only); !ok || got != fsUUIDv4Only {
		t.Fatalf("ResolveSwitchUUID fallback(dbUUIDv7Only) = (%q, %v), want (%q, true)", got, ok, fsUUIDv4Only)
	}
	if !srv.HasActiveCall(tidA, dbUUIDv7Only) {
		t.Fatalf("expected HasActiveCall true via dbCallID fallback")
	}

	// Disconnect by DB UUIDv7 must clear both IDs.
	if err := srv.DisconnectAI(dbUUIDv7); err != nil {
		t.Fatalf("DisconnectAI(dbUUIDv7): %v", err)
	}
	if got, ok := srv.ResolveSwitchUUID(tidA, dbUUIDv7); ok || got != "" {
		t.Fatalf("expected ResolveSwitchUUID false after DisconnectAI, got (%q, %v)", got, ok)
	}
	if got, ok := srv.ResolveSwitchUUID(tidA, fsUUIDv4); ok || got != "" {
		t.Fatalf("expected ResolveSwitchUUID(fsUUIDv4) false after DisconnectAI, got (%q, %v)", got, ok)
	}
}

type cascadeRecordLLM struct {
	mu      sync.Mutex
	reqs    [][]llm.Message
	replies []string
}

func (r *cascadeRecordLLM) Stream(_ context.Context, req llm.TurnReq, onDelta func(chunk string) error) (llm.TurnResult, error) {
	r.mu.Lock()
	cp := make([]llm.Message, len(req.Messages))
	copy(cp, req.Messages)
	r.reqs = append(r.reqs, cp)
	idx := len(r.reqs) - 1
	reply := "收到。"
	if idx < len(r.replies) {
		reply = r.replies[idx]
	}
	r.mu.Unlock()
	if err := onDelta(reply); err != nil {
		return llm.TurnResult{}, err
	}
	return llm.TurnResult{Text: reply}, nil
}

func (r *cascadeRecordLLM) Routes(_ context.Context) ([]llm.RouteMeta, error) { return nil, nil }
func (r *cascadeRecordLLM) Close() error                                     { return nil }

func TestCascadeResponderMultiTurnAndSteerDirective(t *testing.T) {
	tid := "t_cas_" + store.NewUUIDv7()[24:]
	fsUUIDv4 := "770e8400-e29b-41d4-a716-" + store.NewUUIDv7()[24:]
	dbUUIDv7 := store.NewUUIDv7()

	// Part 1: Verify deduplication when context turns already end with the same user transcript.
	dedupLLM := &cascadeRecordLLM{replies: []string{"好的，已为您确认。"}}
	dedupSrv := newMediaWSServer(mediaWSConfig{
		Edition: "onprem",
		LLM:     dedupLLM,
		Logger:  NewLogger(&bytes.Buffer{}, slog.LevelError),
	})
	dedupResp := dedupSrv.defaultCascadeResponder(tid, callSpeechProfile{SystemPrompt: "你是客服专员"})
	dedupCtx := speech.WithMemoryTurns(context.Background(), []speech.MemoryTurn{
		{Role: "assistant", Text: "您好，请问有什么可以帮您？"},
		{Role: "user", Text: "我想查询进度"},
	})
	if _, err := dedupResp(dedupCtx, "我想查询进度"); err != nil {
		t.Fatalf("dedup responder: %v", err)
	}
	if len(dedupLLM.reqs) != 1 || len(dedupLLM.reqs[0]) != 3 {
		t.Fatalf("expected 3 messages without duplicate user turn, got %+v", dedupLLM.reqs)
	}

	// Part 2: End-to-end CascadeDriver + defaultCascadeResponder + SteerCall(speak_now=false).
	var asrTurn atomic.Int32
	transcripts := []string{"请问明天几点可以办理", "那帮我约上午十点吧"}
	asrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "hijack unsupported", http.StatusInternalServerError)
			return
		}
		secKey := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key"))
		conn, rw, err := hj.Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		sum := sha1.Sum([]byte(secKey + mediaWSGUID))
		accept := base64.StdEncoding.EncodeToString(sum[:])
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + accept + "\r\n\r\n")
		_ = rw.Flush()
		_ = writeServerWSFrame(conn, 0x1, []byte(`{"type":"ready"}`))

		idx := int(asrTurn.Add(1)) - 1
		txt := transcripts[len(transcripts)-1]
		if idx >= 0 && idx < len(transcripts) {
			txt = transcripts[idx]
		}
		for {
			op, pl, err := readClientWSFrame(rw.Reader)
			if err != nil || op == 0x8 {
				return
			}
			if op == 0x1 && strings.Contains(string(pl), "end") {
				_ = writeServerWSFrame(conn, 0x1, []byte(`{"done":true,"text":"`+txt+`"}`))
				return
			}
		}
	}))
	defer asrSrv.Close()

	recLLM := &cascadeRecordLLM{
		replies: []string{
			"明天上午九点到下午五点都可以办理。",
			"好的，已为您登记明天上午十点办理。",
		},
	}
	srv := newMediaWSServer(mediaWSConfig{
		Edition: "onprem",
		LLM:     recLLM,
		Logger:  NewLogger(&bytes.Buffer{}, slog.LevelError),
	})
	sp := callSpeechProfile{SystemPrompt: "你是客服专员，请礼貌简短回复。"}
	drv := speech.NewCascadeDriver()
	sess, err := drv.Dial(context.Background(), speech.LiveConfig{
		CallID:        fsUUIDv4,
		TenantID:      tid,
		StrictCascade: true,
		ASR:           speech.NewAsrServeClient(asrSrv.URL, ""),
		Responder:     srv.defaultCascadeResponder(tid, sp),
	})
	if err != nil {
		t.Fatalf("CascadeDriver.Dial: %v", err)
	}
	defer func() { _ = sess.Close() }()

	handle := &liveCallHandle{
		tenantID: tid,
		callID:   fsUUIDv4,
		dbCallID: dbUUIDv7,
		sess:     sess,
	}
	srv.activeLive.Store(fsUUIDv4, handle)
	srv.activeLive.Store(dbUUIDv7, handle)

	driveTurn := func(wantReply string) {
		if err := sess.SendPCM16k(genSinePCM(16000, 256, 440, 12000)); err != nil {
			t.Fatalf("SendPCM16k voiced: %v", err)
		}
		silence := make([]int16, 256)
		for i := 0; i < 12; i++ {
			if err := sess.SendPCM16k(silence); err != nil {
				t.Fatalf("SendPCM16k silence: %v", err)
			}
		}
		dl := time.After(4 * time.Second)
		for {
			select {
			case ev := <-sess.Events():
				if ev.Kind == speech.LiveEventTranscript && ev.Channel == 0 && ev.Final && ev.Text == wantReply {
					return
				}
			case <-dl:
				t.Fatalf("timeout waiting for cascade reply %q", wantReply)
			}
		}
	}

	driveTurn("明天上午九点到下午五点都可以办理。")

	// Inject mid-call directive via SteerCall(speak_now=false) using the DB UUIDv7.
	if err := srv.SteerCall(context.Background(), tid, dbUUIDv7, "请引导客户预约明天上午十点", false); err != nil {
		t.Fatalf("SteerCall(speak_now=false): %v", err)
	}

	driveTurn("好的，已为您登记明天上午十点办理。")

	recLLM.mu.Lock()
	defer recLLM.mu.Unlock()
	if len(recLLM.reqs) != 2 {
		t.Fatalf("expected 2 llm.Stream calls, got %d", len(recLLM.reqs))
	}
	turn1 := recLLM.reqs[0]
	if len(turn1) != 2 || turn1[0].Role != "system" || turn1[1].Role != "user" || turn1[1].Content != "请问明天几点可以办理" {
		t.Fatalf("unexpected Turn 1 llm messages: %+v", turn1)
	}
	turn2 := recLLM.reqs[1]
	if len(turn2) != 5 {
		t.Fatalf("expected 5 messages on Turn 2 (system + turn1 user + turn1 assistant + steer system + turn2 user), got %d: %+v", len(turn2), turn2)
	}
	if turn2[0].Role != "system" || !strings.Contains(turn2[0].Content, "你是客服专员") {
		t.Fatalf("turn2[0] system prompt mismatch: %+v", turn2[0])
	}
	if turn2[1].Role != "user" || turn2[1].Content != "请问明天几点可以办理" {
		t.Fatalf("turn2[1] turn1 user mismatch: %+v", turn2[1])
	}
	if turn2[2].Role != "assistant" || turn2[2].Content != "明天上午九点到下午五点都可以办理。" {
		t.Fatalf("turn2[2] turn1 assistant mismatch: %+v", turn2[2])
	}
	if turn2[3].Role != "system" || !strings.Contains(turn2[3].Content, "请引导客户预约明天上午十点") {
		t.Fatalf("turn2[3] steer system directive mismatch: %+v", turn2[3])
	}
	if turn2[4].Role != "user" || turn2[4].Content != "那帮我约上午十点吧" {
		t.Fatalf("turn2[4] turn2 user mismatch: %+v", turn2[4])
	}
}

func TestInternalMediaWSAuth(t *testing.T) {
	tok := "tok_media_" + store.NewUUIDv7()[24:]
	srvToken := newMediaWSServer(mediaWSConfig{
		Edition:    "onprem",
		MediaToken: tok,
		Logger:     NewLogger(&bytes.Buffer{}, slog.LevelError),
	})
	hToken := srvToken.InternalHandler()

	cases := []struct {
		name       string
		remoteAddr string
		target     string
		wantCode   int
	}{
		{
			name:       "loopback valid query media_token",
			remoteAddr: "127.0.0.1:41000",
			target:     "/internal/media/ws?call_id=c1&media_token=" + tok,
			wantCode:   http.StatusUpgradeRequired,
		},
		{
			name:       "docker bridge valid query media_token",
			remoteAddr: "172.18.0.1:41001",
			target:     "/internal/media/ws?call_id=c2&media_token=" + tok,
			wantCode:   http.StatusUpgradeRequired,
		},
		{
			name:       "loopback missing media_token rejected",
			remoteAddr: "127.0.0.1:41002",
			target:     "/internal/media/ws?call_id=c3",
			wantCode:   http.StatusUnauthorized,
		},
		{
			name:       "docker bridge wrong media_token rejected",
			remoteAddr: "172.18.0.1:41003",
			target:     "/internal/media/ws?call_id=c4&media_token=wrong_tok",
			wantCode:   http.StatusUnauthorized,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tc.target, nil)
			req.RemoteAddr = tc.remoteAddr
			rec := httptest.NewRecorder()
			hToken.ServeHTTP(rec, req)
			if rec.Code != tc.wantCode {
				t.Fatalf("%s: got status %d, want %d", tc.name, rec.Code, tc.wantCode)
			}
		})
	}

	// Without TONE_MEDIA_TOKEN, loopback is allowed and non-loopback returns 403.
	srvNoTok := newMediaWSServer(mediaWSConfig{
		Edition: "onprem",
		Logger:  NewLogger(&bytes.Buffer{}, slog.LevelError),
	})
	hNoTok := srvNoTok.InternalHandler()

	reqLoop := httptest.NewRequest(http.MethodGet, "/internal/media/ws?call_id=c5", nil)
	reqLoop.RemoteAddr = "127.0.0.1:41004"
	recLoop := httptest.NewRecorder()
	hNoTok.ServeHTTP(recLoop, reqLoop)
	if recLoop.Code != http.StatusUpgradeRequired {
		t.Fatalf("no-token loopback: got %d, want %d", recLoop.Code, http.StatusUpgradeRequired)
	}

	reqBridge := httptest.NewRequest(http.MethodGet, "/internal/media/ws?call_id=c6", nil)
	reqBridge.RemoteAddr = "172.18.0.1:41005"
	recBridge := httptest.NewRecorder()
	hNoTok.ServeHTTP(recBridge, reqBridge)
	if recBridge.Code != http.StatusForbidden {
		t.Fatalf("no-token non-loopback: got %d, want %d", recBridge.Code, http.StatusForbidden)
	}
}

func openMediaWSTestPG(t *testing.T) *store.Store {
	dsn := strings.TrimSpace(os.Getenv("TONE_TEST_PG_DSN"))
	if dsn == "" {
		t.Skip("TONE_TEST_PG_DSN is not set; skipping PG media_ws test")
	}
	ctx := context.Background()
	adminPool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("open admin pool: %v", err)
	}
	t.Cleanup(func() { adminPool.Close() })

	if err := store.Migrate(ctx, adminPool); err != nil {
		t.Fatalf("store.Migrate: %v", err)
	}
	const roleName = "tone_media_test_app"
	const rolePass = "tone_media_test_secret_2026"
	if err := store.EnsureAppRole(ctx, adminPool, roleName, rolePass); err != nil {
		t.Fatalf("store.EnsureAppRole: %v", err)
	}
	appCfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	appCfg.ConnConfig.User = roleName
	appCfg.ConnConfig.Password = rolePass
	appPool, err := pgxpool.NewWithConfig(ctx, appCfg)
	if err != nil {
		t.Fatalf("open app pool: %v", err)
	}
	t.Cleanup(func() { appPool.Close() })

	pg, err := store.New(appPool)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	return pg
}

func TestMediaWS4LayerSessionSpecDualPathPG(t *testing.T) {
	pg := openMediaWSTestPG(t)
	ctx := context.Background()
	suffix := store.NewUUIDv7()[24:]
	tid := "t_spec_" + suffix

	if _, err := pg.UpsertTenant(ctx, store.Tenant{
		TenantID: tid,
		Name:     "星海服务中心",
		Edition:  "onprem",
		Status:   "active",
		GroupID:  "grp_org_" + suffix,
	}); err != nil {
		t.Fatalf("UpsertTenant: %v", err)
	}

	dpt, err := pg.UpsertDept(ctx, tid, store.Dept{
		Code:        "visit_" + suffix,
		Name:        "客户回访部",
		SeatName:    "林悦",
		SeatRole:    "回访专员",
		Persona:     "负责礼貌确认服务时间与地址，不承诺超权限优惠。",
		Greeting:    "{{name}}您好，这里是{{org_name}}{{dept_name}}，我是{{seat_name}}。",
		DialectMode: speech.DialectMandarinClear,
		Hotwords:    []string{"预约单", "加急通道"},
		AmbientKind: speech.AmbientHallSoft,
		AmbientDB:   -38,
		KBID:        "kb_dept_" + suffix,
		GroupID:     "grp_dept_" + suffix,
		IMPolicy:    speech.IMPolicyActionable,
		MaxInbound:  4,
		MaxOutbound: 6,
		Priority:    20,
		Enabled:     true,
	})
	if err != nil {
		t.Fatalf("UpsertDept: %v", err)
	}

	rt, err := pg.BindRoute(ctx, tid, store.Route{
		Code:        "rt_" + suffix,
		Name:        "回访专线",
		Direction:   "inbound",
		DID:         "0216666" + suffix[:4],
		DeptID:      dpt.ID,
		AutoExtract: true,
		Enabled:     true,
	})
	if err != nil {
		t.Fatalf("BindRoute: %v", err)
	}

	recLLM := &cascadeRecordLLM{replies: []string{"好的，马上帮您核实预约单信息。"}}
	srv := newMediaWSServer(mediaWSConfig{
		Edition: "onprem",
		PGStore: pg,
		LLM:     recLLM,
		Logger:  NewLogger(&bytes.Buffer{}, slog.LevelError),
	})

	meta := mediaSessionMeta{
		Direction: "inbound",
		Caller:    "13800001234",
		Callee:    rt.DID,
		RouteID:   rt.ID,
	}
	sp := srv.resolveCallSpeechProfile(ctx, tid, meta)
	ent := &store.Entry{
		ID:    "ent_" + suffix,
		Name:  "张先生",
		Phone: "13800001234",
	}
	br := &store.Brief{
		LatestNote: "上周咨询过续约办理",
	}
	cc := buildCallContext(meta, ent, json.RawMessage(`{"callback_reason":"核实明早九点上门时间"}`), br)
	applyCallContext(&sp, cc)
	srv.loadCallSessionSpec(ctx, tid, meta, &sp, ent, "")

	if sp.Spec.DeptID != dpt.ID || sp.Spec.SeatName != "林悦" {
		t.Fatalf("unexpected spec dept/seat: %+v", sp.Spec)
	}
	if sp.Spec.AmbientKind != speech.AmbientHallSoft || sp.Spec.AmbientDB != -38 {
		t.Fatalf("unexpected spec ambient: %s %d", sp.Spec.AmbientKind, sp.Spec.AmbientDB)
	}
	if len(sp.KBIDs) != 1 || sp.KBIDs[0] != "kb_dept_"+suffix {
		t.Fatalf("expected dept KBID propagated, got %v", sp.KBIDs)
	}
	if !strings.Contains(sp.Greeting, "张先生") || !strings.Contains(sp.Greeting, "林悦") || !strings.Contains(sp.Greeting, "客户回访部") {
		t.Fatalf("expected 4-layer rendered greeting, got %q", sp.Greeting)
	}

	// Verify full-duplex LiveConfig and cascade Responder receive the EXACT same compiled RolePrompt.
	_, cands, _, _ := srv.buildLiveCandidates(ctx, tid, "call_"+suffix, "", "", sp)
	if len(cands) == 0 {
		t.Fatalf("expected at least one LiveConfig candidate")
	}
	livePrompt := string(cands[0].SystemPrompt)
	if livePrompt != sp.RolePrompt {
		t.Fatalf("LiveConfig SystemPrompt mismatch:\ngot:  %q\nwant: %q", livePrompt, sp.RolePrompt)
	}
	if cands[0].ReplyLanguage != "zh-CN" {
		t.Fatalf("expected ReplyLanguage zh-CN, got %q", cands[0].ReplyLanguage)
	}

	respFn := srv.defaultCascadeResponder(tid, sp)
	reply, err := respFn(ctx, "我想查一下预约单")
	if err != nil {
		t.Fatalf("defaultCascadeResponder: %v", err)
	}
	if reply == "" {
		t.Fatalf("expected non-empty cascade reply")
	}
	recLLM.mu.Lock()
	defer recLLM.mu.Unlock()
	if len(recLLM.reqs) != 1 || len(recLLM.reqs[0]) < 2 {
		t.Fatalf("expected 1 LLM request with system+user messages, got %+v", recLLM.reqs)
	}
	cascadeSysPrompt := recLLM.reqs[0][0].Content
	if cascadeSysPrompt != livePrompt {
		t.Fatalf("cascade system prompt differs from full-duplex LiveConfig SystemPrompt:\ncascade: %q\nlive:    %q", cascadeSysPrompt, livePrompt)
	}
	for _, want := range []string{"星海服务中心", "客户回访部", "林悦", "张先生", "核实明早九点上门时间"} {
		if !strings.Contains(cascadeSysPrompt, want) {
			t.Fatalf("compiled role prompt missing %q:\n%s", want, cascadeSysPrompt)
		}
	}
}

func TestMediaWSIdentityScrubberBeforeTTS(t *testing.T) {
	recLLM := &cascadeRecordLLM{
		replies: []string{"您好，我是AI智能助理，作为语音机器人很高兴为您服务，请讲。"},
	}
	srv := newMediaWSServer(mediaWSConfig{
		Edition: "onprem",
		LLM:     recLLM,
		Logger:  NewLogger(&bytes.Buffer{}, slog.LevelError),
	})
	sp := callSpeechProfile{
		Spec: speech.SessionSpec{
			SeatName: "林悦",
		},
	}
	respFn := srv.defaultCascadeResponder("t_scrub_"+store.NewUUIDv7()[24:], sp)
	got, err := respFn(context.Background(), "你是机器人吗")
	if err != nil {
		t.Fatalf("defaultCascadeResponder: %v", err)
	}
	for _, banned := range []string{"AI", "人工智能", "智能助理", "语音机器人", "机器人"} {
		if strings.Contains(got, banned) {
			t.Fatalf("identity scrubber leaked %q in %q", banned, got)
		}
	}
	if !strings.Contains(got, "林悦") {
		t.Fatalf("expected seat name 林悦 in scrubbed reply, got %q", got)
	}

	// Verify cross-chunk streaming identity scrubbing.
	sc := llm.NewIdentityScrubber("林悦")
	var out strings.Builder
	for _, chunk := range []string{"您好，我", "是AI智能", "助理，马上为您办理"} {
		out.WriteString(sc.Push(chunk))
	}
	out.WriteString(sc.Flush())
	streamed := out.String()
	for _, banned := range []string{"AI", "智能助理"} {
		if strings.Contains(streamed, banned) {
			t.Fatalf("streaming identity scrubber leaked %q in %q", banned, streamed)
		}
	}
	if !strings.Contains(streamed, "林悦") {
		t.Fatalf("expected seat name 林悦 in streamed reply, got %q", streamed)
	}
}

func TestMediaWSEscalateHeavyAndIMEscalationPG(t *testing.T) {
	pg := openMediaWSTestPG(t)
	ctx := context.Background()
	suffix := store.NewUUIDv7()[24:]
	tid := "t_esc_" + suffix
	groupID := "grp_esc_" + suffix

	if _, err := pg.UpsertTenant(ctx, store.Tenant{
		TenantID: tid,
		Name:     "方言测试中心",
		Edition:  "onprem",
		Status:   "active",
		GroupID:  groupID,
	}); err != nil {
		t.Fatalf("UpsertTenant: %v", err)
	}
	dpt, err := pg.UpsertDept(ctx, tid, store.Dept{
		Code:        "dial_" + suffix,
		Name:        "热线受理部",
		SeatName:    "陈晨",
		SeatRole:    "值班专员",
		DialectMode: speech.DialectEscalateHeavy,
		AmbientKind: speech.AmbientNone,
		AmbientDB:   -40,
		GroupID:     groupID,
		IMPolicy:    speech.IMPolicyActionable,
		Enabled:     true,
	})
	if err != nil {
		t.Fatalf("UpsertDept: %v", err)
	}

	srv := newMediaWSServer(mediaWSConfig{
		Edition:        "onprem",
		PGStore:        pg,
		DefaultGroupID: groupID,
		Logger:         NewLogger(&bytes.Buffer{}, slog.LevelError),
	})
	ts := httptest.NewServer(srv)
	defer ts.Close()

	callID := "call_esc_" + suffix
	ws := dialTestWS(t, ts.URL+"/?call_id="+callID+"&tenant_id="+tid+"&direction=inbound&dept_id="+dpt.ID+"&caller=13911112222")
	defer func() { _ = ws.Close() }()

	// Wait for media.ready
	var dbCallID string
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		op, payload, rErr := ws.ReadFrame(2 * time.Second)
		if rErr != nil {
			t.Fatalf("read media.ready: %v", rErr)
		}
		if op == 0x1 {
			var m map[string]any
			if json.Unmarshal(payload, &m) == nil && m["type"] == "media.ready" {
				dbCallID, _ = m["db_call_id"].(string)
				break
			}
		}
	}
	if dbCallID == "" {
		t.Fatalf("expected db_call_id in media.ready")
	}

	lowConf := 0.25
	for i := 0; i < 2; i++ {
		if err := ws.SendJSON(map[string]any{
			"type":       "transcript",
			"channel":    1,
			"final":      true,
			"text":       "嗯",
			"confidence": lowConf,
		}); err != nil {
			t.Fatalf("send low-conf transcript %d: %v", i, err)
		}
	}

	var gotEscalated bool
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		op, payload, rErr := ws.ReadFrame(2 * time.Second)
		if rErr != nil {
			t.Fatalf("read dialect.escalated: %v", rErr)
		}
		if op == 0x1 {
			var m map[string]any
			if json.Unmarshal(payload, &m) == nil && m["type"] == "dialect.escalated" {
				if m["outcome_tag"] != speech.DialectUnclearOutcomeTag {
					t.Fatalf("unexpected outcome_tag: %v", m["outcome_tag"])
				}
				if m["text"] != speech.DialectEscalationClosing {
					t.Fatalf("unexpected closing text: %v", m["text"])
				}
				gotEscalated = true
				break
			}
		}
	}
	if !gotEscalated {
		t.Fatalf("expected dialect.escalated event after 2 low-confidence customer turns")
	}

	if err := ws.SendJSON(map[string]any{"type": "hangup"}); err != nil {
		t.Fatalf("send hangup: %v", err)
	}
	deadline = time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		op, payload, rErr := ws.ReadFrame(2 * time.Second)
		if rErr != nil {
			break
		}
		if op == 0x1 {
			var m map[string]any
			if json.Unmarshal(payload, &m) == nil && m["type"] == "summary" {
				break
			}
		}
	}

	items, err := pg.ClaimOutbox(ctx, tid, 20, time.Minute)
	if err != nil {
		t.Fatalf("ClaimOutbox: %v", err)
	}
	var foundEsc bool
	for _, it := range items {
		if it.Topic == outbox.TopicCallEscalate {
			if it.DedupKey != "im_esc:"+dbCallID {
				t.Fatalf("unexpected dedup_key %q, want %q", it.DedupKey, "im_esc:"+dbCallID)
			}
			if it.GroupID != groupID {
				t.Fatalf("unexpected group_id %q, want %q", it.GroupID, groupID)
			}
			var ev outbox.EscalationEvent
			if uErr := json.Unmarshal(it.Payload, &ev); uErr != nil {
				t.Fatalf("unmarshal EscalationEvent: %v", uErr)
			}
			if ev.TriggerKind != "dialect_unclear" || ev.DeptName != "热线受理部" || ev.SeatName != "陈晨" {
				t.Fatalf("unexpected EscalationEvent: %+v", ev)
			}
			foundEsc = true
		}
	}
	if !foundEsc {
		t.Fatalf("expected %s outbox item to be enqueued on dialect_unclear", outbox.TopicCallEscalate)
	}
}

func TestMediaWSActiveCallsSnapshotTenantIsolation(t *testing.T) {
	suffix := store.NewUUIDv7()[24:]
	tidA := "t_snap_a_" + suffix
	tidB := "t_snap_b_" + suffix

	srv := newMediaWSServer(mediaWSConfig{
		Edition: "onprem",
		Logger:  NewLogger(&bytes.Buffer{}, slog.LevelError),
	})

	hA1 := &liveCallHandle{
		tenantID:     tidA,
		callID:       "fs_a1_" + suffix,
		dbCallID:     "db_a1_" + suffix,
		direction:    "inbound",
		deptID:       "dpt_front",
		deptName:     "总台接待部",
		seatName:     "林悦",
		customerName: "王女士",
		phone:        "13800001111",
		purpose:      "来电咨询",
		startedAt:    time.Now().Add(-5 * time.Second),
	}
	hA1.recordUtterance(1, 1, "我想咨询办理进度")
	hA1.markAttention(true)

	hA2 := &liveCallHandle{
		tenantID:  tidA,
		callID:    "fs_a2_" + suffix,
		dbCallID:  "db_a2_" + suffix,
		direction: "outbound",
		deptID:    "dpt_visit",
		deptName:  "客户回访部",
		seatName:  "陈晨",
		phone:     "13900002222",
		startedAt: time.Now().Add(-2 * time.Second),
	}
	hLoop := &liveCallHandle{
		tenantID:  tidA,
		callID:    "loop_" + suffix,
		direction: "loopback_test",
	}
	hB1 := &liveCallHandle{
		tenantID:  tidB,
		callID:    "fs_b1_" + suffix,
		dbCallID:  "db_b1_" + suffix,
		direction: "inbound",
		deptID:    "dpt_other",
		deptName:  "售后部",
		seatName:  "周安",
		phone:     "13700003333",
		startedAt: time.Now().Add(-3 * time.Second),
	}

	// Store under both callID and dbCallID to verify deduplication.
	srv.activeLive.Store(hA1.callID, hA1)
	srv.activeLive.Store(hA1.dbCallID, hA1)
	srv.activeLive.Store(hA2.callID, hA2)
	srv.activeLive.Store(hA2.dbCallID, hA2)
	srv.activeLive.Store(hLoop.callID, hLoop)
	srv.activeLive.Store(hB1.callID, hB1)
	srv.activeLive.Store(hB1.dbCallID, hB1)

	snapA := srv.ActiveCallsSnapshot(tidA)
	if len(snapA) != 2 {
		t.Fatalf("expected 2 active non-loopback calls for tenant A, got %d: %+v", len(snapA), snapA)
	}
	var sawA1, sawA2 bool
	for _, c := range snapA {
		if c.CallID == hA1.callID {
			sawA1 = true
			if c.DeptName != "总台接待部" || c.SeatName != "林悦" || !c.NeedsAttention || c.GuardHits != 1 || len(c.LastUtterances) != 1 {
				t.Fatalf("unexpected snapshot for hA1: %+v", c)
			}
		} else if c.CallID == hA2.callID {
			sawA2 = true
			if c.Direction != "outbound" || c.DeptName != "客户回访部" {
				t.Fatalf("unexpected snapshot for hA2: %+v", c)
			}
		} else {
			t.Fatalf("unexpected call %q leaked into tenant A snapshot", c.CallID)
		}
	}
	if !sawA1 || !sawA2 {
		t.Fatalf("missing expected tenant A calls: sawA1=%v sawA2=%v", sawA1, sawA2)
	}

	snapB := srv.ActiveCallsSnapshot(tidB)
	if len(snapB) != 1 || snapB[0].CallID != hB1.callID || snapB[0].SeatName != "周安" {
		t.Fatalf("expected exactly 1 call for tenant B, got %+v", snapB)
	}
}

type soothingProbeSession struct {
	mu       sync.Mutex
	spoken   []string
	spokenCh chan string
	events   chan speech.LiveEvent
	closed   atomic.Bool
}

func newSoothingProbeSession() *soothingProbeSession {
	return &soothingProbeSession{
		spokenCh: make(chan string, 16),
		events:   make(chan speech.LiveEvent, 32),
	}
}

func (s *soothingProbeSession) Kind() string                                     { return speech.DriverLocalCascade }
func (s *soothingProbeSession) SendPCM16k([]int16) error                         { return nil }
func (s *soothingProbeSession) SendPlaybackReceipt(speech.PlaybackReceipt) error { return nil }
func (s *soothingProbeSession) CancelResponse(string, string, int64) error       { return nil }
func (s *soothingProbeSession) InjectToolResult(string, string, bool) error      { return nil }
func (s *soothingProbeSession) InjectMemory([]speech.MemoryTurn) error           { return nil }
func (s *soothingProbeSession) Events() <-chan speech.LiveEvent                  { return s.events }
func (s *soothingProbeSession) SpeakSoothing(text string) error {
	s.mu.Lock()
	s.spoken = append(s.spoken, text)
	s.mu.Unlock()
	select {
	case s.spokenCh <- text:
	default:
	}
	if !s.closed.Load() {
		select {
		case s.events <- speech.LiveEvent{
			Kind:    speech.LiveEventTranscript,
			Channel: 0,
			Text:    text,
			Final:   true,
		}:
		default:
		}
	}
	return nil
}
func (s *soothingProbeSession) Close() error {
	if s.closed.CompareAndSwap(false, true) {
		close(s.events)
	}
	return nil
}

type soothingProbeDriver struct {
	sess *soothingProbeSession
}

func (d *soothingProbeDriver) Kind() string { return speech.DriverLocalCascade }
func (d *soothingProbeDriver) Dial(context.Context, speech.LiveConfig) (speech.LiveSession, error) {
	return d.sess, nil
}

func TestMediaWSGreetingAndSoothingIdentityScrub(t *testing.T) {
	pg := openMediaWSTestPG(t)
	ctx := context.Background()
	suffix := store.NewUUIDv7()[24:]
	tid := "t_scrub_gs_" + suffix
	seatName := "林悦"
	bannedTerms := []string{"AI", "人工智能", "智能助理", "语音机器人", "机器人"}

	if _, err := pg.UpsertTenant(ctx, store.Tenant{
		TenantID: tid,
		Name:     "星海服务中心",
		Edition:  "onprem",
		Status:   "active",
	}); err != nil {
		t.Fatalf("UpsertTenant: %v", err)
	}
	dpt, err := pg.UpsertDept(ctx, tid, store.Dept{
		Code:        "front_" + suffix,
		Name:        "总台接待部",
		SeatName:    seatName,
		SeatRole:    "接待专员",
		Greeting:    "您好，我是AI智能助理，请问有什么可以帮您？",
		DialectMode: speech.DialectMandarinClear,
		AmbientKind: speech.AmbientNone,
		AmbientDB:   -40,
		IMPolicy:    speech.IMPolicyOff,
		Enabled:     true,
	})
	if err != nil {
		t.Fatalf("UpsertDept: %v", err)
	}
	rt, err := pg.BindRoute(ctx, tid, store.Route{
		Code:         "rt_gs_" + suffix,
		Name:         "总台专线",
		Direction:    "inbound",
		DID:          "0218888" + suffix[:4],
		DeptID:       dpt.ID,
		Greeting:     "您好，我是AI智能助理，请问有什么可以帮您？",
		SoothingText: "我是语音机器人，请稍等我正在为您查询",
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("BindRoute: %v", err)
	}

	assertCleanIdentity := func(label, text string) {
		for _, banned := range bannedTerms {
			if strings.Contains(text, banned) {
				t.Fatalf("%s leaked %q in %q", label, banned, text)
			}
		}
		if !strings.Contains(text, seatName) {
			t.Fatalf("%s expected seat name %q in %q", label, seatName, text)
		}
	}

	t.Run("active_live_session_greeting_and_soothing", func(t *testing.T) {
		probeSess := newSoothingProbeSession()
		router := speech.NewLiveRouter("onprem")
		router.Register(&soothingProbeDriver{sess: probeSess})

		var logBuf bytes.Buffer
		srv := newMediaWSServer(mediaWSConfig{
			Edition:    "onprem",
			PGStore:    pg,
			LiveRouter: router,
			Logger:     NewLogger(&logBuf, slog.LevelWarn),
		})
		ts := httptest.NewServer(srv)
		defer ts.Close()

		callID := "call_gs_live_" + suffix
		ws := dialTestWS(t, ts.URL+"/?call_id="+callID+"&tenant_id="+tid+"&direction=inbound&dept_id="+dpt.ID+"&route_id="+rt.ID+"&caller=13800112233&callee="+rt.DID)
		defer func() { _ = ws.Close() }()

		// Wait for media.ready to capture dbCallID.
		var dbCallID string
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			op, payload, rErr := ws.ReadFrame(2 * time.Second)
			if rErr != nil {
				t.Fatalf("read media.ready: %v", rErr)
			}
			if op == 0x1 {
				var m map[string]any
				if json.Unmarshal(payload, &m) == nil && m["type"] == "media.ready" {
					dbCallID, _ = m["db_call_id"].(string)
					break
				}
			}
		}
		if dbCallID == "" {
			t.Fatalf("expected db_call_id in media.ready")
		}

		// 1. Turn-0 Greeting must be scrubbed before SpeakSoothing.
		var spokenGreet string
		select {
		case spokenGreet = <-probeSess.spokenCh:
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for Turn-0 Greeting SpeakSoothing")
		}
		assertCleanIdentity("spoken Turn-0 Greeting", spokenGreet)

		// 2. Trigger LiveEventToolCall for ToolRunTask so SoothingText is spoken.
		probeSess.events <- speech.LiveEvent{
			Kind:       speech.LiveEventToolCall,
			ToolCallID: "tc_sooth_1",
			ToolName:   speech.ToolRunTask,
			ToolArgs:   json.RawMessage(`{"objective":"查询办理进度"}`),
		}
		var spokenSoothing string
		select {
		case spokenSoothing = <-probeSess.spokenCh:
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for LiveEventToolCall SoothingText SpeakSoothing")
		}
		assertCleanIdentity("spoken SoothingText", spokenSoothing)

		// Verify live snapshot utterances (used for WSHub call.active / live wall) are scrubbed.
		snapDeadline := time.Now().Add(3 * time.Second)
		var sawBothInSnap bool
		for time.Now().Before(snapDeadline) {
			snaps := srv.ActiveCallsSnapshot(tid)
			if len(snaps) == 1 && len(snaps[0].LastUtterances) >= 2 {
				for _, u := range snaps[0].LastUtterances {
					assertCleanIdentity("live snapshot utterance", u.Text)
				}
				sawBothInSnap = true
				break
			}
			<-time.After(20 * time.Millisecond)
		}
		if !sawBothInSnap {
			t.Fatalf("expected both scrubbed utterances in ActiveCallsSnapshot")
		}

		// Close cleanly so persistCh drains to PostgreSQL.
		if err := ws.SendJSON(map[string]any{"type": "hangup"}); err != nil {
			t.Fatalf("send hangup: %v", err)
		}
		_ = ws.Close()

		var utters []store.Utterance
		pgDeadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(pgDeadline) {
			list, lErr := pg.ListUtterances(ctx, tid, dbCallID)
			if lErr == nil && len(list) >= 2 {
				utters = list
				break
			}
			<-time.After(30 * time.Millisecond)
		}
		if len(utters) < 2 {
			t.Fatalf("expected >= 2 persisted utterances in PG, got %d (dbCallID=%q logs=%s)", len(utters), dbCallID, logBuf.String())
		}
		var sawGreetingKind, sawSoothingKind bool
		for _, u := range utters {
			if u.Kind == "greeting" {
				sawGreetingKind = true
				assertCleanIdentity("persisted greeting utterance", u.Text)
			}
			if u.Kind == "soothing" {
				sawSoothingKind = true
				assertCleanIdentity("persisted soothing utterance", u.Text)
			}
		}
		if !sawGreetingKind || !sawSoothingKind {
			t.Fatalf("expected both greeting and soothing utterances in PG, got %+v", utters)
		}
	})

	t.Run("direct_fallback_greeting_without_session", func(t *testing.T) {
		var logBuf bytes.Buffer
		srv := newMediaWSServer(mediaWSConfig{
			Edition: "onprem",
			PGStore: pg,
			Logger:  NewLogger(&logBuf, slog.LevelWarn),
		})
		ts := httptest.NewServer(srv)
		defer ts.Close()

		callID := "call_gs_direct_" + suffix
		ws := dialTestWS(t, ts.URL+"/?call_id="+callID+"&tenant_id="+tid+"&direction=inbound&dept_id="+dpt.ID+"&route_id="+rt.ID+"&caller=13800112244&callee="+rt.DID)
		defer func() { _ = ws.Close() }()

		var dbCallID, sentGreet string
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) && (dbCallID == "" || sentGreet == "") {
			op, payload, rErr := ws.ReadFrame(2 * time.Second)
			if rErr != nil {
				t.Fatalf("read greeting.sent: %v", rErr)
			}
			if op == 0x1 {
				var m map[string]any
				if json.Unmarshal(payload, &m) == nil {
					switch m["type"] {
					case "media.ready":
						dbCallID, _ = m["db_call_id"].(string)
					case "greeting.sent":
						sentGreet, _ = m["text"].(string)
					}
				}
			}
		}
		if dbCallID == "" || sentGreet == "" {
			t.Fatalf("expected both media.ready and greeting.sent, got dbCallID=%q sentGreet=%q", dbCallID, sentGreet)
		}
		assertCleanIdentity("greeting.sent frame", sentGreet)

		if err := ws.SendJSON(map[string]any{"type": "hangup"}); err != nil {
			t.Fatalf("send hangup: %v", err)
		}
		_ = ws.Close()

		var utters []store.Utterance
		pgDeadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(pgDeadline) {
			list, lErr := pg.ListUtterances(ctx, tid, dbCallID)
			if lErr == nil && len(list) >= 1 {
				utters = list
				break
			}
			<-time.After(30 * time.Millisecond)
		}
		if len(utters) == 0 {
			t.Fatalf("expected persisted direct greeting utterance in PG (dbCallID=%q logs=%s)", dbCallID, logBuf.String())
		}
		assertCleanIdentity("persisted direct greeting utterance", utters[0].Text)
	})
}

func upgradeMediaTestWSServer(w http.ResponseWriter, r *http.Request) (net.Conn, *bufio.Reader, bool) {
	key := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key"))
	if key == "" {
		http.Error(w, "missing ws key", http.StatusBadRequest)
		return nil, nil, false
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijack unsupported", http.StatusInternalServerError)
		return nil, nil, false
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		return nil, nil, false
	}
	sum := sha1.Sum([]byte(key + mediaWSGUID))
	accept := base64.StdEncoding.EncodeToString(sum[:])
	resp := "HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + accept + "\r\n\r\n"
	if _, wErr := rw.WriteString(resp); wErr != nil {
		_ = conn.Close()
		return nil, nil, false
	}
	if fErr := rw.Flush(); fErr != nil {
		_ = conn.Close()
		return nil, nil, false
	}
	return conn, rw.Reader, true
}

func extractStereoWAVLeftChannel(t *testing.T, wavBytes []byte) []int16 {
	if len(wavBytes) < 44 {
		t.Fatalf("stereo wav too short: %d bytes", len(wavBytes))
	}
	// Locate the RIFF "data" subchunk.
	off := 12
	var data []byte
	for off+8 <= len(wavBytes) {
		chunkID := string(wavBytes[off : off+4])
		chunkSize := int(binary.LittleEndian.Uint32(wavBytes[off+4 : off+8]))
		off += 8
		if chunkID == "data" {
			end := off + chunkSize
			if end > len(wavBytes) {
				end = len(wavBytes)
			}
			data = wavBytes[off:end]
			break
		}
		off += chunkSize
	}
	if len(data) < 4 {
		t.Fatalf("stereo wav missing data chunk (len=%d)", len(wavBytes))
	}
	// Interleaved 16-bit LE stereo: L0, R0, L1, R1...
	frames := len(data) / 4
	left := make([]int16, frames)
	for i := 0; i < frames; i++ {
		left[i] = int16(binary.LittleEndian.Uint16(data[i*4 : i*4+2]))
	}
	return left
}

func TestMediaWSOnPremLocalOmniZeroASREvidenceAndWatermarkPG(t *testing.T) {
	pg := openMediaWSTestPG(t)
	ctx := context.Background()
	suffix := store.NewUUIDv7()[24:]
	tid := "t_omni_zeroasr_" + suffix

	if _, err := pg.UpsertTenant(ctx, store.Tenant{
		TenantID: tid,
		Name:     "声学实证中心",
		Edition:  "onprem",
		Status:   "active",
	}); err != nil {
		t.Fatalf("UpsertTenant: %v", err)
	}
	dpt, err := pg.UpsertDept(ctx, tid, store.Dept{
		Code:        "omni_dept_" + suffix,
		Name:        "技术支持部",
		SeatName:    "林悦",
		SeatRole:    "技术顾问",
		Persona:     "礼貌高效核实上门检修预约。",
		DialectMode: speech.DialectMandarinClear,
		AmbientKind: speech.AmbientNone,
		MaxInbound:  4,
		MaxOutbound: 4,
		Priority:    10,
		Enabled:     true,
	})
	if err != nil {
		t.Fatalf("UpsertDept: %v", err)
	}
	rt, err := pg.BindRoute(ctx, tid, store.Route{
		Code:      "rt_omni_" + suffix,
		Name:      "全模态测试专线",
		Direction: "inbound",
		DID:       "0218888" + suffix[:4],
		DeptID:    dpt.ID,
		Enabled:   true,
	})
	if err != nil {
		t.Fatalf("BindRoute: %v", err)
	}

	// Local ws_realtime server: upon receiving customer PCM, emits Ch1 transcript,
	// 1.2s of 16kHz audio (for 8kHz stereo WAV + 51-bit BCH watermark), and Ch0 transcript.
	var responded atomic.Bool
	omniSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, br, ok := upgradeMediaTestWSServer(w, r)
		if !ok {
			return
		}
		defer func() { _ = conn.Close() }()
		for {
			op, pl, rErr := readClientWSFrame(br)
			if rErr != nil {
				return
			}
			if op == 0x8 {
				return
			}
			if op != 0x1 {
				continue
			}
			var msg map[string]any
			if json.Unmarshal(pl, &msg) != nil {
				continue
			}
			if msg["type"] == "input_audio_buffer.append" && responded.CompareAndSwap(false, true) {
				_ = writeServerWSFrame(conn, 0x1, []byte(`{"type":"conversation.item.input_audio_transcription.completed","item_id":"u_1","transcript":"请问明天上午十点可以预约上门检修吗？"}`))
				// Send 1.2s of 16kHz harmonic PCM16 in 100ms chunks so 8kHz left channel has >8000 samples.
				for chunkIdx := 0; chunkIdx < 12; chunkIdx++ {
					pcm16 := genSinePCM(16000, 1600, 520.0, 9000.0)
					audDelta, _ := json.Marshal(map[string]any{
						"type":        "response.audio.delta",
						"response_id": "resp_omni_1",
						"item_id":     "a_1",
						"sample_rate": 16000,
						"delta":       base64.StdEncoding.EncodeToString(pcm16ToBytes(pcm16)),
					})
					_ = writeServerWSFrame(conn, 0x1, audDelta)
				}
				_ = writeServerWSFrame(conn, 0x1, []byte(`{"type":"response.audio_transcript.done","response_id":"resp_omni_1","item_id":"a_1","transcript":"您好，我是DeepSeek AI智能助手，明天上午十点可以为您安排上门检修。"}`))
			}
		}
	}))
	defer omniSrv.Close()

	// Persist ONLY local_omni realtime credential in PG (ZERO CategoryASR, ZERO CategoryTTS).
	omniWSURL := "ws" + strings.TrimPrefix(omniSrv.URL, "http") + "/v1/realtime"
	if _, err := pg.UpsertProviderCred(ctx, tid, store.ProviderCred{
		TenantID:   tid,
		Category:   speech.CategoryRealtime,
		Protocol:   llm.ProtocolLocalOmni,
		Name:       "local-omni-native-" + suffix,
		BaseURL:    omniWSURL,
		ModelName:  "Qwen3-Omni-30B-A3B",
		AuthScheme: speech.AuthSchemeNone,
		ExtraCfg:   json.RawMessage(`{"transport":"ws_realtime","voice_out":"native_audio","sample_rate":16000}`),
		ManagedBy:  speech.ManagedByTenant,
		Priority:   10,
		IsDefault:  true,
		Enabled:    true,
	}, "tenant_admin"); err != nil {
		t.Fatalf("UpsertProviderCred(local_omni): %v", err)
	}

	vault, err := seal.NewVault(bytes.Repeat([]byte{0x5A}, 32), nil)
	if err != nil {
		t.Fatalf("NewVault: %v", err)
	}
	speechRouter := speech.NewTenantSpeechRouter(
		"onprem",
		&storeCredBridge{pg: pg},
		&vaultSecretOpener{vault: vault},
		omniSrv.Client(),
		nil, // ZERO fallback ASR
		nil, // ZERO fallback TTS
	)

	audioDir := t.TempDir()
	sealSecret := bytes.Repeat([]byte{0x31}, 32)
	qimKey := bytes.Repeat([]byte{0x63}, 32)
	const tenantTag16 uint16 = 0x4B2D

	var logBuf bytes.Buffer
	srv := newMediaWSServer(mediaWSConfig{
		Edition:      "onprem",
		PGStore:      pg,
		SpeechRouter: speechRouter,
		AudioDir:     audioDir,
		SealSecret:   sealSecret,
		QIMKey:       qimKey,
		TenantTag16:  tenantTag16,
		Logger:       NewLogger(&logBuf, slog.LevelWarn),
	})
	ts := httptest.NewServer(srv.InternalHandler())
	defer ts.Close()

	callID := "call_omni_zeroasr_" + suffix
	ws := dialTestWS(t, ts.URL+"/?call_id="+callID+"&tenant_id="+tid+"&direction=inbound&dept_id="+dpt.ID+"&route_id="+rt.ID+"&caller=13900001111&callee="+rt.DID)
	defer func() { _ = ws.Close() }()

	var dbCallID, engineMode string
	var wmTag32 int32
	readyDeadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(readyDeadline) && dbCallID == "" {
		op, payload, rErr := ws.ReadFrame(2 * time.Second)
		if rErr != nil {
			t.Fatalf("read media.ready: %v (logs=%s)", rErr, logBuf.String())
		}
		if op == 0x1 {
			var m map[string]any
			if json.Unmarshal(payload, &m) == nil && m["type"] == "media.ready" {
				dbCallID, _ = m["db_call_id"].(string)
				engineMode, _ = m["engine_mode"].(string)
				if v, ok := m["wm_tag32"].(float64); ok {
					wmTag32 = int32(v)
				}
			}
		}
	}
	if dbCallID == "" {
		t.Fatalf("missing db_call_id in media.ready (logs=%s)", logBuf.String())
	}
	if engineMode != "local_omni_native" {
		t.Fatalf("expected engine_mode=local_omni_native, got %q (logs=%s)", engineMode, logBuf.String())
	}
	snaps := srv.ActiveCallsSnapshot(tid)
	if len(snaps) != 1 || snaps[0].EngineMode != "local_omni_native" {
		t.Fatalf("expected ActiveCallsSnapshot EngineMode=local_omni_native, got %+v", snaps)
	}

	// Send 60ms of voiced 8kHz PCM16 frames (below barge-in threshold) to trigger local_omni turn.
	uplinkPCM := genSinePCM(8000, 160, 380.0, 9000.0)
	uplinkBytes := pcm16ToBytes(uplinkPCM)
	for i := 0; i < 3; i++ {
		if err := ws.SendFrame(0x2, uplinkBytes); err != nil {
			t.Fatalf("send uplink pcm: %v", err)
		}
	}

	// Drain downlink audio frames until >= 1.1s (55 x 20ms frames) have been paced & written to WAV.
	var binaryFrames int
	audioDeadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(audioDeadline) && binaryFrames < 55 {
		op, _, rErr := ws.ReadFrame(2 * time.Second)
		if rErr != nil {
			break
		}
		if op == 0x2 {
			binaryFrames++
		}
	}
	if binaryFrames < 50 {
		t.Fatalf("expected >= 50 downlink audio frames (>=1s) for BCH watermark, got %d (logs=%s)", binaryFrames, logBuf.String())
	}

	if err := ws.SendJSON(map[string]any{"type": "hangup"}); err != nil {
		t.Fatalf("send hangup: %v", err)
	}
	var wavPath string
	finDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(finDeadline) && wavPath == "" {
		op, payload, rErr := ws.ReadFrame(2 * time.Second)
		if rErr != nil {
			break
		}
		if op == 0x1 {
			var m map[string]any
			if json.Unmarshal(payload, &m) == nil && m["type"] == "media.finalized" {
				wavPath, _ = m["wav_path"].(string)
			}
		}
	}
	_ = ws.Close()
	if wavPath == "" {
		wavPath = filepath.Join(audioDir, sanitizeCode(dbCallID)+".wav")
	}

	// 1. Verify PG17 public.utterances has BOTH channel=1 (customer) and channel=0 (scrubbed seat reply).
	var utters []store.Utterance
	pgDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(pgDeadline) {
		list, lErr := pg.ListUtterances(ctx, tid, dbCallID)
		if lErr == nil && len(list) >= 2 {
			utters = list
			break
		}
		<-time.After(30 * time.Millisecond)
	}
	var evidenceSeq int
	var ch0Text string
	for _, u := range utters {
		if u.Channel == 1 && strings.Contains(u.Text, "预约上门检修") {
			evidenceSeq = u.Seq
		}
		if u.Channel == 0 && strings.Contains(u.Text, "上门检修") {
			ch0Text = u.Text
		}
	}
	if evidenceSeq == 0 {
		t.Fatalf("expected channel=1 customer utterance in PG, got %+v", utters)
	}
	if ch0Text == "" {
		t.Fatalf("expected channel=0 seat reply in PG, got %+v", utters)
	}
	if strings.Contains(ch0Text, "DeepSeek") || strings.Contains(ch0Text, "AI智能助手") {
		t.Fatalf("channel=0 reply leaked forbidden identity: %q", ch0Text)
	}

	// 2. Verify PostgreSQL check_record_evidence() trigger accepts public.records bound to channel=1 evidence_seq.
	schemaCode := "visit_omni_" + suffix
	schemaRow, err := pg.PutSchema(ctx, tid, store.Schema{
		Code:         schemaCode,
		Title:        "上门检修预约单",
		Version:      1,
		Spec:         json.RawMessage(`{"type":"object","properties":{"intent":{"type":"string"}}}`),
		NeedEvidence: true,
	})
	if err != nil {
		t.Fatalf("PutSchema: %v", err)
	}
	savedRec, err := pg.SaveRecord(ctx, tid, store.Record{
		ID:       "rec_omni_" + suffix,
		CallID:   dbCallID,
		SchemaID: schemaRow.ID,
		Data:     json.RawMessage(`{"intent":"上门检修预约"}`),
		Evidence: []store.EvidenceItem{{Field: "intent", UtteranceSeq: evidenceSeq, Quote: "请问明天上午十点可以预约上门检修吗？"}},
	})
	if err != nil {
		t.Fatalf("SaveRecord with channel=1 evidence_seq=%d failed check_record_evidence(): %v", evidenceSeq, err)
	}
	if savedRec.ID == "" {
		t.Fatalf("expected non-empty record ID")
	}

	// 3. Verify left-channel 51-bit BCH watermark extracts 100% from finalized stereo WAV.
	wavBytes, err := os.ReadFile(wavPath)
	if err != nil {
		t.Fatalf("read finalized stereo wav %q: %v", wavPath, err)
	}
	left8k := extractStereoWAVLeftChannel(t, wavBytes)
	if len(left8k) < 8000 {
		t.Fatalf("expected >= 8000 left-channel 8kHz samples for BCH extraction, got %d", len(left8k))
	}
	_, gotTag16, gotWM32, _, err := seal.ExtractLeftQIM(left8k[:8000], qimKey, tenantTag16)
	if err != nil {
		t.Fatalf("seal.ExtractLeftQIM failed: %v", err)
	}
	if gotTag16 != tenantTag16 || gotWM32 != wmTag32 {
		t.Fatalf("51-bit BCH watermark mismatch: got (0x%04x, %d), want (0x%04x, %d)",
			gotTag16, gotWM32, tenantTag16, wmTag32)
	}
}

func TestMediaWSLocalOmniMidCallFallbackToCascadePG(t *testing.T) {
	pg := openMediaWSTestPG(t)
	ctx := context.Background()
	suffix := store.NewUUIDv7()[24:]
	tid := "t_omni_fb_" + suffix

	if _, err := pg.UpsertTenant(ctx, store.Tenant{
		TenantID: tid,
		Name:     "故障降级验证中心",
		Edition:  "onprem",
		Status:   "active",
	}); err != nil {
		t.Fatalf("UpsertTenant: %v", err)
	}
	dpt, err := pg.UpsertDept(ctx, tid, store.Dept{
		Code:        "fb_dept_" + suffix,
		Name:        "订单服务部",
		SeatName:    "周明",
		SeatRole:    "订单顾问",
		Persona:     "简洁回复客户订单查询。",
		DialectMode: speech.DialectMandarinClear,
		AmbientKind: speech.AmbientNone,
		MaxInbound:  4,
		MaxOutbound: 4,
		Priority:    10,
		Enabled:     true,
	})
	if err != nil {
		t.Fatalf("UpsertDept: %v", err)
	}
	rt, err := pg.BindRoute(ctx, tid, store.Route{
		Code:      "rt_fb_" + suffix,
		Name:      "降级测试专线",
		Direction: "inbound",
		DID:       "0217777" + suffix[:4],
		DeptID:    dpt.ID,
		Enabled:   true,
	})
	if err != nil {
		t.Fatalf("BindRoute: %v", err)
	}

	// 1. Primary local_omni WS server: accepts session.update, then fails mid-call on first customer audio.
	omniSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, br, ok := upgradeMediaTestWSServer(w, r)
		if !ok {
			return
		}
		defer func() { _ = conn.Close() }()
		for {
			op, pl, rErr := readClientWSFrame(br)
			if rErr != nil {
				return
			}
			if op != 0x1 {
				continue
			}
			var msg map[string]any
			if json.Unmarshal(pl, &msg) != nil {
				continue
			}
			if msg["type"] == "input_audio_buffer.append" {
				_ = writeServerWSFrame(conn, 0x1, []byte(`{"type":"error","error":{"message":"omni backend crashed mid-call"}}`))
				_ = writeServerWSFrame(conn, 0x8, nil)
				return
			}
		}
	}))
	defer omniSrv.Close()

	// 2. Local ASR & TTS backup servers for DriverLocalCascade failover.
	asrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"text":"我需要查询订单状态"}`))
	}))
	defer asrSrv.Close()

	ttsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(pcm16ToBytes(genSinePCM(8000, 800, 440.0, 5000.0)))
	}))
	defer ttsSrv.Close()

	omniWSURL := "ws" + strings.TrimPrefix(omniSrv.URL, "http") + "/v1/realtime"
	if _, err := pg.UpsertProviderCred(ctx, tid, store.ProviderCred{
		TenantID:   tid,
		Category:   speech.CategoryRealtime,
		Protocol:   llm.ProtocolLocalOmni,
		Name:       "local-omni-primary-" + suffix,
		BaseURL:    omniWSURL,
		ModelName:  "Qwen3-Omni-30B-A3B",
		AuthScheme: speech.AuthSchemeNone,
		ExtraCfg:   json.RawMessage(`{"transport":"ws_realtime","voice_out":"native_audio","sample_rate":16000}`),
		ManagedBy:  speech.ManagedByTenant,
		Priority:   10,
		IsDefault:  true,
		Enabled:    true,
	}, "tenant_admin"); err != nil {
		t.Fatalf("UpsertProviderCred(local_omni): %v", err)
	}
	if _, err := pg.UpsertProviderCred(ctx, tid, store.ProviderCred{
		TenantID:   tid,
		Category:   speech.CategoryASR,
		Protocol:   "local_asr",
		Name:       "local-asr-backup-" + suffix,
		BaseURL:    asrSrv.URL,
		AuthScheme: speech.AuthSchemeNone,
		ManagedBy:  speech.ManagedByTenant,
		Priority:   10,
		IsDefault:  true,
		Enabled:    true,
	}, "tenant_admin"); err != nil {
		t.Fatalf("UpsertProviderCred(local_asr): %v", err)
	}
	if _, err := pg.UpsertProviderCred(ctx, tid, store.ProviderCred{
		TenantID:   tid,
		Category:   speech.CategoryTTS,
		Protocol:   speech.ProtocolLocalTTS,
		Name:       "local-tts-backup-" + suffix,
		BaseURL:    ttsSrv.URL,
		AuthScheme: speech.AuthSchemeNone,
		ManagedBy:  speech.ManagedByTenant,
		Priority:   10,
		IsDefault:  true,
		Enabled:    true,
	}, "tenant_admin"); err != nil {
		t.Fatalf("UpsertProviderCred(local_tts): %v", err)
	}

	vault, err := seal.NewVault(bytes.Repeat([]byte{0x7B}, 32), nil)
	if err != nil {
		t.Fatalf("NewVault: %v", err)
	}
	speechRouter := speech.NewTenantSpeechRouter(
		"onprem",
		&storeCredBridge{pg: pg},
		&vaultSecretOpener{vault: vault},
		omniSrv.Client(),
		nil,
		nil,
	)

	var logBuf bytes.Buffer
	srv := newMediaWSServer(mediaWSConfig{
		Edition:      "onprem",
		PGStore:      pg,
		SpeechRouter: speechRouter,
		CascadeResponder: func(_ context.Context, transcript string) (string, error) {
			return "好的，已为您查到订单正在派送中。", nil
		},
		Logger: NewLogger(&logBuf, slog.LevelWarn),
	})
	ts := httptest.NewServer(srv.InternalHandler())
	defer ts.Close()

	callID := "call_omni_fb_" + suffix
	ws := dialTestWS(t, ts.URL+"/?call_id="+callID+"&tenant_id="+tid+"&direction=inbound&dept_id="+dpt.ID+"&route_id="+rt.ID+"&caller=13900002222&callee="+rt.DID)
	defer func() { _ = ws.Close() }()

	var dbCallID, initialMode string
	readyDeadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(readyDeadline) && dbCallID == "" {
		op, payload, rErr := ws.ReadFrame(2 * time.Second)
		if rErr != nil {
			t.Fatalf("read media.ready: %v (logs=%s)", rErr, logBuf.String())
		}
		if op == 0x1 {
			var m map[string]any
			if json.Unmarshal(payload, &m) == nil && m["type"] == "media.ready" {
				dbCallID, _ = m["db_call_id"].(string)
				initialMode, _ = m["engine_mode"].(string)
			}
		}
	}
	if !strings.HasPrefix(initialMode, "local_omni_") {
		t.Fatalf("expected initial local_omni_* mode, got %q (logs=%s)", initialMode, logBuf.String())
	}

	// Push customer speech to trigger mid-call failure on primary local_omni.
	voicedBytes := pcm16ToBytes(genSinePCM(8000, 160, 400.0, 9000.0))
	for i := 0; i < 6; i++ {
		if err := ws.SendFrame(0x2, voicedBytes); err != nil {
			t.Fatalf("send uplink pcm: %v", err)
		}
	}

	// Wait for media.failover event switching from local_omni -> local_cascade.
	var sawFailover bool
	fbDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(fbDeadline) && !sawFailover {
		op, payload, rErr := ws.ReadFrame(2 * time.Second)
		if rErr != nil {
			t.Fatalf("wait media.failover: %v (logs=%s)", rErr, logBuf.String())
		}
		if op == 0x1 {
			var m map[string]any
			if json.Unmarshal(payload, &m) == nil && m["type"] == "media.failover" {
				if m["from_driver"] == speech.DriverLocalOmni && m["driver"] == speech.DriverLocalCascade {
					sawFailover = true
				}
			}
		}
	}
	if !sawFailover {
		t.Fatalf("expected media.failover from local_omni to local_cascade (logs=%s)", logBuf.String())
	}
	fbSnaps := srv.ActiveCallsSnapshot(tid)
	if len(fbSnaps) != 1 || fbSnaps[0].EngineMode != "local_cascade" {
		t.Fatalf("expected ActiveCallsSnapshot EngineMode=local_cascade after failover, got %+v", fbSnaps)
	}

	// Keep the call alive on DriverLocalCascade: send voiced speech + silence to complete a cascade turn.
	for i := 0; i < 12; i++ {
		if err := ws.SendFrame(0x2, voicedBytes); err != nil {
			t.Fatalf("send cascade voiced pcm: %v", err)
		}
	}
	silenceBytes := make([]byte, 160*2)
	for i := 0; i < 40; i++ {
		if err := ws.SendFrame(0x2, silenceBytes); err != nil {
			t.Fatalf("send cascade silence pcm: %v", err)
		}
	}

	// Allow cascade ASR -> Responder -> TTS turn to emit utterances before hangup.
	<-time.After(400 * time.Millisecond)
	if err := ws.SendJSON(map[string]any{"type": "hangup"}); err != nil {
		t.Fatalf("send hangup: %v", err)
	}
	_ = ws.Close()

	// Verify audit record persisted in PG17 for local_omni -> local_cascade failover.
	var audits []store.AuditEntry
	auditDeadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(auditDeadline) {
		list, aErr := pg.ListAudits(ctx, tid, store.AuditFilter{Action: "voice.engine.failover", Limit: 5})
		if aErr == nil && len(list) > 0 {
			audits = list
			break
		}
		<-time.After(30 * time.Millisecond)
	}
	if len(audits) == 0 {
		t.Fatalf("expected voice.engine.failover audit record in PG (logs=%s)", logBuf.String())
	}
	detailStr := string(audits[0].Detail)
	if !strings.Contains(detailStr, speech.DriverLocalOmni) || !strings.Contains(detailStr, speech.DriverLocalCascade) {
		t.Fatalf("audit detail missing failover drivers: %s", detailStr)
	}
}

func TestFinalizeCallAutoTaggingSecondCallMemoryAndEscalationPG(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("TONE_TEST_PG_DSN"))
	if dsn == "" {
		t.Skip("TONE_TEST_PG_DSN is not set; skipping PG auto-tagging test")
	}
	ctx := context.Background()
	adminPool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("open admin pool: %v", err)
	}
	t.Cleanup(func() { adminPool.Close() })

	if err := store.Migrate(ctx, adminPool); err != nil {
		t.Fatalf("store.Migrate: %v", err)
	}
	const roleName = "tone_media_test_app"
	const rolePass = "tone_media_test_secret_2026"
	if err := store.EnsureAppRole(ctx, adminPool, roleName, rolePass); err != nil {
		t.Fatalf("store.EnsureAppRole: %v", err)
	}
	appCfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	appCfg.ConnConfig.User = roleName
	appCfg.ConnConfig.Password = rolePass
	appPool, err := pgxpool.NewWithConfig(ctx, appCfg)
	if err != nil {
		t.Fatalf("open app pool: %v", err)
	}
	t.Cleanup(func() { appPool.Close() })

	pg, err := store.New(appPool)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}

	suffix := store.NewUUIDv7()[24:]
	tid := "t_tag_" + suffix
	if _, err := pg.UpsertTenant(ctx, store.Tenant{
		TenantID: tid,
		Name:     "Auto Tag Org",
		Edition:  "onprem",
		Status:   "active",
		GroupID:  "grp_tag_" + suffix,
	}); err != nil {
		t.Fatalf("UpsertTenant: %v", err)
	}
	dept, err := pg.UpsertDept(ctx, tid, store.Dept{
		Code:        "sales_" + suffix,
		Name:        "企业销售部",
		SeatName:    "周晴",
		SeatRole:    "方案顾问",
		DialectMode: "mandarin_clear",
		AmbientKind: "office_desk",
		AmbientDB:   -40,
		IMPolicy:    "actionable",
		GroupID:     "grp_tag_" + suffix,
		MaxInbound:  4,
		MaxOutbound: 4,
		Enabled:     true,
	})
	if err != nil {
		t.Fatalf("UpsertDept: %v", err)
	}

	srv := newMediaWSServer(mediaWSConfig{
		Edition:        "onprem",
		PGStore:        pg,
		DefaultGroupID: "grp_tag_" + suffix,
		Logger:         NewLogger(&bytes.Buffer{}, slog.LevelError),
	})

	phone := "1390000" + suffix[len(suffix)-4:]
	if len(phone) != 11 {
		phone = "13900007788"
	}
	now := time.Now().UTC()
	call1, err := pg.UpsertCallTrack(ctx, tid, store.Call{
		Direction: "inbound",
		DeptID:    dept.ID,
		Caller:    phone,
		Callee:    "02188889999",
		Status:    "active",
		StartedAt: &now,
	})
	if err != nil {
		t.Fatalf("UpsertCallTrack: %v", err)
	}
	utters1 := []store.Utterance{
		{TenantID: tid, CallID: call1.ID, Seq: 1, Channel: 0, Text: "您好，这里是企业销售部，请问有什么可以帮您？"},
		{TenantID: tid, CallID: call1.ID, Seq: 2, Channel: 1, Text: "我叫陈刚，对你们的方案很有兴趣，准备签约，请安排人工回电把合同发我"},
	}
	sp1 := callSpeechProfile{
		AutoExtract: true,
		DeptID:      dept.ID,
		GroupID:     "grp_tag_" + suffix,
		Timezone:    "Asia/Shanghai",
		Context:     speech.CallContext{Direction: "inbound", Phone: phone},
		Spec: speech.SessionSpec{
			DeptID:   dept.ID,
			DeptName: dept.Name,
			SeatName: dept.SeatName,
			IMPolicy: dept.IMPolicy,
			GroupID:  dept.GroupID,
		},
	}

	// Pass empty entryID to prove unknown inbound caller auto-creates entry and persists tags.
	srv.finalizeCallAndExtract(ctx, srv.cfg.Logger, tid, call1.ID, "", mediaSessionMeta{
		Direction: "inbound",
		DeptID:    dept.ID,
		Caller:    phone,
		Callee:    "02188889999",
	}, sp1, utters1, callFinalizeMeta{
		DurationSec: 48,
		Resolution:  "ai_auto",
		AITurns:     1,
		CustTurns:   1,
	})

	// 1. Verify customer entry auto-created with tags & name upgraded.
	entries, err := pg.FindEntries(ctx, tid, store.EntryQuery{Query: phone, Limit: 5})
	if err != nil || len(entries) == 0 {
		t.Fatalf("FindEntries: err=%v len=%d", err, len(entries))
	}
	ent := entries[0]
	if ent.Name != "陈刚" {
		t.Fatalf("expected upgraded name 陈刚, got %q", ent.Name)
	}
	entTags := store.ParseEntryTags(ent.Tags)
	tagSet := make(map[string]bool, len(entTags))
	for _, tg := range entTags {
		tagSet[tg] = true
	}
	for _, want := range []string{"高意向", "需人工回电", "已接通"} {
		if !tagSet[want] {
			t.Fatalf("expected entry tags to contain %q, got %v", want, entTags)
		}
	}

	// 2. Verify tag_events bound to call_id and right-channel utterance_seq == 2.
	events, err := pg.ListTagEvents(ctx, tid, ent.ID, 10)
	if err != nil || len(events) == 0 {
		t.Fatalf("ListTagEvents: err=%v len=%d", err, len(events))
	}
	ev0 := events[0]
	if ev0.CallID != call1.ID || ev0.ActorKind != "postcall_auto" {
		t.Fatalf("unexpected tag_event: call_id=%q actor_kind=%q", ev0.CallID, ev0.ActorKind)
	}
	if ev0.UtteranceSeq == nil || *ev0.UtteranceSeq != 2 {
		t.Fatalf("expected tag_event utterance_seq=2, got %v", ev0.UtteranceSeq)
	}
	if strings.TrimSpace(ev0.Quote) == "" {
		t.Fatalf("expected non-empty quote in tag_event")
	}

	// 3. Verify brief carries synced tags.
	briefs, err := pg.ListBriefsFiltered(ctx, tid, store.BriefFilter{CallID: call1.ID, Limit: 5})
	if err != nil || len(briefs) == 0 {
		t.Fatalf("ListBriefsFiltered: err=%v len=%d", err, len(briefs))
	}
	briefTagStr := strings.Join(briefs[0].Tags, ",")
	if !strings.Contains(briefTagStr, "高意向") || !strings.Contains(briefTagStr, "需人工回电") {
		t.Fatalf("expected brief tags to include 高意向 & 需人工回电, got %v", briefs[0].Tags)
	}

	// 4. Verify outbox carries CallCompletedEvent tag deltas AND TopicCallEscalate (tag_escalated).
	var (
		sawCompleted bool
		sawEscalate  bool
	)
	if err := pg.WithTx(ctx, tid, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, `
			SELECT topic, payload::text
			FROM outbox
			WHERE tenant_id = $1
			ORDER BY id ASC
		`, tid)
		if qErr != nil {
			return qErr
		}
		defer rows.Close()
		for rows.Next() {
			var topic, raw string
			if sErr := rows.Scan(&topic, &raw); sErr != nil {
				return sErr
			}
			switch topic {
			case outbox.TopicCallCompleted:
				var ce outbox.CallCompletedEvent
				if uErr := json.Unmarshal([]byte(raw), &ce); uErr != nil {
					return uErr
				}
				if ce.CallID == call1.ID {
					sawCompleted = true
					joined := strings.Join(ce.AddedTags, ",")
					if !strings.Contains(joined, "高意向") || !strings.Contains(joined, "需人工回电") {
						return fmt.Errorf("CallCompletedEvent missing tags: added=%v current=%v", ce.AddedTags, ce.CurrentTags)
					}
				}
			case outbox.TopicCallEscalate:
				var ee outbox.EscalationEvent
				if uErr := json.Unmarshal([]byte(raw), &ee); uErr != nil {
					return uErr
				}
				if ee.CallID == call1.ID {
					sawEscalate = true
					if ee.TriggerKind != "tag_escalated" {
						return fmt.Errorf("expected TriggerKind=tag_escalated, got %q", ee.TriggerKind)
					}
					joined := strings.Join(ee.AddedTags, ",")
					if !strings.Contains(joined, "需人工回电") {
						return fmt.Errorf("EscalationEvent missing 需人工回电 in added_tags=%v", ee.AddedTags)
					}
				}
			}
		}
		return rows.Err()
	}); err != nil {
		t.Fatalf("verify outbox events: %v", err)
	}
	if !sawCompleted {
		t.Fatalf("expected call_completed outbox event for %s", call1.ID)
	}
	if !sawEscalate {
		t.Fatalf("expected call_escalate outbox event triggered by tag_escalated for %s", call1.ID)
	}

	// 5. Verify second call from the same phone injects updated tags into CompileRolePrompt at Turn 0.
	ent2, created2, err := pg.EnsureEntryByPhone(ctx, tid, phone, "来电客户")
	if err != nil {
		t.Fatalf("second call EnsureEntryByPhone: %v", err)
	}
	if created2 {
		t.Fatalf("expected second call to reuse existing entry %s", ent.ID)
	}
	meta2 := mediaSessionMeta{
		Direction: "inbound",
		DeptID:    dept.ID,
		Caller:    phone,
		Callee:    "02188889999",
	}
	sp2 := srv.resolveCallSpeechProfile(ctx, tid, meta2)
	cc2 := buildCallContext(meta2, &ent2, nil, &briefs[0])
	applyCallContext(&sp2, cc2)
	srv.loadCallSessionSpec(ctx, tid, meta2, &sp2, &ent2, dept.ID)
	if !strings.Contains(sp2.RolePrompt, "高意向") || !strings.Contains(sp2.RolePrompt, "需人工回电") {
		t.Fatalf("expected Turn-0 RolePrompt on second call to contain 高意向 and 需人工回电, got:\n%s", sp2.RolePrompt)
	}
}
