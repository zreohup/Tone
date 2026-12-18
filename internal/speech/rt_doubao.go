package speech

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"

	"tone/internal/audio"
)

const (
	doubaoEvStartConn     uint32 = 1
	doubaoEvFinishConn    uint32 = 2
	doubaoEvConnStarted   uint32 = 50
	doubaoEvConnFailed    uint32 = 51
	doubaoEvConnFinished  uint32 = 52
	doubaoEvStartSession  uint32 = 100
	doubaoEvFinishSession uint32 = 102
	doubaoEvTaskRequest   uint32 = 200
	doubaoEvClientCancel  uint32 = 201
	doubaoEvTTSResponse   uint32 = 352
	doubaoEvASRInfo       uint32 = 450
	doubaoEvChatTTSText   uint32 = 500
	doubaoEvChatTextQuery uint32 = 501
	doubaoEvChatResponse  uint32 = 550
	doubaoEvToolCall      uint32 = 551
)

// DoubaoDriver implements Volcengine V3 4-byte binary header realtime voice protocol (24kHz out -> 8kHz).
type DoubaoDriver struct{}

func NewDoubaoDriver() *DoubaoDriver { return &DoubaoDriver{} }

func (d *DoubaoDriver) Kind() string { return DriverDoubaoRT }

func (d *DoubaoDriver) Dial(ctx context.Context, cfg LiveConfig) (LiveSession, error) {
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

	s := &doubaoSession{
		ws:        ws,
		sessionID: cfg.CallID,
		down24:    audio.NewDownResampler24to8(),
		events:    make(chan LiveEvent, 64),
		quit:      make(chan struct{}),
	}

	// Connection-level StartConnection(1) has NO sessionID field in Volcengine V3 framing.
	if err := s.sendV3ConnJSON(doubaoEvStartConn, map[string]any{}); err != nil {
		_ = ws.close()
		return nil, err
	}
	// Session-level StartSession(100) carries sessionID.
	if err := s.sendV3SessionJSON(doubaoEvStartSession, s.sessionID, map[string]any{
		"tts": map[string]any{
			"audio_config": map[string]any{
				"channel":     1,
				"format":      "pcm",
				"sample_rate": audio.SampleRate24k,
			},
			"speaker": cfg.VoiceID,
		},
		"dialog": map[string]any{
			"system_role": string(cfg.SystemPrompt),
			"tools":       cfg.Tools,
		},
	}); err != nil {
		_ = ws.close()
		return nil, err
	}

	go s.readLoop()
	return s, nil
}

type doubaoSession struct {
	ws        *wsClient
	sessionID string
	down24    *audio.DownResampler24to8
	events    chan LiveEvent
	quit      chan struct{}
	turnSeq   atomic.Uint64
	closeOnce sync.Once
	closed    atomic.Bool
}

func (s *doubaoSession) Kind() string { return DriverDoubaoRT }

func isDoubaoConnEvent(eventID uint32) bool {
	return eventID == doubaoEvStartConn ||
		eventID == doubaoEvFinishConn ||
		eventID == doubaoEvConnStarted ||
		eventID == doubaoEvConnFailed ||
		eventID == doubaoEvConnFinished
}

// encodeDoubaoV3ConnFrame encodes a connection-level V3 frame (no sessionID field).
func encodeDoubaoV3ConnFrame(msgType byte, serial byte, eventID uint32, payload []byte) []byte {
	total := 4 + 4 + 4 + len(payload)
	buf := make([]byte, total)
	buf[0] = 0x11
	buf[1] = (msgType << 4) | 0x04
	buf[2] = (serial << 4) | 0x00
	buf[3] = 0x00
	binary.BigEndian.PutUint32(buf[4:8], eventID)
	binary.BigEndian.PutUint32(buf[8:12], uint32(len(payload)))
	copy(buf[12:], payload)
	return buf
}

// encodeDoubaoV3Frame encodes a session-level Volcengine V3 binary frame with sessionID.
func encodeDoubaoV3Frame(msgType byte, serial byte, eventID uint32, sessionID string, payload []byte) []byte {
	sidBytes := []byte(sessionID)
	total := 4 + 4 + 4 + len(sidBytes) + 4 + len(payload)
	buf := make([]byte, total)
	buf[0] = 0x11
	buf[1] = (msgType << 4) | 0x04
	buf[2] = (serial << 4) | 0x00
	buf[3] = 0x00
	off := 4
	binary.BigEndian.PutUint32(buf[off:off+4], eventID)
	off += 4
	binary.BigEndian.PutUint32(buf[off:off+4], uint32(len(sidBytes)))
	off += 4
	copy(buf[off:off+len(sidBytes)], sidBytes)
	off += len(sidBytes)
	binary.BigEndian.PutUint32(buf[off:off+4], uint32(len(payload)))
	off += 4
	copy(buf[off:], payload)
	return buf
}

