package speech

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"tone/internal/llm"
	"tone/internal/seal"
)

const (
	defaultSpeechProbeTimeout = 6 * time.Second
	asrProbeSilenceSamples16k = 3200 // 200ms @ 16kHz
)

var errProbeFirstChunkDone = errors.New("speech: probe first chunk received")

// ProbeStoredSpeech transiently borrows the encrypted secret and probes asr, tts, or realtime.
func ProbeStoredSpeech(
	ctx context.Context,
	client *http.Client,
	opener SpeechSecretOpener,
	entry SpeechCred,
) (ok bool, latencyMs int64, detail string) {
	if strings.EqualFold(entry.AuthScheme, AuthSchemeNone) || len(entry.SecretEnc) == 0 {
		return ProbeSpeech(ctx, client, entry.Category, entry.Protocol, entry.BaseURL, entry.ModelName, entry.AuthScheme, entry.AuthHeader, entry.ExtraCfg, nil)
	}
	if opener == nil {
		return false, 0, ErrOpenerMissing.Error()
	}
	kindTag := "cred:" + entry.Category
	err := opener.BorrowSecret(ctx, entry.TenantID, kindTag, entry.ManagedBy, entry.ID, entry.DEKWrap, entry.SecretEnc, func(plain []byte) error {
		buf := make([]byte, len(plain))
		copy(buf, plain)
		ok, latencyMs, detail = ProbeSpeech(ctx, client, entry.Category, entry.Protocol, entry.BaseURL, entry.ModelName, entry.AuthScheme, entry.AuthHeader, entry.ExtraCfg, buf)
		return nil
	})
	if err != nil {
		return false, 0, err.Error()
	}
	return ok, latencyMs, detail
}

// ProbeSpeech executes a minimal streaming probe for asr (200ms silence frame),
// tts (first 24kHz audio chunk), or realtime (WS handshake ready latency).
// It zeroes secret before returning.
func ProbeSpeech(
	ctx context.Context,
	client *http.Client,
	category, protocol, baseURL, modelName, authScheme, authHeader string,
	extraCfg map[string]any,
	secret []byte,
) (ok bool, latencyMs int64, detail string) {
	defer clear(secret)

	if ctx == nil {
		ctx = context.Background()
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultSpeechProbeTimeout)
		defer cancel()
	}
	if client == nil {
		client = &http.Client{Timeout: defaultSpeechProbeTimeout}
	}

	target := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if target == "" {
		return false, 0, ErrEndpointEmpty.Error()
	}

	switch strings.ToLower(strings.TrimSpace(category)) {
	case CategoryASR:
		return probeASR(ctx, client, target, authScheme, secret)
	case CategoryTTS:
		return probeTTS(ctx, client, target, modelName, extraCfg)
	case CategoryRealtime:
		return probeRealtime(ctx, client, protocol, target, modelName, authScheme, authHeader, extraCfg, secret)
	default:
		return false, 0, fmt.Errorf("speech: unsupported probe category %q", category).Error()
	}
}

func probeASR(ctx context.Context, client *http.Client, baseURL, authScheme string, secret []byte) (ok bool, latencyMs int64, detail string) {
	start := time.Now()
	token := ""
	if !strings.EqualFold(authScheme, AuthSchemeNone) && len(secret) > 0 {
		token = strings.TrimSpace(string(secret))
	}
	asr := NewAsrServeClient(baseURL, token)
	asr.HTTPClient = client

	silence := make([]int16, asrProbeSilenceSamples16k)
	// Try HTTP /v1/transcribe first when client carries custom SSRF-guarded transport;
	// fall back to streaming WS /v1/stream if offline endpoint is unavailable.
	if _, err := asr.TranscribeOffline(ctx, silence, ""); err == nil {
		return true, time.Since(start).Milliseconds(), "ok"
	}

	wsURL := baseURL + "/v1/stream"
	if strings.HasPrefix(wsURL, "https://") {
		wsURL = "wss://" + strings.TrimPrefix(wsURL, "https://")
	} else if strings.HasPrefix(wsURL, "http://") {
		wsURL = "ws://" + strings.TrimPrefix(wsURL, "http://")
	}
	hdr := make(http.Header)
	if token != "" {
		hdr.Set("Authorization", "Bearer "+token)
	}
	ws, err := dialWSWithClient(ctx, wsURL, hdr, client)
	if err != nil {
		return false, time.Since(start).Milliseconds(), err.Error()
	}
	defer func() {
		if closeErr := ws.close(); closeErr != nil && !ok && detail == "" {
			detail = closeErr.Error()
		}
	}()

	cfgBytes, err := json.Marshal(map[string]string{"context": ""})
	if err != nil {
		return false, time.Since(start).Milliseconds(), err.Error()
	}
	if err := ws.writeFrame(wsOpText, cfgBytes); err != nil {
		return false, time.Since(start).Milliseconds(), err.Error()
	}
	_, readyRaw, err := ws.readFrame()
	if err != nil {
		return false, time.Since(start).Milliseconds(), err.Error()
	}
	var ready struct {
		Error string `json:"error"`
	}
	if uErr := json.Unmarshal(readyRaw, &ready); uErr == nil && ready.Error != "" {
		return false, time.Since(start).Milliseconds(), ready.Error
	}
	st := &ASRStream{ws: ws}
	if err := st.SendPCM16k(silence); err != nil {
		return false, time.Since(start).Milliseconds(), err.Error()
	}
	if err := st.End(); err != nil {
		return false, time.Since(start).Milliseconds(), err.Error()
	}
	return true, time.Since(start).Milliseconds(), "ok"
}

