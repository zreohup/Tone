package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoggerAddSourceAndCredentialPhoneRedaction(t *testing.T) {
	var buf bytes.Buffer
	logger := NewLogger(&buf, slog.LevelDebug)

	rawPhone1 := "13812345678"
	rawPhone2 := "+8613987654321"
	rawSK := "sk-live-9988776655443322"
	rawDSB := "dsb_live_a1b2c3d4_topsecretvalue999"
	rawJWT := "eyJhbGciOiJIUzI1NiJ9.payload.signature"
	rawAPIKey := "wk_secret_key_should_never_leak"
	rawWebhookSecret := "whsec_ultra_private_001"
	rawAccessToken := "vst_tenant_session_888"

	logger.Info(
		"dialing "+rawPhone1+" with fallback "+rawPhone2+" auth Bearer "+rawJWT+" and "+rawSK+" via "+rawDSB,
		slog.String("weknora_api_key", rawAPIKey),
		slog.String("accessToken", rawAccessToken),
		slog.Group("signing",
			slog.String("hmac_secret", rawWebhookSecret),
			slog.String("callee_note", "contact "+rawPhone1),
		),
		slog.Any("err", errors.New("upstream rejected token=raw_inline_tok_77 for "+rawPhone2)),
	)

	output := buf.String()
	if output == "" {
		t.Fatal("expected non-empty JSON log line")
	}

	var parsed map[string]any
	if err := json.Unmarshal(buf.Bytes(), &parsed); err != nil {
		t.Fatalf("log output is not valid JSON: %v\nraw=%s", err, output)
	}

	srcMap, ok := parsed["source"].(map[string]any)
	if !ok || srcMap["file"] == "" || srcMap["line"] == nil {
		t.Fatalf("expected AddSource metadata in log output, got: %v", parsed["source"])
	}

	forbiddenPlaintexts := []string{
		rawPhone1,
		rawPhone2,
		"13987654321",
		rawSK,
		rawDSB,
		rawJWT,
		rawAPIKey,
		rawWebhookSecret,
		rawAccessToken,
		"raw_inline_tok_77",
	}
	for _, secret := range forbiddenPlaintexts {
		if strings.Contains(output, secret) {
			t.Fatalf("sensitive value %q leaked in log output:\n%s", secret, output)
		}
	}

	if !strings.Contains(output, "138****5678") {
		t.Fatalf("expected masked phone 138****5678 in log output:\n%s", output)
	}
}

func TestDiagLogRingBoundedEvictionAndRedaction(t *testing.T) {
	var buf bytes.Buffer
	logger, ring := NewLoggerWithRing(&buf, slog.LevelDebug)
	if ring == nil || LogRingFromHandler(logger.Handler()) != ring {
		t.Fatal("expected LogRingFromHandler to return shared DiagLogRing")
	}

	// INFO/DEBUG entries must NOT enter DiagLogRing.
	logger.Debug("debug noise sk-1111111111")
	logger.Info("info noise Bearer eyJabc")
	if got := ring.Snapshot(0); len(got) != 0 {
		t.Fatalf("expected 0 ring entries for debug/info, got %d", len(got))
	}

	// WithAttrs and WithGroup must share the exact same *DiagLogRing and scrub attrs.
	child := logger.With(slog.String("call_id", "call-1"), slog.String("api_key", "sk-child-secret")).WithGroup("sip")
	child.Warn(`auth failed {"access_token":"tok_json_999","password":"my_secret_pwd"} refresh=vrt_refresh_secret_111 phone=13812345678`,
		slog.String("detail", "Bearer eyJhbGciOiJFZERTQSJ9.abc sk-test987654 dsb_live_12345678_secret"),
	)

	snap := ring.Snapshot(0)
	if len(snap) != 1 {
		t.Fatalf("expected 1 WARN entry in ring, got %d", len(snap))
	}
	e := snap[0]
	if e.Level != "WARN" || e.TimeUTC == "" || !strings.Contains(e.Source, "log_test.go:") {
		t.Fatalf("unexpected ring metadata: %+v", e)
	}
	rawSnap, _ := json.Marshal(e)
	for _, secret := range []string{"tok_json_999", "my_secret_pwd", "vrt_refresh_secret_111", "13812345678", "eyJhbGciOiJFZERTQSJ9", "sk-test987654", "dsb_live_12345678_secret", "sk-child-secret"} {
		if strings.Contains(string(rawSnap), secret) {
			t.Fatalf("secret %q leaked in DiagLogRing entry: %s", secret, string(rawSnap))
		}
	}
	if e.Attrs["api_key"] != "[REDACTED]" {
		t.Fatalf("expected api_key redacted, got %q", e.Attrs["api_key"])
	}
	if !strings.Contains(e.Message, "138****5678") {
		t.Fatalf("expected masked phone in ring message, got %q", e.Message)
	}

	// Verify 50-entry eviction and newest-last ordering.
	for i := 0; i < 65; i++ {
		logger.Error("err-"+string(rune('A'+(i%26))), slog.Int("seq", i))
	}
	snap50 := ring.Snapshot(0)
	if len(snap50) != 50 {
		t.Fatalf("expected max 50 entries in ring, got %d", len(snap50))
	}
	if snap50[0].Attrs["seq"] != "15" || snap50[49].Attrs["seq"] != "64" {
		t.Fatalf("expected oldest=15 newest=64 after eviction, got first=%v last=%v", snap50[0].Attrs["seq"], snap50[49].Attrs["seq"])
	}
	if last3 := ring.Snapshot(3); len(last3) != 3 || last3[0].Attrs["seq"] != "62" || last3[2].Attrs["seq"] != "64" {
		t.Fatalf("unexpected Snapshot(3): %+v", last3)
	}

	// Verify < 64 KB hard byte bound even under large messages + 8 large attrs.
	bigMsg := strings.Repeat("X", 2048)
	bigAttr := strings.Repeat("Y", 1024)
	for i := 0; i < 60; i++ {
		logger.Error(bigMsg,
			slog.String("a1", bigAttr),
			slog.String("a2", bigAttr),
			slog.String("a3", bigAttr),
			slog.String("a4", bigAttr),
			slog.String("a5", bigAttr),
			slog.String("a6", bigAttr),
			slog.String("a7", bigAttr),
			slog.String("a8", bigAttr),
			slog.String("a9", bigAttr),
		)
	}
	if ring.TotalBytes() > 60*1024 || ring.TotalBytes() >= 64*1024 {
		t.Fatalf("DiagLogRing exceeded <64KB bound: %d bytes", ring.TotalBytes())
	}
	bounded := ring.Snapshot(0)
	if len(bounded) == 0 || len(bounded) > 50 {
		t.Fatalf("unexpected bounded entry count: %d", len(bounded))
	}
	if len(bounded[0].Message) > 512 || len(bounded[0].Attrs) > 8 {
		t.Fatalf("entry exceeded per-entry caps: msgLen=%d attrs=%d", len(bounded[0].Message), len(bounded[0].Attrs))
	}
}

