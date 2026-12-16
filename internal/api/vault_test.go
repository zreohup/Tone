package api

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"vox/internal/store"
)

func TestWave9MetaProvidersAndPublicCA(t *testing.T) {
	caPEM := []byte("-----BEGIN CERTIFICATE-----\nMIIBTEST\n-----END CERTIFICATE-----\n")
	p, err := NewPortal(Config{
		Edition:       EditionOnPrem,
		TLSCertSHA256: "abcdef0123456789",
		CACertPEM:     caPEM,
	})
	if err != nil {
		t.Fatalf("NewPortal: %v", err)
	}

	// 1. /api/v1/meta returns authoritative edition, ops_enabled, tls_cert_sha256, server_unix_ms.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/meta", nil)
	rr := httptest.NewRecorder()
	p.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("meta status=%d want 200", rr.Code)
	}
	var meta map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &meta); err != nil {
		t.Fatalf("unmarshal meta: %v", err)
	}
	if meta["edition"] != EditionOnPrem {
		t.Fatalf("edition=%v want %q", meta["edition"], EditionOnPrem)
	}
	if meta["ops_enabled"] != false {
		t.Fatalf("ops_enabled=%v want false", meta["ops_enabled"])
	}
	if meta["tls_cert_sha256"] != "abcdef0123456789" {
		t.Fatalf("tls_cert_sha256=%v", meta["tls_cert_sha256"])
	}
	if ms, ok := meta["server_unix_ms"].(float64); !ok || ms <= 0 {
		t.Fatalf("server_unix_ms=%v invalid", meta["server_unix_ms"])
	}

	// 2. /api/v1/auth/providers returns oidc_enabled=false when unconfigured.
	reqProv := httptest.NewRequest(http.MethodGet, "/api/v1/auth/providers", nil)
	rrProv := httptest.NewRecorder()
	p.Handler().ServeHTTP(rrProv, reqProv)
	if rrProv.Code != http.StatusOK {
		t.Fatalf("providers status=%d want 200", rrProv.Code)
	}
	var prov map[string]any
	if err := json.Unmarshal(rrProv.Body.Bytes(), &prov); err != nil {
		t.Fatalf("unmarshal providers: %v", err)
	}
	if prov["oidc_enabled"] != false {
		t.Fatalf("oidc_enabled=%v want false", prov["oidc_enabled"])
	}

	// 3. /api/v1/public/ca.crt serves CA PEM.
	reqCA := httptest.NewRequest(http.MethodGet, "/api/v1/public/ca.crt", nil)
	rrCA := httptest.NewRecorder()
	p.Handler().ServeHTTP(rrCA, reqCA)
	if rrCA.Code != http.StatusOK {
		t.Fatalf("ca.crt status=%d want 200", rrCA.Code)
	}
	if !strings.Contains(rrCA.Header().Get("Content-Type"), "x-x509-ca-cert") {
		t.Fatalf("unexpected ca content-type=%q", rrCA.Header().Get("Content-Type"))
	}
	if !bytes.Equal(rrCA.Body.Bytes(), caPEM) {
		t.Fatalf("ca pem mismatch")
	}
}

func TestWave9VoicePreviewWAV(t *testing.T) {
	wav := synthesizePreviewWAV("local", "vc_demo")
	if len(wav) < 44 || string(wav[:4]) != "RIFF" || string(wav[8:12]) != "WAVE" {
		t.Fatalf("invalid synthesized WAV header: len=%d", len(wav))
	}
}

func TestWave9RedactOpsAssetsForTenant(t *testing.T) {
	opsCred := store.ProviderCred{
		ID:         "prc_ops_1",
		Name:       "平台默认模型",
		BaseURL:    "https://secret.internal/v1",
		ModelName:  "qwen4",
		AuthHeader: "X-API-Key",
		SecretHint: "••••1234",
		ManagedBy:  "ops",
	}
	redCred := redactOpsCredForTenant(opsCred)
	if redCred.BaseURL != "" || redCred.SecretHint != "" || redCred.AuthHeader != "" || redCred.ModelName != "" {
		t.Fatalf("ops cred leaked fields to tenant view: %+v", redCred)
	}
	if redCred.Name != opsCred.Name || redCred.ManagedBy != "ops" {
		t.Fatalf("ops cred lost display metadata: %+v", redCred)
	}

	opsTrunk := store.Trunk{
		ID:         "trk_ops_1",
		Name:       "平台外线池",
		Host:       "10.0.0.5",
		Port:       5060,
		AuthUser:   "gw_ops_1234",
		SecretHint: "••••9999",
		ManagedBy:  "ops",
	}
	redTrunk := redactOpsTrunkForTenant(opsTrunk)
	if redTrunk.Host != "" || redTrunk.Port != 0 || redTrunk.AuthUser != "" || redTrunk.SecretHint != "" {
		t.Fatalf("ops trunk leaked fields to tenant view: %+v", redTrunk)
	}
}

