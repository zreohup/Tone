package auth

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"tone/internal/store"
)

const (
	JWTIssuer         = "toned"
	AccessTokenTTL    = 15 * time.Minute
	PwdResetTokenTTL  = 300 * time.Second
	AuthHotCacheTTL   = 30 * time.Second
	ScopeFull         = "full"
	ScopePwdResetOnly = "pwd_reset_only"
	PwdChangeAPIPath  = "/api/v1/auth/password/change"
)

// CnfClaim binds the token to the device's non-exportable public key SPKI thumbprint.
type CnfClaim struct {
	JKT string `json:"jkt"`
}

// Claims defines the frozen Ed25519 Access Token payload.
type Claims struct {
	Issuer    string   `json:"iss"`
	UserID    string   `json:"uid"`
	TenantID  string   `json:"tid"`
	Role      string   `json:"role"`
	DeviceID  string   `json:"did"`
	UVer      int      `json:"uver"`
	DVer      int      `json:"dver"`
	Scope     string   `json:"scope"`
	Cnf       CnfClaim `json:"cnf"`
	IssuedAt  int64    `json:"iat"`
	ExpiresAt int64    `json:"exp"`
	KeyID     string   `json:"-"`
}

type jwtHeader struct {
	Alg string `json:"alg"`
	Typ string `json:"typ"`
	Kid string `json:"kid"`
}

// IssueTokenInput configures access token issuance.
type IssueTokenInput struct {
	UserID        string
	TenantID      string
	Role          string
	DeviceID      string
	UVer          int
	DVer          int
	MustChangePwd bool
	DevicePubSPKI []byte
	Now           time.Time
}

// SPKIThumbprint returns Base64URL(SHA256(SPKI_DER_PubKey)).
func SPKIThumbprint(spkiDER []byte) string {
	sum := sha256.Sum256(spkiDER)
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// ECDSAPublicKeyJKT encodes an ECDSA public key to PKIX SPKI DER and returns its thumbprint.
func ECDSAPublicKeyJKT(pub *ecdsa.PublicKey) (string, error) {
	if pub == nil {
		return "", fmt.Errorf("nil ecdsa public key")
	}
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return "", fmt.Errorf("marshal spki: %w", err)
	}
	return SPKIThumbprint(der), nil
}

// TokenAuthority signs and rotates Ed25519 JWTs.
type TokenAuthority struct {
	mu      sync.RWMutex
	kid     string
	priv    ed25519.PrivateKey
	pubKeys map[string]ed25519.PublicKey
	nowFn   func() time.Time
}

// NewTokenAuthority builds an Ed25519 JWT issuer/verifier with initial signing key.
func NewTokenAuthority(kid string, priv ed25519.PrivateKey) (*TokenAuthority, error) {
	if strings.TrimSpace(kid) == "" {
		return nil, fmt.Errorf("kid is required")
	}
	if len(priv) != ed25519.PrivateKeySize {
		return nil, fmt.Errorf("invalid ed25519 private key length %d", len(priv))
	}
	pub := priv.Public().(ed25519.PublicKey)
	return &TokenAuthority{
		kid:     kid,
		priv:    append(ed25519.PrivateKey(nil), priv...),
		pubKeys: map[string]ed25519.PublicKey{kid: pub},
		nowFn:   time.Now,
	}, nil
}

// RotateKey promotes a new active signing key while retaining previous public keys for verification.
func (ta *TokenAuthority) RotateKey(kid string, priv ed25519.PrivateKey) error {
	if strings.TrimSpace(kid) == "" || len(priv) != ed25519.PrivateKeySize {
		return fmt.Errorf("invalid rotation key")
	}
	ta.mu.Lock()
	defer ta.mu.Unlock()
	pub := priv.Public().(ed25519.PublicKey)
	ta.kid = kid
	ta.priv = append(ed25519.PrivateKey(nil), priv...)
	ta.pubKeys[kid] = pub
	return nil
}

// AddVerifyKey registers an additional Ed25519 public key by kid.
func (ta *TokenAuthority) AddVerifyKey(kid string, pub ed25519.PublicKey) {
	ta.mu.Lock()
	defer ta.mu.Unlock()
	ta.pubKeys[kid] = append(ed25519.PublicKey(nil), pub...)
}

