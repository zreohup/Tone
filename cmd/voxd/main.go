package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"vox/internal/api"
	"vox/internal/audio"
	"vox/internal/auth"
	"vox/internal/kb"
	"vox/internal/llm"
	"vox/internal/mcp"
	"vox/internal/outbox"
	"vox/internal/seal"
	"vox/internal/seed"
	"vox/internal/sip"
	"vox/internal/speech"
	"vox/internal/store"
	"vox/internal/tenant"
	"vox/internal/trunk"
)

var (
	version                 = "dev"
	defaultEdition          = string(tenant.ModeOnPrem)
	defaultTestStoreFactory func(kbCli *kb.Client) RuntimeStore
)

// EnvLookup resolves an environment variable key.
type EnvLookup func(key string) string

// Config holds runtime assembly parameters for voxd.
// On EDITION=onprem, zero Go-side model configuration variables exist:
// internal/llm/dsh.go watches $DSH_HOME read-only via fsnotify.
// On EDITION=cloud, internal/llm/platform.go connects solely to the control-plane /v1 gateway.
type Config struct {
	Edition         string
	Role            string
	DatabaseURL     string
	RedisAddr       string
	PortalAddr      string
	OpsAddr         string
	ProxyAddr       string
	MCPListenAddr   string
	MCPAuthToken    string
	TenantHeader    string
	PackDir         string
	VoxPackPath     string
	LicensePath     string
	LicenseProfile  string
	ORTLibPath      string
	VADModelPath    string
	VoiceModelPath  string
	ESLAddr         string
	ESLPassword     string
	ASRURL          string
	TTSURL          string
	SIPDomain       string
	SIPWSURL        string
	WeKnoraURL      string
	WeKnoraAPIKey   string
	DSHHome         string
	DSBotURL        string
	DSBotToken      string
	PlatformGateway string
	RunnerSock      string
	DockerSock      string
	BootstrapPath   string
	AudioDir                string
	DiskMinFreePct          float64
	BrandName               string
	KamailioRPCURL          string
	LicensePubKey           ed25519.PublicKey
	SecondaryLicensePubKeys []ed25519.PublicKey
	VDISealPubKey           ed25519.PublicKey
	ProvisionKey            []byte
	RunnerSecret            string
	MediaToken              string
	SIPSecret               []byte
	SecondarySIPSecrets     [][]byte
	SealSecret              []byte
	StateDir                string
	SealKeyFile             string
	TOTPKey                 []byte
	JWTSigningPriv          ed25519.PrivateKey
	LicenseSignPriv         ed25519.PrivateKey
	WebDistDir              string
	SIPRegAddr              string
	CACertPath              string
	TLSCertSHA256           string
	Qwen3TTSURL             string
	MOSSLocalTTSURL         string
	VoxCPMTTSURL            string
	MingTTSURL              string
	OpenAITTSURL            string
}

func firstNonEmptyEnv(lookup EnvLookup, keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(lookup(k)); v != "" {
			return v
		}
	}
	return ""
}

// LoadConfig parses process environment according to EDITION=onprem|cloud rules.
func LoadConfig(lookup EnvLookup) (Config, error) {
	if lookup == nil {
		lookup = os.Getenv
	}
	ed := strings.ToLower(strings.TrimSpace(lookup("EDITION")))
	if ed == "" {
		ed = strings.ToLower(strings.TrimSpace(defaultEdition))
	}
	if ed == "" {
		ed = string(tenant.ModeOnPrem)
	}
	if ed != string(tenant.ModeOnPrem) && ed != string(tenant.ModeCloud) {
		return Config{}, fmt.Errorf("voxd: invalid EDITION %q (must be onprem or cloud)", ed)
	}

	role := strings.ToLower(strings.TrimSpace(lookup("VOX_ROLE")))
	if role == "" {
		role = "daemon"
	}
	if role != "daemon" && role != "runner" {
		return Config{}, fmt.Errorf("voxd: invalid VOX_ROLE %q (must be daemon or runner)", role)
	}

	portalAddr := firstNonEmptyEnv(lookup, "VOX_PORTAL_ADDR", "VOX_LISTEN_ADDR")
	if portalAddr == "" {
		portalAddr = ":8080"
	}
	opsAddr := firstNonEmptyEnv(lookup, "VOX_OPS_ADDR", "VOX_MGMT_ADDR")
	if opsAddr == "" {
		opsAddr = "127.0.0.1:8081"
	}
	proxyAddr := firstNonEmptyEnv(lookup, "VOX_PROXY_ADDR", "VOX_GATEWAY_ADDR")
	if proxyAddr == "" {
		proxyAddr = ":18080"
	}
	mcpAddr := firstNonEmptyEnv(lookup, "MCP_ADDR", "VOX_MCP_ADDR")
	if mcpAddr == "" {
		mcpAddr = mcp.DefaultListenAddr
	}
	packDir := strings.TrimSpace(lookup("VOX_PACK_DIR"))
	if packDir == "" {
		packDir = "packs/default"
	}
	licProfile := strings.TrimSpace(lookup("VOX_LIC_PROFILE"))
	if licProfile == "" {
		licProfile = "baremetal"
	}
	tenantHdr := strings.TrimSpace(lookup("VOX_TENANT_HEADER"))
	if tenantHdr == "" {
		tenantHdr = "X-Tenant-ID"
	}
	runnerSock := strings.TrimSpace(lookup("VOX_RUNNER_SOCK"))
	if runnerSock == "" {
		runnerSock = outbox.DefaultRunnerSocket
	}
	dockerSock := strings.TrimSpace(lookup("VOX_DOCKER_SOCK"))
	if dockerSock == "" {
		dockerSock = defaultDockerSock
	}
	stateDir := strings.TrimSpace(lookup("VOX_STATE_DIR"))
	sealKeyFile := strings.TrimSpace(lookup("VOX_SEAL_KEY_FILE"))
	if sealKeyFile == "" && stateDir != "" {
		sealKeyFile = filepath.Join(stateDir, "secrets", "seal_secret")
	}

	bootPath := firstNonEmptyEnv(lookup, "VOX_BOOTSTRAP_TOKEN_PATH", "VOX_BOOTSTRAP_TOKEN_FILE")
	if bootPath == "" {
		if stateDir != "" {
			bootPath = filepath.Join(stateDir, "bootstrap.token")
		} else {
			bootPath = api.DefaultBootstrapTokenPath
		}
	}
	audioDir := strings.TrimSpace(lookup("VOX_AUDIO_DIR"))
	if audioDir == "" && stateDir != "" {
		audioDir = filepath.Join(stateDir, "recordings")
	}
	sipRegAddr := strings.TrimSpace(lookup("VOX_SIP_REG_ADDR"))
	if sipRegAddr == "" {
		sipRegAddr = "0.0.0.0:5062"
	}

	totpKey, err := parseOptional32ByteKey(lookup("VOX_TOTP_KEY"), "VOX_TOTP_KEY")
	if err != nil {
		return Config{}, err
	}
	jwtSignPriv, err := parseOptionalEd25519PrivKey(lookup("VOX_JWT_SEED_HEX"), "VOX_JWT_SEED_HEX")
	if err != nil {
		return Config{}, err
	}
	licSignPriv, err := parseOptionalEd25519PrivKey(lookup("VOX_LICENSE_PRIVKEY_HEX"), "VOX_LICENSE_PRIVKEY_HEX")
	if err != nil {
		return Config{}, err
	}
	sipDomain := strings.TrimSpace(lookup("VOX_SIP_DOMAIN"))
	if sipDomain == "" {
		sipDomain = "vox.internal"
	}
	sipWSURL := strings.TrimSpace(lookup("VOX_SIP_WS_URL"))
	if sipWSURL == "" {
		sipWSURL = "wss://127.0.0.1:7443"
	}

	var licPub ed25519.PublicKey
	var secLicPubs []ed25519.PublicKey
	if pkCSV := strings.TrimSpace(lookup("VOX_LICENSE_PUBKEY_HEX")); pkCSV != "" {
		if parsedKeys, decErr := auth.ParseLicensePubKeys(pkCSV); decErr == nil && len(parsedKeys) > 0 {
			licPub = parsedKeys[0]
			if len(parsedKeys) > 1 {
				secLicPubs = parsedKeys[1:]
			}
		}
	}
	var sipSecret []byte
	var secSIPSecrets [][]byte
	if sipCSV := strings.TrimSpace(lookup("VOX_SIP_SECRET")); sipCSV != "" {
		for _, part := range strings.Split(sipCSV, ",") {
			if s := strings.TrimSpace(part); s != "" {
				if len(sipSecret) == 0 {
					sipSecret = []byte(s)
				} else {
					secSIPSecrets = append(secSIPSecrets, []byte(s))
				}
			}
		}
	}
	diskMinPct := defaultDiskMinFreePct
	if rawPct := strings.TrimSpace(lookup("VOX_DISK_MIN_FREE_PCT")); rawPct != "" {
		if v, pErr := strconv.ParseFloat(rawPct, 64); pErr == nil && v > 0 && v < 100 {
			diskMinPct = v
		}
	}
	var vdiPub ed25519.PublicKey
	if pkHex := strings.TrimSpace(lookup("VOX_VDI_SEAL_PUBKEY_HEX")); pkHex != "" {
		if raw, decErr := hex.DecodeString(pkHex); decErr == nil && len(raw) == ed25519.PublicKeySize {
			vdiPub = ed25519.PublicKey(raw)
		}
	}

	cfg := Config{
		Edition:                 ed,
		Role:                    role,
		DatabaseURL:             strings.TrimSpace(lookup("DATABASE_URL")),
		RedisAddr:               strings.TrimSpace(lookup("REDIS_ADDR")),
		PortalAddr:              portalAddr,
		OpsAddr:                 opsAddr,
		ProxyAddr:               proxyAddr,
		MCPListenAddr:           mcpAddr,
		MCPAuthToken:            strings.TrimSpace(lookup("VOX_MCP_TOKEN")),
		TenantHeader:            tenantHdr,
		PackDir:                 packDir,
		VoxPackPath:             strings.TrimSpace(lookup("VOX_PACK_FILE")),
		LicensePath:             strings.TrimSpace(lookup("VOX_LICENSE_PATH")),
		LicenseProfile:          licProfile,
		ORTLibPath:              firstNonEmptyEnv(lookup, "VOX_ORT_LIB", "VOX_ORT_LIB_PATH"),
		VADModelPath:            strings.TrimSpace(lookup("VOX_VAD_MODEL_ENC")),
		VoiceModelPath:          strings.TrimSpace(lookup("VOX_VOICE_MODEL_ENC")),
		ESLAddr:                 strings.TrimSpace(lookup("VOX_ESL_ADDR")),
		ESLPassword:             strings.TrimSpace(lookup("VOX_ESL_PASSWORD")),
		ASRURL:                  strings.TrimSpace(lookup("VOX_ASR_URL")),
		TTSURL:                  strings.TrimSpace(lookup("VOX_TTS_URL")),
		SIPDomain:               sipDomain,
		SIPWSURL:                sipWSURL,
		WeKnoraURL:              strings.TrimSpace(lookup("WEKNORA_URL")),
		WeKnoraAPIKey:           strings.TrimSpace(lookup("WEKNORA_API_KEY")),
		DSHHome:                 strings.TrimSpace(lookup("DSH_HOME")),
		DSBotURL:                strings.TrimSpace(lookup("DSBOT_URL")),
		DSBotToken:              strings.TrimSpace(lookup("DSBOT_TOKEN")),
		PlatformGateway:         firstNonEmptyEnv(lookup, "PLATFORM_GATEWAY_URL", "VOX_PLATFORM_GATEWAY_URL"),
		RunnerSock:              runnerSock,
		DockerSock:              dockerSock,
		BootstrapPath:           bootPath,
		AudioDir:                audioDir,
		DiskMinFreePct:          diskMinPct,
		BrandName:               strings.TrimSpace(lookup("VOX_BRAND_NAME")),
		KamailioRPCURL:          strings.TrimSpace(lookup("VOX_KAMAILIO_RPC")),
		LicensePubKey:           licPub,
		SecondaryLicensePubKeys: secLicPubs,
		VDISealPubKey:           vdiPub,
		ProvisionKey:            []byte(strings.TrimSpace(lookup("VOX_PROVISION_HMAC_KEY"))),
		RunnerSecret:            strings.TrimSpace(lookup("VOX_RUNNER_SECRET")),
		MediaToken:              strings.TrimSpace(lookup("VOX_MEDIA_TOKEN")),
		SIPSecret:               sipSecret,
		SecondarySIPSecrets:     secSIPSecrets,
		SealSecret:              []byte(strings.TrimSpace(lookup("VOX_SEAL_SECRET"))),
		StateDir:                stateDir,
		SealKeyFile:             sealKeyFile,
		TOTPKey:                 totpKey,
		JWTSigningPriv:          jwtSignPriv,
		LicenseSignPriv:         licSignPriv,
		WebDistDir:              strings.TrimSpace(lookup("VOX_WEB_DIR")),
		SIPRegAddr:              sipRegAddr,
		CACertPath:              strings.TrimSpace(lookup("VOX_CA_CERT_PATH")),
		TLSCertSHA256:           strings.TrimSpace(lookup("VOX_TLS_CERT_SHA256")),
		Qwen3TTSURL:             strings.TrimRight(strings.TrimSpace(lookup("VOX_QWEN3_TTS_URL")), "/"),
		MOSSLocalTTSURL:         strings.TrimRight(strings.TrimSpace(lookup("VOX_MOSS_LOCAL_TTS_URL")), "/"),
		VoxCPMTTSURL:            strings.TrimRight(strings.TrimSpace(lookup("VOX_VOXCPM_TTS_URL")), "/"),
		MingTTSURL:              strings.TrimRight(strings.TrimSpace(lookup("VOX_MING_TTS_URL")), "/"),
		OpenAITTSURL:            strings.TrimRight(strings.TrimSpace(lookup("VOX_OPENAI_TTS_URL")), "/"),
	}

	if role == "daemon" && ed == string(tenant.ModeCloud) && cfg.PlatformGateway == "" {
		return Config{}, errors.New("voxd: cloud edition requires PLATFORM_GATEWAY_URL")
	}

	return cfg, nil
}

// RuntimeStore combines the persistence contracts required by MCP, Outbox Relay, and Seed Loader.
type RuntimeStore interface {
	mcp.Backend
	outbox.Store
	seed.Store
	Close()
}

// Dependencies allows injecting external store, llm, and tenant context hooks during assembly.
type Dependencies struct {
	Store         RuntimeStore
	LLM           llm.Source
	Vault         *seal.Vault
	InjectTenant  func(ctx context.Context, tenantID string) context.Context
	ExtractTenant func(ctx context.Context) (string, bool)
	SkipAutoSeed  bool
	KV            api.KVStore
	MediaBridge   api.MediaBridge
	SealVerifier  api.SealVerifier
	ESLClient     *sip.ESLClient
}

// Runtime holds all assembled voxd services across the 4 daemon planes.
type Runtime struct {
	Config        Config
	Logger        *slog.Logger
	LogRing       *DiagLogRing
	DiagDeps      diagProbeDeps
	Store         RuntimeStore
	PGStore       *store.Store
	Vault         *seal.Vault
	NetPolicy     seal.NetPolicy
	LLM           llm.Source
	LLMRouter     *llm.TenantRouter
	fallbackLLM   llm.Source
	KBClient      *kb.Client
	BotClient     *outbox.DSBotClient
	RunnerClient  *outbox.RunnerClient
	Relay         *outbox.Relay
	MCPGateway    *mcp.Gateway
	Portal        *api.Portal
	Billing       *tenant.Meter
	Assets        *auth.UnsealedAssets
	ClockAnchor   auth.MonotonicAnchor
	InferPool     *seal.InferencePool
	Media         *voxMediaBridge
	MediaWS       *mediaWSServer
	LiveRouter    *speech.LiveRouter
	SpeechRouter  *speech.TenantSpeechRouter
	VoicePool     *api.VoicePool
	Metrics       *voxMetrics
	ESLSupervisor *sip.Supervisor
	TrunkTable    *sip.TrunkTable
	Registrar     *sip.Registrar
	sipRegMu      sync.Mutex
	sipRegUDP     net.PacketConn
	sipRegTCP     net.Listener
	TrunkRESP     *trunk.RESPClient
	TrunkGate     *trunk.RedisGate
	NullMon       *trunk.NullMonitor
	HTTPServer    *http.Server // :8090 MCP, /metrics, /internal/media/ws & /healthz
	PortalServer  *http.Server // :8080 main REST/WSS + /api/bot
	OpsServer     *http.Server // :8081 onprem emergency ops
	ProxyServer   *http.Server // :18080 sandbox LLM/KB proxy
}

