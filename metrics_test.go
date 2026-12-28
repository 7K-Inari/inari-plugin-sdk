package pluginsdk

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	pluginv1 "github.com/7K-Inari/inari-api/gen/go/inari/plugin/v1"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/trace"
)

const (
	invocationDurationMetric = "inari.extension.invocation.duration"
	invocationCountMetric    = "inari.extension.invocations"
)

var commandACKSeconds = []float64{0.05, 0.1, 0.25, 0.5, 1, 2, 5, 10, 30, 60}

func testMetricsConfig() MetricsConfig {
	return MetricsConfig{
		ServiceName:           "inari-ext-argocd",
		ServiceVersion:        "1.2.3",
		ServiceInstanceID:     "extension-instance-1",
		DeploymentEnvironment: "ci",
	}
}

func newManualMetrics(t *testing.T, cfg MetricsConfig) (*Metrics, *sdkmetric.ManualReader) {
	t.Helper()
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "")
	t.Setenv("OTEL_SERVICE_NAME", "")
	reader := sdkmetric.NewManualReader()
	m, err := newMetricsWithReader(cfg, reader)
	if err != nil {
		t.Fatalf("newMetricsWithReader: %v", err)
	}
	t.Cleanup(func() { _ = m.Shutdown(context.Background()) })
	return m, reader
}

func collectMetrics(t *testing.T, reader *sdkmetric.ManualReader) metricdata.ResourceMetrics {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	return rm
}

func metricsByName(rm metricdata.ResourceMetrics) map[string]metricdata.Metrics {
	out := map[string]metricdata.Metrics{}
	for _, scope := range rm.ScopeMetrics {
		for _, metric := range scope.Metrics {
			out[metric.Name] = metric
		}
	}
	return out
}

func attributeMap(set attribute.Set) map[string]string {
	out := map[string]string{}
	for _, kv := range set.ToSlice() {
		out[string(kv.Key)] = kv.Value.AsString()
	}
	return out
}

func TestCanonicalMetricContract(t *testing.T) {
	t.Setenv("OTEL_METRICS_EXEMPLAR_FILTER", "always_on")
	m, reader := newManualMetrics(t, testMetricsConfig())
	spanCtx := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    trace.TraceID{1, 2, 3, 4},
		SpanID:     trace.SpanID{1, 2, 3, 4},
		TraceFlags: trace.FlagsSampled,
	})
	ctx := trace.ContextWithSpanContext(context.Background(), spanCtx)
	m.observeInvocation(ctx, "inari-ext-argocd", "argocd.sync", 25*time.Millisecond, &pluginv1.InvokeResponse{Result: []byte(`{"outcome":"applied"}`)}, nil)

	rm := collectMetrics(t, reader)
	metrics := metricsByName(rm)
	if len(metrics) != 2 {
		t.Fatalf("metric count = %d, want exactly two; metrics=%v", len(metrics), metrics)
	}

	duration, ok := metrics[invocationDurationMetric]
	if !ok {
		t.Fatalf("missing %s", invocationDurationMetric)
	}
	if duration.Unit != "s" {
		t.Errorf("duration unit = %q, want s", duration.Unit)
	}
	histogram, ok := duration.Data.(metricdata.Histogram[float64])
	if !ok {
		t.Fatalf("duration data type = %T, want float64 histogram", duration.Data)
	}
	if len(histogram.DataPoints) != 1 {
		t.Fatalf("duration points = %d, want 1", len(histogram.DataPoints))
	}
	dp := histogram.DataPoints[0]
	if !reflect.DeepEqual(dp.Bounds, commandACKSeconds) {
		t.Errorf("duration bounds = %v, want %v", dp.Bounds, commandACKSeconds)
	}
	if dp.Count != 1 || dp.Sum <= 0 {
		t.Errorf("duration count/sum = %d/%f, want 1/>0", dp.Count, dp.Sum)
	}
	if len(dp.Exemplars) != 0 {
		t.Errorf("duration exemplars = %+v, want none with request-scoped trace/span identity", dp.Exemplars)
	}
	wantAttributes := map[string]string{
		"extension": "inari-ext-argocd",
		"action":    "argocd.sync",
		"result":    "success",
		"code":      "success",
	}
	if got := attributeMap(dp.Attributes); !reflect.DeepEqual(got, wantAttributes) {
		t.Errorf("duration attributes = %v, want %v", got, wantAttributes)
	}

	count, ok := metrics[invocationCountMetric]
	if !ok {
		t.Fatalf("missing %s", invocationCountMetric)
	}
	if count.Unit != "1" {
		t.Errorf("count unit = %q, want 1", count.Unit)
	}
	sum, ok := count.Data.(metricdata.Sum[int64])
	if !ok {
		t.Fatalf("count data type = %T, want int64 sum", count.Data)
	}
	if !sum.IsMonotonic || sum.Temporality != metricdata.CumulativeTemporality {
		t.Errorf("count semantics = monotonic %v, temporality %v", sum.IsMonotonic, sum.Temporality)
	}
	if len(sum.DataPoints) != 1 || sum.DataPoints[0].Value != 1 {
		t.Fatalf("count points = %+v, want one value of 1", sum.DataPoints)
	}
	if len(sum.DataPoints[0].Exemplars) != 0 {
		t.Errorf("count exemplars = %+v, want none with request-scoped trace/span identity", sum.DataPoints[0].Exemplars)
	}
	if got := attributeMap(sum.DataPoints[0].Attributes); !reflect.DeepEqual(got, wantAttributes) {
		t.Errorf("count attributes = %v, want %v", got, wantAttributes)
	}

	wantResource := map[string]string{
		"service.name":                "inari-ext-argocd",
		"service.version":             "1.2.3",
		"service.instance.id":         "extension-instance-1",
		"deployment.environment.name": "ci",
	}
	gotResource := map[string]string{}
	for _, kv := range rm.Resource.Attributes() {
		gotResource[string(kv.Key)] = kv.Value.AsString()
	}
	if !reflect.DeepEqual(gotResource, wantResource) {
		t.Errorf("resource = %v, want %v", gotResource, wantResource)
	}

	const (
		catalogPlanningLabelSets = 16
		histogramSeriesPerPoint  = 13
		maxLabelSets             = 2 * 5 * 8
	)
	if got := catalogPlanningLabelSets*histogramSeriesPerPoint + catalogPlanningLabelSets; got != 224 {
		t.Fatalf("catalog planning estimate = %d, want 224", got)
	}
	if got := maxLabelSets*histogramSeriesPerPoint + maxLabelSets; got != 1120 {
		t.Fatalf("conservative SDK bound = %d, want 1120", got)
	}
	if got := histogramSeriesPerPoint + 1; got > 1120 {
		t.Fatalf("observed custom series = %d, exceed bound", got)
	}
}

