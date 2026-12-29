# ZVV 架构与组件详解

## 1. 项目简介

ZVV 是一个面向开发者的 AI Coding Agent 后端平台，提供：

- **统一网关**：租户鉴权、限流/配额、会话/任务 API、SSE 流式输出、取消；
- **Agent Runtime**：会话编排、工具调用、多 Agent 委托、状态机、断点续跑、Kafka 消费 + 租约/心跳、重试与 DLQ；
- **LLM 网关**：统一接入 Anthropic / OpenAI / DeepSeek / Qwen / Kimi / Gemini，支持流式、tool calling、重试、fallback、熔断、token/成本计量；
- **Tool 框架**：Schema 校验、权限/审批、超时、审计、MCP 适配、Skill 加载；
- **沙箱**：本地 Docker 容器隔离执行（非 root、无网络、资源限制）；
- **检索/推荐闭环**：pgvector 混合召回 + 重排 + 反馈回流 + 个性化推荐，并封装为 Agent 可调用的工具；
- **记忆与多 Agent**：会话/长期记忆、上下文压缩与摘要、`spawn_agent` 子 Agent 委托；
- **评测与可观测**：评测框架、回归对比、OTel Tracing/Metrics、成本报表、k8s 多节点部署与运维文档。

技术栈：Go 1.27、gin、gRPC/OTel、PostgreSQL 16 + pgvector、Redis、Kafka（kafka-go）、官方 MCP Go SDK（`github.com/modelcontextprotocol/go-sdk/mcp`）、Docker CLI。

## 2. 架构总览

```
IDE / 插件 / Web
      │ HTTP + SSE
      ▼
cmd/gateway (:8081) ── 鉴权 / 限流 / 配额 / 会话 API / SSE
      │ Kafka topic: agent.tasks（12 分区）
      ▼
cmd/agent-worker（副本 × 并发消费者）
  ├─ pkg/runtime       状态机编排 / 租约 / checkpoint / 事件
  ├─ pkg/agent         Loop / 状态机 / 上下文压缩
  ├─ agents/coding     Coding Agent（工具 + Skill + 子 Agent）
  ├─ pkg/toolcall      Tool 注册中心 / 校验 / 审计 / MCP
  ├─ pkg/llm           统一 LLM 网关（Anthropic/OpenAI/DeepSeek/Qwen/Kimi/Gemini）
  ├─ pkg/sandbox       Docker 沙箱
  ├─ pkg/memory        pgvector 长期/会话记忆
  └─ pkg/retrieval     检索服务客户端（HTTP）
      │
      ├─▶ Postgres（sessions/runs/session_events/run_checkpoints/tool_audit/task_leases/memories/retrieval_*）
      ├─▶ Redis（事件 Pub/Sub zvv:events:<sid>、取消 zvv:cancel、限流）
      ├─▶ Kafka（agent.tasks / agent.events / agent.tasks.dlq）
      ├─▶ cmd/retrieval (:8088) 检索/推荐服务
      └─▶ LLM Providers / Docker Runtime（沙箱容器）
```

**核心设计原则**

1. **Agent 与平台解耦**：`pkg/` 是跨 Agent 复用的平台层；`agents/<name>/` 只声明工具集、Prompt/Skill 与编排方式，新增 Agent 零侵入平台层。
2. **所有 LLM 调用必须经过 `pkg/llm.GatewayImpl`**：由它统一完成模型路由、重试、fallback、熔断、prompt cache、token/成本计量与 OTel 上报。
3. **多节点无状态化**：worker 不在本地保存会话状态；状态落 Postgres/Redis，任务通过 Kafka + Postgres `task_leases` 抢占与接管。
4. **至少一次执行 + 幂等**：任务失败按 `attempt` 头重投（默认最多 8 次），超限进 DLQ；终态 run 再次投递会被直接跳过。

## 3. 目录结构与组件职责

### 3.1 `cmd/` — 可执行入口

| 入口 | 作用 | 关键端点/行为 |
| --- | --- | --- |
| `cmd/gateway/main.go` | 北向统一网关（默认 `:8081`） | `/healthz`；`/api/v1/agents`、`/api/v1/sessions`、`/api/v1/sessions/:id`、`/api/v1/sessions/:id/events`、`POST /api/v1/sessions/:id/messages`、`GET /api/v1/runs/:id`、`GET /api/v1/runs/:id/stream`（SSE，支持 `after_seq` / `Last-Event-ID`）、`POST /api/v1/runs/:id/cancel`。启动时自动跑数据库迁移、从 `tenants` 表加载租户（并每 30s 刷新）、创建 Kafka topics |
| `cmd/agent-worker/main.go` | Agent Runtime worker | 健康检查 `:8087/healthz`；启动 `concurrency` 个 Kafka 消费者；启动 Redis 取消信号监听；启动时清理超过 1h 的遗留沙箱容器；组装 LLM 网关、Tool 注册中心（含 memory/retrieval 工具）、Docker 沙箱、记忆存储；启动时从数据库 `mcp_servers` 表加载 `enabled=true` 的 MCP Server 并注册其工具，随后每 30s 轮询该表热更新（新增/修改/删除/禁用自动断开旧连接、注销旧工具并连接新配置，无需重启；单个失败仅记录并在下次轮询重试） |
| `cmd/retrieval/main.go` | 检索/推荐服务（默认 `:8088`） | `POST /api/v1/index`、`DELETE /api/v1/sources/:source`、`POST /api/v1/search`、`POST /api/v1/feedback`、`POST /api/v1/recommend`、`GET /healthz` |
| `cmd/evaluator/main.go` | 评测器 | `-mode agent`：JSONL 用例评测（contains/regex/tool_used/llm_judge），`-baseline` 做回归对比（有 regression 时非 0 退出）；`-mode retrieval`：Recall@k / NDCG@k / MRR |
| `cmd/agentctl/main.go` | 运维 CLI | `replay -run <id> [-fresh] [-model <m>]`（从 checkpoint 续跑或丢弃 checkpoint+旧事件重跑；`-fresh` 同时级联清理子运行的行/checkpoint/事件）；`cost [-since 24h]`（按 tenant/agent 聚合顶层 runs（排除子运行）、token、费用）；`tenant list/set/delete` 与 `mcp list/set/delete`（管理数据库中的租户与 MCP 配置） |

> 注意：当前网关和 worker 都以 blank import 方式注册 Agent（`_ "zvv/agents/coding"`、`_ "zvv/agents/explorer"`），新增 Agent 时需同步加入。
>
> 各可执行入口暴露的 HTTP 路由（gateway/worker 健康检查/retrieval）、运维 CLI 与评测器的完整说明见 `docs/http-api.md`。

