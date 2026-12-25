package retrieval

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// HTTPClient 通过 HTTP 调用远程检索服务，实现 Client 接口。
type HTTPClient struct {
	baseURL string       // 服务基地址（已去除末尾斜杠）
	client  *http.Client // 底层 HTTP 客户端，默认超时 30 秒
}

// NewHTTPClient 创建指向 baseURL 的 HTTP 客户端，默认请求超时 30 秒。
func NewHTTPClient(baseURL string) *HTTPClient {
	return &HTTPClient{
		baseURL: strings.TrimRight(baseURL, "/"),
		client:  &http.Client{Timeout: 30 * time.Second},
	}
}

// do 发送 JSON 请求到 path：in 非空时序列化为请求体并设置 Content-Type，
// out 非空时解析响应 JSON；非 2xx 状态码会附带最多 2048 字节响应体返回错误。
func (c *HTTPClient) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return fmt.Errorf("retrieval client %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return fmt.Errorf("retrieval client %s %s: status=%d body=%s", method, path, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if out != nil {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			return fmt.Errorf("retrieval client decode %s: %w", path, err)
		}
	}
	return nil
}

// Search 调用 POST /api/v1/search 执行检索。
func (c *HTTPClient) Search(ctx context.Context, req SearchRequest) (*SearchResponse, error) {
	var out SearchResponse
	if err := c.do(ctx, http.MethodPost, "/api/v1/search", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Index 调用 POST /api/v1/index 批量索引文档。
func (c *HTTPClient) Index(ctx context.Context, docs []Document) error {
	body := map[string]any{"documents": docs}
	return c.do(ctx, http.MethodPost, "/api/v1/index", body, nil)
}

// DeleteSource 调用 DELETE /api/v1/sources/{source} 删除指定来源（source 做路径转义）。
func (c *HTTPClient) DeleteSource(ctx context.Context, source string) error {
	return c.do(ctx, http.MethodDelete, "/api/v1/sources/"+url.PathEscape(source), nil, nil)
}

// Feedback 调用 POST /api/v1/feedback 提交反馈。
func (c *HTTPClient) Feedback(ctx context.Context, fb Feedback) error {
	return c.do(ctx, http.MethodPost, "/api/v1/feedback", fb, nil)
}

// Recommend 调用 POST /api/v1/recommend 获取推荐结果。
func (c *HTTPClient) Recommend(ctx context.Context, req RecommendRequest) ([]Document, error) {
	var out struct {
		Results []Document `json:"results"`
	}
	if err := c.do(ctx, http.MethodPost, "/api/v1/recommend", req, &out); err != nil {
		return nil, err
	}
	return out.Results, nil
}
