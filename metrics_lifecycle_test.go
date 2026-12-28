package pluginsdk

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	io_prometheus_client "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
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
	defer resp.Body.Close()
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
	resp.Body.Close()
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

func TestMetricsListenerFailureDoesNotBlockInvoke(t *testing.T) {
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()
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
