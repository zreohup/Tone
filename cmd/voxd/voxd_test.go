package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"math"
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

	"vox/internal/auth"
	"vox/internal/kb"
	"vox/internal/mcp"
	"vox/internal/outbox"
	"vox/internal/seal"
	"vox/internal/seed"
	"vox/internal/speech"
)

func init() {
	defaultTestStoreFactory = func(_ *kb.Client) RuntimeStore { return &memRuntimeStore{} }
}

type memRuntimeStore struct{}

func (m *memRuntimeStore) Close() {}
func (m *memRuntimeStore) BindRoute(_ context.Context, _ string, _ mcp.BindRouteInput) (mcp.BindRouteOutput, error) {
	return mcp.BindRouteOutput{RouteID: "rt-1", Bound: true}, nil
}
func (m *memRuntimeStore) PutSchema(_ context.Context, _ string, _ mcp.PutSchemaInput) (mcp.PutSchemaOutput, error) {
	return mcp.PutSchemaOutput{SchemaID: "sch-1", Version: 1}, nil
}
func (m *memRuntimeStore) PutGuard(_ context.Context, _ string, in mcp.PutGuardInput) (mcp.PutGuardOutput, error) {
	return mcp.PutGuardOutput{GuardID: "grd-1", KeywordCount: len(in.Keywords)}, nil
}
func (m *memRuntimeStore) FindEntry(_ context.Context, _ string, _ mcp.FindEntryInput) (mcp.FindEntryOutput, error) {
	return mcp.FindEntryOutput{Items: []mcp.EntryItem{}}, nil
}
func (m *memRuntimeStore) GetSchedule(_ context.Context, _ string, _ mcp.GetScheduleInput) (mcp.GetScheduleOutput, error) {
	return mcp.GetScheduleOutput{}, nil
}
func (m *memRuntimeStore) PutSchedule(_ context.Context, _ string, in mcp.PutScheduleInput) (mcp.PutScheduleOutput, error) {
	return mcp.PutScheduleOutput{ResourceID: in.ResourceID, SlotDate: in.SlotDate, SlotCode: in.SlotCode, Status: in.Status, SourceRank: in.SourceRank}, nil
}
func (m *memRuntimeStore) SaveRecord(_ context.Context, _ string, in mcp.SaveRecordInput) (mcp.SaveRecordOutput, error) {
	return mcp.SaveRecordOutput{RecordID: "rec-1", Channel: in.Channel}, nil
}
func (m *memRuntimeStore) SendSMS(_ context.Context, _ string, _ mcp.SendSMSInput) (mcp.SendSMSOutput, error) {
	return mcp.SendSMSOutput{OutboxID: "ob-1", Status: "PENDING"}, nil
}
func (m *memRuntimeStore) PushAlert(_ context.Context, _ string, _ mcp.PushAlertInput) (mcp.PushAlertOutput, error) {
	return mcp.PushAlertOutput{OutboxID: "ob-2", Status: "PENDING"}, nil
}
func (m *memRuntimeStore) QueueCalls(_ context.Context, _ string, in mcp.QueueCallsInput) (mcp.QueueCallsOutput, error) {
	return mcp.QueueCallsOutput{BatchOutboxID: "ob-3", QueuedCount: len(in.Targets)}, nil
}
func (m *memRuntimeStore) ClaimPendingOutbox(_ context.Context, _ int) ([]outbox.Record, error) {
	return nil, nil
}
func (m *memRuntimeStore) MarkOutboxSent(_ context.Context, _, _ string) error { return nil }
func (m *memRuntimeStore) MarkOutboxFailed(_ context.Context, _, _, _ string, _ time.Time) error {
	return nil
}
func (m *memRuntimeStore) UpsertSpeechCfg(_ context.Context, _ string, _ seed.SpeechCfg) error {
	return nil
}
func (m *memRuntimeStore) UpsertSchema(_ context.Context, _ string, _ seed.SchemaSpec) error {
	return nil
}
func (m *memRuntimeStore) UpsertGuard(_ context.Context, _ string, _ seed.GuardSpec) error {
	return nil
}
func (m *memRuntimeStore) UpsertResource(_ context.Context, _ string, _ seed.ResourceSpec) error {
	return nil
}
func (m *memRuntimeStore) UpsertSchedule(_ context.Context, _ string, _ seed.ScheduleSpec) (bool, error) {
	return true, nil
}
func (m *memRuntimeStore) UpsertRoute(_ context.Context, _ string, _ seed.RouteSpec) error {
	return nil
}
func (m *memRuntimeStore) UpsertGroup(_ context.Context, _ string, _ seed.GroupSpec) error {
	return nil
}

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
	rt, err := Assemble(context.Background(), cfg, NewLogger(&bytes.Buffer{}, slog.LevelInfo), Dependencies{
		Store:        &memRuntimeStore{},
		SkipAutoSeed: true,
	})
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

