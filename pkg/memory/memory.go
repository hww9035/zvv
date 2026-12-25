package memory

import (
	"context"
	"time"
)

// Entry 是一条记忆记录，包含作用域、类型、内容及可选的检索得分。
type Entry struct {
	// ID 为记忆唯一标识，为空时由存储端生成。
	ID string `json:"id"`
	// TenantID 为记忆所属租户。
	TenantID string `json:"tenant_id"`
	// Scope 为记忆作用域，如 session:<id> 或 agent:<name>。
	Scope string `json:"scope"`
	// Kind 为记忆类型，如 note、fact、preference、summary。
	Kind string `json:"kind"`
	// Content 为记忆正文。
	Content string `json:"content"`
	// Metadata 为可选的附加键值对。
	Metadata map[string]string `json:"metadata,omitempty"`
	// Score 为检索时返回的相似度得分，非检索结果中为空。
	Score float64 `json:"score,omitempty"`
	// CreatedAt 为记忆创建时间。
	CreatedAt time.Time `json:"created_at"`
}

// Store 是记忆存储的抽象，支持写入、按租户与作用域检索及删除。
type Store interface {
	// Add 保存一条记忆并返回其 ID；内容、租户或作用域非法时返回错误。
	Add(ctx context.Context, e Entry) (string, error)
	// Search 在指定租户与作用域内检索与 query 相关的记忆，最多返回 limit 条并按相关度排序；
	// query 为空时按创建时间倒序返回最近条目。
	Search(ctx context.Context, tenantID, scope, query string, limit int) ([]Entry, error)
	// Delete 按 ID 删除记忆。
	Delete(ctx context.Context, id string) error
}
