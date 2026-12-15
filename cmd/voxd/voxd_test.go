package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"vox/internal/outbox"
	"vox/internal/seed"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRunnerUnixSocketAndContainerPolicy(t *testing.T) {
	tmpDir, err := os.MkdirTemp("/tmp", "voxr-*")
	if err != nil {
		t.Fatalf("mkdirtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmpDir) })
	sockPath := filepath.Join(tmpDir, "runner.sock")

	created := false
	running := false
	dockerHTTP := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			var body string
			code := http.StatusOK
			switch {
			case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/containers/vox-dsbot-orgalpha/json"):
				if !created {
					code = http.StatusNotFound
					body = `{"message":"no such container"}`
				} else {
					st := "created"
					if running {
						st = "running"
					}
					body = `{"State":{"Status":"` + st + `","Running":` + map[bool]string{true: "true", false: "false"}[running] + `},"NetworkSettings":{"IPAddress":"10.240.0.12"}}`
				}
			case r.Method == http.MethodPost && r.URL.Path == "/containers/create":
				raw, _ := io.ReadAll(r.Body)
				if !strings.Contains(string(raw), `"ReadonlyRootfs":true`) || !strings.Contains(string(raw), `"CapDrop":["ALL"]`) {
					t.Fatalf("missing container hardening flags in spec: %s", string(raw))
				}
				created = true
				body = `{"Id":"cid123"}`
			case r.Method == http.MethodPost && r.URL.Path == "/containers/vox-dsbot-orgalpha/start":
				running = true
			case r.Method == http.MethodPost && r.URL.Path == "/containers/vox-dsbot-orgalpha/stop":
				running = false
			default:
				code = http.StatusNotFound
			}
			return &http.Response{
				StatusCode: code,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(body)),
			}, nil
		}),
	}

	svc, err := NewRunnerService(RunnerConfig{
		SocketPath:   sockPath,
		DockerClient: dockerHTTP,
	}, NewLogger(&bytes.Buffer{}, slog.LevelInfo))
	if err != nil {
		t.Fatalf("NewRunnerService: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() { errCh <- svc.Run(ctx) }()

	// Wait briefly for socket creation
	cli := outbox.NewRunnerClient(sockPath)
	var st outbox.SandboxStatus
	for i := 0; i < 40; i++ {
		st, err = cli.Wake(ctx, "orgalpha")
		if err == nil {
			break
		}
		select {
		case runErr := <-errCh:
			t.Fatalf("runner exited prematurely: %v", runErr)
		default:
		}
	}
	if err != nil {
		t.Fatalf("RunnerClient.Wake failed: %v", err)
	}
	if !st.Ready || st.IP != "10.240.0.12" {
		t.Fatalf("unexpected sandbox status: %+v", st)
	}
	if err := cli.Sleep(ctx, "orgalpha"); err != nil {
		t.Fatalf("RunnerClient.Sleep failed: %v", err)
	}
	if _, err := SandboxContainerName("../escape"); err == nil {
		t.Fatal("expected invalid tenant_id container name to fail")
	}
}

func TestCLIFingerprintAndPack(t *testing.T) {
	var fpBuf bytes.Buffer
	if err := runCLI([]string{"fingerprint"}, &fpBuf); err != nil {
		t.Fatalf("cli fingerprint: %v", err)
	}
	var obj map[string]any
	if err := json.Unmarshal(fpBuf.Bytes(), &obj); err != nil {
		t.Fatalf("invalid fingerprint json: %v", err)
	}

	var key [32]byte
	for i := range key {
		key[i] = byte(i + 1)
	}
	outPath := filepath.Join(t.TempDir(), "default.voxpack")
	var packBuf bytes.Buffer
	if err := runCLI([]string{
		"pack",
		"--dir", filepath.Join("..", "..", "packs", "default"),
		"--out", outPath,
		"--tag16", "12345",
		"--key", hex.EncodeToString(key[:]),
	}, &packBuf); err != nil {
		t.Fatalf("cli pack: %v", err)
	}
	raw, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("read compiled voxpack: %v", err)
	}
	pack, tag16, err := seed.UnsealVoxPack(raw, key)
	if err != nil || tag16 != 12345 || pack.Code != "default" {
		t.Fatalf("unseal compiled pack failed: tag=%d err=%v", tag16, err)
	}
}

func TestWave2FourPlaneAssembly(t *testing.T) {
	cfg, err := LoadConfig(func(k string) string {
		if k == "EDITION" {
			return "onprem"
		}
		return ""
	})
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	rt, err := Assemble(context.Background(), cfg, NewLogger(&bytes.Buffer{}, slog.LevelInfo), Dependencies{SkipAutoSeed: true})
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	defer func() { _ = rt.Close() }()

	if rt.Portal == nil || rt.PortalServer == nil || rt.OpsServer == nil || rt.ProxyServer == nil || rt.HTTPServer == nil {
		t.Fatal("expected all 4 daemon HTTP servers initialized on onprem edition")
	}

	req := httptest.NewRequest(http.MethodGet, "/api/v1/meta", nil)
	rec := httptest.NewRecorder()
	rt.Portal.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"edition":"onprem"`) {
		t.Fatalf("unexpected /api/v1/meta response: code=%d body=%s", rec.Code, rec.Body.String())
	}
}