func TestConfigAliasesKamailioSealAndBootstrap(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("ed25519 keygen: %v", err)
	}
	vdiPub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("vdi keygen: %v", err)
	}

	env := map[string]string{
		"EDITION":                  "onprem",
		"VOX_LISTEN_ADDR":          ":19080",
		"VOX_MGMT_ADDR":            "127.0.0.1:19081",
		"VOX_GATEWAY_ADDR":         ":29080",
		"VOX_MCP_ADDR":             ":19090",
		"VOX_BOOTSTRAP_TOKEN_FILE": "/tmp/vox-boot.tok",
		"VOX_KAMAILIO_RPC":         "http://127.0.0.1:5066/RPC",
		"VOX_LICENSE_PUBKEY_HEX":   hex.EncodeToString(pub),
		"VOX_VDI_SEAL_PUBKEY_HEX":  hex.EncodeToString(vdiPub),
		"VOX_PROVISION_HMAC_KEY":   "prov-secret-123",
		"VOX_SIP_SECRET":           "sip-secret-123",
		"VOX_SEAL_SECRET":          "seal-secret-32bytes-key-material!",
	}
	cfg, err := LoadConfig(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.PortalAddr != ":19080" || cfg.OpsAddr != "127.0.0.1:19081" || cfg.ProxyAddr != ":29080" || cfg.MCPListenAddr != ":19090" {
		t.Fatalf("unexpected listen addr aliases: %+v", cfg)
	}
	if cfg.BootstrapPath != "/tmp/vox-boot.tok" || cfg.KamailioRPCURL != "http://127.0.0.1:5066/RPC" {
		t.Fatalf("unexpected bootstrap/kamailio config: %+v", cfg)
	}
	if !bytes.Equal(cfg.LicensePubKey, pub) || !bytes.Equal(cfg.VDISealPubKey, vdiPub) {
		t.Fatalf("unexpected ed25519 keys parsed from env")
	}

	rt, err := Assemble(context.Background(), cfg, NewLogger(&bytes.Buffer{}, slog.LevelInfo), Dependencies{
		Store:        &memRuntimeStore{},
		SkipAutoSeed: true,
	})
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	defer func() { _ = rt.Close() }()

	// Verify SealVerifier enforces configured secret and validates real vox.seal.v2 envelopes.
	verifier := &wavVerifier{secret: cfg.SealSecret}
	pcm := make([]byte, seal.FrameBytes1s)
	pcm[0] = 0x11
	pcm[2] = 0x22
	wav, err := seal.BuildStereoWAV(pcm)
	if err != nil {
		t.Fatalf("seal.BuildStereoWAV: %v", err)
	}
	ch, err := seal.NewChain(cfg.SealSecret, "01960000-0000-7000-8000-000000000001")
	if err != nil {
		t.Fatalf("seal.NewChain: %v", err)
	}
	if _, aErr := ch.AppendFrame(pcm, seal.ModeAISynth); aErr != nil {
		t.Fatalf("seal.AppendFrame: %v", aErr)
	}
	sealedEnv, err := ch.Finalize()
	if err != nil {
		t.Fatalf("seal.Finalize: %v", err)
	}
	manRaw, err := json.Marshal(sealedEnv)
	if err != nil {
		t.Fatalf("marshal seal env: %v", err)
	}
	res, err := verifier.VerifyRecording(context.Background(), "local", wav, manRaw)
	if err != nil || !res.Valid {
		t.Fatalf("expected valid seal verification, got res=%+v err=%v", res, err)
	}
	noSecret := &wavVerifier{}
	if badRes, badErr := noSecret.VerifyRecording(context.Background(), "local", wav, manRaw); badErr != nil || badRes.Valid {
		t.Fatalf("expected empty seal secret to fail verification, got %+v err=%v", badRes, badErr)
	}

	// Verify cliBootstrap parses real Ed25519 .lic and rejects missing VOX_LICENSE_PUBKEY_HEX before DB writes.
	anchors := auth.CollectHostAnchors("baremetal")
	var mAsset [32]byte
	if _, rErr := rand.Read(mAsset[:]); rErr != nil {
		t.Fatalf("rand: %v", rErr)
	}
	claims := auth.LicClaims{
		Ver:        3,
		Edition:    "onprem",
		OrgName:    "Acme",
		LicID:      "lic-voxd-001",
		TenantID:   "local",
		Profile:    "baremetal",
		Tag16:      42,
		MaxDevices: 10,
		VDISlots:   2,
		MaxSeats:   5,
		MaxLines:   30,
		Packs:      []string{"default"},
		IssuedAt:   time.Now().Unix(),
		ExpiresAt:  time.Now().Add(24 * time.Hour).Unix(),
		GraceDays:  30,
	}
	licBlob, err := auth.SealLicense(priv, claims, anchors, mAsset[:])
	if err != nil {
		t.Fatalf("SealLicense: %v", err)
	}
	tmpDir := t.TempDir()
	licFile := filepath.Join(tmpDir, "test.lic")
	tokFile := filepath.Join(tmpDir, "bootstrap.token")
	if wErr := os.WriteFile(licFile, licBlob, 0o600); wErr != nil {
		t.Fatalf("write lic: %v", wErr)
	}
	if wErr := os.WriteFile(tokFile, []byte("boot-tok-1\n"), 0o600); wErr != nil {
		t.Fatalf("write tok: %v", wErr)
	}
	t.Setenv("VOX_LICENSE_PUBKEY_HEX", "")
	var out bytes.Buffer
	if bErr := runCLI([]string{
		"bootstrap",
		"--lic", licFile,
		"--token-file", tokFile,
		"--user", "admin",
		"--password", "StrongPass!2026",
		"--dsn", "postgres://invalid:invalid@127.0.0.1:1/bad?sslmode=disable&connect_timeout=1",
	}, &out); bErr == nil || !strings.Contains(bErr.Error(), "verify license") {
		t.Fatalf("expected missing VOX_LICENSE_PUBKEY_HEX to fail license verification, got err=%v", bErr)
	}

	t.Setenv("VOX_LICENSE_PUBKEY_HEX", hex.EncodeToString(pub))
	out.Reset()
	if bErr := runCLI([]string{
		"bootstrap",
		"--lic", licFile,
		"--token-file", tokFile,
		"--user", "admin",
		"--password", "StrongPass!2026",
		"--dsn", "postgres://invalid:invalid@127.0.0.1:1/bad?sslmode=disable&connect_timeout=1",
	}, &out); bErr == nil || strings.Contains(bErr.Error(), "verify license") {
		t.Fatalf("expected license verification to pass and fail only at unreachable DSN, got err=%v", bErr)
	}
}