// decodeDoubaoV3Frame parses both connection-level (50/51/52, no sessionID) and session-level
// frames, automatically gunzipping payloads when compression nibble (raw[2]&0x0F) == 1.
func decodeDoubaoV3Frame(raw []byte) (eventID uint32, payload []byte, ok bool) {
	if len(raw) < 12 {
		return 0, nil, false
	}
	hdrBytes := int(raw[0]&0x0F) * 4
	if hdrBytes < 4 || len(raw) < hdrBytes+8 {
		return 0, nil, false
	}
	compress := raw[2] & 0x0F
	off := hdrBytes
	eventID = binary.BigEndian.Uint32(raw[off : off+4])
	off += 4

	if !isDoubaoConnEvent(eventID) {
		if off+4 > len(raw) {
			return 0, nil, false
		}
		sidLen := int(binary.BigEndian.Uint32(raw[off : off+4]))
		off += 4 + sidLen
	}
	if off+4 > len(raw) {
		return 0, nil, false
	}
	pLen := int(binary.BigEndian.Uint32(raw[off : off+4]))
	off += 4
	if off+pLen > len(raw) {
		return 0, nil, false
	}
	body := raw[off : off+pLen]
	if compress == 1 && len(body) > 0 {
		gr, err := gzip.NewReader(bytes.NewReader(body))
		if err != nil {
			return 0, nil, false
		}
		decompressed, rErr := io.ReadAll(io.LimitReader(gr, 4<<20))
		_ = gr.Close()
		if rErr != nil {
			return 0, nil, false
		}
		body = decompressed
	}
	return eventID, body, true
}

