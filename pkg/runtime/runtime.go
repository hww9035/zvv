package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"zvv/pkg/agent"
	"zvv/pkg/llm"
	"zvv/pkg/memory"
	"zvv/pkg/platform/notify"
	"zvv/pkg/queue"
	"zvv/pkg/retrieval"
	"zvv/pkg/sandbox"
	"zvv/pkg/session"
	"zvv/pkg/toolcall"
)

// Deps 聚合 Runtime 依赖的外部组件。
type Deps struct {
	Store     session.Store     // 会话/运行/事件/检查点/租约的持久化存储
	Redis     *redis.Client     // 用于取消信号、事件通知等，可为 nil
	Bus       queue.Bus         // 任务与事件消息队列
	LLM       llm.Gateway       // 大模型网关
	Tools     toolcall.Registry // 工具注册表
	Sandbox   sandbox.Sandbox   // 代码执行沙箱
	Memory    memory.Store      // 长期记忆存储
	Retrieval retrieval.Client  // 检索客户端
}

// Config Runtime 的运行配置，零值字段在 New 中会被填充默认值。
type Config struct {
	WorkerID          string        // Worker 标识，为空时自动生成
	Concurrency       int           // 任务消费者并发数，默认 1
	LeaseTTL          time.Duration // 任务租约有效期，默认 2 分钟
	HeartbeatInterval time.Duration // 租约续期间隔，默认 LeaseTTL/4
	RunTimeout        time.Duration // 单次运行的超时时间，默认 15 分钟
	DefaultBudget     agent.Budget  // 默认运行预算，任务预算字段非零时覆盖
	TaskTopic         string        // 任务消息主题
	EventTopic        string        // 事件转发到队列的主题，为空则不转发
	DLQTopic          string        // 死信队列主题，为空则不投递
	WorkerGroup       string        // 任务消费组
	MaxTaskAttempts   int           // 任务最大执行尝试次数，默认 8，超过后进入 DLQ
}

// Runtime 负责消费任务消息、执行 Agent 运行并持久化状态与事件。
type Runtime struct {
	cfg      Config
	deps     agent.Deps
	store    session.Store
	rdb      *redis.Client
	bus      queue.Bus
	producer queue.Producer
	logger   *slog.Logger
	tracer   trace.Tracer
	runs     metric.Int64Counter     // agent_runs 计数器，初始化失败时为 nil
	runDur   metric.Float64Histogram // agent_run_duration_ms 直方图，初始化失败时为 nil

	cancelMu sync.Mutex
	cancels  map[string]context.CancelFunc // 运行中的 runID 到取消函数映射
}

// New 用给定配置与依赖构造 Runtime，并补全零值默认配置；logger 为 nil 时使用默认 logger。
func New(cfg Config, deps Deps, logger *slog.Logger) *Runtime {
	if logger == nil {
		logger = slog.Default()
	}
	if cfg.Concurrency <= 0 {
		cfg.Concurrency = 1
	}
	if cfg.LeaseTTL <= 0 {
		cfg.LeaseTTL = 2 * time.Minute
	}
	if cfg.HeartbeatInterval <= 0 {
		cfg.HeartbeatInterval = cfg.LeaseTTL / 4
	}
	if cfg.RunTimeout <= 0 {
		cfg.RunTimeout = 15 * time.Minute
	}
	if cfg.MaxTaskAttempts <= 0 {
		cfg.MaxTaskAttempts = 8
	}
	if cfg.WorkerID == "" {
		cfg.WorkerID = "worker-" + uuid.NewString()[:8]
	}

	r := &Runtime{
		cfg:     cfg,
		store:   deps.Store,
		rdb:     deps.Redis,
		bus:     deps.Bus,
		logger:  logger,
		tracer:  otel.Tracer("zvv/runtime"),
		cancels: map[string]context.CancelFunc{},
		deps: agent.Deps{
			LLM:       deps.LLM,
			Tools:     deps.Tools,
			Sandbox:   deps.Sandbox,
			Memory:    deps.Memory,
			Retrieval: deps.Retrieval,
		},
	}
	if deps.Bus != nil {
		r.producer = deps.Bus.Producer()
	}
	meter := otel.Meter("zvv/runtime")
	if c, err := meter.Int64Counter("agent_runs"); err == nil {
		r.runs = c
	}
	if h, err := meter.Float64Histogram("agent_run_duration_ms"); err == nil {
		r.runDur = h
	}
	r.deps.Agents = resolverFunc(func(name string) (agent.Agent, error) {
		return agent.Build(name, r.deps)
	})
	if deps.Store != nil {
		r.deps.SubRuns = &subRunStore{store: deps.Store}
	}
	return r
}

