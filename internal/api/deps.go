package api

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/argon2"
	"golang.org/x/sync/singleflight"

	"tone/internal/auth"
	"tone/internal/kb"
	"tone/internal/llm"
	"tone/internal/mcp"
	"tone/internal/outbox"
	"tone/internal/seal"
	"tone/internal/speech"
	"tone/internal/store"
	"tone/internal/tenant"
)

const (
	EditionOnPrem = "onprem"
	EditionCloud  = "cloud"

	DefaultBootstrapTokenPath = "/var/lib/tone/bootstrap.token"
	DefaultMaxStreamSlots     = 2
	StreamChunkBytes          = 64 * 1024 // 64KB = 2.0s 8kHz stereo PCM
)

// Claims represents the Ed25519 JWT payload defined in specs/02-auth-rea.md.
type Claims struct {
	Iss   string    `json:"iss"`
	UID   string    `json:"uid"`
	TID   string    `json:"tid"`
	Role  string    `json:"role"`
	DID   string    `json:"did"`
	UVer  int       `json:"uver"`
	DVer  int       `json:"dver"`
	Scope string    `json:"scope"`
	Cnf   CnfClaim  `json:"cnf"`
	IAT   int64     `json:"iat"`
	EXP   int64     `json:"exp"`
}

// CnfClaim binds the JWT to the device's SPKI DER public key SHA-256 thumbprint.
type CnfClaim struct {
	JKT string `json:"jkt"`
}

// TokenPair holds issued access and refresh tokens.
type TokenPair struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int    `json:"expires_in"`
}

// SeatResult describes the outcome of Redis seat N acquisition.
type SeatResult struct {
	SeatState       string `json:"seat_state"`
	EvictedDeviceID string `json:"evicted_device_id,omitempty"`
	EvictedConnID   string `json:"evicted_conn_id,omitempty"`
}

// RTCCreds holds short-lived Kamailio/TURN credentials.
type RTCCreds struct {
	SIPURI        string   `json:"sip_uri"`
	SIPWSURL      string   `json:"sip_ws_url"`
	EphemeralUser string   `json:"ephemeral_user"`
	EphemeralPass string   `json:"ephemeral_pass"`
	TTLSec        int      `json:"ttl_sec"`
	TURNServers   []string `json:"turn_servers"`
}

// SealVerifyResult describes the outcome of tone.seal.v2 offline verification.
type SealVerifyResult struct {
	Valid       bool   `json:"valid"`
	TenantTag16 uint16 `json:"tenant_tag16"`
	WMTag32     int32  `json:"wm_tag32"`
	CallID      string `json:"call_id,omitempty"`
	Reason      string `json:"reason,omitempty"`
}

// SandboxBinding binds a dynamic vst_<tid>_<nonce> credential to a tenant sandbox IP.
type SandboxBinding struct {
	Token      string
	TenantID   string
	ExpectedIP string
	PackCode   string
	KBSpaceID  int64
}

// PoPError carries canonical HTTP status + code when X-Tone-PoP validation fails.
type PoPError struct {
	Status  int
	Code    string
	Message string
}

func (e *PoPError) Error() string { return e.Code + ": " + e.Message }

// StreamError carries canonical HTTP status + code when 4D audio guard rejects a chunk.
type StreamError struct {
	Status  int
	Code    string
	Message string
}

func (e *StreamError) Error() string { return e.Code + ": " + e.Message }

// --- Clean DI interfaces for Wave 1 / Wave 2 integration ---

// AuthGate handles JWT issuance/verification, Argon2id, TOTP, Step-up MFA, and X-Tone-PoP.
type AuthGate interface {
	VerifyJWT(ctx context.Context, token string) (*Claims, error)
	IssueTokens(ctx context.Context, cand store.AuthCandidate, dev store.Device, jkt, scope string) (TokenPair, error)
	VerifyPassword(password, hash string) bool
	HashPassword(password string) (string, error)
	VerifyTOTP(secretEnc []byte, code string) bool
	EncryptTOTP(secret string) ([]byte, error)
	VerifyStepUp(ctx context.Context, tenantID, userID, headerVal string) (authFactor string, ok bool)
	CheckPoP(ctx context.Context, r *http.Request, claims *Claims, dev store.Device, body []byte, activeConnID string, allowBootstrap bool) error
	VerifyChallengeSig(pubDER []byte, challenge, sigB64 string) error
}

// SeatGate manages Redis concurrent seat N leases, VDI live fences, and call claim locks.
type SeatGate interface {
	AcquireOrRenewSeat(ctx context.Context, tenantID, userID, deviceID, connID string, maxSeats int) (SeatResult, error)
	ReleaseSeat(ctx context.Context, tenantID, userID, deviceID string) error
	IsSlotLive(ctx context.Context, tenantID, slotKey string) (bool, error)
	MarkSlotHeartbeat(ctx context.Context, tenantID, slotKey string) error
	ClaimCall(ctx context.Context, callID, userID string, ttl time.Duration) (bool, error)
	SetUnlockPIN(ctx context.Context, tenantID, deviceID, userID, pin string, ttl time.Duration) error
	VerifyUnlockPIN(ctx context.Context, tenantID, deviceID, userID, pin string) (bool, error)
}

// StreamGuard enforces 4-dimensional anti-scraping protection on /api/v1/calls/:id/stream.
type StreamGuard interface {
	AuthorizeChunk(ctx context.Context, tenantID, userID, connID, callID string, durationSec, chunkIdx int, wailsFocused bool) (streamKey []byte, err error)
	RecordStepUpResult(ctx context.Context, tenantID, userID, deviceID string, passed bool) error
}

// LicenseGate validates offline .lic blobs, outbound restrictions, and ClampClock sync.
type LicenseGate interface {
	Parse(tenantID, licBase64 string) (store.License, error)
	ParseAndActivate(ctx context.Context, tenantID, licBase64 string) (store.License, error)
	IsOutboundRestricted(ctx context.Context, tenantID string) (bool, error)
	SyncClock(ctx context.Context, tenantID string, wallNow time.Time, monoDeltaMS int64) (store.ClockSyncResult, error)
}

// BillingGate controls pre-freeze and settlement for cloud call leases.
type BillingGate interface {
	AcquireCallLease(ctx context.Context, tenantID, callID string, micros int64, emergency bool) (store.LeaseReceipt, error)
	SettleCallLease(ctx context.Context, tenantID, callID string, micros int64) error
}

// MediaBridge connects API actions to FreeSWITCH/Kamailio/coturn media control.
type MediaBridge interface {
	BridgeCall(ctx context.Context, tenantID, callID, agentUserID string) error
	DisconnectAI(callID string) error
	KickSIPUser(ctx context.Context, tenantID, userID, deviceID string) error
	IssueRTCCreds(ctx context.Context, tenantID, userID, deviceID string, ttl time.Duration) (RTCCreds, error)
}

// SealVerifier verifies tone.seal.v2 offline judicial evidence packages.
type SealVerifier interface {
	VerifyRecording(ctx context.Context, tenantID string, wavBytes []byte, manifest json.RawMessage) (SealVerifyResult, error)
}

// SandboxGate resolves sandbox tokens, decrypts ephemeral .tonepack prompts, and forwards LLM/KB calls.
type SandboxGate interface {
	LookupByToken(ctx context.Context, token string) (SandboxBinding, bool)
	DecryptPackPrompt(ctx context.Context, tenantID, packCode string) ([]byte, error)
	ForwardChat(ctx context.Context, tenantID string, prompt []byte, body []byte, w http.ResponseWriter, r *http.Request) error
}

// OIDCProvider describes an enabled external SSO provider advertised by /api/v1/auth/providers.
type OIDCProvider struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	AuthURL string `json:"auth_url"`
}

// Config configures the multi-port Tone HTTP/WebSocket Portal.
type Config struct {
	Edition            string
	WebDistDir         string
	OpsEnabled         *bool
	TLSCertSHA256      string
	CACertPath         string
	CACertPEM          []byte
	OIDCProviders      []OIDCProvider
	LoopbackWSHandler  http.Handler
	LicenseSignPriv    ed25519.PrivateKey
	TTSPreviewFn       func(ctx context.Context, tenantID, voiceID, text string) ([]byte, error)
	VoiceRefCache      *speech.VoiceRefCache
	Vault              *seal.Vault
	Store              *store.Store
	KV                 KVStore
	Auth               AuthGate
	Seats              SeatGate
	StreamGuard        StreamGuard
	Licenses           LicenseGate
	Billing            BillingGate
	Media              MediaBridge
	Seal               SealVerifier
	Sandbox            SandboxGate
	MCP                *mcp.Gateway
	KB                 *kb.Client
	BotClient          *outbox.DSBotClient
	Runner             *outbox.RunnerClient
	LLM                llm.Source
	BrandName          string
	BrandLogoURL       string
	MinClientVer       string
	BootstrapTokenPath string
	DSBotWebBaseURL    string
	BotAttachSecret    []byte
	ProvisionHMACKey   []byte
	WeKnoraBaseURL     string
	WeKnoraAPIKey      string
	SandboxCIDRs       []string
	DefaultVDICIDRs    []string
	VDISealPubKey      ed25519.PublicKey
	JWTSigningPriv     ed25519.PrivateKey
	TOTPEncKey         []byte
	SIPSecret               []byte
	SecondarySIPSecrets     [][]byte
	SIPDomain               string
	SIPWSURL                string
	TURNServers             []string
	KamailioRPCURL          string
	LicensePubKey           ed25519.PublicKey
	SecondaryLicensePubKeys []ed25519.PublicKey
	RunnerSecret            string
	MediaWSHandler          http.Handler
	VoicePool               *VoicePool
	VoiceVault              *VoiceVault
	VoiceRelayBaseURL       string
	WebAuthnVerifier        func(context.Context, string) bool
	AudioBaseDir            string
	OpsTenantID             string
	DiagCooldown            time.Duration
	HostAnchor              string
	Hostname                string
	DiagBotSpec             outbox.EnsureGroupSpec
	DiagGroupProvider       func(context.Context, string) (string, error)
	DiagRunner              func(context.Context, string) (DiagRunResult, error)
	QueueLive               QueueLiveProvider
	Now                     func() time.Time
}

// ParseLicensePubKeys parses comma-separated hex-encoded Ed25519 public keys (primary,secondary,...).
func ParseLicensePubKeys(raw string) (ed25519.PublicKey, []ed25519.PublicKey) {
	var all []ed25519.PublicKey
	for _, part := range strings.Split(raw, ",") {
		pkHex := strings.TrimSpace(part)
		if pkHex == "" {
			continue
		}
		if dec, err := hex.DecodeString(pkHex); err == nil && len(dec) == ed25519.PublicKeySize {
			all = append(all, ed25519.PublicKey(dec))
		}
	}
	if len(all) == 0 {
		return nil, nil
	}
	return all[0], all[1:]
}

