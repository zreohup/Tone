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

	for name, val := range map[string]any{
		"tenant":   ten,
		"trunk":    trk,
		"cred":     crd,
		"envelope": env,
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
	logger.Info("inspect", "tenant", ten, "trunk", trk, "cred", crd, "env", env)
	logged := buf.String()
	if strings.Contains(logged, "super-secret") {
		t.Fatalf("slog output leaked secret bytes: %s", logged)
	}
	if !strings.Contains(logged, "[REDACTED]") {
		t.Fatalf("expected [REDACTED] in slog output: %s", logged)
	}
}

func TestVaultMigration23TablesAnd13SysFuncs(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("VOX_TEST_PG_DSN"))
	if dsn == "" {
		t.Skip("VOX_TEST_PG_DSN is not set; skipping PostgreSQL 17 vault tests")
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
	if err := adminPool.QueryRow(ctx, `SELECT COUNT(*) FROM vox_parts.schema_migrations`).Scan(&migCnt); err != nil {
		t.Fatalf("count migrations: %v", err)
	}
	if migCnt != 6 {
		t.Fatalf("expected 6 migrations, got %d", migCnt)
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
	if pubTables != 23 || rlsEnabled != 23 || rlsForced != 23 {
		t.Fatalf("expected 23/23/23 RLS tables, got total=%d enabled=%d forced=%d", pubTables, rlsEnabled, rlsForced)
	}

	if err := adminPool.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM pg_catalog.pg_proc p
		JOIN pg_catalog.pg_namespace n ON n.oid = p.pronamespace
		WHERE n.nspname = 'vox_sys'
		  AND p.proname IN ('sys_resolve_provider_cred', 'sys_touch_sip_registration')
		  AND p.prosecdef = true
		  AND pg_get_userbyid(p.proowner) = 'vox_sys'
	`).Scan(&sysFuncs); err != nil {
		t.Fatalf("inspect new vox_sys functions: %v", err)
	}
	if sysFuncs != 2 {
		t.Fatalf("expected both new vox_sys SECURITY DEFINER functions owned by vox_sys, got %d", sysFuncs)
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
	envs, err := st.ResolveProviderCreds(ctx, "org_alpha", "chat", "")
	if err != nil {
		t.Fatalf("resolve creds (tenant_self): %v", err)
	}
	if len(envs) != 2 || envs[0].CredID != "prc_local" || envs[1].CredID != "prc_ops" {
		t.Fatalf("unexpected tenant_self order: %+v", envs)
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
	envsLocked, err := st.ResolveProviderCreds(ctx, "org_alpha", "chat", "prc_local")
	if err != nil {
		t.Fatalf("resolve creds (ops_managed): %v", err)
	}
	if len(envsLocked) != 1 || envsLocked[0].CredID != "prc_ops" || !bytes.Equal(envsLocked[0].DEKWrap, cand1) {
		t.Fatalf("expected only prc_ops under ops_managed, got %+v", envsLocked)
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
