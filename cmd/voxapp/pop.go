package main

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"strings"
	"sync"
	"time"
)

// KeySigner signs PoP canonical payloads using non-exportable hardware or locked memory keys.
type KeySigner interface {
	Kind() string
	PublicDER() ([]byte, error)
	Sign(digest [32]byte) ([]byte, error)
	FingerprintSHA256() (string, error)
	Destroy()
}

// VDIPoolSeal represents a signed golden-image VDI pool authorization artifact.
type VDIPoolSeal struct {
	PoolID   string   `json:"pool_id"`
	VDICIDRs []string `json:"vdi_cidrs"`
	Exp      int64    `json:"exp"`
	SigB64   string   `json:"sig,omitempty"`
}

// LockedMemKey holds an ephemeral P-256 private scalar inside locked memory pages.
type LockedMemKey struct {
	mu      sync.Mutex
	kind    string
	pub     *ecdsa.PublicKey
	pubDER  []byte
	privBuf []byte
	closed  bool
}

// NewLockedMemKey generates a P-256 keypair with private scalar pinned in locked memory pages.
func NewLockedMemKey(kind string) (*LockedMemKey, error) {
	if kind == "" {
		kind = "vdi_ephemeral"
	}
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate P-256 key: %w", err)
	}
	pubDER, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		return nil, fmt.Errorf("marshal public key: %w", err)
	}
	buf := make([]byte, 32)
	priv.D.FillBytes(buf)
	priv.D.SetInt64(0)
	if err := lockMemoryPages(buf); err != nil {
		clear(buf)
		return nil, fmt.Errorf("lock key memory: %w", err)
	}
	return &LockedMemKey{
		kind:    kind,
		pub:     &priv.PublicKey,
		pubDER:  pubDER,
		privBuf: buf,
	}, nil
}

func (k *LockedMemKey) Kind() string {
	return k.kind
}

func (k *LockedMemKey) PublicDER() ([]byte, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.closed {
		return nil, errors.New("key destroyed")
	}
	out := make([]byte, len(k.pubDER))
	copy(out, k.pubDER)
	return out, nil
}

func (k *LockedMemKey) FingerprintSHA256() (string, error) {
	der, err := k.PublicDER()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(der)
	return hex.EncodeToString(sum[:]), nil
}

func (k *LockedMemKey) Sign(digest [32]byte) ([]byte, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.closed || len(k.privBuf) != 32 {
		return nil, errors.New("key destroyed")
	}
	d := new(big.Int).SetBytes(k.privBuf)
	priv := &ecdsa.PrivateKey{
		PublicKey: *k.pub,
		D:         d,
	}
	sig, err := ecdsa.SignASN1(rand.Reader, priv, digest[:])
	d.SetInt64(0)
	if err != nil {
		return nil, fmt.Errorf("ecdsa sign: %w", err)
	}
	return sig, nil
}

func (k *LockedMemKey) Destroy() {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.closed {
		return
	}
	k.closed = true
	clear(k.privBuf)
	unlockMemoryPages(k.privBuf)
	k.privBuf = nil
}

// ComputeJKT computes the Base64URL SHA-256 thumbprint of an SPKI DER public key.
func ComputeJKT(spkiDER []byte) string {
	sum := sha256.Sum256(spkiDER)
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// BuildPoPCanonical constructs the exact 6-line UTF-8 canonical string required by X-Vox-PoP.
func BuildPoPCanonical(method, pathWithQuery string, tsMillis int64, nonceB64, connID string, body []byte) string {
	cid := strings.TrimSpace(connID)
	if cid == "" {
		cid = "BOOTSTRAP"
	}
	bodySum := sha256.Sum256(body)
	return fmt.Sprintf("%s\n%s\n%d\n%s\n%s\n%s",
		strings.ToUpper(strings.TrimSpace(method)),
		pathWithQuery,
		tsMillis,
		nonceB64,
		cid,
		hex.EncodeToString(bodySum[:]),
	)
}

// SignPoP creates an X-Vox-PoP header bound to the live WSS conn_id and body digest.
func SignPoP(signer KeySigner, method, pathWithQuery, connID string, body []byte, now time.Time) (string, error) {
	if signer == nil {
		return "", errors.New("missing key signer")
	}
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return "", fmt.Errorf("read nonce: %w", err)
	}
	nonceB64 := base64.RawURLEncoding.EncodeToString(nonce)
	tsMillis := now.UTC().UnixMilli()
	cid := strings.TrimSpace(connID)
	if cid == "" {
		cid = "BOOTSTRAP"
	}
	canonical := BuildPoPCanonical(method, pathWithQuery, tsMillis, nonceB64, cid, body)
	digest := sha256.Sum256([]byte(canonical))
	sig, err := signer.Sign(digest)
	if err != nil {
		return "", err
	}
	sigB64 := base64.RawURLEncoding.EncodeToString(sig)
	return fmt.Sprintf("v1;ts=%d;nonce=%s;cid=%s;sig=%s", tsMillis, nonceB64, cid, sigB64), nil
}

// LoadVDISeal reads the 0600 vdi_pool.seal file, verifies its signature when rootPub is provided, and checks expiry.
func LoadVDISeal(sealPath string, rootPub ed25519.PublicKey, now time.Time) (*VDIPoolSeal, []byte, error) {
	raw, err := os.ReadFile(sealPath)
	if err != nil {
		return nil, nil, fmt.Errorf("read vdi_pool.seal: %w", err)
	}
	var seal VDIPoolSeal
	if err := json.Unmarshal(raw, &seal); err != nil {
		return nil, nil, fmt.Errorf("parse vdi_pool.seal: %w", err)
	}
	if strings.TrimSpace(seal.PoolID) == "" {
		return nil, nil, errors.New("vdi_pool.seal missing pool_id")
	}
	if seal.Exp > 0 && now.UTC().Unix() > seal.Exp {
		return nil, nil, errors.New("vdi_pool.seal expired")
	}
	if len(rootPub) == ed25519.PublicKeySize {
		sig, decErr := base64.RawURLEncoding.DecodeString(strings.TrimSpace(seal.SigB64))
		if decErr != nil {
			sig, decErr = base64.StdEncoding.DecodeString(strings.TrimSpace(seal.SigB64))
		}
		if decErr != nil || len(sig) != ed25519.SignatureSize {
			return nil, nil, errors.New("vdi_pool.seal invalid signature encoding")
		}
		payload := fmt.Sprintf("%s|%s|%d", seal.PoolID, strings.Join(seal.VDICIDRs, ","), seal.Exp)
		if !ed25519.Verify(rootPub, []byte(payload), sig) {
			return nil, nil, errors.New("vdi_pool.seal signature verification failed")
		}
	}
	return &seal, raw, nil
}

// ComputeVDISlotKey computes the deterministic slot_key = Hex(SHA256(pool_id + "|" + stable_machine_id)).
func ComputeVDISlotKey(poolID, machineID string) string {
	sum := sha256.Sum256([]byte(poolID + "|" + machineID))
	return hex.EncodeToString(sum[:])
}