// Assemble wires store, llm, kb, outbox, seed, billing, seal, auth, sip, speech, audio, trunk, api, and mcp.
func Assemble(ctx context.Context, cfg Config, logger *slog.Logger, deps Dependencies) (*Runtime, error) {
	var logRing *DiagLogRing
	if logger == nil {
		logger, logRing = NewLoggerWithRing(os.Stdout, slog.LevelInfo)
	} else {
		logRing = LogRingFromHandler(logger.Handler())
	}

	var kbCli *kb.Client
	if cfg.WeKnoraURL != "" && cfg.WeKnoraAPIKey != "" {
		createdKB, err := kb.NewClient(kb.Config{
			BaseURL: cfg.WeKnoraURL,
			APIKey:  cfg.WeKnoraAPIKey,
		})
		if err != nil {
			return nil, fmt.Errorf("voxd: init kb client: %w", err)
		}
		kbCli = createdKB
	}

	st := deps.Store
	var pgSt *store.Store
	if st == nil {
		if cfg.DatabaseURL != "" {
			opened, openErr := store.Open(ctx, cfg.DatabaseURL)
			if openErr != nil {
				return nil, fmt.Errorf("voxd: connect postgres: %w", openErr)
			}
			pgSt = opened
			st = newPGStore(opened, kbCli, cfg.Edition)
		} else if defaultTestStoreFactory != nil {
			st = defaultTestStoreFactory(kbCli)
		} else {
			return nil, errors.New("voxd: DATABASE_URL is required")
		}
	} else if wrapped, ok := st.(*pgStore); ok {
		pgSt = wrapped.PGStore()
	}

	// Ensure current + next monthly partitions immediately on startup.
	if pgSt != nil {
		if pErr := pgSt.EnsureMonthlyPartitions(ctx, 2); pErr != nil {
			logger.Warn("startup ensure monthly partitions failed", slog.Any("err", pErr))
		}
	}

	// Initialize persistent envelope encryption vault & deterministic subkeys.
	// Never silently fall back to an ephemeral key in daemon mode or when backed by PG/key file.
	vault := deps.Vault
	ownsVault := false
	needVault := pgSt != nil ||
		strings.TrimSpace(cfg.SealKeyFile) != "" ||
		strings.TrimSpace(cfg.StateDir) != "" ||
		strings.TrimSpace(os.Getenv("VOX_SEAL_KEY")) != "" ||
		strings.TrimSpace(os.Getenv("VOX_SEAL_KEY_FILE")) != ""
	if vault == nil && needVault {
		loadedVault, vErr := seal.EnsureOrLoadVault(cfg.SealKeyFile)
		if vErr != nil {
			st.Close()
			return nil, fmt.Errorf("voxd: init seal vault: %w", vErr)
		}
		vault = loadedVault
		ownsVault = true
	}

	totpEncKey := cfg.TOTPKey
	jwtSignPriv := cfg.JWTSigningPriv
	licSignPriv := cfg.LicenseSignPriv
	wavSealSecret := cfg.SealSecret
	if vault != nil {
		if len(totpEncKey) == 0 {
			derived, dErr := vault.DeriveSubkey(seal.PurposeTOTPAES256, 32)
			if dErr != nil {
				if ownsVault {
					vault.Close()
				}
				st.Close()
				return nil, fmt.Errorf("voxd: derive totp subkey: %w", dErr)
			}
			totpEncKey = derived
		}
		if len(jwtSignPriv) == 0 {
			seedBytes, dErr := vault.DeriveSubkey(seal.PurposeJWTEd25519, ed25519.SeedSize)
			if dErr != nil {
				if ownsVault {
					vault.Close()
				}
				st.Close()
				return nil, fmt.Errorf("voxd: derive jwt subkey: %w", dErr)
			}
			jwtSignPriv = ed25519.NewKeyFromSeed(seedBytes)
			clear(seedBytes)
		}
		if len(licSignPriv) == 0 {
			seedBytes, dErr := vault.DeriveSubkey(seal.PurposeLicEd25519, ed25519.SeedSize)
			if dErr != nil {
				if ownsVault {
					vault.Close()
				}
				st.Close()
				return nil, fmt.Errorf("voxd: derive license subkey: %w", dErr)
			}
			licSignPriv = ed25519.NewKeyFromSeed(seedBytes)
			clear(seedBytes)
		}
		if len(wavSealSecret) == 0 {
			derived, dErr := vault.DeriveSubkey("vox:subkey:wav-seal-hmac:v1", 32)
			if dErr != nil {
				if ownsVault {
					vault.Close()
				}
				st.Close()
				return nil, fmt.Errorf("voxd: derive wav seal subkey: %w", dErr)
			}
			wavSealSecret = derived
		}
	}

	netPolicy := seal.DefaultNetPolicy(cfg.Edition)
	safeHTTP := netPolicy.SafeHTTPClient(15 * time.Second)

	// On onprem startup, unseal .lic via auth.UnsealBootstrapAny (primary + rotated secondary pubkeys).
	var allLicPubs []ed25519.PublicKey
	if len(cfg.LicensePubKey) == ed25519.PublicKeySize {
		allLicPubs = append(allLicPubs, cfg.LicensePubKey)
	}
	allLicPubs = append(allLicPubs, cfg.SecondaryLicensePubKeys...)
	secLicPubs := append([]ed25519.PublicKey(nil), cfg.SecondaryLicensePubKeys...)
	if len(licSignPriv) == ed25519.PrivateKeySize {
		derivedPub := licSignPriv.Public().(ed25519.PublicKey)
		if !hasEd25519PubKey(allLicPubs, derivedPub) {
			allLicPubs = append(allLicPubs, derivedPub)
			secLicPubs = append(secLicPubs, derivedPub)
		}
	}

	var unsealed *auth.UnsealedAssets
	if cfg.Edition == string(tenant.ModeOnPrem) && cfg.LicensePath != "" && len(allLicPubs) > 0 {
		licRaw, rErr := os.ReadFile(cfg.LicensePath)
		if rErr != nil {
			st.Close()
			return nil, fmt.Errorf("voxd: read license %s: %w", cfg.LicensePath, rErr)
		}
		anchors := auth.CollectHostAnchors(cfg.LicenseProfile)
		assets, uErr := auth.UnsealBootstrapAny(allLicPubs, licRaw, anchors)
		if uErr != nil {
			st.Close()
			return nil, fmt.Errorf("voxd: unseal license %s: %w", cfg.LicensePath, uErr)
		}
		unsealed = &assets
		logger.Info("onprem license unsealed",
			slog.String("lic_id", assets.Claims.LicID),
			slog.String("profile", assets.Claims.Profile),
			slog.Int("tag16", assets.Claims.Tag16),
			slog.Int("matched_slot", assets.MatchedSlot),
		)
	}

	// Initialize voiceprint + VAD inference pool using derived KONNX when available.
	var inferPool *seal.InferencePool
	if unsealed != nil || cfg.ORTLibPath != "" || cfg.VADModelPath != "" || cfg.VoiceModelPath != "" {
		poolCfg := seal.PoolConfig{
			ORTLibPath: cfg.ORTLibPath,
			Logger:     logger,
		}
		if unsealed != nil {
			poolCfg.ONNXKey32 = unsealed.KONNX[:]
		}
		if cfg.VADModelPath != "" {
			if raw, rErr := os.ReadFile(cfg.VADModelPath); rErr == nil {
				poolCfg.VADModelEnc = raw
			} else {
				logger.Warn("read encrypted vad model failed", slog.String("path", cfg.VADModelPath), slog.Any("err", rErr))
			}
		}
		if cfg.VoiceModelPath != "" {
			if raw, rErr := os.ReadFile(cfg.VoiceModelPath); rErr == nil {
				poolCfg.VoiceModelEnc = raw
			} else {
				logger.Warn("read encrypted voice model failed", slog.String("path", cfg.VoiceModelPath), slog.Any("err", rErr))
			}
		}
		if len(poolCfg.VADModelEnc) > 0 || len(poolCfg.VoiceModelEnc) > 0 || unsealed != nil {
			pool, pErr := seal.NewInferencePool(poolCfg)
			if pErr != nil {
				if unsealed != nil {
					unsealed.Clear()
				}
				st.Close()
				return nil, fmt.Errorf("voxd: init inference pool: %w", pErr)
			}
			inferPool = pool
		}
	}

	llmSrc := deps.LLM
	if llmSrc == nil {
		if cfg.Edition == string(tenant.ModeCloud) {
			createdCloud, llmErr := llm.NewPlatformSource(llm.PlatformConfig{
				GatewayURL:     cfg.PlatformGateway,
				RequireBalance: true,
			})
			if llmErr != nil {
				if inferPool != nil {
					inferPool.Close()
				}
				if unsealed != nil {
					unsealed.Clear()
				}
				st.Close()
				return nil, fmt.Errorf("voxd: init cloud platform llm: %w", llmErr)
			}
			llmSrc = createdCloud
		} else if cfg.DSHHome != "" {
			if info, statErr := os.Stat(cfg.DSHHome); statErr == nil && info.IsDir() {
				createdDSH, llmErr := llm.NewDSHSource(cfg.DSHHome)
				if llmErr != nil {
					if inferPool != nil {
						inferPool.Close()
					}
					if unsealed != nil {
						unsealed.Clear()
					}
					st.Close()
					return nil, fmt.Errorf("voxd: init dsh llm: %w", llmErr)
				}
				llmSrc = createdDSH
			}
		}
	}

	var botCli *outbox.DSBotClient
	if cfg.DSBotToken != "" {
		createdBot, err := outbox.NewDSBotClient(outbox.DSBotConfig{
			BaseURL: cfg.DSBotURL,
			DSHHome: cfg.DSHHome,
			Token:   cfg.DSBotToken,
		})
		if err != nil {
			if inferPool != nil {
				inferPool.Close()
			}
			if unsealed != nil {
				unsealed.Clear()
			}
			st.Close()
			return nil, fmt.Errorf("voxd: init ds-bot client: %w", err)
		}
		botCli = createdBot
	}

	var runnerCli *outbox.RunnerClient
	if cfg.RunnerSock != "" {
		runnerCli = outbox.NewRunnerClient(cfg.RunnerSock)
	}

	var notifyListener outbox.NotifyListener
	if pgSt != nil {
		notifyListener = pgSt
	}
	relay, err := outbox.NewRelay(outbox.RelayConfig{
		Store:        st,
		Listener:     notifyListener,
		BotClient:    botCli,
		Runner:       runnerCli,
		PollInterval: 500 * time.Millisecond,
		OnCycleError: func(cycleErr error) {
			logger.Error("outbox relay cycle error", slog.Any("err", cycleErr))
		},
	})
	if err != nil {
		if inferPool != nil {
			inferPool.Close()
		}
		if unsealed != nil {
			unsealed.Clear()
		}
		st.Close()
		return nil, fmt.Errorf("voxd: init outbox relay: %w", err)
	}

	// Seed encrypted .voxpack in-memory via KPack if configured, else directory seed.
	var diagBotSpec outbox.EnsureGroupSpec
	if !deps.SkipAutoSeed {
		if unsealed != nil && cfg.VoxPackPath != "" {
			blob, rErr := os.ReadFile(cfg.VoxPackPath)
			if rErr != nil {
				if inferPool != nil {
					inferPool.Close()
				}
				unsealed.Clear()
				st.Close()
				return nil, fmt.Errorf("voxd: read voxpack %s: %w", cfg.VoxPackPath, rErr)
			}
			pack, tag16, uErr := seed.UnsealVoxPack(blob, unsealed.KPack)
			if uErr != nil {
				if inferPool != nil {
					inferPool.Close()
				}
				unsealed.Clear()
				st.Close()
				return nil, fmt.Errorf("voxd: unseal voxpack %s: %w", cfg.VoxPackPath, uErr)
			}
			if sErr := applyUnsealedPack(ctx, st, tenant.LocalID, pack); sErr != nil {
				if inferPool != nil {
					inferPool.Close()
				}
				unsealed.Clear()
				st.Close()
				return nil, fmt.Errorf("voxd: seed unsealed voxpack: %w", sErr)
			}
			diagBotSpec = extractDiagBotSpec(pack.Groups)
			logger.Info("encrypted voxpack unsealed and loaded in memory",
				slog.String("pack", pack.Code),
				slog.Uint64("tag16", uint64(tag16)),
			)
		} else if cfg.PackDir != "" {
			if _, statErr := os.Stat(cfg.PackDir); statErr == nil {
				if pack, rErr := seed.ReadPack(cfg.PackDir); rErr == nil {
					diagBotSpec = extractDiagBotSpec(pack.Groups)
				}
				loader, loadInitErr := seed.NewLoader(st)
				if loadInitErr != nil {
					if inferPool != nil {
						inferPool.Close()
					}
					if unsealed != nil {
						unsealed.Clear()
					}
					st.Close()
					return nil, fmt.Errorf("voxd: init seed loader: %w", loadInitErr)
				}
				rep, loadErr := loader.LoadDir(ctx, tenant.LocalID, cfg.PackDir)
				if loadErr != nil {
					if inferPool != nil {
						inferPool.Close()
					}
					if unsealed != nil {
						unsealed.Clear()
					}
					st.Close()
					return nil, fmt.Errorf("voxd: load pack %s: %w", cfg.PackDir, loadErr)
				}
				logger.Info("industry pack loaded",
					slog.String("pack", rep.PackCode),
					slog.String("version", rep.Version),
					slog.String("digest", rep.Digest),
				)
			}
		}
	} else if cfg.PackDir != "" {
		if pack, rErr := seed.ReadPack(cfg.PackDir); rErr == nil {
			diagBotSpec = extractDiagBotSpec(pack.Groups)
		}
	}

	injectFn := deps.InjectTenant
	if injectFn == nil {
		injectFn = tenant.WithID
	}
	extractFn := deps.ExtractTenant
	if extractFn == nil {
		extractFn = func(c context.Context) (string, bool) {
			id, rErr := tenant.ResolveID(c, tenant.Mode(cfg.Edition))
			if rErr != nil || id == "" {
				return "", false
			}
			return id, true
		}
	}

	var hybridKB *kb.HybridRetriever
	if pgSt != nil || kbCli != nil {
		hybridKB = kb.NewHybridRetriever(pgSt, kbCli)
	}
	mcpGW, err := mcp.NewGateway(mcp.Config{
		Edition:        cfg.Edition,
		Backend:        st,
		HybridKB:       hybridKB,
		TenantHeader:   cfg.TenantHeader,
		BearerToken:    cfg.MCPAuthToken,
		InjectContext:  injectFn,
		ExtractContext: extractFn,
	})
	if err != nil {
		if inferPool != nil {
			inferPool.Close()
		}
		if unsealed != nil {
			unsealed.Clear()
		}
		st.Close()
		return nil, fmt.Errorf("voxd: init mcp gateway: %w", err)
	}

	var billing *tenant.Meter
	if pgSt != nil {
		billing, err = tenant.NewMeter(tenant.Mode(cfg.Edition), pgSt)
		if err != nil {
			if inferPool != nil {
				inferPool.Close()
			}
			if unsealed != nil {
				unsealed.Clear()
			}
			st.Close()
			return nil, fmt.Errorf("voxd: init billing: %w", err)
		}
	}

	kv := deps.KV
	if kv == nil && cfg.RedisAddr != "" {
		kv = api.NewRedisClient(cfg.RedisAddr, "", 0)
	}

	// Trunk plane: RedisGate + NullMonitor + startup HealFromStore.
	metrics := newVoxMetrics(cfg.AudioDir, cfg.DiskMinFreePct)
	metrics.ortOnlineFn = func() bool {
		return inferPool != nil && inferPool.UsingNativeORT()
	}

	var trunkRESP *trunk.RESPClient
	var trunkGate *trunk.RedisGate
	if cfg.RedisAddr != "" {
		trunkRESP = trunk.NewRESPClient(cfg.RedisAddr, "", 0)
		trunkGate = trunk.NewRedisGate(trunkRESP)
		if pgSt != nil {
			if trunks, tErr := pgSt.ListTrunks(ctx, tenant.LocalID); tErr == nil {
				for _, tr := range trunks {
					if healed, hErr := trunkGate.HealFromStore(ctx, pgSt, tenant.LocalID, tr.ID, time.Now()); hErr != nil {
						logger.Warn("trunk redis self-heal failed", slog.String("trunk_id", tr.ID), slog.Any("err", hErr))
					} else if healed > 0 {
						logger.Info("trunk redis self-healed active leases", slog.String("trunk_id", tr.ID), slog.Int("healed", healed))
					}
				}
			}
		}
	}
	nullMon := trunk.NewNullMonitor(trunk.NullMonitorConfig{
		RedisGate: trunkGate,
		OnCooldown: func(_ context.Context, tenantID, routeID string, until time.Time) error {
			logger.Warn("outbound route auto-cooldown triggered",
				slog.String("tenant_id", tenantID),
				slog.String("route_id", routeID),
				slog.Time("until", until),
			)
			return nil
		},
	})

	// Media plane: auto-reconnecting ESL Supervisor + OverflowBridge + streaming speech Pipeline + stereo audio.
	eslCli := deps.ESLClient
	var eslSup *sip.Supervisor
	if eslCli == nil && cfg.ESLAddr != "" {
		eslSup = sip.NewSupervisor(sip.SupervisorConfig{
			Addr:     cfg.ESLAddr,
			Password: cfg.ESLPassword,
			OnStateChange: func(connected bool, sErr error) {
				if connected {
					logger.Info("freeswitch esl connected", slog.String("addr", cfg.ESLAddr))
				} else if sErr != nil {
					logger.Warn("freeswitch esl disconnected", slog.String("addr", cfg.ESLAddr), slog.Any("err", sErr))
				}
			},
			OnEvent: func(evCtx context.Context, ev *sip.Event) {
				if ev.Name() != "CHANNEL_HANGUP_COMPLETE" {
					return
				}
				callID := ev.Header("variable_vox_call_id")
				if callID == "" {
					callID = ev.UUID()
				}
				tid := ev.Header("variable_vox_tenant_id")
				if tid == "" {
					tid = tenant.LocalID
				}
				trunkID := ev.Header("variable_vox_trunk_id")
				routeID := ev.Header("variable_vox_route_id")
				if trunkGate != nil && trunkID != "" && callID != "" {
					if rErr := trunkGate.ReleaseCall(evCtx, trunkID, callID); rErr != nil {
						logger.Warn("trunk release call failed", slog.String("call_id", callID), slog.Any("err", rErr))
					}
				}
				billSec, _ := strconv.Atoi(ev.Header("variable_billsec"))
				sipCode, _ := strconv.Atoi(ev.Header("variable_sip_term_status"))
				if nullMon != nil && routeID != "" {
					if _, nErr := nullMon.RecordOutcome(evCtx, trunk.CallOutcome{
						TenantID:     tid,
						TrunkID:      trunkID,
						RouteID:      routeID,
						Direction:    ev.Header("Call-Direction"),
						SIPCode:      sipCode,
						Answered:     billSec > 0,
						TalkDuration: time.Duration(billSec) * time.Second,
						At:           time.Now().UTC(),
					}); nErr != nil {
						logger.Warn("null monitor record outcome failed", slog.String("call_id", callID), slog.Any("err", nErr))
					}
				}
				if billing != nil && cfg.Edition == string(tenant.ModeCloud) && callID != "" {
					actualMicros := int64(billSec) * 1000
					if sErr := billing.SettleCallLease(tenant.WithID(evCtx, tid), callID, actualMicros); sErr != nil {
						logger.Warn("cloud settle call lease failed", slog.String("call_id", callID), slog.Any("err", sErr))
					}
				}
			},
		})
	}
	metrics.eslConnectedFn = func() bool {
		if eslCli != nil {
			return true
		}
		return eslSup != nil && eslSup.Connected()
	}

	mediaBridge := newVoxMediaBridge(voxMediaConfig{
		ESL:            eslCli,
		Supervisor:     eslSup,
		ASRURL:         cfg.ASRURL,
		TTSURL:         cfg.TTSURL,
		SIPSecret:      cfg.SIPSecret,
		SIPDomain:      cfg.SIPDomain,
		SIPWSURL:       cfg.SIPWSURL,
		KamailioRPCURL: cfg.KamailioRPCURL,
		Logger:         logger,
	})

	credBridge := &storeCredBridge{pg: pgSt}
	secretBridge := &vaultSecretOpener{vault: vault}
	var llmRouter *llm.TenantRouter
	var activeLLM llm.Source = llmSrc
	if pgSt != nil || llmSrc != nil {
		llmRouter = llm.NewTenantRouter(llm.TenantRouterConfig{
			Edition:    cfg.Edition,
			Resolver:   credBridge,
			Opener:     secretBridge,
			Fallback:   llmSrc,
			HTTPClient: safeHTTP,
		})
		activeLLM = llmRouter
	}

	trunkTable := sip.NewTrunkTable(func(tCtx context.Context, tid string) ([]sip.TrunkSnapshot, error) {
		return loadTenantTrunkSnapshots(tCtx, pgSt, tid)
	})

	registrar := sip.NewRegistrar(sip.RegistrarConfig{
		Realm: cfg.SIPDomain,
		ResolveTrunk: func(rCtx context.Context, authUser string) (*sip.TrunkAuthRecord, error) {
			if pgSt == nil {
				return nil, sip.ErrTrunkNotFound
			}
			cred, rErr := pgSt.ResolveSIPRegistration(rCtx, authUser)
			if rErr != nil {
				return nil, rErr
			}
			return &sip.TrunkAuthRecord{
				TenantID:  cred.TenantID,
				TrunkID:   cred.TrunkID,
				ManagedBy: cred.ManagedBy,
				AuthUser:  cred.AuthUser,
				SecretEnc: cred.SecretEnc,
				DEKWrap:   cred.DEKWrap,
				Enabled:   cred.Enabled,
			}, nil
		},
		VerifySecret: func(_ context.Context, rec *sip.TrunkAuthRecord, verify func(plain []byte) bool) error {
			if vault == nil {
				return seal.ErrVaultKeyMissing
			}
			return vault.BorrowSecret(rec.DEKWrap, seal.CredAAD{
				TenantID:  rec.TenantID,
				Kind:      "trunk",
				ManagedBy: rec.ManagedBy,
				RecordID:  rec.TrunkID,
			}, rec.SecretEnc, func(plain []byte) error {
				verify(plain)
				return nil
			})
		},
		TouchRegistration: func(tCtx context.Context, b sip.RegBinding, expiresSec int) error {
			if pgSt == nil {
				return nil
			}
			if _, tErr := pgSt.TouchSIPRegistration(tCtx, store.SIPRegTouchInput{
				TenantID:   b.TenantID,
				TrunkID:    b.TrunkID,
				SourceAddr: b.SourceAddr,
				ContactURI: b.ContactURI,
				UserAgent:  b.UserAgent,
				ExpiresSec: expiresSec,
			}); tErr != nil {
				return tErr
			}
			if nErr := trunkTable.HandleNotify(tCtx, b.TenantID); nErr != nil {
				logger.Warn("refresh trunk table after sip register failed", slog.String("tenant_id", b.TenantID), slog.Any("err", nErr))
			}
			return nil
		},
	})

	// Register outbound call_queue batch consumer (disk guard -> TrunkGate.ReserveOutbound -> dynamic TrunkTable + BorrowSecret -> ESL.Originate).
	relay.RegisterTopic(outbox.TopicCallQueue, func(qCtx context.Context, rec outbox.Record) error {
		if low, freeB, ratio := metrics.CheckDiskLowSpace(); low {
			logger.Warn("disk low-space guard rejecting bulk outbound batch",
				slog.Uint64("free_bytes", freeB),
				slog.Float64("free_pct", ratio*100.0),
				slog.String("outbox_id", rec.ID),
			)
			return errors.New("voxd: bulk outbound paused due to low disk space")
		}
		var batch struct {
			mcp.QueueCallsInput
			CallID  string `json:"call_id"`
			TrunkID string `json:"trunk_id"`
			RouteID string `json:"route_id"`
		}
		if jErr := json.Unmarshal(rec.Payload, &batch); jErr != nil {
			return fmt.Errorf("decode call_queue payload: %w", jErr)
		}
		activeESL := mediaBridge.activeESL()
		if activeESL == nil {
			return errors.New("voxd: esl disconnected for outbound batch")
		}
		tid := strings.TrimSpace(rec.TenantID)
		if tid == "" {
			tid = tenant.LocalID
		}
		routeRef := firstNonEmpty(batch.RouteID, batch.RoutePattern)
		var route store.Route
		if pgSt != nil && routeRef != "" {
			if rtRow, rErr := pgSt.GetRoute(qCtx, tid, routeRef); rErr == nil {
				route = rtRow
			}
		}
		for idx, tgt := range batch.Targets {
			callID := fmt.Sprintf("%s_%d", rec.IdempotencyKey, idx+1)
			if idx == 0 && strings.TrimSpace(batch.CallID) != "" {
				callID = strings.TrimSpace(batch.CallID)
			}
			if cidRaw, ok := tgt.Variables["call_id"].(string); ok && strings.TrimSpace(cidRaw) != "" {
				callID = strings.TrimSpace(cidRaw)
			}
			reqTrunkID := firstNonEmpty(batch.TrunkID, route.TrunkID)
			if tidRaw, ok := tgt.Variables["trunk_id"].(string); ok && strings.TrimSpace(tidRaw) != "" {
				reqTrunkID = strings.TrimSpace(tidRaw)
			}
			snap, trMeta, hasSnap := resolveOutboundTrunk(qCtx, pgSt, trunkTable, tid, reqTrunkID)
			gateTrunkID := sanitizeCode(batch.RoutePattern)
			if hasSnap {
				gateTrunkID = snap.TrunkID
			}
			if trunkGate != nil {
				quota := trunk.TrunkQuota{
					MaxLines:       30,
					MaxTrunkCPS:    10,
					MaxNumberCPS:   1,
					MaxAttempts24h: 3,
				}
				if hasSnap && trMeta.MaxLines > 0 {
					quota.MaxLines = trMeta.MaxLines
				}
				if hasSnap && trMeta.CPSLimit > 0 {
					quota.MaxTrunkCPS = trMeta.CPSLimit
				}
				if hasSnap && trMeta.RetryCap24h > 0 {
					quota.MaxAttempts24h = trMeta.RetryCap24h
				}
				dec, gErr := trunkGate.ReserveOutbound(qCtx, gateTrunkID, batch.RoutePattern, callID, tgt.Phone, quota, time.Now())
				if gErr != nil {
					return gErr
				}
				if !dec.Allowed {
					logger.Warn("outbound target denied by trunk gate",
						slog.String("call_id", callID),
						slog.String("code", string(dec.Code)),
					)
					continue
				}
			}
			oErr := originateOutboundCall(qCtx, activeESL, pgSt, vault, trunkTable, tid, callID, batch.RoutePattern, route.DID, tgt.Phone, snap, trMeta, hasSnap, logger)
			if oErr != nil {
				if trunkGate != nil {
					_ = trunkGate.ReleaseCall(qCtx, gateTrunkID, callID)
				}
				return fmt.Errorf("originate %s: %s", callID, sip.RedactESLCommand(oErr.Error()))
			}
		}
		return nil
	})

	var qimKeyCopy []byte
	var qimTag16 uint16
	if unsealed != nil {
		qimKeyCopy = make([]byte, len(unsealed.KQIM))
		copy(qimKeyCopy, unsealed.KQIM[:])
		qimTag16 = uint16(unsealed.Claims.Tag16)
	}
	voicePool := api.NewVoicePool(kv)
	voiceVault := api.LoadVoiceVaultFromEnv()
	speechRouter := speech.NewTenantSpeechRouter(
		cfg.Edition,
		credBridge,
		secretBridge,
		safeHTTP,
		mediaBridge.asr,
		mediaBridge.tts,
	)
	voiceRefCache := speech.NewVoiceRefCache(128, 32<<20)
	var voiceLookup speech.VoiceLookup
	if pgSt != nil {
		voiceLookup = pgSt
	}
	voiceResolver := speech.NewVoiceResolver(voiceLookup, voiceRefCache)
	var qwen3TTS *speech.Qwen3TTSClient
	if cfg.Qwen3TTSURL != "" {
		qwen3TTS = speech.NewQwen3TTSClient(cfg.Qwen3TTSURL, "", safeHTTP)
	}
	var mossLocalTTS *speech.MOSSLocalClient
	if cfg.MOSSLocalTTSURL != "" {
		mossLocalTTS = speech.NewMOSSLocalClient(cfg.MOSSLocalTTSURL, "", safeHTTP)
	}
	var voxCPMTTS *speech.VoxCPMClient
	if cfg.VoxCPMTTSURL != "" {
		voxCPMTTS = speech.NewVoxCPMClient(cfg.VoxCPMTTSURL, "", safeHTTP)
	}
	var mingTTS *speech.MingClient
	if cfg.MingTTSURL != "" {
		mingTTS = speech.NewMingClient(cfg.MingTTSURL, "", safeHTTP)
	}
	var openAITTS *speech.OpenAISpeechClient
	if cfg.OpenAITTSURL != "" {
		openAITTS = speech.NewOpenAISpeechClient(cfg.OpenAITTSURL, "", safeHTTP)
	}
	cascadeDrv := speech.NewCascadeDriver().
		WithVoiceResolver(voiceResolver).
		WithQwen3TTS(qwen3TTS).
		WithMOSSLocalTTS(mossLocalTTS).
		WithVoxCPM(voxCPMTTS).
		WithMing(mingTTS).
		WithOpenAITTS(openAITTS)
	if hybridKB != nil {
		cascadeDrv.WithHybridKB(hybridKB)
	}
	mcpGW.SetVoiceHub(&voxVoiceHub{
		edition:       cfg.Edition,
		pgStore:       pgSt,
		vault:         vault,
		audioDir:      cfg.AudioDir,
		qimKey:        qimKeyCopy,
		ttsURL:        cfg.TTSURL,
		qwen3TTS:      qwen3TTS,
		mossLocalTTS:  mossLocalTTS,
		voxCPMTTS:     voxCPMTTS,
		mingTTS:       mingTTS,
		openAITTS:     openAITTS,
		voiceRefCache: voiceRefCache,
		speechRouter:  speechRouter,
	})
	if syncErr := syncVoiceStudioSkill(cfg.PackDir, cfg.DSHHome); syncErr != nil {
		logger.Warn("sync voice-studio skill skipped", slog.Any("err", syncErr))
	}
	speechRouter.LiveRouter().Register(cascadeDrv)
	liveRouter := speechRouter.LiveRouter()
	var voiceDispatch *api.VoiceDispatchClient
	if cfg.Edition == string(tenant.ModeCloud) && cfg.PlatformGateway != "" {
		voiceDispatch = api.NewVoiceDispatchClient(cfg.PlatformGateway, safeHTTP)
	}
	dispatchTok := cfg.RunnerSecret
	if dispatchTok == "" {
		dispatchTok = string(cfg.ProvisionKey)
	}
	defaultGuard := speech.NewGuardEngine(nil)
	if pgSt != nil {
		if rows, gErr := pgSt.ListGuards(ctx, tenant.LocalID); gErr == nil {
			if rules := guardRulesFromStore(rows); len(rules) > 0 {
				if rErr := defaultGuard.Reload(rules); rErr != nil {
					logger.Warn("preload default guards failed", slog.Any("err", rErr))
				}
			}
		} else {
			logger.Warn("list default guards failed", slog.Any("err", gErr))
		}
	}

	mediaWS := newMediaWSServer(mediaWSConfig{
		Edition:       cfg.Edition,
		Bridge:        mediaBridge,
		InferPool:     inferPool,
		Guard:         defaultGuard,
		LiveRouter:    liveRouter,
		SpeechRouter:  speechRouter,
		VoiceResolver: voiceResolver,
		LLMRouter:     llmRouter,
		Vault:         vault,
		VoicePool:     voicePool,
		VoiceDispatch: voiceDispatch,
		DispatchToken: dispatchTok,
		MediaToken:    cfg.MediaToken,
		MCPGateway:    mcpGW,
		Store:         st,
		PGStore:       pgSt,
		KBClient:      kbCli,
		LLM:           activeLLM,
		BotClient:     botCli,
		AudioDir:      cfg.AudioDir,
		SealSecret:    wavSealSecret,
		QIMKey:        qimKeyCopy,
		TenantTag16:   qimTag16,
		Metrics:       metrics,
		Logger:        logger,
	})
	mediaBridge.AttachMediaWS(mediaWS)

	portalMedia := deps.MediaBridge
	if portalMedia == nil {
		portalMedia = mediaBridge
	}

	sealVer := deps.SealVerifier
	if sealVer == nil {
		sealVer = &wavVerifier{
			pgStore:     pgSt,
			secret:      wavSealSecret,
			qimKey:      qimKeyCopy,
			tenantTag16: qimTag16,
		}
	}

	ttsPreviewFn := func(pCtx context.Context, tenantID, voiceID, sampleText string) ([]byte, error) {
		return synthesizeTenantTTSPreview(pCtx, speechRouter, tenantID, voiceID, sampleText)
	}

	var billingGate api.BillingGate
	if billing != nil {
		billingGate = &billingHook{billing: billing}
	}

	diagDeps := &diagProbeDeps{
		Edition:         cfg.Edition,
		TenantID:        tenant.LocalID,
		DatabaseURL:     cfg.DatabaseURL,
		PGStore:         pgSt,
		RedisAddr:       cfg.RedisAddr,
		KV:              kv,
		ESLAddr:         cfg.ESLAddr,
		ESLClient:       eslCli,
		ESLSupervisor:   eslSup,
		InferPool:       inferPool,
		AudioDir:        cfg.AudioDir,
		DiskMinFreePct:  cfg.DiskMinFreePct,
		DSHHome:         cfg.DSHHome,
		DSBotURL:        cfg.DSBotURL,
		DSBotToken:      cfg.DSBotToken,
		BotClient:       botCli,
		DiagGroupID:     diagBotSpec.LogicalID,
		DiagGroupName:   diagBotSpec.GroupName,
		LLM:             llmSrc,
		PlatformGateway: cfg.PlatformGateway,
		VoicePool:       voicePool,
		VoiceDispatch:   voiceDispatch,
	}
	if cfg.Edition == string(tenant.ModeCloud) {
		diagDeps.TenantID = "ops"
	}

	var diagGroupProvider func(context.Context, string) (string, error)
	if cfg.Edition == string(tenant.ModeOnPrem) && botCli != nil {
		diagGroupProvider = func(pCtx context.Context, tid string) (string, error) {
			spec := diagBotSpec
			if strings.TrimSpace(spec.LogicalID) == "" {
				spec.LogicalID = "grp_sys_diag"
			}
			if strings.TrimSpace(spec.Role) == "" {
				spec.Role = "sys_diag"
			}
			if strings.TrimSpace(spec.GroupName) == "" {
				spec.GroupName = "系统自检与故障运维群"
			}
			if strings.TrimSpace(spec.BotName) == "" {
				spec.BotName = "系统运维专员"
			}
			res, eErr := botCli.EnsureGroup(pCtx, spec)
			if eErr != nil {
				return "", eErr
			}
			if pgSt != nil {
				_ = pgSt.MergeTenantMeta(pCtx, tid, cfg.Edition, map[string]any{
					"diag_group_id":      res.Group.ID,
					"diag_bot_id":        res.Bot.ID,
					"diag_seed_group_id": spec.LogicalID,
					"diag_group_name":    spec.GroupName,
					"diag_bot_name":      spec.BotName,
				}, "")
			}
			return res.Group.ID, nil
		}
	}

	portal, err := api.NewPortal(api.Config{
		Edition:                 cfg.Edition,
		Vault:                   vault,
		Store:                   pgSt,
		KV:                      kv,
		VoicePool:               voicePool,
		VoiceVault:              voiceVault,
		TTSPreviewFn:            ttsPreviewFn,
		VoiceRefCache:           voiceRefCache,
		WebDistDir:              cfg.WebDistDir,
		TOTPEncKey:              totpEncKey,
		JWTSigningPriv:          jwtSignPriv,
		LicenseSignPriv:         licSignPriv,
		RunnerSecret:            cfg.RunnerSecret,
		Billing:                 billingGate,
		Media:                   portalMedia,
		MediaWSHandler:          mediaWS.PortalHandler(),
		LoopbackWSHandler:       mediaWS.LoopbackHandler(),
		CACertPath:              cfg.CACertPath,
		TLSCertSHA256:           cfg.TLSCertSHA256,
		Seal:                    sealVer,
		MCP:                     mcpGW,
		KB:                      kbCli,
		BotClient:               botCli,
		Runner:                  runnerCli,
		LLM:                     activeLLM,
		BrandName:               cfg.BrandName,
		BootstrapTokenPath:      cfg.BootstrapPath,
		DSBotWebBaseURL:         cfg.DSBotURL,
		ProvisionHMACKey:        cfg.ProvisionKey,
		WeKnoraBaseURL:          cfg.WeKnoraURL,
		WeKnoraAPIKey:           cfg.WeKnoraAPIKey,
		VDISealPubKey:           cfg.VDISealPubKey,
		LicensePubKey:           cfg.LicensePubKey,
		SecondaryLicensePubKeys: secLicPubs,
		SIPSecret:               cfg.SIPSecret,
		SecondarySIPSecrets:     cfg.SecondarySIPSecrets,
		SIPDomain:               cfg.SIPDomain,
		SIPWSURL:                cfg.SIPWSURL,
		KamailioRPCURL:          cfg.KamailioRPCURL,
		AudioBaseDir:            cfg.AudioDir,
		DiagBotSpec:             diagBotSpec,
		DiagGroupProvider:       diagGroupProvider,
		DiagRunner: func(rCtx context.Context, tid string) (api.DiagRunResult, error) {
			d := *diagDeps
			d.TenantID = tid
			return runServerDiag(rCtx, d, logRing), nil
		},
	})
	if err != nil {
		if inferPool != nil {
			inferPool.Close()
		}
		if unsealed != nil {
			unsealed.Clear()
		}
		if eslCli != nil {
			_ = eslCli.Close()
		}
		st.Close()
		return nil, fmt.Errorf("voxd: init portal: %w", err)
	}
	mediaBridge.AttachHub(portal.Hub())
	diagDeps.EnsureDiagGroup = portal.EnsureSysDiagGroup
	diagDeps.TenantID = portal.OpsTenantID()

	mcpMux := http.NewServeMux()
	mcpMux.Handle(mcp.MountPath, mcpGW.Handler())
	mcpMux.Handle(mcp.MountPath+"/", mcpGW.Handler())
	mcpMux.Handle("/metrics", metrics)
	mcpMux.Handle("/internal/media/ws", mediaWS.InternalHandler())
	mcpMux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		health := map[string]any{
			"status":  "ok",
			"version": version,
		}
		if inferPool != nil {
			health["ort"] = inferPool.ORTHealth()
		}
		if encErr := json.NewEncoder(w).Encode(health); encErr != nil {
			logger.Warn("write healthz failed", slog.Any("err", encErr))
		}
	})

	mcpSrv := &http.Server{
		Addr:              cfg.MCPListenAddr,
		Handler:           mcpMux,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	portalSrv := &http.Server{
		Addr:              cfg.PortalAddr,
		Handler:           portal.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	var opsSrv *http.Server
	if portal.OpsHandler() != nil {
		opsSrv = &http.Server{
			Addr:              cfg.OpsAddr,
			Handler:           portal.OpsHandler(),
			ReadHeaderTimeout: 5 * time.Second,
			IdleTimeout:       60 * time.Second,
		}
	}

	proxySrv := &http.Server{
		Addr:              cfg.ProxyAddr,
		Handler:           portal.ProxyHandler(),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	return &Runtime{
		Config:        cfg,
		Logger:        logger,
		LogRing:       logRing,
		DiagDeps:      *diagDeps,
		Store:         st,
		PGStore:       pgSt,
		Vault:         vault,
		NetPolicy:     netPolicy,
		LLM:           activeLLM,
		LLMRouter:     llmRouter,
		fallbackLLM:   llmSrc,
		KBClient:      kbCli,
		BotClient:     botCli,
		RunnerClient:  runnerCli,
		Relay:         relay,
		MCPGateway:    mcpGW,
		Portal:        portal,
		Billing:       billing,
		Assets:        unsealed,
		ClockAnchor:   auth.NewMonotonicAnchor(),
		InferPool:     inferPool,
		Media:         mediaBridge,
		MediaWS:       mediaWS,
		LiveRouter:    liveRouter,
		SpeechRouter:  speechRouter,
		VoicePool:     voicePool,
		Metrics:       metrics,
		ESLSupervisor: eslSup,
		TrunkTable:    trunkTable,
		Registrar:     registrar,
		TrunkRESP:     trunkRESP,
		TrunkGate:     trunkGate,
		NullMon:       nullMon,
		HTTPServer:    mcpSrv,
		PortalServer:  portalSrv,
		OpsServer:     opsSrv,
		ProxyServer:   proxySrv,
	}, nil
}

func applyUnsealedPack(ctx context.Context, st seed.Store, tenantID string, pack *seed.Pack) error {
	for _, grp := range pack.Groups {
		if err := st.UpsertGroup(ctx, tenantID, grp); err != nil {
			return fmt.Errorf("upsert group %s: %w", grp.ID, err)
		}
	}
	if strings.TrimSpace(pack.SpeechCfg.Code) != "" {
		if err := st.UpsertSpeechCfg(ctx, tenantID, pack.SpeechCfg); err != nil {
			return fmt.Errorf("upsert speech_cfg %s: %w", pack.SpeechCfg.Code, err)
		}
	}
	for _, sc := range pack.Schemas {
		if err := st.UpsertSchema(ctx, tenantID, sc); err != nil {
			return fmt.Errorf("upsert schema %s: %w", sc.Code, err)
		}
	}
	for _, gd := range pack.Guards {
		if err := st.UpsertGuard(ctx, tenantID, gd); err != nil {
			return fmt.Errorf("upsert guard %s: %w", gd.Code, err)
		}
	}
	for _, res := range pack.Resources {
		if err := st.UpsertResource(ctx, tenantID, res); err != nil {
			return fmt.Errorf("upsert resource %s: %w", res.ID, err)
		}
	}
	for _, sch := range pack.Schedules {
		if _, err := st.UpsertSchedule(ctx, tenantID, sch); err != nil {
			return fmt.Errorf("upsert schedule %s: %w", sch.ResourceID, err)
		}
	}
	for _, rt := range pack.Routes {
		if err := st.UpsertRoute(ctx, tenantID, rt); err != nil {
			return fmt.Errorf("upsert route %s: %w", rt.Pattern, err)
		}
	}
	return nil
}

// Close releases LLM watchers, ORT sessions, ESL/Redis/SIP connections, derived keys, and database pools.
func (rt *Runtime) Close() error {
	var closeErr error
	rt.sipRegMu.Lock()
	if rt.sipRegUDP != nil {
		if err := rt.sipRegUDP.Close(); err != nil && !errors.Is(err, net.ErrClosed) && closeErr == nil {
			closeErr = err
		}
		rt.sipRegUDP = nil
	}
	if rt.sipRegTCP != nil {
		if err := rt.sipRegTCP.Close(); err != nil && !errors.Is(err, net.ErrClosed) && closeErr == nil {
			closeErr = err
		}
		rt.sipRegTCP = nil
	}
	rt.sipRegMu.Unlock()

	if rt.InferPool != nil {
		rt.InferPool.Close()
	}
	if rt.Assets != nil {
		rt.Assets.Clear()
	}
	if rt.ESLSupervisor != nil {
		if err := rt.ESLSupervisor.Close(); err != nil && closeErr == nil {
			closeErr = err
		}
	}
	if rt.Media != nil {
		if err := rt.Media.Close(); err != nil {
			closeErr = err
		}
	}
	if rt.TrunkRESP != nil {
		if err := rt.TrunkRESP.Close(); err != nil && closeErr == nil {
			closeErr = err
		}
	}
	if rt.LLMRouter != nil {
		if err := rt.LLMRouter.Close(); err != nil && closeErr == nil {
			closeErr = err
		}
	}
	if rt.fallbackLLM != nil {
		if err := rt.fallbackLLM.Close(); err != nil && closeErr == nil {
			closeErr = err
		}
	} else if rt.LLM != nil && rt.LLM != rt.LLMRouter {
		if err := rt.LLM.Close(); err != nil && closeErr == nil {
			closeErr = err
		}
	}
	if rt.Vault != nil {
		rt.Vault.Close()
	}
	if rt.Store != nil {
		rt.Store.Close()
	}
	return closeErr
}

// HandleCredEpochNotify evicts cached LLM and speech credentials for the notified tenant.
func (rt *Runtime) HandleCredEpochNotify(payload string) {
	if rt == nil {
		return
	}
	tid := strings.TrimSpace(payload)
	if rt.LLMRouter != nil {
		rt.LLMRouter.InvalidateTenant(tid)
	}
	if rt.SpeechRouter != nil {
		rt.SpeechRouter.InvalidateTenant(tid)
	}
}

// HandleTrunkChangedNotify hot-reloads the notified tenant's trunk table in memory.
func (rt *Runtime) HandleTrunkChangedNotify(ctx context.Context, payload string) error {
	if rt == nil || rt.TrunkTable == nil {
		return nil
	}
	return rt.TrunkTable.HandleNotify(ctx, payload)
}

// StartSIPRegistrar binds UDP and TCP SIP REGISTER listeners and launches Registrar.RunKeepalive(ctx).
func (rt *Runtime) StartSIPRegistrar(ctx context.Context) (udpAddr string, tcpAddr string, err error) {
	if rt == nil || rt.Registrar == nil {
		return "", "", nil
	}
	addr := strings.TrimSpace(rt.Config.SIPRegAddr)
	if addr == "" || strings.EqualFold(addr, "off") {
		return "", "", nil
	}
	udpConn, uErr := net.ListenPacket("udp", addr)
	if uErr != nil {
		return "", "", fmt.Errorf("voxd: listen sip register udp %s: %w", addr, uErr)
	}
	tcpListenAddr := addr
	if host, port, sErr := net.SplitHostPort(addr); sErr == nil && port == "0" {
		tcpListenAddr = net.JoinHostPort(host, "0")
	}
	tcpLn, tErr := net.Listen("tcp", tcpListenAddr)
	if tErr != nil {
		_ = udpConn.Close()
		return "", "", fmt.Errorf("voxd: listen sip register tcp %s: %w", tcpListenAddr, tErr)
	}

	rt.sipRegMu.Lock()
	rt.sipRegUDP = udpConn
	rt.sipRegTCP = tcpLn
	rt.sipRegMu.Unlock()

	go func() {
		<-ctx.Done()
		_ = udpConn.Close()
		_ = tcpLn.Close()
	}()
	go rt.serveSIPRegUDP(ctx, udpConn)
	go rt.serveSIPRegTCP(ctx, tcpLn)
	go func() {
		if kErr := rt.Registrar.RunKeepalive(ctx); kErr != nil && !errors.Is(kErr, context.Canceled) {
			rt.Logger.Warn("sip registrar keepalive exited", slog.Any("err", kErr))
		}
	}()

	rt.Logger.Info("started sip registrar listeners",
		slog.String("udp_addr", udpConn.LocalAddr().String()),
		slog.String("tcp_addr", tcpLn.Addr().String()),
	)
	return udpConn.LocalAddr().String(), tcpLn.Addr().String(), nil
}

func (rt *Runtime) serveSIPRegUDP(ctx context.Context, pc net.PacketConn) {
	buf := make([]byte, 65535)
	for {
		n, remote, rErr := pc.ReadFrom(buf)
		if rErr != nil {
			if ctx.Err() != nil || errors.Is(rErr, net.ErrClosed) {
				return
			}
			rt.Logger.Warn("sip register udp read error", slog.Any("err", rErr))
			continue
		}
		if n <= 0 {
			continue
		}
		pkt := append([]byte(nil), buf[:n]...)
		reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		reply, _, hErr := rt.Registrar.HandleRegister(reqCtx, remote.String(), pkt)
		cancel()
		if hErr != nil && !errors.Is(hErr, sip.ErrNotRegisterMethod) {
			rt.Logger.Warn("sip register udp handle error", slog.String("remote", remote.String()), slog.Any("err", hErr))
		}
		if len(reply) > 0 {
			if _, wErr := pc.WriteTo(reply, remote); wErr != nil && !errors.Is(wErr, net.ErrClosed) {
				rt.Logger.Warn("sip register udp write error", slog.String("remote", remote.String()), slog.Any("err", wErr))
			}
		}
	}
}

func (rt *Runtime) serveSIPRegTCP(ctx context.Context, ln net.Listener) {
	for {
		conn, aErr := ln.Accept()
		if aErr != nil {
			if ctx.Err() != nil || errors.Is(aErr, net.ErrClosed) {
				return
			}
			rt.Logger.Warn("sip register tcp accept error", slog.Any("err", aErr))
			continue
		}
		go func(c net.Conn) {
			defer func() {
				_ = c.Close()
			}()
			_ = c.SetDeadline(time.Now().Add(10 * time.Second))
			raw, rErr := readSIPTCPRequest(c)
			if rErr != nil || len(raw) == 0 {
				return
			}
			reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			reply, _, hErr := rt.Registrar.HandleRegister(reqCtx, c.RemoteAddr().String(), raw)
			cancel()
			if hErr != nil && !errors.Is(hErr, sip.ErrNotRegisterMethod) {
				rt.Logger.Warn("sip register tcp handle error", slog.String("remote", c.RemoteAddr().String()), slog.Any("err", hErr))
			}
			if len(reply) > 0 {
				_, _ = c.Write(reply)
			}
		}(conn)
	}
}

func readSIPTCPRequest(r io.Reader) ([]byte, error) {
	br := bufio.NewReaderSize(r, 16*1024)
	var out bytes.Buffer
	contentLen := 0
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			out.Write(line)
			if out.Len() > 64*1024 {
				return nil, errors.New("sip request headers exceed limit")
			}
			trimmed := strings.TrimRight(string(line), "\r\n")
			if trimmed == "" {
				break
			}
			if colon := strings.IndexByte(trimmed, ':'); colon > 0 {
				k := strings.ToLower(strings.TrimSpace(trimmed[:colon]))
				if k == "content-length" || k == "l" {
					if n, pErr := strconv.Atoi(strings.TrimSpace(trimmed[colon+1:])); pErr == nil && n > 0 && n <= 64*1024 {
						contentLen = n
					}
				}
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) && out.Len() > 0 {
				return out.Bytes(), nil
			}
			return nil, err
		}
	}
	if contentLen > 0 {
		body := make([]byte, contentLen)
		if _, err := io.ReadFull(br, body); err != nil {
			return nil, err
		}
		out.Write(body)
	}
	return out.Bytes(), nil
}

