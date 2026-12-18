package auth

import (
	"bytes"
	"context"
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
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"tone/internal/store"
)

type testSRV struct {
	srvs map[string][]*net.SRV
	txts map[string][]string
}

func (f testSRV) LookupSRV(_ context.Context, service, proto, name string) (string, []*net.SRV, error) {
	key := "_" + service + "._" + proto + "." + name
	v, ok := f.srvs[key]
	if !ok {
		return "", nil, fmt.Errorf("nxdomain")
	}
	return key, v, nil
}

func (f testSRV) LookupTXT(_ context.Context, name string) ([]string, error) {
	return f.txts[name], nil
}

type testMDNS struct {
	cfg EndpointConfig
	err error
}

func (m testMDNS) DiscoverLocal(_ context.Context) (EndpointConfig, error) {
	return m.cfg, m.err
}

func generateSelfSignedCert(t *testing.T, dnsName string) (tls.Certificate, string) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate cert key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1001),
		Subject:      pkix.Name{CommonName: dnsName},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{dnsName},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	sum := sha256.Sum256(der)
	return tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  priv,
	}, hex.EncodeToString(sum[:])
}

func TestDiscoverPipelineAndCertPinning(t *testing.T) {
	cert, pinHex := generateSelfSignedCert(t, "127.0.0.1")
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	srv.StartTLS()
	defer srv.Close()

	// Matching TLS pin passes.
	goodTLS, err := PinnedTLSConfig(pinHex, nil)
	if err != nil {
		t.Fatalf("PinnedTLSConfig: %v", err)
	}
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: goodTLS}}
	resp, err := client.Get(srv.URL)
	if err != nil {
		t.Fatalf("pinned tls get failed: %v", err)
	}
	_ = resp.Body.Close()

	// Mismatched TLS pin fails with tls_pin_mismatch.
	badPin := strings.Repeat("0", 64)
	badTLS, err := PinnedTLSConfig(badPin, nil)
	if err != nil {
		t.Fatalf("PinnedTLSConfig bad: %v", err)
	}
	badClient := &http.Client{Transport: &http.Transport{TLSClientConfig: badTLS}}
	if _, err := badClient.Get(srv.URL); err == nil || !HasCode(err, CodeTLSPinMismatch) {
		t.Fatalf("expected tls_pin_mismatch, got %v", err)
	}

	// P0 file load
	tmpDir := t.TempDir()
	p0Path := filepath.Join(tmpDir, "endpoint.json")
	if err := os.WriteFile(p0Path, []byte(`{"url":"https://tone.internal:8443","tenant_code":"local","ca_sha256":"`+pinHex+`"}`), 0o600); err != nil {
		t.Fatalf("write p0 file: %v", err)
	}
	cfg, err := DiscoverEndpoint(context.Background(), DiscoverOpts{EndpointFilePath: p0Path})
	if err != nil || cfg.Source != "p0_file" || cfg.URL != "https://tone.internal:8443" {
		t.Fatalf("P0 discovery failed: cfg=%+v err=%v", cfg, err)
	}

	// P1 SRV fallback
	cfg, err = DiscoverEndpoint(context.Background(), DiscoverOpts{
		EndpointFilePath: filepath.Join(tmpDir, "missing.json"),
		SearchDomains:    []string{"corp.local"},
		SRV: testSRV{
			srvs: map[string][]*net.SRV{"_toned._tcp.corp.local": {{Target: "voice.corp.local.", Port: 8443, Priority: 1, Weight: 10}}},
			txts: map[string][]string{"_toned._tcp.corp.local": {"tenant=org_1;ca_sha256=" + pinHex}},
		},
	})
	if err != nil || cfg.Source != "p1_dns_srv" || cfg.TenantCode != "org_1" || cfg.CASHA256 != pinHex {
		t.Fatalf("P1 SRV failed: cfg=%+v err=%v", cfg, err)
	}

	// P2 onprem 8-char Base32 + CRC-8/MAXIM offline arithmetic short code
	for _, tc := range []struct {
		ip   string
		port int
	}{
		{"10.20.30.40", 8443},
		{"192.168.10.25", 8080},
		{"172.16.5.99", 443},
	} {
		code, eErr := EncodeOnPremShortCode(tc.ip, tc.port)
		if eErr != nil {
			t.Fatalf("EncodeOnPremShortCode(%s,%d): %v", tc.ip, tc.port, eErr)
		}
		if len(code) != 8 {
			t.Fatalf("expected 8-char Base32 short code for %s:%d, got %q (len=%d)", tc.ip, tc.port, code, len(code))
		}
		dec, dErr := DecodeOnPremShortCode(code)
		if dErr != nil {
			t.Fatalf("DecodeOnPremShortCode(%s): %v", code, dErr)
		}
		wantURL := fmt.Sprintf("https://%s:%d", tc.ip, tc.port)
		if dec.URL != wantURL {
			t.Fatalf("short code roundtrip mismatch: got %s want %s", dec.URL, wantURL)
		}
		// Flip 1 character to verify CRC-8/MAXIM detection.
		corrupt := []byte(code)
		if corrupt[7] == 'A' {
			corrupt[7] = 'B'
		} else {
			corrupt[7] = 'A'
		}
		if _, cErr := DecodeOnPremShortCode(string(corrupt)); cErr == nil {
			t.Fatalf("expected CRC-8/MAXIM rejection on corrupted code %s", string(corrupt))
		}
	}

	// P2 cloud 6-8 char discovery
	portal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("code") != "ALPHA-01" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"url":"https://alpha.tone.cloud","tenant_code":"org_alpha"}`))
	}))
	defer portal.Close()
	cfg, err = DiscoverEndpoint(context.Background(), DiscoverOpts{
		EndpointFilePath: filepath.Join(tmpDir, "missing.json"),
		Edition:          "cloud",
		ShortCode:        "ALPHA-01",
		CloudPortalURL:   portal.URL,
	})
	if err != nil || cfg.Source != "p2_cloud_short_code" || cfg.URL != "https://alpha.tone.cloud" {
		t.Fatalf("P2 cloud failed: cfg=%+v err=%v", cfg, err)
	}

	// P3 mDNS fallback
	cfg, err = DiscoverEndpoint(context.Background(), DiscoverOpts{
		EndpointFilePath: filepath.Join(tmpDir, "missing.json"),
		MDNS:             testMDNS{cfg: EndpointConfig{URL: "https://192.168.1.9:8443", Source: "p3_mdns"}},
	})
	if err != nil || cfg.Source != "p3_mdns" {
		t.Fatalf("P3 mDNS failed: cfg=%+v err=%v", cfg, err)
	}

	// Verify mDNS wire packet parser directly.
	var pkt bytes.Buffer
	pkt.Write([]byte{0, 0, 0x84, 0, 0, 0, 0, 2, 0, 0, 0, 0})
	// Answer 1: SRV (_toned._tcp.local -> toned.local:8443)
	pkt.Write([]byte{5, '_', 'v', 'o', 'x', 'd', 4, '_', 't', 'c', 'p', 5, 'l', 'o', 'c', 'a', 'l', 0})
	pkt.Write([]byte{0, 33, 0, 1, 0, 0, 0, 60})
	rdata := []byte{0, 0, 0, 0, byte(8443 >> 8), byte(8443 & 0xff), 4, 'v', 'o', 'x', 'd', 5, 'l', 'o', 'c', 'a', 'l', 0}
	var rdLen [2]byte
	binary.BigEndian.PutUint16(rdLen[:], uint16(len(rdata)))
	pkt.Write(rdLen[:])
	pkt.Write(rdata)
	// Answer 2: A (10.1.2.3)
	pkt.Write([]byte{4, 'v', 'o', 'x', 'd', 5, 'l', 'o', 'c', 'a', 'l', 0})
	pkt.Write([]byte{0, 1, 0, 1, 0, 0, 0, 60, 0, 4, 10, 1, 2, 3})
	mCfg, ok := parseMDNSResponse(pkt.Bytes())
	if !ok || mCfg.URL != "https://10.1.2.3:8443" {
		t.Fatalf("parseMDNSResponse failed: ok=%v cfg=%+v", ok, mCfg)
	}
}

type fakeStateBackend struct {
	u UserAuthState
	d DeviceAuthState
	t string
}

func (f *fakeStateBackend) GetUserAuthState(_ context.Context, _, _ string) (UserAuthState, error) {
	return f.u, nil
}
func (f *fakeStateBackend) GetDeviceAuthState(_ context.Context, _, _ string) (DeviceAuthState, error) {
	return f.d, nil
}
func (f *fakeStateBackend) GetTenantStatus(_ context.Context, _ string) (string, error) {
	return f.t, nil
}

func TestJWTLifecyclePwdResetAndRevocation(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("ed25519 keygen: %v", err)
	}
	auth, err := NewTokenAuthority("k1", priv)
	if err != nil {
		t.Fatalf("NewTokenAuthority: %v", err)
	}
	ecPriv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("ecdsa keygen: %v", err)
	}
	spki, err := x509.MarshalPKIXPublicKey(&ecPriv.PublicKey)
	if err != nil {
		t.Fatalf("marshal spki: %v", err)
	}

	now := time.Unix(1797292800, 0).UTC()
	kv := NewMemKV(func() time.Time { return now })
	backend := &fakeStateBackend{
		u: UserAuthState{AuthVer: 1, Status: "active"},
		d: DeviceAuthState{SessVer: 1, Status: "active", PubKey: spki},
		t: "active",
	}
	gate := NewTokenGate(auth, kv, backend)
	gate.NowFn = func() time.Time { return now }

	// Normal 15m token
	tok, claims, err := auth.IssueAccessToken(IssueTokenInput{
		UserID: "usr_1", TenantID: "local", Role: RoleAgent, DeviceID: "dev_1",
		UVer: 1, DVer: 1, DevicePubSPKI: spki, Now: now,
	})
	if err != nil {
		t.Fatalf("IssueAccessToken: %v", err)
	}
	if claims.ExpiresAt-claims.IssuedAt != 900 || claims.Scope != ScopeFull {
		t.Fatalf("expected 900s full scope, got %+v", claims)
	}
	got, err := gate.VerifyAccessToken(context.Background(), tok, "/api/v1/calls")
	if err != nil || got.Cnf.JKT != SPKIThumbprint(spki) {
		t.Fatalf("VerifyAccessToken failed: got=%+v err=%v", got, err)
	}
	if uVal, kErr := kv.Get(context.Background(), "tone:uver:local:usr_1"); kErr != nil || uVal != "1:active" {
		t.Fatalf("expected tone:uver:local:usr_1=1:active, got %q err=%v", uVal, kErr)
	}
	if tVal, kErr := kv.Get(context.Background(), "tone:tstatus:local"); kErr != nil || tVal != "active" {
		t.Fatalf("expected tone:tstatus:local=active, got %q err=%v", tVal, kErr)
	}

	// Instant revocation (<50ms via Redis hot cache)
	if err := gate.RevokeUser(context.Background(), "local", "usr_1", 2, "active"); err != nil {
		t.Fatalf("RevokeUser: %v", err)
	}
	if _, err := gate.VerifyAccessToken(context.Background(), tok, "/api/v1/calls"); !HasCode(err, CodeSessionRevoked) {
		t.Fatalf("expected session_revoked after uver bump, got %v", err)
	}

	// Rotate Ed25519 key; old kid still parses until version mismatch.
	_, priv2, _ := ed25519.GenerateKey(rand.Reader)
	if err := auth.RotateKey("k2", priv2); err != nil {
		t.Fatalf("RotateKey: %v", err)
	}

	// must_change_pwd=true -> 300s pwd_reset_only scope
	backend.u.AuthVer = 2
	rstTok, rstClaims, err := auth.IssueAccessToken(IssueTokenInput{
		UserID: "usr_1", TenantID: "local", Role: RoleAgent, DeviceID: "dev_1",
		UVer: 2, DVer: 1, MustChangePwd: true, DevicePubSPKI: spki, Now: now,
	})
	if err != nil {
		t.Fatalf("IssueAccessToken reset: %v", err)
	}
	if rstClaims.ExpiresAt-rstClaims.IssuedAt != 300 || rstClaims.Scope != ScopePwdResetOnly {
		t.Fatalf("expected 300s pwd_reset_only, got %+v", rstClaims)
	}
	if _, err := gate.VerifyAccessToken(context.Background(), rstTok, "/api/v1/calls"); !HasCode(err, CodePasswordChangeRequired) {
		t.Fatalf("expected password_change_required on non-reset path, got %v", err)
	}
	if _, err := gate.VerifyAccessToken(context.Background(), rstTok, PwdChangeAPIPath); err != nil {
		t.Fatalf("expected password change path allowed, got %v", err)
	}
}

func TestPoPAndEmergencyStepUpAndGrace(t *testing.T) {
	now := time.Unix(1797292800, 0).UTC()
	kv := NewMemKV(func() time.Time { return now })
	guard := NewPoPGuard(kv)
	guard.NowFn = func() time.Time { return now }

	ecPriv, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	spki, _ := x509.MarshalPKIXPublicKey(&ecPriv.PublicKey)
	claims := Claims{
		UserID:   "usr_1",
		TenantID: "local",
		DeviceID: "dev_1",
		Cnf:      CnfClaim{JKT: SPKIThumbprint(spki)},
	}

	if err := guard.RegisterWSSConn(context.Background(), "local", "usr_1", "dev_1", "ws_conn_1"); err != nil {
		t.Fatalf("RegisterWSSConn: %v", err)
	}

	makeNonce := func(b byte) string {
		raw := bytes.Repeat([]byte{b}, 16)
		return base64.RawURLEncoding.EncodeToString(raw)
	}

	body := []byte(`{"status":"ok"}`)
	hdr, err := SignPoP(ecPriv, "POST", "/api/v1/calls?limit=10", now.UnixMilli(), makeNonce(1), "ws_conn_1", body)
	if err != nil {
		t.Fatalf("SignPoP: %v", err)
	}
	in := PoPVerifyInput{
		Header:        hdr,
		Method:        "POST",
		PathWithQuery: "/api/v1/calls?limit=10",
		Body:          body,
		ClientIP:      "10.0.0.5",
		Claims:        claims,
		DevicePubSPKI: spki,
	}
	if err := guard.VerifyPoP(context.Background(), in); err != nil {
		t.Fatalf("VerifyPoP valid failed: %v", err)
	}
	// Replay same nonce must fail.
	if err := guard.VerifyPoP(context.Background(), in); !HasCode(err, CodePoPReplayDetected) {
		t.Fatalf("expected pop_replay_detected, got %v", err)
	}

	// Clock skew > 60s
	skewHdr, _ := SignPoP(ecPriv, "POST", "/api/v1/calls?limit=10", now.Add(65*time.Second).UnixMilli(), makeNonce(2), "ws_conn_1", body)
	in.Header = skewHdr
	if err := guard.VerifyPoP(context.Background(), in); !HasCode(err, CodePoPClockSkew) {
		t.Fatalf("expected pop_clock_skew, got %v", err)
	}

	// Passive disconnect grants 5s reconnect grace for matching IP only.
	if err := guard.MarkWSSDisconnected(context.Background(), "local", "usr_1", "dev_1", "ws_conn_1", "10.0.0.5"); err != nil {
		t.Fatalf("MarkWSSDisconnected: %v", err)
	}
	graceHdr, _ := SignPoP(ecPriv, "POST", "/api/v1/calls?limit=10", now.UnixMilli(), makeNonce(3), "ws_conn_1", body)
	in.Header = graceHdr
	if err := guard.VerifyPoP(context.Background(), in); err != nil {
		t.Fatalf("expected passive 5s grace to allow same IP, got %v", err)
	}
	graceHdr2, _ := SignPoP(ecPriv, "POST", "/api/v1/calls?limit=10", now.UnixMilli(), makeNonce(4), "ws_conn_1", body)
	in.Header = graceHdr2
	in.ClientIP = "10.0.0.99"
	if err := guard.VerifyPoP(context.Background(), in); !HasCode(err, CodeSessionRevoked) {
		t.Fatalf("expected grace rejection on different IP, got %v", err)
	}

	// Active kick revokes immediately (<50ms) with zero grace.
	in.ClientIP = "10.0.0.5"
	if err := guard.KickWSSConn(context.Background(), "local", "usr_1", "dev_1", "ws_conn_1"); err != nil {
		t.Fatalf("KickWSSConn: %v", err)
	}
	kickedHdr, _ := SignPoP(ecPriv, "POST", "/api/v1/calls?limit=10", now.UnixMilli(), makeNonce(5), "ws_conn_1", body)
	in.Header = kickedHdr
	if err := guard.VerifyPoP(context.Background(), in); !HasCode(err, CodeSessionRevoked) {
		t.Fatalf("expected immediate session_revoked after active kick, got %v", err)
	}

	// :8081 X-Tone-StepUp TOTP
	secret, err := GenerateTOTPSecret()
	if err != nil {
		t.Fatalf("GenerateTOTPSecret: %v", err)
	}
	code, err := ComputeTOTP(secret, now)
	if err != nil {
		t.Fatalf("ComputeTOTP: %v", err)
	}
	factor, err := VerifyEmergencyStepUp(context.Background(), "totp;"+code, secret, nil, now)
	if err != nil || factor != AuthFactorStepUp {
		t.Fatalf("VerifyEmergencyStepUp failed: factor=%s err=%v", factor, err)
	}
}

func TestSeatLuaStateMachineAndAwayLocked(t *testing.T) {
	now := time.Unix(1797292800, 0).UTC()
	var kv KV = NewMemKV(func() time.Time { return now })
	// Exercise real Redis Lua path when Redis is running locally.
	rc := NewRedisClient("127.0.0.1:6379", "", 0)
	if err := rc.Ping(context.Background()); err == nil {
		_ = rc.Del(context.Background(), seatsZSetKey("t_seat_test"), seatWaitKey("t_seat_test"), shiftUnlockKey("t_seat_test", "dev_a", "u_sso"))
		kv = rc
		defer func() {
			_ = rc.Del(context.Background(), seatsZSetKey("t_seat_test"), seatWaitKey("t_seat_test"), shiftUnlockKey("t_seat_test", "dev_a", "u_sso"))
		}()
	}

	var evictedList []string
	hub := NewSeatHub(kv, []byte("sip-hmac-key"), []byte("turn-hmac-key"), func(_ context.Context, _, _ string, old []string) error {
		evictedList = append(evictedList, old...)
		return nil
	})
	hub.NowFn = func() time.Time { return now }

	// Max seats = 1
	l1, err := hub.AcquireOrRenew(context.Background(), "t_seat_test", "u1", "dev_1", "c1", 1)
	if err != nil || l1.State != StateActiveReady || l1.SIP == nil || l1.TURN == nil {
		t.Fatalf("u1 acquire failed: %+v err=%v", l1, err)
	}
	if !VerifyEphemeralHMAC([]byte("sip-hmac-key"), l1.SIP.Username, l1.SIP.Password, now.Add(30*time.Second)) {
		t.Fatalf("expected valid 90s SIP HMAC")
	}
	if VerifyEphemeralHMAC([]byte("sip-hmac-key"), l1.SIP.Username, l1.SIP.Password, now.Add(95*time.Second)) {
		t.Fatalf("expected SIP HMAC expired after 95s")
	}
	if !VerifyEphemeralHMAC([]byte("turn-hmac-key"), l1.TURN.Username, l1.TURN.Password, now.Add(50*time.Minute)) {
		t.Fatalf("expected valid 1h TURN HMAC")
	}

	// u2 enters standby_queued when seat limit reached.
	l2, err := hub.AcquireOrRenew(context.Background(), "t_seat_test", "u2", "dev_2", "c2", 1)
	if err != nil || l2.State != StateStandbyQueued {
		t.Fatalf("expected u2 standby_queued, got %+v err=%v", l2, err)
	}

	// u1 logs in on another device -> supersedes dev_1:c1 immediately.
	l1New, err := hub.AcquireOrRenew(context.Background(), "t_seat_test", "u1", "dev_1b", "c1b", 1)
	if err != nil || l1New.State != StateActiveReady || len(evictedList) != 1 || evictedList[0] != "dev_1:c1" {
		t.Fatalf("expected supersede eviction of dev_1:c1, got state=%v evicted=%v err=%v", l1New.State, evictedList, err)
	}

	// u1 releases seat -> u2 promoted from standby queue.
	promoted, err := hub.Release(context.Background(), "t_seat_test", "u1", "dev_1b", "c1b", 1)
	if err != nil || promoted != "u2:dev_2:c2" {
		t.Fatalf("expected u2 promoted, got %q err=%v", promoted, err)
	}

	// Shift PIN for SSO user
	if err := hub.SetShiftUnlockPIN(context.Background(), "t_seat_test", "dev_a", "u_sso", "258013", time.Hour); err != nil {
		t.Fatalf("SetShiftUnlockPIN: %v", err)
	}
	ok, err := hub.VerifyUnlockSecret(context.Background(), "t_seat_test", "dev_a", "u_sso", "", "258013")
	if err != nil || !ok {
		t.Fatalf("expected SSO shift PIN verify ok, got ok=%v err=%v", ok, err)
	}

	// 180s away_locked state machine + IN_CALL 600s freeze
	sess := NewSeatSession(StateActiveReady, now)
	sess.OnCallStart()
	if sess.TickIdle(now.Add(600*time.Second), false, []byte("draft")) {
		t.Fatalf("must not lock while IN_CALL for 600s")
	}
	sess.OnCallEnd(now.Add(600 * time.Second))
	if sess.TickIdle(now.Add(779*time.Second), false, []byte("draft")) {
		t.Fatalf("must not lock before 180s idle")
	}
	if !sess.TickIdle(now.Add(780*time.Second), false, []byte("draft_secret")) || sess.State != StateAwayLocked {
		t.Fatalf("expected away_locked at 180s idle")
	}
	// Full seats on unlock -> standby_queued preserving draft
	if st := sess.Unlock(true, false, now.Add(790*time.Second)); st != StateStandbyQueued {
		t.Fatalf("expected standby_queued when seat unavailable, got %v", st)
	}
	// Re-lock and fail 3 unlocks -> cold_login + draft wiped
	sess.TickIdle(now.Add(980*time.Second), false, []byte("draft_secret"))
	sess.Unlock(false, true, now.Add(985*time.Second))
	sess.Unlock(false, true, now.Add(986*time.Second))
	if st := sess.Unlock(false, true, now.Add(987*time.Second)); st != StateColdLogin || sess.SealedDraft != nil {
		t.Fatalf("expected cold_login and wiped draft after 3 failures, got state=%v draft=%v", st, sess.SealedDraft)
	}
}

func TestEntangleAntiNOPAndClampClock(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("keygen: %v", err)
	}
	mAsset := bytes.Repeat([]byte{0x42}, 32)
	now := time.Unix(1797292800, 0).UTC()

	// 1. Baremetal C(4,3) unseal + single anchor fault tolerance + anti-NOP tamper checks
	bmAnchors := HostAnchors{
		BoardID:     "MB-1234",
		CPUID:       "CPU-000F",
		RootFSUUID:  "FS-ROOT-1",
		PhysicalMAC: "00:11:22:33:44:55",
	}
	bmClaims := LicClaims{
		Edition: "onprem", ExpiresAt: now.Add(365 * 24 * time.Hour).Unix(), GraceDays: 30,
		IssuedAt: now.Unix(), LicID: "lic_bm_01", MaxDevices: 60, MaxLines: 30, MaxSeats: 20,
		OrgName: "Acme", Packs: []string{"default"}, Profile: "baremetal", Tag16: 41925, TenantID: "local", VDISlots: 40, Ver: 3,
	}
	licBytes, err := SealLicense(priv, bmClaims, bmAnchors, mAsset)
	if err != nil {
		t.Fatalf("SealLicense baremetal: %v", err)
	}
	unsealed, err := UnsealBootstrap(pub, licBytes, bmAnchors)
	if err != nil || unsealed.MigrationGrace {
		t.Fatalf("UnsealBootstrap failed: err=%v grace=%v", err, unsealed.MigrationGrace)
	}
	// Replace 1 NIC MAC -> still unseals via C(4,3)!
	swappedNIC := bmAnchors
	swappedNIC.PhysicalMAC = "aa:bb:cc:dd:ee:ff"
	if _, err := UnsealBootstrap(pub, licBytes, swappedNIC); err != nil {
		t.Fatalf("expected C(4,3) tolerance on 1 changed NIC, got %v", err)
	}
	// Change 2 anchors -> fails unseal!
	twoChanged := swappedNIC
	twoChanged.RootFSUUID = "FS-OTHER"
	if _, err := UnsealBootstrap(pub, licBytes, twoChanged); err == nil {
		t.Fatalf("expected failure when 2 baremetal anchors mismatch")
	}

	// Anti-NOP: tamper 1 byte in claims (e.g. max_seats) and bypass Ed25519 signature check!
	tampered := bytes.Replace(licBytes, []byte(`"max_seats":20`), []byte(`"max_seats":99`), 1)
	if bytes.Equal(tampered, licBytes) {
		t.Fatalf("failed to mutate claims byte")
	}
	if _, err := UnsealBootstrap(pub, tampered, bmAnchors); err == nil {
		t.Fatalf("expected UnsealBootstrap to reject tampered license")
	}
	if _, err := unsealWithoutSigCheck(tampered, bmAnchors); err == nil {
		t.Fatalf("expected anti-NOP AEAD failure even if Ed25519 check were NOPped")
	}

	// 2. Virtualized 72h cold-migration slot 3
	vmAnchors := HostAnchors{SystemUUID: "VM-HOST-1", DataFSUUID: "VOL-DATA-1", PGSystemID: "PG-999"}
	vmClaims := bmClaims
	vmClaims.Profile = "virtualized"
	vmLic, err := SealLicense(priv, vmClaims, vmAnchors, mAsset)
	if err != nil {
		t.Fatalf("SealLicense vm: %v", err)
	}
	migratedVM := HostAnchors{SystemUUID: "VM-HOST-2-NEW", DataFSUUID: "VOL-DATA-1", PGSystemID: "PG-999"}
	vmOut, err := UnsealBootstrap(pub, vmLic, migratedVM)
	if err != nil || !vmOut.MigrationGrace || vmOut.MatchedSlot != 3 {
		t.Fatalf("expected virtualized slot 3 72h migration grace, got slot=%d grace=%v err=%v", vmOut.MatchedSlot, vmOut.MigrationGrace, err)
	}
	vmOut.Clear()

	// 3. DEK_db wrap/unwrap independent of time.Now / expires_at
	dek := bytes.Repeat([]byte{0x7a}, 32)
	wrappedDEK, err := WrapDEK([]byte("tenant-permanent-anchor-1"), dek)
	if err != nil {
		t.Fatalf("WrapDEK: %v", err)
	}
	unwrappedDEK, err := UnwrapDEK([]byte("tenant-permanent-anchor-1"), wrappedDEK)
	if err != nil || !bytes.Equal(unwrappedDEK, dek) {
		t.Fatalf("UnwrapDEK mismatch: err=%v", err)
	}

	// 4. ClampClock: 2036 poison + L3 inbound preservation
	exp := now.Add(30 * 24 * time.Hour)
	poisonEval := ClampClock(time.Date(2036, 6, 1, 0, 0, 0, 0, time.UTC), now, exp, nil, time.Minute)
	if !poisonEval.ClockPoisonRejected || !poisonEval.AllowOutboundBatch {
		t.Fatalf("expected 2036 clock poison rejected without locking, got %+v", poisonEval)
	}
	l3Eval := ClampClock(exp.Add(35*24*time.Hour), exp.Add(34*24*time.Hour), exp, nil, 24*time.Hour)
	if l3Eval.Level != LevelL3Restricted || l3Eval.AllowOutboundBatch ||
		!l3Eval.AllowInbound || !l3Eval.AllowUrgentTransfer || !l3Eval.AllowSingleUrgentCallback || !l3Eval.AllowPlaybackAndVerify {
		t.Fatalf("L3 non-locking contract violated: %+v", l3Eval)
	}

	// 5. NIC filter + ClearBytes + CollectHostAnchors + ParseAndVerifyLicense
	if IsPhysicalNetIface("veth123", true, 1) || IsPhysicalNetIface("docker0", true, 1) || !IsPhysicalNetIface("eth0", true, 1) {
		t.Fatalf("IsPhysicalNetIface check failed")
	}
	colBM := CollectHostAnchors("baremetal")
	if colBM.BoardID == "" || colBM.CPUID == "" || colBM.RootFSUUID == "" || colBM.PhysicalMAC == "" {
		t.Fatalf("CollectHostAnchors(baremetal) returned incomplete anchors: %+v", colBM)
	}
	colVM := CollectHostAnchors("virtualized")
	if colVM.SystemUUID == "" || colVM.DataFSUUID == "" || colVM.PGSystemID == "" {
		t.Fatalf("CollectHostAnchors(virtualized) returned incomplete anchors: %+v", colVM)
	}
	licB64 := base64.StdEncoding.EncodeToString(licBytes)
	parsedClaims, parsedEnv, err := ParseAndVerifyLicense(pub, licB64)
	if err != nil || parsedClaims.LicID != bmClaims.LicID || len(parsedEnv.Salt16) != 16 {
		t.Fatalf("ParseAndVerifyLicense failed: claims=%+v err=%v", parsedClaims, err)
	}
	if _, _, err := ParseAndVerifyLicense(pub, base64.StdEncoding.EncodeToString(tampered)); err == nil {
		t.Fatalf("ParseAndVerifyLicense must fail on tampered license")
	}
	buf := []byte("topsecret")
	ClearBytes(buf)
	for _, b := range buf {
		if b != 0 {
			t.Fatalf("expected ClearBytes to zero buffer")
		}
	}
}

func TestStreamGuard4DAntiScraping(t *testing.T) {
	now := time.Unix(1797292800, 0).UTC()
	var kv KV = NewMemKV(func() time.Time { return now })
	rc := NewRedisClient("127.0.0.1:6379", "", 0)
	if err := rc.Ping(context.Background()); err == nil {
		keys := []string{
			streamRingKey("ws_s1"), dur60Key("u_qa"), dur1hKey("u_qa"),
			truncZSetKey("u_qa"), callSet1hKey("u_qa"), callSet24hKey("u_qa"),
			callsMilli1hKey("u_qa"), callsMilli24hKey("u_qa"), streamFreezeKey("u_qa"),
			streamStepChallengeKey("u_qa"), streamStepFailKey("u_qa"),
			dur60Key("u_bot"), dur1hKey("u_bot"), truncZSetKey("u_bot"),
			callSet1hKey("u_bot"), callSet24hKey("u_bot"), callsMilli1hKey("u_bot"),
			callsMilli24hKey("u_bot"), streamFreezeKey("u_bot"), streamStepChallengeKey("u_bot"),
			streamStepFailKey("u_bot"), qaGrantKey("local", "u_qa"),
			callSet1hKey("u_qa_batch"), callSet24hKey("u_qa_batch"),
			callsMilli1hKey("u_qa_batch"), callsMilli24hKey("u_qa_batch"),
			dur60Key("u_qa_batch"), dur1hKey("u_qa_batch"),
			qaGrantKey("local", "u_qa_batch"),
		}
		_ = rc.Del(context.Background(), keys...)
		kv = rc
		defer func() { _ = rc.Del(context.Background(), keys...) }()
	}

	sg := NewStreamGuard(kv)
	sg.NowFn = func() time.Time { return now }

	// 1. Concurrent MaxStreams=2 ring eviction
	h1, _, err := sg.StartStream(context.Background(), "local", "u_qa", "ws_s1", "c_1", 30)
	if err != nil {
		t.Fatalf("start stream 1: %v", err)
	}
	_, _, err = sg.StartStream(context.Background(), "local", "u_qa", "ws_s1", "c_2", 30)
	if err != nil {
		t.Fatalf("start stream 2: %v", err)
	}
	_, d3, err := sg.StartStream(context.Background(), "local", "u_qa", "ws_s1", "c_3", 30)
	if err != nil || len(d3.EvictedStreams) != 1 || d3.EvictedStreams[0] != h1.StreamID {
		t.Fatalf("expected stream 1 evicted on 3rd stream, got %+v err=%v", d3, err)
	}
	if _, err := sg.RecordChunk(context.Background(), "ws_s1", "u_qa", h1.StreamID, 2); !HasCode(err, CodeStreamKeyEvicted) {
		t.Fatalf("expected stream_key_evicted on evicted stream, got %v", err)
	}

	// 2. 40 true short calls (<=6s, 2s fetched) -> 0 false blocks!
	for i := 0; i < 40; i++ {
		h, dec, sErr := sg.StartStream(context.Background(), "local", "u_qa", "ws_s1", fmt.Sprintf("short_%d", i), 4)
		if sErr != nil || !dec.Allowed {
			t.Fatalf("short call %d unexpectedly blocked: dec=%+v err=%v", i, dec, sErr)
		}
		if _, cErr := sg.RecordChunk(context.Background(), "ws_s1", "u_qa", h.StreamID, 2); cErr != nil {
			t.Fatalf("short call chunk %d failed: %v", i, cErr)
		}
		if closeDec, clErr := sg.CloseStream(context.Background(), h.StreamID); clErr != nil || closeDec.StepUpRequired {
			t.Fatalf("short call %d must be exempt from truncation, got %+v err=%v", i, closeDec, clErr)
		}
	}

	// 3. Slow truncated sniffer: 15 long calls (>=20s) fetched <10s (<30%) -> Step-up MFA!
	for i := 0; i < 15; i++ {
		h, _, sErr := sg.StartStream(context.Background(), "local", "u_bot", "ws_bot", fmt.Sprintf("long_%d", i), 60)
		if sErr != nil {
			t.Fatalf("long call %d start failed: %v", i, sErr)
		}
		if _, cErr := sg.RecordChunk(context.Background(), "ws_bot", "u_bot", h.StreamID, 4); cErr != nil {
			t.Fatalf("long call %d chunk failed: %v", i, cErr)
		}
		closeDec, clErr := sg.CloseStream(context.Background(), h.StreamID)
		if clErr != nil {
			t.Fatalf("long call %d close failed: %v", i, clErr)
		}
		if i == 14 && !closeDec.StepUpRequired {
			t.Fatalf("expected StepUpRequired on 15th truncated long call")
		}
	}
	// 3 Step-up failures / missing foreground focus -> 429 audio_rate_frozen!
	_ = sg.VerifyStreamStepUp(context.Background(), "u_bot", false, true)
	_ = sg.VerifyStreamStepUp(context.Background(), "u_bot", true, false)
	if err := sg.VerifyStreamStepUp(context.Background(), "u_bot", false, false); !HasCode(err, CodeAudioRateFrozen) {
		t.Fatalf("expected audio_rate_frozen on 3rd failure, got %v", err)
	}

	// 4. qa_batch_grant issued by org_admin
	if err := sg.GrantQABatch(context.Background(), RoleAgent, QABatchGrant{TenantID: "local", UserID: "u_qa_batch", MaxCalls1h: 500, MaxCalls24: 1000}); err == nil {
		t.Fatalf("expected non-org_admin qa_batch_grant rejected")
	}
	if err := sg.GrantQABatch(context.Background(), RoleOrgAdmin, QABatchGrant{
		TenantID: "local", UserID: "u_qa_batch", GrantedBy: "usr_admin", MaxCalls1h: 500, MaxCalls24: 1000, ExpiresAt: now.Add(time.Hour).Unix(),
	}); err != nil {
		t.Fatalf("GrantQABatch: %v", err)
	}
	// Verify qa_batch_grant allows exceeding default 120/1h distinct calls.
	for i := 0; i < 125; i++ {
		h, dec, sErr := sg.StartStream(context.Background(), "local", "u_qa_batch", "ws_s1", fmt.Sprintf("grant_call_%d", i), 10)
		if sErr != nil || !dec.Allowed {
			t.Fatalf("expected qa_batch_grant to allow call %d, got dec=%+v err=%v", i, dec, sErr)
		}
		if _, cErr := sg.RecordChunk(context.Background(), "ws_s1", "u_qa_batch", h.StreamID, 2); cErr != nil {
			t.Fatalf("qa_batch_grant chunk %d failed: %v", i, cErr)
		}
		_, _ = sg.CloseStream(context.Background(), h.StreamID)
	}
}

func TestRBACArgon2idTOTPAndCanonicalErrors(t *testing.T) {
	if got := len(CanonicalErrorCodes()); got != 25 {
		t.Fatalf("expected exactly 25 canonical error codes, got %d", got)
	}
	if err := CanUseCarrier(RoleSuperAdmin, "onprem", CarrierOpsWeb); err == nil {
		t.Fatalf("expected super_admin forbidden in onprem")
	}
	if err := EnforcePermission(RoleOrgAdmin, "cloud", PermDSBotProvider); !HasCode(err, CodeManagedByCloudGateway) {
		t.Fatalf("expected managed_by_cloud_gateway on cloud org_admin dsbot provider, got %v", err)
	}
	if err := EnforcePermission(RoleSuperAdmin, "cloud", PermAudioStream); !HasCode(err, CodeTenantPrivacyProtected) {
		t.Fatalf("expected tenant_privacy_protected for super_admin audio stream, got %v", err)
	}

	if err := ValidatePasswordComplexity("short"); err == nil {
		t.Fatalf("expected short password rejected")
	}
	if err := ValidatePasswordComplexity("alllowercase1"); err == nil {
		t.Fatalf("expected 2-class password rejected")
	}
	hash, err := HashPassword("ToneSecure#2026")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	if !strings.HasPrefix(hash, "$argon2id$v=19$m=65536,t=3,p=4$") {
		t.Fatalf("unexpected argon2id PHC format: %s", hash)
	}
	if ok, vErr := VerifyArgon2id("ToneSecure#2026", hash); vErr != nil || !ok {
		t.Fatalf("VerifyArgon2id valid failed: ok=%v err=%v", ok, vErr)
	}
	if ok, _ := VerifyArgon2id("WrongPassword#1", hash); ok {
		t.Fatalf("VerifyArgon2id accepted wrong password")
	}

	// TOTP + encrypted DEK storage
	sec, err := GenerateTOTPSecret()
	if err != nil {
		t.Fatalf("GenerateTOTPSecret: %v", err)
	}
	uri := ProvisioningURI("Tone", "admin@local", sec)
	if !strings.HasPrefix(uri, "otpauth://totp/") {
		t.Fatalf("unexpected provisioning uri: %s", uri)
	}
	now := time.Unix(1797292800, 0).UTC()
	code, err := ComputeTOTP(sec, now)
	if err != nil {
		t.Fatalf("ComputeTOTP: %v", err)
	}
	if ok, vErr := VerifyTOTP(sec, code, now.Add(25*time.Second), 1); vErr != nil || !ok {
		t.Fatalf("VerifyTOTP failed within 1 step skew: ok=%v err=%v", ok, vErr)
	}
	dek := bytes.Repeat([]byte{0x11}, 32)
	enc, err := EncryptTOTPSecret(dek, sec)
	if err != nil {
		t.Fatalf("EncryptTOTPSecret: %v", err)
	}
	dec, err := DecryptTOTPSecret(dek, enc)
	if err != nil || dec != sec {
		t.Fatalf("DecryptTOTPSecret mismatch: dec=%s err=%v", dec, err)
	}
}

func TestPG17AuthStoreAndVDILiveFence(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("TONE_TEST_PG_DSN"))
	if dsn == "" {
		t.Skip("TONE_TEST_PG_DSN not set")
	}
	ctx := context.Background()
	adminPool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("open admin pool: %v", err)
	}
	defer adminPool.Close()

	if err := store.Migrate(ctx, adminPool); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	const appRole = "tone_rls_app"
	const appPass = "tone_rls_secret_2026"
	if err := store.EnsureAppRole(ctx, adminPool, appRole, appPass); err != nil {
		t.Fatalf("ensure app role: %v", err)
	}
	appCfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	appDSN := fmt.Sprintf("postgres://%s:%s@%s:%d/%s?sslmode=disable",
		appRole, appPass, appCfg.ConnConfig.Host, appCfg.ConnConfig.Port, appCfg.ConnConfig.Database)
	st, err := store.Open(ctx, appDSN)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	// Seed clean local license + admin if needed
	_, err = st.UpsertLicense(ctx, "local", store.License{
		SerialNo: "LIC-LANE-A-TEST", Profile: "virtualized",
		MaxDevices: 20, VDISlots: 10, MaxSeats: 10, MaxLines: 30,
		IssuedAt: time.Now().Add(-time.Hour), ExpiresAt: time.Now().Add(365 * 24 * time.Hour),
	})
	if err != nil {
		t.Fatalf("UpsertLicense: %v", err)
	}

	// Clean any prior test_lane_a user
	_ = st.WithTx(ctx, "local", func(tx pgx.Tx) error {
		_, e := tx.Exec(ctx, "DELETE FROM users WHERE tenant_id = 'local' AND login = 'lane_a_agent'")
		return e
	})
	pwdHash, _ := HashPassword("AgentStrong#2026")
	u, err := st.CreateUser(ctx, "local", store.User{
		Login: "lane_a_agent", Name: "Lane A Agent", Role: RoleAgent, PwdHash: pwdHash, Status: "active",
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	// VDI bind + 409 vdi_slot_busy live fence + canonical {"claims":{"exp":...,"pool_id":"...","vdi_cidrs":[...]},"sig":"<b64>"}
	sealPub, sealPriv, _ := ed25519.GenerateKey(rand.Reader)
	canonSeal, err := SignVDIPoolSeal(sealPriv, VDIPoolClaims{
		Exp:      time.Now().Add(time.Hour).Unix(),
		PoolID:   "pool_canon",
		VDICIDRs: []string{"10.10.0.0/16"},
	})
	if err != nil {
		t.Fatalf("SignVDIPoolSeal canonical: %v", err)
	}
	if !bytes.Contains(canonSeal, []byte(`"claims":{"exp":`)) || !bytes.Contains(canonSeal, []byte(`"vdi_cidrs":[`)) || !bytes.Contains(canonSeal, []byte(`"sig":"`)) {
		t.Fatalf("unexpected canonical vdi_pool.seal JSON format: %s", string(canonSeal))
	}
	verifiedSeal, err := VerifyVDIPoolSeal(sealPub, canonSeal)
	if err != nil || verifiedSeal.Parsed.PoolID != "pool_canon" {
		t.Fatalf("VerifyVDIPoolSeal failed: seal=%+v err=%v", verifiedSeal, err)
	}

	sealBytes, err := SignVDIPoolSeal(sealPriv, VDIPoolClaims{
		PoolID:   "pool_lane_a",
		TenantID: "local",
		VDICIDRs: []string{"10.10.0.0/16"},
		IssuedAt: time.Now().Add(-time.Minute).Unix(),
		Exp:      time.Now().Add(time.Hour).Unix(),
	})
	if err != nil {
		t.Fatalf("SignVDIPoolSeal: %v", err)
	}
	ecPriv, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	spki, _ := x509.MarshalPKIXPublicKey(&ecPriv.PublicKey)

	kv := NewMemKV(time.Now)
	popGuard := NewPoPGuard(kv)
	dev, err := popGuard.BindVDISlot(ctx, st, VDIBindInput{
		Edition:    "onprem",
		TenantID:   "local",
		ClientIP:   "10.10.1.5",
		SealPub:    sealPub,
		SealBytes:  sealBytes,
		HWID:       "thin-client-001",
		NewPubSPKI: spki,
	})
	if err != nil {
		t.Fatalf("initial BindVDISlot failed: %v", err)
	}

	// Mark VDI slot live -> attacker rebind must return 409 vdi_slot_busy
	if err := popGuard.RecordVDIHeartbeat(ctx, "local", dev.SlotKey, dev.ID, "ws_vdi_1"); err != nil {
		t.Fatalf("RecordVDIHeartbeat: %v", err)
	}
	ecPriv2, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	spki2, _ := x509.MarshalPKIXPublicKey(&ecPriv2.PublicKey)
	if _, err := popGuard.BindVDISlot(ctx, st, VDIBindInput{
		Edition:    "onprem",
		TenantID:   "local",
		ClientIP:   "10.10.1.99",
		SealPub:    sealPub,
		SealBytes:  sealBytes,
		HWID:       "thin-client-001",
		NewPubSPKI: spki2,
	}); !HasCode(err, CodeVDISlotBusy) {
		t.Fatalf("expected 409 vdi_slot_busy on live VDI slot, got %v", err)
	}
	// Cloud edition rejects VDI
	if _, err := popGuard.BindVDISlot(ctx, st, VDIBindInput{Edition: "cloud", TenantID: "org_alpha"}); !HasCode(err, CodeVDIPoolDisabledOnCloud) {
		t.Fatalf("expected vdi_pool_disabled_on_cloud, got %v", err)
	}

	// Bind device session + verify TokenGate against real PG17 StoreStateBackend
	sessVer, err := st.BindDeviceSession(ctx, "local", dev.ID, u.ID, []byte("rt_hash_32_bytes_000000000000000"), "10.10.1.5")
	if err != nil {
		t.Fatalf("BindDeviceSession: %v", err)
	}
	_, jwtPriv, _ := ed25519.GenerateKey(rand.Reader)
	ta, _ := NewTokenAuthority("k_pg", jwtPriv)
	gate := NewTokenGate(ta, kv, &StoreStateBackend{Store: st})
	tok, _, err := ta.IssueAccessToken(IssueTokenInput{
		UserID: u.ID, TenantID: "local", Role: u.Role, DeviceID: dev.ID,
		UVer: u.AuthVer, DVer: sessVer, DevicePubSPKI: spki,
	})
	if err != nil {
		t.Fatalf("IssueAccessToken: %v", err)
	}
	if _, err := gate.VerifyAccessToken(ctx, tok, "/api/v1/calls"); err != nil {
		t.Fatalf("VerifyAccessToken against PG17 failed: %v", err)
	}

	// Clean test artifacts
	_ = st.WithTx(ctx, "local", func(tx pgx.Tx) error {
		_, _ = tx.Exec(ctx, "DELETE FROM devices WHERE tenant_id = 'local' AND id = $1", dev.ID)
		_, _ = tx.Exec(ctx, "DELETE FROM users WHERE tenant_id = 'local' AND id = $1", u.ID)
		return nil
	})
}
