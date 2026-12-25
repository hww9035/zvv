# ZVV 故障预案 (Runbook)

## 1. 模型方不可用 / 大量限流

**现象**：`run.failed` 激增（code=agent_error），LLM 网关日志出现 429/5xx，provider 熔断打开。

**处置**
1. 确认 provider 状态：查看网关 `llm.chat` span 与 `llm.tokens` / `llm.cost_usd` 指标，确认失败率与错误码。
2. 切换默认模型或依赖 fallback 链（`llm.fallbacks`）；必要时修改 ConfigMap `llm.default_model` 并滚动重启 worker（或临时设置请求级 `model`）。
3. 若为额度耗尽：在 Secret 中更新对应 provider API key，滚动重启 worker。
4. 恢复后将失败 run 用 `agentctl replay -run <id>` 重放。

## 2. Kafka 积压 / 消费停滞

**现象**：任务 P95 等待时间升高，`agent.tasks` consumer lag 上升。

**处置**
1. `kubectl get pods -l app=agent-worker` 确认副本与就绪状态；查看 worker 日志是否有 `lease busy`、数据库错误。
2. 检查 Kafka 分区数（默认 12）：消费者总数 = 副本数 × `worker.concurrency`，不宜超过分区数；不足时先用 `kafka-topics --alter --partitions` 扩容。
3. 检查 `task_leases` 是否有僵尸租约（`expires_at < now()` 的记录会被自动抢占，无需手工清理）。
4. 扩容 worker：`kubectl scale deploy/agent-worker --replicas=N`。
5. 持续失败的消息进入 `agent.tasks.dlq`，排查 `dlq_reason` 头后可用 `agentctl replay` 重放原 run。

## 3. 沙箱泄漏 / 节点容器打满

**现象**：节点容器数量或磁盘异常；sandbox 创建失败。

**处置**
1. worker 启动时会调用 `CleanupStale` 清理超过 1 小时的 `zvv.sandbox=true` 容器。
2. 手工清理：`docker ps -aq --filter label=zvv.sandbox=true --filter status=exited | xargs -r docker rm -f`。
3. 检查 `/var/lib/zvv/sandbox/sessions` 目录大小；会话工作区按 session 持久化，确认无异常大文件。
4. 长期方案：切换 Kubernetes Job + gVisor 驱动并设置 ResourceQuota。

## 4. 数据库 / Redis 故障

**现象**：网关 `/healthz` 返回 503（degraded），worker 事件持久化失败。

**处置**
1. Postgres 不可用：网关会话读写/任务入队全部失败（返回 5xx）；恢复连接后无需人工干预。已入队未完成的任务在 worker 恢复后按 checkpoint 续跑。
2. Redis 不可用：SSE 实时推送回退为仅 DB 回放（流式事件仍持久化在 `session_events`）；限流/取消/事件广播降级或失败开（见网关日志），不影响主流程最终一致性。恢复后客户端可用 `after_seq` 补齐。
3. Kafka 不可用：网关 `POST messages` 返回 503 `enqueue_failed`，对应 run 标记 failed 并写 `run.failed` 事件；Kafka 恢复后重发或 `agentctl replay`。

## 5. 任务卡住 / 超时 / 需要人工回放

**处置**
- 超时：`worker.run_timeout`（默认 15m）到期标记 `failed`（code=timeout）；可调大后 replay。
- 取消：`POST /api/v1/runs/{id}/cancel`；worker 收到 Redis 取消信号取消上下文并标记 cancelled。
- 回放：`agentctl replay -run <run_id>` 从最近 checkpoint 续跑；`-fresh` 丢弃 checkpoint 与旧事件从头执行；`-model <alias>` 指定模型。

## 6. 发布与回滚

- 采用 RollingUpdate（maxUnavailable=0）+ PDB；worker 优雅退出等待 `terminationGracePeriodSeconds=120`，在途任务随上下文取消并保留租约至 TTL，由其它副本接管。
- 回滚：`kubectl rollout undo deploy/<name>`；配置变更通过 ConfigMap 版本化。
- 租户与 MCP 配置已迁移到数据库表 `tenants` / `mcp_servers`（不再在 ConfigMap 里配置）：用 `agentctl tenant set/list/delete`、`agentctl mcp set/list/delete` 管理；租户变更 gateway 30s 内自动刷新，MCP 变更 worker 每 30s 轮询热更新（无需重启）。

## 7. 观测入口

- Tracing：OTel Collector → Jaeger，重点 span：`agent.run` → `llm.chat` / `llm.chat_stream` / `tool.execute`。
- HTTP 接口与运维 CLI 详细说明见 `docs/http-api.md`（取消、SSE 续传、`agentctl replay/cost`、retrieval 接口）。
- Metrics：gateway HTTP 指标、`llm.tokens`、`llm.cost_usd`、`llm.request.duration_ms`。
- 数据排查：`sessions` / `runs` / `session_events` / `run_checkpoints` / `tool_audit` / `retrieval_queries` / `retrieval_feedback`。
