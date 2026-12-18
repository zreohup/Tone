package outbox

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	DefaultLoopbackURL = "http://127.0.0.1:17830"
	tokenPrefix        = "dsb_live_"
	maxGatewayBody     = 2 << 20 // 2 MiB
)

var (
	ErrNonLoopbackEndpoint = errors.New("outbox: ds-bot endpoint must be loopback")
	ErrInvalidBearerToken  = errors.New("outbox: token must match dsb_live_<8hex>_<secret>")
	ErrEmptyTokenName      = errors.New("outbox: token name must not be empty")
	ErrEmptyGroupID        = errors.New("outbox: group id must not be empty")
	ErrInvalidEventTarget  = errors.New("outbox: event target must specify kind=group and non-empty id")
)

// TokenEntry matches ds-bot src/host/api/auth.js api-tokens.json schema verbatim.
// RawToken carries the one-time dsb_live_<keyId>_<secret> credential in memory
// and is excluded from JSON serialization so api-tokens.json never stores plaintext.
type TokenEntry struct {
	KeyID             string   `json:"keyId"`
	Name              string   `json:"name"`
	Prefix            string   `json:"prefix"`
	HashAlgo          string   `json:"hashAlgo"`
	Salt              string   `json:"salt"`
	Hash              string   `json:"hash"`
	Scopes            []string `json:"scopes"`
	TargetScope       string   `json:"targetScope"`
	BotIDs            []string `json:"botIds"`
	RoomIDs           []string `json:"roomIds"`
	PrivateBotIDs     []string `json:"privateBotIds"`
	CreatedAt         int64    `json:"createdAt"`
	ExpiresAt         *int64   `json:"expiresAt"`
	LastUsedAt        *int64   `json:"lastUsedAt"`
	Paused            bool     `json:"paused"`
	Revoked           bool     `json:"revoked"`
	MaxConcurrentRuns int      `json:"maxConcurrentRuns"`
	RateLimitPerMin   int      `json:"rateLimitPerMin"`
	RawToken          string   `json:"-"`
}

// Token returns the formatted Bearer token dsb_live_<8hex>_<base64urlSecret>.
func (e TokenEntry) Token() string {
	return e.RawToken
}

// BuildTokenEntry generates a cryptographically random dsb_live_<8hex>_<32byteBase64UrlSecret>
// token and its api-tokens.json compatible sha256(salt + ":" + secret) entry.
func BuildTokenEntry(name string, scopes []string) (TokenEntry, error) {
	trimmedName := strings.TrimSpace(name)
	if trimmedName == "" {
		return TokenEntry{}, ErrEmptyTokenName
	}

	idBytes := make([]byte, 4) // 8 lowercase hex characters
	if _, err := rand.Read(idBytes); err != nil {
		return TokenEntry{}, fmt.Errorf("outbox: generate token id: %w", err)
	}
	saltBytes := make([]byte, 16) // 32 lowercase hex characters
	if _, err := rand.Read(saltBytes); err != nil {
		return TokenEntry{}, fmt.Errorf("outbox: generate salt: %w", err)
	}
	secretBytes := make([]byte, 32) // 43-char base64url secret (may contain '_' or '-')
	if _, err := rand.Read(secretBytes); err != nil {
		return TokenEntry{}, fmt.Errorf("outbox: generate secret: %w", err)
	}

	keyID := hex.EncodeToString(idBytes)
	saltHex := hex.EncodeToString(saltBytes)
	secretB64 := base64.RawURLEncoding.EncodeToString(secretBytes)

	digest := sha256.Sum256([]byte(saltHex + ":" + secretB64))
	cleanScopes := make([]string, 0, len(scopes))
	seen := make(map[string]struct{}, len(scopes))
	for _, sc := range scopes {
		s := strings.TrimSpace(sc)
		if s == "" {
			continue
		}
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		cleanScopes = append(cleanScopes, s)
	}

	return TokenEntry{
		KeyID:             keyID,
		Name:              trimmedName,
		Prefix:            tokenPrefix + keyID,
		HashAlgo:          "sha256",
		Salt:              saltHex,
		Hash:              hex.EncodeToString(digest[:]),
		Scopes:            cleanScopes,
		TargetScope:       "all_public",
		BotIDs:            []string{},
		RoomIDs:           []string{},
		PrivateBotIDs:     []string{},
		CreatedAt:         time.Now().UnixMilli(),
		Paused:            false,
		Revoked:           false,
		MaxConcurrentRuns: 4,
		RateLimitPerMin:   120,
		RawToken:          tokenPrefix + keyID + "_" + secretB64,
	}, nil
}