func runPGNotifyLoop(ctx context.Context, pgSt *store.Store, channel string, logger *slog.Logger, onNotify func(payload string)) {
	backoff := 200 * time.Millisecond
	const maxBackoff = 5 * time.Second
	for {
		if ctx.Err() != nil {
			return
		}
		err := pgSt.ListenChannel(ctx, channel, onNotify)
		if ctx.Err() != nil {
			return
		}
		if logger != nil {
			logger.Warn("pg listen channel disconnected, reconnecting",
				slog.String("channel", channel),
				slog.Any("err", err),
			)
		}
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		backoff *= 2
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
}

// Run starts all voxd HTTP planes (:8080, :8081 onprem, :8090, :18080), outbox Relay,
// 30s lease reaper, 6h partition maintainer, and 60s monotonic ClampClock patrol until ctx is canceled.
func (rt *Runtime) Run(ctx context.Context) error {
	defer func() {
		if err := rt.Close(); err != nil {
			rt.Logger.Warn("runtime close error", slog.Any("err", err))
		}
	}()

	errCh := make(chan error, 5)

	go func() {
		if err := rt.Relay.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
			errCh <- err
		}
	}()

	if rt.ESLSupervisor != nil {
		go func() {
			if err := rt.ESLSupervisor.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
				rt.Logger.Warn("esl supervisor exited", slog.Any("err", err))
			}
		}()
	}

	if rt.PGStore != nil {
		go runPGNotifyLoop(ctx, rt.PGStore, store.CredEpochNotifyChannel, rt.Logger, func(payload string) {
			rt.HandleCredEpochNotify(payload)
		})
		go runPGNotifyLoop(ctx, rt.PGStore, store.TrunkChangedNotifyChannel, rt.Logger, func(payload string) {
			nCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			if err := rt.HandleTrunkChangedNotify(nCtx, payload); err != nil {
				rt.Logger.Warn("trunk changed hot reload failed", slog.String("payload", payload), slog.Any("err", err))
			}
		})
		go func() {
			reapTicker := time.NewTicker(30 * time.Second)
			partTicker := time.NewTicker(6 * time.Hour)
			pruneTicker := time.NewTicker(1 * time.Hour)
			briefTicker := time.NewTicker(15 * time.Second)
			defer reapTicker.Stop()
			defer partTicker.Stop()
			defer pruneTicker.Stop()
			defer briefTicker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-reapTicker.C:
					if _, rErr := rt.PGStore.ReapExpiredLeases(ctx, 90); rErr != nil {
						rt.Logger.Warn("reap expired call leases failed", slog.Any("err", rErr))
					}
				case <-partTicker.C:
					if pErr := rt.PGStore.EnsureMonthlyPartitions(ctx, 2); pErr != nil {
						rt.Logger.Warn("periodic ensure monthly partitions failed", slog.Any("err", pErr))
					}
				case <-pruneTicker.C:
					pCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
					if n, dErr := rt.PGStore.PruneDiagIncidents(pCtx, tenant.LocalID, 30*24*time.Hour, 500); dErr != nil {
						rt.Logger.Warn("prune diag incidents failed", slog.Any("err", dErr))
					} else if n > 0 {
						rt.Logger.Info("pruned expired diag incidents", slog.Int64("deleted", n))
					}
					cancel()
				case <-briefTicker.C:
					bCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
					if fired, bErr := rt.RunDueBriefPatrolOnce(bCtx, time.Now().UTC()); bErr != nil {
						rt.Logger.Warn("due brief reminder patrol failed", slog.Any("err", bErr))
					} else if fired > 0 {
						rt.Logger.Info("dispatched due brief reminders", slog.Int("count", fired))
					}
					cancel()
				}
			}
		}()
	}

	if rt.Registrar != nil && !strings.EqualFold(strings.TrimSpace(rt.Config.SIPRegAddr), "off") && strings.TrimSpace(rt.Config.SIPRegAddr) != "" {
		if _, _, sErr := rt.StartSIPRegistrar(ctx); sErr != nil {
			rt.Logger.Warn("start sip registrar failed", slog.String("addr", rt.Config.SIPRegAddr), slog.Any("err", sErr))
		}
	}

	if rt.Config.Edition == string(tenant.ModeOnPrem) && (rt.Assets != nil || rt.PGStore != nil) {
		go rt.runClampClockPatrol(ctx)
	}
	if rt.Portal != nil {
		go rt.runDiagPatrol(ctx)
	}

	startHTTP := func(label string, srv *http.Server) {
		if srv == nil {
			return
		}
		go func() {
			rt.Logger.Info("starting voxd server", slog.String("plane", label), slog.String("addr", srv.Addr))
			if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- fmt.Errorf("%s (%s): %w", label, srv.Addr, err)
			}
		}()
	}

	startHTTP("mcp", rt.HTTPServer)
	startHTTP("portal", rt.PortalServer)
	startHTTP("ops", rt.OpsServer)
	startHTTP("proxy", rt.ProxyServer)

	shutdownAll := func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		for _, srv := range []*http.Server{rt.HTTPServer, rt.PortalServer, rt.OpsServer, rt.ProxyServer} {
			if srv != nil {
				if sErr := srv.Shutdown(shutCtx); sErr != nil {
					rt.Logger.Warn("http shutdown error", slog.Any("err", sErr))
				}
			}
		}
	}

	select {
	case <-ctx.Done():
		shutdownAll()
		return nil
	case err := <-errCh:
		shutdownAll()
		return err
	}
}

