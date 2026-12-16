package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestProbeLANTargetsTOFUAndRejectMITM(t *testing.T) {
	var goodPin string
	goodSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/meta" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"edition":         "onprem",
			"ops_enabled":     true,
			"tls_cert_sha256": goodPin,
			"tenant_code":     "local",
			"brand":           map[string]string{"name": "示例政企中心"},
		})
	}))
	defer goodSrv.Close()
	sum := sha256.Sum256(goodSrv.Certificate().Raw)
	goodPin = hex.EncodeToString(sum[:])

	mitmSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/meta" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"edition":         "onprem",
			"ops_enabled":     false,
			"tls_cert_sha256": strings.Repeat("a", 64),
			"tenant_code":     "local",
			"brand":           map[string]string{"name": "被劫持节点"},
		})
	}))
	defer mitmSrv.Close()

	nodes := ProbeLANTargets(context.Background(), []string{goodSrv.URL, mitmSrv.URL}, 4)
	if len(nodes) != 1 {
		t.Fatalf("expected exactly 1 verified LAN node (MITM rejected), got %d: %+v", len(nodes), nodes)
	}
	if nodes[0].Endpoint != goodSrv.URL {
		t.Fatalf("unexpected endpoint %q, want %q", nodes[0].Endpoint, goodSrv.URL)
	}
	if nodes[0].TLSCertSHA256 != goodPin {
		t.Fatalf("unexpected cert pin %q, want %q", nodes[0].TLSCertSHA256, goodPin)
	}
	if !nodes[0].OpsEnabled || nodes[0].Edition != "onprem" || nodes[0].BrandName != "示例政企中心" {
		t.Fatalf("unexpected node metadata: %+v", nodes[0])
	}
}

func TestSelectEndpointAtomicSave0600AndDiscoverP0(t *testing.T) {
	var leafPin string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/meta" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"edition":         "onprem",
			"ops_enabled":     true,
			"tls_cert_sha256": leafPin,
			"tenant_code":     "local",
			"min_client_ver":  "1.0.0",
			"brand":           map[string]string{"name": "内网主节点"},
		})
	}))
	defer srv.Close()
	sum := sha256.Sum256(srv.Certificate().Raw)
	leafPin = hex.EncodeToString(sum[:])

	signer, err := NewLockedMemKey("physical")
	if err != nil {
		t.Fatalf("NewLockedMemKey: %v", err)
	}
	defer signer.Destroy()

	epPath := filepath.Join(t.TempDir(), "sub", "endpoint.json")
	bridge, err := NewBridge(BridgeConfig{
		Signer:           signer,
		UserEndpointFile: epPath,
	})
	if err != nil {
		t.Fatalf("NewBridge: %v", err)
	}
	defer bridge.Close()

	// Wrong pin must be rejected before saving.
	if _, err := bridge.SelectEndpoint(srv.URL, strings.Repeat("b", 64)); err == nil {
		t.Fatalf("expected tls_pin_mismatch error for wrong pin")
	}
	if _, statErr := os.Stat(epPath); !os.IsNotExist(statErr) {
		t.Fatalf("endpoint.json must not be created on pin mismatch")
	}

	// Correct pin must succeed and atomically persist with 0600 permissions.
	meta, err := bridge.ConnectLANNode(srv.URL, "local", leafPin)
	if err != nil {
		t.Fatalf("ConnectLANNode: %v", err)
	}
	if meta.Edition != "onprem" || !meta.OpsEnabled || !meta.PinnedCA || meta.TLSCertSHA256 != leafPin {
		t.Fatalf("unexpected MetaView: %+v", meta)
	}

	st, err := os.Stat(epPath)
	if err != nil {
		t.Fatalf("stat saved endpoint.json: %v", err)
	}
	if perm := st.Mode().Perm(); perm != 0o600 {
		t.Fatalf("expected 0600 permissions on saved endpoint.json, got %04o", perm)
	}

	// Verify DiscoverEndpoint falls back to user TOFU endpoint.json when system file is absent.
	t.Setenv("VOX_ENDPOINT_FILE", filepath.Join(t.TempDir(), "missing-system.json"))
	t.Setenv("VOX_USER_ENDPOINT_FILE", epPath)
	discovered, _, err := DiscoverEndpoint(context.Background(), "", DiscoverOpts{DisableMDNS: true})
	if err != nil {
		t.Fatalf("DiscoverEndpoint user TOFU fallback: %v", err)
	}
	if discovered.Source != "p0_user_tofu" || !discovered.PinnedCA || discovered.TLSCertSHA256 != leafPin {
		t.Fatalf("unexpected discovered meta: %+v", discovered)
	}
}

