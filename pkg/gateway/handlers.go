package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"zvv/pkg/agent"
	"zvv/pkg/platform/notify"
	"zvv/pkg/queue"
	"zvv/pkg/session"
)

// messageBudgetRequest 是创建消息请求中可选的运行预算参数。
type messageBudgetRequest struct {
	MaxSteps           int     `json:"max_steps"`            // 最大执行步数
	MaxInputTokens     int     `json:"max_input_tokens"`     // 最大输入 token 数
	MaxOutputTokens    int     `json:"max_output_tokens"`    // 最大输出 token 数
	MaxCostUSD         float64 `json:"max_cost_usd"`         // 最大费用（美元）
	MaxDurationSeconds int     `json:"max_duration_seconds"` // 最大运行时长（秒）
}

// createMessageRequest 是向会话提交用户输入的请求体。
type createMessageRequest struct {
	Input    string                `json:"input"`    // 用户输入文本，必填
	Model    string                `json:"model"`    // 可选模型名，交由 LLM 网关运行时校验
	Metadata map[string]string     `json:"metadata"` // 透传到任务的可选元数据
	Budget   *messageBudgetRequest `json:"budget"`   // 可选运行预算限制
}

// pinger 是可执行健康探测的存储实现，store 实现该接口时 handleHealth 会探测其可用性。
type pinger interface {
	// Ping 检查依赖是否可用，出错表示存储不健康。
	Ping(ctx context.Context) error
}

// handleHealth 处理 GET /healthz：探测 Postgres（若实现 pinger）与 Redis，
// 任一异常时返回 503 并标记 status 为 degraded，否则返回 200 ok。
// 响应体形如 {"status":"ok"}，降级时附带 "postgres"/"redis" 错误信息。
func (s *Server) handleHealth(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), time.Second)
	defer cancel()
	body := gin.H{"status": "ok"}
	status := http.StatusOK
	if p, ok := s.store.(pinger); ok {
		if err := p.Ping(ctx); err != nil {
			body["postgres"] = err.Error()
			body["status"] = "degraded"
			status = http.StatusServiceUnavailable
		}
	}
	if s.rdb != nil {
		if err := s.rdb.Ping(ctx).Err(); err != nil {
			body["redis"] = err.Error()
			body["status"] = "degraded"
			status = http.StatusServiceUnavailable
		}
	}
	c.JSON(status, body)
}

// handleListAgents 处理 GET /api/v1/agents，返回按名称排序的已注册 agent 列表：
// 200 {"agents":["coding","explorer",...]}。
func (s *Server) handleListAgents(c *gin.Context) {
	names := agent.Registered()
	sort.Strings(names)
	c.JSON(http.StatusOK, gin.H{"agents": names})
}