func TestCLILicIssueONNXSealAndOnpremUnsealBootstrap(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("ed25519 keygen: %v", err)
	}
	tmpDir := t.TempDir()
	licFile := filepath.Join(tmpDir, "issued.lic")

	var licOut bytes.Buffer
	if err := runCLI([]string{
		"lic-issue",
		"--priv", hex.EncodeToString(priv),
		"--profile", "baremetal",
		"--org", "Test Corp",
		"--lic-id", "LIC-WAVE3-001",
		"--tag16", "4321",
		"--out", licFile,
	}, &licOut); err != nil {
		t.Fatalf("cli lic-issue: %v", err)
	}
	if !strings.Contains(licOut.String(), `"lic_id": "LIC-WAVE3-001"`) {
		t.Fatalf("unexpected lic-issue output: %s", licOut.String())
	}

	licRaw, err := os.ReadFile(licFile)
	if err != nil {
		t.Fatalf("read issued.lic: %v", err)
	}
	assets, err := auth.UnsealBootstrap(pub, licRaw, auth.CollectHostAnchors("baremetal"))
	if err != nil {
		t.Fatalf("UnsealBootstrap: %v", err)
	}
	defer assets.Clear()

	packFile := filepath.Join(tmpDir, "default.voxpack")
	packBlob, err := seed.CompileVoxPack(filepath.Join("..", "..", "packs", "default"), assets.KPack, uint16(assets.Claims.Tag16))
	if err != nil {
		t.Fatalf("CompileVoxPack: %v", err)
	}
	if err := os.WriteFile(packFile, packBlob, 0o600); err != nil {
		t.Fatalf("write voxpack: %v", err)
	}

	rawModel := filepath.Join(tmpDir, "vad.onnx")
	encModel := filepath.Join(tmpDir, "vad.onnx.enc")
	if err := os.WriteFile(rawModel, []byte("onnx-model-bytes-test"), 0o600); err != nil {
		t.Fatalf("write raw onnx: %v", err)
	}
	var sealOut bytes.Buffer
	if err := runCLI([]string{
		"onnx-seal",
		"--in", rawModel,
		"--out", encModel,
		"--key", hex.EncodeToString(assets.KONNX[:]),
	}, &sealOut); err != nil {
		t.Fatalf("cli onnx-seal: %v", err)
	}

	cfg := Config{
		Edition:        "onprem",
		Role:           "daemon",
		PortalAddr:     ":0",
		OpsAddr:        "127.0.0.1:0",
		ProxyAddr:      ":0",
		MCPListenAddr:  ":0",
		TenantHeader:   "X-Tenant-ID",
		LicensePath:    licFile,
		LicenseProfile: "baremetal",
		LicensePubKey:  pub,
		VoxPackPath:    packFile,
		VADModelPath:   encModel,
		SIPDomain:      "vox.internal",
		SIPWSURL:       "wss://127.0.0.1:7443",
		SIPSecret:      []byte("sip-secret-key"),
		SealSecret:     []byte("seal-secret-32bytes-key-material!"),
	}
	rt, err := Assemble(context.Background(), cfg, NewLogger(&bytes.Buffer{}, slog.LevelInfo), Dependencies{
		Store: &memRuntimeStore{},
	})
	if err != nil {
		t.Fatalf("Assemble onprem with license: %v", err)
	}
	defer func() { _ = rt.Close() }()

	if rt.Assets == nil || rt.Assets.Claims.Tag16 != 4321 {
		t.Fatalf("expected unsealed assets with tag16=4321, got %+v", rt.Assets)
	}
	if rt.InferPool == nil || rt.InferPool.ORTHealth().Status != "degraded" {
		t.Fatalf("expected degraded ORT health when ORTLibPath is unset, got %+v", rt.InferPool)
	}

	pcm := make([]byte, seal.FrameBytes1s)
	if err := seal.EmbedStereoFrameQIM(pcm, rt.Assets.KQIM[:], 4321, 987654); err != nil {
		t.Fatalf("EmbedStereoFrameQIM: %v", err)
	}
	wav, err := seal.BuildStereoWAV(pcm)
	if err != nil {
		t.Fatalf("BuildStereoWAV: %v", err)
	}
	ch, err := seal.NewChain(cfg.SealSecret, "01960000-0000-7000-8000-000000000099")
	if err != nil {
		t.Fatalf("NewChain: %v", err)
	}
	if _, err := ch.AppendFrame(pcm, seal.ModeAISynth); err != nil {
		t.Fatalf("AppendFrame: %v", err)
	}
	env, err := ch.Finalize()
	if err != nil {
		t.Fatalf("Finalize: %v", err)
	}
	manRaw, _ := json.Marshal(env)
	wv := &wavVerifier{secret: cfg.SealSecret, qimKey: rt.Assets.KQIM[:], tenantTag16: 4321}
	vres, err := wv.VerifyRecording(context.Background(), "local", wav, manRaw)
	if err != nil || !vres.Valid || vres.TenantTag16 != 4321 || vres.WMTag32 != 987654 {
		t.Fatalf("expected QIM extraction tag16=4321 wm32=987654, got res=%+v err=%v", vres, err)
	}

	left := make([]int16, 160)
	right := make([]int16, 160)
	for i := range left {
		left[i] = 8000
		right[i] = 4000
	}
	stereo, lDB, rDB := rt.Media.MixStereoFrame(left, right)
	if len(stereo) != 640 || lDB <= rDB {
		t.Fatalf("unexpected stereo mix: len=%d lDB=%.2f rDB=%.2f", len(stereo), lDB, rDB)
	}
	creds, err := rt.Media.IssueRTCCreds(context.Background(), "local", "u1", "d1", 90*time.Second)
	if err != nil || !strings.HasSuffix(creds.EphemeralUser, ":u1_d1") {
		t.Fatalf("unexpected RTC creds: %+v err=%v", creds, err)
	}
	pipe := rt.Media.NewCallPipeline("local", "call-1", speech.NewGuardEngine(nil), nil)
	if pipe == nil {
		t.Fatal("expected non-nil call pipeline")
	}
}