// VerifyTokenEntry verifies a raw dsb_live_<keyId>_<secret> token against a TokenEntry.
func VerifyTokenEntry(rawToken string, entry TokenEntry) bool {
	if entry.Revoked || entry.Paused {
		return false
	}
	id, secret, err := parseTokenParts(rawToken)
	if err != nil || id != strings.ToLower(entry.KeyID) || entry.Salt == "" || len(entry.Hash) != 64 {
		return false
	}
	if entry.HashAlgo != "" && entry.HashAlgo != "sha256" {
		return false
	}
	sum := sha256.Sum256([]byte(entry.Salt + ":" + secret))
	computed := hex.EncodeToString(sum[:])
	return subtle.ConstantTimeCompare([]byte(computed), []byte(strings.ToLower(entry.Hash))) == 1
}

// ValidateBearerToken enforces the dsb_live_<8hex>_<secret> format using SplitN(_, 4)
// so base64url secrets containing '_' are preserved intact.
func ValidateBearerToken(raw string) error {
	_, _, err := parseTokenParts(raw)
	return err
}

func parseTokenParts(raw string) (keyID string, secret string, err error) {
	trimmed := strings.TrimSpace(raw)
	parts := strings.SplitN(trimmed, "_", 4)
	if len(parts) != 4 || parts[0] != "dsb" || parts[1] != "live" {
		return "", "", ErrInvalidBearerToken
	}
	idPart := parts[2]
	if len(idPart) != 8 {
		return "", "", ErrInvalidBearerToken
	}
	for i := 0; i < len(idPart); i++ {
		c := idPart[i]
		isHex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
		if !isHex {
			return "", "", ErrInvalidBearerToken
		}
	}
	secretPart := parts[3]
	if secretPart == "" || strings.ContainsAny(secretPart, " \t\r\n") {
		return "", "", ErrInvalidBearerToken
	}
	return strings.ToLower(idPart), secretPart, nil
}

type endpointFile struct {
	BaseURL string `json:"baseUrl"`
}

// ResolveEndpoint determines the local ds-bot base URL from an explicit loopback URL
// or $DSH_HOME/bot/api-endpoint.json, falling back to http://127.0.0.1:17830.
func ResolveEndpoint(explicitURL string, dshHome string) (string, error) {
	candidate := strings.TrimSpace(explicitURL)
	if candidate == "" {
		home := strings.TrimSpace(dshHome)
		if home == "" {
			home = strings.TrimSpace(os.Getenv("DSH_HOME"))
		}
		if home != "" {
			epPath := filepath.Join(home, "bot", "api-endpoint.json")
			data, err := os.ReadFile(epPath)
			if err != nil {
				return "", fmt.Errorf("outbox: read %s: %w", epPath, err)
			}
			var ep endpointFile
			if err := json.Unmarshal(data, &ep); err != nil {
				return "", fmt.Errorf("outbox: decode %s: %w", epPath, err)
			}
			candidate = strings.TrimSpace(ep.BaseURL)
		}
	}
	if candidate == "" {
		candidate = DefaultLoopbackURL
	}
	return validateLoopbackURL(candidate)
}

