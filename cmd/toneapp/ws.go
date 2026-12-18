package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	wsMagicGUID        = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	wsInitBackoff      = 250 * time.Millisecond
	wsMaxBackoff       = 10 * time.Second
	wsDialTimeout      = 5 * time.Second
	wsPingInterval     = 25 * time.Second
	wsMaxFrameBytes    = 4 << 20
)

type wsSession struct {
	cancel context.CancelFunc
	mu     sync.Mutex
	conn   net.Conn
	closed bool
}

func (s *wsSession) setConn(c net.Conn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	s.conn = c
	return true
}

func (s *wsSession) clearConn(c net.Conn) {
	s.mu.Lock()
	if s.conn == c {
		s.conn = nil
	}
	s.mu.Unlock()
}

func (s *wsSession) stop() {
	s.cancel()
	s.mu.Lock()
	s.closed = true
	c := s.conn
	s.conn = nil
	s.mu.Unlock()
	if c != nil {
		if closeErr := c.Close(); closeErr != nil {
			_ = closeErr
		}
	}
}

// StartWS starts or restarts the background WSS reconnect loop for the active session.
func (b *Bridge) StartWS() {
	b.startWSLoop()
}

// StopWS terminates any active WSS connection and reconnect loop.
func (b *Bridge) StopWS() {
	b.stopWSLoop()
}

// ActiveConnID returns the live WSS conn_id stored upon ws.ready.
func (b *Bridge) ActiveConnID() string {
	b.mu.RLock()
	cid := b.activeConnID
	b.mu.RUnlock()
	return cid
}

// WaitWSReady blocks until ws.ready delivers a non-empty conn_id or ctx expires.
func (b *Bridge) WaitWSReady(ctx context.Context) (string, error) {
	for {
		b.mu.RLock()
		cid := b.activeConnID
		ch := b.wsReadyCh
		b.mu.RUnlock()
		if cid != "" {
			return cid, nil
		}
		if ch == nil {
			return "", errors.New("ws session not initialized")
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-ch:
		}
	}
}

func (b *Bridge) startWSLoop() {
	b.stopWSLoop()

	b.mu.Lock()
	if b.accessToken == "" || b.baseURL == "" || b.signer == nil {
		b.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	sess := &wsSession{cancel: cancel}
	b.wsSess = sess
	b.wsFailStreak = 0
	b.mu.Unlock()

	go b.runWSLoop(ctx, sess)
}

func (b *Bridge) stopWSLoop() {
	b.mu.Lock()
	sess := b.wsSess
	b.wsSess = nil
	b.mu.Unlock()
	if sess != nil {
		sess.stop()
	}
}

func (b *Bridge) runWSLoop(ctx context.Context, sess *wsSession) {
	backoff := wsInitBackoff
	for {
		if ctx.Err() != nil {
			return
		}
		b.mu.RLock()
		token := b.accessToken
		baseURL := b.baseURL
		signer := b.signer
		httpClient := b.httpClient
		caPin := b.caSHA256
		caPins := append([]string(nil), b.caSHA256Pins...)
		b.mu.RUnlock()

		if token == "" || baseURL == "" || signer == nil {
			return
		}

		gotReady, dialErr := b.runWSOnce(ctx, sess, baseURL, token, signer, httpClient, caPin, caPins)
		if ctx.Err() != nil {
			return
		}
		if gotReady {
			backoff = wsInitBackoff
			b.mu.Lock()
			b.wsFailStreak = 0
			b.mu.Unlock()
		}
		if dialErr != nil {
			if strings.Contains(dialErr.Error(), "tls_pin_mismatch") {
				b.emitEvent("ws.tls_error", dialErr.Error())
			}
			if !isWSAuthError(dialErr) {
				b.mu.Lock()
				b.wsFailStreak++
				streak := b.wsFailStreak
				b.mu.Unlock()
				if streak >= 3 {
					b.recordAndReportDiag("ws", "ws_disconnect_streak", "warn",
						fmt.Sprintf("WSS consecutive failure streak (%d)", streak), dialErr.Error())
				}
			}
		}

		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return
		case <-timer.C:
		}
		backoff *= 2
		if backoff > wsMaxBackoff {
			backoff = wsMaxBackoff
		}
	}
}

