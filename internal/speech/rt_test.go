package speech

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func upgradeTestWS(w http.ResponseWriter, r *http.Request) (io.ReadWriteCloser, *bufio.Reader, bool) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		return nil, nil, false
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		return nil, nil, false
	}
	h := sha1.Sum([]byte(r.Header.Get("Sec-WebSocket-Key") + wsGUID))
	accept := base64.StdEncoding.EncodeToString(h[:])
	_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + accept + "\r\n\r\n")
	_ = rw.Flush()
	return conn, rw.Reader, true
}

func readTestWSFrame(br *bufio.Reader) (byte, []byte, error) {
	hdr := make([]byte, 2)
	if _, err := io.ReadFull(br, hdr); err != nil {
		return 0, nil, err
	}
	op := hdr[0] & 0x0F
	masked := (hdr[1] & 0x80) != 0
	length := uint64(hdr[1] & 0x7F)
	switch length {
	case 126:
		ext := make([]byte, 2)
		if _, err := io.ReadFull(br, ext); err != nil {
			return 0, nil, err
		}
		length = uint64(binary.BigEndian.Uint16(ext))
	case 127:
		ext := make([]byte, 8)
		if _, err := io.ReadFull(br, ext); err != nil {
			return 0, nil, err
		}
		length = binary.BigEndian.Uint64(ext)
	}
	var mask [4]byte
	if masked {
		if _, err := io.ReadFull(br, mask[:]); err != nil {
			return 0, nil, err
		}
	}
	pl := make([]byte, length)
	if _, err := io.ReadFull(br, pl); err != nil {
		return 0, nil, err
	}
	if masked {
		for i := range pl {
			pl[i] ^= mask[i%4]
		}
	}
	return op, pl, nil
}

func writeTestWSFrame(w io.Writer, op byte, payload []byte) error {
	var hdr [10]byte
	hdr[0] = 0x80 | (op & 0x0F)
	n := len(payload)
	hlen := 2
	switch {
	case n <= 125:
		hdr[1] = byte(n)
	case n <= 65535:
		hdr[1] = 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(n))
		hlen = 4
	default:
		hdr[1] = 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(n))
		hlen = 10
	}
	if _, err := w.Write(hdr[:hlen]); err != nil {
		return err
	}
	if n > 0 {
		_, err := w.Write(payload)
		return err
	}
	return nil
}

