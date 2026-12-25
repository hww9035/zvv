package config

import (
	"testing"

	"zvv/pkg/llm"
)

// TestToLLMInfersQwenKimiGeminiDefaults 验证仅填供应商名时能推断出 OpenAI 兼容类型与默认 BaseURL。
func TestToLLMInfersQwenKimiGeminiDefaults(t *testing.T) {
	c := LLMConfig{
		Providers: map[string]ProviderConfig{
			"qwen":     {},
			"kimi":     {},
			"moonshot": {},
			"gemini":   {},
		},
	}
	out := c.ToLLM()
	want := map[string]string{
		"qwen":     "https://dashscope.aliyuncs.com/compatible-mode/v1",
		"kimi":     "https://api.moonshot.cn/v1",
		"moonshot": "https://api.moonshot.cn/v1",
		"gemini":   "https://generativelanguage.googleapis.com/v1beta/openai",
	}
	for name, baseURL := range want {
		p := out.Providers[name]
		if p.Type != "openai" {
			t.Errorf("provider %s: type = %q, want openai", name, p.Type)
		}
		if p.BaseURL != baseURL {
			t.Errorf("provider %s: base_url = %q, want %q", name, p.BaseURL, baseURL)
		}
	}
}

// TestDefaultLLMGatewaySupportsNewProviders 验证默认配置可构建网关，且 Qwen/Kimi/Gemini 模型别名能正确路由。
func TestDefaultLLMGatewaySupportsNewProviders(t *testing.T) {
	gc := Default().LLM.ToLLM()
	g, err := llm.NewGateway(gc, nil)
	if err != nil {
		t.Fatalf("NewGateway: %v", err)
	}
	cases := map[string]string{
		"deepseek-flash":        "deepseek",
		"deepseek-v4-pro":       "deepseek",
		"qwen-max":              "qwen",
		"qwen-plus":             "qwen",
		"qwen-turbo":            "qwen",
		"kimi-k2-turbo-preview": "kimi",
		"moonshot-v1-8k":        "kimi",
		"gemini-2.5-pro":        "gemini",
		"gemini-2.5-flash":      "gemini",
	}
	for model, wantProvider := range cases {
		r, err := g.Route(model)
		if err != nil {
			t.Errorf("Route(%q): %v", model, err)
			continue
		}
		if r.Provider != wantProvider {
			t.Errorf("Route(%q): provider = %q, want %q", model, r.Provider, wantProvider)
		}
		if r.UpstreamModel != model {
			t.Errorf("Route(%q): upstream = %q, want %q", model, r.UpstreamModel, model)
		}
	}
}

// TestDefaultAPIKeyEnvAliases 验证 Qwen/Kimi/Gemini 同时支持各自的备用密钥环境变量名。
func TestDefaultAPIKeyEnvAliases(t *testing.T) {
	t.Setenv("DASHSCOPE_API_KEY", "")
	t.Setenv("QWEN_API_KEY", "qwen-key")
	t.Setenv("MOONSHOT_API_KEY", "")
	t.Setenv("KIMI_API_KEY", "kimi-key")
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "gemini-key")

	providers := Default().LLM.Providers
	if got := providers["qwen"].APIKey; got != "qwen-key" {
		t.Errorf("qwen api key = %q, want qwen-key", got)
	}
	if got := providers["kimi"].APIKey; got != "kimi-key" {
		t.Errorf("kimi api key = %q, want kimi-key", got)
	}
	if got := providers["gemini"].APIKey; got != "gemini-key" {
		t.Errorf("gemini api key = %q, want gemini-key", got)
	}
}