func (rt *Runtime) runClampClockPatrol(ctx context.Context) {
	ticker := time.NewTicker(60 * time.Second)
	defer ticker.Stop()

	var maxSeen time.Time
	var expiresAt time.Time
	if rt.Assets != nil && rt.Assets.Claims.ExpiresAt > 0 {
		expiresAt = time.Unix(rt.Assets.Claims.ExpiresAt, 0).UTC()
	}

	patrolOnce := func() {
		now := time.Now().UTC()
		monoDelta := rt.ClockAnchor.Elapsed(now)
		eval := auth.ClampClock(now, maxSeen, expiresAt, nil, monoDelta)
		if !eval.ClockPoisonRejected && !eval.NextMaxSeenAt.IsZero() {
			maxSeen = eval.NextMaxSeenAt
		}
		if eval.ClockPoisonRejected || eval.ClockRollback || eval.Level != auth.LevelL0Active {
			rt.Logger.Warn("license clamp clock patrol state",
				slog.String("level", string(eval.Level)),
				slog.Bool("poison_rejected", eval.ClockPoisonRejected),
				slog.Bool("clock_rollback", eval.ClockRollback),
			)
		}
		if rt.PGStore != nil {
			if _, sErr := rt.PGStore.SyncLicenseClock(ctx, tenant.LocalID, now, monoDelta.Milliseconds()); sErr != nil {
				rt.Logger.Warn("sync license clock failed", slog.Any("err", sErr))
			}
		}
	}

	patrolOnce()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			patrolOnce()
		}
	}
}

