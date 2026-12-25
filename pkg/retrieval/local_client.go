package retrieval

import "context"

// LocalClient adapts an in-process Store to the Client interface.
type LocalClient struct {
	store *Store
}

// NewLocalClient 创建进程内 Client，将调用直接委派给 store。
func NewLocalClient(store *Store) *LocalClient {
	return &LocalClient{store: store}
}

// Search 委托给 Store.Search 执行检索。
func (c *LocalClient) Search(ctx context.Context, req SearchRequest) (*SearchResponse, error) {
	return c.store.Search(ctx, req)
}

// Index 委托给 Store.Index 执行索引，忽略其返回的文档与分块计数。
func (c *LocalClient) Index(ctx context.Context, docs []Document) error {
	_, _, err := c.store.Index(ctx, docs)
	return err
}

// DeleteSource 委托给 Store.DeleteSource 删除指定来源。
func (c *LocalClient) DeleteSource(ctx context.Context, source string) error {
	return c.store.DeleteSource(ctx, source)
}

// Feedback 委托给 Store.Feedback 记录反馈。
func (c *LocalClient) Feedback(ctx context.Context, fb Feedback) error {
	return c.store.Feedback(ctx, fb)
}

// Recommend 委托给 Store.Recommend 生成推荐结果。
func (c *LocalClient) Recommend(ctx context.Context, req RecommendRequest) ([]Document, error) {
	return c.store.Recommend(ctx, req)
}
