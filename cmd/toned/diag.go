package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"tone/internal/api"
	"tone/internal/llm"
	"tone/internal/outbox"
	"tone/internal/seal"
	"tone/internal/sip"
	"tone/internal/store"
	"tone/internal/tenant"
)

type diagProbeDeps struct {
	Edition         string
	TenantID        string
	DatabaseURL     string
	DatabaseErr     string
	PGStore         *store.Store
	RedisAddr       string
	KV              api.KVStore
	ESLAddr         string
	ESLClient       *sip.ESLClient
	ESLSupervisor   *sip.Supervisor
	InferPool       *seal.InferencePool
	AudioDir        string
	DiskMinFreePct  float64
	DSHHome         string
	DSBotURL        string
	DSBotToken      string
	DSBotInitErr    string
	BotClient       *outbox.DSBotClient
	DiagGroupID     string
	DiagGroupName   string
	LLM             llm.Source
	PlatformGateway string
	VoicePool       *api.VoicePool
	VoiceDispatch   *api.VoiceDispatchClient
	HTTPClient      *http.Client
	EnsureDiagGroup func(ctx context.Context, tenantID string) (string, error)
	DiskStatFn      func(path string) (freeBytes uint64, totalBytes uint64, err error)
}

func runServerDiag(ctx context.Context, deps diagProbeDeps, ring *DiagLogRing) api.DiagRunResult {
	probes := []api.DiagProbe{
		probePG(ctx, deps),
		probeRedis(ctx, deps),
		probeESL(ctx, deps),
		probeORT(deps),
		probeDisk(deps),
		probeOutbox(ctx, deps),
		probeDSBot(ctx, deps),
		probeCloudGW(ctx, deps),
	}
	var logs []store.DiagLogEntry
	if ring != nil {
		logs = ring.Snapshot(50)
	}
	return api.DiagRunResult{
		CheckedAt: time.Now().UTC(),
		Probes:    probes,
		Logs:      logs,
	}
}

func probePG(ctx context.Context, deps diagProbeDeps) api.DiagProbe {
	t0 := time.Now()
	if deps.PGStore == nil {
		if strings.TrimSpace(deps.DatabaseErr) != "" {
			return api.DiagProbe{
				Name:      "pg",
				Status:    "critical",
				LatencyMS: time.Since(t0).Milliseconds(),
				ErrorCode: "pg_unreachable",
				Detail:    deps.DatabaseErr,
			}
		}
		if strings.TrimSpace(deps.DatabaseURL) != "" {
			return api.DiagProbe{
				Name:      "pg",
				Status:    "critical",
				LatencyMS: time.Since(t0).Milliseconds(),
				ErrorCode: "pg_unreachable",
				Detail:    "postgres store unavailable",
			}
		}
		return api.DiagProbe{
			Name:      "pg",
			Status:    "warn",
			LatencyMS: time.Since(t0).Milliseconds(),
			ErrorCode: "pg_unconfigured",
			Detail:    "DATABASE_URL not configured",
		}
	}
	if err := deps.PGStore.Ping(ctx); err != nil {
		return api.DiagProbe{
			Name:      "pg",
			Status:    "critical",
			LatencyMS: time.Since(t0).Milliseconds(),
			ErrorCode: "pg_unreachable",
			Detail:    err.Error(),
		}
	}
	curReady, nextReady, err := deps.PGStore.CheckMonthlyPartitionsReady(ctx)
	lat := time.Since(t0).Milliseconds()
	if err != nil {
		return api.DiagProbe{
			Name:      "pg",
			Status:    "critical",
			LatencyMS: lat,
			ErrorCode: "pg_partition_check_failed",
			Detail:    err.Error(),
		}
	}
	if !curReady || !nextReady {
		return api.DiagProbe{
			Name:      "pg",
			Status:    "warn",
			LatencyMS: lat,
			ErrorCode: "pg_partition_missing",
			Detail:    fmt.Sprintf("current=%v next=%v", curReady, nextReady),
		}
	}
	return api.DiagProbe{
		Name:      "pg",
		Status:    "ok",
		LatencyMS: lat,
		Detail:    "postgres and monthly partitions ready",
	}
}

