package speech

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"tone/internal/audio"
)

const (
	wsGUID            = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	wsOpContinuation  = 0x0
	wsOpText          = 0x1
	wsOpBinary        = 0x2
	wsOpClose         = 0x8
	wsOpPing          = 0x9
	wsOpPong          = 0xA
	defaultBudgetMS   = 600
)

var (
	ErrWSHandshake = errors.New("speech: websocket handshake failed")
	ErrASRStream   = errors.New("speech: asr stream error")
	ErrTTSError    = errors.New("speech: cosyvoice tts error")
)

// wsClient implements minimal RFC 6455 client framing over stdlib net/tls without external dependencies.
type wsClient struct {
	conn   net.Conn
	br     *bufio.Reader
	wMu    sync.Mutex
	closed bool
}

func dialWS(ctx context.Context, rawURL string, headers http.Header) (*wsClient, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	host := u.Host
	if !strings.Contains(host, ":") {
		if u.Scheme == "wss" {
			host += ":443"
		} else {
			host += ":80"
		}
	}

	dialer := &net.Dialer{Timeout: 5 * time.Second}
	var conn net.Conn
	if u.Scheme == "wss" {
		tlsDialer := &tls.Dialer{NetDialer: dialer}
		conn, err = tlsDialer.DialContext(ctx, "tcp", host)
	} else {
		conn, err = dialer.DialContext(ctx, "tcp", host)
	}
	if err != nil {
		return nil, err
	}

	var keyRaw [16]byte
	if _, rErr := rand.Read(keyRaw[:]); rErr != nil {
		_ = conn.Close()
		return nil, rErr
	}
	secKey := base64.StdEncoding.EncodeToString(keyRaw[:])

	reqPath := u.RequestURI()
	if reqPath == "" {
		reqPath = "/"
	}
	var reqBuf bytes.Buffer
	fmt.Fprintf(&reqBuf, "GET %s HTTP/1.1\r\n", reqPath)
	fmt.Fprintf(&reqBuf, "Host: %s\r\n", u.Host)
	reqBuf.WriteString("Upgrade: websocket\r\n")
	reqBuf.WriteString("Connection: Upgrade\r\n")
	fmt.Fprintf(&reqBuf, "Sec-WebSocket-Key: %s\r\n", secKey)
	reqBuf.WriteString("Sec-WebSocket-Version: 13\r\n")
	for k, vals := range headers {
		for _, v := range vals {
			fmt.Fprintf(&reqBuf, "%s: %s\r\n", k, v)
		}
	}
	reqBuf.WriteString("\r\n")

	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	if _, err := conn.Write(reqBuf.Bytes()); err != nil {
		_ = conn.Close()
		return nil, err
	}

	br := bufio.NewReaderSize(conn, 64*1024)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("%w: %v", ErrWSHandshake, err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		_ = conn.Close()
		return nil, fmt.Errorf("%w: status %d", ErrWSHandshake, resp.StatusCode)
	}

	h := sha1.Sum([]byte(secKey + wsGUID))
	wantAccept := base64.StdEncoding.EncodeToString(h[:])
	if !strings.EqualFold(strings.TrimSpace(resp.Header.Get("Sec-WebSocket-Accept")), wantAccept) {
		_ = conn.Close()
		return nil, fmt.Errorf("%w: accept digest mismatch", ErrWSHandshake)
	}
	_ = conn.SetDeadline(time.Time{})

	return &wsClient{conn: conn, br: br}, nil
}

func (c *wsClient) writeFrame(opcode byte, payload []byte) error {
	c.wMu.Lock()
	defer c.wMu.Unlock()
	if c.closed {
		return net.ErrClosed
	}

	var hdr [14]byte
	hdr[0] = 0x80 | (opcode & 0x0F)
	n := len(payload)
	idx := 2
	switch {
	case n <= 125:
		hdr[1] = 0x80 | byte(n)
	case n <= 65535:
		hdr[1] = 0x80 | 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(n))
		idx = 4
	default:
		hdr[1] = 0x80 | 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(n))
		idx = 10
	}

	var mask [4]byte
	if _, err := rand.Read(mask[:]); err != nil {
		return err
	}
	copy(hdr[idx:idx+4], mask[:])
	idx += 4

	frame := make([]byte, idx+n)
	copy(frame[:idx], hdr[:idx])
	for i := 0; i < n; i++ {
		frame[idx+i] = payload[i] ^ mask[i%4]
	}
	_, err := c.conn.Write(frame)
	return err
}