### 3.2 `agents/` — Agent 实现（可扩展多个）

| 目录 | 说明 |
| --- | --- |
| `agents/coding/` | **Coding Agent**（注册名 `coding`）。每次 Run 创建会话级沙箱（`CreateSpec{SessionID}`，工作区按 session 持久化到 `WorkRoot/sessions/<sid>`），通过 `toolcall.WithEnv` 把沙箱句柄注入上下文，调用 `pkg/agent.Loop` 跑「读码→改码→验证→交付」闭环。 |
| `agents/coding/tools.go` | 内置 8 个工具：`list_files`、`read_file`、`write_file`、`edit_file`（精确字符串替换，要求唯一或 `replace_all`）、`search_files`（正则搜索）、`run_command`、`run_tests`（默认 `go test ./...`）、`git`。所有路径限制在 `/workspace` 内，返回统一 `exit_code/stdout/stderr` 格式并做截断。 |
| `agents/coding/subagent.go` | `spawn_agent` 工具（仅当 `Deps.Agents` 可解析子 Agent 时注册）：隔离上下文运行子 Agent，返回最终报告与 usage/cost 元数据（`agent.MetaUsageKey`/`agent.MetaCostKey`，由父 Loop 累加进父 run 计量与预算校验）。子运行 ID 确定性生成 `<parent>-sub-<step>-<tool_index>-<hash8(agent+prompt)>`（step/tool_index 由 Loop 写入 `ExecEnv.Extra`）；注入 `Deps.SubRuns` 时具备持久化生命周期：命中已完成子运行直接复用结果、命中子运行检查点则 `Resume` 断点续跑、运行结束写回终态与 usage/cost/steps；未注入时退化为单次进程内执行。最大嵌套深度 2（`env.Extra["depth"]` 控制），子 run 事件使用独立子 run id（`<parent>-sub-xxxx`）。 |
| `agents/coding/prompt.go` + `skills/coding/SKILL.md` | 系统提示词：基础角色/工作流 + 按可用工具动态追加（sub-agent / memory / retrieval 提示）+ 内嵌 Skill 内容（`//go:embed skills`，`pkg/skill.LoadFS` 解析 frontmatter）。 |
| `agents/coding/agent.go` | `New`：注册工具 + 条件注册 `spawn_agent` + 构建 Prompt。`Run`：创建/销毁沙箱、设置 `LoopConfig`（`AllowedTools`、`MaxContextTokens=120000`、`LLMSummarizer`、`EnablePromptCache`）、写入 `env.Extra{parent_emit, depth, model}`。 |
| `agents/explorer/agent.go` | **Explorer 子 Agent**（只读代码库探索）。复用 coding 工具注册，但仅暴露并强制允许 `list_files/read_file/search_files/git`（`LoopConfig.AllowedTools` 拦截未授权工具调用）；默认 `MaxSteps=12`。 |
| `optionalToolNames`（coding/agent.go） | 可选工具按注册表存在性动态暴露：`spawn_agent`、`remember`、`recall`、`search_knowledge`、`recommend_knowledge`、`feedback_knowledge`。 |

### 3.3 `pkg/` — 平台层

#### `pkg/agent/` — Agent 契约与通用 Loop
- `agent.go`：`Agent` 接口（`Name/Description/Run`）、`RunContext`（`Input/Emit/Checkpoint`）、`RunInput`（Tenant/Session/Run/Agent/Prompt/Model/History/Resume/Budget/Metadata/MaxContextTokens）、`Checkpoint`、`Budget`、`RunResult`、`Deps{LLM,Tools,Sandbox,Memory,Retrieval,Agents,SubRuns}`、工厂注册表（`Register/Build/Registered/NewResolver`）。
- `subrun.go`：子运行生命周期持久化的窄接口 `SubRunStore`（`GetSubRun/CreateSubRun/FinishSubRun/SaveCheckpoint/LoadCheckpoint`）、`SubRunRecord` 与 `ErrSubRunNotFound`；由 runtime 用 `session.Store` 适配注入，保持 `pkg/agent` 叶子契约不依赖 `pkg/session`。
- `state.go`：Run 状态机（`queued → planning → calling_model ↔ tool_call / verifying → completed|failed|cancelled`）与合法转移表。
- `event.go`：事件类型（`run.queued/started/completed/failed/cancelled`、`state.changed`、`text.delta`、`thinking.delta`、`tool.call.started/finished`、`llm.usage`、`approval.*`、`run.checkpoint`）与 payload 结构。
- `task.go`：Kafka 任务载荷 `Task` 与取消信号 `CancelSignal`。
- `loop.go`：**核心 Agent Loop**。流程：检查预算 → `calling_model` → `ChatStream`（转发 text/thinking delta，累计 usage/cost）→ 若含 `tool_use` 则进入 `tool_call` 顺序执行（校验 `AllowedTools`、发工具事件、回填 `tool_result`）→ 追加消息 → checkpoint → 循环；无工具调用则输出文本并 `completed`。执行工具前把当前 step 与工具序号写入 `ExecEnv.Extra`（`agent.ExtraStepKey`/`agent.ExtraToolIndexKey`），供 `spawn_agent` 生成确定性幂等标识。工具结果 `Metadata` 携带约定键 `agent.MetaUsageKey`（`llm.Usage`）与 `agent.MetaCostKey`（float64）时（如 `spawn_agent`），其用量/费用累加到父 run 的 `Usage/CostUSD`，因此子 Agent 开销计入父 run 的预算校验与终态计量（`Steps` 仍只统计父 run 自身模型调用）。支持 `Resume`（从 checkpoint 续跑）、取消（返回 `RunStatusCancelled`）、`BudgetExceededError`。**Checkpoint 只在安全边界保存**（初始用户消息后、工具结果追加后、完成时），避免拆散 tool_use/tool_result 配对。
- `context.go`：`CompactMessages`（超预算时先截断旧的 tool 结果/长文本，再从纯用户文本消息边界丢弃旧前缀；`Summarizer` 可对丢弃部分生成摘要）；`NewLLMSummarizer` 用 LLM 生成摘要；`EstimateTokens` 粗估。

