package auth

import (
	"context"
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
	"net/netip"
	"strconv"
	"strings"
	"time"

	"tone/internal/store"
)

const (
	PoPBootstrapConnID = "BOOTSTRAP"
	PoPClockSkewMS     = int64(60_000)
	PoPNonceTTL        = 90 * time.Second
	WSSReconnectGrace  = 5000 * time.Millisecond
	VDIHeartbeatTTL    = 90 * time.Second
	AuthFactorStepUp   = "web_emergency_mfa"
)

// PoPHeader holds parsed X-Tone-PoP header components.
type PoPHeader struct {
	Version  string
	TSMS     int64
	NonceB64 string
	ConnID   string
	SigDER   []byte
}

// CanonicalPoPString builds the exact 6-line UTF-8 signing payload for X-Tone-PoP.
func CanonicalPoPString(method, pathWithQuery string, tsMS int64, nonceB64, connID string, body []byte) string {
	bodySum := sha256.Sum256(body)
	return strings.ToUpper(strings.TrimSpace(method)) + "\n" +
		pathWithQuery + "\n" +
		strconv.FormatInt(tsMS, 10) + "\n" +
		nonceB64 + "\n" +
		connID + "\n" +
		hex.EncodeToString(bodySum[:])
}

// SignPoP signs a request using an ECDSA P-256 private key and emits X-Tone-PoP header value.
func SignPoP(priv *ecdsa.PrivateKey, method, pathWithQuery string, tsMS int64, nonceB64, connID string, body []byte) (string, error) {
	if priv == nil {
		return "", fmt.Errorf("nil ecdsa private key")
	}
	if connID == "" {
		connID = PoPBootstrapConnID
	}
	canon := CanonicalPoPString(method, pathWithQuery, tsMS, nonceB64, connID, body)
	digest := sha256.Sum256([]byte(canon))
	sig, err := ecdsa.SignASN1(rand.Reader, priv, digest[:])
	if err != nil {
		return "", fmt.Errorf("sign pop: %w", err)
	}
	return fmt.Sprintf("v1;ts=%d;nonce=%s;cid=%s;sig=%s",
		tsMS, nonceB64, connID, base64.RawURLEncoding.EncodeToString(sig)), nil
}

// ParsePoPHeader parses X-Tone-PoP: v1;ts=<ms>;nonce=<b64url>;cid=<conn_id>;sig=<b64url_asn1_der_ecdsa>.
func ParsePoPHeader(hdr string) (PoPHeader, error) {
	raw := strings.TrimSpace(hdr)
	if raw == "" {
		return PoPHeader{}, NewDomainError(CodePoPSignatureInvalid, "missing X-Tone-PoP header")
	}
	parts := strings.Split(raw, ";")
	if len(parts) < 5 || strings.TrimSpace(parts[0]) != "v1" {
		return PoPHeader{}, NewDomainError(CodePoPSignatureInvalid, "invalid X-Tone-PoP header version")
	}
	out := PoPHeader{Version: "v1"}
	var sigB64 string
	for _, p := range parts[1:] {
		k, v, ok := strings.Cut(strings.TrimSpace(p), "=")
		if !ok {
			return PoPHeader{}, NewDomainError(CodePoPSignatureInvalid, "malformed X-Tone-PoP field")
		}
		switch k {
		case "ts":
			ts, err := strconv.ParseInt(v, 10, 64)
			if err != nil {
				return PoPHeader{}, NewDomainError(CodePoPSignatureInvalid, "invalid X-Tone-PoP timestamp")
			}
			out.TSMS = ts
		case "nonce":
			out.NonceB64 = v
		case "cid":
			out.ConnID = v
		case "sig":
			sigB64 = v
		}
	}
	nonceBytes, err := base64.RawURLEncoding.DecodeString(out.NonceB64)
	if err != nil || len(nonceBytes) != 16 {
		return PoPHeader{}, NewDomainError(CodePoPSignatureInvalid, "invalid X-Tone-PoP 16B nonce")
	}
	if out.ConnID == "" || sigB64 == "" || out.TSMS <= 0 {
		return PoPHeader{}, NewDomainError(CodePoPSignatureInvalid, "incomplete X-Tone-PoP fields")
	}
	sig, err := base64.RawURLEncoding.DecodeString(sigB64)
	if err != nil || len(sig) == 0 {
		return PoPHeader{}, NewDomainError(CodePoPSignatureInvalid, "invalid X-Tone-PoP signature encoding")
	}
	out.SigDER = sig
	return out, nil
}