// IssueAccessToken signs a 15m normal token or 300s pwd_reset_only token.
func (ta *TokenAuthority) IssueAccessToken(in IssueTokenInput) (string, Claims, error) {
	if strings.TrimSpace(in.UserID) == "" || strings.TrimSpace(in.TenantID) == "" ||
		strings.TrimSpace(in.DeviceID) == "" || !ValidRole(in.Role) {
		return "", Claims{}, NewDomainError(CodeInvalidCredentials, "incomplete token claims")
	}
	if len(in.DevicePubSPKI) == 0 {
		return "", Claims{}, NewDomainError(CodePoPSignatureInvalid, "device public key required for cnf.jkt")
	}
	now := in.Now
	if now.IsZero() {
		now = ta.nowFn()
	}
	ttl := AccessTokenTTL
	scope := ScopeFull
	if in.MustChangePwd {
		ttl = PwdResetTokenTTL
		scope = ScopePwdResetOnly
	}
	iat := now.UTC().Unix()
	claims := Claims{
		Issuer:    JWTIssuer,
		UserID:    in.UserID,
		TenantID:  in.TenantID,
		Role:      in.Role,
		DeviceID:  in.DeviceID,
		UVer:      in.UVer,
		DVer:      in.DVer,
		Scope:     scope,
		Cnf:       CnfClaim{JKT: SPKIThumbprint(in.DevicePubSPKI)},
		IssuedAt:  iat,
		ExpiresAt: iat + int64(ttl.Seconds()),
	}

	ta.mu.RLock()
	kid := ta.kid
	priv := ta.priv
	ta.mu.RUnlock()

	hdrBytes, err := json.Marshal(jwtHeader{Alg: "EdDSA", Typ: "JWT", Kid: kid})
	if err != nil {
		return "", Claims{}, err
	}
	payloadBytes, err := json.Marshal(claims)
	if err != nil {
		return "", Claims{}, err
	}
	signingInput := base64.RawURLEncoding.EncodeToString(hdrBytes) + "." +
		base64.RawURLEncoding.EncodeToString(payloadBytes)
	sig := ed25519.Sign(priv, []byte(signingInput))
	claims.KeyID = kid
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig), claims, nil
}

// ParseAndVerify verifies signature, algorithm, issuer, and timestamps without remote cache lookup.
func (ta *TokenAuthority) ParseAndVerify(token string, now time.Time) (Claims, error) {
	parts := strings.Split(strings.TrimSpace(token), ".")
	if len(parts) != 3 {
		return Claims{}, NewDomainError(CodeSessionRevoked, "malformed jwt")
	}
	hdrRaw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return Claims{}, NewDomainError(CodeSessionRevoked, "invalid jwt header encoding")
	}
	var hdr jwtHeader
	if err := json.Unmarshal(hdrRaw, &hdr); err != nil || hdr.Alg != "EdDSA" || hdr.Kid == "" {
		return Claims{}, NewDomainError(CodeSessionRevoked, "unsupported jwt header")
	}

	ta.mu.RLock()
	pub, ok := ta.pubKeys[hdr.Kid]
	ta.mu.RUnlock()
	if !ok || len(pub) != ed25519.PublicKeySize {
		return Claims{}, NewDomainError(CodeSessionRevoked, "unknown jwt signing key")
	}

	sigRaw, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return Claims{}, NewDomainError(CodeSessionRevoked, "invalid jwt signature encoding")
	}
	signingInput := parts[0] + "." + parts[1]
	if !ed25519.Verify(pub, []byte(signingInput), sigRaw) {
		return Claims{}, NewDomainError(CodeSessionRevoked, "jwt signature verification failed")
	}

	payloadRaw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return Claims{}, NewDomainError(CodeSessionRevoked, "invalid jwt payload encoding")
	}
	var claims Claims
	if err := json.Unmarshal(payloadRaw, &claims); err != nil {
		return Claims{}, NewDomainError(CodeSessionRevoked, "malformed jwt claims")
	}
	if claims.Issuer != JWTIssuer || claims.UserID == "" || claims.TenantID == "" || claims.DeviceID == "" {
		return Claims{}, NewDomainError(CodeSessionRevoked, "invalid jwt identity claims")
	}
	if now.IsZero() {
		now = ta.nowFn()
	}
	nowUnix := now.UTC().Unix()
	if claims.ExpiresAt <= nowUnix {
		return Claims{}, NewDomainError(CodeSessionRevoked, "access token expired")
	}
	if claims.IssuedAt > nowUnix+60 {
		return Claims{}, NewDomainError(CodeSessionRevoked, "access token issued in future")
	}
	claims.KeyID = hdr.Kid
	return claims, nil
}

// UserAuthState mirrors users.auth_ver & users.status for live revocation.
type UserAuthState struct {
	AuthVer int
	Status  string
}

// DeviceAuthState mirrors devices.sess_ver, status, and pub_key.
type DeviceAuthState struct {
	SessVer int
	Status  string
	PubKey  []byte
}

