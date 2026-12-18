package speech

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"

	"tone/internal/audio"
)

// BailianDriver implements OpenAI-Realtime compatible JSON WebSocket protocol (24kHz out -> 8kHz).
// Uplink PCM is gated by local EchoBargeGuard + Silero VAD v5 in media_ws.go to eliminate
// background-speech false-respond triggers.
type BailianDriver struct{}

func NewBailianDriver() *BailianDriver { return &BailianDriver{} }

func (d *BailianDriver) Kind() string { return DriverBailianRT }

func (d *BailianDriver) Dial(ctx context.Context, cfg LiveConfig) (LiveSession, error) {
	if strings.TrimSpace(cfg.EndpointURL) == "" {
		return nil, ErrEndpointEmpty
	}
	hdr := make(http.Header)
	if len(cfg.EphemeralAuth) > 0 {
		hdr.Set("Authorization", "Bearer "+string(cfg.EphemeralAuth))
	}
	for k, v := range cfg.Headers {
		hdr.Set(k, v)
	}
	ws, err := dialWS(ctx, cfg.EndpointURL, hdr)
	if err != nil {
		return nil, err
	}

	s := &bailianSession{
		ws:     ws,
		down24: audio.NewDownResampler24to8(),
		events: make(chan LiveEvent, 64),
		quit:   make(chan struct{}),
	}

	if err := s.writeJSON(map[string]any{
		"type": "session.update",
		"session": map[string]any{
			"modalities":          []string{"text", "audio"},
			"instructions":        string(cfg.SystemPrompt),
			"voice":               cfg.VoiceID,
			"input_audio_format":  "pcm16",
			"output_audio_format": "pcm16",
			"turn_detection": map[string]any{
				"type":                "server_vad",
				"threshold":           0.60,
				"prefix_padding_ms":   200,
				"silence_duration_ms": 500,
			},
			"tools": cfg.Tools,
		},
	}); err != nil {
		_ = ws.close()
		return nil, err
	}

	go s.readLoop()
	return s, nil
}

type bailianSession struct {
	ws        *wsClient
	down24    *audio.DownResampler24to8
	events    chan LiveEvent
	quit      chan struct{}
	closeOnce sync.Once
	closed    atomic.Bool
}

func (s *bailianSession) Kind() string { return DriverBailianRT }