// PoPVerifyInput carries request metadata for 5-layer X-Tone-PoP verification.
type PoPVerifyInput struct {
	Header         string
	Method         string
	PathWithQuery  string
	Body           []byte
	ClientIP       string
	AllowBootstrap bool
	Claims         Claims
	DevicePubSPKI  []byte
}

// PoPGuard verifies X-Tone-PoP signatures, nonces, and WSS conn_id binding with 5s jitter grace.
type PoPGuard struct {
	KV    KV
	NowFn func() time.Time
}

// NewPoPGuard constructs a PoPGuard backed by KV.
func NewPoPGuard(kv KV) *PoPGuard {
	return &PoPGuard{KV: kv, NowFn: time.Now}
}

func wssActiveKey(tid, uid, did string) string  { return "tone:wss:" + tid + ":" + uid + ":" + did }
func wssGraceKey(tid, uid, did string) string   { return "tone:wss_grace:" + tid + ":" + uid + ":" + did }
func wssRevokedKey(connID string) string        { return "tone:wss_revoked:" + connID }
func popNonceKey(did, nonce string) string      { return "tone:nonce:" + did + ":" + nonce }
func vdiHeartbeatKey(tid, slotKey string) string { return "tone:vdi_hb:" + tid + ":" + slotKey }

// RegisterWSSConn binds the active control WSS conn_id for (uid, did).
func (g *PoPGuard) RegisterWSSConn(ctx context.Context, tid, uid, did, connID string) error {
	if g == nil || g.KV == nil {
		return nil
	}
	if err := g.KV.Del(ctx, wssGraceKey(tid, uid, did), wssRevokedKey(connID)); err != nil {
		return err
	}
	return g.KV.SetPX(ctx, wssActiveKey(tid, uid, did), connID, 24*time.Hour)
}

// MarkWSSDisconnected starts the 5000ms passive network jitter reconnect grace window for (uid, did, ip).
func (g *PoPGuard) MarkWSSDisconnected(ctx context.Context, tid, uid, did, connID, clientIP string) error {
	if g == nil || g.KV == nil || connID == "" {
		return nil
	}
	if _, err := g.KV.Get(ctx, wssRevokedKey(connID)); err == nil {
		return nil
	}
	if err := g.KV.Del(ctx, wssActiveKey(tid, uid, did)); err != nil {
		return err
	}
	return g.KV.SetPX(ctx, wssGraceKey(tid, uid, did), connID+"|"+strings.TrimSpace(clientIP), WSSReconnectGrace)
}

// KickWSSConn invalidates connID immediately (<50ms) without allowing 5s grace.
func (g *PoPGuard) KickWSSConn(ctx context.Context, tid, uid, did, oldConnID string) error {
	if g == nil || g.KV == nil {
		return nil
	}
	if err := g.KV.Del(ctx, wssActiveKey(tid, uid, did), wssGraceKey(tid, uid, did)); err != nil {
		return err
	}
	if oldConnID != "" {
		return g.KV.SetPX(ctx, wssRevokedKey(oldConnID), "1", 60*time.Second)
	}
	return nil
}

