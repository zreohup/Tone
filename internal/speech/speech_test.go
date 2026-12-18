package speech

import (
	"bufio"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"tone/internal/audio"
)

func TestGuardEngineDoubleArrayNegationAliasesAndHotReload(t *testing.T) {
	var flushed atomic.Int32
	engine := NewGuardEngine(func(al GuardAlert) {
		flushed.Add(1)
	})

	rules := []GuardRule{
		{
			ID:       "g1",
			Code:     "regulator",
			Phrases:  []string{"投诉工信部", "投诉"},
			Aliases:  []string{"tousu", "头诉"},
			Action:   "flush_transfer",
			Priority: 100,
			Enabled:  true,
		},
		{
			ID:       "g2",
			Code:     "handover",
			Phrases:  []string{"转人工"},
			Action:   "flush_transfer",
			Priority: 80,
			Enabled:  true,
		},
		{
			ID:       "g3",
			Code:     "discomfort",
			Phrases:  []string{"不舒服"},
			Action:   "flush_transfer",
			Priority: 70,
			Enabled:  true,
		},
	}

	reloadStart := time.Now()
	if err := engine.Reload(rules); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if time.Since(reloadStart) >= 100*time.Millisecond {
		t.Fatalf("Reload exceeded <100ms SLA")
	}

	// 1. Negation exemptions in 4-char prefix window: 没有 / 并无 / 不 / 未出现
	exemptCases := []string{
		"我没有投诉你们的意思",
		"我并无投诉打算",
		"暂时不转人工处理",
		"目前未出现不舒服",
		"我完全没有不舒服",
	}
	for _, txt := range exemptCases {
		res := engine.EvaluatePartial("c1", txt)
		if res.FlushTransfer {
			t.Fatalf("expected negation exemption for %q, got FlushTransfer=true (%+v)", txt, res.Hits)
		}
		if len(res.Hits) == 0 || !res.Hits[0].Exempted || res.Hits[0].Action != "observe" {
			t.Fatalf("expected exempted observe hit for %q, got %+v", txt, res.Hits)
		}
	}

	// 2. Double negation must NOT be exempted!
	dbl := engine.EvaluatePartial("c1", "并非没有投诉问题")
	if !dbl.FlushTransfer {
		t.Fatalf("expected double negation to preserve FlushTransfer, got %+v", dbl)
	}

	// 3. Homophone/pinyin alias trigger ("头诉" / "tousu").
	hom := engine.EvaluatePartial("c1", "再不处理我就去头诉")
	if !hom.FlushTransfer {
		t.Fatalf("expected homophone alias match to trigger FlushTransfer")
	}

	// 4. Performance check: <30us per 80ms Partial-ASR fragment.
	frag := "如果今天不给我解决我就要投诉工信部"
	// Warm CPU cache once.
	_ = engine.EvaluatePartial("c2", frag)
	const iters = 200
	t0 := time.Now()
	for i := 0; i < iters; i++ {
		r := engine.EvaluatePartial("c2", frag)
		if !r.FlushTransfer {
			t.Fatalf("expected flush on %q", frag)
		}
	}
	avgUS := float64(time.Since(t0).Microseconds()) / iters
	if avgUS >= 30.0 {
		t.Fatalf("average Partial-ASR scan = %.2f us, violates <30us SLA", avgUS)
	}

	// 5. Atomic hot-reload adds new phrase immediately with zero lock contention.
	rules = append(rules, GuardRule{
		ID:       "g4",
		Code:     "media",
		Phrases:  []string{"找记者曝光"},
		Action:   "flush_transfer",
		Priority: 95,
		Enabled:  true,
	})
	if err := engine.Reload(rules); err != nil {
		t.Fatalf("hot Reload: %v", err)
	}
	hotRes := engine.EvaluatePartial("c3", "我要找记者曝光")
	if !hotRes.FlushTransfer {
		t.Fatalf("hot-reloaded rule did not fire")
	}
	if flushed.Load() == 0 {
		t.Fatalf("expected onFlush callback to have fired")
	}
}

func acceptTestWebSocket(w http.ResponseWriter, r *http.Request) (*bufio.ReadWriter, netConnCloser, error) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		return nil, nil, fmt.Errorf("hijack unsupported")
	}
	key := r.Header.Get("Sec-WebSocket-Key")
	h := sha1.Sum([]byte(key + wsGUID))
	accept := base64.StdEncoding.EncodeToString(h[:])

	conn, rw, err := hj.Hijack()
	if err != nil {
		return nil, nil, err
	}
	fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", accept)
	if err := rw.Flush(); err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	return rw, conn, nil
}

