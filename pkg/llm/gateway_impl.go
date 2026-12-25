package llm

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"sort"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

// ProviderConfig 是单个供应商实例的连接与协议配置。
type ProviderConfig struct {
	Type    string        // 协议类型：anthropic / openai / openai-compatible / deepseek（Qwen/Kimi/Gemini 等兼容供应商用 openai）
	BaseURL string        // API 基址，为空时使用该类型默认地址
	APIKey  string        // API 密钥
	Timeout time.Duration // 供应商自身请求超时，<=0 表示不设
}

// ModelConfig 是单个模型别名的路由与定价配置。
type ModelConfig struct {
	Provider             string  // 引用 Providers 中的供应商名
	Model                string  // 上游实际模型名，为空时使用别名本身
	MaxTokens            int     // 默认输出 token 上限，<=0 时网关取 8192
	InputCostPerMTok     float64 // 每百万输入 token 费用（美元）
	OutputCostPerMTok    float64 // 每百万输出 token 费用（美元）
	CacheReadCostPerMTok float64 // 每百万缓存命中输入 token 费用（美元）
}

// GatewayConfig 是构建网关的完整配置。
type GatewayConfig struct {
	DefaultModel string                    // 默认模型别名，为空时取 Models 中字典序最小者
	Providers    map[string]ProviderConfig // 供应商名到配置的映射
	Models       map[string]ModelConfig    // 模型别名到配置的映射
	Fallbacks    map[string][]string       // 模型别名到备用模型别名列表（按序降级）
	Timeout      time.Duration             // 单次上游调用超时，<=0 时默认 2 分钟
	MaxRetries   int                       // 单路由最大重试次数（<0 按 0 处理）
}

// GatewayImpl 是 Gateway 的默认实现，负责多供应商路由、fallback、重试、熔断、计费与观测。
//
// 一次请求的模型选择与回退流程：
//  1. 请求体 Request.Model（为空则取 cfg.DefaultModel）经 resolve 解析为主路由 ModelRoute
//     （供应商、上游模型名、默认 MaxTokens 与计费单价）；
//  2. candidates 以主路由为首，按 Fallbacks[主模型别名] 的顺序追加备用路由（去重、跳过无效项）；
//  3. 按候选顺序逐个尝试：供应商熔断器打开则直接跳过该路由；
//     - Chat 非流式在单个路由内用 chatWithRetry 对可重试错误重试（指数退避），失败后才换下一个候选；
//     - ChatStream 只对“建立流”阶段失败切换到下一个候选；流一旦建立成功不再重试或回退，
//     后续流内错误以 StreamError 事件传递；
//  4. 全部候选失败时返回最后一次错误；成功后把响应 Model 改写为实际命中路由的模型别名
//     （若发生 fallback，这里是备用模型别名而非最初请求的模型），并按命中路由单价计算 CostUSD。
type GatewayImpl struct {
	cfg       GatewayConfig           // 生效配置（已填充默认值）
	providers map[string]Provider     // 供应商名到适配器实例
	logger    *slog.Logger            // 日志器
	breakers  map[string]*breaker     // 供应商名到熔断器
	tracer    trace.Tracer            // OTel tracer
	tokens    metric.Int64Counter     // token 计数（llm.tokens）
	cost      metric.Float64Counter   // 费用计数（llm.cost_usd）
	latency   metric.Float64Histogram // 请求耗时直方图（llm.request.duration_ms）
}

