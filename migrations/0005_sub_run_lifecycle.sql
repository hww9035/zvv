-- 子运行生命周期：runs.parent_run_id 关联父运行（空串表示顶层运行），支持按父 run 查询子 run；
-- 配额与成本聚合（TenantUsageSince、agentctl cost）只统计顶层运行，避免与父 run 已合并的子用量双计。
ALTER TABLE runs ADD COLUMN IF NOT EXISTS parent_run_id TEXT NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS idx_runs_parent ON runs(parent_run_id);