// resolverFunc 把函数适配为 agent.Resolver 接口，按名称构建 Agent。
type resolverFunc func(name string) (agent.Agent, error)

// Resolve 调用底层函数解析指定名称的 Agent。
func (f resolverFunc) Resolve(name string) (agent.Agent, error) { return f(name) }

// Start runs the task consumers and cancel watcher until ctx is canceled.
func (r *Runtime) Start(ctx context.Context) error {
	if r.bus == nil {
		return errors.New("runtime: queue bus not configured")
	}
	if r.rdb != nil {
		go r.watchCancels(ctx)
	}
	var wg sync.WaitGroup
	for i := 0; i < r.cfg.Concurrency; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			consumer := r.bus.Consumer()
			defer func() { _ = consumer.Close() }()
			r.logger.Info("worker consumer started", "worker_id", r.cfg.WorkerID, "index", i, "topic", r.cfg.TaskTopic, "group", r.cfg.WorkerGroup)
			if err := consumer.Subscribe(ctx, r.cfg.TaskTopic, r.cfg.WorkerGroup, r.handleMessage); err != nil && ctx.Err() == nil {
				r.logger.Error("worker consumer stopped", "index", i, "err", err)
			}
		}(i)
	}
	wg.Wait()
	return nil
}

// watchCancels 订阅 Redis 取消信号频道，收到信号后取消对应的本地运行；ctx 取消或频道关闭时退出。
func (r *Runtime) watchCancels(ctx context.Context) {
	ps := notify.SubscribeCancel(ctx, r.rdb)
	defer func() { _ = ps.Close() }()
	ch := ps.Channel()
	for {
		select {
		case <-ctx.Done():
			return
		case msg, ok := <-ch:
			if !ok {
				return
			}
			var sig agent.CancelSignal
			if err := json.Unmarshal([]byte(msg.Payload), &sig); err == nil && sig.RunID != "" {
				r.signalCancel(sig.RunID)
			}
		}
	}
}

// registerCancel 登记 runID 对应的取消函数，供取消信号查找到运行。
func (r *Runtime) registerCancel(runID string, cancel context.CancelFunc) {
	r.cancelMu.Lock()
	r.cancels[runID] = cancel
	r.cancelMu.Unlock()
}

// unregisterCancel 移除 runID 的取消函数登记，避免泄漏。
func (r *Runtime) unregisterCancel(runID string) {
	r.cancelMu.Lock()
	delete(r.cancels, runID)
	r.cancelMu.Unlock()
}