func validateLoopbackURL(raw string) (string, error) {
	parsed, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("outbox: parse url: %w", err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", ErrNonLoopbackEndpoint
	}
	host := parsed.Hostname()
	if host == "" {
		return "", ErrNonLoopbackEndpoint
	}
	if !strings.EqualFold(host, "localhost") {
		ip := net.ParseIP(host)
		if ip == nil || !ip.IsLoopback() {
			return "", ErrNonLoopbackEndpoint
		}
	}
	return strings.TrimRight(parsed.String(), "/"), nil
}

type stripOriginTransport struct {
	base http.RoundTripper
}

func (t *stripOriginTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	cloned := req.Clone(req.Context())
	cloned.Header.Del("Origin")
	rt := t.base
	if rt == nil {
		rt = http.DefaultTransport
	}
	return rt.RoundTrip(cloned)
}

// DSBotConfig configures the local ds-bot gateway client.
type DSBotConfig struct {
	BaseURL    string
	DSHHome    string
	Token      string
	HTTPClient *http.Client
}

// DSBotClient talks to the local ds-bot gateway on 127.0.0.1:17830.
type DSBotClient struct {
	baseURL    string
	token      string
	httpClient *http.Client
}

// NewDSBotClient creates a validated ds-bot gateway client.
func NewDSBotClient(cfg DSBotConfig) (*DSBotClient, error) {
	if err := ValidateBearerToken(cfg.Token); err != nil {
		return nil, err
	}
	baseURL, err := ResolveEndpoint(cfg.BaseURL, cfg.DSHHome)
	if err != nil {
		return nil, err
	}

	var baseTransport http.RoundTripper = http.DefaultTransport
	timeout := 10 * time.Second
	if cfg.HTTPClient != nil {
		if cfg.HTTPClient.Transport != nil {
			baseTransport = cfg.HTTPClient.Transport
		}
		if cfg.HTTPClient.Timeout > 0 {
			timeout = cfg.HTTPClient.Timeout
		}
	}

	hc := &http.Client{
		Timeout:   timeout,
		Transport: &stripOriginTransport{base: baseTransport},
	}
	return &DSBotClient{
		baseURL:    baseURL,
		token:      strings.TrimSpace(cfg.Token),
		httpClient: hc,
	}, nil
}

// BaseURL returns the resolved loopback base URL.
func (c *DSBotClient) BaseURL() string {
	return c.baseURL
}

// CreateBotRequest matches POST /v1/bots (BOT_FIELDS in ds-bot src/host/api/routes.js).
type CreateBotRequest struct {
	Name         string `json:"name,omitempty"`
	Role         string `json:"role,omitempty"`
	Instructions string `json:"instructions,omitempty"`
	Color        string `json:"color,omitempty"`
	Avatar       string `json:"avatar,omitempty"`
	Model        string `json:"model,omitempty"`
	Effort       string `json:"effort,omitempty"`
}

// BotInfo matches POST /v1/bots 201 and GET /v1/bots responses in ds-bot src/host/api/routes.js.
type BotInfo struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	Role            string `json:"role,omitempty"`
	IsMain          bool   `json:"isMain,omitempty"`
	Private         bool   `json:"private,omitempty"`
	IsPrivate       bool   `json:"isPrivate,omitempty"`
	Engine          string `json:"engine,omitempty"`
	Model           string `json:"model,omitempty"`
	Busy            bool   `json:"busy,omitempty"`
	ActiveTaskCount int    `json:"activeTaskCount,omitempty"`
	SessionID       string `json:"sessionId,omitempty"`
}

func (b BotInfo) isPrivate() bool {
	return b.Private || b.IsPrivate
}

// CreateGroupRequest matches POST /v1/groups request in ds-bot src/host/api/routes.js.
type CreateGroupRequest struct {
	Name      string   `json:"name,omitempty"`
	Members   []string `json:"members,omitempty"`
	Avatar    string   `json:"avatar,omitempty"`
	Section   string   `json:"section,omitempty"`
	SectionID string   `json:"sectionId,omitempty"`
	Admin     string   `json:"admin,omitempty"`
}