// ParseSIPSecrets parses comma-separated SIP HMAC secrets (primary,secondary,...).
func ParseSIPSecrets(raw string) ([]byte, [][]byte) {
	var all [][]byte
	for _, part := range strings.Split(raw, ",") {
		s := strings.TrimSpace(part)
		if s == "" {
			continue
		}
		all = append(all, []byte(s))
	}
	if len(all) == 0 {
		return nil, nil
	}
	return all[0], all[1:]
}

// Portal hosts all 4 gateway planes (:8080 main, :8081 ops, :18080 sandbox proxy, and WSS hub).
type Portal struct {
	cfg             Config
	edition         string
	vault           *seal.Vault
	netPolicy       seal.NetPolicy
	store           *store.Store
	kv              KVStore
	auth            AuthGate
	seats           SeatGate
	streamGuard     StreamGuard
	licenses        LicenseGate
	billing         BillingGate
	media           MediaBridge
	seal            SealVerifier
	sandbox         SandboxGate
	mcp             *mcp.Gateway
	kb              *kb.Client
	botClient       *outbox.DSBotClient
	runner          *outbox.RunnerClient
	voicePool       *VoicePool
	voiceVault      *VoiceVault
	voiceRefCache   *speech.VoiceRefCache
	hub             *WSHub
	httpClient      *http.Client
	sandboxNets     []*net.IPNet
	vdiNets         []*net.IPNet
	botAttachSecret []byte
	runnerSecret    string
	nowFn           func() time.Time
	opsTID          string
	diagCooldown    time.Duration
	hostAnchor      string
	diagSF          singleflight.Group
	diagCacheMu      sync.RWMutex
	diagGroupCache   map[string]string
	diagSilenceCache map[string]time.Time
	diagLimiter      *preAuthDiagLimiter
	diagProbesMu     sync.RWMutex
	diagLastProbes  map[string][]DiagProbe
	diagLastCheck   map[string]time.Time
	diagMem         *memDiagStore
	queueLiveMu     sync.RWMutex
	queueLive       QueueLiveProvider
	mainMux         http.Handler
	opsMux          http.Handler
	proxyMux        http.Handler
}

// NewPortal initializes a Portal wired with production defaults for any unset gate.
func NewPortal(cfg Config) (*Portal, error) {
	ed := strings.ToLower(strings.TrimSpace(cfg.Edition))
	if ed == "" {
		ed = EditionOnPrem
	}
	if ed != EditionOnPrem && ed != EditionCloud {
		return nil, fmt.Errorf("api: invalid edition %q", cfg.Edition)
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	kv := cfg.KV
	if kv == nil {
		kv = NewMemKV(nowFn)
	}
	if strings.TrimSpace(cfg.WebDistDir) == "" {
		cfg.WebDistDir = strings.TrimSpace(os.Getenv("TONE_WEB_DIR"))
	}
	if strings.TrimSpace(cfg.BootstrapTokenPath) == "" {
		cfg.BootstrapTokenPath = DefaultBootstrapTokenPath
	}
	if strings.TrimSpace(cfg.DSBotWebBaseURL) == "" {
		cfg.DSBotWebBaseURL = "http://127.0.0.1:3080"
	}
	if strings.TrimSpace(cfg.BrandName) == "" {
		cfg.BrandName = "Tone"
	}
	if strings.TrimSpace(cfg.MinClientVer) == "" {
		cfg.MinClientVer = "3.0.0"
	}

	vault := cfg.Vault
	if vault == nil {
		if cfg.Store != nil {
			loaded, vErr := seal.EnsureOrLoadVault("")
			if vErr != nil {
				return nil, fmt.Errorf("api: ensure seal vault: %w", vErr)
			}
			vault = loaded
		} else if loaded, vErr := seal.LoadVault(""); vErr == nil {
			vault = loaded
		} else {
			ephemeralKey := make([]byte, 32)
			_, _ = rand.Read(ephemeralKey)
			if v, nErr := seal.NewVault(ephemeralKey, nil); nErr == nil {
				vault = v
			}
			clear(ephemeralKey)
		}
	}

	if len(cfg.BotAttachSecret) == 0 {
		b := make([]byte, 32)
		if _, err := rand.Read(b); err != nil {
			return nil, fmt.Errorf("api: bot attachment secret: %w", err)
		}
		cfg.BotAttachSecret = b
	}
	if len(cfg.TOTPEncKey) == 0 {
		if vault != nil {
			dk, err := vault.DeriveSubkey(seal.PurposeTOTPAES256, 32)
			if err != nil {
				return nil, fmt.Errorf("api: derive totp key: %w", err)
			}
			cfg.TOTPEncKey = dk
		} else {
			b := make([]byte, 32)
			if _, err := rand.Read(b); err != nil {
				return nil, fmt.Errorf("api: totp key: %w", err)
			}
			cfg.TOTPEncKey = b
		}
	}
	if len(cfg.JWTSigningPriv) == 0 {
		if vault != nil {
			seed, err := vault.DeriveSubkey(seal.PurposeJWTEd25519, ed25519.SeedSize)
			if err != nil {
				return nil, fmt.Errorf("api: derive jwt keypair: %w", err)
			}
			cfg.JWTSigningPriv = ed25519.NewKeyFromSeed(seed)
			clear(seed)
		} else {
			_, priv, err := ed25519.GenerateKey(rand.Reader)
			if err != nil {
				return nil, fmt.Errorf("api: generate jwt keypair: %w", err)
			}
			cfg.JWTSigningPriv = priv
		}
	}
	if len(cfg.LicenseSignPriv) == 0 && vault != nil {
		seed, err := vault.DeriveSubkey(seal.PurposeLicEd25519, ed25519.SeedSize)
		if err != nil {
			return nil, fmt.Errorf("api: derive license keypair: %w", err)
		}
		cfg.LicenseSignPriv = ed25519.NewKeyFromSeed(seed)
		clear(seed)
	}
	secondarySIPSecrets := append([][]byte(nil), cfg.SecondarySIPSecrets...)
	if len(cfg.SIPSecret) > 0 && bytes.Contains(cfg.SIPSecret, []byte(",")) {
		prim, secs := ParseSIPSecrets(string(cfg.SIPSecret))
		if len(prim) > 0 {
			cfg.SIPSecret = prim
			secondarySIPSecrets = append(secondarySIPSecrets, secs...)
		}
	}
	if len(cfg.SIPSecret) == 0 {
		if envSIP := strings.TrimSpace(os.Getenv("TONE_SIP_SECRET")); envSIP != "" {
			prim, secs := ParseSIPSecrets(envSIP)
			cfg.SIPSecret = prim
			secondarySIPSecrets = append(secondarySIPSecrets, secs...)
		}
	}
	if len(cfg.SIPSecret) == 0 {
		b := make([]byte, 32)
		if _, err := rand.Read(b); err != nil {
			return nil, fmt.Errorf("api: sip secret: %w", err)
		}
		cfg.SIPSecret = b
	}
	var licensePubKeys []ed25519.PublicKey
	appendUniqueKey := func(k ed25519.PublicKey) {
		if len(k) != ed25519.PublicKeySize {
			return
		}
		for _, existing := range licensePubKeys {
			if bytes.Equal(existing, k) {
				return
			}
		}
		licensePubKeys = append(licensePubKeys, k)
	}
	appendUniqueKey(cfg.LicensePubKey)
	for _, sk := range cfg.SecondaryLicensePubKeys {
		appendUniqueKey(sk)
	}
	if envLic := strings.TrimSpace(os.Getenv("TONE_LICENSE_PUBKEY_HEX")); envLic != "" {
		prim, secs := ParseLicensePubKeys(envLic)
		appendUniqueKey(prim)
		for _, sk := range secs {
			appendUniqueKey(sk)
		}
	}
	if len(cfg.LicenseSignPriv) == ed25519.PrivateKeySize {
		if pub, ok := cfg.LicenseSignPriv.Public().(ed25519.PublicKey); ok {
			appendUniqueKey(pub)
		}
	}
	runnerSecret := strings.TrimSpace(cfg.RunnerSecret)
	if runnerSecret == "" {
		runnerSecret = strings.TrimSpace(os.Getenv("TONE_RUNNER_SECRET"))
	}

	opsTID := nonEmptyOr(cfg.OpsTenantID, os.Getenv("TONE_OPS_TENANT_ID"))
	if opsTID == "" || opsTID == "local" {
		opsTID = "ops"
	}
	diagCooldown := cfg.DiagCooldown
	if diagCooldown <= 0 {
		diagCooldown = 15 * time.Minute
	}
	hostAnchor := nonEmptyOr(cfg.HostAnchor, cfg.Hostname)
	if hostAnchor == "" {
		hostAnchor = defaultDiagHostname()
	}

	voiceRefCache := cfg.VoiceRefCache
	if voiceRefCache == nil {
		voiceRefCache = speech.NewVoiceRefCache(128, 32<<20)
	}

	p := &Portal{
		cfg:             cfg,
		edition:         ed,
		vault:           vault,
		netPolicy:       seal.DefaultNetPolicy(ed),
		store:           cfg.Store,
		kv:              kv,
		mcp:             cfg.MCP,
		kb:              cfg.KB,
		botClient:       cfg.BotClient,
		runner:          cfg.Runner,
		voiceRefCache:   voiceRefCache,
		httpClient:      &http.Client{Timeout: 15 * time.Second},
		botAttachSecret: cfg.BotAttachSecret,
		runnerSecret:    runnerSecret,
		nowFn:           nowFn,
		opsTID:          opsTID,
		diagCooldown:    diagCooldown,
		hostAnchor:      hostAnchor,
		diagGroupCache:   make(map[string]string),
		diagSilenceCache: make(map[string]time.Time),
		diagLimiter:      newPreAuthDiagLimiter(nowFn),
		diagLastProbes:   make(map[string][]DiagProbe),
		diagLastCheck:   make(map[string]time.Time),
		diagMem:         newMemDiagStore(nowFn),
	}

	cidrs := cfg.SandboxCIDRs
	if len(cidrs) == 0 {
		cidrs = []string{"10.240.0.0/16"}
	}
	for _, raw := range cidrs {
		if _, ipNet, err := net.ParseCIDR(strings.TrimSpace(raw)); err == nil {
			p.sandboxNets = append(p.sandboxNets, ipNet)
		}
	}
	for _, raw := range cfg.DefaultVDICIDRs {
		if _, ipNet, err := net.ParseCIDR(strings.TrimSpace(raw)); err == nil {
			p.vdiNets = append(p.vdiNets, ipNet)
		}
	}

	p.hub = NewWSHub(kv, nowFn)
	if cfg.VoicePool != nil {
		p.voicePool = cfg.VoicePool
	} else {
		vp := NewVoicePool(kv)
		vp.SetNow(nowFn)
		p.voicePool = vp
	}
	if cfg.VoiceVault != nil {
		p.voiceVault = cfg.VoiceVault
	} else {
		p.voiceVault = LoadVoiceVaultFromEnv()
	}
	if cfg.Auth != nil {
		p.auth = cfg.Auth
	} else {
		ag := NewTokenAuth(cfg.JWTSigningPriv, cfg.TOTPEncKey, kv, nowFn)
		ag.store = cfg.Store
		ag.webAuthnVerifier = cfg.WebAuthnVerifier
		p.auth = ag
	}
	if cfg.Seats != nil {
		p.seats = cfg.Seats
	} else {
		ss := NewSeatStore(kv, nowFn)
		ss.SetPromotedHandler(p.hub.EmitSeatPromoted)
		p.seats = ss
	}
	if cfg.StreamGuard != nil {
		p.streamGuard = cfg.StreamGuard
	} else {
		p.streamGuard = NewStreamLimiter(kv, nowFn)
	}
	if cfg.Licenses != nil {
		p.licenses = cfg.Licenses
	} else {
		p.licenses = &licenseVerifier{
			store:           cfg.Store,
			pubKeys:         licensePubKeys,
			hostFingerprint: computeHostFingerprint(ed),
			edition:         ed,
			nowFn:           nowFn,
		}
	}
	if cfg.Billing != nil {
		p.billing = cfg.Billing
	} else {
		p.billing = &billingStore{store: cfg.Store}
	}
	if cfg.Media != nil {
		p.media = cfg.Media
	} else {
		p.media = &sipMediaBridge{
			sipSecret:           cfg.SIPSecret,
			secondarySIPSecrets: secondarySIPSecrets,
			sipDomain:           nonEmptyOr(cfg.SIPDomain, "tone.internal"),
			sipWSURL:            nonEmptyOr(cfg.SIPWSURL, "wss://tone.internal:7443"),
			turnServers:         cfg.TURNServers,
			kamailioRPCURL:      nonEmptyOr(cfg.KamailioRPCURL, os.Getenv("TONE_KAMAILIO_RPC")),
			rpcClient:           &http.Client{Timeout: 50 * time.Millisecond},
			nowFn:               nowFn,
		}
	}
	if cfg.Seal != nil {
		p.seal = cfg.Seal
	} else {
		p.seal = &manifestSealVerifier{}
	}
	if cfg.Sandbox != nil {
		p.sandbox = cfg.Sandbox
	} else {
		sb := NewSandboxAuth(cfg.LLM, cfg.Store)
		sb.SetKV(kv)
		p.sandbox = sb
	}

	if cfg.QueueLive != nil {
		p.queueLive = cfg.QueueLive
	}

	p.mainMux = p.buildMainHandler()
	if ed == EditionOnPrem {
		p.opsMux = p.buildOpsHandler()
	}
	p.proxyMux = p.buildProxyHandler()
	return p, nil
}

// Handler returns the :8080 main portal HTTP handler.
func (p *Portal) Handler() http.Handler { return p.mainMux }

// OpsHandler returns the :8081 emergency ops HTTP handler (nil on cloud edition).
func (p *Portal) OpsHandler() http.Handler { return p.opsMux }

// ProxyHandler returns the :18080 sandbox outbound gateway HTTP handler.
func (p *Portal) ProxyHandler() http.Handler { return p.proxyMux }

// Hub returns the master WSS hub for pushing real-time alerts and state frames.
func (p *Portal) Hub() *WSHub { return p.hub }

// VoicePool returns the Redis-backed realtime voice slot pool and ticket issuer.
func (p *Portal) VoicePool() *VoicePool { return p.voicePool }

// VoiceVault returns the server-side upstream realtime voice provider vault.
func (p *Portal) VoiceVault() *VoiceVault { return p.voiceVault }

func nonEmptyOr(v, fallback string) string {
	if strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return fallback
}

// --- TokenAuth ---

type TokenAuth struct {
	priv             ed25519.PrivateKey
	pub              ed25519.PublicKey
	totpKey          []byte
	kv               KVStore
	store            *store.Store
	webAuthnVerifier func(context.Context, string) bool
	nowFn            func() time.Time
}

// NewTokenAuth creates a production Ed25519 + Argon2id + P-256 X-Tone-PoP AuthGate.
func NewTokenAuth(priv ed25519.PrivateKey, totpKey []byte, kv KVStore, nowFn func() time.Time) *TokenAuth {
	if nowFn == nil {
		nowFn = time.Now
	}
	pub, _ := priv.Public().(ed25519.PublicKey)
	return &TokenAuth{
		priv:    priv,
		pub:     pub,
		totpKey: totpKey,
		kv:      kv,
		nowFn:   nowFn,
	}
}

func (a *TokenAuth) IssueTokens(_ context.Context, cand store.AuthCandidate, dev store.Device, jkt, scope string) (TokenPair, error) {
	now := a.nowFn().UTC().Unix()
	ttl := int64(900)
	if scope == "pwd_reset_only" {
		ttl = 300
	} else if scope == "" {
		scope = "full"
	}
	claims := Claims{
		Iss:   "toned",
		UID:   cand.UserID,
		TID:   cand.TenantID,
		Role:  cand.Role,
		DID:   dev.ID,
		UVer:  cand.AuthVer,
		DVer:  dev.SessVer,
		Scope: scope,
		Cnf:   CnfClaim{JKT: jkt},
		IAT:   now,
		EXP:   now + ttl,
	}
	hdrJSON := `{"alg":"EdDSA","typ":"JWT"}`
	payloadJSON, err := json.Marshal(claims)
	if err != nil {
		return TokenPair{}, err
	}
	signingInput := base64.RawURLEncoding.EncodeToString([]byte(hdrJSON)) + "." +
		base64.RawURLEncoding.EncodeToString(payloadJSON)
	sig := ed25519.Sign(a.priv, []byte(signingInput))
	jwtTok := signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)

	rtRaw := make([]byte, 32)
	if _, rErr := rand.Read(rtRaw); rErr != nil {
		return TokenPair{}, rErr
	}
	return TokenPair{
		AccessToken:  jwtTok,
		RefreshToken: "vrt_" + base64.RawURLEncoding.EncodeToString(rtRaw),
		ExpiresIn:    int(ttl),
	}, nil
}