// signalCancel 若 runID 当前在本地运行则调用其取消函数，否则忽略。
func (r *Runtime) signalCancel(runID string) {
	r.cancelMu.Lock()
	cancel := r.cancels[runID]
	r.cancelMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// handleMessage 处理一条任务消息：解析校验失败投递 DLQ；
// 执行失败且非关停时按尝试次数递增延迟重投，达到 MaxTaskAttempts 后进入 DLQ；返回 nil 表示消息可提交。
func (r *Runtime) handleMessage(ctx context.Context, msg queue.Message) error {
	var task agent.Task
	if err := json.Unmarshal(msg.Value, &task); err != nil {
		r.publishDLQ(ctx, msg, "invalid task payload: "+err.Error())
		return nil
	}
	if task.RunID == "" || task.SessionID == "" || task.Agent == "" {
		r.publishDLQ(ctx, msg, "task missing required fields")
		return nil
	}
	if err := r.execute(ctx, &task); err != nil {
		if ctx.Err() != nil {
			// shutting down: leave the message uncommitted for redelivery
			return err
		}
		r.logger.Error("task execution error", "run_id", task.RunID, "err", err)
		attempt, _ := strconv.Atoi(msg.Headers["attempt"])
		attempt++
		if attempt >= r.cfg.MaxTaskAttempts {
			r.publishDLQ(ctx, msg, err.Error())
			return nil
		}
		// 线性退避：延迟随 attempt 递增，再以新 attempt 头部重投到任务主题。
		delay := time.Duration(attempt) * 2 * time.Second
		r.logger.Warn("retrying task", "run_id", task.RunID, "attempt", attempt, "delay", delay.String())
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
		headers := map[string]string{}
		for k, v := range msg.Headers {
			headers[k] = v
		}
		headers["attempt"] = strconv.Itoa(attempt)
		if err := r.producer.Publish(ctx, queue.Message{
			Topic:   r.cfg.TaskTopic,
			Key:     msg.Key,
			Value:   msg.Value,
			Headers: headers,
		}); err != nil {
			r.logger.Error("republish task failed", "run_id", task.RunID, "err", err)
		}
		return nil
	}
	return nil
}

// publishDLQ 将消息原样转发到 DLQTopic 并附加 dlq_reason/dlq_source_topic 头部；
// 未配置生产者或 DLQ 主题时静默跳过，发布失败仅记录日志。
func (r *Runtime) publishDLQ(ctx context.Context, msg queue.Message, reason string) {
	if r.producer == nil || r.cfg.DLQTopic == "" {
		return
	}
	headers := map[string]string{}
	for k, v := range msg.Headers {
		headers[k] = v
	}
	headers["dlq_reason"] = reason
	headers["dlq_source_topic"] = msg.Topic
	if err := r.producer.Publish(ctx, queue.Message{
		Topic:   r.cfg.DLQTopic,
		Key:     msg.Key,
		Value:   msg.Value,
		Headers: headers,
	}); err != nil {
		r.logger.Error("publish to DLQ failed", "err", err)
	}
}

// execute 执行一次 Agent 运行：检查终态、抢占并释放租约、维护心跳、
// 恢复检查点与历史、调用 Agent 并按结果归类为 completed/failed/cancelled/skipped 并写入指标与事件。
// 运行已进入终态或不存在时返回 nil；租约冲突、存储错误或 Worker 关停时返回错误。
func (r *Runtime) execute(ctx context.Context, task *agent.Task) error {
	ctx, span := r.tracer.Start(ctx, "agent.run",
		trace.WithAttributes(
			attribute.String("zvv.session_id", task.SessionID),
			attribute.String("zvv.run_id", task.RunID),
			attribute.String("zvv.agent", task.Agent),
		))
	defer span.End()

	start := time.Now()
	outcome := ""
	defer func() {
		if outcome == "" {
			return
		}
		attrs := metric.WithAttributes(
			attribute.String("agent", task.Agent),
			attribute.String("status", outcome),
		)
		if r.runs != nil {
			r.runs.Add(context.WithoutCancel(ctx), 1, attrs)
		}
		if r.runDur != nil {
			r.runDur.Record(context.WithoutCancel(ctx), float64(time.Since(start).Milliseconds()), attrs)
		}
	}()

	run, err := r.store.GetRun(ctx, task.RunID)
	if err != nil {
		if errors.Is(err, session.ErrNotFound) {
			r.logger.Error("run not found for task, dropping", "run_id", task.RunID)
			return nil
		}
		return err
	}
	// 终态运行直接跳过，避免重复执行。
	switch run.Status {
	case agent.RunStatusCompleted, agent.RunStatusFailed, agent.RunStatusCancelled:
		r.logger.Info("run already terminal, skipping", "run_id", run.ID, "status", run.Status)
		outcome = "skipped"
		return nil
	}

	acquired, err := r.store.AcquireLease(ctx, task.RunID, r.cfg.WorkerID, r.cfg.LeaseTTL)
	if err != nil {
		return fmt.Errorf("acquire lease: %w", err)
	}
	if !acquired {
		return fmt.Errorf("lease busy for run %s", task.RunID)
	}
	defer func() {
		lctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := r.store.ReleaseLease(lctx, task.RunID, r.cfg.WorkerID); err != nil {
			r.logger.Warn("release lease failed", "run_id", task.RunID, "err", err)
		}
	}()

	if r.rdb != nil && notify.IsCancelled(ctx, r.rdb, task.RunID) {
		r.finishCancelled(ctx, task, run, "cancelled before start", nil)
		outcome = "cancelled"
		return nil
	}

	agentImpl, err := agent.Build(task.Agent, r.deps)
	if err != nil {
		r.finishFailed(ctx, task, run, err, "agent_unavailable")
		outcome = "failed"
		return nil
	}

	runCtx, cancel := context.WithTimeout(ctx, r.cfg.RunTimeout)
	defer cancel()
	r.registerCancel(task.RunID, cancel)
	defer r.unregisterCancel(task.RunID)

	hbCtx, hbCancel := context.WithCancel(runCtx)
	defer hbCancel()
	go r.heartbeat(hbCtx, task.RunID, cancel)

	run.Status = agent.RunStatusRunning
	if err := r.store.UpdateRun(ctx, run); err != nil {
		return fmt.Errorf("update run running: %w", err)
	}

	emit := r.eventSink(task)
	r.persistEvent(ctx, task, agent.Event{
		Type:    agent.EventRunStarted,
		Payload: mustJSON(map[string]any{"agent": task.Agent, "model": task.Model}),
	})

	// 已存在检查点则从该点恢复；若检查点标记终态则直接补记完成。
	var resume *agent.Checkpoint
	if cp, err := r.store.LoadCheckpoint(ctx, task.RunID); err == nil {
		if cp.State.Terminal() {
			r.finishCompleted(ctx, task, run, &agent.RunResult{
				Status:   agent.RunStatusCompleted,
				Output:   cp.Output,
				Messages: cp.Messages,
				Usage:    cp.Usage,
				CostUSD:  cp.CostUSD,
				Steps:    cp.Step,
			})
			outcome = "completed"
			return nil
		}
		resume = cp
	} else if !errors.Is(err, session.ErrNotFound) {
		return fmt.Errorf("load checkpoint: %w", err)
	}

	var history []llm.Message
	if resume == nil {
		history, err = r.loadSessionHistory(ctx, task.SessionID, task.RunID)
		if err != nil {
			r.logger.Warn("load session history failed", "err", err)
			history = nil
		}
	}

	rc := &agent.RunContext{
		Input: agent.RunInput{
			TenantID:  task.TenantID,
			SessionID: task.SessionID,
			RunID:     task.RunID,
			Agent:     task.Agent,
			Prompt:    task.Prompt,
			Model:     task.Model, // 任务请求的模型别名，空值由 LLM 网关回落到默认模型
			History:   history,
			Resume:    resume,
			Budget:    r.mergeBudget(task.Budget),
			Metadata:  task.Metadata,
		},
		Emit: emit,
		Checkpoint: func(cpCtx context.Context, cp agent.Checkpoint) error {
			cp.RunID, cp.SessionID, cp.TenantID = task.RunID, task.SessionID, task.TenantID
			sctx, scancel := context.WithTimeout(context.WithoutCancel(cpCtx), 5*time.Second)
			defer scancel()
			return r.store.SaveCheckpoint(sctx, cp)
		},
	}

	res, runErr := agentImpl.Run(runCtx, rc)
	if runErr != nil {
		span.RecordError(runErr)
	}

	// Worker shutting down: leave the run resumable for another worker.
	if ctx.Err() != nil {
		return ctx.Err()
	}

	// 结果归类：成功→completed；被取消→cancelled；出错时区分超时/取消/预算超限/普通错误；空结果记 failed。
	switch {
	case runErr == nil && res != nil && res.Status == agent.RunStatusCompleted:
		r.finishCompleted(ctx, task, run, res)
		outcome = "completed"
	case res != nil && res.Status == agent.RunStatusCancelled:
		r.finishCancelled(ctx, task, run, "cancelled by user", res)
		outcome = "cancelled"
	case runErr != nil:
		if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
			r.finishFailed(ctx, task, run, fmt.Errorf("run timed out after %s", r.cfg.RunTimeout), "timeout")
			outcome = "failed"
		} else if errors.Is(runCtx.Err(), context.Canceled) {
			r.finishCancelled(ctx, task, run, "cancelled by user", res)
			outcome = "cancelled"
		} else {
			code := "agent_error"
			var be *agent.BudgetExceededError
			if errors.As(runErr, &be) {
				code = "budget_exceeded"
			}
			r.finishFailed(ctx, task, run, runErr, code)
			outcome = "failed"
		}
	default:
		r.finishFailed(ctx, task, run, errors.New("agent returned an empty result"), "agent_error")
		outcome = "failed"
	}
	return nil
}

