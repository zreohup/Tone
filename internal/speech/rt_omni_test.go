package speech

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func makeSinePCM(sampleRate int, freqHz float64, durationMS int) []int16 {
	n := (sampleRate * durationMS) / 1000
	out := make([]int16, n)
	for i := 0; i < n; i++ {
		angle := 2.0 * math.Pi * freqHz * float64(i) / float64(sampleRate)
		out[i] = int16(12000.0 * math.Sin(angle))
	}
	return out
}

func TestParseLocalOmniExtra(t *testing.T) {
	cfgWS := ParseLocalOmniExtra(nil, "ws://10.0.0.8:8007/v1/realtime", false)
	if cfgWS.Transport != OmniTransportWSRealtime {
		t.Fatalf("ws auto transport = %q, want %q", cfgWS.Transport, OmniTransportWSRealtime)
	}
	if cfgWS.VoiceOut != OmniVoiceOutNativeAudio {
		t.Fatalf("auto voice_out (no custom voice) = %q, want %q", cfgWS.VoiceOut, OmniVoiceOutNativeAudio)
	}
	if cfgWS.SampleRate != 16000 {
		t.Fatalf("default sample_rate = %d, want 16000", cfgWS.SampleRate)
	}
	if cfgWS.OmniVoice != "Chelsie" {
		t.Fatalf("default omni_voice = %q, want Chelsie", cfgWS.OmniVoice)
	}

	cfgHTTP := ParseLocalOmniExtra(map[string]any{
		"transport":   "auto",
		"voice_out":   "auto",
		"sample_rate": float64(24000),
		"omni_voice":  "Ethan",
	}, "http://10.0.0.8:8000/v1", true)
	if cfgHTTP.Transport != OmniTransportHTTPAudio {
		t.Fatalf("http auto transport = %q, want %q", cfgHTTP.Transport, OmniTransportHTTPAudio)
	}
	if cfgHTTP.VoiceOut != OmniVoiceOutHybridTTS {
		t.Fatalf("auto voice_out (custom voice) = %q, want %q", cfgHTTP.VoiceOut, OmniVoiceOutHybridTTS)
	}
	if cfgHTTP.SampleRate != 24000 {
		t.Fatalf("sample_rate = %d, want 24000", cfgHTTP.SampleRate)
	}
	if cfgHTTP.OmniVoice != "Ethan" {
		t.Fatalf("omni_voice = %q, want Ethan", cfgHTTP.OmniVoice)
	}
}

