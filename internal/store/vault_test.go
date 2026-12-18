package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestSecretJSONAndLogRedaction(t *testing.T) {
	dek := []byte("super-secret-dek-material-32bytes!!")
	enc := []byte("super-secret-cipher-blob-32bytes!!")

	ten := Tenant{TenantID: "org_red", Name: "Redacted Org", DEKWrap: dek}
	trk := Trunk{TenantID: "org_red", ID: "trk_1", Name: "GW", SecretEnc: enc, HasSecret: true, SecretHint: "••••1234"}
	crd := ProviderCred{TenantID: "org_red", ID: "prc_1", Category: "chat", Protocol: "openai_compat", Name: "LLM", SecretEnc: enc, HasSecret: true, SecretHint: "••••9999"}
	env := ProviderCredEnvelope{TenantID: "org_red", CredID: "prc_1", Category: "chat", SecretEnc: enc, DEKWrap: dek}
	chn := ProviderCredChain{TenantID: "org_red", ModelMode: "tenant_self", DEKWrap: dek, Creds: []ProviderCredEnvelope{env}}
	sip := SIPRegCred{TenantID: "org_red", TrunkID: "trk_1", ManagedBy: "tenant", AuthUser: "gw_red_01", SecretEnc: enc, DEKWrap: dek, Enabled: true}
	dkr := TenantDEKRow{TenantID: "org_red", DEKWrap: dek}

	for name, val := range map[string]any{
		"tenant":   ten,
		"trunk":    trk,
		"cred":     crd,
		"envelope": env,
		"chain":    chn,
		"sip_reg":  sip,
		"dek_row":  dkr,
	} {
		raw, err := json.Marshal(val)
		if err != nil {
			t.Fatalf("marshal %s: %v", name, err)
		}
		js := string(raw)
		if strings.Contains(js, "dek_wrap") || strings.Contains(js, "secret_enc") {
			t.Fatalf("%s json leaked secret key: %s", name, js)
		}
		if strings.Contains(js, "super-secret") {
			t.Fatalf("%s json leaked secret bytes: %s", name, js)
		}
	}

	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	logger.Info("inspect", "tenant", ten, "trunk", trk, "cred", crd, "env", env, "chain", chn, "sip", sip, "dek", dkr)
	logged := buf.String()
	if strings.Contains(logged, "super-secret") {
		t.Fatalf("slog output leaked secret bytes: %s", logged)
	}
	if !strings.Contains(logged, "[REDACTED]") {
		t.Fatalf("expected [REDACTED] in slog output: %s", logged)
	}
}