// StateBackend loads authoritative user, device, and tenant states on Redis cache miss.
type StateBackend interface {
	GetUserAuthState(ctx context.Context, tenantID, userID string) (UserAuthState, error)
	GetDeviceAuthState(ctx context.Context, tenantID, deviceID string) (DeviceAuthState, error)
	GetTenantStatus(ctx context.Context, tenantID string) (string, error)
}

// StoreStateBackend adapts *store.Store to StateBackend.
type StoreStateBackend struct {
	Store *store.Store
}

// GetUserAuthState fetches user auth_ver and status from Store inside tenant RLS scope.
func (b *StoreStateBackend) GetUserAuthState(ctx context.Context, tenantID, userID string) (UserAuthState, error) {
	if b == nil || b.Store == nil {
		return UserAuthState{}, fmt.Errorf("nil store backend")
	}
	users, err := b.Store.ListUsers(ctx, tenantID, store.UserFilter{Limit: 500})
	if err != nil {
		return UserAuthState{}, err
	}
	for _, u := range users {
		if u.ID == userID {
			return UserAuthState{AuthVer: u.AuthVer, Status: u.Status}, nil
		}
	}
	return UserAuthState{}, store.ErrNotFound
}

// GetDeviceAuthState fetches device sess_ver, status, and pub_key via tone_sys.
func (b *StoreStateBackend) GetDeviceAuthState(ctx context.Context, tenantID, deviceID string) (DeviceAuthState, error) {
	if b == nil || b.Store == nil {
		return DeviceAuthState{}, fmt.Errorf("nil store backend")
	}
	dev, err := b.Store.VerifyDevice(ctx, tenantID, deviceID)
	if err != nil {
		return DeviceAuthState{}, err
	}
	return DeviceAuthState{SessVer: dev.SessVer, Status: dev.Status, PubKey: dev.PubKey}, nil
}

// GetTenantStatus fetches tenants.status inside RLS scope.
func (b *StoreStateBackend) GetTenantStatus(ctx context.Context, tenantID string) (string, error) {
	if b == nil || b.Store == nil {
		return "", fmt.Errorf("nil store backend")
	}
	t, err := b.Store.GetTenant(ctx, tenantID)
	if err != nil {
		return "", err
	}
	return t.Status, nil
}

// TokenGate verifies Ed25519 JWTs, pwd_reset_only scope locks, and 30s Redis live versions.
type TokenGate struct {
	Auth    *TokenAuthority
	KV      KV
	Backend StateBackend
	NowFn   func() time.Time
}

// NewTokenGate constructs a TokenGate backed by KV hot cache and StateBackend.
func NewTokenGate(auth *TokenAuthority, kv KV, backend StateBackend) *TokenGate {
	return &TokenGate{
		Auth:    auth,
		KV:      kv,
		Backend: backend,
		NowFn:   time.Now,
	}
}

func userVerCacheKey(tid, uid string) string { return "tone:uver:" + tid + ":" + uid }
func devVerCacheKey(tid, did string) string  { return "tone:dver:" + tid + ":" + did }
func tenantStatKey(tid string) string        { return "tone:tstatus:" + tid }

// VerifyAccessToken validates signature, scope gate, uver, dver, and tenant status.
func (g *TokenGate) VerifyAccessToken(ctx context.Context, token, requestPath string) (Claims, error) {
	if g == nil || g.Auth == nil {
		return Claims{}, NewDomainError(CodeSessionRevoked, "token verifier unavailable")
	}
	now := time.Now()
	if g.NowFn != nil {
		now = g.NowFn()
	}
	claims, err := g.Auth.ParseAndVerify(token, now)
	if err != nil {
		return Claims{}, err
	}
	if claims.Scope == ScopePwdResetOnly && requestPath != "" && requestPath != PwdChangeAPIPath {
		return Claims{}, NewDomainError(CodePasswordChangeRequired, "password change required before accessing resources")
	}

	if g.KV == nil && g.Backend == nil {
		return claims, nil
	}

	uState, err := g.loadUserState(ctx, claims.TenantID, claims.UserID)
	if err != nil {
		return Claims{}, NewDomainError(CodeSessionRevoked, "user session unavailable")
	}
	if uState.Status != "active" || uState.AuthVer != claims.UVer {
		return Claims{}, NewDomainError(CodeSessionRevoked, "user auth version invalidated")
	}

	dState, err := g.loadDeviceState(ctx, claims.TenantID, claims.DeviceID)
	if err != nil {
		return Claims{}, NewDomainError(CodeSessionRevoked, "device session unavailable")
	}
	if dState.Status == "revoked" {
		return Claims{}, NewDomainError(CodeDeviceRevoked, "device revoked")
	}
	if dState.Status != "active" || dState.SessVer != claims.DVer {
		return Claims{}, NewDomainError(CodeSessionRevoked, "device session invalidated")
	}

	tStatus, err := g.loadTenantStatus(ctx, claims.TenantID)
	if err != nil || tStatus != "active" {
		return Claims{}, NewDomainError(CodeSessionRevoked, "tenant inactive or suspended")
	}
	return claims, nil
}

