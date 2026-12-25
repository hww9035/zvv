package memory

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PostgresStore 是基于 PostgreSQL（pgvector）的记忆存储实现。
type PostgresStore struct {
	// pool 为 PostgreSQL 连接池。
	pool *pgxpool.Pool
	// embedder 用于将记忆内容与查询文本转换为向量。
	embedder Embedder
}

// NewPostgresStore 创建 PostgreSQL 记忆存储；embedder 为 nil 时使用默认维度的 HashEmbedder。
func NewPostgresStore(pool *pgxpool.Pool, embedder Embedder) *PostgresStore {
	if embedder == nil {
		embedder = &HashEmbedder{dim: DefaultEmbeddingDim}
	}
	return &PostgresStore{pool: pool, embedder: embedder}
}

// vectorLiteral 将向量格式化为 pgvector 的字面量文本，如 "[0.100000,0.200000]"。
func vectorLiteral(v []float32) string {
	var b strings.Builder
	b.WriteByte('[')
	for i, x := range v {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatFloat(float64(x), 'f', 6, 64))
	}
	b.WriteByte(']')
	return b.String()
}

// Add 校验内容/租户/作用域后将记忆向量化并写入 memories 表；Kind 缺省为 note，ID 缺省自动生成 UUID。
func (s *PostgresStore) Add(ctx context.Context, e Entry) (string, error) {
	if strings.TrimSpace(e.Content) == "" {
		return "", fmt.Errorf("memory: content is required")
	}
	if e.TenantID == "" || e.Scope == "" {
		return "", fmt.Errorf("memory: tenant_id and scope are required")
	}
	if e.Kind == "" {
		e.Kind = "note"
	}
	emb, err := s.embedder.Embed(ctx, []string{e.Content})
	if err != nil {
		return "", fmt.Errorf("memory: embed: %w", err)
	}
	if len(emb) == 0 || len(emb[0]) != s.embedder.Dim() {
		return "", fmt.Errorf("memory: embedder returned wrong dimension")
	}
	if e.ID == "" {
		e.ID = uuid.NewString()
	}
	meta, err := json.Marshal(e.Metadata)
	if err != nil {
		meta = []byte("{}")
	}
	_, err = s.pool.Exec(ctx,
		`INSERT INTO memories (id, tenant_id, scope, kind, content, embedding, metadata, created_at)
		 VALUES ($1,$2,$3,$4,$5,$6::vector,$7,now())`,
		e.ID, e.TenantID, e.Scope, e.Kind, e.Content, vectorLiteral(emb[0]), meta)
	if err != nil {
		return "", fmt.Errorf("memory: insert: %w", err)
	}
	return e.ID, nil
}

// Search 在指定租户与作用域下检索记忆：limit 不在 (0,50] 时回退为 5；query 为空时按创建时间倒序列出最近条目，
// 否则按向量余弦距离排序返回最相似条目并附带 score（1 - 余弦距离）。
func (s *PostgresStore) Search(ctx context.Context, tenantID, scope, query string, limit int) ([]Entry, error) {
	if limit <= 0 || limit > 50 {
		limit = 5
	}
	if strings.TrimSpace(query) == "" {
		rows, err := s.pool.Query(ctx,
			`SELECT id, tenant_id, scope, kind, content, COALESCE(metadata,'{}'::jsonb), created_at
			 FROM memories WHERE tenant_id=$1 AND scope=$2 ORDER BY created_at DESC LIMIT $3`,
			tenantID, scope, limit)
		if err != nil {
			return nil, fmt.Errorf("memory: list: %w", err)
		}
		defer rows.Close()
		return scanEntries(rows)
	}
	emb, err := s.embedder.Embed(ctx, []string{query})
	if err != nil {
		return nil, fmt.Errorf("memory: embed query: %w", err)
	}
	if len(emb) == 0 {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx,
		`SELECT id, tenant_id, scope, kind, content, COALESCE(metadata,'{}'::jsonb),
		        1 - (embedding <=> $3::vector) AS score, created_at
		 FROM memories WHERE tenant_id=$1 AND scope=$2
		 ORDER BY embedding <=> $3::vector LIMIT $4`,
		tenantID, scope, vectorLiteral(emb[0]), limit)
	if err != nil {
		return nil, fmt.Errorf("memory: search: %w", err)
	}
	defer rows.Close()
	out := []Entry{}
	for rows.Next() {
		var (
			e    Entry
			meta []byte
		)
		if err := rows.Scan(&e.ID, &e.TenantID, &e.Scope, &e.Kind, &e.Content, &meta, &e.Score, &e.CreatedAt); err != nil {
			return nil, fmt.Errorf("memory: scan: %w", err)
		}
		if len(meta) > 0 {
			_ = json.Unmarshal(meta, &e.Metadata)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// scanEntries 扫描不含 score 列的查询结果并反序列化 metadata，返回全部条目或扫描/迭代错误。
func scanEntries(rows pgx.Rows) ([]Entry, error) {
	out := []Entry{}
	for rows.Next() {
		var (
			e    Entry
			meta []byte
		)
		if err := rows.Scan(&e.ID, &e.TenantID, &e.Scope, &e.Kind, &e.Content, &meta, &e.CreatedAt); err != nil {
			return nil, fmt.Errorf("memory: scan: %w", err)
		}
		if len(meta) > 0 {
			_ = json.Unmarshal(meta, &e.Metadata)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// Delete 按 ID 删除记忆；记录不存在时不视为错误。
func (s *PostgresStore) Delete(ctx context.Context, id string) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM memories WHERE id=$1`, id)
	if err != nil {
		return fmt.Errorf("memory: delete: %w", err)
	}
	return nil
}