#### `pkg/runtime/` — worker 侧编排
- `runtime.go`：消费任务 → 幂等检查（终态跳过）→ `AcquireLease` → 取消预检查 → 构建 Agent → 读取 checkpoint（存在则续跑；否则用历史 run 的 checkpoint 重建会话历史，截最近 60 条并对齐纯用户消息边界）→ 执行 `agent.Run`（带 `RunTimeout`、心跳续租、Redis 取消注册）→ 归类结果：
  - 成功 → `finishCompleted`：更新 run（output/usage/cost/steps）并落 `run.completed` 事件；
  - 用户取消 / 超时（`timeout`）/ 预算超限（`budget_exceeded`）/ Agent 错误（`agent_error`）→ 对应终态；
  - worker 自身关闭（父 ctx 取消）→ 不覆写状态，消息不提交、run 保持可恢复。
  - 事件持久化：`AppendEvents`（Postgres 单调 seq）→ Redis Pub/Sub（`zvv:events:<sessionID>`）→ Kafka `agent.events`；事件字段为空时由 runtime 填充（子 Agent 事件可携带自己的 run_id）。
  - 失败重试：租约/DB 等基础设施错误返回给消费者 → 携带 `attempt` 头重投（延迟 `attempt*2s`），超过 `MaxTaskAttempts(8)` 进入 DLQ。
  - 指标：`agent_runs`、`agent_run_duration_ms`；span `agent.run`。
- `audit.go`：`toolcall.AuditSink` 适配器，把工具审计写入 `tool_audit` 表。
- `subrun_store.go`：`agent.SubRunStore` 适配器（基于 `session.Store`）：子运行映射为 `runs` 表中 `parent_run_id` 非空的行，断点复用 `run_checkpoints`（`run_id = 子运行 ID`）；`runtime.New` 在 `deps.Store != nil` 时注入 `agent.Deps.SubRuns`。`loadSessionHistory` 汇总会话历史时跳过子运行（`ParentRunID != ""`）。

#### `pkg/llm/` — 统一 LLM 网关
- `types.go`：归一化 `Message/ContentBlock`（`text/thinking/tool_use/tool_result`）、`ToolSpec`、`Request`、`Response`、`Usage`、`StreamEvent`、`Role`、stop reason 常量。`Usage.InputTokens` 包含 cache read/write 的总输入 token；`CacheReadTokens` 单独用于成本计算。
- `provider.go`：`Provider` 接口（`Chat/ChatStream`）、`Gateway` 接口、`ModelRoute` 与 `CostUSD(u)`（`(input - cacheRead)*inPrice + output*outPrice + cacheRead*cacheReadPrice`）。
- `gateway_impl.go`：`NewGateway(GatewayConfig)`。模型解析规则：`Models` 别名（含 provider/upstream/单价/最大 token）或 `provider/upstream` 形式；`candidates()` 组装主模型 + `Fallbacks` 链。`Chat`：按候选依次尝试，内部按 `MaxRetries` 重试（仅可重试错误，指数退避 + jitter），provider 熔断器（5 次失败开 30s，半开探测），成功后回填 `Response.Model`（别名）与 `CostUSD`，记录 `llm.chat` span 与指标 `llm.tokens/llm.cost_usd/llm.request.duration_ms`。`ChatStream`：在返回首个 channel 前完成失败重试/fallback；包装 channel 计算成本并结束 `llm.chat_stream` span。
- `anthropic.go`：Anthropic Messages API 适配（`/v1/messages`，`x-api-key` + `anthropic-version: 2023-06-01`）。system 独立字段；连续同角色合并；`tool_use/tool_result/thinking` 映射；`EnablePromptCache` 时给 system 块与最后一个 tool 加 `cache_control: ephemeral`；SSE 事件全量解析（message_start / content_block_start/delta/stop 含 input_json_delta / message_delta / message_stop / error），增量拼装 tool input 与最终 Response；usage 合并 cache token。
- `openai.go`：OpenAI Chat Completions 适配，兼容 DeepSeek / Qwen（DashScope compatible-mode）/ Kimi（Moonshot）/ Gemini（OpenAI 兼容端点）等供应商（非官方 OpenAI 用 `max_tokens`，`api.openai.com` 用 `max_completion_tokens`）。消息转换：system 前插；assistant 的 `tool_use` → `tool_calls`；user/tool 的 `tool_result` → 独立 `role:tool` 消息（错误加 `[ERROR] ` 前缀）；tools → `function` 定义。响应/流式解析 `choices[].message/delta`、`tool_calls`（按 index 聚合）、DeepSeek/Qwen `reasoning_content` → thinking block、`finish_reason` 映射；usage 取 `prompt_tokens_details.cached_tokens` 或 `prompt_cache_hit_tokens`。流式请求发送 `stream_options.include_usage=true`。
- `sse.go`：`readSSE` 通用 SSE 读取器、`APIError`（按状态码判断 `Retryable`）、`isRetryable`、`parseToolInput`（非法 JSON 包装为 `{"_raw": ...}`）。
- `provider_test.go`：用 httptest 模拟三家协议，覆盖非流式/流式/重试/fallback/路由解析/成本计算。

#### `pkg/toolcall/` — Function Calling / Tool 框架
- `types.go`：`Tool{Name,Description,InputSchema,Risk,Timeout,Source,Handler}`、`Call`、`Result`、`ApprovalRequest/Approver`、`Registry` 接口；风险级别 `safe/confirm/dangerous`，来源 `builtin/mcp/skill`。
- `manager.go`：`Manager` 实现 `Registry`。`Register` 校验名称/Handler/JSON Schema 并设默认值（超时 30s、风险 safe、输出 64KB 截断）；`Execute`：查表 → Schema 校验 → 非 safe 需 Approver（未配置则拒绝）→ goroutine 执行 + panic 恢复 + 超时控制 → 输出截断 → 审计（`AuditSink`）→ 指标 `tool_calls` 与 span `tool.execute`。模型侧错误（未知工具、参数非法、拒绝、超时、panic）以 `Result{IsError:true}` 返回。
- `schema.go`：轻量 JSON Schema 校验器（type/enum/required/properties/additionalProperties/items/min/max/pattern 等）。
- `env.go`：`ExecEnv`（Tenant/Session/Run/Agent、Sandbox+SandboxID+WorkDir、Memory、Retrieval、Extra map），通过 `WithEnv(ctx, env)` / `EnvFrom(ctx)` 在工具 Handler 中获取运行时上下文。
- `approver.go`：`PolicyApprover{AllowConfirm, AllowDangerous}`，worker 依据 `worker.auto_approve` 配置。
- `mcp.go`：`MCPClient` 基于官方 MCP Go SDK（`github.com/modelcontextprotocol/go-sdk/mcp`）：`NewMCPClient(ctx, mcp.Transport, prefix)` 调 `mcp.NewClient(...).Connect(ctx, t, nil)` 建立 `*mcp.ClientSession`；transport 由调用方构造（`*mcp.CommandTransport` stdio / `*mcp.StreamableClientTransport` / `*mcp.SSEClientTransport`）；`RegisterTools(ctx, reg, allowed)` 通过 `ListTools`（处理 `NextCursor` 分页）列出远端工具，按 `prefix_<name>` 注册为 `SourceMCP` 工具（`Annotations.ReadOnlyHint=true` → safe，否则 confirm；`InputSchema` 由 `any` 转成 `json.RawMessage`）；Handler 转调 `session.CallTool` 并把 `*mcp.TextContent` 等结果拼接（无 Content 时回退 `StructuredContent`）。`Close()` 关闭会话。

