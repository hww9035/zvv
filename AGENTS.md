# AGENTS.md

## 1. 代码规范与命名约定

- 配置只定义在 `pkg/config`（结构体 + `Default()` + 必要时 env 覆盖）；支持 `${VAR}` 占位；禁止硬编码地址/密钥。
- **LLM 调用一律经 `pkg/llm.Gateway`**（路由/重试/fallback/计量/OTel 统一在此）；新 provider 放 `pkg/llm/`，复用 `readSSE`/`APIError`，流式必须发送 `StreamMessageEnd{Response, Usage}`。
- **工具一律经 `pkg/toolcall.Registry` 注册**：`InputSchema` 为 JSON Schema 字符串；Handler 用 `toolcall.EnvFrom(ctx)`；面向模型的失败返回 `Result{IsError:true}`；注册函数幂等。工具如回报子运行用量，在 `Result.Metadata` 使用 `agent.MetaUsageKey`（`llm.Usage`）/`agent.MetaCostKey`（float64），Loop 会累加进父 run 的 Usage/CostUSD 并纳入 Budget 校验。
- 事件类型用 `pkg/agent.EventType` 常量；空字段（SessionID/RunID/TenantID）由 runtime 填充。
- Redis 统一经 `pkg/platform/notify` 封装；日志用 `slog`；错误包装用 `fmt.Errorf("...: %w", err)`。
- 测试与实现同包；集成测试缺依赖时 `t.Skipf`；不得依赖真实 LLM API key（用 httptest / 脚本化 Gateway）。
- 新增 Agent：`agents/<name>/agent.go` 的 `init()` 中 `agent.Register(Name, New)`，并在 `cmd/gateway`、`cmd/agent-worker`、`cmd/evaluator` blank import。
- JSON/配置字段、工具名用 snake_case。

## 2. 目录结构与模块边界

```
cmd/           可执行入口：gateway、agent-worker、retrieval、evaluator、agentctl
agents/        Agent 实现：coding、explorer（只放工具/Prompt/Skill/编排）
pkg/           平台层（跨 Agent 复用）：agent、runtime、llm、toolcall、sandbox、session、memory、
               retrieval、agenttools、gateway、queue、platform/{obs,notify,ratelimit}、skill、eval、config
migrations/    SQL 迁移（启动自动应用，勿改已应用文件）
deploy/        Dockerfile、sandbox 镜像、k8s manifests
evals/         评测 JSONL 数据集
```

- `pkg/` 不得依赖 `agents/`；`agents/<name>/` 只依赖 `pkg/`（explorer 复用 coding 工具注册除外）。
- `pkg/agent` 是叶子契约（不依赖 session/runtime）；`pkg/runtime` 负责与 store/queue/notify 对接。
- Agent 专属逻辑放 `agents/<name>/`；跨 Agent 通用能力放 `pkg/agenttools/` 或对应 `pkg/*`。

## 3. 禁止事项与安全约束

- 禁止修改或删除已应用的 `migrations/*.sql`；变更必须新增 `000N_*.sql`。
- 禁止绕开 `pkg/llm.Gateway` 直连 LLM provider；禁止在代码/日志/提交中出现密钥（配置用 `${VAR}`，k8s 用 Secret，`config.yaml` 不入库）。
- 禁止削弱沙箱隔离（非 root、`--cap-drop ALL`、`no-new-privileges`、默认 `network none`）；工具路径必须限制在 `/workspace`（`resolveWorkspacePath`），拒绝 `..` 与绝对路径逃逸。
- 禁止把高危工具标为 `RiskSafe` 绕过审批；非 safe 工具必须经 `Approver`（未配置默认拒绝）。
- 禁止绕过 `LoopConfig.AllowedTools` 与子 Agent 深度限制（`maxSubAgentDepth=2`）；只读 Agent 不得开放写工具。
- 禁止绕过租约（`task_leases`）、幂等检查或手写 `session_events.seq`（必须经 `AppendEvents`）。
- 子运行 ID 必须由 `deterministicSubRunID` 确定性生成（`<parent>-sub-<step>-<tool_index>-<hash8>`），子运行持久化必须经 `agent.SubRunStore`；子运行不参与配额/成本聚合（`parent_run_id != ''` 的行需在聚合中排除，避免与父 run 已合并的子用量双计）。
- 禁止在未明确要求时删除/覆盖用户数据或执行 `rm -rf`。

## 4. 常用工作流与验证方式

- **最小验证**：`gofmt -l ./pkg ./agents ./cmd` 无输出 → `go build ./...` → `go vet ./...` → `go test` 受影响包（至少 `./pkg/... ./agents/...`）。
- **新增 Tool**：定义 `toolcall.Tool` → 幂等注册函数（所属包或 `pkg/agenttools/`）→ 在 `cmd/agent-worker/main.go` 调用注册 → 需 coding agent 可见则加入 `optionalToolNames` 并更新 prompt → 补 `pkg/toolcall` 测试。
- **新增 Agent**：参考 `agents/explorer`（只读、`AllowedTools`）与 `agents/coding`（沙箱、子 Agent）；加三个入口 blank import。
- **新增 Provider**：实现 `llm.Provider` → `llm.NewGateway` 注册类型 → `config.Default()` 加配置 → 补 httptest 测试。
- **新增迁移**：`migrations/000N_name.sql`（幂等 DDL），重启服务自动应用。
- **改检索/记忆**：跑 `go test ./pkg/memory/ ./pkg/retrieval/`（需本地 Postgres+pgvector）。
- **改 runtime/worker**：跑 `go test ./pkg/agent/ ./pkg/toolcall/ ./agents/coding/`，必要时用 fake LLM server 做 gateway→worker→SSE 冒烟。
- **改 MCP**：跑 `go test ./pkg/toolcall/ ./pkg/agenttools/`；MCP 工具默认 `RiskConfirm`。
- **文档同步**：改动目录、组件、流程、限制、配置项后，同步更新 `docs/architecture.md`（及受影响的 docs 文件）。

## 5. 详情

架构、组件职责、关键流程、扩展指南与已知限制等全部细节见 `docs/architecture.md`。
