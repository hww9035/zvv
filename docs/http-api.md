# ZVV HTTP 接口、运维与评测说明

本文档汇总项目启动后暴露的所有 HTTP 入口（网关、worker 健康检查、检索服务）以及运维 CLI（`agentctl`）与评测器（`evaluator`）的用法。源码位置与注释见对应 handler 方法。

## 1. 服务与端口总览

| 进程 | 入口 | 默认地址 | 作用 | 有无 HTTP |
| --- | --- | --- | --- | --- |
| `cmd/gateway` | `pkg/gateway` | `:8081`（`gateway.addr`） | 北向统一网关：鉴权/限流/会话/任务/SSE/取消 | 有 |
| `cmd/agent-worker` | `cmd/agent-worker/main.go` | `:8087`（`worker.health_addr`） | 消费 Kafka 任务执行 Agent；仅暴露健康检查 | 有 |
| `cmd/retrieval` | `pkg/retrieval/httpserver.go` | `:8088`（`retrieval.addr`） | 检索/推荐服务（pgvector 混合召回 + 反馈重排） | 有 |
| `cmd/evaluator` | `cmd/evaluator/main.go` | 无 | 离线评测 CLI（agent / retrieval 两种模式） | 无 |
| `cmd/agentctl` | `cmd/agentctl/main.go` | 无 | 运维 CLI（replay 回放 / cost 成本报表） | 无 |

另外：开启可观测性时，OTel 指标/追踪导出到 `observability.otlp_endpoint`（默认 `localhost:4317`，gRPC OTLP），不是业务 HTTP API。

## 2. 网关 gateway（`:8081`）

### 2.1 通用约定

- **鉴权**：`/api/v1/*` 需要 API Key，二选一：`Authorization: Bearer <key>` 或 `X-API-Key: <key>`。Key 映射到数据库 `tenants` 表中的租户（启动加载 + 每 30s 刷新；`enabled=false` 不生效）；缺失/无效返回 `401 {"error":{"code":"unauthorized","message":"..."}}`。
- **限流**：全局令牌桶（`gateway.rate_limit.rps/burst`）+ 租户每分钟 RPM（`tenants.rpm`，Redis 固定窗口）。超限返回 `429 rate_limited`，租户超限附带 `Retry-After` 头；Redis 异常时 fail-open。
- **请求追踪**：接受 `X-Request-ID`，没有则生成 UUID 并回写到响应头。
- **错误格式**：`{"error":{"code":"...","message":"..."}}`。
- **租户隔离**：会话/run 读取都会校验归属，非自有资源统一返回 `404 not_found`（不暴露存在性）。

### 2.2 路由表

| 方法 | 路径 | 鉴权 | 用途 |
| --- | --- | --- | --- |
| GET | `/healthz` | 否 | 存活/就绪探测：Ping Postgres 与 Redis，正常 200 `{"status":"ok"}`，任一异常 503 `degraded` 并附错误信息 |
| GET | `/api/v1/agents` | 是 | 列出已注册 Agent 名称（排序）：`{"agents":["coding","explorer"]}` |
| POST | `/api/v1/sessions` | 是 | 创建会话 |
| GET | `/api/v1/sessions` | 是 | 列出当前租户会话（`limit` 可选） |
| GET | `/api/v1/sessions/:id` | 是 | 查看单个会话及其 runs |
| GET | `/api/v1/sessions/:id/events` | 是 | 分页拉取会话事件（`after_seq`、`limit`） |
| POST | `/api/v1/sessions/:id/messages` | 是 | 提交用户消息，创建 run 并入队执行（异步） |
| GET | `/api/v1/runs/:id` | 是 | 查询单个 run 状态/输出/用量 |
| GET | `/api/v1/runs/:id/stream` | 是 | SSE 订阅 run 事件流（断点续传） |
| POST | `/api/v1/runs/:id/cancel` | 是 | 请求取消运行中的 run |

### 2.3 各接口详情

#### `POST /api/v1/sessions` — 创建会话

请求：`{"agent":"coding","title":"demo"}`（均可选；`agent` 缺省 `coding`，未注册返回 `400 unknown_agent`，JSON 非法返回 `400 invalid_request`）。
响应：`201` 创建出的 Session JSON（`id`、`tenant_id`、`agent`、`title`、`status`（默认 `active`）等）。

