package seal

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
)

type memDEKStore struct {
	mu   sync.Mutex
	deks map[string][]byte
}

func (m *memDEKStore) EnsureDEKWrap(_ context.Context, tenantID string, candidate []byte) ([]byte, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.deks == nil {
		m.deks = make(map[string][]byte)
	}
	if existing, ok := m.deks[tenantID]; ok && len(existing) > 0 {
		cp := make([]byte, len(existing))
		copy(cp, existing)
		return cp, false, nil
	}
	cp := make([]byte, len(candidate))
	copy(cp, candidate)
	m.deks[tenantID] = cp
	out := make([]byte, len(candidate))
	copy(out, candidate)
	return out, true, nil
}

func TestVaultEnvelopeAADTransplantAndBorrowClear(t *testing.T) {
	ikm := bytes.Repeat([]byte{0x42}, 32)
	v, err := NewVault(ikm, nil)
	if err != nil {
		t.Fatalf("NewVault: %v", err)
	}
	defer v.Close()

	st := &memDEKStore{}
	dekWrapA, err := v.EnsureTenantDEKWrap(context.Background(), st, "tenant-a")
	if err != nil {
		t.Fatalf("EnsureTenantDEKWrap: %v", err)
	}
	if len(dekWrapA) != WrappedDEKSize {
		t.Fatalf("dekWrap len = %d, want %d", len(dekWrapA), WrappedDEKSize)
	}

	// Cross-tenant DEK unwrap must fail.
	if _, err := v.UnwrapDEK("tenant-b", dekWrapA); !errors.Is(err, ErrDecryptFailed) {
		t.Fatalf("cross-tenant UnwrapDEK err = %v, want ErrDecryptFailed", err)
	}

	aadTrunk := CredAAD{
		TenantID:  "tenant-a",
		Kind:      "trunk",
		ManagedBy: "tenant",
		RecordID:  "trk_01",
	}
	secret := []byte("sip-super-secret-password-2026")
	sealed, err := v.SealSecret(dekWrapA, aadTrunk, secret)
	if err != nil {
		t.Fatalf("SealSecret: %v", err)
	}
	if len(sealed) < MinSealedSecretSize {
		t.Fatalf("sealed len = %d, want >= %d", len(sealed), MinSealedSecretSize)
	}

	// BorrowSecret must deliver exact plaintext and zero the buffer on exit.
	var leakedRef []byte
	err = v.BorrowSecret(dekWrapA, aadTrunk, sealed, func(plain []byte) error {
		if !bytes.Equal(plain, secret) {
			t.Fatalf("borrowed plaintext mismatch: got %q want %q", plain, secret)
		}
		leakedRef = plain
		return nil
	})
	if err != nil {
		t.Fatalf("BorrowSecret: %v", err)
	}
	for i, b := range leakedRef {
		if b != 0 {
			t.Fatalf("BorrowSecret failed to clear byte %d (got 0x%02x)", i, b)
		}
	}

	// Cross-table/kind transplant: trunk ciphertext copied into provider_creds(chat) must fail.
	aadCred := CredAAD{TenantID: "tenant-a", Kind: "cred:chat", ManagedBy: "tenant", RecordID: "trk_01"}
	if err := v.BorrowSecret(dekWrapA, aadCred, sealed, func([]byte) error { return nil }); !errors.Is(err, ErrDecryptFailed) {
		t.Fatalf("cross-kind transplant err = %v, want ErrDecryptFailed", err)
	}

	// Cross-owner transplant: tenant -> ops must fail.
	aadOps := CredAAD{TenantID: "tenant-a", Kind: "trunk", ManagedBy: "ops", RecordID: "trk_01"}
	if err := v.BorrowSecret(dekWrapA, aadOps, sealed, func([]byte) error { return nil }); !errors.Is(err, ErrDecryptFailed) {
		t.Fatalf("cross-managed_by transplant err = %v, want ErrDecryptFailed", err)
	}

	// Cross-record transplant: trk_01 -> trk_02 must fail.
	aadOtherRec := CredAAD{TenantID: "tenant-a", Kind: "trunk", ManagedBy: "tenant", RecordID: "trk_02"}
	if err := v.BorrowSecret(dekWrapA, aadOtherRec, sealed, func([]byte) error { return nil }); !errors.Is(err, ErrDecryptFailed) {
		t.Fatalf("cross-record transplant err = %v, want ErrDecryptFailed", err)
	}

	// Pipe delimiter injection in AAD segment must be rejected.
	badAAD := CredAAD{TenantID: "tenant-a|evil", Kind: "trunk", ManagedBy: "tenant", RecordID: "trk_01"}
	if _, err := v.SealSecret(dekWrapA, badAAD, secret); !errors.Is(err, ErrInvalidAADSegment) {
		t.Fatalf("pipe AAD err = %v, want ErrInvalidAADSegment", err)
	}
}

