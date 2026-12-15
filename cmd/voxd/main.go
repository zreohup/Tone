package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"vox/internal/api"
	"vox/internal/auth"
	"vox/internal/kb"
	"vox/internal/llm"
	"vox/internal/mcp"
	"vox/internal/outbox"
	"vox/internal/seal"
	"vox/internal/seed"
	"vox/internal/store"
	"vox/internal/tenant"
)

var (
	version        = "dev"
	defaultEdition = string(tenant.ModeOnPrem)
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
	WeKnoraURL      string
	WeKnoraAPIKey   string
	DSHHome         string
	DSBotURL        string
	DSBotToken      string
	PlatformGateway string
	RunnerSock      string
	DockerSock      string
	BootstrapPath   string
	AudioDir        string
	BrandName       string
	KamailioRPCURL  string
	LicensePubKey   ed25519.PublicKey
	VDISealPubKey   ed25519.PublicKey
	ProvisionKey    []byte
	SIPSecret       []byte
	SealSecret      []byte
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

	var licPub ed25519.PublicKey
	if pkHex := strings.TrimSpace(lookup("VOX_LICENSE_PUBKEY_HEX")); pkHex != "" {
		if raw, decErr := hex.DecodeString(pkHex); decErr == nil && len(raw) == ed25519.PublicKeySize {
			licPub = ed25519.PublicKey(raw)
		}
	}
	var vdiPub ed25519.PublicKey
	if pkHex := strings.TrimSpace(lookup("VOX_VDI_SEAL_PUBKEY_HEX")); pkHex != "" {
		if raw, decErr := hex.DecodeString(pkHex); decErr == nil && len(raw) == ed25519.PublicKeySize {
			vdiPub = ed25519.PublicKey(raw)
		}
	}

	cfg := Config{
		Edition:         ed,
		Role:            role,
		DatabaseURL:     strings.TrimSpace(lookup("DATABASE_URL")),
		RedisAddr:       strings.TrimSpace(lookup("REDIS_ADDR")),
		PortalAddr:      portalAddr,
		OpsAddr:         opsAddr,
		ProxyAddr:       proxyAddr,
		MCPListenAddr:   mcpAddr,
		MCPAuthToken:    strings.TrimSpace(lookup("VOX_MCP_TOKEN")),
		TenantHeader:    tenantHdr,
		PackDir:         packDir,
		WeKnoraURL:      strings.TrimSpace(lookup("WEKNORA_URL")),
		WeKnoraAPIKey:   strings.TrimSpace(lookup("WEKNORA_API_KEY")),
		DSHHome:         strings.TrimSpace(lookup("DSH_HOME")),
		DSBotURL:        strings.TrimSpace(lookup("DSBOT_URL")),
		DSBotToken:      strings.TrimSpace(lookup("DSBOT_TOKEN")),
		PlatformGateway: firstNonEmptyEnv(lookup, "PLATFORM_GATEWAY_URL", "VOX_PLATFORM_GATEWAY_URL"),
		RunnerSock:      runnerSock,
		DockerSock:      dockerSock,
		BootstrapPath:   bootPath,
		AudioDir:        strings.TrimSpace(lookup("VOX_AUDIO_DIR")),
		BrandName:       strings.TrimSpace(lookup("VOX_BRAND_NAME")),
		KamailioRPCURL:  strings.TrimSpace(lookup("VOX_KAMAILIO_RPC")),
		LicensePubKey:   licPub,
		VDISealPubKey:   vdiPub,
		ProvisionKey:    []byte(strings.TrimSpace(lookup("VOX_PROVISION_HMAC_KEY"))),
		SIPSecret:       []byte(strings.TrimSpace(lookup("VOX_SIP_SECRET"))),
		SealSecret:      []byte(strings.TrimSpace(lookup("VOX_SEAL_SECRET"))),
	}

	if role == "daemon" && ed == string(tenant.ModeCloud) && cfg.PlatformGateway == "" {
		return Config{}, errors.New("voxd: cloud edition requires PLATFORM_GATEWAY_URL")
	}

	return cfg, nil
}

// UnifiedStore combines the persistence contracts required by MCP, Outbox Relay, and Seed Loader.
type UnifiedStore interface {
	mcp.Backend
	outbox.Store
	seed.Store
	Close()
}

// Dependencies allows injecting external store, llm, and tenant context hooks during assembly.
type Dependencies struct {
	Store         UnifiedStore
	LLM           llm.Source
	InjectTenant  func(ctx context.Context, tenantID string) context.Context
	ExtractTenant func(ctx context.Context) (string, bool)
	SkipAutoSeed  bool
	KV            api.KVStore
	MediaBridge   api.MediaBridge
	SealVerifier  api.SealVerifier
}