func (a *TokenAuth) VerifyJWT(_ context.Context, token string) (*Claims, error) {
	parts := strings.Split(strings.TrimSpace(token), ".")
	if len(parts) != 3 {
		return nil, errors.New("invalid jwt format")
	}
	hdrBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, err
	}
	var hdr struct {
		Alg string `json:"alg"`
	}
	if err := json.Unmarshal(hdrBytes, &hdr); err != nil || hdr.Alg != "EdDSA" {
		return nil, errors.New("unsupported jwt alg")
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || !ed25519.Verify(a.pub, []byte(parts[0]+"."+parts[1]), sig) {
		return nil, errors.New("invalid jwt signature")
	}
	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, err
	}
	var c Claims
	if err := json.Unmarshal(payloadBytes, &c); err != nil {
		return nil, err
	}
	now := a.nowFn().UTC().Unix()
	if c.EXP <= now {
		return nil, errors.New("jwt expired")
	}
	return &c, nil
}

func (a *TokenAuth) HashPassword(password string) (string, error) {
	if len(password) == 0 {
		return "", errors.New("empty password")
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	sum := argon2.IDKey([]byte(password), salt, 1, 64*1024, 4, 32)
	return fmt.Sprintf("$argon2id$v=19$m=65536,t=1,p=4$%s$%s",
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(sum)), nil
}

func (a *TokenAuth) VerifyPassword(password, encoded string) bool {
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[1] != "argon2id" {
		return false
	}
	var mem, t uint32
	var p uint8
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &mem, &t, &p); err != nil {
		return false
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil {
		return false
	}
	want, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil || len(want) == 0 {
		return false
	}
	got := argon2.IDKey([]byte(password), salt, t, mem, p, uint32(len(want)))
	return subtle.ConstantTimeCompare(got, want) == 1
}

func (a *TokenAuth) EncryptTOTP(secret string) ([]byte, error) {
	block, err := aes.NewCipher(a.totpKey)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return gcm.Seal(nonce, nonce, []byte(strings.TrimSpace(secret)), nil), nil
}

func (a *TokenAuth) decryptTOTP(enc []byte) (string, error) {
	if len(enc) == 0 {
		return "", nil
	}
	block, err := aes.NewCipher(a.totpKey)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	ns := gcm.NonceSize()
	if len(enc) < ns {
		return "", errors.New("ciphertext too short")
	}
	plain, err := gcm.Open(nil, enc[:ns], enc[ns:], nil)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}

func (a *TokenAuth) VerifyTOTP(secretEnc []byte, code string) bool {
	if len(secretEnc) == 0 {
		return false
	}
	secret, err := a.decryptTOTP(secretEnc)
	if err != nil || secret == "" {
		return false
	}
	return verifyTOTPCode(secret, code, a.nowFn().UTC())
}

func verifyTOTPCode(base32Secret, code string, now time.Time) bool {
	cleanCode := strings.TrimSpace(code)
	if len(cleanCode) != 6 {
		return false
	}
	norm := strings.ToUpper(strings.TrimRight(strings.TrimSpace(base32Secret), "="))
	key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(norm)
	if err != nil {
		return false
	}
	step := now.Unix() / 30
	for _, delta := range []int64{-1, 0, 1} {
		if computeHOTP(key, uint64(step+delta)) == cleanCode {
			return true
		}
	}
	return false
}

func computeHOTP(key []byte, counter uint64) string {
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], counter)
	mac := hmac.New(sha1.New, key)
	mac.Write(buf[:])
	sum := mac.Sum(nil)
	off := sum[len(sum)-1] & 0x0f
	bin := (uint32(sum[off]&0x7f) << 24) |
		(uint32(sum[off+1]) << 16) |
		(uint32(sum[off+2]) << 8) |
		uint32(sum[off+3])
	return fmt.Sprintf("%06d", bin%1000000)
}

func (a *TokenAuth) VerifyStepUp(ctx context.Context, tenantID, userID, headerVal string) (string, bool) {
	trimmed := strings.TrimSpace(headerVal)
	if trimmed == "" {
		return "", false
	}
	parts := strings.SplitN(trimmed, ";", 2)
	if len(parts) != 2 || strings.TrimSpace(parts[1]) == "" {
		return "", false
	}
	kind := strings.ToLower(strings.TrimSpace(parts[0]))
	cred := strings.TrimSpace(parts[1])
	switch kind {
	case "totp":
		var secretEnc []byte
		if a.store != nil {
			if a.kv != nil {
				if login, ok, err := a.kv.Get(ctx, "tone:ulogin:"+tenantID+":"+userID); err == nil && ok && login != "" {
					if cand, lErr := a.store.AuthLookup(ctx, tenantID, login); lErr == nil && cand.UserID == userID && cand.Status == "active" {
						secretEnc = cand.TOTPEnc
					}
				}
			}
			if len(secretEnc) == 0 {
				if users, uErr := a.store.ListUsers(ctx, tenantID, store.UserFilter{Limit: 500}); uErr == nil {
					for _, u := range users {
						if u.ID == userID && u.Status == "active" {
							secretEnc = u.TOTPEnc
							break
						}
					}
				}
			}
		} else if a.kv != nil {
			if encB64, ok, err := a.kv.Get(ctx, "tone:totp:"+tenantID+":"+userID); err == nil && ok && encB64 != "" {
				secretEnc, _ = base64.StdEncoding.DecodeString(encB64)
			}
		}
		if len(secretEnc) == 0 || !a.VerifyTOTP(secretEnc, cred) {
			return "", false
		}
		return "web_emergency_mfa", true
	case "webauthn":
		if a.webAuthnVerifier != nil && a.webAuthnVerifier(ctx, cred) {
			return "web_emergency_mfa", true
		}
		return "", false
	default:
		return "", false
	}
}

