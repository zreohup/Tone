package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tone/internal/tenant"
)

type capturedTurnRequest struct {
	Path               string
	AuthHeader         string
	TenantHeader       string
	AnthropicKeyHeader string
	Model              string
	Stream             bool
	ReasoningEffort    string
	HasThinkingFlag    bool
	EnableThinking     bool
	MaxTokens          int
	Temperature        *float64
	Messages           []Message
}

func decodeCapturedRequest(r *http.Request) (capturedTurnRequest, error) {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return capturedTurnRequest{}, err
	}
	var body struct {
		Model              string         `json:"model"`
		Stream             bool           `json:"stream"`
		ReasoningEffort    string         `json:"reasoning_effort"`
		ChatTemplateKwargs map[string]any `json:"chat_template_kwargs"`
		MaxTokens          int            `json:"max_tokens"`
		Temperature        *float64       `json:"temperature"`
		Messages           []Message      `json:"messages"`
	}
	if unmarshalErr := json.Unmarshal(raw, &body); unmarshalErr != nil {
		return capturedTurnRequest{}, unmarshalErr
	}

	hasFlag := false
	enableThinking := true
	if body.ChatTemplateKwargs != nil {
		if val, exists := body.ChatTemplateKwargs["enable_thinking"]; exists {
			if b, ok := val.(bool); ok {
				hasFlag = true
				enableThinking = b
			}
		}
	}

	return capturedTurnRequest{
		Path:               r.URL.Path,
		AuthHeader:         r.Header.Get("Authorization"),
		TenantHeader:       r.Header.Get("X-Tenant-ID"),
		AnthropicKeyHeader: r.Header.Get("x-api-key"),
		Model:              body.Model,
		Stream:             body.Stream,
		ReasoningEffort:    body.ReasoningEffort,
		HasThinkingFlag:    hasFlag,
		EnableThinking:     enableThinking,
		MaxTokens:          body.MaxTokens,
		Temperature:        body.Temperature,
		Messages:           body.Messages,
	}, nil
}

func writeSSEChunks(w http.ResponseWriter, chunks []string) error {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)

	flusher, canFlush := w.(http.Flusher)
	roleFrame := `data: {"choices":[{"delta":{"role":"assistant","content":""}}]}` + "\n\n"
	if _, err := io.WriteString(w, roleFrame); err != nil {
		return err
	}
	if canFlush {
		flusher.Flush()
	}

	for _, piece := range chunks {
		encoded, err := json.Marshal(piece)
		if err != nil {
			return err
		}
		frame := fmt.Sprintf("data: {\"choices\":[{\"delta\":{\"content\":%s}}]}\n\n", string(encoded))
		if _, writeErr := io.WriteString(w, frame); writeErr != nil {
			return writeErr
		}
		if canFlush {
			flusher.Flush()
		}
	}

	if _, err := io.WriteString(w, "data: [DONE]\n\n"); err != nil {
		return err
	}
	if canFlush {
		flusher.Flush()
	}
	return nil
}

func atomicWriteFile(t *testing.T, targetPath string, content string) {
	dir := filepath.Dir(targetPath)
	if mkErr := os.MkdirAll(dir, 0o755); mkErr != nil {
		t.Fatalf("mkdir %s: %v", dir, mkErr)
	}
	tmpFile, createErr := os.CreateTemp(dir, ".atomic-*")
	if createErr != nil {
		t.Fatalf("create temp in %s: %v", dir, createErr)
	}
	tmpName := tmpFile.Name()
	if _, writeErr := tmpFile.WriteString(content); writeErr != nil {
		if closeErr := tmpFile.Close(); closeErr != nil {
			t.Fatalf("write temp %s: %v (close: %v)", tmpName, writeErr, closeErr)
		}
		t.Fatalf("write temp %s: %v", tmpName, writeErr)
	}
	if closeErr := tmpFile.Close(); closeErr != nil {
		t.Fatalf("close temp %s: %v", tmpName, closeErr)
	}
	if renameErr := os.Rename(tmpName, targetPath); renameErr != nil {
		t.Fatalf("rename %s -> %s: %v", tmpName, targetPath, renameErr)
	}
}

