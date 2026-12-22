# Insights investigation and explicit SLO attainment

All analytical views share one investigation: absolute UTC or offset-bearing bounds, timezone, granularity, population, and supported filters. Each response carries freshness, population, samples, exclusions, coverage, and provenance. Drill-down URLs preserve the investigation; they never contain SLO targets.

## SLO configuration

SLO attainment is off by default. `POST /admin/api/insights/slo` remains available to strict admins and returns `not_configured` until at least one threshold is explicitly configured. It does not infer a target from observed latency, return 0% or 100% for an unconfigured SLO, or emit an alert.

The example below is illustrative only; no threshold is enabled by default:

```yaml
insights:
    slo:
        ttft:
            target_ms: 500
            attainment_pct: 95
            streaming: true
        tpot:
            target_ms: 20
            attainment_pct: 95
            streaming: true
        end_to_end:
            target_ms: 2000
            attainment_pct: 95
            streaming: true
```

- `target_ms` must be positive and finite.
- `attainment_pct` is required in `[0,100]`.
- Every enabled threshold must use the same explicit `streaming` setting. Omit thresholds that should be disabled; no default threshold is substituted.
- Startup and each successful reload replace the entire immutable SLO configuration. Removing all thresholds restores `not_configured`.
- The streaming setting selects the measured population; streaming and non-streaming requests are never mixed.

## Request evidence

The request body contains only the resolved investigation window, filters, and aggregation version. Thresholds remain server-side. The endpoint requires admin authorization; non-POST methods are rejected.

Example request:

```json
{
    "window": {
        "from": "2026-12-21T00:00:00Z",
        "to": "2026-12-21T01:00:00Z",
        "timezone": "UTC",
        "granularity": "hour"
    },
    "filters": {
        "model": "qwen"
    },
    "aggregation_version": "v1"
}
```

Joint attainment counts requests for which every enabled latency measurement exists and meets its target on the same request. It is not a product of separate per-metric percentages. Missing measurements are excluded, not treated as zero. Per-metric sample counts remain independent, so their denominators can differ from joint eligibility. A configured population with no joint-eligible requests returns `no_eligible_samples` and null attainment.

`queue_wait` remains `not_collected`: queue timing is not persisted. Responses retain this limitation instead of presenting an invented measurement. The view reports observational attainment, not an uptime guarantee, service-health verdict, or automated breach alert.

See `README.md` for the admin API index and `config.example.yaml` for the complete gateway configuration reference.