type netConnCloser interface {
	Close() error
}

func readMaskedClientWSFrame(br *bufio.Reader) (byte, []byte, error) {
	var h2 [2]byte
	if _, err := io.ReadFull(br, h2[:]); err != nil {
		return 0, nil, err
	}
	op := h2[0] & 0x0F
	masked := (h2[1] & 0x80) != 0
	pLen := uint64(h2[1] & 0x7F)
	switch pLen {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(br, ext[:]); err != nil {
			return 0, nil, err
		}
		pLen = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(br, ext[:]); err != nil {
			return 0, nil, err
		}
		pLen = binary.BigEndian.Uint64(ext[:])
	}
	var mask [4]byte
	if masked {
		if _, err := io.ReadFull(br, mask[:]); err != nil {
			return 0, nil, err
		}
	}
	payload := make([]byte, int(pLen))
	if _, err := io.ReadFull(br, payload); err != nil {
		return 0, nil, err
	}
	if masked {
		for i := range payload {
			payload[i] ^= mask[i%4]
		}
	}
	return op, payload, nil
}

func writeServerWSFrame(bw *bufio.Writer, op byte, payload []byte) error {
	var hdr [10]byte
	hdr[0] = 0x80 | op
	n := len(payload)
	idx := 2
	switch {
	case n <= 125:
		hdr[1] = byte(n)
	case n <= 65535:
		hdr[1] = 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(n))
		idx = 4
	default:
		hdr[1] = 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(n))
		idx = 10
	}
	if _, err := bw.Write(hdr[:idx]); err != nil {
		return err
	}
	if _, err := bw.Write(payload); err != nil {
		return err
	}
	return bw.Flush()
}

