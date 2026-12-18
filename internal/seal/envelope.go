package seal

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"golang.org/x/crypto/hkdf"
)

const (
	KEKSaltV1             = "tone-kek-salt-v1"
	KEKInfoV1             = "tone:envelope:kek:v1"
	SubkeySaltV1          = "tone-subkey-salt-v1"
	PurposeTOTPAES256     = "tone:subkey:totp-aes256:v1"
	PurposeJWTEd25519     = "tone:subkey:jwt-ed25519:v1"
	PurposeLicEd25519     = "tone:subkey:license-ed25519:v1"
	DEKAADPrefixV1        = "tone:dek:v1|"
	DefaultSealSecretPath = "/var/lib/tone/secrets/seal_secret"

	// WrappedDEKSize is 2B version (0x00,0x01) + 12B GCM nonce + 32B DEK + 16B GCM tag.
	WrappedDEKSize = 62
	// MinSealedSecretSize is 1B version (0x01) + 12B GCM nonce + 0B min payload + 16B GCM tag.
	MinSealedSecretSize = 29

	dekFrameVerHi = byte(0x00)
	dekFrameVerLo = byte(0x01)
	secFrameVer   = byte(0x01)
	gcmNonceSize  = 12
)

var (
	ErrVaultKeyMissing   = errors.New("seal: master seal key is not configured")
	ErrInvalidAADSegment = errors.New("seal: invalid aad segment")
	ErrInvalidWrappedDEK = errors.New("seal: invalid wrapped dek frame")
	ErrInvalidCiphertext = errors.New("seal: invalid sealed secret ciphertext")
	ErrDecryptFailed     = errors.New("seal: authenticated decryption failed")
	ErrSensitiveExtraKey = errors.New("seal: extra_cfg contains forbidden secret key")
)

// DEKStore persists per-tenant wrapped DEKs using race-safe compare-and-set.
type DEKStore interface {
	EnsureDEKWrap(ctx context.Context, tenantID string, candidate []byte) (effective []byte, created bool, err error)
}

// CredAAD binds a Tier-2 ciphertext to a single tenant, credential kind, owner scope, and record ID.
type CredAAD struct {
	TenantID  string
	Kind      string
	ManagedBy string
	RecordID  string
}

// Format validates all AAD segments (non-empty, no '|' delimiter) and returns "tenant_id|kind|managed_by|record_id".
func (a CredAAD) Format() ([]byte, error) {
	if err := validateAADSegment("tenant_id", a.TenantID); err != nil {
		return nil, err
	}
	if err := validateAADSegment("kind", a.Kind); err != nil {
		return nil, err
	}
	if err := validateAADSegment("managed_by", a.ManagedBy); err != nil {
		return nil, err
	}
	if err := validateAADSegment("record_id", a.RecordID); err != nil {
		return nil, err
	}
	return []byte(a.TenantID + "|" + a.Kind + "|" + a.ManagedBy + "|" + a.RecordID), nil
}

func validateAADSegment(name, val string) error {
	if val == "" || strings.TrimSpace(val) != val || strings.ContainsRune(val, '|') {
		return fmt.Errorf("%w: %s", ErrInvalidAADSegment, name)
	}
	return nil
}

// Vault implements two-tier envelope encryption (HKDF-SHA256 KEK -> 62B wrapped DEK -> AES-256-GCM secrets).
type Vault struct {
	kek     [32]byte
	prevKEK [32]byte
	hasPrev bool
}

// LoadVault reads raw key entropy from TONE_SEAL_KEY (or a 0400/0600 file at secretFilePath / TONE_SEAL_KEY_FILE)
// plus optional TONE_SEAL_KEY_PREV for smooth key rotation, derives 32B KEK(s), and zeroes raw IKM.
func LoadVault(secretFilePath string) (*Vault, error) {
	var primaryIKM []byte
	var err error
	if envKey := strings.TrimSpace(os.Getenv("TONE_SEAL_KEY")); envKey != "" {
		primaryIKM, err = decodeKeyMaterial([]byte(envKey))
		if err != nil {
			return nil, fmt.Errorf("seal: decode TONE_SEAL_KEY: %w", err)
		}
	} else {
		path := resolveSecretFilePath(secretFilePath)
		primaryIKM, err = readSecretFile(path)
		if err != nil {
			return nil, err
		}
	}
	defer func() {
		clear(primaryIKM)
		runtime.KeepAlive(primaryIKM)
	}()

	prevIKM, err := loadPrevIKM()
	if err != nil {
		return nil, err
	}
	if len(prevIKM) > 0 {
		defer func() {
			clear(prevIKM)
			runtime.KeepAlive(prevIKM)
		}()
	}

	return NewVault(primaryIKM, prevIKM)
}

