package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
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
