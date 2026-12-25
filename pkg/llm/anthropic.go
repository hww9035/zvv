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

// AnthropicProvider 实现 Provider 接口，直接对接 Anthropic Messages API（/v1/messages）。
type AnthropicProvider struct {
	name    string        // 供应商配置名，用于错误与日志标识
	baseURL string        // API 基址，默认 https://api.anthropic.com
	apiKey  string        // API 密钥，通过 x-api-key 头发送
	timeout time.Duration // 单次非流式请求超时，<=0 表示不额外设超时
	client  *http.Client  // HTTP 客户端
}

// NewAnthropicProvider 根据配置创建 Anthropic 供应商实例；BaseURL 为空时使用官方地址。
func NewAnthropicProvider(name string, cfg ProviderConfig) *AnthropicProvider {
	base := strings.TrimRight(cfg.BaseURL, "/")
	if base == "" {
		base = "https://api.anthropic.com"
	}
	return &AnthropicProvider{
		name:    name,
		baseURL: base,
		apiKey:  cfg.APIKey,
		timeout: cfg.Timeout,
		client:  &http.Client{},
	}
}

// Name 返回供应商配置名。
func (a *AnthropicProvider) Name() string { return a.name }

// setHeaders 设置 Anthropic 协议所需的请求头（Content-Type、x-api-key、anthropic-version）。
func (a *AnthropicProvider) setHeaders(r *http.Request) {
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("x-api-key", a.apiKey)
	r.Header.Set("anthropic-version", "2023-06-01")
}

// withTimeout 在配置了超时时返回带超时的 context，否则返回可取消的派生 context。
func (a *AnthropicProvider) withTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if a.timeout > 0 {
		return context.WithTimeout(ctx, a.timeout)
	}
	return context.WithCancel(ctx)
}

// anthropicMsg 是 Anthropic 协议中的单条消息（role 与有序内容块）。
type anthropicMsg struct {
	Role    string           `json:"role"`
	Content []map[string]any `json:"content"`
}

// buildBody 将统一 Request 映射为 Anthropic /v1/messages 请求体 JSON。
// 处理要点：system 消息合并为顶层 system 字段；相邻同角色消息合并；tool 角色文本转为 tool_result；
// 启用提示词缓存时在 system 与最后一个 tool 上附加 cache_control: ephemeral。
func (a *AnthropicProvider) buildBody(req *Request, stream bool) ([]byte, error) {
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = 4096
	}
	body := map[string]any{
		"model":      req.Model,
		"max_tokens": maxTokens,
	}
	if stream {
		body["stream"] = true
	}

	systemParts := []string{}
	if strings.TrimSpace(req.System) != "" {
		systemParts = append(systemParts, req.System)
	}

	var msgs []anthropicMsg
	// 追加消息：Anthropic 要求 user/assistant 交替，相邻同角色内容块合并为同一条消息
	appendMsg := func(role string, blocks []map[string]any) {
		if len(blocks) == 0 {
			return
		}
		if n := len(msgs); n > 0 && msgs[n-1].Role == role {
			msgs[n-1].Content = append(msgs[n-1].Content, blocks...)
			return
		}
		msgs = append(msgs, anthropicMsg{Role: role, Content: blocks})
	}

	for _, m := range req.Messages {
		if m.Role == RoleSystem {
			if t := textOf(m.Content); t != "" {
				systemParts = append(systemParts, t)
			}
			continue
		}
		role := "user"
		if m.Role == RoleAssistant {
			role = "assistant"
		}
		var blocks []map[string]any
		for _, b := range m.Content {
			switch b.Type {
			case BlockText:
				if b.Text == "" {
					continue
				}
				if m.Role == RoleTool {
					// tool 角色消息的文本映射为 tool_result 内容块
					content := b.Text
					blocks = append(blocks, map[string]any{
						"type":        "tool_result",
						"tool_use_id": b.ToolUseID,
						"content":     content,
					})
				} else {
					blocks = append(blocks, map[string]any{"type": "text", "text": b.Text})
				}
			case BlockThinking:
				blk := map[string]any{"type": "thinking", "thinking": b.Thinking}
				if b.Signature != "" {
					blk["signature"] = b.Signature
				}
				blocks = append(blocks, blk)
			case BlockToolUse:
				input := b.Input
				if len(input) == 0 || !json.Valid(input) {
					input = json.RawMessage(`{}`)
				}
				blocks = append(blocks, map[string]any{
					"type":  "tool_use",
					"id":    b.ToolUseID,
					"name":  b.ToolName,
					"input": input,
				})
			case BlockToolResult:
				content := b.Content
				if content == "" {
					content = "(empty)"
				}
				blk := map[string]any{
					"type":        "tool_result",
					"tool_use_id": b.ToolUseID,
					"content":     content,
				}
				if b.IsError {
					blk["is_error"] = true
				}
				blocks = append(blocks, blk)
			}
		}
		appendMsg(role, blocks)
	}
	body["messages"] = msgs

	if len(systemParts) > 0 {
		systemText := strings.Join(systemParts, "\n\n")
		if req.EnablePromptCache {
			// 缓存控制点放在 system 块末尾
			body["system"] = []map[string]any{{
				"type":          "text",
				"text":          systemText,
				"cache_control": map[string]string{"type": "ephemeral"},
			}}
		} else {
			body["system"] = systemText
		}
	}

	if len(req.Tools) > 0 {
		tools := make([]map[string]any, 0, len(req.Tools))
		for i, t := range req.Tools {
			schema := t.InputSchema
			if len(schema) == 0 || !json.Valid(schema) {
				schema = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			tool := map[string]any{
				"name":         t.Name,
				"description":  t.Description,
				"input_schema": schema,
			}
			// 缓存控制点放在最后一个工具定义上，缓存全部工具 schema
			if req.EnablePromptCache && i == len(req.Tools)-1 {
				tool["cache_control"] = map[string]string{"type": "ephemeral"}
			}
			tools = append(tools, tool)
		}
		body["tools"] = tools
	}
	if req.Temperature != nil {
		body["temperature"] = *req.Temperature
	}
	if len(req.StopSequences) > 0 {
		body["stop_sequences"] = req.StopSequences
	}
	return json.Marshal(body)
}