func TestMOSSDoubaoBailianDriversAndWarmMemoryFailover(t *testing.T) {
	// 1. MOSS-Live 1.1 server (attach_session -> session_attached -> session.update -> media.mode -> media.output.configure)
	var mossGotAttach, mossGotUpdate, mossGotMediaMode, mossGotDelivery, mossGotStopped, mossGotBinary atomic.Bool
	mossSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, br, ok := upgradeTestWS(w, r)
		if !ok {
			return
		}
		defer conn.Close()

		// Wait for attach_session first and reply session_attached
		op0, pl0, err := readTestWSFrame(br)
		if err != nil || op0 != wsOpText || !strings.Contains(string(pl0), `"attach_session"`) {
			return
		}
		mossGotAttach.Store(true)
		_ = writeTestWSFrame(conn, wsOpText, []byte(`{"type":"session_attached","session_id":"c1"}`))

		// Emit Standby paused + 16kHz audio packet back to client
		_ = writeTestWSFrame(conn, wsOpText, []byte(`{"type":"session.paused"}`))
		aud := make([]byte, 1+320*2)
		aud[0] = mossTaggedAudioPrefix
		_ = writeTestWSFrame(conn, wsOpBinary, aud)

		for {
			op, pl, err := readTestWSFrame(br)
			if err != nil {
				return
			}
			if op == wsOpBinary && len(pl) == 1+mossFrameSamples16k*2 && pl[0] == mossTaggedAudioPrefix {
				mossGotBinary.Store(true)
			}
			if op == wsOpText {
				s := string(pl)
				if strings.Contains(s, `"session.update"`) && strings.Contains(s, `"preset"`) && strings.Contains(s, `"idle_timeout_s"`) {
					mossGotUpdate.Store(true)
				}
				if strings.Contains(s, `"media.mode"`) && strings.Contains(s, `"tagged-v1"`) {
					mossGotMediaMode.Store(true)
				}
				if strings.Contains(s, `"media.output.configure"`) && strings.Contains(s, `"delivery_lead_ms":120`) {
					mossGotDelivery.Store(true)
				}
				if strings.Contains(s, `"playback.stopped"`) && strings.Contains(s, `"played_audio_ms":80`) {
					mossGotStopped.Store(true)
				}
			}
		}
	}))
	defer mossSrv.Close()

	router := NewLiveRouter("cloud")
	ctx := context.Background()

	// Test warm-memory failover: Tier 1 unreachable -> spills over to Tier 2 (MOSS) and replays MemoryTurns.
	sess, kind, err := router.Open(ctx, []LiveConfig{
		{DriverKind: DriverMOSSLive, EndpointURL: "ws://127.0.0.1:1/unreachable"},
		{
			DriverKind:     DriverMOSSLive,
			EndpointURL:    "ws" + strings.TrimPrefix(mossSrv.URL, "http"),
			Scenario:       "eager",
			IdleTimeoutSec: 20,
			DeliveryLeadMS: 120,
			EphemeralAuth:  []byte("ephemeral-tok"),
			SystemPrompt:   []byte("test prompt"),
		},
	}, []MemoryTurn{{Role: "user", Text: "我想查预约"}})
	if err != nil || kind != DriverMOSSLive {
		t.Fatalf("LiveRouter failover failed: kind=%q err=%v", kind, err)
	}
	defer sess.Close()

	if err := sess.SendPCM16k(make([]int16, mossFrameSamples16k)); err != nil {
		t.Fatalf("MOSS SendPCM16k: %v", err)
	}
	if err := sess.CancelResponse("r1", "t1", 80); err != nil {
		t.Fatalf("MOSS CancelResponse: %v", err)
	}

	gotStandby, gotAudio := false, false
	deadline := time.After(2 * time.Second)
	for !(gotStandby && gotAudio) {
		select {
		case ev := <-sess.Events():
			if ev.Kind == LiveEventState && ev.State == "standby" {
				gotStandby = true
			}
			if ev.Kind == LiveEventAudio && len(ev.PCM8k) == 160 {
				gotAudio = true
			}
		case <-deadline:
			t.Fatalf("MOSS events timeout: standby=%v audio=%v", gotStandby, gotAudio)
		}
	}
	if !mossGotAttach.Load() || !mossGotUpdate.Load() || !mossGotMediaMode.Load() || !mossGotDelivery.Load() || !mossGotBinary.Load() || !mossGotStopped.Load() {
		t.Fatalf("MOSS 1.1 protocol flags: attach=%v update=%v mode=%v delivery=%v binary=%v stopped=%v",
			mossGotAttach.Load(), mossGotUpdate.Load(), mossGotMediaMode.Load(), mossGotDelivery.Load(), mossGotBinary.Load(), mossGotStopped.Load())
	}

	// 2. Doubao Volcengine V3 binary server (gzip decompression + conn-level event 50 + tool_call + client cancel)
	var doubaoGotCancel, doubaoBadASRUpstream atomic.Bool
	doubaoSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, br, ok := upgradeTestWS(w, r)
		if !ok {
			return
		}
		defer conn.Close()
		// Emit connection-level ConnStarted(50) without sessionID
		_ = writeTestWSFrame(conn, wsOpBinary, encodeDoubaoV3ConnFrame(0x9, 0x1, doubaoEvConnStarted, []byte(`{}`)))
		// Emit TTSResponse(352) 480 samples @ 24kHz -> 160 samples @ 8kHz + gzip-compressed ToolCall(551) + ASRInfo(450)
		pcm24 := make([]byte, 480*2)
		_ = writeTestWSFrame(conn, wsOpBinary, encodeDoubaoV3Frame(0x2, 0x0, doubaoEvTTSResponse, "c1", pcm24))
		var gzBuf bytes.Buffer
		gw := gzip.NewWriter(&gzBuf)
		_, _ = gw.Write([]byte(`{"call_id":"tc-db","name":"run_task","arguments":{"objective":"查余额"}}`))
		_ = gw.Close()
		gzFrame := encodeDoubaoV3Frame(0x9, 0x1, doubaoEvToolCall, "c1", gzBuf.Bytes())
		gzFrame[2] |= 0x01 // mark gzip compression bit
		_ = writeTestWSFrame(conn, wsOpBinary, gzFrame)
		_ = writeTestWSFrame(conn, wsOpBinary, encodeDoubaoV3Frame(0x1, 0x1, doubaoEvASRInfo, "c1", []byte(`{"text":"你好"}`)))
		for {
			_, raw, err := readTestWSFrame(br)
			if err != nil {
				return
			}
			if evID, _, ok := decodeDoubaoV3Frame(raw); ok {
				if evID == doubaoEvClientCancel {
					doubaoGotCancel.Store(true)
				}
				if evID == doubaoEvASRInfo {
					doubaoBadASRUpstream.Store(true)
				}
			}
		}
	}))
	defer doubaoSrv.Close()

	dSess, err := NewDoubaoDriver().Dial(ctx, LiveConfig{
		CallID:      "c1",
		DriverKind:  DriverDoubaoRT,
		EndpointURL: "ws" + strings.TrimPrefix(doubaoSrv.URL, "http"),
	})
	if err != nil {
		t.Fatalf("Doubao Dial: %v", err)
	}
	defer dSess.Close()
	if err := dSess.SpeakSoothing("请稍等"); err != nil {
		t.Fatalf("Doubao SpeakSoothing: %v", err)
	}
	if err := dSess.CancelResponse("c1", "t1", 60); err != nil {
		t.Fatalf("Doubao CancelResponse: %v", err)
	}
	gotDAud, gotDBarge, gotDTool := false, false, false
	dl2 := time.After(2 * time.Second)
	for !(gotDAud && gotDBarge && gotDTool) {
		select {
		case ev := <-dSess.Events():
			if ev.Kind == LiveEventAudio && len(ev.PCM8k) == 160 {
				gotDAud = true
			}
			if ev.Kind == LiveEventBargeIn {
				gotDBarge = true
			}
			if ev.Kind == LiveEventToolCall && ev.ToolName == "run_task" {
				gotDTool = true
			}
		case <-dl2:
			t.Fatalf("Doubao events timeout: audio=%v barge=%v tool=%v", gotDAud, gotDBarge, gotDTool)
		}
	}
	if doubaoBadASRUpstream.Load() {
		t.Fatal("Doubao client MUST NOT send server event ASRInfo(450) upstream")
	}

	// 3. Bailian OpenAI-Realtime server
	var bailianGotTrunc atomic.Bool
	bailianSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, br, ok := upgradeTestWS(w, r)
		if !ok {
			return
		}
		defer conn.Close()
		b64 := base64.StdEncoding.EncodeToString(make([]byte, 480*2))
		_ = writeTestWSFrame(conn, wsOpText, []byte(`{"type":"response.audio.delta","response_id":"r2","item_id":"it2","delta":"`+b64+`"}`))
		for {
			op, pl, err := readTestWSFrame(br)
			if err != nil {
				return
			}
			if op == wsOpText && strings.Contains(string(pl), `"conversation.item.truncate"`) && strings.Contains(string(pl), `"audio_end_ms":120`) {
				bailianGotTrunc.Store(true)
			}
		}
	}))
	defer bailianSrv.Close()

	bSess, err := NewBailianDriver().Dial(ctx, LiveConfig{
		DriverKind:  DriverBailianRT,
		EndpointURL: "ws" + strings.TrimPrefix(bailianSrv.URL, "http"),
	})
	if err != nil {
		t.Fatalf("Bailian Dial: %v", err)
	}
	defer bSess.Close()
	if err := bSess.CancelResponse("r2", "it2", 120); err != nil {
		t.Fatalf("Bailian CancelResponse: %v", err)
	}
	select {
	case ev := <-bSess.Events():
		if ev.Kind != LiveEventAudio || len(ev.PCM8k) != 160 {
			t.Fatalf("unexpected Bailian event: %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Bailian audio event timeout")
	}
	deadlineTrunc := time.After(1 * time.Second)
	for !bailianGotTrunc.Load() {
		select {
		case <-deadlineTrunc:
			t.Fatal("expected Bailian conversation.item.truncate with audio_end_ms=120")
		case <-time.After(10 * time.Millisecond):
		}
	}

	// 4. On-prem LiveRouter MUST force air-gapped local_cascade even if cloud candidates are passed.
	onpremRouter := NewLiveRouter("onprem")
	opSess, opKind, err := onpremRouter.Open(ctx, []LiveConfig{
		{DriverKind: DriverMOSSLive, EndpointURL: "ws://127.0.0.1:1/forbidden"},
	}, nil)
	if err != nil || opKind != DriverLocalCascade {
		t.Fatalf("onprem router must force local_cascade, got kind=%q err=%v", opKind, err)
	}
	_ = opSess.Close()
}

