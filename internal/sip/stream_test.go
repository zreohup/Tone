package sip

import (
	"encoding/xml"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFreeSwitchXMLInboundMediaStreamConfig(t *testing.T) {
	xmlPath := filepath.Join("..", "..", "deploy", "onprem", "freeswitch.xml")
	raw, err := os.ReadFile(xmlPath)
	if err != nil {
		t.Fatalf("read freeswitch.xml: %v", err)
	}

	var doc any
	if err := xml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("freeswitch.xml is not valid XML: %v", err)
	}

	content := string(raw)
	required := []string{
		`data="tone_tenant_id=local"`,
		`direction=inbound`,
		`caller=${caller_id_number}`,
		`callee=${destination_number}`,
		`call_id=${uuid}`,
		`tenant_id=${tone_tenant_id}`,
		`application="uuid_audio_stream"`,
	}
	for _, needle := range required {
		if !strings.Contains(content, needle) {
			t.Errorf("freeswitch.xml missing required directive %q", needle)
		}
	}

	tenantFallbackIdx := strings.Index(content, `data="tone_tenant_id=local"`)
	streamActionIdx := strings.Index(content, `application="uuid_audio_stream"`)
	if tenantFallbackIdx < 0 || streamActionIdx < 0 || tenantFallbackIdx > streamActionIdx {
		t.Fatalf("tone_tenant_id=local fallback must appear before uuid_audio_stream")
	}
}

func TestBuildMediaStreamURL(t *testing.T) {
	t.Run("defaults and omits empty optional params", func(t *testing.T) {
		got := BuildMediaStreamURL("", MediaStreamParams{
			CallID: "call-001",
		})
		u, err := url.Parse(got)
		if err != nil {
			t.Fatalf("url.Parse(%q): %v", got, err)
		}
		if u.Scheme != "ws" || u.Host != "toned:8090" || u.Path != "/internal/media/ws" {
			t.Fatalf("unexpected base URL: %q", got)
		}
		q := u.Query()
		if q.Get("call_id") != "call-001" {
			t.Errorf("call_id = %q, want call-001", q.Get("call_id"))
		}
		if q.Get("tenant_id") != "local" {
			t.Errorf("tenant_id = %q, want local", q.Get("tenant_id"))
		}
		if q.Get("direction") != "outbound" {
			t.Errorf("direction = %q, want outbound", q.Get("direction"))
		}
		for _, omitted := range []string{"caller", "callee", "route_id", "trunk_id", "entry_id", "batch_id", "dept_id", "media_token"} {
			if q.Has(omitted) {
				t.Errorf("expected %q to be omitted, got %q", omitted, q.Get(omitted))
			}
		}
	})

	t.Run("full outbound params with url encoding", func(t *testing.T) {
		got := BuildMediaStreamURL("wss://127.0.0.1:8090/internal/media/ws", MediaStreamParams{
			CallID:    "0193c5c0-2222-7000-8000-000000000123",
			TenantID:  "org_alpha",
			Direction: "outbound",
			Caller:    "+861088886666",
			Callee:    "+8613800138000",
			RouteID:   "rt_01",
			TrunkID:   "trk_01",
			EntryID:   "ent_01",
			BatchID:   "bat_01",
			DeptID:    "dpt_01",
			Token:     "tok_secret_xyz",
		})
		u, err := url.Parse(got)
		if err != nil {
			t.Fatalf("url.Parse(%q): %v", got, err)
		}
		q := u.Query()
		want := map[string]string{
			"call_id":     "0193c5c0-2222-7000-8000-000000000123",
			"tenant_id":   "org_alpha",
			"direction":   "outbound",
			"caller":      "+861088886666",
			"callee":      "+8613800138000",
			"route_id":    "rt_01",
			"trunk_id":    "trk_01",
			"entry_id":    "ent_01",
			"batch_id":    "bat_01",
			"dept_id":     "dpt_01",
			"media_token": "tok_secret_xyz",
		}
		for k, w := range want {
			if q.Get(k) != w {
				t.Errorf("query[%q] = %q, want %q", k, q.Get(k), w)
			}
		}
	})
}

