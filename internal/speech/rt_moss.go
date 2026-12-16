package speech

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"

	"vox/internal/audio"
)

const (
	mossTaggedAudioPrefix = byte(0x00)
	mossFrameSamples16k   = 640 // 40ms @ 16kHz
)

// MOSSDriver implements tagged-v1 realtime voice WebSocket protocol (16kHz in/out -> 8kHz).
type MOSSDriver struct{}

func NewMOSSDriver() *MOSSDriver { return &MOSSDriver{} }

func (d *MOSSDriver) Kind() string { return DriverMOSSLive }

func (d *MOSSDriver) Dial(ctx context.Context, cfg LiveConfig) (LiveSession, error) {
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

	s := &mossSession{
		ws:     ws,
		down16: audio.NewDownResampler16to8(),
		events: make(chan LiveEvent, 64),
		quit:   make(chan struct{}),
	}

	scenario := cfg.Scenario
	if scenario == "" {
		scenario = "normal"
	}
	idleSec := cfg.IdleTimeoutSec
	if idleSec < 5 {
		idleSec = 15
	} else if idleSec > 60 {
		idleSec = 60
	}

	// Send session.update with scenario, reply_language, Standby idle_timeout_s & wake_policy.
	sessionPayload := map[string]any{
		"type": "session.update",
		"session": map[string]any{
			"protocol":       "tagged-v1",
			"model":          cfg.Model,
			"voice":          cfg.VoiceID,
			"scenario":       scenario,
			"reply_language": cfg.ReplyLanguage,
			"instructions":   string(cfg.SystemPrompt),
			"standby": map[string]any{
				"idle_timeout_s": idleSec,
				"wake_policy":    "speech",
			},
			"tools": cfg.Tools,
		},
	}
	if err := s.writeJSON(sessionPayload); err != nil {
		_ = ws.close()
		return nil, err
	}

	// Separate delivery_lead_ms frame (kept decoupled from speed parameter).
	if cfg.DeliveryLeadMS > 0 {
		if err := s.writeJSON(map[string]any{
			"type":             "session.delivery",
			"delivery_lead_ms": cfg.DeliveryLeadMS,
		}); err != nil {
			_ = ws.close()
			return nil, err
		}
	}

	go s.readLoop()
	return s, nil
}

type mossSession struct {
	ws        *wsClient
	down16    *audio.DownResampler16to8
	events    chan LiveEvent
	quit      chan struct{}
	closeOnce sync.Once
	closed    atomic.Bool
	inBuf     []int16
	inMu      sync.Mutex
}

func (s *mossSession) Kind() string { return DriverMOSSLive }

