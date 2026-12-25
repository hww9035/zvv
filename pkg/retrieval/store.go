package retrieval

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"zvv/pkg/memory"
)

// StoreOptions 是 Store 的可选参数，零值字段会使用默认值。
type StoreOptions struct {
	DefaultTopK int // 默认返回条数，默认 8
	// RerankWeight controls how much feedback quality (0..1) influences final scores.
	RerankWeight float64      // 反馈质量分在最终得分中的权重，默认 0.15
	Logger       *slog.Logger // 日志器，默认 slog.Default()
}

// Store 是基于 PostgreSQL（pgvector）的检索存储，实现 Client 的本地核心逻辑。
type Store struct {
	pool     *pgxpool.Pool   // 数据库连接池
	embedder memory.Embedder // 文本向量化器，默认 memory.HashEmbedder
	topK     int             // 默认返回条数
	weight   float64         // 反馈质量分权重
	logger   *slog.Logger    // 日志器
}

// NewStore 创建检索存储，embedder 为空时回退到哈希嵌入器，
// DefaultTopK 默认 8，RerankWeight 非法（<=0 或 >1）时默认 0.15。
func NewStore(pool *pgxpool.Pool, embedder memory.Embedder, opts StoreOptions) *Store {
	if embedder == nil {
		embedder = &memory.HashEmbedder{}
	}
	if opts.DefaultTopK <= 0 {
		opts.DefaultTopK = 8
	}
	if opts.RerankWeight <= 0 || opts.RerankWeight > 1 {
		opts.RerankWeight = 0.15
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	return &Store{
		pool:     pool,
		embedder: embedder,
		topK:     opts.DefaultTopK,
		weight:   opts.RerankWeight,
		logger:   opts.Logger,
	}
}

// vectorLiteral 将向量编码为 pgvector 文本字面量格式，如 "[0.100000,0.200000]"。
func vectorLiteral(v []float32) string {
	var b strings.Builder
	b.WriteByte('[')
	for i, x := range v {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatFloat(float64(x), 'f', 6, 64))
	}
	b.WriteByte(']')
	return b.String()
}