func isWSAuthError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "ws upgrade HTTP 401") || strings.Contains(msg, "ws upgrade HTTP 403")
}

func (b *Bridge) resolveWSTLSConfig(httpClient *http.Client, caPin string, extraPins []string) (*tls.Config, error) {
	if httpClient != nil {
		if tr, ok := httpClient.Transport.(*http.Transport); ok && tr.TLSClientConfig != nil {
			return tr.TLSClientConfig.Clone(), nil
		}
	}
	return buildPinnedTLSConfig(caPin, extraPins...)
}

func (b *Bridge) runWSOnce(
	ctx context.Context,
	sess *wsSession,
	baseURL string,
	token string,
	signer KeySigner,
	httpClient *http.Client,
	caPin string,
	extraPins []string,
) (bool, error) {
	parsed, err := url.Parse(baseURL)
	if err != nil {
		return false, err
	}
	useTLS := strings.EqualFold(parsed.Scheme, "https") || strings.EqualFold(parsed.Scheme, "wss")
	hostPort := parsed.Host
	if !strings.Contains(hostPort, ":") {
		if useTLS {
			hostPort += ":443"
		} else {
			hostPort += ":80"
		}
	}
	wsPath := strings.TrimRight(parsed.Path, "/") + "/api/v1/ws"

	popHdr, err := SignPoP(signer, http.MethodGet, wsPath, "BOOTSTRAP", nil, time.Now())
	if err != nil {
		return false, err
	}

	var keyRaw [16]byte
	if _, rErr := rand.Read(keyRaw[:]); rErr != nil {
		return false, rErr
	}
	wsKey := base64.StdEncoding.EncodeToString(keyRaw[:])

	dialCtx, cancelDial := context.WithTimeout(ctx, wsDialTimeout)
	defer cancelDial()

	var conn net.Conn
	if useTLS {
		tlsCfg, tErr := b.resolveWSTLSConfig(httpClient, caPin, extraPins)
		if tErr != nil {
			return false, tErr
		}
		if tlsCfg.ServerName == "" {
			tlsCfg.ServerName = parsed.Hostname()
		}
		dialer := &tls.Dialer{
			NetDialer: &net.Dialer{Timeout: wsDialTimeout},
			Config:    tlsCfg,
		}
		conn, err = dialer.DialContext(dialCtx, "tcp", hostPort)
	} else {
		dialer := &net.Dialer{Timeout: wsDialTimeout}
		conn, err = dialer.DialContext(dialCtx, "tcp", hostPort)
	}
	if err != nil {
		return false, err
	}
	if !sess.setConn(conn) {
		if closeErr := conn.Close(); closeErr != nil {
			_ = closeErr
		}
		return false, context.Canceled
	}
	defer func() {
		sess.clearConn(conn)
		if closeErr := conn.Close(); closeErr != nil {
			_ = closeErr
		}
	}()

	req, err := http.NewRequestWithContext(dialCtx, http.MethodGet, baseURL+wsPath, nil)
	if err != nil {
		return false, err
	}
	if dErr := conn.SetDeadline(time.Now().Add(wsDialTimeout)); dErr != nil {
		return false, dErr
	}
	handshake := fmt.Sprintf(
		"GET %s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\nAuthorization: Bearer %s\r\nX-Tone-PoP: %s\r\n\r\n",
		wsPath, parsed.Host, wsKey, token, popHdr,
	)
	if _, wErr := io.WriteString(conn, handshake); wErr != nil {
		return false, wErr
	}

	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		return false, err
	}
	if resp.Body != nil {
		if closeErr := resp.Body.Close(); closeErr != nil {
			_ = closeErr
		}
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		return false, fmt.Errorf("ws upgrade HTTP %d", resp.StatusCode)
	}
	wantAccept := computeWSClientAccept(wsKey)
	if strings.TrimSpace(resp.Header.Get("Sec-WebSocket-Accept")) != wantAccept {
		return false, errors.New("ws Sec-WebSocket-Accept mismatch")
	}
	if dErr := conn.SetDeadline(time.Time{}); dErr != nil {
		return false, dErr
	}

	var writeMu sync.Mutex
	writeMasked := func(opcode byte, payload []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return writeMaskedWSFrame(conn, opcode, payload)
	}

	pingDone := make(chan struct{})
	defer close(pingDone)
	go func() {
		ticker := time.NewTicker(wsPingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-pingDone:
				return
			case <-ticker.C:
				if pErr := writeMasked(0x9, []byte("hb")); pErr != nil {
					if closeErr := conn.Close(); closeErr != nil {
						_ = closeErr
					}
					return
				}
			}
		}
	}()

	gotReady := false
	var fragBuf []byte
	for {
		fin, op, payload, rErr := readServerWSFrame(br)
		if rErr != nil {
			return gotReady, rErr
		}
		switch op {
		case 0x8: // close
			if wErr := writeMasked(0x8, nil); wErr != nil {
				_ = wErr
			}
			return gotReady, io.EOF
		case 0x9: // ping
			if wErr := writeMasked(0xA, payload); wErr != nil {
				return gotReady, wErr
			}
		case 0xA: // pong
		case 0x1, 0x0: // text or continuation
			if op == 0x1 {
				fragBuf = append(fragBuf[:0], payload...)
			} else {
				fragBuf = append(fragBuf, payload...)
			}
			if !fin {
				continue
			}
			frameText := string(fragBuf)
			fragBuf = fragBuf[:0]
			if ctx.Err() != nil {
				return gotReady, ctx.Err()
			}
			if strings.Contains(frameText, `"ws.ready"`) {
				gotReady = true
			}
			if hErr := b.HandleWSEvent(frameText); hErr != nil {
				b.emitEvent("ws.frame_error", hErr.Error())
			}
		}
	}
}