func (s *bailianSession) writeJSON(v any) error {
	if s.closed.Load() {
		return ErrSessionClosed
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return s.ws.writeFrame(wsOpText, raw)
}

func (s *bailianSession) SendPCM16k(pcm16 []int16) error {
	if s.closed.Load() {
		return ErrSessionClosed
	}
	raw := make([]byte, len(pcm16)*2)
	for i, sample := range pcm16 {
		binary.LittleEndian.PutUint16(raw[i*2:i*2+2], uint16(sample))
	}
	return s.writeJSON(map[string]any{
		"type":  "input_audio_buffer.append",
		"audio": base64.StdEncoding.EncodeToString(raw),
	})
}

func (s *bailianSession) SendPlaybackReceipt(r PlaybackReceipt) error {
	if !r.Stopped {
		return nil
	}
	return s.CancelResponse(r.RunID, r.TurnID, r.PlayedAudioMS)
}

func (s *bailianSession) CancelResponse(_ string, itemID string, playedMS int64) error {
	if err := s.writeJSON(map[string]any{"type": "response.cancel"}); err != nil {
		return err
	}
	trimmedID := strings.TrimSpace(itemID)
	if trimmedID != "" {
		if playedMS < 0 {
			playedMS = 0
		}
		return s.writeJSON(map[string]any{
			"type":          "conversation.item.truncate",
			"item_id":       trimmedID,
			"content_index": 0,
			"audio_end_ms":  playedMS,
		})
	}
	return nil
}

func (s *bailianSession) InjectMemory(turns []MemoryTurn) error {
	for _, t := range turns {
		if err := s.writeJSON(map[string]any{
			"type": "conversation.item.create",
			"item": map[string]any{
				"type": "message",
				"role": t.Role,
				"content": []map[string]any{
					{"type": "input_text", "text": t.Text},
				},
			},
		}); err != nil {
			return err
		}
	}
	return nil
}

func (s *bailianSession) InjectToolResult(callID, output string, speak bool) error {
	if err := s.writeJSON(map[string]any{
		"type": "conversation.item.create",
		"item": map[string]any{
			"type":    "function_call_output",
			"call_id": callID,
			"output":  output,
		},
	}); err != nil {
		return err
	}
	if speak {
		return s.writeJSON(map[string]any{"type": "response.create"})
	}
	return nil
}

func (s *bailianSession) SpeakSoothing(text string) error {
	return s.writeJSON(map[string]any{
		"type": "response.create",
		"response": map[string]any{
			"modalities":   []string{"audio", "text"},
			"instructions": text,
		},
	})
}

func (s *bailianSession) Events() <-chan LiveEvent { return s.events }

func (s *bailianSession) Close() error {
	var err error
	s.closeOnce.Do(func() {
		s.closed.Store(true)
		close(s.quit)
		err = s.ws.close()
	})
	return err
}

func (s *bailianSession) emit(ev LiveEvent) {
	select {
	case s.events <- ev:
	case <-s.quit:
	}
}

func (s *bailianSession) readLoop() {
	defer close(s.events)
	for {
		op, payload, err := s.ws.readFrame()
		if err != nil {
			if !s.closed.Load() {
				s.emit(LiveEvent{Kind: LiveEventError, Err: err})
			}
			return
		}
		if op == wsOpClose {
			s.emit(LiveEvent{Kind: LiveEventState, State: "closed"})
			return
		}
		if op != wsOpText {
			continue
		}
		var msg struct {
			Type       string          `json:"type"`
			ResponseID string          `json:"response_id"`
			ItemID     string          `json:"item_id"`
			Delta      string          `json:"delta"`
			Transcript string          `json:"transcript"`
			CallID     string          `json:"call_id"`
			Name       string          `json:"name"`
			Arguments  json.RawMessage `json:"arguments"`
		}
		if jErr := json.Unmarshal(payload, &msg); jErr != nil {
			continue
		}
		switch msg.Type {
		case "response.audio.delta":
			if raw, dErr := base64.StdEncoding.DecodeString(msg.Delta); dErr == nil && len(raw) >= 6 {
				pcm8 := s.decimate24to8(raw)
				if len(pcm8) > 0 {
					s.emit(LiveEvent{
						Kind:   LiveEventAudio,
						PCM8k:  pcm8,
						RunID:  msg.ResponseID,
						TurnID: msg.ItemID,
					})
				}
			}
		case "conversation.item.input_audio_transcription.completed":
			s.emit(LiveEvent{Kind: LiveEventTranscript, Text: msg.Transcript, Channel: 1, Final: true})
		case "response.audio_transcript.delta", "response.audio_transcript.done":
			txt := msg.Transcript
			if txt == "" {
				txt = msg.Delta
			}
			s.emit(LiveEvent{
				Kind:    LiveEventTranscript,
				Text:    txt,
				Channel: 0,
				Final:   msg.Type == "response.audio_transcript.done",
			})
		case "input_audio_buffer.speech_started":
			s.emit(LiveEvent{Kind: LiveEventBargeIn})
		case "response.function_call_arguments.done":
			s.emit(LiveEvent{
				Kind:       LiveEventToolCall,
				ToolCallID: msg.CallID,
				ToolName:   msg.Name,
				ToolArgs:   msg.Arguments,
			})
		}
	}
}

func (s *bailianSession) decimate24to8(raw24 []byte) []int16 {
	n24 := len(raw24) / 2
	n24 -= n24 % 3
	if n24 <= 0 {
		return nil
	}
	in24 := make([]int16, n24)
	for i := 0; i < n24; i++ {
		in24[i] = int16(binary.LittleEndian.Uint16(raw24[i*2 : i*2+2]))
	}
	out8 := make([]int16, n24/3)
	n8, err := s.down24.Process(out8, in24)
	if err != nil {
		return nil
	}
	return out8[:n8]
}