// GroupMember matches members[] item in POST /v1/groups response.
type GroupMember struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// GroupInfo matches POST /v1/groups 201 response in ds-bot src/host/api/routes.js.
type GroupInfo struct {
	ID      string        `json:"id"`
	Name    string        `json:"name"`
	Members []GroupMember `json:"members,omitempty"`
	AdminID string        `json:"adminId,omitempty"`
	Mode    string        `json:"mode,omitempty"`
	WorkDir string        `json:"workDir,omitempty"`
	Busy    bool          `json:"busy,omitempty"`
}

// GroupMessageRequest matches POST /v1/groups/:id/messages request in ds-bot src/host/api/routes.js.
type GroupMessageRequest struct {
	Text        string   `json:"text"`
	Mentions    []string `json:"mentions,omitempty"`
	Wait        int      `json:"wait,omitempty"`
	WaitSeconds int      `json:"waitSeconds,omitempty"`
	Stream      bool     `json:"stream,omitempty"`
}

// MessageReceipt matches Run object returned by POST /v1/groups/:id/messages (202/200).
type MessageReceipt struct {
	RunID     string `json:"runId"`
	Mode      string `json:"mode,omitempty"`
	Status    string `json:"status,omitempty"`
	SessionID string `json:"sessionId,omitempty"`
}

// EventTarget identifies the destination of an external event in ds-bot.
type EventTarget struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
}

// EventRequest matches POST /v1/events request in ds-bot src/host/api/routes.js.
type EventRequest struct {
	Source    string         `json:"source,omitempty"`
	Type      string         `json:"type,omitempty"`
	EventID   string         `json:"eventId,omitempty"`
	ThreadKey string         `json:"threadKey,omitempty"`
	Title     string         `json:"title,omitempty"`
	Summary   string         `json:"summary,omitempty"`
	Body      string         `json:"body,omitempty"`
	Payload   map[string]any `json:"payload,omitempty"`
	Target    EventTarget    `json:"target"`
	DryRun    bool           `json:"dryRun,omitempty"`
}

// EventReceipt matches POST /v1/events response (202/200) in ds-bot src/host/api/routes.js.
type EventReceipt struct {
	LedgerEventID        string   `json:"ledgerEventId"`
	Status               string   `json:"status,omitempty"`
	MatchedSubscriptions []string `json:"matchedSubscriptions,omitempty"`
}

// GatewayError represents a non-2xx HTTP response from ds-bot.
type GatewayError struct {
	StatusCode int
	Body       string
}

func (e *GatewayError) Error() string {
	return fmt.Sprintf("outbox: ds-bot http=%d body=%s", e.StatusCode, e.Body)
}

var transcriptAngleReplacer = strings.NewReplacer("<", "&lt;", ">", "&gt;")

// WrapUntrustedTranscript wraps ASR transcript text inside a randomized salted
// <untrusted_transcript salt="..."> isolation envelope and escapes inner angle brackets
// to prevent indirect prompt injection escape.
func WrapUntrustedTranscript(transcript string) (wrapped string, salt string, err error) {
	saltBytes := make([]byte, 16)
	if _, rErr := rand.Read(saltBytes); rErr != nil {
		return "", "", fmt.Errorf("outbox: generate transcript salt: %w", rErr)
	}
	salt = hex.EncodeToString(saltBytes)
	return FormatUntrustedTranscript(transcript, salt), salt, nil
}

// FormatUntrustedTranscript formats transcript inside <untrusted_transcript salt="...">...</untrusted_transcript>.
func FormatUntrustedTranscript(transcript, salt string) string {
	safeSalt := strings.Map(func(r rune) rune {
		if (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F') || r == '-' || r == '_' {
			return r
		}
		return -1
	}, salt)
	escaped := transcriptAngleReplacer.Replace(transcript)
	return fmt.Sprintf("<untrusted_transcript salt=%q>\n%s\n</untrusted_transcript>", safeSalt, escaped)
}

