package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"zvv/pkg/agent"
	"zvv/pkg/llm"
)

// ErrNotFound 表示查询的会话、运行、检查点等记录不存在。
var ErrNotFound = errors.New("not found")

// PostgresStore 是基于 PostgreSQL 连接池的 Store 实现。
type PostgresStore struct {
	pool *pgxpool.Pool
}

// NewPostgresStore 解析 DSN、创建连接池并 Ping，随后自动执行数据库迁移；任何步骤失败都会关闭连接池并返回错误。
// maxConns 大于 0 时覆盖连接池最大连接数。
func NewPostgresStore(ctx context.Context, dsn string, maxConns int) (*PostgresStore, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("parse postgres dsn: %w", err)
	}
	if maxConns > 0 {
		cfg.MaxConns = int32(maxConns)
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("create postgres pool: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping postgres: %w", err)
	}
	if err := Migrate(ctx, pool); err != nil {
		pool.Close()
		return nil, err
	}
	return &PostgresStore{pool: pool}, nil
}

// Close 关闭底层连接池。
func (s *PostgresStore) Close() { s.pool.Close() }

// Pool 返回底层连接池，供需要直接访问数据库的调用方使用。
func (s *PostgresStore) Pool() *pgxpool.Pool { return s.pool }

// Ping 检查数据库连接是否可用。
func (s *PostgresStore) Ping(ctx context.Context) error { return s.pool.Ping(ctx) }

// ---- sessions ----

// CreateSession 插入一条新会话记录，补全 ID、默认状态与时间戳。
func (s *PostgresStore) CreateSession(ctx context.Context, sess *Session) error {
	now := time.Now().UTC()
	if sess.ID == "" {
		sess.ID = uuid.NewString()
	}
	if sess.Status == "" {
		sess.Status = "active"
	}
	sess.CreatedAt, sess.UpdatedAt = now, now
	_, err := s.pool.Exec(ctx,
		`INSERT INTO sessions (id, tenant_id, agent, title, status, created_at, updated_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7)`,
		sess.ID, sess.TenantID, sess.Agent, sess.Title, sess.Status, sess.CreatedAt, sess.UpdatedAt)
	if err != nil {
		return fmt.Errorf("create session: %w", err)
	}
	return nil
}

// GetSession 按 ID 查询会话，无记录时返回 ErrNotFound。
func (s *PostgresStore) GetSession(ctx context.Context, id string) (*Session, error) {
	var out Session
	err := s.pool.QueryRow(ctx,
		`SELECT id, tenant_id, agent, title, status, created_at, updated_at
		 FROM sessions WHERE id=$1`, id).
		Scan(&out.ID, &out.TenantID, &out.Agent, &out.Title, &out.Status, &out.CreatedAt, &out.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get session: %w", err)
	}
	return &out, nil
}

// ListSessions 按创建时间倒序列出某租户的会话，limit 无效时取 50。
func (s *PostgresStore) ListSessions(ctx context.Context, tenantID string, limit int) ([]*Session, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.pool.Query(ctx,
		`SELECT id, tenant_id, agent, title, status, created_at, updated_at
		 FROM sessions WHERE tenant_id=$1 ORDER BY created_at DESC LIMIT $2`, tenantID, limit)
	if err != nil {
		return nil, fmt.Errorf("list sessions: %w", err)
	}
	defer rows.Close()
	out := []*Session{}
	for rows.Next() {
		var sess Session
		if err := rows.Scan(&sess.ID, &sess.TenantID, &sess.Agent, &sess.Title, &sess.Status, &sess.CreatedAt, &sess.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scan session: %w", err)
		}
		out = append(out, &sess)
	}
	return out, rows.Err()
}

// TouchSession 刷新会话的 updated_at，title 非空时同时更新标题；会话不存在时不报错。
func (s *PostgresStore) TouchSession(ctx context.Context, id, title string) error {
	_, err := s.pool.Exec(ctx,
		`UPDATE sessions SET title = CASE WHEN $2 <> '' THEN $2 ELSE title END, updated_at=now() WHERE id=$1`,
		id, title)
	if err != nil {
		return fmt.Errorf("touch session: %w", err)
	}
	return nil
}