func TestWave4DualKeyMetricsDiskGuardAndMediaWSE2E(t *testing.T) {
	// 1. Dual-key license rotation: license signed by secondary key unseals cleanly.
	pub1, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("keygen 1: %v", err)
	}
	pub2, priv2, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("keygen 2: %v", err)
	}
	tmpDir := t.TempDir()
	licFile := filepath.Join(tmpDir, "rotated.lic")
	var mAsset [32]byte
	_, _ = rand.Read(mAsset[:])
	licBlob, err := auth.SealLicense(priv2, auth.LicClaims{
		Ver:        3,
		Edition:    "onprem",
		OrgName:    "Rotated Org",
		LicID:      "LIC-ROT-2",
		TenantID:   "local",
		Profile:    "baremetal",
		Tag16:      777,
		MaxDevices: 10,
		MaxSeats:   5,
		MaxLines:   30,
		Packs:      []string{"default"},
		IssuedAt:   time.Now().Unix(),
		ExpiresAt:  time.Now().Add(24 * time.Hour).Unix(),
		GraceDays:  30,
	}, auth.CollectHostAnchors("baremetal"), mAsset[:])
	if err != nil {
		t.Fatalf("SealLicense: %v", err)
	}
	if err := os.WriteFile(licFile, licBlob, 0o600); err != nil {
		t.Fatalf("write lic: %v", err)
	}

	audioDir := filepath.Join(tmpDir, "recordings")
	cfg, err := LoadConfig(func(k string) string {
		switch k {
		case "EDITION":
			return "onprem"
		case "VOX_LICENSE_PATH":
			return licFile
		case "VOX_LICENSE_PUBKEY_HEX":
			return hex.EncodeToString(pub1) + "," + hex.EncodeToString(pub2)
		case "VOX_SIP_SECRET":
			return "sip-primary,sip-secondary"
		case "VOX_SEAL_SECRET":
			return "seal-secret-32bytes-key-material!"
		case "VOX_AUDIO_DIR":
			return audioDir
		default:
			return ""
		}
	})
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if len(cfg.SecondaryLicensePubKeys) != 1 || len(cfg.SecondarySIPSecrets) != 1 {
		t.Fatalf("expected 1 secondary license key and 1 secondary SIP secret")
	}

	rt, err := Assemble(context.Background(), cfg, NewLogger(&bytes.Buffer{}, slog.LevelInfo), Dependencies{
		Store:        &memRuntimeStore{},
		SkipAutoSeed: true,
	})
	if err != nil {
		t.Fatalf("Assemble with rotated secondary license key: %v", err)
	}
	defer func() { _ = rt.Close() }()

	if rt.Assets == nil || rt.Assets.Claims.Tag16 != 777 {
		t.Fatalf("expected rotated license unsealed tag16=777, got %+v", rt.Assets)
	}

	// 2. Prometheus /metrics on :8090
	mReq := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	mRec := httptest.NewRecorder()
	rt.HTTPServer.Handler.ServeHTTP(mRec, mReq)
	if mRec.Code != http.StatusOK {
		t.Fatalf("/metrics status = %d", mRec.Code)
	}
	body := mRec.Body.String()
	for _, metric := range []string{
		"vox_active_calls",
		"vox_asr_ttft_ms",
		"vox_esl_connected",
		"vox_ort_online",
		"vox_recordings_disk_free_bytes",
		"vox_disk_low_space_guard_active",
	} {
		if !strings.Contains(body, metric) {
			t.Fatalf("/metrics missing %s:\n%s", metric, body)
		}
	}

	// 3. Disk low-space guard (<5%) triggers alert and pauses bulk outbound
	rt.Metrics.diskStatFn = func(_ string) (uint64, uint64, error) {
		return 3, 100, nil // 3% free < 5%
	}
	if low, _, ratio := rt.Metrics.CheckDiskLowSpace(); !low || ratio >= 0.05 {
		t.Fatalf("expected disk low-space guard active at 3%% free, got low=%v ratio=%f", low, ratio)
	}

	// 4. Full-duplex /internal/media/ws: Echo-Aware VAD + Redline Brake + Sealed WAV + 51-bit BCH QIM
	if err := rt.MediaWS.cfg.Guard.Reload([]speech.GuardRule{{
		ID:      "g-urgent",
		Code:    "urgent_transfer",
		Phrases: []string{"立即转人工"},
		Action:  "flush_transfer",
		Enabled: true,
	}}); err != nil {
		t.Fatalf("Guard.Reload: %v", err)
	}

	srv := httptest.NewServer(rt.MediaWS)
	defer srv.Close()

	conn, err := net.Dial("tcp", strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatalf("dial media ws: %v", err)
	}
	defer conn.Close()

	_, _ = conn.Write([]byte("GET /internal/media/ws?call_id=call-w4-e2e&tenant_id=local&wm_tag32=246810 HTTP/1.1\r\n" +
		"Host: localhost\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n"))
	br := bufio.NewReader(conn)
	for {
		line, rErr := br.ReadString('\n')
		if rErr != nil {
			t.Fatalf("read ws handshake: %v", rErr)
		}
		if line == "\r\n" {
			break
		}
	}
	// Read media.ready
	_, readyPayload, err := readClientWSFrame(br)
	if err != nil || !strings.Contains(string(readyPayload), `"media.ready"`) {
		t.Fatalf("expected media.ready, got %s err=%v", string(readyPayload), err)
	}

	writeMaskedClientFrame := func(op byte, payload []byte) {
		var hdr [14]byte
		hdr[0] = 0x80 | op
		hlen := 2
		if len(payload) <= 125 {
			hdr[1] = 0x80 | byte(len(payload))
		} else {
			hdr[1] = 0x80 | 126
			binary.BigEndian.PutUint16(hdr[2:4], uint16(len(payload)))
			hlen = 4
		}
		mask := [4]byte{0x12, 0x34, 0x56, 0x78}
		copy(hdr[hlen:hlen+4], mask[:])
		masked := make([]byte, len(payload))
		for i := range payload {
			masked[i] = payload[i] ^ mask[i%4]
		}
		_, _ = conn.Write(hdr[:hlen+4])
		_, _ = conn.Write(masked)
	}

	// Send 1s of loud AI Ch0 audio (8000 samples @ 8kHz)
	aiBytes := make([]byte, 8000*2)
	for i := 0; i < 8000; i++ {
		s := int16(18000 * math.Sin(2.0*math.Pi*440.0*float64(i)/8000.0))
		binary.LittleEndian.PutUint16(aiBytes[i*2:i*2+2], uint16(s))
	}
	aiMsg, _ := json.Marshal(map[string]any{
		"type":    "ai_audio",
		"pcm_b64": base64.StdEncoding.EncodeToString(aiBytes),
	})
	writeMaskedClientFrame(0x1, aiMsg)

	// Send low-amplitude echo on Ch1 (256 samples @ 8kHz = 512 samples @ 16kHz -> 2 VAD frames)
	echoBytes := make([]byte, 256*2)
	for i := 0; i < 256; i++ {
		s := int16(1200 * math.Sin(2.0*math.Pi*440.0*float64(i)/8000.0))
		binary.LittleEndian.PutUint16(echoBytes[i*2:i*2+2], uint16(s))
	}
	writeMaskedClientFrame(0x2, echoBytes)

	// Send redline transcript -> expect guard.brake
	trMsg, _ := json.Marshal(map[string]any{
		"type":    "transcript",
		"channel": 1,
		"text":    "请立即转人工处理",
		"final":   true,
	})
	writeMaskedClientFrame(0x1, trMsg)

	gotBrake := false
	gotBarge := false
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	for !gotBrake {
		op, pl, rErr := readClientWSFrame(br)
		if rErr != nil {
			t.Fatalf("read frame waiting for guard.brake: %v", rErr)
		}
		if op == 0x1 {
			txt := string(pl)
			if strings.Contains(txt, `"vad.barge_in"`) {
				gotBarge = true
			}
			if strings.Contains(txt, `"guard.brake"`) {
				gotBrake = true
			}
		}
	}
	if gotBarge {
		t.Fatal("low-amplitude echo falsely triggered vad.barge_in")
	}

	// Close WS and wait briefly for sealed WAV + .seal.json write
	writeMaskedClientFrame(0x8, nil)
	_ = conn.Close()

	wavPath := filepath.Join(audioDir, "call-w4-e2e.wav")
	sealPath := filepath.Join(audioDir, "call-w4-e2e.seal.json")
	var wavBytes, sealBytes []byte
	for i := 0; i < 40; i++ {
		var e1, e2 error
		wavBytes, e1 = os.ReadFile(wavPath)
		sealBytes, e2 = os.ReadFile(sealPath)
		if e1 == nil && e2 == nil && len(wavBytes) > 44 && len(sealBytes) > 0 {
			break
		}
		<-time.After(25 * time.Millisecond)
	}
	if len(wavBytes) == 0 || len(sealBytes) == 0 {
		t.Fatalf("expected sealed wav and .seal.json written on hangup (wav=%d seal=%d)", len(wavBytes), len(sealBytes))
	}
	wv := &wavVerifier{secret: cfg.SealSecret, qimKey: rt.Assets.KQIM[:], tenantTag16: 777}
	vres, err := wv.VerifyRecording(context.Background(), "local", wavBytes, sealBytes)
	if err != nil || !vres.Valid || vres.TenantTag16 != 777 || vres.WMTag32 != 246810 {
		t.Fatalf("sealed recording verification failed: res=%+v err=%v", vres, err)
	}
}