// NewGateway 校验配置并创建网关实例，为各供应商初始化适配器与熔断器并注册 OTel 指标；
// 供应商类型未知、模型引用未知供应商或指标创建失败（仅告警）时按以下规则处理：
// 前两类返回错误，指标失败仅记录告警并置为 nil。
func NewGateway(cfg GatewayConfig, logger *slog.Logger) (*GatewayImpl, error) {
	if logger == nil {
		logger = slog.Default()
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 2 * time.Minute
	}
	if cfg.MaxRetries < 0 {
		cfg.MaxRetries = 0
	}
	if cfg.DefaultModel == "" && len(cfg.Models) > 0 {
		names := make([]string, 0, len(cfg.Models))
		for name := range cfg.Models {
			names = append(names, name)
		}
		sort.Strings(names)
		cfg.DefaultModel = names[0]
	}

	g := &GatewayImpl{
		cfg:       cfg,
		providers: make(map[string]Provider, len(cfg.Providers)),
		logger:    logger,
		breakers:  make(map[string]*breaker, len(cfg.Providers)),
	}
	for name, pc := range cfg.Providers {
		switch pc.Type {
		case "anthropic":
			g.providers[name] = NewAnthropicProvider(name, pc)
		case "openai", "openai-compatible", "deepseek":
			g.providers[name] = NewOpenAIProvider(name, pc)
		default:
			return nil, fmt.Errorf("llm: unknown provider type %q for %q", pc.Type, name)
		}
		// 每个供应商独立熔断器：连续失败 5 次熔断 30 秒
		g.breakers[name] = newBreaker(5, 30*time.Second)
	}
	for alias, mc := range cfg.Models {
		if _, ok := g.providers[mc.Provider]; !ok {
			return nil, fmt.Errorf("llm: model %q references unknown provider %q", alias, mc.Provider)
		}
	}

	g.tracer = otel.Tracer("zvv/llm")
	meter := otel.Meter("zvv/llm")
	var err error
	if g.tokens, err = meter.Int64Counter("llm.tokens"); err != nil {
		g.logger.Warn("create llm.tokens metric failed", "err", err)
	}
	if g.cost, err = meter.Float64Counter("llm.cost_usd"); err != nil {
		g.logger.Warn("create llm.cost_usd metric failed", "err", err)
	}
	if g.latency, err = meter.Float64Histogram("llm.request.duration_ms"); err != nil {
		g.logger.Warn("create llm.request.duration_ms metric failed", "err", err)
	}
	return g, nil
}

// DefaultModel 返回默认模型别名。
func (g *GatewayImpl) DefaultModel() string { return g.cfg.DefaultModel }

