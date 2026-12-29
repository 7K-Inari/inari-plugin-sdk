# Backend extension invocation metrics

The SDK can record a small, bounded RED (rate, errors, duration) view of backend extension invocations. Telemetry is **disabled by default**, belongs to one `Plugin`, and never requires a collector or monitoring backend.

## Instruments

The SDK creates exactly these two custom instruments:

| OTel name | Prometheus name | Type and unit | Explicit buckets |
| --- | --- | --- | --- |
| `inari.extension.invocation.duration` | `inari_extension_invocation_duration_seconds` | Float64 histogram, seconds (`s`) | `0.05, 0.1, 0.25, 0.5, 1, 2, 5, 10, 30, 60` (`command_ack_seconds_v1`) |
| `inari.extension.invocations` | `inari_extension_invocations_total` | Monotonic Int64 counter, unit `1` | None |

Every observation has exactly four data-point attributes:

- `extension`: `inari-ext-argocd` or `other`.
- `action`: `argocd.sync`, `argocd.refresh`, `argocd.rollback`, `argocd.resource-action`, or `other`.
- `result`: `success` or `error`.
- `code`: `success`, `invalid_argument`, `unauthenticated`, `permission_denied`, `not_found`, `failed_precondition`, `internal`, or `unavailable`.

Success is only `result=success,code=success`. An error uses `result=error` and one of the seven error codes. Unknown extensions and actions collapse to `other`. Unknown, unspecified, or malformed codes collapse to `internal`; there is intentionally no `code=other` value.

## Observation boundary

`grpcService.Invoke` records both instruments once, after the terminal response is known. Duration covers SDK authentication validation, action resolution, downstream authentication enforcement, the declared handler, and response classification. It excludes transport time before entry and after return.

The same path serves go-plugin RPC, in-process testkit calls, ConnectRPC adapters, and HTTP action adapters that call `NewGRPCService`. Adapters must not add a second invocation recorder. `GetInfo`, `GetCapabilities`, `HealthCheck`, downstream gateways, ArgoCD, and third-party dependencies are not instrumented.

Existing response bodies, error messages, error details, status mapping, and handler behavior do not change.

## Enabling telemetry

A plain `pluginsdk.New` has no metrics provider, listener, exporter, goroutine, or global OTel side effect. Attach an extension-owned `Metrics` instance explicitly:

```go
metrics, telemetryErr := pluginsdk.NewMetrics(pluginsdk.MetricsConfig{
    ServiceName:           "inari-ext-argocd",
    ServiceVersion:        "1.2.3",
    ServiceInstanceID:     "extension-pod-1",
    DeploymentEnvironment: "production",
    PrometheusAddr:        "127.0.0.1:9095", // optional; no SDK default port
    OTLPEndpoint:          "https://otlp.example.internal", // optional
})
if telemetryErr != nil {
    // The returned object is still safe to use. A partial failure disables only
    // the affected telemetry path; it must not disable application actions.
    log.Printf("optional extension telemetry degraded: %v", telemetryErr)
}

p := pluginsdk.New(info, pluginsdk.WithMetrics(metrics))
```

Do not discard the returned `Metrics` when `telemetryErr` is non-nil: for example, Prometheus may still be available after an OTLP configuration failure. `WithMetrics(nil)` is also a no-op.

The SDK does not call `otel.SetMeterProvider`. Separate plugins and tests therefore do not share provider or registry state.

### Resource identity

Only these resource attributes are used:

- `service.name`: explicit build/deployment identity; `inari-ext-argocd` for the reference producer.
- `service.version`: explicit build version, defaulting to `dev` when empty.
- `service.instance.id`: one deployment instance, defaulting to the hostname and then `unknown`.
- `deployment.environment.name`: `ci`, `e2e`, `development`, `staging`, or `production`; empty defaults to `development`.

An explicitly invalid environment returns a diagnostic and disables only telemetry. Arbitrary `OTEL_RESOURCE_ATTRIBUTES` are not exported: both Prometheus and OTLP enforce the four-attribute resource allowlist even though the upstream OTel SDK merges process environment resources internally. Future extension producers need catalog registration even though their invocation `extension` attribute safely becomes `other`.

### Prometheus

