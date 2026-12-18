package store

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestAutoTagsMigration26TablesForcedRLS(t *testing.T) {
	_, _ = setupRLSStore(t)
	ctx := context.Background()

	adminPool, err := pgxpool.New(ctx, strings.TrimSpace(os.Getenv("TONE_TEST_PG_DSN")))
	if err != nil {
		t.Fatalf("open admin pool: %v", err)
	}
	defer adminPool.Close()

	if err := Migrate(ctx, adminPool); err != nil {
		t.Fatalf("idempotent migrate: %v", err)
	}

	var migCnt, pubTables, rlsEnabled, rlsForced int
	if err := adminPool.QueryRow(ctx, `SELECT COUNT(*) FROM tone_parts.schema_migrations`).Scan(&migCnt); err != nil {
		t.Fatalf("count migrations: %v", err)
	}
	if migCnt != 13 {
		t.Fatalf("expected 13 migrations, got %d", migCnt)
	}

	if err := adminPool.QueryRow(ctx, `
		SELECT
			COUNT(*),
			COUNT(*) FILTER (WHERE relrowsecurity),
			COUNT(*) FILTER (WHERE relforcerowsecurity)
		FROM pg_catalog.pg_class c
		JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public' AND c.relkind IN ('r', 'p')
	`).Scan(&pubTables, &rlsEnabled, &rlsForced); err != nil {
		t.Fatalf("inspect public RLS tables: %v", err)
	}
	if pubTables != 26 || rlsEnabled != 26 || rlsForced != 26 {
		t.Fatalf("expected 26/26/26 forced RLS tables, got %d/%d/%d", pubTables, rlsEnabled, rlsForced)
	}

	for _, idx := range []struct {
		table string
		name  string
	}{
		{"tag_defs", "idx_tag_defs_scope"},
		{"tag_events", "idx_tag_events_entry"},
	} {
		var exists bool
		if err := adminPool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM pg_catalog.pg_indexes
				WHERE schemaname = 'public' AND tablename = $1 AND indexname = $2
			)
		`, idx.table, idx.name).Scan(&exists); err != nil || !exists {
			t.Fatalf("expected index %s on %s, got exists=%v err=%v", idx.name, idx.table, exists, err)
		}
	}

	for _, tbl := range []string{"public.tag_defs", "public.tag_events"} {
		var canDML bool
		if err := adminPool.QueryRow(ctx, `
			SELECT has_table_privilege('tone_app', $1, 'SELECT, INSERT, UPDATE, DELETE')
		`, tbl).Scan(&canDML); err != nil || !canDML {
			t.Fatalf("expected tone_app DML privileges on %s, got %v err=%v", tbl, canDML, err)
		}
	}

	var hasLockedCol bool
	if err := adminPool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM information_schema.columns
			WHERE table_schema = 'public' AND table_name = 'entries' AND column_name = 'locked_tags'
		)
	`).Scan(&hasLockedCol); err != nil || !hasLockedCol {
		t.Fatalf("expected locked_tags column on public.entries, got %v err=%v", hasLockedCol, err)
	}
}

func TestTagDefsIsolationAndEnsureDefaults(t *testing.T) {
	st, _ := setupRLSStore(t)
	ctx := context.Background()

	suf := NewUUIDv7()[24:]
	tidA := "t_tga_" + suf
	tidB := "t_tgb_" + suf

	for _, tid := range []string{tidA, tidB} {
		if _, err := st.UpsertTenant(ctx, Tenant{
			TenantID: tid,
			Code:     tid,
			Name:     "Org " + tid,
			Edition:  "cloud",
			Tier:     "pro",
			Status:   "active",
		}); err != nil {
			t.Fatalf("upsert tenant %s: %v", tid, err)
		}
	}

	defs1, err := st.EnsureDefaultTags(ctx, tidA)
	if err != nil {
		t.Fatalf("EnsureDefaultTags first: %v", err)
	}
	if len(defs1) != 10 {
		t.Fatalf("expected 10 default global tags, got %d", len(defs1))
	}
	defs2, err := st.EnsureDefaultTags(ctx, tidA)
	if err != nil {
		t.Fatalf("EnsureDefaultTags second: %v", err)
	}
	if len(defs2) != 10 {
		t.Fatalf("expected idempotent 10 default tags, got %d", len(defs2))
	}

	deptTag, err := st.UpsertTagDef(ctx, tidA, TagDef{
		DeptID:     "dpt_sales_" + suf,
		Code:       "vip_annual",
		Name:       "年框大客",
		GroupCode:  "tier",
		Exclusive:  true,
		Kind:       "preset",
		Color:      "lime",
		Criteria:   "采购年度框架协议",
		EscalateIM: true,
		Enabled:    true,
	})
	if err != nil {
		t.Fatalf("UpsertTagDef dept tag: %v", err)
	}
	got, err := st.GetTagDef(ctx, tidA, deptTag.ID)
	if err != nil || got.Name != "年框大客" || !got.EscalateIM {
		t.Fatalf("GetTagDef failed: %+v err=%v", got, err)
	}

	scoped, err := st.ListTagDefs(ctx, tidA, "dpt_sales_"+suf, "preset")
	if err != nil || len(scoped) != 11 {
		t.Fatalf("expected 11 scoped tags (10 global + 1 dept), got %d err=%v", len(scoped), err)
	}

	// Cross-tenant RLS isolation on tag_defs.
	if _, err := st.GetTagDef(ctx, tidB, deptTag.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for cross-tenant GetTagDef, got %v", err)
	}
	listedB, err := st.ListTagDefs(ctx, tidB, "", "")
	if err != nil || len(listedB) != 0 {
		t.Fatalf("expected 0 tag_defs for tidB, got %d err=%v", len(listedB), err)
	}
	if err := st.DeleteTagDef(ctx, tidB, deptTag.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for cross-tenant DeleteTagDef, got %v", err)
	}

	if err := st.DeleteTagDef(ctx, tidA, deptTag.ID); err != nil {
		t.Fatalf("DeleteTagDef: %v", err)
	}
	if _, err := st.GetTagDef(ctx, tidA, deptTag.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound after delete, got %v", err)
	}
}

