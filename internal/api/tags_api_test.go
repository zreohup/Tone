package api

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"tone/internal/seal"
	"tone/internal/store"
)

func TestTagsRESTAPICrudPromoteMergeTimelineAndBatch(t *testing.T) {
	t.Setenv("TONE_SEAL_KEY_FILE", filepath.Join(t.TempDir(), "seal_secret"))
	st := openBizTestStore(t)
	ctx := context.Background()

	vault, err := seal.EnsureOrLoadVault(filepath.Join(t.TempDir(), "seal_secret"))
	if err != nil {
		t.Fatalf("EnsureOrLoadVault: %v", err)
	}
	kv := NewMemKV(time.Now)
	p, err := NewPortal(Config{
		Edition: EditionOnPrem,
		Vault:   vault,
		Store:   st,
		KV:      kv,
	})
	if err != nil {
		t.Fatalf("NewPortal: %v", err)
	}
	defer p.Hub().Close()

	suffix := store.NewUUIDv7()[24:]
	tid := "t_tagsapi_" + suffix
	pwdHash, _ := p.auth.HashPassword("StrongPass#2026")
	login := "adm_" + suffix
	if _, err := st.ProvisionTenant(ctx, "init_tagsapi", store.Tenant{
		TenantID: tid,
		Code:     "tagsapi_" + suffix,
		Name:     "组织_" + suffix,
		Edition:  EditionOnPrem,
		Tier:     "standard",
		Status:   "active",
	}, login, "Admin", pwdHash); err != nil {
		t.Fatalf("ProvisionTenant: %v", err)
	}
	users, err := st.ListUsers(ctx, tid, store.UserFilter{Limit: 10})
	if err != nil || len(users) == 0 {
		t.Fatalf("ListUsers: %v (len=%d)", err, len(users))
	}
	u := users[0]
	mustChange := false
	if _, err := st.UpdateUser(ctx, tid, store.UserPatch{ID: u.ID, MustChangePwd: &mustChange}); err != nil {
		t.Fatalf("clear must_change_pwd: %v", err)
	}
	priv, pubDER, pubB64, fp := genDeviceKeypair(t)
	chSig := signChallengeDER(t, priv, "tagsapi_"+suffix+"|"+u.Login+"|"+fp)
	rrLogin := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/auth/login", "", nil, "", map[string]any{
		"tenant_code":        "tagsapi_" + suffix,
		"login":              u.Login,
		"password":           "StrongPass#2026",
		"client_mode":        "web_session",
		"device_pub_der_b64": pubB64,
		"fp_sha256_hex":      fp,
		"challenge_sig_b64":  chSig,
	}, nil)
	if rrLogin.Code != http.StatusOK {
		t.Fatalf("login status=%d body=%s", rrLogin.Code, rrLogin.Body.String())
	}
	var loginResp struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(rrLogin.Body.Bytes(), &loginResp); err != nil {
		t.Fatalf("unmarshal login: %v", err)
	}
	token := loginResp.AccessToken
	connID := "ws_tags_" + suffix
	if cl, cErr := p.auth.VerifyJWT(ctx, token); cErr == nil {
		_ = kv.Set(ctx, "tone:wss_grace:"+cl.TID+":"+cl.UID+":"+cl.DID, connID+"|", 60*time.Second)
		_ = kv.Set(ctx, "tone:devpub:"+cl.TID+":"+cl.DID, base64.StdEncoding.EncodeToString(pubDER), time.Hour)
	}

	dept, err := st.UpsertDept(ctx, tid, store.Dept{
		Code:        "sales_" + suffix,
		Name:        "企业销售部",
		SeatName:    "陈明",
		SeatRole:    "大客户专员",
		DialectMode: "mandarin_clear",
		AmbientKind: "office_desk",
		AmbientDB:   -40,
		IMPolicy:    "actionable",
		MaxOutbound: 8,
		Priority:    10,
		Enabled:     true,
	})
	if err != nil {
		t.Fatalf("UpsertDept: %v", err)
	}

	// 1. GET /api/v1/tags ensures default global tags exist.
	rrList := doJSONReq(t, p.Handler(), http.MethodGet, "/api/v1/tags", token, priv, connID, nil, nil)
	if rrList.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/tags status=%d body=%s", rrList.Code, rrList.Body.String())
	}
	var listResp struct {
		Tags  []store.TagDef `json:"tags"`
		Items []store.TagDef `json:"items"`
	}
	if err := json.Unmarshal(rrList.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("unmarshal tags list: %v", err)
	}
	if len(listResp.Tags) < 10 || len(listResp.Items) != len(listResp.Tags) {
		t.Fatalf("expected >=10 default tags, got tags=%d items=%d", len(listResp.Tags), len(listResp.Items))
	}

	// 2. POST /api/v1/tags creates dept preset tag + candidate tags, PUT updates, DELETE removes.
	rrCreate := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/tags", token, priv, connID, map[string]any{
		"dept_id":     dept.ID,
		"code":        "vip_enterprise",
		"name":        "重点政企大单",
		"group_code":  "deal_tier",
		"exclusive":   true,
		"kind":        "preset",
		"color":       "lime",
		"criteria":    "预算超50万或采购多套",
		"escalate_im": true,
	}, nil)
	if rrCreate.Code != http.StatusCreated {
		t.Fatalf("POST /api/v1/tags status=%d body=%s", rrCreate.Code, rrCreate.Body.String())
	}
	var createdTag store.TagDef
	if err := json.Unmarshal(rrCreate.Body.Bytes(), &createdTag); err != nil {
		t.Fatalf("unmarshal created tag: %v", err)
	}
	if createdTag.ID == "" || createdTag.DeptID != dept.ID || !createdTag.EscalateIM {
		t.Fatalf("unexpected created tag: %+v", createdTag)
	}

	rrPut := doJSONReq(t, p.Handler(), http.MethodPut, "/api/v1/tags/"+createdTag.ID, token, priv, connID, map[string]any{
		"dept_id":     dept.ID,
		"name":        "重点政企大单",
		"group_code":  "deal_tier",
		"exclusive":   true,
		"criteria":    "预算超100万或年度框架采购",
		"escalate_im": true,
	}, nil)
	if rrPut.Code != http.StatusOK {
		t.Fatalf("PUT /api/v1/tags/{id} status=%d body=%s", rrPut.Code, rrPut.Body.String())
	}
	var updatedTag store.TagDef
	if err := json.Unmarshal(rrPut.Body.Bytes(), &updatedTag); err != nil {
		t.Fatalf("unmarshal updated tag: %v", err)
	}
	if updatedTag.Criteria != "预算超100万或年度框架采购" {
		t.Fatalf("expected updated criteria, got %+v", updatedTag)
	}

	rrTemp := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/tags", token, priv, connID, map[string]any{
		"name": "临时清理标",
		"kind": "preset",
	}, nil)
	if rrTemp.Code != http.StatusCreated {
		t.Fatalf("POST temp tag status=%d body=%s", rrTemp.Code, rrTemp.Body.String())
	}
	var tempTag store.TagDef
	_ = json.Unmarshal(rrTemp.Body.Bytes(), &tempTag)

	rrDel := doJSONReq(t, p.Handler(), http.MethodDelete, "/api/v1/tags/"+tempTag.ID, token, priv, connID, nil, nil)
	if rrDel.Code != http.StatusOK {
		t.Fatalf("DELETE /api/v1/tags/{id} status=%d body=%s", rrDel.Code, rrDel.Body.String())
	}
	rrGetDel := doJSONReq(t, p.Handler(), http.MethodGet, "/api/v1/tags/"+tempTag.ID, token, priv, connID, nil, nil)
	if rrGetDel.Code != http.StatusNotFound {
		t.Fatalf("expected 404 after delete, got %d", rrGetDel.Code)
	}

	// 3. POST /api/v1/tags/{id}/promote upgrades candidate -> preset with dept/group/switches.
	rrCand := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/tags", token, priv, connID, map[string]any{
		"name": "异地转入",
		"kind": "candidate",
	}, nil)
	if rrCand.Code != http.StatusCreated {
		t.Fatalf("POST candidate tag status=%d body=%s", rrCand.Code, rrCand.Body.String())
	}
	var candTag store.TagDef
	_ = json.Unmarshal(rrCand.Body.Bytes(), &candTag)

	rrPromote := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/tags/"+candTag.ID+"/promote", token, priv, connID, map[string]any{
		"dept_id":      dept.ID,
		"group_code":   "region_flow",
		"exclusive":    true,
		"criteria":     "客户表达从外地迁入本地网点",
		"auto_opt_out": false,
		"escalate_im":  true,
	}, nil)
	if rrPromote.Code != http.StatusOK {
		t.Fatalf("POST /promote status=%d body=%s", rrPromote.Code, rrPromote.Body.String())
	}
	var promotedTag store.TagDef
	if err := json.Unmarshal(rrPromote.Body.Bytes(), &promotedTag); err != nil {
		t.Fatalf("unmarshal promoted tag: %v", err)
	}
	if promotedTag.Kind != "preset" || promotedTag.DeptID != dept.ID || !promotedTag.Exclusive || !promotedTag.EscalateIM {
		t.Fatalf("unexpected promoted tag: %+v", promotedTag)
	}

	// 4. POST /api/v1/tags/{id}/merge rewrites historical entries & writes tag_merge event.
	rrSrc := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/tags", token, priv, connID, map[string]any{
		"name": "想买大单",
		"kind": "candidate",
	}, nil)
	if rrSrc.Code != http.StatusCreated {
		t.Fatalf("POST merge source tag status=%d body=%s", rrSrc.Code, rrSrc.Body.String())
	}
	var srcTag store.TagDef
	_ = json.Unmarshal(rrSrc.Body.Bytes(), &srcTag)

	entA, err := st.UpsertEntry(ctx, tid, store.Entry{
		ID:    "ent_a_" + suffix,
		Name:  "张总",
		Phone: "13800138001",
		Tags:  "想买大单,考虑中",
	})
	if err != nil {
		t.Fatalf("UpsertEntry A: %v", err)
	}
	entB, err := st.UpsertEntry(ctx, tid, store.Entry{
		ID:     "ent_b_" + suffix,
		Name:   "李总",
		Phone:  "13800138002",
		Tags:   "重点政企大单",
		OptOut: true,
	})
	if err != nil {
		t.Fatalf("UpsertEntry B: %v", err)
	}
	entC, err := st.UpsertEntry(ctx, tid, store.Entry{
		ID:    "ent_c_" + suffix,
		Name:  "王总",
		Phone: "13800138003",
		Tags:  "重点政企大单,暂不需要",
	})
	if err != nil {
		t.Fatalf("UpsertEntry C: %v", err)
	}
	_ = entB
	_ = entC

	rrMerge := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/tags/"+srcTag.ID+"/merge", token, priv, connID, map[string]any{
		"target_tag_id": createdTag.ID,
	}, nil)
	if rrMerge.Code != http.StatusOK {
		t.Fatalf("POST /merge status=%d body=%s", rrMerge.Code, rrMerge.Body.String())
	}
	var mergeResp struct {
		Merged         bool         `json:"merged"`
		MergedEntries  int          `json:"merged_entries"`
		UpdatedEntries int          `json:"updated_entries"`
		Target         store.TagDef `json:"target"`
	}
	if err := json.Unmarshal(rrMerge.Body.Bytes(), &mergeResp); err != nil {
		t.Fatalf("unmarshal merge resp: %v", err)
	}
	if !mergeResp.Merged || mergeResp.MergedEntries != 1 || mergeResp.UpdatedEntries != 1 || mergeResp.Target.ID != createdTag.ID {
		t.Fatalf("unexpected merge resp: %+v", mergeResp)
	}

	// 5. GET /api/v1/entries/{id}/tags shows rewritten tags + tag_merge timeline event.
	rrEntTags := doJSONReq(t, p.Handler(), http.MethodGet, "/api/v1/entries/"+entA.ID+"/tags", token, priv, connID, nil, nil)
	if rrEntTags.Code != http.StatusOK {
		t.Fatalf("GET /entries/{id}/tags status=%d body=%s", rrEntTags.Code, rrEntTags.Body.String())
	}
	var entTagsResp struct {
		EntryID    string           `json:"entry_id"`
		Tags       []string         `json:"tags"`
		LockedTags []string         `json:"locked_tags"`
		OptOut     bool             `json:"opt_out"`
		Events     []store.TagEvent `json:"events"`
	}
	if err := json.Unmarshal(rrEntTags.Body.Bytes(), &entTagsResp); err != nil {
		t.Fatalf("unmarshal entry tags: %v", err)
	}
	if entTagsResp.EntryID != entA.ID || !containsStr(entTagsResp.Tags, "重点政企大单") || containsStr(entTagsResp.Tags, "想买大单") {
		t.Fatalf("expected merged tag on entA, got %+v", entTagsResp)
	}
	if len(entTagsResp.Events) == 0 || entTagsResp.Events[0].ActorKind != "tag_merge" {
		t.Fatalf("expected tag_merge timeline event, got %+v", entTagsResp.Events)
	}

	// 6. POST /api/v1/entries/{id}/tags manual add + lock protects against exclusive replacement.
	rrMut := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/entries/"+entA.ID+"/tags", token, priv, connID, map[string]any{
		"add_tags":  []string{"高意向"},
		"lock_tags": []string{"高意向"},
		"reason":    "主管人工复核锁定",
	}, nil)
	if rrMut.Code != http.StatusOK {
		t.Fatalf("POST /entries/{id}/tags status=%d body=%s", rrMut.Code, rrMut.Body.String())
	}
	var mutResp struct {
		Tags       []string         `json:"tags"`
		LockedTags []string         `json:"locked_tags"`
		Events     []store.TagEvent `json:"events"`
	}
	if err := json.Unmarshal(rrMut.Body.Bytes(), &mutResp); err != nil {
		t.Fatalf("unmarshal entry tags mutation: %v", err)
	}
	if !containsStr(mutResp.Tags, "高意向") || containsStr(mutResp.Tags, "考虑中") || !containsStr(mutResp.LockedTags, "高意向") {
		t.Fatalf("expected 高意向 replacing 考虑中 and locked, got %+v", mutResp)
	}
	if len(mutResp.Events) < 2 || mutResp.Events[0].ActorKind != "manual" {
		t.Fatalf("expected manual tag event at top of timeline, got %+v", mutResp.Events)
	}

	// Verify locked tag cannot be overwritten by postcall_auto.
	autoRes, err := st.ApplyCustomerTags(ctx, tid, store.TagApplyInput{
		EntryID:   entA.ID,
		ActorKind: "postcall_auto",
		AddTags:   []string{"暂不需要"},
	})
	if err != nil {
		t.Fatalf("ApplyCustomerTags auto check: %v", err)
	}
	if !containsStr(autoRes.CurrentTags, "高意向") || containsStr(autoRes.CurrentTags, "暂不需要") {
		t.Fatalf("locked tag should not be overwritten: %+v", autoRes)
	}

	// 7. GET /api/v1/entries?include_tags=...&exclude_tags=...&opt_out=false
	qPath := "/api/v1/entries?include_tags=" + url.QueryEscape("重点政企大单") +
		"&exclude_tags=" + url.QueryEscape("暂不需要") + "&opt_out=false"
	rrFilter := doJSONReq(t, p.Handler(), http.MethodGet, qPath, token, priv, connID, nil, nil)
	if rrFilter.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/entries tag filter status=%d body=%s", rrFilter.Code, rrFilter.Body.String())
	}
	var filterResp struct {
		Items []store.Entry `json:"items"`
		Total int           `json:"total"`
	}
	if err := json.Unmarshal(rrFilter.Body.Bytes(), &filterResp); err != nil {
		t.Fatalf("unmarshal entries filter: %v", err)
	}
	if filterResp.Total != 1 || len(filterResp.Items) != 1 || filterResp.Items[0].ID != entA.ID {
		t.Fatalf("expected only entA matching include=重点政企大单 exclude=暂不需要 opt_out=false, got total=%d items=%+v", filterResp.Total, filterResp.Items)
	}

	// 8. POST /api/v1/batches with source == "tags" skips opt_out customer cleanly.
	rrBatch := doJSONReq(t, p.Handler(), http.MethodPost, "/api/v1/batches", token, priv, connID, map[string]any{
		"name":         "高意向政企回访",
		"source":       "tags",
		"dept_id":      dept.ID,
		"include_tags": []string{"重点政企大单"},
		"exclude_tags": []string{"暂不需要"},
	}, nil)
	if rrBatch.Code != http.StatusAccepted {
		t.Fatalf("POST /api/v1/batches (tags) status=%d body=%s", rrBatch.Code, rrBatch.Body.String())
	}
	var batchResp struct {
		BatchID       string `json:"batch_id"`
		Queued        int64  `json:"queued"`
		SkippedOptOut int64  `json:"skipped_opt_out"`
	}
	if err := json.Unmarshal(rrBatch.Body.Bytes(), &batchResp); err != nil {
		t.Fatalf("unmarshal batch resp: %v", err)
	}
	if batchResp.BatchID == "" || batchResp.Queued != 1 || batchResp.SkippedOptOut != 1 {
		t.Fatalf("expected queued=1 skipped_opt_out=1 for tag batch, got %+v", batchResp)
	}

	// 9. Verify public.audits contains tag.upsert, tag.delete, tag.promote, tag.merge, entry.tags.update.
	audits, err := st.ListAudits(ctx, tid, store.AuditFilter{Limit: 50})
	if err != nil {
		t.Fatalf("ListAudits: %v", err)
	}
	seenActions := make(map[string]bool)
	for _, a := range audits {
		seenActions[a.Action] = true
	}
	for _, want := range []string{"tag.upsert", "tag.delete", "tag.promote", "tag.merge", "entry.tags.update"} {
		if !seenActions[want] {
			t.Fatalf("missing expected audit action %q in %+v", want, seenActions)
		}
	}
}

