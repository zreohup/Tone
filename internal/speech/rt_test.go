package speech

import (
	"bufio"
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
	// 1. MOSS Live tagged-v1 server
	var mossGotUpdate, mossGotDelivery, mossGotStopped, mossGotBinary atomic.Bool
	mossSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, br, ok := upgradeTestWS(w, r)
		if !ok {
			return
		}
		defer conn.Close()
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
				if strings.Contains(s, `"session.update"`) && strings.Contains(s, `"idle_timeout_s"`) {
					mossGotUpdate.Store(true)
				}
				if strings.Contains(s, `"delivery_lead_ms":120`) {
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
	if !mossGotUpdate.Load() || !mossGotDelivery.Load() || !mossGotBinary.Load() || !mossGotStopped.Load() {
		t.Fatalf("MOSS protocol flags: update=%v delivery=%v binary=%v stopped=%v",
			mossGotUpdate.Load(), mossGotDelivery.Load(), mossGotBinary.Load(), mossGotStopped.Load())
	}

	// 2. Doubao Volcengine V3 binary server
	doubaoSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, br, ok := upgradeTestWS(w, r)
		if !ok {
			return
		}
		defer conn.Close()
		// Emit TTSResponse(352) 480 samples @ 24kHz -> 160 samples @ 8kHz + ASRInfo(450)
		pcm24 := make([]byte, 480*2)
		_ = writeTestWSFrame(conn, wsOpBinary, encodeDoubaoV3Frame(0x2, 0x0, doubaoEvTTSResponse, "c1", pcm24))
		_ = writeTestWSFrame(conn, wsOpBinary, encodeDoubaoV3Frame(0x1, 0x1, doubaoEvASRInfo, "c1", []byte(`{"text":"你好"}`)))
		for {
			if _, _, err := readTestWSFrame(br); err != nil {
				return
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
	gotDAud, gotDBarge := false, false
	dl2 := time.After(2 * time.Second)
	for !(gotDAud && gotDBarge) {
		select {
		case ev := <-dSess.Events():
			if ev.Kind == LiveEventAudio && len(ev.PCM8k) == 160 {
				gotDAud = true
			}
			if ev.Kind == LiveEventBargeIn {
				gotDBarge = true
			}
		case <-dl2:
			t.Fatalf("Doubao events timeout: audio=%v barge=%v", gotDAud, gotDBarge)
		}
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
		BackgroundExec: func(ctx context.Context, _, _, wrapped string) (string, error) {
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