// ---- runs ----

// CreateRun 插入运行记录，补全 ID 与时间戳，状态为空时记为 failed。
func (s *PostgresStore) CreateRun(ctx context.Context, r *Run) error {
	now := time.Now().UTC()
	if r.ID == "" {
		r.ID = uuid.NewString()
	}
	if r.Status == "" {
		r.Status = agent.RunStatusFailed
	}
	r.CreatedAt, r.UpdatedAt = now, now
	usage, err := json.Marshal(r.Usage)
	if err != nil {
		return fmt.Errorf("marshal usage: %w", err)
	}
	_, err = s.pool.Exec(ctx,
		`INSERT INTO runs (id, session_id, tenant_id, agent, parent_run_id, status, prompt, output, error, usage, cost_usd, steps, created_at, updated_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)`,
		r.ID, r.SessionID, r.TenantID, r.Agent, r.ParentRunID, string(r.Status), r.Prompt, r.Output, r.Error,
		usage, r.CostUSD, r.Steps, r.CreatedAt, r.UpdatedAt)
	if err != nil {
		return fmt.Errorf("create run: %w", err)
	}
	return nil
}

// GetRun 按 ID 查询运行并反序列化用量，无记录时返回 ErrNotFound。
func (s *PostgresStore) GetRun(ctx context.Context, id string) (*Run, error) {
	var (
		out      Run
		status   string
		usageRaw []byte
	)
	err := s.pool.QueryRow(ctx,
		`SELECT id, session_id, tenant_id, agent, parent_run_id, status, prompt, output, error, usage, cost_usd, steps, created_at, updated_at
		 FROM runs WHERE id=$1`, id).
		Scan(&out.ID, &out.SessionID, &out.TenantID, &out.Agent, &out.ParentRunID, &status, &out.Prompt, &out.Output,
			&out.Error, &usageRaw, &out.CostUSD, &out.Steps, &out.CreatedAt, &out.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get run: %w", err)
	}
	out.Status = agent.RunStatus(status)
	if len(usageRaw) > 0 {
		_ = json.Unmarshal(usageRaw, &out.Usage)
	}
	return &out, nil
}

// UpdateRun 更新运行的状态、输出、错误、用量、成本与步数并刷新 updated_at。
func (s *PostgresStore) UpdateRun(ctx context.Context, r *Run) error {
	usage, err := json.Marshal(r.Usage)
	if err != nil {
		return fmt.Errorf("marshal usage: %w", err)
	}
	_, err = s.pool.Exec(ctx,
		`UPDATE runs SET status=$2, output=$3, error=$4, usage=$5, cost_usd=$6, steps=$7, updated_at=now()
		 WHERE id=$1`,
		r.ID, string(r.Status), r.Output, r.Error, usage, r.CostUSD, r.Steps)
	if err != nil {
		return fmt.Errorf("update run: %w", err)
	}
	return nil
}

