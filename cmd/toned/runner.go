package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"tone/internal/outbox"
)

const (
	defaultDockerSock      = "/var/run/docker.sock"
	defaultRunnerImage     = "tone-dsbot:latest"
	defaultSandboxMCPURL   = "http://toned:8090/mcp"
	defaultSandboxIdleDur  = 30 * time.Minute
	runnerContainerPattern = `^tone-dsbot-[a-z0-9]{6,24}$`
)

var (
	reRunnerTenant    = regexp.MustCompile(`^[a-z0-9]{6,24}$`)
	reRunnerContainer = regexp.MustCompile(runnerContainerPattern)
)

// RunnerConfig configures the zero-network TONE_ROLE=runner container sidecar.
type RunnerConfig struct {
	SocketPath   string
	DockerSocket string
	Image        string
	NetworkName  string
	ProxyURL     string
	MCPURL       string
	RunnerSecret string
	IdleTimeout  time.Duration
	DockerClient *http.Client
	ProxyClient  *http.Client
}

// RunnerService manages per-tenant /29 ds-bot sandboxes exclusively over a 0600 Unix domain socket.
type RunnerService struct {
	cfg          RunnerConfig
	logger       *slog.Logger
	dockerClient *http.Client
	proxyClient  *http.Client
	mu           sync.Mutex
	lastActive   map[string]time.Time
	tokens       map[string]string
}

// NewRunnerService constructs a hardened RunnerService.
func NewRunnerService(cfg RunnerConfig, logger *slog.Logger) (*RunnerService, error) {
	if strings.TrimSpace(cfg.SocketPath) == "" {
		cfg.SocketPath = outbox.DefaultRunnerSocket
	}
	if strings.TrimSpace(cfg.DockerSocket) == "" {
		cfg.DockerSocket = defaultDockerSock
	}
	if strings.TrimSpace(cfg.Image) == "" {
		cfg.Image = strings.TrimSpace(os.Getenv("TONE_SANDBOX_IMAGE"))
	}
	if strings.TrimSpace(cfg.Image) == "" {
		cfg.Image = defaultRunnerImage
	}
	if strings.TrimSpace(cfg.NetworkName) == "" {
		cfg.NetworkName = strings.TrimSpace(os.Getenv("TONE_SANDBOX_NETWORK"))
	}
	if strings.TrimSpace(cfg.NetworkName) == "" {
		cfg.NetworkName = "tone_sandbox"
	}
	if strings.TrimSpace(cfg.ProxyURL) == "" {
		cfg.ProxyURL = strings.TrimSpace(os.Getenv("TONE_SANDBOX_PROXY_URL"))
	}
	cfg.ProxyURL = strings.TrimRight(strings.TrimSpace(cfg.ProxyURL), "/")
	if strings.TrimSpace(cfg.MCPURL) == "" {
		cfg.MCPURL = strings.TrimSpace(os.Getenv("TONE_MCP_URL"))
	}
	if strings.TrimSpace(cfg.MCPURL) == "" {
		cfg.MCPURL = strings.TrimSpace(os.Getenv("TONE_SANDBOX_MCP_URL"))
	}
	if strings.TrimSpace(cfg.MCPURL) == "" {
		cfg.MCPURL = defaultSandboxMCPURL
	}
	cfg.MCPURL = strings.TrimRight(strings.TrimSpace(cfg.MCPURL), "/")
	if strings.TrimSpace(cfg.RunnerSecret) == "" {
		cfg.RunnerSecret = strings.TrimSpace(os.Getenv("TONE_RUNNER_SECRET"))
	}
	if cfg.IdleTimeout <= 0 {
		cfg.IdleTimeout = defaultSandboxIdleDur
	}
	if logger == nil {
		logger = NewLogger(os.Stdout, slog.LevelInfo)
	}
	dCli := cfg.DockerClient
	if dCli == nil {
		dialer := &net.Dialer{Timeout: 5 * time.Second}
		dCli = &http.Client{
			Timeout: 10 * time.Second,
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					return dialer.DialContext(ctx, "unix", cfg.DockerSocket)
				},
			},
		}
	}
	pCli := cfg.ProxyClient
	if pCli == nil {
		pCli = &http.Client{Timeout: 5 * time.Second}
	}
	return &RunnerService{
		cfg:          cfg,
		logger:       logger,
		dockerClient: dCli,
		proxyClient:  pCli,
		lastActive:   make(map[string]time.Time),
		tokens:       make(map[string]string),
	}, nil
}

