package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/google/uuid"

	_ "zvv/agents/coding"
	_ "zvv/agents/explorer"
	"zvv/pkg/agent"
	"zvv/pkg/config"
	"zvv/pkg/queue"
	"zvv/pkg/session"
)

// main 是运维命令行工具入口，按第一个子命令分派：
// replay 重放历史 run，cost 输出按租户/Agent 聚合的成本报表，tenant/mcp 管理数据库中的租户与 MCP 配置；
// 未知或缺省子命令时打印用法并退出。
func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(1)
	}
	switch os.Args[1] {
	case "replay":
		if err := replay(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "replay failed:", err)
			os.Exit(1)
		}
	case "cost":
		if err := costReport(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "cost report failed:", err)
			os.Exit(1)
		}
	case "tenant":
		if err := tenantCmd(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "tenant command failed:", err)
			os.Exit(1)
		}
	case "mcp":
		if err := mcpCmd(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "mcp command failed:", err)
			os.Exit(1)
		}
	default:
		usage()
		os.Exit(1)
	}
}

// usage 向 stderr 打印 agentctl 的子命令与参数用法。
func usage() {
	fmt.Fprintln(os.Stderr, `usage:
  agentctl replay -run <run_id> [-fresh] [-model <model>]
  agentctl cost [-since 24h]
  agentctl tenant list
  agentctl tenant set -id <id> -api-key <key> [-name <name>] [-rpm 600] [-daily-tokens 0] [-enabled=true]
  agentctl tenant delete -id <id>
  agentctl mcp list
  agentctl mcp set -name <name> [-prefix p] [-transport stdio|streamable_http|sse] [-command cmd] [-args a,b]
                   [-env K=V,...] [-url <url>] [-allowed-tools a,b] [-enabled=true]
  agentctl mcp delete -name <name>`)
}

// costReport 实现 cost 子命令：按 -since 时间窗口查询 runs 表，
// 按 tenant_id 与 agent 聚合顶层运行（不含子运行，子用量已并入父运行）的运行数、
// 完成/失败数、token 用量与成本，输出表格与总计。
func costReport(args []string) error {
	fs := flag.NewFlagSet("cost", flag.ExitOnError)
	since := fs.Duration("since", 24*time.Hour, "time window to aggregate")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	store, err := session.NewPostgresStore(ctx, cfg.Postgres.DSN, 2)
	if err != nil {
		return fmt.Errorf("init postgres: %w", err)
	}
	defer store.Close()

	rows, err := store.Pool().Query(ctx,
		`SELECT tenant_id, agent,
		        COUNT(*) AS runs,
		        COUNT(*) FILTER (WHERE status='completed') AS completed,
		        COUNT(*) FILTER (WHERE status='failed') AS failed,
		        COALESCE(SUM((usage->>'input_tokens')::bigint),0) AS input_tokens,
		        COALESCE(SUM((usage->>'output_tokens')::bigint),0) AS output_tokens,
		        COALESCE(SUM(cost_usd),0) AS cost_usd
		 FROM runs WHERE created_at >= $1 AND parent_run_id = ''
		 GROUP BY tenant_id, agent
		 ORDER BY cost_usd DESC`, time.Now().UTC().Add(-*since))
	if err != nil {
		return fmt.Errorf("query cost: %w", err)
	}
	defer rows.Close()

	fmt.Printf("%-12s %-10s %6s %9s %6s %12s %12s %10s\n", "TENANT", "AGENT", "RUNS", "COMPLETED", "FAILED", "INPUT_TOKENS", "OUTPUT_TOKENS", "COST_USD")
	var totalCost float64
	var totalRuns int64
	for rows.Next() {
		var (
			tenant, ag              string
			runs, completed, failed int64
			inTok, outTok           int64
			cost                    float64
		)
		if err := rows.Scan(&tenant, &ag, &runs, &completed, &failed, &inTok, &outTok, &cost); err != nil {
			return err
		}
		fmt.Printf("%-12s %-10s %6d %9d %6d %12d %12d %10.4f\n", tenant, ag, runs, completed, failed, inTok, outTok, cost)
		totalCost += cost
		totalRuns += runs
	}
	fmt.Printf("\nwindow=%s total_runs=%d total_cost_usd=%.4f\n", since.String(), totalRuns, totalCost)
	return rows.Err()
}