// ListRuns 按创建时间升序列出会话的全部运行。
func (s *PostgresStore) ListRuns(ctx context.Context, sessionID string) ([]*Run, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT id, session_id, tenant_id, agent, parent_run_id, status, prompt, output, error, usage, cost_usd, steps, created_at, updated_at
		 FROM runs WHERE session_id=$1 ORDER BY created_at ASC`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("list runs: %w", err)
	}
	defer rows.Close()
	out := []*Run{}
	for rows.Next() {
		var (
			r        Run
			status   string
			usageRaw []byte
		)
		if err := rows.Scan(&r.ID, &r.SessionID, &r.TenantID, &r.Agent, &r.ParentRunID, &status, &r.Prompt, &r.Output,
			&r.Error, &usageRaw, &r.CostUSD, &r.Steps, &r.CreatedAt, &r.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scan run: %w", err)
		}
		r.Status = agent.RunStatus(status)
		if len(usageRaw) > 0 {
			_ = json.Unmarshal(usageRaw, &r.Usage)
		}
		out = append(out, &r)
	}
	return out, rows.Err()
}

// ---- events ----

// AppendEvents 在同一事务内追加事件，为 Seq 为 0 的事件补全 ID 与时间；
// 分配 Seq 时先以会话为粒度加事务级 advisory lock，再取 MAX(seq)+1，保证并发下会话内序号单调不重。
// 返回填充后的完整事件列表；空输入直接返回。
func (s *PostgresStore) AppendEvents(ctx context.Context, events []agent.Event) ([]agent.Event, error) {
	if len(events) == 0 {
		return events, nil
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin append events: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	now := time.Now().UTC()
	for i := range events {
		ev := &events[i]
		if ev.ID == "" {
			ev.ID = uuid.NewString()
		}
		if ev.Time.IsZero() {
			ev.Time = now
		}
		if ev.Seq == 0 {
			// 按会话加 advisory 锁，避免并发追加时拿到相同 seq。
			if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, ev.SessionID); err != nil {
				return nil, fmt.Errorf("lock session seq: %w", err)
			}
			if err := tx.QueryRow(ctx,
				`SELECT COALESCE(MAX(seq),0)+1 FROM session_events WHERE session_id=$1`, ev.SessionID).
				Scan(&ev.Seq); err != nil {
				return nil, fmt.Errorf("next event seq: %w", err)
			}
		}
		_, err = tx.Exec(ctx,
			`INSERT INTO session_events (session_id, seq, id, run_id, tenant_id, type, payload, created_at)
			 VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`,
			ev.SessionID, ev.Seq, ev.ID, ev.RunID, ev.TenantID, string(ev.Type), []byte(ev.Payload), ev.Time)
		if err != nil {
			return nil, fmt.Errorf("insert event: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit append events: %w", err)
	}
	return events, nil
}

// ListEvents 按 seq 升序返回会话中 seq 大于 afterSeq 的事件，limit 无效时取 1000。
func (s *PostgresStore) ListEvents(ctx context.Context, sessionID string, afterSeq int64, limit int) ([]agent.Event, error) {
	if limit <= 0 || limit > 5000 {
		limit = 1000
	}
	rows, err := s.pool.Query(ctx,
		`SELECT seq, id, run_id, tenant_id, type, COALESCE(payload, 'null'::jsonb), created_at
		 FROM session_events WHERE session_id=$1 AND seq > $2 ORDER BY seq ASC LIMIT $3`,
		sessionID, afterSeq, limit)
	if err != nil {
		return nil, fmt.Errorf("list events: %w", err)
	}
	defer rows.Close()
	out := []agent.Event{}
	for rows.Next() {
		var (
			ev      agent.Event
			typ     string
			payload []byte
		)
		if err := rows.Scan(&ev.Seq, &ev.ID, &ev.RunID, &ev.TenantID, &typ, &payload, &ev.Time); err != nil {
			return nil, fmt.Errorf("scan event: %w", err)
		}
		ev.SessionID = sessionID
		ev.Type = agent.EventType(typ)
		ev.Payload = json.RawMessage(payload)
		out = append(out, ev)
	}
	return out, rows.Err()
}

// NextSeq 返回会话当前最大事件序号加一；未加锁，仅供参考，持久化追加请使用 AppendEvents。
func (s *PostgresStore) NextSeq(ctx context.Context, sessionID string) (int64, error) {
	var seq int64
	err := s.pool.QueryRow(ctx,
		`SELECT COALESCE(MAX(seq),0)+1 FROM session_events WHERE session_id=$1`, sessionID).Scan(&seq)
	if err != nil {
		return 0, fmt.Errorf("next seq: %w", err)
	}
	return seq, nil
}

// ---- checkpoints ----

// SaveCheckpoint 以 run_id 为键 upsert 检查点，消息与用量以 JSONB 存储。
func (s *PostgresStore) SaveCheckpoint(ctx context.Context, cp agent.Checkpoint) error {
	msgs, err := json.Marshal(cp.Messages)
	if err != nil {
		return fmt.Errorf("marshal checkpoint messages: %w", err)
	}
	usage, err := json.Marshal(cp.Usage)
	if err != nil {
		return fmt.Errorf("marshal checkpoint usage: %w", err)
	}
	_, err = s.pool.Exec(ctx,
		`INSERT INTO run_checkpoints (run_id, session_id, tenant_id, step, state, messages, usage, cost_usd, output, updated_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,now())
		 ON CONFLICT (run_id) DO UPDATE SET
		   session_id=EXCLUDED.session_id, tenant_id=EXCLUDED.tenant_id, step=EXCLUDED.step,
		   state=EXCLUDED.state, messages=EXCLUDED.messages, usage=EXCLUDED.usage,
		   cost_usd=EXCLUDED.cost_usd, output=EXCLUDED.output, updated_at=now()`,
		cp.RunID, cp.SessionID, cp.TenantID, cp.Step, string(cp.State), msgs, usage, cp.CostUSD, cp.Output)
	if err != nil {
		return fmt.Errorf("save checkpoint: %w", err)
	}
	return nil
}

// LoadCheckpoint 按运行 ID 加载检查点并反序列化消息与用量，无记录时返回 ErrNotFound。
func (s *PostgresStore) LoadCheckpoint(ctx context.Context, runID string) (*agent.Checkpoint, error) {
	var (
		cp       agent.Checkpoint
		state    string
		msgsRaw  []byte
		usageRaw []byte
	)
	err := s.pool.QueryRow(ctx,
		`SELECT run_id, session_id, tenant_id, step, state, messages, usage, cost_usd, output
		 FROM run_checkpoints WHERE run_id=$1`, runID).
		Scan(&cp.RunID, &cp.SessionID, &cp.TenantID, &cp.Step, &state, &msgsRaw, &usageRaw, &cp.CostUSD, &cp.Output)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("load checkpoint: %w", err)
	}
	cp.State = agent.RunState(state)
	if len(msgsRaw) > 0 {
		_ = json.Unmarshal(msgsRaw, &cp.Messages)
	}
	if len(usageRaw) > 0 {
		_ = json.Unmarshal(usageRaw, &cp.Usage)
	}
	return &cp, nil
}

// DeleteCheckpoint 删除运行对应的检查点记录，不存在时不报错。
func (s *PostgresStore) DeleteCheckpoint(ctx context.Context, runID string) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM run_checkpoints WHERE run_id=$1`, runID)
	if err != nil {
		return fmt.Errorf("delete checkpoint: %w", err)
	}
	return nil
}