// SandboxContainerName validates and derives the deterministic sandbox container name.
func SandboxContainerName(tenantID string) (string, error) {
	clean := strings.ToLower(strings.TrimSpace(tenantID))
	if !reRunnerTenant.MatchString(clean) {
		return "", fmt.Errorf("invalid tenant_id %q for sandbox container", tenantID)
	}
	name := "tone-dsbot-" + clean
	if !reRunnerContainer.MatchString(name) {
		return "", fmt.Errorf("container name %q violates naming regex", name)
	}
	return name, nil
}

func issueSandboxToken(tenantID string) (string, error) {
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", err
	}
	return "vst_" + strings.ToLower(strings.TrimSpace(tenantID)) + "_" + hex.EncodeToString(nonce[:]), nil
}

// BuildContainerSpec constructs the zero-trust Docker create payload (no host binds, RO rootfs, CapDrop ALL).
func (r *RunnerService) BuildContainerSpec(tenantID, containerName string) map[string]any {
	return r.buildContainerSpecWithToken(tenantID, containerName, "")
}

func (r *RunnerService) buildContainerSpecWithToken(tenantID, _ string, sandboxToken string) map[string]any {
	volName := "tone_dsbot_" + strings.ToLower(strings.TrimSpace(tenantID))
	env := []string{
		"TONE_TENANT_ID=" + tenantID,
		"DSH_HOME=/data",
	}
	if strings.TrimSpace(sandboxToken) != "" {
		env = append(env, "TONE_SANDBOX_TOKEN="+strings.TrimSpace(sandboxToken))
	}
	if r.cfg.ProxyURL != "" {
		env = append(env, "TONE_SANDBOX_PROXY_URL="+r.cfg.ProxyURL)
	}
	if r.cfg.MCPURL != "" {
		env = append(env, "TONE_MCP_URL="+r.cfg.MCPURL)
	}
	return map[string]any{
		"Image": r.cfg.Image,
		"Env":   env,
		"HostConfig": map[string]any{
			"CapDrop":        []string{"ALL"},
			"SecurityOpt":    []string{"no-new-privileges:true"},
			"ReadonlyRootfs": true,
			"PidsLimit":      256,
			"Memory":         int64(1024 * 1024 * 1024),
			"Binds":          []string{volName + ":/data"},
			"Tmpfs": map[string]string{
				"/tmp": "rw,noexec,nosuid,size=64m",
			},
			"NetworkMode": r.cfg.NetworkName,
		},
	}
}

// Handler returns the HTTP-over-Unix-socket handler exposing /wake, /sleep, and /status.
func (r *RunnerService) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/wake", r.handleWake)
	mux.HandleFunc("/sleep", r.handleSleep)
	mux.HandleFunc("/status", r.handleStatus)
	return mux
}

func (r *RunnerService) handleWake(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		writeRunnerJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method_not_allowed"})
		return
	}
	var body struct {
		TenantID string `json:"tenant_id"`
	}
	if err := json.NewDecoder(io.LimitReader(req.Body, 4096)).Decode(&body); err != nil {
		writeRunnerJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_json"})
		return
	}
	st, err := r.Wake(req.Context(), body.TenantID)
	if err != nil {
		writeRunnerJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeRunnerJSON(w, http.StatusOK, st)
}

func (r *RunnerService) handleSleep(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		writeRunnerJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method_not_allowed"})
		return
	}
	var body struct {
		TenantID string `json:"tenant_id"`
	}
	if err := json.NewDecoder(io.LimitReader(req.Body, 4096)).Decode(&body); err != nil {
		writeRunnerJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_json"})
		return
	}
	if err := r.Sleep(req.Context(), body.TenantID); err != nil {
		writeRunnerJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeRunnerJSON(w, http.StatusOK, map[string]string{"status": "sleeping"})
}