func (a *TokenAuth) VerifyChallengeSig(pubDER []byte, challenge, sigB64 string) error {
	pubAny, err := x509.ParsePKIXPublicKey(pubDER)
	if err != nil {
		return err
	}
	ecPub, ok := pubAny.(*ecdsa.PublicKey)
	if !ok {
		return errors.New("expected ecdsa public key")
	}
	sig, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(sigB64))
	if err != nil {
		sig, err = base64.StdEncoding.DecodeString(strings.TrimSpace(sigB64))
		if err != nil {
			return err
		}
	}
	digest := sha256.Sum256([]byte(challenge))
	if !ecdsa.VerifyASN1(ecPub, digest[:], sig) {
		return errors.New("challenge signature mismatch")
	}
	return nil
}

// ParsePoPHeader parses v1;ts=<ms>;nonce=<b64url>;cid=<conn_id>;sig=<b64url_asn1_der_ecdsa>.
func ParsePoPHeader(hdr string) (tsMS int64, nonce string, cid string, sig []byte, err error) {
	parts := strings.Split(strings.TrimSpace(hdr), ";")
	if len(parts) < 5 || strings.TrimSpace(parts[0]) != "v1" {
		return 0, "", "", nil, errors.New("invalid pop header")
	}
	kv := make(map[string]string, 4)
	for _, p := range parts[1:] {
		eq := strings.IndexByte(p, '=')
		if eq <= 0 {
			continue
		}
		kv[strings.TrimSpace(p[:eq])] = strings.TrimSpace(p[eq+1:])
	}
	tsMS, err = strconv.ParseInt(kv["ts"], 10, 64)
	if err != nil {
		return 0, "", "", nil, err
	}
	nonce = kv["nonce"]
	cid = kv["cid"]
	if nonce == "" || cid == "" || kv["sig"] == "" {
		return 0, "", "", nil, errors.New("missing pop field")
	}
	sig, err = base64.RawURLEncoding.DecodeString(kv["sig"])
	if err != nil {
		sig, err = base64.StdEncoding.DecodeString(kv["sig"])
		if err != nil {
			return 0, "", "", nil, err
		}
	}
	return tsMS, nonce, cid, sig, nil
}

// CanonicalPoPString builds the 6-line UTF-8 canonical string from specs/02-auth-rea.md §2.1.
func CanonicalPoPString(method, pathWithQuery string, tsMS int64, nonce, connID string, body []byte) string {
	bodySum := sha256.Sum256(body)
	return strings.ToUpper(method) + "\n" +
		pathWithQuery + "\n" +
		strconv.FormatInt(tsMS, 10) + "\n" +
		nonce + "\n" +
		connID + "\n" +
		hex.EncodeToString(bodySum[:])
}

func (a *TokenAuth) CheckPoP(ctx context.Context, r *http.Request, claims *Claims, dev store.Device, body []byte, activeConnID string, allowBootstrap bool) error {
	hdr := strings.TrimSpace(r.Header.Get("X-Tone-PoP"))
	fromQueryPoP := false
	if hdr == "" && r.URL != nil && r.URL.Path == "/api/v1/ws" {
		hdr = strings.TrimSpace(r.URL.Query().Get("pop"))
		fromQueryPoP = hdr != ""
	}
	if hdr == "" {
		return &PoPError{Status: http.StatusUnauthorized, Code: ErrCodePoPSignatureInvalid, Message: "missing X-Tone-PoP header"}
	}
	tsMS, nonce, cid, sig, err := ParsePoPHeader(hdr)
	if err != nil {
		return &PoPError{Status: http.StatusUnauthorized, Code: ErrCodePoPSignatureInvalid, Message: "malformed X-Tone-PoP header"}
	}
	nowMS := a.nowFn().UTC().UnixMilli()
	diff := nowMS - tsMS
	if diff < 0 {
		diff = -diff
	}
	if diff > 60000 {
		return &PoPError{Status: http.StatusUnauthorized, Code: ErrCodePoPClockSkew, Message: "X-Tone-PoP timestamp outside 60s window"}
	}
	if a.kv != nil {
		ok, nErr := a.kv.SetNX(ctx, "tone:nonce:"+claims.DID+":"+nonce, "1", 90*time.Second)
		if nErr != nil || !ok {
			return &PoPError{Status: http.StatusUnauthorized, Code: ErrCodePoPReplayDetected, Message: "X-Tone-PoP nonce replayed"}
		}
	}

	isWebSess := dev.Kind == "web_session" || strings.HasPrefix(claims.DID, "web_")
	if cid == "BOOTSTRAP" {
		if !allowBootstrap && !isWebSess {
			return &PoPError{Status: http.StatusUnauthorized, Code: ErrCodePoPSignatureInvalid, Message: "live WSS conn_id required"}
		}
	} else {
		if a.kv != nil {
			if revoked, ok, rErr := a.kv.Get(ctx, "tone:wss_revoked:"+cid); rErr == nil && ok && revoked != "" {
				return &PoPError{Status: http.StatusUnauthorized, Code: ErrCodePoPSignatureInvalid, Message: "conn_id revoked"}
			}
		}
		matched := activeConnID != "" && cid == activeConnID
		if !matched && a.kv != nil {
			wssKey := fmt.Sprintf("tone:wss:%s:%s:%s", claims.TID, claims.UID, claims.DID)
			if liveCID, ok, wErr := a.kv.Get(ctx, wssKey); wErr == nil && ok && liveCID == cid {
				matched = true
			}
		}
		if !matched && a.kv != nil {
			ip := clientIPFromRequest(r)
			graceKey := fmt.Sprintf("tone:wss_grace:%s:%s:%s", claims.TID, claims.UID, claims.DID)
			if graceVal, ok, gErr := a.kv.Get(ctx, graceKey); gErr == nil && ok && graceVal != "" {
				parts := strings.SplitN(graceVal, "|", 2)
				if parts[0] == cid && (len(parts) < 2 || parts[1] == "" || parts[1] == ip) {
					matched = true
				}
			}
		}
		if !matched {
			return &PoPError{Status: http.StatusUnauthorized, Code: ErrCodePoPSignatureInvalid, Message: "conn_id mismatch or grace window expired"}
		}
	}

	if len(dev.PubKey) == 0 {
		return &PoPError{Status: http.StatusUnauthorized, Code: ErrCodePoPSignatureInvalid, Message: "device public key missing"}
	}
	pubSum := sha256.Sum256(dev.PubKey)
	gotJKT := base64.RawURLEncoding.EncodeToString(pubSum[:])
	if claims.Cnf.JKT != "" && subtle.ConstantTimeCompare([]byte(gotJKT), []byte(claims.Cnf.JKT)) != 1 {
		return &PoPError{Status: http.StatusUnauthorized, Code: ErrCodePoPSignatureInvalid, Message: "device public key thumbprint mismatch"}
	}
	pubAny, err := x509.ParsePKIXPublicKey(dev.PubKey)
	if err != nil {
		return &PoPError{Status: http.StatusUnauthorized, Code: ErrCodePoPSignatureInvalid, Message: "invalid stored device public key"}
	}
	ecPub, ok := pubAny.(*ecdsa.PublicKey)
	if !ok {
		return &PoPError{Status: http.StatusUnauthorized, Code: ErrCodePoPSignatureInvalid, Message: "non-ECDSA device public key"}
	}
	pathWithQuery := r.URL.RequestURI()
	if fromQueryPoP {
		pathWithQuery = r.URL.Path
	}
	canon := CanonicalPoPString(r.Method, pathWithQuery, tsMS, nonce, cid, body)
	digest := sha256.Sum256([]byte(canon))
	if !ecdsa.VerifyASN1(ecPub, digest[:], sig) {
		return &PoPError{Status: http.StatusUnauthorized, Code: ErrCodePoPSignatureInvalid, Message: "ECDSA PoP signature mismatch"}
	}
	return nil
}

// --- SeatStore ---

const luaAcquireOrRenewSeat = `
local seatKey = KEYS[1]
local waitKey = KEYS[2]
local uid = ARGV[1]
local did = ARGV[2]
local cid = ARGV[3]
local nowMS = tonumber(ARGV[4])
local expMS = tonumber(ARGV[5])
local maxSeats = tonumber(ARGV[6])
local target = uid .. ':' .. did .. ':' .. cid
local userPrefix = uid .. ':'

redis.call('ZREMRANGEBYSCORE', seatKey, '-inf', nowMS - 1)

local members = redis.call('ZRANGE', seatKey, 0, -1)
local alreadyIn = false
local evictedDid = ''
local evictedCid = ''
for _, m in ipairs(members) do
	if string.sub(m, 1, #userPrefix) == userPrefix then
		if m == target then
			alreadyIn = true
		else
			redis.call('ZREM', seatKey, m)
			local rest = string.sub(m, #userPrefix + 1)
			local sep = string.find(rest, ':', 1, true)
			if sep then
				evictedDid = string.sub(rest, 1, sep - 1)
				evictedCid = string.sub(rest, sep + 1)
			end
		end
	end
end

local waitMembers = redis.call('ZRANGE', waitKey, 0, -1)
for _, wm in ipairs(waitMembers) do
	if string.sub(wm, 1, #userPrefix) == userPrefix then
		redis.call('ZREM', waitKey, wm)
	end
end

if alreadyIn then
	redis.call('ZADD', seatKey, expMS, target)
	return {'active_ready', evictedDid, evictedCid}
end

local cnt = redis.call('ZCARD', seatKey)
if cnt < maxSeats then
	redis.call('ZADD', seatKey, expMS, target)
	return {'active_ready', evictedDid, evictedCid}
end

redis.call('ZADD', waitKey, nowMS, target)
return {'standby_queued', evictedDid, evictedCid}
`

const luaReleaseSeatAndPromote = `
local seatKey = KEYS[1]
local waitKey = KEYS[2]
local prefix = ARGV[1]
local nowMS = tonumber(ARGV[2])
local expMS = tonumber(ARGV[3])

redis.call('ZREMRANGEBYSCORE', seatKey, '-inf', nowMS - 1)

local members = redis.call('ZRANGE', seatKey, 0, -1)
local removed = 0
for _, m in ipairs(members) do
	if string.sub(m, 1, #prefix) == prefix then
		redis.call('ZREM', seatKey, m)
		removed = removed + 1
	end
end

local waitMembers = redis.call('ZRANGE', waitKey, 0, -1)
for _, wm in ipairs(waitMembers) do
	if string.sub(wm, 1, #prefix) == prefix then
		redis.call('ZREM', waitKey, wm)
	end
end

local promoted = {}
for i = 1, removed do
	local nextList = redis.call('ZRANGE', waitKey, 0, 0)
	if #nextList == 0 then
		break
	end
	local cand = nextList[1]
	redis.call('ZREM', waitKey, cand)
	redis.call('ZADD', seatKey, expMS, cand)
	table.insert(promoted, cand)
end
return promoted
`

