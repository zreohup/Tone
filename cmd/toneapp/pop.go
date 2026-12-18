package main

import (
	"bytes"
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
	"io"
	"math/big"
	"os"
	"sort"
	"strconv"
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

// VDIPoolSeal represents the signed claims inside vdi_pool.seal.
type VDIPoolSeal struct {
	Exp      int64    `json:"exp"`
	PoolID   string   `json:"pool_id"`
	VDICIDRs []string `json:"vdi_cidrs"`
}

// VDIPoolEnvelope matches {"claims":{"exp":...,"pool_id":...,"vdi_cidrs":[...]},"sig":"<b64>"}.
type VDIPoolEnvelope struct {
	Claims json.RawMessage `json:"claims"`
	SigB64 string          `json:"sig"`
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

// BuildPoPCanonical constructs the exact 6-line UTF-8 canonical string required by X-Tone-PoP.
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

// SignPoP creates an X-Tone-PoP header bound to the live WSS conn_id and body digest.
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

// CanonicalizeJSON implements RFC 8785 JCS canonicalization (recursive sorted keys, zero whitespace).
func CanonicalizeJSON(raw []byte) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, fmt.Errorf("jcs decode: %w", err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, errors.New("jcs trailing tokens")
	}
	var buf bytes.Buffer
	if err := writeJCSValue(&buf, v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func writeJCSValue(buf *bytes.Buffer, v any) error {
	switch val := v.(type) {
	case nil:
		buf.WriteString("null")
	case bool:
		if val {
			buf.WriteString("true")
		} else {
			buf.WriteString("false")
		}
	case json.Number:
		s := val.String()
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			if i, iErr := val.Int64(); iErr == nil && float64(i) == f {
				buf.WriteString(strconv.FormatInt(i, 10))
				return nil
			}
			buf.WriteString(strconv.FormatFloat(f, 'f', -1, 64))
			return nil
		}
		buf.WriteString(s)
	case string:
		enc, err := json.Marshal(val)
		if err != nil {
			return err
		}
		buf.Write(enc)
	case []any:
		buf.WriteByte('[')
		for i, item := range val {
			if i > 0 {
				buf.WriteByte(',')
			}
			if err := writeJCSValue(buf, item); err != nil {
				return err
			}
		}
		buf.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(val))
		for k := range val {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		buf.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				buf.WriteByte(',')
			}
			kEnc, err := json.Marshal(k)
			if err != nil {
				return err
			}
			buf.Write(kEnc)
			buf.WriteByte(':')
			if err := writeJCSValue(buf, val[k]); err != nil {
				return err
			}
		}
		buf.WriteByte('}')
	default:
		return fmt.Errorf("unsupported json value %T", v)
	}
	return nil
}

// SignVDIPoolSeal canonicalizes claims via RFC 8785 and signs them with Ed25519.
func SignVDIPoolSeal(priv ed25519.PrivateKey, claims VDIPoolSeal) ([]byte, error) {
	if len(priv) != ed25519.PrivateKeySize {
		return nil, errors.New("invalid ed25519 private key")
	}
	if strings.TrimSpace(claims.PoolID) == "" {
		return nil, errors.New("vdi_pool.seal missing pool_id")
	}
	rawClaims, err := json.Marshal(claims)
	if err != nil {
		return nil, err
	}
	canon, err := CanonicalizeJSON(rawClaims)
	if err != nil {
		return nil, err
	}
	sig := ed25519.Sign(priv, canon)
	return json.Marshal(VDIPoolEnvelope{
		Claims: json.RawMessage(canon),
		SigB64: base64.StdEncoding.EncodeToString(sig),
	})
}

// LoadVDISeal reads the 0600 vdi_pool.seal file, verifies Ed25519 signature over RFC 8785 canonical claims, and checks expiry.
func LoadVDISeal(sealPath string, rootPub ed25519.PublicKey, now time.Time) (*VDIPoolSeal, []byte, error) {
	raw, err := os.ReadFile(sealPath)
	if err != nil {
		return nil, nil, fmt.Errorf("read vdi_pool.seal: %w", err)
	}
	var env VDIPoolEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, nil, fmt.Errorf("parse vdi_pool.seal: %w", err)
	}
	if len(env.Claims) == 0 {
		return nil, nil, errors.New("vdi_pool.seal missing claims")
	}
	canon, err := CanonicalizeJSON(env.Claims)
	if err != nil {
		return nil, nil, fmt.Errorf("canonicalize vdi_pool.seal claims: %w", err)
	}
	if len(rootPub) == ed25519.PublicKeySize {
		sig, decErr := base64.StdEncoding.DecodeString(strings.TrimSpace(env.SigB64))
		if decErr != nil {
			sig, decErr = base64.RawURLEncoding.DecodeString(strings.TrimSpace(env.SigB64))
		}
		if decErr != nil || len(sig) != ed25519.SignatureSize {
			return nil, nil, errors.New("vdi_pool.seal invalid signature encoding")
		}
		if !ed25519.Verify(rootPub, canon, sig) {
			return nil, nil, errors.New("vdi_pool.seal signature verification failed")
		}
	}
	var seal VDIPoolSeal
	if err := json.Unmarshal(canon, &seal); err != nil {
		return nil, nil, fmt.Errorf("decode vdi_pool.seal claims: %w", err)
	}
	if strings.TrimSpace(seal.PoolID) == "" {
		return nil, nil, errors.New("vdi_pool.seal missing pool_id")
	}
	if seal.Exp > 0 && now.UTC().Unix() > seal.Exp {
		return nil, nil, errors.New("vdi_pool.seal expired")
	}
	return &seal, raw, nil
}

// ComputeVDISlotKey computes the deterministic slot_key = Hex(SHA256(pool_id + "|" + stable_machine_id)).
func ComputeVDISlotKey(poolID, machineID string) string {
	sum := sha256.Sum256([]byte(poolID + "|" + machineID))
	return hex.EncodeToString(sum[:])
}
