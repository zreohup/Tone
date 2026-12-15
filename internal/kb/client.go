package kb

import (
	"bytes"
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultTimeout       = 10 * time.Second
	DefaultFailOpenLimit = 60 * time.Millisecond
	defaultCacheCap      = 256
	maxResponseBodyBytes = 4 << 20 // 4 MiB
	searchPath           = "/api/v1/knowledge-search"
)

var (
	ErrEmptyBaseURL          = errors.New("kb: empty base URL")
	ErrEmptyAPIKey           = errors.New("kb: empty API key")
	ErrEmptyQuery            = errors.New("kb: empty search query")
	ErrEmptyKnowledgeBaseIDs = errors.New("kb: knowledge_base_ids must not be empty")
)

// Config configures the WeKnora knowledge retrieval client.
type Config struct {
	BaseURL         string
	APIKey          string
	HTTPClient      *http.Client
	FailOpenTimeout time.Duration
	CacheCapacity   int
}

// SearchRequest represents the payload sent to WeKnora POST /api/v1/knowledge-search.
type SearchRequest struct {
	Query            string   `json:"query"`
	KnowledgeBaseIDs []string `json:"knowledge_base_ids"`
	KBSpaceID        int64    `json:"-"`
	TenantHeader     string   `json:"-"`
	APIKeyOverride   string   `json:"-"`
}

// SearchResult wraps retrieval hits along with fallback status for fail-open callers.
type SearchResult struct {
	Hits     []Hit `json:"hits"`
	Degraded bool  `json:"degraded"`
	FromLRU  bool  `json:"from_lru"`
}

// Hit represents a single knowledge chunk returned in WeKnora data[].
type Hit struct {
	ID                string         `json:"id"`
	Content           string         `json:"content"`
	KnowledgeID       string         `json:"knowledge_id"`
	KnowledgeTitle    string         `json:"knowledge_title,omitempty"`
	KnowledgeFilename string         `json:"knowledge_filename,omitempty"`
	KnowledgeSource   string         `json:"knowledge_source,omitempty"`
	ChunkIndex        int            `json:"chunk_index"`
	Score             float64        `json:"score"`
	MatchType         any            `json:"match_type,omitempty"`
	ChunkType         string         `json:"chunk_type,omitempty"`
	Metadata          map[string]any `json:"metadata,omitempty"`
}

// APIError captures an HTTP or envelope-level failure from WeKnora.
type APIError struct {
	StatusCode int
	Code       int
	Message    string
}

func (e *APIError) Error() string {
	if e.Code != 0 {
		return fmt.Sprintf("kb: weknora http=%d code=%d msg=%s", e.StatusCode, e.Code, e.Message)
	}
	return fmt.Sprintf("kb: weknora http=%d msg=%s", e.StatusCode, e.Message)
}

type searchEnvelope struct {
	Success bool         `json:"success"`
	Data    []Hit        `json:"data"`
	Message string       `json:"message,omitempty"`
	Error   *envelopeErr `json:"error,omitempty"`
}

type envelopeErr struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type lruEntry struct {
	key  string
	hits []Hit
}

type hitLRU struct {
	mu    sync.Mutex
	cap   int
	order *list.List
	items map[string]*list.Element
}

func newHitLRU(capacity int) *hitLRU {
	if capacity <= 0 {
		capacity = defaultCacheCap
	}
	return &hitLRU{
		cap:   capacity,
		order: list.New(),
		items: make(map[string]*list.Element, capacity),
	}
}

func (c *hitLRU) get(key string) ([]Hit, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	elem, ok := c.items[key]
	if !ok {
		return nil, false
	}
	c.order.MoveToFront(elem)
	ent := elem.Value.(*lruEntry)
	copied := make([]Hit, len(ent.hits))
	copy(copied, ent.hits)
	return copied, true
}

func (c *hitLRU) put(key string, hits []Hit) {
	c.mu.Lock()
	defer c.mu.Unlock()
	copied := make([]Hit, len(hits))
	copy(copied, hits)
	if elem, ok := c.items[key]; ok {
		c.order.MoveToFront(elem)
		elem.Value.(*lruEntry).hits = copied
		return
	}
	elem := c.order.PushFront(&lruEntry{key: key, hits: copied})
	c.items[key] = elem
	for c.order.Len() > c.cap {
		tail := c.order.Back()
		if tail == nil {
			break
		}
		c.order.Remove(tail)
		delete(c.items, tail.Value.(*lruEntry).key)
	}
}

func (c *hitLRU) len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.order.Len()
}

// Client communicates with WeKnora knowledge retrieval endpoints.
type Client struct {
	baseURL         string
	apiKey          string
	httpClient      *http.Client
	failOpenTimeout time.Duration
	cache           *hitLRU
}

// NewClient constructs a validated WeKnora Client.
func NewClient(cfg Config) (*Client, error) {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		return nil, ErrEmptyBaseURL
	}
	key := strings.TrimSpace(cfg.APIKey)
	if key == "" {
		return nil, ErrEmptyAPIKey
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: defaultTimeout}
	}
	failTimeout := cfg.FailOpenTimeout
	if failTimeout <= 0 {
		failTimeout = DefaultFailOpenLimit
	}
	return &Client{
		baseURL:         base,
		apiKey:          key,
		httpClient:      hc,
		failOpenTimeout: failTimeout,
		cache:           newHitLRU(cfg.CacheCapacity),
	}, nil
}