func TestEditionConfigAndRuntimeAssembly(t *testing.T) {
	dshDir := t.TempDir()
	profileDir := filepath.Join(dshDir, "profiles", "web")
	if err := os.MkdirAll(profileDir, 0o755); err != nil {
		t.Fatalf("mkdir profile: %v", err)
	}
	patchYAML := `- id: llm-pi-ai
  config:
    providers:
      strata:
        api: openai-completions
        baseURL: http://127.0.0.1:8000/v1
        models:
          - id: Qwen4-35B-A3B
- id: agent-default-model
  config:
    provider: strata
    model: Qwen4-35B-A3B
`
	if err := os.WriteFile(filepath.Join(profileDir, "cordis.patch.yml"), []byte(patchYAML), 0o600); err != nil {
		t.Fatalf("write cordis.patch.yml: %v", err)
	}

	onpremEnv := map[string]string{
		"EDITION":      "onprem",
		"DSH_HOME":     dshDir,
		"TONE_PACK_DIR": filepath.Join("..", "..", "packs", "default"),
	}
	cfgOnPrem, err := LoadConfig(func(k string) string { return onpremEnv[k] })
	if err != nil {
		t.Fatalf("LoadConfig onprem error: %v", err)
	}
	if cfgOnPrem.MCPListenAddr != ":8090" {
		t.Fatalf("default MCPListenAddr = %q, want :8090", cfgOnPrem.MCPListenAddr)
	}

	var logBuf bytes.Buffer
	rt, err := Assemble(context.Background(), cfgOnPrem, NewLogger(&logBuf, slog.LevelInfo), Dependencies{})
	if err != nil {
		t.Fatalf("Assemble onprem error: %v", err)
	}
	defer func() {
		if closeErr := rt.Close(); closeErr != nil {
			t.Errorf("close runtime: %v", closeErr)
		}
	}()
	if rt.LLM == nil {
		t.Fatal("expected DSHSource initialized from DSH_HOME on onprem edition")
	}
	routes, err := rt.LLM.Routes(context.Background())
	if err != nil || len(routes) == 0 || routes[0].Model != "Qwen4-35B-A3B" {
		t.Fatalf("unexpected DSH routes: %+v err=%v", routes, err)
	}

	// Cloud edition requires PLATFORM_GATEWAY_URL and constructs PlatformSource.
	if _, err := LoadConfig(func(k string) string {
		if k == "EDITION" {
			return "cloud"
		}
		return ""
	}); err == nil {
		t.Fatal("expected cloud edition without PLATFORM_GATEWAY_URL to fail validation")
	}

	cloudEnv := map[string]string{
		"EDITION":              "cloud",
		"PLATFORM_GATEWAY_URL": "https://platform.example.com/v1",
	}
	cfgCloud, err := LoadConfig(func(k string) string { return cloudEnv[k] })
	if err != nil {
		t.Fatalf("LoadConfig cloud error: %v", err)
	}
	if cfgCloud.PlatformGateway != "https://platform.example.com/v1" || cfgCloud.Edition != "cloud" {
		t.Fatalf("unexpected cloud config: %+v", cfgCloud)
	}
}
