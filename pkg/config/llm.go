package config

import "zvv/pkg/llm"

// ToLLM 将配置结构转换为 llm 包使用的 GatewayConfig；提供方缺失的 Type 与 BaseURL
// 会按名称（anthropic/openai/deepseek/qwen/kimi/moonshot/gemini）填充默认值。
func (c LLMConfig) ToLLM() llm.GatewayConfig {
	out := llm.GatewayConfig{
		DefaultModel: c.DefaultModel,
		Providers:    make(map[string]llm.ProviderConfig, len(c.Providers)),
		Models:       make(map[string]llm.ModelConfig, len(c.Models)),
		Fallbacks:    c.Fallbacks,
		Timeout:      c.Timeout.Std(),
		MaxRetries:   c.MaxRetries,
	}
	for name, p := range c.Providers {
		typ := p.Type
		if typ == "" {
			switch name {
			case "anthropic":
				typ = "anthropic"
			case "openai", "deepseek", "qwen", "kimi", "moonshot", "gemini":
				typ = "openai"
			default:
				typ = "openai"
			}
		}
		baseURL := p.BaseURL
		if baseURL == "" {
			switch name {
			case "anthropic":
				baseURL = "https://api.anthropic.com"
			case "openai":
				baseURL = "https://api.openai.com/v1"
			case "deepseek":
				baseURL = "https://api.deepseek.com/v1"
			case "qwen":
				baseURL = "https://dashscope.aliyuncs.com/compatible-mode/v1"
			case "kimi", "moonshot":
				baseURL = "https://api.moonshot.cn/v1"
			case "gemini":
				baseURL = "https://generativelanguage.googleapis.com/v1beta/openai"
			}
		}
		out.Providers[name] = llm.ProviderConfig{
			Type:    typ,
			BaseURL: baseURL,
			APIKey:  p.APIKey,
			Timeout: p.Timeout.Std(),
		}
	}
	for alias, m := range c.Models {
		out.Models[alias] = llm.ModelConfig{
			Provider:             m.Provider,
			Model:                m.Model,
			MaxTokens:            m.MaxTokens,
			InputCostPerMTok:     m.InputCostPerMTok,
			OutputCostPerMTok:    m.OutputCostPerMTok,
			CacheReadCostPerMTok: m.CacheReadCostPerMTok,
		}
	}
	return out
}
