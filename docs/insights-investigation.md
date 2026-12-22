---
doc_id: fusion-gateway/insights-investigation
product: fusion-gateway
class: core
entry: service
doc_type: guide
title: { zh: "Insights 调查与显式 SLO 达成", en: "Insights investigation and explicit SLO attainment" }
audience: engineer
status: stable
version: 0.1.0
updated: 2026-12-22
owner: "@dahai"
source_of_truth:
    - internal/insights/investigation.go
    - internal/insights/slo.go
---

# Insights investigation and explicit SLO attainment

All analytical views share one investigation: absolute UTC or offset-bearing bounds, display timezone, granularity, population, and supported filters. Each response carries freshness, population, samples, exclusions, coverage, and provenance. Drill-down URLs preserve the investigation; they never contain SLO targets.

## Investigation contract

The URL carries `from`, `to`, `timezone`, `granularity`, `population`, and supported filter values. Bounds must be RFC3339 instants with `Z` or an explicit offset; `from` is inclusive and `to` exclusive. The server normalizes them to UTC. Absolute windows cannot exceed 31 days. Compatibility periods are `24h`, `7d`, and `30d`; `timezone` defaults to UTC and `granularity` accepts `minute`, `hour`, or `day`.

Time bucketing uses the selected IANA timezone or fixed `±HH:MM` offset on the server, including daylight-saving transitions. Anomaly evidence uses the anomaly occurrence timestamp, not detection time, and truncates it to the selected bucket granularity. UTC evidence links always contain complete RFC3339 instants.

Populations are explicit:

- `all_requests`: every persisted request.
- `generation`: supported LLM generation endpoints.
- `streaming_generation`: generation requests with `is_stream=true`.
- `generation_with_ttft`: generation requests with a positive measured TTFT.

Explorer supports request, endpoint, routing, status, stream, success, duration, and captured-evidence filters. Analytical views preserve shared state but visibly identify filters unsupported by that view rather than silently applying them. Request evidence includes resolved backend/model, route reason and receipt, status/error, timing, token usage, replay links, and captured-payload availability. Missing route or timing fields remain missing.

## Freshness, coverage, and panel states

`meta.sources` identifies source health, last successful collection, and degradation messages. `meta.coverage` reports returned and total rows, truncation, earliest/latest samples, persistence watermark and process counters, collection-error intervals, and limitations. Process-lifetime persistence counters are not historical-window coverage.

`meta.metrics` gives each metric its unit, population, denominator, sample count, excluded count, and provenance: `measured`, `derived`, `estimated`, or `not_collected`. Zero rows, partial data, stale data, failed sources, and unsupported metrics are distinct panel states; none is presented as a healthy zero. Hardware capacity separately reports sample coverage and collection failures. Truncated or partial hardware samples are labeled rather than treated as full-window capacity.

Recorded `cost` is the value persisted with each request. Current-price estimates are calculated from current pricing and token counts and are labeled separately. Missing recorded costs are not replaced with estimates, and changing prices does not rewrite historical cost.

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
- `attainment_pct` is required in `[0,100]` and is the desired percentage of eligible requests meeting the target.
- Every enabled threshold must use the same explicit `streaming` setting. Omit thresholds that should be disabled; no default threshold is substituted.
- Startup and each successful reload replace the entire immutable SLO configuration. Removing all thresholds restores `not_configured`.
- The streaming setting selects the measured population; streaming and non-streaming requests are never mixed.

The request body contains only the resolved investigation window, filters, and aggregation version. Thresholds remain server-side. The endpoint requires admin authorization; non-POST methods are rejected.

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

`queue_wait` remains `not_collected`: queue timing is not persisted. Missing upstream phase timings also remain `not_collected`; they are never inferred from total duration. The view reports observational attainment, not an uptime guarantee, service-health verdict, or automated breach alert.

## Confirmed replay