#### `pkg/sandbox/` — 沙箱
- `sandbox.go`：`Sandbox` 接口（`Create/Exec/ExecStream/WriteFile/ReadFile/Destroy/Health`）、`CreateSpec{Image,WorkDir,SessionID,Env,Quotas}`、`Instance{ID,Name,WorkDir,HostDir,CreatedAt}`、`ExecResult`、`StreamChunk`。
- `docker.go`：`DockerSandbox`（Docker CLI 驱动）。容器参数：`--memory/--cpus/--pids-limit`、`--security-opt no-new-privileges`、`--cap-drop ALL`、`--user 65534:65534`、`network none`（可配）、挂载工作区；默认镜像 `zvv-sandbox-go:1.27`（`deploy/sandbox/Dockerfile` 基于 `golang:1.27-alpine` + git）。工作区：有 `SessionID` → `<WorkRoot>/sessions/<sid>`（Destroy 后保留，支持多轮续作）；否则 `<WorkRoot>/instances/<id>`（Destroy 时清理）。`WriteFile/ReadFile` 通过 `docker exec` stdin/stdout 实现并校验绝对路径且禁止 `..`；`CleanupStale(ctx, maxAge)` 清理遗留 `zvv.sandbox=true` 容器。限制：容器内磁盘配额未强制、超时依赖命令 ctx（内部进程可能残留）。

#### `pkg/session/` — 会话/事件/租约持久化
- `store.go`：`Store` 接口与模型：`Session`、`Run`（`ParentRunID` 非空表示子运行）、`ToolAudit`。
- `postgres.go`：`PostgresStore`（pgxpool）。方法覆盖：会话 CRUD、Run CRUD、`AppendEvents`（事务内 `pg_advisory_xact_lock(hashtext(session_id))` 分配单调 seq 并返回填充后的事件）、`ListEvents(afterSeq, limit)`、`NextSeq`、checkpoint 保存/加载/删除、`DeleteEventsByRun`、`TenantUsageSince`（当日 token 配额聚合，仅统计顶层运行，排除 `parent_run_id != ''` 的子运行以免双计）、工具审计、`AcquireLease/RenewLease/ReleaseLease`（`task_leases`，过期或同 owner 可抢占）。`NewPostgresStore` 会自动 Ping 并执行迁移。
- `migrate.go`：读取 `migrations` 包的嵌入式 SQL，按文件名排序执行，记录 `schema_migrations`。

#### `pkg/memory/` — 记忆
- `memory.go`：`Store` 接口（`Add/Search/Delete`）、`Entry{ID,TenantID,Scope,Kind,Content,Metadata,Score,CreatedAt}`。
- `embedder.go`：`Embedder` 接口；`HashEmbedder`（本地确定性哈希向量，默认维度 1536，无需外部服务）；`OpenAIEmbedder`（`/embeddings`，支持 `dimensions`）。`NewEmbedder` 按配置选择（`openai` 且有 key 才走 OpenAI，否则 Hash）。
- `postgres.go`：`PostgresStore`，`memories` 表 `embedding vector(1536)` + HNSW 余弦索引；`Search` 空 query 按时间倒序列出，否则按 `1 - (embedding <=> $q)` 排序。
- 约定 scope：会话记忆 `session:<sessionID>`；长期记忆 `agent:<agentName>`。

#### `pkg/retrieval/` — 检索/推荐
- `retrieval.go`：常量与类型：`Document{ID,Title,Source,Content,Metadata,Score}`、`SearchRequest/Response{QueryID,Results}`、`RecommendRequest`、`Feedback`、动作 `accept/click/reject`、`Client` 接口（`Search/Index/DeleteSource/Feedback/Recommend`）。
- `chunk.go`：`ChunkText`（rune 级切块，默认 800 字/100 重叠）、`queryTokens`（小写分词，最多 6 个）、`keywordScore`。
- `store.go`：`Store` 核心实现：
  - `Index`：upsert 文档 → 删除旧 chunk → 切块 → 批量嵌入 → 写 `retrieval_chunks`（事务）。
  - `Search`：写入 `retrieval_queries` 生成 `query_id`；vector 召回（pgvector 余弦，`top_k*4`）+ keyword 召回（`ILIKE` OR 条件，Go 端计分）；按 mode 计算基础分（hybrid = `0.7*vec + 0.3*kw`）；**rerank**：混入反馈质量分 `q = 0.5 + 0.5*tanh(net/3)`（net：accept=+1、click=+0.5、reject=-1），`(1-w)*base + w*q`（`w=RerankWeight`，默认 0.15）；按 doc 去重取最优、过滤 metadata、排序截断 topK。
  - `Feedback`：写 `retrieval_feedback`。
  - `Recommend`：有 query → 用 query 向量召回；无 query 且有 tenant → 用该 tenant 近期 accept/click 文档的平均向量做个性化召回；冷启动回退按反馈热度 + 更新时间排序。
- `httpserver.go`：gin HTTP Handler（`/healthz`、`/api/v1/{index,sources/:source,search,feedback,recommend}`）。
- `client.go`：`HTTPClient`（worker / evaluator 远程调用）；`local_client.go`：`LocalClient`（把进程内 `Store` 适配为 `Client`，evaluator 无服务时用）。