// anthropicUsage 是 Anthropic 原始 usage 字段结构，缓存读写 token 单独计数。
type anthropicUsage struct {
	InputTokens              int `json:"input_tokens"`                // 未走缓存的输入 token
	OutputTokens             int `json:"output_tokens"`               // 输出 token
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`     // 缓存命中读取的输入 token
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"` // 写入缓存的输入 token
}

// toUsage 将 Anthropic usage 归一化为统一 Usage：InputTokens 汇总三部分输入 token。
func (u anthropicUsage) toUsage() Usage {
	return Usage{
		InputTokens:      u.InputTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens,
		OutputTokens:     u.OutputTokens,
		CacheReadTokens:  u.CacheReadInputTokens,
		CacheWriteTokens: u.CacheCreationInputTokens,
	}
}

// anthropicResponse 是 Anthropic 非流式 /v1/messages 的响应结构。
type anthropicResponse struct {
	ID         string `json:"id"`
	Model      string `json:"model"`
	StopReason string `json:"stop_reason"`
	Content    []struct {
		Type      string          `json:"type"`
		Text      string          `json:"text"`
		Thinking  string          `json:"thinking"`
		Signature string          `json:"signature"`
		ID        string          `json:"id"`
		Name      string          `json:"name"`
		Input     json.RawMessage `json:"input"`
	} `json:"content"`
	Usage anthropicUsage `json:"usage"`
}

// convertAnthropicResponse 将 Anthropic 响应转换为统一 Response，
// 丢弃未知内容块类型，空 stop_reason 归一化为 end_turn，非法工具参数归一化为 {}。
func convertAnthropicResponse(w *anthropicResponse) *Response {
	resp := &Response{
		ID:         w.ID,
		Model:      w.Model,
		StopReason: w.StopReason,
		Usage:      w.Usage.toUsage(),
	}
	if resp.StopReason == "" {
		resp.StopReason = StopReasonEndTurn
	}
	for _, c := range w.Content {
		switch c.Type {
		case "text":
			resp.Content = append(resp.Content, TextBlock(c.Text))
		case "thinking":
			resp.Content = append(resp.Content, ThinkingBlock(c.Thinking, c.Signature))
		case "tool_use":
			input := c.Input
			if len(input) == 0 || !json.Valid(input) {
				input = json.RawMessage(`{}`)
			}
			resp.Content = append(resp.Content, ToolUseBlock(c.ID, c.Name, input))
		}
	}
	return resp
}

