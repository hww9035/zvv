package retrieval_test

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"zvv/pkg/memory"
	"zvv/pkg/retrieval"
	"zvv/pkg/session"
)

func newTestEnv(t *testing.T) (*retrieval.Store, *retrieval.HTTPClient, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	dsn := "postgres://postgres:123456@localhost:5432/postgres?sslmode=disable"
	pg, err := session.NewPostgresStore(ctx, dsn, 4)
	if err != nil {
		t.Skipf("local postgres unavailable: %v", err)
	}
	t.Cleanup(pg.Close)
	store := retrieval.NewStore(pg.Pool(), &memory.HashEmbedder{}, retrieval.StoreOptions{DefaultTopK: 5, RerankWeight: 0.15})
	ts := httptest.NewServer(retrieval.NewHTTPHandler(store, nil))
	t.Cleanup(ts.Close)
	client := retrieval.NewHTTPClient(ts.URL)
	source := fmt.Sprintf("test-src-%d", time.Now().UnixNano())
	t.Cleanup(func() { _ = client.DeleteSource(context.Background(), source) })
	return store, client, source
}

func TestIndexSearchFeedbackRecommend(t *testing.T) {
	_, client, source := newTestEnv(t)
	ctx := context.Background()

	docs := []retrieval.Document{
		{Source: source, Title: "pgvector usage", Content: "Use pgvector for semantic vector search in PostgreSQL with an HNSW index. The embedding column stores 1536 dimensional vectors.", Metadata: map[string]string{"kind": "snippet"}},
		{Source: source, Title: "Go worker pool", Content: "Implement a bounded worker pool in Go using channels and goroutines for concurrent task processing.", Metadata: map[string]string{"kind": "snippet"}},
		{Source: source, Title: "Kafka consumer", Content: "Kafka consumers use consumer groups to distribute partitions across worker instances for horizontal scaling.", Metadata: map[string]string{"kind": "snippet"}},
	}
	if err := client.Index(ctx, docs); err != nil {
		t.Fatalf("index: %v", err)
	}

	// hybrid search should rank the pgvector doc first
	resp, err := client.Search(ctx, retrieval.SearchRequest{Query: "pgvector semantic vector search postgres", TopK: 3, Source: source, TenantID: "tenant-1"})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if resp.QueryID == "" {
		t.Errorf("expected query_id")
	}
	if len(resp.Results) != 3 {
		t.Fatalf("expected 3 results, got %d", len(resp.Results))
	}
	if !strings.Contains(resp.Results[0].Title, "pgvector") {
		t.Errorf("expected pgvector doc first, got %q (score=%v)", resp.Results[0].Title, resp.Results[0].Score)
	}
	if resp.Results[0].Score <= 0 {
		t.Errorf("expected positive score, got %v", resp.Results[0].Score)
	}

	// keyword-only search
	kwResp, err := client.Search(ctx, retrieval.SearchRequest{Query: "consumer groups partitions", TopK: 3, Source: source, Mode: retrieval.ModeKeyword})
	if err != nil {
		t.Fatalf("keyword search: %v", err)
	}
	if len(kwResp.Results) == 0 || !strings.Contains(kwResp.Results[0].Title, "Kafka") {
		t.Errorf("expected Kafka doc first in keyword mode, got %#v", kwResp.Results)
	}

	// filters
	filtered, err := client.Search(ctx, retrieval.SearchRequest{Query: "vector", TopK: 3, Source: source, Filters: map[string]string{"kind": "nope"}})
	if err != nil {
		t.Fatalf("filtered search: %v", err)
	}
	if len(filtered.Results) != 0 {
		t.Errorf("expected filter to exclude all, got %d", len(filtered.Results))
	}

	// feedback loop: accept Kafka doc for tenant-1, reject others
	kafkaID := kwResp.Results[0].ID
	if err := client.Feedback(ctx, retrieval.Feedback{QueryID: kwResp.QueryID, DocID: kafkaID, Action: retrieval.ActionAccept, TenantID: "tenant-1", SessionID: "s1"}); err != nil {
		t.Fatalf("feedback: %v", err)
	}

	// recommendation with query
	recs, err := client.Recommend(ctx, retrieval.RecommendRequest{Query: "horizontal scaling with consumer groups", Source: source, Limit: 2})
	if err != nil {
		t.Fatalf("recommend: %v", err)
	}
	if len(recs) == 0 || !strings.Contains(recs[0].Title, "Kafka") {
		t.Errorf("expected Kafka doc recommended, got %#v", recs)
	}

	// personalized recommendation (no query) uses tenant's accepted items
	personal, err := client.Recommend(ctx, retrieval.RecommendRequest{TenantID: "tenant-1", Source: source, Limit: 2})
	if err != nil {
		t.Fatalf("personal recommend: %v", err)
	}
	if len(personal) == 0 {
		t.Errorf("expected personalized recommendations")
	}
	if !strings.Contains(personal[0].Title, "Kafka") {
		t.Errorf("expected accepted Kafka doc near top of personalized recommendations, got %#v", personal)
	}

	// update doc via re-index (upsert) and delete source
	docs[0].Content = "Updated pgvector content with hybrid retrieval"
	if err := client.Index(ctx, docs[:1]); err != nil {
		t.Fatalf("re-index: %v", err)
	}
	if err := client.DeleteSource(ctx, source); err != nil {
		t.Fatalf("delete source: %v", err)
	}
	after, err := client.Search(ctx, retrieval.SearchRequest{Query: "pgvector", Source: source})
	if err != nil {
		t.Fatalf("search after delete: %v", err)
	}
	if len(after.Results) != 0 {
		t.Errorf("expected no results after source deletion, got %d", len(after.Results))
	}
}
