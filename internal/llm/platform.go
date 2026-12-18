package llm

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"tone/internal/tenant"
)

const platformProviderName = "platform"

var (
	ErrMissingTenantScope  = errors.New("llm: missing tenant scope in context")
	ErrTenantSuspended     = errors.New("llm: tenant is suspended")
	ErrInsufficientBalance = errors.New("llm: insufficient tenant balance")
	ErrMissingScopedKey    = errors.New("llm: missing organization scoped key")
	ErrMissingGatewayURL   = errors.New("llm: missing platform gateway url")
)

// PlatformConfig configures the EDITION=cloud model gateway client.
type PlatformConfig struct {
	GatewayURL     string
	RequireBalance bool
	FirstTokenSLA  time.Duration
	HTTPClient     *http.Client
}

// PlatformSource implements Source for EDITION=cloud by routing every request
// exclusively through the control-plane /v1 gateway under tenant.OrgScope isolation.
type PlatformSource struct {
	cfg           PlatformConfig
	firstTokenSLA time.Duration
	client        *http.Client
	ownsClient    bool
	closed        atomic.Bool
	requests      atomic.Int64
	errors        atomic.Int64
}

var _ Source = (*PlatformSource)(nil)

// NewPlatformSource constructs an organization-scoped cloud gateway Source.
func NewPlatformSource(cfg PlatformConfig) (*PlatformSource, error) {
	if trimmed := strings.TrimSpace(cfg.GatewayURL); trimmed != "" {
		if _, _, err := normalizePlatformGateway(trimmed); err != nil {
			return nil, err
		}
	}

	sla := cfg.FirstTokenSLA
	if sla <= 0 {
		sla = DefaultFirstTokenSLA
	}

	client := cfg.HTTPClient
	ownsClient := false
	if client == nil {
		client = &http.Client{}
		ownsClient = true
	}

	return &PlatformSource{
		cfg:           cfg,
		firstTokenSLA: sla,
		client:        client,
		ownsClient:    ownsClient,
	}, nil
}

// Stream validates the caller's organization scope and streams completions via the platform /v1 gateway.
func (s *PlatformSource) Stream(ctx context.Context, req TurnReq, onDelta func(chunk string) error) (TurnResult, error) {
	if s == nil {
		return TurnResult{}, ErrSourceClosed
	}
	s.requests.Add(1)
	targets, err := s.resolveTargets(ctx)
	if err != nil {
		s.errors.Add(1)
		return TurnResult{}, err
	}
	res, err := executeTurn(ctx, s.client, s.firstTokenSLA, targets, req, onDelta)
	if err != nil {
		s.errors.Add(1)
		return TurnResult{}, err
	}
	return res, nil
}

// Stats returns lock-free total request and error counters for PlatformSource calls.
func (s *PlatformSource) Stats() (requests int64, errors int64) {
	if s == nil {
		return 0, 0
	}
	return s.requests.Load(), s.errors.Load()
}

// Routes inspects the organization scope in ctx and returns the permitted primary and backup routes.
func (s *PlatformSource) Routes(ctx context.Context) ([]RouteMeta, error) {
	targets, err := s.resolveTargets(ctx)
	if err != nil {
		return nil, err
	}
	routes := make([]RouteMeta, len(targets))
	for i := range targets {
		routes[i] = targets[i].meta
	}
	return routes, nil
}

// Close marks the PlatformSource closed and releases idle transport connections.
func (s *PlatformSource) Close() error {
	var closeErr error
	if !s.closed.Swap(true) && s.ownsClient && s.client != nil {
		s.client.CloseIdleConnections()
	}
	return closeErr
}

func (s *PlatformSource) resolveTargets(ctx context.Context) ([]routeTarget, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.closed.Load() {
		return nil, ErrSourceClosed
	}

	scope, ok := tenant.ScopeFrom(ctx)
	if !ok {
		return nil, ErrMissingTenantScope
	}
	tenantID := strings.TrimSpace(scope.TenantID)
	if tenantID == "" {
		return nil, ErrMissingTenantScope
	}
	if scope.Suspended {
		return nil, ErrTenantSuspended
	}
	if s.cfg.RequireBalance && scope.BalanceMicros <= 0 {
		return nil, ErrInsufficientBalance
	}

	scopedKey := strings.TrimSpace(scope.ScopedKey)
	if scopedKey == "" {
		return nil, ErrMissingScopedKey
	}

	rawGateway := strings.TrimSpace(scope.GatewayURL)
	if rawGateway == "" {
		rawGateway = strings.TrimSpace(s.cfg.GatewayURL)
	}
	if rawGateway == "" {
		return nil, ErrMissingGatewayURL
	}

	baseV1, endpoint, err := normalizePlatformGateway(rawGateway)
	if err != nil {
		return nil, err
	}

	primaryModel := strings.TrimSpace(scope.PrimaryModel)
	backupModel := strings.TrimSpace(scope.BackupModel)
	if primaryModel == "" && backupModel != "" {
		primaryModel = backupModel
		backupModel = ""
	}
	if primaryModel == "" {
		return nil, ErrNoAvailableRoute
	}

	headers := map[string]string{
		"Authorization": "Bearer " + scopedKey,
		"X-Tenant-ID":   tenantID,
	}

	targets := make([]routeTarget, 0, 2)
	targets = append(targets, routeTarget{
		meta: RouteMeta{
			Provider: platformProviderName,
			Model:    primaryModel,
			BaseURL:  baseV1,
			Backup:   false,
		},
		api:      apiOpenAICompletions,
		endpoint: endpoint,
		headers:  headers,
	})

	if backupModel != "" && backupModel != primaryModel {
		targets = append(targets, routeTarget{
			meta: RouteMeta{
				Provider: platformProviderName,
				Model:    backupModel,
				BaseURL:  baseV1,
				Backup:   true,
			},
			api:      apiOpenAICompletions,
			endpoint: endpoint,
			headers:  cloneHeaders(headers),
		})
	}

	return targets, nil
}

func normalizePlatformGateway(raw string) (baseV1 string, completionsEndpoint string, err error) {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	if trimmed == "" {
		return "", "", ErrMissingGatewayURL
	}
	parsed, parseErr := url.Parse(trimmed)
	if parseErr != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return "", "", fmt.Errorf("llm: invalid platform gateway url %q", raw)
	}

	lower := strings.ToLower(trimmed)
	switch {
	case strings.HasSuffix(lower, "/v1/chat/completions"):
		baseV1 = trimmed[:len(trimmed)-len("/chat/completions")]
		completionsEndpoint = trimmed
	case strings.HasSuffix(lower, "/chat/completions"):
		prefix := strings.TrimRight(trimmed[:len(trimmed)-len("/chat/completions")], "/")
		if strings.HasSuffix(strings.ToLower(prefix), "/v1") {
			baseV1 = prefix
		} else {
			baseV1 = prefix + "/v1"
		}
		completionsEndpoint = baseV1 + "/chat/completions"
	case strings.HasSuffix(lower, "/v1"):
		baseV1 = trimmed
		completionsEndpoint = trimmed + "/chat/completions"
	default:
		baseV1 = trimmed + "/v1"
		completionsEndpoint = baseV1 + "/chat/completions"
	}
	return baseV1, completionsEndpoint, nil
}