func probeRedis(ctx context.Context, deps diagProbeDeps) api.DiagProbe {
	t0 := time.Now()
	var pingErr error
	if rc, ok := deps.KV.(*api.RedisClient); ok && rc != nil {
		pingErr = rc.Ping(ctx)
	} else if strings.TrimSpace(deps.RedisAddr) != "" {
		rc := api.NewRedisClient(deps.RedisAddr, "", 0)
		defer func() { _ = rc.Close() }()
		pingErr = rc.Ping(ctx)
	} else {
		return api.DiagProbe{
			Name:      "redis",
			Status:    "warn",
			LatencyMS: time.Since(t0).Milliseconds(),
			ErrorCode: "redis_unconfigured",
			Detail:    "REDIS_ADDR not configured",
		}
	}
	lat := time.Since(t0).Milliseconds()
	if pingErr != nil {
		return api.DiagProbe{
			Name:      "redis",
			Status:    "critical",
			LatencyMS: lat,
			ErrorCode: "redis_unreachable",
			Detail:    pingErr.Error(),
		}
	}
	if lat > 100 {
		return api.DiagProbe{
			Name:      "redis",
			Status:    "warn",
			LatencyMS: lat,
			ErrorCode: "redis_high_latency",
			Detail:    fmt.Sprintf("rtt=%dms (>100ms)", lat),
		}
	}
	return api.DiagProbe{
		Name:      "redis",
		Status:    "ok",
		LatencyMS: lat,
		Detail:    fmt.Sprintf("pong rtt=%dms", lat),
	}
}

func probeESL(ctx context.Context, deps diagProbeDeps) api.DiagProbe {
	t0 := time.Now()
	if deps.ESLClient != nil || (deps.ESLSupervisor != nil && deps.ESLSupervisor.Connected()) {
		return api.DiagProbe{
			Name:      "esl",
			Status:    "ok",
			LatencyMS: time.Since(t0).Milliseconds(),
			Detail:    "freeswitch esl connected",
		}
	}
	addr := strings.TrimSpace(deps.ESLAddr)
	if addr == "" {
		return api.DiagProbe{
			Name:      "esl",
			Status:    "warn",
			LatencyMS: time.Since(t0).Milliseconds(),
			ErrorCode: "esl_unconfigured",
			Detail:    "TONE_ESL_ADDR not configured",
		}
	}
	if deps.ESLSupervisor != nil {
		return api.DiagProbe{
			Name:      "esl",
			Status:    "critical",
			LatencyMS: time.Since(t0).Milliseconds(),
			ErrorCode: "esl_disconnected",
			Detail:    "freeswitch esl disconnected: " + addr,
		}
	}
	d := net.Dialer{Timeout: 2 * time.Second}
	conn, err := d.DialContext(ctx, "tcp", addr)
	lat := time.Since(t0).Milliseconds()
	if err != nil {
		return api.DiagProbe{
			Name:      "esl",
			Status:    "critical",
			LatencyMS: lat,
			ErrorCode: "esl_disconnected",
			Detail:    err.Error(),
		}
	}
	_ = conn.Close()
	return api.DiagProbe{
		Name:      "esl",
		Status:    "ok",
		LatencyMS: lat,
		Detail:    "freeswitch esl reachable: " + addr,
	}
}

func probeORT(deps diagProbeDeps) api.DiagProbe {
	t0 := time.Now()
	if deps.InferPool != nil && deps.InferPool.UsingNativeORT() {
		return api.DiagProbe{
			Name:      "ort",
			Status:    "ok",
			LatencyMS: time.Since(t0).Milliseconds(),
			Detail:    "native libonnxruntime online",
		}
	}
	return api.DiagProbe{
		Name:      "ort",
		Status:    "warn",
		LatencyMS: time.Since(t0).Milliseconds(),
		ErrorCode: "ort_degraded",
		Detail:    "native libonnxruntime degraded or uninitialized",
	}
}

