package eval

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"

	"zvv/pkg/agent"
)

// Case 描述一个评测用例：待运行的 agent、输入提示与判定方式。
type Case struct {
	ID       string            `json:"id"`                 // 用例标识，缺省由 LoadCases 生成
	Agent    string            `json:"agent"`              // agent 类型，默认 coding
	Prompt   string            `json:"prompt"`             // agent 输入，必填
	Model    string            `json:"model,omitempty"`    // 可选模型覆盖
	Grader   GraderSpec        `json:"grader"`             // 评分器配置
	Metadata map[string]string `json:"metadata,omitempty"` // 透传到运行上下文的元数据
}

// CaseResult 是单个用例执行与评分的结果。
type CaseResult struct {
	ID           string  `json:"id"`               // 用例标识
	Agent        string  `json:"agent"`            // 使用的 agent
	Pass         bool    `json:"pass"`             // 是否通过评分
	Detail       string  `json:"detail"`           // 通过/失败说明或阶段错误原因
	Error        string  `json:"error,omitempty"`  // 运行或评分过程中的错误信息
	DurationMs   int64   `json:"duration_ms"`      // 用例耗时（毫秒）
	Steps        int     `json:"steps"`            // agent 执行步数
	InputTokens  int     `json:"input_tokens"`     // 输入 token 数
	OutputTokens int     `json:"output_tokens"`    // 输出 token 数
	CostUSD      float64 `json:"cost_usd"`         // 费用（美元）
	Output       string  `json:"output,omitempty"` // agent 最终输出
}

// Report 汇总一次评测运行的用例结果与统计指标。
type Report struct {
	StartedAt    time.Time    `json:"started_at"`     // 开始时间（UTC）
	DurationMs   int64        `json:"duration_ms"`    // 总耗时（毫秒）
	Total        int          `json:"total"`          // 用例总数
	Passed       int          `json:"passed"`         // 通过数
	Failed       int          `json:"failed"`         // 失败数
	SuccessRate  float64      `json:"success_rate"`   // 通过率，Total 为 0 时为 0
	TotalTokens  int          `json:"total_tokens"`   // 所有用例输入与输出 token 之和
	TotalCostUSD float64      `json:"total_cost_usd"` // 总费用（美元）
	Cases        []CaseResult `json:"cases"`          // 按执行顺序的用例结果
}

// Runner 顺序执行评测用例，负责构建 agent、运行并调用评分器。
type Runner struct {
	Deps       agent.Deps       // agent 运行所需的依赖集合
	BaseBudget agent.Budget     // 所有用例共用的基础预算
	JudgeModel string           // llm_judge 评分器使用的裁判模型
	Logger     *slog.Logger     // 可选日志器，nil 时使用 slog.Default
	ProgressFn func(CaseResult) // 可选进度回调，每个用例完成后调用
}

// RunCases 顺序执行所有用例并汇总为 Report：累计通过数、token 用量与费用，
// 逐用例触发 ProgressFn 并记录日志，最后计算总耗时与成功率。
func (r *Runner) RunCases(ctx context.Context, cases []Case) *Report {
	logger := r.Logger
	if logger == nil {
		logger = slog.Default()
	}
	report := &Report{StartedAt: time.Now().UTC(), Total: len(cases)}
	startAll := time.Now()

	for _, c := range cases {
		res := r.runCase(ctx, logger, c)
		report.Cases = append(report.Cases, res)
		if res.Pass {
			report.Passed++
		} else {
			report.Failed++
		}
		report.TotalTokens += res.InputTokens + res.OutputTokens
		report.TotalCostUSD += res.CostUSD
		if r.ProgressFn != nil {
			r.ProgressFn(res)
		}
		logger.Info("eval case finished", "id", res.ID, "pass", res.Pass, "detail", res.Detail, "error", res.Error, "cost_usd", res.CostUSD)
	}
	report.DurationMs = time.Since(startAll).Milliseconds()
	if report.Total > 0 {
		report.SuccessRate = float64(report.Passed) / float64(report.Total)
	}
	return report
}

