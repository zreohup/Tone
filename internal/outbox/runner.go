package outbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/sync/singleflight"
)

const (
	DefaultRunnerSocket  = "/run/tone-runner/runner.sock"
	defaultRunnerTimeout = 8 * time.Second
)

var ErrEmptyRunnerTenant = errors.New("outbox: runner tenant_id must not be empty")

// SandboxStatus describes the container sandbox state returned by runner.sock.
type SandboxStatus struct {
	TenantID string `json:"tenant_id"`
	State    string `json:"state"`
	IP       string `json:"ip"`
	Port     int    `json:"port"`
	Ready    bool   `json:"ready"`
}

// RunnerClient communicates with the zero-network tone runner sidecar over runner.sock
// using singleflight coalescing so concurrent wakeups avoid duplicate container starts.
type RunnerClient struct {
	socketPath string
	httpClient *http.Client
	sf         singleflight.Group
}

// NewRunnerClient constructs a Unix-socket client for /run/tone-runner/runner.sock.
func NewRunnerClient(socketPath string) *RunnerClient {
	sock := strings.TrimSpace(socketPath)
	if sock == "" {
		sock = DefaultRunnerSocket
	}
	dialer := &net.Dialer{Timeout: defaultRunnerTimeout}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", sock)
		},
	}
	return &RunnerClient{
		socketPath: sock,
		httpClient: &http.Client{
			Timeout:   defaultRunnerTimeout,
			Transport: transport,
		},
	}
}

// Wake ensures the tenant's /29 sandbox container is running, coalescing concurrent callers.
func (c *RunnerClient) Wake(ctx context.Context, tenantID string) (SandboxStatus, error) {
	tid := strings.TrimSpace(tenantID)
	if tid == "" {
		return SandboxStatus{}, ErrEmptyRunnerTenant
	}
	v, err, _ := c.sf.Do("wake:"+tid, func() (any, error) {
		var out SandboxStatus
		if callErr := c.doJSON(ctx, http.MethodPost, "/wake", map[string]string{"tenant_id": tid}, &out); callErr != nil {
			return SandboxStatus{}, callErr
		}
		return out, nil
	})
	if err != nil {
		return SandboxStatus{}, err
	}
	return v.(SandboxStatus), nil
}

// Sleep stops or pauses the tenant's idle sandbox container via runner.sock.
func (c *RunnerClient) Sleep(ctx context.Context, tenantID string) error {
	tid := strings.TrimSpace(tenantID)
	if tid == "" {
		return ErrEmptyRunnerTenant
	}
	return c.doJSON(ctx, http.MethodPost, "/sleep", map[string]string{"tenant_id": tid}, nil)
}

// Status queries the current state and IP of a tenant's sandbox container.
func (c *RunnerClient) Status(ctx context.Context, tenantID string) (SandboxStatus, error) {
	tid := strings.TrimSpace(tenantID)
	if tid == "" {
		return SandboxStatus{}, ErrEmptyRunnerTenant
	}
	var out SandboxStatus
	path := "/status?tenant_id=" + url.QueryEscape(tid)
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &out); err != nil {
		return SandboxStatus{}, err
	}
	return out, nil
}

func (c *RunnerClient) doJSON(ctx context.Context, method, path string, body any, dst any) error {
	var bodyReader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("outbox: marshal runner request: %w", err)
		}
		bodyReader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://runner"+path, bodyReader)
	if err != nil {
		return fmt.Errorf("outbox: build runner request: %w", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("outbox: runner %s %s: %w", method, path, err)
	}
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	closeErr := resp.Body.Close()
	if readErr != nil {
		return fmt.Errorf("outbox: read runner response: %w", readErr)
	}
	if closeErr != nil {
		return fmt.Errorf("outbox: close runner response: %w", closeErr)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("outbox: runner http=%d body=%s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if dst != nil && len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, dst); err != nil {
			return fmt.Errorf("outbox: decode runner response: %w", err)
		}
	}
	return nil
}