func probeTTS(ctx context.Context, client *http.Client, baseURL, speakerID string, extraCfg map[string]any) (bool, int64, string) {
	tts := NewCosyVoiceClient(baseURL)
	tts.HTTPClient = client

	spk := strings.TrimSpace(speakerID)
	if spk == "" && extraCfg != nil {
		if raw, ok := extraCfg["speaker_id"].(string); ok {
			spk = strings.TrimSpace(raw)
		}
	}
	if spk == "" {
		spk = "default"
	}

	probeCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	start := time.Now()
	firstChunk, err := tts.SynthesizeStream(probeCtx, TTSRequest{
		Text:      "您好",
		SpeakerID: spk,
		Mode:      "sft",
	}, func(pcm24k []int16) error {
		if len(pcm24k) > 0 {
			cancel()
			return errProbeFirstChunkDone
		}
		return nil
	})
	if err == nil || errors.Is(err, errProbeFirstChunkDone) {
		ms := firstChunk.Milliseconds()
		if ms == 0 {
			ms = time.Since(start).Milliseconds()
		}
		return true, ms, "ok"
	}
	return false, time.Since(start).Milliseconds(), err.Error()
}

func probeRealtime(
	ctx context.Context,
	client *http.Client,
	protocol, baseURL, modelName, authScheme, authHeader string,
	extraCfg map[string]any,
	secret []byte,
) (ok bool, latencyMs int64, detail string) {
	if strings.EqualFold(strings.TrimSpace(protocol), llm.ProtocolLocalOmni) {
		return probeLocalOmni(ctx, client, baseURL, modelName, authScheme, authHeader, extraCfg, secret)
	}

	wsURL := baseURL
	if strings.HasPrefix(wsURL, "https://") {
		wsURL = "wss://" + strings.TrimPrefix(wsURL, "https://")
	} else if strings.HasPrefix(wsURL, "http://") {
		wsURL = "ws://" + strings.TrimPrefix(wsURL, "http://")
	}

	hdr := make(http.Header)
	cfg := LiveConfig{}
	applySpeechAuth(&cfg, authScheme, authHeader, secret)
	defer cfg.Clear()
	if len(cfg.EphemeralAuth) > 0 {
		hdr.Set("Authorization", "Bearer "+string(cfg.EphemeralAuth))
	}
	for k, v := range cfg.Headers {
		hdr.Set(k, v)
	}

	start := time.Now()
	ws, err := dialWSWithClient(ctx, wsURL, hdr, client)
	if err != nil {
		return false, time.Since(start).Milliseconds(), err.Error()
	}
	defer func() {
		if closeErr := ws.close(); closeErr != nil && !ok && detail == "" {
			detail = closeErr.Error()
		}
	}()

	if strings.EqualFold(strings.TrimSpace(protocol), DriverMOSSLive) {
		attachBytes, mErr := json.Marshal(map[string]any{
			"type":       "attach_session",
			"session_id": "probe",
		})
		if mErr != nil {
			return false, time.Since(start).Milliseconds(), mErr.Error()
		}
		if wErr := ws.writeFrame(wsOpText, attachBytes); wErr != nil {
			return false, time.Since(start).Milliseconds(), wErr.Error()
		}
		if deadline, ok := ctx.Deadline(); ok {
			if dErr := ws.conn.SetReadDeadline(deadline); dErr != nil {
				return false, time.Since(start).Milliseconds(), dErr.Error()
			}
		}
		_, raw, rErr := ws.readFrame()
		if rErr != nil {
			return false, time.Since(start).Milliseconds(), rErr.Error()
		}
		var ack struct {
			Type  string `json:"type"`
			Error string `json:"error"`
		}
		if uErr := json.Unmarshal(raw, &ack); uErr == nil && ack.Error != "" {
			return false, time.Since(start).Milliseconds(), ack.Error
		}
	}

	return true, time.Since(start).Milliseconds(), "ok"
}