// EnsureOrLoadVault loads the master vault from TONE_SEAL_KEY or secretFilePath (falling back to
// TONE_SEAL_KEY_FILE then DefaultSealSecretPath). If no env key is set and the secret file does not
// exist, it creates parent directories (0700), generates 32 cryptographic random bytes, persists them
// atomically with 0600 permissions, and loads the vault. It never falls back to an ephemeral key.
func EnsureOrLoadVault(secretFilePath string) (*Vault, error) {
	if envKey := strings.TrimSpace(os.Getenv("TONE_SEAL_KEY")); envKey != "" {
		return LoadVault(secretFilePath)
	}

	path := resolveSecretFilePath(secretFilePath)
	if _, err := os.Stat(path); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: stat %s: %v", ErrVaultKeyMissing, path, err)
		}
		if err := createSecretFileAtomic(path); err != nil {
			return nil, err
		}
	}

	primaryIKM, err := readSecretFile(path)
	if err != nil {
		return nil, err
	}
	defer func() {
		clear(primaryIKM)
		runtime.KeepAlive(primaryIKM)
	}()

	prevIKM, err := loadPrevIKM()
	if err != nil {
		return nil, err
	}
	if len(prevIKM) > 0 {
		defer func() {
			clear(prevIKM)
			runtime.KeepAlive(prevIKM)
		}()
	}

	return NewVault(primaryIKM, prevIKM)
}

func resolveSecretFilePath(secretFilePath string) string {
	if path := strings.TrimSpace(secretFilePath); path != "" {
		return path
	}
	if envPath := strings.TrimSpace(os.Getenv("TONE_SEAL_KEY_FILE")); envPath != "" {
		return envPath
	}
	return DefaultSealSecretPath
}

func loadPrevIKM() ([]byte, error) {
	prevEnv := strings.TrimSpace(os.Getenv("TONE_SEAL_KEY_PREV"))
	if prevEnv == "" {
		return nil, nil
	}
	prevIKM, err := decodeKeyMaterial([]byte(prevEnv))
	if err != nil {
		return nil, fmt.Errorf("seal: decode TONE_SEAL_KEY_PREV: %w", err)
	}
	return prevIKM, nil
}

func createSecretFileAtomic(path string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("%w: create secret dir %s: %v", ErrVaultKeyMissing, dir, err)
	}

	raw := make([]byte, 32)
	defer func() {
		clear(raw)
		runtime.KeepAlive(raw)
	}()
	if _, err := rand.Read(raw); err != nil {
		return fmt.Errorf("%w: generate random key: %v", ErrVaultKeyMissing, err)
	}

	encoded := make([]byte, hex.EncodedLen(len(raw))+1)
	defer func() {
		clear(encoded)
		runtime.KeepAlive(encoded)
	}()
	hex.Encode(encoded, raw)
	encoded[len(encoded)-1] = '\n'

	tmp, err := os.CreateTemp(dir, ".seal_secret.*")
	if err != nil {
		return fmt.Errorf("%w: create temp secret in %s: %v", ErrVaultKeyMissing, dir, err)
	}
	tmpPath := tmp.Name()
	removeTmp := func() {
		if rmErr := os.Remove(tmpPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return
		}
	}

	if runtime.GOOS != "windows" {
		if err := tmp.Chmod(0o600); err != nil {
			_ = tmp.Close()
			removeTmp()
			return fmt.Errorf("%w: chmod temp secret %s: %v", ErrVaultKeyMissing, tmpPath, err)
		}
	}
	if _, err := tmp.Write(encoded); err != nil {
		_ = tmp.Close()
		removeTmp()
		return fmt.Errorf("%w: write temp secret %s: %v", ErrVaultKeyMissing, tmpPath, err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		removeTmp()
		return fmt.Errorf("%w: sync temp secret %s: %v", ErrVaultKeyMissing, tmpPath, err)
	}
	if err := tmp.Close(); err != nil {
		removeTmp()
		return fmt.Errorf("%w: close temp secret %s: %v", ErrVaultKeyMissing, tmpPath, err)
	}

	if err := os.Link(tmpPath, path); err == nil {
		removeTmp()
		return nil
	} else if errors.Is(err, os.ErrExist) {
		removeTmp()
		return nil
	}

	if err := os.Rename(tmpPath, path); err != nil {
		removeTmp()
		return fmt.Errorf("%w: persist secret %s: %v", ErrVaultKeyMissing, path, err)
	}
	return nil
}

