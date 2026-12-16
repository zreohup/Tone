package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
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
	CACertPath              string
	TLSCertSHA256           string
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
	bootPath := firstNonEmptyEnv(lookup, "VOX_BOOTSTRAP_TOKEN_PATH", "VOX_BOOTSTRAP_TOKEN_FILE")
	if bootPath == "" {
		bootPath = api.DefaultBootstrapTokenPath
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
		AudioDir:                strings.TrimSpace(lookup("VOX_AUDIO_DIR")),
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
		CACertPath:              strings.TrimSpace(lookup("VOX_CA_CERT_PATH")),
		TLSCertSHA256:           strings.TrimSpace(lookup("VOX_TLS_CERT_SHA256")),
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
	Config       Config
	Logger       *slog.Logger
	LogRing      *DiagLogRing
	DiagDeps     diagProbeDeps
	Store        RuntimeStore
	PGStore      *store.Store
	LLM          llm.Source
	KBClient     *kb.Client
	BotClient    *outbox.DSBotClient
	RunnerClient *outbox.RunnerClient
	Relay        *outbox.Relay
	MCPGateway   *mcp.Gateway
	Portal       *api.Portal
	Billing      *tenant.Meter
	Assets       *auth.UnsealedAssets
	ClockAnchor  auth.MonotonicAnchor
	InferPool     *seal.InferencePool
	Media         *voxMediaBridge
	MediaWS       *mediaWSServer
	LiveRouter    *speech.LiveRouter
	VoicePool     *api.VoicePool
	Metrics       *voxMetrics
	ESLSupervisor *sip.Supervisor
	TrunkRESP     *trunk.RESPClient
	TrunkGate     *trunk.RedisGate
	NullMon       *trunk.NullMonitor
	HTTPServer    *http.Server // :8090 MCP, /metrics, /internal/media/ws & /healthz
	PortalServer *http.Server // :8080 main REST/WSS + /api/bot
	OpsServer    *http.Server // :8081 onprem emergency ops
	ProxyServer  *http.Server // :18080 sandbox LLM/KB proxy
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

	// On onprem startup, unseal .lic via auth.UnsealBootstrapAny (primary + rotated secondary pubkeys).
	var allLicPubs []ed25519.PublicKey
	if len(cfg.LicensePubKey) == ed25519.PublicKeySize {
		allLicPubs = append(allLicPubs, cfg.LicensePubKey)
	}
	allLicPubs = append(allLicPubs, cfg.SecondaryLicensePubKeys...)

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

	// Register outbound call_queue batch consumer (disk guard -> TrunkGate.ReserveOutbound -> ESL.Originate).
	relay.RegisterTopic(outbox.TopicCallQueue, func(qCtx context.Context, rec outbox.Record) error {
		if low, freeB, ratio := metrics.CheckDiskLowSpace(); low {
			logger.Warn("disk low-space guard rejecting bulk outbound batch",
				slog.Uint64("free_bytes", freeB),
				slog.Float64("free_pct", ratio*100.0),
				slog.String("outbox_id", rec.ID),
			)
			return errors.New("voxd: bulk outbound paused due to low disk space")
		}
		var batch mcp.QueueCallsInput
		if jErr := json.Unmarshal(rec.Payload, &batch); jErr != nil {
			return fmt.Errorf("decode call_queue payload: %w", jErr)
		}
		activeESL := mediaBridge.activeESL()
		if activeESL == nil {
			return errors.New("voxd: esl disconnected for outbound batch")
		}
		trunkID := sanitizeCode(batch.RoutePattern)
		for idx, tgt := range batch.Targets {
			callID := fmt.Sprintf("%s_%d", rec.IdempotencyKey, idx+1)
			if trunkGate != nil {
				dec, gErr := trunkGate.ReserveOutbound(qCtx, trunkID, batch.RoutePattern, callID, tgt.Phone, trunk.TrunkQuota{
					MaxLines:       30,
					MaxTrunkCPS:    10,
					MaxNumberCPS:   1,
					MaxAttempts24h: 3,
				}, time.Now())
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
			vars := map[string]string{
				"vox_call_id":        callID,
				"vox_tenant_id":      rec.TenantID,
				"vox_trunk_id":       trunkID,
				"vox_route_id":       batch.RoutePattern,
				"ignore_early_media": "true",
			}
			if _, oErr := activeESL.Originate(qCtx, vars, "sofia/gateway/default/"+tgt.Phone, "&park()"); oErr != nil {
				if trunkGate != nil {
					_ = trunkGate.ReleaseCall(qCtx, trunkID, callID)
				}
				return fmt.Errorf("originate %s: %w", callID, oErr)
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
	liveRouter := speech.NewLiveRouter(cfg.Edition)
	var voiceDispatch *api.VoiceDispatchClient
	if cfg.Edition == string(tenant.ModeCloud) && cfg.PlatformGateway != "" {
		voiceDispatch = api.NewVoiceDispatchClient(cfg.PlatformGateway, nil)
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
		VoicePool:     voicePool,
		VoiceDispatch: voiceDispatch,
		DispatchToken: dispatchTok,
		MediaToken:    cfg.MediaToken,
		MCPGateway:    mcpGW,
		Store:         st,
		PGStore:       pgSt,
		KBClient:      kbCli,
		LLM:           llmSrc,
		BotClient:     botCli,
		AudioDir:      cfg.AudioDir,
		SealSecret:    cfg.SealSecret,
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
			secret:      cfg.SealSecret,
			qimKey:      qimKeyCopy,
			tenantTag16: qimTag16,
		}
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
		Store:                   pgSt,
		KV:                      kv,
		VoicePool:               voicePool,
		VoiceVault:              voiceVault,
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
		LLM:                     llmSrc,
		BrandName:               cfg.BrandName,
		BootstrapTokenPath:      cfg.BootstrapPath,
		DSBotWebBaseURL:         cfg.DSBotURL,
		ProvisionHMACKey:        cfg.ProvisionKey,
		WeKnoraBaseURL:          cfg.WeKnoraURL,
		WeKnoraAPIKey:           cfg.WeKnoraAPIKey,
		VDISealPubKey:           cfg.VDISealPubKey,
		LicensePubKey:           cfg.LicensePubKey,
		SecondaryLicensePubKeys: cfg.SecondaryLicensePubKeys,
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
		Config:       cfg,
		Logger:       logger,
		LogRing:      logRing,
		DiagDeps:     *diagDeps,
		Store:        st,
		PGStore:      pgSt,
		LLM:          llmSrc,
		KBClient:     kbCli,
		BotClient:    botCli,
		RunnerClient: runnerCli,
		Relay:        relay,
		MCPGateway:   mcpGW,
		Portal:       portal,
		Billing:      billing,
		Assets:       unsealed,
		ClockAnchor:  auth.NewMonotonicAnchor(),
		InferPool:     inferPool,
		Media:         mediaBridge,
		MediaWS:       mediaWS,
		LiveRouter:    liveRouter,
		VoicePool:     voicePool,
		Metrics:       metrics,
		ESLSupervisor: eslSup,
		TrunkRESP:     trunkRESP,
		TrunkGate:    trunkGate,
		NullMon:      nullMon,
		HTTPServer:   mcpSrv,
		PortalServer: portalSrv,
		OpsServer:    opsSrv,
		ProxyServer:  proxySrv,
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

// Close releases LLM watchers, ORT sessions, ESL/Redis connections, derived keys, and database pools.
func (rt *Runtime) Close() error {
	var closeErr error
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
	if rt.LLM != nil {
		if err := rt.LLM.Close(); err != nil && closeErr == nil {
			closeErr = err
		}
	}
	if rt.Store != nil {
		rt.Store.Close()
	}
	return closeErr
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