func TestWave9BurnBootstrapFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bootstrap.token")
	if err := os.WriteFile(path, []byte("secret-setup-code-64hex"), 0o600); err != nil {
		t.Fatalf("write bootstrap file: %v", err)
	}
	if err := burnBootstrapFile(path); err != nil {
		t.Fatalf("burnBootstrapFile: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("expected bootstrap file removed, got err=%v", err)
	}
	if err := burnBootstrapFile(path); err != nil {
		t.Fatalf("idempotent burnBootstrapFile: %v", err)
	}
}

func TestWave9EnrollByCodeInvalidTicket(t *testing.T) {
	p, err := NewPortal(Config{Edition: EditionOnPrem})
	if err != nil {
		t.Fatalf("NewPortal: %v", err)
	}
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	pubDER, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		t.Fatalf("MarshalPKIXPublicKey: %v", err)
	}
	sum := sha256.Sum256(pubDER)
	body, _ := json.Marshal(map[string]any{
		"enroll_ticket":   "et_nonexistent",
		"code6":           "123456",
		"pub_der_b64":     base64.StdEncoding.EncodeToString(pubDER),
		"fp_sha256_hex":   hex.EncodeToString(sum[:]),
		"challenge_sig_b64": "AAAA",
	})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/devices/enroll-by-code", bytes.NewReader(body))
	rr := httptest.NewRecorder()
	p.Handler().ServeHTTP(rr, req)
	// Without PG store, returns 500; verify route is registered (not 404).
	if rr.Code == http.StatusNotFound {
		t.Fatalf("enroll-by-code route not registered")
	}
}

func TestWave9ActivationCodeBruteForceLockout(t *testing.T) {
	p, err := NewPortal(Config{Edition: EditionOnPrem})
	if err != nil {
		t.Fatalf("NewPortal: %v", err)
	}
	ctx := httptest.NewRequest(http.MethodPost, "/", nil).Context()
	tid := "t_brute"
	realCode := "842917"
	if err := p.kv.Set(ctx, "vox:actcode_active:"+tid, realCode+":u_admin", 600_000_000_000); err != nil {
		t.Fatalf("set active code: %v", err)
	}
	if err := p.kv.Set(ctx, "vox:actcode:"+tid+":"+realCode, "u_admin", 600_000_000_000); err != nil {
		t.Fatalf("set legacy code: %v", err)
	}

	// 5 distinct wrong guesses must burn the real active code and lock out.
	wrongGuesses := []string{"000001", "000002", "000003", "000004", "000005"}
	for i, guess := range wrongGuesses {
		_, locked, ok := p.verifyTenantActivationCode(ctx, tid, guess)
		if ok {
			t.Fatalf("wrong guess %q unexpectedly succeeded", guess)
		}
		if i < 4 && locked {
			t.Fatalf("guess %d locked too early", i+1)
		}
		if i == 4 && !locked {
			t.Fatalf("5th distinct wrong guess did not trigger enroll_code_locked")
		}
	}

	// Subsequent submission of the real code must be rejected as locked and active keys must be gone.
	if _, locked, ok := p.verifyTenantActivationCode(ctx, tid, realCode); ok || !locked {
		t.Fatalf("real code after 5 wrong guesses: ok=%v locked=%v, want ok=false locked=true", ok, locked)
	}
	if _, exists, _ := p.kv.Get(ctx, "vox:actcode_active:"+tid); exists {
		t.Fatalf("active activation code was not burned on lockout")
	}
	if _, exists, _ := p.kv.Get(ctx, "vox:actcode:"+tid+":"+realCode); exists {
		t.Fatalf("legacy activation code key was not burned on lockout")
	}
}