// Chat 发起一次非流式请求并返回解析后的统一响应；HTTP 非 200 返回 *APIError。
func (a *AnthropicProvider) Chat(ctx context.Context, req *Request) (*Response, error) {
	raw, err := a.buildBody(req, false)
	if err != nil {
		return nil, err
	}
	ctx, cancel := a.withTimeout(ctx)
	defer cancel()
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, a.baseURL+"/v1/messages", bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	a.setHeaders(httpReq)
	resp, err := a.client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("anthropic: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
		return nil, newAPIError(a.name, resp.StatusCode, string(b))
	}
	var wire anthropicResponse
	if err := json.NewDecoder(resp.Body).Decode(&wire); err != nil {
		return nil, fmt.Errorf("anthropic: decode response: %w", err)
	}
	return convertAnthropicResponse(&wire), nil
}

// ChatStream 发起流式请求并在后台读取 SSE 转成统一 StreamEvent 通道；
// 返回通道会在流结束、出错或 ctx 取消后关闭，建立连接阶段的 HTTP 错误直接返回 *APIError。
func (a *AnthropicProvider) ChatStream(ctx context.Context, req *Request) (<-chan StreamEvent, error) {
	raw, err := a.buildBody(req, true)
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, a.baseURL+"/v1/messages", bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	a.setHeaders(httpReq)
	httpReq.Header.Set("Accept", "text/event-stream")
	resp, err := a.client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("anthropic: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
		resp.Body.Close()
		return nil, newAPIError(a.name, resp.StatusCode, string(b))
	}
	out := make(chan StreamEvent, 32)
	go a.runStream(ctx, resp.Body, out)
	return out, nil
}

// anthropicBlockState 累积流式响应中单个内容块的增量数据，用于在结束时拼装完整块。
type anthropicBlockState struct {
	kind       string          // 内容块类型：text / thinking / tool_use
	text       strings.Builder // 累积的文本内容
	thinking   strings.Builder // 累积的思考内容
	signature  string          // 累积的思考签名
	toolID     string          // 工具调用 ID
	toolName   string          // 工具名称
	input      strings.Builder // 累积的工具参数 JSON 片段
	finalInput json.RawMessage // content_block_stop 时解析出的完整参数 JSON
}

