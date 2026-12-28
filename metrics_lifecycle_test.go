package pluginsdk

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	io_prometheus_client "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
	colmetricpb "go.opentelemetry.io/proto/slim/otlp/collector/metrics/v1"
	"google.golang.org/protobuf/proto"
)

func invokeWithMetricsDeadline(t *testing.T, m *Metrics) {
	t.Helper()
	p := New(Info{Name: "inari-ext-argocd", Version: "1.2.3"}, WithMetrics(m))
	if err := p.RegisterAction(Action{
		Name: "argocd.sync",
		Handler: func(_ context.Context, req *Request) (*Response, error) {
			return &Response{Result: req.Payload}, nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		resp, err := NewGRPCService(p).Invoke(context.Background(), metricInvokeRequest("argocd.sync"))
		if err != nil {
			done <- err
			return
		}
		if resp.GetError() != nil {
			done <- fmt.Errorf("invoke response: %v", resp.GetError())
			return
		}
		done <- nil
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(250 * time.Millisecond):
		t.Fatal("Invoke blocked on optional telemetry")
	}
}

func metricsHTTPClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{Proxy: nil},
		Timeout:   time.Second,
	}
}

func scrapeBody(t *testing.T, client *http.Client, url string) (int, string) {
	t.Helper()
	resp, err := client.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s: %v", url, err)
	}
	return resp.StatusCode, string(body)
}

func TestMetricsNoOpDefault(t *testing.T) {
	var otlpRequests atomic.Int64
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		otlpRequests.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer receiver.Close()
	t.Setenv("INARI_METRICS_ADDR", "127.0.0.1:0")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", receiver.URL)

	m, err := NewMetrics(testMetricsConfig())
	if err != nil {
		t.Fatalf("unconfigured NewMetrics: %v", err)
	}
	if addr := m.PrometheusAddr(); addr != "" {
		t.Fatalf("unconfigured listener = %q, want none", addr)
	}
	invokeWithMetricsDeadline(t, m)
	invokeWithMetricsDeadline(t, nil)
	shutdownCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := m.Shutdown(shutdownCtx); err != nil {
		t.Fatalf("no-op shutdown: %v", err)
	}
	if err := m.Shutdown(shutdownCtx); err != nil {
		t.Fatalf("idempotent no-op shutdown: %v", err)
	}
	if got := otlpRequests.Load(); got != 0 {
		t.Fatalf("unconfigured telemetry exported %d requests", got)
	}
}

func TestMetricsPrometheusLifecycle(t *testing.T) {
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "raw.tenant.id=raw-tenant-canary")
	t.Setenv("OTEL_SERVICE_NAME", "raw-service-name-canary")
	cfg := testMetricsConfig()
	cfg.PrometheusAddr = "127.0.0.1:0"
	m, err := NewMetrics(cfg)
	if err != nil {
		t.Fatalf("NewMetrics: %v", err)
	}
	addr := m.PrometheusAddr()
	if addr == "" {
		t.Fatal("Prometheus listener is not configured")
	}
	invokeWithMetricsDeadline(t, m)
	client := metricsHTTPClient()
	baseURL := "http://" + addr
	status, body := scrapeBody(t, client, baseURL+"/metrics")
	if status != http.StatusOK {
		t.Fatalf("scrape status = %d, body %s", status, body)
	}
	parser := expfmt.NewTextParser(model.LegacyValidation)
	families, err := parser.TextToMetricFamilies(strings.NewReader(body))
	if err != nil {
		t.Fatalf("parse scrape: %v", err)
	}
	if len(families) != 2 {
		t.Fatalf("metric families = %v, want exactly two", families)
	}
	duration := families["inari_extension_invocation_duration_seconds"]
	if duration == nil || duration.GetType() != io_prometheus_client.MetricType_HISTOGRAM {
		t.Fatalf("duration family = %v, want histogram", duration)
	}
	count := families["inari_extension_invocations_total"]
	if count == nil || count.GetType() != io_prometheus_client.MetricType_COUNTER {
		t.Fatalf("count family = %v, want counter", count)
	}
	if len(duration.Metric) != 1 || len(duration.Metric[0].Histogram.Bucket) != len(commandACKSeconds)+1 {
		t.Fatalf("duration buckets = %v, want %d explicit buckets plus +Inf", duration.Metric, len(commandACKSeconds))
	}
	for i, want := range commandACKSeconds {
		if got := duration.Metric[0].Histogram.Bucket[i].GetUpperBound(); got != want {
			t.Errorf("bucket %d = %f, want %f", i, got, want)
		}
	}
	if got := duration.Metric[0].Histogram.GetSampleCount(); got != 1 {
		t.Errorf("duration count = %d, want 1", got)
	}
	if len(count.Metric) != 1 || count.Metric[0].Counter.GetValue() != 1 {
		t.Fatalf("invocation count = %v, want 1", count.Metric)
	}
	wantLabels := map[string]string{
		"extension": "inari-ext-argocd", "action": "argocd.sync", "result": "success", "code": "success",
		"service_name": "inari-ext-argocd", "service_version": "1.2.3",
		"service_instance_id": "extension-instance-1", "deployment_environment_name": "ci",
	}
	for _, family := range []struct {
		name string
		m    *io_prometheus_client.Metric
	}{{"duration", duration.Metric[0]}, {"count", count.Metric[0]}} {
		labels := map[string]string{}
		for _, label := range family.m.Label {
			labels[label.GetName()] = label.GetValue()
		}
		if len(labels) != len(wantLabels) {
			t.Errorf("%s labels = %v, want exactly %v", family.name, labels, wantLabels)
		}
		for key, want := range wantLabels {
			if got := labels[key]; got != want {
				t.Errorf("%s label %s = %q, want %q", family.name, key, got, want)
			}
		}
	}

	request, _ := http.NewRequest(http.MethodPost, baseURL+"/metrics", nil)
	resp, err := client.Do(request)
	if err != nil {
		t.Fatalf("POST /metrics: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST /metrics status = %d, want 405", resp.StatusCode)
	}
	status, _ = scrapeBody(t, client, baseURL+"/actions/argocd.sync")
	if status != http.StatusNotFound {
		t.Errorf("metrics listener action route status = %d, want 404", status)
	}
	status, _ = scrapeBody(t, client, baseURL+"/")
	if status != http.StatusNotFound {
		t.Errorf("metrics listener root status = %d, want 404", status)
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	if err := m.Shutdown(shutdownCtx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	cancel()
	if err := m.Shutdown(context.Background()); err != nil {
		t.Fatalf("second Shutdown: %v", err)
	}
	if _, err := client.Get(baseURL + "/metrics"); err == nil {
		t.Fatal("Prometheus listener remained open after Shutdown")
	}
}

func TestMetricsOTLPExporterFlushesToEphemeralReceiverOnShutdown(t *testing.T) {
	var requests atomic.Int64
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/metrics" {
			t.Errorf("OTLP path = %q, want /v1/metrics", r.URL.Path)
		}
		requests.Add(1)
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
	}))
	defer receiver.Close()
	cfg := testMetricsConfig()
	cfg.OTLPEndpoint = receiver.URL
	cfg.OTLPExportInterval = time.Hour
	m, err := NewMetrics(cfg)
	if err != nil {
		t.Fatalf("NewMetrics: %v", err)
	}
	invokeWithMetricsDeadline(t, m)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := m.Shutdown(ctx); err != nil {
		t.Fatalf("shutdown flush: %v", err)
	}
	if requests.Load() == 0 {
		t.Fatal("ephemeral OTLP receiver received no export")
	}
}