// heartbeat 定期续期运行租约；连续 3 次续期失败或返回未持有租约时调用 cancel 终止运行。
func (r *Runtime) heartbeat(ctx context.Context, runID string, cancel context.CancelFunc) {
	ticker := time.NewTicker(r.cfg.HeartbeatInterval)
	defer ticker.Stop()
	failures := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			hctx, c := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			ok, err := r.store.RenewLease(hctx, runID, r.cfg.WorkerID, r.cfg.LeaseTTL)
			c()
			if err != nil || !ok {
				failures++
				r.logger.Warn("lease renew failed", "run_id", runID, "failures", failures, "err", err)
				if failures >= 3 {
					cancel()
					return
				}
			} else {
				failures = 0
			}
		}
	}
}

// eventSink 返回绑定到任务的 agent.EventSink，发出的事件会持久化并向外分发，始终返回 nil。
func (r *Runtime) eventSink(task *agent.Task) agent.EventSink {
	return func(ctx context.Context, ev agent.Event) error {
		r.persistEvent(ctx, task, ev)
		return nil
	}
}

// persistEvent 补全事件元数据后追加到存储，并尽力通过 Redis 与队列主题分发给订阅方；
// 使用脱离取消的 5 秒超时上下文，持久化失败仅记录日志，发布失败只记告警。
func (r *Runtime) persistEvent(ctx context.Context, task *agent.Task, ev agent.Event) {
	pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	if ev.SessionID == "" {
		ev.SessionID = task.SessionID
	}
	if ev.RunID == "" {
		ev.RunID = task.RunID
	}
	if ev.TenantID == "" {
		ev.TenantID = task.TenantID
	}
	if ev.ID == "" {
		ev.ID = uuid.NewString()
	}
	if ev.Time.IsZero() {
		ev.Time = time.Now().UTC()
	}
	persisted, err := r.store.AppendEvents(pctx, []agent.Event{ev})
	if err != nil {
		r.logger.Error("persist event failed", "run_id", task.RunID, "type", ev.Type, "err", err)
		return
	}
	for _, pe := range persisted {
		if r.rdb != nil {
			if err := notify.PublishEvent(pctx, r.rdb, pe); err != nil {
				r.logger.Warn("publish event to redis failed", "run_id", task.RunID, "err", err)
			}
		}
		if r.producer != nil && r.cfg.EventTopic != "" {
			if raw, err := json.Marshal(pe); err == nil {
				if err := r.producer.Publish(pctx, queue.Message{Topic: r.cfg.EventTopic, Key: task.SessionID, Value: raw}); err != nil {
					r.logger.Debug("publish event to kafka failed", "err", err)
				}
			}
		}
	}
}