type SeatStore struct {
	kv         KVStore
	nowFn      func() time.Time
	onPromoted func(tenantID, userID, deviceID string)
	mu         sync.Mutex // used only when kv is in-memory MemKV without Lua support
}

func NewSeatStore(kv KVStore, nowFn func() time.Time) *SeatStore {
	if nowFn == nil {
		nowFn = time.Now
	}
	return &SeatStore{kv: kv, nowFn: nowFn}
}

// SetPromotedHandler registers the callback invoked when a standby waiter is auto-promoted.
func (g *SeatStore) SetPromotedHandler(fn func(tenantID, userID, deviceID string)) {
	g.onPromoted = fn
}

func (g *SeatStore) useRedisLua() bool {
	_, ok := g.kv.(*RedisClient)
	return ok
}

func (g *SeatStore) AcquireOrRenewSeat(ctx context.Context, tenantID, userID, deviceID, connID string, maxSeats int) (SeatResult, error) {
	if maxSeats <= 0 {
		maxSeats = 5
	}
	nowMS := g.nowFn().UTC().UnixMilli()
	expMS := nowMS + 45000
	seatKey := "tone:seats:" + tenantID
	waitKey := "tone:seat_wait:" + tenantID

	if g.useRedisLua() {
		raw, err := g.kv.Eval(ctx, luaAcquireOrRenewSeat, []string{seatKey, waitKey},
			userID, deviceID, connID, nowMS, expMS, maxSeats)
		if err != nil {
			return SeatResult{}, err
		}
		arr, ok := raw.([]any)
		if !ok || len(arr) < 3 {
			return SeatResult{}, errors.New("seat lua: unexpected reply")
		}
		state, _ := arr[0].(string)
		evDid, _ := arr[1].(string)
		evCid, _ := arr[2].(string)
		return SeatResult{
			SeatState:       state,
			EvictedDeviceID: evDid,
			EvictedConnID:   evCid,
		}, nil
	}

	member := userID + ":" + deviceID + ":" + connID
	nowF := float64(nowMS)
	expF := float64(expMS)

	g.mu.Lock()
	defer g.mu.Unlock()

	if err := g.kv.ZRemRangeByScore(ctx, seatKey, -1e18, nowF-1); err != nil {
		return SeatResult{}, err
	}
	members, err := g.kv.ZRangeWithScores(ctx, seatKey)
	if err != nil {
		return SeatResult{}, err
	}
	var res SeatResult
	alreadyIn := false
	for _, m := range members {
		parts := strings.SplitN(m.Member, ":", 3)
		if len(parts) != 3 {
			continue
		}
		if parts[0] == userID {
			if parts[1] == deviceID && parts[2] == connID {
				alreadyIn = true
			} else {
				_ = g.kv.ZRem(ctx, seatKey, m.Member)
				res.EvictedDeviceID = parts[1]
				res.EvictedConnID = parts[2]
			}
		}
	}
	if waitMembers, wErr := g.kv.ZRangeWithScores(ctx, waitKey); wErr == nil {
		for _, wm := range waitMembers {
			if strings.HasPrefix(wm.Member, userID+":") {
				_ = g.kv.ZRem(ctx, waitKey, wm.Member)
			}
		}
	}
	if alreadyIn {
		if err := g.kv.ZAdd(ctx, seatKey, member, expF); err != nil {
			return SeatResult{}, err
		}
		res.SeatState = "active_ready"
		return res, nil
	}
	cnt, err := g.kv.ZCard(ctx, seatKey)
	if err != nil {
		return SeatResult{}, err
	}
	if int(cnt) < maxSeats {
		if err := g.kv.ZAdd(ctx, seatKey, member, expF); err != nil {
			return SeatResult{}, err
		}
		res.SeatState = "active_ready"
		return res, nil
	}
	_ = g.kv.ZAdd(ctx, waitKey, member, nowF)
	res.SeatState = "standby_queued"
	return res, nil
}

func (g *SeatStore) ReleaseSeat(ctx context.Context, tenantID, userID, deviceID string) error {
	seatKey := "tone:seats:" + tenantID
	waitKey := "tone:seat_wait:" + tenantID
	prefix := userID + ":"
	if deviceID != "" {
		prefix = userID + ":" + deviceID + ":"
	}
	nowMS := g.nowFn().UTC().UnixMilli()
	expMS := nowMS + 45000

	var promoted []string
	if g.useRedisLua() {
		raw, err := g.kv.Eval(ctx, luaReleaseSeatAndPromote, []string{seatKey, waitKey}, prefix, nowMS, expMS)
		if err != nil {
			return err
		}
		if arr, ok := raw.([]any); ok {
			for _, item := range arr {
				if s, sOK := item.(string); sOK && s != "" {
					promoted = append(promoted, s)
				}
			}
		}
	} else {
		g.mu.Lock()
		_ = g.kv.ZRemRangeByScore(ctx, seatKey, -1e18, float64(nowMS-1))
		members, err := g.kv.ZRangeWithScores(ctx, seatKey)
		if err != nil {
			g.mu.Unlock()
			return err
		}
		removed := 0
		for _, m := range members {
			if strings.HasPrefix(m.Member, prefix) {
				if rErr := g.kv.ZRem(ctx, seatKey, m.Member); rErr != nil {
					g.mu.Unlock()
					return rErr
				}
				removed++
			}
		}
		if waitMembers, wErr := g.kv.ZRangeWithScores(ctx, waitKey); wErr == nil {
			for _, wm := range waitMembers {
				if strings.HasPrefix(wm.Member, prefix) {
					_ = g.kv.ZRem(ctx, waitKey, wm.Member)
				}
			}
		}
		for i := 0; i < removed; i++ {
			waitMembers, wErr := g.kv.ZRangeWithScores(ctx, waitKey)
			if wErr != nil || len(waitMembers) == 0 {
				break
			}
			cand := waitMembers[0].Member
			_ = g.kv.ZRem(ctx, waitKey, cand)
			if aErr := g.kv.ZAdd(ctx, seatKey, cand, float64(expMS)); aErr == nil {
				promoted = append(promoted, cand)
			}
		}
		g.mu.Unlock()
	}

	if g.onPromoted != nil {
		for _, cand := range promoted {
			parts := strings.SplitN(cand, ":", 3)
			if len(parts) >= 2 {
				g.onPromoted(tenantID, parts[0], parts[1])
			}
		}
	}
	return nil
}

func (g *SeatStore) IsSlotLive(ctx context.Context, tenantID, slotKey string) (bool, error) {
	_, ok, err := g.kv.Get(ctx, "tone:vdi_hb:"+tenantID+":"+slotKey)
	return ok, err
}

func (g *SeatStore) MarkSlotHeartbeat(ctx context.Context, tenantID, slotKey string) error {
	return g.kv.Set(ctx, "tone:vdi_hb:"+tenantID+":"+slotKey, "1", 90*time.Second)
}

func (g *SeatStore) ClaimCall(ctx context.Context, callID, userID string, ttl time.Duration) (bool, error) {
	if ttl <= 0 {
		ttl = 30 * time.Second
	}
	return g.kv.SetNX(ctx, "tone:claim:"+callID, userID, ttl)
}

func (g *SeatStore) SetUnlockPIN(ctx context.Context, tenantID, deviceID, userID, pin string, ttl time.Duration) error {
	if ttl <= 0 {
		ttl = 12 * time.Hour
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return err
	}
	sum := argon2.IDKey([]byte(pin), salt, 1, 32*1024, 2, 32)
	encoded := base64.RawStdEncoding.EncodeToString(salt) + "$" + base64.RawStdEncoding.EncodeToString(sum)
	return g.kv.Set(ctx, fmt.Sprintf("tone:unlock:%s:%s:%s", tenantID, deviceID, userID), encoded, ttl)
}

func (g *SeatStore) VerifyUnlockPIN(ctx context.Context, tenantID, deviceID, userID, pin string) (bool, error) {
	raw, ok, err := g.kv.Get(ctx, fmt.Sprintf("tone:unlock:%s:%s:%s", tenantID, deviceID, userID))
	if err != nil || !ok {
		return false, err
	}
	parts := strings.SplitN(raw, "$", 2)
	if len(parts) != 2 {
		return false, nil
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[0])
	if err != nil {
		return false, nil
	}
	want, err := base64.RawStdEncoding.DecodeString(parts[1])
	if err != nil {
		return false, nil
	}
	got := argon2.IDKey([]byte(pin), salt, 1, 32*1024, 2, 32)
	return subtle.ConstantTimeCompare(got, want) == 1, nil
}

// --- StreamLimiter (4D Anti-Scraping Guardrail) ---

const luaAuthorizeStreamChunk = `
local frozenKey = KEYS[1]
local sniffKey = KEYS[2]
local ringKey = KEYS[3]
local metaKey = KEYS[4]
local evictedKey = KEYS[5]

local callID = ARGV[1]
local durSec = tonumber(ARGV[2])
local chunkIdx = tonumber(ARGV[3])
local candKeyHex = ARGV[4]
local maxStreams = tonumber(ARGV[5])
local ttlMS = tonumber(ARGV[6])
local sniffWinMS = tonumber(ARGV[7])
local freezeMS = tonumber(ARGV[8])

local function hasChunk(csv, idxStr)
	for tok in string.gmatch(csv, '[^,]+') do
		if tok == idxStr then
			return true
		end
	end
	return false
end

local function countChunks(csv)
	local n = 0
	for _ in string.gmatch(csv, '[^,]+') do
		n = n + 1
	end
	return n
end

local existing = redis.call('HGET', metaKey, callID)
if existing then
	local p1 = string.find(existing, '|', 1, true)
	local p2 = string.find(existing, '|', p1 + 1, true)
	local keyHex = string.sub(existing, 1, p1 - 1)
	local storedDur = string.sub(existing, p1 + 1, p2 - 1)
	local chunksCsv = string.sub(existing, p2 + 1)
	local idxStr = tostring(chunkIdx)
	if not hasChunk(chunksCsv, idxStr) then
		if chunksCsv == '' then
			chunksCsv = idxStr
		else
			chunksCsv = chunksCsv .. ',' .. idxStr
		end
		redis.call('HSET', metaKey, callID, keyHex .. '|' .. storedDur .. '|' .. chunksCsv)
	end
	redis.call('PEXPIRE', ringKey, ttlMS)
	redis.call('PEXPIRE', metaKey, ttlMS)
	redis.call('PEXPIRE', evictedKey, ttlMS)
	return {'OK', keyHex}
end

if chunkIdx > 0 and redis.call('SISMEMBER', evictedKey, callID) == 1 then
	return {'EVICTED', ''}
end
if chunkIdx == 0 then
	redis.call('SREM', evictedKey, callID)
end

while redis.call('LLEN', ringKey) >= maxStreams do
	local evCall = redis.call('LPOP', ringKey)
	if not evCall then
		break
	end
	local evMeta = redis.call('HGET', metaKey, evCall)
	redis.call('HDEL', metaKey, evCall)
	redis.call('SADD', evictedKey, evCall)
	if evMeta then
		local p1 = string.find(evMeta, '|', 1, true)
		local p2 = string.find(evMeta, '|', p1 + 1, true)
		local evDur = tonumber(string.sub(evMeta, p1 + 1, p2 - 1)) or 0
		local evChunks = string.sub(evMeta, p2 + 1)
		local fetchedSec = countChunks(evChunks) * 2
		if evDur >= 20 and fetchedSec < 10 and (fetchedSec / evDur) < 0.30 then
			local sniffs = redis.call('INCR', sniffKey)
			if redis.call('PTTL', sniffKey) < 0 then
				redis.call('PEXPIRE', sniffKey, sniffWinMS)
			end
			if sniffs >= 15 then
				redis.call('SET', frozenKey, '1', 'PX', freezeMS)
				redis.call('PEXPIRE', ringKey, ttlMS)
				redis.call('PEXPIRE', metaKey, ttlMS)
				redis.call('PEXPIRE', evictedKey, ttlMS)
				return {'FROZEN', ''}
			end
		end
	end
end

redis.call('RPUSH', ringKey, callID)
redis.call('HSET', metaKey, callID, candKeyHex .. '|' .. tostring(durSec) .. '|' .. tostring(chunkIdx))
redis.call('PEXPIRE', ringKey, ttlMS)
redis.call('PEXPIRE', metaKey, ttlMS)
redis.call('PEXPIRE', evictedKey, ttlMS)
return {'OK', candKeyHex}
`