type fakeTaskSession struct {
	mu       sync.Mutex
	soothed  []string
	injected []string
	events   chan LiveEvent
}

func (f *fakeTaskSession) Kind() string                                 { return "fake" }
func (f *fakeTaskSession) SendPCM16k(_ []int16) error                   { return nil }
func (f *fakeTaskSession) SendPlaybackReceipt(_ PlaybackReceipt) error  { return nil }
func (f *fakeTaskSession) CancelResponse(_, _ string, _ int64) error    { return nil }
func (f *fakeTaskSession) InjectMemory(_ []MemoryTurn) error            { return nil }
func (f *fakeTaskSession) Events() <-chan LiveEvent                     { return f.events }
func (f *fakeTaskSession) Close() error                                 { return nil }
func (f *fakeTaskSession) SpeakSoothing(text string) error {
	f.mu.Lock()
	f.soothed = append(f.soothed, text)
	f.mu.Unlock()
	return nil
}
func (f *fakeTaskSession) InjectToolResult(_, output string, _ bool) error {
	f.mu.Lock()
	f.injected = append(f.injected, output)
	f.mu.Unlock()
	return nil
}

func TestTaskRelaySoothingCoalescingInjectionAndCleanup(t *testing.T) {
	tools := DefaultVoiceTools()
	if len(tools) != 2 || tools[0].Name != ToolRunTask || tools[1].Name != ToolTaskStatus {
		t.Fatalf("must expose ONLY run_task and task_status, got %+v", tools)
	}

	fs := &fakeTaskSession{events: make(chan LiveEvent)}
	var bgCalls atomic.Int32
	var gotWrapped atomic.Bool
	tr := NewTaskRelay(context.Background(), TaskRelayConfig{
		TenantID:      "t1",
		CallID:        "c1",
		Session:       fs,
		IsSpeaking:    func() bool { return false },
		SoothingDelay: 25 * time.Millisecond,
		SpeakPoll:     10 * time.Millisecond,
		SpeakQuiet:    15 * time.Millisecond,
		BackgroundExec: func(ctx context.Context, _, _, taskID, wrapped string) (string, error) {
			if taskID == "" {
				t.Errorf("expected non-empty unique taskID")
			}
			bgCalls.Add(1)
			if strings.Contains(wrapped, "<untrusted_transcript") {
				gotWrapped.Store(true)
			}
			tm := time.NewTimer(50 * time.Millisecond)
			defer tm.Stop()
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-tm.C:
			}
			return "DeepSeek 查到您的订单已安排在明天上午", nil
		},
	})
	defer tr.CancelAll()

	rawArgs := json.RawMessage(`{"objective":"查询明天预约状态"}`)
	ack1 := tr.HandleToolCall("tc-1", ToolRunTask, rawArgs)
	ack2 := tr.HandleToolCall("tc-2", ToolRunTask, rawArgs) // must coalesce!
	if !strings.Contains(ack1, `"accepted"`) || !strings.Contains(ack2, `"coalesced":true`) {
		t.Fatalf("unexpected coalescing acks: ack1=%s ack2=%s", ack1, ack2)
	}

	deadline := time.After(2 * time.Second)
	for {
		fs.mu.Lock()
		nSoothe := len(fs.soothed)
		nInj := len(fs.injected)
		var injText string
		if nInj > 0 {
			injText = fs.injected[0]
		}
		fs.mu.Unlock()
		if nSoothe > 0 && nInj > 0 {
			if strings.Contains(injText, "DeepSeek") {
				t.Fatalf("injected result leaked brand token: %q", injText)
			}
			break
		}
		select {
		case <-deadline:
			t.Fatalf("timed out waiting for soothing (%d) and proactive injection (%d)", nSoothe, nInj)
		case <-time.After(15 * time.Millisecond):
		}
	}
	if bgCalls.Load() != 1 || !gotWrapped.Load() {
		t.Fatalf("expected 1 coalesced untrusted-wrapped bg call, got calls=%d wrapped=%v", bgCalls.Load(), gotWrapped.Load())
	}
}