#### `GET /api/v1/sessions` — 会话列表

查询参数：`limit`（可选，默认 50；`<=0` 或 `>200` 也按 50 处理）。按 `created_at` 降序。响应：`200 {"sessions":[...]}`，仅当前租户。

#### `GET /api/v1/sessions/:id` — 会话详情

响应：`200 {"session":{...},"runs":[{...},...]}`；`runs` 按创建时间升序包含顶层运行与子运行（子运行带 `parent_run_id`）；不存在或非自有返回 `404 not_found`。

#### `GET /api/v1/sessions/:id/events` — 会话事件

查询参数：`after_seq`（起始序号，默认 0，只返回 `seq > after_seq`）、`limit`（默认 1000，最大 5000）。
响应：`200 {"events":[...]}`，按 `seq` 升序。用于非流式拉取/补偿，SSE 之外的轮询入口。

#### `POST /api/v1/sessions/:id/messages` — 提交消息（创建 Run）

请求体：

```json
{
  "input": "帮我把 README 改一下（必填）",
  "model": "deepseek-flash（可选，别名或 provider/model；空或未知由 worker 侧网关解析/回落）",
  "metadata": {"k": "v"},
  "budget": {
    "max_steps": 40,
    "max_input_tokens": 2000000,
    "max_output_tokens": 200000,
    "max_cost_usd": 5,
    "max_duration_seconds": 900
  }
}
```

处理流程：校验会话归属（不存在或非自有 `404 not_found`）与 `input` 必填（否则 `400 invalid_request`）→ 租户每日 token 配额检查（按 UTC 当日顶层 run 的 input+output tokens 统计，超限 `429 quota_exceeded`；统计查询失败时降级放行）→ 创建 `runs(status=queued)` → 会话无标题时用 `input` 前 60 个字符写入标题 → 追加 `run.queued` 事件（Postgres 分配 seq + Redis 发布，payload 含 `agent`/`model`）→ 发布 `agent.Task` 到 Kafka `agent.tasks`（key=sessionID，headers 带 `run_id`/`tenant_id`）。
响应：`202 {"run_id":"...","session_id":"...","status":"queued"}`。
失败：队列未配置返回 `503 queue_unavailable`，Kafka 发布失败返回 `503 enqueue_failed`；两种情况都会把该 run 标记为 `failed` 并写 `run.failed` 事件（payload 的 `code` 为 `enqueue_failed`）。

后续通过 `GET /api/v1/runs/:id/stream` 订阅执行过程，或 `GET /api/v1/runs/:id` 轮询结果。

#### `GET /api/v1/runs/:id` — 查询 Run

响应：`200` Run JSON（`status`：`queued/running/completed/failed/cancelled`，以及 `prompt`、`output`、`error`、`usage`、`cost_usd`、`steps`、`parent_run_id`（子运行）等）。不存在或非自有 `404 not_found`。

#### `GET /api/v1/runs/:id/stream` — SSE 事件流

- 响应头 `Content-Type: text/event-stream`、`Cache-Control: no-cache`、`Connection: keep-alive`、`X-Accel-Buffering: no`，事件格式：
  ```
  id: 42
  event: text.delta
  data: {"id":"...","session_id":"...","run_id":"...","seq":42,"type":"text.delta","payload":{...},"time":"..."}
  ```
- 仅推送 `run_id` 等于路径 `:id` 的事件（同会话可能包含多个 run）。
- **先订阅 Redis 频道再回放 DB 历史**（`session_events` 中按 `seq` 升序，单次最多回放 5000 条），以 `seq > lastSeq` 去重保证不丢不重。
- **断点续传**：查询参数 `after_seq` 优先；未提供时读取 `Last-Event-ID` 请求头（浏览器 EventSource 自动携带上次 `id`）。
- 每 15 秒发送 `: keepalive` 注释行；收到 `run.completed` / `run.failed` / `run.cancelled` 后关闭连接；客户端断开即结束。
- 常见事件类型：`run.queued`、`run.started`、`state.changed`、`text.delta`、`thinking.delta`、`tool.call.started`、`tool.call.finished`、`llm.usage`、`approval.*`、`run.checkpoint`、`run.completed`、`run.failed`、`run.cancelled`（定义见 `pkg/agent/event.go`）。

