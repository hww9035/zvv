package notify

import (
	"context"
	"encoding/json"
	"time"

	"github.com/redis/go-redis/v9"

	"zvv/pkg/agent"
)

// Redis pub/sub 频道相关常量。
const (
	// CancelChannel 是跨进程广播取消信号的 Redis pub/sub 频道名。
	CancelChannel = "zvv:cancel"
)

// EventChannel 返回指定会话事件流的 Redis pub/sub 频道名。
func EventChannel(sessionID string) string { return "zvv:events:" + sessionID }

// PublishEvent 将事件序列化为 JSON 并发布到其所属会话的事件频道，供 SSE 订阅者实时接收。
func PublishEvent(ctx context.Context, rdb *redis.Client, ev agent.Event) error {
	raw, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	return rdb.Publish(ctx, EventChannel(ev.SessionID), raw).Err()
}

// SubscribeEvents 订阅指定会话的事件频道并返回 PubSub 句柄，调用方负责关闭。
func SubscribeEvents(ctx context.Context, rdb *redis.Client, sessionID string) *redis.PubSub {
	return rdb.Subscribe(ctx, EventChannel(sessionID))
}

// RequestCancel 为运行写入 1 小时有效的 Redis 取消标记，并向 CancelChannel 广播携带原因的取消信号。
func RequestCancel(ctx context.Context, rdb *redis.Client, runID, reason string) error {
	if err := rdb.Set(ctx, "zvv:cancel:"+runID, "1", time.Hour).Err(); err != nil {
		return err
	}
	raw, _ := json.Marshal(agent.CancelSignal{RunID: runID, Reason: reason})
	return rdb.Publish(ctx, CancelChannel, raw).Err()
}

// IsCancelled 检查运行是否存在 Redis 取消标记；查询出错时视为未取消。
func IsCancelled(ctx context.Context, rdb *redis.Client, runID string) bool {
	n, err := rdb.Exists(ctx, "zvv:cancel:"+runID).Result()
	return err == nil && n > 0
}

// SubscribeCancel 订阅全局取消频道并返回 PubSub 句柄，调用方负责关闭。
func SubscribeCancel(ctx context.Context, rdb *redis.Client) *redis.PubSub {
	return rdb.Subscribe(ctx, CancelChannel)
}