func probeDisk(deps diagProbeDeps) api.DiagProbe {
	t0 := time.Now()
	dir := strings.TrimSpace(deps.AudioDir)
	if dir != "" {
		f, err := os.CreateTemp(dir, ".tone-diag-*")
		if err != nil {
			return api.DiagProbe{
				Name:      "disk",
				Status:    "critical",
				LatencyMS: time.Since(t0).Milliseconds(),
				ErrorCode: "disk_write_failed",
				Detail:    err.Error(),
			}
		}
		tmpName := f.Name()
		_, wErr := f.WriteString("ok")
		cErr := f.Close()
		rmErr := os.Remove(tmpName)
		if wErr != nil || cErr != nil || rmErr != nil {
			firstErr := wErr
			if firstErr == nil {
				firstErr = cErr
			}
			if firstErr == nil {
				firstErr = rmErr
			}
			return api.DiagProbe{
				Name:      "disk",
				Status:    "critical",
				LatencyMS: time.Since(t0).Milliseconds(),
				ErrorCode: "disk_write_failed",
				Detail:    firstErr.Error(),
			}
		}
	}

	statPath := dir
	if statPath == "" {
		statPath = "."
	}
	statFn := deps.DiskStatFn
	if statFn == nil {
		statFn = statfsDiskSpace
	}
	freeB, totalB, err := statFn(statPath)
	lat := time.Since(t0).Milliseconds()
	if err != nil || totalB == 0 {
		msg := "disk stat unavailable"
		if err != nil {
			msg = err.Error()
		}
		if dir != "" {
			return api.DiagProbe{
				Name:      "disk",
				Status:    "critical",
				LatencyMS: lat,
				ErrorCode: "disk_stat_failed",
				Detail:    msg,
			}
		}
		return api.DiagProbe{
			Name:      "disk",
			Status:    "warn",
			LatencyMS: lat,
			ErrorCode: "disk_stat_unavailable",
			Detail:    msg,
		}
	}
	freePct := float64(freeB) * 100.0 / float64(totalB)
	detail := fmt.Sprintf("free=%.1f%% (%d/%d bytes)", freePct, freeB, totalB)
	if freePct < 5.0 {
		return api.DiagProbe{
			Name:      "disk",
			Status:    "critical",
			LatencyMS: lat,
			ErrorCode: "disk_space_critical",
			Detail:    detail,
		}
	}
	if freePct < 10.0 {
		return api.DiagProbe{
			Name:      "disk",
			Status:    "warn",
			LatencyMS: lat,
			ErrorCode: "disk_space_warn",
			Detail:    detail,
		}
	}
	return api.DiagProbe{
		Name:      "disk",
		Status:    "ok",
		LatencyMS: lat,
		Detail:    detail,
	}
}