func TestMetricsConcurrentShutdownHonorsCallerDeadline(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var enteredOnce sync.Once
	var releaseOnce sync.Once
	releaseExporter := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseExporter()
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		enteredOnce.Do(func() { close(entered) })
		select {
		case <-release:
		case <-r.Context().Done():
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer receiver.Close()

	cfg := testMetricsConfig()
	cfg.OTLPEndpoint = receiver.URL
	cfg.OTLPExportInterval = time.Hour
	m, err := NewMetrics(cfg)
	if err != nil {
		t.Fatalf("NewMetrics: %v", err)
	}
	invokeWithMetricsDeadline(t, m)

	firstResult := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		firstResult <- m.Shutdown(ctx)
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("first shutdown did not reach the receiver")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	started := time.Now()
	secondErr := m.Shutdown(ctx)
	elapsed := time.Since(started)
	cancel()
	if elapsed > 100*time.Millisecond {
		t.Errorf("second concurrent shutdown took %s with a 20ms deadline", elapsed)
	}
	if !errors.Is(secondErr, context.DeadlineExceeded) {
		t.Errorf("second concurrent shutdown error = %v, want its deadline", secondErr)
	}

	releaseExporter()
	select {
	case err := <-firstResult:
		if err != nil {
			t.Errorf("first shutdown after receiver release: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("first shutdown did not finish after receiver release")
	}
}

func TestMetricsOTLPErrorsFailOpen(t *testing.T) {
	t.Run("invalid endpoint", func(t *testing.T) {
		cfg := testMetricsConfig()
		cfg.OTLPEndpoint = "://invalid-endpoint"
		m, setupErr := NewMetrics(cfg)
		if setupErr == nil {
			t.Fatal("expected invalid endpoint diagnostic")
		}
		invokeWithMetricsDeadline(t, m)
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		_ = m.Shutdown(ctx)
	})

	for _, tc := range []struct {
		name       string
		status     int
		delay      time.Duration
		closeFirst bool
	}{
		{name: "HTTP failure", status: http.StatusServiceUnavailable},
		{name: "slow receiver", status: http.StatusOK, delay: 500 * time.Millisecond},
		{name: "closed receiver", closeFirst: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int64
			receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				if tc.delay > 0 {
					time.Sleep(tc.delay)
				}
				if tc.status != 0 {
					w.WriteHeader(tc.status)
				}
			}))
			cfg := testMetricsConfig()
			cfg.OTLPEndpoint = receiver.URL
			cfg.OTLPExportInterval = 10 * time.Millisecond
			if tc.closeFirst {
				receiver.Close()
			} else {
				defer receiver.Close()
			}
			m, setupErr := NewMetrics(cfg)
			if setupErr != nil {
				t.Fatalf("valid receiver configuration should initialize: %v", setupErr)
			}
			invokeWithMetricsDeadline(t, m)
			if !tc.closeFirst {
				deadline := time.Now().Add(2 * time.Second)
				for requests.Load() == 0 && time.Now().Before(deadline) {
					time.Sleep(10 * time.Millisecond)
				}
				if requests.Load() == 0 {
					t.Fatal("receiver received no export attempt")
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			started := time.Now()
			_ = m.Shutdown(ctx)
			cancel()
			if elapsed := time.Since(started); elapsed > time.Second {
				t.Fatalf("shutdown took %s, want bounded completion", elapsed)
			}
		})
	}
}

func TestMetricsOTLPResourceEnvironmentIsolation(t *testing.T) {
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "raw.tenant.id=raw-tenant-canary,deployment.environment.name=production")
	t.Setenv("OTEL_SERVICE_NAME", "raw-service-name-canary")
	t.Setenv("OTEL_EXPORTER_OTLP_COMPRESSION", "none")
	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_COMPRESSION", "none")

	exported := make(chan []byte, 1)
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read OTLP request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		select {
		case exported <- body:
		default:
			t.Error("unexpected duplicate OTLP export")
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer receiver.Close()

	cfg := testMetricsConfig()
	cfg.OTLPEndpoint = receiver.URL
	cfg.OTLPExportInterval = time.Hour
	m, err := NewMetrics(cfg)
	if err != nil {
		t.Fatalf("NewMetrics: %v", err)
	}
	invokeWithMetricsDeadline(t, m)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := m.Shutdown(ctx); err != nil {
		t.Fatalf("shutdown flush: %v", err)
	}

	select {
	case body := <-exported:
		request := &colmetricpb.ExportMetricsServiceRequest{}
		if err := proto.Unmarshal(body, request); err != nil {
			t.Fatalf("decode OTLP request: %v", err)
		}
		if len(request.ResourceMetrics) != 1 || request.ResourceMetrics[0].Resource == nil {
			t.Fatalf("OTLP resource metrics = %+v, want one populated resource", request.ResourceMetrics)
		}
		got := map[string]string{}
		for _, attr := range request.ResourceMetrics[0].Resource.Attributes {
			got[attr.Key] = attr.GetValue().GetStringValue()
		}
		want := map[string]string{
			"service.name":                "inari-ext-argocd",
			"service.version":             "1.2.3",
			"service.instance.id":         "extension-instance-1",
			"deployment.environment.name": "ci",
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("OTLP resource = %v, want exactly %v", got, want)
		}
	default:
		t.Fatal("ephemeral OTLP receiver received no export")
	}
}

func TestMetricsOTLPSetupFailurePreservesPrometheus(t *testing.T) {
	cfg := testMetricsConfig()
	cfg.PrometheusAddr = "127.0.0.1:0"
	cfg.OTLPEndpoint = "://invalid-endpoint"
	m, setupErr := NewMetrics(cfg)
	if setupErr == nil {
		t.Fatal("expected OTLP setup diagnostic")
	}
	defer func() { _ = m.Shutdown(context.Background()) }()
	invokeWithMetricsDeadline(t, m)
	addr := m.PrometheusAddr()
	if addr == "" {
		t.Fatal("Prometheus was disabled by OTLP setup failure")
	}
	status, body := scrapeBody(t, metricsHTTPClient(), "http://"+addr+"/metrics")
	if status != http.StatusOK || !strings.Contains(body, "inari_extension_invocations_total") {
		t.Fatalf("Prometheus status/body = %d/%q", status, body)
	}
}

func TestMetricsInvalidResourceFailsOpen(t *testing.T) {
	cfg := testMetricsConfig()
	cfg.DeploymentEnvironment = "qa"
	cfg.PrometheusAddr = "127.0.0.1:0"
	m, setupErr := NewMetrics(cfg)
	if setupErr == nil {
		t.Fatal("expected invalid resource diagnostic")
	}
	if addr := m.PrometheusAddr(); addr != "" {
		t.Fatalf("invalid resource opened listener %q", addr)
	}
	invokeWithMetricsDeadline(t, m)
	_ = m.Shutdown(context.Background())
}

func TestMetricsListenerFailureDoesNotBlockInvoke(t *testing.T) {
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = occupied.Close() }()
	cfg := testMetricsConfig()
	cfg.PrometheusAddr = occupied.Addr().String()
	m, setupErr := NewMetrics(cfg)
	if setupErr == nil {
		t.Fatal("expected listener setup diagnostic")
	}
	if m == nil {
		t.Fatal("expected safe metrics object on listener failure")
	}
	invokeWithMetricsDeadline(t, m)
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	started := time.Now()
	_ = m.Shutdown(shutdownCtx)
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("shutdown after listener failure took %s", elapsed)
	}
}