// finishCompleted 将运行更新为 completed 状态，写入输出、用量与步数，并记录 run.completed 事件。
func (r *Runtime) finishCompleted(ctx context.Context, task *agent.Task, run *session.Run, res *agent.RunResult) {
	run.Status = agent.RunStatusCompleted
	run.Output = res.Output
	run.Error = ""
	run.Usage = res.Usage
	run.CostUSD = res.CostUSD
	run.Steps = res.Steps
	if err := r.store.UpdateRun(ctx, run); err != nil {
		r.logger.Error("update run completed failed", "run_id", run.ID, "err", err)
	}
	r.persistEvent(ctx, task, agent.Event{
		Type: agent.EventRunCompleted,
		Payload: mustJSON(agent.RunCompletedPayload{
			Output:  res.Output,
			Usage:   res.Usage,
			CostUSD: res.CostUSD,
			Steps:   res.Steps,
		}),
	})
}

// finishFailed 将运行更新为 failed 状态，记录错误信息与错误码，并记录 run.failed 事件。
func (r *Runtime) finishFailed(ctx context.Context, task *agent.Task, run *session.Run, cause error, code string) {
	run.Status = agent.RunStatusFailed
	run.Error = cause.Error()
	if err := r.store.UpdateRun(ctx, run); err != nil {
		r.logger.Error("update run failed failed", "run_id", run.ID, "err", err)
	}
	r.persistEvent(ctx, task, agent.Event{
		Type:    agent.EventRunFailed,
		Payload: mustJSON(agent.RunFailedPayload{Error: cause.Error(), Code: code}),
	})
}