func (c *wsClient) readFrame() (byte, []byte, error) {
	var msgOp byte
	var msgBuf bytes.Buffer

	for {
		var h2 [2]byte
		if _, err := io.ReadFull(c.br, h2[:]); err != nil {
			return 0, nil, err
		}
		fin := (h2[0] & 0x80) != 0
		op := h2[0] & 0x0F
		masked := (h2[1] & 0x80) != 0
		pLen := uint64(h2[1] & 0x7F)

		switch pLen {
		case 126:
			var ext [2]byte
			if _, err := io.ReadFull(c.br, ext[:]); err != nil {
				return 0, nil, err
			}
			pLen = uint64(binary.BigEndian.Uint16(ext[:]))
		case 127:
			var ext [8]byte
			if _, err := io.ReadFull(c.br, ext[:]); err != nil {
				return 0, nil, err
			}
			pLen = binary.BigEndian.Uint64(ext[:])
		}
		if pLen > 16<<20 {
			return 0, nil, errors.New("speech: websocket frame too large")
		}

		var mask [4]byte
		if masked {
			if _, err := io.ReadFull(c.br, mask[:]); err != nil {
				return 0, nil, err
			}
		}
		payload := make([]byte, int(pLen))
		if _, err := io.ReadFull(c.br, payload); err != nil {
			return 0, nil, err
		}
		if masked {
			for i := range payload {
				payload[i] ^= mask[i%4]
			}
		}

		switch op {
		case wsOpPing:
			_ = c.writeFrame(wsOpPong, payload)
			continue
		case wsOpPong:
			continue
		case wsOpClose:
			return wsOpClose, payload, io.EOF
		case wsOpText, wsOpBinary:
			msgOp = op
			msgBuf.Write(payload)
		case wsOpContinuation:
			msgBuf.Write(payload)
		}

		if fin {
			return msgOp, msgBuf.Bytes(), nil
		}
	}
}

func (c *wsClient) close() error {
	c.wMu.Lock()
	if c.closed {
		c.wMu.Unlock()
		return nil
	}
	c.closed = true
	c.wMu.Unlock()
	_ = c.writeFrame(wsOpClose, []byte{0x03, 0xE8})
	return c.conn.Close()
}

// ASREvent matches AsrServe /v1/stream JSON output frames.
type ASREvent struct {
	Delta        string  `json:"delta"`
	AudioMS      int     `json:"audio_ms"`
	InferenceMS  float64 `json:"inference_ms"`
	Done         bool    `json:"done"`
	Utterance    int     `json:"utterance"`
	UtteranceEnd bool    `json:"utterance_end"`
	Text         string  `json:"text,omitempty"`
	Error        string  `json:"error,omitempty"`
	Code         string  `json:"code,omitempty"`
}

// ASRStream manages an active full-duplex AsrServe /v1/stream WebSocket session.
type ASRStream struct {
	ws        *wsClient
	SessionID string
}

// AsrServeClient speaks the AsrServe WebSocket (/v1/stream) and HTTP (/v1/transcribe) wire protocols.
type AsrServeClient struct {
	BaseURL    string
	Token      string
	HTTPClient *http.Client
}

// NewAsrServeClient initializes an AsrServe client targeting baseURL (e.g. http://127.0.0.1:17003).
func NewAsrServeClient(baseURL, token string) *AsrServeClient {
	return &AsrServeClient{
		BaseURL: strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		Token:   token,
		HTTPClient: &http.Client{
			Timeout: 30 * time.Second,
		},
	}
}

