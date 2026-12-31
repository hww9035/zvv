# ZVV 服务端启动与请求执行流程图

本文档用 Mermaid 图描述两类流程：

1. 服务端启动（gateway、agent-worker，附 retrieval）；
2. 客户端请求执行（创建消息 → 入队 → worker 执行 Agent Loop → SSE 流式回传 → 取消/失败重试）。

> Mermaid 图可在 GitHub、VS Code（Markdown Preview Mermaid Support）或任意 Mermaid 在线渲染器中查看。
> 可视化（可缩放/拖拽）离线版：[`docs/flows.html`](flows.html)。

## 1. 服务端启动流程

### 1.1 gateway（`cmd/gateway/main.go`）

```mermaid
flowchart TD
    A["main 启动"] --> B["config.Load<br/>ZVV_CONFIG / ./config.yaml + os.ExpandEnv + 环境变量覆盖"]
    B -->|"失败"| X1["log + os.Exit 1"]
    B --> C["obs.NewLogger<br/>JSON slog"]
    C --> D["signal.NotifyContext<br/>监听 SIGINT/SIGTERM"]
    D --> E["obs.Init<br/>OTLP gRPC Tracer/Meter/Logger"]
    E -->|"失败"| X1
    E --> F["session.NewPostgresStore<br/>Ping + 自动执行 migrations/*.sql"]
    F -->|"失败"| X1
    F --> G["redis.NewClient + Ping"]
    G -->|"失败"| X1
    G --> H["queue.NewKafkaBus"]
    H --> I["bus.EnsureTopics<br/>task=12 分区 / event=6 / dlq=3，幂等创建"]
    I -->|"失败"| X1
    I --> J["gateway.New（限流器、gin 路由）<br/>ReloadTenants 从 tenants 表加载（失败退出）<br/>StartTenantRefresher 每 30s 刷新"]
    J --> K["http.Server 监听 cfg.Gateway.Addr 默认 :8081<br/>ReadHeaderTimeout=10s"]
    K --> L{"等待退出"}
    L -->|"ctx.Done / SIGINT / SIGTERM"| M["httpSrv.Shutdown<br/>10s 超时"]
    M --> N["defer 依次关闭<br/>store / redis / kafka bus / OTLP providers"]
    N --> O["进程退出"]
```

补充说明：

- 包级 blank import `_ "zvv/agents/coding"`、`_ "zvv/agents/explorer"`，通过各 Agent 的 `init()` 完成 `agent.Register`，供 `/api/v1/agents` 列出。
- 路由与中间件在 `gateway.New` 内构建（`pkg/gateway/server.go`）：
  - 全局：`gin.Recovery` → `otelgin` → 生成/透传 `X-Request-ID`；
  - `/api/v1` 分组：`authMiddleware`（`Authorization: Bearer` 或 `X-API-Key` → 数据库 `tenants` 表加载到内存的租户映射，每 30s 刷新）→ `rateLimitMiddleware`（全局 RPS 令牌桶 + 租户 RPM 固定窗口，Redis 异常时 fail-open）；
  - 路由：`GET /agents`、`POST/GET /sessions`、`GET /sessions/:id`、`GET /sessions/:id/events`、`POST /sessions/:id/messages`、`GET /runs/:id`、`GET /runs/:id/stream`、`POST /runs/:id/cancel`；另有免鉴权 `/healthz`。

### 1.2 agent-worker（`cmd/agent-worker/main.go`）