// finishCancelled 将运行更新为 cancelled 状态，可选写入已有结果的部分统计，并记录 run.cancelled 事件。
func (r *Runtime) finishCancelled(ctx context.Context, task *agent.Task, run *session.Run, reason string, res *agent.RunResult) {
	run.Status = agent.RunStatusCancelled
	if res != nil {
		run.Output = res.Output
		run.Usage = res.Usage
		run.CostUSD = res.CostUSD
		run.Steps = res.Steps
	}
	if err := r.store.UpdateRun(ctx, run); err != nil {
		r.logger.Error("update run cancelled failed", "run_id", run.ID, "err", err)
	}
	r.persistEvent(ctx, task, agent.Event{
		Type:    agent.EventRunCancelled,
		Payload: mustJSON(agent.RunCancelledPayload{Reason: reason}),
	})
}

// mergeBudget 以 DefaultBudget 为基础，用任务中非零的预算字段逐项覆盖，返回合并后的预算。
func (r *Runtime) mergeBudget(b agent.Budget) agent.Budget {
	out := r.cfg.DefaultBudget
	if b.MaxSteps > 0 {
		out.MaxSteps = b.MaxSteps
	}
	if b.MaxInputTokens > 0 {
		out.MaxInputTokens = b.MaxInputTokens
	}
	if b.MaxOutputTokens > 0 {
		out.MaxOutputTokens = b.MaxOutputTokens
	}
	if b.MaxCostUSD > 0 {
		out.MaxCostUSD = b.MaxCostUSD
	}
	if b.MaxDuration > 0 {
		out.MaxDuration = b.MaxDuration
	}
	return out
}

// loadSessionHistory 汇总会话内其他顶层运行的检查点消息作为历史（跳过子运行），最多保留最近 60 条，
// 并裁剪到以纯用户文本消息开头，避免拆分 tool_use/tool_result 配对；加载失败返回错误。
func (r *Runtime) loadSessionHistory(ctx context.Context, sessionID, currentRunID string) ([]llm.Message, error) {
	runs, err := r.store.ListRuns(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	var all []llm.Message
	for _, run := range runs {
		if run.ID == currentRunID || run.ParentRunID != "" {
			continue
		}
		cp, err := r.store.LoadCheckpoint(ctx, run.ID)
		if err != nil || cp == nil {
			continue
		}
		all = append(all, cp.Messages...)
	}
	const maxHistoryMessages = 60
	if len(all) > maxHistoryMessages {
		all = all[len(all)-maxHistoryMessages:]
	}
	// Start from a user text message so tool_use/tool_result pairs are never split.
	for i := 0; i < len(all); i++ {
		if all[i].Role == llm.RoleUser && isPureUserText(all[i]) {
			all = all[i:]
			break
		}
		if i == len(all)-1 {
			all = nil
		}
	}
	return all, nil
}

// isPureUserText 判断消息是否为非空的用户角色消息且不含工具结果块。
func isPureUserText(m llm.Message) bool {
	if m.Role != llm.RoleUser || len(m.Content) == 0 {
		return false
	}
	for _, b := range m.Content {
		if b.Type == llm.BlockToolResult {
			return false
		}
	}
	return true
}

// mustJSON 将值序列化为 JSON，序列化失败时忽略错误并返回 nil/部分结果。
func mustJSON(v any) json.RawMessage {
	raw, _ := json.Marshal(v)
	return raw
}