func probeOutbox(ctx context.Context, deps diagProbeDeps) api.DiagProbe {
	t0 := time.Now()
	if deps.PGStore == nil {
		return api.DiagProbe{
			Name:      "outbox",
			Status:    "warn",
			LatencyMS: time.Since(t0).Milliseconds(),
			ErrorCode: "outbox_unconfigured",
			Detail:    "database not configured",
		}
	}
	tid := strings.TrimSpace(deps.TenantID)
	if tid == "" {
		tid = tenant.LocalID
	}
	stats, err := deps.PGStore.GetDiagOutboxStats(ctx, tid)
	lat := time.Since(t0).Milliseconds()
	if err != nil {
		return api.DiagProbe{
			Name:      "outbox",
			Status:    "critical",
			LatencyMS: lat,
			ErrorCode: "outbox_query_failed",
			Detail:    err.Error(),
		}
	}
	detail := fmt.Sprintf("pending=%d leased=%d failed=%d sent=%d", stats.Pending, stats.Leased, stats.Failed, stats.Sent)
	if stats.Failed > 20 || stats.Pending > 500 {
		return api.DiagProbe{
			Name:      "outbox",
			Status:    "critical",
			LatencyMS: lat,
			ErrorCode: "outbox_backlog_critical",
			Detail:    detail,
		}
	}
	if stats.Failed > 0 || stats.Pending > 100 {
		return api.DiagProbe{
			Name:      "outbox",
			Status:    "warn",
			LatencyMS: lat,
			ErrorCode: "outbox_backlog_warn",
			Detail:    detail,
		}
	}
	return api.DiagProbe{
		Name:      "outbox",
		Status:    "ok",
		LatencyMS: lat,
		Detail:    detail,
	}
}

func hasDiagGroup(groups []outbox.GroupInfo, groupID, groupName string) bool {
	for _, g := range groups {
		if groupID != "" && strings.TrimSpace(g.ID) == groupID {
			return true
		}
		if groupName != "" && strings.TrimSpace(g.Name) == groupName {
			return true
		}
	}
	return false
}

func probeDSBot(ctx context.Context, deps diagProbeDeps) api.DiagProbe {
	t0 := time.Now()
	targetID := strings.TrimSpace(deps.DiagGroupID)
	if targetID == "" {
		targetID = "grp_sys_diag"
	}
	targetName := strings.TrimSpace(deps.DiagGroupName)
	if targetName == "" {
		targetName = "系统自检与故障运维群"
	}
	tid := strings.TrimSpace(deps.TenantID)
	if tid == "" {
		tid = tenant.LocalID
	}

	if deps.Edition == string(tenant.ModeCloud) {
		if deps.BotClient == nil {
			return api.DiagProbe{
				Name:      "dsbot",
				Status:    "ok",
				LatencyMS: time.Since(t0).Milliseconds(),
				Detail:    "cloud sandbox ds-bot scoped per tenant",
			}
		}
		groups, err := deps.BotClient.ListGroups(ctx)
		lat := time.Since(t0).Milliseconds()
		if err != nil {
			return api.DiagProbe{
				Name:      "dsbot",
				Status:    "warn",
				LatencyMS: lat,
				ErrorCode: "dsbot_unreachable",
				Detail:    err.Error(),
			}
		}
		if hasDiagGroup(groups, targetID, targetName) {
			return api.DiagProbe{
				Name:      "dsbot",
				Status:    "ok",
				LatencyMS: lat,
				Detail:    "grp_sys_diag ready",
			}
		}
		if deps.EnsureDiagGroup != nil {
			_, _ = deps.EnsureDiagGroup(ctx, tid)
		}
		return api.DiagProbe{
			Name:      "dsbot",
			Status:    "warn",
			LatencyMS: lat,
			ErrorCode: "dsbot_group_missing",
			Detail:    "grp_sys_diag missing; auto-provision triggered",
		}
	}

	if deps.BotClient == nil {
		if strings.TrimSpace(deps.DSBotInitErr) != "" {
			return api.DiagProbe{
				Name:      "dsbot",
				Status:    "critical",
				LatencyMS: time.Since(t0).Milliseconds(),
				ErrorCode: "dsbot_unreachable",
				Detail:    deps.DSBotInitErr,
			}
		}
		if strings.TrimSpace(deps.DSBotURL) != "" || strings.TrimSpace(deps.DSBotToken) != "" {
			return api.DiagProbe{
				Name:      "dsbot",
				Status:    "critical",
				LatencyMS: time.Since(t0).Milliseconds(),
				ErrorCode: "dsbot_unconfigured",
				Detail:    "ds-bot token or endpoint invalid",
			}
		}
		return api.DiagProbe{
			Name:      "dsbot",
			Status:    "warn",
			LatencyMS: time.Since(t0).Milliseconds(),
			ErrorCode: "dsbot_unconfigured",
			Detail:    "DSBOT_TOKEN not configured",
		}
	}

	groups, err := deps.BotClient.ListGroups(ctx)
	lat := time.Since(t0).Milliseconds()
	if err != nil {
		return api.DiagProbe{
			Name:      "dsbot",
			Status:    "critical",
			LatencyMS: lat,
			ErrorCode: "dsbot_unreachable",
			Detail:    err.Error(),
		}
	}
	if hasDiagGroup(groups, targetID, targetName) {
		return api.DiagProbe{
			Name:      "dsbot",
			Status:    "ok",
			LatencyMS: lat,
			Detail:    "grp_sys_diag ready",
		}
	}
	if deps.EnsureDiagGroup != nil {
		_, _ = deps.EnsureDiagGroup(ctx, tid)
	}
	return api.DiagProbe{
		Name:      "dsbot",
		Status:    "warn",
		LatencyMS: lat,
		ErrorCode: "dsbot_group_missing",
		Detail:    "grp_sys_diag missing in ds-bot; auto-provision triggered",
	}
}

