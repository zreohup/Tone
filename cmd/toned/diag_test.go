package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tone/internal/api"
	"tone/internal/audio"
	"tone/internal/llm"
	"tone/internal/outbox"
	"tone/internal/speech"
	"tone/internal/tenant"
)

type stubLLMSource struct {
	routes []llm.RouteMeta
	err    error
}

func (s *stubLLMSource) Stream(_ context.Context, _ llm.TurnReq, _ func(string) error) (llm.TurnResult, error) {
	return llm.TurnResult{}, nil
}

func (s *stubLLMSource) Routes(_ context.Context) ([]llm.RouteMeta, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.routes, nil
}

func (s *stubLLMSource) Close() error {
	return s.err
}

func TestMergeDynamicGuardRulesPreservesBaseRules(t *testing.T) {
	base := speech.NewGuardEngine(nil)
	if err := base.Reload([]speech.GuardRule{
		{
			ID:       "base_redline",
			Code:     "base_transfer",
			Phrases:  []string{"人工客服", "投诉工信部"},
			Action:   "flush_transfer",
			Priority: 50,
			Enabled:  true,
		},
	}); err != nil {
		t.Fatalf("base.Reload: %v", err)
	}

	merged := mergeDynamicGuardRules(base, []string{"违约金", "媒体曝光"})
	if merged == nil {
		t.Fatal("expected non-nil merged GuardEngine")
	}
	if gotRules := merged.Rules(); len(gotRules) != 2 {
		t.Fatalf("expected 2 rules (base + dynamic), got %d: %+v", len(gotRules), gotRules)
	}

	// Base phrase MUST still trigger flush_transfer.
	resBase := merged.EvaluatePartial("call-1", "我要找人工客服处理")
	if !resBase.FlushTransfer || resBase.TopHit == nil || resBase.TopHit.Code != "base_transfer" {
		t.Fatalf("expected base guard rule preserved, got %+v", resBase)
	}

	// Dynamic phrase MUST also trigger flush_transfer.
	resDyn := merged.EvaluatePartial("call-1", "你们这个违约金怎么算")
	if !resDyn.FlushTransfer || resDyn.TopHit == nil || resDyn.TopHit.Code != "dynamic_redline" {
		t.Fatalf("expected dynamic guard rule active, got %+v", resDyn)
	}

	// Empty dynamic phrases still preserves base rules.
	same := mergeDynamicGuardRules(base, nil)
	if len(same.Rules()) != 1 {
		t.Fatalf("expected base rules preserved when dynamic phrases empty, got %+v", same.Rules())
	}
	if !same.EvaluatePartial("call-2", "投诉工信部").FlushTransfer {
		t.Fatal("expected base rule active when dynamic phrases empty")
	}
}