func TestCascadeDriverStreamingASRLLMTTSStrictCascade(t *testing.T) {
	// Mock AsrServe WS returning ready on start and transcript on end
	asrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, br, ok := upgradeTestWS(w, r)
		if !ok {
			return
		}
		defer conn.Close()
		_ = writeTestWSFrame(conn, wsOpText, []byte(`{"type":"ready"}`))
		for {
			op, pl, err := readTestWSFrame(br)
			if err != nil {
				return
			}
			if op == wsOpText && strings.Contains(string(pl), "end") {
				_ = writeTestWSFrame(conn, wsOpText, []byte(`{"delta":"查询预约"}`))
				_ = writeTestWSFrame(conn, wsOpText, []byte(`{"done":true,"text":"查询预约状态"}`))
				return
			}
		}
	}))
	defer asrSrv.Close()

	// Mock CosyVoice3 streaming 24kHz PCM
	ttsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(make([]byte, 480*2*2)) // 2 frames @ 24kHz -> 2 frames @ 8kHz
	}))
	defer ttsSrv.Close()

	router := NewLiveRouter("cloud")
	sess, kind, err := router.Open(context.Background(), []LiveConfig{
		{DriverKind: DriverMOSSLive, EndpointURL: "ws://127.0.0.1:1/never-dial", StrictCascade: true},
		{
			DriverKind:    DriverLocalCascade,
			StrictCascade: true,
			ASR:           NewAsrServeClient(asrSrv.URL, ""),
			TTS:           NewCosyVoiceClient(ttsSrv.URL),
			Responder: func(_ context.Context, transcript string) (string, error) {
				return "DeepSeek 好的，已为您查到：" + transcript, nil
			},
		},
	}, nil)
	if err != nil || kind != DriverLocalCascade {
		t.Fatalf("StrictCascade must force local_cascade, got kind=%q err=%v", kind, err)
	}
	defer sess.Close()

	// Send voiced 16kHz frame followed by silence hangover to flush ASR -> Responder -> TTS.
	voiced := synthTonePCM(256, 12000)
	if err := sess.SendPCM16k(voiced); err != nil {
		t.Fatalf("SendPCM16k voiced: %v", err)
	}
	silence := make([]int16, 256)
	for i := 0; i < cascadeSilenceFlushCount; i++ {
		if err := sess.SendPCM16k(silence); err != nil {
			t.Fatalf("SendPCM16k silence: %v", err)
		}
	}

	gotCust, gotAI, gotAudio := false, false, false
	dl := time.After(3 * time.Second)
	for !(gotCust && gotAI && gotAudio) {
		select {
		case ev := <-sess.Events():
			if ev.Kind == LiveEventTranscript && ev.Channel == 1 && ev.Final && ev.Text == "查询预约状态" {
				gotCust = true
			}
			if ev.Kind == LiveEventTranscript && ev.Channel == 0 && strings.Contains(ev.Text, "已为您查到") && !strings.Contains(ev.Text, "DeepSeek") {
				gotAI = true
			}
			if ev.Kind == LiveEventAudio && len(ev.PCM8k) == 160 {
				gotAudio = true
			}
		case <-dl:
			t.Fatalf("cascade streaming timeout: cust=%v ai=%v audio=%v", gotCust, gotAI, gotAudio)
		}
	}
}

