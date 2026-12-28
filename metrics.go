package pluginsdk

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"

	pluginv1 "github.com/7K-Inari/inari-api/gen/go/inari/plugin/v1"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
)

const (
	extensionInvocationDurationName = "inari.extension.invocation.duration"
	extensionInvocationsName        = "inari.extension.invocations"
)

var extensionInvocationBuckets = []float64{0.05, 0.1, 0.25, 0.5, 1, 2, 5, 10, 30, 60}

// MetricsConfig owns extension resource identity and optional export behavior.
type MetricsConfig struct {
	ServiceName           string
	ServiceVersion        string
	ServiceInstanceID     string
	DeploymentEnvironment string
	PrometheusAddr        string
	OTLPEndpoint          string
	OTLPExportInterval    time.Duration
	Logger                *slog.Logger
}

// Metrics owns the instruments and optional readers for one plugin.
type Metrics struct {
	duration    metric.Float64Histogram
	invocations metric.Int64Counter
	provider    *sdkmetric.MeterProvider

	shutdownOnce sync.Once
	shutdownErr  error
}

// NewMetrics builds extension-owned telemetry. Empty exporter configuration is a no-op.
func NewMetrics(cfg MetricsConfig) (*Metrics, error) {
	return newMetricsWithReader(cfg, nil)
}

func newMetricsWithReader(cfg MetricsConfig, reader sdkmetric.Reader) (*Metrics, error) {
	if reader == nil {
		return &Metrics{}, nil
	}
	res, err := resourceForMetrics(cfg)
	if err != nil {
		return &Metrics{}, err
	}
	provider := sdkmetric.NewMeterProvider(
		sdkmetric.WithReader(reader),
		sdkmetric.WithResource(res),
		sdkmetric.WithView(sdkmetric.NewView(
			sdkmetric.Instrument{Name: extensionInvocationDurationName},
			sdkmetric.Stream{Aggregation: sdkmetric.AggregationExplicitBucketHistogram{Boundaries: extensionInvocationBuckets}},
		)),
	)
	meter := provider.Meter("github.com/7K-Inari/inari-plugin-sdk")
	m := &Metrics{provider: provider}
	m.duration, err = meter.Float64Histogram(
		extensionInvocationDurationName,
		metric.WithDescription("Declared extension action invocation duration by registered extension/action and normalized result/code."),
		metric.WithUnit("s"),
	)
	if err != nil {
		_ = provider.Shutdown(context.Background())
		return &Metrics{}, fmt.Errorf("metrics: invocation duration instrument: %w", err)
	}
	m.invocations, err = meter.Int64Counter(
		extensionInvocationsName,
		metric.WithDescription("Declared extension action invocations by registered extension/action and normalized result/code."),
		metric.WithUnit("1"),
	)
	if err != nil {
		_ = provider.Shutdown(context.Background())
		return &Metrics{}, fmt.Errorf("metrics: invocations instrument: %w", err)
	}
	return m, nil
}

func resourceForMetrics(cfg MetricsConfig) (*resource.Resource, error) {
	if cfg.ServiceName == "" {
		return nil, fmt.Errorf("metrics: service name is required")
	}
	if cfg.ServiceVersion == "" {
		cfg.ServiceVersion = "dev"
	}
	if cfg.ServiceInstanceID == "" {
		hostname, err := os.Hostname()
		if err != nil || hostname == "" {
			hostname = "unknown"
		}
		cfg.ServiceInstanceID = hostname
	}
	if cfg.DeploymentEnvironment == "" {
		cfg.DeploymentEnvironment = "development"
	}
	switch cfg.DeploymentEnvironment {
	case "ci", "e2e", "development", "staging", "production":
	default:
		return nil, fmt.Errorf("metrics: invalid deployment environment %q", cfg.DeploymentEnvironment)
	}
	return resource.NewSchemaless(
		attribute.String("service.name", cfg.ServiceName),
		attribute.String("service.version", cfg.ServiceVersion),
		attribute.String("service.instance.id", cfg.ServiceInstanceID),
		attribute.String("deployment.environment.name", cfg.DeploymentEnvironment),
	), nil
}

// PrometheusAddr returns the bound private Prometheus listener address, if enabled.
func (m *Metrics) PrometheusAddr() string { return "" }

// Shutdown releases extension-owned telemetry resources.
func (m *Metrics) Shutdown(ctx context.Context) error {
	if m == nil {
		return nil
	}
	m.shutdownOnce.Do(func() {
		if m.provider != nil {
			m.shutdownErr = m.provider.Shutdown(ctx)
		}
	})
	return m.shutdownErr
}

func normalizeExtension(value string) string {
	if value == "inari-ext-argocd" {
		return value
	}
	return "other"
}

func normalizeAction(value string) string {
	switch value {
	case "argocd.sync", "argocd.refresh", "argocd.rollback", "argocd.resource-action":
		return value
	default:
		return "other"
	}
}

func invocationOutcome(resp *pluginv1.InvokeResponse, invokeErr error) (string, string) {
	if invokeErr != nil {
		return "error", "internal"
	}
	if pluginErr := resp.GetError(); pluginErr != nil {
		return "error", normalizeInvocationCode(pluginErr.GetCode())
	}
	return "success", "success"
}

func normalizeInvocationCode(code pluginv1.ErrorCode) string {
	switch code {
	case pluginv1.ErrorCode_ERROR_CODE_INVALID_ARGUMENT:
		return "invalid_argument"
	case pluginv1.ErrorCode_ERROR_CODE_UNAUTHENTICATED:
		return "unauthenticated"
	case pluginv1.ErrorCode_ERROR_CODE_PERMISSION_DENIED:
		return "permission_denied"
	case pluginv1.ErrorCode_ERROR_CODE_NOT_FOUND:
		return "not_found"
	case pluginv1.ErrorCode_ERROR_CODE_FAILED_PRECONDITION:
		return "failed_precondition"
	case pluginv1.ErrorCode_ERROR_CODE_INTERNAL:
		return "internal"
	case pluginv1.ErrorCode_ERROR_CODE_UNAVAILABLE:
		return "unavailable"
	default:
		return "internal"
	}
}

func (m *Metrics) observeInvocation(ctx context.Context, extension, action string, elapsed time.Duration, resp *pluginv1.InvokeResponse, invokeErr error) {
	if m == nil || m.duration == nil || m.invocations == nil {
		return
	}
	result, code := invocationOutcome(resp, invokeErr)
	attrs := metric.WithAttributes(
		attribute.String("extension", normalizeExtension(extension)),
		attribute.String("action", normalizeAction(action)),
		attribute.String("result", result),
		attribute.String("code", code),
	)
	if elapsed < 0 {
		elapsed = 0
	}
	// Record the terminal observation even when the invocation context was canceled.
	ctx = context.WithoutCancel(ctx)
	m.duration.Record(ctx, elapsed.Seconds(), attrs)
	m.invocations.Add(ctx, 1, attrs)
}