// NewVault derives primary (and optional previous) 32-byte KEKs via HKDF-SHA256.
func NewVault(primaryIKM, prevIKM []byte) (*Vault, error) {
	if len(primaryIKM) < 32 {
		return nil, fmt.Errorf("%w: primary key material must be at least 32 bytes", ErrVaultKeyMissing)
	}
	v := &Vault{}
	if err := deriveKEK(&v.kek, primaryIKM); err != nil {
		return nil, err
	}
	if len(prevIKM) > 0 {
		if len(prevIKM) < 32 {
			v.Close()
			return nil, fmt.Errorf("%w: previous key material must be at least 32 bytes", ErrVaultKeyMissing)
		}
		if err := deriveKEK(&v.prevKEK, prevIKM); err != nil {
			v.Close()
			return nil, err
		}
		v.hasPrev = true
	}
	return v, nil
}

// Close wipes derived KEK bytes from memory.
func (v *Vault) Close() {
	if v == nil {
		return
	}
	clear(v.kek[:])
	clear(v.prevKEK[:])
	v.hasPrev = false
	runtime.KeepAlive(v)
}

// DeriveSubkey derives a deterministic, domain-separated subkey from the vault's primary KEK
// using HKDF-SHA256 without exposing raw KEK material.
func (v *Vault) DeriveSubkey(purpose string, length int) ([]byte, error) {
	if v == nil || v.kek == ([32]byte{}) {
		return nil, ErrVaultKeyMissing
	}
	p := strings.TrimSpace(purpose)
	if p == "" {
		return nil, errors.New("seal: subkey purpose is required")
	}
	const maxHKDFBytes = 255 * sha256.Size
	if length <= 0 || length > maxHKDFBytes {
		return nil, fmt.Errorf("seal: invalid subkey length %d", length)
	}

	var ikm [32]byte
	copy(ikm[:], v.kek[:])
	defer func() {
		clear(ikm[:])
		runtime.KeepAlive(&ikm)
	}()
	info := []byte(p)
	defer func() {
		clear(info)
		runtime.KeepAlive(info)
	}()

	r := hkdf.New(sha256.New, ikm[:], []byte(SubkeySaltV1), info)
	out := make([]byte, length)
	if _, err := io.ReadFull(r, out); err != nil {
		clear(out)
		runtime.KeepAlive(out)
		return nil, fmt.Errorf("seal: derive subkey %q: %w", p, err)
	}
	return out, nil
}

func deriveKEK(dst *[32]byte, ikm []byte) error {
	r := hkdf.New(sha256.New, ikm, []byte(KEKSaltV1), []byte(KEKInfoV1))
	if _, err := io.ReadFull(r, dst[:]); err != nil {
		return fmt.Errorf("seal: derive kek: %w", err)
	}
	return nil
}

func readSecretFile(path string) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("%w: stat %s: %v", ErrVaultKeyMissing, path, err)
	}
	if runtime.GOOS != "windows" {
		perm := info.Mode().Perm()
		if perm != 0o400 && perm != 0o600 {
			return nil, fmt.Errorf("%w: %s permissions %04o must be 0400 or 0600", ErrVaultKeyMissing, path, perm)
		}
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("%w: read %s: %v", ErrVaultKeyMissing, path, err)
	}
	defer func() {
		clear(raw)
		runtime.KeepAlive(raw)
	}()
	return decodeKeyMaterial(raw)
}