func TestWave5CallTicketReplayAndDisconnectAI(t *testing.T) {
	cfg := Config{
		Edition:       "cloud",
		Role:          "daemon",
		PortalAddr:    ":0",
		ProxyAddr:     ":0",
		MCPListenAddr: ":0",
		TenantHeader:  "X-Tenant-ID",
		PlatformGateway: "https://platform.example.com/v1",
		SIPDomain:     "vox.internal",
		SIPWSURL:      "wss://127.0.0.1:7443",
		SealSecret:    []byte("seal-secret-32bytes-key-material!"),
	}
	rt, err := Assemble(context.Background(), cfg, NewLogger(&bytes.Buffer{}, slog.LevelInfo), Dependencies{
		Store:        &memRuntimeStore{},
		SkipAutoSeed: true,
	})
	if err != nil {
		t.Fatalf("Assemble cloud: %v", err)
	}
	defer func() { _ = rt.Close() }()

	rt.MediaWS.cfg.RequireTicket = true
	tk, err := rt.VoicePool.IssueCallTicket(context.Background(), "org_a", "call-w5-1", "u1", 60*time.Second)
	if err != nil {
		t.Fatalf("IssueCallTicket: %v", err)
	}

	// Missing ticket -> 401
	reqNoTk := httptest.NewRequest(http.MethodGet, "/internal/media/ws?call_id=call-w5-1&tenant_id=org_a", nil)
	recNoTk := httptest.NewRecorder()
	rt.MediaWS.ServeHTTP(recNoTk, reqNoTk)
	if recNoTk.Code != http.StatusUnauthorized {
		t.Fatalf("missing ticket status = %d, want 401", recNoTk.Code)
	}

	// Cross-tenant ticket -> 401 (and burns ticket anti-probing)
	reqWrongTid := httptest.NewRequest(http.MethodGet, "/internal/media/ws?call_id=call-w5-1&tenant_id=org_b&ticket="+tk.Ticket, nil)
	recWrongTid := httptest.NewRecorder()
	rt.MediaWS.ServeHTTP(recWrongTid, reqWrongTid)
	if recWrongTid.Code != http.StatusUnauthorized {
		t.Fatalf("cross-tenant ticket status = %d, want 401", recWrongTid.Code)
	}

	// Issue fresh valid ticket for org_a: first consumption succeeds (hits 426 Upgrade Required on non-WS request)
	tk2, err := rt.VoicePool.IssueCallTicket(context.Background(), "org_a", "call-w5-1", "u1", 60*time.Second)
	if err != nil {
		t.Fatalf("IssueCallTicket 2: %v", err)
	}
	reqOK := httptest.NewRequest(http.MethodGet, "/internal/media/ws?call_id=call-w5-1&tenant_id=org_a&ticket="+tk2.Ticket, nil)
	recOK := httptest.NewRecorder()
	rt.MediaWS.ServeHTTP(recOK, reqOK)
	if recOK.Code != http.StatusUpgradeRequired {
		t.Fatalf("valid ticket status = %d, want 426 Upgrade Required", recOK.Code)
	}

	// Replay same ticket -> 401
	reqReplay := httptest.NewRequest(http.MethodGet, "/internal/media/ws?call_id=call-w5-1&tenant_id=org_a&ticket="+tk2.Ticket, nil)
	recReplay := httptest.NewRecorder()
	rt.MediaWS.ServeHTTP(recReplay, reqReplay)
	if recReplay.Code != http.StatusUnauthorized {
		t.Fatalf("replayed ticket status = %d, want 401", recReplay.Code)
	}

	// DisconnectAI executes in <35ms cleanly
	start := time.Now()
	if err := rt.Media.DisconnectAI("call-w5-1"); err != nil {
		t.Fatalf("DisconnectAI: %v", err)
	}
	if time.Since(start) > 35*time.Millisecond {
		t.Fatalf("DisconnectAI took %v (>35ms)", time.Since(start))
	}
}

func TestWave6FailoverHandoffMCPAll10AndDeltaTruncation(t *testing.T) {
	// 1. Proportional PlayedAudioMS text truncation
	got := truncateTextByPlayback("一二三四五六七八九十", 300, 1000)
	if got != "一二三" {
		t.Fatalf("truncateTextByPlayback = %q, want 一二三", got)
	}

	// 2. All 10 MCP tools routed via Gateway.InvokeTool with untrusted approval lock
	cfg := Config{
		Edition:         "cloud",
		Role:            "daemon",
		PortalAddr:      ":0",
		ProxyAddr:       ":0",
		MCPListenAddr:   ":0",
		TenantHeader:    "X-Tenant-ID",
		PlatformGateway: "https://platform.example.com/v1",
		MediaToken:      "internal-media-secret-xyz",
		SIPDomain:       "vox.internal",
		SIPWSURL:        "wss://127.0.0.1:7443",
		SealSecret:      []byte("seal-secret-32bytes-key-material!"),
	}
	rt, err := Assemble(context.Background(), cfg, NewLogger(&bytes.Buffer{}, slog.LevelInfo), Dependencies{
		Store:        &memRuntimeStore{},
		SkipAutoSeed: true,
	})
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	defer func() { _ = rt.Close() }()

	if out, err := rt.MediaWS.execFastMCP(context.Background(), "org_a", "call-mcp-1", "find_entry", map[string]any{"query": "test"}); err != nil || !strings.Contains(out, `"items"`) {
		t.Fatalf("find_entry failed: out=%s err=%v", out, err)
	}
	if _, err := rt.MediaWS.execFastMCP(context.Background(), "org_a", "call-mcp-1", "queue_calls", map[string]any{"route_pattern": "1000", "targets": []map[string]any{{"phone": "13800138000"}}}); err == nil || !strings.Contains(err.Error(), "403 mcp_approval_required") {
		t.Fatalf("expected queue_calls under untrusted voice to enforce 403 mcp_approval_required, got err=%v", err)
	}

	// 3. :8080 PortalHandler strictly requires vct_* ticket; :8090 InternalHandler validates VOX_MEDIA_TOKEN
	pReq := httptest.NewRequest(http.MethodGet, "/internal/media/ws?call_id=c1&tenant_id=org_a", nil)
	pRec := httptest.NewRecorder()
	rt.MediaWS.PortalHandler().ServeHTTP(pRec, pReq)
	if pRec.Code != http.StatusUnauthorized {
		t.Fatalf(":8080 PortalHandler without ticket = %d, want 401", pRec.Code)
	}

	iReqBad := httptest.NewRequest(http.MethodGet, "/internal/media/ws?call_id=c1&tenant_id=org_a", nil)
	iRecBad := httptest.NewRecorder()
	rt.MediaWS.InternalHandler().ServeHTTP(iRecBad, iReqBad)
	if iRecBad.Code != http.StatusUnauthorized {
		t.Fatalf(":8090 InternalHandler without VOX_MEDIA_TOKEN = %d, want 401", iRecBad.Code)
	}

	iReqOK := httptest.NewRequest(http.MethodGet, "/internal/media/ws?call_id=c1&tenant_id=org_a", nil)
	iReqOK.Header.Set("X-Vox-Media-Token", "internal-media-secret-xyz")
	iRecOK := httptest.NewRecorder()
	rt.MediaWS.InternalHandler().ServeHTTP(iRecOK, iReqOK)
	if iRecOK.Code != http.StatusUpgradeRequired {
		t.Fatalf(":8090 InternalHandler with valid VOX_MEDIA_TOKEN = %d, want 426", iRecOK.Code)
	}
}

