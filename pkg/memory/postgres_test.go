package memory_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"zvv/pkg/memory"
	"zvv/pkg/session"
)

func TestPostgresMemoryStore(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	dsn := "postgres://postgres:123456@localhost:5432/postgres?sslmode=disable"
	store, err := session.NewPostgresStore(ctx, dsn, 2)
	if err != nil {
		t.Skipf("local postgres unavailable: %v", err)
	}
	defer store.Close()

	m := memory.NewPostgresStore(store.Pool(), &memory.HashEmbedder{})
	tenant := "test-" + time.Now().Format("150405.000")
	scope := "session:s1"

	id1, err := m.Add(ctx, memory.Entry{TenantID: tenant, Scope: scope, Kind: "fact", Content: "The project uses PostgreSQL and pgvector for retrieval"})
	if err != nil {
		t.Fatalf("add 1: %v", err)
	}
	defer func() { _ = m.Delete(context.Background(), id1) }()
	id2, err := m.Add(ctx, memory.Entry{TenantID: tenant, Scope: scope, Kind: "note", Content: "The frontend uses React with TypeScript"})
	if err != nil {
		t.Fatalf("add 2: %v", err)
	}
	defer func() { _ = m.Delete(context.Background(), id2) }()
	if _, err := m.Add(ctx, memory.Entry{TenantID: tenant, Scope: "agent:coding", Content: "User prefers table-driven Go tests"}); err != nil {
		t.Fatalf("add 3: %v", err)
	}

	results, err := m.Search(ctx, tenant, scope, "pgvector postgres retrieval", 5)
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(results) != 2 {
		t.Fatalf("expected 2 results, got %d", len(results))
	}
	if !strings.Contains(results[0].Content, "pgvector") {
		t.Errorf("most relevant result should be the pgvector memory, got %q (score=%v)", results[0].Content, results[0].Score)
	}
	if results[0].Score <= 0 {
		t.Errorf("expected positive similarity score, got %v", results[0].Score)
	}

	// scope isolation
	agentResults, err := m.Search(ctx, tenant, "agent:coding", "tests", 5)
	if err != nil {
		t.Fatalf("search agent scope: %v", err)
	}
	if len(agentResults) != 1 || !strings.Contains(agentResults[0].Content, "table-driven") {
		t.Errorf("unexpected agent scope results: %#v", agentResults)
	}

	// empty query lists recent entries
	listed, err := m.Search(ctx, tenant, scope, "", 5)
	if err != nil || len(listed) != 2 {
		t.Errorf("list recent: len=%d err=%v", len(listed), err)
	}
}
