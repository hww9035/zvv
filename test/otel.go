package test

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/contrib/instrumentation/github.com/gin-gonic/gin/otelgin"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploggrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetricgrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	otelLog "go.opentelemetry.io/otel/log"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.24.0"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

const (
	serviceName    = "gin-example"
	serviceVersion = "v1.0.0"
)

// 创建包含 service.name 和 deployment.environment 的资源
func newResource(ctx context.Context) (*resource.Resource, error) {
	env := os.Getenv("APP_ENV")
	if env == "" {
		env = "dev"
	}
	return resource.New(ctx,
		resource.WithAttributes(
			semconv.ServiceName(serviceName),
			semconv.ServiceVersion(serviceVersion),
			attribute.String("deployment.environment", env),
		),
	)
}

// 初始化 MeterProvider
func initMeterProvider(ctx context.Context, res *resource.Resource) (*sdkmetric.MeterProvider, error) {
	endpoint := os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT")
	if endpoint == "" {
		endpoint = "localhost:4317"
	}
	conn, err := grpc.NewClient(endpoint, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, fmt.Errorf("failed to create gRPC connection: %w", err)
	}
	metricExporter, err := otlpmetricgrpc.New(ctx, otlpmetricgrpc.WithGRPCConn(conn))
	if err != nil {
		return nil, fmt.Errorf("failed to create metric exporter: %w", err)
	}
	mp := sdkmetric.NewMeterProvider(
		sdkmetric.WithReader(sdkmetric.NewPeriodicReader(metricExporter)),
		sdkmetric.WithResource(res),
	)
	otel.SetMeterProvider(mp) // 设置全局 MeterProvider（metrics 稳定，可用）
	return mp, nil
}

// 初始化 TracerProvider
func initTracerProvider(ctx context.Context, res *resource.Resource) (*sdktrace.TracerProvider, error) {
	endpoint := os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT")
	if endpoint == "" {
		endpoint = "localhost:4317"
	}
	conn, err := grpc.NewClient(endpoint, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, fmt.Errorf("failed to create gRPC connection: %w", err)
	}
	traceExporter, err := otlptracegrpc.New(ctx, otlptracegrpc.WithGRPCConn(conn))
	if err != nil {
		return nil, fmt.Errorf("failed to create trace exporter: %w", err)
	}
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(traceExporter),
		sdktrace.WithResource(res),
		sdktrace.WithSampler(sdktrace.AlwaysSample()),
	)
	otel.SetTracerProvider(tp) // 设置全局 TracerProvider（traces 稳定，可用）
	return tp, nil
}

// 初始化 LoggerProvider（不再设置全局，直接返回 provider）
func initLoggerProvider(ctx context.Context, res *resource.Resource) (*sdklog.LoggerProvider, error) {
	endpoint := os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT")
	if endpoint == "" {
		endpoint = "localhost:4317"
	}
	conn, err := grpc.NewClient(endpoint, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, fmt.Errorf("failed to create gRPC connection: %w", err)
	}
	logExporter, err := otlploggrpc.New(ctx, otlploggrpc.WithGRPCConn(conn))
	if err != nil {
		return nil, fmt.Errorf("failed to create log exporter: %w", err)
	}
	lp := sdklog.NewLoggerProvider(
		sdklog.WithProcessor(sdklog.NewBatchProcessor(logExporter)),
		sdklog.WithResource(res),
	)
	return lp, nil
}

func otelTest() {
	ctx := context.Background()

	// 创建资源
	res, err := newResource(ctx)
	if err != nil {
		log.Fatalf("failed to create resource: %v", err)
	}

	// 初始化 TracerProvider
	tp, err := initTracerProvider(ctx, res)
	if err != nil {
		log.Fatalf("failed to initialize tracer: %v", err)
	}
	defer func() { _ = tp.Shutdown(ctx) }()

	// 初始化 MeterProvider
	mp, err := initMeterProvider(ctx, res)
	if err != nil {
		log.Fatalf("failed to initialize meter: %v", err)
	}
	defer func() { _ = mp.Shutdown(ctx) }()

	// 初始化 LoggerProvider（直接获取 provider，不设置全局）
	lp, err := initLoggerProvider(ctx, res)
	if err != nil {
		log.Fatalf("failed to initialize logger: %v", err)
	}
	defer func() { _ = lp.Shutdown(ctx) }()

	// 从 LoggerProvider 获取 Logger 实例（后续在 handler 中使用）
	appLogger := lp.Logger(serviceName)

	// 设置全局 Propagator
	otel.SetTextMapPropagator(
		propagation.NewCompositeTextMapPropagator(
			propagation.TraceContext{},
			propagation.Baggage{},
		),
	)

	// 创建 Gin 引擎
	r := gin.Default()
	r.Use(otelgin.Middleware(serviceName)) // 自动 trace 中间件

	// 获取全局 Meter，创建指标
	meter := otel.Meter(serviceName)
	requestCounter, err := meter.Int64Counter(
		"http_requests_total",
		metric.WithDescription("Total number of HTTP requests"),
	)
	if err != nil {
		log.Fatalf("failed to create counter: %v", err)
	}
	requestLatency, err := meter.Float64Histogram(
		"http_request_duration_seconds",
		metric.WithDescription("HTTP request latency in seconds"),
	)
	if err != nil {
		log.Fatalf("failed to create histogram: %v", err)
	}

	// 路由处理
	r.GET("/hello", func(c *gin.Context) {
		span := trace.SpanFromContext(c.Request.Context())
		span.SetAttributes(attribute.String("custom.attribute", "demo-value"))

		// 构造日志记录
		var record otelLog.Record
		record.SetSeverity(otelLog.SeverityInfo)
		record.SetBody(attribute.StringValue("Handling /hello request"))
		record.AddAttributes(
			attribute.String("path", c.Request.URL.Path),
			attribute.String("method", c.Request.Method),
		)

		// 使用 appLogger 记录日志（自动携带资源标签）
		appLogger.Emit(c.Request.Context(), record)

		start := time.Now()
		time.Sleep(10 * time.Millisecond)
		elapsed := time.Since(start).Seconds()

		// meter 上报
		requestCounter.Add(c.Request.Context(), 1, metric.WithAttributes(
			attribute.String("route", "/hello"),
			attribute.String("method", c.Request.Method),
		))
		requestLatency.Record(c.Request.Context(), elapsed, metric.WithAttributes(
			attribute.String("route", "/hello"),
		))

		c.JSON(http.StatusOK, gin.H{"message": "Hello, World!"})
	})

	// 启动服务
	srv := &http.Server{Addr: ":8080", Handler: r}
	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("listen: %s\n", err)
		}
	}()
	log.Println("Server started on :8080")

	// 优雅退出
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit
	log.Println("Shutting down server...")
	shutdownCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Fatal("Server forced to shutdown:", err)
	}
	log.Println("Server exiting")
}
