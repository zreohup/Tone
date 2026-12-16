package tenant

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// Mode identifies the runtime deployment topology.
type Mode string

const (
	ModeOnPrem Mode = "onprem"
	ModeCloud  Mode = "cloud"

	LocalID = "local"

	DomainOpsManaged = "ops_managed"
	DomainTenantSelf = "tenant_self"
)

var (
	ErrMissingTenant = errors.New("tenant: missing tenant id in cloud context")
	ErrInvalidMode   = errors.New("tenant: unsupported runtime mode")
)

// OrgScope holds tenant-scoped routing, quota, and model credentials.
type OrgScope struct {
	TenantID      string
	Tier          string
	Suspended     bool
	BalanceMicros int64
	BudgetMicros  int64
	GatewayURL    string
	ScopedKey     string
	PrimaryModel  string
	BackupModel   string
}

type idCtxKey struct{}
type scopeCtxKey struct{}

// WithID attaches a trimmed tenant identifier to ctx.
func WithID(ctx context.Context, tenantID string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, idCtxKey{}, strings.TrimSpace(tenantID))
}

// WithScope attaches an OrgScope to ctx. If scope.TenantID is non-empty and
// no explicit tenant ID has been attached yet, it also populates the ID slot.
func WithScope(ctx context.Context, scope OrgScope) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	scope.TenantID = strings.TrimSpace(scope.TenantID)
	next := context.WithValue(ctx, scopeCtxKey{}, scope)
	if existing, ok := ctx.Value(idCtxKey{}).(string); (!ok || strings.TrimSpace(existing) == "") && scope.TenantID != "" {
		next = context.WithValue(next, idCtxKey{}, scope.TenantID)
	}
	return next
}

// ScopeFrom extracts OrgScope from ctx if present.
func ScopeFrom(ctx context.Context) (OrgScope, bool) {
	if ctx == nil {
		return OrgScope{}, false
	}
	sc, ok := ctx.Value(scopeCtxKey{}).(OrgScope)
	return sc, ok
}

// ResolveID resolves the active tenant ID according to deployment mode.
// ModeOnPrem always returns "local"; ModeCloud requires a non-empty tenant ID in ctx.
func ResolveID(ctx context.Context, mode Mode) (string, error) {
	switch mode {
	case ModeOnPrem:
		return LocalID, nil
	case ModeCloud:
		if ctx == nil {
			return "", ErrMissingTenant
		}
		if id, ok := ctx.Value(idCtxKey{}).(string); ok {
			if trimmed := strings.TrimSpace(id); trimmed != "" {
				return trimmed, nil
			}
		}
		if sc, ok := ScopeFrom(ctx); ok {
			if trimmed := strings.TrimSpace(sc.TenantID); trimmed != "" {
				return trimmed, nil
			}
		}
		return "", ErrMissingTenant
	default:
		return "", fmt.Errorf("%w: %q", ErrInvalidMode, mode)
	}
}
