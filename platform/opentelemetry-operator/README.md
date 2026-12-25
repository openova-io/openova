# bp-opentelemetry-operator

**Status**: Phase-0 scaffold (#1095 slice H5). Activated by EPIC-5 (#1100).
**Updated**: 2026-05-08

The OpenTelemetry Operator. Provides the `Instrumentation` and
`OpenTelemetryCollector` CRDs, their admission webhooks and the controller
that reconciles collectors.

**No Pod is instrumented by annotation.** The operator's mutating webhook for
Pods (`mpod.kb.io`) is not rendered: it returns each Pod as its own, older Pod
type knows it, so every new Pod of the cluster lost the fields that type does
not have, for example the projected volume source `podCertificate`. An
annotation `instrumentation.opentelemetry.io/inject-*` or
`sidecar.opentelemetry.io/inject` therefore has no effect. A program sends its
telemetry with its own SDK to the collector of `bp-opentelemetry`.
`chart/tests/no-pod-webhook.sh` fails when such a webhook is rendered again.

This Blueprint is **separate from** `bp-opentelemetry`. The latter is the
collector (DaemonSet/Deployment scraping + forwarding to Tempo/Loki/Mimir);
this one is the operator and its CRDs. Two distinct upgrade cycles.

## What it ships

| Template | Effect |
|---|---|
| Upstream `opentelemetry-operator` Helm subchart | The operator Pod, its webhook Service and the CRDs. |
| `admission-webhooks.yaml` | The webhooks for `Instrumentation` and `OpenTelemetryCollector` and their certificate; none for Pods. |
| `instrumentation-default.yaml` | A default `Instrumentation` CR named `default` in the namespace of the collector. |

## Activation contract

```yaml
# values.yaml override (or per-Sovereign overlay)
enabled: true
defaultInstrumentation:
  enabled: true
  # Where the auto-injected SDK ships traces/logs/metrics. The collector
  # Service is created by bp-opentelemetry; this references it.
  exporter:
    endpoint: http://opentelemetry-collector.monitoring.svc:4317
  java: { enabled: true, image: "ghcr.io/open-telemetry/opentelemetry-operator/autoinstrumentation-java:latest" }
  nodejs: { enabled: true }
  python: { enabled: true }
  dotnet: { enabled: false }
```

When `enabled: false`, no resources render.

## Order

1. The Instrumentation CR ties traces to a collector endpoint —
   `bp-opentelemetry` (collector) must be reconciled FIRST and reachable
   on the configured Service URL.
2. EPIC-5 (#1100) sequences both: collector first, exporters wired
   (Tempo/Loki/Mimir), then operator + Instrumentation CR.

## References

- docs/ARCHITECTURE.md §3.9 row 5 + §8.4 (EPIC-5)
- platform/opentelemetry/blueprint.yaml — the collector (bp-opentelemetry ships no README; see its blueprint.yaml + chart/)
- Upstream: https://github.com/open-telemetry/opentelemetry-operator