#### `pkg/agenttools/` — 面向 Agent 的通用工具箱
- `memory_tools.go`：`RegisterMemoryTools` 注册 `remember`（`kind`：note/fact/preference/summary；`long_term` 决定 scope）与 `recall`（同时查 session 与 agent scope 并按 score 合并）。
- `retrieval_tools.go`：`RegisterRetrievalTools` 注册 `search_knowledge`（返回 `query_id` + 结果 + 使用提示）、`recommend_knowledge`、`feedback_knowledge`（写回采纳信号）。注册均幂等（已存在则跳过）。
- `mcp.go`：`ConnectMCPServers(ctx, reg, specs, logger)` 按 `MCPServerSpec` 构造 transport（`stdio` → `exec.Command` + `*mcp.CommandTransport`；`streamable_http`/`http` → `*mcp.StreamableClientTransport`；`sse` → `*mcp.SSEClientTransport`），调用 `toolcall.NewMCPClient` + `RegisterTools`（支持 `AllowedTools` 过滤，前缀默认取 `prefix` 或清理后的 `name`）；单个 server 失败收集为 error 列表，不阻断其余 server。
- `mcp_reload.go`：`MCPReloader` 负责 MCP 连接热更新：`Apply` 对目标配置集合做差量（配置指纹 `specKey` 规范化传输方式/排序 AllowedTools），断开删除或变更的旧连接（`MCPClient.UnregisterTools` 注销工具 + `Close` 关闭会话）并连接新增/变更的服务；`StartRefresher(ctx, interval, load)` 每 30s 轮询一次，失败的服务不入活跃表、下次重试；`Close` 在 worker 退出时清理全部连接。

#### `pkg/gateway/` — 北向网关实现
- `server.go`：`Server` 组装、gin 路由与中间件（Recovery、`otelgin`、request-id、auth、rate limit）。
- `middleware.go`：API Key（`Authorization: Bearer <key>` 或 `X-API-Key`）映射到数据库 `tenants` 表中的租户（网关启动时 `ReloadTenants` 加载，之后每 30s 定时刷新；按 `api_key` 建内存映射，`enabled=false` 的不生效）；全局 RPS 令牌桶 + 租户 RPM（Redis 固定窗口，失败开）。
- `handlers.go`：会话/消息/运行/取消/事件/健康检查。`POST messages`：配额检查（`daily_tokens`）→ 创建 `runs(status=queued)` → 写 `run.queued` 事件（落库 + Redis 发布）→ 发布 `agent.Task` 到 Kafka；失败则标记 run failed。取消：写 Redis 取消键 + 发布 `zvv:cancel`。
- `sse.go`：`GET /runs/:id/stream`：先订阅 Redis 频道再回放 DB 历史（按 `after_seq` / `Last-Event-ID` 去重），过滤本 run 事件，SSE 格式 `id: seq / event: type / data: eventJSON`，15s keepalive，终态事件结束连接。

#### `pkg/queue/` — 消息队列
- `queue.go`：`Message`、`Producer/Consumer/Bus` 接口、`Handler`。
- `kafka.go`：`KafkaBus`（kafka-go）：按消息自带 Topic 发布（`AllowAutoTopicCreation=false`）、`Subscribe` 手动 `CommitMessages`（Handler 返回错误仅记日志，重试策略由 runtime 负责）、`EnsureTopics` 幂等创建主题（任务 12 分区、事件 6、DLQ 3）。

#### `pkg/platform/` — 基础设施封装
- `obs/obs.go`：`Init(Config)` 初始化 OTLP gRPC 的 Tracer/Meter/Logger Provider（关闭时返回空实现，全局默认为 noop），`Shutdown`；`NewLogger(service, env)` 返回 JSON `slog.Logger`（`LOG_LEVEL` 控制级别）。
- `notify/notify.go`：Redis 事件频道 `zvv:events:<sessionID>`（`PublishEvent/SubscribeEvents`）；取消键 `zvv:cancel:<runID>` 与广播频道 `zvv:cancel`。
- `ratelimit/ratelimit.go`：全局令牌桶（`x/time/rate`）+ 租户每分钟固定窗口（Redis `INCR`+`EXPIRE`）。

#### `pkg/skill/` — Skill 加载
- `skill.go`：解析带 YAML frontmatter 的 `SKILL.md`（`name` 必填、`description`、`tools`、正文作为 Prompt），`LoadFS` 扫描目录树，`Render` 拼接为 Prompt 片段。

#### `pkg/eval/` — 评测
- `runner.go`：`Case{ID,Agent,Prompt,Model,Grader,Metadata}`、`CaseResult`、`Report`、`Runner.RunCases`（逐 case 构建 Agent、收集事件、评分、统计 tokens/cost/耗时）、`LoadCases`（JSONL，支持注释/空行，自动补 ID）、`Compare`（与基线报告对比 regressions/improvements）。
- `grader.go`：`GraderSpec` 与内置 Grader：`contains`、`regex`、`tool_used`、`llm_judge`（要求模型返回 JSON `{"pass":bool,"reason":...}`，带宽松解析兜底）。
- `metrics.go`：`RecallAtK`、`PrecisionAtK`、`ReciprocalRank`、`NDCGAtK`（二值相关性）。

#### `pkg/config/` — 配置
- `config.go`：全部配置结构体与默认值；`Load()`：读取 `ZVV_CONFIG` 或 `./config.yaml`（若存在），对原文做 `os.ExpandEnv` 后 YAML 反序列化到默认值之上，再应用环境变量覆盖（`ZVV_ENV`、`ZVV_POSTGRES_DSN`、`ZVV_REDIS_ADDR`、`ZVV_KAFKA_BROKERS`、`ZVV_GATEWAY_ADDR`、`ZVV_WORKER_CONCURRENCY`、`ZVV_RETRIEVAL_URL`、`ZVV_RETRIEVAL_ADDR`、`ZVV_OBSERVABILITY_ENABLED`、`OTEL_EXPORTER_OTLP_ENDPOINT` 等）。`Duration` 支持 `30s` 或纯秒数字。**注意**：租户（`gateway.tenants`）与 MCP 服务（`mcp.servers`）已不再从配置文件读取，改由数据库表 `tenants` / `mcp_servers` 配置（`migrations/0004_tenant_mcp_config.sql` 建表，`session.ConfigStore` 方法读写，`agentctl tenant/mcp` 管理）。
- `llm.go`：`LLMConfig.ToLLM()` 转为 `llm.GatewayConfig`，并对 YAML 中只覆盖了 URL/key 的 provider 自动推断 `type` 与默认 `base_url`：`anthropic`→anthropic；`openai`/`deepseek`/`qwen`/`kimi`/`moonshot`/`gemini`→openai（OpenAI 兼容协议）。`Default()` 内置 6 家 provider（anthropic/openai/deepseek/qwen/kimi/gemini），密钥分别取 `ANTHROPIC_API_KEY`/`OPENAI_API_KEY`/`DEEPSEEK_API_KEY`/`DASHSCOPE_API_KEY`（或 `QWEN_API_KEY`）/`MOONSHOT_API_KEY`（或 `KIMI_API_KEY`）/`GEMINI_API_KEY`（或 `GOOGLE_API_KEY`）；默认模型含 `deepseek-flash`（默认模型）/`deepseek-v4-pro`、`qwen-max/qwen-plus/qwen-turbo`、`kimi-k2-turbo-preview/moonshot-v1-8k`、`gemini-2.5-pro/gemini-2.5-flash` 及各默认 fallback 链（单价为示例价，按需在配置覆盖）。
  - **注意**：YAML 中 provider 条目属于 map value 结构体，覆盖时会整体替换默认值（所以 configmap 中写全了 type/base_url/api_key）。