const luaEvictStreamCall = `
redis.call('LREM', KEYS[1], 0, ARGV[1])
redis.call('HDEL', KEYS[2], ARGV[1])
redis.call('SADD', KEYS[3], ARGV[1])
return 1
`

type streamSlot struct {
	callID   string
	key      []byte
	chunks   map[int]struct{}
	durSec   int
	sniffCnt bool
}

type StreamLimiter struct {
	kv      KVStore
	nowFn   func() time.Time
	mu      sync.Mutex               // used only when kv is in-memory MemKV without Lua support
	rings   map[string][]*streamSlot // key: connID
	evicted map[string]bool          // key: connID|callID
}

func NewStreamLimiter(kv KVStore, nowFn func() time.Time) *StreamLimiter {
	if nowFn == nil {
		nowFn = time.Now
	}
	return &StreamLimiter{
		kv:      kv,
		nowFn:   nowFn,
		rings:   make(map[string][]*streamSlot),
		evicted: make(map[string]bool),
	}
}

func (s *StreamLimiter) useRedisLua() bool {
	_, ok := s.kv.(*RedisClient)
	return ok
}

func (s *StreamLimiter) AuthorizeChunk(ctx context.Context, tenantID, userID, connID, callID string, durationSec, chunkIdx int, wailsFocused bool) ([]byte, error) {
	if frozen, ok, err := s.kv.Get(ctx, "tone:afrozen:"+tenantID+":"+userID); err == nil && ok && frozen == "1" {
		return nil, &StreamError{Status: http.StatusTooManyRequests, Code: ErrCodeAudioRateFrozen, Message: "audio stream session frozen"}
	}
	if !wailsFocused {
		return nil, &StreamError{Status: http.StatusTooManyRequests, Code: ErrCodeAudioRateFrozen, Message: "desktop foreground focus required for playback"}
	}

	// Dim 2: Decrypted audio duration buckets (<=300s/60s and <=3600s/1h, 2s per 64KB chunk).
	dur60, err := s.kv.IncrByWithWindow(ctx, "tone:adur60:"+tenantID+":"+userID, 2, 60*time.Second)
	if err == nil && dur60 > 300 {
		return nil, &StreamError{Status: http.StatusTooManyRequests, Code: ErrCodeAudioRateFrozen, Message: "60s audio playback duration limit exceeded"}
	}
	dur1h, err := s.kv.IncrByWithWindow(ctx, "tone:adur1h:"+tenantID+":"+userID, 2, time.Hour)
	if err == nil && dur1h > 3600 {
		return nil, &StreamError{Status: http.StatusTooManyRequests, Code: ErrCodeAudioRateFrozen, Message: "1h audio playback duration limit exceeded"}
	}

	// Dim 4: Substantial independent calls quota (exempt short hangup calls <=6s).
	if durationSec > 6 {
		c1h, cErr := s.kv.SAddWithWindow(ctx, "tone:acalls1h:"+tenantID+":"+userID, callID, time.Hour)
		if cErr == nil && c1h > 120 {
			return nil, &StreamError{Status: http.StatusTooManyRequests, Code: ErrCodeAudioRateFrozen, Message: "1h call stream quota exceeded"}
		}
		c24h, cErr2 := s.kv.SAddWithWindow(ctx, "tone:acalls24h:"+tenantID+":"+userID, callID, 24*time.Hour)
		if cErr2 == nil && c24h > 300 {
			return nil, &StreamError{Status: http.StatusTooManyRequests, Code: ErrCodeAudioRateFrozen, Message: "24h call stream quota exceeded"}
		}
	}

	if s.useRedisLua() {
		candKey := make([]byte, 32)
		if _, rErr := rand.Read(candKey); rErr != nil {
			return nil, rErr
		}
		keys := []string{
			"tone:afrozen:" + tenantID + ":" + userID,
			"tone:asniff:" + tenantID + ":" + userID,
			"tone:sring:" + connID,
			"tone:smeta:" + connID,
			"tone:sevicted:" + connID,
		}
		raw, evalErr := s.kv.Eval(ctx, luaAuthorizeStreamChunk, keys,
			callID,
			durationSec,
			chunkIdx,
			hex.EncodeToString(candKey),
			DefaultMaxStreamSlots,
			int64((2 * time.Hour).Milliseconds()),
			int64((15 * time.Minute).Milliseconds()),
			int64((30 * time.Minute).Milliseconds()),
		)
		if evalErr != nil {
			return nil, evalErr
		}
		arr, ok := raw.([]any)
		if !ok || len(arr) < 2 {
			return nil, errors.New("stream lua: unexpected reply")
		}
		status, _ := arr[0].(string)
		keyHex, _ := arr[1].(string)
		switch status {
		case "OK":
			decoded, dErr := hex.DecodeString(keyHex)
			if dErr != nil || len(decoded) != 32 {
				return nil, errors.New("stream lua: malformed stream key")
			}
			return decoded, nil
		case "EVICTED":
			return nil, &StreamError{Status: http.StatusForbidden, Code: ErrCodeStreamKeyEvicted, Message: "stream key evicted by MaxStreams=2 limit"}
		case "FROZEN":
			return nil, &StreamError{Status: http.StatusTooManyRequests, Code: ErrCodeAudioRateFrozen, Message: "truncation sniff threshold exceeded; step-up required"}
		default:
			return nil, fmt.Errorf("stream lua: unknown status %q", status)
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	ring := s.rings[connID]
	for _, slot := range ring {
		if slot.callID == callID {
			slot.chunks[chunkIdx] = struct{}{}
			copied := make([]byte, len(slot.key))
			copy(copied, slot.key)
			return copied, nil
		}
	}

	evKey := connID + "|" + callID
	if chunkIdx > 0 && s.evicted[evKey] {
		return nil, &StreamError{Status: http.StatusForbidden, Code: ErrCodeStreamKeyEvicted, Message: "stream key evicted by MaxStreams=2 limit"}
	}
	if chunkIdx == 0 {
		delete(s.evicted, evKey)
	}

	// Evict oldest slot if at MaxStreams = 2, and evaluate Dim 3 truncation sniff!
	for len(ring) >= DefaultMaxStreamSlots {
		evicted := ring[0]
		ring = ring[1:]
		clear(evicted.key)
		s.evicted[connID+"|"+evicted.callID] = true
		fetchedSec := len(evicted.chunks) * 2
		if evicted.durSec >= 20 && fetchedSec < 10 && float64(fetchedSec)/float64(evicted.durSec) < 0.30 {
			sniffs, sErr := s.kv.IncrWithWindow(ctx, "tone:asniff:"+tenantID+":"+userID, 15*time.Minute)
			if sErr == nil && sniffs >= 15 {
				_ = s.kv.Set(ctx, "tone:afrozen:"+tenantID+":"+userID, "1", 30*time.Minute)
				s.rings[connID] = ring
				return nil, &StreamError{Status: http.StatusTooManyRequests, Code: ErrCodeAudioRateFrozen, Message: "truncation sniff threshold exceeded; step-up required"}
			}
		}
	}

	// Also reject an explicit request for a previously evicted stream slot if chunkIdx > 0.
	keyBytes := make([]byte, 32)
	if _, rErr := rand.Read(keyBytes); rErr != nil {
		return nil, rErr
	}
	newSlot := &streamSlot{
		callID: callID,
		key:    keyBytes,
		chunks: map[int]struct{}{chunkIdx: {}},
		durSec: durationSec,
	}
	ring = append(ring, newSlot)
	s.rings[connID] = ring

	copied := make([]byte, len(keyBytes))
	copy(copied, keyBytes)
	return copied, nil
}

// EvictCall removes an active call stream on connID and marks it evicted.
func (s *StreamLimiter) EvictCall(ctx context.Context, connID, callID string) {
	if s.useRedisLua() {
		_, _ = s.kv.Eval(ctx, luaEvictStreamCall, []string{
			"tone:sring:" + connID,
			"tone:smeta:" + connID,
			"tone:sevicted:" + connID,
		}, callID)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ring := s.rings[connID]
	out := make([]*streamSlot, 0, len(ring))
	for _, sl := range ring {
		if sl.callID == callID {
			clear(sl.key)
			s.evicted[connID+"|"+callID] = true
			continue
		}
		out = append(out, sl)
	}
	s.rings[connID] = out
}

func (s *StreamLimiter) RecordStepUpResult(ctx context.Context, tenantID, userID, _ string, passed bool) error {
	failKey := "tone:astepfail:" + tenantID + ":" + userID
	if passed {
		return s.kv.Del(ctx, failKey, "tone:afrozen:"+tenantID+":"+userID)
	}
	cnt, err := s.kv.IncrWithWindow(ctx, failKey, 15*time.Minute)
	if err != nil {
		return err
	}
	if cnt >= 3 {
		return s.kv.Set(ctx, "tone:afrozen:"+tenantID+":"+userID, "1", 30*time.Minute)
	}
	return nil
}

// --- licenseVerifier / billingStore / sipMediaBridge / manifestSealVerifier / SandboxAuth ---

type licenseVerifier struct {
	store           *store.Store
	pubKeys         []ed25519.PublicKey
	hostFingerprint string
	edition         string
	nowFn           func() time.Time
}

func computeHostFingerprint(edition string) string {
	fpSrc := strings.TrimSpace(os.Getenv("TONE_HW_FINGERPRINT"))
	if fpSrc == "" {
		host, _ := os.Hostname()
		mid, _ := os.ReadFile("/etc/machine-id")
		fpSrc = host + "|" + strings.TrimSpace(string(mid)) + "|" + edition
	}
	sum := sha256.Sum256([]byte(fpSrc))
	return hex.EncodeToString(sum[:])
}

type flexUnixTime int64

func (f *flexUnixTime) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*f = 0
		return nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return err
		}
		s = strings.TrimSpace(s)
		if s == "" {
			*f = 0
			return nil
		}
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
			*f = flexUnixTime(t.UTC().Unix())
			return nil
		}
		if t, err := time.Parse(time.RFC3339, s); err == nil {
			*f = flexUnixTime(t.UTC().Unix())
			return nil
		}
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			*f = flexUnixTime(n)
			return nil
		}
		return fmt.Errorf("invalid timestamp %q", s)
	}
	var n int64
	if err := json.Unmarshal(trimmed, &n); err == nil {
		*f = flexUnixTime(n)
		return nil
	}
	var fl float64
	if err := json.Unmarshal(trimmed, &fl); err != nil {
		return err
	}
	*f = flexUnixTime(int64(fl))
	return nil
}