// runStream 消费 Anthropic 流式 SSE 响应，映射为统一 StreamEvent 写入 out 并最终关闭 out；
// 遇到协议错误事件或读取异常时发出 StreamError，ctx 取消时静默退出。
func (a *AnthropicProvider) runStream(ctx context.Context, body io.ReadCloser, out chan<- StreamEvent) {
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
		msgID      string                           // 消息 ID
		model      string                           // 上游模型名
		usage      Usage                            // 累计用量（message_start 提供输入，message_delta 更新输出）
		stopReason string                           // 停止原因
		blocks     = map[int]*anthropicBlockState{} // 按 content block 索引保存状态
		order      []int                            // content block 出现顺序
		streamErr  error                            // 已发出的流式错误
	)

	err := readSSE(body, func(_, data string) error {
		var head struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal([]byte(data), &head); err != nil {
			return nil
		}
		switch head.Type {
		case "message_start":
			var w struct {
				Message struct {
					ID    string         `json:"id"`
					Model string         `json:"model"`
					Usage anthropicUsage `json:"usage"`
				} `json:"message"`
			}
			if err := json.Unmarshal([]byte(data), &w); err == nil {
				msgID = w.Message.ID
				if w.Message.Model != "" {
					model = w.Message.Model
				}
				usage = w.Message.Usage.toUsage()
				u := usage
				emit(StreamEvent{Type: StreamMessageStart, Usage: &u})
			}
		case "content_block_start":
			var w struct {
				Index        int `json:"index"`
				ContentBlock struct {
					Type     string `json:"type"`
					Text     string `json:"text"`
					Thinking string `json:"thinking"`
					ID       string `json:"id"`
					Name     string `json:"name"`
				} `json:"content_block"`
			}
			if err := json.Unmarshal([]byte(data), &w); err != nil {
				return nil
			}
			st := &anthropicBlockState{kind: w.ContentBlock.Type}
			switch st.kind {
			case "tool_use":
				st.toolID = w.ContentBlock.ID
				st.toolName = w.ContentBlock.Name
				emit(StreamEvent{Type: StreamToolUseStart, ToolUseID: st.toolID, ToolName: st.toolName})
			case "text":
				if w.ContentBlock.Text != "" {
					st.text.WriteString(w.ContentBlock.Text)
				}
			case "thinking":
				if w.ContentBlock.Thinking != "" {
					st.thinking.WriteString(w.ContentBlock.Thinking)
				}
			}
			blocks[w.Index] = st
			order = append(order, w.Index)
		case "content_block_delta":
			var w struct {
				Index int `json:"index"`
				Delta struct {
					Type        string `json:"type"`
					Text        string `json:"text"`
					Thinking    string `json:"thinking"`
					PartialJSON string `json:"partial_json"`
					Signature   string `json:"signature"`
				} `json:"delta"`
			}
			if err := json.Unmarshal([]byte(data), &w); err != nil {
				return nil
			}
			st := blocks[w.Index]
			if st == nil {
				return nil
			}
			switch w.Delta.Type {
			case "text_delta":
				st.text.WriteString(w.Delta.Text)
				emit(StreamEvent{Type: StreamTextDelta, Text: w.Delta.Text})
			case "thinking_delta":
				st.thinking.WriteString(w.Delta.Thinking)
				emit(StreamEvent{Type: StreamThinkingDelta, Thinking: w.Delta.Thinking})
			case "signature_delta":
				// 签名增量不单独发事件，仅在累积后随思考块回传
				st.signature += w.Delta.Signature
			case "input_json_delta":
				st.input.WriteString(w.Delta.PartialJSON)
				emit(StreamEvent{Type: StreamToolUseDelta, ToolUseID: st.toolID, InputDelta: w.Delta.PartialJSON})
			}
		case "content_block_stop":
			var w struct {
				Index int `json:"index"`
			}
			if err := json.Unmarshal([]byte(data), &w); err != nil {
				return nil
			}
			st := blocks[w.Index]
			if st == nil || st.kind != "tool_use" {
				return nil
			}
			st.finalInput = parseToolInput(st.input.String())
			emit(StreamEvent{Type: StreamToolUseEnd, ToolUseID: st.toolID, ToolName: st.toolName, Input: st.finalInput})
		case "message_delta":
			var w struct {
				Delta struct {
					StopReason string `json:"stop_reason"`
				} `json:"delta"`
				Usage struct {
					OutputTokens int `json:"output_tokens"`
				} `json:"usage"`
			}
			if err := json.Unmarshal([]byte(data), &w); err != nil {
				return nil
			}
			if w.Delta.StopReason != "" {
				stopReason = w.Delta.StopReason
			}
			// message_delta 的 usage 只含累计 output_tokens，覆盖而非累加
			usage.OutputTokens = w.Usage.OutputTokens
			u := usage
			emit(StreamEvent{Type: StreamUsage, Usage: &u})
		case "message_stop":
			resp := assembleAnthropicResponse(msgID, model, stopReason, usage, blocks, order)
			emit(StreamEvent{Type: StreamMessageEnd, Response: &resp, Usage: &resp.Usage})
		case "error":
			var w struct {
				Error struct {
					Type    string `json:"type"`
					Message string `json:"message"`
				} `json:"error"`
			}
			_ = json.Unmarshal([]byte(data), &w)
			streamErr = fmt.Errorf("anthropic stream error: %s: %s", w.Error.Type, w.Error.Message)
			emit(StreamEvent{Type: StreamError, Err: streamErr})
			return streamErr
		}
		return nil
	})
	if err != nil && streamErr == nil && ctx.Err() == nil {
		emit(StreamEvent{Type: StreamError, Err: err})
	}
}

// assembleAnthropicResponse 依据流式累积的内容块状态按出现顺序拼装完整 Response，
// 空 stop_reason 归一化为 end_turn，空文本块被忽略。
func assembleAnthropicResponse(id, model, stopReason string, usage Usage, blocks map[int]*anthropicBlockState, order []int) Response {
	resp := Response{ID: id, Model: model, StopReason: stopReason, Usage: usage}
	if resp.StopReason == "" {
		resp.StopReason = StopReasonEndTurn
	}
	for _, idx := range order {
		st := blocks[idx]
		switch st.kind {
		case "text":
			if st.text.Len() > 0 {
				resp.Content = append(resp.Content, TextBlock(st.text.String()))
			}
		case "thinking":
			resp.Content = append(resp.Content, ThinkingBlock(st.thinking.String(), st.signature))
		case "tool_use":
			input := st.finalInput
			if len(input) == 0 {
				input = parseToolInput(st.input.String())
			}
			resp.Content = append(resp.Content, ToolUseBlock(st.toolID, st.toolName, input))
		}
	}
	return resp
}