func TestStreamingPipelineBudgetAndRedLineFlush(t *testing.T) {
	var returnRedLine atomic.Bool

	// Local test AsrServe WS + offline HTTP server.
	asrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/transcribe" {
			_, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"text":"动态口令九五二七"}`))
			return
		}
		if r.URL.Path != "/v1/stream" {
			http.NotFound(w, r)
			return
		}
		rw, conn, err := acceptTestWebSocket(w, r)
		if err != nil {
			return
		}
		defer conn.Close()

		// Read config frame.
		_, _, err = readMaskedClientWSFrame(rw.Reader)
		if err != nil {
			return
		}
		_ = writeServerWSFrame(rw.Writer, wsOpText, []byte(`{"ready":true,"session_id":"sess-1","protocol_version":1}`))

		for {
			op, payload, rErr := readMaskedClientWSFrame(rw.Reader)
			if rErr != nil || op == wsOpClose {
				return
			}
			if op == wsOpText && string(payload) == "end" {
				txt := "请问营业时间"
				if returnRedLine.Load() {
					txt = "我要投诉工信部"
				}
				ev, _ := json.Marshal(ASREvent{
					Delta:        txt,
					AudioMS:      160,
					InferenceMS:  12.0,
					Done:         true,
					Utterance:    0,
					UtteranceEnd: true,
					Text:         txt,
				})
				_ = writeServerWSFrame(rw.Writer, wsOpText, ev)
				return
			}
		}
	}))
	defer asrSrv.Close()

	// Local test CosyVoice3 streaming HTTP 24kHz PCM server.
	ttsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/inference_sft" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/octet-stream")
		fl, _ := w.(http.Flusher)
		pcmChunk := make([]byte, audio.FrameSamples24k20ms*2)
		for i := 0; i < audio.FrameSamples24k20ms; i++ {
			v := int16(8000.0 * math.Sin(2*math.Pi*1000*float64(i)/float64(audio.SampleRate24k)))
			binary.LittleEndian.PutUint16(pcmChunk[i*2:i*2+2], uint16(v))
		}
		for f := 0; f < 3; f++ {
			_, _ = w.Write(pcmChunk)
			if fl != nil {
				fl.Flush()
			}
		}
	}))
	defer ttsSrv.Close()

	guard := NewGuardEngine(nil)
	if err := guard.Reload([]GuardRule{{
		ID:       "r1",
		Code:     "reg",
		Phrases:  []string{"投诉工信部"},
		Action:   "flush_transfer",
		Priority: 100,
		Enabled:  true,
	}}); err != nil {
		t.Fatalf("guard Reload: %v", err)
	}

	pacer := audio.NewPacer(audio.PacerConfig{RingCapacity: 32})
	var braked atomic.Bool

	pipe := NewPipeline(PipelineConfig{
		CallID: "call-pipe-1",
		ASR:    NewAsrServeClient(asrSrv.URL, ""),
		TTS:    NewCosyVoiceClient(ttsSrv.URL),
		Guard:  guard,
		Pacer:  pacer,
		Responder: func(_ context.Context, transcript string) (string, float64, float64, error) {
			return "工作日上午九点到下午六点正常营业。", 15.0, 45.0, nil
		},
		OnBrake: func(_ context.Context, _ GuardAlert) {
			braked.Store(true)
		},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	// Offline transcribe sanity check.
	offTxt, err := pipe.cfg.ASR.TranscribeOffline(ctx, make([]int16, 1600), "challenge")
	if err != nil || offTxt != "动态口令九五二七" {
		t.Fatalf("TranscribeOffline = %q, err=%v", offTxt, err)
	}

	// Normal turns must stay well below 600ms P95 budget and populate Pacer with 8kHz G.711 frames.
	frame8k := make([]int16, audio.FrameSamples20ms)
	for i := 0; i < 10; i++ {
		lat, err := pipe.RunTurn(ctx, [][]int16{frame8k, frame8k}, 180.0, "")
		if err != nil {
			t.Fatalf("RunTurn %d: %v", i, err)
		}
		if lat.TotalFirstAudioMS >= float64(BudgetTargetMS()) {
			t.Fatalf("turn %d latency %.2f ms exceeded 600ms budget", i, lat.TotalFirstAudioMS)
		}
	}
	if p95 := pipe.P95FirstAudioMS(); p95 >= float64(BudgetTargetMS()) {
		t.Fatalf("P95 latency = %.2f ms, want < 600ms", p95)
	}
	if pacer.Queued() == 0 {
		t.Fatalf("expected TTS audio enqueued into Pacer")
	}

	// Red-line match must flush Pacer within <=15ms and trigger OnBrake!
	returnRedLine.Store(true)
	_, err = pipe.RunTurn(ctx, [][]int16{frame8k}, 180.0, "")
	if err != nil {
		t.Fatalf("RunTurn redline: %v", err)
	}
	if !braked.Load() || pacer.Queued() != 0 {
		t.Fatalf("expected brake triggered and pacer emptied, braked=%v queued=%d", braked.Load(), pacer.Queued())
	}
	if pipe.LastInterruptMS() >= 15.0 {
		t.Fatalf("Interrupt took %.2f ms, exceeds <=15ms SLA", pipe.LastInterruptMS())
	}
}

func TestGuardEngineRulesDeepCopy(t *testing.T) {
	var nilEngine *GuardEngine
	if got := nilEngine.Rules(); got != nil {
		t.Fatalf("nil engine Rules() = %+v, want nil", got)
	}

	eng := NewGuardEngine(nil)
	if got := eng.Rules(); got != nil {
		t.Fatalf("unloaded engine Rules() = %+v, want nil", got)
	}

	input := []GuardRule{
		{
			ID:       "r1",
			Code:     "redline_1",
			Phrases:  []string{"投诉工信部"},
			Aliases:  []string{"tousu"},
			Action:   "flush_transfer",
			Priority: 50,
			Enabled:  true,
		},
		{
			ID:       "r_disabled",
			Code:     "ignored",
			Phrases:  []string{"禁用词"},
			Action:   "observe",
			Priority: 10,
			Enabled:  false,
		},
	}
	if err := eng.Reload(input); err != nil {
		t.Fatalf("Reload: %v", err)
	}

	got := eng.Rules()
	if len(got) != 1 || got[0].ID != "r1" || len(got[0].Phrases) != 1 || len(got[0].Aliases) != 1 {
		t.Fatalf("unexpected Rules(): %+v", got)
	}

	// Mutating the returned slice and nested slices must not affect the engine snapshot.
	got[0].Code = "mutated_code"
	got[0].Phrases[0] = "mutated_phrase"
	got[0].Aliases[0] = "mutated_alias"
	got = append(got, GuardRule{ID: "extra"})

	again := eng.Rules()
	if len(again) != 1 {
		t.Fatalf("Rules() len after caller append = %d, want 1", len(again))
	}
	if again[0].Code != "redline_1" || again[0].Phrases[0] != "投诉工信部" || again[0].Aliases[0] != "tousu" {
		t.Fatalf("engine snapshot mutated via Rules() return value: %+v", again[0])
	}
	if res := eng.EvaluatePartial("c-copy", "投诉工信部"); !res.FlushTransfer {
		t.Fatalf("expected original phrase to keep triggering after caller mutation, got %+v", res)
	}
}
