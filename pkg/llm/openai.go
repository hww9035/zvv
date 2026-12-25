package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// OpenAIProvider speaks the OpenAI Chat Completions protocol and is also used
// for OpenAI-compatible providers such as DeepSeek.
// 对接 OpenAI Chat Completions 协议（/chat/completions），也用于 DeepSeek 等兼容供应商。
type OpenAIProvider struct {
	name     string        // 供应商配置名，用于错误与日志标识
	baseURL  string        // API 基址，默认 https://api.openai.com/v1
	apiKey   string        // API 密钥，通过 Bearer Authorization 头发送
	timeout  time.Duration // 单次非流式请求超时，<=0 表示不额外设超时
	client   *http.Client  // HTTP 客户端
	official bool          // 是否为官方 api.openai.com（其新模型使用 max_completion_tokens 字段）
}

// NewOpenAIProvider 根据配置创建 OpenAI 兼容供应商实例；BaseURL 为空时使用官方地址。
func NewOpenAIProvider(name string, cfg ProviderConfig) *OpenAIProvider {
	base := strings.TrimRight(cfg.BaseURL, "/")
	if base == "" {
		base = "https://api.openai.com/v1"
	}
	return &OpenAIProvider{
		name:     name,
		baseURL:  base,
		apiKey:   cfg.APIKey,
		timeout:  cfg.Timeout,
		client:   &http.Client{},
		official: strings.Contains(base, "api.openai.com"),
	}
}

// Name 返回供应商配置名。
func (p *OpenAIProvider) Name() string { return p.name }

// setHeaders 设置请求头：Content-Type 与 Bearer 鉴权。
func (p *OpenAIProvider) setHeaders(r *http.Request) {
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer "+p.apiKey)
}

// withTimeout 在配置了超时时返回带超时的 context，否则返回可取消的派生 context。
func (p *OpenAIProvider) withTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if p.timeout > 0 {
		return context.WithTimeout(ctx, p.timeout)
	}
	return context.WithCancel(ctx)
}

// oaRequest 是 OpenAI Chat Completions 请求体结构。
type oaRequest struct {
	Model               string           `json:"model"`
	Messages            []oaMessage      `json:"messages"`
	Tools               []oaTool         `json:"tools,omitempty"`
	MaxTokens           int              `json:"max_tokens,omitempty"`            // 兼容供应商使用的输出上限字段
	MaxCompletionTokens int              `json:"max_completion_tokens,omitempty"` // 官方 API 使用的输出上限字段
	Temperature         *float64         `json:"temperature,omitempty"`
	Stop                []string         `json:"stop,omitempty"`
	Stream              bool             `json:"stream,omitempty"`
	StreamOptions       *oaStreamOptions `json:"stream_options,omitempty"`
}

// oaStreamOptions 流式请求选项，启用 include_usage 以便末尾 chunk 返回用量。
type oaStreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

// oaMessage 是 OpenAI 协议中的单条消息，content 可为字符串或空。
type oaMessage struct {
	Role       string       `json:"role"`
	Content    any          `json:"content,omitempty"`
	ToolCalls  []oaToolCall `json:"tool_calls,omitempty"`
	ToolCallID string       `json:"tool_call_id,omitempty"`
}

// oaToolCall 表示助手发起的一个函数工具调用。
type oaToolCall struct {
	ID       string         `json:"id"`
	Type     string         `json:"type"`
	Function oaFunctionCall `json:"function"`
}

// oaFunctionCall 是工具调用的函数名与参数 JSON 字符串。
type oaFunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// oaTool 是请求中声明的一个工具，Type 固定为 "function"。
type oaTool struct {
	Type     string    `json:"type"`
	Function oaToolDef `json:"function"`
}

// oaToolDef 是工具的函数定义：名称、说明与参数 JSON Schema。
type oaToolDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters"`
}