func probeCloudGW(ctx context.Context, deps diagProbeDeps) api.DiagProbe {
	t0 := time.Now()
	if deps.Edition == string(tenant.ModeCloud) {
		var totalReq, totalErr int64
		if ps, ok := deps.LLM.(*llm.PlatformSource); ok && ps != nil {
			r, e := ps.Stats()
			totalReq += r
			totalErr += e
		}
		if deps.VoicePool != nil {
			r, e := deps.VoicePool.Stats()
			totalReq += r
			totalErr += e
		}
		if deps.VoiceDispatch != nil {
			r, e := deps.VoiceDispatch.Stats()
			totalReq += r
			totalErr += e
		}

		gw := strings.TrimRight(strings.TrimSpace(deps.PlatformGateway), "/")
		if gw == "" {
			return api.DiagProbe{
				Name:      "cloud_gw",
				Status:    "warn",
				LatencyMS: time.Since(t0).Milliseconds(),
				ErrorCode: "cloud_gw_unconfigured",
				Detail:    "PLATFORM_GATEWAY_URL not configured",
			}
		}
		hc := deps.HTTPClient
		if hc == nil {
			hc = &http.Client{Timeout: 2 * time.Second}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, gw, nil)
		if err != nil {
			return api.DiagProbe{
				Name:      "cloud_gw",
				Status:    "critical",
				LatencyMS: time.Since(t0).Milliseconds(),
				ErrorCode: "cloud_gw_unreachable",
				Detail:    err.Error(),
			}
		}
		resp, err := hc.Do(req)
		lat := time.Since(t0).Milliseconds()
		if err != nil {
			return api.DiagProbe{
				Name:      "cloud_gw",
				Status:    "critical",
				LatencyMS: lat,
				ErrorCode: "cloud_gw_unreachable",
				Detail:    err.Error(),
			}
		}
		_ = resp.Body.Close()
		if resp.StatusCode >= 500 {
			return api.DiagProbe{
				Name:      "cloud_gw",
				Status:    "critical",
				LatencyMS: lat,
				ErrorCode: "cloud_gw_5xx",
				Detail:    fmt.Sprintf("http=%d", resp.StatusCode),
			}
		}
		if totalReq >= 5 {
			errRate := float64(totalErr) / float64(totalReq)
			detail := fmt.Sprintf("requests=%d errors=%d err_rate=%.1f%%", totalReq, totalErr, errRate*100.0)
			if errRate > 0.20 {
				return api.DiagProbe{
					Name:      "cloud_gw",
					Status:    "critical",
					LatencyMS: lat,
					ErrorCode: "cloud_gw_high_error_rate",
					Detail:    detail,
				}
			}
			if errRate > 0.05 {
				return api.DiagProbe{
					Name:      "cloud_gw",
					Status:    "warn",
					LatencyMS: lat,
					ErrorCode: "cloud_gw_warn_error_rate",
					Detail:    detail,
				}
			}
		}
		return api.DiagProbe{
			Name:      "cloud_gw",
			Status:    "ok",
			LatencyMS: lat,
			Detail:    fmt.Sprintf("gateway reachable; requests=%d errors=%d", totalReq, totalErr),
		}
	}

	if deps.LLM == nil {
		if strings.TrimSpace(deps.DSHHome) != "" {
			return api.DiagProbe{
				Name:      "cloud_gw",
				Status:    "warn",
				LatencyMS: time.Since(t0).Milliseconds(),
				ErrorCode: "llm_dsh_unready",
				Detail:    "DSH_HOME configured but model source uninitialized",
			}
		}
		return api.DiagProbe{
			Name:      "cloud_gw",
			Status:    "warn",
			LatencyMS: time.Since(t0).Milliseconds(),
			ErrorCode: "llm_unconfigured",
			Detail:    "DSH_HOME not configured",
		}
	}
	routes, err := deps.LLM.Routes(ctx)
	lat := time.Since(t0).Milliseconds()
	if err != nil {
		return api.DiagProbe{
			Name:      "cloud_gw",
			Status:    "critical",
			LatencyMS: lat,
			ErrorCode: "llm_routes_error",
			Detail:    err.Error(),
		}
	}
	if len(routes) == 0 {
		return api.DiagProbe{
			Name:      "cloud_gw",
			Status:    "warn",
			LatencyMS: lat,
			ErrorCode: "llm_no_routes",
			Detail:    "no active DSH/Strata model routes",
		}
	}
	return api.DiagProbe{
		Name:      "cloud_gw",
		Status:    "ok",
		LatencyMS: lat,
		Detail:    fmt.Sprintf("routes=%d primary=%s/%s", len(routes), routes[0].Provider, routes[0].Model),
	}
}