func computeWSClientAccept(key string) string {
	h := sha1.New()
	_, _ = h.Write([]byte(key + wsMagicGUID))
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

func writeMaskedWSFrame(w io.Writer, opcode byte, payload []byte) error {
	var mask [4]byte
	if _, err := rand.Read(mask[:]); err != nil {
		return err
	}
	n := len(payload)
	hdr := make([]byte, 0, 14)
	hdr = append(hdr, 0x80|(opcode&0x0F))
	switch {
	case n <= 125:
		hdr = append(hdr, 0x80|byte(n))
	case n <= 65535:
		hdr = append(hdr, 0x80|126, byte(n>>8), byte(n))
	default:
		var ext [8]byte
		binary.BigEndian.PutUint64(ext[:], uint64(n))
		hdr = append(hdr, 0x80|127)
		hdr = append(hdr, ext[:]...)
	}
	hdr = append(hdr, mask[:]...)
	if _, err := w.Write(hdr); err != nil {
		return err
	}
	if n > 0 {
		masked := make([]byte, n)
		for i := range payload {
			masked[i] = payload[i] ^ mask[i%4]
		}
		if _, err := w.Write(masked); err != nil {
			return err
		}
	}
	return nil
}

func readServerWSFrame(r *bufio.Reader) (bool, byte, []byte, error) {
	var b [2]byte
	if _, err := io.ReadFull(r, b[:]); err != nil {
		return false, 0, nil, err
	}
	fin := (b[0] & 0x80) != 0
	opcode := b[0] & 0x0F
	masked := (b[1] & 0x80) != 0
	length := uint64(b[1] & 0x7F)
	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			return false, 0, nil, err
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			return false, 0, nil, err
		}
		length = binary.BigEndian.Uint64(ext[:])
	}
	if length > wsMaxFrameBytes {
		return false, 0, nil, errors.New("ws frame exceeds limit")
	}
	var mask [4]byte
	if masked {
		if _, err := io.ReadFull(r, mask[:]); err != nil {
			return false, 0, nil, err
		}
	}
	payload := make([]byte, length)
	if length > 0 {
		if _, err := io.ReadFull(r, payload); err != nil {
			return false, 0, nil, err
		}
		if masked {
			for i := range payload {
				payload[i] ^= mask[i%4]
			}
		}
	}
	return fin, opcode, payload, nil
}