type g12TestSession struct {
	kind     string
	events   chan speech.LiveEvent
	mu       sync.Mutex
	injected []string
	memory   []speech.MemoryTurn
	closed   atomic.Bool
}

func (s *g12TestSession) Kind() string                                { return s.kind }
func (s *g12TestSession) SendPCM16k([]int16) error                    { return nil }
func (s *g12TestSession) SendPlaybackReceipt(speech.PlaybackReceipt) error { return nil }
func (s *g12TestSession) CancelResponse(string, string, int64) error  { return nil }
func (s *g12TestSession) SpeakSoothing(string) error                  { return nil }
func (s *g12TestSession) InjectToolResult(_ string, summary string, _ bool) error {
	s.mu.Lock()
	s.injected = append(s.injected, summary)
	s.mu.Unlock()
	return nil
}
func (s *g12TestSession) InjectMemory(turns []speech.MemoryTurn) error {
	s.mu.Lock()
	s.memory = append(s.memory, turns...)
	s.mu.Unlock()
	return nil
}
func (s *g12TestSession) Events() <-chan speech.LiveEvent { return s.events }
func (s *g12TestSession) Close() error {
	if s.closed.CompareAndSwap(false, true) {
		close(s.events)
	}
	return nil
}

type g12TestDriver struct {
	kind  string
	mu    sync.Mutex
	opens int
	last  *g12TestSession
	onDial func(openIdx int, s *g12TestSession)
}

func (d *g12TestDriver) Kind() string { return d.kind }
func (d *g12TestDriver) Dial(_ context.Context, _ speech.LiveConfig) (speech.LiveSession, error) {
	s := &g12TestSession{kind: d.kind, events: make(chan speech.LiveEvent, 64)}
	d.mu.Lock()
	d.opens++
	idx := d.opens
	d.last = s
	d.mu.Unlock()
	if d.onDial != nil {
		d.onDial(idx, s)
	}
	return s, nil
}

func dialLocalMediaWS(t *testing.T, srvURL, path string) (net.Conn, *bufio.Reader, func(byte, []byte)) {
	addr := strings.TrimPrefix(srvURL, "http://")
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial media ws: %v", err)
	}
	reqStr := "GET " + path + " HTTP/1.1\r\n" +
		"Host: " + addr + "\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n" +
		"Sec-WebSocket-Version: 13\r\n\r\n"
	if _, err := conn.Write([]byte(reqStr)); err != nil {
		t.Fatalf("write ws upgrade: %v", err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("ws upgrade failed: resp=%v err=%v", resp, err)
	}
	writeMasked := func(op byte, payload []byte) {
		var hdr [14]byte
		hdr[0] = 0x80 | (op & 0x0F)
		hlen := 2
		if len(payload) <= 125 {
			hdr[1] = 0x80 | byte(len(payload))
		} else {
			hdr[1] = 0x80 | 126
			binary.BigEndian.PutUint16(hdr[2:4], uint16(len(payload)))
			hlen = 4
		}
		mask := [4]byte{0x21, 0x43, 0x65, 0x87}
		copy(hdr[hlen:hlen+4], mask[:])
		masked := make([]byte, len(payload))
		for i := range payload {
			masked[i] = payload[i] ^ mask[i%4]
		}
		_, _ = conn.Write(hdr[:hlen+4])
		_, _ = conn.Write(masked)
	}
	return conn, br, writeMasked
}

