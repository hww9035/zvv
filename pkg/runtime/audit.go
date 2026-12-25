package runtime

import (
	"context"
	"time"

	"zvv/pkg/session"
	"zvv/pkg/toolcall"
)

// auditAdapter 将 toolcall.AuditSink 适配到 session.Store 的工具审计存储。
type auditAdapter struct {
	store session.Store
}

// NewAuditAdapter 基于 session.Store 创建工具审计接收器。
func NewAuditAdapter(store session.Store) toolcall.AuditSink {
	return &auditAdapter{store: store}
}

// RecordToolAudit 把工具审计条目转换为 session.ToolAudit 并写入存储；
// 使用脱离取消的 5 秒超时上下文，存储失败时返回错误。
func (a *auditAdapter) RecordToolAudit(ctx context.Context, e toolcall.AuditEntry) error {
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return a.store.AppendToolAudit(sctx, session.ToolAudit{
		TenantID:   e.TenantID,
		SessionID:  e.SessionID,
		RunID:      e.RunID,
		CallID:     e.CallID,
		ToolName:   e.ToolName,
		Input:      e.Input,
		Output:     e.Output,
		IsError:    e.IsError,
		Risk:       string(e.Risk),
		DurationMs: e.DurationMs,
		CreatedAt:  e.StartedAt,
	})
}
