package kb

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"tone/internal/store"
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

type fakeChunkSearcher struct {
	hits []store.KBChunkHit
	err  error
}

func (s fakeChunkSearcher) SearchKBChunks(_ context.Context, _, _ string, _ int) ([]store.KBChunkHit, error) {
	return s.hits, s.err
}

func TestChunkDocumentAllFormats(t *testing.T) {
	faqRaw := "# 售后政策\n问：退费流程怎么走？\n答：7天内提交申请，24小时原路退回。\n\nQ: 报价方案？\nA: 标准版9800元/年。\n"
	faqChunks := ChunkDocument("faq", "FAQ手册", faqRaw, ChunkOptions{})
	if len(faqChunks) != 2 {
		t.Fatalf("expected 2 atomic FAQ chunks, got %d: %+v", len(faqChunks), faqChunks)
	}
	if faqChunks[0].FAQQ != "退费流程怎么走？" || !strings.Contains(faqChunks[0].Content, "24小时") {
		t.Fatalf("unexpected FAQ chunk 0: %+v", faqChunks[0])
	}

	csvRaw := "question,answer\n排期多久,3个工作日完成私有化部署\n支持断网吗,100%支持内网气隙离线运行\n"
	csvChunks := ChunkDocument("csv", "交付问答", csvRaw, ChunkOptions{})
	if len(csvChunks) != 2 || csvChunks[1].FAQQ != "支持断网吗" {
		t.Fatalf("unexpected CSV Q/A chunks: %+v", csvChunks)
	}

	longPara := strings.Repeat("这是一段用于测试滑窗切分和重叠保留的中文业务说明句子。", 20)
	mdRaw := "# 产品介绍\n\n## 核心特性\n" + longPara
	mdChunks := ChunkDocument("markdown", "产品白皮书", mdRaw, ChunkOptions{MaxRunes: 120, OverlapRunes: 30})
	if len(mdChunks) < 3 {
		t.Fatalf("expected >=3 sliding-window markdown chunks, got %d", len(mdChunks))
	}
	if !strings.Contains(mdChunks[0].Heading, "核心特性") {
		t.Fatalf("expected markdown heading preserved, got %q", mdChunks[0].Heading)
	}
}

func TestHybridRetrieverOfflineAndRRF(t *testing.T) {
	pgHits := []store.KBChunkHit{
		{
			KBChunk:  store.KBChunk{ID: "kbc_1", DocID: "kbd_1", Seq: 1, Heading: "售后", Content: "7天无理由退费"},
			DocTitle: "售后政策",
			Score:    1.9,
			Source:   "pg_hybrid",
		},
		{
			KBChunk:  store.KBChunk{ID: "kbc_2", DocID: "kbd_1", Seq: 2, Heading: "交付", Content: "标准排期3个工作日"},
			DocTitle: "交付说明",
			Score:    0.8,
			Source:   "pg_hybrid",
		},
	}

	// 1. 100% offline mode (weknora == nil)
	offline := NewHybridRetriever(fakeChunkSearcher{hits: pgHits}, nil)
	res, err := offline.Search(context.Background(), HybridSearchRequest{
		TenantID: "org_alpha",
		Query:    "退费",
		Limit:    5,
	})
	if err != nil {
		t.Fatalf("offline HybridRetriever.Search: %v", err)
	}
	if res.WeKnoraUsed || res.PGCount != 2 || len(res.Hits) != 2 || res.Hits[0].ID != "kbc_1" {
		t.Fatalf("unexpected offline result: %+v", res)
	}
	formatted := FormatSnippets(res.Hits, 300)
	if !strings.Contains(formatted, "7天无理由退费") {
		t.Fatalf("FormatSnippets missing expected content: %q", formatted)
	}

	// 2. Hybrid RRF mode with WeKnora server
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":true,"data":[{"id":"wk_1","knowledge_id":"k1","knowledge_title":"售后政策","content":"7天无理由退费","score":0.95},{"id":"wk_2","knowledge_id":"k2","knowledge_title":"补充说明","content":"企业发票开具流程","score":0.80}]}`))
	}))
	defer srv.Close()

	wkCli, err := NewClient(Config{BaseURL: srv.URL, APIKey: "sk-test", FailOpenTimeout: 200 * time.Millisecond})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	hybrid := NewHybridRetriever(fakeChunkSearcher{hits: pgHits}, wkCli)
	hRes, err := hybrid.Search(context.Background(), HybridSearchRequest{
		TenantID:         "org_alpha",
		Query:            "退费",
		Limit:            5,
		KnowledgeBaseIDs: []string{"kb_1"},
	})
	if err != nil {
		t.Fatalf("hybrid RRF search: %v", err)
	}
	if !hRes.WeKnoraUsed || hRes.Degraded || len(hRes.Hits) != 3 {
		t.Fatalf("unexpected RRF result: %+v", hRes)
	}
	if hRes.Hits[0].Source != "rrf" || !strings.Contains(hRes.Hits[0].Content, "7天无理由退费") {
		t.Fatalf("expected overlapping hit ranked #1 with source=rrf, got %+v", hRes.Hits[0])
	}
}
