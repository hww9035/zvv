package obs

import (
	"context"
	"fmt"
	"log/slog"
	"os"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploggrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetricgrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/propagation"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.24.0"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// Config 是 OpenTelemetry 可观测性初始化配置。
type Config struct {
	Enabled        bool    // 是否启用 OTLP 导出，false 时 Init 返回空的 Providers
	ServiceName    string  // 服务名，写入 OTel resource
	ServiceVersion string  // 服务版本，写入 OTel resource
	Env            string  // 部署环境名，写入 deployment.environment 属性
	OTLPEndpoint   string  // OTLP gRPC 采集器地址，空值默认 localhost:4317
	SampleRatio    float64 // 追踪采样比例，<=0 时默认 1.0
}

// Providers 持有初始化后的 trace/metric/log 提供者，供 Shutdown 统一释放。
type Providers struct {
	trace  *sdktrace.TracerProvider // 追踪提供者
	metric *sdkmetric.MeterProvider // 指标提供者
	logs   *sdklog.LoggerProvider   // 日志提供者
}

// Init 配置全局 W3C 传播器；启用时通过共享 gRPC 连接创建 OTLP 的 trace、metric、log 导出器，
// 注册全局 TracerProvider 与 MeterProvider。禁用时返回空的 Providers 且不建立连接。
func Init(ctx context.Context, cfg Config) (*Providers, error) {
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{},
		propagation.Baggage{},
	))

	p := &Providers{}
	if !cfg.Enabled {
		return p, nil
	}
	if cfg.OTLPEndpoint == "" {
		cfg.OTLPEndpoint = "localhost:4317"
	}
	if cfg.SampleRatio <= 0 {
		cfg.SampleRatio = 1.0
	}

	res, err := resource.New(ctx,
		resource.WithAttributes(
			semconv.ServiceName(cfg.ServiceName),
			semconv.ServiceVersion(cfg.ServiceVersion),
			attribute.String("deployment.environment", cfg.Env),
		),
	)
	if err != nil {
		return nil, fmt.Errorf("create otel resource: %w", err)
	}

	conn, err := grpc.NewClient(cfg.OTLPEndpoint, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, fmt.Errorf("dial otel collector %s: %w", cfg.OTLPEndpoint, err)
	}

	traceExp, err := otlptracegrpc.New(ctx, otlptracegrpc.WithGRPCConn(conn))
	if err != nil {
		return nil, fmt.Errorf("create trace exporter: %w", err)
	}
	p.trace = sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(traceExp),
		sdktrace.WithResource(res),
		sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.TraceIDRatioBased(cfg.SampleRatio))),
	)
	otel.SetTracerProvider(p.trace)

	metricExp, err := otlpmetricgrpc.New(ctx, otlpmetricgrpc.WithGRPCConn(conn))
	if err != nil {
		return nil, fmt.Errorf("create metric exporter: %w", err)
	}
	p.metric = sdkmetric.NewMeterProvider(
		sdkmetric.WithReader(sdkmetric.NewPeriodicReader(metricExp)),
		sdkmetric.WithResource(res),
	)
	otel.SetMeterProvider(p.metric)

	logExp, err := otlploggrpc.New(ctx, otlploggrpc.WithGRPCConn(conn))
	if err != nil {
		return nil, fmt.Errorf("create log exporter: %w", err)
	}
	p.logs = sdklog.NewLoggerProvider(
		sdklog.WithProcessor(sdklog.NewBatchProcessor(logExp)),
		sdklog.WithResource(res),
	)

	return p, nil
}

// Shutdown 依次关闭日志、指标、追踪提供者并刷新缓冲数据；返回追踪提供者的关闭错误。
func (p *Providers) Shutdown(ctx context.Context) error {
	if p == nil {
		return nil
	}
	if p.logs != nil {
		_ = p.logs.Shutdown(ctx)
	}
	if p.metric != nil {
		_ = p.metric.Shutdown(ctx)
	}
	if p.trace != nil {
		return p.trace.Shutdown(ctx)
	}
	return nil
}

// NewLogger 创建输出到 stdout 的 JSON 结构化日志器，级别由 LOG_LEVEL 环境变量控制（默认 info），
// 并附带 service 与 env 字段。
func NewLogger(service, env string) *slog.Logger {
	level := slog.LevelInfo
	if v := os.Getenv("LOG_LEVEL"); v != "" {
		var l slog.Level
		if err := l.UnmarshalText([]byte(v)); err == nil {
			level = l
		}
	}
	h := slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: level})
	return slog.New(h).With("service", service, "env", env)
}