// OpenStream opens a streaming 16kHz int16 LE PCM session on /v1/stream.
func (c *AsrServeClient) OpenStream(ctx context.Context, contextPrompt string) (*ASRStream, error) {
	wsURL := c.BaseURL + "/v1/stream"
	if strings.HasPrefix(wsURL, "https://") {
		wsURL = "wss://" + strings.TrimPrefix(wsURL, "https://")
	} else if strings.HasPrefix(wsURL, "http://") {
		wsURL = "ws://" + strings.TrimPrefix(wsURL, "http://")
	}

	hdr := make(http.Header)
	if c.Token != "" {
		hdr.Set("Authorization", "Bearer "+c.Token)
	}
	ws, err := dialWS(ctx, wsURL, hdr)
	if err != nil {
		return nil, err
	}

	cfgBytes, err := json.Marshal(map[string]string{"context": contextPrompt})
	if err != nil {
		_ = ws.close()
		return nil, err
	}
	if err := ws.writeFrame(wsOpText, cfgBytes); err != nil {
		_ = ws.close()
		return nil, err
	}

	_, readyBytes, err := ws.readFrame()
	if err != nil {
		_ = ws.close()
		return nil, fmt.Errorf("%w: read ready frame: %v", ErrASRStream, err)
	}
	var ready struct {
		Ready     bool   `json:"ready"`
		SessionID string `json:"session_id"`
		Error     string `json:"error"`
	}
	if err := json.Unmarshal(readyBytes, &ready); err != nil {
		_ = ws.close()
		return nil, fmt.Errorf("%w: decode ready frame: %v", ErrASRStream, err)
	}
	if ready.Error != "" {
		_ = ws.close()
		return nil, fmt.Errorf("%w: %s", ErrASRStream, ready.Error)
	}
	return &ASRStream{
		ws:        ws,
		SessionID: ready.SessionID,
	}, nil
}

// SendPCM16k sends 16kHz mono int16 LE PCM bytes over the active WebSocket stream.
func (s *ASRStream) SendPCM16k(pcm16 []int16) error {
	if len(pcm16) == 0 {
		return nil
	}
	buf := make([]byte, len(pcm16)*2)
	for i, v := range pcm16 {
		binary.LittleEndian.PutUint16(buf[i*2:i*2+2], uint16(v))
	}
	return s.ws.writeFrame(wsOpBinary, buf)
}

// End signals end-of-audio ("end") to flush final ASR tokens.
func (s *ASRStream) End() error {
	return s.ws.writeFrame(wsOpText, []byte("end"))
}

// Recv reads the next AsrServe event frame.
func (s *ASRStream) Recv() (ASREvent, error) {
	_, raw, err := s.ws.readFrame()
	if err != nil {
		return ASREvent{}, err
	}
	var ev ASREvent
	if uErr := json.Unmarshal(raw, &ev); uErr != nil {
		return ASREvent{}, fmt.Errorf("%w: %v", ErrASRStream, uErr)
	}
	if ev.Error != "" {
		return ev, fmt.Errorf("%w: %s (%s)", ErrASRStream, ev.Error, ev.Code)
	}
	return ev, nil
}

// Close closes the WebSocket stream.
func (s *ASRStream) Close() error {
	if s == nil || s.ws == nil {
		return nil
	}
	return s.ws.close()
}

// TranscribeOffline sends float32 LE 16kHz PCM to POST /v1/transcribe (used for 10s challenge enrollment).
func (c *AsrServeClient) TranscribeOffline(ctx context.Context, pcm16k []int16, contextPrompt string) (string, error) {
	body := make([]byte, len(pcm16k)*4)
	for i, s := range pcm16k {
		f := float32(s) / 32768.0
		binary.LittleEndian.PutUint32(body[i*4:i*4+4], math.Float32bits(f))
	}
	reqURL := c.BaseURL + "/v1/transcribe?context=" + url.QueryEscape(contextPrompt)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, reqURL, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%w: status %d: %s", ErrASRStream, resp.StatusCode, string(raw))
	}
	var out struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", err
	}
	return out.Text, nil
}

