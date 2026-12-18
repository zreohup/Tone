package api

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"tone/internal/store"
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
	_ = kv.Set(context.Background(), "tone:devpub:local:dev_ws_1", base64.StdEncoding.EncodeToString(pubDER), time.Hour)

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
		"X-Tone-PoP: " + popHdr + "\r\n\r\n"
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
	req.Header.Set("X-Tone-PoP", signPoPRequest(t, priv, http.MethodPost, "/api/v1/rtc/presence", ready.ConnID, []byte(`{"state":"active_ready"}`), time.Now()))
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
	p.Hub().Close()
}

func dialTestWS(t *testing.T, srv *httptest.Server, tok string, priv any) (net.Conn, *bufio.Reader, string) {
	ecPriv, ok := priv.(*ecdsa.PrivateKey)
	if !ok {
		t.Fatalf("expected *ecdsa.PrivateKey")
	}
	addr := strings.TrimPrefix(srv.URL, "http://")
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial ws server: %v", err)
	}
	popHdr := signPoPRequest(t, ecPriv, http.MethodGet, "/api/v1/ws", "BOOTSTRAP", nil, time.Now())
	hs := "GET /api/v1/ws HTTP/1.1\r\n" +
		"Host: " + addr + "\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n" +
		"Sec-WebSocket-Version: 13\r\n" +
		"Authorization: Bearer " + tok + "\r\n" +
		"X-Tone-PoP: " + popHdr + "\r\n\r\n"
	if _, wErr := conn.Write([]byte(hs)); wErr != nil {
		_ = conn.Close()
		t.Fatalf("write ws handshake: %v", wErr)
	}
	br := bufio.NewReader(conn)
	for {
		line, rErr := br.ReadString('\n')
		if rErr != nil {
			_ = conn.Close()
			t.Fatalf("read ws response: %v", rErr)
		}
		if line == "\r\n" {
			break
		}
	}
	op, payload, err := readWSFrame(br)
	if err != nil || op != 0x1 {
		_ = conn.Close()
		t.Fatalf("read ws.ready failed: op=%d err=%v", op, err)
	}
	var ready struct {
		ConnID string `json:"conn_id"`
	}
	_ = json.Unmarshal(payload, &ready)
	return conn, br, ready.ConnID
}