#### `POST /api/v1/runs/:id/cancel` — 取消 Run

已处于终态时返回 `200 {"run_id":"...","status":"<终态>"}`；否则写 Redis 取消键（`zvv:cancel:<runID>`，有效期 1 小时）并发布取消频道（`zvv:cancel`），返回 `202 {"run_id":"...","status":"cancelling"}`；Redis 写入失败返回 `500 internal`。worker 收到信号取消上下文，最终落 `run.cancelled` 事件并可通过 SSE 观察到。

## 3. worker 健康检查（`:8087`）

| 方法 | 路径 | 响应 |
| --- | --- | --- |
| GET | `/healthz` | `200 {"status":"ok","worker_id":"<hostname>-<uuid8>"}` |

仅表示进程存活，**不探测** Postgres/Redis/Kafka/Docker 等依赖，用于 k8s liveness/readiness 探针。worker 的主体是 Kafka 消费者，没有其他对外 HTTP 接口。

## 4. 检索服务 retrieval（`:8088`）

供 worker 的检索工具（`search_knowledge` / `recommend_knowledge` / `feedback_knowledge`，经 `retrieval.HTTPClient`）调用；也可由 evaluator 的 retrieval 模式评测。无鉴权（内网服务，k8s 用 NetworkPolicy 隔离）。

| 方法 | 路径 | 用途 |
| --- | --- | --- |
| GET | `/healthz` | 存活探针：`200 {"status":"ok"}`（不检查 Postgres） |
| POST | `/api/v1/index` | 批量索引文档 |
| DELETE | `/api/v1/sources/:source` | 按来源删除全部文档 |
| POST | `/api/v1/search` | 检索（hybrid/vector/keyword） |
| POST | `/api/v1/feedback` | 记录反馈（accept/click/reject） |
| POST | `/api/v1/recommend` | 推荐文档 |

错误响应统一 `{"error":"..."}`：请求解析/参数校验失败 `400`，存储/执行失败 `500`。

### 4.1 `POST /api/v1/index`

请求：`{"documents":[{"id":"...","title":"...","source":"repo","content":"...","metadata":{"lang":"go"}}]}`。
处理：upsert 文档（`id` 为空时自动生成 UUID，`source` 为空记为 `default`）→ 删除旧 chunk → 按 rune 切块（默认 800 字 / 100 重叠）→ 批量 embedding → 写入 `retrieval_chunks`（单文档一事务）。空内容文档跳过。
响应：`200 {"indexed_docs":N,"indexed_chunks":M}`。

### 4.2 `DELETE /api/v1/sources/:source`

删除该 source 下的全部文档与 chunk。响应：`200 {"status":"deleted","source":"..."}`。

### 4.3 `POST /api/v1/search`

请求：`{"query":"...","top_k":8,"mode":"hybrid","source":"repo","filters":{"lang":"go"},"tenant_id":"dev"}`。
- `top_k`：默认 `retrieval.top_k`（8），最大 50；`query` 为空时直接返回空 `results`（仍生成 `query_id`）。
- `mode`：仅支持 `hybrid`（默认，`0.7*向量分 + 0.3*关键词分`）、`vector`（`1 - pgvector 余弦距离`）、`keyword`（ILIKE 召回 + Go 端计分）；其他取值不会召回任何结果。
- 召回与过滤：每个召回通道各取 `top_k*4` 个候选；`source` 限定来源，`filters` 对文档 `metadata` 做键值精确匹配；同一文档只保留得分最高的分块，`content` 返回时截断至 2000 字符。
- 重排：混入反馈质量分 `q = 0.5 + 0.5*tanh(net/3)`（accept=+1、click=+0.5、reject=-1），最终 `(1-w)*base + w*q`（`w=retrieval.rerank_weight`，默认 0.15）。
响应：`200 {"query_id":"...","results":[Document...]}`（按 score 降序、按文档去重，score 保留 4 位小数）。每次查询会写入 `retrieval_queries` 供反馈关联（写库失败不影响返回）。

### 4.4 `POST /api/v1/feedback`

