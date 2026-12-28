package pluginsdk

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	pluginv1 "github.com/7K-Inari/inari-api/gen/go/inari/plugin/v1"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

func metricInvokeRequest(action string) *pluginv1.InvokeRequest {
	return &pluginv1.InvokeRequest{
		Action: action,
		AuthContext: &pluginv1.AuthContext{
			PrincipalId: "raw-user-canary",
			TenantId:    "raw-tenant-canary",
		},
		Payload:   []byte(`{"repository":"raw-repository-canary","token":"raw-token-canary","url":"https://raw-url-canary.invalid"}`),
		RequestId: "raw-request-id-canary",
	}
}

func invokeMetricService(t *testing.T, p *Plugin, req *pluginv1.InvokeRequest) *pluginv1.InvokeResponse {
	t.Helper()
	resp, err := NewGRPCService(p).Invoke(context.Background(), req)
	if err != nil {
		t.Fatalf("Invoke transport error: %v", err)
	}
	return resp
}

func TestInvokeMetricsTerminalBoundaries(t *testing.T) {
	tests := []struct {
		name          string
		extension     string
		action        string
		requestAction string
		handler       Handler
		validAuth     bool
		wantResult    string
		wantCode      string
	}{
		{
			name: "success includes handler duration", extension: "inari-ext-argocd", action: "argocd.sync",
			handler: func(_ context.Context, req *Request) (*Response, error) {
				time.Sleep(20 * time.Millisecond)
				return &Response{Result: req.Payload}, nil
			},
			validAuth: true, wantResult: "success", wantCode: "success",
		},
		{
			name: "typed handler error", extension: "inari-ext-argocd", action: "argocd.refresh",
			handler: func(context.Context, *Request) (*Response, error) {
				return nil, Errorf(CodeInvalidArgument, "raw-error-message-canary")
			},
			validAuth: true, wantResult: "error", wantCode: "invalid_argument",
		},
		{
			name: "plain handler error", extension: "inari-ext-argocd", action: "argocd.rollback",
			handler: func(context.Context, *Request) (*Response, error) {
				return nil, errors.New("raw-error-message-canary")
			},
			validAuth: true, wantResult: "error", wantCode: "internal",
		},
		{
			name: "nil handler response", extension: "inari-ext-argocd", action: "argocd.resource-action",
			handler:   func(context.Context, *Request) (*Response, error) { return nil, nil },
			validAuth: true, wantResult: "error", wantCode: "internal",
		},
		{
			name: "unknown handler code", extension: "inari-ext-argocd", action: "argocd.sync",
			handler: func(context.Context, *Request) (*Response, error) {
				return nil, &Error{Code: Code(999), Message: "raw-error-message-canary"}
			},
			validAuth: true, wantResult: "error", wantCode: "internal",
		},
		{
			name: "invalid auth stops before handler", extension: "inari-ext-argocd", action: "argocd.sync",
			handler: func(context.Context, *Request) (*Response, error) {
				return &Response{}, nil
			},
			validAuth: false, wantResult: "error", wantCode: "unauthenticated",
		},
		{
			name: "unknown action", extension: "inari-ext-argocd", requestAction: "argocd.delete",
			validAuth: true, wantResult: "error", wantCode: "not_found",
		},
		{
			name: "unknown extension", extension: "raw-extension-name-canary", action: "argocd.sync",
			handler:   func(context.Context, *Request) (*Response, error) { return &Response{}, nil },
			validAuth: true, wantResult: "success", wantCode: "success",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m, reader := newManualMetrics(t, testMetricsConfig())
			extension := tc.extension
			p := New(Info{Name: extension, Version: "1.2.3"}, WithMetrics(m))
			if tc.handler != nil {
				if err := p.RegisterAction(Action{Name: tc.action, Handler: tc.handler}); err != nil {
					t.Fatalf("RegisterAction: %v", err)
				}
			}
			requestAction := tc.requestAction
			if requestAction == "" {
				requestAction = tc.action
			}
			req := metricInvokeRequest(requestAction)
			if !tc.validAuth {
				req.AuthContext = nil
			}
			resp := invokeMetricService(t, p, req)
			if tc.wantResult == "success" && resp.GetError() != nil {
				t.Fatalf("unexpected response error: %v", resp.GetError())
			}
			if tc.wantResult == "error" && resp.GetError() == nil {
				t.Fatal("expected existing response error behavior")
			}

			rm := collectMetrics(t, reader)
			metrics := metricsByName(rm)
			if len(metrics) != 2 {
				t.Fatalf("metrics = %v, want exactly two", metrics)
			}
			wantAttributes := map[string]string{
				"extension": normalizeExtension(extension),
				"action":    normalizeAction(requestAction),
				"result":    tc.wantResult,
				"code":      tc.wantCode,
			}
			count := metrics[invocationCountMetric].Data.(metricdata.Sum[int64])
			if len(count.DataPoints) != 1 || count.DataPoints[0].Value != 1 {
				t.Fatalf("count points = %+v, want one observation", count.DataPoints)
			}
			if got := attributeMap(count.DataPoints[0].Attributes); !reflect.DeepEqual(got, wantAttributes) {
				t.Errorf("count attributes = %v, want %v", got, wantAttributes)
			}
			histogram := metrics[invocationDurationMetric].Data.(metricdata.Histogram[float64])
			if len(histogram.DataPoints) != 1 || histogram.DataPoints[0].Count != 1 {
				t.Fatalf("duration points = %+v, want one observation", histogram.DataPoints)
			}
			if got := attributeMap(histogram.DataPoints[0].Attributes); !reflect.DeepEqual(got, wantAttributes) {
				t.Errorf("duration attributes = %v, want %v", got, wantAttributes)
			}
			if tc.name == "success includes handler duration" && histogram.DataPoints[0].Sum < 0.015 {
				t.Errorf("duration = %fs, does not include handler time", histogram.DataPoints[0].Sum)
			}
			assertMetricsPrivacy(t, rm)
		})
	}
}