// runCase 执行单个用例：构建 agent 与评分器，以 "eval" 租户标识运行 agent 并收集其事件；
// 仅在运行状态为 completed 时调用评分器。构建、运行或评分失败时写入 Error/Detail 并返回。
func (r *Runner) runCase(ctx context.Context, logger *slog.Logger, c Case) CaseResult {
	start := time.Now()
	res := CaseResult{ID: c.ID, Agent: c.Agent}
	if res.Agent == "" {
		res.Agent = "coding"
	}
	agentImpl, err := agent.Build(res.Agent, r.Deps)
	if err != nil {
		res.Error = err.Error()
		res.Detail = "agent build failed"
		res.DurationMs = time.Since(start).Milliseconds()
		return res
	}
	grader, err := BuildGrader(c.Grader, r.Deps.LLM, r.JudgeModel)
	if err != nil {
		res.Error = err.Error()
		res.Detail = "grader build failed"
		res.DurationMs = time.Since(start).Milliseconds()
		return res
	}

	var events []agent.Event
	runID := uuid.NewString()
	rc := &agent.RunContext{
		Input: agent.RunInput{
			TenantID:  "eval",
			SessionID: "eval-" + runID,
			RunID:     runID,
			Agent:     res.Agent,
			Prompt:    c.Prompt,
			Model:     c.Model,
			Budget:    r.BaseBudget,
			Metadata:  c.Metadata,
		},
		Emit: func(_ context.Context, ev agent.Event) error {
			events = append(events, ev)
			return nil
		},
	}
	runRes, err := agentImpl.Run(ctx, rc)
	res.DurationMs = time.Since(start).Milliseconds()
	if err != nil {
		res.Error = err.Error()
		res.Detail = "agent run failed"
		return res
	}
	if runRes == nil {
		res.Error = "nil result"
		res.Detail = "agent run returned nothing"
		return res
	}
	res.Output = runRes.Output
	res.Steps = runRes.Steps
	res.InputTokens = runRes.Usage.InputTokens
	res.OutputTokens = runRes.Usage.OutputTokens
	res.CostUSD = runRes.CostUSD
	if runRes.Status != agent.RunStatusCompleted {
		res.Detail = fmt.Sprintf("run status %s", runRes.Status)
		return res
	}
	pass, detail, err := grader.Grade(ctx, runRes.Output, events)
	if err != nil {
		res.Error = err.Error()
		res.Detail = "grading failed"
		return res
	}
	res.Pass = pass
	res.Detail = detail
	return res
}

// LoadCases 从 JSON Lines 文件读取用例，忽略空行与 # 开头的注释行；
// prompt 缺失或某行 JSON 非法时返回带行号的错误，ID 缺省时生成 case-<行号>。
func LoadCases(path string) ([]Case, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var cases []Case
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	lineNo := 0
	for sc.Scan() {
		lineNo++
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		var c Case
		if err := json.Unmarshal([]byte(line), &c); err != nil {
			return nil, fmt.Errorf("eval cases %s line %d: %w", path, lineNo, err)
		}
		if c.Prompt == "" {
			return nil, fmt.Errorf("eval cases %s line %d: prompt is required", path, lineNo)
		}
		if c.ID == "" {
			c.ID = fmt.Sprintf("case-%d", lineNo)
		}
		cases = append(cases, c)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return cases, nil
}

// Comparison 比较基线报告与当前报告的通过率及逐用例变化。
type Comparison struct {
	BaselineSuccessRate float64  `json:"baseline_success_rate"` // 基线通过率
	CurrentSuccessRate  float64  `json:"current_success_rate"`  // 当前通过率
	DeltaSuccessRate    float64  `json:"delta_success_rate"`    // 当前减基线的通过率差值
	Regressions         []string `json:"regressions"`           // 基线通过而当前失败的用例 ID
	Improvements        []string `json:"improvements"`          // 基线失败而当前通过的用例 ID
}

// Compare 按用例 ID 对比基线报告与当前报告，列出回归与改进的用例并计算通过率差。
func Compare(baseline, current *Report) Comparison {
	out := Comparison{
		BaselineSuccessRate: baseline.SuccessRate,
		CurrentSuccessRate:  current.SuccessRate,
		DeltaSuccessRate:    current.SuccessRate - baseline.SuccessRate,
		Regressions:         []string{},
		Improvements:        []string{},
	}
	basePass := map[string]bool{}
	for _, c := range baseline.Cases {
		basePass[c.ID] = c.Pass
	}
	for _, c := range current.Cases {
		prev, ok := basePass[c.ID]
		if !ok {
			continue
		}
		if prev && !c.Pass {
			out.Regressions = append(out.Regressions, c.ID)
		}
		if !prev && c.Pass {
			out.Improvements = append(out.Improvements, c.ID)
		}
	}
	return out
}
