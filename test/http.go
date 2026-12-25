package test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// ==================== 客户端定义 ====================

// Client 高并发 HTTP 客户端，全局创建一次并复用
type Client struct {
	hc            *http.Client
	maxRetries    int           // 最大重试次数（不含首次请求）
	baseBackoff   time.Duration // 退避基数
	maxBackoff    time.Duration // 退避上限
	retryStatuses map[int]bool  // 可重试的状态码
	maxBody       int64         // 响应体最大读取字节数
}

// Option 函数选项，用于定制 Client
type Option func(*Client)

// NewClient 创建客户端，不带任何 Option 即为高并发场景推荐的默认配置
func NewClient(opts ...Option) *Client {
	c := &Client{
		maxRetries:  2,
		baseBackoff: 100 * time.Millisecond,
		maxBackoff:  2 * time.Second,
		retryStatuses: map[int]bool{
			http.StatusTooManyRequests:     true, // 429 限流
			http.StatusInternalServerError: true, // 500
			http.StatusBadGateway:          true, // 502
			http.StatusServiceUnavailable:  true, // 503
			http.StatusGatewayTimeout:      true, // 504
		},
		maxBody: 4 << 20, // 默认最多读 4MB 响应体
		hc: &http.Client{
			Timeout: 10 * time.Second, // 整体超时兜底（含读 body）
			Transport: &http.Transport{
				MaxIdleConns:        1024,
				MaxIdleConnsPerHost: 256,
				MaxConnsPerHost:     512,
				IdleConnTimeout:     90 * time.Second, // 需小于下游 keep-alive 超时
				DialContext: (&net.Dialer{
					Timeout:   3 * time.Second,  // TCP 建连快速失败
					KeepAlive: 30 * time.Second, // 内核探活，检测半开连接
				}).DialContext,
				TLSHandshakeTimeout:   3 * time.Second,
				ResponseHeaderTimeout: 5 * time.Second,
				ExpectContinueTimeout: 1 * time.Second,
				ForceAttemptHTTP2:     true, // 自定义 Transport 需显式开启 H2
			},
		},
	}

	for _, opt := range opts {
		opt(c)
	}
	return c
}

// ---- 可选配置项 ----

// WithTimeout 设置整体超时（拨号、TLS、等响应头按 3:3:5 比例内置于默认值，
// 如需分别调整可用 WithTransport 自行替换）
func WithTimeout(d time.Duration) Option {
	return func(c *Client) { c.hc.Timeout = d }
}

// WithRetry 设置重试策略：maxRetries 次，退避从 base 开始指数增长，封顶 max
func WithRetry(maxRetries int, base, max time.Duration) Option {
	return func(c *Client) {
		c.maxRetries = maxRetries
		c.baseBackoff = base
		c.maxBackoff = max
	}
}

// WithMaxConnsPerHost 调整单 host 连接数上限
func WithMaxConnsPerHost(n int) Option {
	return func(c *Client) {
		if t, ok := c.hc.Transport.(*http.Transport); ok {
			t.MaxConnsPerHost = n
			t.MaxIdleConnsPerHost = n / 2 // 空闲连接保持一半水位
		}
	}
}

// WithMaxResponseBody 限制响应体读取上限，防内存被打爆
func WithMaxResponseBody(n int64) Option {
	return func(c *Client) { c.maxBody = n }
}

// Get 发送 GET 请求，params 会拼到 query string
func (c *Client) Get(ctx context.Context, rawURL string, params map[string]string) (*Response, error) {
	if len(params) > 0 {
		u, err := url.Parse(rawURL)
		if err != nil {
			return nil, fmt.Errorf("parse url: %w", err)
		}
		q := u.Query()
		for k, v := range params {
			q.Set(k, v)
		}
		u.RawQuery = q.Encode()
		rawURL = u.String()
	}
	return c.do(ctx, http.MethodGet, rawURL, nil, nil)
}

// PostJSON 发送 JSON POST 请求，payload 会被序列化为 JSON body
func (c *Client) PostJSON(ctx context.Context, rawURL string, payload any, headers map[string]string) (*Response, error) {
	var body []byte
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return nil, fmt.Errorf("marshal payload: %w", err)
		}
		body = b
	}
	if headers == nil {
		headers = map[string]string{}
	}
	if _, ok := headers["Content-Type"]; !ok {
		headers["Content-Type"] = "application/json"
	}
	return c.do(ctx, http.MethodPost, rawURL, body, headers)
}

// Post 发送自定义 body 的 POST 请求
func (c *Client) Post(ctx context.Context, rawURL string, body []byte, headers map[string]string) (*Response, error) {
	return c.do(ctx, http.MethodPost, rawURL, body, headers)
}

// Response 已读完 body 的响应，连接已归还池子
type Response struct {
	StatusCode int
	Header     http.Header
	Body       []byte
	Attempts   int           // 实际发起的请求次数（含重试）
	Duration   time.Duration // 总耗时（含重试等待）
}

// JSON 解析响应体到 v
func (r *Response) JSON(v any) error {
	return json.Unmarshal(r.Body, v)
}