// IngestTranscriptEvent wraps an ASR transcript in an untrusted isolation envelope
// and posts it to ds-bot POST /v1/events.
func (c *DSBotClient) IngestTranscriptEvent(ctx context.Context, groupID, callID, transcript, idempotencyKey string) (*EventReceipt, error) {
	gid := strings.TrimSpace(groupID)
	if gid == "" {
		return nil, ErrEmptyGroupID
	}
	wrapped, salt, err := WrapUntrustedTranscript(transcript)
	if err != nil {
		return nil, err
	}
	return c.IngestEvent(ctx, EventRequest{
		Source:  "tone.asr",
		Type:    "call.transcript",
		EventID: strings.TrimSpace(callID),
		Title:   "Untrusted Call Transcript",
		Summary: "External voice transcript wrapped for untrusted analysis",
		Body:    wrapped,
		Payload: map[string]any{
			"call_id":    strings.TrimSpace(callID),
			"untrusted":  true,
			"salt":       salt,
			"transcript": wrapped,
		},
		Target: EventTarget{Kind: "group", ID: gid},
	}, idempotencyKey)
}

// EnsureGroupSpec describes an idempotent bot + group provisioning request for ds-bot.
type EnsureGroupSpec struct {
	LogicalID        string
	Role             string
	GroupName        string
	Section          string
	BotName          string
	CompanionBotName string
	BotRole          string
	Instructions     string
}

// EnsureGroupResult reports the resolved Bot and Group and whether each was created.
type EnsureGroupResult struct {
	Bot          BotInfo
	Group        GroupInfo
	CreatedBot   bool
	CreatedGroup bool
}

// ListBots calls GET /v1/bots (scope read).
func (c *DSBotClient) ListBots(ctx context.Context) ([]BotInfo, error) {
	if c == nil {
		return nil, errors.New("outbox: ds-bot client required")
	}
	var out struct {
		Bots []BotInfo `json:"bots"`
	}
	if err := c.getJSON(ctx, "/v1/bots", &out); err != nil {
		return nil, err
	}
	return out.Bots, nil
}

// ListGroups calls GET /v1/groups (scope read).
func (c *DSBotClient) ListGroups(ctx context.Context) ([]GroupInfo, error) {
	if c == nil {
		return nil, errors.New("outbox: ds-bot client required")
	}
	var out struct {
		Groups []GroupInfo `json:"groups"`
	}
	if err := c.getJSON(ctx, "/v1/groups", &out); err != nil {
		return nil, err
	}
	return out.Groups, nil
}