```mermaid
flowchart TD
    A["main 启动"] --> B["config.Load + obs.NewLogger"]
    B --> C["signal.NotifyContext<br/>SIGINT/SIGTERM"]
    C --> D["obs.Init"]
    D --> E["session.NewPostgresStore<br/>Ping + 自动迁移"]
    E --> F["redis.NewClient + Ping"]
    F --> G["queue.NewKafkaBus + EnsureTopics"]
    G --> H["llm.NewGateway<br/>按 config.LLM 组装 provider/模型路由/fallback"]
    H --> I["toolcall.NewManager<br/>Approver=PolicyApprover AutoApprove<br/>Audit=runtime.NewAuditAdapter store"]
    I --> J["memory.NewEmbedder + NewPostgresStore<br/>hash 或 openai embedding"]
    J --> K["agenttools.RegisterMemoryTools<br/>remember / recall"]
    K --> L{"配置了 retrieval.service_url?"}
    L -->|"是"| M["retrieval.NewHTTPClient<br/>+ RegisterRetrievalTools<br/>search/recommend/feedback_knowledge"]
    L -->|"否"| N
    M --> N["从 mcp_servers 表读 enabled 记录"]
    N --> O["MCPReloader.Apply（30s 超时）<br/>连接并注册工具：stdio / streamable_http / sse<br/>单个失败仅记日志，不阻断启动<br/>后台 StartRefresher 每 30s 轮询热更新"]
    O --> P["sandbox.NewDockerSandbox"]
    P --> Q["sbx.Health 检查<br/>CleanupStale 清理超过 1h 的遗留容器<br/>失败仅 Warn"]
    Q --> R["生成 workerID = hostname + uuid8"]
    R --> S["runtime.New<br/>注入 Store/Redis/Bus/LLM/Tools/Sandbox/Memory/Retrieval<br/>预算默认值/租约/RunTimeout/MaxTaskAttempts=8"]
    S --> T["启动健康检查 HTTP<br/>cfg.Worker.HealthAddr 默认 :8087/healthz"]
    T --> U["rt.Start ctx"]
    U --> V["go watchCancels<br/>订阅 Redis zvv:cancel 频道"]
    U --> W["启动 Concurrency 个 goroutine<br/>各自 bus.Consumer().Subscribe<br/>topic=agent.tasks, group=worker group"]
    W --> Y["阻塞消费直到 ctx 取消"]
    V --> Y
```

补充说明：

- coding Agent 的 `RegisterTools`/`spawn_agent` 不在启动时注册，而是在 `agent.Build` → `coding.New(deps)` 中按「已存在则跳过」幂等注册（见 `pkg/runtime/runtime.go` 中 `r.deps.Agents` 的 resolver）。
- worker 退出时 deferred 关闭：MCP 客户端会话 → Kafka → Redis → Postgres → OTLP providers。
- MCP 配置在启动加载后每 30s 从 `mcp_servers` 表轮询热更新（`MCPReloader.Apply`）：删除/禁用/改配置的服务自动断开并注销工具，新增/变更的重新连接注册，无需重启 worker。
- `rt.Start` 返回后 `main` 退出；优雅关闭依赖 `ctx` 取消让消费者 `FetchMessage` 返回。

### 1.3 retrieval（`cmd/retrieval/main.go`，简述）

```mermaid
flowchart LR
    A["config.Load + obs.Init"] --> B["NewPostgresStore 自动迁移"]
    B --> C["memory.NewEmbedder（hash / openai）<br/>+ retrieval.NewStore（top_k / rerank_weight）"]
    C --> D["gin 路由<br/>:8088 /healthz 与 /api/v1/{index,sources/:source,search,feedback,recommend}"]
    D --> E["ListenAndServe<br/>SIGINT/SIGTERM 优雅关闭"]
```

## 2. 客户端请求执行流程

### 2.1 端到端时序图