请求：`{"query_id":"search 返回的 query_id","doc_id":"...","action":"accept|click|reject","tenant_id":"dev","session_id":"...","extra":{}}`。
`doc_id`、`action` 必填，校验或写入失败返回 `400`；成功 `200 {"status":"ok"}`。`action` 取 `accept|click|reject`（其他值可写入但不参与重排计分）；`query_id`、`tenant_id`、`session_id`、`extra` 可选。反馈会进入后续 Search/Recommend 的重排与个性化。

### 4.5 `POST /api/v1/recommend`

请求：`{"query":"可选","source":"可选","tenant_id":"dev","limit":5,"filters":{}}`。`limit` 默认 5、最大 20。
有 `query` → 用查询向量召回（同样混入反馈质量分重排）；无 `query` 且有 `tenant_id` → 用租户最近 20 篇 accept/click 文档的首块向量均值做个性化召回；两者均无结果时冷启动回退：按反馈净分降序、`updated_at` 降序排列，score 为 `0.5 + 0.5*tanh(net/3)`。`filters` 同样按 `metadata` 精确匹配，`content` 截断至 1500 字符。
响应：`200 {"results":[Document...]}`。

## 5. 运维 CLI：`agentctl`

配置通过 `config.Load()` 读取（`ZVV_CONFIG`/`config.yaml`/环境变量），直接操作 Postgres 与 Kafka。

```bash
go run ./cmd/agentctl replay -run <run_id> [-fresh] [-model <alias>]
go run ./cmd/agentctl cost [-since 24h]
go run ./cmd/agentctl tenant list
go run ./cmd/agentctl tenant set -id <id> -api-key <key> [-name <name>] [-rpm 600] [-daily-tokens 0] [-enabled=true]
go run ./cmd/agentctl tenant delete -id <id>
go run ./cmd/agentctl mcp list
go run ./cmd/agentctl mcp set -name <name> [-prefix p] [-transport stdio|streamable_http|sse] \
  [-command cmd] [-args a,b] [-env K=V,...] [-url <url>] [-allowed-tools a,b] [-enabled=true]
go run ./cmd/agentctl mcp delete -name <name>
```

> 租户配置（原 `gateway.tenants`）与 MCP 服务配置（原 `mcp.servers`）不再从配置文件读取，改为数据库表
> `tenants` / `mcp_servers` 配置（迁移 `0004_tenant_mcp_config.sql` 建表，并幂等内置默认租户 `dev` / `dev-key`）。
> 修改后：gateway 的租户变更与 worker 的 MCP 服务变更都会在 30s 内自动生效（轮询差值热更新：新增/修改/删除/禁用自动连接或断开并注销工具，无需重启）。

### `agentctl tenant` — 租户配置管理

| 子命令 | 说明 |
| --- | --- |
| `tenant list` | 列出 `tenants` 表全部租户（id/name/api_key/rpm/daily_tokens/enabled） |
| `tenant set -id -api-key [...]` | 按 id 插入或更新租户；`-rpm` 每分钟请求上限（默认 0）、`-daily-tokens` 每日 token 配额（默认 0，0=不限）、`-enabled` 默认 true（`-enabled=false` 禁用） |
| `tenant delete -id` | 删除租户 |

### `agentctl mcp` — MCP 服务配置管理

| 子命令 | 说明 |
| --- | --- |
| `mcp list` | 列出 `mcp_servers` 表全部记录（name/prefix/transport/enabled/目标） |
| `mcp set -name [...]` | 按 name 插入或更新；`-prefix` 为空时按 name 生成；`-transport` 为 `stdio`/`streamable_http`/`sse`（空则按 command 推断）；`-args`、`-env`、`-allowed-tools` 逗号分隔；`-enabled` 默认 true（`-enabled=false` 禁用，worker 只加载启用的记录） |
| `mcp delete -name` | 删除 MCP 服务配置 |

### `agentctl replay` — 回放/重跑历史 Run

| 参数 | 说明 |
| --- | --- |
| `-run <run_id>` | 必填，目标 run |
| `-fresh` | 丢弃 checkpoint 与该 run 的旧事件（并级联清理以 `<run_id>-sub-` 为前缀的子运行行/checkpoint/事件），清空 steps/output/error 从头重跑（默认复用 checkpoint 续跑） |
| `-model <alias>` | 覆盖重跑使用的模型别名 |