### 3.4 其他目录

| 路径 | 说明 |
| --- | --- |
| `migrations/` | 嵌入式 SQL 迁移（`embed.go`）：`0001_init.sql`（sessions/runs/session_events/run_checkpoints/tool_audit/task_leases）、`0002_memory.sql`（vector 扩展 + memories）、`0003_retrieval.sql`（docs/chunks/queries/feedback）、`0004_tenant_mcp_config.sql`（tenants/mcp_servers 配置表，并幂等插入默认 dev/dev-key 租户）、`0005_sub_run_lifecycle.sql`（runs.parent_run_id 列 + 索引，标记子运行）。每次启动 `session.NewPostgresStore` 自动应用未执行迁移 |
| `deploy/Dockerfile` | 多阶段构建 gateway / agent-worker / retrieval / agentctl 到同一镜像（`zvv:latest`） |
| `deploy/sandbox/Dockerfile` | 沙箱镜像 `zvv-sandbox-go:1.27`（golang:1.27-alpine + git + ca-certificates） |
| `deploy/k8s/` | namespace、configmap（内嵌 config.yaml，使用 `${ENV}` 占位）、secret.example、gateway/worker/retrieval Deployment+Service、HPA、PDB、NetworkPolicy、kustomization。worker 通过 hostPath 挂载 `/var/run/docker.sock` 与 `/var/lib/zvv/sandbox` 使用本地 Docker 沙箱 |
| `evals/` | 示例评测数据集：`coding_cases.jsonl`、`retrieval_cases.jsonl` |
| `docs/` | `architecture.md`（本文件）、`http-api.md`（所有 HTTP 路由、运维 CLI、评测器与检索服务说明）、`flows.md`（服务端启动与请求执行流程图）、`sla.md`（SLA 与可靠性机制）、`runbook.md`（故障预案/回放/回滚）、`observability.md`（span 规范、指标、成本计量、评测用法） |
| `config.example.yaml` | 完整配置示例（含 LLM 各家 provider、embedding、retrieval、sandbox、observability；租户与 MCP 配置在数据库表中，不在该文件） |

## 4. 关键流程

### 4.1 一次任务（Run）的生命周期

1. 客户端 `POST /api/v1/sessions/:id/messages` → gateway 校验租户/配额，写 `runs(queued)`，追加 `run.queued` 事件（DB + Redis），发布 Kafka 消息（`agent.tasks`，key=sessionID，value=`agent.Task`）。
2. worker 消费：幂等检查 → `AcquireLease(runID, workerID, ttl)` → 置 `running` → 发 `run.started` → 加载 checkpoint / 会话历史 → 调 `agent.Run`。
3. Agent Loop 每次模型调用经 `pkg/llm` 网关流式返回；文本/思考增量、工具调用开始/结束、每次 `llm.usage` 都以事件写入 `session_events`（seq 单调）并推 Redis；每个安全边界保存 checkpoint。
4. 结束时 runtime 写终态事件（`run.completed/failed/cancelled`）并 `UpdateRun`；释放租约。
5. 客户端 `GET /api/v1/runs/:id/stream` 先回放 DB 事件，再订阅 Redis 实时事件；断线可用 `after_seq` / `Last-Event-ID` 续传。

### 4.2 失败恢复

- **worker 崩溃**：Kafka 消息未提交 → 重平衡后重投；租约过期后 `AcquireLease` 可被其他 worker 抢占；从最近 checkpoint 续跑（重放最后一个安全边界之后的工作）。
- **基础设施错误**（DB/Kafka 等）：runtime 返回错误 → 消费者按 `attempt` 头延迟重投 → 超限进 `agent.tasks.dlq`。
- **用户取消**：Redis `zvv:cancel:<runID>` + 频道通知 → worker 取消 `runCtx` → Loop 返回 cancelled → 落 `run.cancelled`。
- **人工回放**：`agentctl replay -run <id>`（复用 checkpoint）或 `-fresh`（清 checkpoint 与旧事件从头跑）。

### 4.3 检索/推荐闭环

`search_knowledge`（返回 `query_id` + 结果）→ Agent 使用结果并调用 `feedback_knowledge`（accept/click/reject）→ `retrieval_feedback` 累计净分 → 后续 `Search/Recommend` 的重排阶段混入质量分；无 query 时用租户历史采纳文档的平均向量做个性化召回。

### 4.4 模型选择与 fallback

**每次调用独立选择，无跨调用粘性**：Agent Loop 的每一轮（含工具调用后的下一轮）都会重新走一次网关的完整选择/回退流程；某一步回退到备用模型后，下一步仍会先尝试请求指定的主模型。

1. **模型名传递**：`POST /api/v1/sessions/:id/messages` 的 `model`（可为空）→ `agent.Task.Model` → `RunInput.Model` → `agents/*` 的 `LoopConfig.Model` → `llm.Request.Model`。gateway 不做模型存在性校验；子 Agent 继承同一模型名；上下文摘要器 `LLMSummarizer` 使用同一模型。
2. **解析路由（`resolve`）**：
   - `Model == ""` → 取 `config.llm.default_model`（`NewGateway` 中若未配置则取 `Models` 字典序最小者）；
   - 优先按别名精确查 `Models` 表（如 `qwen-plus`）；
   - 未命中时解析 `<provider>/<upstream>`（如 `qwen/qwen-plus`）：provider 必须已配置；若 upstream 也是别名且属于同一 provider 则复用其定价/上限，否则为临时路由（零定价）；
   - 未知模型/供应商直接返回错误（`no model available`，run 以 `agent_error` 失败）；`MaxTokens<=0` 默认 8192。