// RevokeUser pushes the incremented auth_ver or disabled status into Redis immediately (<50ms).
func (g *TokenGate) RevokeUser(ctx context.Context, tid, uid string, newAuthVer int, status string) error {
	if g.KV == nil {
		return nil
	}
	if status == "" {
		status = "active"
	}
	return g.KV.SetPX(ctx, userVerCacheKey(tid, uid), fmt.Sprintf("%d:%s", newAuthVer, status), AuthHotCacheTTL)
}

// RevokeDevice pushes incremented sess_ver or revoked status into Redis immediately (<50ms).
func (g *TokenGate) RevokeDevice(ctx context.Context, tid, did string, newSessVer int, status string) error {
	if g.KV == nil {
		return nil
	}
	if status == "" {
		status = "revoked"
	}
	return g.KV.SetPX(ctx, devVerCacheKey(tid, did), fmt.Sprintf("%d:%s", newSessVer, status), AuthHotCacheTTL)
}

// RevokeTenant pushes suspended tenant status into Redis immediately (<50ms).
func (g *TokenGate) RevokeTenant(ctx context.Context, tid, status string) error {
	if g.KV == nil {
		return nil
	}
	if status == "" {
		status = "suspended"
	}
	return g.KV.SetPX(ctx, tenantStatKey(tid), status, AuthHotCacheTTL)
}

func (g *TokenGate) loadUserState(ctx context.Context, tid, uid string) (UserAuthState, error) {
	if g.KV != nil {
		if cached, err := g.KV.Get(ctx, userVerCacheKey(tid, uid)); err == nil {
			if st, ok := parseVerStat(cached); ok {
				return UserAuthState{AuthVer: st.ver, Status: st.status}, nil
			}
		}
	}
	if g.Backend == nil {
		return UserAuthState{}, errors.New("state backend unconfigured")
	}
	st, err := g.Backend.GetUserAuthState(ctx, tid, uid)
	if err != nil {
		return UserAuthState{}, err
	}
	if g.KV != nil {
		_ = g.KV.SetPX(ctx, userVerCacheKey(tid, uid), fmt.Sprintf("%d:%s", st.AuthVer, st.Status), AuthHotCacheTTL)
	}
	return st, nil
}

func (g *TokenGate) loadDeviceState(ctx context.Context, tid, did string) (DeviceAuthState, error) {
	if g.KV != nil {
		if cached, err := g.KV.Get(ctx, devVerCacheKey(tid, did)); err == nil {
			if st, ok := parseVerStat(cached); ok {
				return DeviceAuthState{SessVer: st.ver, Status: st.status}, nil
			}
		}
	}
	if g.Backend == nil {
		return DeviceAuthState{}, errors.New("state backend unconfigured")
	}
	st, err := g.Backend.GetDeviceAuthState(ctx, tid, did)
	if err != nil {
		return DeviceAuthState{}, err
	}
	if g.KV != nil {
		_ = g.KV.SetPX(ctx, devVerCacheKey(tid, did), fmt.Sprintf("%d:%s", st.SessVer, st.Status), AuthHotCacheTTL)
	}
	return st, nil
}

func (g *TokenGate) loadTenantStatus(ctx context.Context, tid string) (string, error) {
	if g.KV != nil {
		if cached, err := g.KV.Get(ctx, tenantStatKey(tid)); err == nil && cached != "" {
			return cached, nil
		}
	}
	if g.Backend == nil {
		return "", errors.New("state backend unconfigured")
	}
	status, err := g.Backend.GetTenantStatus(ctx, tid)
	if err != nil {
		return "", err
	}
	if g.KV != nil {
		_ = g.KV.SetPX(ctx, tenantStatKey(tid), status, AuthHotCacheTTL)
	}
	return status, nil
}

type verStat struct {
	ver    int
	status string
}

func parseVerStat(raw string) (verStat, bool) {
	vStr, st, ok := strings.Cut(strings.TrimSpace(raw), ":")
	if !ok {
		v, err := strconv.Atoi(strings.TrimSpace(raw))
		if err != nil {
			return verStat{}, false
		}
		return verStat{ver: v, status: "active"}, true
	}
	v, err := strconv.Atoi(vStr)
	if err != nil {
		return verStat{}, false
	}
	if st == "" {
		st = "active"
	}
	return verStat{ver: v, status: st}, true
}
