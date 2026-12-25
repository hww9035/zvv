package gateway

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"

	"zvv/pkg/agent"
	"zvv/pkg/platform/notify"
)

// isTerminalEvent 判断事件是否为运行终态事件（completed/failed/cancelled）。
func isTerminalEvent(ev agent.Event) bool {
	return ev.Type == agent.EventRunCompleted || ev.Type == agent.EventRunFailed || ev.Type == agent.EventRunCancelled
}

// handleStreamRun 处理 GET /api/v1/runs/:id/stream，以 SSE 推送该运行的事件流。
// 起始序号取 after_seq 查询参数，缺省时回退到 Last-Event-ID 请求头；先订阅 Redis pub/sub
// 再回放历史事件，按 Seq 去重与递增过滤，收到终态事件或客户端断开后结束，期间每 15 秒发送心跳。
//
// 响应为 text/event-stream，每个事件格式：id: <seq> / event: <事件类型> / data: <Event JSON>；
// 仅推送 RunID 等于路径 :id 的事件（同一会话可能包含多个 run），断线后可用上次收到的 id
// 作为 after_seq 或 Last-Event-ID 续传；收到 run.completed/failed/cancelled 后关闭连接。
func (s *Server) handleStreamRun(c *gin.Context) {
	ctx := c.Request.Context()
	run, ok := s.getOwnedRun(c)
	if !ok {
		return
	}

	afterSeq, _ := strconv.ParseInt(c.Query("after_seq"), 10, 64)
	if afterSeq == 0 {
		if last := c.GetHeader("Last-Event-ID"); last != "" {
			if n, err := strconv.ParseInt(last, 10, 64); err == nil {
				afterSeq = n
			}
		}
	}

	h := c.Writer.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	c.Status(http.StatusOK)
	c.Writer.Flush()

	// 先订阅再回放，避免回放与实时流之间漏事件。
	pubsub := notify.SubscribeEvents(ctx, s.rdb, run.SessionID)
	defer pubsub.Close()
	if _, err := pubsub.Receive(ctx); err != nil {
		s.logger.Warn("subscribe events failed", "session_id", run.SessionID, "err", err)
		return
	}
	msgCh := pubsub.Channel()

	// send 仅发送属于当前运行且序号大于已发送序号的事件，以保证回放与订阅消息去重有序。
	lastSeq := afterSeq
	terminal := false
	send := func(ev agent.Event) {
		if ev.RunID != run.ID || ev.Seq <= lastSeq {
			return
		}
		raw, _ := json.Marshal(ev)
		if _, err := fmt.Fprintf(c.Writer, "id: %d\nevent: %s\ndata: %s\n\n", ev.Seq, ev.Type, raw); err != nil {
			return
		}
		c.Writer.Flush()
		lastSeq = ev.Seq
		if isTerminalEvent(ev) {
			terminal = true
		}
	}

	events, err := s.store.ListEvents(ctx, run.SessionID, afterSeq, 5000)
	if err != nil {
		s.logger.Error("replay events failed", "session_id", run.SessionID, "err", err)
	} else {
		for _, ev := range events {
			send(ev)
			if terminal {
				return
			}
		}
	}

	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-heartbeat.C:
			if _, err := fmt.Fprint(c.Writer, ": keepalive\n\n"); err != nil {
				return
			}
			c.Writer.Flush()
		case msg, ok := <-msgCh:
			if !ok {
				return
			}
			var ev agent.Event
			if err := json.Unmarshal([]byte(msg.Payload), &ev); err != nil {
				continue
			}
			send(ev)
			if terminal {
				return
			}
		}
	}
}