func probeLocalOmniPolicy() seal.NetPolicy {
	ed := strings.ToLower(strings.TrimSpace(os.Getenv("EDITION")))
	netMode := strings.ToLower(strings.TrimSpace(os.Getenv("TONE_NET_MODE")))
	if ed == "cloud" && netMode != "onprem" {
		return seal.DefaultNetPolicy("cloud")
	}
	return seal.DefaultNetPolicy("onprem")
}

func probeLocalOmni(
	ctx context.Context,
	client *http.Client,
	baseURL, modelName, authScheme, authHeader string,
	extraCfg map[string]any,
	secret []byte,
) (ok bool, latencyMs int64, detail string) {
	pol := probeLocalOmniPolicy()
	if err := pol.CheckLocalOmniURL(baseURL); err != nil {
		return false, 0, err.Error()
	}
	if client == nil || client.Transport == nil {
		client = pol.SafeLocalOmniClient(defaultSpeechProbeTimeout)
	}

	omniCfg := ParseLocalOmniExtra(extraCfg, baseURL, false)

	hdr := make(http.Header)
	cfg := LiveConfig{}
	applySpeechAuth(&cfg, authScheme, authHeader, secret)
	defer cfg.Clear()
	if len(cfg.EphemeralAuth) > 0 {
		hdr.Set("Authorization", "Bearer "+string(cfg.EphemeralAuth))
	}
	for k, v := range cfg.Headers {
		hdr.Set(k, v)
	}

	if omniCfg.Transport == OmniTransportWSRealtime {
		wsURL := baseURL
		if strings.HasPrefix(wsURL, "https://") {
			wsURL = "wss://" + strings.TrimPrefix(wsURL, "https://")
		} else if strings.HasPrefix(wsURL, "http://") {
			wsURL = "ws://" + strings.TrimPrefix(wsURL, "http://")
		}

		start := time.Now()
		ws, err := dialWSWithClient(ctx, wsURL, hdr, client)
		if err != nil {
			return false, time.Since(start).Milliseconds(), err.Error()
		}
		defer func() {
			if closeErr := ws.close(); closeErr != nil && !ok && detail == "" {
				detail = closeErr.Error()
			}
		}()

		sessCfg := map[string]any{
			"modalities":         []string{"text", "audio"},
			"input_audio_format": "pcm16",
			"voice":              omniCfg.OmniVoice,
		}
		if m := strings.TrimSpace(modelName); m != "" {
			sessCfg["input_audio_transcription"] = map[string]string{"model": m}
		}
		updBytes, mErr := json.Marshal(map[string]any{
			"type":    "session.update",
			"session": sessCfg,
		})
		if mErr != nil {
			return false, time.Since(start).Milliseconds(), mErr.Error()
		}
		if wErr := ws.writeFrame(wsOpText, updBytes); wErr != nil {
			return false, time.Since(start).Milliseconds(), wErr.Error()
		}
		if deadline, hasDeadline := ctx.Deadline(); hasDeadline {
			if dErr := ws.conn.SetReadDeadline(deadline); dErr != nil {
				return false, time.Since(start).Milliseconds(), dErr.Error()
			}
		}
		_, raw, rErr := ws.readFrame()
		if rErr != nil {
			return false, time.Since(start).Milliseconds(), rErr.Error()
		}
		var ack struct {
			Type  string          `json:"type"`
			Error json.RawMessage `json:"error"`
		}
		if uErr := json.Unmarshal(raw, &ack); uErr == nil {
			if strings.EqualFold(ack.Type, "error") || (len(ack.Error) > 0 && string(ack.Error) != "null" && string(ack.Error) != `""`) {
				return false, time.Since(start).Milliseconds(), extractOmniProbeError(ack.Error, string(raw))
			}
		}
		return true, time.Since(start).Milliseconds(), "ok (ws_realtime)"
	}

	modelsURL := buildOmniModelsURL(baseURL)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, modelsURL, nil)
	if err != nil {
		return false, 0, err.Error()
	}
	for k, vals := range hdr {
		for _, v := range vals {
			req.Header.Add(k, v)
		}
	}

	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return false, time.Since(start).Milliseconds(), err.Error()
	}
	defer func() {
		if cErr := resp.Body.Close(); cErr != nil && !ok && detail == "" {
			detail = cErr.Error()
		}
	}()

	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if readErr != nil {
		return false, time.Since(start).Milliseconds(), readErr.Error()
	}
	if resp.StatusCode != http.StatusOK {
		msg := strings.TrimSpace(string(body))
		if msg == "" {
			msg = fmt.Sprintf("http %d", resp.StatusCode)
		}
		return false, time.Since(start).Milliseconds(), msg
	}

	var list struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if uErr := json.Unmarshal(body, &list); uErr == nil && len(list.Data) > 0 {
		return true, time.Since(start).Milliseconds(), fmt.Sprintf("ok (http_audio, models=%d)", len(list.Data))
	}
	return true, time.Since(start).Milliseconds(), "ok (http_audio)"
}