// Runtime holds all assembled voxd services across the 4 daemon planes.
type Runtime struct {
	Config       Config
	Logger       *slog.Logger
	Store        UnifiedStore
	PGStore      *store.Store
	LLM          llm.Source
	KBClient     *kb.Client
	BotClient    *outbox.DSBotClient
	RunnerClient *outbox.RunnerClient
	Relay        *outbox.Relay
	MCPGateway   *mcp.Gateway
	Portal       *api.Portal
	Billing      *tenant.Meter
	HTTPServer   *http.Server // :8090 MCP & /healthz
	PortalServer *http.Server // :8080 main REST/WSS + /api/bot
	OpsServer    *http.Server // :8081 onprem emergency ops
	ProxyServer  *http.Server // :18080 sandbox LLM/KB proxy
}

// Assemble wires store, llm, kb, outbox, seed, billing, seal, auth, api, and mcp according to EDITION=onprem|cloud.
func Assemble(ctx context.Context, cfg Config, logger *slog.Logger, deps Dependencies) (*Runtime, error) {
	if logger == nil {
		logger = NewLogger(os.Stdout, slog.LevelInfo)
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
	var pgStore *store.Store
	if st == nil {
		if cfg.DatabaseURL != "" {
			opened, openErr := store.Open(ctx, cfg.DatabaseURL)
			if openErr != nil {
				return nil, fmt.Errorf("voxd: connect postgres: %w", openErr)
			}
			pgStore = opened
			st = NewPGStoreAdapter(opened, kbCli, cfg.Edition)
		} else {
			st = newLocalUnifiedStore(kbCli)
		}
	} else if adapter, ok := st.(*PGStoreAdapter); ok {
		pgStore = adapter.PGStore()
	}

	llmSrc := deps.LLM
	if llmSrc == nil {
		if cfg.Edition == string(tenant.ModeCloud) {
			createdCloud, llmErr := llm.NewPlatformSource(llm.PlatformConfig{
				GatewayURL:     cfg.PlatformGateway,
				RequireBalance: true,
			})
			if llmErr != nil {
				st.Close()
				return nil, fmt.Errorf("voxd: init cloud platform llm: %w", llmErr)
			}
			llmSrc = createdCloud
		} else if cfg.DSHHome != "" {
			if info, statErr := os.Stat(cfg.DSHHome); statErr == nil && info.IsDir() {
				createdDSH, llmErr := llm.NewDSHSource(cfg.DSHHome)
				if llmErr != nil {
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
			st.Close()
			return nil, fmt.Errorf("voxd: init ds-bot client: %w", err)
		}
		botCli = createdBot
	}

	var runnerCli *outbox.RunnerClient
	if cfg.RunnerSock != "" {
		runnerCli = outbox.NewRunnerClient(cfg.RunnerSock)
	}

	relay, err := outbox.NewRelay(outbox.RelayConfig{
		Store:        st,
		BotClient:    botCli,
		Runner:       runnerCli,
		PollInterval: 500 * time.Millisecond,
		OnCycleError: func(cycleErr error) {
			logger.Error("outbox relay cycle error", slog.Any("err", cycleErr))
		},
	})
	if err != nil {
		st.Close()
		return nil, fmt.Errorf("voxd: init outbox relay: %w", err)
	}

	if !deps.SkipAutoSeed && cfg.PackDir != "" {
		if _, statErr := os.Stat(cfg.PackDir); statErr == nil {
			loader, loadInitErr := seed.NewLoader(st)
			if loadInitErr != nil {
				st.Close()
				return nil, fmt.Errorf("voxd: init seed loader: %w", loadInitErr)
			}
			rep, loadErr := loader.LoadDir(ctx, tenant.LocalID, cfg.PackDir)
			if loadErr != nil {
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

	mcpGW, err := mcp.NewGateway(mcp.Config{
		Edition:        cfg.Edition,
		Backend:        st,
		TenantHeader:   cfg.TenantHeader,
		BearerToken:    cfg.MCPAuthToken,
		InjectContext:  injectFn,
		ExtractContext: extractFn,
	})
	if err != nil {
		st.Close()
		return nil, fmt.Errorf("voxd: init mcp gateway: %w", err)
	}

	var billing *tenant.Meter
	if pgStore != nil {
		billing, err = tenant.NewMeter(tenant.Mode(cfg.Edition), pgStore)
		if err != nil {
			st.Close()
			return nil, fmt.Errorf("voxd: init billing: %w", err)
		}
	}

	kv := deps.KV
	if kv == nil && cfg.RedisAddr != "" {
		kv = api.NewRedisClient(cfg.RedisAddr, "", 0)
	}

	sealVer := deps.SealVerifier
	if sealVer == nil {
		sealVer = &sealPortalVerifier{pgStore: pgStore, secret: cfg.SealSecret}
	}

	var billingGate api.BillingGate
	if billing != nil {
		billingGate = &billingPortalAdapter{billing: billing}
	}

	portal, err := api.NewPortal(api.Config{
		Edition:            cfg.Edition,
		Store:              pgStore,
		KV:                 kv,
		Billing:            billingGate,
		Media:              deps.MediaBridge,
		Seal:               sealVer,
		MCP:                mcpGW,
		KB:                 kbCli,
		BotClient:          botCli,
		Runner:             runnerCli,
		LLM:                llmSrc,
		BrandName:          cfg.BrandName,
		BootstrapTokenPath: cfg.BootstrapPath,
		DSBotWebBaseURL:    cfg.DSBotURL,
		ProvisionHMACKey:   cfg.ProvisionKey,
		WeKnoraBaseURL:     cfg.WeKnoraURL,
		WeKnoraAPIKey:      cfg.WeKnoraAPIKey,
		VDISealPubKey:      cfg.VDISealPubKey,
		LicensePubKey:      cfg.LicensePubKey,
		SIPSecret:          cfg.SIPSecret,
		KamailioRPCURL:     cfg.KamailioRPCURL,
		AudioBaseDir:       cfg.AudioDir,
	})
	if err != nil {
		st.Close()
		return nil, fmt.Errorf("voxd: init portal: %w", err)
	}

	mcpMux := http.NewServeMux()
	mcpMux.Handle(mcp.MountPath, mcpGW.Handler())
	mcpMux.Handle(mcp.MountPath+"/", mcpGW.Handler())
	mcpMux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if _, writeErr := w.Write([]byte(`{"status":"ok","version":"` + version + `"}`)); writeErr != nil {
			logger.Warn("write healthz failed", slog.Any("err", writeErr))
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
		Store:        st,
		PGStore:      pgStore,
		LLM:          llmSrc,
		KBClient:     kbCli,
		BotClient:    botCli,
		RunnerClient: runnerCli,
		Relay:        relay,
		MCPGateway:   mcpGW,
		Portal:       portal,
		Billing:      billing,
		HTTPServer:   mcpSrv,
		PortalServer: portalSrv,
		OpsServer:    opsSrv,
		ProxyServer:  proxySrv,
	}, nil
}

// Close releases LLM watchers and database connection pools.
func (rt *Runtime) Close() error {
	var closeErr error
	if rt.LLM != nil {
		if err := rt.LLM.Close(); err != nil {
			closeErr = err
		}
	}
	if rt.Store != nil {
		rt.Store.Close()
	}
	return closeErr
}

// Run starts all voxd HTTP planes (:8080, :8081 onprem, :8090, :18080), outbox Relay,
// and the 30s expired lease reaper until ctx is canceled.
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

	if rt.PGStore != nil {
		go func() {
			ticker := time.NewTicker(30 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					if _, rErr := rt.PGStore.ReapExpiredLeases(ctx, 90); rErr != nil {
						rt.Logger.Warn("reap expired call leases failed", slog.Any("err", rErr))
					}
				}
			}
		}()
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

func ensureBootstrapToken(ctx context.Context, pgStore *store.Store, tokenPath string, logger *slog.Logger) {
	if pgStore == nil || strings.TrimSpace(tokenPath) == "" {
		return
	}
	cnt, err := pgStore.CountUsers(ctx, tenant.LocalID)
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

type billingPortalAdapter struct {
	billing *tenant.Meter
}

func (b *billingPortalAdapter) AcquireCallLease(ctx context.Context, tenantID, callID string, micros int64, emergency bool) (store.LeaseReceipt, error) {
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

func (b *billingPortalAdapter) SettleCallLease(ctx context.Context, tenantID, callID string, micros int64) error {
	ctxWithTenant := tenant.WithID(ctx, tenantID)
	return b.billing.SettleCallLease(ctxWithTenant, callID, micros)
}

type sealPortalVerifier struct {
	pgStore *store.Store
	secret  []byte
}

func (v *sealPortalVerifier) VerifyRecording(_ context.Context, _ string, wavBytes []byte, manifestRaw json.RawMessage) (api.SealVerifyResult, error) {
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
	return api.SealVerifyResult{
		Valid:  true,
		CallID: env.CallID,
	}, nil
}

var _ = bytes.Compare
var _ = auth.RoleOrgAdmin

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