// VerifyPoP executes clock skew, replay nonce, WSS conn_id channel binding, and ECDSA P-256 signature checks.
func (g *PoPGuard) VerifyPoP(ctx context.Context, in PoPVerifyInput) error {
	hdr, err := ParsePoPHeader(in.Header)
	if err != nil {
		return err
	}
	now := time.Now()
	if g != nil && g.NowFn != nil {
		now = g.NowFn()
	}
	nowMS := now.UTC().UnixMilli()
	diff := nowMS - hdr.TSMS
	if diff < 0 {
		diff = -diff
	}
	if diff > PoPClockSkewMS {
		return NewDomainError(CodePoPClockSkew, "pop timestamp outside +/-60s window")
	}

	if g != nil && g.KV != nil {
		ok, nErr := g.KV.SetNX(ctx, popNonceKey(in.Claims.DeviceID, hdr.NonceB64), "1", PoPNonceTTL)
		if nErr != nil {
			return fmt.Errorf("check pop nonce: %w", nErr)
		}
		if !ok {
			return NewDomainError(CodePoPReplayDetected, "pop nonce already consumed")
		}
	}

	if hdr.ConnID == PoPBootstrapConnID {
		if !in.AllowBootstrap {
			return NewDomainError(CodePoPSignatureInvalid, "BOOTSTRAP conn_id forbidden on this endpoint")
		}
	} else if g != nil && g.KV != nil {
		if _, rErr := g.KV.Get(ctx, wssRevokedKey(hdr.ConnID)); rErr == nil {
			return NewDomainError(CodeSessionRevoked, "wss connection evicted")
		}
		activeCID, aErr := g.KV.Get(ctx, wssActiveKey(in.Claims.TenantID, in.Claims.UserID, in.Claims.DeviceID))
		if aErr != nil || activeCID != hdr.ConnID {
			graceVal, gErr := g.KV.Get(ctx, wssGraceKey(in.Claims.TenantID, in.Claims.UserID, in.Claims.DeviceID))
			if gErr != nil {
				return NewDomainError(CodeSessionRevoked, "wss conn_id mismatch")
			}
			graceCID, graceIP, found := strings.Cut(graceVal, "|")
			if !found || graceCID != hdr.ConnID || graceIP != strings.TrimSpace(in.ClientIP) {
				return NewDomainError(CodeSessionRevoked, "wss conn_id grace mismatch")
			}
		}
	}

	if len(in.DevicePubSPKI) == 0 {
		return NewDomainError(CodePoPSignatureInvalid, "device public key missing")
	}
	if in.Claims.Cnf.JKT != "" && SPKIThumbprint(in.DevicePubSPKI) != in.Claims.Cnf.JKT {
		return NewDomainError(CodePoPSignatureInvalid, "device key thumbprint mismatch")
	}
	parsed, err := x509.ParsePKIXPublicKey(in.DevicePubSPKI)
	if err != nil {
		return WrapDomainError(CodePoPSignatureInvalid, "invalid device spki public key", err)
	}
	pub, ok := parsed.(*ecdsa.PublicKey)
	if !ok || pub.Curve != elliptic.P256() {
		return NewDomainError(CodePoPSignatureInvalid, "device key must be ECDSA P-256")
	}
	canon := CanonicalPoPString(in.Method, in.PathWithQuery, hdr.TSMS, hdr.NonceB64, hdr.ConnID, in.Body)
	digest := sha256.Sum256([]byte(canon))
	if !ecdsa.VerifyASN1(pub, digest[:], hdr.SigDER) {
		return NewDomainError(CodePoPSignatureInvalid, "pop ecdsa signature mismatch")
	}
	return nil
}

// WebAuthnVerifier validates a WebAuthn assertion payload for :8081 emergency step-up.
type WebAuthnVerifier func(ctx context.Context, assertionB64 string) (bool, error)

// VerifyEmergencyStepUp validates X-Tone-StepUp ("totp;<6digit>" or "webauthn;<b64url>") for :8081 writes.
func VerifyEmergencyStepUp(ctx context.Context, hdr, totpSecret string, webAuthn WebAuthnVerifier, now time.Time) (string, error) {
	raw := strings.TrimSpace(hdr)
	kind, proof, ok := strings.Cut(raw, ";")
	if !ok || strings.TrimSpace(proof) == "" {
		return "", NewDomainError(CodeInvalidCredentials, "missing or malformed X-Tone-StepUp header")
	}
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "totp":
		valid, err := VerifyTOTP(totpSecret, strings.TrimSpace(proof), now, 1)
		if err != nil || !valid {
			return "", NewDomainError(CodeInvalidCredentials, "emergency step-up totp failed")
		}
		return AuthFactorStepUp, nil
	case "webauthn":
		if webAuthn == nil {
			return "", NewDomainError(CodeInvalidCredentials, "webauthn step-up verifier unavailable")
		}
		valid, err := webAuthn(ctx, strings.TrimSpace(proof))
		if err != nil || !valid {
			return "", NewDomainError(CodeInvalidCredentials, "emergency step-up webauthn failed")
		}
		return AuthFactorStepUp, nil
	default:
		return "", NewDomainError(CodeInvalidCredentials, "unsupported X-Tone-StepUp factor")
	}
}

// VDIPoolClaims defines the signed master image seal claims for ephemeral VDI pools.
type VDIPoolClaims struct {
	Exp      int64    `json:"exp"`
	PoolID   string   `json:"pool_id"`
	TenantID string   `json:"tenant_id,omitempty"`
	IssuedAt int64    `json:"iat,omitempty"`
	VDICIDRs []string `json:"vdi_cidrs"`
}

// VDIPoolSeal wraps VDIPoolClaims in canonical {"claims":...,"sig":"<b64>"} format.
type VDIPoolSeal struct {
	RawClaims json.RawMessage `json:"claims"`
	Sig       string          `json:"sig"`
	Parsed    VDIPoolClaims   `json:"-"`
}

