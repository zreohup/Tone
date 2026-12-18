package kb

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"

	"tone/internal/store"
)

const defaultRRFK = 60.0

// ChunkSearcher is satisfied by *store.Store for 100% offline PostgreSQL hybrid KB retrieval.
type ChunkSearcher interface {
	SearchKBChunks(ctx context.Context, tenantID, query string, limit int) ([]store.KBChunkHit, error)
}

// HybridSearchRequest configures a hybrid local PG + optional WeKnora RRF retrieval call.
type HybridSearchRequest struct {
	TenantID         string
	Query            string
	Limit            int
	KnowledgeBaseIDs []string
	KBSpaceID        int64
	APIKeyOverride   string
}

// HybridSearchResult contains fused knowledge hits and source diagnostics.
type HybridSearchResult struct {
	Hits        []store.KBChunkHit `json:"hits"`
	PGCount     int                `json:"pg_count"`
	WeKnoraUsed bool               `json:"weknora_used"`
	Degraded    bool               `json:"degraded"`
}

// HybridRetriever fuses PostgreSQL native hybrid search (100% offline) with optional
// WeKnora retrieval via Reciprocal Rank Fusion (RRF) when WeKnora is configured.
type HybridRetriever struct {
	store   ChunkSearcher
	weknora *Client
	rrfK    float64
}

// NewHybridRetriever builds a HybridRetriever. weknora may be nil for 100% offline deployments.
func NewHybridRetriever(st ChunkSearcher, weknora *Client) *HybridRetriever {
	return &HybridRetriever{
		store:   st,
		weknora: weknora,
		rrfK:    defaultRRFK,
	}
}

// Search executes PG native hybrid search and optionally fuses WeKnora results via RRF.
func (r *HybridRetriever) Search(ctx context.Context, req HybridSearchRequest) (HybridSearchResult, error) {
	query := strings.TrimSpace(req.Query)
	if query == "" {
		return HybridSearchResult{Hits: []store.KBChunkHit{}}, nil
	}
	limit := req.Limit
	if limit <= 0 {
		limit = 6
	}
	if limit > 50 {
		limit = 50
	}

	var (
		pgHits   []store.KBChunkHit
		pgErr    error
		wkRes    SearchResult
		wkErr    error
		wkActive = r != nil && r.weknora != nil && len(cleanIDs(req.KnowledgeBaseIDs)) > 0
	)

	var wg sync.WaitGroup
	if r != nil && r.store != nil && strings.TrimSpace(req.TenantID) != "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			pgHits, pgErr = r.store.SearchKBChunks(ctx, req.TenantID, query, limit)
		}()
	}
	if wkActive {
		wg.Add(1)
		go func() {
			defer wg.Done()
			wkRes, wkErr = r.weknora.SearchFailOpen(ctx, SearchRequest{
				Query:            query,
				KnowledgeBaseIDs: req.KnowledgeBaseIDs,
				KBSpaceID:        req.KBSpaceID,
				TenantHeader:     req.TenantID,
				APIKeyOverride:   req.APIKeyOverride,
			})
		}()
	}
	wg.Wait()

	if pgErr != nil && (!wkActive || wkErr != nil || len(wkRes.Hits) == 0) {
		return HybridSearchResult{}, pgErr
	}

	if !wkActive || wkErr != nil || len(wkRes.Hits) == 0 {
		if pgHits == nil {
			pgHits = []store.KBChunkHit{}
		}
		if len(pgHits) > limit {
			pgHits = pgHits[:limit]
		}
		return HybridSearchResult{
			Hits:        pgHits,
			PGCount:     len(pgHits),
			WeKnoraUsed: wkActive,
			Degraded:    wkActive && (wkErr != nil || wkRes.Degraded),
		}, nil
	}

	fused := fuseRRF(pgHits, wkRes.Hits, r.rrfK, limit)
	return HybridSearchResult{
		Hits:        fused,
		PGCount:     len(pgHits),
		WeKnoraUsed: true,
		Degraded:    wkRes.Degraded,
	}, nil
}

func fuseRRF(pgHits []store.KBChunkHit, wkHits []Hit, k float64, limit int) []store.KBChunkHit {
	if k <= 0 {
		k = defaultRRFK
	}
	type entry struct {
		hit     store.KBChunkHit
		rrf     float64
		fromPG  bool
		fromWK  bool
	}
	byKey := make(map[string]*entry, len(pgHits)+len(wkHits))
	normKey := func(content string) string {
		trimmed := strings.TrimSpace(content)
		runes := []rune(trimmed)
		if len(runes) > 80 {
			runes = runes[:80]
		}
		return strings.ToLower(string(runes))
	}

	for rank, h := range pgHits {
		key := normKey(h.Content)
		if key == "" {
			key = h.ID
		}
		ent, ok := byKey[key]
		if !ok {
			ent = &entry{hit: h}
			byKey[key] = ent
		}
		ent.rrf += 1.0 / (k + float64(rank+1))
		ent.fromPG = true
	}

	for rank, wh := range wkHits {
		key := normKey(wh.Content)
		if key == "" {
			key = wh.ID
		}
		ent, ok := byKey[key]
		if !ok {
			ent = &entry{
				hit: store.KBChunkHit{
					KBChunk: store.KBChunk{
						ID:      wh.ID,
						DocID:   wh.KnowledgeID,
						Seq:     wh.ChunkIndex,
						Heading: wh.KnowledgeTitle,
						Content: wh.Content,
					},
					DocTitle: wh.KnowledgeTitle,
					DocKind:  "weknora",
					Source:   "weknora",
				},
			}
			byKey[key] = ent
		}
		ent.rrf += 1.0 / (k + float64(rank+1))
		ent.fromWK = true
	}

	merged := make([]*entry, 0, len(byKey))
	for _, ent := range byKey {
		if ent.fromPG && ent.fromWK {
			ent.hit.Source = "rrf"
		} else if ent.fromWK {
			ent.hit.Source = "weknora"
		} else {
			ent.hit.Source = "pg_hybrid"
		}
		ent.hit.Score = ent.rrf
		merged = append(merged, ent)
	}
	sort.Slice(merged, func(i, j int) bool {
		if merged[i].rrf == merged[j].rrf {
			return merged[i].hit.Seq < merged[j].hit.Seq
		}
		return merged[i].rrf > merged[j].rrf
	})
	if len(merged) > limit {
		merged = merged[:limit]
	}

	out := make([]store.KBChunkHit, len(merged))
	for i, ent := range merged {
		out[i] = ent.hit
	}
	return out
}

// FormatSnippets formats top KB hits into a compact prompt-safe block capped at maxRunes.
func FormatSnippets(hits []store.KBChunkHit, maxRunes int) string {
	if len(hits) == 0 {
		return ""
	}
	if maxRunes <= 0 {
		maxRunes = 1200
	}
	var b strings.Builder
	used := 0
	for i, h := range hits {
		header := strings.TrimSpace(h.DocTitle)
		if h.Heading != "" && h.Heading != header {
			if header != "" {
				header += " - " + h.Heading
			} else {
				header = h.Heading
			}
		}
		line := fmt.Sprintf("[%d] (%s) %s\n", i+1, header, strings.TrimSpace(h.Content))
		rLen := len([]rune(line))
		if used > 0 && used+rLen > maxRunes {
			break
		}
		b.WriteString(line)
		used += rLen
	}
	return strings.TrimSpace(b.String())
}
