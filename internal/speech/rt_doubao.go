package speech

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"

	"vox/internal/audio"
)

const (
	doubaoEvStartConn    uint32 = 1
	doubaoEvStartSession uint32 = 100
	doubaoEvTaskRequest  uint32 = 200
	doubaoEvTTSResponse  uint32 = 352
	doubaoEvASRInfo      uint32 = 450
	doubaoEvChatTTSText  uint32 = 500
	doubaoEvChatResponse uint32 = 550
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

	if err := s.sendV3JSON(doubaoEvStartConn, "", map[string]any{}); err != nil {
		_ = ws.close()
		return nil, err
	}
	if err := s.sendV3JSON(doubaoEvStartSession, s.sessionID, map[string]any{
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
	closeOnce sync.Once
	closed    atomic.Bool
}

func (s *doubaoSession) Kind() string { return DriverDoubaoRT }

// encodeDoubaoV3Frame encodes a Volcengine V3 binary frame:
// [4B header: ver=1|hdrSize=1, msgType|flags=withEvent(0x04), serial|compress, reserved]
// [4B eventID] [4B sessionIDLen + sessionID] [4B payloadLen + payload].
func encodeDoubaoV3Frame(msgType byte, serial byte, eventID uint32, sessionID string, payload []byte) []byte {
	sidBytes := []byte(sessionID)
	total := 4 + 4 + 4 + len(sidBytes) + 4 + len(payload)
	buf := make([]byte, total)
	buf[0] = 0x11                    // version 1, header size 1 (4 bytes)
	buf[1] = (msgType << 4) | 0x04   // flags: 0x04 = event id present
	buf[2] = (serial << 4) | 0x00    // serialization (1=JSON, 0=raw), compression=0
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

func decodeDoubaoV3Frame(raw []byte) (eventID uint32, payload []byte, ok bool) {
	if len(raw) < 12 {
		return 0, nil, false
	}
	hdrBytes := int(raw[0]&0x0F) * 4
	if hdrBytes < 4 || len(raw) < hdrBytes+8 {
		return 0, nil, false
	}
	off := hdrBytes
	eventID = binary.BigEndian.Uint32(raw[off : off+4])
	off += 4
	if off+4 > len(raw) {
		return 0, nil, false
	}
	sidLen := int(binary.BigEndian.Uint32(raw[off : off+4]))
	off += 4 + sidLen
	if off+4 > len(raw) {
		return 0, nil, false
	}
	pLen := int(binary.BigEndian.Uint32(raw[off : off+4]))
	off += 4
	if off+pLen > len(raw) {
		return 0, nil, false
	}
	return eventID, raw[off : off+pLen], true
}

func (s *doubaoSession) sendV3JSON(eventID uint32, sessionID string, v any) error {
	if s.closed.Load() {
		return ErrSessionClosed
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	frame := encodeDoubaoV3Frame(0x1, 0x1, eventID, sessionID, raw)
	return s.ws.writeFrame(wsOpBinary, frame)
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

func (s *doubaoSession) SendPlaybackReceipt(r PlaybackReceipt) error {
	if !r.Stopped {
		return nil
	}
	return s.sendV3JSON(doubaoEvASRInfo, s.sessionID, map[string]any{
		"played_audio_ms": r.PlayedAudioMS,
		"interrupted":     true,
	})
}

func (s *doubaoSession) CancelResponse(_ string, _ string, playedMS int64) error {
	return s.SendPlaybackReceipt(PlaybackReceipt{PlayedAudioMS: playedMS, Stopped: true})
}

func (s *doubaoSession) InjectMemory(turns []MemoryTurn) error {
	if len(turns) == 0 {
		return nil
	}
	return s.sendV3JSON(doubaoEvStartSession, s.sessionID, map[string]any{
		"history": turns,
	})
}

func (s *doubaoSession) InjectToolResult(callID, output string, speak bool) error {
	return s.sendV3JSON(doubaoEvChatTTSText, s.sessionID, map[string]any{
		"call_id": callID,
		"content": output,
		"start":   true,
		"end":     speak,
	})
}

func (s *doubaoSession) SpeakSoothing(text string) error {
	return s.sendV3JSON(doubaoEvChatTTSText, s.sessionID, map[string]any{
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
				s.emit(LiveEvent{Kind: LiveEventAudio, PCM8k: pcm8})
			}
		case doubaoEvChatResponse:
			var chat struct {
				Content string `json:"content"`
			}
			if jErr := json.Unmarshal(payload, &chat); jErr == nil && chat.Content != "" {
				s.emit(LiveEvent{Kind: LiveEventTranscript, Text: chat.Content, Channel: 0, Final: true})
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
