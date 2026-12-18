package api

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"tone/internal/outbox"
	"tone/internal/store"
)

func TestBotGatewayRBACDuplicateKeyStampAndStatePruning(t *testing.T) {
	var forwardedBody string
	dsBotMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		forwardedBody = string(raw)
		var wire botWireReq
		_ = json.Unmarshal(raw, &wire)
		w.Header().Set("Content-Type", "application/json")
		if wire.Endpoint == "state" {
			_, _ = w.Write([]byte(`{
				"ok": true,
				"data": {
					"rooms": [
						{"id": "room-allowed", "name": "Ops Room", "messages": [{"attachmentId": "att-1", "roomId": "room-allowed"}]},
						{"id": "room-secret-dept", "name": "Secret Room", "secret": "TOP_SECRET_ROOM_DATA"}
					],
					"inbox": [
						{"roomId": "room-allowed", "text": "allowed msg"},
						{"groupId": "room-allowed", "text": "allowed group msg"},
						{"groupId": "room-secret-dept", "text": "LEAKED_GROUP_TEXT"},
						{"id": "msg_roomless", "text": "ROOMLESS_LEAK"},
						{"roomId": "room-secret-dept", "text": "LEAKED_INBOX_TEXT"}
					],
					"chats": {
						"dm-other": {"roomId": "room-secret-dept", "text": "LEAKED_DM"}
					}
				}
			}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true,"data":{"sent":true}}`))
	}))
	defer dsBotMock.Close()

	kv := NewMemKV(time.Now)
	onpremPortal, err := NewPortal(Config{
		Edition:         EditionOnPrem,
		KV:              kv,
		DSBotWebBaseURL: dsBotMock.URL,
	})
	if err != nil {
		t.Fatalf("NewPortal onprem: %v", err)
	}
	cloudSandbox := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var wire botWireReq
		_ = json.Unmarshal(raw, &wire)
		w.Header().Set("Content-Type", "application/json")
		if wire.Endpoint == "file-download" {
			_, _ = w.Write([]byte("CLOUD_SANDBOX_FILE_BYTES"))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer cloudSandbox.Close()
	sbHost, sbPortStr, _ := net.SplitHostPort(strings.TrimPrefix(cloudSandbox.URL, "http://"))
	var sbPort int
	for _, ch := range sbPortStr {
		sbPort = sbPort*10 + int(ch-'0')
	}
	sockDir, err := os.MkdirTemp("", "tonesb-*")
	if err != nil {
		t.Fatalf("mkdir short sock dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "r.sock")
	unixLn, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix sock: %v", err)
	}
	defer unixLn.Close()
	go func() {
		srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"tenant_id":"local","ip":"` + sbHost + `","port":` + strconvI64(int64(sbPort)) + `}`))
		})}
		_ = srv.Serve(unixLn)
	}()

	cloudPortal, err := NewPortal(Config{
		Edition:         EditionCloud,
		KV:              kv,
		DSBotWebBaseURL: dsBotMock.URL,
		Runner:          outbox.NewRunnerClient(sockPath),
	})
	if err != nil {
		t.Fatalf("NewPortal cloud: %v", err)
	}

	priv, pubDER, _, _ := genDeviceKeypair(t)
	pubSum := sha256.Sum256(pubDER)
	jkt := base64.RawURLEncoding.EncodeToString(pubSum[:])
	_ = kv.Set(context.Background(), "tone:devpub:local:dev_bot", base64.StdEncoding.EncodeToString(pubDER), time.Hour)
	_ = kv.Set(context.Background(), "tone:urooms:local:usr_agent", "room-allowed", time.Hour)
	_ = kv.Set(context.Background(), "tone:uname:local:usr_agent", "Alice|alice01", time.Hour)
	_ = kv.Set(context.Background(), "tone:wss_grace:local:usr_agent:dev_bot", "ws_bot_1|192.168.10.20", time.Minute)
	_ = kv.Set(context.Background(), "tone:wss_grace:local:usr_auditor:dev_bot", "ws_bot_2|192.168.10.20", time.Minute)
	_ = kv.Set(context.Background(), "tone:wss_grace:local:usr_admin:dev_bot", "ws_bot_3|192.168.10.20", time.Minute)

	issueFor := func(p *Portal, uid, role string) string {
		toks, tErr := p.auth.IssueTokens(context.Background(), store.AuthCandidate{
			TenantID: "local",
			UserID:   uid,
			Role:     role,
			AuthVer:  1,
		}, store.Device{ID: "dev_bot", SessVer: 1, PubKey: pubDER}, jkt, "full")
		if tErr != nil {
			t.Fatalf("IssueTokens: %v", tErr)
		}
		return toks.AccessToken
	}

	agentTok := issueFor(onpremPortal, "usr_agent", "agent")
	auditorTok := issueFor(onpremPortal, "usr_auditor", "auditor")
	adminOnpremTok := issueFor(onpremPortal, "usr_admin", "org_admin")
	adminCloudTok := issueFor(cloudPortal, "usr_admin", "org_admin")

	// 1. Duplicate top-level "endpoint" key smuggling MUST be rejected (400).
	smuggleRaw := `{"endpoint":"state","endpoint":"api-token-create","payload":{}}`
	rrSmuggle := doJSONReq(t, onpremPortal.Handler(), http.MethodPost, "/api/bot", agentTok, priv, "ws_bot_1", smuggleRaw, nil)
	if rrSmuggle.Code != http.StatusBadRequest {
		t.Fatalf("duplicate endpoint smuggling status=%d, want 400", rrSmuggle.Code)
	}

	// 2. Permanent blacklist endpoints blocked for ALL roles including org_admin.
	for _, ep := range []string{"api-set", "api-token-create", "folders", "folder-list", "capability-save", "chatgpt-sign-in"} {
		rrBlk := doJSONReq(t, onpremPortal.Handler(), http.MethodPost, "/api/bot", adminOnpremTok, priv, "ws_bot_3", map[string]any{
			"endpoint": ep,
			"payload":  map[string]any{},
		}, nil)
		if rrBlk.Code != http.StatusForbidden {
			t.Fatalf("blacklisted endpoint %q allowed for org_admin: %d", ep, rrBlk.Code)
		}
	}

	// 3. provider-save allowed for org_admin on onprem, but 403 managed_by_cloud_gateway on cloud!
	rrProvOnprem := doJSONReq(t, onpremPortal.Handler(), http.MethodPost, "/api/bot", adminOnpremTok, priv, "ws_bot_3", map[string]any{
		"endpoint": "provider-save",
		"payload":  map[string]any{"provider": "strata"},
	}, nil)
	if rrProvOnprem.Code != http.StatusOK {
		t.Fatalf("onprem org_admin provider-save status=%d body=%s", rrProvOnprem.Code, rrProvOnprem.Body.String())
	}
	rrProvCloud := doJSONReq(t, cloudPortal.Handler(), http.MethodPost, "/api/bot", adminCloudTok, priv, "ws_bot_3", map[string]any{
		"endpoint": "provider-save",
		"payload":  map[string]any{"provider": "openai"},
	}, nil)
	if rrProvCloud.Code != http.StatusForbidden {
		t.Fatalf("cloud org_admin provider-save status=%d, want 403", rrProvCloud.Code)
	}
	if code, _ := decodeErrCode(t, rrProvCloud); code != ErrCodeManagedByCloudGateway {
		t.Fatalf("code=%q, want %q", code, ErrCodeManagedByCloudGateway)
	}

	// 4. Auditor allowed state, denied send (403).
	rrAudSend := doJSONReq(t, onpremPortal.Handler(), http.MethodPost, "/api/bot", auditorTok, priv, "ws_bot_2", map[string]any{
		"endpoint": "send",
		"payload":  map[string]any{"roomId": "room-allowed", "text": "hello"},
	}, nil)
	if rrAudSend.Code != http.StatusForbidden {
		t.Fatalf("auditor send status=%d, want 403", rrAudSend.Code)
	}

	// 5. Agent send to unauthorized room -> 403 room_access_denied; authorized room -> real-name stamp prepended!
	rrAgentDeny := doJSONReq(t, onpremPortal.Handler(), http.MethodPost, "/api/bot", agentTok, priv, "ws_bot_1", map[string]any{
		"endpoint": "send",
		"payload":  map[string]any{"roomId": "room-secret-dept", "text": "probe"},
	}, nil)
	if rrAgentDeny.Code != http.StatusForbidden {
		t.Fatalf("agent unauthorized room send status=%d, want 403", rrAgentDeny.Code)
	}
	if code, _ := decodeErrCode(t, rrAgentDeny); code != ErrCodeRoomAccessDenied {
		t.Fatalf("code=%q, want %q", code, ErrCodeRoomAccessDenied)
	}

	rrAgentSend := doJSONReq(t, onpremPortal.Handler(), http.MethodPost, "/api/bot", agentTok, priv, "ws_bot_1", map[string]any{
		"endpoint": "send",
		"payload":  map[string]any{"roomId": "room-allowed", "text": "follow up now"},
	}, nil)
	if rrAgentSend.Code != http.StatusOK {
		t.Fatalf("agent authorized send status=%d body=%s", rrAgentSend.Code, rrAgentSend.Body.String())
	}
	if !strings.Contains(forwardedBody, "[Alice (alice01) · 一线专席] follow up now") {
		t.Fatalf("missing real-name stamp in forwarded payload: %s", forwardedBody)
	}

	// 6. Outbound state pruning: 0 bytes from room-secret-dept, and attachment URL HMAC rewritten!
	rrState := doJSONReq(t, onpremPortal.Handler(), http.MethodPost, "/api/bot", agentTok, priv, "ws_bot_1", map[string]any{
		"endpoint": "state",
		"payload":  map[string]any{},
	}, nil)
	if rrState.Code != http.StatusOK {
		t.Fatalf("state status=%d body=%s", rrState.Code, rrState.Body.String())
	}
	bodyStr := rrState.Body.String()
	for _, forbidden := range []string{"room-secret-dept", "TOP_SECRET_ROOM_DATA", "LEAKED_INBOX_TEXT", "LEAKED_GROUP_TEXT", "ROOMLESS_LEAK", "LEAKED_DM"} {
		if strings.Contains(bodyStr, forbidden) {
			t.Fatalf("unauthorized room data %q leaked in state response: %s", forbidden, bodyStr)
		}
	}
	if !strings.Contains(bodyStr, "allowed group msg") {
		t.Fatalf("expected authorized groupId item kept in state response: %s", bodyStr)
	}
	if !strings.Contains(bodyStr, "/api/bot/file/att-1?rid=room-allowed") || !strings.Contains(bodyStr, "sig=") {
		t.Fatalf("expected signed attachment url rewrite in state response: %s", bodyStr)
	}

	// 7. file-download / image without sig MUST return 403!
	rrNoFileSig := doJSONReq(t, onpremPortal.Handler(), http.MethodPost, "/api/bot", agentTok, priv, "ws_bot_1", map[string]any{
		"endpoint": "file-download",
		"payload":  map[string]any{"attachmentId": "att-1", "roomId": "room-allowed"},
	}, nil)
	if rrNoFileSig.Code != http.StatusForbidden {
		t.Fatalf("unsigned file-download status=%d, want 403", rrNoFileSig.Code)
	}

	// 8. Cloud handleBotFile MUST wake sandbox via RunnerClient instead of calling DSBotWebBaseURL!
	signedPath := cloudPortal.signAttachmentURL("att-1", "room-allowed")
	rrCloudFile := doJSONReq(t, cloudPortal.Handler(), http.MethodGet, signedPath, adminCloudTok, priv, "ws_bot_3", nil, nil)
	if rrCloudFile.Code != http.StatusOK || rrCloudFile.Body.String() != "CLOUD_SANDBOX_FILE_BYTES" {
		t.Fatalf("cloud bot file status=%d body=%q", rrCloudFile.Code, rrCloudFile.Body.String())
	}
}