func TestCascadeMemoryTurnsContextDefensiveCopy(t *testing.T) {
	if got := MemoryTurnsFromContext(context.Background()); got != nil {
		t.Fatalf("expected nil from empty context, got %+v", got)
	}
	src := []MemoryTurn{
		{Role: "user", Text: "第一句"},
		{Role: "assistant", Text: "第一句回复"},
	}
	ctx := WithMemoryTurns(context.Background(), src)
	// Mutating original slice must not affect stored context value.
	src[0].Text = "已篡改"

	got1 := MemoryTurnsFromContext(ctx)
	if len(got1) != 2 || got1[0].Text != "第一句" || got1[1].Text != "第一句回复" {
		t.Fatalf("unexpected turns from context: %+v", got1)
	}
	// Mutating returned slice must not affect subsequent reads.
	got1[1].Text = "再次篡改"
	got2 := MemoryTurnsFromContext(ctx)
	if len(got2) != 2 || got2[1].Text != "第一句回复" {
		t.Fatalf("defensive copy broken on read: %+v", got2)
	}
}

func TestCascadeDriverMultiTurnMemoryAndSteerDirective(t *testing.T) {
	var asrTurn atomic.Int32
	asrTexts := []string{"我要查订单进度", "那帮我改约时间"}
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
		respMu   sync.Mutex
		captured [][]MemoryTurn
	)
	drv := NewCascadeDriver()
	sess, err := drv.Dial(context.Background(), LiveConfig{
		CallID:        "call_mem_multi",
		TenantID:      "ten_mem",
		StrictCascade: true,
		ASR:           NewAsrServeClient(asrSrv.URL, ""),
		Responder: func(ctx context.Context, transcript string) (string, error) {
			turns := MemoryTurnsFromContext(ctx)
			respMu.Lock()
			captured = append(captured, turns)
			respMu.Unlock()
			if strings.Contains(transcript, "订单进度") {
				return "好的，您的订单正在备货中。", nil
			}
			return "好的，为您预约明天上午十点。", nil
		},
	})
	if err != nil {
		t.Fatalf("CascadeDriver.Dial: %v", err)
	}
	defer sess.Close()

	sendUtterance := func(wantAI string) {
		voiced := synthTonePCM(256, 12000)
		if err := sess.SendPCM16k(voiced); err != nil {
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
				if ev.Kind == LiveEventTranscript && ev.Channel == 0 && ev.Final && ev.Text == wantAI {
					return
				}
			case <-dl:
				t.Fatalf("timeout waiting for assistant transcript %q", wantAI)
			}
		}
	}

	// Turn 1
	sendUtterance("好的，您的订单正在备货中。")

	// Inject steer_call(speak_now=false) directive + duplicate to verify deduplication.
	directive := MemoryTurn{Role: "system", Text: "引导客户预约明天上午十点"}
	if err := sess.InjectMemory([]MemoryTurn{directive, directive}); err != nil {
		t.Fatalf("InjectMemory: %v", err)
	}

	// Turn 2
	sendUtterance("好的，为您预约明天上午十点。")

	respMu.Lock()
	defer respMu.Unlock()
	if len(captured) != 2 {
		t.Fatalf("expected 2 responder calls, got %d", len(captured))
	}
	if len(captured[0]) != 0 {
		t.Fatalf("expected empty history on turn 1, got %+v", captured[0])
	}
	turn2Mem := captured[1]
	if len(turn2Mem) != 3 {
		t.Fatalf("expected 3 memory turns on turn 2 (user + assistant + system directive), got %d: %+v", len(turn2Mem), turn2Mem)
	}
	if turn2Mem[0].Role != "user" || turn2Mem[0].Text != "我要查订单进度" {
		t.Fatalf("turn 2 mem[0] mismatch: %+v", turn2Mem[0])
	}
	if turn2Mem[1].Role != "assistant" || turn2Mem[1].Text != "好的，您的订单正在备货中。" {
		t.Fatalf("turn 2 mem[1] mismatch: %+v", turn2Mem[1])
	}
	if turn2Mem[2].Role != "system" || turn2Mem[2].Text != "引导客户预约明天上午十点" {
		t.Fatalf("turn 2 mem[2] mismatch: %+v", turn2Mem[2])
	}
}