// ==================== 核心：执行 + 重试 ====================

// body 为 nil 表示无请求体；非 nil 时必须可重复读取（重试要用）
func (c *Client) do(ctx context.Context, method, rawURL string, body []byte, headers map[string]string) (*Response, error) {
	start := time.Now()
	result := &Response{}

	var lastErr error
	for attempt := 0; attempt <= c.maxRetries; attempt++ {
		// 每次重试都要新建 Request（body 用 GetBody 支持重读）
		var bodyReader io.Reader
		if body != nil {
			bodyReader = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, rawURL, bodyReader)
		if err != nil {
			return nil, fmt.Errorf("build request: %w", err)
		}
		if body != nil {
			// GetBody 让 Transport 在重定向时也能重放 body
			req.GetBody = func() (io.ReadCloser, error) {
				return io.NopCloser(bytes.NewReader(body)), nil
			}
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		req.Header.Set("User-Agent", "httpx/1.0")

		result.Attempts = attempt + 1
		resp, err := c.hc.Do(req)

		// ---- 网络层错误：判断是否可重试 ----
		if err != nil {
			lastErr = err
			if !c.shouldRetryError(ctx, err) || attempt == c.maxRetries {
				result.Duration = time.Since(start)
				return result, fmt.Errorf("request failed after %d attempt(s): %w", result.Attempts, err)
			}
			c.waitBackoff(ctx, attempt, 0)
			continue
		}

		// ---- 必须读完 body 再关闭，连接才能归还池子 ----
		respBody, readErr := io.ReadAll(io.LimitReader(resp.Body, c.maxBody))
		resp.Body.Close()

		result.StatusCode = resp.StatusCode
		result.Header = resp.Header
		result.Body = respBody

		if readErr != nil {
			lastErr = readErr
			if attempt == c.maxRetries {
				result.Duration = time.Since(start)
				return result, fmt.Errorf("read body: %w", readErr)
			}
			c.waitBackoff(ctx, attempt, 0)
			continue
		}

		// ---- 状态码判断：可重试状态码则重试 ----
		if c.retryStatuses[resp.StatusCode] && attempt < c.maxRetries {
			lastErr = fmt.Errorf("retryable status: %d", resp.StatusCode)
			// 尊重服务端的 Retry-After 头（429/503 常见）
			c.waitBackoff(ctx, attempt, parseRetryAfter(resp.Header))
			continue
		}

		// ---- 成功或不可重试的失败，直接返回 ----
		result.Duration = time.Since(start)
		return result, nil
	}

	result.Duration = time.Since(start)
	return result, fmt.Errorf("request failed after %d attempt(s): %w", result.Attempts, lastErr)
}

// shouldRetryError 判断网络错误是否值得重试
func (c *Client) shouldRetryError(ctx context.Context, err error) bool {
	// ctx 被取消/超时：用户主动放弃或整体超时，重试没意义
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	// 临时性网络错误（连接重置、EOF 等）可重试
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true // 建连超时、读写超时，重试大概率有效
	}
	// 其他网络错误（connection refused / reset / EOF）也可重试
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return true
	}
	return false
}

// waitBackoff 指数退避 + 随机抖动；Retry-After 优先
func (c *Client) waitBackoff(ctx context.Context, attempt int, retryAfter time.Duration) {
	d := retryAfter
	if d <= 0 {
		// base * 2^attempt，封顶 maxBackoff
		d = c.baseBackoff << attempt
		if d > c.maxBackoff {
			d = c.maxBackoff
		}
		// 加 ±25% 抖动，防止大量重试同时打过去（惊群）
		jitter := time.Duration(rand.Int63n(int64(d / 2)))
		d = d - d/4 + jitter
	}

	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done(): // 整体超时/取消时立即放弃等待
	case <-timer.C:
	}
}

// parseRetryAfter 解析 Retry-After 头（仅支持秒数格式）
func parseRetryAfter(h http.Header) time.Duration {
	v := h.Get("Retry-After")
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil && secs > 0 && secs < 60 {
		return time.Duration(secs) * time.Second
	}
	return 0
}

func httpTest() {
	// 全局创建一次，全程复用（goroutine 安全）
	client := NewClient(
		WithTimeout(8*time.Second),
		WithRetry(3, 100*time.Millisecond, 2*time.Second),
		WithMaxConnsPerHost(512),
	)

	// ---- GET ----
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	resp, err := client.Get(ctx, "https://api.example.com/users", map[string]string{
		"page": "1",
		"size": "20",
	})
	if err != nil {
		panic(err)
	}
	fmt.Printf("GET %d, attempts=%d, cost=%v\n", resp.StatusCode, resp.Attempts, resp.Duration)

	var users struct {
		Total int `json:"total"`
	}
	resp.JSON(&users)

	// ---- POST JSON ----
	resp, err = client.PostJSON(ctx, "https://api.example.com/orders", map[string]any{
		"sku": "A1001",
		"qty": 2,
	}, map[string]string{
		"Authorization": "Bearer xxx",
	})
	if err != nil {
		panic(err)
	}
	fmt.Printf("POST %d\n", resp.StatusCode)
}