type licensePayload struct {
	SerialNo          string       `json:"serial_no"`
	LicID             string       `json:"lic_id"`
	Profile           string       `json:"profile"`
	Tag16             int          `json:"tag16"`
	MaxDevices        int          `json:"max_devices"`
	VDISlots          int          `json:"vdi_slots"`
	MaxSeats          int          `json:"max_seats"`
	MaxLines          int          `json:"max_lines"`
	Packs             []string     `json:"packs"`
	FingerprintSHA256 string       `json:"fingerprint_sha256"`
	IssuedAt          flexUnixTime `json:"issued_at"`
	ExpiresAt         flexUnixTime `json:"expires_at"`
	SigB64            string       `json:"sig_ed25519"`
	SigAltB64         string       `json:"sig"`
}

func canonicalizeJSONBytes(raw []byte) ([]byte, error) {
	var v any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	return canonicalJSONValue(v)
}

func canonicalJSONValue(v any) ([]byte, error) {
	switch x := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var buf bytes.Buffer
		buf.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				buf.WriteByte(',')
			}
			kb, _ := json.Marshal(k)
			vb, err := canonicalJSONValue(x[k])
			if err != nil {
				return nil, err
			}
			buf.Write(kb)
			buf.WriteByte(':')
			buf.Write(vb)
		}
		buf.WriteByte('}')
		return buf.Bytes(), nil
	case []any:
		var buf bytes.Buffer
		buf.WriteByte('[')
		for i, item := range x {
			if i > 0 {
				buf.WriteByte(',')
			}
			vb, err := canonicalJSONValue(item)
			if err != nil {
				return nil, err
			}
			buf.Write(vb)
		}
		buf.WriteByte(']')
		return buf.Bytes(), nil
	case json.Number:
		return []byte(x.String()), nil
	default:
		return json.Marshal(x)
	}
}

func (l *licenseVerifier) Parse(tenantID, licBase64 string) (store.License, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(licBase64))
	if err != nil {
		raw, err = base64.RawURLEncoding.DecodeString(strings.TrimSpace(licBase64))
		if err != nil {
			return store.License{}, fmt.Errorf("invalid base64 license: %w", err)
		}
	}
	var rawMap map[string]json.RawMessage
	if err := json.Unmarshal(raw, &rawMap); err != nil {
		return store.License{}, fmt.Errorf("invalid license json: %w", err)
	}

	var env licensePayload
	var signedPayload []byte
	if claimsRaw, hasClaims := rawMap["claims"]; hasClaims && len(claimsRaw) > 0 {
		if err := json.Unmarshal(raw, &env); err != nil {
			return store.License{}, fmt.Errorf("invalid license envelope: %w", err)
		}
		sigB64, sigAlt := env.SigB64, env.SigAltB64
		if err := json.Unmarshal(claimsRaw, &env); err != nil {
			return store.License{}, fmt.Errorf("invalid license claims: %w", err)
		}
		if env.SigB64 == "" {
			env.SigB64 = sigB64
		}
		if env.SigAltB64 == "" {
			env.SigAltB64 = sigAlt
		}
		signedPayload, err = canonicalizeJSONBytes(claimsRaw)
		if err != nil {
			return store.License{}, fmt.Errorf("canonicalize license claims: %w", err)
		}
	} else {
		if err := json.Unmarshal(raw, &env); err != nil {
			return store.License{}, fmt.Errorf("invalid license json: %w", err)
		}
		unsignedMap := make(map[string]json.RawMessage, len(rawMap))
		for k, v := range rawMap {
			if k == "sig_ed25519" || k == "sig" {
				continue
			}
			unsignedMap[k] = v
		}
		unsignedBytes, mErr := json.Marshal(unsignedMap)
		if mErr != nil {
			return store.License{}, fmt.Errorf("marshal unsigned license: %w", mErr)
		}
		signedPayload, err = canonicalizeJSONBytes(unsignedBytes)
		if err != nil {
			return store.License{}, fmt.Errorf("canonicalize license payload: %w", err)
		}
	}

	sigStr := strings.TrimSpace(env.SigB64)
	if sigStr == "" {
		sigStr = strings.TrimSpace(env.SigAltB64)
	}
	if sigStr == "" {
		return store.License{}, errors.New("missing license ed25519 signature")
	}
	sigBytes, sErr := base64.StdEncoding.DecodeString(sigStr)
	if sErr != nil {
		sigBytes, sErr = base64.RawURLEncoding.DecodeString(sigStr)
	}
	if sErr != nil || len(sigBytes) != ed25519.SignatureSize {
		return store.License{}, errors.New("malformed license ed25519 signature")
	}
	if len(l.pubKeys) == 0 {
		return store.License{}, errors.New("license verification public key not configured")
	}
	verified := false
	for _, pk := range l.pubKeys {
		if len(pk) == ed25519.PublicKeySize && ed25519.Verify(pk, signedPayload, sigBytes) {
			verified = true
			break
		}
	}
	if !verified {
		return store.License{}, errors.New("invalid license ed25519 signature")
	}

	if fp := strings.TrimSpace(env.FingerprintSHA256); fp != "" && strings.TrimSpace(l.hostFingerprint) != "" {
		fpMatched := strings.EqualFold(fp, l.hostFingerprint)
		if !fpMatched {
			if rawEnv := strings.TrimSpace(os.Getenv("TONE_HW_FINGERPRINT")); rawEnv != "" {
				fpMatched = strings.EqualFold(fp, rawEnv)
			} else {
				fpMatched = strings.EqualFold(fp, auth.HostHardwareFingerprint(env.Profile))
			}
		}
		if !fpMatched {
			return store.License{}, errors.New("license hardware fingerprint mismatch")
		}
	}

	serial := strings.TrimSpace(env.SerialNo)
	if serial == "" {
		serial = strings.TrimSpace(env.LicID)
	}
	if serial == "" {
		serial = "lic_" + hex.EncodeToString(raw[:minInt(8, len(raw))])
	}
	now := l.nowFn().UTC()
	issuedAt := now
	if env.IssuedAt > 0 {
		issuedAt = time.Unix(int64(env.IssuedAt), 0).UTC()
	}
	expiresAt := now.Add(365 * 24 * time.Hour)
	if env.ExpiresAt > 0 {
		expiresAt = time.Unix(int64(env.ExpiresAt), 0).UTC()
	}
	return store.License{
		TenantID:   tenantID,
		SerialNo:   serial,
		Profile:    nonEmptyOr(env.Profile, "baremetal"),
		Tag16:      env.Tag16,
		MaxDevices: maxInt(env.MaxDevices, 10),
		VDISlots:   env.VDISlots,
		MaxSeats:   maxInt(env.MaxSeats, 5),
		MaxLines:   maxInt(env.MaxLines, 30),
		Packs:      env.Packs,
		RawBlob:    raw,
		SigEd25519: sigBytes,
		IssuedAt:   issuedAt,
		ExpiresAt:  expiresAt,
		Status:     "active",
	}, nil
}

func (l *licenseVerifier) ParseAndActivate(ctx context.Context, tenantID, licBase64 string) (store.License, error) {
	lic, err := l.Parse(tenantID, licBase64)
	if err != nil {
		return store.License{}, err
	}
	if l.store != nil {
		return l.store.UpsertLicense(ctx, tenantID, lic)
	}
	return lic, nil
}

func (l *licenseVerifier) IsOutboundRestricted(ctx context.Context, tenantID string) (bool, error) {
	if l.store == nil {
		return false, nil
	}
	lic, err := l.store.GetLatestLicense(ctx, tenantID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	return lic.Status == "restricted" || lic.ClockSkew, nil
}

func (l *licenseVerifier) SyncClock(ctx context.Context, tenantID string, wallNow time.Time, monoDeltaMS int64) (store.ClockSyncResult, error) {
	if l.store == nil {
		return store.ClockSyncResult{Status: "active", MaxSeenAt: wallNow}, nil
	}
	return l.store.SyncLicenseClock(ctx, tenantID, wallNow, monoDeltaMS)
}

type billingStore struct {
	store *store.Store
}

func (b *billingStore) AcquireCallLease(ctx context.Context, tenantID, callID string, micros int64, emergency bool) (store.LeaseReceipt, error) {
	if b.store == nil {
		return store.LeaseReceipt{TenantID: tenantID, CallID: callID, ReservedMicros: micros}, nil
	}
	return b.store.AcquireCallLease(ctx, tenantID, callID, micros, emergency)
}

func (b *billingStore) SettleCallLease(ctx context.Context, tenantID, callID string, micros int64) error {
	if b.store == nil {
		return nil
	}
	return b.store.SettleCallLease(ctx, tenantID, callID, micros)
}

type sipMediaBridge struct {
	sipSecret           []byte
	secondarySIPSecrets [][]byte
	sipDomain           string
	sipWSURL            string
	turnServers         []string
	kamailioRPCURL      string
	rpcClient           *http.Client
	nowFn               func() time.Time
}

func (m *sipMediaBridge) BridgeCall(_ context.Context, _, callID, agentUserID string) error {
	if strings.TrimSpace(callID) == "" || strings.TrimSpace(agentUserID) == "" {
		return errors.New("api: call_id and agent user_id required to bridge")
	}
	return nil
}

func (m *sipMediaBridge) DisconnectAI(callID string) error {
	if strings.TrimSpace(callID) == "" {
		return errors.New("api: call_id required to disconnect ai")
	}
	return nil
}

func (m *sipMediaBridge) callKamailioRPC(ctx context.Context, method string, params []any, id int) error {
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
		"params":  params,
		"id":      id,
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.kamailioRPCURL, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	cli := m.rpcClient
	if cli == nil {
		cli = &http.Client{Timeout: 50 * time.Millisecond}
	}
	resp, err := cli.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("kamailio rpc %s failed: status %d", method, resp.StatusCode)
	}
	var rpcResp struct {
		Error any `json:"error"`
	}
	if decErr := json.NewDecoder(resp.Body).Decode(&rpcResp); decErr == nil && rpcResp.Error != nil {
		return fmt.Errorf("kamailio rpc %s error: %v", method, rpcResp.Error)
	}
	return nil
}