func decodeKeyMaterial(raw []byte) ([]byte, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, ErrVaultKeyMissing
	}
	if len(trimmed) >= 64 && len(trimmed)%2 == 0 {
		if decoded, err := hex.DecodeString(string(trimmed)); err == nil && len(decoded) >= 32 {
			return decoded, nil
		}
	}
	for _, enc := range []*base64.Encoding{
		base64.StdEncoding,
		base64.RawStdEncoding,
		base64.URLEncoding,
		base64.RawURLEncoding,
	} {
		if decoded, err := enc.DecodeString(string(trimmed)); err == nil && len(decoded) >= 32 {
			return decoded, nil
		}
	}
	if len(raw) >= 32 {
		out := make([]byte, len(raw))
		copy(out, raw)
		return out, nil
	}
	return nil, fmt.Errorf("%w: expected 32-byte hex or base64 key", ErrVaultKeyMissing)
}

// WrapDEK wraps a 32-byte tenant DEK into a fixed 62-byte AES-256-GCM frame bound to tenantID.
func (v *Vault) WrapDEK(tenantID string, dek []byte) ([]byte, error) {
	if v == nil {
		return nil, ErrVaultKeyMissing
	}
	if err := validateAADSegment("tenant_id", tenantID); err != nil {
		return nil, err
	}
	if len(dek) != 32 {
		return nil, fmt.Errorf("%w: dek length %d must be 32", ErrInvalidWrappedDEK, len(dek))
	}
	block, err := aes.NewCipher(v.kek[:])
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcmNonceSize)
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	aad := []byte(DEKAADPrefixV1 + tenantID)
	ct := gcm.Seal(nil, nonce, dek, aad)

	out := make([]byte, WrappedDEKSize)
	out[0] = dekFrameVerHi
	out[1] = dekFrameVerLo
	copy(out[2:2+gcmNonceSize], nonce)
	copy(out[2+gcmNonceSize:], ct)
	return out, nil
}

// UnwrapDEK unwraps a 62-byte wrapped DEK using primary KEK, falling back to previous KEK during rotation.
func (v *Vault) UnwrapDEK(tenantID string, wrapped []byte) ([32]byte, error) {
	var out [32]byte
	if v == nil {
		return out, ErrVaultKeyMissing
	}
	if err := validateAADSegment("tenant_id", tenantID); err != nil {
		return out, err
	}
	if len(wrapped) != WrappedDEKSize || wrapped[0] != dekFrameVerHi || wrapped[1] != dekFrameVerLo {
		return out, ErrInvalidWrappedDEK
	}
	nonce := wrapped[2 : 2+gcmNonceSize]
	ct := wrapped[2+gcmNonceSize:]
	aad := []byte(DEKAADPrefixV1 + tenantID)

	if err := openAESGCM32(&out, v.kek[:], nonce, ct, aad); err == nil {
		return out, nil
	}
	if v.hasPrev {
		if err := openAESGCM32(&out, v.prevKEK[:], nonce, ct, aad); err == nil {
			return out, nil
		}
	}
	clear(out[:])
	return out, ErrDecryptFailed
}

func openAESGCM32(dst *[32]byte, key, nonce, ct, aad []byte) error {
	block, err := aes.NewCipher(key)
	if err != nil {
		return err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return err
	}
	pt, err := gcm.Open(nil, nonce, ct, aad)
	if err != nil {
		return err
	}
	defer func() {
		clear(pt)
		runtime.KeepAlive(pt)
	}()
	if len(pt) != 32 {
		return ErrInvalidWrappedDEK
	}
	copy(dst[:], pt)
	return nil
}

