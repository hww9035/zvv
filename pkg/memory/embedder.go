package memory

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"math"
	"net/http"
	"strings"
	"time"
)

// DefaultEmbeddingDim 为未指定维度时使用的默认向量维度（与 text-embedding-3-small 一致）。
const DefaultEmbeddingDim = 1536

// Embedder 将文本批量转换为向量表示。
type Embedder interface {
	// Embed 为一组文本生成对应的向量，返回顺序与输入一致。
	Embed(ctx context.Context, texts []string) ([][]float32, error)
	// Dim 返回该 embedder 产出的向量维度。
	Dim() int
}

// EmbedderConfig 是创建 Embedder 的配置；Provider 为 "openai" 且提供 APIKey 时使用远程接口，否则回退本地哈希实现。
type EmbedderConfig struct {
	// Provider 为嵌入服务提供方，目前支持 "openai"。
	Provider string
	// Model 为嵌入模型名，OpenAI 时默认 "text-embedding-3-small"。
	Model string
	// BaseURL 为 API 基础地址，OpenAI 时默认 https://api.openai.com/v1。
	BaseURL string
	// APIKey 为 API 密钥。
	APIKey string
	// Dim 为向量维度，<=0 时使用 DefaultEmbeddingDim。
	Dim int
}

// NewEmbedder 根据配置构造 Embedder：符合 OpenAI 条件时返回 OpenAIEmbedder，否则返回本地 HashEmbedder。
func NewEmbedder(cfg EmbedderConfig) Embedder {
	dim := cfg.Dim
	if dim <= 0 {
		dim = DefaultEmbeddingDim
	}
	if cfg.Provider == "openai" && cfg.APIKey != "" {
		base := strings.TrimRight(cfg.BaseURL, "/")
		if base == "" {
			base = "https://api.openai.com/v1"
		}
		model := cfg.Model
		if model == "" {
			model = "text-embedding-3-small"
		}
		return &OpenAIEmbedder{baseURL: base, apiKey: cfg.APIKey, model: model, dim: dim, client: &http.Client{}}
	}
	return &HashEmbedder{dim: dim}
}

// HashEmbedder is a deterministic local embedder for development without external API calls.
type HashEmbedder struct {
	// dim 为输出向量维度，<=0 时视为 DefaultEmbeddingDim。
	dim int
}

// Dim 返回向量维度，nil 接收者或未设置维度时返回 DefaultEmbeddingDim。
func (h *HashEmbedder) Dim() int {
	if h == nil || h.dim <= 0 {
		return DefaultEmbeddingDim
	}
	return h.dim
}

// Embed 基于词哈希生成确定性向量：每个词及其字符三元组按 FNV-32a 哈希累加到对应维度后做 L2 归一化。
func (h *HashEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	dim := h.Dim()
	out := make([][]float32, len(texts))
	for i, text := range texts {
		vec := make([]float32, dim)
		for _, token := range hashTokens(text) {
			sum := fnv.New32a()
			_, _ = sum.Write([]byte(token))
			hash := sum.Sum32()
			vec[hash%uint32(dim)] += 1
		}
		normalize(vec)
		out[i] = vec
	}
	return out, nil
}

// hashTokens 将文本小写并按空白切词，同时为长度不少于 3 的词补充字符三元组以支持中文与标识符的近似匹配。
func hashTokens(text string) []string {
	fields := strings.Fields(strings.ToLower(text))
	tokens := make([]string, 0, len(fields)*2)
	for _, f := range fields {
		tokens = append(tokens, f)
		// add character trigrams to catch partial matches (helps CJK and identifiers)
		runes := []rune(f)
		if len(runes) >= 3 {
			for i := 0; i+3 <= len(runes); i++ {
				tokens = append(tokens, string(runes[i:i+3]))
			}
		}
	}
	return tokens
}

// normalize 将向量原地做 L2 归一化；零向量保持不变。
func normalize(vec []float32) {
	var sum float64
	for _, v := range vec {
		sum += float64(v) * float64(v)
	}
	if sum == 0 {
		return
	}
	inv := float32(1 / math.Sqrt(sum))
	for i := range vec {
		vec[i] *= inv
	}
}

// OpenAIEmbedder 通过 OpenAI 兼容的 /embeddings 接口生成文本向量。
type OpenAIEmbedder struct {
	// baseURL 为 API 基础地址（不含尾部斜杠），请求路径为 baseURL + "/embeddings"。
	baseURL string
	// apiKey 为 Bearer 认证密钥。
	apiKey string
	// model 为嵌入模型名称。
	model string
	// dim 为期望的向量维度，会随请求发送并在响应时校验。
	dim int
	// client 为发起 HTTP 请求的客户端。
	client *http.Client
}

// Dim 返回配置的向量维度。
func (o *OpenAIEmbedder) Dim() int { return o.dim }

// Embed 批量请求嵌入接口：单次请求超时 30 秒，按响应中的 index 还原顺序并校验条目数与每项维度；
// texts 为空时直接返回 nil。
func (o *OpenAIEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	body := map[string]any{
		"model":      o.model,
		"input":      texts,
		"dimensions": o.dim,
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodPost, o.baseURL+"/embeddings", bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+o.apiKey)
	resp, err := o.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("embedding request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(resp.Body)
		return nil, fmt.Errorf("embedding api error: status=%d body=%s", resp.StatusCode, strings.TrimSpace(buf.String()))
	}
	var wire struct {
		Data []struct {
			Index     int       `json:"index"`
			Embedding []float32 `json:"embedding"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&wire); err != nil {
		return nil, fmt.Errorf("decode embeddings: %w", err)
	}
	if len(wire.Data) != len(texts) {
		return nil, fmt.Errorf("embedding count mismatch: got %d want %d", len(wire.Data), len(texts))
	}
	out := make([][]float32, len(texts))
	for _, d := range wire.Data {
		if d.Index < 0 || d.Index >= len(out) {
			continue
		}
		out[d.Index] = d.Embedding
	}
	for i, vec := range out {
		if len(vec) != o.dim {
			return nil, fmt.Errorf("embedding %d has dim %d, want %d", i, len(vec), o.dim)
		}
	}
	return out, nil
}