// handleCreateSession 处理 POST /api/v1/sessions：校验 agent 已注册（缺省为 coding，未知 agent
// 返回 400 unknown_agent），创建归属于当前租户的活跃会话并返回 201 Session JSON。
// 请求体：{"agent":"coding","title":"demo"}（均可选）。
func (s *Server) handleCreateSession(c *gin.Context) {
	var req struct {
		Agent string `json:"agent"` // agent 类型，默认 coding
		Title string `json:"title"` // 可选会话标题
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		writeError(c, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if req.Agent == "" {
		req.Agent = "coding"
	}
	if !slices.Contains(agent.Registered(), req.Agent) {
		writeError(c, http.StatusBadRequest, "unknown_agent", "agent not registered: "+req.Agent)
		return
	}
	tenant := tenantFrom(c)
	sess := &session.Session{
		ID:       uuid.NewString(),
		TenantID: tenant.ID,
		Agent:    req.Agent,
		Title:    req.Title,
		Status:   "active",
	}
	if err := s.store.CreateSession(c.Request.Context(), sess); err != nil {
		s.logger.Error("create session failed", "err", err)
		writeError(c, http.StatusInternalServerError, "internal", "failed to create session")
		return
	}
	c.JSON(http.StatusCreated, sess)
}

// handleListSessions 处理 GET /api/v1/sessions，按当前租户列出会话，支持 limit 查询参数；
// 响应 200 {"sessions":[...]}。
func (s *Server) handleListSessions(c *gin.Context) {
	limit, _ := strconv.Atoi(c.Query("limit"))
	tenant := tenantFrom(c)
	sessions, err := s.store.ListSessions(c.Request.Context(), tenant.ID, limit)
	if err != nil {
		s.logger.Error("list sessions failed", "err", err)
		writeError(c, http.StatusInternalServerError, "internal", "failed to list sessions")
		return
	}
	c.JSON(http.StatusOK, gin.H{"sessions": sessions})
}

// handleGetSession 处理 GET /api/v1/sessions/:id，返回租户自有会话及其运行记录列表：
// 200 {"session":{...},"runs":[...]}；不存在或不属于当前租户时返回 404 not_found。
func (s *Server) handleGetSession(c *gin.Context) {
	ctx := c.Request.Context()
	sess, ok := s.getOwnedSession(c)
	if !ok {
		return
	}
	runs, err := s.store.ListRuns(ctx, sess.ID)
	if err != nil {
		s.logger.Error("list runs failed", "err", err)
		writeError(c, http.StatusInternalServerError, "internal", "failed to list runs")
		return
	}
	c.JSON(http.StatusOK, gin.H{"session": sess, "runs": runs})
}

// handleListEvents 处理 GET /api/v1/sessions/:id/events，按 after_seq 与 limit 分页返回会话事件：
// 查询参数 after_seq（起始序号，默认 0）、limit；响应 200 {"events":[...]}（按 seq 升序）。
func (s *Server) handleListEvents(c *gin.Context) {
	sess, ok := s.getOwnedSession(c)
	if !ok {
		return
	}
	afterSeq, _ := strconv.ParseInt(c.Query("after_seq"), 10, 64)
	limit, _ := strconv.Atoi(c.Query("limit"))
	events, err := s.store.ListEvents(c.Request.Context(), sess.ID, afterSeq, limit)
	if err != nil {
		s.logger.Error("list events failed", "err", err)
		writeError(c, http.StatusInternalServerError, "internal", "failed to list events")
		return
	}
	c.JSON(http.StatusOK, gin.H{"events": events})
}

// handleCreateMessage 处理 POST /api/v1/sessions/:id/messages：校验输入与租户每日 token 配额，
// 创建 queued 运行、记录并广播 run.queued 事件，再发布 agent.Task 到任务队列，成功返回 202
// {"run_id","session_id","status":"queued"}。队列不可用或入队失败时将该运行标记为 failed 并返回 503。
// 请求体：{"input":"必填","model":"可选模型别名","metadata":{"k":"v"},"budget":{max_steps,
// max_input_tokens,max_output_tokens,max_cost_usd,max_duration_seconds}}；
// 其他错误：400 invalid_request、429 quota_exceeded（daily_tokens 用尽）、404 会话不存在。
func (s *Server) handleCreateMessage(c *gin.Context) {
	ctx := c.Request.Context()
	sess, ok := s.getOwnedSession(c)
	if !ok {
		return
	}
	var req createMessageRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		writeError(c, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if req.Input == "" {
		writeError(c, http.StatusBadRequest, "invalid_request", "input is required")
		return
	}
	if req.Model != "" && req.Model != s.cfg.LLM.DefaultModel {
		// 这里不校验模型是否存在：model 为空或未知时均原样下发，由 worker 侧 llm.Gateway
		// 在运行时解析（空值取默认模型；未知模型在候选链解析失败后使 run 以 agent_error 失败）。
	}

	// 租户每日 token 配额检查：仅统计当日用量，查询失败时降级放行。
	tenant := tenantFrom(c)
	if tenant.DailyTokens > 0 {
		dayStart := time.Now().UTC().Truncate(24 * time.Hour)
		usage, err := s.store.TenantUsageSince(ctx, tenant.ID, dayStart)
		if err != nil {
			s.logger.Warn("tenant usage check failed, failing open", "err", err)
		} else if int64(usage.InputTokens+usage.OutputTokens) >= tenant.DailyTokens {
			writeError(c, http.StatusTooManyRequests, "quota_exceeded", "daily token quota exceeded")
			return
		}
	}

	// 创建运行记录（状态 queued）。
	run := &session.Run{
		ID:        uuid.NewString(),
		SessionID: sess.ID,
		TenantID:  tenant.ID,
		Agent:     sess.Agent,
		Status:    agent.RunStatusQueued,
		Prompt:    req.Input,
	}
	if err := s.store.CreateRun(ctx, run); err != nil {
		s.logger.Error("create run failed", "err", err)
		writeError(c, http.StatusInternalServerError, "internal", "failed to create run")
		return
	}

	// 会话无标题时用输入前 60 个字符作为标题。
	if sess.Title == "" {
		_ = s.store.TouchSession(ctx, sess.ID, truncate(req.Input, 60))
	}

	// 追加 run.queued 事件并通过 pub/sub 广播给订阅者（广播失败仅告警）。
	queuedPayload, _ := json.Marshal(map[string]any{
		"agent": sess.Agent,
		"model": req.Model,
	})
	queuedEvents, err := s.store.AppendEvents(ctx, []agent.Event{{
		SessionID: sess.ID,
		RunID:     run.ID,
		TenantID:  tenant.ID,
		Type:      agent.EventRunQueued,
		Payload:   queuedPayload,
	}})
	if err != nil {
		s.logger.Error("append queued event failed", "err", err)
		writeError(c, http.StatusInternalServerError, "internal", "failed to record run")
		return
	}
	for _, ev := range queuedEvents {
		if err := notify.PublishEvent(ctx, s.rdb, ev); err != nil {
			s.logger.Warn("publish queued event failed", "err", err)
		}
	}

	// 组装任务预算与任务体，发布到 Kafka 任务主题。
	budget := agent.Budget{}
	if req.Budget != nil {
		budget = agent.Budget{
			MaxSteps:        req.Budget.MaxSteps,
			MaxInputTokens:  req.Budget.MaxInputTokens,
			MaxOutputTokens: req.Budget.MaxOutputTokens,
			MaxCostUSD:      req.Budget.MaxCostUSD,
			MaxDuration:     time.Duration(req.Budget.MaxDurationSeconds) * time.Second,
		}
	}
	task := agent.Task{
		TenantID:  tenant.ID,
		SessionID: sess.ID,
		RunID:     run.ID,
		Agent:     sess.Agent,
		Prompt:    req.Input,
		Model:     req.Model,
		Budget:    budget,
		Metadata:  req.Metadata,
		CreatedAt: time.Now().UTC(),
	}
	raw, _ := json.Marshal(task)
	// 队列未配置或发布失败时，将运行标记为 failed 并返回 503。
	if s.provider == nil {
		s.failQueuedRun(ctx, run, "queue unavailable")
		writeError(c, http.StatusServiceUnavailable, "queue_unavailable", "task queue not configured")
		return
	}
	if err := s.provider.Publish(ctx, queue.Message{
		Topic:   s.cfg.Kafka.TaskTopic,
		Key:     sess.ID,
		Value:   raw,
		Headers: map[string]string{"run_id": run.ID, "tenant_id": tenant.ID},
	}); err != nil {
		s.logger.Error("publish task failed", "err", err)
		s.failQueuedRun(ctx, run, "failed to enqueue task")
		writeError(c, http.StatusServiceUnavailable, "enqueue_failed", "failed to enqueue task")
		return
	}

	c.JSON(http.StatusAccepted, gin.H{
		"run_id":     run.ID,
		"session_id": sess.ID,
		"status":     "queued",
	})
}

// failQueuedRun 将入队失败的运行更新为 failed 状态，追加 run.failed 事件并广播。
func (s *Server) failQueuedRun(ctx context.Context, run *session.Run, msg string) {
	run.Status = agent.RunStatusFailed
	run.Error = msg
	if err := s.store.UpdateRun(ctx, run); err != nil {
		s.logger.Error("mark run failed", "err", err)
	}
	payload, _ := json.Marshal(agent.RunFailedPayload{Error: msg, Code: "enqueue_failed"})
	events, err := s.store.AppendEvents(ctx, []agent.Event{{
		SessionID: run.SessionID,
		RunID:     run.ID,
		TenantID:  run.TenantID,
		Type:      agent.EventRunFailed,
		Payload:   payload,
	}})
	if err != nil {
		return
	}
	for _, ev := range events {
		_ = notify.PublishEvent(ctx, s.rdb, ev)
	}
}

// handleGetRun 处理 GET /api/v1/runs/:id，返回租户自有运行记录（状态/输出/usage/cost/steps）：
// 200 Run JSON；不存在或不属于当前租户时返回 404 not_found。
func (s *Server) handleGetRun(c *gin.Context) {
	run, ok := s.getOwnedRun(c)
	if !ok {
		return
	}
	c.JSON(http.StatusOK, run)
}

// handleCancelRun 处理 POST /api/v1/runs/:id/cancel：运行已处于终态时直接返回当前状态
// （200 {"run_id","status"}），否则写入 Redis 取消信号并通知取消通道，返回 202 cancelling；
// 取消由 worker 异步生效并最终落 run.cancelled 事件。
func (s *Server) handleCancelRun(c *gin.Context) {
	run, ok := s.getOwnedRun(c)
	if !ok {
		return
	}
	switch run.Status {
	case agent.RunStatusCompleted, agent.RunStatusFailed, agent.RunStatusCancelled:
		c.JSON(http.StatusOK, gin.H{"run_id": run.ID, "status": run.Status})
		return
	}
	if err := notify.RequestCancel(c.Request.Context(), s.rdb, run.ID, "cancelled by user"); err != nil {
		s.logger.Error("request cancel failed", "err", err)
		writeError(c, http.StatusInternalServerError, "internal", "failed to request cancellation")
		return
	}
	c.JSON(http.StatusAccepted, gin.H{"run_id": run.ID, "status": "cancelling"})
}

// getOwnedSession 读取路径参数 id 对应的会话并校验归属当前租户；
// 不存在、非自有或存储出错时已写入错误响应并返回 false。
func (s *Server) getOwnedSession(c *gin.Context) (*session.Session, bool) {
	sess, err := s.store.GetSession(c.Request.Context(), c.Param("id"))
	if err != nil {
		if errors.Is(err, session.ErrNotFound) {
			writeError(c, http.StatusNotFound, "not_found", "session not found")
		} else {
			s.logger.Error("get session failed", "err", err)
			writeError(c, http.StatusInternalServerError, "internal", "failed to get session")
		}
		return nil, false
	}
	if sess.TenantID != tenantFrom(c).ID {
		writeError(c, http.StatusNotFound, "not_found", "session not found")
		return nil, false
	}
	return sess, true
}

// getOwnedRun 读取路径参数 id 对应的运行并校验归属当前租户；
// 不存在、非自有或存储出错时已写入错误响应并返回 false。
func (s *Server) getOwnedRun(c *gin.Context) (*session.Run, bool) {
	run, err := s.store.GetRun(c.Request.Context(), c.Param("id"))
	if err != nil {
		if errors.Is(err, session.ErrNotFound) {
			writeError(c, http.StatusNotFound, "not_found", "run not found")
		} else {
			s.logger.Error("get run failed", "err", err)
			writeError(c, http.StatusInternalServerError, "internal", "failed to get run")
		}
		return nil, false
	}
	if run.TenantID != tenantFrom(c).ID {
		writeError(c, http.StatusNotFound, "not_found", "run not found")
		return nil, false
	}
	return run, true
}

// truncate 按 rune 截断字符串至 n 个字符，超长时追加省略号“…”以免截断多字节字符。
func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
