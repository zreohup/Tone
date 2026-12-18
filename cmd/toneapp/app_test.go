package main

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func verifyPoPHeader(t *testing.T, pubDER []byte, r *http.Request, body []byte, expectedCID string) {
	hdr := r.Header.Get("X-Tone-PoP")
	if hdr == "" {
		t.Fatalf("missing X-Tone-PoP header")
	}
	parts := strings.Split(hdr, ";")
	if len(parts) != 5 || parts[0] != "v1" {
		t.Fatalf("unexpected X-Tone-PoP format: %q", hdr)
	}
	kv := make(map[string]string, 4)
	for _, p := range parts[1:] {
		sp := strings.SplitN(p, "=", 2)
		if len(sp) != 2 {
			t.Fatalf("malformed X-Tone-PoP part: %q", p)
		}
		kv[sp[0]] = sp[1]
	}
	if kv["cid"] != expectedCID {
		t.Fatalf("expected cid=%q, got %q", expectedCID, kv["cid"])
	}
	tsMillis, err := parseDecimalInt64(kv["ts"])
	if err != nil {
		t.Fatalf("invalid ts %q: %v", kv["ts"], err)
	}
	canonical := BuildPoPCanonical(r.Method, r.URL.RequestURI(), tsMillis, kv["nonce"], kv["cid"], body)
	digest := sha256.Sum256([]byte(canonical))
	sigBytes, err := base64.RawURLEncoding.DecodeString(kv["sig"])
	if err != nil {
		t.Fatalf("decode sig: %v", err)
	}
	pubAny, err := x509.ParsePKIXPublicKey(pubDER)
	if err != nil {
		t.Fatalf("parse pub key: %v", err)
	}
	ecPub := pubAny.(*ecdsa.PublicKey)
	if !ecdsa.VerifyASN1(ecPub, digest[:], sigBytes) {
		t.Fatalf("X-Tone-PoP ECDSA signature verification failed")
	}
}

func parseDecimalInt64(s string) (int64, error) {
	var n int64
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < '0' || c > '9' {
			return 0, os.ErrInvalid
		}
		n = n*10 + int64(c-'0')
	}
	return n, nil
}

