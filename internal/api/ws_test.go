package api

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"vox/internal/store"
)

func TestWebSocketReadyAlertFanoutAndEviction(t *testing.T) {
	kv := NewMemKV(time.Now)
	p, err := NewPortal(Config{
		Edition: EditionOnPrem,
		KV:      kv,
	})
	if err != nil {
		t.Fatalf("NewPortal: %v", err)
	}

	priv, pubDER, _, _ := genDeviceKeypair(t)
	pubSum := sha256.Sum256(pubDER)
	jkt := base64.RawURLEncoding.EncodeToString(pubSum[:])
	_ = kv.Set(context.Background(), "vox:devpub:local:dev_ws_1", base64.StdEncoding.EncodeToString(pubDER), time.Hour)

	toks, err := p.auth.IssueTokens(context.Background(), store.AuthCandidate{
		TenantID: "local",
		UserID:   "usr_ws_1",
		Role:     "agent",
		AuthVer:  1,
	}, store.Device{ID: "dev_ws_1", SessVer: 1, PubKey: pubDER}, jkt, "full")
	if err != nil {
		t.Fatalf("IssueTokens: %v", err)
	}

	srv := httptest.NewServer(p.Handler())
	defer srv.Close()

	addr := strings.TrimPrefix(srv.URL, "http://")
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial ws server: %v", err)
	}
	defer func() { _ = conn.Close() }()

	popHdr := signPoPRequest(t, priv, http.MethodGet, "/api/v1/ws", "BOOTSTRAP", nil, time.Now())
	hs := "GET /api/v1/ws HTTP/1.1\r\n" +
		"Host: " + addr + "\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n" +
		"Sec-WebSocket-Version: 13\r\n" +
		"Authorization: Bearer " + toks.AccessToken + "\r\n" +
		"X-Vox-PoP: " + popHdr + "\r\n\r\n"
	if _, wErr := conn.Write([]byte(hs)); wErr != nil {
		t.Fatalf("write ws handshake: %v", wErr)
	}

	br := bufio.NewReader(conn)
	var statusLine string
	for {
		line, rErr := br.ReadString('\n')
		if rErr != nil {
			t.Fatalf("read ws response: %v", rErr)
		}
		if statusLine == "" {
			statusLine = line
		}
		if line == "\r\n" {
			break
		}
	}
	if !strings.Contains(statusLine, "101 Switching Protocols") {
		t.Fatalf("expected 101 Switching Protocols, got %q", statusLine)
	}

	// 1. Read ws.ready frame containing conn_id.
	op, payload, err := readWSFrame(br)
	if err != nil || op != 0x1 {
		t.Fatalf("read ws.ready frame failed: op=%d err=%v", op, err)
	}
	var ready struct {
		Type   string `json:"type"`
		ConnID string `json:"conn_id"`
	}
	if err := json.Unmarshal(payload, &ready); err != nil || ready.Type != "ws.ready" || !strings.HasPrefix(ready.ConnID, "ws_") {
		t.Fatalf("unexpected ws.ready frame: %s", string(payload))
	}

	// 2. Verify live conn_id works for PoP-protected REST request!
	req := httptest.NewRequest(http.MethodPost, "/api/v1/rtc/presence", strings.NewReader(`{"state":"active_ready"}`))
	req.RemoteAddr = "127.0.0.1:50001"
	req.Header.Set("Authorization", "Bearer "+toks.AccessToken)
	req.Header.Set("X-Vox-PoP", signPoPRequest(t, priv, http.MethodPost, "/api/v1/rtc/presence", ready.ConnID, []byte(`{"state":"active_ready"}`), time.Now()))
	rr := httptest.NewRecorder()
	p.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("PoP request with live conn_id failed: %d %s", rr.Code, rr.Body.String())
	}

	// 3. Measure guard.alert fanout latency (<35ms).
	start := time.Now()
	p.Hub().EmitGuardAlert("local", GuardAlertPayload{
		CallID:                "call-urgent-1",
		MatchedCode:           "COMPLAINT_REDLINE",
		MatchedPhrase:         "立即转人工",
		Brief:                 "Escalation triggered",
		RecentRightUtterances: []string{"我要投诉", "立即转人工"},
	})
	op2, alertRaw, err := readWSFrame(br)
	elapsed := time.Since(start)
	if err != nil || op2 != 0x1 {
		t.Fatalf("read guard.alert failed: err=%v", err)
	}
	if elapsed > 35*time.Millisecond {
		t.Fatalf("guard.alert latency = %v, want <35ms", elapsed)
	}
	if !strings.Contains(string(alertRaw), `"type":"guard.alert"`) || !strings.Contains(string(alertRaw), "立即转人工") {
		t.Fatalf("unexpected guard.alert payload: %s", string(alertRaw))
	}

	// 4. Active eviction emits session.superseded and closes conn (<50ms).
	evStart := time.Now()
	p.Hub().EvictDevice(context.Background(), "local", "usr_ws_1", "dev_ws_1", "kicked_by_admin")
	_, supRaw, _ := readWSFrame(br)
	if time.Since(evStart) > 50*time.Millisecond {
		t.Fatalf("eviction exceeded 50ms")
	}
	if !strings.Contains(string(supRaw), `"type":"session.superseded"`) {
		t.Fatalf("expected session.superseded frame, got: %s", string(supRaw))
	}
}