func extractDiagBotSpec(groups []seed.GroupSpec) outbox.EnsureGroupSpec {
	for _, grp := range groups {
		if strings.EqualFold(strings.TrimSpace(grp.Role), "sys_diag") || strings.TrimSpace(grp.ID) == "grp_sys_diag" {
			return outbox.EnsureGroupSpec{
				LogicalID:    grp.ID,
				Role:         grp.Role,
				GroupName:    grp.Name,
				BotName:      grp.BotName,
				BotRole:      "sys_diag",
				Instructions: grp.PromptContent,
			}
		}
	}
	return outbox.EnsureGroupSpec{}
}

func (rt *Runtime) runDiagPatrol(ctx context.Context) {
	patrolOnce := func() {
		pCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()

		if rt.Config.Edition == string(tenant.ModeOnPrem) && rt.BotClient != nil {
			if _, err := rt.Portal.EnsureSysDiagGroup(pCtx, tenant.LocalID); err != nil {
				rt.Logger.Warn("ensure grp_sys_diag failed", slog.Any("err", err))
			}
		}
		d := rt.DiagDeps
		d.TenantID = rt.Portal.OpsTenantID()
		res := runServerDiag(pCtx, d, rt.LogRing)
		if err := rt.Portal.RecordProbeResults(pCtx, rt.Portal.OpsTenantID(), res.Probes, res.Logs); err != nil {
			rt.Logger.Warn("record diag probe results failed", slog.Any("err", err))
		}
	}

	patrolOnce()
	ticker := time.NewTicker(60 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			patrolOnce()
		}
	}
}

func ensureBootstrapToken(ctx context.Context, pgSt *store.Store, tokenPath string, logger *slog.Logger) {
	if pgSt == nil || strings.TrimSpace(tokenPath) == "" {
		return
	}
	cnt, err := pgSt.CountUsers(ctx, tenant.LocalID)
	if err != nil || cnt > 0 {
		return
	}
	if _, statErr := os.Stat(tokenPath); statErr == nil {
		return
	}
	var rnd [32]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		logger.Warn("generate bootstrap token failed", slog.Any("err", err))
		return
	}
	if err := os.MkdirAll(filepath.Dir(tokenPath), 0o750); err != nil {
		logger.Warn("mkdir bootstrap token dir failed", slog.Any("err", err))
		return
	}
	tokHex := fmt.Sprintf("%x", rnd[:])
	if err := os.WriteFile(tokenPath, []byte(tokHex+"\n"), 0o600); err != nil {
		logger.Warn("write bootstrap token failed", slog.Any("err", err))
		return
	}
	logger.Info("generated initial bootstrap.token", slog.String("path", tokenPath))
}

// voxMediaConfig configures the real FreeSWITCH ESL, speech pipeline, stereo audio, and Kamailio bridge.
type voxMediaConfig struct {
	ESL            *sip.ESLClient
	Supervisor     *sip.Supervisor
	ASRURL         string
	TTSURL         string
	SIPSecret      []byte
	SIPDomain      string
	SIPWSURL       string
	KamailioRPCURL string
	Logger         *slog.Logger
}

type voxMediaBridge struct {
	esl            *sip.ESLClient
	supervisor     *sip.Supervisor
	overflow       *sip.OverflowBridge
	asr            *speech.AsrServeClient
	tts            *speech.CosyVoiceClient
	sipSecret      []byte
	sipDomain      string
	sipWSURL       string
	kamailioRPCURL string
	rpcClient      *http.Client
	logger         *slog.Logger

	hubMu   sync.RWMutex
	hub     *api.WSHub
	mediaWS *mediaWSServer
}

func newVoxMediaBridge(cfg voxMediaConfig) *voxMediaBridge {
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	b := &voxMediaBridge{
		esl:            cfg.ESL,
		supervisor:     cfg.Supervisor,
		sipSecret:      cfg.SIPSecret,
		sipDomain:      cfg.SIPDomain,
		sipWSURL:       cfg.SIPWSURL,
		kamailioRPCURL: cfg.KamailioRPCURL,
		rpcClient:      &http.Client{Timeout: 50 * time.Millisecond},
		logger:         logger,
	}
	if cfg.ASRURL != "" {
		b.asr = speech.NewAsrServeClient(cfg.ASRURL, "")
	}
	if cfg.TTSURL != "" {
		b.tts = speech.NewCosyVoiceClient(cfg.TTSURL)
	}
	if cfg.ESL != nil {
		b.overflow = &sip.OverflowBridge{
			ESL: cfg.ESL,
			OnAlert: func(_ context.Context, alert sip.OverflowAlert) {
				b.emitWSSAlert(alert.TenantID, api.GuardAlertPayload{
					CallID:        alert.CallID,
					MatchedCode:   "overflow_" + alert.Level,
					MatchedPhrase: alert.Reason,
					Brief:         alert.DutyPhone,
				})
			},
		}
	}
	return b
}

func (b *voxMediaBridge) activeESL() *sip.ESLClient {
	if b.esl != nil {
		return b.esl
	}
	if b.supervisor != nil {
		return b.supervisor.Client()
	}
	return nil
}

func (b *voxMediaBridge) AttachHub(hub *api.WSHub) {
	b.hubMu.Lock()
	b.hub = hub
	b.hubMu.Unlock()
}

func (b *voxMediaBridge) AttachMediaWS(ws *mediaWSServer) {
	b.hubMu.Lock()
	b.mediaWS = ws
	b.hubMu.Unlock()
}

// DisconnectAI immediately severs the active AI voice session (<35ms) and breaks ESL playback.
func (b *voxMediaBridge) DisconnectAI(callID string) error {
	b.hubMu.RLock()
	ws := b.mediaWS
	b.hubMu.RUnlock()
	if ws != nil {
		_ = ws.DisconnectAI(callID)
	}
	if cli := b.activeESL(); cli != nil && strings.TrimSpace(callID) != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
		_ = cli.UUIDBreak(ctx, callID)
		cancel()
	}
	return nil
}

func (b *voxMediaBridge) emitWSSAlert(tenantID string, payload api.GuardAlertPayload) {
	b.hubMu.RLock()
	h := b.hub
	b.hubMu.RUnlock()
	if h != nil {
		h.EmitGuardAlert(tenantID, payload)
	}
}

func (b *voxMediaBridge) emitCallLevel(tenantID, callID string, level float64) {
	b.hubMu.RLock()
	h := b.hub
	b.hubMu.RUnlock()
	if h != nil {
		h.EmitCallLevel(tenantID, callID, level)
	}
}

func (b *voxMediaBridge) emitCallUtterance(tenantID, callID string, seq int, channel int16, text string) {
	b.hubMu.RLock()
	h := b.hub
	b.hubMu.RUnlock()
	if h != nil {
		h.EmitCallUtterance(tenantID, callID, seq, channel, text)
	}
}

func (b *voxMediaBridge) emitVoiceState(tenantID, callID, state string) {
	b.hubMu.RLock()
	h := b.hub
	b.hubMu.RUnlock()
	if h != nil {
		h.EmitVoiceState(tenantID, callID, state)
	}
}

func (b *voxMediaBridge) emitTaskStatus(tenantID, callID, taskID, status string) {
	b.hubMu.RLock()
	h := b.hub
	b.hubMu.RUnlock()
	if h != nil {
		h.EmitTaskStatus(tenantID, callID, taskID, status)
	}
}