// EngineLocalCosy identifies the local Fun-CosyVoice3 TTS engine.
const EngineLocalCosy = "local_cosy"

// CosyBuiltinVoices returns the curated local Fun-CosyVoice3 SFT preset voices.
func CosyBuiltinVoices() []VoiceCatalogItem {
	return []VoiceCatalogItem{
		{
			CatalogKey:  EngineLocalCosy + ":中文女",
			EngineKind:  EngineLocalCosy,
			SpeakerRef:  "中文女",
			Name:        "中文女 · 标准普通话女声",
			Gender:      "female",
			Lang:        "zh-CN",
			Tags:        []string{"女声", "标准普通话", "客服", "温和"},
			SampleText:  "您好，欢迎致电智能语音服务，请问有什么可以帮您？",
			TargetModel: "Fun-CosyVoice3",
		},
		{
			CatalogKey:  EngineLocalCosy + ":中文男",
			EngineKind:  EngineLocalCosy,
			SpeakerRef:  "中文男",
			Name:        "中文男 · 沉稳普通话男声",
			Gender:      "male",
			Lang:        "zh-CN",
			Tags:        []string{"男声", "标准普通话", "沉稳", "通知"},
			SampleText:  "您好，为您播报最新服务通知与办理进度。",
			TargetModel: "Fun-CosyVoice3",
		},
		{
			CatalogKey:  EngineLocalCosy + ":粤语女",
			EngineKind:  EngineLocalCosy,
			SpeakerRef:  "粤语女",
			Name:        "粤语女 · 亲切粤语女声",
			Gender:      "female",
			Lang:        "zh-HK",
			Tags:        []string{"女声", "粤语", "方言", "亲切"},
			SampleText:  "你好，多谢致电服务热线，请问有咩可以帮到你？",
			TargetModel: "Fun-CosyVoice3",
		},
		{
			CatalogKey:  EngineLocalCosy + ":英文女",
			EngineKind:  EngineLocalCosy,
			SpeakerRef:  "英文女",
			Name:        "英文女 · 自然英文女声",
			Gender:      "female",
			Lang:        "en-US",
			Tags:        []string{"女声", "英文", "自然", "双语"},
			SampleText:  "Hello, thank you for calling. How may I assist you today?",
			TargetModel: "Fun-CosyVoice3",
		},
		{
			CatalogKey:  EngineLocalCosy + ":英文男",
			EngineKind:  EngineLocalCosy,
			SpeakerRef:  "英文男",
			Name:        "英文男 · 清晰英文男声",
			Gender:      "male",
			Lang:        "en-US",
			Tags:        []string{"男声", "英文", "清晰", "商务"},
			SampleText:  "Good afternoon, your request has been confirmed.",
			TargetModel: "Fun-CosyVoice3",
		},
		{
			CatalogKey:  EngineLocalCosy + ":日语男",
			EngineKind:  EngineLocalCosy,
			SpeakerRef:  "日语男",
			Name:        "日语男 · 自然日语男声",
			Gender:      "male",
			Lang:        "ja-JP",
			Tags:        []string{"男声", "日语", "自然", "礼貌"},
			SampleText:  "お電話ありがとうございます。ご用件をお伺いいたします。",
			TargetModel: "Fun-CosyVoice3",
		},
		{
			CatalogKey:  EngineLocalCosy + ":韩语女",
			EngineKind:  EngineLocalCosy,
			SpeakerRef:  "韩语女",
			Name:        "韩语女 · 温柔韩语女声",
			Gender:      "female",
			Lang:        "ko-KR",
			Tags:        []string{"女声", "韩语", "温柔", "客服"},
			SampleText:  "안녕하세요, 고객 서비스 센터입니다. 무엇을 도와드릴까요?",
			TargetModel: "Fun-CosyVoice3",
		},
	}
}

// TTSRequest configures a CosyVoice3 streaming synthesis request.
type TTSRequest struct {
	Text         string
	SpeakerID    string
	PromptText   string
	InstructText string
	Instructions string
	VoicePrompt  string
	PromptWAV    []byte
	Mode         string // "sft" (default), "zero_shot", "instruct"
}