func TestApplyCustomerTagsExclusiveLockOptOutAndTimeline(t *testing.T) {
	st, _ := setupRLSStore(t)
	ctx := context.Background()

	suf := NewUUIDv7()[24:]
	tidA := "t_apa_" + suf
	tidB := "t_apb_" + suf

	for _, tid := range []string{tidA, tidB} {
		if _, err := st.UpsertTenant(ctx, Tenant{
			TenantID: tid,
			Code:     tid,
			Name:     "Org " + tid,
			Edition:  "cloud",
			Tier:     "pro",
			Status:   "active",
		}); err != nil {
			t.Fatalf("upsert tenant %s: %v", tid, err)
		}
	}
	if _, err := st.EnsureDefaultTags(ctx, tidA); err != nil {
		t.Fatalf("EnsureDefaultTags: %v", err)
	}

	ent, err := st.UpsertEntry(ctx, tidA, Entry{
		ID:    "ent_" + NewUUIDv7(),
		Name:  "周先生",
		Phone: "13800138" + suf[:3],
		Tags:  "",
	})
	if err != nil {
		t.Fatalf("UpsertEntry: %v", err)
	}

	// 1. Add initial intent tag 考虑中.
	seq1 := 2
	r1, err := st.ApplyCustomerTags(ctx, tidA, TagApplyInput{
		EntryID:      ent.ID,
		CallID:       NewUUIDv7(),
		ActorKind:    "postcall_auto",
		ActorName:    "值班专员",
		AddTags:      []string{"考虑中"},
		UtteranceSeq: &seq1,
		Quote:        "我先跟家里商量一下再决定",
		Reason:       "挂机自动识别意向",
	})
	if err != nil {
		t.Fatalf("ApplyCustomerTags initial: %v", err)
	}
	if len(r1.CurrentTags) != 1 || r1.CurrentTags[0] != "考虑中" || r1.EventID == "" {
		t.Fatalf("unexpected initial result: %+v", r1)
	}

	// 2. Exclusive group replacement: 考虑中 -> 高意向.
	seq2 := 5
	r2, err := st.ApplyCustomerTags(ctx, tidA, TagApplyInput{
		EntryID:      ent.ID,
		CallID:       NewUUIDv7(),
		ActorKind:    "postcall_auto",
		ActorName:    "值班专员",
		AddTags:      []string{"高意向"},
		UtteranceSeq: &seq2,
		Quote:        "行，明天上午就签约",
		Reason:       "客户明确签约意向",
	})
	if err != nil {
		t.Fatalf("ApplyCustomerTags exclusive replace: %v", err)
	}
	if len(r2.ReplacedTags) != 1 || r2.ReplacedTags[0].Old != "考虑中" || r2.ReplacedTags[0].New != "高意向" || r2.ReplacedTags[0].GroupCode != "intent" {
		t.Fatalf("expected 考虑中 -> 高意向 replacement, got %+v", r2.ReplacedTags)
	}
	if len(r2.CurrentTags) != 1 || r2.CurrentTags[0] != "高意向" {
		t.Fatalf("expected only 高意向 in current_tags, got %v", r2.CurrentTags)
	}

	// 3. Lock 高意向 and verify locked_tags prevents exclusive overwrite and removal.
	rLock, err := st.ApplyCustomerTags(ctx, tidA, TagApplyInput{
		EntryID:   ent.ID,
		ActorKind: "manual",
		ActorName: "主管",
		LockTags:  []string{"高意向"},
	})
	if err != nil {
		t.Fatalf("ApplyCustomerTags lock: %v", err)
	}
	if len(rLock.LockedTags) != 1 || rLock.LockedTags[0] != "高意向" {
		t.Fatalf("expected locked_tags=[高意向], got %v", rLock.LockedTags)
	}
	if rLock.EventID != "" {
		t.Fatalf("lock-only mutation should not create empty tag_event, got %q", rLock.EventID)
	}

	rBlocked, err := st.ApplyCustomerTags(ctx, tidA, TagApplyInput{
		EntryID:    ent.ID,
		ActorKind:  "postcall_auto",
		AddTags:    []string{"暂不需要"},
		RemoveTags: []string{"高意向"},
	})
	if err != nil {
		t.Fatalf("ApplyCustomerTags blocked by lock: %v", err)
	}
	if len(rBlocked.AddedTags) != 0 || len(rBlocked.ReplacedTags) != 0 || len(rBlocked.RemovedTags) != 0 {
		t.Fatalf("locked tag should block overwrite and removal, got %+v", rBlocked)
	}
	if len(rBlocked.CurrentTags) != 1 || rBlocked.CurrentTags[0] != "高意向" {
		t.Fatalf("expected 高意向 preserved, got %v", rBlocked.CurrentTags)
	}

	// 4. auto_opt_out + escalate_im + AI candidate registration.
	rAct, err := st.ApplyCustomerTags(ctx, tidA, TagApplyInput{
		EntryID:        ent.ID,
		ActorKind:      "postcall_auto",
		AddTags:        []string{"要求免打扰", "需人工回电"},
		CandidateNames: []string{"异地转入"},
		Reason:         "命中拒访与人工回电并提炼新特征",
	})
	if err != nil {
		t.Fatalf("ApplyCustomerTags actions+candidate: %v", err)
	}
	if !rAct.AutoOptedOut || !rAct.ShouldEscalateIM {
		t.Fatalf("expected AutoOptedOut=true and ShouldEscalateIM=true, got %+v", rAct)
	}
	if len(rAct.CandidateTags) != 1 || rAct.CandidateTags[0] != "异地转入" {
		t.Fatalf("expected CandidateTags=[异地转入], got %v", rAct.CandidateTags)
	}

	reloaded, err := st.GetEntry(ctx, tidA, ent.ID)
	if err != nil {
		t.Fatalf("GetEntry: %v", err)
	}
	if !reloaded.OptOut {
		t.Fatalf("expected entries.opt_out=true after auto_opt_out tag")
	}
	if len(reloaded.LockedTags) != 1 || reloaded.LockedTags[0] != "高意向" {
		t.Fatalf("expected persisted locked_tags=[高意向], got %v", reloaded.LockedTags)
	}

	// Verify tag_events timeline and cross-tenant isolation.
	eventsA, err := st.ListTagEvents(ctx, tidA, ent.ID, 20)
	if err != nil || len(eventsA) != 3 {
		t.Fatalf("expected 3 tag_events for tidA entry, got %d err=%v", len(eventsA), err)
	}
	eventsB, err := st.ListTagEvents(ctx, tidB, ent.ID, 20)
	if err != nil || len(eventsB) != 0 {
		t.Fatalf("expected 0 cross-tenant tag_events for tidB, got %d err=%v", len(eventsB), err)
	}
}

