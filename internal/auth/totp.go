package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"fmt"
	"net/url"
	"strings"
	"time"

	"golang.org/x/crypto/chacha20poly1305"
)

const (
	totpPeriodSec = 30
	totpDigits    = 6
)

var totpBase32 = base32.StdEncoding.WithPadding(base32.NoPadding)

// GenerateTOTPSecret creates a 160-bit random RFC 6238 Base32 secret.
func GenerateTOTPSecret() (string, error) {
	raw := make([]byte, 20)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("generate totp secret: %w", err)
	}
	defer clear(raw)
	return totpBase32.EncodeToString(raw), nil
}

// ProvisioningURI builds an otpauth:// URI suitable for authenticator enrollment.
func ProvisioningURI(issuer, account, secret string) string {
	cleanIssuer := strings.TrimSpace(issuer)
	if cleanIssuer == "" {
		cleanIssuer = "Tone"
	}
	cleanAccount := strings.TrimSpace(account)
	label := url.PathEscape(cleanIssuer + ":" + cleanAccount)
	q := url.Values{}
	q.Set("secret", normalizeBase32(secret))
	q.Set("issuer", cleanIssuer)
	q.Set("algorithm", "SHA1")
	q.Set("digits", fmt.Sprintf("%d", totpDigits))
	q.Set("period", fmt.Sprintf("%d", totpPeriodSec))
	return "otpauth://totp/" + label + "?" + q.Encode()
}

// ComputeTOTP generates the 6-digit RFC 6238 code for the specified instant.
func ComputeTOTP(secret string, at time.Time) (string, error) {
	key, err := decodeTOTPSecret(secret)
	if err != nil {
		return "", err
	}
	defer clear(key)
	step := uint64(at.UTC().Unix() / totpPeriodSec)
	return hotpAt(key, step), nil
}

// VerifyTOTP validates code against secret within +/-skewSteps 30-second windows.
func VerifyTOTP(secret, code string, now time.Time, skewSteps int) (bool, error) {
	trimmed := strings.TrimSpace(code)
	if len(trimmed) != totpDigits {
		return false, nil
	}
	key, err := decodeTOTPSecret(secret)
	if err != nil {
		return false, err
	}
	defer clear(key)

	if skewSteps < 0 {
		skewSteps = 0
	}
	baseStep := now.UTC().Unix() / totpPeriodSec
	matched := 0
	for delta := -skewSteps; delta <= skewSteps; delta++ {
		step := baseStep + int64(delta)
		if step < 0 {
			continue
		}
		candidate := hotpAt(key, uint64(step))
		if subtle.ConstantTimeCompare([]byte(trimmed), []byte(candidate)) == 1 {
			matched = 1
		}
	}
	return matched == 1, nil
}

// EncryptTOTPSecret seals a TOTP Base32 secret with DEK_db using XChaCha20-Poly1305.
func EncryptTOTPSecret(dek []byte, secret string) ([]byte, error) {
	if len(dek) != chacha20poly1305.KeySize {
		return nil, fmt.Errorf("invalid dek length %d", len(dek))
	}
	aead, err := chacha20poly1305.NewX(dek)
	if err != nil {
		return nil, fmt.Errorf("init xchacha20: %w", err)
	}
	nonce := make([]byte, chacha20poly1305.NonceSizeX)
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("generate nonce: %w", err)
	}
	norm := normalizeBase32(secret)
	ct := aead.Seal(nil, nonce, []byte(norm), []byte("tone.totp.v1"))
	out := make([]byte, len(nonce)+len(ct))
	copy(out, nonce)
	copy(out[len(nonce):], ct)
	return out, nil
}

// DecryptTOTPSecret unseals a stored totp_enc blob with DEK_db.
func DecryptTOTPSecret(dek, blob []byte) (string, error) {
	if len(dek) != chacha20poly1305.KeySize {
		return "", fmt.Errorf("invalid dek length %d", len(dek))
	}
	if len(blob) <= chacha20poly1305.NonceSizeX {
		return "", fmt.Errorf("truncated totp blob")
	}
	aead, err := chacha20poly1305.NewX(dek)
	if err != nil {
		return "", fmt.Errorf("init xchacha20: %w", err)
	}
	nonce := blob[:chacha20poly1305.NonceSizeX]
	ct := blob[chacha20poly1305.NonceSizeX:]
	pt, err := aead.Open(nil, nonce, ct, []byte("tone.totp.v1"))
	if err != nil {
		return "", fmt.Errorf("decrypt totp secret: %w", err)
	}
	defer clear(pt)
	return string(pt), nil
}

func normalizeBase32(secret string) string {
	cleaned := strings.ToUpper(strings.TrimSpace(secret))
	cleaned = strings.ReplaceAll(cleaned, " ", "")
	cleaned = strings.TrimRight(cleaned, "=")
	return cleaned
}

func decodeTOTPSecret(secret string) ([]byte, error) {
	norm := normalizeBase32(secret)
	if norm == "" {
		return nil, fmt.Errorf("empty totp secret")
	}
	key, err := totpBase32.DecodeString(norm)
	if err != nil {
		return nil, fmt.Errorf("decode totp secret: %w", err)
	}
	if len(key) < 10 {
		clear(key)
		return nil, fmt.Errorf("totp secret shorter than 80 bits")
	}
	return key, nil
}

func hotpAt(key []byte, counter uint64) string {
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], counter)
	mac := hmac.New(sha1.New, key)
	mac.Write(msg[:])
	sum := mac.Sum(nil)
	offset := sum[len(sum)-1] & 0x0f
	code := (uint32(sum[offset]&0x7f) << 24) |
		(uint32(sum[offset+1]) << 16) |
		(uint32(sum[offset+2]) << 8) |
		uint32(sum[offset+3])
	return fmt.Sprintf("%06d", code%1_000_000)
}