func TestLocalOmniWSRealtimeDuplexAndBargeIn15ms(t *testing.T) {
	var (
		gotUpdate      atomic.Bool
		gotAudio16k    atomic.Bool
		gotCancel      atomic.Bool
		gotTruncate    atomic.Bool
		gotToolOutput  atomic.Bool
		truncateEndMS  atomic.Int64
		appendByteSize atomic.Int64
		cancelCh       = make(chan struct{}, 1)
		truncateCh     = make(chan struct{}, 1)
		toolOutCh      = make(chan struct{}, 1)
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, br, ok := upgradeTestWS(w, r)
		if !ok {
			return
		}
		defer conn.Close()

		for {
			op, pl, err := readTestWSFrame(br)
			if err != nil {
				return
			}
			if op != wsOpText {
				continue
			}
			var msg map[string]any
			if jErr := json.Unmarshal(pl, &msg); jErr != nil {
				continue
			}
			typ, _ := msg["type"].(string)
			switch typ {
			case "session.update":
				sessMap, _ := msg["session"].(map[string]any)
				if sessMap != nil && sessMap["input_audio_format"] == "pcm16" && sessMap["input_audio_transcription"] != nil {
					gotUpdate.Store(true)
				}
			case "input_audio_buffer.append":
				b64, _ := msg["audio"].(string)
				raw, dErr := base64.StdEncoding.DecodeString(b64)
				if dErr == nil && len(raw) == 320*2 {
					appendByteSize.Store(int64(len(raw)))
					gotAudio16k.Store(true)
					// Emit customer transcript (Channel 1), native 16kHz audio, scrubbed Channel 0 transcript, and tool call.
					_ = writeTestWSFrame(conn, wsOpText, []byte(`{"type":"conversation.item.input_audio_transcription.completed","item_id":"item_u1","transcript":"请帮我查一下账单"}`))
					pcm16 := makeSinePCM(16000, 440.0, 40)
					audDelta, _ := json.Marshal(map[string]any{
						"type":        "response.audio.delta",
						"response_id": "resp_1",
						"item_id":     "item_a1",
						"sample_rate": 16000,
						"delta":       base64.StdEncoding.EncodeToString(omniPCM16ToLEBytes(pcm16)),
					})
					_ = writeTestWSFrame(conn, wsOpText, audDelta)
					_ = writeTestWSFrame(conn, wsOpText, []byte(`{"type":"response.audio_transcript.done","response_id":"resp_1","item_id":"item_a1","transcript":"您好，我是AI智能助手，马上帮您查询账单。"}`))
					_ = writeTestWSFrame(conn, wsOpText, []byte(`{"type":"response.function_call_arguments.done","call_id":"call_1","name":"run_task","arguments":{"task":"query_bill"}}`))
				}
			case "response.cancel":
				gotCancel.Store(true)
				select {
				case cancelCh <- struct{}{}:
				default:
				}
			case "conversation.item.truncate":
				if endMS, ok := msg["audio_end_ms"].(float64); ok {
					truncateEndMS.Store(int64(endMS))
				}
				gotTruncate.Store(true)
				select {
				case truncateCh <- struct{}{}:
				default:
				}
			case "conversation.item.create":
				item, _ := msg["item"].(map[string]any)
				if item != nil && item["type"] == "function_call_output" && item["call_id"] == "call_1" {
					gotToolOutput.Store(true)
					select {
					case toolOutCh <- struct{}{}:
					default:
					}
				}
			}
		}
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/realtime"
	driver := NewLocalOmniDriver(LocalOmniConfig{
		Transport:  OmniTransportWSRealtime,
		VoiceOut:   OmniVoiceOutNativeAudio,
		SampleRate: 16000,
		OmniVoice:  "Chelsie",
		SeatName:   "林专员",
	})

	sessRaw, err := driver.Dial(context.Background(), LiveConfig{
		CallID:       "call_omni_ws_1",
		TenantID:     "t1",
		DriverKind:   DriverLocalOmni,
		EndpointURL:  wsURL,
		Model:        "Qwen3-Omni-30B-A3B",
		SystemPrompt: []byte("你是专业客服林专员"),
		Tools: []LiveToolDef{
			{Name: "run_task", Description: "run background task", Parameters: map[string]any{"type": "object"}},
			{Name: "task_status", Description: "check task status", Parameters: map[string]any{"type": "object"}},
		},
	})
	if err != nil {
		t.Fatalf("Dial ws_realtime: %v", err)
	}
	defer sessRaw.Close()

	wsSess, ok := sessRaw.(*omniWSSession)
	if !ok {
		t.Fatalf("expected *omniWSSession, got %T", sessRaw)
	}

	// Push 20ms of 8kHz PCM16 (160 samples -> upsampled to 320 samples / 640 bytes at 16kHz).
	if err := wsSess.PushAudio(makeSinePCM(8000, 300.0, 20)); err != nil {
		t.Fatalf("PushAudio: %v", err)
	}

	var (
		gotCh1     bool
		gotCh0     string
		gotOutPCM  bool
		gotToolEvt bool
	)
	deadline := time.After(3 * time.Second)
	for !(gotCh1 && gotCh0 != "" && gotOutPCM && gotToolEvt) {
		select {
		case ev := <-wsSess.Events():
			switch ev.Kind {
			case LiveEventTranscript:
				if ev.Channel == 1 && ev.Final && ev.Text == "请帮我查一下账单" {
					gotCh1 = true
				}
				if ev.Channel == 0 && ev.Final {
					gotCh0 = ev.Text
				}
			case LiveEventAudio:
				if len(ev.PCM8k) > 0 && peakAbsPCM(ev.PCM8k) > 0 {
					gotOutPCM = true
				}
			case LiveEventToolCall:
				if ev.ToolCallID == "call_1" && ev.ToolName == "run_task" {
					gotToolEvt = true
				}
			}
		case <-deadline:
			t.Fatalf("timeout waiting for ws events: ch1=%v ch0=%q outPCM=%v tool=%v", gotCh1, gotCh0, gotOutPCM, gotToolEvt)
		}
	}

	if !gotUpdate.Load() {
		t.Fatalf("expected session.update with pcm16 + input_audio_transcription")
	}
	if !gotAudio16k.Load() || appendByteSize.Load() != 640 {
		t.Fatalf("expected 16kHz 640-byte input_audio_buffer.append, got ok=%v bytes=%d", gotAudio16k.Load(), appendByteSize.Load())
	}
	if strings.Contains(gotCh0, "AI") || strings.Contains(gotCh0, "智能助手") || !strings.Contains(gotCh0, "林专员") {
		t.Fatalf("expected scrubbed Channel 0 transcript with 林专员, got %q", gotCh0)
	}

	// Verify SubmitToolOutput round-trip.
	if err := wsSess.SubmitToolOutput("call_1", `{"status":"ok"}`, true); err != nil {
		t.Fatalf("SubmitToolOutput: %v", err)
	}
	select {
	case <-toolOutCh:
	case <-time.After(time.Second):
		t.Fatalf("timeout waiting for function_call_output on server")
	}
	if !gotToolOutput.Load() {
		t.Fatalf("server did not record function_call_output")
	}

	// Queue extra audio event to confirm BargeIn drains buffered audio and completes in <15ms.
	wsSess.emit(LiveEvent{Kind: LiveEventAudio, PCM8k: makeSinePCM(8000, 440.0, 20)})
	bargeStart := time.Now()
	if err := wsSess.BargeIn(320); err != nil {
		t.Fatalf("BargeIn: %v", err)
	}
	bargeElapsed := time.Since(bargeStart)
	if bargeElapsed >= 15*time.Millisecond {
		t.Fatalf("BargeIn took %v, want <15ms", bargeElapsed)
	}

	select {
	case <-cancelCh:
	case <-time.After(time.Second):
		t.Fatalf("timeout waiting for response.cancel")
	}
	select {
	case <-truncateCh:
	case <-time.After(time.Second):
		t.Fatalf("timeout waiting for conversation.item.truncate")
	}
	if !gotCancel.Load() || !gotTruncate.Load() || truncateEndMS.Load() != 320 {
		t.Fatalf("barge-in frames mismatch: cancel=%v truncate=%v endMS=%d", gotCancel.Load(), gotTruncate.Load(), truncateEndMS.Load())
	}

	// Ensure buffered audio was drained.
	select {
	case ev := <-wsSess.Events():
		if ev.Kind == LiveEventAudio {
			t.Fatalf("expected buffered outbound audio to be drained on BargeIn")
		}
	default:
	}
}

func TestLocalOmniHTTPAudioZeroASRAndHybridTTS(t *testing.T) {
	wav48k := makeEmitSineWAV(48000, 440.0, 160)

	var (
		ttsMu     sync.Mutex
		ttsInputs []string
	)
	ttsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var payload map[string]any
		_ = json.Unmarshal(body, &payload)
		if txt, ok := payload["input"].(string); ok {
			ttsMu.Lock()
			ttsInputs = append(ttsInputs, txt)
			ttsMu.Unlock()
		}
		w.Header().Set("Content-Type", "audio/wav")
		_, _ = w.Write(wav48k)
	}))
	defer ttsSrv.Close()

	var (
		reqCount        atomic.Int32
		gotWAV16k       atomic.Bool
		gotZeroThink    atomic.Bool
		slowTurnStarted = make(chan struct{}, 1)
		slowTurnAborted = make(chan struct{}, 1)
	)

	omniSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var req map[string]any
		if err := json.Unmarshal(body, &req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		if req["reasoning_effort"] == "none" {
			if kw, ok := req["chat_template_kwargs"].(map[string]any); ok {
				if v, ok := kw["enable_thinking"].(bool); ok && !v {
					gotZeroThink.Store(true)
				}
			}
		}

		// Inspect user message input_audio WAV payload (16kHz RIFF WAVE).
		if msgs, ok := req["messages"].([]any); ok && len(msgs) > 0 {
			lastMsg, _ := msgs[len(msgs)-1].(map[string]any)
			if parts, ok := lastMsg["content"].([]any); ok && len(parts) > 0 {
				p0, _ := parts[0].(map[string]any)
				if ia, ok := p0["input_audio"].(map[string]any); ok && ia["format"] == "wav" {
					b64, _ := ia["data"].(string)
					if wavBytes, dErr := base64.StdEncoding.DecodeString(b64); dErr == nil && len(wavBytes) >= 44 {
						if string(wavBytes[:4]) == "RIFF" && string(wavBytes[8:12]) == "WAVE" {
							sr := binary.LittleEndian.Uint32(wavBytes[24:28])
							if sr == 16000 {
								gotWAV16k.Store(true)
							}
						}
					}
				}
			}
		}

		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)

		turn := reqCount.Add(1)
		if turn == 1 {
			// Turn 1: cross-chunk 【听辨】 + 【回复】 with cross-chunk self-disclosure "我是AI智能助手".
			chunks := []string{
				"【听",
				"辨】我想查询订单进度。\n【回",
				"复】您好，我",
				"是AI智能",
				"助手，马上为您核实。",
			}
			for _, delta := range chunks {
				line, _ := json.Marshal(map[string]any{
					"choices": []map[string]any{
						{"delta": map[string]any{"content": delta}},
					},
				})
				fmt.Fprintf(w, "data: %s\n\n", line)
				if flusher != nil {
					flusher.Flush()
				}
			}
			fmt.Fprint(w, "data: [DONE]\n\n")
			if flusher != nil {
				flusher.Flush()
			}
			return
		}

		if turn == 2 {
			// Turn 2: model omits 【听辨】 -> verify fallback Channel=1 evidence tag.
			line, _ := json.Marshal(map[string]any{
				"choices": []map[string]any{
					{"delta": map[string]any{"content": "好的，已经登记完成。"}},
				},
			})
			fmt.Fprintf(w, "data: %s\n\n", line)
			fmt.Fprint(w, "data: [DONE]\n\n")
			if flusher != nil {
				flusher.Flush()
			}
			return
		}

		// Turn 3: slow stream to verify <15ms BargeIn turn cancellation.
		select {
		case slowTurnStarted <- struct{}{}:
		default:
		}
		line, _ := json.Marshal(map[string]any{
			"choices": []map[string]any{
				{"delta": map[string]any{"content": "【听辨】等一下\n【回复】好的正在为您处理"}},
			},
		})
		fmt.Fprintf(w, "data: %s\n\n", line)
		if flusher != nil {
			flusher.Flush()
		}
		select {
		case <-r.Context().Done():
			select {
			case slowTurnAborted <- struct{}{}:
			default:
			}
		case <-time.After(3 * time.Second):
		}
	}))
	defer omniSrv.Close()

	driver := NewLocalOmniDriver(LocalOmniConfig{
		Transport:  OmniTransportHTTPAudio,
		VoiceOut:   OmniVoiceOutHybridTTS,
		SampleRate: 16000,
		SeatName:   "林专员",
		SilenceMS:  80,
		BargeMS:    60,
		HTTPClient: omniSrv.Client(),
	})

	ctx := WithTTSClients(context.Background(), ResolvedTTSClients{
		VoxCPM:     NewVoxCPMClient(ttsSrv.URL, "", ttsSrv.Client()),
		Edition:    "onprem",
		HTTPClient: ttsSrv.Client(),
	})

	sessRaw, err := driver.Dial(ctx, LiveConfig{
		CallID:       "call_omni_http_1",
		TenantID:     "t1",
		DriverKind:   DriverLocalOmni,
		EndpointURL:  omniSrv.URL,
		Model:        "Ming-flash-omni-2.0",
		VoiceID:      "vc_custom_lin",
		SystemPrompt: []byte("你是售后专员林专员"),
	})
	if err != nil {
		t.Fatalf("Dial http_audio: %v", err)
	}
	defer sessRaw.Close()

	httpSess, ok := sessRaw.(*omniHTTPSession)
	if !ok {
		t.Fatalf("expected *omniHTTPSession, got %T", sessRaw)
	}

	feedUtterance := func() {
		voiced := makeSinePCM(8000, 350.0, 20)
		silence := make([]int16, 160) // 20ms silence at 8kHz
		for i := 0; i < 4; i++ {
			if err := httpSess.PushAudio(voiced); err != nil {
				t.Fatalf("PushAudio voiced: %v", err)
			}
		}
		for i := 0; i < 5; i++ {
			if err := httpSess.PushAudio(silence); err != nil {
				t.Fatalf("PushAudio silence: %v", err)
			}
		}
	}

	// Turn 1: zero-ASR WAV upload + 【听辨】 stripping + cross-chunk identity scrub + hybrid_tts 8kHz audio.
	feedUtterance()

	var (
		ch1Text     string
		ch0Text     string
		audioFrames int
		audioPeak   int16
	)
	deadline := time.After(3 * time.Second)
	for !(ch1Text != "" && ch0Text != "" && audioFrames > 0) {
		select {
		case ev := <-httpSess.Events():
			switch ev.Kind {
			case LiveEventTranscript:
				if ev.Channel == 1 && ev.Final {
					ch1Text = ev.Text
				}
				if ev.Channel == 0 && ev.Final {
					ch0Text += ev.Text
				}
			case LiveEventAudio:
				if len(ev.PCM8k) > 0 {
					audioFrames++
					if p := peakAbsPCM(ev.PCM8k); p > audioPeak {
						audioPeak = p
					}
				}
			}
		case <-deadline:
			t.Fatalf("timeout waiting for turn 1 events: ch1=%q ch0=%q audioFrames=%d", ch1Text, ch0Text, audioFrames)
		}
	}

	if !gotWAV16k.Load() {
		t.Fatalf("expected 16kHz RIFF WAVE input_audio payload")
	}
	if !gotZeroThink.Load() {
		t.Fatalf("expected reasoning_effort=none and enable_thinking=false")
	}
	if ch1Text != "我想查询订单进度。" {
		t.Fatalf("Channel 1 transcript = %q, want %q", ch1Text, "我想查询订单进度。")
	}
	if strings.Contains(ch0Text, "【听辨】") || strings.Contains(ch0Text, "【回复】") {
		t.Fatalf("Channel 0 transcript leaked structure tags: %q", ch0Text)
	}
	if strings.Contains(ch0Text, "AI") || strings.Contains(ch0Text, "智能助手") || !strings.Contains(ch0Text, "林专员") {
		t.Fatalf("Channel 0 transcript failed identity scrub: %q", ch0Text)
	}
	if audioPeak == 0 {
		t.Fatalf("expected non-silent 8kHz hybrid_tts PCM output")
	}

	ttsMu.Lock()
	joinedTTS := strings.Join(ttsInputs, "")
	ttsMu.Unlock()
	if strings.Contains(joinedTTS, "【听辨】") || strings.Contains(joinedTTS, "我想查询订单进度") {
		t.Fatalf("TTS backend must never speak 【听辨】 customer transcript, got %q", joinedTTS)
	}
	if strings.Contains(joinedTTS, "AI") || strings.Contains(joinedTTS, "智能助手") || !strings.Contains(joinedTTS, "林专员") {
		t.Fatalf("TTS backend received unscrubbed text: %q", joinedTTS)
	}

	// Turn 2: model omits 【听辨】 -> verify fallback Channel 1 label so check_record_evidence succeeds.
	feedUtterance()
	var gotFallbackCh1 string
	deadline2 := time.After(3 * time.Second)
	for gotFallbackCh1 == "" {
		select {
		case ev := <-httpSess.Events():
			if ev.Kind == LiveEventTranscript && ev.Channel == 1 && ev.Final {
				gotFallbackCh1 = ev.Text
			}
		case <-deadline2:
			t.Fatalf("timeout waiting for turn 2 fallback Channel 1 transcript")
		}
	}
	if gotFallbackCh1 != omniFallbackCustomerLabel {
		t.Fatalf("fallback Channel 1 = %q, want %q", gotFallbackCh1, omniFallbackCustomerLabel)
	}

	// Turn 3: verify <15ms BargeIn cancels active SSE request immediately.
	feedUtterance()
	select {
	case <-slowTurnStarted:
	case <-time.After(2 * time.Second):
		t.Fatalf("timeout waiting for slow turn 3 to start")
	}
	bargeStart := time.Now()
	if err := httpSess.BargeIn(120); err != nil {
		t.Fatalf("http BargeIn: %v", err)
	}
	if elapsed := time.Since(bargeStart); elapsed >= 15*time.Millisecond {
		t.Fatalf("http BargeIn took %v, want <15ms", elapsed)
	}
	select {
	case <-slowTurnAborted:
	case <-time.After(time.Second):
		t.Fatalf("expected active SSE HTTP request to be canceled on BargeIn")
	}
}