```mermaid
sequenceDiagram
    autonumber
    participant C as 客户端
    participant GW as gateway (:8081)
    participant DB as Postgres
    participant R as Redis
    participant K as Kafka (agent.tasks)
    participant W as agent-worker
    participant AG as Agent Loop
    participant LLM as LLM Gateway → Provider
    participant SBX as Docker 沙箱

    C->>GW: POST /api/v1/sessions (agent, title)
    GW->>GW: auth + rate limit
    GW->>DB: CreateSession
    GW-->>C: 201 session

    C->>GW: POST /api/v1/sessions/:id/messages
    GW->>GW: auth + rate limit + 校验 session 归属租户
    GW->>DB: 配额检查 TenantUsageSince (daily_tokens，异常 fail-open)
    GW->>DB: CreateRun(status=queued)
    GW->>DB: AppendEvents(run.queued) 事务内分配单调 seq
    GW->>R: PublishEvent zvv:events:<sid>
    GW->>K: Publish agent.tasks key=sessionID value=Task
    alt 入队失败
        GW->>DB: UpdateRun(failed) + AppendEvents(run.failed)
        GW-->>C: 503 enqueue_failed
    else 成功
        GW-->>C: 202 {run_id, session_id, status=queued}
    end

    C->>GW: GET /api/v1/runs/:id/stream (可选 after_seq / Last-Event-ID)
    GW->>R: 先订阅 zvv:events:<sid>
    GW->>DB: ListEvents(session, afterSeq) 回放历史
    GW-->>C: 回放 SSE 事件（按 run 过滤、seq 去重）

    W->>K: FetchMessage (agent.tasks)
    W->>DB: GetRun → 终态则跳过
    W->>DB: AcquireLease(runID, workerID, TTL) 失败则返回错误走重试
    W->>R: IsCancelled 预检查（已取消直接 run.cancelled）
    W->>AG: agent.Build(agentName, deps) → coding.New 注册工具
    W->>W: 建立 runCtx(RunTimeout) + 注册取消回调 + go heartbeat 定期 RenewLease
    W->>DB: UpdateRun(running) + AppendEvents(run.started)
    W->>DB: LoadCheckpoint(runID)<br/>存在且终态→直接 completed；存在→续跑；否则加载会话历史（其他顶层 run 的 checkpoint，最近 60 条）

    AG->>SBX: Create{SessionID} 会话级工作区
    AG->>LLM: ChatStream(messages, tools, system)
    LLM-->>AG: StreamTextDelta / StreamThinkingDelta / StreamMessageEnd
    AG->>DB: 每条事件 AppendEvents + Redis Pub/Sub + Kafka agent.events
    alt 模型返回 tool_use
        AG->>AG: 校验 AllowedTools
        AG->>SBX: 执行工具（list_files/read_file/write_file/edit_file/search_files/run_command/run_tests/git 等）
        AG->>AG: 累加工具结果 Metadata 中的 usage/cost（子运行计量）
        AG->>DB: tool.call.started / tool.call.finished 事件
        AG->>DB: SaveCheckpoint 安全边界
        AG->>LLM: 带 tool_result 再次 ChatStream（循环）
    else 无 tool_use
        AG->>AG: 输出最终文本
    end
    AG->>DB: SaveCheckpoint(completed) + run.completed 事件

    R-->>GW: 实时事件推送
    GW-->>C: SSE id:seq / event:type / data:event
    Note over GW,C: 每 15s keepalive；收到终态事件后关闭连接

    W->>DB: UpdateRun(completed, output/usage/cost/steps)
    W->>DB: ReleaseLease
    W->>K: CommitMessages
```

### 2.2 网关处理 `POST /sessions/:id/messages` 流程图

```mermaid
flowchart TD
    A["POST /sessions/:id/messages"] --> B["authMiddleware<br/>Bearer / X-API-Key → tenant"]
    B -->|"失败"| U1["401"]
    B --> C["rateLimitMiddleware<br/>全局 RPS + 租户 RPM"]
    C -->|"超限"| U2["429"]
    C --> D["getOwnedSession<br/>不存在或租户不符 → 404"]
    D --> E["绑定 JSON 校验 input 必填"]
    E -->|"失败"| U3["400"]
    E --> F{"daily_tokens 配额?<br/>统计异常时降级放行"}
    F -->|"超限"| U4["429 quota_exceeded"]
    F --> G["CreateRun status=queued"]
    G --> H["若 session 无 title 则 TouchSession 截取输入前 60 字"]
    H --> I["AppendEvents run.queued<br/>事务 + advisory lock 分配 seq"]
    I --> J["Redis PublishEvent"]
    J --> K["构造 agent.Task 并 Publish 到 Kafka agent.tasks<br/>key=sessionID headers run_id/tenant_id"]
    K -->|"队列未配置"| L2["failQueuedRun：UpdateRun failed + run.failed 事件"]
    L2 --> U6["503 queue_unavailable"]
    K -->|"发布失败"| L["failQueuedRun：UpdateRun failed + run.failed 事件"]
    L --> U5["503 enqueue_failed"]
    K -->|"成功"| M["202 Accepted {run_id, session_id, status=queued}"]
```

### 2.3 worker 消费任务与状态归类（`Runtime.handleMessage` / `execute`）