func TestRedisPubSubFanoutAndAtomicLuaSeatsAndStreams(t *testing.T) {
	rc1 := NewRedisClient("127.0.0.1:6379", "", 15)
	if err := rc1.Ping(context.Background()); err != nil {
		t.Skipf("local redis unavailable: %v", err)
	}
	defer func() { _ = rc1.Close() }()
	rc2 := NewRedisClient("127.0.0.1:6379", "", 15)
	defer func() { _ = rc2.Close() }()

	tid := "t_lua_" + newConnID()
	t.Cleanup(func() {
		ctx := context.Background()
		_ = rc1.Del(ctx,
			"tone:seats:"+tid,
			"tone:seat_wait:"+tid,
			"tone:afrozen:"+tid+":u_stream",
			"tone:asniff:"+tid+":u_stream",
			"tone:adur60:"+tid+":u_stream",
			"tone:adur1h:"+tid+":u_stream",
			"tone:acalls1h:"+tid+":u_stream",
			"tone:acalls24h:"+tid+":u_stream",
			"tone:sring:ws_lua_conn",
			"tone:smeta:ws_lua_conn",
			"tone:sevicted:ws_lua_conn",
		)
	})

	// 1. Two independent Portal instances sharing Redis Pub/Sub.
	p1, err := NewPortal(Config{Edition: EditionCloud, KV: rc1})
	if err != nil {
		t.Fatalf("NewPortal p1: %v", err)
	}
	defer p1.Hub().Close()

	p2, err := NewPortal(Config{Edition: EditionCloud, KV: rc2})
	if err != nil {
		t.Fatalf("NewPortal p2: %v", err)
	}
	defer p2.Hub().Close()

	// Wait briefly for Redis SUBSCRIBE handshakes to settle.
	time.Sleep(80 * time.Millisecond)

	priv, pubDER, _, _ := genDeviceKeypair(t)
	pubSum := sha256.Sum256(pubDER)
	jkt := base64.RawURLEncoding.EncodeToString(pubSum[:])
	_ = rc2.Set(context.Background(), "tone:devpub:"+tid+":dev_b", base64.StdEncoding.EncodeToString(pubDER), time.Hour)

	toks, err := p2.auth.IssueTokens(context.Background(), store.AuthCandidate{
		TenantID: tid,
		UserID:   "usr_b",
		Role:     "agent",
		AuthVer:  1,
	}, store.Device{ID: "dev_b", SessVer: 1, PubKey: pubDER}, jkt, "full")
	if err != nil {
		t.Fatalf("IssueTokens: %v", err)
	}

	srv2 := httptest.NewServer(p2.Handler())
	defer srv2.Close()

	conn2, br2, _ := dialTestWS(t, srv2, toks.AccessToken, priv)
	defer func() { _ = conn2.Close() }()

	// Cross-instance guard.alert emitted on p1 must arrive on p2's WS client!
	p1.Hub().EmitGuardAlert(tid, GuardAlertPayload{
		CallID:        "call-cross-1",
		MatchedCode:   "REDLINE_1",
		MatchedPhrase: "投诉",
		Brief:         "cross-pod alert",
	})
	_ = conn2.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, alertRaw, err := readWSFrame(br2)
	if err != nil || !strings.Contains(string(alertRaw), `"type":"guard.alert"`) || !strings.Contains(string(alertRaw), "call-cross-1") {
		t.Fatalf("cross-pod guard.alert failed: err=%v raw=%s", err, string(alertRaw))
	}

	// 2. Atomic Redis Lua SeatStore: maxSeats=1, usr_a holds seat, usr_b queues in tone:seat_wait,
	// releasing usr_a on p1 auto-promotes usr_b and pushes seat.promoted across Redis Pub/Sub to p2!
	resA, err := p1.seats.AcquireOrRenewSeat(context.Background(), tid, "usr_a", "dev_a1", "cid_a1", 1)
	if err != nil || resA.SeatState != "active_ready" {
		t.Fatalf("usr_a acquire seat: res=%+v err=%v", resA, err)
	}
	// Same user preemption on another device:
	resA2, err := p1.seats.AcquireOrRenewSeat(context.Background(), tid, "usr_a", "dev_a2", "cid_a2", 1)
	if err != nil || resA2.SeatState != "active_ready" || resA2.EvictedDeviceID != "dev_a1" {
		t.Fatalf("usr_a preempt seat: res=%+v err=%v", resA2, err)
	}
	// usr_b queued into standby:
	resB, err := p1.seats.AcquireOrRenewSeat(context.Background(), tid, "usr_b", "dev_b", "cid_b1", 1)
	if err != nil || resB.SeatState != "standby_queued" {
		t.Fatalf("usr_b standby seat: res=%+v err=%v", resB, err)
	}
	// Release usr_a -> promotes usr_b and pushes seat.promoted across Pub/Sub to conn2!
	if err := p1.seats.ReleaseSeat(context.Background(), tid, "usr_a", "dev_a2"); err != nil {
		t.Fatalf("ReleaseSeat usr_a: %v", err)
	}
	_ = conn2.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, promRaw, err := readWSFrame(br2)
	if err != nil || !strings.Contains(string(promRaw), `"type":"seat.promoted"`) || !strings.Contains(string(promRaw), `"user_id":"usr_b"`) {
		t.Fatalf("cross-pod seat.promoted failed: err=%v raw=%s", err, string(promRaw))
	}

	// 2b. Cross-instance EmitVoiceState and EmitTaskStatus via Redis Pub/Sub!
	p1.Hub().EmitVoiceState(tid, "call-cross-1", "live")
	_ = conn2.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, vsRaw, err := readWSFrame(br2)
	if err != nil || !strings.Contains(string(vsRaw), `"type":"call.voice_state"`) || !strings.Contains(string(vsRaw), `"state":"live"`) {
		t.Fatalf("cross-pod call.voice_state failed: err=%v raw=%s", err, string(vsRaw))
	}

	p1.Hub().EmitTaskStatus(tid, "call-cross-1", "task-42", "running")
	_ = conn2.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, tsRaw, err := readWSFrame(br2)
	if err != nil || !strings.Contains(string(tsRaw), `"type":"call.task_status"`) || !strings.Contains(string(tsRaw), `"task_id":"task-42"`) {
		t.Fatalf("cross-pod call.task_status failed: err=%v raw=%s", err, string(tsRaw))
	}

	// 3. Cross-instance EvictDevice on p1 kicks conn2 on p2!
	p1.Hub().EvictDevice(context.Background(), tid, "usr_b", "dev_b", "cross_pod_kick")
	_ = conn2.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, evRaw, err := readWSFrame(br2)
	if err != nil || !strings.Contains(string(evRaw), `"type":"session.superseded"`) || !strings.Contains(string(evRaw), "cross_pod_kick") {
		t.Fatalf("cross-pod EvictDevice failed: err=%v raw=%s", err, string(evRaw))
	}

	// 4. Atomic Redis Lua StreamLimiter: MaxStreams=2 eviction across replicas!
	sl1 := NewStreamLimiter(rc1, time.Now)
	sl2 := NewStreamLimiter(rc2, time.Now)
	ctx := context.Background()

	kA0, err := sl1.AuthorizeChunk(ctx, tid, "u_stream", "ws_lua_conn", "call-1", 30, 0, true)
	if err != nil || len(kA0) != 32 {
		t.Fatalf("call-1 chunk 0 failed: err=%v len=%d", err, len(kA0))
	}
	kB0, err := sl2.AuthorizeChunk(ctx, tid, "u_stream", "ws_lua_conn", "call-2", 30, 0, true)
	if err != nil || len(kB0) != 32 {
		t.Fatalf("call-2 chunk 0 failed: err=%v len=%d", err, len(kB0))
	}
	// Opening call-3 evicts call-1 in Redis Lua:
	if _, err := sl1.AuthorizeChunk(ctx, tid, "u_stream", "ws_lua_conn", "call-3", 30, 0, true); err != nil {
		t.Fatalf("call-3 chunk 0 failed: %v", err)
	}
	// Requesting chunk 1 of evicted call-1 on pod 2 must return ErrCodeStreamKeyEvicted!
	_, err = sl2.AuthorizeChunk(ctx, tid, "u_stream", "ws_lua_conn", "call-1", 30, 1, true)
	if err == nil || !strings.Contains(err.Error(), ErrCodeStreamKeyEvicted) {
		t.Fatalf("expected %s for evicted call-1, got: %v", ErrCodeStreamKeyEvicted, err)
	}
}