func TestWSHubEmitCallTagged(t *testing.T) {
	t.Setenv("TONE_SEAL_KEY_FILE", filepath.Join(t.TempDir(), "seal_secret"))
	vault, err := seal.EnsureOrLoadVault(filepath.Join(t.TempDir(), "seal_secret"))
	if err != nil {
		t.Fatalf("EnsureOrLoadVault: %v", err)
	}
	kv := NewMemKV(time.Now)
	p, err := NewPortal(Config{
		Edition: EditionOnPrem,
		Vault:   vault,
		KV:      kv,
	})
	if err != nil {
		t.Fatalf("NewPortal: %v", err)
	}
	defer p.Hub().Close()

	suffix := store.NewUUIDv7()[24:]
	tid := "t_wstag_" + suffix
	priv, pubDER, _, _ := genDeviceKeypair(t)
	h := sha256.Sum256(pubDER)
	jkt := base64.RawURLEncoding.EncodeToString(h[:])
	_ = kv.Set(context.Background(), "tone:devpub:"+tid+":dev_ws_"+suffix, base64.StdEncoding.EncodeToString(pubDER), time.Hour)
	toks, err := p.auth.IssueTokens(context.Background(), store.AuthCandidate{
		TenantID: tid,
		UserID:   "usr_ws_" + suffix,
		Role:     "supervisor",
		AuthVer:  1,
	}, store.Device{ID: "dev_ws_" + suffix, SessVer: 1, PubKey: pubDER}, jkt, "full")
	if err != nil {
		t.Fatalf("IssueTokens: %v", err)
	}

	srv := httptest.NewServer(p.Handler())
	defer srv.Close()

	addr := strings.TrimPrefix(srv.URL, "http://")
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial ws: %v", err)
	}
	defer func() { _ = conn.Close() }()

	popHdr := signPoPRequest(t, priv, http.MethodGet, "/api/v1/ws", "BOOTSTRAP", nil, time.Now())
	hs := "GET /api/v1/ws HTTP/1.1\r\n" +
		"Host: " + addr + "\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n" +
		"Sec-WebSocket-Version: 13\r\n" +
		"Authorization: Bearer " + toks.AccessToken + "\r\n" +
		"X-Tone-PoP: " + popHdr + "\r\n\r\n"
	if _, err := conn.Write([]byte(hs)); err != nil {
		t.Fatalf("write handshake: %v", err)
	}
	br := bufio.NewReader(conn)
	for {
		line, rErr := br.ReadString('\n')
		if rErr != nil {
			t.Fatalf("read ws header: %v", rErr)
		}
		if line == "\r\n" {
			break
		}
	}
	if _, _, err := readWSFrame(br); err != nil {
		t.Fatalf("read ws.ready: %v", err)
	}

	callID := "call_tag_" + suffix
	entryID := "ent_tag_" + suffix
	p.Hub().EmitCallTagged(tid, callID, entryID, []string{"高意向"}, []string{"考虑中->高意向"}, []string{"异地转入"})

	_, rawFrame, err := readWSFrame(br)
	if err != nil {
		t.Fatalf("read call.tagged: %v", err)
	}
	var ev struct {
		Type          string   `json:"type"`
		CallID        string   `json:"call_id"`
		EntryID       string   `json:"entry_id"`
		AddedTags     []string `json:"added_tags"`
		ReplacedTags  []string `json:"replaced_tags"`
		CandidateTags []string `json:"candidate_tags"`
		ServerTS      int64    `json:"server_ts"`
	}
	if err := json.Unmarshal(rawFrame, &ev); err != nil {
		t.Fatalf("unmarshal call.tagged: %v", err)
	}
	if ev.Type != "call.tagged" || ev.CallID != callID || ev.EntryID != entryID || ev.ServerTS <= 0 {
		t.Fatalf("unexpected call.tagged envelope: %+v", ev)
	}
	if len(ev.AddedTags) != 1 || ev.AddedTags[0] != "高意向" ||
		len(ev.ReplacedTags) != 1 || ev.ReplacedTags[0] != "考虑中->高意向" ||
		len(ev.CandidateTags) != 1 || ev.CandidateTags[0] != "异地转入" {
		t.Fatalf("unexpected call.tagged tag slices: %+v", ev)
	}
}

func containsStr(list []string, target string) bool {
	for _, s := range list {
		if s == target {
			return true
		}
	}
	return false
}