// EnsureTenantDEKWrap generates a fresh 32-byte random DEK, wraps it, zeroes the plaintext DEK,
// and executes a race-safe CAS via st.EnsureDEKWrap, returning the winning 62-byte wrapped DEK.
func (v *Vault) EnsureTenantDEKWrap(ctx context.Context, st DEKStore, tenantID string) ([]byte, error) {
	if st == nil {
		return nil, errors.New("seal: dek store is nil")
	}
	var dek [32]byte
	defer func() {
		clear(dek[:])
		runtime.KeepAlive(&dek)
	}()
	if _, err := rand.Read(dek[:]); err != nil {
		return nil, err
	}
	candidate, err := v.WrapDEK(tenantID, dek[:])
	if err != nil {
		return nil, err
	}
	effective, _, err := st.EnsureDEKWrap(ctx, tenantID, candidate)
	if err != nil {
		return nil, err
	}
	if len(effective) != WrappedDEKSize {
		return nil, ErrInvalidWrappedDEK
	}
	return effective, nil
}

// RewrapDEK re-encrypts a wrapped DEK under the current primary KEK if it was wrapped by prevKEK.
// Returns (wrapped, false, nil) when already encrypted under the primary KEK.
func (v *Vault) RewrapDEK(tenantID string, wrapped []byte) ([]byte, bool, error) {
	if v == nil {
		return nil, false, ErrVaultKeyMissing
	}
	if err := validateAADSegment("tenant_id", tenantID); err != nil {
		return nil, false, err
	}
	if len(wrapped) != WrappedDEKSize || wrapped[0] != dekFrameVerHi || wrapped[1] != dekFrameVerLo {
		return nil, false, ErrInvalidWrappedDEK
	}
	nonce := wrapped[2 : 2+gcmNonceSize]
	ct := wrapped[2+gcmNonceSize:]
	aad := []byte(DEKAADPrefixV1 + tenantID)

	var dek [32]byte
	defer func() {
		clear(dek[:])
		runtime.KeepAlive(&dek)
	}()
	if err := openAESGCM32(&dek, v.kek[:], nonce, ct, aad); err == nil {
		cp := make([]byte, len(wrapped))
		copy(cp, wrapped)
		return cp, false, nil
	}
	if !v.hasPrev {
		return nil, false, ErrDecryptFailed
	}
	if err := openAESGCM32(&dek, v.prevKEK[:], nonce, ct, aad); err != nil {
		return nil, false, ErrDecryptFailed
	}
	next, err := v.WrapDEK(tenantID, dek[:])
	if err != nil {
		return nil, false, err
	}
	return next, true, nil
}

// SealSecret encrypts plain with the tenant's DEK bound to aad ("tenant_id|kind|managed_by|record_id").
func (v *Vault) SealSecret(dekWrap []byte, aad CredAAD, plain []byte) ([]byte, error) {
	if len(plain) == 0 {
		return nil, ErrInvalidCiphertext
	}
	aadBytes, err := aad.Format()
	if err != nil {
		return nil, err
	}
	dek, err := v.UnwrapDEK(aad.TenantID, dekWrap)
	if err != nil {
		return nil, err
	}
	defer func() {
		clear(dek[:])
		runtime.KeepAlive(&dek)
	}()

	block, err := aes.NewCipher(dek[:])
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcmNonceSize)
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	ct := gcm.Seal(nil, nonce, plain, aadBytes)
	out := make([]byte, 1+gcmNonceSize+len(ct))
	out[0] = secFrameVer
	copy(out[1:1+gcmNonceSize], nonce)
	copy(out[1+gcmNonceSize:], ct)
	return out, nil
}

// BorrowSecret transiently decrypts cipherBlob, passes the plaintext slice to fn, and zeroes both DEK and plaintext on exit.
func (v *Vault) BorrowSecret(dekWrap []byte, aad CredAAD, cipherBlob []byte, fn func(plain []byte) error) error {
	if fn == nil {
		return errors.New("seal: borrow callback is nil")
	}
	if len(cipherBlob) < MinSealedSecretSize || cipherBlob[0] != secFrameVer {
		return ErrInvalidCiphertext
	}
	aadBytes, err := aad.Format()
	if err != nil {
		return err
	}
	dek, err := v.UnwrapDEK(aad.TenantID, dekWrap)
	if err != nil {
		return err
	}
	defer func() {
		clear(dek[:])
		runtime.KeepAlive(&dek)
	}()

	block, err := aes.NewCipher(dek[:])
	if err != nil {
		return err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return err
	}
	nonce := cipherBlob[1 : 1+gcmNonceSize]
	ct := cipherBlob[1+gcmNonceSize:]
	plain, err := gcm.Open(nil, nonce, ct, aadBytes)
	if err != nil {
		return ErrDecryptFailed
	}
	defer func() {
		clear(plain)
		runtime.KeepAlive(plain)
	}()
	return fn(plain)
}