func TestPromoteMergeTagsAndBatchByTags(t *testing.T) {
	st, _ := setupRLSStore(t)
	ctx := context.Background()

	suf := NewUUIDv7()[24:]
	tid := "t_pm_" + suf
	if _, err := st.UpsertTenant(ctx, Tenant{
		TenantID: tid,
		Code:     tid,
		Name:     "Org " + tid,
		Edition:  "cloud",
		Tier:     "pro",
		Status:   "active",
	}); err != nil {
		t.Fatalf("upsert tenant: %v", err)
	}
	defs, err := st.EnsureDefaultTags(ctx, tid)
	if err != nil {
		t.Fatalf("EnsureDefaultTags: %v", err)
	}
	var highIntentID string
	for _, d := range defs {
		if d.Name == "高意向" {
			highIntentID = d.ID
			break
		}
	}
	if highIntentID == "" {
		t.Fatalf("missing default tag 高意向")
	}

	e1, err := st.UpsertEntry(ctx, tid, Entry{ID: "ent_" + NewUUIDv7(), Name: "客甲", Phone: "1391111" + suf[:4]})
	if err != nil {
		t.Fatalf("upsert e1: %v", err)
	}
	e2, err := st.UpsertEntry(ctx, tid, Entry{ID: "ent_" + NewUUIDv7(), Name: "客乙", Phone: "1392222" + suf[:4]})
	if err != nil {
		t.Fatalf("upsert e2: %v", err)
	}
	e3, err := st.UpsertEntry(ctx, tid, Entry{ID: "ent_" + NewUUIDv7(), Name: "客丙退订", Phone: "1393333" + suf[:4], OptOut: true})
	if err != nil {
		t.Fatalf("upsert e3: %v", err)
	}

	for _, eid := range []string{e1.ID, e2.ID} {
		if _, err := st.ApplyCustomerTags(ctx, tid, TagApplyInput{
			EntryID:        eid,
			ActorKind:      "postcall_auto",
			CandidateNames: []string{"急单加急", "企业大单"},
		}); err != nil {
			t.Fatalf("apply candidates to %s: %v", eid, err)
		}
	}
	if _, err := st.ApplyCustomerTags(ctx, tid, TagApplyInput{
		EntryID:   e2.ID,
		ActorKind: "manual",
		AddTags:   []string{"暂不需要"},
	}); err != nil {
		t.Fatalf("add exclude tag to e2: %v", err)
	}
	if _, err := st.ApplyCustomerTags(ctx, tid, TagApplyInput{
		EntryID:   e3.ID,
		ActorKind: "manual",
		AddTags:   []string{"高意向"},
	}); err != nil {
		t.Fatalf("add 高意向 to opted-out e3: %v", err)
	}

	cands, err := st.ListTagDefs(ctx, tid, "", "candidate")
	if err != nil || len(cands) != 2 {
		t.Fatalf("expected 2 candidate tags, got %d err=%v", len(cands), err)
	}
	var rushID, bigID string
	for _, c := range cands {
		if c.Name == "急单加急" {
			rushID = c.ID
		}
		if c.Name == "企业大单" {
			bigID = c.ID
		}
	}

	// Promote 企业大单 to preset.
	esc := true
	promoted, err := st.PromoteCandidateTag(ctx, tid, bigID, TagPromoteInput{
		Color:      "emerald",
		Criteria:   "采购额超十万企业客户",
		EscalateIM: &esc,
	})
	if err != nil {
		t.Fatalf("PromoteCandidateTag: %v", err)
	}
	if promoted.Kind != "preset" || !promoted.EscalateIM || promoted.Color != "emerald" {
		t.Fatalf("unexpected promoted tag: %+v", promoted)
	}

	// Merge 急单加急 -> 高意向 and verify historical entries rewritten.
	mergedCnt, err := st.MergeTagDefs(ctx, tid, rushID, highIntentID, "运营主管")
	if err != nil {
		t.Fatalf("MergeTagDefs: %v", err)
	}
	if mergedCnt != 2 {
		t.Fatalf("expected 2 rewritten entries on merge, got %d", mergedCnt)
	}
	if _, err := st.GetTagDef(ctx, tid, rushID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected merged source tag deleted, got %v", err)
	}
	re1, err := st.GetEntry(ctx, tid, e1.ID)
	if err != nil {
		t.Fatalf("GetEntry e1: %v", err)
	}
	if indexOfString(ParseEntryTags(re1.Tags), "高意向") < 0 || indexOfString(ParseEntryTags(re1.Tags), "急单加急") >= 0 {
		t.Fatalf("expected e1 tags rewritten from 急单加急 to 高意向, got %q", re1.Tags)
	}
	e1Evs, err := st.ListTagEvents(ctx, tid, e1.ID, 5)
	if err != nil || len(e1Evs) == 0 || e1Evs[0].ActorKind != "tag_merge" {
		t.Fatalf("expected latest event to be tag_merge, got %+v err=%v", e1Evs, err)
	}

	// FindEntriesByTags: include 高意向, exclude 暂不需要, excludeOptOut=true => only e1.
	matched, err := st.FindEntriesByTags(ctx, tid, []string{"高意向"}, []string{"暂不需要"}, true, 50)
	if err != nil {
		t.Fatalf("FindEntriesByTags: %v", err)
	}
	if len(matched) != 1 || matched[0].ID != e1.ID {
		t.Fatalf("expected only e1 matched, got %+v", matched)
	}

	// CreateBatch with source="tags" resolves 高意向 minus 暂不需要 (e1 active + e3 opted-out).
	bat, err := st.CreateBatch(ctx, tid, BatchCreate{
		Name:        "高意向回访批次",
		Source:      "tags",
		IncludeTags: []string{"高意向"},
		ExcludeTags: []string{"暂不需要"},
		CreatedBy:   "tester",
	})
	if err != nil {
		t.Fatalf("CreateBatch source=tags: %v", err)
	}
	if bat.Source != "tags" || bat.TotalCount != 1 || bat.SkippedOptOut != 1 {
		t.Fatalf("expected TotalCount=1 SkippedOptOut=1, got %+v", bat)
	}
}