// DeleteEventsByRun 删除某运行产生的全部会话事件。
func (s *PostgresStore) DeleteEventsByRun(ctx context.Context, runID string) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM session_events WHERE run_id=$1`, runID)
	if err != nil {
		return fmt.Errorf("delete run events: %w", err)
	}
	return nil
}

// TenantUsageSince 聚合某租户自 since 起创建的顶层运行（parent_run_id 为空）的 token 用量字段，
// 无记录时各字段为 0；子运行用量已并入父运行，此处排除以免双计。
func (s *PostgresStore) TenantUsageSince(ctx context.Context, tenantID string, since time.Time) (llm.Usage, error) {
	var u llm.Usage
	err := s.pool.QueryRow(ctx,
		`SELECT COALESCE(SUM((usage->>'input_tokens')::bigint),0),
		        COALESCE(SUM((usage->>'output_tokens')::bigint),0),
		        COALESCE(SUM((usage->>'cache_read_tokens')::bigint),0),
		        COALESCE(SUM((usage->>'cache_write_tokens')::bigint),0)
		 FROM runs WHERE tenant_id=$1 AND created_at >= $2 AND parent_run_id = ''`, tenantID, since).
		Scan(&u.InputTokens, &u.OutputTokens, &u.CacheReadTokens, &u.CacheWriteTokens)
	if err != nil {
		return u, fmt.Errorf("tenant usage since: %w", err)
	}
	return u, nil
}

// ---- tool audit ----

// AppendToolAudit 插入一条工具审计记录，补全 ID 与时间，空输入记为 JSON null。
func (s *PostgresStore) AppendToolAudit(ctx context.Context, a ToolAudit) error {
	if a.ID == "" {
		a.ID = uuid.NewString()
	}
	if a.CreatedAt.IsZero() {
		a.CreatedAt = time.Now().UTC()
	}
	input := []byte(a.Input)
	if len(input) == 0 {
		input = []byte("null")
	}
	_, err := s.pool.Exec(ctx,
		`INSERT INTO tool_audit (id, tenant_id, session_id, run_id, call_id, tool_name, input, output, is_error, risk, duration_ms, created_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`,
		a.ID, a.TenantID, a.SessionID, a.RunID, a.CallID, a.ToolName, input, a.Output, a.IsError, a.Risk, a.DurationMs, a.CreatedAt)
	if err != nil {
		return fmt.Errorf("append tool audit: %w", err)
	}
	return nil
}

// ListToolAudit 按创建时间升序列出某运行的工具审计记录。
func (s *PostgresStore) ListToolAudit(ctx context.Context, runID string) ([]ToolAudit, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT id, tenant_id, session_id, run_id, call_id, tool_name, COALESCE(input, 'null'::jsonb), output, is_error, risk, duration_ms, created_at
		 FROM tool_audit WHERE run_id=$1 ORDER BY created_at ASC`, runID)
	if err != nil {
		return nil, fmt.Errorf("list tool audit: %w", err)
	}
	defer rows.Close()
	out := []ToolAudit{}
	for rows.Next() {
		var (
			a     ToolAudit
			input []byte
		)
		if err := rows.Scan(&a.ID, &a.TenantID, &a.SessionID, &a.RunID, &a.CallID, &a.ToolName,
			&input, &a.Output, &a.IsError, &a.Risk, &a.DurationMs, &a.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan tool audit: %w", err)
		}
		a.Input = json.RawMessage(input)
		out = append(out, a)
	}
	return out, rows.Err()
}