func TestBuildOutboundAnswerExec(t *testing.T) {
	implicit := BuildOutboundAnswerExec("", MediaStreamParams{
		TenantID: "org_a",
		Caller:   "01088886666",
		Callee:   "13800138000",
	})
	if !strings.HasPrefix(implicit, "uuid_audio_stream ${uuid} start ws://toned:8090/internal/media/ws?") {
		t.Fatalf("unexpected implicit exec: %q", implicit)
	}
	if !strings.HasSuffix(implicit, " mono 8k") {
		t.Fatalf("missing mono 8k suffix: %q", implicit)
	}
	if !strings.Contains(implicit, "call_id=${uuid}") {
		t.Fatalf("expected literal call_id=${uuid} in %q", implicit)
	}

	explicit := BuildOutboundAnswerExec("", MediaStreamParams{
		CallID:   "call_999",
		TenantID: "org_a",
		Caller:   "01088886666",
		Callee:   "13800138000",
		RouteID:  "rt_1",
		TrunkID:  "trk_1",
		EntryID:  "ent_1",
		BatchID:  "bat_1",
	})
	if !strings.HasPrefix(explicit, "uuid_audio_stream call_999 start ws://toned:8090/internal/media/ws?") {
		t.Fatalf("unexpected explicit exec: %q", explicit)
	}
	for _, needle := range []string{
		"call_id=call_999",
		"tenant_id=org_a",
		"direction=outbound",
		"caller=01088886666",
		"callee=13800138000",
		"route_id=rt_1",
		"trunk_id=trk_1",
		"entry_id=ent_1",
		"batch_id=bat_1",
	} {
		if !strings.Contains(explicit, needle) {
			t.Errorf("explicit exec missing %q: %q", needle, explicit)
		}
	}
}

func TestBuildOutboundDialVarsAndRedaction(t *testing.T) {
	base := map[string]string{
		"ignore_early_media": "true",
		"sip_auth_username":  "gw_user",
	}
	params := MediaStreamParams{
		CallID:   "0193c5c0-4444-7000-8000-000000000444",
		TenantID: "org_beta",
		Caller:   "01066668888",
		Callee:   "13900139000",
		RouteID:  "rt_9",
		TrunkID:  "trk_9",
		EntryID:  "ent_9",
		BatchID:  "bat_9",
		DeptID:   "dpt_9",
		Token:    "MediaSecretToken42",
	}

	merged := BuildOutboundDialVars(base, "", params)

	if _, mutated := base["origination_uuid"]; mutated {
		t.Fatalf("baseVars was mutated: %+v", base)
	}
	if merged["ignore_early_media"] != "true" || merged["sip_auth_username"] != "gw_user" {
		t.Fatalf("baseVars not preserved: %+v", merged)
	}
	wantVars := map[string]string{
		"origination_uuid": "0193c5c0-4444-7000-8000-000000000444",
		"tone_call_id":      "0193c5c0-4444-7000-8000-000000000444",
		"tone_tenant_id":    "org_beta",
		"tone_direction":    "outbound",
		"tone_route_id":     "rt_9",
		"tone_trunk_id":     "trk_9",
		"tone_entry_id":     "ent_9",
		"tone_batch_id":     "bat_9",
		"tone_dept_id":      "dpt_9",
	}
	for k, w := range wantVars {
		if merged[k] != w {
			t.Errorf("merged[%q] = %q, want %q", k, merged[k], w)
		}
	}
	if !strings.Contains(merged["api_on_answer"], "uuid_audio_stream 0193c5c0-4444-7000-8000-000000000444 start ") {
		t.Fatalf("unexpected api_on_answer: %q", merged["api_on_answer"])
	}
	if !strings.Contains(merged["api_on_answer"], "dept_id=dpt_9") {
		t.Fatalf("api_on_answer missing dept_id=dpt_9: %q", merged["api_on_answer"])
	}

	dialPrefix, err := FormatDialVars(merged)
	if err != nil {
		t.Fatalf("FormatDialVars(merged): %v", err)
	}
	origCmd := "api originate " + dialPrefix + "sofia/external/13900139000@10.0.0.5:5060 &park()"
	redacted := RedactESLCommand(origCmd)
	if strings.Contains(redacted, "MediaSecretToken42") {
		t.Fatalf("media_token leaked after RedactESLCommand: %q", redacted)
	}
	if !strings.Contains(redacted, "media_token=[REDACTED]") {
		t.Fatalf("expected media_token=[REDACTED] in %q", redacted)
	}
	if !strings.Contains(redacted, "route_id=rt_9") {
		t.Fatalf("redaction truncated subsequent query params: %q", redacted)
	}
	if !strings.Contains(redacted, "tone_dept_id=dpt_9") || !strings.Contains(redacted, "dept_id=dpt_9") {
		t.Fatalf("redaction dropped dept_id metadata: %q", redacted)
	}

	redactedVars := RedactDialVars(merged)
	if redactedVars["tone_dept_id"] != "dpt_9" {
		t.Fatalf("RedactDialVars altered tone_dept_id = %q, want dpt_9", redactedVars["tone_dept_id"])
	}
	if strings.Contains(redactedVars["api_on_answer"], "MediaSecretToken42") {
		t.Fatalf("media_token leaked in RedactDialVars(api_on_answer): %q", redactedVars["api_on_answer"])
	}
	if !strings.Contains(redactedVars["api_on_answer"], "media_token=[REDACTED]") {
		t.Fatalf("expected media_token=[REDACTED] in RedactDialVars(api_on_answer): %q", redactedVars["api_on_answer"])
	}
	if !strings.Contains(redactedVars["api_on_answer"], "route_id=rt_9") {
		t.Fatalf("RedactDialVars truncated subsequent query params: %q", redactedVars["api_on_answer"])
	}
	if !strings.Contains(redactedVars["api_on_answer"], "dept_id=dpt_9") {
		t.Fatalf("RedactDialVars dropped dept_id from api_on_answer: %q", redactedVars["api_on_answer"])
	}

	noDept := BuildOutboundDialVars(nil, "", MediaStreamParams{
		CallID:   "call-no-dept",
		TenantID: "org_beta",
		DeptID:   "   ",
	})
	if _, ok := noDept["tone_dept_id"]; ok {
		t.Fatalf("expected tone_dept_id omitted for blank DeptID, got %q", noDept["tone_dept_id"])
	}
	if strings.Contains(noDept["api_on_answer"], "dept_id=") {
		t.Fatalf("expected dept_id omitted from api_on_answer for blank DeptID: %q", noDept["api_on_answer"])
	}
}