`POST /admin/api/insights/logs/{id}/replay` requires `confirm_live:true`. Replay has side effects: it sends the stored request through the configured gateway to a real backend and creates a new persisted request. Only captured `/v1/chat/completions`, `/v1/completions`, and `/v1/embeddings` JSON-object bodies are replayable. The captured body is capped at 4 MiB; execution defaults to a 300 second bound, and smaller client timeouts are accepted down to 1000 ms.

Replay forces `stream=false`, removes credential-shaped request fields, and generates a fresh random `replay-<32 hex>` request ID. `X-Request-ID`, original-request, and replay headers correlate the new row with its source. The upstream response must echo the new request ID or the outcome is `correlation_failed`. Responses report transformations, effective timeout, outcome, and correlation IDs. Browser disconnect means upstream completion is uncertain, not cancelled. Explorer exposes original/replay links in both directions.

## Versioned NDJSON export

`POST /admin/api/insights/export` accepts an `investigation`, optional `limit`, and streams `application/x-ndjson`. Its version is `fusion.gateway.investigation-export.v1`. The first record is `metadata`, followed by `row` records and exactly one `terminal` record on a completed or handled stream failure. The terminal record reports `complete` or `failed` and `rows_written`; consumers must reject incomplete files.

Metadata includes generated time, gateway version/commit, normalized investigation and aggregation version, explicit SLO configuration, sources, coverage, metric definitions, recorded-cost coverage, current-price-estimate coverage, comparison mode, and comparability limits. Export excludes request payloads and credentials. Rows use deterministic `ORDER BY ts ASC, id ASC`. Preflight coverage reports exact matching count and earliest/latest timestamps before streaming. The default limit is 10,000 and maximum 100,000. If capped, export emits the oldest matching rows and records `truncated:true` plus `row_cap_oldest_matching_rows`.

The legacy `GET /admin/api/insights/export` compatibility endpoint retains `window_hours` with its existing 720-hour (30-day) cap. New absolute investigations have a separate 31-day cap.

## Reproducible verification

Standard integration tests require a disposable PostgreSQL server; they never use production `FUSION_GW_PG_DSN`:

```bash
scripts/test-postgres-isolated.sh go test ./internal/insights ./internal/admin ./internal/persist/pg -count=1
cd web/admin && npm ci && npm test -- --run && npm run build
cd ../.. && go test ./internal/admin/ui -run 'Test(InvestigationEmbeddedAssets|Handler)' -count=1
scripts/test-insights-e2e.sh
```

The E2E harness builds a test gateway, starts loopback-only PostgreSQL and a fake upstream, uses unique temporary credentials and configuration, runs Playwright with one worker using the preinstalled host Chromium cache, and removes owned temporary resources. It performs no external inference. Logs and failure traces remain under `.superpowers/sdd/2026-12-21-trustworthy-analytics/e2e/` and `tests/e2e/test-results/`.

Opt-in representative-scale plans use 10,000 synthetic request rows and real Search, Compare, Latency, SLO, and Export methods:

```bash
scripts/test-postgres-isolated.sh sh -c 'FUSION_GW_INSIGHTS_PERF=1 go test ./internal/insights -run "^TestInvestigationQueryPlans$" -count=1 -v -json > .superpowers/sdd/2026-12-21-trustworthy-analytics/query-plans.jsonl'
```

Measured environment: macOS arm64, Go 1.26.12, PostgreSQL 15.18, 10,000 synthetic rows over 2026-12-21 UTC, `ANALYZE fg_request_logs`, `EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON)`. The isolated run captured 12 plans across five passing groups: Search 2 (maximum execution 37.913 ms), Compare 5 (40.733 ms), Latency 2 (10.184 ms), SLO 1 (2.424 ms), and Export 2 (15.822 ms). Complete Go JSON events and plans are retained in `.superpowers/sdd/2026-12-21-trustworthy-analytics/query-plans.jsonl`. These are one-run reproducibility measurements, not production latency targets or representative-retention proof; no index change is inferred from them.

See `README.md` for the admin API index and `config.example.yaml` for the complete gateway configuration reference.
