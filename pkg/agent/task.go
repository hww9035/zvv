package agent

import "time"

// Task 是投递到任务队列的一次 Agent 运行请求。
type Task struct {
	TenantID  string            `json:"tenant_id"`
	SessionID string            `json:"session_id"`
	RunID     string            `json:"run_id"`
	Agent     string            `json:"agent"`
	Prompt    string            `json:"prompt"`
	Model     string            `json:"model,omitempty"`
	Budget    Budget            `json:"budget"`
	Metadata  map[string]string `json:"metadata,omitempty"`
	CreatedAt time.Time         `json:"created_at"`
}

// CancelSignal 用于通知取消指定运行的请求。
type CancelSignal struct {
	RunID  string `json:"run_id"`
	Reason string `json:"reason,omitempty"`
}
