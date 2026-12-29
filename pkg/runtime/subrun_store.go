package runtime

import (
	"context"
	"errors"

	"zvv/pkg/agent"
	"zvv/pkg/session"
)

// subRunStore 用 session.Store 实现 agent.SubRunStore：子运行映射为 runs 表中的记录
// （ParentRunID 非空），断点复用 run_checkpoints 表（run_id 为子运行 ID）。
type subRunStore struct {
	store session.Store
}

// GetSubRun 读取子运行记录并转换为 SubRunRecord；不存在时返回 agent.ErrSubRunNotFound。
func (s *subRunStore) GetSubRun(ctx context.Context, id string) (*agent.SubRunRecord, error) {
	run, err := s.store.GetRun(ctx, id)
	if errors.Is(err, session.ErrNotFound) {
		return nil, agent.ErrSubRunNotFound
	}
	if err != nil {
		return nil, err
	}
	return &agent.SubRunRecord{
		ID:          run.ID,
		ParentRunID: run.ParentRunID,
		SessionID:   run.SessionID,
		TenantID:    run.TenantID,
		Agent:       run.Agent,
		Prompt:      run.Prompt,
		Status:      run.Status,
		Output:      run.Output,
		Usage:       run.Usage,
		CostUSD:     run.CostUSD,
		Steps:       run.Steps,
	}, nil
}

// CreateSubRun 将子运行记录写入 runs 表，状态为空时记为 running。
func (s *subRunStore) CreateSubRun(ctx context.Context, rec agent.SubRunRecord) error {
	status := rec.Status
	if status == "" {
		status = agent.RunStatusRunning
	}
	return s.store.CreateRun(ctx, &session.Run{
		ID:          rec.ID,
		SessionID:   rec.SessionID,
		TenantID:    rec.TenantID,
		Agent:       rec.Agent,
		ParentRunID: rec.ParentRunID,
		Status:      status,
		Prompt:      rec.Prompt,
	})
}

// FinishSubRun 更新子运行记录的终态、输出与用量统计。
func (s *subRunStore) FinishSubRun(ctx context.Context, rec agent.SubRunRecord) error {
	return s.store.UpdateRun(ctx, &session.Run{
		ID:      rec.ID,
		Status:  rec.Status,
		Output:  rec.Output,
		Usage:   rec.Usage,
		CostUSD: rec.CostUSD,
		Steps:   rec.Steps,
	})
}

// SaveCheckpoint 保存子运行检查点（按 run_id upsert）。
func (s *subRunStore) SaveCheckpoint(ctx context.Context, cp agent.Checkpoint) error {
	return s.store.SaveCheckpoint(ctx, cp)
}

// LoadCheckpoint 加载子运行检查点；不存在时返回 agent.ErrSubRunNotFound。
func (s *subRunStore) LoadCheckpoint(ctx context.Context, runID string) (*agent.Checkpoint, error) {
	cp, err := s.store.LoadCheckpoint(ctx, runID)
	if errors.Is(err, session.ErrNotFound) {
		return nil, agent.ErrSubRunNotFound
	}
	if err != nil {
		return nil, err
	}
	return cp, nil
}