行为：读取 run →（可选清理）→ 重置状态为 `queued`（清空 `error`）→ 确保 Kafka 任务 topic 存在 → 以原 prompt 与 worker 默认预算（`worker.max_steps/max_input_tokens/max_output_tokens/max_cost_usd`；`-model` 为空时用默认模型）发布 `agent.Task` 到 `agent.tasks`（headers 带 `run_id`、`replay=true`，metadata 记录 `replayed_at`/`replay_id`），由 worker 消费执行。适用于模型故障恢复、DLQ 排查后重放、人工介入。

### `agentctl cost` — 成本报表

按 `-since` 时间窗口（默认 24h）聚合 `runs` 表，按 `tenant_id` + `agent` 输出：runs 数、completed/failed 数、input/output token 总量、cost_usd，并在末尾打印总计。仅统计顶层运行（排除 `parent_run_id` 非空的子运行，子用量已并入父运行，避免双计）。用于对账与配额评估。

## 6. 评测器：`evaluator`

离线评测 CLI，2 小时总超时，报告写 JSON 文件。

```bash
# Agent 评测（可选与基线对比，出现回归时非 0 退出）
go run ./cmd/evaluator -mode agent -cases evals/coding_cases.jsonl \
  -model deepseek-flash -report eval-report.json [-baseline baseline-report.json] \
  [-judge-model claude-sonnet-4-6]

# 检索评测
go run ./cmd/evaluator -mode retrieval -cases evals/retrieval_cases.jsonl \
  -k 5 -report retrieval-report.json
```

| 参数 | 默认 | 说明 |
| --- | --- | --- |
| `-mode` | `agent` | `agent` 或 `retrieval` |
| `-cases` | 必填 | JSONL 用例文件（一行一个 JSON，支持空行与 `#` 注释） |
| `-model` | 空（用例/配置默认） | 覆盖所有用例的模型别名 |
| `-judge-model` | `-model` 或 `llm.default_model` | `llm_judge` grader 使用的模型 |
| `-report` | `eval-report.json` | 报告输出路径 |
| `-baseline` | 空 | 基线报告，用于回归比较（仅 agent 模式） |
| `-k` | `5` | 检索模式默认 top-k（用例可用 `k` 覆盖） |

### 6.1 `-mode agent`

- 用例结构：`{"id":"...","agent":"coding","prompt":"...","model":"...","grader":{"type":"contains","expected":"...","contains":["..."],"pattern":"...","tool":"...","rubric":"..."},"metadata":{"k":"v"}}`（`prompt` 必填，`agent` 缺省 `coding`，`id` 缺省 `case-<行号>`）。
- 加载用例（支持空行与 `#` 注释），初始化 Postgres、LLM 网关、工具注册表、记忆、Docker 沙箱及可选检索客户端，构造 `eval.Runner` 逐用例构建 Agent、收集事件、评分并统计 tokens/cost/耗时。
- **Graders**：`contains`（输出大小写不敏感地包含全部子串，`contains` 列表或 `expected` 给出子串）、`regex`（输出匹配 `pattern`）、`tool_used`（要求 `tool` 被成功调用且非错误结束）、`llm_judge`（结合 `rubric`/`expected` 由 judge 模型返回 `{"pass":bool,"reason":"..."}`）。
- 输出逐用例 `[PASS]/[FAIL]` 进度与汇总（通过率、tokens、cost、耗时）。报告 JSON 字段：`started_at`、`duration_ms`、`total`、`passed`、`failed`、`success_rate`、`total_tokens`、`total_cost_usd`、`cases`（逐用例 `id/agent/pass/detail/error/duration_ms/steps/input_tokens/output_tokens/cost_usd/output`）。带 `-baseline` 时打印成功率变化、`regressions/improvements`；存在 regression 时进程以非 0 退出（适合接 CI）。

### 6.2 `-mode retrieval`

- 用例 JSONL：`{id, query, source, relevant:[doc_id...], k}`。
- 优先走 `retrieval.service_url` 的远程检索服务；未配置时本地连 Postgres 构建 `Store`（`LocalClient`）。
- 指标：`Recall@K`、`NDCG@K`、`RR/MRR`；逐用例打印明细并汇总写入报告 JSON（`cases`、`recall_at_k`、`ndcg_at_k`、`mrr`、`details`）。