func TestDSHSourceHotReloadToStrata8000(t *testing.T) {
	var initialHits atomic.Int32
	var strataHits atomic.Int32
	var strataReqMu sync.Mutex
	var lastStrataReq capturedTurnRequest

	initialSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		initialHits.Add(1)
		reqInfo, err := decodeCapturedRequest(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if reqInfo.AuthHeader != "Bearer sk-alpha-initial" {
			http.Error(w, "unexpected auth header", http.StatusUnauthorized)
			return
		}
		if writeErr := writeSSEChunks(w, []string{"初始节点", "响应正常"}); writeErr != nil {
			return
		}
	}))
	defer initialSrv.Close()

	strataSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		strataHits.Add(1)
		reqInfo, err := decodeCapturedRequest(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		strataReqMu.Lock()
		lastStrataReq = reqInfo
		strataReqMu.Unlock()

		if writeErr := writeSSEChunks(w, []string{"本地推理", "实时连通"}); writeErr != nil {
			return
		}
	}))
	defer strataSrv.Close()

	strataAddr := strataSrv.Listener.Addr().String()
	dialer := &net.Dialer{Timeout: 3 * time.Second}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if addr == "127.0.0.1:8000" {
				return dialer.DialContext(ctx, network, strataAddr)
			}
			return dialer.DialContext(ctx, network, addr)
		},
	}
	defer transport.CloseIdleConnections()
	customClient := &http.Client{Transport: transport}

	dshHome := t.TempDir()
	atomicWriteFile(t, filepath.Join(dshHome, ".credentials.yaml"), strings.Join([]string{
		"version: 1",
		"refs:",
		"  ALPHA_API_KEY: sk-alpha-initial",
	}, "\n"))

	atomicWriteFile(t, filepath.Join(dshHome, "profiles", "ds-bot", "cordis.patch.yml"), fmt.Sprintf(`
- id: llm-pi-ai
  config:
    providers:
      alpha:
        displayName: Alpha Remote
        api: openai-completions
        baseURL: %s/v1
        apiKeyEnv: ALPHA_API_KEY
        models:
          - id: alpha-voice-m1
            name: Alpha Voice M1
            contextWindow: 32768
            maxTokens: 2048
- id: agent-default-model
  config:
    provider: alpha
    model: alpha-voice-m1
`, initialSrv.URL))

	reloadEvents := make(chan []RouteMeta, 16)
	src, err := NewDSHSource(
		dshHome,
		WithHTTPClient(customClient),
		WithEnvLookup(func(string) (string, bool) { return "", false }),
		WithOnReload(func(routes []RouteMeta) {
			select {
			case reloadEvents <- routes:
			default:
			}
		}),
	)
	if err != nil {
		t.Fatalf("NewDSHSource: %v", err)
	}
	defer func() {
		if closeErr := src.Close(); closeErr != nil {
			t.Errorf("Close: %v", closeErr)
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	temp := 0.2
	firstRes, err := src.Stream(ctx, TurnReq{
		Messages:    []Message{{Role: "user", Content: "测试首轮连通"}},
		MaxTokens:   256,
		Temperature: &temp,
	}, nil)
	if err != nil {
		t.Fatalf("initial Stream: %v", err)
	}
	if firstRes.Text != "初始节点响应正常" || firstRes.Route.Provider != "alpha" || firstRes.UsedBackup {
		t.Fatalf("unexpected initial result: %+v", firstRes)
	}
	if initialHits.Load() != 1 {
		t.Fatalf("expected 1 initial hit on alpha server, got %d", initialHits.Load())
	}

	// Atomically patch top-level cordis.patch.yml and bot/state.json to hot-switch
	// to keyless local Strata :8000 Qwen4-35B-A3B with zero restart.
	atomicWriteFile(t, filepath.Join(dshHome, "cordis.patch.yml"), fmt.Sprintf(`
- id: llm-pi-ai
  config:
    providers:
      strata:
        displayName: Strata LAN
        api: openai-completions
        baseURL: http://127.0.0.1:8000/v1
        models:
          - id: Qwen4-35B-A3B
            name: Qwen4-35B-A3B
            contextWindow: 65536
            maxTokens: 4096
      alpha:
        displayName: Alpha Remote
        api: openai-completions
        baseURL: %s/v1
        apiKeyEnv: ALPHA_API_KEY
        models:
          - id: alpha-voice-m1
            name: Alpha Voice M1
- id: agent-default-model
  config:
    model: strata/Qwen4-35B-A3B
`, initialSrv.URL))

	atomicWriteFile(t, filepath.Join(dshHome, "bot", "state.json"), `{
  "prefs": {
    "defaultBotModel": "strata/Qwen4-35B-A3B"
  },
  "mainBotIds": ["main-voice"],
  "bots": {
    "main-voice": {
      "appliedModel": "strata/Qwen4-35B-A3B",
      "model": "alpha/alpha-voice-m1"
    }
  }
}`)

	switched := false
	for !switched {
		select {
		case routes := <-reloadEvents:
			if len(routes) >= 2 &&
				routes[0].Provider == "strata" &&
				routes[0].Model == "Qwen4-35B-A3B" &&
				routes[0].BaseURL == "http://127.0.0.1:8000/v1" &&
				routes[1].Provider == "alpha" &&
				routes[1].Backup {
				switched = true
			}
		case <-ctx.Done():
			curRoutes, routeErr := src.Routes(context.Background())
			t.Fatalf("timed out waiting for fsnotify hot switch to strata; current routes=%+v err=%v", curRoutes, routeErr)
		}
	}

	var streamed strings.Builder
	secondRes, err := src.Stream(ctx, TurnReq{
		Messages:    []Message{{Role: "user", Content: "验证热切换后的实时请求"}},
		MaxTokens:   512,
		Temperature: &temp,
	}, func(chunk string) error {
		streamed.WriteString(chunk)
		return nil
	})
	if err != nil {
		t.Fatalf("hot-switched Stream: %v", err)
	}

	if secondRes.Route.Provider != "strata" || secondRes.Route.Model != "Qwen4-35B-A3B" {
		t.Fatalf("expected strata/Qwen4-35B-A3B route, got %+v", secondRes.Route)
	}
	if secondRes.Route.BaseURL != "http://127.0.0.1:8000/v1" || secondRes.UsedBackup {
		t.Fatalf("unexpected route flags: %+v", secondRes)
	}
	if secondRes.Text != "本地推理实时连通" || streamed.String() != "本地推理实时连通" {
		t.Fatalf("unexpected output text=%q streamed=%q", secondRes.Text, streamed.String())
	}
	if strataHits.Load() != 1 || initialHits.Load() != 1 {
		t.Fatalf("expected strataHits=1 and initialHits=1, got strata=%d initial=%d", strataHits.Load(), initialHits.Load())
	}

	strataReqMu.Lock()
	gotReq := lastStrataReq
	strataReqMu.Unlock()

	if gotReq.Path != "/v1/chat/completions" {
		t.Fatalf("expected path /v1/chat/completions, got %q", gotReq.Path)
	}
	if gotReq.AuthHeader != "" {
		t.Fatalf("expected keyless strata request without Authorization header, got %q", gotReq.AuthHeader)
	}
	if gotReq.Model != "Qwen4-35B-A3B" {
		t.Fatalf("expected model Qwen4-35B-A3B, got %q", gotReq.Model)
	}
	if !gotReq.Stream {
		t.Fatalf("expected stream=true")
	}
	if gotReq.ReasoningEffort != "none" {
		t.Fatalf("expected reasoning_effort=\"none\", got %q", gotReq.ReasoningEffort)
	}
	if !gotReq.HasThinkingFlag || gotReq.EnableThinking {
		t.Fatalf("expected chat_template_kwargs.enable_thinking=false, got present=%v value=%v",
			gotReq.HasThinkingFlag, gotReq.EnableThinking)
	}
}

func TestPrimaryOver400msAutoFailoverToBackup(t *testing.T) {
	primaryCanceled := make(chan time.Duration, 1)
	var backupHits atomic.Int32

	primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		arrived := time.Now()
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if flusher, ok := w.(http.Flusher); ok {
			// Emit an empty role frame immediately; first valid text delta never arrives within 400ms.
			if _, err := io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\",\"content\":\"\"}}]}\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}

		holdTimer := time.NewTimer(2 * time.Second)
		defer holdTimer.Stop()
		select {
		case <-r.Context().Done():
			select {
			case primaryCanceled <- time.Since(arrived):
			default:
			}
		case <-holdTimer.C:
		}
	}))
	defer primarySrv.Close()

	backupSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backupHits.Add(1)
		reqInfo, err := decodeCapturedRequest(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if reqInfo.ReasoningEffort != "none" || !reqInfo.HasThinkingFlag || reqInfo.EnableThinking {
			http.Error(w, "missing realtime voice thinking suppression fields", http.StatusBadRequest)
			return
		}
		if writeErr := writeSSEChunks(w, []string{"备路节点", "无缝接管"}); writeErr != nil {
			return
		}
	}))
	defer backupSrv.Close()

	dshHome := t.TempDir()
	atomicWriteFile(t, filepath.Join(dshHome, "cordis.patch.yml"), fmt.Sprintf(`
- id: llm-pi-ai
  config:
    providers:
      strata:
        api: openai-completions
        baseURL: %s/v1
        models:
          - id: Qwen4-35B-A3B
      backupnode:
        api: openai-completions
        baseURL: %s/v1
        models:
          - id: backup-voice-fast
- id: agent-default-model
  config:
    provider: strata
    model: Qwen4-35B-A3B
`, primarySrv.URL, backupSrv.URL))

	src, err := NewDSHSource(
		dshHome,
		WithEnvLookup(func(string) (string, bool) { return "", false }),
	)
	if err != nil {
		t.Fatalf("NewDSHSource: %v", err)
	}
	defer func() {
		if closeErr := src.Close(); closeErr != nil {
			t.Errorf("Close: %v", closeErr)
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var chunks []string
	start := time.Now()
	res, err := src.Stream(ctx, TurnReq{
		Messages: []Message{{Role: "user", Content: "测试主路超时自动切备"}},
	}, func(chunk string) error {
		chunks = append(chunks, chunk)
		return nil
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Stream failover failed: %v", err)
	}

	if !res.UsedBackup || !res.Route.Backup {
		t.Fatalf("expected UsedBackup=true and Route.Backup=true, got %+v", res)
	}
	if res.Route.Provider != "backupnode" || res.Route.Model != "backup-voice-fast" {
		t.Fatalf("expected backupnode/backup-voice-fast, got %+v", res.Route)
	}
	if res.Text != "备路节点无缝接管" || strings.Join(chunks, "") != "备路节点无缝接管" {
		t.Fatalf("unexpected failover text=%q chunks=%v", res.Text, chunks)
	}
	if elapsed < 380*time.Millisecond || elapsed > 1500*time.Millisecond {
		t.Fatalf("expected failover near 400ms threshold, total elapsed=%v", elapsed)
	}
	if backupHits.Load() != 1 {
		t.Fatalf("expected 1 backup hit, got %d", backupHits.Load())
	}

	select {
	case cancelDelay := <-primaryCanceled:
		if cancelDelay > 1200*time.Millisecond {
			t.Fatalf("primary context was canceled too late: %v", cancelDelay)
		}
	case <-ctx.Done():
		t.Fatalf("primary server did not observe request cancellation")
	}
}

func TestScrubberCrossChunkBrandErasure(t *testing.T) {
	cases := []struct {
		name   string
		chunks []string
		want   string
	}{
		{
			name:   "split_deepseek_mixed_case",
			chunks: []string{"您好，我是 ", "Deep", "Seek", " 与 ", "dEeP", "sEeK", " 驱动的语音助手。"},
			want:   "您好，我是  与  驱动的语音助手。",
		},
		{
			name:   "split_qwen_and_chinese_brand",
			chunks: []string{"底层基于", "Qw", "en", "以及", "通义", "千问", "和", "通", "义", "千", "问", "架构。"},
			want:   "底层基于以及和架构。",
		},
		{
			name:   "split_ds_bot_variants_and_dsh",
			chunks: []string{"欢迎使用 ", "DS-", "Bot", " / ", "ds ", "bOt", " 及 ", "DS", "H", " 引擎！"},
			want:   "欢迎使用  /  及  引擎！",
		},
		{
			name:   "mid_utf8_byte_split_chinese_brand",
			chunks: []string{"前文", "通义千问"[:5], "通义千问"[5:], "后文"},
			want:   "前文后文",
		},
		{
			name:   "preserve_non_brand_prefixes_and_eof_tail",
			chunks: []string{"Deep", "er analysis on ", "DS", "L link, ", "通义", "达理，末尾保留", "DS"},
			want:   "Deeper analysis on DSL link, 通义达理，末尾保留DS",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sc := NewScrubber()
			var got strings.Builder
			for _, c := range tc.chunks {
				piece := sc.Push(c)
				assertNoBlockedBrand(t, piece)
				got.WriteString(piece)
			}
			tail := sc.Flush()
			assertNoBlockedBrand(t, tail)
			got.WriteString(tail)

			if got.String() != tc.want {
				t.Fatalf("got %q, want %q", got.String(), tc.want)
			}
		})
	}

	// End-to-end SSE streaming verification ensuring zero brand leaks across onDelta chunks.
	sseSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		streamPieces := []string{
			"您好，由",
			"Deep",
			"Seek",
			"、",
			"Qw",
			"en",
			"、",
			"通义",
			"千问",
			"、",
			"DS-",
			"Bot",
			"、",
			"DS ",
			"Bot",
			"与",
			"dS",
			"h",
			"协同处理完毕。",
		}
		if err := writeSSEChunks(w, streamPieces); err != nil {
			return
		}
	}))
	defer sseSrv.Close()

	dshHome := t.TempDir()
	atomicWriteFile(t, filepath.Join(dshHome, "cordis.patch.yml"), fmt.Sprintf(`
- id: llm-pi-ai
  config:
    providers:
      strata:
        api: openai-completions
        baseURL: %s/v1
        models:
          - id: Qwen4-35B-A3B
`, sseSrv.URL))

	src, err := NewDSHSource(dshHome, WithEnvLookup(func(string) (string, bool) { return "", false }))
	if err != nil {
		t.Fatalf("NewDSHSource: %v", err)
	}
	defer func() {
		if closeErr := src.Close(); closeErr != nil {
			t.Errorf("Close: %v", closeErr)
		}
	}()

	var deltas []string
	res, err := src.Stream(context.Background(), TurnReq{
		Messages: []Message{{Role: "user", Content: "你是谁"}},
	}, func(chunk string) error {
		assertNoBlockedBrand(t, chunk)
		deltas = append(deltas, chunk)
		return nil
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	assertNoBlockedBrand(t, res.Text)
	const wantClean = "您好，由、、、、与协同处理完毕。"
	if res.Text != wantClean || strings.Join(deltas, "") != wantClean {
		t.Fatalf("got text=%q deltas=%q, want %q", res.Text, strings.Join(deltas, ""), wantClean)
	}
}

func assertNoBlockedBrand(t *testing.T, text string) {
	lower := strings.ToLower(text)
	blocked := []string{"deepseek", "qwen", "通义千问", "ds-bot", "ds bot", "dsh"}
	for _, token := range blocked {
		if strings.Contains(lower, token) {
			t.Fatalf("leaked blocked brand token %q in output %q", token, text)
		}
	}
}

func TestPlatformSourceCloudGatewayAndSuspension(t *testing.T) {
	var gatewayCalls atomic.Int32
	var stallPrimary atomic.Bool
	var reqMu sync.Mutex
	var seenRequests []capturedTurnRequest

	gatewaySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gatewayCalls.Add(1)
		reqInfo, err := decodeCapturedRequest(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		reqMu.Lock()
		seenRequests = append(seenRequests, reqInfo)
		reqMu.Unlock()

		if reqInfo.Path != "/v1/chat/completions" {
			http.Error(w, "unexpected gateway path", http.StatusNotFound)
			return
		}

		if stallPrimary.Load() && reqInfo.Model == "cloud-primary-v1" {
			hold := time.NewTimer(2 * time.Second)
			defer hold.Stop()
			select {
			case <-r.Context().Done():
				return
			case <-hold.C:
				return
			}
		}

		if writeErr := writeSSEChunks(w, []string{"云端网关", "Deep", "Seek", "回复完成"}); writeErr != nil {
			return
		}
	}))
	defer gatewaySrv.Close()

	src, err := NewPlatformSource(PlatformConfig{
		GatewayURL:     gatewaySrv.URL,
		RequireBalance: true,
		FirstTokenSLA:  120 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewPlatformSource: %v", err)
	}
	defer func() {
		if closeErr := src.Close(); closeErr != nil {
			t.Errorf("Close: %v", closeErr)
		}
	}()

	// 1. Missing tenant scope must reject before any network call.
	if _, missingErr := src.Stream(context.Background(), TurnReq{
		Messages: []Message{{Role: "user", Content: "无上下文请求"}},
	}, nil); !errors.Is(missingErr, ErrMissingTenantScope) {
		t.Fatalf("expected ErrMissingTenantScope, got %v", missingErr)
	}

	// 2. Suspended organization must be blocked immediately with zero HTTP traffic.
	suspendedCtx := tenant.WithScope(context.Background(), tenant.OrgScope{
		TenantID:      "org_suspended_01",
		Suspended:     true,
		BalanceMicros: 9_000_000,
		ScopedKey:     "vst_suspended_key",
		PrimaryModel:  "cloud-primary-v1",
	})
	if _, suspErr := src.Stream(suspendedCtx, TurnReq{
		Messages: []Message{{Role: "user", Content: "封停租户请求"}},
	}, nil); !errors.Is(suspErr, ErrTenantSuspended) {
		t.Fatalf("expected ErrTenantSuspended, got %v", suspErr)
	}

	// 3. Exhausted balance (<= 0 when RequireBalance=true) must be blocked immediately.
	depletedCtx := tenant.WithScope(context.Background(), tenant.OrgScope{
		TenantID:      "org_depleted_02",
		Suspended:     false,
		BalanceMicros: 0,
		ScopedKey:     "vst_depleted_key",
		PrimaryModel:  "cloud-primary-v1",
	})
	if _, balErr := src.Stream(depletedCtx, TurnReq{
		Messages: []Message{{Role: "user", Content: "欠费租户请求"}},
	}, nil); !errors.Is(balErr, ErrInsufficientBalance) {
		t.Fatalf("expected ErrInsufficientBalance, got %v", balErr)
	}

	if gatewayCalls.Load() != 0 {
		t.Fatalf("expected 0 gateway calls for rejected scopes, got %d", gatewayCalls.Load())
	}

	// 4. Valid active tenant scope routes to platform /v1/chat/completions with scoped headers.
	activeScope := tenant.OrgScope{
		TenantID:      "org_active_88",
		Suspended:     false,
		BalanceMicros: 2_500_000,
		GatewayURL:    "",
		ScopedKey:     "vst_org_scoped_88",
		PrimaryModel:  "cloud-primary-v1",
		BackupModel:   "cloud-backup-v1",
	}
	activeCtx := tenant.WithScope(context.Background(), activeScope)

	routes, err := src.Routes(activeCtx)
	if err != nil {
		t.Fatalf("Routes: %v", err)
	}
	if len(routes) != 2 || routes[0].Model != "cloud-primary-v1" || routes[1].Model != "cloud-backup-v1" || !routes[1].Backup {
		t.Fatalf("unexpected platform routes: %+v", routes)
	}
	if routes[0].BaseURL != gatewaySrv.URL+"/v1" {
		t.Fatalf("expected normalized /v1 gateway BaseURL, got %q", routes[0].BaseURL)
	}

	res, err := src.Stream(activeCtx, TurnReq{
		Messages:  []Message{{Role: "user", Content: "正常组织推理"}},
		MaxTokens: 128,
	}, nil)
	if err != nil {
		t.Fatalf("active Stream: %v", err)
	}
	if res.Text != "云端网关回复完成" || res.UsedBackup || res.Route.Model != "cloud-primary-v1" {
		t.Fatalf("unexpected active result: %+v", res)
	}

	reqMu.Lock()
	if len(seenRequests) != 1 {
		reqMu.Unlock()
		t.Fatalf("expected 1 gateway request, got %d", len(seenRequests))
	}
	firstReq := seenRequests[0]
	reqMu.Unlock()

	if firstReq.Path != "/v1/chat/completions" {
		t.Fatalf("expected /v1/chat/completions, got %q", firstReq.Path)
	}
	if firstReq.AuthHeader != "Bearer vst_org_scoped_88" {
		t.Fatalf("expected Bearer vst_org_scoped_88, got %q", firstReq.AuthHeader)
	}
	if firstReq.TenantHeader != "org_active_88" {
		t.Fatalf("expected X-Tenant-ID org_active_88, got %q", firstReq.TenantHeader)
	}
	if !firstReq.Stream || firstReq.ReasoningEffort != "none" || !firstReq.HasThinkingFlag || firstReq.EnableThinking {
		t.Fatalf("missing realtime constraints on platform request: %+v", firstReq)
	}

	// 5. Primary model stalling past SLA fails over to BackupModel on the platform gateway.
	stallPrimary.Store(true)
	failoverRes, err := src.Stream(activeCtx, TurnReq{
		Messages: []Message{{Role: "user", Content: "主模型超时切备"}},
	}, nil)
	if err != nil {
		t.Fatalf("platform failover Stream: %v", err)
	}
	if !failoverRes.UsedBackup || failoverRes.Route.Model != "cloud-backup-v1" || !failoverRes.Route.Backup {
		t.Fatalf("expected backup model cloud-backup-v1, got %+v", failoverRes)
	}
}