// buildBody 将统一 Request 映射为 OpenAI Chat Completions 请求体 JSON。
// 处理要点：system 消息合并为一条前置 system 消息；助手 tool_use 转为 tool_calls；
// 工具结果转为 role=tool 消息；按是否为官方 API 选择 max_tokens 或 max_completion_tokens；
// 流式时开启 stream_options.include_usage。
func (p *OpenAIProvider) buildBody(req *Request, stream bool) ([]byte, error) {
	var systemParts []string
	if strings.TrimSpace(req.System) != "" {
		systemParts = append(systemParts, req.System)
	}
	messages := make([]oaMessage, 0, len(req.Messages)+1)

	for _, m := range req.Messages {
		if m.Role == RoleSystem {
			if t := textOf(m.Content); t != "" {
				systemParts = append(systemParts, t)
			}
			continue
		}
		if m.Role == RoleAssistant {
			msg := oaMessage{Role: "assistant"}
			var texts []string
			for _, b := range m.Content {
				switch b.Type {
				case BlockText:
					if b.Text != "" {
						texts = append(texts, b.Text)
					}
				case BlockToolUse:
					args := b.Input
					if len(args) == 0 || !json.Valid(args) {
						args = json.RawMessage(`{}`)
					}
					msg.ToolCalls = append(msg.ToolCalls, oaToolCall{
						ID:       b.ToolUseID,
						Type:     "function",
						Function: oaFunctionCall{Name: b.ToolName, Arguments: string(args)},
					})
				}
			}
			if len(texts) > 0 {
				msg.Content = strings.Join(texts, "\n")
			}
			// 无文本也无工具调用的助手消息直接跳过
			if msg.Content == nil && len(msg.ToolCalls) == 0 {
				continue
			}
			messages = append(messages, msg)
			continue
		}

		// user / tool messages
		var texts []string
		for _, b := range m.Content {
			switch b.Type {
			case BlockToolResult:
				content := b.Content
				if content == "" {
					content = "(empty)"
				}
				if b.IsError {
					content = "[ERROR] " + content
				}
				messages = append(messages, oaMessage{Role: "tool", ToolCallID: b.ToolUseID, Content: content})
			case BlockText:
				if m.Role == RoleTool {
					content := b.Text
					if content == "" {
						content = "(empty)"
					}
					messages = append(messages, oaMessage{Role: "tool", ToolCallID: b.ToolUseID, Content: content})
				} else if b.Text != "" {
					texts = append(texts, b.Text)
				}
			}
		}
		if len(texts) > 0 {
			messages = append(messages, oaMessage{Role: "user", Content: strings.Join(texts, "\n")})
		}
	}

	// 系统消息统一前置到对话开头
	if len(systemParts) > 0 {
		messages = append([]oaMessage{{Role: "system", Content: strings.Join(systemParts, "\n\n")}}, messages...)
	}

	out := oaRequest{
		Model:       req.Model,
		Messages:    messages,
		Temperature: req.Temperature,
		Stop:        req.StopSequences,
		Stream:      stream,
	}
	if len(req.Tools) > 0 {
		out.Tools = make([]oaTool, 0, len(req.Tools))
		for _, t := range req.Tools {
			schema := t.InputSchema
			if len(schema) == 0 || !json.Valid(schema) {
				schema = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			out.Tools = append(out.Tools, oaTool{
				Type:     "function",
				Function: oaToolDef{Name: t.Name, Description: t.Description, Parameters: schema},
			})
		}
	}
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = 4096
	}
	if p.official {
		out.MaxCompletionTokens = maxTokens
	} else {
		out.MaxTokens = maxTokens
	}
	if stream {
		out.StreamOptions = &oaStreamOptions{IncludeUsage: true}
	}
	return json.Marshal(out)
}

// oaUsage 是 OpenAI 原始 usage 结构，兼容官方 prompt_tokens_details.cached_tokens
// 与 DeepSeek 的 prompt_cache_hit_tokens 两种缓存命中字段。
type oaUsage struct {
	PromptTokens        int `json:"prompt_tokens"`
	CompletionTokens    int `json:"completion_tokens"`
	PromptTokensDetails struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	PromptCacheHitTokens int `json:"prompt_cache_hit_tokens"`
}

// toUsage 将 OpenAI usage 归一化为统一 Usage：缓存命中数优先取 cached_tokens，
// 为 0 时回退到 prompt_cache_hit_tokens；InputTokens 为 prompt_tokens 总数。
func (u oaUsage) toUsage() Usage {
	cached := u.PromptTokensDetails.CachedTokens
	if cached == 0 {
		cached = u.PromptCacheHitTokens
	}
	return Usage{
		InputTokens:     u.PromptTokens,
		OutputTokens:    u.CompletionTokens,
		CacheReadTokens: cached,
	}
}

// mapOpenAIStop 将 OpenAI finish_reason 映射为统一的 StopReason 常量，未知原因原样返回。
func mapOpenAIStop(reason string) string {
	switch reason {
	case "stop", "":
		return StopReasonEndTurn
	case "tool_calls", "function_call":
		return StopReasonToolUse
	case "length":
		return StopReasonMaxTokens
	case "content_filter":
		return StopReasonRefusal
	default:
		return reason
	}
}

