# ZVV 可观测性、成本与评测

## Tracing 规范（OpenTelemetry）

统一通过 `pkg/platform/obs` 初始化 OTLP gRPC exporter（`ZVV_OBSERVABILITY_ENABLED=true` 时启用，支持 `parentbased_traceidratio` 采样）。Span 层级：

```
agent.run                     # runtime.execute，attributes: zvv.session_id / zvv.run_id / zvv.agent
├── llm.chat | llm.chat_stream  # pkg/llm 网关，attributes: llm.model / llm.provider / llm.upstream_model
│                               # 结束时附带 llm.input_tokens / llm.output_tokens / llm.cache_read_tokens / llm.cost_usd / llm.stop_reason
└── tool.execute               # pkg/toolcall，attributes: tool.name / tool.is_error / zvv.session_id / zvv.run_id
```

- HTTP 入口（gateway / retrieval）由 `otelgin` 自动生成 HTTP span。
- provider 的每次请求都由 gateway 包裹；重试与 fallback 在同一个 `llm.chat` span 内记录失败（`span.RecordError`）。
- 子 Agent（explorer）通过 `spawn_agent` 工具在同一进程内执行，其事件使用独立子 run id（`<parent>-sub-xxxx`）落库，与父 run 上下文隔离；子运行 usage/cost 经工具 `Result.Metadata`（`agent.MetaUsageKey`/`agent.MetaCostKey`）回报，由父 Loop 累加进父 run 的 `runs.usage`/`runs.cost_usd`（`llm.usage` 事件仍各按子 run id 单独上报）。

## Metrics（OTel Meter）

| 指标 | 类型 | 属性 | 说明 |
| --- | --- | --- | --- |
| `llm.tokens` | counter | provider, model, type(input/output/cache_read) | 模型 token 消耗 |
| `llm.cost_usd` | counter | provider, model | 估算费用（按 `llm.models.*` 单价配置） |
| `llm.request.duration_ms` | histogram | provider, model | 模型调用耗时 |
| `tool_calls` | counter | tool, is_error | 工具调用次数与失败率 |
| `agent_runs` | counter | agent, status(completed/failed/cancelled/skipped) | 任务结局 |
| `agent_run_duration_ms` | histogram | agent, status | 任务端到端耗时 |
| `http_requests_total` / `http_request_duration_seconds` | counter / histogram | gin 中间件（示例工程） | HTTP 入口 |

数据落库维度（Postgres）：`sessions`、`runs`（含 usage/cost/steps/状态与 `parent_run_id`；子运行也落行）、`session_events`（按 seq）、`run_checkpoints`（含子运行断点）、`tool_audit`、`task_leases`、`retrieval_queries`、`retrieval_feedback`。

## 成本与 Token 计量

- 所有 LLM 调用必须经过 `pkg/llm.GatewayImpl`：
  - 统一把各家 usage 归一化为 `Usage{InputTokens, OutputTokens, CacheReadTokens, CacheWriteTokens}`（Anthropic 的 cache read/create 并入 input 统计，成本按 `CacheReadCostPerMTok` 单独计价）；
  - 每次响应按 `ModelRoute.CostUSD(usage)` 计算费用并写回 `Response.CostUSD`；
  - 通过 `llm.usage` 事件、`runs.usage` / `runs.cost_usd` 落库，并上报 above metrics。
- Budget：`worker.max_cost_usd` / `max_input_tokens` / `max_output_tokens` / `max_steps` 在 Agent Loop 每次模型调用前检查，超限以 `budget_exceeded` 失败终止；检查对象包含工具回报的子运行用量（见上文 `spawn_agent`）。
- 租户配额：网关在创建任务前统计当日 `runs` 的 token 总量，超过 `tenants.daily_tokens`（数据库 `tenants` 表，`agentctl tenant set` 管理）返回 429 `quota_exceeded`；聚合仅计顶层运行（`parent_run_id=''`），子运行用量已并入父运行。
- 成本报表：`agentctl cost -since 24h` 按 tenant/agent 聚合顶层 runs 数、成功率、token 与费用（排除子运行，避免与父运行已合并的子用量双计）。

## 评测

评测器：`cmd/evaluator`（数据集 JSONL，一行一个 case）。

### Agent 评测

```bash
go run ./cmd/evaluator -mode agent -cases evals/coding_cases.jsonl \
  -model deepseek-flash -report eval-report.json \
  [-baseline baseline-report.json] [-judge-model claude-sonnet-4-6]
```

- Grader 类型：
  - `contains`：输出包含全部 `contains`（或 `expected`）子串（忽略大小写）；
  - `regex`：输出匹配 `pattern`；
  - `tool_used`：事件流中 `tool` 至少成功调用一次；
  - `llm_judge`：用 `judge-model` 按 `rubric` 判定输出是否满足要求（要求模型输出 JSON `{"pass":bool}`）。
- 报告包含每个 case 的 pass/detail/steps/tokens/cost/dl 与总成功率、总成本。
- `-baseline` 对比回归：基线通过而当前失败的 case 列为 regressions，非空时进程返回非 0，可直接接入 CI。
- 每次评测的 case 使用独立 session 工作区（`eval-<run_id>`），不污染训练/线上数据。

### 检索评测

```bash
go run ./cmd/evaluator -mode retrieval -cases evals/retrieval_cases.jsonl -k 5 -report retrieval-report.json
```

输出并保存：`Recall@k`、`NDCG@k`、`MRR` 的平均值与逐 query 明细。

### 检索效果到搜索排序的闭环

1. `search_knowledge` 工具返回 `query_id` + 结果列表（含 doc_id）。
2. Agent 调用 `feedback_knowledge`（accept/click/reject）记录采纳信号，落 `retrieval_feedback`。
3. `Store.Search`/`Recommend` 的 rerank 阶段按 `RerankWeight` 混入质量分（`0.5 + 0.5*tanh(net/3)`）。
4. `Recommend` 在无 query 时用租户近期 accept/click 文档的平均向量做个性化召回，冷启动回退热度排序。
