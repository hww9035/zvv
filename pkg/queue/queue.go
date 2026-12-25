package queue

import (
	"context"
	"time"
)

// Message 表示队列中的一条消息，Partition/Offset/Time 由消费端填充。
type Message struct {
	Topic     string
	Key       string
	Value     []byte
	Headers   map[string]string
	Partition int
	Offset    int64
	Time      time.Time
}

// Handler 处理单条消息；返回 nil 表示处理完成可提交，返回错误由具体 Consumer 决定重试或记录。
type Handler func(ctx context.Context, msg Message) error

// Producer 定义消息发布接口。
type Producer interface {
	// Publish 将消息发布到其 Topic，失败返回错误。
	Publish(ctx context.Context, msg Message) error
	// Close 释放发布端资源。
	Close() error
}

// Consumer 定义消息订阅接口。
type Consumer interface {
	// Subscribe 以 group 身份订阅 topic 并循环调用 handler 处理消息，ctx 取消时返回（通常为 nil）。
	Subscribe(ctx context.Context, topic, group string, handler Handler) error
	// Close 释放消费端资源。
	Close() error
}

// Bus 是消息队列的工厂接口，用于创建生产者和消费者。
type Bus interface {
	// Producer 返回消息生产者。
	Producer() Producer
	// Consumer 返回新的消息消费者，各消费者可独立关闭。
	Consumer() Consumer
	// Close 释放 Bus 及底层共享资源。
	Close() error
}
