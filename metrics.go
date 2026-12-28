package pluginsdk

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"sync"
	"time"

	pluginv1 "github.com/7K-Inari/inari-api/gen/go/inari/plugin/v1"
	promclient "github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	otelprom "go.opentelemetry.io/otel/exporters/prometheus"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/exemplar"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/resource"
)

const (
	extensionInvocationDurationName = "inari.extension.invocation.duration"
	extensionInvocationsName        = "inari.extension.invocations"
)

var extensionInvocationBuckets = []float64{0.05, 0.1, 0.25, 0.5, 1, 2, 5, 10, 30, 60}

var metricResourceKeys = []attribute.Key{
	"service.name", "service.version", "service.instance.id", "deployment.environment.name",
}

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
	duration       metric.Float64Histogram
	invocations    metric.Int64Counter
	provider       *sdkmetric.MeterProvider
	server         *http.Server
	prometheusAddr string
	logger         *slog.Logger

	shutdownMu   sync.Mutex
	shutdownDone chan struct{}
	shutdownErr  error
}

// NewMetrics builds extension-owned telemetry. Empty exporter configuration is a no-op.
func NewMetrics(cfg MetricsConfig) (*Metrics, error) {
	return newMetricsWithReader(cfg, nil)
}

func newMetricsWithReader(cfg MetricsConfig, reader sdkmetric.Reader) (*Metrics, error) {
	if reader != nil {
		return newMetricsWithReaders(cfg, []sdkmetric.Reader{reader})
	}
	if cfg.PrometheusAddr == "" && cfg.OTLPEndpoint == "" {
		return &Metrics{}, nil
	}
	if _, err := resourceForMetrics(cfg); err != nil {
		return &Metrics{}, err
	}
	var setupErrors []error
	var readers []sdkmetric.Reader
	var registry *promclient.Registry
	if cfg.PrometheusAddr != "" {
		registry = promclient.NewRegistry()
		exporter, err := otelprom.New(
			otelprom.WithRegisterer(registry),
			otelprom.WithResourceAsConstantLabels(attribute.NewAllowKeysFilter(metricResourceKeys...)),
			otelprom.WithoutScopeInfo(),
			otelprom.WithoutTargetInfo(),
		)
		if err != nil {
			setupErrors = append(setupErrors, fmt.Errorf("metrics: prometheus exporter: %w", err))
			registry = nil
		} else {
			readers = append(readers, exporter)
		}
	}
	if cfg.OTLPEndpoint != "" {
		endpoint, err := normalizeOTLPEndpoint(cfg.OTLPEndpoint)
		if err != nil {
			setupErrors = append(setupErrors, err)
		} else {
			exporter, err := otlpmetrichttp.New(context.Background(), otlpmetrichttp.WithEndpointURL(endpoint))
			if err != nil {
				setupErrors = append(setupErrors, fmt.Errorf("metrics: OTLP exporter: %w", err))
			} else {
				interval := cfg.OTLPExportInterval
				if interval <= 0 {
					interval = time.Minute
				}
				readers = append(readers, sdkmetric.NewPeriodicReader(
					resourceFilteringExporter{Exporter: exporter}, sdkmetric.WithInterval(interval),
				))
			}
		}
	}
	if len(readers) == 0 {
		return &Metrics{}, errors.Join(setupErrors...)
	}
	m, err := newMetricsWithReaders(cfg, readers)
	if err != nil {
		return &Metrics{}, err
	}
	if cfg.Logger != nil {
		m.logger = cfg.Logger
	} else {
		m.logger = slog.Default()
	}
	if registry != nil {
		if err := m.startPrometheus(cfg.PrometheusAddr, registry); err != nil {
			setupErrors = append(setupErrors, err)
		}
	}
	return m, errors.Join(setupErrors...)
}

func newMetricsWithReaders(cfg MetricsConfig, readers []sdkmetric.Reader) (*Metrics, error) {
	res, err := resourceForMetrics(cfg)
	if err != nil {
		return &Metrics{}, err
	}
	opts := []sdkmetric.Option{
		sdkmetric.WithResource(res),
		sdkmetric.WithExemplarFilter(exemplar.AlwaysOffFilter),
		sdkmetric.WithView(sdkmetric.NewView(
			sdkmetric.Instrument{Name: extensionInvocationDurationName},
			sdkmetric.Stream{Aggregation: sdkmetric.AggregationExplicitBucketHistogram{Boundaries: extensionInvocationBuckets}},
		)),
	}
	for _, reader := range readers {
		opts = append(opts, sdkmetric.WithReader(reader))
	}
	provider := sdkmetric.NewMeterProvider(opts...)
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

// resourceFilteringExporter prevents OTEL_RESOURCE_ATTRIBUTES, which the OTel
// SDK merges into every configured resource, from escaping the extension's
// four-attribute identity contract on OTLP.
type resourceFilteringExporter struct {
	sdkmetric.Exporter
}

func (e resourceFilteringExporter) Export(ctx context.Context, rm *metricdata.ResourceMetrics) error {
	filtered := *rm
	filtered.Resource = filterMetricResource(rm.Resource)
	return e.Exporter.Export(ctx, &filtered)
}

func filterMetricResource(res *resource.Resource) *resource.Resource {
	if res == nil {
		return resource.Empty()
	}
	set := res.Set()
	attrs := make([]attribute.KeyValue, 0, len(metricResourceKeys))
	for _, key := range metricResourceKeys {
		if value, ok := set.Value(key); ok {
			attrs = append(attrs, attribute.KeyValue{Key: key, Value: value})
		}
	}
	return resource.NewSchemaless(attrs...)
}

func (m *Metrics) startPrometheus(addr string, registry *promclient.Registry) error {
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("metrics: listen on %s: %w", addr, err)
	}
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", promhttp.HandlerFor(registry, promhttp.HandlerOpts{}))
	m.server = &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	m.prometheusAddr = listener.Addr().String()
	go func() {
		if err := m.server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			m.logger.Error("extension metrics listener stopped", "error", err)
		}
	}()
	return nil
}

func normalizeOTLPEndpoint(raw string) (string, error) {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return "", fmt.Errorf("metrics: invalid OTLP endpoint")
	}
	if parsed.Path == "" || parsed.Path == "/" {
		parsed.Path = "/v1/metrics"
	}
	return parsed.String(), nil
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
func (m *Metrics) PrometheusAddr() string {
	if m == nil {
		return ""
	}
	return m.prometheusAddr
}

// Shutdown releases extension-owned telemetry resources. Concurrent callers
// wait for the same shutdown but each honors its own context deadline.
func (m *Metrics) Shutdown(ctx context.Context) error {
	if m == nil {
		return nil
	}
	m.shutdownMu.Lock()
	if m.shutdownDone != nil {
		done := m.shutdownDone
		m.shutdownMu.Unlock()
		select {
		case <-done:
			return m.shutdownErr
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	m.shutdownDone = make(chan struct{})
	done := m.shutdownDone
	m.shutdownMu.Unlock()

	var errs []error
	if m.server != nil {
		if err := m.server.Shutdown(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	if m.provider != nil {
		if err := m.provider.Shutdown(ctx); err != nil {
			errs = append(errs, err)
		}
	}

	m.shutdownMu.Lock()
	m.shutdownErr = errors.Join(errs...)
	close(done)
	m.shutdownMu.Unlock()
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
	if invokeErr != nil || resp == nil {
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