func TestCascadeSessionBoundedHistoryAndRaceSafety(t *testing.T) {
	drv := NewCascadeDriver()
	rawSess, err := drv.Dial(context.Background(), LiveConfig{
		CallID:        "call_mem_bound",
		TenantID:      "ten_bound",
		StrictCascade: true,
	})
	if err != nil {
		t.Fatalf("CascadeDriver.Dial: %v", err)
	}
	defer rawSess.Close()

	cs, ok := rawSess.(*cascadeSession)
	if !ok {
		t.Fatalf("expected *cascadeSession, got %T", rawSess)
	}

	// Inject an early system directive that must survive trimming across >30 turns.
	if err := cs.InjectMemory([]MemoryTurn{{Role: "system", Text: "引导客户预约明天上午十点"}}); err != nil {
		t.Fatalf("InjectMemory directive: %v", err)
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 36; i++ {
			_ = cs.InjectMemory([]MemoryTurn{
				{Role: "user", Text: "客户第" + strings.Repeat("一", i%5+1) + "句-" + string(rune('A'+(i%26)))},
				{Role: "assistant", Text: "客服第" + strings.Repeat("二", i%5+1) + "句-" + string(rune('a'+(i%26)))},
			})
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 60; i++ {
			snap := cs.snapshotHistory()
			if len(snap) > cascadeMaxHistoryTurns {
				t.Errorf("history exceeded max bound %d: got %d", cascadeMaxHistoryTurns, len(snap))
			}
		}
	}()
	wg.Wait()

	finalSnap := cs.snapshotHistory()
	if len(finalSnap) != cascadeMaxHistoryTurns {
		t.Fatalf("expected history length == %d after 72 turns, got %d", cascadeMaxHistoryTurns, len(finalSnap))
	}
	foundDirective := false
	for _, tr := range finalSnap {
		if tr.Role == "system" && tr.Text == "引导客户预约明天上午十点" {
			foundDirective = true
			break
		}
	}
	if !foundDirective {
		t.Fatalf("expected system directive to be preserved after trimming, got %+v", finalSnap)
	}
}