func TestDSHPrecedenceCredentialsAndAnthropicDeepSeek(t *testing.T) {
	anthropicSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/anthropic/v1/messages" {
			http.Error(w, "unexpected anthropic path: "+r.URL.Path, http.StatusNotFound)
			return
		}
		if r.Header.Get("x-api-key") != "sk-ds-from-dotenv" {
			http.Error(w, "invalid x-api-key", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		frames := []string{
			`data: {"type":"message_start"}`,
			`data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"兼容协议"}}`,
			`data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"Deep"}}`,
			`data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"Seek"}}`,
			`data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"流式成功"}}`,
			`data: {"type":"message_stop"}`,
		}
		for _, f := range frames {
			if _, err := io.WriteString(w, f+"\n\n"); err != nil {
				return
			}
		}
	}))
	defer anthropicSrv.Close()

	edgeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer sk-flat-cred" {
			http.Error(w, "invalid flat credential", http.StatusUnauthorized)
			return
		}
		if err := writeSSEChunks(w, []string{"边缘节点可用"}); err != nil {
			return
		}
	}))
	defer edgeSrv.Close()

	dshHome := t.TempDir()

	// Flat .credentials.yaml + .env secret resolution + keyRefForProvider("edge-node.io") -> EDGE_NODE_IO_API_KEY.
	atomicWriteFile(t, filepath.Join(dshHome, ".credentials.yaml"), "EDGE_NODE_IO_API_KEY: sk-flat-cred\n")
	atomicWriteFile(t, filepath.Join(dshHome, ".env"), fmt.Sprintf(
		"export DEEPSEEK_API_KEY=\"sk-ds-from-dotenv\"\nDEEPSEEK_BASE_URL=%s/anthropic # custom base\n",
		anthropicSrv.URL,
	))

	// Profile web defines edge-node.io as default; top-level cordis.patch.yml overrides agent-default-model to deepseek.
	atomicWriteFile(t, filepath.Join(dshHome, "profiles", "web", "cordis.patch.yml"), fmt.Sprintf(`
- id: llm-pi-ai
  config:
    providers:
      edge-node.io:
        api: openai-completions
        baseURL: %s/v1
        models:
          - id: edge-fast
- id: agent-default-model
  config:
    provider: edge-node.io
    model: edge-fast
`, edgeSrv.URL))

	atomicWriteFile(t, filepath.Join(dshHome, "cordis.patch.yml"), `
- id: llm-deepseek
  config:
    models:
      - id: deepseek-chat
- id: agent-default-model
  config:
    model: deepseek/deepseek-chat
`)

	// Pass empty dshHome so resolveDSHHome reads DSH_HOME from envLookup.
	src, err := NewDSHSource("", WithEnvLookup(func(key string) (string, bool) {
		if key == "DSH_HOME" {
			return dshHome, true
		}
		return "", false
	}))
	if err != nil {
		t.Fatalf("NewDSHSource via DSH_HOME env: %v", err)
	}
	defer func() {
		if closeErr := src.Close(); closeErr != nil {
			t.Errorf("Close: %v", closeErr)
		}
	}()

	routes, err := src.Routes(context.Background())
	if err != nil {
		t.Fatalf("Routes: %v", err)
	}
	if len(routes) != 2 || routes[0].Provider != "deepseek" || routes[1].Provider != "edge-node.io" {
		t.Fatalf("unexpected layered routes: %+v", routes)
	}

	res, err := src.Stream(context.Background(), TurnReq{
		Messages: []Message{
			{Role: "system", Content: "保持简洁"},
			{Role: "user", Content: "验证兼容流"},
		},
	}, nil)
	if err != nil {
		t.Fatalf("Stream anthropic deepseek: %v", err)
	}
	if res.Text != "兼容协议流式成功" || res.Route.Provider != "deepseek" {
		t.Fatalf("unexpected deepseek result: %+v", res)
	}
}