3. **候选链（`candidates`）**：`[主路由] + Fallbacks[主路由别名]`，去重并跳过无法解析的备用项（记 Warn）；只展开一层，不递归备用项的 fallback；顺序即尝试顺序。
4. **路由内重试（仅 Chat 非流式，`chatWithRetry`）**：每路由最多 `max_retries + 1` 次尝试，每次独立应用 `llm.timeout`；仅对可重试错误重试（HTTP 408/409/429/5xx 与网络错误；4xx 参数错误、`context.Canceled` 不重试）；间隔指数退避 200ms 起、上限 5s，另加 0~100ms 抖动。
5. **熔断（按 provider）**：连续 5 次可重试失败后熔断 30s，期间该供应商的路由被跳过（直接换下一个候选）；冷却结束后半开，放行一次试探，失败立即重新熔断，成功则清零恢复。
6. **回退（fallback）**：当前候选在重试后仍失败 → 记录最后一次错误 → 尝试下一个候选；`ctx` 已取消/超时则立即终止不再回退；全部失败返回最后一次错误。
7. **流式（`ChatStream`）**：只对“建立流”阶段失败做候选切换，不做路由内重试；一旦返回事件 channel，后续错误以 `StreamError` 事件透传，**不再重试或 fallback**。
8. **结果与计费**：成功后响应 `Response.Model` 改写为实际命中路由的模型别名（发生 fallback 时是备用模型别名，可通过 `llm.usage` 事件观察到），`Response.CostUSD` 按命中路由单价计算（输入 token 中缓存命中部分按 `CacheReadCostPerMTok` 计），并写入 `llm.chat`/`llm.chat_stream` span 与 `llm.tokens`/`llm.cost_usd`/`llm.request.duration_ms` 指标。

#### 4.5 子运行（`spawn_agent`）生命周期与断点续跑

1. `spawn_agent` 被调用时，用 `parent_run_id` + Loop 注入的 `step`/`tool_index` + `hash8(agent+prompt)` 生成确定性子运行 ID；同一委派重放（同一位置、同一任务）会命中同一条子运行记录。
2. 注入 `Deps.SubRuns`（worker 场景，由 runtime 适配 `session.Store`）时：先查子运行记录——`completed` 直接复用缓存的报告与 usage（不重复调 LLM）；非完成但有 checkpoint 则把 checkpoint 作为 `Resume` 传入子 run 续跑；无记录则创建 `runs(status=running, parent_run_id=<父>)` 行并从头执行。子 run 每个安全边界经 `subRC.Checkpoint` 保存到 `run_checkpoints`。
3. 子 run 结束写回 `runs` 子行（completed/failed/cancelled + output/usage/cost/steps），并把 usage/cost 经工具 `Result.Metadata` 回报父 Loop，累加进父 run 计量与预算校验。
4. 子运行不占独立租约与 Kafka 消息：它同步运行在父 run 的 goroutine 中，由父 run 的 `task_leases` 保证单写者，取消/超时经父 `ctx` 与 5 分钟工具超时传播。
5. 聚合与历史排除子运行：`TenantUsageSince`、`agentctl cost` 只统计 `parent_run_id=''` 的顶层运行（子用量已并入父 run）；`loadSessionHistory` 跳过子运行；`agentctl replay -fresh` 级联清理以 `<parent>-sub-` 为前缀的子运行行/checkpoint/事件，避免重跑命中旧结果。

# 5. 构建、测试与运行命令

本地依赖：Postgres（含 pgvector 扩展，默认 `postgres://postgres:123456@localhost:5432/postgres?sslmode=disable`）、Redis（`localhost:6379`）、Kafka（`localhost:9092`，KRaft）、Docker（沙箱）。

### 5.1 构建与静态检查

```bash
# 构建（单独构建可用 go build -o bin/gateway ./cmd/gateway）
go build ./...

# 静态检查（项目无额外 lint 配置，使用 go vet + gofmt）
go vet ./...
gofmt -l ./pkg ./agents ./cmd          # 输出为空表示格式正确

# 应用镜像（包含 gateway / agent-worker / retrieval / agentctl 全部二进制）
docker build -t zvv:latest -f deploy/Dockerfile .

# 沙箱镜像（worker 沙箱与 sandbox/coding 集成测试需要）
docker build -t zvv-sandbox-go:1.27 -f deploy/sandbox/Dockerfile deploy/sandbox
```

### 5.2 测试

```bash
# 新代码全量测试（集成测试在依赖不可用时大多自动 t.Skip）
go test ./pkg/... ./agents/...

# 纯单元测试（无外部依赖，可随时运行）
go test ./pkg/agent/ ./pkg/llm/ ./pkg/toolcall/ ./pkg/skill/ ./pkg/eval/ ./pkg/agenttools/

# 需要本地 Postgres + pgvector 的集成测试
go test ./pkg/memory/ ./pkg/retrieval/

# 需要本地 Docker + 沙箱镜像 zvv-sandbox-go:1.27 的集成测试
go test ./pkg/sandbox/ ./agents/coding/
```

测试依赖说明：

- `pkg/memory`、`pkg/retrieval` 的集成测试在 Postgres 不可连接时 `t.Skip`；`pkg/sandbox`、`agents/coding` 在 Docker 不可用时 `t.Skip`。
- **沙箱镜像必须事先构建**：`zvv-sandbox-go:1.27` 不存在时，`pkg/sandbox`、`agents/coding` 会尝试从远程拉取同名镜像并失败（不是 skip），请先执行 5.1 的沙箱镜像构建命令。
- 测试不得依赖真实 LLM API key（使用 httptest / 脚本化网关，见 `pkg/llm/provider_test.go`、`agents/coding/agent_test.go`）。

### 5.3 本地运行

```bash
cp config.example.yaml config.yaml    # 或 export ZVV_CONFIG=/path/to/config.yaml
export ANTHROPIC_API_KEY=... OPENAI_API_KEY=... DEEPSEEK_API_KEY=...

# 分别启动（Postgres/Redis/Kafka 需先就绪）
go run ./cmd/retrieval                # :8088 检索/推荐服务
go run ./cmd/gateway                  # :8081 统一网关
go run ./cmd/agent-worker             # 健康检查 :8087/healthz

# 调用网关冒烟（迁移内置默认租户 api key: dev-key）
curl -H "Authorization: Bearer dev-key" http://localhost:8081/api/v1/agents
curl -X POST -H "Authorization: Bearer dev-key" -H "Content-Type: application/json" \
  -d '{"agent":"coding","title":"demo"}' http://localhost:8081/api/v1/sessions
```

### 5.4 评测、运维与 k8s