// oaResponse 是 OpenAI 非流式 /chat/completions 的响应结构，仅使用第一个 choice。
type oaResponse struct {
	ID      string `json:"id"`
	Model   string `json:"model"`
	Choices []struct {
		Message struct {
			Role             string       `json:"role"`
			Content          *string      `json:"content"`
			ReasoningContent string       `json:"reasoning_content"` // DeepSeek 等推理模型的思考内容
			ToolCalls        []oaToolCall `json:"tool_calls"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage oaUsage `json:"usage"`
}

// convertOpenAIResponse 将 OpenAI 响应转换为统一 Response；
// choices 为空返回错误，思考内容转 ThinkingBlock，工具参数经 parseToolInput 解析。
func convertOpenAIResponse(w *oaResponse) (*Response, error) {
	if len(w.Choices) == 0 {
		return nil, fmt.Errorf("openai: empty choices")
	}
	c := w.Choices[0]
	resp := &Response{
		ID:         w.ID,
		Model:      w.Model,
		StopReason: mapOpenAIStop(c.FinishReason),
		Usage:      w.Usage.toUsage(),
	}
	if c.Message.ReasoningContent != "" {
		resp.Content = append(resp.Content, ThinkingBlock(c.Message.ReasoningContent, ""))
	}
	if c.Message.Content != nil && *c.Message.Content != "" {
		resp.Content = append(resp.Content, TextBlock(*c.Message.Content))
	}
	for _, tc := range c.Message.ToolCalls {
		resp.Content = append(resp.Content, ToolUseBlock(tc.ID, tc.Function.Name, parseToolInput(tc.Function.Arguments)))
	}
	return resp, nil
}

// Chat 发起一次非流式请求并返回统一响应；HTTP 非 200 返回 *APIError。
func (p *OpenAIProvider) Chat(ctx context.Context, req *Request) (*Response, error) {
	raw, err := p.buildBody(req, false)
	if err != nil {
		return nil, err
	}
	ctx, cancel := p.withTimeout(ctx)
	defer cancel()
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/chat/completions", bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	p.setHeaders(httpReq)
	resp, err := p.client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("openai: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
		return nil, newAPIError(p.name, resp.StatusCode, string(b))
	}
	var wire oaResponse
	if err := json.NewDecoder(resp.Body).Decode(&wire); err != nil {
		return nil, fmt.Errorf("openai: decode response: %w", err)
	}
	return convertOpenAIResponse(&wire)
}

// ChatStream 发起流式请求并在后台读取 SSE 转成统一 StreamEvent 通道；
// 返回通道会在流结束、出错或 ctx 取消后关闭，建立连接阶段的 HTTP 错误直接返回 *APIError。
func (p *OpenAIProvider) ChatStream(ctx context.Context, req *Request) (<-chan StreamEvent, error) {
	raw, err := p.buildBody(req, true)
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/chat/completions", bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	p.setHeaders(httpReq)
	httpReq.Header.Set("Accept", "text/event-stream")
	resp, err := p.client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("openai: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
		resp.Body.Close()
		return nil, newAPIError(p.name, resp.StatusCode, string(b))
	}
	out := make(chan StreamEvent, 64)
	go p.runStream(ctx, resp.Body, out)
	return out, nil
}

// oaToolState 累积流式响应中单个工具调用的增量数据（按 index 归并）。
type oaToolState struct {
	index   int             // 上游 tool_calls 的 index
	id      string          // 工具调用 ID，首次出现时记录
	name    string          // 工具名称，首次出现时记录
	args    strings.Builder // 累积的参数 JSON 片段
	started bool            // 是否已发出 StreamToolUseStart
}

// oaChunk 是 OpenAI 流式响应中的单个 SSE data 结构。
type oaChunk struct {
	Choices []struct {
		Delta struct {
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
			ToolCalls        []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Type     string `json:"type"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *oaUsage `json:"usage"`
}

// runStream 消费 OpenAI 流式 SSE 响应（以 [DONE] 结束），映射为统一 StreamEvent 写入 out 并关闭 out；
// 结束时发出聚合后的 StreamMessageEnd，错误事件发出 StreamError，ctx 取消时静默退出。
func (p *OpenAIProvider) runStream(ctx context.Context, body io.ReadCloser, out chan<- StreamEvent) {
	defer close(out)
	defer body.Close()

	emit := func(ev StreamEvent) bool {
		select {
		case out <- ev:
			return true
		case <-ctx.Done():
			return false
		}
	}
	var (
		id           string                   // 响应 ID
		model        string                   // 上游模型名
		textBuf      strings.Builder          // 累积的文本内容
		reasoningBuf strings.Builder          // 累积的思考内容
		tools        = map[int]*oaToolState{} // 按 index 保存工具调用状态
		toolOrder    []int                    // 工具调用出现顺序
		finishReason string                   // finish_reason
		usage        Usage                    // 最终用量
		hasUsage     bool                     // 是否收到过 usage
		streamErr    error                    // 已发出的流式错误
	)

	// finish 结束处理：按累积内容拼装完整响应，补发各工具调用的 StreamToolUseEnd 与用量事件
	finish := func() {
		resp := Response{ID: id, Model: model, StopReason: mapOpenAIStop(finishReason), Usage: usage}
		if reasoningBuf.Len() > 0 {
			resp.Content = append(resp.Content, ThinkingBlock(reasoningBuf.String(), ""))
		}
		if textBuf.Len() > 0 {
			resp.Content = append(resp.Content, TextBlock(textBuf.String()))
		}
		for _, idx := range toolOrder {
			st := tools[idx]
			input := parseToolInput(st.args.String())
			emit(StreamEvent{Type: StreamToolUseEnd, ToolUseID: st.id, ToolName: st.name, Input: input})
			resp.Content = append(resp.Content, ToolUseBlock(st.id, st.name, input))
		}
		if hasUsage {
			u := usage
			emit(StreamEvent{Type: StreamUsage, Usage: &u})
		}
		emit(StreamEvent{Type: StreamMessageEnd, Response: &resp, Usage: &resp.Usage})
	}

	done := false
	err := readSSE(body, func(_, data string) error {
		if data == "[DONE]" {
			done = true
			return errSSEDone
		}
		// 先检查是否为错误对象事件
		var errHead struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal([]byte(data), &errHead) == nil && errHead.Error.Message != "" {
			streamErr = fmt.Errorf("openai stream error: %s", errHead.Error.Message)
			emit(StreamEvent{Type: StreamError, Err: streamErr})
			return streamErr
		}
		var chunk oaChunk
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			return nil
		}
		if chunk.Usage != nil {
			usage = chunk.Usage.toUsage()
			hasUsage = true
		}
		if len(chunk.Choices) == 0 {
			return nil
		}
		c := chunk.Choices[0]
		if c.Delta.Content != "" {
			textBuf.WriteString(c.Delta.Content)
			emit(StreamEvent{Type: StreamTextDelta, Text: c.Delta.Content})
		}
		if c.Delta.ReasoningContent != "" {
			reasoningBuf.WriteString(c.Delta.ReasoningContent)
			emit(StreamEvent{Type: StreamThinkingDelta, Thinking: c.Delta.ReasoningContent})
		}
		for _, tc := range c.Delta.ToolCalls {
			st, ok := tools[tc.Index]
			if !ok {
				st = &oaToolState{index: tc.Index}
				tools[tc.Index] = st
				toolOrder = append(toolOrder, tc.Index)
			}
			// ID 与名称只在首次非空时记录（后续 chunk 通常只带参数增量）
			if tc.ID != "" && st.id == "" {
				st.id = tc.ID
			}
			if tc.Function.Name != "" && st.name == "" {
				st.name = tc.Function.Name
			}
			// 首次拿到 ID 或名称即发出 tool_use_start
			if !st.started && (st.id != "" || st.name != "") {
				st.started = true
				emit(StreamEvent{Type: StreamToolUseStart, ToolUseID: st.id, ToolName: st.name})
			}
			if tc.Function.Arguments != "" {
				// 若此前未发出 start，此处补发
				if !st.started {
					st.started = true
					emit(StreamEvent{Type: StreamToolUseStart, ToolUseID: st.id, ToolName: st.name})
				}
				st.args.WriteString(tc.Function.Arguments)
				emit(StreamEvent{Type: StreamToolUseDelta, ToolUseID: st.id, InputDelta: tc.Function.Arguments})
			}
		}
		if c.FinishReason != "" {
			finishReason = c.FinishReason
		}
		return nil
	})
	if streamErr != nil {
		return
	}
	if err != nil && !isSSEDone(err) {
		if ctx.Err() == nil {
			emit(StreamEvent{Type: StreamError, Err: err})
		}
		return
	}
	if done || err == nil {
		finish()
	}
}

// isSSEDone 判断错误是否为流正常结束的哨兵错误 errSSEDone。
func isSSEDone(err error) bool {
	return err == errSSEDone
}