func (s *mossSession) writeJSON(v any) error {
	if s.closed.Load() {
		return ErrSessionClosed
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return s.ws.writeFrame(wsOpText, raw)
}

// SendPCM16k frames 16kHz PCM16 into 40ms (640-sample) tagged-v1 binary packets with 0x00 prefix.
func (s *mossSession) SendPCM16k(pcm16 []int16) error {
	if s.closed.Load() {
		return ErrSessionClosed
	}
	s.inMu.Lock()
	defer s.inMu.Unlock()
	s.inBuf = append(s.inBuf, pcm16...)
	for len(s.inBuf) >= mossFrameSamples16k {
		pkt := make([]byte, 1+mossFrameSamples16k*2)
		pkt[0] = mossTaggedAudioPrefix
		for i := 0; i < mossFrameSamples16k; i++ {
			binary.LittleEndian.PutUint16(pkt[1+i*2:3+i*2], uint16(s.inBuf[i]))
		}
		s.inBuf = s.inBuf[mossFrameSamples16k:]
		if err := s.ws.writeFrame(wsOpBinary, pkt); err != nil {
			return err
		}
	}
	return nil
}

func (s *mossSession) SendPlaybackReceipt(r PlaybackReceipt) error {
	evType := "playback.chunk.completed"
	if r.Stopped {
		evType = "playback.stopped"
	}
	return s.writeJSON(map[string]any{
		"type":            evType,
		"run_id":          r.RunID,
		"turn_id":         r.TurnID,
		"chunk_id":        r.ChunkID,
		"played_audio_ms": r.PlayedAudioMS,
	})
}

func (s *mossSession) CancelResponse(runID, itemID string, playedMS int64) error {
	return s.SendPlaybackReceipt(PlaybackReceipt{
		RunID:         runID,
		TurnID:        itemID,
		PlayedAudioMS: playedMS,
		Stopped:       true,
	})
}

func (s *mossSession) InjectMemory(turns []MemoryTurn) error {
	for _, t := range turns {
		if err := s.writeJSON(map[string]any{
			"type": "conversation.item.create",
			"item": map[string]any{
				"role": t.Role,
				"text": t.Text,
			},
		}); err != nil {
			return err
		}
	}
	return nil
}

func (s *mossSession) InjectToolResult(callID, output string, speak bool) error {
	return s.writeJSON(map[string]any{
		"type":    "conversation.item.create",
		"call_id": callID,
		"output":  output,
		"speak":   speak,
	})
}

func (s *mossSession) SpeakSoothing(text string) error {
	return s.writeJSON(map[string]any{
		"type": "session.commentary.append",
		"text": text,
	})
}

func (s *mossSession) Events() <-chan LiveEvent { return s.events }

func (s *mossSession) Close() error {
	var err error
	s.closeOnce.Do(func() {
		s.closed.Store(true)
		close(s.quit)
		err = s.ws.close()
	})
	return err
}

func (s *mossSession) emit(ev LiveEvent) {
	select {
	case s.events <- ev:
	case <-s.quit:
	}
}

func (s *mossSession) readLoop() {
	defer close(s.events)
	for {
		op, payload, err := s.ws.readFrame()
		if err != nil {
			if !s.closed.Load() {
				s.emit(LiveEvent{Kind: LiveEventError, Err: err})
			}
			return
		}
		switch op {
		case wsOpClose:
			s.emit(LiveEvent{Kind: LiveEventState, State: "closed"})
			return
		case wsOpBinary:
			if len(payload) > 1 && payload[0] == mossTaggedAudioPrefix {
				pcm8 := s.decimate16to8(payload[1:])
				if len(pcm8) > 0 {
					s.emit(LiveEvent{Kind: LiveEventAudio, PCM8k: pcm8})
				}
			}
		case wsOpText:
			var msg struct {
				Type       string          `json:"type"`
				RunID      string          `json:"run_id"`
				TurnID     string          `json:"turn_id"`
				ChunkID    string          `json:"chunk_id"`
				Delta      string          `json:"delta"`
				Text       string          `json:"text"`
				AudioB64   string          `json:"audio"`
				Channel    int16           `json:"channel"`
				Final      bool            `json:"final"`
				CallID     string          `json:"call_id"`
				Name       string          `json:"name"`
				Arguments  json.RawMessage `json:"arguments"`
			}
			if jErr := json.Unmarshal(payload, &msg); jErr != nil {
				continue
			}
			switch msg.Type {
			case "session.paused":
				s.emit(LiveEvent{Kind: LiveEventState, State: "standby"})
			case "session.resumed":
				s.emit(LiveEvent{Kind: LiveEventState, State: "resumed"})
			case "response.audio.delta":
				if raw, dErr := base64.StdEncoding.DecodeString(msg.AudioB64); dErr == nil && len(raw) >= 4 {
					pcm8 := s.decimate16to8(raw)
					if len(pcm8) > 0 {
						s.emit(LiveEvent{
							Kind:    LiveEventAudio,
							PCM8k:   pcm8,
							RunID:   msg.RunID,
							TurnID:  msg.TurnID,
							ChunkID: msg.ChunkID,
						})
					}
				}
			case "input_audio_transcription.delta", "input_audio_transcription.completed":
				txt := msg.Text
				if txt == "" {
					txt = msg.Delta
				}
				s.emit(LiveEvent{
					Kind:    LiveEventTranscript,
					Text:    txt,
					Channel: 1,
					Final:   msg.Type == "input_audio_transcription.completed" || msg.Final,
				})
			case "response.text.delta", "response.text.done":
				txt := msg.Text
				if txt == "" {
					txt = msg.Delta
				}
				s.emit(LiveEvent{
					Kind:    LiveEventTranscript,
					Text:    txt,
					Channel: 0,
					Final:   msg.Type == "response.text.done" || msg.Final,
				})
			case "response.function_call":
				s.emit(LiveEvent{
					Kind:       LiveEventToolCall,
					ToolCallID: msg.CallID,
					ToolName:   msg.Name,
					ToolArgs:   msg.Arguments,
				})
			case "error":
				s.emit(LiveEvent{Kind: LiveEventError, Err: fmt.Errorf("moss: %s", msg.Text)})
			}
		}
	}
}

func (s *mossSession) decimate16to8(raw16 []byte) []int16 {
	n16 := len(raw16) / 2
	if n16%2 != 0 {
		n16--
	}
	if n16 <= 0 {
		return nil
	}
	in16 := make([]int16, n16)
	for i := 0; i < n16; i++ {
		in16[i] = int16(binary.LittleEndian.Uint16(raw16[i*2 : i*2+2]))
	}
	out8 := make([]int16, n16/2)
	n8, err := s.down16.Process(out8, in16)
	if err != nil {
		return nil
	}
	return out8[:n8]
}