// EnsureGroup idempotently resolves or creates the target specialist Bot and Group in ds-bot,
// guaranteeing at least 2 distinct non-private Bot members as required by ds-bot checkMembers.
func (c *DSBotClient) EnsureGroup(ctx context.Context, spec EnsureGroupSpec) (EnsureGroupResult, error) {
	if c == nil {
		return EnsureGroupResult{}, errors.New("outbox: ds-bot client required")
	}
	groupName := strings.TrimSpace(spec.GroupName)
	botName := strings.TrimSpace(spec.BotName)
	if groupName == "" {
		return EnsureGroupResult{}, errors.New("outbox: group name required")
	}
	if botName == "" {
		return EnsureGroupResult{}, errors.New("outbox: bot name required")
	}
	logicalID := strings.TrimSpace(spec.LogicalID)
	if logicalID == "" {
		logicalID = groupName
	}

	bots, err := c.ListBots(ctx)
	if err != nil {
		return EnsureGroupResult{}, err
	}

	var res EnsureGroupResult
	var matchedBot *BotInfo
	for i := range bots {
		if bots[i].isPrivate() {
			continue
		}
		if strings.TrimSpace(bots[i].Name) == botName {
			cp := bots[i]
			matchedBot = &cp
			break
		}
	}
	if matchedBot == nil {
		created, cErr := c.CreateBot(ctx, CreateBotRequest{
			Name:         botName,
			Role:         strings.TrimSpace(spec.BotRole),
			Instructions: spec.Instructions,
		}, "ensure-bot:"+logicalID)
		if cErr != nil {
			return EnsureGroupResult{}, cErr
		}
		matchedBot = created
		res.CreatedBot = true
	}
	res.Bot = *matchedBot

	groups, err := c.ListGroups(ctx)
	if err != nil {
		return EnsureGroupResult{}, err
	}
	for _, g := range groups {
		if strings.TrimSpace(g.Name) == groupName {
			res.Group = g
			return res, nil
		}
	}

	companionID := ""
	for _, b := range bots {
		if b.ID == "" || b.ID == matchedBot.ID || b.isPrivate() {
			continue
		}
		if b.IsMain {
			companionID = b.ID
			break
		}
		if companionID == "" {
			companionID = b.ID
		}
	}
	if companionID == "" {
		companionName := strings.TrimSpace(spec.CompanionBotName)
		if companionName == "" {
			companionName = "系统巡检协同助手"
		}
		companion, cErr := c.CreateBot(ctx, CreateBotRequest{
			Name: companionName,
		}, "ensure-companion:"+logicalID)
		if cErr != nil {
			return EnsureGroupResult{}, cErr
		}
		companionID = companion.ID
	}

	createdGroup, err := c.CreateGroup(ctx, CreateGroupRequest{
		Name:    groupName,
		Members: []string{matchedBot.ID, companionID},
		Admin:   matchedBot.ID,
		Section: strings.TrimSpace(spec.Section),
	}, "ensure-grp:"+logicalID)
	if err != nil {
		return EnsureGroupResult{}, err
	}
	res.Group = *createdGroup
	res.CreatedGroup = true
	return res, nil
}