// HandleRedlineBrake executes <35ms emergency flush: ESL UUIDBreak + WSS guard.alert fanout.
func (b *voxMediaBridge) HandleRedlineBrake(ctx context.Context, tenantID string, alert speech.GuardAlert) {
	if cli := b.activeESL(); cli != nil && strings.TrimSpace(alert.CallID) != "" {
		breakCtx, cancel := context.WithTimeout(ctx, 25*time.Millisecond)
		if err := cli.UUIDBreak(breakCtx, alert.CallID); err != nil {
			b.logger.Warn("esl uuid_break failed on redline", slog.String("call_id", alert.CallID), slog.Any("err", err))
		}
		cancel()
	}
	b.emitWSSAlert(tenantID, api.GuardAlertPayload{
		CallID:                alert.CallID,
		MatchedCode:           alert.Hit.Code,
		MatchedPhrase:         alert.Hit.Phrase,
		Brief:                 alert.Hit.Action,
		RecentRightUtterances: []string{alert.Transcript},
	})
}

// NewCallPipeline creates a full-duplex streaming speech Pipeline wired to Pacer and <35ms redline brake.
func (b *voxMediaBridge) NewCallPipeline(
	tenantID, callID string,
	guard *speech.GuardEngine,
	responder func(ctx context.Context, transcript string) (reply string, kbMS float64, llmMS float64, err error),
) *speech.Pipeline {
	pacer := audio.NewPacer(audio.PacerConfig{
		EmitSilenceOnEmpty: true,
		SilenceByte:        0xFF,
		SilenceLen:         audio.FrameSamples20ms,
	})
	return speech.NewPipeline(speech.PipelineConfig{
		CallID:    callID,
		ASR:       b.asr,
		TTS:       b.tts,
		Guard:     guard,
		Pacer:     pacer,
		Responder: responder,
		OnBrake: func(ctx context.Context, alert speech.GuardAlert) {
			b.HandleRedlineBrake(ctx, tenantID, alert)
		},
	})
}

// MixStereoFrame interleaves Ch0 (AI left) and Ch1 (Customer right) 8kHz PCM16 frames and computes RMS dBFS levels.
func (b *voxMediaBridge) MixStereoFrame(left8k, right8k []int16) (stereoPCM []byte, leftDB, rightDB float64) {
	n := len(left8k)
	if len(right8k) < n {
		n = len(right8k)
	}
	if n == 0 {
		return nil, -96.0, -96.0
	}
	stereo := make([]byte, n*4)
	var sumL, sumR float64
	for i := 0; i < n; i++ {
		l := left8k[i]
		r := right8k[i]
		binary.LittleEndian.PutUint16(stereo[i*4:i*4+2], uint16(l))
		binary.LittleEndian.PutUint16(stereo[i*4+2:i*4+4], uint16(r))
		fl := float64(l) / 32768.0
		fr := float64(r) / 32768.0
		sumL += fl * fl
		sumR += fr * fr
	}
	return stereo, rmsToDBFS(sumL, n), rmsToDBFS(sumR, n)
}

func rmsToDBFS(sumSq float64, n int) float64 {
	if n <= 0 || sumSq <= 0 {
		return -96.0
	}
	rms := math.Sqrt(sumSq / float64(n))
	if rms < 1e-5 {
		return -96.0
	}
	return 20.0 * math.Log10(rms)
}

// BridgeCall connects a live customer call leg to an agent leg via FreeSWITCH ESL Originate + UUIDBridge.
func (b *voxMediaBridge) BridgeCall(ctx context.Context, tenantID, callID, agentUserID string) error {
	cid := strings.TrimSpace(callID)
	uid := strings.TrimSpace(agentUserID)
	if cid == "" || uid == "" {
		return errors.New("voxd: call_id and agent user_id required to bridge")
	}
	cli := b.activeESL()
	if cli == nil {
		return errors.New("voxd: freeswitch esl not connected")
	}
	if err := cli.UUIDBreak(ctx, cid); err != nil {
		b.logger.Warn("esl uuid_break before bridge failed", slog.String("call_id", cid), slog.Any("err", err))
	}
	target := fmt.Sprintf("user/%s@%s", uid, b.sipDomain)
	vars := map[string]string{
		"vox_call_id":        cid,
		"vox_tenant_id":      strings.TrimSpace(tenantID),
		"ignore_early_media": "true",
	}
	legBUUID, err := cli.Originate(ctx, vars, target, "&park()")
	if err != nil {
		return fmt.Errorf("voxd: originate agent leg: %w", err)
	}
	if err := cli.UUIDBridge(ctx, cid, legBUUID); err != nil {
		_ = cli.UUIDKill(ctx, legBUUID, "DESTINATION_OUT_OF_ORDER")
		return fmt.Errorf("voxd: bridge legs: %w", err)
	}
	return nil
}

// OverflowCall bridges an urgent customer leg to external duty phones with DTMF-1 confirmation.
func (b *voxMediaBridge) OverflowCall(ctx context.Context, req sip.OverflowRequest) (sip.OverflowResult, error) {
	if b.overflow == nil {
		return sip.OverflowResult{}, errors.New("voxd: overflow bridge unavailable (esl not connected)")
	}
	return b.overflow.BridgeToDutyPhone(ctx, req)
}

func (b *voxMediaBridge) callKamailioRPC(ctx context.Context, method string, params []any, id int) error {
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
		"params":  params,
		"id":      id,
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.kamailioRPCURL, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.rpcClient.Do(req)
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

func (b *voxMediaBridge) KickSIPUser(ctx context.Context, _, userID, deviceID string) error {
	if strings.TrimSpace(userID) == "" || strings.TrimSpace(deviceID) == "" {
		return errors.New("voxd: user_id and device_id required for ul.rm")
	}
	if strings.TrimSpace(b.kamailioRPCURL) == "" {
		return nil
	}
	callCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	aor := userID + "@" + b.sipDomain
	if err := b.callKamailioRPC(callCtx, "ul.rm", []any{"location", aor}, 1); err != nil {
		return err
	}
	return b.callKamailioRPC(callCtx, "dlg.end_dlg", []any{userID, deviceID}, 2)
}

func (b *voxMediaBridge) IssueRTCCreds(_ context.Context, _, userID, deviceID string, ttl time.Duration) (api.RTCCreds, error) {
	if ttl <= 0 {
		ttl = 90 * time.Second
	}
	exp := time.Now().UTC().Add(ttl).Unix()
	eUser := fmt.Sprintf("%d:%s_%s", exp, userID, deviceID)
	mac := hmac.New(sha1.New, b.sipSecret)
	mac.Write([]byte(eUser))
	ePass := base64.StdEncoding.EncodeToString(mac.Sum(nil))
	return api.RTCCreds{
		SIPURI:        fmt.Sprintf("sip:%s@%s", userID, b.sipDomain),
		SIPWSURL:      b.sipWSURL,
		EphemeralUser: eUser,
		EphemeralPass: ePass,
		TTLSec:        int(ttl.Seconds()),
		TURNServers:   []string{},
	}, nil
}

func (b *voxMediaBridge) Close() error {
	if b.esl != nil {
		return b.esl.Close()
	}
	return nil
}

type billingHook struct {
	billing *tenant.Meter
}

func (b *billingHook) AcquireCallLease(ctx context.Context, tenantID, callID string, micros int64, emergency bool) (store.LeaseReceipt, error) {
	ctxWithTenant := tenant.WithID(ctx, tenantID)
	res, err := b.billing.AcquireCallLease(ctxWithTenant, tenant.CallBillingInput{
		CallID:           callID,
		Direction:        "outbound",
		ReserveMicros:    micros,
		EmergencyRedline: emergency,
	})
	if err != nil {
		return store.LeaseReceipt{}, err
	}
	return store.LeaseReceipt{
		TenantID:       res.TenantID,
		CallID:         res.CallID,
		ReservedMicros: res.ReservedMicros,
		BalanceMicros:  res.BalanceMicros,
		FrozenMicros:   res.FrozenMicros,
	}, nil
}

func (b *billingHook) SettleCallLease(ctx context.Context, tenantID, callID string, micros int64) error {
	ctxWithTenant := tenant.WithID(ctx, tenantID)
	return b.billing.SettleCallLease(ctxWithTenant, callID, micros)
}

type wavVerifier struct {
	pgStore     *store.Store
	secret      []byte
	qimKey      []byte
	tenantTag16 uint16
}

func (v *wavVerifier) VerifyRecording(_ context.Context, _ string, wavBytes []byte, manifestRaw json.RawMessage) (api.SealVerifyResult, error) {
	if len(wavBytes) == 0 || len(manifestRaw) == 0 {
		return api.SealVerifyResult{Valid: false, Reason: "missing wav or seal manifest"}, nil
	}
	var env seal.Envelope
	if err := json.Unmarshal(manifestRaw, &env); err != nil {
		return api.SealVerifyResult{Valid: false, Reason: "invalid seal envelope"}, nil
	}
	if len(v.secret) == 0 {
		return api.SealVerifyResult{Valid: false, Reason: "seal verification secret not configured"}, nil
	}
	if err := seal.VerifyWAV(v.secret, wavBytes, env); err != nil {
		return api.SealVerifyResult{Valid: false, Reason: err.Error()}, nil
	}
	res := api.SealVerifyResult{
		Valid:  true,
		CallID: env.CallID,
	}
	if len(v.qimKey) > 0 && len(wavBytes) >= 44+seal.FrameBytes1s {
		pcm := wavBytes[44:]
		for off := 0; off+seal.FrameBytes1s <= len(pcm); off += seal.FrameBytes1s {
			ver, tag16, wm32, _, err := seal.ExtractStereoFrameQIM(pcm[off:off+seal.FrameBytes1s], v.qimKey, v.tenantTag16)
			if err == nil && ver == seal.WatermarkVersion {
				res.TenantTag16 = tag16
				res.WMTag32 = wm32
				break
			}
		}
	}
	return res, nil
}

func main() {
	if err := hardenProcessDumpable(); err != nil {
		fmt.Fprintf(os.Stderr, "harden dumpable: %v\n", err)
	}

	if len(os.Args) > 1 && !strings.HasPrefix(os.Args[1], "-") {
		if err := runCLI(os.Args[1:], os.Stdout); err != nil {
			fmt.Fprintf(os.Stderr, "voxd cli error: %v\n", err)
			os.Exit(1)
		}
		return
	}

	logger := NewLogger(os.Stdout, slog.LevelInfo)
	cfg, err := LoadConfig(os.Getenv)
	if err != nil {
		logger.Error("failed to load voxd configuration", slog.Any("err", err))
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if cfg.Role == "runner" {
		runnerSvc, rErr := NewRunnerService(RunnerConfig{
			SocketPath:   cfg.RunnerSock,
			DockerSocket: cfg.DockerSock,
		}, logger)
		if rErr != nil {
			logger.Error("failed to init voxd runner", slog.Any("err", rErr))
			os.Exit(1)
		}
		if runErr := runnerSvc.Run(ctx); runErr != nil && !errors.Is(runErr, context.Canceled) {
			logger.Error("voxd runner exited with error", slog.Any("err", runErr))
			os.Exit(1)
		}
		return
	}

	rt, err := Assemble(ctx, cfg, logger, Dependencies{})
	if err != nil {
		logger.Error("failed to assemble voxd runtime", slog.Any("err", err))
		os.Exit(1)
	}
	if cfg.Edition == string(tenant.ModeOnPrem) {
		ensureBootstrapToken(ctx, rt.PGStore, cfg.BootstrapPath, logger)
	}
	if err := rt.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		logger.Error("voxd exited with error", slog.Any("err", err))
		os.Exit(1)
	}
}

// RunDueBriefPatrolOnce scans tenants with due scheduled briefs via vox_sys.sys_due_brief_tenants,
// atomically marks each brief reminded, emits brief.reminder_due over WSHub, optionally enqueues
// auto-callback into call_queue, and pushes a structured follow-up card to grp_general_ops via outbox.
func (rt *Runtime) RunDueBriefPatrolOnce(ctx context.Context, now time.Time) (int, error) {
	if rt == nil || rt.PGStore == nil {
		return 0, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	tids, err := rt.PGStore.DueBriefTenants(ctx, now)
	if err != nil {
		return 0, err
	}
	fired := 0
	for _, tid := range tids {
		briefs, lErr := rt.PGStore.ClaimDueBriefs(ctx, tid, now, 50)
		if lErr != nil {
			rt.Logger.Warn("claim due briefs failed", slog.String("tenant_id", tid), slog.Any("err", lErr))
			continue
		}
		groupID := "grp_general_ops"
		if ten, tErr := rt.PGStore.GetTenant(ctx, tid); tErr == nil && strings.TrimSpace(ten.GroupID) != "" {
			groupID = strings.TrimSpace(ten.GroupID)
		}
		for _, marked := range briefs {
			fired++

			phone := ""
			if marked.CallID != "" {
				if c, cErr := rt.PGStore.GetCallByAnyID(ctx, tid, marked.CallID); cErr == nil {
					phone = firstNonEmpty(c.Caller, c.Callee)
				}
			}
			remindAtStr := ""
			if marked.RemindAt != nil {
				remindAtStr = marked.RemindAt.UTC().Format(time.RFC3339)
			}

			// 1. Real-time WSS push to online agents and admins.
			if rt.Portal != nil && rt.Portal.Hub() != nil {
				rt.Portal.Hub().EmitBriefReminder(tid, map[string]any{
					"brief_id":      marked.ID,
					"call_id":       marked.CallID,
					"entry_id":      marked.EntryID,
					"title":         marked.Title,
					"phone":         phone,
					"latest_note":   firstNonEmpty(marked.LatestNote, marked.Summary),
					"outcome_tag":   marked.OutcomeTag,
					"remind_at":     remindAtStr,
					"auto_callback": marked.AutoCallback,
				})
			}

			// 2. Optional AI auto-callback enqueue with historical follow-up context.
			if marked.AutoCallback && phone != "" {
				cbPayload, pErr := json.Marshal(mcp.QueueCallsInput{
					RoutePattern: "default",
					Targets: []mcp.CallTarget{{
						Phone: phone,
						Variables: map[string]any{
							"entry_id":    marked.EntryID,
							"brief_id":    marked.ID,
							"latest_note": firstNonEmpty(marked.LatestNote, marked.Summary),
							"outcome_tag": marked.OutcomeTag,
						},
					}},
				})
				if pErr == nil {
					if _, eErr := rt.PGStore.EnqueueOutbox(ctx, tid, store.OutboxItem{
						Topic:    outbox.TopicCallQueue,
						GroupID:  firstNonEmpty(marked.GroupID, groupID),
						DedupKey: "brief_cb:" + marked.ID + ":" + remindAtStr,
						Payload:  cbPayload,
					}); eErr != nil {
						rt.Logger.Warn("enqueue brief auto_callback failed", slog.String("brief_id", marked.ID), slog.Any("err", eErr))
					}
				}
			}

			// 3. Structured follow-up card to ds-bot business collaboration group via outbox.
			targetGroup := firstNonEmpty(marked.GroupID, groupID)
			cardPayload, cErr := json.Marshal(map[string]any{
				"kind":          "brief.reminder_due",
				"brief_id":      marked.ID,
				"call_id":       marked.CallID,
				"title":         marked.Title,
				"phone":         phone,
				"latest_note":   firstNonEmpty(marked.LatestNote, marked.Summary),
				"outcome_tag":   marked.OutcomeTag,
				"remind_at":     remindAtStr,
				"auto_callback": marked.AutoCallback,
			})
			if cErr == nil {
				if _, eErr := rt.PGStore.EnqueueOutbox(ctx, tid, store.OutboxItem{
					Topic:    outbox.TopicAlertEvent,
					GroupID:  targetGroup,
					DedupKey: "brief_remind:" + marked.ID + ":" + remindAtStr,
					Payload:  cardPayload,
				}); eErr != nil {
					rt.Logger.Warn("enqueue brief reminder card failed", slog.String("brief_id", marked.ID), slog.Any("err", eErr))
				}
			}
		}
	}
	return fired, nil
}

func parseOptional32ByteKey(raw, envName string) ([]byte, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	if len(trimmed) == 64 {
		if dec, err := hex.DecodeString(trimmed); err == nil && len(dec) == 32 {
			return dec, nil
		}
	}
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if dec, err := enc.DecodeString(trimmed); err == nil && len(dec) == 32 {
			return dec, nil
		}
	}
	if len(trimmed) == 32 {
		return []byte(trimmed), nil
	}
	return nil, fmt.Errorf("voxd: invalid %s (expected 32-byte hex, base64, or raw key)", envName)
}

func parseOptionalEd25519PrivKey(raw, envName string) (ed25519.PrivateKey, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	dec, err := hex.DecodeString(trimmed)
	if err != nil {
		return nil, fmt.Errorf("voxd: invalid %s hex: %w", envName, err)
	}
	switch len(dec) {
	case ed25519.SeedSize:
		priv := ed25519.NewKeyFromSeed(dec)
		clear(dec)
		return priv, nil
	case ed25519.PrivateKeySize:
		return ed25519.PrivateKey(dec), nil
	default:
		clear(dec)
		return nil, fmt.Errorf("voxd: invalid %s length %d (expected 32-byte seed or 64-byte key)", envName, len(dec))
	}
}

func hasEd25519PubKey(list []ed25519.PublicKey, target ed25519.PublicKey) bool {
	for _, k := range list {
		if bytes.Equal(k, target) {
			return true
		}
	}
	return false
}

func resolveOutboundTrunk(ctx context.Context, pgSt *store.Store, table *sip.TrunkTable, tenantID, explicitTrunkID string) (sip.TrunkSnapshot, store.Trunk, bool) {
	if pgSt == nil || table == nil {
		return sip.TrunkSnapshot{}, store.Trunk{}, false
	}
	tid := strings.TrimSpace(tenantID)
	kid := strings.TrimSpace(explicitTrunkID)

	if kid != "" {
		snap, ok := table.Resolve(tid, kid)
		if !ok {
			if err := table.HandleNotify(ctx, tid); err == nil {
				snap, ok = table.Resolve(tid, kid)
			}
		}
		if ok {
			meta, _ := pgSt.GetTrunk(ctx, tid, kid)
			return snap, meta, true
		}
	}

	trunks, err := pgSt.ListTrunks(ctx, tid)
	if err != nil || len(trunks) == 0 {
		return sip.TrunkSnapshot{}, store.Trunk{}, false
	}
	snaps := make([]sip.TrunkSnapshot, 0, len(trunks))
	var chosen store.Trunk
	var chosenSnap sip.TrunkSnapshot
	found := false
	for _, tr := range trunks {
		s := sip.TrunkSnapshot{
			TenantID:      tr.TenantID,
			TrunkID:       tr.ID,
			Mode:          tr.Mode,
			Host:          tr.Host,
			Port:          tr.Port,
			Transport:     tr.Transport,
			AuthUser:      tr.AuthUser,
			Callers:       tr.Callers,
			RegSourceAddr: tr.RegSourceAddr,
			ConfigRev:     tr.ConfigRev,
			Enabled:       tr.Enabled,
		}
		if tr.RegExpiresAt != nil {
			s.RegExpiresAt = *tr.RegExpiresAt
		}
		snaps = append(snaps, s)
		if !found && tr.Enabled && (kid == "" || tr.ID == kid) {
			chosen = tr
			chosenSnap = s
			found = true
		}
	}
	table.ReplaceTenant(tid, snaps)
	if !found {
		return sip.TrunkSnapshot{}, store.Trunk{}, false
	}
	return chosenSnap, chosen, true
}

func originateOutboundCall(
	ctx context.Context,
	esl *sip.ESLClient,
	pgSt *store.Store,
	vault *seal.Vault,
	table *sip.TrunkTable,
	tenantID, callID, routePattern, routeDID, callee string,
	snap sip.TrunkSnapshot,
	trMeta store.Trunk,
	hasSnap bool,
	logger *slog.Logger,
) error {
	if !hasSnap {
		if pgSt != nil {
			if ten, err := pgSt.GetTenant(ctx, tenantID); err == nil && !ten.AllowGlobalFallback {
				return errors.New("voxd: no enabled tenant trunk and global fallback disabled")
			}
		}
		vars := map[string]string{
			"vox_call_id":        callID,
			"vox_tenant_id":      tenantID,
			"vox_trunk_id":       sanitizeCode(routePattern),
			"vox_route_id":       routePattern,
			"ignore_early_media": "true",
		}
		_, err := esl.Originate(ctx, vars, "sofia/gateway/default/"+callee, "&park()")
		return err
	}

	callerID := strings.TrimSpace(routeDID)
	if callerID == "" || !sip.ValidateCallerID(snap.Callers, callerID) {
		if len(snap.Callers) > 0 {
			callerID = snap.Callers[0]
		} else {
			callerID = ""
		}
	}

	dialWithSecret := func(secret []byte) error {
		legVars, dialTarget, bErr := table.BuildOutboundLeg(snap, callee, callerID, secret)
		if bErr != nil {
			return bErr
		}
		legVars["vox_call_id"] = callID
		legVars["vox_route_id"] = routePattern
		legVars["ignore_early_media"] = "true"
		_, oErr := esl.Originate(ctx, legVars, dialTarget, "&park()")
		if oErr != nil && logger != nil {
			logger.Warn("outbound dynamic originate failed",
				slog.String("call_id", callID),
				slog.String("target", sip.RedactESLCommand(dialTarget)),
				slog.Any("vars", sip.RedactDialVars(legVars)),
				slog.String("err", sip.RedactESLCommand(oErr.Error())),
			)
		}
		return oErr
	}

	if !trMeta.HasSecret || strings.TrimSpace(snap.AuthUser) == "" {
		return dialWithSecret(nil)
	}
	if pgSt == nil || vault == nil {
		return seal.ErrVaultKeyMissing
	}

	var (
		secretEnc []byte
		dekWrap   []byte
		managedBy = strings.TrimSpace(trMeta.ManagedBy)
	)
	if strings.EqualFold(strings.TrimSpace(snap.Mode), "reverse_reg") {
		regCred, rErr := pgSt.ResolveSIPRegistration(ctx, snap.AuthUser)
		if rErr != nil {
			return fmt.Errorf("resolve reverse_reg trunk secret: %w", rErr)
		}
		secretEnc = regCred.SecretEnc
		dekWrap = regCred.DEKWrap
		if regCred.ManagedBy != "" {
			managedBy = regCred.ManagedBy
		}
	} else {
		_, _, enc, _, rErr := pgSt.ResolveSIPTrunk(ctx, snap.AuthUser)
		if rErr != nil {
			return fmt.Errorf("resolve sip trunk secret: %w", rErr)
		}
		secretEnc = enc
		wrap, wErr := pgSt.GetTenantDEKWrap(ctx, tenantID)
		if wErr != nil {
			return fmt.Errorf("resolve tenant dek_wrap for trunk: %w", wErr)
		}
		dekWrap = wrap
	}
	if managedBy == "" {
		managedBy = "tenant"
	}
	return vault.BorrowSecret(dekWrap, seal.CredAAD{
		TenantID:  tenantID,
		Kind:      "trunk",
		ManagedBy: managedBy,
		RecordID:  snap.TrunkID,
	}, secretEnc, dialWithSecret)
}

func synthesizeTenantTTSPreview(ctx context.Context, router *speech.TenantSpeechRouter, tenantID, voiceID, sampleText string) ([]byte, error) {
	if router == nil {
		return nil, speech.ErrNoSpeechCreds
	}
	ttsCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	ttsCli, err := router.ResolveTTS(ttsCtx, tenantID, "")
	if err != nil || ttsCli == nil {
		return nil, err
	}
	text := strings.TrimSpace(sampleText)
	if text == "" {
		text = "您好，这是语音播报效果试听。"
	}
	down24 := audio.NewDownResampler24to8()
	var pcm8k []int16
	_, err = ttsCli.SynthesizeStream(ttsCtx, speech.TTSRequest{
		Text:      text,
		SpeakerID: strings.TrimSpace(voiceID),
		Mode:      "sft",
	}, func(pcm24k []int16) error {
		usable := len(pcm24k) - (len(pcm24k) % 3)
		if usable <= 0 {
			return nil
		}
		chunk8k := make([]int16, usable/3)
		n, pErr := down24.Process(chunk8k, pcm24k[:usable])
		if pErr != nil {
			return pErr
		}
		pcm8k = append(pcm8k, chunk8k[:n]...)
		if len(pcm8k) > 8000*15 {
			return context.Canceled
		}
		return nil
	})
	if err != nil && !errors.Is(err, context.Canceled) {
		return nil, err
	}
	if len(pcm8k) == 0 {
		return nil, errors.New("voxd: tts preview returned empty audio")
	}
	return encodePCM8kWAV(pcm8k), nil
}

func encodePCM8kWAV(pcm8k []int16) []byte {
	const sampleRate = 8000
	dataLen := len(pcm8k) * 2
	var buf bytes.Buffer
	buf.Grow(44 + dataLen)
	buf.WriteString("RIFF")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(36+dataLen))
	buf.WriteString("WAVEfmt ")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(16))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(1))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(1))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(sampleRate))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(sampleRate*2))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(2))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(16))
	buf.WriteString("data")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(dataLen))
	for _, s := range pcm8k {
		_ = binary.Write(&buf, binary.LittleEndian, s)
	}
	return buf.Bytes()
}