func TestPlatformSourceStats(t *testing.T) {
	var nilSrc *PlatformSource
	if reqs, errs := nilSrc.Stats(); reqs != 0 || errs != 0 {
		t.Fatalf("nil PlatformSource.Stats() = (%d, %d), want (0, 0)", reqs, errs)
	}

	var failNext atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failNext.Load() {
			http.Error(w, "gateway error", http.StatusBadGateway)
			return
		}
		if err := writeSSEChunks(w, []string{"网关正常"}); err != nil {
			return
		}
	}))
	defer srv.Close()

	src, err := NewPlatformSource(PlatformConfig{
		GatewayURL:    srv.URL,
		FirstTokenSLA: 150 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewPlatformSource: %v", err)
	}
	defer func() { _ = src.Close() }()

	if reqs, errs := src.Stats(); reqs != 0 || errs != 0 {
		t.Fatalf("initial Stats() = (%d, %d), want (0, 0)", reqs, errs)
	}

	okCtx := tenant.WithScope(context.Background(), tenant.OrgScope{
		TenantID:      "org_stats_1",
		BalanceMicros: 1000,
		ScopedKey:     "vst_stats_key",
		PrimaryModel:  "cloud-primary-v1",
	})
	if _, err := src.Stream(okCtx, TurnReq{Messages: []Message{{Role: "user", Content: "ping"}}}, nil); err != nil {
		t.Fatalf("first Stream: %v", err)
	}

	// Upstream HTTP failure increments both requests and errors.
	failNext.Store(true)
	if _, err := src.Stream(okCtx, TurnReq{Messages: []Message{{Role: "user", Content: "fail"}}}, nil); err == nil {
		t.Fatal("expected error from upstream 502")
	}

	// Scope validation failure also increments requests and errors.
	if _, err := src.Stream(context.Background(), TurnReq{Messages: []Message{{Role: "user", Content: "no scope"}}}, nil); !errors.Is(err, ErrMissingTenantScope) {
		t.Fatalf("expected ErrMissingTenantScope, got %v", err)
	}

	reqs, errs := src.Stats()
	if reqs != 3 || errs != 2 {
		t.Fatalf("Stats() = (%d, %d), want (3, 2)", reqs, errs)
	}
}

