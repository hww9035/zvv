package retrieval

import (
	"log/slog"
	"net/http"

	"github.com/gin-gonic/gin"
)

// NewHTTPHandler 构造检索服务的 HTTP 处理器（基于 gin），供 cmd/retrieval 在 :8088 暴露检索/推荐 API；
// worker 的检索工具（search_knowledge/recommend_knowledge/feedback_knowledge）通过 HTTPClient 调用，
// evaluator 的 retrieval 模式也可经由同样的接口评测。路由与用途：
//   - GET    /healthz              存活探针（返回 {"status":"ok"}，不探测 DB）；
//   - POST   /api/v1/index         批量写入/更新文档（切块 + 向量化），返回文档数与分块数；
//   - DELETE /api/v1/sources/:source 删除指定来源下的全部文档与分块；
//   - POST   /api/v1/search        混合/向量/关键词检索，返回 query_id 与按分数排序的结果；
//   - POST   /api/v1/feedback      记录采纳/点击/拒绝反馈，用于后续重排与个性化推荐；
//   - POST   /api/v1/recommend     基于查询或租户历史/热度的推荐列表。
//
// 错误响应统一为 {"error":"..."}：请求解析或参数校验失败返回 400，存储/执行失败返回 500。
func NewHTTPHandler(store *Store, logger *slog.Logger) http.Handler {
	if logger == nil {
		logger = slog.Default()
	}
	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	r.Use(gin.Recovery())

	// GET /healthz：轻量存活探针，仅表示 HTTP 进程可用（不检查 Postgres）。
	r.GET("/healthz", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	})

	api := r.Group("/api/v1")

	// POST /api/v1/index：批量索引文档。请求 {"documents":[Document...]}；
	// 响应 200 {"indexed_docs":N,"indexed_chunks":M}，空内容文档会被跳过。
	api.POST("/index", func(c *gin.Context) {
		var req struct {
			Documents []Document `json:"documents"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		docs, chunks, err := store.Index(c.Request.Context(), req.Documents)
		if err != nil {
			logger.Error("retrieval index failed", "err", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"indexed_docs": docs, "indexed_chunks": chunks})
	})

	// DELETE /api/v1/sources/:source：删除指定来源的全部文档（source 为空时报错）；
	// 响应 200 {"status":"deleted","source":"..."}。
	api.DELETE("/sources/:source", func(c *gin.Context) {
		if err := store.DeleteSource(c.Request.Context(), c.Param("source")); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"status": "deleted", "source": c.Param("source")})
	})

	// POST /api/v1/search：执行检索。请求 SearchRequest{query, top_k, mode, source, filters, tenant_id}；
	// 响应 200 SearchResponse{query_id, results:[Document...]}，query_id 用于后续 feedback 关联。
	api.POST("/search", func(c *gin.Context) {
		var req SearchRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		resp, err := store.Search(c.Request.Context(), req)
		if err != nil {
			logger.Error("retrieval search failed", "err", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, resp)
	})

	// POST /api/v1/feedback：记录用户反馈。请求 Feedback{query_id, doc_id, action(accept/click/reject),
	// tenant_id, session_id, extra}；doc_id 与 action 必填，校验或写入失败返回 400，成功返回 200 {"status":"ok"}。
	api.POST("/feedback", func(c *gin.Context) {
		var fb Feedback
		if err := c.ShouldBindJSON(&fb); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		if err := store.Feedback(c.Request.Context(), fb); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	})

	// POST /api/v1/recommend：推荐文档。请求 RecommendRequest{query, source, tenant_id, limit, filters}；
	// 有 query 时按查询向量召回，无 query 时按租户历史反馈做个性化，冷启动按反馈热度/更新时间排序；
	// 响应 200 {"results":[Document...]}。
	api.POST("/recommend", func(c *gin.Context) {
		var req RecommendRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		docs, err := store.Recommend(c.Request.Context(), req)
		if err != nil {
			logger.Error("retrieval recommend failed", "err", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"results": docs})
	})

	return r
}
