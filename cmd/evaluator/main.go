package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	_ "zvv/agents/coding"
	_ "zvv/agents/explorer"
	"zvv/pkg/agent"
	"zvv/pkg/config"
	"zvv/pkg/eval"
	"zvv/pkg/llm"
	"zvv/pkg/memory"
	"zvv/pkg/platform/obs"
	"zvv/pkg/retrieval"
	"zvv/pkg/sandbox"
	"zvv/pkg/session"
	"zvv/pkg/toolcall"
)

// dynamicResolver 将函数适配为 agent.Resolver 接口，
// 用于在评测时按名称动态构建 Agent 实例。
type dynamicResolver func(name string) (agent.Agent, error)

// Resolve 调用底层函数按名称构建并返回 Agent。
func (f dynamicResolver) Resolve(name string) (agent.Agent, error) { return f(name) }

// main 是离线评测工具入口：解析命令行 flag（-mode agent|retrieval、-cases 必填、
// 模型/judge 模型、报告与基线路径、检索 top-k），在 2 小时超时上下文内分派到
// runAgent 或 runRetrieval 执行评测；失败时打印错误并以非零码退出。
func main() {
	mode := flag.String("mode", "agent", "evaluation mode: agent | retrieval")
	casesPath := flag.String("cases", "", "path to cases jsonl")
	model := flag.String("model", "", "model alias override")
	judgeModel := flag.String("judge-model", "", "model for llm_judge grader (defaults to -model or config default)")
	reportPath := flag.String("report", "eval-report.json", "output report path")
	baselinePath := flag.String("baseline", "", "baseline report json for regression comparison")
	topK := flag.Int("k", 5, "retrieval top-k")
	flag.Parse()

	if *casesPath == "" {
		fmt.Fprintln(os.Stderr, "-cases is required")
		os.Exit(1)
	}

	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintln(os.Stderr, "load config:", err)
		os.Exit(1)
	}
	logger := obs.NewLogger("evaluator", cfg.Env)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Hour)
	defer cancel()

	var runErr error
	switch *mode {
	case "agent":
		runErr = runAgent(ctx, cfg, logger, *casesPath, *model, *judgeModel, *reportPath, *baselinePath)
	case "retrieval":
		runErr = runRetrieval(ctx, cfg, logger, *casesPath, *topK, *reportPath)
	default:
		runErr = fmt.Errorf("unknown mode %q", *mode)
	}
	if runErr != nil {
		fmt.Fprintln(os.Stderr, "evaluation failed:", runErr)
		os.Exit(1)
	}
}