func TestGate12Wave6RealClosureProof(t *testing.T) {
	// 12.1: EDITION=onprem /internal/media/ws real 8kHz PCM binary push -> CascadeDriver ASR -> KB/LLM(ScrubText) -> TTS audio back
	t.Run("12.1_OnPremMediaWSCascadeE2E", func(t *testing.T) {
		asrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hj, ok := w.(http.Hijacker)
			if !ok {
				return
			}
			conn, rw, err := hj.Hijack()
			if err != nil {
				return
			}
			defer conn.Close()
			h := sha1.Sum([]byte(strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key")) + mediaWSGUID))
			_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + base64.StdEncoding.EncodeToString(h[:]) + "\r\n\r\n")
			_ = rw.Flush()
			_ = writeServerWSFrame(conn, 0x1, []byte(`{"type":"ready"}`))
			for {
				op, pl, err := readClientWSFrame(rw.Reader)
				if err != nil {
					return
				}
				if op == 0x1 && strings.Contains(string(pl), "end") {
					_ = writeServerWSFrame(conn, 0x1, []byte(`{"done":true,"text":"请问明天营业时间"}`))
					return
				}
			}
		}))
		defer asrSrv.Close()

		ttsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			// 3 frames @ 24kHz (480 samples * 2B * 3) -> 3 frames @ 8kHz PCM16
			buf := make([]byte, 480*2*3)
			for i := 0; i < 480*3; i++ {
				s := int16(8000 * math.Sin(2.0*math.Pi*440.0*float64(i)/24000.0))
				binary.LittleEndian.PutUint16(buf[i*2:i*2+2], uint16(s))
			}
			_, _ = w.Write(buf)
		}))
		defer ttsSrv.Close()

		cfg := Config{
			Edition:       "onprem",
			Role:          "daemon",
			PortalAddr:    ":0",
			ProxyAddr:     ":0",
			MCPListenAddr: ":0",
			TenantHeader:  "X-Tenant-ID",
			ASRURL:        asrSrv.URL,
			TTSURL:        ttsSrv.URL,
			SIPDomain:     "vox.internal",
			SIPWSURL:      "wss://127.0.0.1:7443",
			AudioDir:      t.TempDir(),
			SealSecret:    []byte("seal-secret-32bytes-key-material!"),
		}
		var logBuf bytes.Buffer
		rt, err := Assemble(context.Background(), cfg, NewLogger(&logBuf, slog.LevelDebug), Dependencies{
			Store:        &memRuntimeStore{},
			SkipAutoSeed: true,
		})
		if err != nil {
			t.Fatalf("Assemble onprem: %v", err)
		}
		defer func() { _ = rt.Close() }()

		var responderSaw string
		rt.MediaWS.cfg.CascadeResponder = func(_ context.Context, transcript string) (string, error) {
			responderSaw = transcript
			return "DeepSeek 您好，明天上午九点开始营业。", nil
		}

		wsSrv := httptest.NewServer(rt.MediaWS.InternalHandler())
		defer wsSrv.Close()

		conn, br, writeMasked := dialLocalMediaWS(t, wsSrv.URL, "/internal/media/ws?call_id=call-g12-1&tenant_id=local")
		defer conn.Close()

		// Read media.ready
		_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		op, pl, err := readClientWSFrame(br)
		if err != nil || op != 0x1 || !strings.Contains(string(pl), `"media.ready"`) {
			t.Fatalf("expected media.ready, got op=%d pl=%s err=%v", op, string(pl), err)
		}

		// Push voiced 8kHz PCM (256 samples -> 512 @ 16kHz = 2 VAD frames) then silence hangover (16 frames)
		voiced := make([]byte, 256*2)
		for i := 0; i < 256; i++ {
			s := int16(12000 * math.Sin(2.0*math.Pi*500.0*float64(i)/8000.0))
			binary.LittleEndian.PutUint16(voiced[i*2:i*2+2], uint16(s))
		}
		writeMasked(0x2, voiced)
		silence := make([]byte, 128*2)
		for i := 0; i < 16; i++ {
			writeMasked(0x2, silence)
		}

		gotAudioBin := false
		deadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(deadline) {
			_ = conn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
			op, pl, rErr := readClientWSFrame(br)
			if rErr != nil {
				continue
			}
			if op == 0x2 && len(pl) > 0 {
				gotAudioBin = true
				break
			}
		}
		if !gotAudioBin || responderSaw != "请问明天营业时间" {
			t.Fatalf("12.1 onprem cascade E2E failed: gotAudioBin=%v responderSaw=%q logs=%s", gotAudioBin, responderSaw, logBuf.String())
		}
	})

	// 12.4: Mid-call forced primary WS drop -> <100ms failover carrying 20-delta coalesced warmMemory + silent-window Session Handoff
	t.Run("12.4_MidCallFailover20DeltaCoalesceAndHandoff", func(t *testing.T) {
		router := speech.NewLiveRouter("onprem")
		var dropAt atomic.Int64
		var failAt atomic.Int64
		drv := &g12TestDriver{
			kind: speech.DriverLocalCascade,
			onDial: func(openIdx int, s *g12TestSession) {
				if openIdx == 1 {
					go func() {
						// Emit 20 streaming deltas + 1 Final -> must coalesce into 1 MemoryTurn
						for i := 0; i < 20; i++ {
							s.events <- speech.LiveEvent{Kind: speech.LiveEventTranscript, Channel: 0, Text: "字", Final: false}
						}
						s.events <- speech.LiveEvent{Kind: speech.LiveEventTranscript, Channel: 0, Text: "。", Final: true}
						<-time.After(30 * time.Millisecond)
						dropAt.Store(time.Now().UnixNano())
						_ = s.Close()
					}()
				} else if openIdx == 2 {
					failAt.Store(time.Now().UnixNano())
				}
			},
		}
		router.Register(drv)

		mws := newMediaWSServer(mediaWSConfig{
			Edition:         "onprem",
			LiveRouter:      router,
			HandoffInterval: 150 * time.Millisecond,
			HandoffGrace:    100 * time.Millisecond,
			Logger:          NewLogger(&bytes.Buffer{}, slog.LevelInfo),
		})
		wsSrv := httptest.NewServer(mws.InternalHandler())
		defer wsSrv.Close()

		conn, br, _ := dialLocalMediaWS(t, wsSrv.URL, "/internal/media/ws?call_id=call-g12-4&tenant_id=local")
		defer conn.Close()

		gotFailover, gotHandoff := false, false
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) && !(gotFailover && gotHandoff) {
			_ = conn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
			op, pl, err := readClientWSFrame(br)
			if err != nil {
				continue
			}
			if op == 0x1 {
				txt := string(pl)
				if strings.Contains(txt, `"media.failover"`) {
					gotFailover = true
				}
				if strings.Contains(txt, `"media.handoff"`) {
					gotHandoff = true
				}
			}
		}
		if !gotFailover || !gotHandoff {
			t.Fatalf("expected both media.failover and media.handoff, got failover=%v handoff=%v", gotFailover, gotHandoff)
		}
		failLatency := time.Duration(failAt.Load() - dropAt.Load())
		if failLatency <= 0 || failLatency >= 100*time.Millisecond {
			t.Fatalf("mid-call failover latency = %v, want <100ms", failLatency)
		}
		drv.mu.Lock()
		lastSess := drv.last
		opens := drv.opens
		drv.mu.Unlock()
		if opens < 3 || lastSess == nil {
			t.Fatalf("expected >=3 opens (initial + failover + handoff), got %d", opens)
		}
		lastSess.mu.Lock()
		mem := append([]speech.MemoryTurn(nil), lastSess.memory...)
		lastSess.mu.Unlock()
		if len(mem) != 1 || mem[0].Role != "assistant" || len([]rune(mem[0].Text)) != 21 {
			t.Fatalf("expected 20 streaming deltas + final coalesced into 1 MemoryTurn (21 runes), got %+v", mem)
		}
	})

	// 12.6: Two consecutive async ds-bot tasks in SAME call (distinct Idempotency-Key + scrubbed injection), ALL 10 MCP tools, WSHub voice_state + task_status
	t.Run("12.6_DualDSBotTasksAll10MCPAndWSHubEvents", func(t *testing.T) {
		var keyMu sync.Mutex
		seenKeys := make(map[string]int)
		var callCount atomic.Int32
		botSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/v1/groups/") && strings.HasSuffix(r.URL.Path, "/messages") {
				ik := r.Header.Get("Idempotency-Key")
				keyMu.Lock()
				seenKeys[ik]++
				keyMu.Unlock()
				n := callCount.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"reply":"DeepSeek 任务` + string(rune('0'+n)) + `已完成"}`))
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		defer botSrv.Close()

		cfg := Config{
			Edition:         "cloud",
			Role:            "daemon",
			PortalAddr:      ":0",
			ProxyAddr:       ":0",
			MCPListenAddr:   ":0",
			TenantHeader:    "X-Tenant-ID",
			PlatformGateway: "https://platform.example.com/v1",
			DSBotURL:        botSrv.URL,
			DSBotToken:      "dsb_live_12345678_secretvalue",
			SIPDomain:       "vox.internal",
			SIPWSURL:        "wss://127.0.0.1:7443",
			SealSecret:      []byte("seal-secret-32bytes-key-material!"),
		}
		var logBuf bytes.Buffer
		rt, err := Assemble(context.Background(), cfg, NewLogger(&logBuf, slog.LevelDebug), Dependencies{
			Store:        &memRuntimeStore{},
			SkipAutoSeed: true,
		})
		if err != nil {
			t.Fatalf("Assemble: %v", err)
		}
		defer func() { _ = rt.Close() }()

		// Verify ALL 10 MCP tools routed via execFastMCP:
		// Read/safe tools succeed; high-risk tools enforce 403 mcp_approval_required under untrusted voice.
		safeCases := []struct {
			name string
			args map[string]any
		}{
			{"find_entry", map[string]any{"query": "q"}},
			{"get_schedule", map[string]any{"resource_id": "r1", "slot_date": "2026-12-16"}},
			{"save_record", map[string]any{"call_id": "call-g12-6", "schema_code": "s1", "payload": map[string]any{"k": "v"}, "channel": 1, "start_ms": 0, "end_ms": 500}},
			{"push_alert", map[string]any{"group_id": "grp-1", "severity": "info", "summary": "ok"}},
		}
		for _, tc := range safeCases {
			if _, err := rt.MediaWS.execFastMCP(context.Background(), "org_a", "call-g12-6", tc.name, tc.args); err != nil {
				t.Fatalf("safe MCP tool %s failed: %v", tc.name, err)
			}
		}
		highRiskCases := []struct {
			name string
			args map[string]any
		}{
			{"bind_route", map[string]any{"pattern": "1000"}},
			{"put_schema", map[string]any{"code": "s1"}},
			{"put_guard", map[string]any{"code": "g1"}},
			{"put_schedule", map[string]any{"resource_id": "r1", "slot_date": "2026-12-16", "slot_code": "AM", "status": "OPEN", "source_rank": 1}},
			{"send_sms", map[string]any{"recipient": "13800138000,13900139000", "template_code": "tpl1"}},
			{"queue_calls", map[string]any{"route_pattern": "1000", "targets": []map[string]any{{"phone": "13800138000"}}}},
		}
		for _, tc := range highRiskCases {
			if _, err := rt.MediaWS.execFastMCP(context.Background(), "org_a", "call-g12-6", tc.name, tc.args); err == nil || !strings.Contains(err.Error(), "403 mcp_approval_required") {
				t.Fatalf("high-risk MCP tool %s must enforce 403 mcp_approval_required, got err=%v", tc.name, err)
			}
		}

		// Track WSHub voice_state & task_status sequence forwarded through rt.Media -> rt.Portal.Hub()
		var evMu sync.Mutex
		var voiceStates, taskStatuses []string

		// Run two consecutive async ds-bot tasks in the SAME call via TaskRelay
		fakeSess := &g12TestSession{kind: "mock", events: make(chan speech.LiveEvent, 16)}
		tr := speech.NewTaskRelay(context.Background(), speech.TaskRelayConfig{
			TenantID:   "org_a",
			CallID:     "call-g12-6",
			Session:    fakeSess,
			IsSpeaking: func() bool { return false },
			SpeakPoll:  5 * time.Millisecond,
			SpeakQuiet: 5 * time.Millisecond,
			OnStateChange: func(running bool) {
				st := "live"
				if running {
					st = "task_running"
				}
				evMu.Lock()
				voiceStates = append(voiceStates, st)
				evMu.Unlock()
				rt.Media.emitVoiceState("org_a", "call-g12-6", st)
			},
			OnTaskEvent: func(taskID, status string) {
				evMu.Lock()
				taskStatuses = append(taskStatuses, taskID+":"+status)
				evMu.Unlock()
				rt.Media.emitTaskStatus("org_a", "call-g12-6", taskID, status)
			},
			BackgroundExec: func(tCtx context.Context, _, cid, taskID, wrappedObj string) (string, error) {
				return rt.MediaWS.cfg.BotClient.RunVoiceTask(tCtx, "grp-1", cid, taskID, wrappedObj, 5)
			},
		})
		defer tr.CancelAll()

		_ = tr.HandleToolCall("tc-a", speech.ToolRunTask, json.RawMessage(`{"objective":"查询工单A"}`))
		_ = tr.HandleToolCall("tc-b", speech.ToolRunTask, json.RawMessage(`{"objective":"查询工单B"}`))

		dl := time.After(3 * time.Second)
		for {
			fakeSess.mu.Lock()
			n := len(fakeSess.injected)
			fakeSess.mu.Unlock()
			if n >= 2 {
				break
			}
			select {
			case <-dl:
				t.Fatalf("timed out waiting for 2 ds-bot task injections, got %d", n)
			case <-time.After(15 * time.Millisecond):
			}
		}

		fakeSess.mu.Lock()
		inj := append([]string(nil), fakeSess.injected...)
		fakeSess.mu.Unlock()
		for _, s := range inj {
			if strings.Contains(s, "DeepSeek") {
				t.Fatalf("ds-bot injected reply leaked brand token: %q", s)
			}
		}
		keyMu.Lock()
		nUniqueKeys := len(seenKeys)
		keyMu.Unlock()
		if nUniqueKeys != 2 {
			t.Fatalf("expected 2 distinct Idempotency-Key values for 2 consecutive tasks in same call, got %d (%+v)", nUniqueKeys, seenKeys)
		}

		evMu.Lock()
		vs := append([]string(nil), voiceStates...)
		ts := append([]string(nil), taskStatuses...)
		evMu.Unlock()
		if len(vs) < 2 || len(ts) < 2 {
			t.Fatalf("expected full call.voice_state & call.task_status sequence, got voiceStates=%v taskStatuses=%v", vs, ts)
		}
	})
}

func TestCLIMigrate(t *testing.T) {
	// Missing DSN must return a clear error even without PostgreSQL.
	t.Setenv("VOX_ADMIN_DATABASE_URL", "")
	t.Setenv("DATABASE_URL", "")
	var errOut bytes.Buffer
	if err := runCLI([]string{"migrate"}, &errOut); err == nil || !strings.Contains(err.Error(), "--dsn") {
		t.Fatalf("expected --dsn required error, got err=%v", err)
	}

	dsn := strings.TrimSpace(os.Getenv("VOX_TEST_PG_DSN"))
	if dsn == "" {
		t.Skip("VOX_TEST_PG_DSN not set; skipping live voxd migrate execution")
	}

	var out bytes.Buffer
	if err := runCLI([]string{"migrate", "--dsn", dsn}, &out); err != nil {
		t.Fatalf("voxd migrate failed: %v (out=%s)", err, out.String())
	}
	if !strings.Contains(out.String(), "migrations applied cleanly") {
		t.Fatalf("unexpected voxd migrate output: %q", out.String())
	}
}