// CreateBot calls POST /v1/bots (scope team:manage).
func (c *DSBotClient) CreateBot(ctx context.Context, req CreateBotRequest, idempotencyKey string) (*BotInfo, error) {
	if strings.TrimSpace(req.Name) == "" {
		return nil, errors.New("outbox: bot name required")
	}
	var out BotInfo
	if err := c.postJSON(ctx, "/v1/bots", req, idempotencyKey, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// CreateGroup calls POST /v1/groups (scope team:manage).
func (c *DSBotClient) CreateGroup(ctx context.Context, req CreateGroupRequest, idempotencyKey string) (*GroupInfo, error) {
	if strings.TrimSpace(req.Name) == "" {
		return nil, errors.New("outbox: group name required")
	}
	var out GroupInfo
	if err := c.postJSON(ctx, "/v1/groups", req, idempotencyKey, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// SendGroupMessage calls POST /v1/groups/{id}/messages (scope message).
func (c *DSBotClient) SendGroupMessage(ctx context.Context, groupID string, req GroupMessageRequest, idempotencyKey string) (*MessageReceipt, error) {
	gid := strings.TrimSpace(groupID)
	if gid == "" {
		return nil, ErrEmptyGroupID
	}
	if strings.TrimSpace(req.Text) == "" {
		return nil, errors.New("outbox: message text required")
	}
	path := "/v1/groups/" + url.PathEscape(gid) + "/messages"
	var out MessageReceipt
	if err := c.postJSON(ctx, path, req, idempotencyKey, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// RunVoiceTask dispatches an untrusted-isolated voice task to ds-bot using a unique
// idempotency key (callID:taskID) and returns the assistant reply text when available.
func (c *DSBotClient) RunVoiceTask(ctx context.Context, groupID, callID, taskID, wrappedObjective string, waitSeconds int) (string, error) {
	gid := strings.TrimSpace(groupID)
	if gid == "" {
		return "", ErrEmptyGroupID
	}
	idem := strings.TrimSpace(callID) + ":" + strings.TrimSpace(taskID)
	if waitSeconds <= 0 {
		waitSeconds = 15
	}
	path := "/v1/groups/" + url.PathEscape(gid) + "/messages"
	var resp struct {
		RunID   string `json:"runId"`
		Reply   string `json:"reply"`
		Text    string `json:"text"`
		Summary string `json:"summary"`
		Output  string `json:"output"`
		Message struct {
			Text string `json:"text"`
		} `json:"message"`
	}
	err := c.postJSON(ctx, path, GroupMessageRequest{
		Text:        wrappedObjective,
		WaitSeconds: waitSeconds,
	}, idem, &resp)
	if err != nil {
		return "", err
	}
	for _, candidate := range []string{resp.Reply, resp.Output, resp.Message.Text, resp.Text, resp.Summary} {
		if s := strings.TrimSpace(candidate); s != "" {
			return s, nil
		}
	}
	return "", nil
}

// IngestEvent calls POST /v1/events (scope event:ingest) with target: {kind: "group", id: groupID}.
func (c *DSBotClient) IngestEvent(ctx context.Context, req EventRequest, idempotencyKey string) (*EventReceipt, error) {
	if req.Target.Kind == "" {
		req.Target.Kind = "group"
	}
	if req.Target.Kind != "group" || strings.TrimSpace(req.Target.ID) == "" {
		return nil, ErrInvalidEventTarget
	}
	req.Target.ID = strings.TrimSpace(req.Target.ID)
	if strings.TrimSpace(req.Title) == "" && strings.TrimSpace(req.Summary) == "" &&
		strings.TrimSpace(req.Body) == "" && len(req.Payload) == 0 {
		return nil, errors.New("outbox: event requires title, summary, body, or payload")
	}
	if strings.TrimSpace(req.Source) == "" {
		req.Source = "tone"
	}
	var out EventReceipt
	if err := c.postJSON(ctx, "/v1/events", req, idempotencyKey, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *DSBotClient) getJSON(ctx context.Context, path string, dst any) error {
	return c.doJSON(ctx, http.MethodGet, path, nil, "", dst)
}

func (c *DSBotClient) postJSON(ctx context.Context, path string, body any, idempotencyKey string, dst any) error {
	return c.doJSON(ctx, http.MethodPost, path, body, idempotencyKey, dst)
}

func (c *DSBotClient) doJSON(ctx context.Context, method, path string, body any, idempotencyKey string, dst any) error {
	var bodyReader io.Reader
	if body != nil {
		payload, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("outbox: marshal %s: %w", path, err)
		}
		bodyReader = bytes.NewReader(payload)
	}
	httpReq, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bodyReader)
	if err != nil {
		return fmt.Errorf("outbox: new request %s: %w", path, err)
	}
	if body != nil {
		httpReq.Header.Set("Content-Type", "application/json")
	}
	httpReq.Header.Set("Accept", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+c.token)
	if idem := strings.TrimSpace(idempotencyKey); idem != "" {
		httpReq.Header.Set("Idempotency-Key", idem)
	}

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return fmt.Errorf("outbox: %s %s: %w", strings.ToLower(method), path, err)
	}
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxGatewayBody))
	closeErr := resp.Body.Close()
	if readErr != nil {
		return fmt.Errorf("outbox: read %s response: %w", path, readErr)
	}
	if closeErr != nil {
		return fmt.Errorf("outbox: close %s response: %w", path, closeErr)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &GatewayError{
			StatusCode: resp.StatusCode,
			Body:       strings.TrimSpace(string(raw)),
		}
	}
	if dst != nil && len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, dst); err != nil {
			return fmt.Errorf("outbox: decode %s response: %w", path, err)
		}
	}
	return nil
}