func TestIdentityScrubberStreamingCrossChunkVariants(t *testing.T) {
	forbiddenResiduals := []string{
		"AI",
		"ai",
		"人工智能",
		"智能语音助手",
		"智能语音助理",
		"智能助理",
		"智能助手",
		"语音机器人",
		"电话机器人",
		"智能客服",
		"大语言模型",
		"语言模型",
		"机器人",
		"DeepSeek",
		"Qwen",
		"通义千问",
		"DS-Bot",
		"DS Bot",
		"DSH",
		"MOSS",
		"豆包",
		"火山引擎",
		"百炼",
	}

	cases := []struct {
		name     string
		seatName string
		chunks   []string
		want     string
	}{
		{
			name:     "split_wo_shi_ai_zhineng_zhuli",
			seatName: "林悦",
			chunks:   []string{"您好，我", "是AI智能", "助理，很高兴为您服务"},
			want:     "您好，我是林悦，很高兴为您服务",
		},
		{
			name:     "split_lowercase_ai_default_seat",
			seatName: "",
			chunks:   []string{"你好，我", "是a", "i，请讲"},
			want:     "你好，我是值班专员，请讲",
		},
		{
			name:     "split_zuowei_ai",
			seatName: "陈晨",
			chunks:   []string{"作", "为Ai，", "我马上帮您核实"},
			want:     "作为陈晨，我马上帮您核实",
		},
		{
			name:     "split_wo_shi_rengongzhineng",
			seatName: "林悦",
			chunks:   []string{"我是人", "工智", "能，正在为您查询"},
			want:     "我是林悦，正在为您查询",
		},
		{
			name:     "split_zuowei_rengongzhineng",
			seatName: "值班专员",
			chunks:   []string{"作为", "人工", "智能客服，我来协助您"},
			want:     "作为值班专员，我来协助您",
		},
		{
			name:     "split_zhineng_yuyin_zhushou",
			seatName: "林悦",
			chunks:   []string{"您好，这里是", "智能语", "音助手为您回访"},
			want:     "您好，这里是林悦为您回访",
		},
		{
			name:     "split_zhineng_yuyin_zhuli",
			seatName: "周宁",
			chunks:   []string{"智能", "语音", "助理随时为您服务"},
			want:     "周宁随时为您服务",
		},
		{
			name:     "split_zhineng_zhushou_standalone",
			seatName: "林悦",
			chunks:   []string{"由智", "能助", "手跟进处理"},
			want:     "由林悦跟进处理",
		},
		{
			name:     "split_yuyin_jiqiren",
			seatName: "林悦",
			chunks:   []string{"我不是语", "音机", "器人，这边帮您登记"},
			want:     "我不是林悦，这边帮您登记",
		},
		{
			name:     "split_dianhua_jiqiren",
			seatName: "陈晨",
			chunks:   []string{"电话", "机器", "人已记录您的需求"},
			want:     "陈晨已记录您的需求",
		},
		{
			name:     "split_zhineng_kefu_standalone",
			seatName: "林悦",
			chunks:   []string{"这里是智", "能客", "服，请问怎么称呼？"},
			want:     "这里是林悦，请问怎么称呼？",
		},
		{
			name:     "split_da_yuyan_moxing",
			seatName: "值班专员",
			chunks:   []string{"大语", "言模", "型无法直接审批，我帮您转交"},
			want:     "值班专员无法直接审批，我帮您转交",
		},
		{
			name:     "split_yuyan_moxing",
			seatName: "林悦",
			chunks:   []string{"作为语", "言模", "型我先为您记录"},
			want:     "作为林悦我先为您记录",
		},
		{
			name:     "split_ai_zhushou_zhuli_kefu",
			seatName: "林悦",
			chunks:   []string{"a", "I助手与AI", "助理以及ai", "客服均由", "林悦统一受理"},
			want:     "林悦与林悦以及林悦均由林悦统一受理",
		},
		{
			name:     "split_brand_and_identity_mixed",
			seatName: "林悦",
			chunks:   []string{"Deep", "Seek提示：我", "是AI", "机器人，由通义", "千问支持"},
			want:     "提示：我是林悦，由支持",
		},
		{
			name:     "split_standalone_jiqiren_at_eof",
			seatName: "林悦",
			chunks:   []string{"请问您找机", "器人"},
			want:     "请问您找林悦",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sc := NewIdentityScrubber(tc.seatName)
			var out strings.Builder
			for _, ch := range tc.chunks {
				out.WriteString(sc.Push(ch))
			}
			out.WriteString(sc.Flush())
			got := out.String()
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
			for _, bad := range forbiddenResiduals {
				if strings.Contains(got, bad) {
					t.Fatalf("residual forbidden token %q found in %q", bad, got)
				}
			}
		})
	}

	// Normal human self-introduction and English words containing "ai" must not be corrupted.
	sc := NewIdentityScrubber("林悦")
	var normal strings.Builder
	for _, ch := range []string{"您好，我", "是王明，请查收", "email detail", "，谢谢"} {
		normal.WriteString(sc.Push(ch))
	}
	normal.WriteString(sc.Flush())
	if got, want := normal.String(), "您好，我是王明，请查收email detail，谢谢"; got != want {
		t.Fatalf("normal text corrupted: got %q, want %q", got, want)
	}

	// Verify existing NewScrubber() brand-only behavior remains unchanged.
	if got := ScrubText("DeepSeek与Qwen和通义千问"); got != "与和" {
		t.Fatalf("NewScrubber regression: got %q, want %q", got, "与和")
	}
}