// Models 返回全部已配置模型别名（字典序排序）。
func (g *GatewayImpl) Models() []string {
	out := make([]string, 0, len(g.cfg.Models))
	for name := range g.cfg.Models {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// resolve 将模型名解析为 ModelRoute：空名取默认模型；优先匹配 Models 别名；
// 未命中时按 "provider/model" 形式拆分，若 model 部分也是已知别名且同属该 provider 则复用其定价配置。
// 未知模型或未知供应商返回错误；MaxTokens<=0 时取 8192。
//
// 解析步骤：
//  1. model 为空 → 使用 cfg.DefaultModel（NewGateway 时已保证非空，除非 Models 也为空）；
//  2. 先按别名精确查 Models 表 —— 这是最常见的路径（如 "deepseek-flash"、"qwen-plus"）；
//  3. 查不到时按 "<provider>/<upstream>" 拆分：provider 必须已配置；
//     若 upstream 恰好也是别名且其 Provider 与显式前缀一致，则沿用该别名的定价/上限配置，
//     否则使用零定价的临时路由（仍可调用，但不计入费用）；
//  4. 校验最终 Provider 存在，Model 为空时回退为请求名本身，MaxTokens<=0 时默认 8192；
//  5. 返回的 ModelRoute.Model 是该路由的对外别名（resolve 入参，可能是主模型或 fallback 别名，
//     用于响应回填与指标标签），真正发给供应商的是 UpstreamModel。
func (g *GatewayImpl) resolve(model string) (ModelRoute, error) {
	// 1. 未指定模型时使用默认模型。
	if model == "" {
		model = g.cfg.DefaultModel
	}
	alias := model
	mc, ok := g.cfg.Models[alias]
	if !ok {
		// 2. 别名未命中，尝试解析 "provider/model" 形式。
		i := strings.Index(model, "/")
		if i <= 0 {
			return ModelRoute{}, fmt.Errorf("llm: unknown model %q", model)
		}
		prov, upstream := model[:i], model[i+1:]
		if _, ok := g.providers[prov]; !ok {
			return ModelRoute{}, fmt.Errorf("llm: unknown provider %q in model %q", prov, model)
		}
		// 若 upstream 是同供应商下的已知别名，复用其定价/MaxTokens；否则按未知上游模型处理。
		if known, ok := g.cfg.Models[upstream]; ok && known.Provider == prov {
			mc = known
		} else {
			mc = ModelConfig{Provider: prov, Model: upstream}
		}
		mc.Model = upstream
	}
	if _, ok := g.providers[mc.Provider]; !ok {
		return ModelRoute{}, fmt.Errorf("llm: model %q references unknown provider %q", alias, mc.Provider)
	}
	if mc.Model == "" {
		mc.Model = alias
	}
	if mc.MaxTokens <= 0 {
		mc.MaxTokens = 8192
	}
	return ModelRoute{
		Model:                alias,
		Provider:             mc.Provider,
		UpstreamModel:        mc.Model,
		MaxTokens:            mc.MaxTokens,
		InputCostPerMTok:     mc.InputCostPerMTok,
		OutputCostPerMTok:    mc.OutputCostPerMTok,
		CacheReadCostPerMTok: mc.CacheReadCostPerMTok,
	}, nil
}

// Route 解析模型名为路由信息，语义同 resolve（供接口对外暴露）。
func (g *GatewayImpl) Route(model string) (ModelRoute, error) {
	return g.resolve(model)
}

// candidates 返回主路由及其 fallback 路由（去重、跳过无效项并告警）；
// 主路由解析失败时返回 nil。
//
// 候选链规则：Fallbacks 仅按“主路由的别名”（即 resolve 后的 primary.Model，
// 例如请求 "qwen/qwen-plus" 时也是 "qwen/qwen-plus"）查找，不会递归展开备用路由自身的 fallback；
// 重复别名与解析失败的备用项会被跳过（后者记录 Warn 日志），顺序即尝试顺序。
func (g *GatewayImpl) candidates(model string) []ModelRoute {
	primary, err := g.resolve(model)
	if err != nil {
		return nil
	}
	out := []ModelRoute{primary}
	seen := map[string]bool{primary.Model: true}
	for _, fb := range g.cfg.Fallbacks[primary.Model] {
		if seen[fb] {
			continue
		}
		route, err := g.resolve(fb)
		if err != nil {
			g.logger.Warn("skip invalid fallback model", "primary", primary.Model, "fallback", fb, "err", err)
			continue
		}
		seen[fb] = true
		out = append(out, route)
	}
	return out
}

// Chat 发起非流式对话：按候选路由顺序尝试，每路由经熔断检查后带重试调用，
// 成功后回填模型名与费用并记录指标；某路由失败则继续尝试下一个 fallback（ctx 取消时立即终止）。
func (g *GatewayImpl) Chat(ctx context.Context, req *Request) (*Response, error) {
	if req == nil {
		return nil, errors.New("llm: nil request")
	}
	cands := g.candidates(req.Model)
	if len(cands) == 0 {
		return nil, fmt.Errorf("llm: no model available for %q", req.Model)
	}

	var lastErr error
	// 按候选链顺序逐个路由尝试：主模型 → fallback 1 → fallback 2 → ...
	for _, route := range cands {
		// 熔断检查：该供应商处于熔断冷却期时跳过本路由，直接尝试下一个候选。
		br := g.breakers[route.Provider]
		if br != nil && !br.allow() {
			lastErr = fmt.Errorf("llm: provider %s circuit open", route.Provider)
			continue
		}
		callCtx, span := g.tracer.Start(ctx, "llm.chat",
			trace.WithAttributes(
				attribute.String("llm.model", route.Model),
				attribute.String("llm.provider", route.Provider),
				attribute.String("llm.upstream_model", route.UpstreamModel),
				attribute.String("zvv.session_id", req.Metadata.SessionID),
				attribute.String("zvv.run_id", req.Metadata.RunID),
			))
		// 复制请求：把别名替换为当前路由的上游模型名，并在未指定 MaxTokens 时填入路由默认上限。
		reqCopy := *req
		reqCopy.Model = route.UpstreamModel
		if reqCopy.MaxTokens <= 0 {
			reqCopy.MaxTokens = route.MaxTokens
		}
		// 当前路由内先做重试（MaxRetries 次，指数退避）；全部失败才进入下一个候选。
		start := time.Now()
		resp, err := g.chatWithRetry(callCtx, route, &reqCopy)
		if err == nil {
			// 成功：刷新熔断状态，回填当前命中路由的模型别名与按本路由单价计算的费用，记录指标后返回。
			if br != nil {
				br.success()
			}
			resp.Model = route.Model
			resp.CostUSD = route.CostUSD(resp.Usage)
			g.record(callCtx, route, resp, time.Since(start))
			span.End()
			return resp, nil
		}
		lastErr = err
		span.RecordError(err)
		span.End()
		// 仅可重试错误（408/409/429/5xx、网络错误）计入熔断失败，4xx 参数错误不触发熔断。
		if br != nil && isRetryable(err) {
			br.failure()
		}
		// 上游请求 ctx 已取消/超时则不再尝试后续候选，直接返回。
		if ctx.Err() != nil {
			break
		}
		g.logger.Warn("llm chat attempt failed", "model", route.Model, "provider", route.Provider, "err", err)
	}
	return nil, fmt.Errorf("llm: chat failed: %w", lastErr)
}

// chatWithRetry 对单个路由执行非流式调用，按配置重试可重试错误，
// 每次尝试独立套用配置超时，重试间隔使用指数退避加抖动。
func (g *GatewayImpl) chatWithRetry(ctx context.Context, route ModelRoute, req *Request) (*Response, error) {
	p := g.providers[route.Provider]
	attempts := g.cfg.MaxRetries + 1 // 首次调用 + MaxRetries 次重试
	var lastErr error
	// 只在同一路由内重试；不跨路由（跨路由由调用方 Chat/ChatStream 的候选循环负责）。
	for i := 0; i < attempts; i++ {
		// 每次尝试独立套用单次调用超时（cfg.Timeout），避免重试共享剩余预算。
		callCtx, cancel := context.WithTimeout(ctx, g.cfg.Timeout)
		resp, err := p.Chat(callCtx, req)
		cancel()
		if err == nil {
			return resp, nil
		}
		lastErr = err
		// 不可重试错误（如 4xx 参数错误、ctx 取消）或已是最后一次尝试：立即返回，交给候选循环决定是否 fallback。
		if !isRetryable(err) || i == attempts-1 {
			break
		}
		// 指数退避 + 抖动等待；若等待期间 ctx 结束则提前返回。
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(backoffDelay(i)):
		}
	}
	return nil, lastErr
}

// ChatStream 发起流式对话：按候选路由顺序尝试建立流，跳过熔断中的供应商；
// 建立成功返回统一事件通道（由后台 goroutine 回填模型/费用并转发事件、结束时关闭），
// 并在事件流结束时记录指标；不会对已建立的流做重试。
func (g *GatewayImpl) ChatStream(ctx context.Context, req *Request) (<-chan StreamEvent, error) {
	if req == nil {
		return nil, errors.New("llm: nil request")
	}
	cands := g.candidates(req.Model)
	if len(cands) == 0 {
		return nil, fmt.Errorf("llm: no model available for %q", req.Model)
	}

	var lastErr error
	// 按候选链顺序尝试“建立流”：主模型 → fallback 1 → ...；本层不做路由内重试。
	for _, route := range cands {
		// 熔断检查：供应商处于熔断冷却期则跳过该候选。
		br := g.breakers[route.Provider]
		if br != nil && !br.allow() {
			lastErr = fmt.Errorf("llm: provider %s circuit open", route.Provider)
			continue
		}
		// 复制请求并替换为当前路由的上游模型名与默认 MaxTokens。
		reqCopy := *req
		reqCopy.Model = route.UpstreamModel
		if reqCopy.MaxTokens <= 0 {
			reqCopy.MaxTokens = route.MaxTokens
		}
		// 仅在“建立流”（拿到首个 channel 之前）失败时切换下一个候选；
		// 一旦返回 channel，后续流内错误会以 StreamError 事件透传，不再重试或 fallback。
		in, err := g.providers[route.Provider].ChatStream(ctx, &reqCopy)
		if err != nil {
			lastErr = err
			if br != nil && isRetryable(err) {
				br.failure()
			}
			if ctx.Err() != nil {
				break
			}
			g.logger.Warn("llm stream attempt failed", "model", route.Model, "provider", route.Provider, "err", err)
			continue
		}
		// 流已建立：记录熔断成功，启动后台转发 goroutine 并立即返回事件通道。
		if br != nil {
			br.success()
		}
		streamCtx, span := g.tracer.Start(ctx, "llm.chat_stream",
			trace.WithAttributes(
				attribute.String("llm.model", route.Model),
				attribute.String("llm.provider", route.Provider),
				attribute.String("zvv.session_id", req.Metadata.SessionID),
				attribute.String("zvv.run_id", req.Metadata.RunID),
			))
		out := make(chan StreamEvent, 32)
		go g.wrapStream(streamCtx, route, in, out, span, time.Now())
		return out, nil
	}
	return nil, fmt.Errorf("llm: stream failed: %w", lastErr)
}

// wrapStream 在后台转发 provider 流式事件到 out：为携带 Response 的事件回填模型名与费用并记录指标，
// 记录错误事件到 span，结束后关闭 out 与 span；ctx 取消时直接退出。
func (g *GatewayImpl) wrapStream(ctx context.Context, route ModelRoute, in <-chan StreamEvent, out chan<- StreamEvent, span trace.Span, start time.Time) {
	defer close(out)
	defer span.End()
	for ev := range in {
		// 携带完整 Response 的事件（通常为 StreamMessageEnd）按该路由单价计算一次费用，
		// 并把响应里的模型名改写为实际命中路由的别名（fallback 时为备用模型别名）。
		if ev.Response != nil {
			ev.Response.Model = route.Model
			ev.Response.CostUSD = route.CostUSD(ev.Response.Usage)
			g.record(ctx, route, ev.Response, time.Since(start))
		}
		if ev.Type == StreamError && ev.Err != nil {
			span.RecordError(ev.Err)
		}
		// 向消费方转发事件；消费方 ctx 取消时直接退出（defer 会关闭 out 与 span）。
		select {
		case out <- ev:
		case <-ctx.Done():
			return
		}
	}
}

// record 将一次请求的 token、费用、耗时写入 OTel span 属性、指标与 debug 日志；
// 未成功创建的指标为 nil 时跳过对应记录。
func (g *GatewayImpl) record(ctx context.Context, route ModelRoute, resp *Response, dur time.Duration) {
	span := trace.SpanFromContext(ctx)
	span.SetAttributes(
		attribute.Int("llm.input_tokens", resp.Usage.InputTokens),
		attribute.Int("llm.output_tokens", resp.Usage.OutputTokens),
		attribute.Int("llm.cache_read_tokens", resp.Usage.CacheReadTokens),
		attribute.Float64("llm.cost_usd", resp.CostUSD),
		attribute.String("llm.stop_reason", resp.StopReason),
	)
	baseAttrs := metric.WithAttributes(
		attribute.String("provider", route.Provider),
		attribute.String("model", route.Model),
	)
	if g.tokens != nil {
		g.tokens.Add(ctx, int64(resp.Usage.InputTokens), metric.WithAttributes(
			attribute.String("provider", route.Provider),
			attribute.String("model", route.Model),
			attribute.String("type", "input"),
		))
		g.tokens.Add(ctx, int64(resp.Usage.OutputTokens), metric.WithAttributes(
			attribute.String("provider", route.Provider),
			attribute.String("model", route.Model),
			attribute.String("type", "output"),
		))
		if resp.Usage.CacheReadTokens > 0 {
			g.tokens.Add(ctx, int64(resp.Usage.CacheReadTokens), metric.WithAttributes(
				attribute.String("provider", route.Provider),
				attribute.String("model", route.Model),
				attribute.String("type", "cache_read"),
			))
		}
	}
	if g.cost != nil && resp.CostUSD > 0 {
		g.cost.Add(ctx, resp.CostUSD, baseAttrs)
	}
	if g.latency != nil {
		g.latency.Record(ctx, float64(dur.Milliseconds()), baseAttrs)
	}
	g.logger.Debug("llm usage",
		"model", route.Model,
		"provider", route.Provider,
		"input_tokens", resp.Usage.InputTokens,
		"output_tokens", resp.Usage.OutputTokens,
		"cache_read_tokens", resp.Usage.CacheReadTokens,
		"cost_usd", resp.CostUSD,
		"duration_ms", dur.Milliseconds(),
	)
}

// backoffDelay 计算第 attempt 次重试的等待时间：200ms 起指数增长、上限 5s，再叠加 0~100ms 抖动。
func backoffDelay(attempt int) time.Duration {
	base := 200 * time.Millisecond << attempt
	if base > 5*time.Second {
		base = 5 * time.Second
	}
	jitter := time.Duration(rand.Int64N(int64(100 * time.Millisecond)))
	return base + jitter
}

// breaker 是按供应商维度的简易熔断器：连续失败达到阈值后在冷却期内拒绝请求。
type breaker struct {
	mu           sync.Mutex    // 保护以下字段
	failures     int           // 连续失败次数（成功时清零）
	threshold    int           // 触发熔断的失败次数阈值
	openUntil    time.Time     // 熔断截止时间，零值表示未熔断
	openDuration time.Duration // 熔断冷却时长
}

// newBreaker 创建失败阈值为 threshold、冷却时长为 openDuration 的熔断器。
func newBreaker(threshold int, openDuration time.Duration) *breaker {
	return &breaker{threshold: threshold, openDuration: openDuration}
}

// allow 判断是否允许发起请求。冷却期已过时放行并进入半开状态：
// 将失败计数置为 threshold-1，使下一次失败立即重新熔断。
func (b *breaker) allow() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.openUntil.IsZero() {
		return true
	}
	if time.Now().After(b.openUntil) {
		b.openUntil = time.Time{}
		b.failures = b.threshold - 1
		return true
	}
	return false
}

// success 记录一次成功，清零失败计数并解除熔断。
func (b *breaker) success() {
	b.mu.Lock()
	b.failures = 0
	b.openUntil = time.Time{}
	b.mu.Unlock()
}

// failure 记录一次失败，失败次数达到阈值时开启熔断并设置冷却截止时间。
func (b *breaker) failure() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.failures++
	if b.failures >= b.threshold {
		b.openUntil = time.Now().Add(b.openDuration)
	}
}