func TestDiscoverP0Pinning(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/meta" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"edition":"onprem","min_client_ver":"3.0.0","brand":{"name":"Tone","logo_url":""},"vdi_enabled":true}`))
	}))
	defer srv.Close()

	leafSum := sha256.Sum256(srv.Certificate().Raw)
	goodPin := hex.EncodeToString(leafSum[:])

	tmpDir := t.TempDir()
	epPath := filepath.Join(tmpDir, "endpoint.json")
	cfgBytes, _ := json.Marshal(EndpointConfig{URL: srv.URL, TenantCode: "local", CASHA256: goodPin})
	if err := os.WriteFile(epPath, cfgBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	meta, _, err := DiscoverEndpoint(context.Background(), "", DiscoverOpts{EndpointFile: epPath, DisableMDNS: true})
	if err != nil {
		t.Fatalf("expected pinned discovery to succeed, got %v", err)
	}
	if meta.Source != "p0_endpoint_file" || !meta.PinnedCA || !meta.VDIEnabled {
		t.Fatalf("unexpected meta: %+v", meta)
	}

	// Tamper 1 hex digit of CA pin -> must fail with tls_pin_mismatch.
	badPin := "00" + goodPin[2:]
	if badPin == goodPin {
		badPin = "ff" + goodPin[2:]
	}
	badBytes, _ := json.Marshal(EndpointConfig{URL: srv.URL, TenantCode: "local", CASHA256: badPin})
	if err := os.WriteFile(epPath, badBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, err = DiscoverEndpoint(context.Background(), "", DiscoverOpts{EndpointFile: epPath, DisableMDNS: true})
	if err == nil || !strings.Contains(err.Error(), "tls_pin_mismatch") {
		t.Fatalf("expected tls_pin_mismatch error, got %v", err)
	}
}

func TestOnpremShortCodeAndMDNS(t *testing.T) {
	code, err := EncodeOnpremShortCode(net.ParseIP("10.24.8.15"), 8443)
	if err != nil {
		t.Fatal(err)
	}
	if len(code) != 8 {
		t.Fatalf("expected 8-char Base32 code, got %q (len=%d)", code, len(code))
	}
	decoded, err := DecodeOnpremShortCode(code)
	if err != nil {
		t.Fatalf("decode short code failed: %v", err)
	}
	if decoded != "https://10.24.8.15:8443" {
		t.Fatalf("unexpected decoded URL: %s", decoded)
	}
	// Flip first char -> CRC-8/MAXIM must reject.
	corrupted := "Z" + code[1:]
	if corrupted == code {
		corrupted = "A" + code[1:]
	}
	if _, err := DecodeOnpremShortCode(corrupted); err == nil {
		t.Fatalf("expected CRC-8 error on corrupted code %s", corrupted)
	}

	// Test P3 mDNS minimal responder -> /api/v1/meta.
	udpConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer udpConn.Close()

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"edition":"onprem","min_client_ver":"3.0.0","brand":{"name":"Tone"},"vdi_enabled":false}`))
	}))
	defer srv.Close()

	var srvPort uint16
	_, portStr, _ := net.SplitHostPort(strings.TrimPrefix(srv.URL, "https://"))
	p64, _ := parseDecimalInt64(portStr)
	srvPort = uint16(p64)

	go func() {
		buf := make([]byte, 512)
		_, peer, rErr := udpConn.ReadFromUDP(buf)
		if rErr != nil {
			return
		}
		// Minimal DNS-SD response with SRV marker (type 0x0021, class 0x0001) embedding srvPort.
		resp := make([]byte, 28)
		resp[2] = 0x84 // QR=1, AA=1
		resp[12] = 0x00
		resp[13] = 0x21 // SRV
		resp[14] = 0x00
		resp[15] = 0x01 // IN
		binary.BigEndian.PutUint16(resp[20:22], 6)
		binary.BigEndian.PutUint16(resp[26:28], srvPort)
		_, _ = udpConn.WriteToUDP(resp, peer)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	mdnsURL, ok := probeMDNS(ctx, udpConn.LocalAddr().String())
	if !ok || mdnsURL != "https://127.0.0.1:"+portStr {
		t.Fatalf("expected mDNS URL https://127.0.0.1:%s, got %q (ok=%v)", portStr, mdnsURL, ok)
	}
}

func TestSignInPoPCallAPIAndAudioChunk(t *testing.T) {
	t.Setenv("TONE_MEM_KEY_ONLY", "1")
	signer, err := NewLockedMemKey("physical")
	if err != nil {
		t.Fatal(err)
	}
	pubDER, err := signer.PublicDER()
	if err != nil {
		t.Fatal(err)
	}

	streamKey := make([]byte, 32)
	if _, err := rand.Read(streamKey); err != nil {
		t.Fatal(err)
	}
	pcmPlain := make([]byte, 64*1024)
	for i := range pcmPlain {
		pcmPlain[i] = byte(i)
	}

	var mu sync.Mutex
	seenCIDs := []string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/auth/login":
			verifyPoPHeader(t, pubDER, r, body, "BOOTSTRAP")
			var loginReq struct {
				TenantCode      string `json:"tenant_code"`
				Login           string `json:"login"`
				FPSHA256Hex     string `json:"fp_sha256_hex"`
				Challenge       string `json:"challenge"`
				ChallengeSigB64 string `json:"challenge_sig_b64"`
			}
			if err := json.Unmarshal(body, &loginReq); err != nil {
				t.Fatalf("unmarshal login body: %v", err)
			}
			wantChallenge := loginReq.TenantCode + "|" + loginReq.Login + "|" + loginReq.FPSHA256Hex
			if loginReq.Challenge != wantChallenge {
				t.Fatalf("expected challenge %q, got %q", wantChallenge, loginReq.Challenge)
			}
			chDigest := sha256.Sum256([]byte(wantChallenge))
			chSig, err := base64.RawURLEncoding.DecodeString(loginReq.ChallengeSigB64)
			if err != nil {
				t.Fatalf("decode challenge_sig_b64: %v", err)
			}
			pubAny, _ := x509.ParsePKIXPublicKey(pubDER)
			if !ecdsa.VerifyASN1(pubAny.(*ecdsa.PublicKey), chDigest[:], chSig) {
				t.Fatalf("challenge_sig_b64 verification failed")
			}
			_, _ = w.Write([]byte(`{
				"access_token":"jwt_secret_in_mem_only",
				"refresh_token":"rt_secret_in_mem_only",
				"expires_in":900,
				"user":{"id":"usr_01","tenant_id":"local","role":"agent","login":"a001","display_name":"Agent One"},
				"device":{"id":"dev_01","kind":"physical"},
				"seat_state":"active_ready"
			}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/bot":
			if r.Header.Get("Authorization") != "Bearer jwt_secret_in_mem_only" {
				t.Fatalf("missing bearer token on CallAPI")
			}
			if r.Header.Get("X-Tone-StepUp") != "totp;123456" {
				t.Fatalf("expected X-Tone-StepUp pass-through, got %q", r.Header.Get("X-Tone-StepUp"))
			}
			verifyPoPHeader(t, pubDER, r, body, "ws_0193c9a0")
			mu.Lock()
			seenCIDs = append(seenCIDs, "ws_0193c9a0")
			mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/calls/call_123/stream":
			verifyPoPHeader(t, pubDER, r, nil, "ws_0193c9a0")
			if foc := r.Header.Get("X-Tone-Focused"); foc != "1" && foc != "0" {
				t.Fatalf("missing X-Tone-Focused header, got %q", foc)
			}
			mu.Lock()
			seenCIDs = append(seenCIDs, "focus:"+r.Header.Get("X-Tone-Focused"))
			mu.Unlock()
			blk, _ := aes.NewCipher(streamKey)
			gcm, _ := cipher.NewGCM(blk)
			nonce := make([]byte, 12)
			_, _ = rand.Read(nonce)
			ct := gcm.Seal(nil, nonce, pcmPlain, nil)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"call_id":        "call_123",
				"chunk_idx":      0,
				"nonce_b64":      base64.StdEncoding.EncodeToString(nonce),
				"ciphertext_b64": base64.StdEncoding.EncodeToString(ct),
				"stream_key_b64": base64.StdEncoding.EncodeToString(streamKey),
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	bridge, err := NewBridge(BridgeConfig{
		Signer:  signer,
		BaseURL: srv.URL,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer bridge.Close()

	sess, err := bridge.SignIn(LoginInput{
		TenantCode:        "local",
		Login:             "a001",
		PasswordOrSSOCode: "secret",
	})
	if err != nil {
		t.Fatalf("SignIn failed: %v", err)
	}
	sessJSON, _ := json.Marshal(sess)
	if strings.Contains(string(sessJSON), "jwt_secret_in_mem_only") || strings.Contains(string(sessJSON), "rt_secret_in_mem_only") {
		t.Fatalf("raw tokens leaked in SessionView: %s", string(sessJSON))
	}

	if err := bridge.HandleWSEvent(`{"type":"ws.ready","conn_id":"ws_0193c9a0"}`); err != nil {
		t.Fatal(err)
	}
	resp, err := bridge.CallAPIWithHeaders(http.MethodPost, "/api/bot", `{"endpoint":"state"}`, true, map[string]string{
		"X-Tone-StepUp": "totp;123456",
	})
	if err != nil || resp.Status != 200 {
		t.Fatalf("CallAPI failed: status=%d err=%v", resp.Status, err)
	}

	decrypted, err := bridge.FetchAudioChunk("call_123", 0)
	if err != nil {
		t.Fatalf("FetchAudioChunk failed: %v", err)
	}
	if len(decrypted) != len(pcmPlain) || decrypted[1234] != pcmPlain[1234] {
		t.Fatalf("decrypted PCM mismatch")
	}
	bridge.SetWindowFocused(false)
	if _, err := bridge.FetchAudioChunk("call_123", 0); err != nil {
		t.Fatalf("FetchAudioChunk unfocused failed: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seenCIDs) < 3 || seenCIDs[1] != "focus:1" || seenCIDs[2] != "focus:0" {
		t.Fatalf("expected focus:1 then focus:0 headers, got %v", seenCIDs)
	}
}

func TestLockDraftZeroizationAndUnlockFailures(t *testing.T) {
	signer, err := NewLockedMemKey("physical")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/auth/login":
			_, _ = w.Write([]byte(`{"access_token":"tok1","refresh_token":"rt1","expires_in":900,"user":{"id":"usr_A","tenant_id":"local","role":"agent","login":"a1"},"device":{"id":"d1","kind":"physical"}}`))
		case "/api/v1/auth/unlock":
			body, _ := io.ReadAll(r.Body)
			if strings.Contains(string(body), "good") {
				_, _ = w.Write([]byte(`{"unlocked":true,"seat_state":"standby_queued"}`))
				return
			}
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"code":"invalid_credentials"}}`))
		case "/api/v1/auth/logout":
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	}))
	defer srv.Close()

	bridge, err := NewBridge(BridgeConfig{Signer: signer, BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	defer bridge.Close()

	if _, err := bridge.SignIn(LoginInput{TenantCode: "local", Login: "a1", PasswordOrSSOCode: "p"}); err != nil {
		t.Fatal(err)
	}
	if err := bridge.StashLockDraft("brief_1", strings.Repeat("x", 2049)); err == nil {
		t.Fatalf("expected >2048 byte draft to be rejected")
	}
	if err := bridge.StashLockDraft("brief_1", "follow up note"); err != nil {
		t.Fatal(err)
	}
	// Successful unlock even with standby_queued keeps draft intact.
	uv, err := bridge.UnlockSession(UnlockInput{CredentialKind: "password", Secret: "good"})
	if err != nil || !uv.Unlocked || uv.SeatState != "standby_queued" {
		t.Fatalf("unexpected unlock outcome: %+v, err=%v", uv, err)
	}
	got, err := bridge.PopLockDraft("brief_1")
	if err != nil || got != "follow up note" {
		t.Fatalf("expected restored draft, got %q err=%v", got, err)
	}

	// 3 unlock failures -> draft must be wiped.
	_ = bridge.StashLockDraft("brief_2", "sensitive draft")
	for i := 0; i < 3; i++ {
		uv, _ = bridge.UnlockSession(UnlockInput{CredentialKind: "password", Secret: "wrong"})
	}
	if !uv.Wiped {
		t.Fatalf("expected session wipe after 3 unlock failures")
	}
	if got, _ := bridge.PopLockDraft("brief_2"); got != "" {
		t.Fatalf("expected empty draft after wipe, got %q", got)
	}

	// session.superseded -> draft must be wiped.
	_, _ = bridge.SignIn(LoginInput{TenantCode: "local", Login: "a1", PasswordOrSSOCode: "p"})
	_ = bridge.StashLockDraft("brief_3", "superseded draft")
	_ = bridge.HandleWSEvent(`{"type":"session.superseded"}`)
	if got, _ := bridge.PopLockDraft("brief_3"); got != "" {
		t.Fatalf("expected empty draft after session.superseded, got %q", got)
	}

	// SwitchAccount -> draft must be wiped.
	_, _ = bridge.SignIn(LoginInput{TenantCode: "local", Login: "a1", PasswordOrSSOCode: "p"})
	_ = bridge.StashLockDraft("brief_4", "handoff draft")
	_ = bridge.SwitchAccount()
	if got, _ := bridge.PopLockDraft("brief_4"); got != "" {
		t.Fatalf("expected empty draft after SwitchAccount, got %q", got)
	}
}

func TestIdleMonitorCallFreezeAndEmergencyPopLatency(t *testing.T) {
	var lockCount int
	now := time.Unix(1700000000, 0)
	mon := NewIdleMonitor(func(_ string) {
		lockCount++
	})
	mon.nowFn = func() time.Time { return now }
	mon.probeIdle = func() (float64, error) { return 600, nil }

	// In RINGING and IN_CALL, even 600s idle or OS lock never fires away_locked.
	mon.SetCallState(CallStateRing)
	if mon.EvaluateOnce(600, true) {
		t.Fatalf("idle monitor fired during RINGING")
	}
	mon.SetCallState(CallStateInCall)
	if mon.EvaluateOnce(600, true) || lockCount != 0 {
		t.Fatalf("idle monitor fired during IN_CALL")
	}

	// Returning to IDLE resets baseline: immediate check must NOT lock.
	mon.SetCallState(CallStateIdle)
	if mon.EvaluateOnce(605, false) {
		t.Fatalf("idle monitor fired immediately after call end")
	}
	// Advance wall clock by 180s and idle delta by 180s -> triggers away_locked.
	now = now.Add(180 * time.Second)
	if !mon.EvaluateOnce(780, false) || lockCount != 1 {
		t.Fatalf("expected away_locked after 180s in IDLE, lockCount=%d", lockCount)
	}

	// Tray hide keeps WSS & softphone alive; guard.alert pops window in <35ms.
	tray := NewTrayState()
	tray.Hide()
	tray.mu.Lock()
	tray.minimised = true
	tray.mu.Unlock()
	vis, _, _, trayAlive, wssAlive, phoneAlive := tray.Snapshot()
	if vis || !trayAlive || !wssAlive || !phoneAlive {
		t.Fatalf("expected hidden window with live tray/wss/phone")
	}

	signer, _ := NewLockedMemKey("physical")
	bridge, err := NewBridge(BridgeConfig{Signer: signer, Window: tray})
	if err != nil {
		t.Fatal(err)
	}
	defer bridge.Close()

	start := time.Now()
	if err := bridge.HandleWSEvent(`{"type":"guard.alert","call_id":"call_urgent"}`); err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(start)
	if elapsed > 35*time.Millisecond {
		t.Fatalf("SetUrgentTop exceeded 35ms budget: %v", elapsed)
	}
	vis, min, top, _, _, _ := tray.Snapshot()
	if !vis || min || !top {
		t.Fatalf("expected window unminimised, shown, alwaysOnTop; got vis=%v min=%v top=%v", vis, min, top)
	}
}

func TestVDIEphemeralBindAndSlotBusy(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	seal := VDIPoolSeal{
		Exp:      time.Now().Add(24 * time.Hour).Unix(),
		PoolID:   "pool_vdi_01",
		VDICIDRs: []string{"10.88.0.0/16"},
	}
	sealBytes, err := SignVDIPoolSeal(priv, seal)
	if err != nil {
		t.Fatal(err)
	}

	sealPath := filepath.Join(t.TempDir(), "vdi_pool.seal")
	if err := os.WriteFile(sealPath, sealBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	// Verify unsorted claim key order also validates cleanly against RFC 8785 canonical signature.
	var envCheck VDIPoolEnvelope
	if err := json.Unmarshal(sealBytes, &envCheck); err != nil {
		t.Fatal(err)
	}
	unsortedPath := filepath.Join(t.TempDir(), "vdi_pool_unsorted.seal")
	unsortedRaw := []byte(`{"claims":{"vdi_cidrs":["10.88.0.0/16"],"pool_id":"pool_vdi_01","exp":` + strings.TrimSpace(func() string {
		b, _ := json.Marshal(seal.Exp)
		return string(b)
	}()) + `},"sig":"` + envCheck.SigB64 + `"}`)
	if err := os.WriteFile(unsortedPath, unsortedRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := LoadVDISeal(unsortedPath, pub, time.Now()); err != nil {
		t.Fatalf("expected RFC 8785 verification to accept unsorted input JSON: %v", err)
	}

	slotBusy := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/devices/vdi-bind":
			if slotBusy {
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"error":{"code":"vdi_slot_busy"}}`))
				return
			}
			_, _ = w.Write([]byte(`{"bound":true}`))
		case "/api/v1/auth/login":
			_, _ = w.Write([]byte(`{"access_token":"vdi_jwt","refresh_token":"vdi_rt","expires_in":900,"user":{"id":"usr_vdi","tenant_id":"local","role":"agent","login":"v1"},"device":{"id":"dev_vdi","kind":"vdi_ephemeral"}}`))
		}
	}))
	defer srv.Close()

	bridge, err := NewBridge(BridgeConfig{
		VDISealPath: sealPath,
		VDIRootPub:  pub,
		BaseURL:     srv.URL,
	})
	if err != nil {
		t.Fatalf("NewBridge VDI failed: %v", err)
	}
	defer bridge.Close()

	sess, err := bridge.SignIn(LoginInput{TenantCode: "local", Login: "v1", PasswordOrSSOCode: "p"})
	if err != nil || sess.DeviceKind != "vdi_ephemeral" {
		t.Fatalf("expected vdi_ephemeral SignIn success, got sess=%+v err=%v", sess, err)
	}

	slotBusy = true
	if _, err := bridge.SignIn(LoginInput{TenantCode: "local", Login: "v1", PasswordOrSSOCode: "p"}); err == nil || !strings.Contains(err.Error(), "vdi_slot_busy") {
		t.Fatalf("expected vdi_slot_busy conflict, got %v", err)
	}
}

