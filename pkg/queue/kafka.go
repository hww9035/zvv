package queue

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/segmentio/kafka-go"
)

// KafkaBus 是基于 segmentio/kafka-go 的 Bus 实现，共享一个 Writer 并跟踪所有活跃 Reader。
type KafkaBus struct {
	brokers []string
	writer  *kafka.Writer
	logger  *slog.Logger

	mu      sync.Mutex
	readers []*kafka.Reader // 活跃的消费者 Reader，Close 时统一关闭
}

// NewKafkaBus 创建 KafkaBus，使用 LeastBytes 均衡、10ms 批量、RequireOne 确认且不自动建 topic；
// logger 为 nil 时使用默认 logger。
func NewKafkaBus(brokers []string, logger *slog.Logger) *KafkaBus {
	if logger == nil {
		logger = slog.Default()
	}
	w := &kafka.Writer{
		Addr:                   kafka.TCP(brokers...),
		Balancer:               &kafka.LeastBytes{},
		BatchTimeout:           10 * time.Millisecond,
		RequiredAcks:           kafka.RequireOne,
		AllowAutoTopicCreation: false,
	}
	return &KafkaBus{brokers: brokers, writer: w, logger: logger}
}

// Producer 返回共享底层 Writer 的生产者实例。
func (b *KafkaBus) Producer() Producer { return &kafkaProducer{bus: b} }

// Consumer 返回消费者实例，每次调用可独立订阅并关闭。
func (b *KafkaBus) Consumer() Consumer { return &kafkaConsumer{bus: b} }

// Close 关闭所有活跃 Reader 并关闭共享 Writer，返回 Writer 的关闭错误。
func (b *KafkaBus) Close() error {
	b.mu.Lock()
	readers := b.readers
	b.readers = nil
	b.mu.Unlock()
	for _, r := range readers {
		_ = r.Close()
	}
	return b.writer.Close()
}

// Publish 校验 Topic 后以 Key/Value/Headers 写入 Kafka，时间戳取当前时间；空 Topic 直接返回错误。
func (b *KafkaBus) Publish(ctx context.Context, msg Message) error {
	if msg.Topic == "" {
		return errors.New("queue: topic is required")
	}
	km := kafka.Message{
		Topic: msg.Topic,
		Key:   []byte(msg.Key),
		Value: msg.Value,
		Time:  time.Now(),
	}
	for k, v := range msg.Headers {
		km.Headers = append(km.Headers, kafka.Header{Key: k, Value: []byte(v)})
	}
	if err := b.writer.WriteMessages(ctx, km); err != nil {
		return fmt.Errorf("kafka publish %s: %w", msg.Topic, err)
	}
	return nil
}

// Subscribe 以消费组 group 订阅 topic，在循环中 Fetch 消息并调用 handler；
// 手动提交语义：handler 返回错误或成功都会记录日志并提交该消息 offset，不触发重投。
// Fetch 遇到 ctx 取消/超时返回 nil，其他错误记录后等待 1 秒重试；topic 或 group 为空时返回错误。
func (b *KafkaBus) Subscribe(ctx context.Context, topic, group string, handler Handler) error {
	if topic == "" || group == "" {
		return errors.New("queue: topic and group are required")
	}
	r := kafka.NewReader(kafka.ReaderConfig{
		Brokers:        b.brokers,
		GroupID:        group,
		Topic:          topic,
		MinBytes:       1,
		MaxBytes:       10e6,
		MaxWait:        500 * time.Millisecond,
		CommitInterval: 0,
		StartOffset:    kafka.FirstOffset,
	})
	b.mu.Lock()
	b.readers = append(b.readers, r)
	b.mu.Unlock()
	defer r.Close()

	for {
		m, err := r.FetchMessage(ctx)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil
			}
			b.logger.Error("kafka fetch failed", "topic", topic, "group", group, "err", err)
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(time.Second):
			}
			continue
		}
		msg := Message{
			Topic:     m.Topic,
			Key:       string(m.Key),
			Value:     m.Value,
			Partition: m.Partition,
			Offset:    m.Offset,
			Time:      m.Time,
		}
		if len(m.Headers) > 0 {
			msg.Headers = make(map[string]string, len(m.Headers))
			for _, h := range m.Headers {
				msg.Headers[h.Key] = string(h.Value)
			}
		}
		if err := handler(ctx, msg); err != nil {
			b.logger.Error("queue handler error", "topic", topic, "offset", m.Offset, "err", err)
		}
		if err := r.CommitMessages(ctx, m); err != nil && ctx.Err() == nil {
			b.logger.Error("kafka commit failed", "topic", topic, "offset", m.Offset, "err", err)
		}
	}
}

// EnsureTopics creates topics with the given partition counts if they do not exist.
func (b *KafkaBus) EnsureTopics(ctx context.Context, topics map[string]int) error {
	if len(b.brokers) == 0 {
		return errors.New("queue: no kafka brokers configured")
	}
	conn, err := kafka.DialContext(ctx, "tcp", b.brokers[0])
	if err != nil {
		return fmt.Errorf("dial kafka: %w", err)
	}
	defer conn.Close()

	parts, err := conn.ReadPartitions()
	if err != nil {
		return fmt.Errorf("read kafka partitions: %w", err)
	}
	existing := map[string]bool{}
	for _, p := range parts {
		existing[p.Topic] = true
	}

	var create []kafka.TopicConfig
	for name, numParts := range topics {
		if existing[name] {
			continue
		}
		if numParts < 1 {
			numParts = 1
		}
		create = append(create, kafka.TopicConfig{
			Topic:             name,
			NumPartitions:     numParts,
			ReplicationFactor: 1,
		})
	}
	if len(create) == 0 {
		return nil
	}

	controller, err := conn.Controller()
	if err != nil {
		return fmt.Errorf("kafka controller: %w", err)
	}
	ctrlConn, err := kafka.DialContext(ctx, "tcp", net.JoinHostPort(controller.Host, strconv.Itoa(controller.Port)))
	if err != nil {
		// Fall back to the bootstrap connection for single-node clusters.
		ctrlConn = conn
	} else {
		defer ctrlConn.Close()
	}
	if err := ctrlConn.CreateTopics(create...); err != nil {
		if errors.Is(err, kafka.TopicAlreadyExists) {
			return nil
		}
		return fmt.Errorf("create kafka topics: %w", err)
	}
	return nil
}

// kafkaProducer 将 Producer 调用委托给所属 KafkaBus。
type kafkaProducer struct{ bus *KafkaBus }

// Publish 委托给 KafkaBus.Publish 发布消息。
func (p *kafkaProducer) Publish(ctx context.Context, msg Message) error {
	return p.bus.Publish(ctx, msg)
}

// Close 为空操作，Writer 由 KafkaBus.Close 统一关闭。
func (p *kafkaProducer) Close() error { return nil }

// kafkaConsumer 将 Consumer 调用委托给所属 KafkaBus。
type kafkaConsumer struct{ bus *KafkaBus }

// Subscribe 委托给 KafkaBus.Subscribe 订阅并处理消息。
func (c *kafkaConsumer) Subscribe(ctx context.Context, topic, group string, handler Handler) error {
	return c.bus.Subscribe(ctx, topic, group, handler)
}

// Close 为空操作，Reader 在 Subscribe 返回时自动关闭。
func (c *kafkaConsumer) Close() error { return nil }