func TestVaultMigration23TablesAnd13SysFuncs(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("TONE_TEST_PG_DSN"))
	if dsn == "" {
		t.Skip("TONE_TEST_PG_DSN is not set; skipping PostgreSQL 17 vault tests")
	}

	ctx := context.Background()
	adminPool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("open admin pool: %v", err)
	}
	defer adminPool.Close()

	if err := Migrate(ctx, adminPool); err != nil {
		t.Fatalf("first migrate: %v", err)
	}
	if err := Migrate(ctx, adminPool); err != nil {
		t.Fatalf("second idempotent migrate: %v", err)
	}

	var migCnt, pubTables, rlsEnabled, rlsForced, sysFuncs int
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
		t.Fatalf("inspect public tables rls: %v", err)
	}
	if pubTables != 26 || rlsEnabled != 26 || rlsForced != 26 {
		t.Fatalf("expected 26/26/26 RLS tables, got total=%d enabled=%d forced=%d", pubTables, rlsEnabled, rlsForced)
	}

	if err := adminPool.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM pg_catalog.pg_proc p
		JOIN pg_catalog.pg_namespace n ON n.oid = p.pronamespace
		WHERE n.nspname = 'tone_sys'
		  AND p.proname IN ('sys_resolve_provider_cred', 'sys_touch_sip_registration', 'sys_resolve_cred_chain', 'sys_resolve_sip_reg')
		  AND p.prosecdef = true
		  AND pg_get_userbyid(p.proowner) = 'tone_sys'
	`).Scan(&sysFuncs); err != nil {
		t.Fatalf("inspect new tone_sys functions: %v", err)
	}
	if sysFuncs != 4 {
		t.Fatalf("expected all 4 vault tone_sys SECURITY DEFINER functions owned by tone_sys, got %d", sysFuncs)
	}

	var canExecChain, canExecSIPReg bool
	if err := adminPool.QueryRow(ctx, `
		SELECT
			has_function_privilege('tone_app', 'tone_sys.sys_resolve_cred_chain(text,text,text)', 'EXECUTE'),
			has_function_privilege('tone_app', 'tone_sys.sys_resolve_sip_reg(text)', 'EXECUTE')
	`).Scan(&canExecChain, &canExecSIPReg); err != nil {
		t.Fatalf("inspect tone_app execute privileges: %v", err)
	}
	if !canExecChain || !canExecSIPReg {
		t.Fatalf("expected tone_app EXECUTE on new tone_sys functions, got chain=%v sip_reg=%v", canExecChain, canExecSIPReg)
	}
}

func TestOpsTenantProtectionAndExclusion(t *testing.T) {
	st, _ := setupRLSStore(t)
	ctx := context.Background()

	if _, err := st.UpsertTenant(ctx, Tenant{
		TenantID: "ops",
		Name:     "Ops Control",
		Edition:  "cloud",
		Status:   "active",
	}); err != nil {
		t.Fatalf("upsert ops tenant: %v", err)
	}
	if _, err := st.UpsertTenant(ctx, Tenant{
		TenantID: "org_alpha",
		Name:     "Alpha Org",
		Edition:  "cloud",
		Status:   "active",
	}); err != nil {
		t.Fatalf("upsert org_alpha: %v", err)
	}

	suspended := "suspended"
	if _, err := st.UpdateTenantOps(ctx, "ops", TenantOpsPatch{Status: &suspended}); !errors.Is(err, ErrOpsTenantProtected) {
		t.Fatalf("expected ErrOpsTenantProtected on suspend ops, got %v", err)
	}

	delErr := st.WithTx(ctx, "ops", func(tx pgx.Tx) error {
		_, e := tx.Exec(ctx, `DELETE FROM tenants WHERE tenant_id = 'ops'`)
		return e
	})
	if delErr == nil || !strings.Contains(delErr.Error(), "ops_tenant_protected") {
		t.Fatalf("expected ops_tenant_protected on delete ops, got %v", delErr)
	}

	list, err := st.OpsListTenants(ctx)
	if err != nil {
		t.Fatalf("ops list tenants: %v", err)
	}
	for _, item := range list {
		if item.TenantID == "ops" {
			t.Fatalf("ops tenant must be excluded from OpsListTenants")
		}
	}
}

func TestVaultDEKWrapAndProviderCredsWaterfall(t *testing.T) {
	st, _ := setupRLSStore(t)
	ctx := context.Background()

	if _, err := st.UpsertTenant(ctx, Tenant{
		TenantID: "org_alpha",
		Name:     "Alpha Vault",
		Edition:  "onprem",
		Status:   "active",
	}); err != nil {
		t.Fatalf("upsert tenant: %v", err)
	}

	cand1 := bytes.Repeat([]byte{0x11}, 62)
	cand2 := bytes.Repeat([]byte{0x22}, 62)
	eff1, created1, err := st.EnsureDEKWrap(ctx, "org_alpha", cand1)
	if err != nil || !created1 || !bytes.Equal(eff1, cand1) {
		t.Fatalf("first EnsureDEKWrap failed: created=%v err=%v", created1, err)
	}
	eff2, created2, err := st.EnsureDEKWrap(ctx, "org_alpha", cand2)
	if err != nil || created2 || !bytes.Equal(eff2, cand1) {
		t.Fatalf("second EnsureDEKWrap must preserve winner: created=%v err=%v", created2, err)
	}

	// Free local Strata endpoint (auth_scheme='none', secret_enc=nil)
	localCred, err := st.UpsertProviderCred(ctx, "org_alpha", ProviderCred{
		ID:         "prc_local",
		Category:   "chat",
		Protocol:   "strata_local",
		Name:       "Strata Local",
		BaseURL:    "http://127.0.0.1:8000",
		ModelName:  "Qwen4-35B-A3B",
		AuthScheme: "none",
		ManagedBy:  "tenant",
		Priority:   2,
		IsDefault:  true,
		Enabled:    true,
	}, "org_admin")
	if err != nil {
		t.Fatalf("upsert local none cred: %v", err)
	}
	if localCred.HasSecret || len(localCred.SecretEnc) != 0 {
		t.Fatalf("expected no secret on auth_scheme=none cred")
	}

	// Ops-managed encrypted backup credential (>= 29 bytes)
	cipherBlob := bytes.Repeat([]byte{0xAB}, 48)
	opsCred, err := st.UpsertProviderCred(ctx, "org_alpha", ProviderCred{
		ID:         "prc_ops",
		Category:   "chat",
		Protocol:   "openai_compat",
		Name:       "Ops Cloud Chat",
		BaseURL:    "https://api.example.com/v1",
		ModelName:  "chat-v1",
		AuthScheme: "bearer",
		SecretEnc:  cipherBlob,
		SecretHint: "••••9999",
		ManagedBy:  "ops",
		Priority:   1,
		IsDefault:  true,
		Enabled:    true,
	}, "super_admin")
	if err != nil {
		t.Fatalf("upsert ops cred: %v", err)
	}
	if !opsCred.HasSecret || len(opsCred.SecretEnc) != 0 || opsCred.SecretHint != "••••9999" {
		t.Fatalf("unexpected write-only projection: has=%v encLen=%d hint=%q", opsCred.HasSecret, len(opsCred.SecretEnc), opsCred.SecretHint)
	}

	// Tenant admin cannot mutate ops-owned credential
	if err := st.DeleteProviderCred(ctx, "org_alpha", "prc_ops", "org_admin"); !errors.Is(err, ErrOpsManagedLocked) {
		t.Fatalf("expected ErrOpsManagedLocked deleting ops cred as org_admin, got %v", err)
	}

	// Waterfall under tenant_self: tenant cred first, ops cred second
	chain, err := st.ResolveProviderCreds(ctx, "org_alpha", "chat", "")
	if err != nil {
		t.Fatalf("resolve creds (tenant_self): %v", err)
	}
	if chain.ModelMode != "tenant_self" || !chain.AllowGlobalFallback || !bytes.Equal(chain.DEKWrap, cand1) {
		t.Fatalf("unexpected tenant_self governance header: %+v", chain)
	}
	if len(chain.Creds) != 2 || chain.Creds[0].CredID != "prc_local" || chain.Creds[1].CredID != "prc_ops" {
		t.Fatalf("unexpected tenant_self order: %+v", chain.Creds)
	}

	// Anti-lockout: sip_mode=ops_managed + allow_global_fallback=false without ops trunk -> ErrLockWithoutResource
	opsMode := "ops_managed"
	noFallback := false
	if _, err := st.UpdateTenantOps(ctx, "org_alpha", TenantOpsPatch{
		SIPMode:             &opsMode,
		AllowGlobalFallback: &noFallback,
	}); !errors.Is(err, ErrLockWithoutResource) {
		t.Fatalf("expected ErrLockWithoutResource for sip_mode without ops trunk, got %v", err)
	}

	// Locking model_mode=ops_managed succeeds because prc_ops exists
	updatedTenant, err := st.UpdateTenantOps(ctx, "org_alpha", TenantOpsPatch{
		ModelMode:           &opsMode,
		AllowGlobalFallback: &noFallback,
	})
	if err != nil {
		t.Fatalf("lock model_mode=ops_managed: %v", err)
	}
	if updatedTenant.ModelMode != "ops_managed" || updatedTenant.AllowGlobalFallback || updatedTenant.CredEpoch < 2 {
		t.Fatalf("unexpected updated tenant governance: %+v", updatedTenant)
	}

	// Under ops_managed, even passing tenant credID must skip tenant cred and return only ops cred
	chainLocked, err := st.ResolveProviderCreds(ctx, "org_alpha", "chat", "prc_local")
	if err != nil {
		t.Fatalf("resolve creds (ops_managed): %v", err)
	}
	if chainLocked.ModelMode != "ops_managed" || chainLocked.AllowGlobalFallback || chainLocked.CredEpoch < 2 {
		t.Fatalf("unexpected locked governance header: %+v", chainLocked)
	}
	if len(chainLocked.Creds) != 1 || chainLocked.Creds[0].CredID != "prc_ops" || !bytes.Equal(chainLocked.Creds[0].DEKWrap, cand1) {
		t.Fatalf("expected only prc_ops under ops_managed, got %+v", chainLocked.Creds)
	}

	// Empty-creds governance lock closure: category "realtime" has 0 rows, yet LEFT JOIN
	// must still return allow_global_fallback=false, model_mode=ops_managed, cred_epoch, dek_wrap!
	emptyChain, err := st.ResolveProviderCreds(ctx, "org_alpha", "realtime", "")
	if err != nil {
		t.Fatalf("resolve empty category cred chain: %v", err)
	}
	if len(emptyChain.Creds) != 0 {
		t.Fatalf("expected 0 realtime creds, got %d", len(emptyChain.Creds))
	}
	if emptyChain.AllowGlobalFallback || emptyChain.ModelMode != "ops_managed" || emptyChain.CredEpoch < 2 || !bytes.Equal(emptyChain.DEKWrap, cand1) {
		t.Fatalf("empty cred chain lost tenant governance header: %+v", emptyChain)
	}

	// Unknown tenant returns ErrNotFound
	if _, err := st.ResolveProviderCreds(ctx, "org_missing", "chat", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing tenant, got %v", err)
	}
}

func TestTrunkReverseRegAndGetCallAlignment(t *testing.T) {
	st, _ := setupRLSStore(t)
	ctx := context.Background()

	if _, err := st.UpsertTenant(ctx, Tenant{
		TenantID: "org_alpha",
		Name:     "Alpha Trunk",
		Edition:  "onprem",
		Status:   "active",
	}); err != nil {
		t.Fatalf("upsert tenant: %v", err)
	}

	secretEnc := bytes.Repeat([]byte{0xCD}, 40)
	trk, err := st.UpsertTrunkAs(ctx, "org_alpha", Trunk{
		ID:         "trk_rev",
		Name:       "Weak-Current Reverse GW",
		Mode:       "reverse_reg",
		Host:       "",
		AuthUser:   "gw_alpha_01",
		SecretEnc:  secretEnc,
		SecretHint: "••••5678",
		ManagedBy:  "tenant",
		Enabled:    true,
	}, "org_admin")
	if err != nil {
		t.Fatalf("upsert reverse_reg trunk: %v", err)
	}
	if !trk.HasSecret || len(trk.SecretEnc) != 0 || trk.SecretHint != "••••5678" {
		t.Fatalf("unexpected trunk projection: %+v", trk)
	}

	tid, kid, enc, enabled, err := st.ResolveSIPTrunk(ctx, "gw_alpha_01")
	if err != nil || tid != "org_alpha" || kid != "trk_rev" || !enabled || !bytes.Equal(enc, secretEnc) {
		t.Fatalf("ResolveSIPTrunk mismatch: tid=%s kid=%s enabled=%v err=%v", tid, kid, enabled, err)
	}

	ok, err := st.TouchSIPRegistration(ctx, SIPRegTouchInput{
		TenantID:   "org_alpha",
		TrunkID:    "trk_rev",
		SourceAddr: "192.168.10.55:5060",
		ContactURI: "sip:gw_alpha_01@192.168.10.55:5060",
		UserAgent:  "Grandstream HT818",
		ExpiresSec: 120,
	})
	if err != nil || !ok {
		t.Fatalf("TouchSIPRegistration failed: ok=%v err=%v", ok, err)
	}

	rtt := 14
	if err := st.UpdateTrunkProbe(ctx, "org_alpha", "trk_rev", TrunkProbeUpdate{
		Status: "ok",
		RTTMS:  &rtt,
		Detail: "SIP 200 OK",
		At:     time.Now().UTC(),
	}); err != nil {
		t.Fatalf("UpdateTrunkProbe failed: %v", err)
	}

	gotTrk, err := st.GetTrunk(ctx, "org_alpha", "trk_rev")
	if err != nil {
		t.Fatalf("GetTrunk failed: %v", err)
	}
	if gotTrk.RegSourceAddr != "192.168.10.55:5060" || gotTrk.ProbeStatus != "ok" || gotTrk.ProbeRTTMS == nil || *gotTrk.ProbeRTTMS != 14 {
		t.Fatalf("unexpected trunk after reg+probe: %+v", gotTrk)
	}

	// Verify GetCall partition-pruned UUIDv7 + ext_call_id fallback with full 005 columns
	callID := NewUUIDv7()
	created, err := st.CreateCall(ctx, "org_alpha", Call{
		ID:         callID,
		ExtCallID:  "sip-ext-9988",
		Direction:  "inbound",
		Caller:     "13800138000",
		Callee:     "4008001234",
		Status:     "active",
		Resolution: "ai_auto",
		Summary:    "test summary",
	})
	if err != nil {
		t.Fatalf("create call: %v", err)
	}
	byID, err := st.GetCall(ctx, "org_alpha", created.ID)
	if err != nil || byID.ExtCallID != "sip-ext-9988" || byID.Summary != "test summary" {
		t.Fatalf("GetCall by UUIDv7 mismatch: %+v err=%v", byID, err)
	}
	byExt, err := st.GetCall(ctx, "org_alpha", "sip-ext-9988")
	if err != nil || byExt.ID != created.ID {
		t.Fatalf("GetCall by ext_call_id mismatch: %+v err=%v", byExt, err)
	}
}

func TestResolveSIPRegistrationAndGovernance(t *testing.T) {
	st, _ := setupRLSStore(t)
	ctx := context.Background()
	tid := "org_sip_" + NewUUIDv7()[24:]
	t.Cleanup(func() {
		_ = st.WithTx(context.Background(), tid, func(tx pgx.Tx) error {
			_, _ = tx.Exec(context.Background(), `DELETE FROM public.trunks WHERE tenant_id = $1`, tid)
			_, _ = tx.Exec(context.Background(), `DELETE FROM public.provider_creds WHERE tenant_id = $1`, tid)
			_, _ = tx.Exec(context.Background(), `DELETE FROM public.tenants WHERE tenant_id = $1`, tid)
			return nil
		})
	})

	if _, err := st.UpsertTenant(ctx, Tenant{
		TenantID: tid,
		Name:     "SIP Reg Org",
		Edition:  "onprem",
		Status:   "active",
	}); err != nil {
		t.Fatalf("upsert %s: %v", tid, err)
	}
	dekWrap := bytes.Repeat([]byte{0x44}, 62)
	if _, _, err := st.EnsureDEKWrap(ctx, tid, dekWrap); err != nil {
		t.Fatalf("EnsureDEKWrap: %v", err)
	}

	tenantAuthUser := "gw_t_" + NewUUIDv7()[24:]
	tenantSecret := bytes.Repeat([]byte{0xA1}, 40)
	if _, err := st.UpsertTrunkAs(ctx, tid, Trunk{
		ID:         "trk_rev_t",
		Name:       "Tenant Reverse GW",
		Mode:       "reverse_reg",
		AuthUser:   tenantAuthUser,
		SecretEnc:  tenantSecret,
		SecretHint: "••••1111",
		ManagedBy:  "tenant",
		Enabled:    true,
	}, "org_admin"); err != nil {
		t.Fatalf("upsert tenant reverse_reg trunk: %v", err)
	}

	opsAuthUser := "gw_o_" + NewUUIDv7()[24:]
	opsSecret := bytes.Repeat([]byte{0xB2}, 40)
	if _, err := st.UpsertTrunkAs(ctx, tid, Trunk{
		ID:         "trk_rev_ops",
		Name:       "Ops Reverse GW",
		Mode:       "reverse_reg",
		AuthUser:   opsAuthUser,
		SecretEnc:  opsSecret,
		SecretHint: "••••2222",
		ManagedBy:  "ops",
		Enabled:    true,
	}, "super_admin"); err != nil {
		t.Fatalf("upsert ops reverse_reg trunk: %v", err)
	}

	// Under tenant_self, tenant reverse_reg trunk resolves with full envelope metadata.
	reg, err := st.ResolveSIPRegistration(ctx, tenantAuthUser)
	if err != nil {
		t.Fatalf("ResolveSIPRegistration(tenant): %v", err)
	}
	if reg.TenantID != tid || reg.TrunkID != "trk_rev_t" || reg.ManagedBy != "tenant" ||
		reg.AuthUser != tenantAuthUser || !reg.Enabled ||
		!bytes.Equal(reg.SecretEnc, tenantSecret) || !bytes.Equal(reg.DEKWrap, dekWrap) {
		t.Fatalf("unexpected tenant SIPRegCred: %+v", reg)
	}

	// Lock sip_mode=ops_managed -> tenant reverse_reg trunk must be blocked; ops trunk still resolves.
	opsMode := "ops_managed"
	if _, err := st.UpdateTenantOps(ctx, tid, TenantOpsPatch{SIPMode: &opsMode}); err != nil {
		t.Fatalf("lock sip_mode=ops_managed: %v", err)
	}
	if _, err := st.ResolveSIPRegistration(ctx, tenantAuthUser); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for tenant reverse_reg trunk under ops_managed, got %v", err)
	}
	opsReg, err := st.ResolveSIPRegistration(ctx, opsAuthUser)
	if err != nil {
		t.Fatalf("ResolveSIPRegistration(ops): %v", err)
	}
	if opsReg.TrunkID != "trk_rev_ops" || opsReg.ManagedBy != "ops" ||
		!bytes.Equal(opsReg.SecretEnc, opsSecret) || !bytes.Equal(opsReg.DEKWrap, dekWrap) {
		t.Fatalf("unexpected ops SIPRegCred: %+v", opsReg)
	}
}

func TestListTenantsWithDEKWrapAndCASRewrap(t *testing.T) {
	st, _ := setupRLSStore(t)
	ctx := context.Background()
	tidA := "org_rw_" + NewUUIDv7()[24:]
	tidEmpty := "org_em_" + NewUUIDv7()[24:]
	t.Cleanup(func() {
		for _, id := range []string{tidA, tidEmpty} {
			_ = st.WithTx(context.Background(), id, func(tx pgx.Tx) error {
				_, _ = tx.Exec(context.Background(), `DELETE FROM public.trunks WHERE tenant_id = $1`, id)
				_, _ = tx.Exec(context.Background(), `DELETE FROM public.provider_creds WHERE tenant_id = $1`, id)
				_, _ = tx.Exec(context.Background(), `DELETE FROM public.tenants WHERE tenant_id = $1`, id)
				return nil
			})
		}
	})

	for _, tid := range []string{"ops", tidA, tidEmpty} {
		if _, err := st.UpsertTenant(ctx, Tenant{
			TenantID: tid,
			Name:     "Tenant " + tid,
			Edition:  "onprem",
			Status:   "active",
		}); err != nil {
			t.Fatalf("upsert %s: %v", tid, err)
		}
	}

	wrapOps := bytes.Repeat([]byte{0x10}, 62)
	wrapA := bytes.Repeat([]byte{0x20}, 62)
	wrapANew := bytes.Repeat([]byte{0x30}, 62)
	wrapStale := bytes.Repeat([]byte{0x99}, 62)

	effOps, _, err := st.EnsureDEKWrap(ctx, "ops", wrapOps)
	if err != nil {
		t.Fatalf("EnsureDEKWrap ops: %v", err)
	}
	if _, _, err := st.EnsureDEKWrap(ctx, tidA, wrapA); err != nil {
		t.Fatalf("EnsureDEKWrap %s: %v", tidA, err)
	}

	rows, err := st.ListTenantsWithDEKWrap(ctx)
	if err != nil {
		t.Fatalf("ListTenantsWithDEKWrap: %v", err)
	}
	found := make(map[string][]byte, len(rows))
	for _, r := range rows {
		found[r.TenantID] = r.DEKWrap
	}
	if !bytes.Equal(found["ops"], effOps) {
		t.Fatalf("expected ops dek_wrap in ListTenantsWithDEKWrap, got %x", found["ops"])
	}
	if !bytes.Equal(found[tidA], wrapA) {
		t.Fatalf("expected %s dek_wrap in ListTenantsWithDEKWrap, got %x", tidA, found[tidA])
	}
	if _, exists := found[tidEmpty]; exists {
		t.Fatalf("%s without dek_wrap must not be returned", tidEmpty)
	}

	// CAS with mismatched oldWrap must return false without mutating.
	ok, err := st.UpdateTenantDEKWrapCAS(ctx, tidA, wrapStale, wrapANew)
	if err != nil || ok {
		t.Fatalf("expected CAS miss (false, nil), got ok=%v err=%v", ok, err)
	}
	// CAS with matching oldWrap succeeds atomically.
	ok, err = st.UpdateTenantDEKWrapCAS(ctx, tidA, wrapA, wrapANew)
	if err != nil || !ok {
		t.Fatalf("expected CAS hit (true, nil), got ok=%v err=%v", ok, err)
	}
	got, err := st.GetTenantDEKWrap(ctx, tidA)
	if err != nil || !bytes.Equal(got, wrapANew) {
		t.Fatalf("expected updated dek_wrap after CAS, got %x err=%v", got, err)
	}
}

func TestNormalizeSchemaSpecAndPutSchema(t *testing.T) {
	// Top-level array with camelCase keys -> canonical {"fields":[...]}
	arrRaw := json.RawMessage(`[{"key":"caller_name","label":"联系人","dataType":"text","required":true,"needEvidence":true}]`)
	normArr, fieldsArr := NormalizeSchemaSpec(arrRaw)
	if len(fieldsArr) != 1 || fieldsArr[0].Key != "caller_name" || fieldsArr[0].DataType != "text" || !fieldsArr[0].NeedEvidence || !fieldsArr[0].Required {
		t.Fatalf("unexpected normalized array fields: %+v", fieldsArr)
	}
	if !strings.HasPrefix(string(normArr), `{"fields":[`) || !strings.Contains(string(normArr), `"data_type":"text"`) || !strings.Contains(string(normArr), `"need_evidence":true`) {
		t.Fatalf("unexpected canonical array JSON: %s", string(normArr))
	}

	// Object with fields using type/options/pattern
	objRaw := json.RawMessage(`{"fields":[{"key":"urgency","label":"紧急程度","type":"enum","options":["普通","加急"],"pattern":"^(普通|加急)$"}]}`)
	normObj, fieldsObj := NormalizeSchemaSpec(objRaw)
	if len(fieldsObj) != 1 || fieldsObj[0].Type != "enum" || fieldsObj[0].DataType != "enum" || len(fieldsObj[0].Options) != 2 || fieldsObj[0].Pattern == "" {
		t.Fatalf("unexpected normalized object fields: %+v", fieldsObj)
	}
	if !strings.HasPrefix(string(normObj), `{"fields":[`) {
		t.Fatalf("unexpected canonical object JSON: %s", string(normObj))
	}

	// String array shorthand {"fields":["intent","budget"]}
	strRaw := json.RawMessage(`{"fields":["intent","budget"]}`)
	_, fieldsStr := NormalizeSchemaSpec(strRaw)
	if len(fieldsStr) != 2 || fieldsStr[0].Key != "intent" || fieldsStr[1].Key != "budget" {
		t.Fatalf("unexpected string array fields: %+v", fieldsStr)
	}

	// Legacy JSON Schema object without fields is preserved intact
	legacyRaw := json.RawMessage(`{"type":"object","properties":{"ok":{"type":"boolean"}}}`)
	normLegacy, fieldsLegacy := NormalizeSchemaSpec(legacyRaw)
	if len(fieldsLegacy) != 0 || string(normLegacy) != string(legacyRaw) {
		t.Fatalf("legacy schema mutated: norm=%s fields=%+v", string(normLegacy), fieldsLegacy)
	}

	// End-to-end PutSchema normalizes top-level array before storing in PG.
	if strings.TrimSpace(os.Getenv("TONE_TEST_PG_DSN")) == "" {
		return
	}
	st, _ := setupRLSStore(t)
	ctx := context.Background()
	tid := "org_sch_" + NewUUIDv7()[24:]
	t.Cleanup(func() {
		_ = st.WithTx(context.Background(), tid, func(tx pgx.Tx) error {
			_, _ = tx.Exec(context.Background(), `DELETE FROM public.schemas WHERE tenant_id = $1`, tid)
			_, _ = tx.Exec(context.Background(), `DELETE FROM public.tenants WHERE tenant_id = $1`, tid)
			return nil
		})
	})
	if _, err := st.UpsertTenant(ctx, Tenant{TenantID: tid, Name: "Schema Org", Edition: "onprem", Status: "active"}); err != nil {
		t.Fatalf("upsert %s: %v", tid, err)
	}
	saved, err := st.PutSchema(ctx, tid, Schema{
		Code:         "intake_arr",
		Title:        "数组形态表单",
		Spec:         arrRaw,
		NeedEvidence: true,
	})
	if err != nil {
		t.Fatalf("PutSchema array spec: %v", err)
	}
	_, parsed := NormalizeSchemaSpec(saved.Spec)
	if len(parsed) != 1 || parsed[0].Key != "caller_name" || !parsed[0].NeedEvidence {
		t.Fatalf("stored schema spec not canonical: %s", string(saved.Spec))
	}
	if !strings.Contains(string(saved.Spec), `"fields"`) {
		t.Fatalf("expected stored spec to be canonical object with fields key, got %s", string(saved.Spec))
	}
}

func TestProviderCredLocalOmniRoundTrip(t *testing.T) {
	if strings.TrimSpace(os.Getenv("TONE_TEST_PG_DSN")) == "" {
		t.Skip("TONE_TEST_PG_DSN is not set; skipping local_omni provider_creds PG17 test")
	}
	st, _ := setupRLSStore(t)
	ctx := context.Background()
	tid := "org_omni_" + NewUUIDv7()[24:]
	t.Cleanup(func() {
		_ = st.WithTx(context.Background(), tid, func(tx pgx.Tx) error {
			_, _ = tx.Exec(context.Background(), `DELETE FROM public.provider_creds WHERE tenant_id = $1`, tid)
			_, _ = tx.Exec(context.Background(), `DELETE FROM public.tenants WHERE tenant_id = $1`, tid)
			return nil
		})
	})

	if _, err := st.UpsertTenant(ctx, Tenant{
		TenantID: tid,
		Name:     "Local Omni Org",
		Edition:  "onprem",
		Status:   "active",
	}); err != nil {
		t.Fatalf("upsert tenant: %v", err)
	}

	extra := json.RawMessage(`{"transport":"ws_realtime","voice_out":"hybrid_tts","sample_rate":16000,"omni_voice":"Chelsie"}`)
	saved, err := st.UpsertProviderCred(ctx, tid, ProviderCred{
		ID:         "prc_local_omni_01",
		Category:   "realtime",
		Protocol:   ProtocolLocalOmni,
		Name:       "LAN Omni Engine",
		BaseURL:    "ws://10.0.0.12:8007/v1/realtime",
		ModelName:  "Qwen3-Omni-30B-A3B",
		AuthScheme: "none",
		ExtraCfg:   extra,
		ManagedBy:  "tenant",
		Priority:   1,
		IsDefault:  true,
		Enabled:    true,
	}, "tenant_admin")
	if err != nil {
		t.Fatalf("UpsertProviderCred local_omni: %v", err)
	}
	if saved.Category != "realtime" || saved.Protocol != ProtocolLocalOmni {
		t.Fatalf("unexpected saved cred: category=%q protocol=%q", saved.Category, saved.Protocol)
	}

	listed, err := st.ListProviderCreds(ctx, tid, "realtime")
	if err != nil {
		t.Fatalf("ListProviderCreds realtime: %v", err)
	}
	if len(listed) != 1 || listed[0].ID != saved.ID || listed[0].Protocol != ProtocolLocalOmni || listed[0].ModelName != "Qwen3-Omni-30B-A3B" {
		t.Fatalf("unexpected listed local_omni creds: %+v", listed)
	}

	chain, err := st.ResolveProviderCreds(ctx, tid, "realtime", "")
	if err != nil {
		t.Fatalf("ResolveProviderCreds realtime: %v", err)
	}
	if len(chain.Creds) != 1 || chain.Creds[0].Protocol != ProtocolLocalOmni || chain.Creds[0].BaseURL != "ws://10.0.0.12:8007/v1/realtime" {
		t.Fatalf("unexpected resolved cred chain: %+v", chain.Creds)
	}
}