// SecretHint computes an entropy-resistant display hint:
// len < 8 -> "••••••••", 8..11 -> "••••" + last 2, >= 12 -> "••••" + last 4.
func SecretHint(plain string) string {
	runes := []rune(plain)
	n := len(runes)
	switch {
	case n < 8:
		return "••••••••"
	case n <= 11:
		return "••••" + string(runes[n-2:])
	default:
		return "••••" + string(runes[n-4:])
	}
}

// ValidateExtraCfg rejects non-object JSON or any nested key containing sensitive secret names.
func ValidateExtraCfg(raw []byte) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	var root any
	if err := json.Unmarshal(trimmed, &root); err != nil {
		return fmt.Errorf("seal: decode extra_cfg: %w", err)
	}
	obj, ok := root.(map[string]any)
	if !ok {
		return errors.New("seal: extra_cfg must be a json object")
	}
	return scanExtraValue(obj)
}

var sensitiveExtraNeedles = []string{"key", "secret", "token", "password", "authorization"}

func scanExtraValue(v any) error {
	switch cur := v.(type) {
	case map[string]any:
		for k, val := range cur {
			lower := strings.ToLower(k)
			for _, needle := range sensitiveExtraNeedles {
				if strings.Contains(lower, needle) {
					return fmt.Errorf("%w: %q", ErrSensitiveExtraKey, k)
				}
			}
			if err := scanExtraValue(val); err != nil {
				return err
			}
		}
	case []any:
		for _, item := range cur {
			if err := scanExtraValue(item); err != nil {
				return err
			}
		}
	}
	return nil
}

// EndpointOriginChanged reports whether the endpoint scheme/host/port or auth header changed,
// which requires re-submitting the full secret to prevent credential redirection.
func EndpointOriginChanged(oldURL, newURL, oldHeader, newHeader string) bool {
	if normalizeAuthHeader(oldHeader) != normalizeAuthHeader(newHeader) {
		return true
	}
	oScheme, oHost, oPort, oErr := parseOrigin(oldURL)
	nScheme, nHost, nPort, nErr := parseOrigin(newURL)
	if oErr != nil || nErr != nil {
		return strings.TrimSpace(oldURL) != strings.TrimSpace(newURL)
	}
	return oScheme != nScheme || oHost != nHost || oPort != nPort
}

func normalizeAuthHeader(h string) string {
	s := strings.ToLower(strings.TrimSpace(h))
	if s == "" {
		return "authorization"
	}
	return s
}

func parseOrigin(raw string) (scheme, host, port string, err error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme == "" || u.Hostname() == "" {
		return "", "", "", errors.New("invalid url")
	}
	scheme = strings.ToLower(u.Scheme)
	host = strings.ToLower(u.Hostname())
	port = u.Port()
	if port == "" {
		switch scheme {
		case "http", "ws":
			port = "80"
		case "https", "wss":
			port = "443"
		}
	}
	return scheme, host, port, nil
}

// SIPTargetChanged reports whether the SIP trunk host or effective port changed.
func SIPTargetChanged(oldHost string, oldPort int, newHost string, newPort int) bool {
	if oldPort <= 0 {
		oldPort = 5060
	}
	if newPort <= 0 {
		newPort = 5060
	}
	oh := strings.ToLower(strings.TrimSpace(oldHost))
	nh := strings.ToLower(strings.TrimSpace(newHost))
	return oh != nh || strconv.Itoa(oldPort) != strconv.Itoa(newPort)
}