// CacheLen returns the current number of cached query results in the LRU fallback cache.
func (c *Client) CacheLen() int {
	if c == nil || c.cache == nil {
		return 0
	}
	return c.cache.len()
}

// SearchFailOpen queries WeKnora under a hard 60ms timeout and degrades gracefully
// to the LRU fallback cache (or an empty slice) when upstream stalls or fails.
func (c *Client) SearchFailOpen(ctx context.Context, req SearchRequest) (SearchResult, error) {
	query := strings.TrimSpace(req.Query)
	if query == "" {
		return SearchResult{}, ErrEmptyQuery
	}
	kbIDs := cleanIDs(req.KnowledgeBaseIDs)
	if len(kbIDs) == 0 {
		return SearchResult{}, ErrEmptyKnowledgeBaseIDs
	}

	timeout := c.failOpenTimeout
	if timeout <= 0 {
		timeout = DefaultFailOpenLimit
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	hits, err := c.Search(reqCtx, req)
	if err == nil {
		return SearchResult{Hits: hits}, nil
	}

	cacheKey := buildCacheKey(req.TenantHeader, req.KBSpaceID, query, kbIDs)
	if cached, ok := c.cache.get(cacheKey); ok {
		return SearchResult{
			Hits:     cached,
			Degraded: true,
			FromLRU:  true,
		}, nil
	}
	return SearchResult{
		Hits:     []Hit{},
		Degraded: true,
		FromLRU:  false,
	}, nil
}

// Search queries POST /api/v1/knowledge-search with X-API-Key authentication.
func (c *Client) Search(ctx context.Context, req SearchRequest) ([]Hit, error) {
	query := strings.TrimSpace(req.Query)
	if query == "" {
		return nil, ErrEmptyQuery
	}
	kbIDs := cleanIDs(req.KnowledgeBaseIDs)
	if len(kbIDs) == 0 {
		return nil, ErrEmptyKnowledgeBaseIDs
	}
	apiKey := strings.TrimSpace(req.APIKeyOverride)
	if apiKey == "" {
		apiKey = c.apiKey
	}
	if apiKey == "" {
		return nil, ErrEmptyAPIKey
	}

	wireBody := struct {
		Query            string   `json:"query"`
		KnowledgeBaseIDs []string `json:"knowledge_base_ids"`
	}{
		Query:            query,
		KnowledgeBaseIDs: kbIDs,
	}
	payload, err := json.Marshal(wireBody)
	if err != nil {
		return nil, fmt.Errorf("kb: marshal request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+searchPath, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("kb: build request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")
	httpReq.Header.Set("X-API-Key", apiKey)
	if tenantHdr := strings.TrimSpace(req.TenantHeader); tenantHdr != "" {
		httpReq.Header.Set("X-Tenant-ID", tenantHdr)
	}
	if req.KBSpaceID > 0 {
		httpReq.Header.Set("X-KB-Space-ID", strconv.FormatInt(req.KBSpaceID, 10))
	}

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("kb: execute search: %w", err)
	}
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBodyBytes))
	closeErr := resp.Body.Close()
	if readErr != nil {
		return nil, fmt.Errorf("kb: read response: %w", readErr)
	}
	if closeErr != nil {
		return nil, fmt.Errorf("kb: close response: %w", closeErr)
	}

	var env searchEnvelope
	if len(raw) > 0 {
		if unmarshalErr := json.Unmarshal(raw, &env); unmarshalErr != nil {
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				return nil, &APIError{
					StatusCode: resp.StatusCode,
					Message:    strings.TrimSpace(string(raw)),
				}
			}
			return nil, fmt.Errorf("kb: decode response: %w", unmarshalErr)
		}
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 || !env.Success {
		msg := env.Message
		code := 0
		if env.Error != nil {
			code = env.Error.Code
			if env.Error.Message != "" {
				msg = env.Error.Message
			}
		}
		if msg == "" {
			msg = http.StatusText(resp.StatusCode)
		}
		return nil, &APIError{
			StatusCode: resp.StatusCode,
			Code:       code,
			Message:    msg,
		}
	}

	out := env.Data
	if out == nil {
		out = []Hit{}
	}
	if c.cache != nil {
		c.cache.put(buildCacheKey(req.TenantHeader, req.KBSpaceID, query, kbIDs), out)
	}
	return out, nil
}

func buildCacheKey(tenantHdr string, kbSpaceID int64, query string, kbIDs []string) string {
	return strings.TrimSpace(tenantHdr) + "|" + strconv.FormatInt(kbSpaceID, 10) + "|" + strings.Join(kbIDs, ",") + "|" + query
}

func cleanIDs(ids []string) []string {
	out := make([]string, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, raw := range ids {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		if _, exists := seen[trimmed]; exists {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	return out
}