func (r *RunnerService) handleStatus(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodGet {
		writeRunnerJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method_not_allowed"})
		return
	}
	tid := req.URL.Query().Get("tenant_id")
	st, err := r.Status(req.Context(), tid)
	if err != nil {
		writeRunnerJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeRunnerJSON(w, http.StatusOK, st)
}

// Wake ensures the tenant's hardened sandbox container is created and started,
// issues a dynamic vst_<tid>_<nonce> token injected into container env, and registers it with :18080 proxy.
func (r *RunnerService) Wake(ctx context.Context, tenantID string) (outbox.SandboxStatus, error) {
	cleanTID := strings.ToLower(strings.TrimSpace(tenantID))
	name, err := SandboxContainerName(cleanTID)
	if err != nil {
		return outbox.SandboxStatus{}, err
	}
	st, err := r.inspectContainer(ctx, cleanTID, name)
	if err == nil && st.Ready {
		r.mu.Lock()
		tok := r.tokens[cleanTID]
		r.mu.Unlock()
		if tok == "" {
			newTok, tErr := issueSandboxToken(cleanTID)
			if tErr != nil {
				return outbox.SandboxStatus{}, tErr
			}
			if regErr := r.registerSandboxProxy(ctx, newTok, cleanTID, st.IP); regErr != nil {
				return outbox.SandboxStatus{}, fmt.Errorf("register sandbox proxy %s: %w", name, regErr)
			}
			r.mu.Lock()
			r.tokens[cleanTID] = newTok
			r.mu.Unlock()
		}
		r.touch(cleanTID)
		return st, nil
	}

	token, tErr := issueSandboxToken(cleanTID)
	if tErr != nil {
		return outbox.SandboxStatus{}, tErr
	}
	if err == nil && !st.Ready {
		if delErr := r.dockerJSON(ctx, http.MethodDelete, "/containers/"+name, nil, nil); delErr != nil {
			r.logger.Warn("remove stopped sandbox before recreate failed", slog.String("container", name), slog.Any("err", delErr))
		}
	}
	spec := r.buildContainerSpecWithToken(cleanTID, name, token)
	if cErr := r.dockerJSON(ctx, http.MethodPost, "/containers/create?name="+name, spec, nil); cErr != nil {
		return outbox.SandboxStatus{}, fmt.Errorf("create sandbox %s: %w", name, cErr)
	}
	if sErr := r.dockerJSON(ctx, http.MethodPost, "/containers/"+name+"/start", nil, nil); sErr != nil {
		return outbox.SandboxStatus{}, fmt.Errorf("start sandbox %s: %w", name, sErr)
	}
	started, iErr := r.inspectContainer(ctx, cleanTID, name)
	if iErr != nil {
		return outbox.SandboxStatus{}, iErr
	}
	if regErr := r.registerSandboxProxy(ctx, token, cleanTID, started.IP); regErr != nil {
		if stopErr := r.dockerJSON(ctx, http.MethodPost, "/containers/"+name+"/stop?t=5", nil, nil); stopErr != nil {
			r.logger.Warn("rollback stop sandbox failed", slog.String("container", name), slog.Any("err", stopErr))
		}
		return outbox.SandboxStatus{}, fmt.Errorf("register sandbox proxy %s: %w", name, regErr)
	}
	r.mu.Lock()
	r.tokens[cleanTID] = token
	r.mu.Unlock()
	r.touch(cleanTID)
	return started, nil
}

// Sleep stops the tenant's sandbox container cleanly and revokes its dynamic proxy token.
func (r *RunnerService) Sleep(ctx context.Context, tenantID string) error {
	cleanTID := strings.ToLower(strings.TrimSpace(tenantID))
	name, err := SandboxContainerName(cleanTID)
	if err != nil {
		return err
	}
	if err := r.dockerJSON(ctx, http.MethodPost, "/containers/"+name+"/stop?t=5", nil, nil); err != nil {
		return fmt.Errorf("stop sandbox %s: %w", name, err)
	}
	r.mu.Lock()
	tok := r.tokens[cleanTID]
	delete(r.tokens, cleanTID)
	delete(r.lastActive, cleanTID)
	r.mu.Unlock()
	if revErr := r.revokeSandboxProxy(ctx, tok, cleanTID); revErr != nil {
		return fmt.Errorf("revoke sandbox proxy %s: %w", name, revErr)
	}
	return nil
}

func (r *RunnerService) registerSandboxProxy(ctx context.Context, token, tenantID, expectedIP string) error {
	if r.cfg.ProxyURL == "" {
		return nil
	}
	return r.proxyJSON(ctx, "/internal/sandbox/register", map[string]any{
		"token":       token,
		"tenant_id":   tenantID,
		"expected_ip": expectedIP,
		"pack_code":   "default",
	})
}

func (r *RunnerService) revokeSandboxProxy(ctx context.Context, token, tenantID string) error {
	if r.cfg.ProxyURL == "" {
		return nil
	}
	return r.proxyJSON(ctx, "/internal/sandbox/revoke", map[string]any{
		"token":     token,
		"tenant_id": tenantID,
	})
}

func (r *RunnerService) proxyJSON(ctx context.Context, path string, body any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.cfg.ProxyURL+path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if r.cfg.RunnerSecret != "" {
		req.Header.Set("X-Tone-Runner-Token", r.cfg.RunnerSecret)
	}
	resp, err := r.proxyClient.Do(req)
	if err != nil {
		return err
	}
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	closeErr := resp.Body.Close()
	if readErr != nil {
		return readErr
	}
	if closeErr != nil {
		return closeErr
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("sandbox proxy http=%d body=%s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return nil
}

// Status inspects the tenant's sandbox container state and internal IP.
func (r *RunnerService) Status(ctx context.Context, tenantID string) (outbox.SandboxStatus, error) {
	name, err := SandboxContainerName(tenantID)
	if err != nil {
		return outbox.SandboxStatus{}, err
	}
	st, iErr := r.inspectContainer(ctx, tenantID, name)
	if iErr != nil {
		return outbox.SandboxStatus{TenantID: tenantID, State: "absent", Port: 3080, Ready: false}, nil
	}
	return st, nil
}

func (r *RunnerService) inspectContainer(ctx context.Context, tenantID, name string) (outbox.SandboxStatus, error) {
	var raw struct {
		State struct {
			Status  string `json:"Status"`
			Running bool   `json:"Running"`
		} `json:"State"`
		NetworkSettings struct {
			IPAddress string `json:"IPAddress"`
			Networks  map[string]struct {
				IPAddress string `json:"IPAddress"`
			} `json:"Networks"`
		} `json:"NetworkSettings"`
	}
	if err := r.dockerJSON(ctx, http.MethodGet, "/containers/"+name+"/json", nil, &raw); err != nil {
		return outbox.SandboxStatus{}, err
	}
	ip := strings.TrimSpace(raw.NetworkSettings.IPAddress)
	if ip == "" {
		if n, ok := raw.NetworkSettings.Networks[r.cfg.NetworkName]; ok {
			ip = strings.TrimSpace(n.IPAddress)
		}
		if ip == "" {
			for _, n := range raw.NetworkSettings.Networks {
				if strings.TrimSpace(n.IPAddress) != "" {
					ip = strings.TrimSpace(n.IPAddress)
					break
				}
			}
		}
	}
	return outbox.SandboxStatus{
		TenantID: tenantID,
		State:    raw.State.Status,
		IP:       ip,
		Port:     3080,
		Ready:    raw.State.Running,
	}, nil
}

func (r *RunnerService) dockerJSON(ctx context.Context, method, path string, body any, dst any) error {
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://docker"+path, reader)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := r.dockerClient.Do(req)
	if err != nil {
		return err
	}
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	closeErr := resp.Body.Close()
	if readErr != nil {
		return readErr
	}
	if closeErr != nil {
		return closeErr
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("docker http=%d body=%s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if dst != nil && len(bytes.TrimSpace(raw)) > 0 {
		return json.Unmarshal(raw, dst)
	}
	return nil
}

func (r *RunnerService) touch(tid string) {
	r.mu.Lock()
	r.lastActive[tid] = time.Now()
	r.mu.Unlock()
}

// ReapIdle stops any sandbox container idle beyond IdleTimeout.
func (r *RunnerService) ReapIdle(ctx context.Context) {
	cutoff := time.Now().Add(-r.cfg.IdleTimeout)
	r.mu.Lock()
	var stale []string
	for tid, ts := range r.lastActive {
		if ts.Before(cutoff) {
			stale = append(stale, tid)
		}
	}
	r.mu.Unlock()
	for _, tid := range stale {
		if err := r.Sleep(ctx, tid); err != nil {
			r.logger.Warn("runner idle sleep failed", slog.String("tenant_id", tid), slog.Any("err", err))
		}
	}
}

// Run serves the Unix domain socket exclusively (zero TCP/UDP ports) until ctx cancellation.
func (r *RunnerService) Run(ctx context.Context) error {
	dir := filepath.Dir(r.cfg.SocketPath)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("mkdir runner sock dir: %w", err)
	}
	if err := os.Remove(r.cfg.SocketPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove stale runner sock: %w", err)
	}
	ln, err := net.Listen("unix", r.cfg.SocketPath)
	if err != nil {
		return fmt.Errorf("listen unix %s: %w", r.cfg.SocketPath, err)
	}
	if err := os.Chmod(r.cfg.SocketPath, 0o600); err != nil {
		_ = ln.Close()
		return fmt.Errorf("chmod 0600 runner sock: %w", err)
	}

	srv := &http.Server{
		Handler:           r.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
	}

	go func() {
		ticker := time.NewTicker(1 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				r.ReapIdle(ctx)
			}
		}
	}()

	errCh := make(chan error, 1)
	go func() {
		r.logger.Info("starting tone runner sidecar", slog.String("socket", r.cfg.SocketPath))
		if sErr := srv.Serve(ln); sErr != nil && !errors.Is(sErr, http.ErrServerClosed) {
			errCh <- sErr
		}
	}()

	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return srv.Shutdown(shutCtx)
	case sErr := <-errCh:
		return sErr
	}
}

func writeRunnerJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		return
	}
}
