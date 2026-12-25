package llm

import "context"

// Provider 是单个模型供应商（协议适配器）需实现的接口。
type Provider interface {
	// Name 返回该供应商实例的配置名。
	Name() string
	// Chat 发起非流式对话并返回完整响应。
	Chat(ctx context.Context, req *Request) (*Response, error)
	// ChatStream 发起流式对话；返回的 channel 会在流结束或出错后关闭。
	ChatStream(ctx context.Context, req *Request) (<-chan StreamEvent, error)
}

// Gateway 是对外暴露的统一模型网关接口，负责路由、降级、重试与计费。
type Gateway interface {
	// Chat 发起非流式对话，按路由与 fallback 列表依次尝试。
	Chat(ctx context.Context, req *Request) (*Response, error)
	// ChatStream 发起流式对话，返回统一流式事件通道。
	ChatStream(ctx context.Context, req *Request) (<-chan StreamEvent, error)
	// DefaultModel 返回默认模型别名。
	DefaultModel() string
	// Models 返回已配置的全部模型别名（已排序）。
	Models() []string
	// Route 解析模型名（别名或 provider/model 形式）为路由信息。
	Route(model string) (ModelRoute, error)
}

// ModelRoute 描述一个可实际调用的模型路由及其计费参数。
type ModelRoute struct {
	Model                string  // 对外暴露的模型名（配置别名或原始请求名）
	Provider             string  // 目标供应商配置名
	UpstreamModel        string  // 传给供应商上游的实际模型名
	MaxTokens            int     // 请求未指定 MaxTokens 时使用的默认上限
	InputCostPerMTok     float64 // 每百万输入 token（非缓存部分）费用，美元
	OutputCostPerMTok    float64 // 每百万输出 token 费用，美元
	CacheReadCostPerMTok float64 // 每百万缓存命中输入 token 费用，美元
}

// CostUSD 按路由单价计算一次用量的费用（美元）。
// 输入 token 中缓存命中部分按 CacheReadCostPerMTok 计价，其余按 InputCostPerMTok 计价。
func (r ModelRoute) CostUSD(u Usage) float64 {
	in := u.InputTokens - u.CacheReadTokens
	if in < 0 {
		in = 0
	}
	cost := float64(in) / 1e6 * r.InputCostPerMTok
	cost += float64(u.OutputTokens) / 1e6 * r.OutputCostPerMTok
	cost += float64(u.CacheReadTokens) / 1e6 * r.CacheReadCostPerMTok
	return cost
}