// CosyVoiceClient streams 24kHz int16 LE PCM from Fun-CosyVoice3 HTTP endpoints.
type CosyVoiceClient struct {
	BaseURL    string
	HTTPClient *http.Client
}

// NewCosyVoiceClient constructs a streaming CosyVoice3 client targeting baseURL (e.g. http://127.0.0.1:50000).
func NewCosyVoiceClient(baseURL string) *CosyVoiceClient {
	return &CosyVoiceClient{
		BaseURL: strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		HTTPClient: &http.Client{
			Timeout: 30 * time.Second,
		},
	}
}

// SynthesizeStream streams 20ms 24kHz frames (480 samples = 960 bytes) into onChunk24k as chunks arrive.
func (c *CosyVoiceClient) SynthesizeStream(ctx context.Context, req TTSRequest, onChunk24k func(pcm24k []int16) error) (time.Duration, error) {
	if onChunk24k == nil {
		return 0, errors.New("speech: nil onChunk24k callback")
	}
	mode := strings.TrimSpace(req.Mode)
	if mode == "" {
		mode = "sft"
	}

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("tts_text", req.Text)
	switch mode {
	case "zero_shot":
		_ = mw.WriteField("prompt_text", req.PromptText)
		if len(req.PromptWAV) > 0 {
			fw, err := mw.CreateFormFile("prompt_wav", "prompt.wav")
			if err != nil {
				return 0, err
			}
			if _, err := fw.Write(req.PromptWAV); err != nil {
				return 0, err
			}
		}
	case "instruct":
		spk := strings.TrimSpace(req.SpeakerID)
		if spk == "" {
			spk = "中文女"
		}
		instruct := strings.TrimSpace(req.InstructText)
		if instruct == "" {
			instruct = strings.TrimSpace(req.Instructions)
		}
		if instruct == "" {
			instruct = strings.TrimSpace(req.VoicePrompt)
		}
		_ = mw.WriteField("spk_id", spk)
		_ = mw.WriteField("instruct_text", instruct)
	default:
		spk := strings.TrimSpace(req.SpeakerID)
		if spk == "" {
			spk = "default"
		}
		_ = mw.WriteField("spk_id", spk)
	}
	if err := mw.Close(); err != nil {
		return 0, err
	}

	start := time.Now()
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/inference_"+mode, &buf)
	if err != nil {
		return 0, err
	}
	httpReq.Header.Set("Content-Type", mw.FormDataContentType())

	resp, err := c.HTTPClient.Do(httpReq)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return 0, fmt.Errorf("%w: status %d: %s", ErrTTSError, resp.StatusCode, string(errBody))
	}

	const frameBytes24k = audio.FrameSamples24k20ms * 2 // 960 bytes
	rawChunk := make([]byte, frameBytes24k)
	pcm24k := make([]int16, audio.FrameSamples24k20ms)
	var firstAudio time.Duration
	pending := 0

	for {
		if ctx.Err() != nil {
			return firstAudio, ctx.Err()
		}
		n, rErr := resp.Body.Read(rawChunk[pending:])
		if n > 0 {
			if firstAudio == 0 {
				firstAudio = time.Since(start)
			}
			pending += n
			if pending == frameBytes24k {
				for i := 0; i < audio.FrameSamples24k20ms; i++ {
					pcm24k[i] = int16(binary.LittleEndian.Uint16(rawChunk[i*2 : i*2+2]))
				}
				if cErr := onChunk24k(pcm24k); cErr != nil {
					return firstAudio, cErr
				}
				pending = 0
			}
		}
		if rErr != nil {
			if errors.Is(rErr, io.EOF) {
				if pending >= 2 {
					samples := pending / 2
					clear(pcm24k)
					for i := 0; i < samples; i++ {
						pcm24k[i] = int16(binary.LittleEndian.Uint16(rawChunk[i*2 : i*2+2]))
					}
					if cErr := onChunk24k(pcm24k); cErr != nil {
						return firstAudio, cErr
					}
				}
				return firstAudio, nil
			}
			return firstAudio, rErr
		}
	}
}