// runAgent 运行 Agent 模式评测：加载用例并按需覆盖模型，初始化 Postgres、LLM 网关、
// 工具注册表、记忆与沙箱（及可选检索客户端），构造 eval.Runner 逐用例执行并打印进度；
// 将报告写入 reportPath。若提供 baselinePath，则与基线比较，检出回归时返回错误。
func runAgent(ctx context.Context, cfg *config.Config, logger *slog.Logger, casesPath, model, judgeModel, reportPath, baselinePath string) error {
	cases, err := eval.LoadCases(casesPath)
	if err != nil {
		return err
	}
	if model != "" {
		for i := range cases {
			cases[i].Model = model
		}
	}
	if judgeModel == "" {
		judgeModel = model
	}
	if judgeModel == "" {
		judgeModel = cfg.LLM.DefaultModel
	}

	pg, err := session.NewPostgresStore(ctx, cfg.Postgres.DSN, cfg.Postgres.MaxConns)
	if err != nil {
		return fmt.Errorf("init postgres: %w", err)
	}
	defer pg.Close()

	llmGateway, err := llm.NewGateway(cfg.LLM.ToLLM(), logger)
	if err != nil {
		return err
	}
	registry := toolcall.NewManager(toolcall.ManagerOptions{Logger: logger})
	embedder := memory.NewEmbedder(memory.EmbedderConfig{
		Provider: cfg.Embedding.Provider, Model: cfg.Embedding.Model,
		BaseURL: cfg.Embedding.BaseURL, APIKey: cfg.Embedding.APIKey, Dim: cfg.Embedding.Dim,
	})
	memStore := memory.NewPostgresStore(pg.Pool(), embedder)
	sbx := sandbox.NewDockerSandbox(sandbox.DockerConfig{
		Image: cfg.Sandbox.Image, WorkRoot: cfg.Sandbox.WorkRoot,
		DefaultTimeout: cfg.Sandbox.DefaultTimeout.Std(),
		MemoryMB:       cfg.Sandbox.MemoryMB, CPUCores: cfg.Sandbox.CPUCores,
		PidsLimit: cfg.Sandbox.PidsLimit, NetworkDisabled: cfg.Sandbox.NetworkDisabled,
		Logger: logger,
	})
	var retrievalClient retrieval.Client
	if cfg.Retrieval.ServiceURL != "" {
		retrievalClient = retrieval.NewHTTPClient(cfg.Retrieval.ServiceURL)
	}

	deps := agent.Deps{LLM: llmGateway, Tools: registry, Sandbox: sbx, Memory: memStore, Retrieval: retrievalClient}
	deps.Agents = dynamicResolver(func(name string) (agent.Agent, error) { return agent.Build(name, deps) })

	runner := &eval.Runner{
		Deps:       deps,
		JudgeModel: judgeModel,
		Logger:     logger,
		BaseBudget: agent.Budget{
			MaxSteps:        cfg.Worker.MaxSteps,
			MaxInputTokens:  cfg.Worker.MaxInputTokens,
			MaxOutputTokens: cfg.Worker.MaxOutputTokens,
			MaxCostUSD:      cfg.Worker.MaxCostUSD,
		},
		ProgressFn: func(res eval.CaseResult) {
			status := "PASS"
			if !res.Pass {
				status = "FAIL"
			}
			fmt.Printf("[%s] %s (%s) steps=%d tokens=%d cost=$%.4f %s\n",
				status, res.ID, res.Agent, res.Steps, res.InputTokens+res.OutputTokens, res.CostUSD, res.Detail)
		},
	}

	report := runner.RunCases(ctx, cases)
	raw, _ := json.MarshalIndent(report, "", "  ")
	if err := os.WriteFile(reportPath, raw, 0o644); err != nil {
		return fmt.Errorf("write report: %w", err)
	}
	fmt.Printf("\nSummary: %d/%d passed (%.1f%%), tokens=%d, cost=$%.4f, duration=%dms\n",
		report.Passed, report.Total, report.SuccessRate*100, report.TotalTokens, report.TotalCostUSD, report.DurationMs)

	if baselinePath != "" {
		baseRaw, err := os.ReadFile(baselinePath)
		if err != nil {
			return fmt.Errorf("read baseline: %w", err)
		}
		var baseline eval.Report
		if err := json.Unmarshal(baseRaw, &baseline); err != nil {
			return fmt.Errorf("parse baseline: %w", err)
		}
		cmp := eval.Compare(&baseline, report)
		fmt.Printf("vs baseline: success %.1f%% -> %.1f%% (delta %+.1f%%), regressions=%v, improvements=%v\n",
			cmp.BaselineSuccessRate*100, cmp.CurrentSuccessRate*100, cmp.DeltaSuccessRate*100, cmp.Regressions, cmp.Improvements)
		if len(cmp.Regressions) > 0 {
			return fmt.Errorf("regressions detected: %v", cmp.Regressions)
		}
	}
	return nil
}

// retrievalCase 描述一条检索评测用例（jsonl 中的一行）。
type retrievalCase struct {
	ID       string   `json:"id"`       // 用例 ID，缺省自动生成 case-N
	Query    string   `json:"query"`    // 检索查询文本
	Source   string   `json:"source"`   // 可选的数据源过滤
	Relevant []string `json:"relevant"` // 相关文档 ID 列表，用于计算指标
	K        int      `json:"k"`        // 截断位置，<=0 时取命令行默认值
}

