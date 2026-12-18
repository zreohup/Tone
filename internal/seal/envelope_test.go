package seal

import (
	"bytes"
	"context"
	"crypto/ed25519"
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

	t.Setenv("TONE_SEAL_KEY", hex.EncodeToString(oldRaw))
	t.Setenv("TONE_SEAL_KEY_PREV", "")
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

	// Rotate: new key in TONE_SEAL_KEY (base64), old key in TONE_SEAL_KEY_PREV (hex).
	t.Setenv("TONE_SEAL_KEY", base64.StdEncoding.EncodeToString(newRaw))
	t.Setenv("TONE_SEAL_KEY_PREV", hex.EncodeToString(oldRaw))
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
	t.Setenv("TONE_SEAL_KEY_PREV", "")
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
	t.Setenv("TONE_SEAL_KEY", "")
	t.Setenv("TONE_SEAL_KEY_PREV", "")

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

func TestEnsureOrLoadVaultCreatesAndReloads0600(t *testing.T) {
	t.Setenv("TONE_SEAL_KEY", "")
	t.Setenv("TONE_SEAL_KEY_PREV", "")
	t.Setenv("TONE_SEAL_KEY_FILE", "")

	secretDir := filepath.Join(t.TempDir(), "secrets")
	secretPath := filepath.Join(secretDir, "seal_secret")

	v1, err := EnsureOrLoadVault(secretPath)
	if err != nil {
		t.Fatalf("EnsureOrLoadVault create: %v", err)
	}
	defer v1.Close()

	if runtime.GOOS != "windows" {
		dirInfo, err := os.Stat(secretDir)
		if err != nil {
			t.Fatalf("stat secretDir: %v", err)
		}
		if perm := dirInfo.Mode().Perm(); perm != 0o700 {
			t.Fatalf("secretDir perm = %04o, want 0700", perm)
		}
		fileInfo, err := os.Stat(secretPath)
		if err != nil {
			t.Fatalf("stat secretPath: %v", err)
		}
		if perm := fileInfo.Mode().Perm(); perm != 0o600 {
			t.Fatalf("secretPath perm = %04o, want 0600", perm)
		}
	}

	st := &memDEKStore{}
	dekWrap, err := v1.EnsureTenantDEKWrap(context.Background(), st, "local")
	if err != nil {
		t.Fatalf("EnsureTenantDEKWrap: %v", err)
	}
	aad := CredAAD{TenantID: "local", Kind: "cred:chat", ManagedBy: "tenant", RecordID: "c1"}
	sealed, err := v1.SealSecret(dekWrap, aad, []byte("persisted-secret-value"))
	if err != nil {
		t.Fatalf("SealSecret: %v", err)
	}

	totp1, err := v1.DeriveSubkey(PurposeTOTPAES256, 32)
	if err != nil {
		t.Fatalf("DeriveSubkey totp v1: %v", err)
	}
	jwt1, err := v1.DeriveSubkey(PurposeJWTEd25519, 32)
	if err != nil {
		t.Fatalf("DeriveSubkey jwt v1: %v", err)
	}
	lic1, err := v1.DeriveSubkey(PurposeLicEd25519, 32)
	if err != nil {
		t.Fatalf("DeriveSubkey lic v1: %v", err)
	}

	// Reload from the same file path (simulating process restart).
	v2, err := EnsureOrLoadVault(secretPath)
	if err != nil {
		t.Fatalf("EnsureOrLoadVault reload: %v", err)
	}
	defer v2.Close()

	if err := v2.BorrowSecret(dekWrap, aad, sealed, func(plain []byte) error {
		if string(plain) != "persisted-secret-value" {
			t.Fatalf("reloaded plaintext = %q", plain)
		}
		return nil
	}); err != nil {
		t.Fatalf("BorrowSecret after reload: %v", err)
	}

	totp2, err := v2.DeriveSubkey(PurposeTOTPAES256, 32)
	if err != nil || !bytes.Equal(totp1, totp2) {
		t.Fatalf("totp subkey not deterministic across reload: err=%v", err)
	}
	jwt2, err := v2.DeriveSubkey(PurposeJWTEd25519, 32)
	if err != nil || !bytes.Equal(jwt1, jwt2) {
		t.Fatalf("jwt subkey not deterministic across reload: err=%v", err)
	}
	lic2, err := v2.DeriveSubkey(PurposeLicEd25519, 32)
	if err != nil || !bytes.Equal(lic1, lic2) {
		t.Fatalf("lic subkey not deterministic across reload: err=%v", err)
	}

	// Verify TONE_SEAL_KEY_FILE fallback when secretFilePath is empty.
	t.Setenv("TONE_SEAL_KEY_FILE", secretPath)
	v3, err := EnsureOrLoadVault("")
	if err != nil {
		t.Fatalf("EnsureOrLoadVault via TONE_SEAL_KEY_FILE: %v", err)
	}
	defer v3.Close()
	totp3, err := v3.DeriveSubkey(PurposeTOTPAES256, 32)
	if err != nil || !bytes.Equal(totp1, totp3) {
		t.Fatalf("TONE_SEAL_KEY_FILE reload subkey mismatch: err=%v", err)
	}
}

func TestEnsureOrLoadVaultPriorityAndReadOnlyDirError(t *testing.T) {
	t.Setenv("TONE_SEAL_KEY_PREV", "")
	t.Setenv("TONE_SEAL_KEY_FILE", "")

	// Priority 1: TONE_SEAL_KEY overrides file path.
	filePath := filepath.Join(t.TempDir(), "file_secret")
	t.Setenv("TONE_SEAL_KEY", "")
	vFile, err := EnsureOrLoadVault(filePath)
	if err != nil {
		t.Fatalf("EnsureOrLoadVault file: %v", err)
	}
	fileSub, err := vFile.DeriveSubkey(PurposeTOTPAES256, 32)
	if err != nil {
		t.Fatalf("DeriveSubkey file: %v", err)
	}
	vFile.Close()

	envKeyHex := hex.EncodeToString(bytes.Repeat([]byte{0x99}, 32))
	t.Setenv("TONE_SEAL_KEY", envKeyHex)
	vEnv, err := EnsureOrLoadVault(filePath)
	if err != nil {
		t.Fatalf("EnsureOrLoadVault env override: %v", err)
	}
	envSub, err := vEnv.DeriveSubkey(PurposeTOTPAES256, 32)
	if err != nil {
		t.Fatalf("DeriveSubkey env: %v", err)
	}
	vEnv.Close()
	if bytes.Equal(fileSub, envSub) {
		t.Fatalf("TONE_SEAL_KEY did not take priority over file")
	}

	// Read-only directory must fail cleanly and never fall back to an ephemeral key.
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("read-only directory permission test requires non-root unix")
	}
	t.Setenv("TONE_SEAL_KEY", "")
	roDir := filepath.Join(t.TempDir(), "ro")
	if err := os.Mkdir(roDir, 0o700); err != nil {
		t.Fatalf("mkdir ro: %v", err)
	}
	if err := os.Chmod(roDir, 0o500); err != nil {
		t.Fatalf("chmod ro: %v", err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(roDir, 0o700)
	})

	if _, err := EnsureOrLoadVault(filepath.Join(roDir, "seal_secret")); !errors.Is(err, ErrVaultKeyMissing) {
		t.Fatalf("expected ErrVaultKeyMissing for read-only dir, got %v", err)
	}
	if _, err := EnsureOrLoadVault(filepath.Join(roDir, "nested", "seal_secret")); !errors.Is(err, ErrVaultKeyMissing) {
		t.Fatalf("expected ErrVaultKeyMissing for read-only parent dir, got %v", err)
	}
}

