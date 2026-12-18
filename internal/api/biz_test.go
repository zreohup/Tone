package api

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"tone/internal/store"
)

func openBizTestStore(t *testing.T) *store.Store {
	dsn := strings.TrimSpace(os.Getenv("TONE_TEST_PG_DSN"))
	if dsn == "" {
		t.Skip("TONE_TEST_PG_DSN not set")
	}
	ctx := context.Background()
	adminPool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("open admin pool: %v", err)
	}
	defer adminPool.Close()
	if err := store.Migrate(ctx, adminPool); err != nil {
		t.Fatalf("store.Migrate: %v", err)
	}
	const roleName = "tone_api_test_app"
	const rolePass = "tone_api_test_secret_2026"
	if err := store.EnsureAppRole(ctx, adminPool, roleName, rolePass); err != nil {
		t.Fatalf("EnsureAppRole: %v", err)
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	u.User = url.UserPassword(roleName, rolePass)
	st, err := store.Open(ctx, u.String())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func signChallengeDER(t *testing.T, priv *ecdsa.PrivateKey, challenge string) string {
	sum := sha256.Sum256([]byte(challenge))
	sig, err := ecdsa.SignASN1(rand.Reader, priv, sum[:])
	if err != nil {
		t.Fatalf("sign challenge: %v", err)
	}
	return base64.RawURLEncoding.EncodeToString(sig)
}

func TestWave8BizLoopWebSessionOpsDrilldownKBAndFollowup(t *testing.T) {
	t.Setenv("TONE_SEAL_KEY_FILE", filepath.Join(t.TempDir(), "seal_secret"))
	st := openBizTestStore(t)
	ctx := context.Background()
	kv := NewMemKV(time.Now)

	p, err := NewPortal(Config{
		Edition:      EditionOnPrem,
		Store:        st,
		KV:           kv,
		RunnerSecret: "wave8-runner-secret",
	})
	if err != nil {
		t.Fatalf("NewPortal: %v", err)
	}
	defer p.Hub().Close()

	suffix := newConnID()[3:9]
	opsAdminPwd, err := p.auth.HashPassword("OpsPass#1234")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	if _, err := st.ProvisionTenant(ctx, "init_ops", store.Tenant{
		TenantID: "ops",
		Code:     "ops",
		Name:     "Group Ops HQ",
		Edition:  EditionOnPrem,
		Status:   "active",
	}, "opsadmin_"+suffix, "Ops Admin", opsAdminPwd); err != nil {
		// If ops tenant already exists from another test, create user directly inside ops tenant.
		if _, uErr := st.CreateUser(ctx, "ops", store.User{
			Login:   "opsadmin_" + suffix,
			Name:    "Ops Admin",
			Role:    "super_admin",
			PwdHash: opsAdminPwd,
			Status:  "active",
		}); uErr != nil {
			t.Fatalf("seed ops super_admin: %v (provision err: %v)", uErr, err)
		}
	} else {
		// Ensure role is super_admin
		users, _ := st.ListUsers(ctx, "ops", store.UserFilter{Limit: 100})
		for _, u := range users {
			if u.Login == "opsadmin_"+suffix && u.Role != "super_admin" {
				_, _ = st.CreateUser(ctx, "ops", store.User{
					Login:   "opsadmin_sa_" + suffix,
					Name:    "Ops Super",
					Role:    "super_admin",
					PwdHash: opsAdminPwd,
					Status:  "active",
				})
				suffix = "sa_" + suffix
				break
			}
		}
	}

	// 1. WebSession ECDSA P-256 login for super_admin on EDITION=onprem!
	saPriv, _, saPubB64, saFP := genDeviceKeypair(t)
	saLogin := "opsadmin_" + suffix
	saSig := signChallengeDER(t, saPriv, "ops|"+saLogin+"|"+saFP)
	rrLogin := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/auth/login", "", nil, "", map[string]any{
		"tenant_code":       "ops",
		"login":             saLogin,
		"password":          "OpsPass#1234",
		"client_mode":       "web_session",
		"device_pub_der_b64": saPubB64,
		"fp_sha256_hex":     saFP,
		"challenge_sig_b64": saSig,
	}, nil)
	if rrLogin.Code != http.StatusOK {
		t.Fatalf("web_session super_admin login status=%d body=%s", rrLogin.Code, rrLogin.Body.String())
	}
	var saAuth struct {
		AccessToken string `json:"access_token"`
		Device      struct {
			ID   string `json:"id"`
			Kind string `json:"kind"`
		} `json:"device"`
		User struct {
			ID string `json:"id"`
		} `json:"user"`
	}
	_ = json.Unmarshal(rrLogin.Body.Bytes(), &saAuth)
	if !strings.HasPrefix(saAuth.Device.ID, "web_") || saAuth.Device.Kind != "web_session" {
		t.Fatalf("unexpected web_session device: %+v", saAuth.Device)
	}
	_ = kv.Set(ctx, "tone:wss_grace:ops:"+saAuth.User.ID+":"+saAuth.Device.ID, "ws_sa_1|192.168.10.20", time.Minute)

	// 2. Dual-mode Ops on EDITION=onprem: provision branch tenant + list tenants + PATCH quota!
	branchCode := "br" + newConnID()[3:8]
	rrProv := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/ops/tenants", saAuth.AccessToken, saPriv, "ws_sa_1", map[string]any{
		"code":           branchCode,
		"name":           "Branch North",
		"admin_login":    "admin_" + branchCode,
		"admin_name":     "Branch Admin",
		"admin_password": "BranchPass#123",
	}, nil)
	if rrProv.Code != http.StatusCreated {
		t.Fatalf("ops provision branch status=%d body=%s", rrProv.Code, rrProv.Body.String())
	}
	var provResp struct {
		TenantID string `json:"tenant_id"`
	}
	_ = json.Unmarshal(rrProv.Body.Bytes(), &provResp)
	branchTID := provResp.TenantID

	rrListTenants := doJSONReq(t, p.Handler(), http.MethodGet, "/api/v1/ops/tenants", saAuth.AccessToken, saPriv, "ws_sa_1", nil, nil)
	if rrListTenants.Code != http.StatusOK || !strings.Contains(rrListTenants.Body.String(), branchTID) {
		t.Fatalf("ops list tenants missing %s: %d %s", branchTID, rrListTenants.Code, rrListTenants.Body.String())
	}

	rrPatch := doJSONReq(t, p.Handler(), http.MethodPatch, "/api/v1/ops/tenants/"+branchTID, saAuth.AccessToken, saPriv, "ws_sa_1", map[string]any{
		"tier":      "enterprise",
		"max_seats": 25,
	}, nil)
	if rrPatch.Code != http.StatusOK || !strings.Contains(rrPatch.Body.String(), `"enterprise"`) {
		t.Fatalf("ops patch tenant failed: %d %s", rrPatch.Code, rrPatch.Body.String())
	}

	// 3. Branch org_admin web_session login + desktop un-enrolled 202 preservation!
	baPriv, _, baPubB64, baFP := genDeviceKeypair(t)
	baLogin := "admin_" + branchCode
	baSig := signChallengeDER(t, baPriv, branchCode+"|"+baLogin+"|"+baFP)

	// Desktop login without enrolled device MUST still return 202!
	rrDesk202 := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/auth/login", "", nil, "", map[string]any{
		"tenant_code":        branchCode,
		"login":              baLogin,
		"password":           "BranchPass#123",
		"device_pub_der_b64": baPubB64,
		"fp_sha256_hex":      baFP,
		"challenge_sig_b64":  baSig,
	}, nil)
	if rrDesk202.Code != http.StatusAccepted {
		t.Fatalf("desktop un-enrolled status=%d, want 202 (%s)", rrDesk202.Code, rrDesk202.Body.String())
	}

	// web_session login succeeds for org_admin!
	rrBALogin := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/auth/login", "", nil, "", map[string]any{
		"tenant_code":        branchCode,
		"login":              baLogin,
		"password":           "BranchPass#123",
		"client_mode":        "web_session",
		"device_pub_der_b64": baPubB64,
		"fp_sha256_hex":      baFP,
		"challenge_sig_b64":  baSig,
	}, nil)
	if rrBALogin.Code != http.StatusOK {
		t.Fatalf("branch org_admin web_session login status=%d body=%s", rrBALogin.Code, rrBALogin.Body.String())
	}
	var baAuth struct {
		AccessToken string `json:"access_token"`
		Device      struct {
			ID string `json:"id"`
		} `json:"device"`
		User struct {
			ID string `json:"id"`
		} `json:"user"`
	}
	_ = json.Unmarshal(rrBALogin.Body.Bytes(), &baAuth)
	_ = kv.Set(ctx, "tone:wss_grace:"+branchTID+":"+baAuth.User.ID+":"+baAuth.Device.ID, "ws_ba_1|192.168.10.20", time.Minute)

	// Provisioned org_admin starts with pwd_reset_only -> change password then re-login with full scope!
	rrPwd := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/auth/password/change", baAuth.AccessToken, baPriv, "BOOTSTRAP", map[string]any{
		"new_password": "BranchPass#New99",
	}, nil)
	if rrPwd.Code != http.StatusOK {
		t.Fatalf("password change failed: %d %s", rrPwd.Code, rrPwd.Body.String())
	}
	rrBALogin2 := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/auth/login", "", nil, "", map[string]any{
		"tenant_code":        branchCode,
		"login":              baLogin,
		"password":           "BranchPass#New99",
		"client_mode":        "web_session",
		"device_pub_der_b64": baPubB64,
		"fp_sha256_hex":      baFP,
		"challenge_sig_b64":  baSig,
	}, nil)
	if rrBALogin2.Code != http.StatusOK {
		t.Fatalf("branch org_admin re-login status=%d body=%s", rrBALogin2.Code, rrBALogin2.Body.String())
	}
	_ = json.Unmarshal(rrBALogin2.Body.Bytes(), &baAuth)
	_ = kv.Set(ctx, "tone:wss_grace:"+branchTID+":"+baAuth.User.ID+":"+baAuth.Device.ID, "ws_ba_1|192.168.10.20", time.Minute)

	// 4. WebSession client can call admin endpoints with cid=BOOTSTRAP AND upgrade /api/v1/ws?token=...&pop=...
	rrSCBoot := doJSONReq(t, p.Handler(), http.MethodGet, "/api/v1/speech-configs", baAuth.AccessToken, baPriv, "BOOTSTRAP", nil, nil)
	if rrSCBoot.Code != http.StatusOK {
		t.Fatalf("web_session GET /api/v1/speech-configs with BOOTSTRAP status=%d body=%s", rrSCBoot.Code, rrSCBoot.Body.String())
	}

	wsSrv := httptest.NewServer(p.Handler())
	defer wsSrv.Close()
	wsAddr := strings.TrimPrefix(wsSrv.URL, "http://")
	wsConn, err := net.DialTimeout("tcp", wsAddr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial ws server: %v", err)
	}
	defer func() { _ = wsConn.Close() }()
	wsPop := signPoPRequest(t, baPriv, http.MethodGet, "/api/v1/ws", "BOOTSTRAP", nil, time.Now())
	wsQ := url.Values{}
	wsQ.Set("token", baAuth.AccessToken)
	wsQ.Set("pop", wsPop)
	hs := "GET /api/v1/ws?" + wsQ.Encode() + " HTTP/1.1\r\n" +
		"Host: " + wsAddr + "\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n" +
		"Sec-WebSocket-Version: 13\r\n\r\n"
	if _, wErr := wsConn.Write([]byte(hs)); wErr != nil {
		t.Fatalf("write ws query-pop handshake: %v", wErr)
	}
	wsBR := bufio.NewReader(wsConn)
	wsStatus, err := wsBR.ReadString('\n')
	if err != nil || !strings.Contains(wsStatus, "101 Switching Protocols") {
		t.Fatalf("expected 101 Switching Protocols on /api/v1/ws?token=&pop=, got %q err=%v", wsStatus, err)
	}
	for {
		line, rErr := wsBR.ReadString('\n')
		if rErr != nil || line == "\r\n" {
			break
		}
	}
	_ = wsConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	op, readyRaw, err := readWSFrame(wsBR)
	if err != nil || op != 0x1 || !strings.Contains(string(readyRaw), `"type":"ws.ready"`) {
		t.Fatalf("expected ws.ready frame on browser WS upgrade, got op=%d raw=%s err=%v", op, string(readyRaw), err)
	}
	var wsReady struct {
		ConnID string `json:"conn_id"`
	}
	_ = json.Unmarshal(readyRaw, &wsReady)
	if !strings.HasPrefix(wsReady.ConnID, "ws_") {
		t.Fatalf("expected live ws_ conn_id from ws.ready, got %q", wsReady.ConnID)
	}
	baCID := wsReady.ConnID

	// Tenant Speech Config + dynamic :18080/v1/voice/dispatch injection!
	rrSC := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/speech-configs", baAuth.AccessToken, baPriv, baCID, map[string]any{
		"code":           "default",
		"name":           "分部默认话术",
		"voice_id":       "voice_cn_01",
		"system_prompt":  "你是分部智能客服",
		"greeting":       "您好，欢迎致电北方分部",
		"soothing_text":  "请稍候，正在为您查询",
		"strict_cascade": true,
		"is_default":     true,
	}, nil)
	if rrSC.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/speech-configs status=%d body=%s", rrSC.Code, rrSC.Body.String())
	}

	reqDisp := httptest.NewRequest(http.MethodPost, "/v1/voice/dispatch", strings.NewReader(`{"tenant_id":"`+branchTID+`","call_id":"call_disp_w8"}`))
	reqDisp.Header.Set("X-Tone-Runner-Token", "wave8-runner-secret")
	rrDisp := httptest.NewRecorder()
	p.ProxyHandler().ServeHTTP(rrDisp, reqDisp)
	if rrDisp.Code != http.StatusOK || !strings.Contains(rrDisp.Body.String(), "欢迎致电北方分部") || !strings.Contains(rrDisp.Body.String(), `"strict_cascade":true`) {
		t.Fatalf("voice dispatch missing dynamic speech_cfg: %d %s", rrDisp.Code, rrDisp.Body.String())
	}

	// 5. Offline Zero-Dep KB upload/chunking + Chinese short-term hybrid search ("退费")!
	rrKBDoc := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/kb/docs", baAuth.AccessToken, baPriv, baCID, map[string]any{
		"title":    "售后与退费说明",
		"kind":     "faq",
		"raw_text": "Q: 如何申请退费？\nA: 订单完成后7天内联系客服即可全额退费。",
	}, nil)
	if rrKBDoc.Code != http.StatusCreated {
		t.Fatalf("POST /api/v1/kb/docs status=%d body=%s", rrKBDoc.Code, rrKBDoc.Body.String())
	}

	rrKBSearch := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/kb/search", baAuth.AccessToken, baPriv, baCID, map[string]any{
		"query": "退费",
		"top_k": 5,
	}, nil)
	if rrKBSearch.Code != http.StatusOK || !strings.Contains(rrKBSearch.Body.String(), "全额退费") {
		t.Fatalf("offline KB search missed short Chinese query: %d %s", rrKBSearch.Code, rrKBSearch.Body.String())
	}

	// 6. Calls, Stats, Batches, Records Export, Multi-Round Brief Followup & Ops Drilldown masking/grant!
	createdCall, err := st.UpsertCallTrack(ctx, branchTID, store.Call{
		ExtCallID:  "fs-ext-" + suffix,
		Direction:  "inbound",
		Caller:     "13812345678",
		Callee:     "4008001234",
		Status:     "answered",
		Resolution: "ai_auto",
	})
	if err != nil {
		t.Fatalf("UpsertCallTrack: %v", err)
	}
	brief, err := st.CreateBrief(ctx, branchTID, store.Brief{
		ID:      "brf_" + suffix,
		CallID:  createdCall.ID,
		Level:   "high",
		Title:   "退费回访单",
		Summary: "客户 13812345678 咨询退费流程",
	})
	if err != nil {
		t.Fatalf("CreateBrief: %v", err)
	}

	remindAt := time.Now().UTC().Add(30 * time.Minute).Format(time.RFC3339)
	rrFU := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/briefs/"+brief.ID+"/followup", baAuth.AccessToken, baPriv, baCID, map[string]any{
		"note":          "首次回访，约30分钟后再联系",
		"outcome_tag":   "callback_scheduled",
		"remind_at":     remindAt,
		"auto_callback": true,
	}, nil)
	if rrFU.Code != http.StatusOK || !strings.Contains(rrFU.Body.String(), "首次回访") {
		t.Fatalf("brief followup failed: %d %s", rrFU.Code, rrFU.Body.String())
	}

	rrStats := doJSONReq(t, p.Handler(), http.MethodGet, "/api/v1/calls/stats?days=7", baAuth.AccessToken, baPriv, baCID, nil, nil)
	if rrStats.Code != http.StatusOK || !strings.Contains(rrStats.Body.String(), `"total_calls":1`) {
		t.Fatalf("calls stats failed: %d %s", rrStats.Code, rrStats.Body.String())
	}

	rrBatch := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/batches", baAuth.AccessToken, baPriv, baCID, map[string]any{
		"name":         "回访批次1",
		"numbers_text": "13900001111\n13900002222",
	}, nil)
	if rrBatch.Code != http.StatusAccepted || !strings.Contains(rrBatch.Body.String(), `"queued":2`) {
		t.Fatalf("POST /api/v1/batches failed: %d %s", rrBatch.Code, rrBatch.Body.String())
	}

	rrExport := doJSONReq(t, p.Handler(), http.MethodGet, "/api/v1/records/export?format=csv", baAuth.AccessToken, baPriv, baCID, nil, nil)
	if rrExport.Code != http.StatusOK || !strings.Contains(rrExport.Header().Get("Content-Type"), "text/csv") {
		t.Fatalf("records csv export failed: %d %s", rrExport.Code, rrExport.Header().Get("Content-Type"))
	}

	// Ops drilldown WITHOUT grant -> phone masked (138****5678)!
	rrDrillMasked := doJSONReq(t, p.Handler(), http.MethodGet, "/api/v1/ops/tenants/"+branchTID+"/calls", saAuth.AccessToken, saPriv, "ws_sa_1", nil, nil)
	if rrDrillMasked.Code != http.StatusOK || !strings.Contains(rrDrillMasked.Body.String(), `"masked":true`) || !strings.Contains(rrDrillMasked.Body.String(), "138****5678") || strings.Contains(rrDrillMasked.Body.String(), "13812345678") {
		t.Fatalf("ops drilldown should be masked: %d %s", rrDrillMasked.Code, rrDrillMasked.Body.String())
	}

	// Branch org_admin issues 4h support grant -> Ops drilldown UNLOCKS plaintext phone!
	rrGrant := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/support-grants", baAuth.AccessToken, baPriv, baCID, map[string]any{
		"ttl_hours": 4,
	}, nil)
	if rrGrant.Code != http.StatusOK {
		t.Fatalf("issue support grant failed: %d %s", rrGrant.Code, rrGrant.Body.String())
	}
	var grantResp struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(rrGrant.Body.Bytes(), &grantResp)

	rrDrillUnlocked := doJSONReq(t, p.Handler(), http.MethodGet, "/api/v1/ops/tenants/"+branchTID+"/calls", saAuth.AccessToken, saPriv, "ws_sa_1", nil, map[string]string{
		"X-Tone-Support-Grant": grantResp.Code,
	})
	if rrDrillUnlocked.Code != http.StatusOK || !strings.Contains(rrDrillUnlocked.Body.String(), `"masked":false`) || !strings.Contains(rrDrillUnlocked.Body.String(), "13812345678") {
		t.Fatalf("ops drilldown with 4h grant should unlock plaintext: %d %s", rrDrillUnlocked.Code, rrDrillUnlocked.Body.String())
	}

	// Ops tenant voices drilldown: seed private LAN cred, voice with local anchor + sensitive fields + refs.
	rrSaveCred := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/creds", baAuth.AccessToken, baPriv, baCID, map[string]any{
		"category":    "tts",
		"protocol":    "local_voxcpm",
		"name":        "内网VoxCPM节点",
		"base_url":    "http://192.168.10.88:8006",
		"auth_scheme": "bearer",
		"secret":      "super-secret-lan-token-999",
	}, nil)
	if rrSaveCred.Code != http.StatusCreated {
		t.Fatalf("seed branch tts cred status=%d body=%s", rrSaveCred.Code, rrSaveCred.Body.String())
	}
	secretHostPath := filepath.Join(t.TempDir(), "voices", branchTID, "vc_ops_drill.wav")
	fullDocHash := "abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890"
	vSeeded, err := st.UpsertVoice(ctx, branchTID, store.Voice{
		ID:          "vc_ops_drill",
		Name:        "总后台穿透音色",
		SpeakerRef:  "voxcpm_warm_female",
		SourceKind:  "designed",
		EngineKind:  "local_voxcpm",
		VoicePrompt: "这是一个高度私密的定制声学描述词用于测试脱敏",
		PreviewText: "您好欢迎致电某某内部保密专线测试文本",
		Phrase:      "TONE-SECRET-PHRASE",
		AuthDocHash: fullDocHash,
		RefWAVPath:  secretHostPath,
		Enabled:     true,
	})
	if err != nil {
		t.Fatalf("seed ops drilldown voice: %v", err)
	}
	if _, err := st.BindRoute(ctx, branchTID, store.Route{
		ID:        "rt_ops_v1",
		Code:      "4009998888",
		Name:      "总后台测试专线",
		DID:       "4009998888",
		Direction: "inbound",
		VoiceID:   vSeeded.ID,
		Enabled:   true,
	}); err != nil {
		t.Fatalf("seed ops route: %v", err)
	}

	// Overview must include voices_summary.
	rrOv := doJSONReq(t, p.Handler(), http.MethodGet, "/api/v1/ops/tenants/"+branchTID+"/overview", saAuth.AccessToken, saPriv, "ws_sa_1", nil, nil)
	if rrOv.Code != http.StatusOK || !strings.Contains(rrOv.Body.String(), `"voices_summary"`) {
		t.Fatalf("ops overview missing voices_summary: %d %s", rrOv.Code, rrOv.Body.String())
	}

	// GET /ops/tenants/{tid}/voices WITHOUT grant -> redacted, zero ref_wav_path, zero secrets, masked LAN IP.
	rrVoicesMasked := doJSONReq(t, p.Handler(), http.MethodGet, "/api/v1/ops/tenants/"+branchTID+"/voices", saAuth.AccessToken, saPriv, "ws_sa_1", nil, nil)
	if rrVoicesMasked.Code != http.StatusOK {
		t.Fatalf("ops voices masked status=%d body=%s", rrVoicesMasked.Code, rrVoicesMasked.Body.String())
	}
	maskedBody := rrVoicesMasked.Body.String()
	for _, forbidden := range []string{"ref_wav_path", secretHostPath, "192.168.10.88", "super-secret-lan-token-999", "TONE-SECRET-PHRASE", fullDocHash} {
		if strings.Contains(maskedBody, forbidden) {
			t.Fatalf("ops voices masked leaked %q in body: %s", forbidden, maskedBody)
		}
	}
	for _, required := range []string{`"masked":true`, `"has_local_anchor":true`, `"总后台测试专线"`, `"abcdef12"`, `***.***.***:8006`} {
		if !strings.Contains(maskedBody, required) {
			t.Fatalf("ops voices masked missing %q in body: %s", required, maskedBody)
		}
	}

	// POST /ops/tenants/{tid}/voices/{vid}/preview WITHOUT grant -> strictly 403!
	rrPrev403 := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/ops/tenants/"+branchTID+"/voices/"+vSeeded.ID+"/preview", saAuth.AccessToken, saPriv, "ws_sa_1", map[string]any{
		"text": "无授权码试听测试",
	}, nil)
	if rrPrev403.Code != http.StatusForbidden {
		t.Fatalf("ops voice preview without grant status=%d, want 403 body=%s", rrPrev403.Code, rrPrev403.Body.String())
	}

	// GET /ops/tenants/{tid}/voices WITH valid 4h grant -> unlocked fields, still zero ref_wav_path & zero secrets.
	rrVoicesUnlocked := doJSONReq(t, p.Handler(), http.MethodGet, "/api/v1/ops/tenants/"+branchTID+"/voices", saAuth.AccessToken, saPriv, "ws_sa_1", nil, map[string]string{
		"X-Tone-Support-Grant": grantResp.Code,
	})
	if rrVoicesUnlocked.Code != http.StatusOK {
		t.Fatalf("ops voices unlocked status=%d body=%s", rrVoicesUnlocked.Code, rrVoicesUnlocked.Body.String())
	}
	unlockedBody := rrVoicesUnlocked.Body.String()
	if strings.Contains(unlockedBody, "ref_wav_path") || strings.Contains(unlockedBody, secretHostPath) || strings.Contains(unlockedBody, "super-secret-lan-token-999") {
		t.Fatalf("ops voices unlocked leaked path or secret: %s", unlockedBody)
	}
	for _, want := range []string{`"masked":false`, "192.168.10.88:8006", "TONE-SECRET-PHRASE", fullDocHash} {
		if !strings.Contains(unlockedBody, want) {
			t.Fatalf("ops voices unlocked missing %q in body: %s", want, unlockedBody)
		}
	}

	// POST /ops/tenants/{tid}/voices/{vid}/preview WITH valid 4h grant -> 200 audio/wav + BCH-51 watermark + audit via real httptest VoxCPM server.
	var opsVoxCPMHits atomic.Int32
	opsVoxCPMSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		opsVoxCPMHits.Add(1)
		w.Header().Set("Content-Type", "audio/wav")
		_, _ = w.Write(buildTestVoiceWAV(48000, 340.0))
	}))
	defer opsVoxCPMSrv.Close()
	t.Setenv("TONE_VOXCPM_TTS_URL", opsVoxCPMSrv.URL)

	rrPrevOK := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/ops/tenants/"+branchTID+"/voices/"+vSeeded.ID+"/preview", saAuth.AccessToken, saPriv, "ws_sa_1", map[string]any{
		"text": "持码排障试听测试",
	}, map[string]string{
		"X-Tone-Support-Grant": grantResp.Code,
	})
	if rrPrevOK.Code != http.StatusOK {
		t.Fatalf("ops voice preview with grant status=%d body=%s", rrPrevOK.Code, rrPrevOK.Body.String())
	}
	if opsVoxCPMHits.Load() < 1 {
		t.Fatalf("expected ops voice preview to hit real VoxCPM httptest server, got %d hits", opsVoxCPMHits.Load())
	}
	if !strings.Contains(rrPrevOK.Header().Get("Content-Type"), "audio/wav") || rrPrevOK.Header().Get("X-Tone-Watermark") != "bch51" {
		t.Fatalf("ops voice preview headers mismatch: ct=%q wm=%q", rrPrevOK.Header().Get("Content-Type"), rrPrevOK.Header().Get("X-Tone-Watermark"))
	}
	assertBCH51Watermark(t, p, rrPrevOK.Body.Bytes(), branchTID, "ops:"+vSeeded.ID)

	// Verify both ops.drilldown.voices and ops.drilldown.voice_preview audits were written.
	audits, aErr := st.ListAudits(ctx, branchTID, store.AuditFilter{Limit: 50})
	if aErr != nil {
		t.Fatalf("ListAudits: %v", aErr)
	}
	var sawVoicesAudit, sawPreviewAudit bool
	for _, a := range audits {
		if a.Action == "ops.drilldown.voices" {
			sawVoicesAudit = true
		}
		if a.Action == "ops.drilldown.voice_preview" && a.TargetID == vSeeded.ID {
			sawPreviewAudit = true
		}
	}
	if !sawVoicesAudit || !sawPreviewAudit {
		t.Fatalf("expected ops.drilldown.voices=%v and ops.drilldown.voice_preview=%v audits", sawVoicesAudit, sawPreviewAudit)
	}
}