// Index upserts documents, chunks their content and writes embeddings.
func (s *Store) Index(ctx context.Context, docs []Document) (int, int, error) {
	indexedDocs, indexedChunks := 0, 0
	for _, d := range docs {
		if strings.TrimSpace(d.Content) == "" {
			continue
		}
		if d.ID == "" {
			d.ID = uuid.NewString()
		}
		if d.Source == "" {
			d.Source = "default"
		}
		// 按 800 字符、100 字符重叠切块后批量生成向量。
		chunks := ChunkText(d.Content, 800, 100)
		if len(chunks) == 0 {
			continue
		}
		embs, err := s.embedder.Embed(ctx, chunks)
		if err != nil {
			return indexedDocs, indexedChunks, fmt.Errorf("retrieval: embed doc %s: %w", d.ID, err)
		}
		if len(embs) != len(chunks) {
			return indexedDocs, indexedChunks, fmt.Errorf("retrieval: embedding count mismatch for doc %s", d.ID)
		}
		meta := d.Metadata
		if meta == nil {
			meta = map[string]string{}
		}
		metaRaw, _ := json.Marshal(meta)

		// 单文档一个事务：upsert 文档、清空旧分块、写入新分块及其向量。
		tx, err := s.pool.Begin(ctx)
		if err != nil {
			return indexedDocs, indexedChunks, err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO retrieval_docs (id, source, title, content, metadata, created_at, updated_at)
			 VALUES ($1,$2,$3,$4,$5,now(),now())
			 ON CONFLICT (id) DO UPDATE SET
			   source=EXCLUDED.source, title=EXCLUDED.title, content=EXCLUDED.content,
			   metadata=EXCLUDED.metadata, updated_at=now()`,
			d.ID, d.Source, d.Title, d.Content, metaRaw); err != nil {
			_ = tx.Rollback(ctx)
			return indexedDocs, indexedChunks, fmt.Errorf("retrieval: upsert doc: %w", err)
		}
		if _, err := tx.Exec(ctx, `DELETE FROM retrieval_chunks WHERE doc_id=$1`, d.ID); err != nil {
			_ = tx.Rollback(ctx)
			return indexedDocs, indexedChunks, fmt.Errorf("retrieval: clear chunks: %w", err)
		}
		for i, chunk := range chunks {
			// 分块 ID 约定为 "<docID>#<序号>"。
			chunkID := fmt.Sprintf("%s#%d", d.ID, i)
			if _, err := tx.Exec(ctx,
				`INSERT INTO retrieval_chunks (id, doc_id, source, chunk_index, content, embedding)
				 VALUES ($1,$2,$3,$4,$5,$6::vector)`,
				chunkID, d.ID, d.Source, i, chunk, vectorLiteral(embs[i])); err != nil {
				_ = tx.Rollback(ctx)
				return indexedDocs, indexedChunks, fmt.Errorf("retrieval: insert chunk: %w", err)
			}
		}
		if err := tx.Commit(ctx); err != nil {
			return indexedDocs, indexedChunks, fmt.Errorf("retrieval: commit doc: %w", err)
		}
		indexedDocs++
		indexedChunks += len(chunks)
	}
	return indexedDocs, indexedChunks, nil
}

// DeleteSource 删除指定来源的全部文档（分块通过外键级联删除）；source 为空时返回错误。
func (s *Store) DeleteSource(ctx context.Context, source string) error {
	if source == "" {
		return fmt.Errorf("retrieval: source is required")
	}
	_, err := s.pool.Exec(ctx, `DELETE FROM retrieval_docs WHERE source=$1`, source)
	if err != nil {
		return fmt.Errorf("retrieval: delete source: %w", err)
	}
	return nil
}

// scoredChunk 是检索过程中用于合并与排序的候选分块及其各阶段得分。
type scoredChunk struct {
	chunkID  string            // 分块 ID
	docID    string            // 所属文档 ID
	title    string            // 文档标题
	source   string            // 文档来源
	content  string            // 分块正文
	metadata map[string]string // 文档元数据
	vecScore float64           // 向量相似度得分（0..1）
	kwScore  float64           // 关键词匹配得分（0..1）
	score    float64           // 最终融合得分
}

// Search 执行混合/向量/关键词检索并对结果重排：
// 召回阶段向量与关键词各取 topK*4 个候选分块并按 chunkID 合并；
// 打分阶段基础分为向量分（hybrid 为 0.7*向量 + 0.3*关键词），
// 最终得分 = (1-weight)*基础分 + weight*反馈质量分；同文档取最佳分块，过滤后截断至 topK。
func (s *Store) Search(ctx context.Context, req SearchRequest) (*SearchResponse, error) {
	if strings.TrimSpace(req.Query) == "" {
		return &SearchResponse{QueryID: uuid.NewString(), Results: []Document{}}, nil
	}
	topK := req.TopK
	if topK <= 0 {
		topK = s.topK
	}
	if topK > 50 {
		topK = 50
	}
	mode := req.Mode
	if mode == "" {
		mode = ModeHybrid
	}

	cands := map[string]*scoredChunk{}
	// 每个召回通道多取候选（4 倍），融合后再截断到 topK。
	recallLimit := topK * 4

	if mode == ModeVector || mode == ModeHybrid {
		emb, err := s.embedder.Embed(ctx, []string{req.Query})
		if err != nil {
			return nil, fmt.Errorf("retrieval: embed query: %w", err)
		}
		if len(emb) > 0 {
			rows, err := s.pool.Query(ctx,
				`SELECT c.id, c.doc_id, c.source, c.content, d.title, COALESCE(d.metadata,'{}'::jsonb),
				        1 - (c.embedding <=> $1::vector) AS sim
				 FROM retrieval_chunks c JOIN retrieval_docs d ON d.id = c.doc_id
				 WHERE ($2 = '' OR c.source = $2)
				 ORDER BY c.embedding <=> $1::vector LIMIT $3`,
				vectorLiteral(emb[0]), req.Source, recallLimit)
			if err != nil {
				return nil, fmt.Errorf("retrieval: vector recall: %w", err)
			}
			for rows.Next() {
				var (
					c   scoredChunk
					raw []byte
				)
				if err := rows.Scan(&c.chunkID, &c.docID, &c.source, &c.content, &c.title, &raw, &c.vecScore); err != nil {
					rows.Close()
					return nil, fmt.Errorf("retrieval: scan vector candidate: %w", err)
				}
				c.metadata = decodeMetadata(raw)
				if existing, ok := cands[c.chunkID]; !ok || c.vecScore > existing.vecScore {
					cands[c.chunkID] = &c
				}
			}
			rows.Close()
		}
	}

	if mode == ModeKeyword || mode == ModeHybrid {
		tokens := queryTokens(req.Query)
		if len(tokens) > 0 {
			conds := make([]string, 0, len(tokens))
			args := []any{req.Source, recallLimit}
			for i, tok := range tokens {
				conds = append(conds, fmt.Sprintf("c.content ILIKE $%d", i+3))
				args = append(args, "%"+escapeLike(tok)+"%")
			}
			q := fmt.Sprintf(
				`SELECT c.id, c.doc_id, c.source, c.content, d.title, COALESCE(d.metadata,'{}'::jsonb)
				 FROM retrieval_chunks c JOIN retrieval_docs d ON d.id = c.doc_id
				 WHERE ($1 = '' OR c.source = $1) AND (%s)
				 LIMIT $2`, strings.Join(conds, " OR "))
			rows, err := s.pool.Query(ctx, q, args...)
			if err != nil {
				return nil, fmt.Errorf("retrieval: keyword recall: %w", err)
			}
			for rows.Next() {
				var (
					c   scoredChunk
					raw []byte
				)
				if err := rows.Scan(&c.chunkID, &c.docID, &c.source, &c.content, &c.title, &raw); err != nil {
					rows.Close()
					return nil, fmt.Errorf("retrieval: scan keyword candidate: %w", err)
				}
				c.metadata = decodeMetadata(raw)
				c.kwScore = keywordScore(tokens, c.content)
				if existing, ok := cands[c.chunkID]; ok {
					existing.kwScore = math.Max(existing.kwScore, c.kwScore)
				} else {
					cands[c.chunkID] = &c
				}
			}
			rows.Close()
		}
	}

	if len(cands) == 0 {
		return &SearchResponse{QueryID: uuid.NewString(), Results: []Document{}}, nil
	}

	docIDs := make([]string, 0, len(cands))
	for _, c := range cands {
		docIDs = append(docIDs, c.docID)
	}
	quality := s.qualityScores(ctx, docIDs)

	// Coarse merge + fine rerank by blended score and feedback quality.
	// 每个文档保留得分最高的分块；质量分缺失时为 0。
	best := map[string]*scoredChunk{}
	for _, c := range cands {
		var base float64
		switch mode {
		case ModeVector:
			base = c.vecScore
		case ModeKeyword:
			base = c.kwScore
		default:
			base = 0.7*c.vecScore + 0.3*c.kwScore
		}
		q := quality[c.docID]
		c.score = (1-s.weight)*base + s.weight*q
		if existing, ok := best[c.docID]; !ok || c.score > existing.score {
			best[c.docID] = c
		}
	}

	ranked := make([]*scoredChunk, 0, len(best))
	for _, c := range best {
		if !matchesFilters(c.metadata, req.Filters) {
			continue
		}
		ranked = append(ranked, c)
	}
	sort.SliceStable(ranked, func(i, j int) bool { return ranked[i].score > ranked[j].score })
	if len(ranked) > topK {
		ranked = ranked[:topK]
	}

	results := make([]Document, 0, len(ranked))
	resultIDs := make([]string, 0, len(ranked))
	for _, c := range ranked {
		results = append(results, Document{
			ID:       c.docID,
			Title:    c.title,
			Source:   c.source,
			Content:  truncateRunes(c.content, 2000),
			Metadata: c.metadata,
			Score:    roundScore(c.score),
		})
		resultIDs = append(resultIDs, c.docID)
	}

	// 记录查询与结果文档 ID，供后续反馈关联；写库失败不影响检索结果。
	queryID := uuid.NewString()
	idsRaw, _ := json.Marshal(resultIDs)
	_, _ = s.pool.Exec(ctx,
		`INSERT INTO retrieval_queries (id, tenant_id, query, source, result_ids) VALUES ($1,$2,$3,$4,$5)`,
		queryID, req.TenantID, req.Query, req.Source, idsRaw)

	return &SearchResponse{QueryID: queryID, Results: results}, nil
}

// Feedback 追加一条反馈记录（doc_id 与 action 必填），extra 以 JSON 存储。
func (s *Store) Feedback(ctx context.Context, fb Feedback) error {
	if fb.DocID == "" || fb.Action == "" {
		return fmt.Errorf("retrieval: doc_id and action are required")
	}
	if fb.QueryID == "" {
		fb.QueryID = ""
	}
	extra := fb.Extra
	if extra == nil {
		extra = map[string]string{}
	}
	extraRaw, _ := json.Marshal(extra)
	_, err := s.pool.Exec(ctx,
		`INSERT INTO retrieval_feedback (id, query_id, doc_id, action, tenant_id, session_id, extra, created_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,now())`,
		uuid.NewString(), fb.QueryID, fb.DocID, fb.Action, fb.TenantID, fb.SessionID, extraRaw)
	if err != nil {
		return fmt.Errorf("retrieval: insert feedback: %w", err)
	}
	return nil
}

// Recommend returns context-aware candidate assets. It uses the query text,
// or (when empty) the tenant's recently accepted docs to build a personalized
// query vector, falling back to popularity-ranked docs.
func (s *Store) Recommend(ctx context.Context, req RecommendRequest) ([]Document, error) {
	limit := req.Limit
	if limit <= 0 {
		limit = 5
	}
	if limit > 20 {
		limit = 20
	}

	var queryVec []float32
	if strings.TrimSpace(req.Query) != "" {
		emb, err := s.embedder.Embed(ctx, []string{req.Query})
		if err == nil && len(emb) > 0 {
			queryVec = emb[0]
		}
	} else if req.TenantID != "" {
		queryVec = s.personalVector(ctx, req.TenantID)
	}

	if len(queryVec) > 0 {
		rows, err := s.pool.Query(ctx,
			`SELECT c.id, c.doc_id, c.source, c.content, d.title, COALESCE(d.metadata,'{}'::jsonb),
			        1 - (c.embedding <=> $1::vector) AS sim
			 FROM retrieval_chunks c JOIN retrieval_docs d ON d.id = c.doc_id
			 WHERE ($2 = '' OR c.source = $2)
			 ORDER BY c.embedding <=> $1::vector LIMIT $3`,
			vectorLiteral(queryVec), req.Source, limit*4)
		if err != nil {
			return nil, fmt.Errorf("retrieval: recommend recall: %w", err)
		}
		cands := map[string]*scoredChunk{}
		for rows.Next() {
			var (
				c   scoredChunk
				raw []byte
			)
			if err := rows.Scan(&c.chunkID, &c.docID, &c.source, &c.content, &c.title, &raw, &c.vecScore); err != nil {
				rows.Close()
				return nil, fmt.Errorf("retrieval: scan recommend candidate: %w", err)
			}
			c.metadata = decodeMetadata(raw)
			if existing, ok := cands[c.docID]; !ok || c.vecScore > existing.vecScore {
				cands[c.docID] = &c
			}
		}
		rows.Close()
		if len(cands) > 0 {
			docIDs := make([]string, 0, len(cands))
			for _, c := range cands {
				docIDs = append(docIDs, c.docID)
			}
			quality := s.qualityScores(ctx, docIDs)
			ranked := make([]*scoredChunk, 0, len(cands))
			for _, c := range cands {
				if !matchesFilters(c.metadata, req.Filters) {
					continue
				}
				// 向量相似度与反馈质量分加权融合，按文档去重后取最高分。
				c.score = (1-s.weight)*c.vecScore + s.weight*quality[c.docID]
				ranked = append(ranked, c)
			}
			sort.SliceStable(ranked, func(i, j int) bool { return ranked[i].score > ranked[j].score })
			if len(ranked) > limit {
				ranked = ranked[:limit]
			}
			out := make([]Document, 0, len(ranked))
			for _, c := range ranked {
				out = append(out, Document{ID: c.docID, Title: c.title, Source: c.source, Content: truncateRunes(c.content, 1500), Metadata: c.metadata, Score: roundScore(c.score)})
			}
			return out, nil
		}
	}

	// Popularity fallback for cold start.
	rows, err := s.pool.Query(ctx,
		`SELECT d.id, d.title, d.source, d.content, COALESCE(d.metadata,'{}'::jsonb),
		        COALESCE(f.net, 0) AS net
		 FROM retrieval_docs d
		 LEFT JOIN (
		   SELECT doc_id, SUM(CASE action WHEN 'accept' THEN 1.0 WHEN 'click' THEN 0.5 WHEN 'reject' THEN -1.0 ELSE 0 END) AS net
		   FROM retrieval_feedback GROUP BY doc_id
		 ) f ON f.doc_id = d.id
		 WHERE ($1 = '' OR d.source = $1)
		 ORDER BY net DESC, d.updated_at DESC LIMIT $2`, req.Source, limit*2)
	if err != nil {
		return nil, fmt.Errorf("retrieval: recommend popular: %w", err)
	}
	defer rows.Close()
	out := []Document{}
	for rows.Next() {
		var (
			d   Document
			raw []byte
			net float64
		)
		if err := rows.Scan(&d.ID, &d.Title, &d.Source, &d.Content, &raw, &net); err != nil {
			return nil, fmt.Errorf("retrieval: scan popular: %w", err)
		}
		d.Metadata = decodeMetadata(raw)
		if !matchesFilters(d.Metadata, req.Filters) {
			continue
		}
		d.Content = truncateRunes(d.Content, 1500)
		// 将净反馈分（accept=+1、click=+0.5、reject=-1）经 tanh 压缩映射到 0..1。
		d.Score = roundScore(0.5 + 0.5*math.Tanh(net/3))
		out = append(out, d)
		if len(out) >= limit {
			break
		}
	}
	return out, rows.Err()
}

// personalVector 由租户最近有正向反馈（accept/click）的文档构建个性化查询向量：
// 取最近 20 篇文档的首块（chunk_index=0）向量求均值并做 L2 归一化；
// 无数据或查询出错时返回 nil，调用方退回热度推荐。
func (s *Store) personalVector(ctx context.Context, tenantID string) []float32 {
	rows, err := s.pool.Query(ctx,
		`SELECT doc_id FROM retrieval_feedback
		 WHERE tenant_id=$1 AND action IN ('accept','click')
		 GROUP BY doc_id ORDER BY MAX(created_at) DESC LIMIT 20`, tenantID)
	if err != nil {
		return nil
	}
	var docIDs []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			docIDs = append(docIDs, id)
		}
	}
	rows.Close()
	if len(docIDs) == 0 {
		return nil
	}
	vecRows, err := s.pool.Query(ctx,
		`SELECT embedding::text FROM retrieval_chunks WHERE doc_id = ANY($1) AND chunk_index = 0`, docIDs)
	if err != nil {
		return nil
	}
	defer vecRows.Close()
	var sum []float32
	count := 0
	for vecRows.Next() {
		var raw string
		if vecRows.Scan(&raw) != nil {
			continue
		}
		v := parseVector(raw)
		if len(v) == 0 {
			continue
		}
		if sum == nil {
			sum = make([]float32, len(v))
		}
		if len(v) != len(sum) {
			continue
		}
		for i := range v {
			sum[i] += v[i]
		}
		count++
	}
	if count == 0 || sum == nil {
		return nil
	}
	var norm float64
	for i := range sum {
		sum[i] /= float32(count)
		norm += float64(sum[i]) * float64(sum[i])
	}
	if norm > 0 {
		inv := float32(1 / math.Sqrt(norm))
		for i := range sum {
			sum[i] *= inv
		}
	}
	return sum
}

// qualityScores 计算给定文档的反馈质量分（0..1）：net 为 accept(+1.0)、click(+0.5)、
// reject(-1.0) 之和，映射公式为 0.5 + 0.5*tanh(net/3)；查询失败时返回空 map。
func (s *Store) qualityScores(ctx context.Context, docIDs []string) map[string]float64 {
	out := map[string]float64{}
	if len(docIDs) == 0 {
		return out
	}
	rows, err := s.pool.Query(ctx,
		`SELECT doc_id, COALESCE(SUM(CASE action
		   WHEN 'accept' THEN 1.0 WHEN 'click' THEN 0.5 WHEN 'reject' THEN -1.0 ELSE 0 END), 0)
		 FROM retrieval_feedback WHERE doc_id = ANY($1) GROUP BY doc_id`, docIDs)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var (
			id  string
			net float64
		)
		if rows.Scan(&id, &net) == nil {
			out[id] = 0.5 + 0.5*math.Tanh(net/3)
		}
	}
	return out
}

// decodeMetadata 将 JSON 元数据解析为 map，空输入或解析失败时返回空 map。
func decodeMetadata(raw []byte) map[string]string {
	out := map[string]string{}
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &out)
	}
	return out
}

// matchesFilters 判断元数据是否满足所有过滤条件（键存在且值完全相等）。
func matchesFilters(meta, filters map[string]string) bool {
	for k, v := range filters {
		if meta[k] != v {
			return false
		}
	}
	return true
}

// escapeLike 转义 LIKE 模式中的反斜杠、% 和 _，防止用户输入被当作通配符。
func escapeLike(s string) string {
	s = strings.ReplaceAll(s, "\\", "\\\\")
	s = strings.ReplaceAll(s, "%", "\\%")
	s = strings.ReplaceAll(s, "_", "\\_")
	return s
}

// roundScore 将得分四舍五入保留 4 位小数。
func roundScore(f float64) float64 {
	return math.Round(f*10000) / 10000
}

// parseVector 解析 pgvector 文本格式（如 "[0.1,0.2]"）为 float32 切片，解析失败返回 nil。
func parseVector(s string) []float32 {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "[")
	s = strings.TrimSuffix(s, "]")
	if s == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	out := make([]float32, 0, len(parts))
	for _, p := range parts {
		f, err := strconv.ParseFloat(strings.TrimSpace(p), 32)
		if err != nil {
			return nil
		}
		out = append(out, float32(f))
	}
	return out
}

// 占位引用 time 包，避免未使用 import（保留原有依赖）。
var _ = time.Now
