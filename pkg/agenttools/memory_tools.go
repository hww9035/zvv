package agenttools

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"zvv/pkg/memory"
	"zvv/pkg/toolcall"
)

// RegisterMemoryTools 注册内置的 remember 与 recall 记忆工具；已存在的同名工具会被跳过，注册失败时返回错误。
func RegisterMemoryTools(ctx context.Context, reg toolcall.Registry) error {
	tools := []toolcall.Tool{
		{
			Name:        "remember",
			Description: "Save a memory. Session memories are recalled within the same session; long_term memories persist across sessions for this agent.",
			InputSchema: json.RawMessage(`{
				"type":"object",
				"properties":{
					"content":{"type":"string","description":"Memory content to store"},
					"kind":{"type":"string","enum":["note","fact","preference","summary"],"description":"Memory kind (default note)"},
					"long_term":{"type":"boolean","description":"Store as long-term agent memory instead of session memory"}
				},
				"required":["content"]
			}`),
			Risk:    toolcall.RiskSafe,
			Source:  toolcall.SourceBuiltin,
			Timeout: 30 * time.Second,
			Handler: handleRemember,
		},
		{
			Name:        "recall",
			Description: "Search session and long-term memory for entries relevant to the query.",
			InputSchema: json.RawMessage(`{
				"type":"object",
				"properties":{
					"query":{"type":"string","description":"What to search for"},
					"limit":{"type":"integer","minimum":1,"maximum":20,"description":"Maximum entries to return (default 5)"}
				},
				"required":["query"]
			}`),
			Risk:    toolcall.RiskSafe,
			Source:  toolcall.SourceBuiltin,
			Timeout: 30 * time.Second,
			Handler: handleRecall,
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

// handleRemember 处理 remember 工具：将内容写入会话级（session:<SessionID>）或长期 agent 级（agent:<Agent>）记忆，
// kind 缺省为 note；记忆存储未配置或写入失败时返回 IsError 结果。
func handleRemember(ctx context.Context, call toolcall.Call) (*toolcall.Result, error) {
	env := toolcall.EnvFrom(ctx)
	if env == nil || env.Memory == nil {
		return &toolcall.Result{Content: "memory store is not configured", IsError: true}, nil
	}
	var in struct {
		Content  string `json:"content"`
		Kind     string `json:"kind"`
		LongTerm bool   `json:"long_term"`
	}
	if err := json.Unmarshal(call.Input, &in); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.Content) == "" {
		return &toolcall.Result{Content: "content must not be empty", IsError: true}, nil
	}
	kind := in.Kind
	if kind == "" {
		kind = "note"
	}
	scope := "session:" + env.SessionID
	if in.LongTerm {
		scope = "agent:" + env.Agent
	}
	id, err := env.Memory.Add(ctx, memory.Entry{
		TenantID: env.TenantID,
		Scope:    scope,
		Kind:     kind,
		Content:  in.Content,
		Metadata: map[string]string{"session_id": env.SessionID, "run_id": env.RunID},
	})
	if err != nil {
		return &toolcall.Result{Content: fmt.Sprintf("remember failed: %v", err), IsError: true}, nil
	}
	return &toolcall.Result{Content: fmt.Sprintf("saved memory %s (scope=%s)", id, scope)}, nil
}

// handleRecall 处理 recall 工具：分别在当前会话与 agent 长期两个 scope 中检索并按 ID 去重，按 score 降序截取 limit（1–20，默认 5）条，
// 以 "- [scope/kind] content" 格式返回；无结果时返回提示文本。
func handleRecall(ctx context.Context, call toolcall.Call) (*toolcall.Result, error) {
	env := toolcall.EnvFrom(ctx)
	if env == nil || env.Memory == nil {
		return &toolcall.Result{Content: "memory store is not configured", IsError: true}, nil
	}
	var in struct {
		Query string `json:"query"`
		Limit int    `json:"limit"`
	}
	if err := json.Unmarshal(call.Input, &in); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.Query) == "" {
		return &toolcall.Result{Content: "query must not be empty", IsError: true}, nil
	}
	limit := in.Limit
	if limit <= 0 {
		limit = 5
	}
	if limit > 20 {
		limit = 20
	}
	scopes := []string{"session:" + env.SessionID, "agent:" + env.Agent}
	seen := map[string]bool{}
	var all []memory.Entry
	for _, scope := range scopes {
		entries, err := env.Memory.Search(ctx, env.TenantID, scope, in.Query, limit)
		if err != nil {
			return &toolcall.Result{Content: fmt.Sprintf("recall failed: %v", err), IsError: true}, nil
		}
		for _, e := range entries {
			if seen[e.ID] {
				continue
			}
			seen[e.ID] = true
			all = append(all, e)
		}
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].Score > all[j].Score })
	if len(all) > limit {
		all = all[:limit]
	}
	if len(all) == 0 {
		return &toolcall.Result{Content: "no relevant memories found"}, nil
	}
	var b strings.Builder
	for _, e := range all {
		fmt.Fprintf(&b, "- [%s/%s] %s\n", e.Scope, e.Kind, e.Content)
	}
	return &toolcall.Result{Content: strings.TrimRight(b.String(), "\n")}, nil
}