`PrometheusAddr` is empty by default. When set, the SDK binds exactly that address and starts an extension-owned HTTP listener serving only `GET /metrics`. The listener has an isolated registry, the two custom metric families, explicit histogram buckets, and no Go/process/runtime collectors. It is never mounted on an extension's application or ConnectRPC mux.

There is no default/global port. The deployer must choose the address and provide the network boundary; loopback or a private service network is appropriate. Do not register this listener as the public extension endpoint or expose it through a public route.

`PrometheusAddr()` returns the bound address, including the selected port when configured with `127.0.0.1:0` for tests.

### OTLP/HTTP

`OTLPEndpoint` is empty by default. When set, the SDK creates a periodic OTLP/HTTP metrics reader. A URL with no path (or `/`) exports to `/v1/metrics`; an explicit non-root path is preserved. Only `http` and `https` URLs with a host are accepted. `OTLPExportInterval` defaults to one minute.

Export is asynchronous with respect to `Invoke`. Invalid configuration, connection refusal, HTTP failures, and slow receivers degrade only telemetry. Prometheus continues independently when configured. Application handlers never wait for an export.

The SDK does not discover or provision a collector and does not automatically inherit the server's metrics listener or OTLP endpoint.

### Shutdown

`Metrics.Shutdown(ctx)` stops the private listener and flushes/closes metric readers. It is idempotent; concurrent callers share one shutdown while each honors its own deadline. `Plugin.Serve` shuts attached metrics down on cancellation or return with a five-second bound. Dial-mode servers must call `Shutdown` from their own bounded lifecycle:

```go
defer func() {
    ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
    defer cancel()
    _ = metrics.Shutdown(ctx)
}()
```

## Privacy

The recorder accepts no arbitrary attributes and never reads request data into labels. Exemplars are explicitly disabled, overriding `OTEL_METRICS_EXEMPLAR_FILTER`, so sampled trace/span IDs cannot become request-scoped metric labels. Do not add auth context or claims, user/principal/subject IDs, organization/tenant/team IDs or slugs, cluster/agent IDs, request/command/resource IDs, payloads or outputs, tokens/secrets/credentials, repository/application/resource names or namespaces, Lua actions/parameters, remote-entry or raw URLs/paths/queries, error messages/details, or unbounded Kubernetes names.

Resource instance identity is deployment metadata, not tenant identity. It must never be populated from an invocation payload or auth context.

## Cardinality

The canonical catalog records a **planning estimate**, not a hard cap:

- 16 expected label sets.
- 208 duration series (13 Prometheus series per label set: ten finite buckets, `+Inf`, sum, and count).
- 16 invocation counter series.
- 224 total custom series per producer.

The conservative allowlist bound, restricted to valid result/code pairs, is:

- SDK: `2 extension × 5 action × 8 outcomes = 80` label sets, or at most **1,120 custom series**.
- Fixed ArgoCD identity: `1 extension × 5 action × 8 outcomes = 40` label sets, or at most **560 custom series**.

Actual reachable combinations can be lower. Dogfood tests should report observed label sets and series rather than presenting the planning estimate as measured usage. No runtime metric families are included in these custom-series bounds.

## ArgoCD reference configuration

The reference binaries use extension-specific environment variables so a host's own telemetry settings cannot accidentally enable extension export:

| Variable | Default | Meaning |
| --- | --- | --- |
| `INARI_EXTENSION_METRICS_ADDR` | Empty (disabled) | Separate private Prometheus listen address. |
| `INARI_EXTENSION_METRICS_OTLP_ENDPOINT` | Empty (disabled) | Explicit OTLP/HTTP endpoint. |
| `INARI_EXTENSION_INSTANCE_ID` | Hostname fallback | Deployment-instance resource identity. |
| `INARI_DEPLOYMENT_ENVIRONMENT` | `development` | Canonical deployment environment. |

`INARI_HTTP_ADDR` remains the dial-mode application listener (default `:8080`). It never gains `/metrics`; set `INARI_EXTENSION_METRICS_ADDR` separately to scrape extension RED evidence. `INARI_METRICS_ADDR` and server OTLP endpoint variables are intentionally ignored by the reference entrypoints.

These measurements provide service-level RED evidence only. They do not deploy a monitoring stack, evaluate SLOs, or establish production readiness.