func (s *doubaoSession) sendV3ConnJSON(eventID uint32, v any) error {
	if s.closed.Load() {
		return ErrSessionClosed
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return s.ws.writeFrame(wsOpBinary, encodeDoubaoV3ConnFrame(0x1, 0x1, eventID, raw))
}

func (s *doubaoSession) sendV3SessionJSON(eventID uint32, sessionID string, v any) error {
	if s.closed.Load() {
		return ErrSessionClosed
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return s.ws.writeFrame(wsOpBinary, encodeDoubaoV3Frame(0x1, 0x1, eventID, sessionID, raw))
}

func (s *doubaoSession) SendPCM16k(pcm16 []int16) error {
	if s.closed.Load() {
		return ErrSessionClosed
	}
	raw := make([]byte, len(pcm16)*2)
	for i, sample := range pcm16 {
		binary.LittleEndian.PutUint16(raw[i*2:i*2+2], uint16(sample))
	}
	frame := encodeDoubaoV3Frame(0x2, 0x0, doubaoEvTaskRequest, s.sessionID, raw)
	return s.ws.writeFrame(wsOpBinary, frame)
}

// SendPlaybackReceipt sends client-side interrupt event (doubaoEvClientCancel) on stop —
// never sends server-only ASRInfo(450) upstream.
func (s *doubaoSession) SendPlaybackReceipt(r PlaybackReceipt) error {
	if !r.Stopped {
		return nil
	}
	return s.sendV3SessionJSON(doubaoEvClientCancel, s.sessionID, map[string]any{
		"run_id":          r.RunID,
		"turn_id":         r.TurnID,
		"played_audio_ms": r.PlayedAudioMS,
		"interrupted":     true,
	})
}

func (s *doubaoSession) CancelResponse(runID string, itemID string, playedMS int64) error {
	return s.SendPlaybackReceipt(PlaybackReceipt{
		RunID:         runID,
		TurnID:        itemID,
		PlayedAudioMS: playedMS,
		Stopped:       true,
	})
}

// InjectMemory replays warm turns via ChatTextQuery(501) without sending duplicate StartSession(100).
func (s *doubaoSession) InjectMemory(turns []MemoryTurn) error {
	if len(turns) == 0 {
		return nil
	}
	var sb strings.Builder
	for _, t := range turns {
		sb.WriteString(t.Role)
		sb.WriteString(": ")
		sb.WriteString(t.Text)
		sb.WriteByte('\n')
	}
	return s.sendV3SessionJSON(doubaoEvChatTextQuery, s.sessionID, map[string]any{
		"content": sb.String(),
		"context": true,
	})
}

func (s *doubaoSession) InjectToolResult(callID, output string, speak bool) error {
	return s.sendV3SessionJSON(doubaoEvChatTTSText, s.sessionID, map[string]any{
		"call_id": callID,
		"content": output,
		"start":   true,
		"end":     speak,
	})
}

func (s *doubaoSession) SpeakSoothing(text string) error {
	return s.sendV3SessionJSON(doubaoEvChatTTSText, s.sessionID, map[string]any{
		"content": text,
		"start":   true,
		"end":     true,
	})
}

func (s *doubaoSession) Events() <-chan LiveEvent { return s.events }

func (s *doubaoSession) Close() error {
	var err error
	s.closeOnce.Do(func() {
		s.closed.Store(true)
		close(s.quit)
		err = s.ws.close()
	})
	return err
}

func (s *doubaoSession) emit(ev LiveEvent) {
	select {
	case s.events <- ev:
	case <-s.quit:
	}
}

func (s *doubaoSession) readLoop() {
	defer close(s.events)
	for {
		op, raw, err := s.ws.readFrame()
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
		if op != wsOpBinary {
			continue
		}
		evID, payload, ok := decodeDoubaoV3Frame(raw)
		if !ok {
			continue
		}
		switch evID {
		case doubaoEvConnStarted:
			s.emit(LiveEvent{Kind: LiveEventState, State: "live"})
		case doubaoEvConnFailed:
			s.emit(LiveEvent{Kind: LiveEventError, Err: fmt.Errorf("doubao conn failed: %s", string(payload))})
			return
		case doubaoEvConnFinished:
			s.emit(LiveEvent{Kind: LiveEventState, State: "closed"})
			return
		case doubaoEvASRInfo:
			var info struct {
				Text string `json:"text"`
			}
			_ = json.Unmarshal(payload, &info)
			s.emit(LiveEvent{Kind: LiveEventBargeIn, Text: info.Text})
			if info.Text != "" {
				s.emit(LiveEvent{Kind: LiveEventTranscript, Text: info.Text, Channel: 1, Final: true})
			}
		case doubaoEvTTSResponse:
			pcm8 := s.decimate24to8(payload)
			if len(pcm8) > 0 {
				tid := fmt.Sprintf("db_%d", s.turnSeq.Add(1))
				s.emit(LiveEvent{Kind: LiveEventAudio, PCM8k: pcm8, RunID: s.sessionID, TurnID: tid})
			}
		case doubaoEvToolCall:
			var tc struct {
				CallID    string          `json:"call_id"`
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
			}
			if jErr := json.Unmarshal(payload, &tc); jErr == nil && tc.Name != "" {
				s.emit(LiveEvent{
					Kind:       LiveEventToolCall,
					ToolCallID: tc.CallID,
					ToolName:   tc.Name,
					ToolArgs:   tc.Arguments,
				})
			}
		case doubaoEvChatResponse:
			var chat struct {
				Content   string `json:"content"`
				RunID     string `json:"run_id"`
				TurnID    string `json:"turn_id"`
				ToolCalls []struct {
					ID        string          `json:"id"`
					Name      string          `json:"name"`
					Arguments json.RawMessage `json:"arguments"`
				} `json:"tool_calls"`
			}
			if jErr := json.Unmarshal(payload, &chat); jErr == nil {
				for _, tc := range chat.ToolCalls {
					s.emit(LiveEvent{
						Kind:       LiveEventToolCall,
						ToolCallID: tc.ID,
						ToolName:   tc.Name,
						ToolArgs:   tc.Arguments,
					})
				}
				if chat.Content != "" {
					runID := chat.RunID
					if runID == "" {
						runID = s.sessionID
					}
					turnID := chat.TurnID
					if turnID == "" {
						turnID = fmt.Sprintf("db_%d", s.turnSeq.Load())
					}
					s.emit(LiveEvent{Kind: LiveEventTranscript, Text: chat.Content, Channel: 0, RunID: runID, TurnID: turnID, Final: true})
				}
			}
		}
	}
}

func (s *doubaoSession) decimate24to8(raw24 []byte) []int16 {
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