func writeTestServerWSFrame(w io.Writer, opcode byte, payload []byte) error {
	var hdr [10]byte
	hdr[0] = 0x80 | (opcode & 0x0F)
	n := len(payload)
	hdrLen := 2
	switch {
	case n <= 125:
		hdr[1] = byte(n)
	case n <= 65535:
		hdr[1] = 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(n))
		hdrLen = 4
	default:
		hdr[1] = 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(n))
		hdrLen = 10
	}
	if _, err := w.Write(hdr[:hdrLen]); err != nil {
		return err
	}
	if n > 0 {
		if _, err := w.Write(payload); err != nil {
			return err
		}
	}
	return nil
}

func TestGetDevicePubKeyAndDiscover(t *testing.T) {
	signer, err := NewLockedMemKey("physical")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/meta" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"edition":"onprem","min_client_ver":"3.0.0","brand":{"name":"Tone","logo_url":""},"vdi_enabled":false}`))
	}))
	defer srv.Close()

	leafSum := sha256.Sum256(srv.Certificate().Raw)
	goodPin := hex.EncodeToString(leafSum[:])
	epPath := filepath.Join(t.TempDir(), "endpoint.json")
	cfgBytes, _ := json.Marshal(EndpointConfig{URL: srv.URL, TenantCode: "local", CASHA256: goodPin})
	if err := os.WriteFile(epPath, cfgBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	bridge, err := NewBridge(BridgeConfig{
		Signer:       signer,
		DiscoverOpts: DiscoverOpts{EndpointFile: epPath, DisableMDNS: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer bridge.Close()

	pubView, err := bridge.GetDevicePubKey()
	if err != nil {
		t.Fatalf("GetDevicePubKey failed: %v", err)
	}
	der, err := base64.StdEncoding.DecodeString(pubView.PubDERB64)
	if err != nil || len(der) == 0 {
		t.Fatalf("invalid pub_der_b64: %v", err)
	}
	pubAny, err := x509.ParsePKIXPublicKey(der)
	if err != nil {
		t.Fatalf("parse PKIX pubkey: %v", err)
	}
	if _, ok := pubAny.(*ecdsa.PublicKey); !ok {
		t.Fatalf("expected *ecdsa.PublicKey, got %T", pubAny)
	}
	wantSum := sha256.Sum256(der)
	if pubView.FPSHA256Hex != hex.EncodeToString(wantSum[:]) {
		t.Fatalf("fingerprint mismatch: got %s", pubView.FPSHA256Hex)
	}
	if pubView.Kind != "physical" {
		t.Fatalf("expected kind physical, got %q", pubView.Kind)
	}

	meta, err := bridge.Discover("")
	if err != nil {
		t.Fatalf("Discover failed: %v", err)
	}
	if meta.Endpoint != srv.URL || !meta.PinnedCA {
		t.Fatalf("unexpected Discover meta: %+v", meta)
	}
}

func TestWSSReconnectPinningReadyAndGuardAlert(t *testing.T) {
	signer, err := NewLockedMemKey("physical")
	if err != nil {
		t.Fatal(err)
	}
	pubDER, err := signer.PublicDER()
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	wsConnNum := 0
	var gotBotCID string
	dropFirstCh := make(chan struct{})
	alertSentCh := make(chan struct{}, 1)

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/auth/login":
			_, _ = w.Write([]byte(`{"access_token":"wss_jwt_token","refresh_token":"wss_rt","expires_in":900,"user":{"id":"u1","tenant_id":"local","role":"agent","login":"a1"},"device":{"id":"d1","kind":"physical"}}`))
		case "/api/bot":
			verifyPoPHeader(t, pubDER, r, []byte(`{"ping":1}`), "ws_live_001")
			mu.Lock()
			gotBotCID = "ws_live_001"
			mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/api/v1/ws":
			if r.Header.Get("Authorization") != "Bearer wss_jwt_token" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			verifyPoPHeader(t, pubDER, r, nil, "BOOTSTRAP")
			wsKey := r.Header.Get("Sec-WebSocket-Key")
			if wsKey == "" {
				http.Error(w, "missing key", http.StatusBadRequest)
				return
			}
			hj, ok := w.(http.Hijacker)
			if !ok {
				http.Error(w, "no hijack", http.StatusInternalServerError)
				return
			}
			conn, rw, hErr := hj.Hijack()
			if hErr != nil {
				return
			}
			defer conn.Close()
			accept := computeWSClientAccept(wsKey)
			_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + accept + "\r\n\r\n")
			_ = rw.Flush()

			mu.Lock()
			wsConnNum++
			num := wsConnNum
			mu.Unlock()

			if num == 1 {
				_ = writeTestServerWSFrame(conn, 0x1, []byte(`{"type":"ws.ready","conn_id":"ws_live_001"}`))
				<-dropFirstCh
				_ = writeTestServerWSFrame(conn, 0x1, []byte(`{"type":"guard.alert","call_id":"call_red_1"}`))
				select {
				case alertSentCh <- struct{}{}:
				default:
				}
				_ = writeTestServerWSFrame(conn, 0x8, nil)
				return
			}
			_ = writeTestServerWSFrame(conn, 0x1, []byte(`{"type":"ws.ready","conn_id":"ws_live_002"}`))
			buf := make([]byte, 64)
			_, _ = conn.Read(buf)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	leafSum := sha256.Sum256(srv.Certificate().Raw)
	goodPin := hex.EncodeToString(leafSum[:])

	tray := NewTrayState()
	tray.Hide()
	tray.mu.Lock()
	tray.minimised = true
	tray.mu.Unlock()

	bridge, err := NewBridge(BridgeConfig{
		Signer:   signer,
		Window:   tray,
		BaseURL:  srv.URL,
		CASHA256: goodPin,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer bridge.Close()

	if _, err := bridge.SignIn(LoginInput{TenantCode: "local", Login: "a1", PasswordOrSSOCode: "p"}); err != nil {
		t.Fatalf("SignIn failed: %v", err)
	}

	waitCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cid, err := bridge.WaitWSReady(waitCtx)
	if err != nil || cid != "ws_live_001" {
		t.Fatalf("expected ws_live_001 from ws.ready, got cid=%q err=%v", cid, err)
	}

	resp, err := bridge.CallAPI(http.MethodPost, "/api/bot", `{"ping":1}`, true)
	if err != nil || resp.Status != 200 {
		t.Fatalf("CallAPI with live conn_id failed: status=%d err=%v", resp.Status, err)
	}
	mu.Lock()
	botCID := gotBotCID
	mu.Unlock()
	if botCID != "ws_live_001" {
		t.Fatalf("expected /api/bot to verify ws_live_001, got %q", botCID)
	}

	// Trigger guard.alert and server-side drop -> verify SetUrgentTop(true), EventsEmit, and reconnect to ws_live_002.
	close(dropFirstCh)
	<-alertSentCh

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if bridge.ActiveConnID() == "ws_live_002" {
			break
		}
		timer := time.NewTimer(20 * time.Millisecond)
		<-timer.C
	}
	if got := bridge.ActiveConnID(); got != "ws_live_002" {
		t.Fatalf("expected WSS reconnect to update ActiveConnID to ws_live_002, got %q", got)
	}

	vis, min, top, _, _, _ := tray.Snapshot()
	if !vis || min || !top {
		t.Fatalf("expected guard.alert to call SetUrgentTop(true), got vis=%v min=%v top=%v", vis, min, top)
	}
	tray.mu.Lock()
	eventsCopy := append([]string(nil), tray.events...)
	tray.mu.Unlock()
	foundAlert := false
	for _, ev := range eventsCopy {
		if ev == "guard.alert" {
			foundAlert = true
			break
		}
	}
	if !foundAlert {
		t.Fatalf("expected guard.alert event emitted via Wails EventsEmit, got %v", eventsCopy)
	}

	// Verify bad CA pin is rejected on WSS dial.
	badPin := "00" + goodPin[2:]
	if badPin == goodPin {
		badPin = "ff" + goodPin[2:]
	}
	badBridge, err := NewBridge(BridgeConfig{
		Signer:   signer,
		BaseURL:  srv.URL,
		CASHA256: badPin,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer badBridge.Close()
	badSess := &wsSession{cancel: func() {}}
	_, pinErr := badBridge.runWSOnce(context.Background(), badSess, srv.URL, "wss_jwt_token", signer, badBridge.httpClient, badPin, nil)
	if pinErr == nil || !strings.Contains(pinErr.Error(), "tls_pin_mismatch") {
		t.Fatalf("expected tls_pin_mismatch on WSS dial with wrong pin, got %v", pinErr)
	}
}

func TestDualCAPinRotationDiscoverAndWSS(t *testing.T) {
	signer, err := NewLockedMemKey("physical")
	if err != nil {
		t.Fatal(err)
	}

	makeServer := func(connID string, serial int64) (*httptest.Server, string) {
		priv, gErr := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if gErr != nil {
			t.Fatal(gErr)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			Subject:      pkix.Name{CommonName: "tone-test-" + connID},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(24 * time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
			ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
			IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		}
		der, cErr := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
		if cErr != nil {
			t.Fatal(cErr)
		}
		cert := tls.Certificate{
			Certificate: [][]byte{der},
			PrivateKey:  priv,
		}
		s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v1/meta":
				_, _ = w.Write([]byte(`{"edition":"onprem","min_client_ver":"3.0.0","brand":{"name":"Tone","logo_url":""},"vdi_enabled":false}`))
			case "/api/v1/ws":
				wsKey := r.Header.Get("Sec-WebSocket-Key")
				hj, ok := w.(http.Hijacker)
				if !ok || wsKey == "" {
					http.Error(w, "bad ws", http.StatusBadRequest)
					return
				}
				conn, rw, hErr := hj.Hijack()
				if hErr != nil {
					return
				}
				defer conn.Close()
				accept := computeWSClientAccept(wsKey)
				_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + accept + "\r\n\r\n")
				_ = rw.Flush()
				_ = writeTestServerWSFrame(conn, 0x1, []byte(`{"type":"ws.ready","conn_id":"`+connID+`"}`))
				_ = writeTestServerWSFrame(conn, 0x8, nil)
			default:
				http.NotFound(w, r)
			}
		}))
		s.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
		s.StartTLS()
		sum := sha256.Sum256(der)
		return s, hex.EncodeToString(sum[:])
	}

	srvOld, pinOld := makeServer("ws_pin_old", 101)
	defer srvOld.Close()
	srvNew, pinNew := makeServer("ws_pin_new", 202)
	defer srvNew.Close()
	srvRogue, pinRogue := makeServer("ws_pin_rogue", 303)
	defer srvRogue.Close()

	if pinOld == pinNew || pinOld == pinRogue || pinNew == pinRogue {
		t.Fatalf("expected 3 distinct cert pins, got %s / %s / %s", pinOld, pinNew, pinRogue)
	}

	tmpDir := t.TempDir()
	epPath := filepath.Join(tmpDir, "endpoint.json")

	// 1) Array ca_sha256_pins: [pinOld, pinNew] accepts both old and new certs.
	cfgOld, _ := json.Marshal(EndpointConfig{
		URL:          srvOld.URL,
		TenantCode:   "local",
		CASHA256:     pinOld,
		CASHA256Pins: []string{pinOld, pinNew},
	})
	if err := os.WriteFile(epPath, cfgOld, 0o600); err != nil {
		t.Fatal(err)
	}
	metaOld, clientOld, err := DiscoverEndpoint(context.Background(), "", DiscoverOpts{EndpointFile: epPath, DisableMDNS: true})
	if err != nil || !metaOld.PinnedCA {
		t.Fatalf("expected primary pin discover to succeed, got meta=%+v err=%v", metaOld, err)
	}

	// 2) Rotate server cert to srvNew while keeping [pinOld, pinNew] in endpoint.json.
	cfgNew, _ := json.Marshal(EndpointConfig{
		URL:          srvNew.URL,
		TenantCode:   "local",
		CASHA256Pins: []string{pinOld, pinNew},
	})
	if err := os.WriteFile(epPath, cfgNew, 0o600); err != nil {
		t.Fatal(err)
	}
	metaNew, clientNew, err := DiscoverEndpoint(context.Background(), "", DiscoverOpts{EndpointFile: epPath, DisableMDNS: true})
	if err != nil || !metaNew.PinnedCA {
		t.Fatalf("expected secondary pin discover to succeed, got meta=%+v err=%v", metaNew, err)
	}

	// 3) Comma-separated ca_sha256="pinOld,pinNew" also succeeds for srvNew.
	cfgCSV, _ := json.Marshal(EndpointConfig{
		URL:        srvNew.URL,
		TenantCode: "local",
		CASHA256:   pinOld + "," + pinNew,
	})
	if err := os.WriteFile(epPath, cfgCSV, 0o600); err != nil {
		t.Fatal(err)
	}
	if metaCSV, _, csvErr := DiscoverEndpoint(context.Background(), "", DiscoverOpts{EndpointFile: epPath, DisableMDNS: true}); csvErr != nil || !metaCSV.PinnedCA {
		t.Fatalf("expected comma-separated dual pin discover to succeed, got meta=%+v err=%v", metaCSV, csvErr)
	}

	// 4) WSS dial succeeds against both srvOld and srvNew using dual-pin Bridge, and rejects srvRogue.
	bridge, err := NewBridge(BridgeConfig{
		Signer:       signer,
		BaseURL:      srvOld.URL,
		CASHA256:     pinOld,
		CASHA256Pins: []string{pinNew},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer bridge.Close()

	sessOld := &wsSession{cancel: func() {}}
	if gotReady, wErr := bridge.runWSOnce(context.Background(), sessOld, srvOld.URL, "tok", signer, clientOld, pinOld, []string{pinNew}); !gotReady {
		t.Fatalf("expected WSS ws.ready on primary cert, gotReady=%v err=%v", gotReady, wErr)
	}
	if bridge.ActiveConnID() != "ws_pin_old" {
		t.Fatalf("expected ws_pin_old, got %q", bridge.ActiveConnID())
	}

	sessNew := &wsSession{cancel: func() {}}
	if gotReady, wErr := bridge.runWSOnce(context.Background(), sessNew, srvNew.URL, "tok", signer, clientNew, pinOld, []string{pinNew}); !gotReady {
		t.Fatalf("expected WSS ws.ready on rotated secondary cert, gotReady=%v err=%v", gotReady, wErr)
	}
	if bridge.ActiveConnID() != "ws_pin_new" {
		t.Fatalf("expected ws_pin_new, got %q", bridge.ActiveConnID())
	}

	sessRogue := &wsSession{cancel: func() {}}
	if _, rErr := bridge.runWSOnce(context.Background(), sessRogue, srvRogue.URL, "tok", signer, clientNew, pinOld, []string{pinNew}); rErr == nil || !strings.Contains(rErr.Error(), "tls_pin_mismatch") {
		t.Fatalf("expected tls_pin_mismatch on unpinned rogue cert, got %v", rErr)
	}
}

func TestVoiceTicketMemoryZeroization(t *testing.T) {
	signer, err := NewLockedMemKey("physical")
	if err != nil {
		t.Fatal(err)
	}

	const rawSecretTicket = "vct_0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/auth/login":
			_, _ = w.Write([]byte(`{"access_token":"tok_vt","refresh_token":"rt_vt","expires_in":900,"user":{"id":"u1","tenant_id":"local","role":"agent","login":"a1"},"device":{"id":"d1","kind":"physical"}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/calls/call_vt_01/voice-ticket":
			_, _ = w.Write([]byte(`{"ticket":"` + rawSecretTicket + `","call_id":"call_vt_01","expires_at":"2030-01-01T00:01:00Z"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/rtc/presence":
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	bridge, err := NewBridge(BridgeConfig{
		Signer:  signer,
		BaseURL: srv.URL,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer bridge.Close()

	if _, err := bridge.SignIn(LoginInput{TenantCode: "local", Login: "a1", PasswordOrSSOCode: "p"}); err != nil {
		t.Fatal(err)
	}

	assertAllZero := func(label string, buf []byte) {
		for i, b := range buf {
			if b != 0 {
				t.Fatalf("%s: expected backing ticket slice zeroed at index %d, got 0x%02x", label, i, b)
			}
		}
	}

	// 1. RequestVoiceTicket stores mutable bytes in Go memory and NEVER leaks raw ticket in VoiceTicketView.
	view, err := bridge.RequestVoiceTicket("call_vt_01")
	if err != nil {
		t.Fatalf("RequestVoiceTicket failed: %v", err)
	}
	viewJSON, _ := json.Marshal(view)
	if strings.Contains(string(viewJSON), rawSecretTicket) || !view.Ready {
		t.Fatalf("VoiceTicketView leaked secret or not ready: %s", string(viewJSON))
	}
	bridge.mu.RLock()
	backing1 := bridge.voiceTicket
	bridge.mu.RUnlock()
	if string(backing1) != rawSecretTicket {
		t.Fatalf("expected ticket stored in Go memory")
	}

	// 2. Call hangup (SetCallState IDLE) immediately zeroes the backing slice.
	bridge.SetCallState(CallStateInCall)
	bridge.SetCallState(CallStateIdle)
	assertAllZero("hangup", backing1)

	// 3. LockWorkspace immediately zeroes the backing slice.
	if _, err := bridge.RequestVoiceTicket("call_vt_01"); err != nil {
		t.Fatal(err)
	}
	bridge.mu.RLock()
	backing2 := bridge.voiceTicket
	bridge.mu.RUnlock()
	bridge.LockWorkspace("manual")
	assertAllZero("lock", backing2)

	// 4. ClearSession / logout immediately zeroes the backing slice.
	if _, err := bridge.RequestVoiceTicket("call_vt_01"); err != nil {
		t.Fatal(err)
	}
	bridge.mu.RLock()
	backing3 := bridge.voiceTicket
	bridge.mu.RUnlock()
	bridge.ClearSession()
	assertAllZero("logout", backing3)

	// 5. Static anti-REA check: zero third-party voice vendor domains in cmd/toneapp non-test Go files.
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	bannedVendors := []string{"mosi.cn", "bytedance.com", "aliyuncs.com", "dashscope"}
	for _, ent := range entries {
		name := ent.Name()
		if ent.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		raw, rErr := os.ReadFile(name)
		if rErr != nil {
			t.Fatal(rErr)
		}
		lower := strings.ToLower(string(raw))
		for _, v := range bannedVendors {
			if strings.Contains(lower, v) {
				t.Fatalf("cmd/toneapp/%s contains forbidden vendor domain %q", name, v)
			}
		}
	}
}

func TestDiagRingCapacityAndRedaction(t *testing.T) {
	signer, err := NewLockedMemKey("physical")
	if err != nil {
		t.Fatal(err)
	}
	bridge, err := NewBridge(BridgeConfig{Signer: signer})
	if err != nil {
		t.Fatal(err)
	}
	defer bridge.Close()

	for i := 0; i < 55; i++ {
		msg := fmt.Sprintf(
			"entry=%02d auth=Bearer eyJhbGciOiJIUzI1NiJ9.secret.%d key=sk-proj-abc%d dsb=dsb_live_12345678_secret%d tk=vct_part1.part2.part3_%d {\"access_token\":\"jwt_val_%d\"} password=pass_%d token=\"raw_secret_%d\" password='raw_pwd_%d' authorization=\"Bearer tok_q_%d\" mobile=13812345678 intl=+14155551234 ts=1700000000123",
			i, i, i, i, i, i, i, i, i, i,
		)
		bridge.pushDiagLog("warn", "softphone", msg)
	}

	snap := bridge.snapshotDiagLogs()
	if len(snap) != diagRingCap {
		t.Fatalf("expected ring capacity %d, got %d", diagRingCap, len(snap))
	}
	if !strings.Contains(snap[0].Message, "entry=15") || !strings.Contains(snap[len(snap)-1].Message, "entry=54") {
		t.Fatalf("expected oldest retained entry=15 and newest entry=54, got first=%q last=%q", snap[0].Message, snap[len(snap)-1].Message)
	}
	for idx, entry := range snap {
		if entry.TimeUTC == "" || entry.Level != "warn" || entry.Source != "softphone" {
			t.Fatalf("unexpected log entry metadata at %d: %+v", idx, entry)
		}
		for _, forbidden := range []string{"eyJhbGciOiJIUzI1NiJ9", "sk-proj-abc", "dsb_live_12345678", "part1.part2.part3", "jwt_val_", "pass_", "raw_secret_", "raw_pwd_", "tok_q_", "13812345678", "14155551234"} {
			if strings.Contains(entry.Message, forbidden) {
				t.Fatalf("secret or phone leaked in ring entry %d (%q): %s", idx, forbidden, entry.Message)
			}
		}
		if !strings.Contains(entry.Message, "Bearer [REDACTED]") ||
			!strings.Contains(entry.Message, "sk-[REDACTED]") ||
			!strings.Contains(entry.Message, "dsb_live_[REDACTED]") ||
			!strings.Contains(entry.Message, "vct_[REDACTED]") ||
			!strings.Contains(entry.Message, `"access_token":"[REDACTED]"`) ||
			!strings.Contains(entry.Message, `token="[REDACTED]"`) ||
			!strings.Contains(entry.Message, `password='[REDACTED]'`) ||
			!strings.Contains(entry.Message, `authorization="Bearer [REDACTED]"`) ||
			!strings.Contains(entry.Message, "138****5678") ||
			!strings.Contains(entry.Message, "1700000000123") {
			t.Fatalf("expected scrubbed tokens, masked phone, and intact 13-digit timestamp in %q", entry.Message)
		}
	}

	idempSamples := []string{
		`token="raw_secret" password='raw_pwd' vct_part1.part2.part3`,
		`authorization="Bearer eyJabc.def.ghi" key=sk-123456 {"secret":"top"}`,
		`token="Bearer bad$tail" password='a b c' 13812345678`,
		`{"msg":"err: {\"token\":\"secret123\",\"api_key\":\"sk-abc999\"}"}`,
		`{"token":"abc\"defSecret"}`,
		`https://tone.local/cb?token=abcSecret&user=alice`,
		`sk-123 sk-a.b.c vst_a+b/c~d=e vct_x/y+z=1 vrt_m~n/o+p=2 +1 415 555 0199`,
	}
	for _, sample := range idempSamples {
		once := redactDiagText(sample)
		twice := redactDiagText(once)
		if once != twice {
			t.Fatalf("redactDiagText not idempotent: once=%q twice=%q", once, twice)
		}
	}

	nestedEscaped := redactDiagText(`{"msg":"err: {\"token\":\"secret123\",\"api_key\":\"sk-abc999\"}"}`)
	if strings.Contains(nestedEscaped, "secret123") || strings.Contains(nestedEscaped, "sk-abc999") {
		t.Fatalf("nested escaped JSON secret leaked: %s", nestedEscaped)
	}
	if !strings.Contains(nestedEscaped, `\"token\":\"[REDACTED]\"`) || !strings.Contains(nestedEscaped, `\"api_key\":\"[REDACTED]\"`) {
		t.Fatalf("unexpected nested escaped JSON redaction: %s", nestedEscaped)
	}

	escapedQuote := redactDiagText(`{"token":"abc\"defSecret"}`)
	if escapedQuote != `{"token":"[REDACTED]"}` {
		t.Fatalf("escaped quote JSON secret leaked: %s", escapedQuote)
	}

	tripleEscaped := redactDiagText(`{"msg":"{\"token\":\"abc\\\"defSecret\"}"}`)
	if strings.Contains(tripleEscaped, "defSecret") {
		t.Fatalf("triple escaped quote JSON secret leaked: %s", tripleEscaped)
	}

	prefixed := redactDiagText(`s1=sk-123 s2=sk-a.b.c v1=vst_a+b/c~d= v2=vct_p/q+r~s=1 v3=vrt_x/y+z=`)
	for _, leaked := range []string{"sk-123", "a.b.c", "a+b/c~d=", "p/q+r~s=1", "x/y+z="} {
		if strings.Contains(prefixed, leaked) {
			t.Fatalf("prefixed token leaked (%q): %s", leaked, prefixed)
		}
	}
	if !strings.Contains(prefixed, "s1=sk-[REDACTED]") ||
		!strings.Contains(prefixed, "s2=sk-[REDACTED]") ||
		!strings.Contains(prefixed, "v1=vst_[REDACTED]") ||
		!strings.Contains(prefixed, "v2=vct_[REDACTED]") ||
		!strings.Contains(prefixed, "v3=vrt_[REDACTED]") {
		t.Fatalf("unexpected prefixed token redaction: %s", prefixed)
	}

	spacedPhone := redactDiagText(`call from +1 415 555 0199 and +44 20 7946 0958`)
	if strings.Contains(spacedPhone, "415 555") || strings.Contains(spacedPhone, "0199") && !strings.Contains(spacedPhone, "****0199") {
		t.Fatalf("spaced international phone leaked: %s", spacedPhone)
	}
	if !strings.Contains(spacedPhone, "+141****0199") || !strings.Contains(spacedPhone, "+442****0958") {
		t.Fatalf("unexpected spaced international phone mask: %s", spacedPhone)
	}

	queryBound := redactDiagText(`GET /cb?token=abcSecret&user=alice&api_key=xyz999`)
	if queryBound != `GET /cb?token=[REDACTED]&user=alice&api_key=[REDACTED]` {
		t.Fatalf("query param redaction boundary failed: %s", queryBound)
	}
}

func TestDiagReportThrottleAntiLoopAndCallAPIHook(t *testing.T) {
	signer, err := NewLockedMemKey("physical")
	if err != nil {
		t.Fatal(err)
	}
	pubDER, err := signer.PublicDER()
	if err != nil {
		t.Fatal(err)
	}
	fpHex, err := signer.FingerprintSHA256()
	if err != nil {
		t.Fatal(err)
	}
	wantFPPrefix := fpHex[:12]

	type capturedReport struct {
		AuthHeader string
		HasPoP     bool
		Payload    diagReportPayload
	}
	reportCh := make(chan capturedReport, 16)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch r.URL.Path {
		case "/api/v1/auth/login":
			_, _ = w.Write([]byte(`{"access_token":"diag_jwt_tok","refresh_token":"diag_rt","expires_in":900,"user":{"id":"u_diag","tenant_id":"local","role":"agent","login":"a1"},"device":{"id":"dev_diag","kind":"physical"}}`))
		case "/api/v1/broken":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"upstream failed with Bearer eyJsecret123"}`))
		case "/api/v1/diag/report":
			if r.Header.Get("X-Fail-Self") == "1" {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":"diag endpoint down"}`))
				return
			}
			authHdr := r.Header.Get("Authorization")
			popHdr := r.Header.Get("X-Tone-PoP")
			if authHdr != "" {
				verifyPoPHeader(t, pubDER, r, body, "BOOTSTRAP")
			}
			var payload diagReportPayload
			if jErr := json.Unmarshal(body, &payload); jErr != nil {
				t.Errorf("unmarshal diag report: %v", jErr)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			reportCh <- capturedReport{
				AuthHeader: authHdr,
				HasPoP:     popHdr != "",
				Payload:    payload,
			}
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"accepted":true}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	bridge, err := NewBridge(BridgeConfig{
		Signer:  signer,
		BaseURL: srv.URL,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer bridge.Close()

	var clockMu sync.Mutex
	curNow := time.Date(2026, 12, 16, 5, 0, 0, 0, time.UTC)
	bridge.nowFn = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curNow
	}

	// 1. Pre-auth CallAPIWithHeaders 500 triggers pre-auth /api/v1/diag/report without Authorization.
	resp, err := bridge.CallAPI(http.MethodGet, "/api/v1/broken", "", false)
	if err != nil || resp.Status != http.StatusInternalServerError {
		t.Fatalf("expected 500 from /api/v1/broken, got status=%d err=%v", resp.Status, err)
	}
	var preauthRep capturedReport
	select {
	case preauthRep = <-reportCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for pre-auth diag report")
	}
	if preauthRep.AuthHeader != "" || preauthRep.HasPoP {
		t.Fatalf("expected pre-auth report without Authorization/PoP, got auth=%q pop=%v", preauthRep.AuthHeader, preauthRep.HasPoP)
	}
	if !preauthRep.Payload.Preauth || preauthRep.Payload.FPPrefix != wantFPPrefix || preauthRep.Payload.DeviceKind != "desktop" {
		t.Fatalf("unexpected pre-auth payload metadata: %+v", preauthRep.Payload)
	}
	if preauthRep.Payload.Component != "api" || preauthRep.Payload.ErrorCode != "http_500" || preauthRep.Payload.Severity != "critical" {
		t.Fatalf("unexpected pre-auth error fields: %+v", preauthRep.Payload)
	}
	if strings.Contains(preauthRep.Payload.Detail, "eyJsecret123") || !strings.Contains(preauthRep.Payload.Detail, "Bearer [REDACTED]") {
		t.Fatalf("expected scrubbed detail in pre-auth diag report, got %q", preauthRep.Payload.Detail)
	}

	// 2. Duplicate 500 within 10s debounce window MUST be suppressed.
	if _, err := bridge.CallAPI(http.MethodGet, "/api/v1/broken", "", false); err != nil {
		t.Fatal(err)
	}
	timer := time.NewTimer(150 * time.Millisecond)
	select {
	case extra := <-reportCh:
		timer.Stop()
		t.Fatalf("expected 10s debounce to suppress duplicate report, got %+v", extra)
	case <-timer.C:
	}

	// 3. Anti-loop guard: ReportDiag referencing /api/v1/diag/report and CallAPIWithHeaders to /api/v1/diag/report 500 must NOT emit.
	if err := bridge.ReportDiag("api", "http_500", "critical", "POST /api/v1/diag/report failed", "loop"); err != nil {
		t.Fatal(err)
	}
	if _, err := bridge.CallAPIWithHeaders(http.MethodPost, "/api/v1/diag/report", `{}`, false, map[string]string{"X-Fail-Self": "1"}); err != nil {
		t.Fatal(err)
	}
	timer2 := time.NewTimer(150 * time.Millisecond)
	select {
	case extra := <-reportCh:
		timer2.Stop()
		t.Fatalf("expected anti-loop guard to block recursive diag report, got %+v", extra)
	case <-timer2.C:
	}

	// 4. Advance clock past 10s and sign in (activeConnID == "" -> BOOTSTRAP PoP) -> authenticated report sends with JWT + PoP.
	clockMu.Lock()
	curNow = curNow.Add(11 * time.Second)
	clockMu.Unlock()
	if _, err := bridge.SignIn(LoginInput{TenantCode: "local", Login: "a1", PasswordOrSSOCode: "p"}); err != nil {
		t.Fatal(err)
	}
	if _, err := bridge.CallAPI(http.MethodGet, "/api/v1/broken", "", false); err != nil {
		t.Fatal(err)
	}
	var authRep capturedReport
	select {
	case authRep = <-reportCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for authenticated diag report")
	}
	if authRep.AuthHeader != "Bearer diag_jwt_tok" || !authRep.HasPoP || authRep.Payload.Preauth {
		t.Fatalf("expected authenticated PoP report, got auth=%q pop=%v preauth=%v", authRep.AuthHeader, authRep.HasPoP, authRep.Payload.Preauth)
	}
	if authRep.Payload.DeviceID != "dev_diag" || authRep.Payload.FPPrefix != wantFPPrefix {
		t.Fatalf("expected device_id=dev_diag and fp_prefix=%s, got %+v", wantFPPrefix, authRep.Payload)
	}
}

func TestWSSConsecutiveFailureTriggersDiagReport(t *testing.T) {
	signer, err := NewLockedMemKey("physical")
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	wsStatus := http.StatusServiceUnavailable
	diagCh := make(chan diagReportPayload, 4)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/ws":
			mu.Lock()
			st := wsStatus
			mu.Unlock()
			http.Error(w, "ws unavailable", st)
		case "/api/v1/diag/report":
			body, _ := io.ReadAll(r.Body)
			var payload diagReportPayload
			if jErr := json.Unmarshal(body, &payload); jErr == nil {
				diagCh <- payload
			}
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"accepted":true}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	bridge, err := NewBridge(BridgeConfig{
		Signer:  signer,
		BaseURL: srv.URL,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer bridge.Close()

	bridge.mu.Lock()
	bridge.accessToken = "ws_diag_jwt"
	bridge.deviceID = "dev_ws"
	bridge.mu.Unlock()

	// 401/403 auth errors must NOT increment wsFailStreak or emit ws_disconnect_streak.
	mu.Lock()
	wsStatus = http.StatusUnauthorized
	mu.Unlock()
	bridge.StartWS()
	authTimer := time.NewTimer(900 * time.Millisecond)
	select {
	case rep := <-diagCh:
		authTimer.Stop()
		t.Fatalf("expected 401 WS failure not to trigger ws_disconnect_streak, got %+v", rep)
	case <-authTimer.C:
	}
	bridge.StopWS()

	// >=3 consecutive 503 transport/handshake failures MUST trigger ws_disconnect_streak.
	mu.Lock()
	wsStatus = http.StatusServiceUnavailable
	mu.Unlock()
	bridge.StartWS()
	defer bridge.StopWS()

	select {
	case rep := <-diagCh:
		if rep.Component != "ws" || rep.ErrorCode != "ws_disconnect_streak" || rep.Severity != "warn" {
			t.Fatalf("unexpected ws diag report: %+v", rep)
		}
		if len(rep.Logs) == 0 {
			t.Fatalf("expected non-empty ring logs on ws diag report")
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for ws_disconnect_streak diag report")
	}

	// Successful connect (SetConnID / ws.ready) resets streak.
	bridge.SetConnID("ws_recovered_01")
	bridge.mu.RLock()
	streakAfterReady := bridge.wsFailStreak
	bridge.mu.RUnlock()
	if streakAfterReady != 0 {
		t.Fatalf("expected wsFailStreak reset to 0 after ws.ready, got %d", streakAfterReady)
	}
}

func TestOfficialToneBrandAssets(t *testing.T) {
	iconBytes := loadAppIconFromFS(os.DirFS("."), toneIconAssetRelPath)
	if !isPNGBytes(iconBytes) {
		t.Fatalf("official Tone 2048px PNG icon missing or invalid at %s (len=%d)", toneIconAssetRelPath, len(iconBytes))
	}
	if len(iconBytes) < 1024 {
		t.Fatalf("official Tone 2048px PNG icon unexpectedly small: %d bytes", len(iconBytes))
	}

	buildIcon := loadAppIconFromFS(os.DirFS("."), toneBuildIconRelPath)
	if !isPNGBytes(buildIcon) {
		t.Fatalf("Wails build appicon.png missing or invalid at %s (len=%d)", toneBuildIconRelPath, len(buildIcon))
	}
	if string(buildIcon) != string(iconBytes) {
		t.Fatalf("Wails build/appicon.png differs from official Tone 2048px PNG icon")
	}

	faviconPath := filepath.Join("..", "..", "ui", "public", "tone-mark.svg")
	svgRaw, err := os.ReadFile(faviconPath)
	if err != nil {
		t.Fatalf("read ui/public/tone-mark.svg: %v", err)
	}
	svgText := string(svgRaw)
	if !strings.Contains(svgText, "#141518") || !strings.Contains(svgText, "#C4F82A") {
		t.Fatalf("ui/public/tone-mark.svg must contain #141518 and #C4F82A")
	}
	if gotPolys := strings.Count(svgText, "<polygon"); gotPolys != 11 {
		t.Fatalf("ui/public/tone-mark.svg must contain 11 acoustic wave polygons, got %d", gotPolys)
	}

	indexPath := filepath.Join("..", "..", "ui", "index.html")
	htmlRaw, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatalf("read ui/index.html: %v", err)
	}
	htmlText := string(htmlRaw)
	if !strings.Contains(htmlText, `<link rel="icon" type="image/svg+xml" href="/tone-mark.svg" />`) {
		t.Fatalf("ui/index.html missing official /tone-mark.svg favicon link")
	}
	if !strings.Contains(htmlText, `<title>Tone 语音工作台</title>`) && !strings.Contains(htmlText, `<title>Tone 企业语音协同工作台</title>`) {
		t.Fatalf("ui/index.html must preserve Tone title")
	}
}