```mermaid
flowchart TD
    A["Kafka FetchMessage"] --> B["JSON 解析为 agent.Task"]
    B -->|"非法或必填缺失"| DLQ1["publishDLQ"]
    DLQ1 --> NEXT["CommitMessages"]
    B --> C["r.execute"]
    C --> D["GetRun"]
    D -->|"不存在"| DROP["丢弃"]
    DROP --> NEXT
    D -->|"DB 错误"| RETRY
    D -->|"已是 completed/failed/cancelled"| SKIP["跳过，指标 skipped"]
    SKIP --> NEXT
    D --> E{"AcquireLease 成功?"}
    E -->|"被占用/DB 错误"| RETRY["返回错误 → handleMessage 按 attempt 重试<br/>延迟 attempt×2s；attempt≥8 进 DLQ"]
    E -->|"成功"| F{"Redis IsCancelled?"}
    F -->|"是"| CAN["finishCancelled"]
    CAN --> NEXT
    F -->|"否"| G["agent.Build"]
    G -->|"失败"| FAIL1["finishFailed code=agent_unavailable"]
    FAIL1 --> NEXT
    G --> H["建立 runCtx 超时 RunTimeout<br/>注册取消回调 + 启动心跳续租"]
    H --> I["UpdateRun running + run.started"]
    I --> J{"LoadCheckpoint"}
    J -->|"存在且 State.Terminal"| DONE0["finishCompleted 用 checkpoint 结果"]
    DONE0 --> NEXT
    J -->|"存在"| K["Resume 续跑，不重建历史"]
    J -->|"不存在"| L["loadSessionHistory<br/>其他顶层 run（跳过子运行）的 checkpoint.Messages<br/>截最近 60 条并对齐到纯用户文本消息"]
    K --> M["agentImpl.Run"]
    L --> M
    M --> N{"结果分类"}
    N -->|"Completed"| COMP["finishCompleted：UpdateRun + run.completed"]
    N -->|"Cancelled / ctx.Canceled"| CXL["finishCancelled：UpdateRun + run.cancelled"]
    N -->|"DeadlineExceeded"| TO["finishFailed code=timeout"]
    N -->|"BudgetExceededError"| BUD["finishFailed code=budget_exceeded"]
    N -->|"其他错误"| ERR["finishFailed code=agent_error"]
    N -->|"空结果"| EMPTY["finishFailed code=agent_error"]
    M -->|"父 ctx 取消（worker 关闭）"| SHUT["返回 ctx.Err，不覆写 run，消息不提交<br/>留待其他 worker 重投/续跑"]
    COMP --> REL["defer ReleaseLease"]
    CXL --> REL
    TO --> REL
    BUD --> REL
    ERR --> REL
    EMPTY --> REL
    REL --> NEXT
```

### 2.4 Agent Loop 内部流程（`pkg/agent/loop.go`，coding Agent 调用）

```mermaid
flowchart TD
    A["Loop.Run"] --> B{"Resume?"}
    B -->|"是"| C["恢复 messages/usage/cost/steps/state/output"]
    B -->|"否"| D["拼接 History + 用户 Prompt"]
    C --> E["setState planning + saveCheckpoint"]
    D --> E
    E --> F["循环开始"]
    F --> G{"ctx 已取消?"}
    G -->|"是"| CAN["返回 RunResult Cancelled"]
    G -->|"否"| H{"预算检查<br/>MaxSteps/InputTokens/OutputTokens/MaxCostUSD"}
    H -->|"超限"| BE["返回 BudgetExceededError"]
    H --> I["setState calling_model"]
    I --> J{"超过 MaxContextTokens?<br/>coding 120000 / explorer 80000"}
    J -->|"是"| K["CompactMessages：截断旧 tool 结果/长文本<br/>丢弃旧前缀，可由 LLMSummarizer 生成摘要"]
    J -->|"否"| L
    K --> L["LLM.ChatStream"]
    L --> M["转发 text.delta / thinking.delta 事件"]
    M --> N["收到 StreamMessageEnd：steps++ 累计 usage/cost<br/>emit llm.usage"]
    N --> O{"响应含 tool_use?"}
    O -->|"否"| P["提取最终文本<br/>setState completed + saveCheckpoint"]
    P --> Q["返回 RunResult Completed"]
    O -->|"是"| R["setState tool_call"]
    R --> S["顺序遍历 tool_use"]
    S --> T{"在 AllowedTools 中?"}
    T -->|"否"| U["Result IsError: 工具不允许"]
    T -->|"是"| V["Tools.Execute<br/>Schema 校验 / 审批 / 超时 / 审计"]
    U --> W["emit tool.call.started / finished<br/>追加 ToolResultBlock"]
    V --> W
    W --> X{"还有 tool_use?"}
    X -->|"是"| S
    X -->|"否"| Y["追加 tool_result 用户消息<br/>saveCheckpoint 安全边界"]
    Y --> F
```

说明：

- `coding.Agent.Run` 在进入 Loop 前：创建会话沙箱（`SessionID` 持久化到 `WorkRoot/sessions/<sid>`）、`toolcall.WithEnv` 注入 `ExecEnv`、按 `optionalToolNames` 存在性拼装工具与 Prompt、`depth >= maxSubAgentDepth(2)` 时移除 `spawn_agent`、默认 `MaxSteps=40`、`EnablePromptCache=true`。
- Checkpoint 只在安全边界保存：初始用户消息后、工具结果追加后、完成时，避免拆散 `tool_use`/`tool_result` 配对。
- 工具结果 `Metadata` 携带的 `agent.MetaUsageKey`（usage）/ `agent.MetaCostKey`（cost_usd）会在工具执行后累加到父 run 的 Usage/CostUSD，并参与后续 Budget 校验（`spawn_agent` 据此把子运行用量计入父运行）。