func buildOmniModelsURL(baseURL string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	switch {
	case strings.HasSuffix(trimmed, "/v1/models"):
		return trimmed
	case strings.HasSuffix(trimmed, "/v1/chat/completions"):
		return strings.TrimSuffix(trimmed, "/chat/completions") + "/models"
	case strings.HasSuffix(trimmed, "/v1"):
		return trimmed + "/models"
	default:
		return trimmed + "/v1/models"
	}
}

func extractOmniProbeError(raw json.RawMessage, fallback string) string {
	var s string
	if json.Unmarshal(raw, &s) == nil && strings.TrimSpace(s) != "" {
		return strings.TrimSpace(s)
	}
	var obj struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(raw, &obj) == nil && strings.TrimSpace(obj.Message) != "" {
		return strings.TrimSpace(obj.Message)
	}
	return strings.TrimSpace(fallback)
}

// dialWSWithClient dials RFC 6455 WebSocket while honoring any custom DialContext
// on client.Transport (such as internal/seal NetPolicy SSRF dial controls).
func dialWSWithClient(ctx context.Context, rawURL string, headers http.Header, client *http.Client) (*wsClient, error) {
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

	var dialFn func(ctx context.Context, network, addr string) (net.Conn, error)
	var tlsCfg *tls.Config
	if client != nil {
		if tr, ok := client.Transport.(*http.Transport); ok && tr != nil {
			dialFn = tr.DialContext
			tlsCfg = tr.TLSClientConfig
		}
	}
	if dialFn == nil {
		dialFn = (&net.Dialer{Timeout: 5 * time.Second}).DialContext
	}

	rawConn, err := dialFn(ctx, "tcp", host)
	if err != nil {
		return nil, err
	}
	conn := rawConn
	if u.Scheme == "wss" {
		cfg := &tls.Config{ServerName: u.Hostname()}
		if tlsCfg != nil {
			cfg = tlsCfg.Clone()
			if cfg.ServerName == "" {
				cfg.ServerName = u.Hostname()
			}
		}
		tlsConn := tls.Client(rawConn, cfg)
		if hErr := tlsConn.HandshakeContext(ctx); hErr != nil {
			if cErr := rawConn.Close(); cErr != nil {
				return nil, errors.Join(hErr, cErr)
			}
			return nil, hErr
		}
		conn = tlsConn
	}

	var keyRaw [16]byte
	if _, rErr := rand.Read(keyRaw[:]); rErr != nil {
		if cErr := conn.Close(); cErr != nil {
			return nil, errors.Join(rErr, cErr)
		}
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
		if dErr := conn.SetDeadline(deadline); dErr != nil {
			if cErr := conn.Close(); cErr != nil {
				return nil, errors.Join(dErr, cErr)
			}
			return nil, dErr
		}
	}
	if _, wErr := conn.Write(reqBuf.Bytes()); wErr != nil {
		if cErr := conn.Close(); cErr != nil {
			return nil, errors.Join(wErr, cErr)
		}
		return nil, wErr
	}

	br := bufio.NewReaderSize(conn, 64*1024)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		if cErr := conn.Close(); cErr != nil {
			return nil, errors.Join(fmt.Errorf("%w: %v", ErrWSHandshake, err), cErr)
		}
		return nil, fmt.Errorf("%w: %v", ErrWSHandshake, err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		if cErr := conn.Close(); cErr != nil {
			return nil, errors.Join(fmt.Errorf("%w: status %d", ErrWSHandshake, resp.StatusCode), cErr)
		}
		return nil, fmt.Errorf("%w: status %d", ErrWSHandshake, resp.StatusCode)
	}

	h := sha1.Sum([]byte(secKey + wsGUID))
	wantAccept := base64.StdEncoding.EncodeToString(h[:])
	if !strings.EqualFold(strings.TrimSpace(resp.Header.Get("Sec-WebSocket-Accept")), wantAccept) {
		if cErr := conn.Close(); cErr != nil {
			return nil, errors.Join(fmt.Errorf("%w: accept digest mismatch", ErrWSHandshake), cErr)
		}
		return nil, fmt.Errorf("%w: accept digest mismatch", ErrWSHandshake)
	}
	if dErr := conn.SetDeadline(time.Time{}); dErr != nil {
		if cErr := conn.Close(); cErr != nil {
			return nil, errors.Join(dErr, cErr)
		}
		return nil, dErr
	}

	return &wsClient{conn: conn, br: br}, nil
}
