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
		"VOX_PACK_DIR": filepath.Join("..", "..", "packs", "default"),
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