```bash
# 评测（agent 模式带 -baseline 时出现 regression 会以非 0 退出）
go run ./cmd/evaluator -mode agent -cases evals/coding_cases.jsonl -report eval-report.json [-baseline baseline-report.json]
go run ./cmd/evaluator -mode retrieval -cases evals/retrieval_cases.jsonl -k 5 -report retrieval-report.json

# 运维
go run ./cmd/agentctl cost -since 24h
go run ./cmd/agentctl replay -run <run_id> [-fresh] [-model deepseek-flash]

# k8s 部署
kubectl apply -f deploy/k8s/secret.example.yaml   # 先填写密钥
kubectl apply -k deploy/k8s
```

## 6. 扩展指南（开发约定）

- **新增 Agent**
  1. 新建 `agents/<name>/agent.go`，在 `init()` 中 `agent.Register(Name, New)`；实现 `Name/Description/Run`。
  2. 在 `Run` 中创建/销毁会话沙箱（`CreateSpec{SessionID}`），用 `toolcall.WithEnv` 注入 `ExecEnv`，再调用 `agent.NewLoop(deps.LLM, deps.Tools, logger).Run(ctx, rc, LoopConfig{...})`。
  3. 用 `LoopConfig.AllowedTools` 限定可执行工具（工具同时只暴露需要的 `Tools` specs），用 `env.Extra` 传递 `parent_emit/depth/model`。
  4. 在 `cmd/gateway/main.go`、`cmd/agent-worker/main.go`、`cmd/evaluator/main.go` 中 blank import 该包。如需客户端可见，确保 `agent.Registered()` 能列出。
- **新增 Tool**
  - 在工具所属包（或 `pkg/agenttools/`）构造 `toolcall.Tool`：`InputSchema` 为 JSON Schema 字符串（支持 type/properties/required/enum/items/additionalProperties/最小最大长度/数值范围/pattern）；`Handler` 内用 `toolcall.EnvFrom(ctx)` 取 `ExecEnv`（沙箱/记忆/检索）；返回 `(*Result, error)`，面向模型的失败用 `Result{IsError:true}`。
  - 注册函数写成幂等（`if _, exists := reg.Get(name); exists { return }`），在 `cmd/agent-worker/main.go` 中调用注册；如希望 Coding Agent 可见，将工具名加入 `agents/coding/agent.go` 的 `optionalToolNames` 并在 prompt 中说明。
  - 若涉及高危操作：设置 `Risk: RiskConfirm/RiskDangerous`（需 Approver），或保持 `RiskSafe` 并确保运行在沙箱内。
- **新增 LLM Provider**
  - 实现 `llm.Provider`（`Name/Chat/ChatStream`），复用 `pkg/llm/sse.go` 的 `readSSE` 与 `APIError`，统一填充 `Usage` 与 `StopReason`；流式必须发送 `StreamMessageEnd{Response, Usage}`。
  - 在 `llm.NewGateway` 的 `switch pc.Type` 中注册类型；在 `config.Default().LLM.Providers` / `Models` 增加配置；如需自动推断，在 `pkg/config/llm.go` 补充。
- **新增数据库迁移**：在 `migrations/` 新增 `000N_<name>.sql`（不要修改已应用的文件）；启动任一使用 `session.NewPostgresStore` 的服务会自动应用。
- **新增 Redis/事件相关行为**：使用 `pkg/platform/notify` 的约定（事件频道 `zvv:events:<sessionID>`、取消频道/键），避免散落硬编码 key。
- **评测用例**：向 `evals/*.jsonl` 追加一行一个 JSON（`id/agent/prompt/grader/...`）；grader 支持 `contains/regex/tool_used/llm_judge`。

## 7. 已知限制与注意事项

- 本机未默认配置 LLM API key；无 key 时 evaluator/worker 的真实 LLM 调用会失败，可用 httptest/脚本化网关测试（见 `pkg/llm/provider_test.go`、`agents/coding/agent_test.go`）。
- `embedding.provider` 默认 `hash`（本地确定性向量），生产可切 `openai`（维度需保持 1536，与 pgvector 列定义一致）。
- 沙箱当前只有 Docker 驱动；k8s 部署依赖节点 Docker（挂载 `docker.sock`）与会话工作区 hostPath，生产建议迁移到 Kubernetes Job + gVisor，并补充磁盘配额。
- MCP 目前只做 **Client 方向**（worker 按数据库 `mcp_servers` 表中的启用记录接入外部 MCP Server 并把工具并入注册中心；配置每 30s 热更新，无需重启 worker），本项目自身尚未以 MCP Server 形式对外暴露工具。MCP 工具默认 `RiskConfirm`（仅 `annotations.ReadOnlyHint=true` 时 Safe），需要配置 `worker.auto_approve: true` 或自定义 Approver 才能自动执行。
- 会话工作区持久化依赖节点本地磁盘（跨节点不可见）；同一 session 的续跑最好粘性调度或改用对象存储/共享卷。
- `ensureTopics` 以任务 topic 12 分区创建；worker 总消费者数（副本 × `worker.concurrency`）超过分区数时多余消费者空闲。
- 子运行仍同步执行在父 run 内（受父 `RunTimeout` 与 `spawn_agent` 5 分钟工具超时约束），不支持并行子 Agent 或超出父 run 存活时间的子任务；子运行行会出现在会话 runs 列表与 `GET /api/v1/runs/:id`（带 `parent_run_id`），但配额与成本聚合排除子运行。子 run 的事件仍以子 run id 落库，父 run 的 SSE 流不推送子事件（可经会话事件接口查询）。
- 事件会同时写 Postgres、Redis Pub/Sub 与 Kafka `agent.events`（best-effort），高频 `text.delta` 也会落库，量大时可考虑批量化或仅持久化里程碑事件。
- 工具注册中心不允许同名重复注册；Coding Agent 通过「已存在则跳过」实现幂等注册，避免多 task 并发 build 时冲突。

## 8. 相关文档

- `docs/http-api.md`：所有 HTTP 路由（gateway `:8081`、worker `:8087/healthz`、retrieval `:8088`）、`agentctl`（replay/cost）、`evaluator`（agent/retrieval 模式）的请求/响应、参数与行为说明
- `docs/flows.md`：服务端启动（gateway/agent-worker/retrieval）与客户端请求执行（入队/Agent Loop/SSE/取消/失败恢复）的 Mermaid 流程图
- `docs/observability.md`：Tracing span 层级、Metrics 列表、成本/token 计量、评测与检索反馈闭环
- `docs/sla.md`：可用性目标、SLA 定义、可靠性机制、告警阈值
- `docs/runbook.md`：故障预案（模型方故障、Kafka 积压、沙箱泄漏、DB/Redis 故障、回放/回滚）
- `config.example.yaml`：所有配置项示例