// SynthesizeWAV collects SynthesizeStream into a 24kHz mono 16-bit PCM WAV byte slice.
func (c *CosyVoiceClient) SynthesizeWAV(ctx context.Context, req TTSRequest) ([]byte, error) {
	var allPCM []int16
	_, err := c.SynthesizeStream(ctx, req, func(pcm24k []int16) error {
		allPCM = append(allPCM, pcm24k...)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return EncodeMonoWAV(allPCM, 24000), nil
}

// TurnLatency records the 5-stage end-to-end <600ms speech budget breakdown.
type TurnLatency struct {
	VADConfirmMS      float64
	ASRFinalMS        float64
	KBRetrieveMS      float64
	LLMFirstTokenMS   float64
	TTSFirstAudioMS   float64
	TotalFirstAudioMS float64
}

// PipelineConfig configures a real-time full-duplex call speech pipeline.
type PipelineConfig struct {
	CallID    string
	ASR       *AsrServeClient
	TTS       *CosyVoiceClient
	Guard     *GuardEngine
	Pacer     *audio.Pacer
	Responder func(ctx context.Context, transcript string) (reply string, kbMS float64, llmMS float64, err error)
	OnBrake   func(ctx context.Context, alert GuardAlert)
}

// Pipeline connects 8k->16k resampling, AsrServe, GuardEngine, LLM/KB responder, CosyVoice3, 24k->8k resampling,
// and the 20ms Pacer within the <600ms P95 first-audio budget and <=15ms red-line flush SLA.
type Pipeline struct {
	cfg      PipelineConfig
	up       *audio.UpResampler8to16
	down     *audio.DownResampler24to8
	mu       sync.Mutex
	ttsCan   context.CancelFunc
	metrics  []TurnLatency
	brakeMS  float64
}

// NewPipeline initializes a per-call streaming speech pipeline.
func NewPipeline(cfg PipelineConfig) *Pipeline {
	return &Pipeline{
		cfg:  cfg,
		up:   audio.NewUpResampler8to16(),
		down: audio.NewDownResampler24to8(),
	}
}

// Interrupt immediately halts active TTS streaming, resets the 20ms Pacer (<15ms), and resets downsampler state.
func (p *Pipeline) Interrupt() time.Duration {
	start := time.Now()
	p.mu.Lock()
	cancel := p.ttsCan
	p.ttsCan = nil
	p.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if p.cfg.Pacer != nil {
		p.cfg.Pacer.ResetHard()
	}
	p.down.Reset()
	dur := time.Since(start)
	p.mu.Lock()
	p.brakeMS = float64(dur.Microseconds()) / 1000.0
	p.mu.Unlock()
	return dur
}

// RunTurn executes a complete ASR -> GuardEngine -> Responder -> CosyVoice3 -> 24k->8k -> Pacer turn,
// recording end-to-end latency breakdown.
func (p *Pipeline) RunTurn(ctx context.Context, customerPCM8k [][]int16, vadConfirmMS float64, contextPrompt string) (TurnLatency, error) {
	var lat TurnLatency
	lat.VADConfirmMS = vadConfirmMS
	turnStart := time.Now()

	stream, err := p.cfg.ASR.OpenStream(ctx, contextPrompt)
	if err != nil {
		return lat, err
	}
	defer stream.Close()

	upBuf := audio.AcquireFrame320()
	defer audio.ReleaseFrame320(upBuf)

	for _, frame8k := range customerPCM8k {
		n, rErr := p.up.Process(upBuf[:], frame8k)
		if rErr != nil {
			return lat, rErr
		}
		if sErr := stream.SendPCM16k(upBuf[:n]); sErr != nil {
			return lat, sErr
		}
	}
	if err := stream.End(); err != nil {
		return lat, err
	}

	var fullText strings.Builder
	for {
		ev, rErr := stream.Recv()
		if rErr != nil {
			return lat, rErr
		}
		if ev.Delta != "" {
			fullText.WriteString(ev.Delta)
			if p.cfg.Guard != nil {
				gres := p.cfg.Guard.EvaluatePartial(p.cfg.CallID, fullText.String())
				if gres.FlushTransfer {
					p.Interrupt()
					if p.cfg.OnBrake != nil && gres.TopHit != nil {
						p.cfg.OnBrake(ctx, GuardAlert{
							CallID:     p.cfg.CallID,
							Hit:        *gres.TopHit,
							Transcript: fullText.String(),
							FiredAt:    time.Now(),
						})
					}
					lat.ASRFinalMS = float64(time.Since(turnStart).Microseconds()) / 1000.0
					lat.TotalFirstAudioMS = vadConfirmMS + lat.ASRFinalMS
					return lat, nil
				}
			}
		}
		if ev.Done {
			if ev.Text != "" {
				fullText.Reset()
				fullText.WriteString(ev.Text)
			}
			break
		}
	}
	lat.ASRFinalMS = float64(time.Since(turnStart).Microseconds()) / 1000.0

	if p.cfg.Responder == nil || p.cfg.TTS == nil {
		lat.TotalFirstAudioMS = vadConfirmMS + lat.ASRFinalMS
		p.recordLatency(lat)
		return lat, nil
	}

	reply, kbMS, llmMS, err := p.cfg.Responder(ctx, fullText.String())
	if err != nil {
		return lat, err
	}
	lat.KBRetrieveMS = kbMS
	lat.LLMFirstTokenMS = llmMS

	ttsCtx, ttsCancel := context.WithCancel(ctx)
	p.mu.Lock()
	p.ttsCan = ttsCancel
	p.mu.Unlock()
	defer func() {
		ttsCancel()
		p.mu.Lock()
		p.ttsCan = nil
		p.mu.Unlock()
	}()

	downBuf := audio.AcquireFrame160()
	defer audio.ReleaseFrame160(downBuf)
	ulawBuf := make([]byte, audio.FrameSamples20ms)

	ttsFirst, err := p.cfg.TTS.SynthesizeStream(ttsCtx, TTSRequest{
		Text: reply,
		Mode: "sft",
	}, func(pcm24k []int16) error {
		n, dErr := p.down.Process(downBuf[:], pcm24k)
		if dErr != nil {
			return dErr
		}
		for i := 0; i < n; i++ {
			ulawBuf[i] = audio.LinearToULaw(downBuf[i])
		}
		if p.cfg.Pacer != nil {
			return p.cfg.Pacer.Enqueue(ulawBuf[:n])
		}
		return nil
	})
	if err != nil {
		return lat, err
	}
	lat.TTSFirstAudioMS = float64(ttsFirst.Microseconds()) / 1000.0
	lat.TotalFirstAudioMS = vadConfirmMS + lat.ASRFinalMS + kbMS + llmMS + lat.TTSFirstAudioMS
	p.recordLatency(lat)
	return lat, nil
}

func (p *Pipeline) recordLatency(lat TurnLatency) {
	p.mu.Lock()
	p.metrics = append(p.metrics, lat)
	p.mu.Unlock()
}

// P95FirstAudioMS returns the 95th-percentile end-to-end first-audio latency across recorded turns.
func (p *Pipeline) P95FirstAudioMS() float64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.metrics) == 0 {
		return 0
	}
	vals := make([]float64, len(p.metrics))
	for i, m := range p.metrics {
		vals[i] = m.TotalFirstAudioMS
	}
	sort.Float64s(vals)
	idx := int(float64(len(vals)-1) * 0.95)
	return vals[idx]
}

// LastInterruptMS returns the duration of the most recent Interrupt() call in milliseconds.
func (p *Pipeline) LastInterruptMS() float64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.brakeMS
}

// BudgetTargetMS returns the frozen 600ms P95 end-to-end budget constant.
func BudgetTargetMS() int {
	return defaultBudgetMS
}