func TestSignIn202AndEnrollWithCodeP256(t *testing.T) {
	signer, err := NewLockedMemKey("physical")
	if err != nil {
		t.Fatalf("NewLockedMemKey: %v", err)
	}
	defer signer.Destroy()

	wantPubDER, err := signer.PublicDER()
	if err != nil {
		t.Fatalf("PublicDER: %v", err)
	}
	wantFP, err := signer.FingerprintSHA256()
	if err != nil {
		t.Fatalf("FingerprintSHA256: %v", err)
	}

	const testTicket = "enr_ticket_9f8a7b6c5d4e"
	const testCode6 = "847291"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/auth/login":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error":         map[string]string{"code": "device_enrollment_required", "message": "device pending"},
				"enroll_ticket": testTicket,
				"expires_in":    300,
				"attempts_left": 3,
				"edition":       "onprem",
				"ops_enabled":   true,
			})
		case "/api/v1/devices/enroll-by-code":
			if r.Header.Get("Authorization") != "" {
				t.Errorf("enroll-by-code must not send Bearer Authorization header")
			}
			body, rErr := io.ReadAll(r.Body)
			if rErr != nil {
				t.Errorf("read enroll body: %v", rErr)
				http.Error(w, "read err", http.StatusBadRequest)
				return
			}
			verifyPoPHeader(t, wantPubDER, r, body, "BOOTSTRAP")

			var payload struct {
				EnrollTicket    string `json:"enroll_ticket"`
				Code6           string `json:"code6"`
				Label           string `json:"label"`
				OSInfo          string `json:"os_info"`
				PubDERB64       string `json:"pub_der_b64"`
				FPSHA256Hex     string `json:"fp_sha256_hex"`
				ChallengeSigB64 string `json:"challenge_sig_b64"`
			}
			if uErr := json.Unmarshal(body, &payload); uErr != nil {
				t.Errorf("unmarshal enroll payload: %v", uErr)
				http.Error(w, "bad json", http.StatusBadRequest)
				return
			}
			if payload.EnrollTicket != testTicket || payload.Code6 != testCode6 || payload.FPSHA256Hex != wantFP {
				t.Errorf("unexpected enroll payload: %+v", payload)
				http.Error(w, "mismatch", http.StatusBadRequest)
				return
			}
			sigBytes, decErr := base64.RawURLEncoding.DecodeString(payload.ChallengeSigB64)
			if decErr != nil {
				t.Errorf("decode challenge_sig_b64: %v", decErr)
				http.Error(w, "bad sig", http.StatusBadRequest)
				return
			}
			pubAny, pErr := x509.ParsePKIXPublicKey(wantPubDER)
			if pErr != nil {
				t.Errorf("parse pubkey: %v", pErr)
				return
			}
			challengeDigest := sha256.Sum256([]byte(payload.EnrollTicket + "|" + payload.Code6 + "|" + payload.FPSHA256Hex))
			if !ecdsa.VerifyASN1(pubAny.(*ecdsa.PublicKey), challengeDigest[:], sigBytes) {
				t.Errorf("challenge_sig_b64 ECDSA P-256 verification failed")
				http.Error(w, "invalid sig", http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "tok_enrolled_live_123",
				"refresh_token": "ref_enrolled_live_456",
				"expires_in":    900,
				"edition":       "onprem",
				"ops_enabled":   true,
				"seat_state":    "ready",
				"user": map[string]string{
					"id":        "usr_01",
					"tenant_id": "local",
					"role":      "agent",
					"login":     "agent01",
				},
				"device": map[string]string{
					"id":   "dev_01",
					"kind": "physical",
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	bridge, err := NewBridge(BridgeConfig{
		Signer:     signer,
		HTTPClient: srv.Client(),
		BaseURL:    srv.URL,
	})
	if err != nil {
		t.Fatalf("NewBridge: %v", err)
	}
	defer bridge.Close()

	step1, err := bridge.SignIn(LoginInput{
		TenantCode:        "local",
		Login:             "agent01",
		PasswordOrSSOCode: "secret-pass",
	})
	if err != nil {
		t.Fatalf("SignIn 202: %v", err)
	}
	if step1.Authenticated || !step1.EnrollmentRequired || step1.EnrollTicket != testTicket || step1.ExpiresInSec != 300 {
		t.Fatalf("unexpected 202 SessionView: %+v", step1)
	}

	step2, err := bridge.EnrollWithCode(step1.EnrollTicket, testCode6, "坐席工位-01")
	if err != nil {
		t.Fatalf("EnrollWithCode: %v", err)
	}
	if !step2.Authenticated || step2.User.ID != "usr_01" || step2.DeviceID != "dev_01" || step2.Edition != "onprem" || !step2.OpsEnabled {
		t.Fatalf("unexpected enrolled SessionView: %+v", step2)
	}
	bridge.mu.RLock()
	gotToken := bridge.accessToken
	bridge.mu.RUnlock()
	if gotToken != "tok_enrolled_live_123" {
		t.Fatalf("expected Go-memory access token hydrated, got %q", gotToken)
	}
}

func TestInCallCloseToTrayAndQuitGuard(t *testing.T) {
	signer, err := NewLockedMemKey("physical")
	if err != nil {
		t.Fatalf("NewLockedMemKey: %v", err)
	}
	defer signer.Destroy()

	tray := NewTrayState()
	bridge, err := NewBridge(BridgeConfig{
		Signer: signer,
		Window: tray,
	})
	if err != nil {
		t.Fatalf("NewBridge: %v", err)
	}
	defer bridge.Close()

	bridge.SetCallState(CallStateInCall)
	if !bridge.IsInCall() {
		t.Fatalf("expected IsInCall=true")
	}

	if preventClose := bridge.HandleCloseRequest(); !preventClose {
		t.Fatalf("HandleCloseRequest must prevent window close and hide to tray")
	}
	visible, _, _, trayAlive, wssAlive, phoneAlive := tray.Snapshot()
	if visible || !trayAlive || !wssAlive || !phoneAlive {
		t.Fatalf("expected hidden window with live tray/wss/phone, got visible=%v tray=%v wss=%v phone=%v", visible, trayAlive, wssAlive, phoneAlive)
	}

	// Quit must be blocked during active call and restore the window.
	if quitOK := bridge.RequestQuit(); quitOK {
		t.Fatalf("RequestQuit must be blocked during active call")
	}
	visible, _, _, trayAlive, wssAlive, phoneAlive = tray.Snapshot()
	if !visible || !trayAlive || !wssAlive || !phoneAlive {
		t.Fatalf("expected window restored and call preserved on blocked quit")
	}

	// Once call returns to IDLE, RequestQuit proceeds cleanly.
	bridge.SetCallState(CallStateIdle)
	if quitOK := bridge.RequestQuit(); !quitOK {
		t.Fatalf("RequestQuit should succeed when call is IDLE")
	}
	_, _, _, trayAlive, wssAlive, phoneAlive = tray.Snapshot()
	if trayAlive || wssAlive || phoneAlive {
		t.Fatalf("expected tray/wss/phone terminated after clean quit")
	}
}

func TestEncryptedLockDraftHKDFAndTenantUserIsolation(t *testing.T) {
	signer, err := NewLockedMemKey("physical")
	if err != nil {
		t.Fatalf("NewLockedMemKey: %v", err)
	}
	defer signer.Destroy()

	bridge, err := NewBridge(BridgeConfig{Signer: signer})
	if err != nil {
		t.Fatalf("NewBridge: %v", err)
	}
	defer bridge.Close()

	bridge.mu.Lock()
	bridge.sessionUser = SessionUser{ID: "usr_a", TenantID: "t_alpha"}
	bridge.mu.Unlock()

	const secretDraft = "客户回访草稿：周三上午十点复核"
	if err := bridge.StashLockDraft("brf_01", secretDraft); err != nil {
		t.Fatalf("StashLockDraft: %v", err)
	}

	bridge.mu.RLock()
	sealed := bridge.drafts["brf_01"]
	if sealed == nil || bytes.Contains(sealed.cipherBuf, []byte("回访")) {
		bridge.mu.RUnlock()
		t.Fatalf("draft must be AES-256-GCM sealed without plaintext leakage")
	}
	bridge.mu.RUnlock()

	// Different tenant must not decrypt the draft.
	bridge.mu.Lock()
	bridge.sessionUser.TenantID = "t_beta"
	bridge.mu.Unlock()
	if leaked, err := bridge.PopLockDraft("brf_01"); err != nil || leaked != "" {
		t.Fatalf("expected empty draft across tenant boundary, got %q (err=%v)", leaked, err)
	}

	// Stash again and verify matching tenant+user pops cleanly once.
	bridge.mu.Lock()
	bridge.sessionUser = SessionUser{ID: "usr_a", TenantID: "t_alpha"}
	bridge.mu.Unlock()
	if err := bridge.StashLockDraft("brf_02", secretDraft); err != nil {
		t.Fatalf("StashLockDraft second: %v", err)
	}
	got, err := bridge.PopLockDraft("brf_02")
	if err != nil || got != secretDraft {
		t.Fatalf("PopLockDraft got=%q err=%v, want %q", got, err, secretDraft)
	}
	if again, err := bridge.PopLockDraft("brf_02"); err != nil || again != "" {
		t.Fatalf("expected one-shot draft erase after pop, got %q (err=%v)", again, err)
	}
}