func TestInvokeMetricsPanicPropagatesAndRecordsInternal(t *testing.T) {
	m, reader := newManualMetrics(t, testMetricsConfig())
	p := New(Info{Name: "inari-ext-argocd", Version: "1.2.3"}, WithMetrics(m))
	if err := p.RegisterAction(Action{
		Name: "argocd.sync",
		Handler: func(context.Context, *Request) (*Response, error) {
			panic("raw-panic-canary")
		},
	}); err != nil {
		t.Fatal(err)
	}
	func() {
		defer func() {
			if recovered := recover(); recovered != "raw-panic-canary" {
				t.Fatalf("recovered panic = %v, want original value", recovered)
			}
		}()
		_, _ = NewGRPCService(p).Invoke(context.Background(), metricInvokeRequest("argocd.sync"))
	}()
	metrics := metricsByName(collectMetrics(t, reader))
	count := metrics[invocationCountMetric].Data.(metricdata.Sum[int64])
	if len(count.DataPoints) != 1 {
		t.Fatalf("panic count points = %+v, want one", count.DataPoints)
	}
	attrs := attributeMap(count.DataPoints[0].Attributes)
	if attrs["result"] != "error" || attrs["code"] != "internal" {
		t.Errorf("panic outcome = %v, want error/internal", attrs)
	}
}

func TestInvokeMetricsConcurrent(t *testing.T) {
	m, reader := newManualMetrics(t, testMetricsConfig())
	p := New(Info{Name: "inari-ext-argocd", Version: "1.2.3"}, WithMetrics(m))
	if err := p.RegisterAction(Action{
		Name: "argocd.sync",
		Handler: func(_ context.Context, req *Request) (*Response, error) {
			return &Response{Result: req.Payload}, nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	svc := NewGRPCService(p)
	const invocations = 64
	var wg sync.WaitGroup
	errs := make(chan error, invocations)
	for i := 0; i < invocations; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			req := metricInvokeRequest("argocd.sync")
			req.AuthContext.PrincipalId = fmt.Sprintf("raw-user-%d", i)
			resp, err := svc.Invoke(context.Background(), req)
			if err != nil {
				errs <- err
				return
			}
			if resp.GetError() != nil {
				errs <- fmt.Errorf("invoke %d: %v", i, resp.GetError())
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	metrics := metricsByName(collectMetrics(t, reader))
	countMetric, ok := metrics[invocationCountMetric]
	if !ok {
		t.Fatalf("missing %s after concurrent invokes", invocationCountMetric)
	}
	count := countMetric.Data.(metricdata.Sum[int64])
	if len(count.DataPoints) != 1 || count.DataPoints[0].Value != invocations {
		t.Fatalf("concurrent count = %+v, want %d", count.DataPoints, invocations)
	}
	histogram := metrics[invocationDurationMetric].Data.(metricdata.Histogram[float64])
	if len(histogram.DataPoints) != 1 || histogram.DataPoints[0].Count != invocations {
		t.Fatalf("concurrent duration count = %+v, want %d", histogram.DataPoints, invocations)
	}
}

func assertMetricsPrivacy(t *testing.T, rm metricdata.ResourceMetrics) {
	t.Helper()
	canaries := []string{
		"raw-user", "raw-tenant", "raw-request", "raw-repository", "raw-token",
		"raw-url", "raw-error", "raw-extension", "https://", "argocd.delete",
	}
	for _, kv := range rm.Resource.Attributes() {
		for _, canary := range canaries {
			if strings.Contains(kv.Value.AsString(), canary) {
				t.Errorf("resource attribute %s leaked %q", kv.Key, canary)
			}
		}
	}
	for _, scope := range rm.ScopeMetrics {
		for _, metric := range scope.Metrics {
			var sets []map[string]string
			switch data := metric.Data.(type) {
			case metricdata.Sum[int64]:
				for _, dp := range data.DataPoints {
					sets = append(sets, attributeMap(dp.Attributes))
				}
			case metricdata.Histogram[float64]:
				for _, dp := range data.DataPoints {
					sets = append(sets, attributeMap(dp.Attributes))
				}
			}
			for _, attrs := range sets {
				if len(attrs) != 4 {
					t.Errorf("%s attributes = %v, want exactly four", metric.Name, attrs)
				}
				for name, value := range attrs {
					switch name {
					case "extension", "action", "result", "code":
					default:
						t.Errorf("%s has forbidden attribute %q", metric.Name, name)
					}
					for _, canary := range canaries {
						if strings.Contains(value, canary) {
							t.Errorf("%s attribute %s leaked %q", metric.Name, name, canary)
						}
					}
				}
			}
		}
	}
}
