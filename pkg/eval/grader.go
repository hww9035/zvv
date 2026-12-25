package eval

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"zvv/pkg/agent"
	"zvv/pkg/llm"
)

// GraderSpec 描述评分器类型及其参数，Type 取 contains、regex、tool_used 或 llm_judge。
type GraderSpec struct {
	Type     string   `json:"type"`               // 评分器类型
	Expected string   `json:"expected,omitempty"` // 期望输出，contains 未指定列表时作为唯一匹配项，llm_judge 作为参考答案
	Contains []string `json:"contains,omitempty"` // contains 评分器需包含的子串列表
	Pattern  string   `json:"pattern,omitempty"`  // regex 评分器的正则表达式
	Tool     string   `json:"tool,omitempty"`     // tool_used 评分器要求成功调用的工具名
	Rubric   string   `json:"rubric,omitempty"`   // llm_judge 评分器的评分细则
}

// Grader 根据输出与事件判定用例是否通过，返回通过结果与说明；err 表示评分过程本身出错。
type Grader interface {
	// Grade 对 agent 输出和事件列表评分，返回是否通过、说明文本及执行错误。
	Grade(ctx context.Context, output string, events []agent.Event) (pass bool, detail string, err error)
}

// BuildGrader 根据 spec 类型构造对应评分器；参数缺失、正则非法、缺少 LLM 网关
// 或类型未知时返回错误。
func BuildGrader(spec GraderSpec, gw llm.Gateway, judgeModel string) (Grader, error) {
	switch spec.Type {
	case "contains":
		wants := spec.Contains
		if len(wants) == 0 && spec.Expected != "" {
			wants = []string{spec.Expected}
		}
		if len(wants) == 0 {
			return nil, fmt.Errorf("eval: contains grader needs expected or contains")
		}
		return &containsGrader{wants: wants}, nil
	case "regex":
		if spec.Pattern == "" {
			return nil, fmt.Errorf("eval: regex grader needs pattern")
		}
		re, err := regexp.Compile(spec.Pattern)
		if err != nil {
			return nil, fmt.Errorf("eval: invalid regex: %w", err)
		}
		return &regexGrader{re: re}, nil
	case "tool_used":
		if spec.Tool == "" {
			return nil, fmt.Errorf("eval: tool_used grader needs tool")
		}
		return &toolUsedGrader{tool: spec.Tool}, nil
	case "llm_judge":
		if gw == nil {
			return nil, fmt.Errorf("eval: llm_judge grader needs an llm gateway")
		}
		return &llmJudgeGrader{gw: gw, model: judgeModel, rubric: spec.Rubric, expected: spec.Expected}, nil
	default:
		return nil, fmt.Errorf("eval: unknown grader type %q", spec.Type)
	}
}

// containsGrader 要求输出（大小写不敏感）包含全部指定子串。
type containsGrader struct{ wants []string }

// Grade 检查输出是否包含所有期望子串，缺失时返回首个未匹配项说明。
func (g *containsGrader) Grade(_ context.Context, output string, _ []agent.Event) (bool, string, error) {
	lower := strings.ToLower(output)
	for _, w := range g.wants {
		if !strings.Contains(lower, strings.ToLower(w)) {
			return false, fmt.Sprintf("output does not contain %q", w), nil
		}
	}
	return true, "contains all expected substrings", nil
}

// regexGrader 要求输出匹配指定正则表达式。
type regexGrader struct{ re *regexp.Regexp }

// Grade 用正则匹配输出，返回是否匹配及说明。
func (g *regexGrader) Grade(_ context.Context, output string, _ []agent.Event) (bool, string, error) {
	if g.re.MatchString(output) {
		return true, "regex matched", nil
	}
	return false, fmt.Sprintf("regex %q did not match", g.re.String()), nil
}

// toolUsedGrader 要求指定工具在事件流中被成功调用过（非错误结束）。
type toolUsedGrader struct{ tool string }

// Grade 遍历事件，找到 ToolCallEnd 且工具名匹配、非错误即通过；解析失败的事件被跳过。
func (g *toolUsedGrader) Grade(_ context.Context, _ string, events []agent.Event) (bool, string, error) {
	for _, ev := range events {
		if ev.Type != agent.EventToolCallEnd {
			continue
		}
		var p agent.ToolCallPayload
		if err := json.Unmarshal(ev.Payload, &p); err != nil {
			continue
		}
		if p.ToolName == g.tool && !p.IsError {
			return true, fmt.Sprintf("tool %s was called successfully", g.tool), nil
		}
	}
	return false, fmt.Sprintf("tool %s was not called successfully", g.tool), nil
}

// llmJudgeGrader 通过 LLM 裁判判断输出是否满足 rubric 或期望答案。
type llmJudgeGrader struct {
	gw       llm.Gateway // 用于调用裁判模型的 LLM 网关
	model    string      // 裁判模型名
	rubric   string      // 评分细则，可为空
	expected string      // 期望答案，可为空
}

// Grade 构造包含 rubric/期望答案与实际输出（截断至 8000 字节）的提示调用裁判模型，
// 解析其 JSON 响应中的 pass 与 reason；解析失败时做宽松的 `"pass": true` 文本匹配。
func (g *llmJudgeGrader) Grade(ctx context.Context, output string, _ []agent.Event) (bool, string, error) {
	user := strings.Builder{}
	if g.rubric != "" {
		fmt.Fprintf(&user, "Rubric:\n%s\n\n", g.rubric)
	}
	if g.expected != "" {
		fmt.Fprintf(&user, "Expected:\n%s\n\n", g.expected)
	}
	out := output
	if len(out) > 8000 {
		out = out[:8000]
	}
	fmt.Fprintf(&user, "Actual output:\n%s\n", out)
	resp, err := g.gw.Chat(ctx, &llm.Request{
		Model:  g.model,
		System: `You are a strict evaluator. Decide whether the actual output satisfies the rubric/expected answer. Respond ONLY with JSON: {"pass": true, "reason": "..."}`,
		Messages: []llm.Message{
			llm.UserMessage(llm.TextBlock(user.String())),
		},
		MaxTokens: 400,
	})
	if err != nil {
		return false, "", err
	}
	text := agent.ExtractText(resp.Content)
	var parsed struct {
		Pass   bool   `json:"pass"`
		Reason string `json:"reason"`
	}
	start := strings.Index(text, "{")
	end := strings.LastIndex(text, "}")
	if start >= 0 && end > start {
		if err := json.Unmarshal([]byte(text[start:end+1]), &parsed); err == nil {
			return parsed.Pass, parsed.Reason, nil
		}
	}
	if strings.Contains(strings.ToLower(text), `"pass": true`) || strings.Contains(strings.ToLower(text), `"pass":true`) {
		return true, text, nil
	}
	return false, fmt.Sprintf("unparseable judge response: %s", text), nil
}