func runDiagCLI(args []string, stdout io.Writer, overrideDeps *diagProbeDeps) error {
	fs := flag.NewFlagSet("diag", flag.ContinueOnError)
	fs.SetOutput(stdout)
	asJSON := fs.Bool("json", false, "output structured JSON report")
	dsn := fs.String("dsn", os.Getenv("DATABASE_URL"), "PostgreSQL DSN")
	redisAddr := fs.String("redis", os.Getenv("REDIS_ADDR"), "Redis host:port")
	audioDir := fs.String("audio-dir", os.Getenv("TONE_AUDIO_DIR"), "recordings directory")
	dshHome := fs.String("dsh-home", os.Getenv("DSH_HOME"), "DSH_HOME directory")
	dsbotURL := fs.String("dsbot-url", os.Getenv("DSBOT_URL"), "ds-bot base URL")
	dsbotToken := fs.String("dsbot-token", os.Getenv("DSBOT_TOKEN"), "ds-bot bearer token")
	eslAddr := fs.String("esl-addr", os.Getenv("TONE_ESL_ADDR"), "FreeSWITCH ESL host:port")
	ortLib := fs.String("ort-lib", firstNonEmptyEnv(os.Getenv, "TONE_ORT_LIB", "TONE_ORT_LIB_PATH"), "libonnxruntime path")
	timeout := fs.Duration("timeout", 5*time.Second, "per-run probe timeout")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *timeout <= 0 {
		*timeout = 5 * time.Second
	}

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()

	var deps diagProbeDeps
	if overrideDeps != nil {
		deps = *overrideDeps
	} else {
		ed := strings.ToLower(strings.TrimSpace(os.Getenv("EDITION")))
		if ed == "" {
			ed = strings.ToLower(strings.TrimSpace(defaultEdition))
		}
		if ed == "" {
			ed = string(tenant.ModeOnPrem)
		}
		deps = diagProbeDeps{
			Edition:         ed,
			TenantID:        tenant.LocalID,
			DatabaseURL:     strings.TrimSpace(*dsn),
			RedisAddr:       strings.TrimSpace(*redisAddr),
			AudioDir:        strings.TrimSpace(*audioDir),
			DSHHome:         strings.TrimSpace(*dshHome),
			DSBotURL:        strings.TrimSpace(*dsbotURL),
			DSBotToken:      strings.TrimSpace(*dsbotToken),
			ESLAddr:         strings.TrimSpace(*eslAddr),
			PlatformGateway: firstNonEmptyEnv(os.Getenv, "PLATFORM_GATEWAY_URL", "TONE_PLATFORM_GATEWAY_URL"),
		}
		if deps.Edition == string(tenant.ModeCloud) {
			if opsTID := strings.TrimSpace(os.Getenv("TONE_OPS_TENANT_ID")); opsTID != "" && opsTID != "local" {
				deps.TenantID = opsTID
			} else {
				deps.TenantID = "ops"
			}
		}
		if deps.DatabaseURL != "" {
			pg, err := store.Open(ctx, deps.DatabaseURL)
			if err != nil {
				deps.DatabaseErr = err.Error()
			} else {
				deps.PGStore = pg
				defer pg.Close()
			}
		}
		if strings.TrimSpace(*ortLib) != "" {
			pool, pErr := seal.NewInferencePool(seal.PoolConfig{ORTLibPath: strings.TrimSpace(*ortLib)})
			if pErr == nil {
				deps.InferPool = pool
				defer pool.Close()
			}
		}
		if deps.Edition == string(tenant.ModeOnPrem) && deps.DSHHome != "" {
			if info, statErr := os.Stat(deps.DSHHome); statErr == nil && info.IsDir() {
				src, lErr := llm.NewDSHSource(deps.DSHHome)
				if lErr == nil {
					deps.LLM = src
					defer func() { _ = src.Close() }()
				}
			}
		} else if deps.Edition == string(tenant.ModeCloud) && deps.PlatformGateway != "" {
			src, lErr := llm.NewPlatformSource(llm.PlatformConfig{GatewayURL: deps.PlatformGateway})
			if lErr == nil {
				deps.LLM = src
				defer func() { _ = src.Close() }()
			}
		}
		if deps.DSBotToken != "" {
			cli, bErr := outbox.NewDSBotClient(outbox.DSBotConfig{
				BaseURL: deps.DSBotURL,
				DSHHome: deps.DSHHome,
				Token:   deps.DSBotToken,
			})
			if bErr != nil {
				deps.DSBotInitErr = bErr.Error()
			} else {
				deps.BotClient = cli
			}
		}
	}

	res := runServerDiag(ctx, deps, nil)
	hasCritical := false
	overall := "ok"
	for _, p := range res.Probes {
		if p.Status == "critical" {
			hasCritical = true
			overall = "critical"
		} else if p.Status == "warn" && overall == "ok" {
			overall = "warn"
		}
	}

	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(map[string]any{
			"checked_at": res.CheckedAt.UTC().Format(time.RFC3339),
			"status":     overall,
			"probes":     res.Probes,
		}); err != nil {
			return err
		}
	} else {
		_, _ = fmt.Fprintf(stdout, "Tone Self-Diagnostics (%s) status=%s\n", res.CheckedAt.UTC().Format(time.RFC3339), overall)
		tw := tabwriter.NewWriter(stdout, 2, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "PROBE\tSTATUS\tLATENCY_MS\tERROR_CODE\tDETAIL")
		for _, p := range res.Probes {
			_, _ = fmt.Fprintf(tw, "%s\t%s\t%d\t%s\t%s\n", p.Name, p.Status, p.LatencyMS, p.ErrorCode, p.Detail)
		}
		_ = tw.Flush()
	}

	if hasCritical {
		return errors.New("diagnostics reported critical probe failure")
	}
	return nil
}
