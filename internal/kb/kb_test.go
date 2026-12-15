package kb

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestClientSearchSuccess(t *testing.T) {
	var gotMethod string
	var gotPath string
	var gotAPIKey string
	var gotContentType string
	var gotBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotAPIKey = r.Header.Get("X-API-Key")
		gotContentType = r.Header.Get("Content-Type")
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if err := json.Unmarshal(raw, &gotBody); err != nil {
			t.Errorf("unmarshal request body: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, err = w.Write([]byte(`{
			"success": true,
			"data": [
				{
					"id": "chk-01",
					"content": "Standard service hours are 08:30 to 17:30 on weekdays.",
					"knowledge_id": "doc-100",
					"knowledge_title": "Service Guide",
					"chunk_index": 2,
					"score": 0.912,
					"match_type": 3,
					"metadata": {"section": "hours"}
				},
				{
					"id": "chk-02",
					"content": "Weekend dispatch requires prior reservation.",
					"knowledge_id": "doc-101",
					"knowledge_title": "Weekend Policy",
					"chunk_index": 0,
					"score": 0.845
				}
			]
		}`))
		if err != nil {
			t.Errorf("write response: %v", err)
		}
	}))
	defer srv.Close()

	cli, err := NewClient(Config{
		BaseURL: srv.URL + "/",
		APIKey:  "wk_live_key_9981",
	})
	if err != nil {
		t.Fatalf("NewClient unexpected error: %v", err)
	}

	hits, err := cli.Search(context.Background(), SearchRequest{
		Query:            "service hours",
		KnowledgeBaseIDs: []string{"kb-alpha", "kb-beta", "kb-alpha"},
	})
	if err != nil {
		t.Fatalf("Search unexpected error: %v", err)
	}

	if gotMethod != http.MethodPost {
		t.Fatalf("method = %q, want POST", gotMethod)
	}
	if gotPath != "/api/v1/knowledge-search" {
		t.Fatalf("path = %q, want /api/v1/knowledge-search", gotPath)
	}
	if gotAPIKey != "wk_live_key_9981" {
		t.Fatalf("X-API-Key = %q, want wk_live_key_9981", gotAPIKey)
	}
	if gotContentType != "application/json" {
		t.Fatalf("Content-Type = %q, want application/json", gotContentType)
	}
	if len(gotBody) != 2 {
		t.Fatalf("request body keys = %v, want exact {query, knowledge_base_ids}", gotBody)
	}
	if gotBody["query"] != "service hours" {
		t.Fatalf("body.query = %v, want 'service hours'", gotBody["query"])
	}
	rawIDs, ok := gotBody["knowledge_base_ids"].([]any)
	if !ok || len(rawIDs) != 2 || rawIDs[0] != "kb-alpha" || rawIDs[1] != "kb-beta" {
		t.Fatalf("body.knowledge_base_ids = %v, want [kb-alpha kb-beta]", gotBody["knowledge_base_ids"])
	}

	if len(hits) != 2 {
		t.Fatalf("len(hits) = %d, want 2", len(hits))
	}
	if hits[0].ID != "chk-01" || hits[0].KnowledgeID != "doc-100" || hits[0].ChunkIndex != 2 {
		t.Fatalf("hits[0] mismatch: %+v", hits[0])
	}
	if hits[0].Score != 0.912 || hits[0].KnowledgeTitle != "Service Guide" {
		t.Fatalf("hits[0] metadata mismatch: %+v", hits[0])
	}
}

func TestClientSearchErrorsAndValidation(t *testing.T) {
	if _, err := NewClient(Config{BaseURL: "", APIKey: "k"}); !errors.Is(err, ErrEmptyBaseURL) {
		t.Fatalf("expected ErrEmptyBaseURL, got %v", err)
	}
	if _, err := NewClient(Config{BaseURL: "http://127.0.0.1:8080", APIKey: ""}); !errors.Is(err, ErrEmptyAPIKey) {
		t.Fatalf("expected ErrEmptyAPIKey, got %v", err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, err := w.Write([]byte(`{"success":false,"error":{"code":1002,"message":"kb scope denied"}}`))
		if err != nil {
			t.Errorf("write error payload: %v", err)
		}
	}))
	defer srv.Close()

	cli, err := NewClient(Config{BaseURL: srv.URL, APIKey: "wk_key_denied"})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}

	if _, err := cli.Search(context.Background(), SearchRequest{Query: " ", KnowledgeBaseIDs: []string{"kb-1"}}); !errors.Is(err, ErrEmptyQuery) {
		t.Fatalf("expected ErrEmptyQuery, got %v", err)
	}
	if _, err := cli.Search(context.Background(), SearchRequest{Query: "policy", KnowledgeBaseIDs: []string{" "}}); !errors.Is(err, ErrEmptyKnowledgeBaseIDs) {
		t.Fatalf("expected ErrEmptyKnowledgeBaseIDs, got %v", err)
	}

	_, err = cli.Search(context.Background(), SearchRequest{
		Query:            "policy",
		KnowledgeBaseIDs: []string{"kb-1"},
	})
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("expected *APIError, got %v", err)
	}
	if apiErr.StatusCode != http.StatusForbidden || apiErr.Code != 1002 || apiErr.Message != "kb scope denied" {
		t.Fatalf("unexpected APIError fields: %+v", apiErr)
	}
}

func TestClientFailOpen60msAndLRUAndKBSpaceID(t *testing.T) {
	var slow atomic.Bool
	var gotSpaceHeader atomic.Value

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotSpaceHeader.Store(r.Header.Get("X-KB-Space-ID"))
		if slow.Load() {
			time.Sleep(180 * time.Millisecond)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":true,"data":[{"id":"chk-99","content":"Policy rule A","knowledge_id":"doc-9","score":0.95}]}`))
	}))
	defer srv.Close()

	cli, err := NewClient(Config{
		BaseURL:       srv.URL,
		APIKey:        "wk_live_test",
		CacheCapacity: 2,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	req := SearchRequest{
		Query:            "policy rule",
		KnowledgeBaseIDs: []string{"kb-1"},
		KBSpaceID:        4201,
		TenantHeader:     "tenant_a",
	}
	res, err := cli.SearchFailOpen(context.Background(), req)
	if err != nil {
		t.Fatalf("SearchFailOpen warm failed: %v", err)
	}
	if res.Degraded || res.FromLRU || len(res.Hits) != 1 || res.Hits[0].ID != "chk-99" {
		t.Fatalf("unexpected warm result: %+v", res)
	}
	if got, _ := gotSpaceHeader.Load().(string); got != "4201" {
		t.Fatalf("X-KB-Space-ID = %q, want 4201", got)
	}

	// Simulate upstream latency spike (>60ms) -> must fail-open within ~80ms using LRU cache.
	slow.Store(true)
	start := time.Now()
	fallbackRes, err := cli.SearchFailOpen(context.Background(), req)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("SearchFailOpen degraded failed: %v", err)
	}
	if !fallbackRes.Degraded || !fallbackRes.FromLRU || len(fallbackRes.Hits) != 1 {
		t.Fatalf("expected degraded LRU fallback, got %+v", fallbackRes)
	}
	if elapsed > 140*time.Millisecond {
		t.Fatalf("fail-open took %v, expected <= 60ms timeout bound", elapsed)
	}

	// Cache miss while upstream is slow -> fail-open empty slice, degraded=true, from_lru=false.
	missRes, err := cli.SearchFailOpen(context.Background(), SearchRequest{
		Query:            "uncached query",
		KnowledgeBaseIDs: []string{"kb-1"},
		KBSpaceID:        4201,
	})
	if err != nil {
		t.Fatalf("SearchFailOpen cache miss error: %v", err)
	}
	if !missRes.Degraded || missRes.FromLRU || len(missRes.Hits) != 0 {
		t.Fatalf("expected empty degraded miss result, got %+v", missRes)
	}

	// Verify LRU capacity bound=2.
	slow.Store(false)
	for _, q := range []string{"q1", "q2", "q3"} {
		if _, err := cli.SearchFailOpen(context.Background(), SearchRequest{
			Query:            q,
			KnowledgeBaseIDs: []string{"kb-1"},
		}); err != nil {
			t.Fatalf("SearchFailOpen(%s): %v", q, err)
		}
	}
	if cli.CacheLen() != 2 {
		t.Fatalf("CacheLen = %d, want 2", cli.CacheLen())
	}
}