func TestEnsureTenantDEKWrapConcurrentCAS(t *testing.T) {
	v, err := NewVault(bytes.Repeat([]byte{0x11}, 32), nil)
	if err != nil {
		t.Fatalf("NewVault: %v", err)
	}
	defer v.Close()

	st := &memDEKStore{}
	const workers = 16
	results := make([][]byte, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		idx := i
		go func() {
			defer wg.Done()
			results[idx], errs[idx] = v.EnsureTenantDEKWrap(context.Background(), st, "t-race")
		}()
	}
	wg.Wait()

	for i := 0; i < workers; i++ {
		if errs[i] != nil {
			t.Fatalf("worker %d err: %v", i, errs[i])
		}
		if !bytes.Equal(results[i], results[0]) {
			t.Fatalf("worker %d got divergent dek_wrap", i)
		}
	}
}

func TestVaultLoadAndKeyRotation(t *testing.T) {
	oldRaw := make([]byte, 32)
	newRaw := make([]byte, 32)
	_, _ = rand.Read(oldRaw)
	_, _ = rand.Read(newRaw)

	t.Setenv("VOX_SEAL_KEY", hex.EncodeToString(oldRaw))
	t.Setenv("VOX_SEAL_KEY_PREV", "")
	vOld, err := LoadVault("")
	if err != nil {
		t.Fatalf("LoadVault old: %v", err)
	}
	defer vOld.Close()

	st := &memDEKStore{}
	dekWrap, err := vOld.EnsureTenantDEKWrap(context.Background(), st, "t-rot")
	if err != nil {
		t.Fatalf("EnsureTenantDEKWrap: %v", err)
	}
	aad := CredAAD{TenantID: "t-rot", Kind: "cred:chat", ManagedBy: "ops", RecordID: "prc_1"}
	sealed, err := vOld.SealSecret(dekWrap, aad, []byte("sk-live-rotate-1234"))
	if err != nil {
		t.Fatalf("SealSecret: %v", err)
	}

	// Rotate: new key in VOX_SEAL_KEY (base64), old key in VOX_SEAL_KEY_PREV (hex).
	t.Setenv("VOX_SEAL_KEY", base64.StdEncoding.EncodeToString(newRaw))
	t.Setenv("VOX_SEAL_KEY_PREV", hex.EncodeToString(oldRaw))
	vRot, err := LoadVault("")
	if err != nil {
		t.Fatalf("LoadVault rotated: %v", err)
	}
	defer vRot.Close()

	// Decryption via prevKEK must succeed.
	if err := vRot.BorrowSecret(dekWrap, aad, sealed, func(plain []byte) error {
		if string(plain) != "sk-live-rotate-1234" {
			t.Fatalf("unexpected rotated plaintext %q", plain)
		}
		return nil
	}); err != nil {
		t.Fatalf("BorrowSecret via prevKEK: %v", err)
	}

	// RewrapDEK promotes dekWrap to the new primary KEK.
	rewrapped, changed, err := vRot.RewrapDEK("t-rot", dekWrap)
	if err != nil || !changed {
		t.Fatalf("RewrapDEK: changed=%v err=%v", changed, err)
	}
	// Verify new primary-only vault can decrypt using rewrapped DEK.
	t.Setenv("VOX_SEAL_KEY_PREV", "")
	vNewOnly, err := LoadVault("")
	if err != nil {
		t.Fatalf("LoadVault new-only: %v", err)
	}
	defer vNewOnly.Close()
	if err := vNewOnly.BorrowSecret(rewrapped, aad, sealed, func(plain []byte) error {
		if string(plain) != "sk-live-rotate-1234" {
			t.Fatalf("unexpected rewrapped plaintext %q", plain)
		}
		return nil
	}); err != nil {
		t.Fatalf("BorrowSecret after rewrap: %v", err)
	}
}

func TestLoadVaultSecretFilePermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix mode test")
	}
	t.Setenv("VOX_SEAL_KEY", "")
	t.Setenv("VOX_SEAL_KEY_PREV", "")

	dir := t.TempDir()
	keyHex := hex.EncodeToString(bytes.Repeat([]byte{0x7a}, 32))

	badPath := filepath.Join(dir, "bad_seal")
	if err := os.WriteFile(badPath, []byte(keyHex), 0o644); err != nil {
		t.Fatalf("write bad_seal: %v", err)
	}
	if _, err := LoadVault(badPath); !errors.Is(err, ErrVaultKeyMissing) {
		t.Fatalf("expected 0644 file rejection, got %v", err)
	}

	goodPath := filepath.Join(dir, "good_seal")
	if err := os.WriteFile(goodPath, []byte(keyHex), 0o600); err != nil {
		t.Fatalf("write good_seal: %v", err)
	}
	v, err := LoadVault(goodPath)
	if err != nil {
		t.Fatalf("LoadVault 0600 file: %v", err)
	}
	v.Close()
}

func TestSecretHintExtraCfgAndOriginChecks(t *testing.T) {
	if got := SecretHint("short"); got != "••••••••" {
		t.Fatalf("SecretHint(<8) = %q", got)
	}
	if got := SecretHint("12345678"); got != "••••78" {
		t.Fatalf("SecretHint(8) = %q", got)
	}
	if got := SecretHint("sk-prod-12345678"); got != "••••5678" {
		t.Fatalf("SecretHint(16) = %q", got)
	}

	if err := ValidateExtraCfg([]byte(`{"temperature":0.2,"nested":{"timeout_ms":3000}}`)); err != nil {
		t.Fatalf("valid extra_cfg rejected: %v", err)
	}
	for _, bad := range []string{
		`{"api_key":"sk-123"}`,
		`{"nested":{"clientSecret":"abc"}}`,
		`{"headers":{"Authorization":"Bearer x"}}`,
		`{"auth":{"accessToken":"t"}}`,
		`{"sip":{"password":"p"}}`,
		`["not-an-object"]`,
	} {
		if err := ValidateExtraCfg([]byte(bad)); err == nil {
			t.Fatalf("expected ValidateExtraCfg error for %s", bad)
		}
	}

	if EndpointOriginChanged("https://api.example.com/v1", "https://api.example.com:443/v2", "Authorization", "authorization") {
		t.Fatalf("same origin with default port should not trigger host change")
	}
	if !EndpointOriginChanged("https://api.example.com/v1", "https://evil.example.com/v1", "Authorization", "Authorization") {
		t.Fatalf("host change must be detected")
	}
	if !EndpointOriginChanged("https://api.example.com/v1", "https://api.example.com/v1", "Authorization", "X-Custom-Key") {
		t.Fatalf("auth header change must be detected")
	}
	if SIPTargetChanged("10.0.0.5", 0, "10.0.0.5", 5060) {
		t.Fatalf("default SIP port 5060 should match 0")
	}
	if !SIPTargetChanged("10.0.0.5", 5060, "10.0.0.6", 5060) {
		t.Fatalf("SIP host change must be detected")
	}
}