func TestEnqueuePacerFrameBackpressureAndBargeIn(t *testing.T) {
	// 1. Backpressure waits without dropping frames.
	pacer := audio.NewPacer(audio.PacerConfig{
		RingCapacity: 4,
		Interval:     20 * time.Millisecond,
		MaxPipeMS:    40, // 2 frames max in pipe
		Backpressure: true,
	})
	frame := make([]byte, audio.FrameSamples20ms*2)
	for i := 0; i < 2; i++ {
		if err := pacer.EnqueueTagged(frame, "run1", "turn1", "c0", 20); err != nil {
			t.Fatalf("initial enqueue %d: %v", i, err)
		}
	}
	if err := pacer.EnqueueTagged(frame, "run1", "turn1", "c2", 20); !errors.Is(err, audio.ErrPacerBackpressure) {
		t.Fatalf("expected ErrPacerBackpressure, got %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var emitted atomic.Int32
	go func() {
		_ = pacer.Run(ctx, func(_ []byte, _ uint64, _ uint64) error {
			emitted.Add(1)
			return nil
		})
	}()

	if err := enqueuePacerFrame(ctx, pacer, frame, "run1", "turn1", "c3", 20, nil); err != nil {
		t.Fatalf("enqueuePacerFrame failed under backpressure: %v", err)
	}
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && emitted.Load() < 3 {
		time.Sleep(10 * time.Millisecond)
	}
	if emitted.Load() < 3 || pacer.Dropped() != 0 {
		t.Fatalf("expected 3 emitted frames and 0 drops, got emitted=%d dropped=%d", emitted.Load(), pacer.Dropped())
	}
	cancel()

	// 2. Barge-in (ResetHardReceipt / Epoch increment) aborts stale frame cleanly without re-queuing.
	p2 := audio.NewPacer(audio.PacerConfig{
		RingCapacity: 2,
		Interval:     20 * time.Millisecond,
		MaxPipeMS:    20, // 1 frame max
		Backpressure: true,
	})
	if err := p2.EnqueueTagged(frame, "r1", "t1", "c1", 20); err != nil {
		t.Fatalf("p2 enqueue: %v", err)
	}
	doneCh := make(chan error, 1)
	go func() {
		doneCh <- enqueuePacerFrame(context.Background(), p2, frame, "r1", "t1", "stale", 20, nil)
	}()
	time.Sleep(15 * time.Millisecond)
	p2.ResetHardReceipt()
	select {
	case err := <-doneCh:
		if err != nil {
			t.Fatalf("expected nil on barge-in epoch change, got %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("enqueuePacerFrame did not abort on barge-in epoch change")
	}
	if p2.Queued() != 0 {
		t.Fatalf("expected stale frame not queued after barge-in, queued=%d", p2.Queued())
	}

	// 3. Context cancellation exits cleanly.
	p3 := audio.NewPacer(audio.PacerConfig{
		RingCapacity: 2,
		Interval:     20 * time.Millisecond,
		MaxPipeMS:    20,
		Backpressure: true,
	})
	_ = p3.EnqueueTagged(frame, "r1", "t1", "c1", 20)
	cCtx, cCancel := context.WithTimeout(context.Background(), 35*time.Millisecond)
	defer cCancel()
	if err := enqueuePacerFrame(cCtx, p3, frame, "r1", "t1", "c2", 20, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded on ctx cancel, got %v", err)
	}
}

func TestServerEightProbesAndCLIDiag(t *testing.T) {
	// Fake Redis PING server
	redisLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen redis: %v", err)
	}
	defer func() { _ = redisLn.Close() }()
	go func() {
		for {
			c, aErr := redisLn.Accept()
			if aErr != nil {
				return
			}
			go func(conn net.Conn) {
				defer func() { _ = conn.Close() }()
				br := bufio.NewReader(conn)
				for {
					line, rErr := br.ReadString('\n')
					if rErr != nil {
						return
					}
					if strings.HasPrefix(line, "*") {
						// Drain RESP array args; reply +PONG on PING.
						if strings.TrimSpace(line) == "*1" {
							_, _ = br.ReadString('\n')
							_, _ = br.ReadString('\n')
							_, _ = conn.Write([]byte("+PONG\r\n"))
						}
					}
				}
			}(c)
		}
	}()

	// Fake ESL TCP listener
	eslLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen esl: %v", err)
	}
	defer func() { _ = eslLn.Close() }()
	go func() {
		for {
			c, aErr := eslLn.Accept()
			if aErr != nil {
				return
			}
			_ = c.Close()
		}
	}()

	// Fake ds-bot server with grp_sys_diag present
	botSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && r.URL.Path == "/v1/groups" {
			_, _ = w.Write([]byte(`{"groups":[{"id":"grp-real-1","name":"系统自检与故障运维群"}]}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer botSrv.Close()

	botCli, err := outbox.NewDSBotClient(outbox.DSBotConfig{
		BaseURL: botSrv.URL,
		Token:   "dsb_live_12345678_secretvalue",
	})
	if err != nil {
		t.Fatalf("NewDSBotClient: %v", err)
	}

	audioDir := t.TempDir()
	_, logRing := NewLoggerWithRing(&bytes.Buffer{}, slog.LevelWarn)

	deps := diagProbeDeps{
		Edition:    string(tenant.ModeOnPrem),
		TenantID:   tenant.LocalID,
		RedisAddr:  redisLn.Addr().String(),
		ESLAddr:    eslLn.Addr().String(),
		AudioDir:   audioDir,
		BotClient:  botCli,
		LLM:        &stubLLMSource{routes: []llm.RouteMeta{{Provider: "strata", Model: "Qwen4-35B-A3B"}}},
		DiskStatFn: func(_ string) (uint64, uint64, error) { return 800, 1000, nil },
	}

	res := runServerDiag(context.Background(), deps, logRing)
	if len(res.Probes) != 8 {
		t.Fatalf("expected 8 server probes, got %d", len(res.Probes))
	}
	byName := make(map[string]api.DiagProbe, len(res.Probes))
	for _, p := range res.Probes {
		byName[p.Name] = p
	}
	for _, wantName := range []string{"pg", "redis", "esl", "ort", "disk", "outbox", "dsbot", "cloud_gw"} {
		if _, ok := byName[wantName]; !ok {
			t.Fatalf("missing probe %q", wantName)
		}
	}
	if byName["redis"].Status != "ok" || byName["esl"].Status != "ok" || byName["disk"].Status != "ok" || byName["dsbot"].Status != "ok" || byName["cloud_gw"].Status != "ok" {
		t.Fatalf("unexpected probe statuses: %+v", byName)
	}
	if byName["ort"].Status != "warn" {
		t.Fatalf("expected ort degraded warn when InferPool nil, got %+v", byName["ort"])
	}

	// Disk <5% free -> critical
	lowDiskDeps := deps
	lowDiskDeps.DiskStatFn = func(_ string) (uint64, uint64, error) { return 3, 100, nil }
	if p := probeDisk(lowDiskDeps); p.Status != "critical" || p.ErrorCode != "disk_space_critical" {
		t.Fatalf("expected critical on <5%% disk, got %+v", p)
	}

	// Disk write failure -> critical
	badDiskDeps := deps
	badDiskDeps.AudioDir = filepath.Join(audioDir, "nonexistent-dir")
	if p := probeDisk(badDiskDeps); p.Status != "critical" || p.ErrorCode != "disk_write_failed" {
		t.Fatalf("expected critical on disk write failure, got %+v", p)
	}

	// Cloud edition probes: cloud_gw high error rate -> critical, dsbot not critical when loopback unconfigured
	gwSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer gwSrv.Close()

	vp := api.NewVoicePool(nil)
	for i := 0; i < 6; i++ {
		vp.RecordRequest(false)
	}
	cloudDeps := diagProbeDeps{
		Edition:         string(tenant.ModeCloud),
		TenantID:        "ops",
		PlatformGateway: gwSrv.URL,
		VoicePool:       vp,
	}
	if p := probeDSBot(context.Background(), cloudDeps); p.Status == "critical" {
		t.Fatalf("cloud dsbot must not treat unconfigured loopback as critical, got %+v", p)
	}
	if p := probeCloudGW(context.Background(), cloudDeps); p.Status != "critical" || p.ErrorCode != "cloud_gw_high_error_rate" {
		t.Fatalf("expected cloud_gw_high_error_rate critical, got %+v", p)
	}

	// CLI --json output and exit error on critical probe
	var okOut bytes.Buffer
	if err := runDiagCLI([]string{"--json"}, &okOut, &deps); err != nil {
		t.Fatalf("expected nil error when no probe critical, got %v\nout=%s", err, okOut.String())
	}
	var parsedCLI struct {
		Status string          `json:"status"`
		Probes []api.DiagProbe `json:"probes"`
	}
	if err := json.Unmarshal(okOut.Bytes(), &parsedCLI); err != nil {
		t.Fatalf("invalid CLI JSON output: %v\nraw=%s", err, okOut.String())
	}
	if len(parsedCLI.Probes) != 8 {
		t.Fatalf("CLI JSON expected 8 probes, got %d", len(parsedCLI.Probes))
	}

	var critOut bytes.Buffer
	err = runDiagCLI([]string{"--json"}, &critOut, &badDiskDeps)
	if err == nil {
		t.Fatal("expected non-nil error from CLI when disk probe is critical")
	}
	if err := json.Unmarshal(critOut.Bytes(), &parsedCLI); err != nil || parsedCLI.Status != "critical" {
		t.Fatalf("expected critical CLI JSON report, err=%v parsed=%+v", err, parsedCLI)
	}
}

func TestEnsureSysDiagGroupIdempotentStartupAndPatrol(t *testing.T) {
	var (
		mu          sync.Mutex
		bots        []outbox.BotInfo
		groups      []outbox.GroupInfo
		createBots  int
		createGrps  int
	)
	botSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()

		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/bots":
			_ = json.NewEncoder(w).Encode(map[string]any{"bots": bots})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/bots":
			createBots++
			var req outbox.CreateBotRequest
			_ = json.Unmarshal(raw, &req)
			b := outbox.BotInfo{
				ID:   "bot-" + string(rune('0'+createBots)),
				Name: req.Name,
				Role: req.Role,
			}
			bots = append(bots, b)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(b)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/groups":
			_ = json.NewEncoder(w).Encode(map[string]any{"groups": groups})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/groups":
			createGrps++
			var req outbox.CreateGroupRequest
			_ = json.Unmarshal(raw, &req)
			if len(req.Members) < 2 {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"A group chat needs at least two Bots"}`))
				return
			}
			g := outbox.GroupInfo{
				ID:      "grp-real-" + string(rune('0'+createGrps)),
				Name:    req.Name,
				AdminID: req.Admin,
			}
			groups = append(groups, g)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(g)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer botSrv.Close()

	cfg := Config{
		Edition:       string(tenant.ModeOnPrem),
		Role:          "daemon",
		PortalAddr:    ":0",
		OpsAddr:       "127.0.0.1:0",
		ProxyAddr:     ":0",
		MCPListenAddr: ":0",
		TenantHeader:  "X-Tenant-ID",
		PackDir:       filepath.Join("..", "..", "packs", "default"),
		DSBotURL:      botSrv.URL,
		DSBotToken:    "dsb_live_12345678_secretvalue",
		AudioDir:      t.TempDir(),
	}
	logger, _ := NewLoggerWithRing(&bytes.Buffer{}, slog.LevelInfo)
	rt, err := Assemble(context.Background(), cfg, logger, Dependencies{
		Store:        &memRuntimeStore{},
		SkipAutoSeed: true,
	})
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	defer func() { _ = rt.Close() }()

	// First call creates specialist bot + companion bot + grp_sys_diag.
	gid1, err := rt.Portal.EnsureSysDiagGroup(context.Background(), tenant.LocalID)
	if err != nil || gid1 == "" {
		t.Fatalf("first EnsureSysDiagGroup failed: gid=%q err=%v", gid1, err)
	}
	// Second call is 100% idempotent (returns cached/existing ID, zero duplicate creates).
	gid2, err := rt.Portal.EnsureSysDiagGroup(context.Background(), tenant.LocalID)
	if err != nil || gid2 != gid1 {
		t.Fatalf("second EnsureSysDiagGroup mismatch: %q vs %q err=%v", gid2, gid1, err)
	}

	mu.Lock()
	cBots, cGrps := createBots, createGrps
	mu.Unlock()
	if cBots != 2 || cGrps != 1 {
		t.Fatalf("expected 2 bots (specialist+companion) and 1 group created across restarts, got bots=%d groups=%d", cBots, cGrps)
	}

	// Also verify dsbot probe sees grp_sys_diag ready now.
	if p := probeDSBot(context.Background(), rt.DiagDeps); p.Status != "ok" {
		t.Fatalf("expected dsbot probe ok after EnsureSysDiagGroup, got %+v", p)
	}
}