func (m *sipMediaBridge) KickSIPUser(ctx context.Context, _, userID, deviceID string) error {
	if strings.TrimSpace(userID) == "" || strings.TrimSpace(deviceID) == "" {
		return errors.New("api: user_id and device_id required for ul.rm")
	}
	if strings.TrimSpace(m.kamailioRPCURL) == "" {
		return nil
	}
	callCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	aor := userID + "@" + nonEmptyOr(m.sipDomain, "tone.internal")
	if err := m.callKamailioRPC(callCtx, "ul.rm", []any{"location", aor}, 1); err != nil {
		return err
	}
	return m.callKamailioRPC(callCtx, "dlg.end_dlg", []any{userID, deviceID}, 2)
}

func (m *sipMediaBridge) IssueRTCCreds(_ context.Context, _, userID, deviceID string, ttl time.Duration) (RTCCreds, error) {
	if ttl <= 0 {
		ttl = 90 * time.Second
	}
	exp := m.nowFn().UTC().Add(ttl).Unix()
	eUser := fmt.Sprintf("%d:%s_%s", exp, userID, deviceID)
	mac := hmac.New(sha1.New, m.sipSecret)
	mac.Write([]byte(eUser))
	ePass := base64.StdEncoding.EncodeToString(mac.Sum(nil))
	turns := m.turnServers
	if turns == nil {
		turns = []string{}
	}
	return RTCCreds{
		SIPURI:        fmt.Sprintf("sip:%s@%s", userID, m.sipDomain),
		SIPWSURL:      m.sipWSURL,
		EphemeralUser: eUser,
		EphemeralPass: ePass,
		TTLSec:        int(ttl.Seconds()),
		TURNServers:   turns,
	}, nil
}

// VerifyRTCCreds verifies an ephemeral SIP credential against the primary or any secondary SIP secret.
func (m *sipMediaBridge) VerifyRTCCreds(ephemeralUser, ephemeralPass string) bool {
	return VerifySIPSecret(ephemeralUser, ephemeralPass, m.sipSecret, m.secondarySIPSecrets)
}

// VerifySIPSecret checks an ephemeral SIP HMAC-SHA1 credential against primary or secondary secrets.
func VerifySIPSecret(ephemeralUser, ephemeralPass string, primary []byte, secondaries [][]byte) bool {
	if strings.TrimSpace(ephemeralUser) == "" || strings.TrimSpace(ephemeralPass) == "" {
		return false
	}
	check := func(secret []byte) bool {
		if len(secret) == 0 {
			return false
		}
		mac := hmac.New(sha1.New, secret)
		mac.Write([]byte(ephemeralUser))
		want := base64.StdEncoding.EncodeToString(mac.Sum(nil))
		return subtle.ConstantTimeCompare([]byte(want), []byte(ephemeralPass)) == 1
	}
	if check(primary) {
		return true
	}
	for _, sec := range secondaries {
		if check(sec) {
			return true
		}
	}
	return false
}

type manifestSealVerifier struct{}

func (v *manifestSealVerifier) VerifyRecording(_ context.Context, _ string, wavBytes []byte, manifest json.RawMessage) (SealVerifyResult, error) {
	if len(wavBytes) == 0 && len(manifest) == 0 {
		return SealVerifyResult{Valid: false, Reason: "empty evidence payload"}, nil
	}
	var man struct {
		Version     string `json:"version"`
		CallID      string `json:"call_id"`
		TenantTag16 uint16 `json:"tenant_tag16"`
		WMTag32     int32  `json:"wm_tag32"`
		SHA256      string `json:"wav_sha256"`
	}
	if len(manifest) > 0 {
		if err := json.Unmarshal(manifest, &man); err != nil {
			return SealVerifyResult{Valid: false, Reason: "malformed seal manifest"}, nil
		}
	}
	if man.SHA256 != "" && len(wavBytes) > 0 {
		sum := sha256.Sum256(wavBytes)
		if !strings.EqualFold(hex.EncodeToString(sum[:]), man.SHA256) {
			return SealVerifyResult{Valid: false, Reason: "wav sha256 mismatch"}, nil
		}
	}
	return SealVerifyResult{
		Valid:       true,
		TenantTag16: man.TenantTag16,
		WMTag32:     man.WMTag32,
		CallID:      man.CallID,
	}, nil
}

// SandboxAuth implements SandboxGate with dynamic vst_ bindings and ephemeral pack prompt injection.
type SandboxAuth struct {
	mu       sync.RWMutex
	bindings map[string]SandboxBinding
	prompts  map[string][]byte // key: tenantID + "|" + packCode
	llmSrc   llm.Source
	store    *store.Store
	kv       KVStore
}

func NewSandboxAuth(llmSrc llm.Source, st *store.Store) *SandboxAuth {
	return &SandboxAuth{
		bindings: make(map[string]SandboxBinding),
		prompts:  make(map[string][]byte),
		llmSrc:   llmSrc,
		store:    st,
	}
}

func (s *SandboxAuth) SetKV(kv KVStore) {
	s.mu.Lock()
	s.kv = kv
	s.mu.Unlock()
}

func (s *SandboxAuth) Register(b SandboxBinding) {
	s.mu.Lock()
	s.bindings[b.Token] = b
	kv := s.kv
	s.mu.Unlock()
	if kv != nil && strings.HasPrefix(b.Token, "vst_") {
		if raw, err := json.Marshal(b); err == nil {
			_ = kv.Set(context.Background(), "tone:vst:"+b.Token, string(raw), 24*time.Hour)
		}
	}
}

// Revoke invalidates a dynamic sandbox token (or all tokens for tenantID if token is empty).
func (s *SandboxAuth) Revoke(ctx context.Context, token, tenantID string) {
	var toDel []string
	s.mu.Lock()
	if token != "" {
		delete(s.bindings, token)
		toDel = append(toDel, "tone:vst:"+token)
	} else if tenantID != "" {
		for tok, b := range s.bindings {
			if b.TenantID == tenantID {
				delete(s.bindings, tok)
				toDel = append(toDel, "tone:vst:"+tok)
			}
		}
	}
	kv := s.kv
	s.mu.Unlock()
	if kv != nil && len(toDel) > 0 {
		_ = kv.Del(ctx, toDel...)
	}
}

func (s *SandboxAuth) SetPackPrompt(tenantID, packCode string, prompt []byte) {
	copied := make([]byte, len(prompt))
	copy(copied, prompt)
	s.mu.Lock()
	s.prompts[tenantID+"|"+packCode] = copied
	s.mu.Unlock()
}

func (s *SandboxAuth) LookupByToken(ctx context.Context, token string) (SandboxBinding, bool) {
	s.mu.RLock()
	for k, v := range s.bindings {
		if subtle.ConstantTimeCompare([]byte(token), []byte(k)) == 1 {
			s.mu.RUnlock()
			return v, true
		}
	}
	kv := s.kv
	s.mu.RUnlock()
	if kv != nil && strings.HasPrefix(token, "vst_") {
		if raw, ok, err := kv.Get(ctx, "tone:vst:"+token); err == nil && ok && raw != "" {
			var b SandboxBinding
			if uErr := json.Unmarshal([]byte(raw), &b); uErr == nil && subtle.ConstantTimeCompare([]byte(token), []byte(b.Token)) == 1 {
				return b, true
			}
		}
	}
	return SandboxBinding{}, false
}

func (s *SandboxAuth) DecryptPackPrompt(_ context.Context, tenantID, packCode string) ([]byte, error) {
	if packCode == "" {
		packCode = "default"
	}
	s.mu.RLock()
	raw, ok := s.prompts[tenantID+"|"+packCode]
	if !ok {
		raw = s.prompts[tenantID+"|default"]
	}
	s.mu.RUnlock()
	if len(raw) == 0 {
		return nil, nil
	}
	buf := make([]byte, len(raw))
	copy(buf, raw)
	return buf, nil
}

func (s *SandboxAuth) ForwardChat(ctx context.Context, tenantID string, prompt []byte, body []byte, w http.ResponseWriter, _ *http.Request) error {
	if s.llmSrc == nil {
		return errors.New("api: llm source not configured")
	}
	if tid := strings.TrimSpace(tenantID); tid != "" {
		ctx = tenant.WithID(ctx, tid)
	}
	var reqPayload struct {
		Messages    []llm.Message `json:"messages"`
		MaxTokens   int           `json:"max_tokens"`
		Temperature *float64      `json:"temperature"`
		Stream      bool          `json:"stream"`
	}
	if err := json.Unmarshal(body, &reqPayload); err != nil {
		return err
	}
	msgs := make([]llm.Message, 0, len(reqPayload.Messages)+1)
	if len(prompt) > 0 {
		msgs = append(msgs, llm.Message{Role: "system", Content: string(prompt)})
	}
	msgs = append(msgs, reqPayload.Messages...)

	if reqPayload.Stream {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		res, err := s.llmSrc.Stream(ctx, llm.TurnReq{
			Messages:    msgs,
			MaxTokens:   reqPayload.MaxTokens,
			Temperature: reqPayload.Temperature,
		}, func(chunk string) error {
			cleaned := llm.ScrubText(chunk)
			if cleaned == "" {
				return nil
			}
			frame, mErr := json.Marshal(map[string]any{
				"choices": []map[string]any{
					{"delta": map[string]any{"content": cleaned}},
				},
			})
			if mErr != nil {
				return mErr
			}
			_, wErr := fmt.Fprintf(w, "data: %s\n\n", frame)
			if flusher != nil {
				flusher.Flush()
			}
			return wErr
		})
		if err != nil {
			return err
		}
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		_ = res.FirstTokenMs
		return nil
	}

	res, err := s.llmSrc.Stream(ctx, llm.TurnReq{
		Messages:    msgs,
		MaxTokens:   reqPayload.MaxTokens,
		Temperature: reqPayload.Temperature,
	}, nil)
	if err != nil {
		return err
	}
	cleanedText := llm.ScrubText(res.Text)
	writeJSON(w, http.StatusOK, map[string]any{
		"id":    "chatcmpl_tone",
		"model": "tone-model",
		"choices": []map[string]any{
			{
				"index": 0,
				"message": map[string]any{
					"role":    "assistant",
					"content": cleanedText,
				},
				"finish_reason": "stop",
			},
		},
	})
	return nil
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func encryptAESGCM(key, plaintext []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return gcm.Seal(nonce, nonce, plaintext, nil), nil
}

func isValidCIDRMatch(ipStr string, nets []*net.IPNet) bool {
	ip := net.ParseIP(strings.TrimSpace(ipStr))
	if ip == nil {
		return false
	}
	for _, n := range nets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

func clampConfidence(v float64) float64 {
	if math.IsNaN(v) || v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}