func TestBuildStreamStartCmdAndRedaction(t *testing.T) {
	cmd := BuildStreamStartCmd("call-fallback-1", "ws://127.0.0.1:8090/internal/media/ws", MediaStreamParams{
		TenantID: "org_gamma",
		Caller:   "01012345678",
		Callee:   "13700137000",
		RouteID:  "rt_fb",
		TrunkID:  "trk_fb",
		EntryID:  "ent_fb",
		BatchID:  "bat_fb",
		Token:    "FallbackSecretToken99",
	})
	if !strings.HasPrefix(cmd, "bgapi uuid_audio_stream call-fallback-1 start ws://127.0.0.1:8090/internal/media/ws?") {
		t.Fatalf("unexpected start cmd: %q", cmd)
	}
	if !strings.HasSuffix(cmd, " mono 8k") {
		t.Fatalf("missing mono 8k suffix: %q", cmd)
	}
	for _, needle := range []string{
		"call_id=call-fallback-1",
		"tenant_id=org_gamma",
		"direction=outbound",
		"caller=01012345678",
		"callee=13700137000",
		"route_id=rt_fb",
		"trunk_id=trk_fb",
		"entry_id=ent_fb",
		"batch_id=bat_fb",
	} {
		if !strings.Contains(cmd, needle) {
			t.Errorf("start cmd missing %q: %q", needle, cmd)
		}
	}

	redacted := RedactESLCommand(cmd)
	if strings.Contains(redacted, "FallbackSecretToken99") {
		t.Fatalf("token leaked after RedactESLCommand: %q", redacted)
	}
	if !strings.Contains(redacted, "media_token=[REDACTED]") {
		t.Fatalf("expected media_token=[REDACTED] in %q", redacted)
	}

	if got := BuildStreamStartCmd("bad id\n", "", MediaStreamParams{}); got != "" {
		t.Fatalf("expected empty cmd for unsafe callID, got %q", got)
	}
}