### 2.5 SSE 事件流（`GET /api/v1/runs/:id/stream`）

```mermaid
flowchart TD
    A["GET /runs/:id/stream"] --> B["getOwnedRun 校验租户"]
    B --> C["afterSeq = query after_seq<br/>否则读 Last-Event-ID"]
    C --> D["写 SSE 响应头并 flush"]
    D --> E["订阅 Redis zvv:events:<sessionID>"]
    E --> F["ListEvents(session, afterSeq, 5000) 回放"]
    F --> G{"按 ev.RunID == run.ID 且 seq > lastSeq 过滤<br/>输出 id/event/data<br/>遇终态事件结束"}
    G --> H["进入实时循环：Redis 消息 / 15s keepalive / 客户端断开"]
    H --> I{"终态事件?"}
    I -->|"是"| FIN["结束连接"]
    I -->|"否"| H
```

### 2.6 取消与失败恢复

```mermaid
flowchart LR
    subgraph CANCEL["取消"]
        A1["POST /runs/:id/cancel"] --> B1{"run 已终态?"}
        B1 -->|"是"| C1["返回当前状态"]
        B1 -->|"否"| D1["notify.RequestCancel<br/>Redis zvv:cancel:runID + 发布 zvv:cancel"]
        D1 --> E1["worker watchCancels 收到信号"]
        E1 --> F1["取消 runCtx"]
        F1 --> G1["Loop 返回 Cancelled<br/>runtime 落 run.cancelled"]
    end

    subgraph RECOVER["失败恢复"]
        H1["worker 崩溃 / 关闭"] --> H2["消息未提交 → 重平衡后重投<br/>租约过期可被其他 worker 抢占<br/>从最近 checkpoint 续跑"]
        I1["基础设施错误"] --> I2["按 attempt 头延迟重投<br/>attempt×2s，≥8 进 agent.tasks.dlq"]
        J1["人工回放"] --> J2["agentctl replay -run id<br/>默认用 checkpoint，-fresh 清 checkpoint+旧事件<br/>并级联清理子运行"]
    end
```

### 2.7 子运行（`spawn_agent`）生命周期

```mermaid
flowchart TD
    A["spawn_agent 被调用<br/>默认子 Agent=explorer，max_steps 默认 12（上限 20），超时 5m"] --> D0{"depth >= maxSubAgentDepth(2)?"}
    D0 -->|"是"| REJ["返回 IsError: maximum sub-agent depth reached"]
    D0 -->|"否"| B["生成确定性 sub_run_id<br/>&lt;parent&gt;-sub-&lt;step&gt;-&lt;toolIndex&gt;-&lt;hash8(agent+prompt)&gt;"]
    B --> C{"Deps.SubRuns 已注入?"}
    C -->|"否"| G["直接运行子 Agent<br/>（不落库、不可续跑）"]
    C -->|"是"| D["GetSubRun(sub_run_id)"]
    D -->|"completed"| E["直接复用缓存报告与 usage/cost<br/>不再调用 LLM"]
    D -->|"未完成且有 checkpoint"| F["Resume = checkpoint<br/>断点续跑"]
    D -->|"未完成但无 checkpoint"| H
    D -->|"不存在"| G2["创建 runs 子行<br/>(running, parent_run_id)"]
    G2 --> H["sub.Run（depth+1 写入 metadata，<br/>事件经 parent_emit 转发并改写 RunID=sub_run_id；<br/>每个安全边界 Checkpoint → run_checkpoints）"]
    F --> H
    G --> I["返回 tool_result<br/>(MetaUsageKey/MetaCostKey 由父 Loop 累加)"]
    H --> J["FinishSubRun<br/>(completed/failed/cancelled + usage/cost/steps)"]
    J --> I
```

补充说明：

- 子运行继承父运行的 `SessionID`/`TenantID` 与模型；子运行记录写入 `runs` 表（`parent_run_id` 非空），会出现在会话 runs 列表，但配额与 `agentctl cost` 聚合排除子运行，其用量由父 Loop 累加进父运行。
- `finishSubRun` 使用脱离父取消的独立 5 秒上下文写终态，父运行被取消时子运行也能落终态。
- 达到 `maxSubAgentDepth=2` 时，`coding.Agent.Run` 会把 `spawn_agent` 从工具列表移除，直接调用也会返回 `IsError`。