type voxVoiceHub struct {
	edition       string
	pgStore       *store.Store
	vault         *seal.Vault
	audioDir      string
	qimKey        []byte
	ttsURL        string
	qwen3TTS      *speech.Qwen3TTSClient
	mossLocalTTS  *speech.MOSSLocalClient
	voxCPMTTS     *speech.VoxCPMClient
	mingTTS       *speech.MingClient
	openAITTS     *speech.OpenAISpeechClient
	voiceRefCache *speech.VoiceRefCache
	speechRouter  *speech.TenantSpeechRouter
}

func (h *voxVoiceHub) isOnPrem() bool {
	if strings.EqualFold(strings.TrimSpace(h.edition), string(tenant.ModeOnPrem)) {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(os.Getenv("VOX_NET_MODE")), string(tenant.ModeOnPrem))
}

func isCloudVoiceEngineKind(engine string) bool {
	switch strings.ToLower(strings.TrimSpace(engine)) {
	case speech.EngineMiniMaxCloud, "bailian_cloud", "doubao_cloud", "moss_cloud":
		return true
	default:
		return false
	}
}

func (h *voxVoiceHub) ListVoices(ctx context.Context, tenantID string, in mcp.ListVoicesInput) (mcp.ListVoicesOutput, error) {
	engFilter := strings.ToLower(strings.TrimSpace(in.EngineKind))
	srcFilter := strings.ToLower(strings.TrimSpace(in.SourceKind))
	qFilter := strings.ToLower(strings.TrimSpace(in.Query))

	engines := []mcp.VoiceEngineStatus{
		{EngineKind: speech.EngineLocalVoxCPM, Label: "VoxCPM2 本地高保真语音", Ready: h.voxCPMTTS != nil},
		{EngineKind: speech.EngineLocalMing, Label: "蚂蚁百灵本地轻量语音", Ready: h.mingTTS != nil},
		{EngineKind: "local_qwen3", Label: "Qwen3 本地多语语音", Ready: h.qwen3TTS != nil},
		{EngineKind: "local_moss", Label: "MOSS 本地语音", Ready: h.mossLocalTTS != nil},
		{EngineKind: "local_cosy", Label: "CosyVoice3 本地语音", Ready: h.ttsURL != ""},
		{EngineKind: speech.EngineOpenAITTS, Label: "标准兼容语音服务", Ready: h.openAITTS != nil},
	}
	if !h.isOnPrem() {
		engines = append(engines,
			mcp.VoiceEngineStatus{EngineKind: speech.EngineMiniMaxCloud, Label: "MiniMax 云端语音", Ready: true},
			mcp.VoiceEngineStatus{EngineKind: "bailian_cloud", Label: "百炼云端语音", Ready: true},
			mcp.VoiceEngineStatus{EngineKind: "doubao_cloud", Label: "豆包云端语音", Ready: true},
			mcp.VoiceEngineStatus{EngineKind: "moss_cloud", Label: "MOSS 云端语音", Ready: true},
		)
	}

	catalog := make([]speech.VoiceCatalogItem, 0, 32)
	catalog = append(catalog, speech.VoxCPMBuiltinVoices()...)
	catalog = append(catalog, speech.MingBuiltinVoices()...)
	catalog = append(catalog, speech.Qwen3BuiltinVoices()...)
	catalog = append(catalog, speech.MOSSLocalBuiltinVoices()...)
	catalog = append(catalog, speech.OpenAITTSBuiltinVoices()...)
	if !h.isOnPrem() {
		catalog = append(catalog, speech.MiniMaxBuiltinVoices()...)
		catalog = append(catalog, speech.BailianBuiltinVoices()...)
		catalog = append(catalog, speech.DoubaoBuiltinVoices()...)
		catalog = append(catalog, speech.MOSSCloudBuiltinVoices()...)
	}

	presets := make([]mcp.VoicePresetSummary, 0, len(catalog))
	for _, it := range catalog {
		if engFilter != "" && !strings.EqualFold(it.EngineKind, engFilter) {
			continue
		}
		if qFilter != "" && !matchesVoiceQuery(qFilter, it.Name, it.SpeakerRef, it.Tags) {
			continue
		}
		presets = append(presets, mcp.VoicePresetSummary{
			CatalogKey:  it.CatalogKey,
			EngineKind:  it.EngineKind,
			SpeakerRef:  it.SpeakerRef,
			Name:        it.Name,
			Gender:      it.Gender,
			Lang:        it.Lang,
			Tags:        it.Tags,
			SampleText:  it.SampleText,
			TargetModel: it.TargetModel,
		})
	}

	voices := make([]mcp.VoiceItem, 0)
	if h.pgStore != nil {
		rows, err := h.pgStore.ListVoices(ctx, tenantID)
		if err != nil {
			return mcp.ListVoicesOutput{}, err
		}
		for _, v := range rows {
			if !v.Enabled {
				continue
			}
			if engFilter != "" && !strings.EqualFold(v.EngineKind, engFilter) {
				continue
			}
			if srcFilter != "" && !strings.EqualFold(v.SourceKind, srcFilter) {
				continue
			}
			if qFilter != "" && !matchesVoiceQuery(qFilter, v.Name, v.SpeakerRef, v.Tags) {
				continue
			}
			voices = append(voices, mcp.VoiceItem{
				ID:         v.ID,
				Name:       v.Name,
				SourceKind: v.SourceKind,
				EngineKind: v.EngineKind,
				SpeakerRef: v.SpeakerRef,
				Gender:     v.Gender,
				Lang:       v.Lang,
				Tags:       v.Tags,
				Enabled:    v.Enabled,
				HasAnchor:  strings.TrimSpace(v.RefWAVPath) != "",
			})
		}
	}

	return mcp.ListVoicesOutput{
		Engines: engines,
		Presets: presets,
		Voices:  voices,
	}, nil
}