func TestVaultDeriveSubkeyIsolationAndValidation(t *testing.T) {
	ikm := bytes.Repeat([]byte{0x5a}, 32)
	v1, err := NewVault(ikm, nil)
	if err != nil {
		t.Fatalf("NewVault v1: %v", err)
	}
	v2, err := NewVault(ikm, nil)
	if err != nil {
		t.Fatalf("NewVault v2: %v", err)
	}
	defer v2.Close()

	totp, err := v1.DeriveSubkey(PurposeTOTPAES256, 32)
	if err != nil {
		t.Fatalf("DeriveSubkey totp: %v", err)
	}
	jwtSeed, err := v1.DeriveSubkey(PurposeJWTEd25519, 32)
	if err != nil {
		t.Fatalf("DeriveSubkey jwt: %v", err)
	}
	licSeed, err := v1.DeriveSubkey(PurposeLicEd25519, 32)
	if err != nil {
		t.Fatalf("DeriveSubkey lic: %v", err)
	}
	if len(totp) != 32 || len(jwtSeed) != 32 || len(licSeed) != 32 {
		t.Fatalf("unexpected subkey lengths: %d %d %d", len(totp), len(jwtSeed), len(licSeed))
	}
	if bytes.Equal(totp, jwtSeed) || bytes.Equal(totp, licSeed) || bytes.Equal(jwtSeed, licSeed) {
		t.Fatalf("domain-separated subkeys must be distinct")
	}
	if bytes.Equal(totp, v1.kek[:]) || bytes.Equal(jwtSeed, v1.kek[:]) || bytes.Equal(licSeed, v1.kek[:]) {
		t.Fatalf("subkey must never equal raw KEK")
	}
	if bytes.Equal(totp, ikm) || bytes.Equal(jwtSeed, ikm) || bytes.Equal(licSeed, ikm) {
		t.Fatalf("subkey must never equal raw IKM")
	}

	jwtPriv1 := ed25519.NewKeyFromSeed(jwtSeed)
	jwtSeed2, err := v2.DeriveSubkey(PurposeJWTEd25519, 32)
	if err != nil {
		t.Fatalf("DeriveSubkey jwt v2: %v", err)
	}
	jwtPriv2 := ed25519.NewKeyFromSeed(jwtSeed2)
	if !bytes.Equal(jwtPriv1, jwtPriv2) {
		t.Fatalf("derived Ed25519 JWT key not deterministic across instances")
	}

	if _, err := v1.DeriveSubkey("", 32); err == nil {
		t.Fatalf("expected error for empty purpose")
	}
	if _, err := v1.DeriveSubkey("   ", 32); err == nil {
		t.Fatalf("expected error for whitespace purpose")
	}
	if _, err := v1.DeriveSubkey(PurposeTOTPAES256, 0); err == nil {
		t.Fatalf("expected error for zero length")
	}
	if _, err := v1.DeriveSubkey(PurposeTOTPAES256, 255*32+1); err == nil {
		t.Fatalf("expected error for oversized length")
	}

	v1.Close()
	if _, err := v1.DeriveSubkey(PurposeTOTPAES256, 32); !errors.Is(err, ErrVaultKeyMissing) {
		t.Fatalf("expected ErrVaultKeyMissing after Close, got %v", err)
	}
	var nilVault *Vault
	if _, err := nilVault.DeriveSubkey(PurposeTOTPAES256, 32); !errors.Is(err, ErrVaultKeyMissing) {
		t.Fatalf("expected ErrVaultKeyMissing for nil vault, got %v", err)
	}
}

