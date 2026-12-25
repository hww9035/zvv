# ZVV Agent Platform SLA

## 服务对象与分级

| 服务 | 目标可用性 | 关键指标 | 目标值 |
| --- | --- | --- | --- |
| 统一网关 (gateway) | 99.9% | API 延迟 P99（非流式）、5xx 率 | P99 < 300ms、5xx < 0.1% |
| Agent 执行 (agent-worker) | 99.5% | 任务受理到首个事件 P95、任务完成率 | P95 < 5s、≥ 99%（不含模型方故障） |
| 检索服务 (retrieval) | 99.9% | 搜索延迟 P95、索引写入成功率 | P95 < 300ms、≥ 99.9% |
| LLM 上游 (第三方) | 依赖模型方 | 可用性 / 限流 | 通过重试 + 多模型 fallback 兜底 |

## 语义定义

- **任务受理**：`POST /api/v1/sessions/:id/messages` 返回 202 且 `run.queued` 事件持久化成功。
- **任务完成**：`run.completed` 事件落库，run 状态为 `completed`。
- **模型方故障不计入完成率**：所有 provider 重试与 fallback 均失败后，任务标记为 `failed`（code=agent_error），计入模型可用性而非平台可用性。
- **成本 SLA**：单 run 成本受 `worker.max_cost_usd` 上限约束；超限时以 `budget_exceeded` 终止，不会无限消耗。

## 可靠性机制

- **至少一次执行 + 幂等**：任务经 Kafka 消费，失败按 attempt 头重投（默认最多 8 次），超过进入 DLQ（`agent.tasks.dlq`）；已完成/失败的 run 再次投递会被跳过。
- **租约与心跳**：worker 执行前在 Postgres `task_leases` 抢占租约，执行中按 `heartbeat_interval` 续租；节点崩溃后租约到期，任务由其它 worker 接管。
- **断点续跑**：每个工具轮次后写 `run_checkpoints`；恢复时从最后一个安全边界（纯用户消息）继续，避免 tool_use / tool_result 配对断裂。
- **流式事件**：事件写入 `session_events`（单调 seq）并发布到 Redis Pub/Sub；SSE 先回放历史再订阅实时，断线可通过 `Last-Event-ID` / `after_seq` 续传。
- **取消**：`POST /api/v1/runs/:id/cancel` 写 Redis 取消键并广播，worker 取消对应 run 上下文。
- **限流与配额**：网关全局 RPS 令牌桶 + 租户 RPM（Redis 固定窗口）+ 租户每日 token 配额（基于 runs 汇总）。
- **重试/熔断/fallback**：LLM 网关按 provider 熔断、指数退避重试（仅可重试错误），主模型失败按配置 fallback 到备用模型。

## 容量与扩展假设

- 网关、worker、检索服务均为无状态 Deployment，可水平扩展；worker 并发数由副本数 × `worker.concurrency` 决定（Kafka `agent.tasks` 默认 12 分区，超过 12 个消费者需先扩分区）。
- 会话与事件存 Postgres，热点读走 Redis；向量检索 pgvector HNSW 索引。
- 单节点 Docker 沙箱驱动限制单机容器密度，生产建议切换为 Kubernetes Job + gVisor。

## 告警阈值（建议）

- gateway 5xx 率 > 0.5% 持续 5 分钟；
- Kafka `agent.tasks` 消费延迟 > 60s 或 DLQ 速率 > 0；
- worker 租约续期失败 / run 超时比例 > 1%；
- LLM provider 连续失败导致熔断开启；
- Postgres 连接池等待、Redis 不可用、pgvector 查询 P95 > 500ms；
- 单 run 成本 P99 > 阈值或租户配额频繁触发。
