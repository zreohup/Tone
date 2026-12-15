package tenant

import (
	"context"
	"errors"
	"testing"
)

func TestResolveIDOnPremAlwaysLocal(t *testing.T) {
	id, err := ResolveID(context.Background(), ModeOnPrem)
	if err != nil {
		t.Fatalf("unexpected error in onprem mode: %v", err)
	}
	if id != "local" {
		t.Fatalf("expected local, got %q", id)
	}

	// Even if a cloud tenant ID is present in context, onprem remains pinned to "local".
	ctx := WithID(context.Background(), "org_alpha")
	id, err = ResolveID(ctx, ModeOnPrem)
	if err != nil {
		t.Fatalf("unexpected error in onprem mode with context id: %v", err)
	}
	if id != "local" {
		t.Fatalf("expected local, got %q", id)
	}
}

func TestResolveIDCloudValidation(t *testing.T) {
	if _, err := ResolveID(context.Background(), ModeCloud); !errors.Is(err, ErrMissingTenant) {
		t.Fatalf("expected ErrMissingTenant on empty context, got %v", err)
	}

	blankCtx := WithID(context.Background(), "   ")
	if _, err := ResolveID(blankCtx, ModeCloud); !errors.Is(err, ErrMissingTenant) {
		t.Fatalf("expected ErrMissingTenant on blank tenant id, got %v", err)
	}

	validCtx := WithID(context.Background(), "  org_alpha  ")
	id, err := ResolveID(validCtx, ModeCloud)
	if err != nil {
		t.Fatalf("unexpected error on valid cloud context: %v", err)
	}
	if id != "org_alpha" {
		t.Fatalf("expected org_alpha, got %q", id)
	}
}

func TestScopeRoundTripAndModeGuard(t *testing.T) {
	if _, ok := ScopeFrom(context.Background()); ok {
		t.Fatalf("expected no scope on empty context")
	}

	want := OrgScope{
		TenantID:      "org_beta",
		Tier:          "enterprise",
		Suspended:     false,
		BalanceMicros: 500_000_000,
		BudgetMicros:  1_000_000_000,
		GatewayURL:    "https://gateway.internal/v1",
		ScopedKey:     "vst_live_org_beta_01",
		PrimaryModel:  "model-primary-v1",
		BackupModel:   "model-backup-v1",
	}

	ctx := WithScope(context.Background(), want)
	got, ok := ScopeFrom(ctx)
	if !ok {
		t.Fatalf("expected scope to exist in context")
	}
	if got != want {
		t.Fatalf("scope mismatch: got %+v, want %+v", got, want)
	}

	id, err := ResolveID(ctx, ModeCloud)
	if err != nil {
		t.Fatalf("unexpected error resolving tenant from scope: %v", err)
	}
	if id != "org_beta" {
		t.Fatalf("expected org_beta, got %q", id)
	}

	if _, err := ResolveID(ctx, Mode("unknown")); !errors.Is(err, ErrInvalidMode) {
		t.Fatalf("expected ErrInvalidMode, got %v", err)
	}
}