func TestEnsureOrLoadVaultRewrapDEKWithPrev(t *testing.T) {
	t.Setenv("TONE_SEAL_KEY", "")
	t.Setenv("TONE_SEAL_KEY_PREV", "")
	t.Setenv("TONE_SEAL_KEY_FILE", "")

	dir := t.TempDir()
	oldPath := filepath.Join(dir, "old_secret")
	newPath := filepath.Join(dir, "new_secret")

	vOld, err := EnsureOrLoadVault(oldPath)
	if err != nil {
		t.Fatalf("EnsureOrLoadVault old: %v", err)
	}
	st := &memDEKStore{}
	oldWrap, err := vOld.EnsureTenantDEKWrap(context.Background(), st, "t-file-rot")
	if err != nil {
		t.Fatalf("EnsureTenantDEKWrap: %v", err)
	}
	aad := CredAAD{TenantID: "t-file-rot", Kind: "trunk", ManagedBy: "ops", RecordID: "trk_rot"}
	sealed, err := vOld.SealSecret(oldWrap, aad, []byte("sip-file-rot-secret"))
	if err != nil {
		t.Fatalf("SealSecret: %v", err)
	}
	vOld.Close()

	oldHexBytes, err := os.ReadFile(oldPath)
	if err != nil {
		t.Fatalf("read old_secret: %v", err)
	}
	t.Setenv("TONE_SEAL_KEY_PREV", string(bytes.TrimSpace(oldHexBytes)))

	vRot, err := EnsureOrLoadVault(newPath)
	if err != nil {
		t.Fatalf("EnsureOrLoadVault new with prev: %v", err)
	}
	defer vRot.Close()

	rewrapped, changed, err := vRot.RewrapDEK("t-file-rot", oldWrap)
	if err != nil || !changed {
		t.Fatalf("RewrapDEK: changed=%v err=%v", changed, err)
	}
	sameWrap, changedAgain, err := vRot.RewrapDEK("t-file-rot", rewrapped)
	if err != nil || changedAgain || !bytes.Equal(sameWrap, rewrapped) {
		t.Fatalf("second RewrapDEK: changed=%v err=%v", changedAgain, err)
	}

	t.Setenv("TONE_SEAL_KEY_PREV", "")
	vNewOnly, err := EnsureOrLoadVault(newPath)
	if err != nil {
		t.Fatalf("EnsureOrLoadVault new only: %v", err)
	}
	defer vNewOnly.Close()

	if err := vNewOnly.BorrowSecret(rewrapped, aad, sealed, func(plain []byte) error {
		if string(plain) != "sip-file-rot-secret" {
			t.Fatalf("unexpected plaintext %q", plain)
		}
		return nil
	}); err != nil {
		t.Fatalf("BorrowSecret rewrapped: %v", err)
	}
	if err := vNewOnly.BorrowSecret(oldWrap, aad, sealed, func([]byte) error { return nil }); !errors.Is(err, ErrDecryptFailed) {
		t.Fatalf("old wrap should fail without TONE_SEAL_KEY_PREV, got %v", err)
	}
}