// SignVDIPoolSeal canonicalizes claims via RFC 8785 and signs with Ed25519.
func SignVDIPoolSeal(priv ed25519.PrivateKey, claims VDIPoolClaims) ([]byte, error) {
	if len(priv) != ed25519.PrivateKeySize {
		return nil, fmt.Errorf("invalid ed25519 private key")
	}
	if strings.TrimSpace(claims.PoolID) == "" || len(claims.VDICIDRs) == 0 {
		return nil, fmt.Errorf("pool_id and vdi_cidrs are required")
	}
	for _, c := range claims.VDICIDRs {
		if _, err := netip.ParsePrefix(strings.TrimSpace(c)); err != nil {
			return nil, fmt.Errorf("invalid cidr %q: %w", c, err)
		}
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
	return json.Marshal(struct {
		Claims json.RawMessage `json:"claims"`
		Sig    string          `json:"sig"`
	}{
		Claims: json.RawMessage(canon),
		Sig:    base64.StdEncoding.EncodeToString(sig),
	})
}

// VerifyVDIPoolSeal validates the Ed25519 signature and expiration of vdi_pool.seal against current time.
func VerifyVDIPoolSeal(pub ed25519.PublicKey, raw []byte) (VDIPoolSeal, error) {
	return VerifyVDIPoolSealAt(pub, raw, time.Now())
}

// VerifyVDIPoolSealAt validates the Ed25519 signature and expiration of vdi_pool.seal at now.
func VerifyVDIPoolSealAt(pub ed25519.PublicKey, raw []byte, now time.Time) (VDIPoolSeal, error) {
	if len(pub) != ed25519.PublicKeySize {
		return VDIPoolSeal{}, NewDomainError(CodePoPSignatureInvalid, "invalid seal public key")
	}
	var env struct {
		Claims    json.RawMessage `json:"claims"`
		Sig       string          `json:"sig"`
		SigLegacy []byte          `json:"sig_ed25519"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return VDIPoolSeal{}, WrapDomainError(CodePoPSignatureInvalid, "malformed vdi_pool.seal", err)
	}
	canon, err := CanonicalizeJSON(env.Claims)
	if err != nil {
		return VDIPoolSeal{}, WrapDomainError(CodePoPSignatureInvalid, "canonicalize vdi_pool.seal claims", err)
	}
	var sigBytes []byte
	sigStr := strings.TrimSpace(env.Sig)
	if sigStr != "" {
		sigBytes, err = decodeBase64Flexible(sigStr)
		if err != nil {
			return VDIPoolSeal{}, WrapDomainError(CodePoPSignatureInvalid, "decode vdi_pool.seal signature", err)
		}
	} else {
		sigBytes = env.SigLegacy
	}
	if !ed25519.Verify(pub, canon, sigBytes) {
		return VDIPoolSeal{}, NewDomainError(CodePoPSignatureInvalid, "vdi_pool.seal signature invalid")
	}
	var claims VDIPoolClaims
	if err := json.Unmarshal(canon, &claims); err != nil {
		return VDIPoolSeal{}, WrapDomainError(CodePoPSignatureInvalid, "decode vdi_pool.seal claims", err)
	}
	if now.IsZero() {
		now = time.Now()
	}
	if claims.Exp > 0 && now.UTC().Unix() > claims.Exp {
		return VDIPoolSeal{}, NewDomainError(CodePoPSignatureInvalid, "vdi_pool.seal expired")
	}
	return VDIPoolSeal{
		RawClaims: json.RawMessage(canon),
		Sig:       sigStr,
		Parsed:    claims,
	}, nil
}

func decodeBase64Flexible(s string) ([]byte, error) {
	for _, enc := range []*base64.Encoding{
		base64.StdEncoding,
		base64.RawStdEncoding,
		base64.URLEncoding,
		base64.RawURLEncoding,
	} {
		if b, err := enc.DecodeString(s); err == nil {
			return b, nil
		}
	}
	return nil, fmt.Errorf("invalid base64 payload")
}

// ComputeVDISlotKey deterministically hashes pool_id and hardware/VM ID into Hex(SHA256(pool_id + "|" + hw_id)).
func ComputeVDISlotKey(poolID, hwID string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(poolID) + "|" + strings.TrimSpace(hwID)))
	return hex.EncodeToString(sum[:])
}

// CheckIPInCIDRs checks whether ipStr falls inside any CIDR prefix in cidrs.
func CheckIPInCIDRs(ipStr string, cidrs []string) bool {
	addr, err := netip.ParseAddr(strings.TrimSpace(ipStr))
	if err != nil {
		return false
	}
	for _, raw := range cidrs {
		pfx, pErr := netip.ParsePrefix(strings.TrimSpace(raw))
		if pErr == nil && pfx.Contains(addr) {
			return true
		}
	}
	return false
}

// RecordVDIHeartbeat refreshes the 90s liveness lease for (tenant_id, slot_key).
func (g *PoPGuard) RecordVDIHeartbeat(ctx context.Context, tid, slotKey, deviceID, connID string) error {
	if g == nil || g.KV == nil {
		return nil
	}
	return g.KV.SetPX(ctx, vdiHeartbeatKey(tid, slotKey), deviceID+":"+connID, VDIHeartbeatTTL)
}

// ClearVDIHeartbeat clears liveness on graceful VDI logout/shutdown.
func (g *PoPGuard) ClearVDIHeartbeat(ctx context.Context, tid, slotKey string) error {
	if g == nil || g.KV == nil {
		return nil
	}
	return g.KV.Del(ctx, vdiHeartbeatKey(tid, slotKey))
}

// IsVDISlotLive reports true if the VDI slot currently holds a <90s heartbeat lease or live call/WSS.
func (g *PoPGuard) IsVDISlotLive(ctx context.Context, tid, slotKey string, activeSessionFn func(context.Context, string, string) bool) bool {
	if activeSessionFn != nil && activeSessionFn(ctx, tid, slotKey) {
		return true
	}
	if g != nil && g.KV != nil {
		if val, err := g.KV.Get(ctx, vdiHeartbeatKey(tid, slotKey)); err == nil && val != "" {
			return true
		}
	}
	return false
}

// VDIBindInput defines parameters for POST /api/v1/devices/vdi-bind.
type VDIBindInput struct {
	Edition         string
	TenantID        string
	ClientIP        string
	TenantCIDRs     []string
	SealPub         ed25519.PublicKey
	SealBytes       []byte
	HWID            string
	NewPubSPKI      []byte
	ActiveSessionFn func(context.Context, string, string) bool
}

// BindVDISlot enforces cloud ban, CIDR check, seal verification, live fence (409 vdi_slot_busy), and store rebind.
func (g *PoPGuard) BindVDISlot(ctx context.Context, st *store.Store, in VDIBindInput) (store.Device, error) {
	if in.Edition == "cloud" {
		return store.Device{}, NewDomainError(CodeVDIPoolDisabledOnCloud, "ephemeral VDI pool is disabled in cloud edition")
	}
	if st == nil {
		return store.Device{}, fmt.Errorf("nil store")
	}
	now := time.Now()
	if g != nil && g.NowFn != nil {
		now = g.NowFn()
	}
	sealEnv, err := VerifyVDIPoolSealAt(in.SealPub, in.SealBytes, now)
	if err != nil {
		return store.Device{}, err
	}
	claims := sealEnv.Parsed
	if claims.TenantID != "" && claims.TenantID != in.TenantID {
		return store.Device{}, NewDomainError(CodePoPSignatureInvalid, "vdi_pool.seal tenant mismatch")
	}
	if !CheckIPInCIDRs(in.ClientIP, claims.VDICIDRs) {
		return store.Device{}, NewDomainError(CodePoPSignatureInvalid, "client IP outside sealed vdi_cidrs")
	}
	if len(in.TenantCIDRs) > 0 && !CheckIPInCIDRs(in.ClientIP, in.TenantCIDRs) {
		return store.Device{}, NewDomainError(CodePoPSignatureInvalid, "client IP outside tenant vdi_cidrs")
	}
	if strings.TrimSpace(in.HWID) == "" || len(in.NewPubSPKI) == 0 {
		return store.Device{}, NewDomainError(CodePoPSignatureInvalid, "hw_id and pub_key required")
	}

	slotKey := ComputeVDISlotKey(claims.PoolID, in.HWID)
	live := g.IsVDISlotLive(ctx, in.TenantID, slotKey, in.ActiveSessionFn)
	fp := sha256.Sum256(in.NewPubSPKI)

	dev, err := st.RebindVDISlot(ctx, in.TenantID, store.VDIRebind{
		SlotKey:  slotKey,
		NewPub:   in.NewPubSPKI,
		FPSHA256: fp[:],
		IP:       in.ClientIP,
	}, live)
	if err != nil {
		if errors.Is(err, store.ErrVDISlotBusy) {
			return store.Device{}, WrapDomainError(CodeVDISlotBusy, "vdi slot holds active session", err)
		}
		if errors.Is(err, store.ErrDeviceQuota) {
			return store.Device{}, WrapDomainError(CodeDeviceQuotaExceeded, "vdi device quota exceeded", err)
		}
		if strings.Contains(err.Error(), "vdi_pool_disabled_on_cloud") {
			return store.Device{}, WrapDomainError(CodeVDIPoolDisabledOnCloud, "vdi pool disabled", err)
		}
		return store.Device{}, err
	}
	return dev, nil
}