// runRetrieval 运行检索模式评测：从 jsonl 加载用例（跳过空行与 # 注释行），
// 优先使用远程检索服务客户端，否则本地构建 store；逐用例计算 Recall@K、NDCG@K 与 RR/MRR，
// 打印明细与汇总并将结果 JSON 写入 reportPath。
func runRetrieval(ctx context.Context, cfg *config.Config, logger *slog.Logger, casesPath string, defaultK int, reportPath string) error {
	f, err := os.Open(casesPath)
	if err != nil {
		return err
	}
	defer f.Close()
	var cases []retrievalCase
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		var c retrievalCase
		if err := json.Unmarshal([]byte(line), &c); err != nil {
			return fmt.Errorf("parse retrieval case: %w", err)
		}
		if c.ID == "" {
			c.ID = fmt.Sprintf("case-%d", len(cases)+1)
		}
		if c.K <= 0 {
			c.K = defaultK
		}
		cases = append(cases, c)
	}
	if err := sc.Err(); err != nil {
		return err
	}

	var client retrieval.Client
	if cfg.Retrieval.ServiceURL != "" {
		client = retrieval.NewHTTPClient(cfg.Retrieval.ServiceURL)
	} else {
		pg, err := session.NewPostgresStore(ctx, cfg.Postgres.DSN, cfg.Postgres.MaxConns)
		if err != nil {
			return fmt.Errorf("init postgres: %w", err)
		}
		defer pg.Close()
		embedder := memory.NewEmbedder(memory.EmbedderConfig{
			Provider: cfg.Embedding.Provider, Model: cfg.Embedding.Model,
			BaseURL: cfg.Embedding.BaseURL, APIKey: cfg.Embedding.APIKey, Dim: cfg.Embedding.Dim,
		})
		client = retrieval.NewLocalClient(retrieval.NewStore(pg.Pool(), embedder, retrieval.StoreOptions{
			DefaultTopK: cfg.Retrieval.TopK, RerankWeight: cfg.Retrieval.RerankWeight, Logger: logger,
		}))
	}

	// row 是单个检索用例的评测结果行
	type row struct {
		ID      string  `json:"id"`      // 用例 ID
		Recall  float64 `json:"recall"`  // Recall@K
		NDCG    float64 `json:"ndcg"`    // NDCG@K
		RR      float64 `json:"rr"`      // 首个相关结果的倒数排名
		Results int     `json:"results"` // 返回结果数
	}
	var (
		rows      []row
		sumRecall float64
		sumNDCG   float64
		sumRR     float64
	)
	for _, c := range cases {
		resp, err := client.Search(ctx, retrieval.SearchRequest{Query: c.Query, TopK: c.K, Source: c.Source})
		if err != nil {
			return fmt.Errorf("case %s: %w", c.ID, err)
		}
		var ranked []string
		for _, d := range resp.Results {
			ranked = append(ranked, d.ID)
		}
		r := row{
			ID:      c.ID,
			Recall:  eval.RecallAtK(ranked, c.Relevant, c.K),
			NDCG:    eval.NDCGAtK(ranked, c.Relevant, c.K),
			RR:      eval.ReciprocalRank(ranked, c.Relevant),
			Results: len(ranked),
		}
		rows = append(rows, r)
		sumRecall += r.Recall
		sumNDCG += r.NDCG
		sumRR += r.RR
		fmt.Printf("%s: Recall@%d=%.3f NDCG@%d=%.3f RR=%.3f\n", c.ID, c.K, r.Recall, c.K, r.NDCG, r.RR)
	}
	n := float64(len(cases))
	if n == 0 {
		n = 1
	}
	summary := map[string]any{
		"cases":       len(cases),
		"recall_at_k": sumRecall / n,
		"ndcg_at_k":   sumNDCG / n,
		"mrr":         sumRR / n,
		"details":     rows,
	}
	fmt.Printf("\nSummary: cases=%d Recall=%.3f NDCG=%.3f MRR=%.3f\n", len(cases), sumRecall/n, sumNDCG/n, sumRR/n)
	raw, _ := json.MarshalIndent(summary, "", "  ")
	return os.WriteFile(reportPath, raw, 0o644)
}
