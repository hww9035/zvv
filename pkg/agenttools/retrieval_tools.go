package agenttools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"zvv/pkg/retrieval"
	"zvv/pkg/toolcall"
)

// RegisterRetrievalTools 注册内置的知识检索工具 search_knowledge、recommend_knowledge 与 feedback_knowledge；
// 已存在的同名工具会被跳过，注册失败时返回错误。
func RegisterRetrievalTools(ctx context.Context, reg toolcall.Registry) error {
	tools := []toolcall.Tool{
		{
			Name: "search_knowledge",
			Description: "Search the retrieval service for indexed code snippets, documentation, knowledge base entries, templates, plugins and project assets. " +
				"Returns a query_id and ranked results; use feedback_knowledge to report which results were useful.",
			InputSchema: json.RawMessage(`{
				"type":"object",
				"properties":{
					"query":{"type":"string","description":"What to search for"},
					"top_k":{"type":"integer","minimum":1,"maximum":20,"description":"Number of results (default 8)"},
					"source":{"type":"string","description":"Restrict to a source, e.g. 'repo', 'docs', 'snippets', 'templates', 'plugins'"},
					"mode":{"type":"string","enum":["hybrid","vector","keyword"],"description":"Recall mode (default hybrid)"}
				},
				"required":["query"]
			}`),
			Risk:    toolcall.RiskSafe,
			Source:  toolcall.SourceBuiltin,
			Timeout: 30 * time.Second,
			Handler: handleSearchKnowledge,
		},
		{
			Name:        "recommend_knowledge",
			Description: "Recommend relevant knowledge/assets for the current context (code snippets, templates, plugins). Uses the query when provided, otherwise personalizes from the tenant's previously accepted items.",
			InputSchema: json.RawMessage(`{
				"type":"object",
				"properties":{
					"query":{"type":"string","description":"Optional context query"},
					"source":{"type":"string","description":"Optional source filter"},
					"limit":{"type":"integer","minimum":1,"maximum":20,"description":"Number of items (default 5)"}
				}
			}`),
			Risk:    toolcall.RiskSafe,
			Source:  toolcall.SourceBuiltin,
			Timeout: 30 * time.Second,
			Handler: handleRecommendKnowledge,
		},
		{
			Name:        "feedback_knowledge",
			Description: "Report whether a retrieval/recommendation result was useful (accept, click, reject). Feeds back into ranking and personalization.",
			InputSchema: json.RawMessage(`{
				"type":"object",
				"properties":{
					"query_id":{"type":"string","description":"query_id returned by search_knowledge"},
					"doc_id":{"type":"string","description":"Document id returned by search_knowledge/recommend_knowledge"},
					"action":{"type":"string","enum":["accept","click","reject"],"description":"Feedback action"}
				},
				"required":["doc_id","action"]
			}`),
			Risk:    toolcall.RiskSafe,
			Source:  toolcall.SourceBuiltin,
			Timeout: 15 * time.Second,
			Handler: handleFeedbackKnowledge,
		},
	}
	for _, t := range tools {
		if _, exists := reg.Get(t.Name); exists {
			continue
		}
		if err := reg.Register(ctx, t); err != nil {
			return fmt.Errorf("agenttools: register %s: %w", t.Name, err)
		}
	}
	return nil
}

// retrievalEnv 从 context 取出 ExecEnv 并确认其已配置 Retrieval 客户端，否则返回错误。
func retrievalEnv(ctx context.Context) (*toolcall.ExecEnv, error) {
	env := toolcall.EnvFrom(ctx)
	if env == nil || env.Retrieval == nil {
		return nil, fmt.Errorf("retrieval service is not configured")
	}
	return env, nil
}

