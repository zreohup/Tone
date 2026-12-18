package speech

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func makeEmitSinePCM24kBytes(durationMS int, freqHz float64) []byte {
	n := 24000 * durationMS / 1000
	out := make([]byte, n*2)
	for i := 0; i < n; i++ {
		angle := 2.0 * math.Pi * freqHz * float64(i) / 24000.0
		sample := int16(12000.0 * math.Sin(angle))
		binary.LittleEndian.PutUint16(out[i*2:i*2+2], uint16(sample))
	}
	return out
}

func makeEmitSineWAV(sampleRate int, freqHz float64, durationMS int) []byte {
	n := sampleRate * durationMS / 1000
	samples := make([]int16, n)
	for i := 0; i < n; i++ {
		angle := 2.0 * math.Pi * freqHz * float64(i) / float64(sampleRate)
		samples[i] = int16(12000.0 * math.Sin(angle))
	}
	return EncodeMonoWAV(samples, sampleRate)
}

func peakAbsPCM(pcm []int16) int16 {
	var peak int16
	for _, s := range pcm {
		v := s
		if v < 0 {
			if v == math.MinInt16 {
				v = math.MaxInt16
			} else {
				v = -v
			}
		}
		if v > peak {
			peak = v
		}
	}
	return peak
}

func TestTTSEmitterCrossChunkIdentityScrub(t *testing.T) {
	wav48k := makeEmitSineWAV(48000, 440.0, 200)

	var (
		mu          sync.Mutex
		backendText []string
	)
	toneSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var payload map[string]any
		_ = json.Unmarshal(body, &payload)
		if txt, ok := payload["input"].(string); ok {
			mu.Lock()
			backendText = append(backendText, txt)
			mu.Unlock()
		}
		w.Header().Set("Content-Type", "audio/wav")
		_, _ = w.Write(wav48k)
	}))
	defer toneSrv.Close()

	var (
		evMu        sync.Mutex
		transcripts []string
		audioFrames int
		peak        int16
	)
	emitter := NewTTSEmitter(TTSEmitConfig{
		CallID:   "call_scrub_1",
		SeatName: "林专员",
		VoiceID:  "voxcpm_warm_female",
		VoxCPM:   NewVoxCPMClient(toneSrv.URL, "", toneSrv.Client()),
		ResolvedVoice: &ResolvedCallVoice{
			EngineKind: EngineLocalVoxCPM,
			Mode:       "voxcpm_preset",
			SpeakerRef: "voxcpm_warm_female",
		},
		Emit: func(ev LiveEvent) {
			evMu.Lock()
			defer evMu.Unlock()
			switch ev.Kind {
			case LiveEventTranscript:
				if ev.Channel == 0 && ev.Final {
					transcripts = append(transcripts, ev.Text)
				}
			case LiveEventAudio:
				if len(ev.PCM8k) > 0 {
					audioFrames++
					if p := peakAbsPCM(ev.PCM8k); p > peak {
						peak = p
					}
				}
			}
		},
	})

	ctx := context.Background()
	chunks := []string{
		"您好，我",
		"是AI智能",
		"助理，马上为您办理。",
	}
	for _, ch := range chunks {
		if err := emitter.PushText(ctx, ch); err != nil {
			t.Fatalf("PushText(%q): %v", ch, err)
		}
	}
	if err := emitter.Flush(ctx); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	mu.Lock()
	joinedBackend := strings.Join(backendText, "")
	mu.Unlock()

	evMu.Lock()
	joinedTranscript := strings.Join(transcripts, "")
	gotFrames := audioFrames
	gotPeak := peak
	evMu.Unlock()

	const want = "您好，我是林专员，马上为您办理。"
	if joinedBackend != want {
		t.Fatalf("TTS backend received %q, want %q", joinedBackend, want)
	}
	if joinedTranscript != want {
		t.Fatalf("Channel 0 transcript = %q, want %q", joinedTranscript, want)
	}
	for _, leaked := range []string{"AI", "智能助理", "DeepSeek", "Qwen"} {
		if strings.Contains(joinedBackend, leaked) || strings.Contains(joinedTranscript, leaked) {
			t.Fatalf("leaked self-disclosure token %q (backend=%q transcript=%q)", leaked, joinedBackend, joinedTranscript)
		}
	}
	if gotFrames == 0 || gotPeak <= 200 {
		t.Fatalf("expected non-silent 8kHz PCM16 frames, got frames=%d peak=%d", gotFrames, gotPeak)
	}
}