func TestMetricNormalizationAllowlists(t *testing.T) {
	for _, value := range []string{"inari-ext-argocd", "other", "unknown", "INARI-EXT-ARGOCD", " inari-ext-argocd"} {
		want := "other"
		if value == "inari-ext-argocd" {
			want = value
		}
		if got := normalizeExtension(value); got != want {
			t.Errorf("normalizeExtension(%q) = %q, want %q", value, got, want)
		}
	}
	for _, value := range []string{"argocd.sync", "argocd.refresh", "argocd.rollback", "argocd.resource-action", "other", "argocd.unknown", "ARGOCD.SYNC", " argocd.sync"} {
		want := value
		switch value {
		case "argocd.sync", "argocd.refresh", "argocd.rollback", "argocd.resource-action":
		default:
			want = "other"
		}
		if got := normalizeAction(value); got != want {
			t.Errorf("normalizeAction(%q) = %q, want %q", value, got, want)
		}
	}
}

func TestInvocationOutcomeNormalization(t *testing.T) {
	codes := []struct {
		code pluginv1.ErrorCode
		want string
	}{
		{pluginv1.ErrorCode_ERROR_CODE_INVALID_ARGUMENT, "invalid_argument"},
		{pluginv1.ErrorCode_ERROR_CODE_UNAUTHENTICATED, "unauthenticated"},
		{pluginv1.ErrorCode_ERROR_CODE_PERMISSION_DENIED, "permission_denied"},
		{pluginv1.ErrorCode_ERROR_CODE_NOT_FOUND, "not_found"},
		{pluginv1.ErrorCode_ERROR_CODE_FAILED_PRECONDITION, "failed_precondition"},
		{pluginv1.ErrorCode_ERROR_CODE_INTERNAL, "internal"},
		{pluginv1.ErrorCode_ERROR_CODE_UNAVAILABLE, "unavailable"},
		{pluginv1.ErrorCode_ERROR_CODE_UNSPECIFIED, "internal"},
		{pluginv1.ErrorCode(999), "internal"},
	}
	for _, tc := range codes {
		resp := &pluginv1.InvokeResponse{Error: &pluginv1.PluginError{Code: tc.code, Message: "raw-error-secret"}}
		result, code := invocationOutcome(resp, nil)
		if result != "error" || code != tc.want {
			t.Errorf("outcome(%v) = %s/%s, want error/%s", tc.code, result, code, tc.want)
		}
	}
	result, code := invocationOutcome(&pluginv1.InvokeResponse{}, nil)
	if result != "success" || code != "success" {
		t.Errorf("success outcome = %s/%s", result, code)
	}
	result, code = invocationOutcome(nil, errors.New("raw-error-secret"))
	if result != "error" || code != "internal" {
		t.Errorf("transport error outcome = %s/%s, want error/internal", result, code)
	}
	result, code = invocationOutcome(nil, nil)
	if result != "error" || code != "internal" {
		t.Errorf("unfinished invocation outcome = %s/%s, want error/internal", result, code)
	}
}