// replay 实现 replay 子命令：按 -run 读取历史 run，将其状态重置为 queued 并重新
// 发布任务消息到 Kafka 任务主题以触发重跑；-fresh 时同时清除检查点与事件并重置
// 步数/输出/错误，-model 可覆盖模型。-run 必填，失败返回错误。
func replay(args []string) error {
	fs := flag.NewFlagSet("replay", flag.ExitOnError)
	runID := fs.String("run", "", "run id to replay")
	fresh := fs.Bool("fresh", false, "discard checkpoint and events, restart from scratch")
	model := fs.String("model", "", "override model")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *runID == "" {
		return fmt.Errorf("-run is required")
	}

	cfg, err := config.Load()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	store, err := session.NewPostgresStore(ctx, cfg.Postgres.DSN, 2)
	if err != nil {
		return fmt.Errorf("init postgres: %w", err)
	}
	defer store.Close()

	run, err := store.GetRun(ctx, *runID)
	if err != nil {
		return fmt.Errorf("get run: %w", err)
	}

	if *fresh {
		// 级联清理子运行（ID 以 <parent>-sub- 为前缀，含嵌套）的检查点、事件与 runs 记录，
		// 确保从头重跑时不会命中已完成的旧子运行结果。
		subPattern := run.ID + "-sub-%"
		if _, err := store.Pool().Exec(ctx, `DELETE FROM run_checkpoints WHERE run_id LIKE $1`, subPattern); err != nil {
			return fmt.Errorf("delete sub-run checkpoints: %w", err)
		}
		if _, err := store.Pool().Exec(ctx, `DELETE FROM session_events WHERE run_id LIKE $1`, subPattern); err != nil {
			return fmt.Errorf("delete sub-run events: %w", err)
		}
		if _, err := store.Pool().Exec(ctx, `DELETE FROM runs WHERE id LIKE $1`, subPattern); err != nil {
			return fmt.Errorf("delete sub-runs: %w", err)
		}
		if err := store.DeleteCheckpoint(ctx, run.ID); err != nil {
			return err
		}
		if err := store.DeleteEventsByRun(ctx, run.ID); err != nil {
			return err
		}
		run.Steps = 0
		run.Output = ""
		run.Error = ""
	}

	run.Status = agent.RunStatusQueued
	run.Error = ""
	if err := store.UpdateRun(ctx, run); err != nil {
		return fmt.Errorf("reset run: %w", err)
	}

	bus := queue.NewKafkaBus(cfg.Kafka.Brokers, nil)
	defer bus.Close()
	if err := bus.EnsureTopics(ctx, map[string]int{cfg.Kafka.TaskTopic: 12}); err != nil {
		return fmt.Errorf("ensure topics: %w", err)
	}

	task := agent.Task{
		TenantID:  run.TenantID,
		SessionID: run.SessionID,
		RunID:     run.ID,
		Agent:     run.Agent,
		Prompt:    run.Prompt,
		Model:     *model,
		Budget: agent.Budget{
			MaxSteps:        cfg.Worker.MaxSteps,
			MaxInputTokens:  cfg.Worker.MaxInputTokens,
			MaxOutputTokens: cfg.Worker.MaxOutputTokens,
			MaxCostUSD:      cfg.Worker.MaxCostUSD,
		},
		Metadata:  map[string]string{"replayed_at": time.Now().UTC().Format(time.RFC3339), "replay_id": uuid.NewString()[:8]},
		CreatedAt: time.Now().UTC(),
	}
	raw, _ := json.Marshal(task)
	if err := bus.Publish(ctx, queue.Message{
		Topic:   cfg.Kafka.TaskTopic,
		Key:     task.SessionID,
		Value:   raw,
		Headers: map[string]string{"run_id": run.ID, "replay": "true"},
	}); err != nil {
		return fmt.Errorf("publish replay task: %w", err)
	}
	fmt.Printf("replayed run %s (fresh=%v, agent=%s)\n", run.ID, *fresh, run.Agent)
	return nil
}