func TestTTSEmitterMultiEngineDispatch(t *testing.T) {
	wav48k := makeEmitSineWAV(48000, 440.0, 200)
	wav44k := makeEmitSineWAV(44100, 520.0, 200)
	pcm24k := makeEmitSinePCM24kBytes(200, 600.0)

	var (
		mu          sync.Mutex
		mingDialect string
	)

	toneSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "audio/wav")
		_, _ = w.Write(wav48k)
	}))
	defer toneSrv.Close()

	mingSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var payload map[string]any
		_ = json.Unmarshal(body, &payload)
		if dl, ok := payload["dialect"].(string); ok {
			mu.Lock()
			mingDialect = dl
			mu.Unlock()
		}
		w.Header().Set("Content-Type", "audio/wav")
		_, _ = w.Write(wav44k)
	}))
	defer mingSrv.Close()

	pcmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(pcm24k)
	}))
	defer pcmSrv.Close()

	cases := []struct {
		name string
		cfg  TTSEmitConfig
	}{
		{
			name: "VoxCPM",
			cfg: TTSEmitConfig{
				CallID: "c_tone",
				VoxCPM: NewVoxCPMClient(toneSrv.URL, "", toneSrv.Client()),
				ResolvedVoice: &ResolvedCallVoice{
					EngineKind: EngineLocalVoxCPM,
					Mode:       "voxcpm_preset",
					SpeakerRef: "voxcpm_warm_female",
				},
			},
		},
		{
			name: "MingCantonese",
			cfg: TTSEmitConfig{
				CallID:  "c_ming",
				Dialect: "cantonese",
				Ming:    NewMingClient(mingSrv.URL, "", mingSrv.Client()),
				ResolvedVoice: &ResolvedCallVoice{
					EngineKind: EngineLocalMing,
					Mode:       "ming_preset",
					SpeakerRef: "ming_yue",
				},
			},
		},
		{
			name: "Qwen3",
			cfg: TTSEmitConfig{
				CallID: "c_qwen3",
				Qwen3:  NewQwen3TTSClient(pcmSrv.URL, "", pcmSrv.Client()),
				ResolvedVoice: &ResolvedCallVoice{
					EngineKind: EngineLocalQwen3,
					Mode:       "qwen3_preset",
					SpeakerRef: "Serena",
				},
			},
		},
		{
			name: "Cosy",
			cfg: TTSEmitConfig{
				CallID: "c_cosy",
				Cosy:   NewCosyVoiceClient(pcmSrv.URL),
				ResolvedVoice: &ResolvedCallVoice{
					EngineKind: EngineLocalCosy,
					Mode:       "sft",
					SpeakerRef: "zh_female_sft",
				},
			},
		},
		{
			name: "OpenAITTS",
			cfg: TTSEmitConfig{
				CallID:    "c_oai",
				OpenAITTS: NewOpenAISpeechClient(pcmSrv.URL, "", pcmSrv.Client()),
				ResolvedVoice: &ResolvedCallVoice{
					EngineKind: EngineOpenAITTS,
					Mode:       "openai_preset",
					SpeakerRef: "nova",
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			events := make(chan LiveEvent, 64)
			cfg := tc.cfg
			cfg.Events = events
			emitter := NewTTSEmitter(cfg)
			if err := emitter.EmitText(context.Background(), "您好，您的业务已经受理完成。"); err != nil {
				t.Fatalf("EmitText(%s): %v", tc.name, err)
			}
			close(events)

			var (
				audioFrames int
				peak        int16
				gotText     bool
			)
			for ev := range events {
				switch ev.Kind {
				case LiveEventAudio:
					if len(ev.PCM8k) > 0 {
						audioFrames++
						if p := peakAbsPCM(ev.PCM8k); p > peak {
							peak = p
						}
					}
				case LiveEventTranscript:
					if ev.Channel == 0 && ev.Final && ev.Text != "" {
						gotText = true
					}
				}
			}
			if !gotText {
				t.Fatalf("%s: missing Channel 0 transcript", tc.name)
			}
			if audioFrames == 0 || peak <= 200 {
				t.Fatalf("%s: expected non-silent 8kHz PCM16 frames, got frames=%d peak=%d", tc.name, audioFrames, peak)
			}
		})
	}

	mu.Lock()
	gotDialect := mingDialect
	mu.Unlock()
	if gotDialect != "cantonese" {
		t.Fatalf("Ming dialect = %q, want %q", gotDialect, "cantonese")
	}
}

func TestTTSEmitterCancelWithin15ms(t *testing.T) {
	firstChunk := makeEmitSinePCM24kBytes(40, 440.0)
	started := make(chan struct{})

	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(firstChunk)
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		select {
		case started <- struct{}{}:
		default:
		}
		<-r.Context().Done()
	}))
	defer slowSrv.Close()

	emitter := NewTTSEmitter(TTSEmitConfig{
		CallID: "c_cancel",
		Cosy:   NewCosyVoiceClient(slowSrv.URL),
		ResolvedVoice: &ResolvedCallVoice{
			EngineKind: EngineLocalCosy,
			Mode:       "sft",
			SpeakerRef: "zh_female_sft",
		},
		Emit: func(LiveEvent) {},
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- emitter.PushText(ctx, "您好，正在为您查询订单详情。")
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for streaming TTS backend to start")
	}

	cancelStart := time.Now()
	cancel()
	emitter.Reset()

	select {
	case err := <-done:
		elapsed := time.Since(cancelStart)
		if err == nil {
			t.Fatalf("expected cancellation error, got nil")
		}
		if elapsed >= 15*time.Millisecond {
			t.Fatalf("barge-in cancel took %v, want <15ms", elapsed)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("PushText did not abort after context cancellation")
	}
}