func (h *voxVoiceHub) CreateVoice(ctx context.Context, tenantID string, in mcp.CreateVoiceInput) (mcp.CreateVoiceOutput, error) {
	eng := strings.ToLower(strings.TrimSpace(in.EngineKind))
	if eng == "" {
		eng = h.defaultLocalEngine()
	}
	if h.isOnPrem() && isCloudVoiceEngineKind(eng) {
		return mcp.CreateVoiceOutput{}, speech.ErrCloudBlockedOnPrem
	}
	if h.pgStore == nil {
		return mcp.CreateVoiceOutput{}, errors.New("voxd: database store unavailable for voice creation")
	}

	if in.SourceKind == "preset" {
		meta := lookupPresetItem(eng, in.SpeakerRef)
		name := strings.TrimSpace(in.Name)
		if name == "" {
			name = meta.Name
		}
		if name == "" {
			name = strings.TrimSpace(in.SpeakerRef)
		}
		gender := strings.TrimSpace(in.Gender)
		if gender == "" {
			gender = meta.Gender
		}
		lang := strings.TrimSpace(in.Lang)
		if lang == "" {
			lang = meta.Lang
		}
		tags := in.Tags
		if len(tags) == 0 {
			tags = meta.Tags
		}
		saved, err := h.pgStore.AdoptPresetVoice(ctx, tenantID, store.Voice{
			Name:        name,
			SpeakerRef:  strings.TrimSpace(in.SpeakerRef),
			EngineKind:  eng,
			TargetModel: meta.TargetModel,
			PreviewText: meta.SampleText,
			Gender:      gender,
			Lang:        lang,
			Tags:        tags,
		})
		if err != nil {
			return mcp.CreateVoiceOutput{}, err
		}
		return mcp.CreateVoiceOutput{
			VoiceID:    saved.ID,
			Name:       saved.Name,
			SourceKind: saved.SourceKind,
			EngineKind: saved.EngineKind,
			SpeakerRef: saved.SpeakerRef,
			SNRdB:      saved.SNRdB,
			HasAnchor:  strings.TrimSpace(saved.RefWAVPath) != "",
		}, nil
	}

	previewText := strings.TrimSpace(in.PreviewText)
	if previewText == "" {
		previewText = "您好，欢迎致电综合服务热线，请问有什么可以帮您？"
	}
	rawWAV := h.synthesizeDesignRaw(ctx, tenantID, eng, strings.TrimSpace(in.VoicePrompt), previewText, strings.TrimSpace(in.Lang))
	pcm24k, wav24k, snrDB, err := speech.Resample24K(rawWAV, 24000)
	if err != nil {
		return mcp.CreateVoiceOutput{}, fmt.Errorf("voxd: resample designed voice: %w", err)
	}
	cleaned := false
	if !in.SkipClean {
		pcm24k = speech.CleanNoise(pcm24k)
		samples := pcmBytesToInt16LE(pcm24k)
		wav24k = speech.EncodeMonoWAV(samples, 24000)
		snrDB = speech.ComputePCM16SNRdB(samples)
		cleaned = true
	}

	var idBytes [8]byte
	if _, rErr := rand.Read(idBytes[:]); rErr != nil {
		return mcp.CreateVoiceOutput{}, fmt.Errorf("voxd: allocate voice id: %w", rErr)
	}
	voiceID := "vc_" + hex.EncodeToString(idBytes[:])
	name := strings.TrimSpace(in.Name)
	if name == "" {
		name = "定制音色_" + voiceID[3:9]
	}
	baseDir := strings.TrimSpace(h.audioDir)
	if baseDir == "" {
		baseDir = filepath.Join(os.TempDir(), "vox-recordings")
	}
	refPath, sealHash, err := speech.SaveVoiceRefWAV(baseDir, tenantID, voiceID, wav24k)
	if err != nil {
		return mcp.CreateVoiceOutput{}, fmt.Errorf("voxd: save voice anchor: %w", err)
	}
	if h.voiceRefCache != nil {
		h.voiceRefCache.Put(speech.VoiceRefEntry{
			TenantID:   tenantID,
			VoiceID:    voiceID,
			SealHash:   sealHash,
			Transcript: previewText,
			WAVBytes:   append([]byte(nil), wav24k...),
		})
	}
	gender := strings.TrimSpace(in.Gender)
	if gender == "" {
		gender = "female"
	}
	lang := strings.TrimSpace(in.Lang)
	if lang == "" {
		lang = "zh-CN"
	}
	tags := in.Tags
	if tags == nil {
		tags = []string{}
	}
	saved, err := h.pgStore.UpsertVoice(ctx, tenantID, store.Voice{
		ID:            voiceID,
		Name:          name,
		SpeakerRef:    voiceID,
		SealHash:      sealHash,
		SNRdB:         snrDB,
		Enabled:       true,
		Role:          "tts_clone",
		SourceKind:    "designed",
		EngineKind:    eng,
		VoicePrompt:   strings.TrimSpace(in.VoicePrompt),
		PreviewText:   previewText,
		RefWAVPath:    refPath,
		RefTranscript: previewText,
		Gender:        gender,
		Lang:          lang,
		Tags:          tags,
	})
	if err != nil {
		if h.voiceRefCache != nil {
			h.voiceRefCache.Invalidate(tenantID, voiceID)
		}
		if rmErr := os.Remove(refPath); rmErr != nil && !os.IsNotExist(rmErr) {
			slog.Warn("cleanup voice anchor failed", slog.String("voice_id", voiceID), slog.Any("err", rmErr))
		}
		return mcp.CreateVoiceOutput{}, err
	}
	return mcp.CreateVoiceOutput{
		VoiceID:    saved.ID,
		Name:       saved.Name,
		SourceKind: saved.SourceKind,
		EngineKind: saved.EngineKind,
		SpeakerRef: saved.SpeakerRef,
		SNRdB:      saved.SNRdB,
		Cleaned:    cleaned,
		HasAnchor:  strings.TrimSpace(saved.RefWAVPath) != "",
	}, nil
}

func (h *voxVoiceHub) PreviewVoice(ctx context.Context, tenantID string, in mcp.PreviewVoiceInput) (mcp.PreviewVoiceOutput, error) {
	text := strings.TrimSpace(in.Text)
	if text == "" {
		text = "您好，欢迎致电综合服务热线，请问有什么可以帮您？"
	}
	eng := strings.ToLower(strings.TrimSpace(in.EngineKind))
	if h.isOnPrem() && isCloudVoiceEngineKind(eng) {
		return mcp.PreviewVoiceOutput{}, speech.ErrCloudBlockedOnPrem
	}
	speakerRef := strings.TrimSpace(in.SpeakerRef)
	voiceID := strings.TrimSpace(in.VoiceID)
	var refWAV []byte
	var refText string

	if voiceID != "" && h.pgStore != nil {
		v, err := h.pgStore.GetVoice(ctx, tenantID, voiceID)
		if err != nil {
			return mcp.PreviewVoiceOutput{}, err
		}
		eng = v.EngineKind
		if h.isOnPrem() && isCloudVoiceEngineKind(eng) {
			return mcp.PreviewVoiceOutput{}, speech.ErrCloudBlockedOnPrem
		}
		speakerRef = v.SpeakerRef
		refText = v.RefTranscript
		if v.RefWAVPath != "" {
			if b, rErr := os.ReadFile(v.RefWAVPath); rErr == nil {
				refWAV = b
			}
		}
	}

	var rawWAV []byte
	if voiceID != "" && h.speechRouter != nil {
		if b, err := synthesizeTenantTTSPreview(ctx, h.speechRouter, tenantID, voiceID, text); err == nil && len(b) > 0 {
			rawWAV = b
		}
	}
	if len(rawWAV) == 0 {
		rawWAV = h.synthesizePreviewRaw(ctx, tenantID, eng, speakerRef, text, refWAV, refText)
	}

	pcm, sr, err := speech.DecodeMonoWAV(rawWAV)
	if err != nil {
		return mcp.PreviewVoiceOutput{}, fmt.Errorf("voxd: decode preview audio: %w", err)
	}
	pcm8k := downsampleMonoTo8k(pcm, sr)
	if len(pcm8k) < seal.SampleRate8k {
		padded := make([]int16, seal.SampleRate8k)
		copy(padded, pcm8k)
		pcm8k = padded
	}
	kQIM := h.previewQIMKey()
	tagSum := sha256.Sum256([]byte(strings.TrimSpace(tenantID)))
	tag16 := binary.BigEndian.Uint16(tagSum[:2])
	subj := voiceID
	if subj == "" {
		subj = eng + ":" + speakerRef
	}
	wmSum := sha256.Sum256([]byte(strings.TrimSpace(tenantID) + "|" + subj))
	wm32 := int32(binary.BigEndian.Uint32(wmSum[:4]))
	if err := seal.EmbedLeftQIM(pcm8k, kQIM, tag16, wm32); err != nil {
		return mcp.PreviewVoiceOutput{}, fmt.Errorf("voxd: embed preview watermark: %w", err)
	}
	wmWAV := speech.EncodeMonoWAV(pcm8k, seal.SampleRate8k)
	durMS := (len(pcm8k) * 1000) / seal.SampleRate8k
	return mcp.PreviewVoiceOutput{
		VoiceID:     voiceID,
		EngineKind:  eng,
		AudioWAVB64: base64.StdEncoding.EncodeToString(wmWAV),
		DurationMS:  durMS,
		SampleRate:  seal.SampleRate8k,
		Watermarked: true,
	}, nil
}

func (h *voxVoiceHub) defaultLocalEngine() string {
	switch {
	case h.voxCPMTTS != nil:
		return speech.EngineLocalVoxCPM
	case h.mingTTS != nil:
		return speech.EngineLocalMing
	case h.qwen3TTS != nil:
		return "local_qwen3"
	case h.openAITTS != nil:
		return speech.EngineOpenAITTS
	case h.mossLocalTTS != nil:
		return "local_moss"
	default:
		return speech.EngineLocalVoxCPM
	}
}

func (h *voxVoiceHub) previewQIMKey() []byte {
	if len(h.qimKey) > 0 {
		return h.qimKey
	}
	if h.vault != nil {
		if k, err := h.vault.DeriveSubkey("vox:voice-preview-qim:v1", 32); err == nil && len(k) > 0 {
			return k
		}
	}
	sum := sha256.Sum256([]byte("vox:voice-preview-qim:fallback:v1|" + h.edition))
	return sum[:]
}

func (h *voxVoiceHub) synthesizeDesignRaw(ctx context.Context, tenantID, eng, prompt, previewText, lang string) []byte {
	switch eng {
	case speech.EngineLocalVoxCPM:
		if h.voxCPMTTS != nil {
			if cands, err := h.voxCPMTTS.DesignVoice(ctx, prompt, previewText, 1); err == nil && len(cands) > 0 && len(cands[0].WAV24k) > 0 {
				return cands[0].WAV24k
			}
		}
	case speech.EngineLocalMing:
		if h.mingTTS != nil {
			if cands, err := h.mingTTS.DesignVoice(ctx, prompt, previewText, 1); err == nil && len(cands) > 0 && len(cands[0].WAV24k) > 0 {
				return cands[0].WAV24k
			}
		}
	case "local_qwen3":
		if h.qwen3TTS != nil {
			if cands, err := h.qwen3TTS.DesignVoice(ctx, prompt, previewText, lang, 1); err == nil && len(cands) > 0 && len(cands[0].WAV24k) > 0 {
				return cands[0].WAV24k
			}
		}
	case speech.EngineOpenAITTS:
		if h.openAITTS != nil {
			if cands, err := h.openAITTS.DesignVoice(ctx, prompt, previewText, 1); err == nil && len(cands) > 0 && len(cands[0].WAV24k) > 0 {
				return cands[0].WAV24k
			}
		}
	}
	return synthVoiceRefToneWAV(tenantID, eng+"|"+prompt, previewText, 24000)
}

func (h *voxVoiceHub) synthesizePreviewRaw(ctx context.Context, tenantID, eng, speakerRef, text string, refWAV []byte, refText string) []byte {
	switch eng {
	case speech.EngineLocalVoxCPM:
		if h.voxCPMTTS != nil {
			if wav, err := h.voxCPMTTS.SynthesizeWAV(ctx, speech.VoxCPMRequest{
				Text:        text,
				SpeakerRef:  speakerRef,
				RefAudioWAV: refWAV,
				RefText:     refText,
			}); err == nil && len(wav) > 0 {
				return wav
			}
		}
	case speech.EngineLocalMing:
		if h.mingTTS != nil {
			if wav, err := h.mingTTS.SynthesizeWAV(ctx, speech.MingRequest{
				Text:        text,
				SpeakerRef:  speakerRef,
				RefAudioWAV: refWAV,
				RefText:     refText,
			}); err == nil && len(wav) > 0 {
				return wav
			}
		}
	case speech.EngineOpenAITTS:
		if h.openAITTS != nil {
			if wav, err := h.openAITTS.SynthesizeWAV(ctx, speech.OpenAISpeechRequest{
				Text:        text,
				Voice:       speakerRef,
				RefAudioWAV: refWAV,
				RefText:     refText,
			}); err == nil && len(wav) > 0 {
				return wav
			}
		}
	}
	return synthVoiceRefToneWAV(tenantID, eng+":"+speakerRef, text, 24000)
}

func synthVoiceRefToneWAV(tenantID, key, text string, sampleRate int) []byte {
	if sampleRate <= 0 {
		sampleRate = 24000
	}
	durSamples := (sampleRate * 12) / 10
	sum := sha256.Sum256([]byte(tenantID + "|" + key + "|" + text))
	baseFreq := 220.0 + float64(sum[0]%180)
	pcm := make([]int16, durSamples)
	fade := sampleRate / 20
	for i := 0; i < durSamples; i++ {
		env := 1.0
		if i < fade {
			env = float64(i) / float64(fade)
		} else if i > durSamples-fade {
			env = float64(durSamples-i) / float64(fade)
		}
		t := float64(i) / float64(sampleRate)
		sig := 0.65*math.Sin(2.0*math.Pi*baseFreq*t) + 0.35*math.Sin(2.0*math.Pi*(baseFreq*2.0)*t)
		pcm[i] = int16(math.Round(7000.0 * env * sig))
	}
	return speech.EncodeMonoWAV(pcm, sampleRate)
}

func pcmBytesToInt16LE(raw []byte) []int16 {
	n := len(raw) / 2
	out := make([]int16, n)
	for i := 0; i < n; i++ {
		out[i] = int16(binary.LittleEndian.Uint16(raw[i*2 : i*2+2]))
	}
	return out
}

func downsampleMonoTo8k(pcm []int16, srcRate int) []int16 {
	if srcRate <= 0 || srcRate == seal.SampleRate8k {
		out := make([]int16, len(pcm))
		copy(out, pcm)
		return out
	}
	if len(pcm) == 0 {
		return nil
	}
	outLen := int(math.Round(float64(len(pcm)) * float64(seal.SampleRate8k) / float64(srcRate)))
	if outLen <= 0 {
		return nil
	}
	out := make([]int16, outLen)
	ratio := float64(srcRate) / float64(seal.SampleRate8k)
	for i := 0; i < outLen; i++ {
		pos := float64(i) * ratio
		idx := int(pos)
		if idx >= len(pcm)-1 {
			out[i] = pcm[len(pcm)-1]
			continue
		}
		frac := pos - float64(idx)
		out[i] = int16(math.Round(float64(pcm[idx])*(1.0-frac) + float64(pcm[idx+1])*frac))
	}
	return out
}

func matchesVoiceQuery(q, name, ref string, tags []string) bool {
	if strings.Contains(strings.ToLower(name), q) || strings.Contains(strings.ToLower(ref), q) {
		return true
	}
	for _, t := range tags {
		if strings.Contains(strings.ToLower(t), q) {
			return true
		}
	}
	return false
}

func lookupPresetItem(engineKind, speakerRef string) speech.VoiceCatalogItem {
	all := [][]speech.VoiceCatalogItem{
		speech.VoxCPMBuiltinVoices(),
		speech.MingBuiltinVoices(),
		speech.Qwen3BuiltinVoices(),
		speech.MOSSLocalBuiltinVoices(),
		speech.OpenAITTSBuiltinVoices(),
		speech.MiniMaxBuiltinVoices(),
		speech.BailianBuiltinVoices(),
		speech.DoubaoBuiltinVoices(),
		speech.MOSSCloudBuiltinVoices(),
	}
	for _, group := range all {
		for _, it := range group {
			if strings.EqualFold(it.EngineKind, engineKind) && strings.EqualFold(it.SpeakerRef, speakerRef) {
				return it
			}
		}
	}
	return speech.VoiceCatalogItem{}
}

// syncVoiceStudioSkill idempotently copies packs/default/skills/voice-studio/SKILL.md
// into $DSH_HOME/skills/voice-studio/SKILL.md without ever touching ./ds-bot.
func syncVoiceStudioSkill(packDir, dshHome string) error {
	dstRoot := strings.TrimSpace(dshHome)
	if dstRoot == "" {
		return nil
	}
	absDstRoot, err := filepath.Abs(dstRoot)
	if err != nil {
		return err
	}
	if info, statErr := os.Stat(absDstRoot); statErr != nil || !info.IsDir() {
		return nil
	}
	srcCandidates := []string{
		filepath.Join(strings.TrimSpace(packDir), "skills", "voice-studio", "SKILL.md"),
		filepath.Join("packs", "default", "skills", "voice-studio", "SKILL.md"),
	}
	var content []byte
	for _, cand := range srcCandidates {
		if strings.TrimSpace(cand) == "" {
			continue
		}
		if b, rErr := os.ReadFile(cand); rErr == nil && len(b) > 0 {
			content = b
			break
		}
	}
	if len(content) == 0 {
		return nil
	}
	dstDir := filepath.Join(absDstRoot, "skills", "voice-studio")
	dstPath := filepath.Join(dstDir, "SKILL.md")
	if existing, rErr := os.ReadFile(dstPath); rErr == nil && bytes.Equal(existing, content) {
		return nil
	}
	if err := os.MkdirAll(dstDir, 0o750); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dstDir, ".skill-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, wErr := tmp.Write(content); wErr != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return wErr
	}
	if cErr := tmp.Close(); cErr != nil {
		_ = os.Remove(tmpName)
		return cErr
	}
	if err := os.Chmod(tmpName, 0o644); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, dstPath); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}
