package llm

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// APIError 表示供应商返回的非 2xx HTTP 错误，携带状态码与响应体用于判断是否可重试。
type APIError struct {
	Provider   string // 供应商配置名
	StatusCode int    // HTTP 状态码
	Body       string // 响应体（调用方已截断读取，Error() 输出时再截断到 500 字节）
	Retryable  bool   // 是否属于可重试错误（408/409/429/5xx）
}

// Error 实现 error 接口，输出供应商名、状态码及截断后的响应体。
func (e *APIError) Error() string {
	body := e.Body
	if len(body) > 500 {
		body = body[:500]
	}
	return fmt.Sprintf("%s api error: status=%d body=%s", e.Provider, e.StatusCode, body)
}

// newAPIError 根据 HTTP 状态码构造 APIError，408/409/429 及 5xx 标记为可重试。
func newAPIError(provider string, status int, body string) *APIError {
	retryable := status == http.StatusRequestTimeout ||
		status == http.StatusConflict ||
		status == http.StatusTooManyRequests ||
		status >= 500
	return &APIError{Provider: provider, StatusCode: status, Body: body, Retryable: retryable}
}

// isRetryable 判断错误是否可重试：APIError 按其 Retryable 标记，
// context.Canceled 不可重试，其余错误（如网络错误）默认可重试。
func isRetryable(err error) bool {
	var ae *APIError
	if errors.As(err, &ae) {
		return ae.Retryable
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	return true
}

// errSSEDone 是 readSSE 回调用于提前终止读取流的哨兵错误。
var errSSEDone = errors.New("sse done")

// readSSE reads Server-Sent Events and invokes fn for each dispatched event.
// 读取 SSE 流并针对每个完整事件回调 fn(event, data)：event 为 event: 字段值（可为空），
// data 为多行 data: 以 \n 拼接并去首尾空白后的内容；fn 返回非 nil 错误时立即终止并透传。
func readSSE(r io.Reader, fn func(event, data string) error) error {
	br := bufio.NewReaderSize(r, 64*1024)
	var (
		event string
		data  []string
	)
	dispatch := func() error {
		if len(data) == 0 {
			event = ""
			return nil
		}
		d := strings.TrimSpace(strings.Join(data, "\n"))
		ev := event
		event = ""
		data = data[:0]
		if d == "" {
			return nil
		}
		return fn(ev, d)
	}
	for {
		line, err := br.ReadString('\n')
		if len(line) > 0 {
			line = strings.TrimRight(line, "\r\n")
			switch {
			case line == "":
				// 空行表示一个事件结束
				if derr := dispatch(); derr != nil {
					return derr
				}
			case strings.HasPrefix(line, "event:"):
				event = strings.TrimSpace(line[len("event:"):])
			case strings.HasPrefix(line, "data:"):
				data = append(data, strings.TrimPrefix(line[len("data:"):], " "))
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return dispatch()
			}
			return err
		}
	}
}

// parseToolInput 将工具参数文本解析为 JSON：
// 空串返回 "{}"；合法 JSON 原样返回；否则包装为 {"_raw": 原文本} 保证结果是合法 JSON。
func parseToolInput(s string) json.RawMessage {
	s = strings.TrimSpace(s)
	if s == "" {
		return json.RawMessage(`{}`)
	}
	if json.Valid([]byte(s)) {
		return json.RawMessage(s)
	}
	raw, _ := json.Marshal(map[string]string{"_raw": s})
	return raw
}

// textOf 提取内容块中所有非空文本块并以 \n 拼接，忽略其他类型内容块。
func textOf(blocks []ContentBlock) string {
	var parts []string
	for _, b := range blocks {
		if b.Type == BlockText && b.Text != "" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}
