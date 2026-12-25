package retrieval

import "context"

// 检索模式常量。
const (
	ModeHybrid  = "hybrid"  // 混合召回：向量 + 关键词
	ModeVector  = "vector"  // 仅向量语义召回
	ModeKeyword = "keyword" // 仅关键词召回
)

// 反馈动作常量。
const (
	ActionAccept = "accept" // 采纳文档，正向反馈
	ActionClick  = "click"  // 点击文档，中等正向反馈
	ActionReject = "reject" // 拒绝文档，负向反馈
)

// Document 是索引与检索返回的文档单元。
type Document struct {
	ID       string            `json:"id"`                 // 文档唯一 ID，为空时由索引方生成
	Title    string            `json:"title,omitempty"`    // 文档标题
	Source   string            `json:"source"`             // 来源标识，用于按来源检索或删除
	Content  string            `json:"content"`            // 文档正文，索引时按 chunk 切分
	Metadata map[string]string `json:"metadata,omitempty"` // 自定义元数据，用于过滤与打分
	Score    float64           `json:"score"`              // 相关性得分，仅检索/推荐返回时有值
}

// SearchRequest 是检索请求参数。
type SearchRequest struct {
	Query    string            `json:"query"`             // 查询文本
	TopK     int               `json:"top_k"`             // 返回条数上限，<=0 用默认值，最大 50
	Mode     string            `json:"mode"`              // 检索模式，为空时默认 hybrid
	Source   string            `json:"source,omitempty"`  // 限定来源，空表示不限
	Filters  map[string]string `json:"filters,omitempty"` // 元数据精确匹配过滤条件
	TenantID string            `json:"tenant_id,omitempty"`
}

// SearchResponse 是检索响应，包含可回传反馈的查询 ID。
type SearchResponse struct {
	QueryID string     `json:"query_id"` // 本次查询 ID，反馈时用于关联
	Results []Document `json:"results"`  // 按得分降序排列的结果
}

// RecommendRequest 是推荐请求参数。
type RecommendRequest struct {
	Query    string            `json:"query,omitempty"`     // 查询文本；为空时依据租户历史或热度推荐
	Source   string            `json:"source,omitempty"`    // 限定来源，空表示不限
	TenantID string            `json:"tenant_id,omitempty"` // 租户 ID，用于个性化向量
	Limit    int               `json:"limit,omitempty"`     // 返回条数上限，<=0 默认 5，最大 20
	Filters  map[string]string `json:"filters,omitempty"`   // 元数据精确匹配过滤条件
}

// Feedback 是用户对检索结果的反馈记录。
type Feedback struct {
	QueryID   string            `json:"query_id"`            // 关联的查询 ID，可为空
	DocID     string            `json:"doc_id"`              // 被反馈的文档 ID（必填）
	Action    string            `json:"action"`              // 动作类型：accept/click/reject（必填）
	TenantID  string            `json:"tenant_id,omitempty"` // 租户 ID，用于个性化推荐
	SessionID string            `json:"session_id,omitempty"`
	Extra     map[string]string `json:"extra,omitempty"` // 额外扩展信息
}

// Client 抽象检索服务的调用方式，支持本地进程内实现与 HTTP 远程实现。
type Client interface {
	// Search 按请求执行检索并返回结果与 query ID。
	Search(ctx context.Context, req SearchRequest) (*SearchResponse, error)
	// Index 写入或更新文档（切块并生成向量），空内容文档会被跳过。
	Index(ctx context.Context, docs []Document) error
	// DeleteSource 删除指定来源的全部文档（source 为空时报错）。
	DeleteSource(ctx context.Context, source string) error
	// Feedback 记录针对某文档的用户反馈（doc_id 与 action 必填）。
	Feedback(ctx context.Context, fb Feedback) error
	// Recommend 返回上下文感知的推荐文档列表。
	Recommend(ctx context.Context, req RecommendRequest) ([]Document, error)
}