// ---- leases ----

// AcquireLease 原子地获取或抢占租约：记录不存在则插入；已存在时仅当其已过期或由同一 owner 持有时才更新。
// 未抢到返回 false 且不视为错误；ttl<=0 时取默认 1 分钟。
func (s *PostgresStore) AcquireLease(ctx context.Context, key, owner string, ttl time.Duration) (bool, error) {
	if ttl <= 0 {
		ttl = time.Minute
	}
	expires := time.Now().UTC().Add(ttl)
	var got string
	err := s.pool.QueryRow(ctx,
		`INSERT INTO task_leases (task_key, worker_id, expires_at, updated_at)
		 VALUES ($1,$2,$3,now())
		 ON CONFLICT (task_key) DO UPDATE SET
		   worker_id=EXCLUDED.worker_id, expires_at=EXCLUDED.expires_at, updated_at=now()
		 WHERE task_leases.expires_at < now() OR task_leases.worker_id = EXCLUDED.worker_id
		 RETURNING task_key`, key, owner, expires).Scan(&got)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("acquire lease: %w", err)
	}
	return true, nil
}

// RenewLease 延长当前 owner 持有的租约过期时间，未持有该租约或租约已不存在时返回 false。
func (s *PostgresStore) RenewLease(ctx context.Context, key, owner string, ttl time.Duration) (bool, error) {
	if ttl <= 0 {
		ttl = time.Minute
	}
	expires := time.Now().UTC().Add(ttl)
	tag, err := s.pool.Exec(ctx,
		`UPDATE task_leases SET expires_at=$3, updated_at=now() WHERE task_key=$1 AND worker_id=$2`,
		key, owner, expires)
	if err != nil {
		return false, fmt.Errorf("renew lease: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// ReleaseLease 删除 owner 持有的租约；若租约已被他人接管或已过期删除，则不做任何事。
func (s *PostgresStore) ReleaseLease(ctx context.Context, key, owner string) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM task_leases WHERE task_key=$1 AND worker_id=$2`, key, owner)
	if err != nil {
		return fmt.Errorf("release lease: %w", err)
	}
	return nil
}