// handleSearchKnowledge 调用检索服务执行查询，输出 query_id 与编号结果列表（单条内容截断到 1000 字符），
// 并附带使用 feedback_knowledge 反馈的提示；query 为空或检索失败时返回 IsError 结果。
func handleSearchKnowledge(ctx context.Context, call toolcall.Call) (*toolcall.Result, error) {
	env, err := retrievalEnv(ctx)
	if err != nil {
		return &toolcall.Result{Content: err.Error(), IsError: true}, nil
	}
	var in struct {
		Query  string `json:"query"`
		TopK   int    `json:"top_k"`
		Source string `json:"source"`
		Mode   string `json:"mode"`
	}
	if err := json.Unmarshal(call.Input, &in); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.Query) == "" {
		return &toolcall.Result{Content: "query must not be empty", IsError: true}, nil
	}
	resp, err := env.Retrieval.Search(ctx, retrieval.SearchRequest{
		Query:    in.Query,
		TopK:     in.TopK,
		Source:   in.Source,
		Mode:     in.Mode,
		TenantID: env.TenantID,
	})
	if err != nil {
		return &toolcall.Result{Content: fmt.Sprintf("search_knowledge failed: %v", err), IsError: true}, nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "query_id: %s\n", resp.QueryID)
	if len(resp.Results) == 0 {
		b.WriteString("no results")
		return &toolcall.Result{Content: b.String()}, nil
	}
	for i, d := range resp.Results {
		title := d.Title
		if title == "" {
			title = d.ID
		}
		fmt.Fprintf(&b, "%d. [%s] (%s, score=%.3f) %s\n", i+1, d.ID, d.Source, d.Score, title)
		fmt.Fprintf(&b, "%s\n", truncateText(d.Content, 1000))
	}
	b.WriteString(`Use feedback_knowledge with this query_id and a doc_id (action accept/click/reject) to record which results were useful.`)
	return &toolcall.Result{Content: strings.TrimRight(b.String(), "\n")}, nil
}

// handleRecommendKnowledge 调用推荐接口返回与当前上下文相关的条目（单条内容截断到 800 字符）；
// 无推荐时返回提示文本，调用失败时返回 IsError 结果。
func handleRecommendKnowledge(ctx context.Context, call toolcall.Call) (*toolcall.Result, error) {
	env, err := retrievalEnv(ctx)
	if err != nil {
		return &toolcall.Result{Content: err.Error(), IsError: true}, nil
	}
	var in struct {
		Query  string `json:"query"`
		Source string `json:"source"`
		Limit  int    `json:"limit"`
	}
	if err := json.Unmarshal(call.Input, &in); err != nil {
		return nil, err
	}
	docs, err := env.Retrieval.Recommend(ctx, retrieval.RecommendRequest{
		Query:    in.Query,
		Source:   in.Source,
		TenantID: env.TenantID,
		Limit:    in.Limit,
	})
	if err != nil {
		return &toolcall.Result{Content: fmt.Sprintf("recommend_knowledge failed: %v", err), IsError: true}, nil
	}
	if len(docs) == 0 {
		return &toolcall.Result{Content: "no recommendations available"}, nil
	}
	var b strings.Builder
	for i, d := range docs {
		title := d.Title
		if title == "" {
			title = d.ID
		}
		fmt.Fprintf(&b, "%d. [%s] (%s, score=%.3f) %s\n", i+1, d.ID, d.Source, d.Score, title)
		fmt.Fprintf(&b, "%s\n", truncateText(d.Content, 800))
	}
	return &toolcall.Result{Content: strings.TrimRight(b.String(), "\n")}, nil
}

// handleFeedbackKnowledge 将针对某次检索结果（query_id/doc_id）的反馈动作（accept/click/reject）上报给检索服务；
// 上报失败时返回 IsError 结果。
func handleFeedbackKnowledge(ctx context.Context, call toolcall.Call) (*toolcall.Result, error) {
	env, err := retrievalEnv(ctx)
	if err != nil {
		return &toolcall.Result{Content: err.Error(), IsError: true}, nil
	}
	var in struct {
		QueryID string `json:"query_id"`
		DocID   string `json:"doc_id"`
		Action  string `json:"action"`
	}
	if err := json.Unmarshal(call.Input, &in); err != nil {
		return nil, err
	}
	if err := env.Retrieval.Feedback(ctx, retrieval.Feedback{
		QueryID:   in.QueryID,
		DocID:     in.DocID,
		Action:    in.Action,
		TenantID:  env.TenantID,
		SessionID: env.SessionID,
		Extra:     map[string]string{"run_id": env.RunID, "agent": env.Agent},
	}); err != nil {
		return &toolcall.Result{Content: fmt.Sprintf("feedback_knowledge failed: %v", err), IsError: true}, nil
	}
	return &toolcall.Result{Content: fmt.Sprintf("recorded feedback: %s on %s", in.Action, in.DocID)}, nil
}

// truncateText 按字符（rune）数截断文本到最多 n 个字符，超出时末尾追加省略号 "…"。
func truncateText(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
