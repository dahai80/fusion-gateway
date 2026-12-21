---
doc_id: fusion-gateway/guide
product: fusion-gateway
class: core
entry: service
doc_type: guide
title: { zh: "可信 Gateway 数据分析设计", en: "Trustworthy Gateway Analytics Design" }
audience: engineer
status: approved
version: 0.1.0
updated: 2026-12-21
owner: "@dahai"
source_of_truth:
    - docs/superpowers/specs/2026-12-21-trustworthy-analytics-design.md
---

# Trustworthy Gateway Analytics Design

Date: 2026-12-21
Status: Approved by the product owner on 2026-12-21. Approach 2 is selected. Implementation, merge, and deployment require separate approval.

## Intent

Fusion Gateway already has persistent Insights pages, PostgreSQL request evidence, Grafana dashboards, alerts, runbooks, and request replay. The principal gap is not page count. It is whether an operator can trust a number and follow it to the exact requests, route decisions, infrastructure evidence, and verified outcome that explain it.

This design improves the current product without introducing another analytics platform. It makes existing analytics correct, explicit about evidence quality, and connected into one investigation workflow.

## Goals

- Correct confirmed filter, comparison, time, and aggregation defects.
- Make stale, partial, failed, truncated, and unavailable data distinguishable from current zero values.
- Establish one request population and one pricing meaning per view.
- Connect overview, latency, anomalies, comparisons, capacity, and optimization findings to a reproducible Explorer cohort.
- Expose persisted routing evidence before adding new telemetry.
- Measure SLO attainment with explicit thresholds, denominators, sample sizes, and workload context.
- Make live replay visibly consequential and correlate it with the original request.
- Keep observational comparisons distinct from controlled experiments.

## Non-goals

- Full optimization Apply transactionality, reconciliation, rollback, or configuration-revision tracking; these require a separate design and plan.
- Replacing PostgreSQL with ClickHouse or adopting Langfuse, LiteLLM, or Portkey.
- Reimplementing Grafana, Prometheus alerts, fusion-web-shell dashboards, or the inference engine.
- Adding a general tracing system when existing request-log fields answer the question.
- Inferring queue, prefill, decode, or upstream phase timings that were not collected.
- Claiming causal performance improvements from ordinary production traffic.
- Automatically applying optimization recommendations or deploying dashboard changes.

## Anti-goals

- A page that looks healthy because a failed request was converted to an empty series or old state.
- A fairness, rescue, savings, or optimization claim that the underlying query cannot prove.
- Silent historical cost changes after a pricing configuration reload.
- A one-click live production replay presented as a dry run or exact reproduction.
- High-cardinality labels such as request ID, trace ID, prompt hash, or session ID in Prometheus metrics.
- More dashboard cards without a supported diagnostic action.

## Confirmed Baseline

Static code inspection on 2026-12-21 established:

- Dashboard and Capacity use all-or-nothing request groups; common failures can preserve old data. Most Insights UI recognizes only HTTP 503 as unavailable.
- Explorer false-valued success and stream filters become sentinel zero and do not filter.
- Compare applies overlap buckets only when the bucket list is nonempty. No overlap therefore becomes an unrestricted comparison still labeled as overlapped.
- Explorer applies `COALESCE(cost,0)` in both filtered and unfiltered search, making missing stored cost indistinguishable from true zero. Stored cost, read-time repricing, and report cost have different semantics.
- Existing Search unit coverage checks JSON decoding only. The live-SQL Compare smoke test calls only `overlap=false` and constructs no overlap fixtures, so it cannot catch the false-filter or empty-overlap defects.
- Request populations differ across Overview, Latency, Timeline, Compare, anomaly detection, and optimization.
- Capacity mixes UTC dates with browser-local hours. SQL bucket and error timestamps do not consistently preserve an offset.
- Latency can place minute-granularity anomaly markers using a one-hour interval.
- Persisted request rows contain trace/correlation identifiers, route receipt, fallback-used, final model, roles, and workload metadata, but Explorer search does not expose most of them.
- Current replay creates a new production request, forces non-stream behavior, infers the endpoint from body shape, and does not return the new request ID.
- Hardware sample limits, persistence gaps, collection errors, detector health, and report partial failures are not represented as a common completeness contract.

These are code facts, not measurements of production incident frequency. Deployment-dependent timezone shifts, persistence drops, detector false-positive rates, and upstream telemetry availability require runtime evidence.

## Approaches

### 1. Frontend reliability repair only

Fix stale-state handling, visible errors, timezone calculations, and obvious rendering defects.

Tradeoff: smallest change, but false filters, empty-overlap comparison, inconsistent populations, pricing semantics, and fragmented diagnosis remain.

### 2. Trustworthy analytics foundation plus unified investigation — recommended

Retain the embedded React admin application, Go Insights APIs, and PostgreSQL. Correct semantics and safety first, then connect existing evidence into one workflow. Add upstream timing only when supported.

Tradeoff: broader than a cosmetic repair and requires coordinated API/UI changes, but avoids unnecessary infrastructure and directly addresses operator outcomes.

### 3. External analytical platform

Introduce a dedicated analytical store and dashboard/tracing product.

Tradeoff: potentially stronger high-cardinality and large-scale analytics, but migration, retention, security, operations, and duplicated product ownership arrive before the current semantic defects are proven to be storage limits. Deferred until measured PostgreSQL limits justify it.

## Decision Record

Product-owner decision:

- SLO attainment is calculated only after an operator explicitly configures thresholds. There are no implicit or research-derived default TTFT, TPOT, or end-to-end thresholds.

Assistant design calls, subject to product-owner approval:

- Preserve the current `generation` endpoint membership rather than introducing a second, incompatible LLM scope.
- Keep Compare on the observed positive-TTFT subset, while making its population, exclusions, and sample sizes explicit.
- Move full optimization Apply transaction/reconciliation hardening to a separate implementation plan.
- Treat legacy rows without recorded settlement cost as `unknown`; do not backfill them or include them in historical recorded-cost totals.

## Recommended Workflow

```text
SLO breach / anomaly / cost change / capacity concern
        |
        v
Shared fixed time window and explicit request population
        |
        v
Freshness + sample count + collection coverage
        |
        v
Filtered request cohort in Explorer
        |
        v
Request identity -> route receipt -> fallback -> final model
        |
        v
Same-window breaker / hardware / available upstream phase evidence
        |
        v
Metadata export, controlled experiment, or explicitly confirmed live replay
```

A chart without enough evidence must say so. It must not silently reduce filters, expand the time window, or switch populations.

## Shared Investigation Contract

All linked analytical views use:

- Absolute RFC3339 `from` and `to` values resolved once when the investigation starts. Relative presets resolve to these values and do not move during pagination or drill-down.
- Explicit display timezone. Stored and exchanged timestamps remain offset-aware; bucket calculations use the same timezone contract.
- Project, backend, backend type, model, endpoint, stream mode, success state, and scenario filters where supported.
- A named request population rather than an implicit per-endpoint scope.
- A granularity selected by the server and returned with every series.
- A stable URL containing the complete shareable investigation state. Secrets, request payloads, and provider responses never enter the URL.
- A cancellation or stale-response guard so an older response cannot overwrite a newer investigation.

Initial named populations:

| Population | Included rows |
|---|---|
| `all_requests` | Every persisted request-log row, including probes where present. |
| `generation` | Exactly `/v1/chat/completions`, `/v1/completions`, `/v1/embeddings`, `/v1/messages`, `/v1/rerank`, `/v1/images/*`, and `/v1/audio/*`. This preserves the existing shared `llmEndpointFilter` scope. |
| `streaming_generation` | Generation rows with `is_stream=true`. |
| `generation_with_ttft` | Generation rows with positive TTFT, labeled as an instrumented subset. |

`generation_with_ttft` must not silently become a streaming-only population. Non-stream TTFT is labeled as response latency where instrumentation makes those values equivalent.

Initial view defaults are explicit:

| View | Default population |
|---|---|
| Dashboard aggregate views | `generation`; the existing `scope=all` switch selects `all_requests`. |
| Explorer | `all_requests`; every narrowing filter is visible. |
| Latency general request/error panels | `generation`. |
| Streaming TTFT panels | `streaming_generation`, with an additional positive-TTFT observation requirement where percentiles need a value. |
| Compare | `generation_with_ttft`; this is an observed subset, not all generation traffic. |
| Timeline | `all_requests` only when explicitly named as audit volume; generation analytics use `generation`. |
| Anomalies and optimization | The exact population required by each rule, included in its evidence metadata rather than inherited implicitly. |

No migration or drill-down silently changes these defaults. A view that intentionally uses a narrower population displays the excluded-row count relative to its parent population when that count is queryable.

## Freshness, Errors, and Coverage

Each panel owns its request state. A sibling failure cannot discard successful panels or replace valid data with empty data.

Every panel exposes:

- `loading`: no prior usable result.
- `refreshing`: prior result remains visible while a replacement loads.
- `current`: result matches the displayed investigation state.
- `stale`: prior result remains visible with its original window and last-success time.
- `failed`: no usable result; show an error and retry, never normal zero/no-data content.
- `partial`: some sources failed; identify the missing sources.

API responses carry `generated_at`, resolved window, population, and per-source status where multiple stores contribute. Query timeouts use an appropriate gateway timeout response, not a generic validation error. The UI distinguishes unavailable persistence, failed queries, denied access, and no matching rows.

Coverage metadata includes, where applicable:

- Returned row count and whether a result limit truncated the series.
- Earliest and latest returned sample timestamps.
- Persistence drop counters and latest persisted watermark when available.
- Hardware collection-error intervals.
- Detector/report last-success state and incomplete sections.

A capped query must prefer a representative complete window or explicitly reject an impossible window; returning only the oldest portion as though complete is forbidden.

## Metric Semantics

Each analytical response declares its population, filters, denominator, units, and aggregation version. Percentile views include supporting sample counts. Empty, zero, and not-collected values have distinct representations.

### Latency and SLO attainment

- TTFT, TPOT, end-to-end duration, and throughput remain separate metrics.
- SLO configuration names TTFT and, where applicable, TPOT or end-to-end thresholds.
- Attainment reports numerator, denominator, excluded/uninstrumented count, and sample count.
- Joint attainment means one request satisfies every enabled threshold; it is not the product of separate attainment percentages.
- Streaming and non-stream populations are not mixed without an explicit label.
- Partial buckets are identified and excluded from baseline comparisons that require completed buckets.

No universal numeric SLO is adopted from research papers. No default attainment threshold is enabled. Until an operator explicitly configures at least one threshold, the UI reports SLO attainment as `not_configured`, never as 0%, 100%, healthy, or breached. Configured thresholds are explicit in links and exports; joint attainment is calculated only across the enabled thresholds.

### Queue and phase timing

Queue wait, admission delay, prefill, decode, and upstream inference time appear only if a trustworthy timestamp or upstream measurement exists.

Values use `measured`, `derived`, `estimated`, or `not_collected` provenance. Absence is never rendered as zero. Persistent analytical records may carry request-level fields; Prometheus labels remain bounded.

### Cost

Two meanings are separated:

- **Recorded cost**: cost captured for the request at settlement, used for historical accounting and reports.
- **Current-price estimate**: tokens multiplied by a named current pricing snapshot, used only as an explicitly labeled estimate.

A panel must not add these meanings together. Historical recorded cost does not change on pricing reload. Estimated values identify pricing version/snapshot and unmatched-model fallback behavior. Cached-token savings are not counted again when provider pricing already discounts those tokens.

A legacy row without recorded settlement cost has cost state `unknown`, not zero. Historical recorded-cost totals exclude unknown-cost rows and display their count and request denominator alongside coverage. No historical cost backfill or migration is part of this design. Current-price estimates remain separately labeled and must not be presented as recovered recorded cost.

### Routing outcomes

- `route_decision` means the selected candidate and its receipt.
- `diversion_event` means a breaker/overflow/cooldown event occurred.
- `fallback_used` reflects the persisted request outcome.
- `rescued` requires a linked request with a qualifying fallback/diversion and a successful final response.

Breaker trips plus overflow events cannot be labeled as rescued requests.

### Comparison

Compare remains observational unless backed by controlled replay or an experiment:

- Empty overlap returns zero comparison buckets, never unrestricted aggregates.
- Breaker evidence follows the same filters and window as the compared rows.
- Show group sample sizes, workload ranges, shared-bucket coverage, and excluded counts.
- Prompt/output/token distributions and concurrency differences are visible as comparability limitations.
- Descriptive deltas are not labeled as provider-caused improvements.

## Explorer and Route Evidence

Explorer gains tri-state success and stream filters, exact request/trace/session/correlation lookup, backend type, route reason, fallback-used, final model, role, scenario, and supported workload filters. Cost responses preserve null/unknown state instead of coercing missing values to zero; row-level cost provenance distinguishes recorded settlement from any separately requested estimate.

Rows expose copyable request identity, route reason, final backend/model, and error summary. The request detail view shows:

- Original request ID, trace ID, correlation ID, and session ID when present.
- Requested, mapped, and final model.
- Final backend and backend type.
- Route reason and persisted route receipt, including rejected candidates and decision latency where present.
- Fallback-used and any existing attempt/escalation metadata.
- Token/workload metadata, timing, cost meaning, and persistence coverage.
- Payload/chunk retrieval status distinct from absent or unauthorized content.

The design does not require full per-attempt chronology where none is persisted. If investigation shows that chronology is necessary, a separate additive instrumentation plan must define attempt ID, ordering, outcome, timing, and privacy boundaries before collection.

All cross-panel drill-downs preserve the exact source window and supported filters. Unsupported finding filters are shown as limitations rather than silently dropped.

## Anomalies and Optimization

Anomaly occurrence time is distinct from detection time. Links preserve occurrence window and available model/backend/project filters. Overlay markers use the response's actual bucket duration and anomaly occurrence time.

Detectors compare completed buckets with completed baselines unless a specifically designed partial-bucket method is used. Worker health and incomplete evidence are visible. Detector failure never becomes a no-anomaly claim.

Optimization findings expose their query assumptions, evidence window, sample counts, exclusions, and reproducible Explorer link. Rules described as recurring must require recurrence across independent periods. Hot-set and migration recommendations require their stated minimum samples and comparable alternatives.

Apply remains a separate privileged operational workflow, not an analytical side effect. Full Apply transactionality, uncertain-state reconciliation, rollback, and resulting-configuration revision tracking are outside this analytics plan and require a dedicated design and implementation plan.

This plan limits itself to evidence and navigation: display the exact finding evidence, preserve its reproducible Explorer link, and label the existing Apply action as a live privileged configuration change without strengthening its safety claims. Later evaluation compares before/after evidence without claiming causality unless controlled. Automatic rollback and automatic optimization are also outside this design.

## Replay Safety and Correlation

Replay remains a live production action. It is never described as a dry run.

Before submission, the UI displays:

- Original request ID and stored endpoint.
- Actual replay endpoint and forced transformations, including `stream=false`.
- Warning that a new routed request, provider traffic, possible charges, tools, and new logs may occur.
- Current 4 MiB request cap and effective timeout.

The user must explicitly confirm each live replay. The request uses the original stored endpoint when supported; unsupported endpoint/protocol transformations are rejected rather than silently redirected to chat completions. Existing credential-shaped field stripping and payload limits remain.

Replay returns a replay ID, original request ID, new request ID when available, actual endpoint, status, started/finished times, and outcome. Original and new Explorer records link in both directions. Timeout and response-header semantics use one coherent deadline; a client timeout does not falsely imply that generation stopped.

Exact streaming/timing reproduction is not promised by the current non-stream replay. Controlled performance comparison requires a separate experiment design with matched workload, route pinning, warm-up, repetitions, and safety limits.

## Performance and Security Constraints

- Keep the dedicated Insights read pool and 10-second PostgreSQL statement timeout initially.
- Bound each page's concurrent queries, cancel obsolete read-only requests, and share identical in-flight queries where practical.
- Preserve maximum window and row limits; expose truncation rather than bypassing it.
- Add targeted indexes only after query plans demonstrate need.
- Do not place raw payloads, provider responses, credentials, prompt text, or secret-bearing route metadata in URLs or analytical event labels.
- Route receipts shown in admin UI must remain metadata-only and obey existing admin authorization and payload-access controls.
- Replay remains privileged and audited; no credential value appears in replay response, audit event, logs, or export.
- Metadata export is streaming, bounded, redacted under existing policy, and records query semantics and coverage.

## Reproducible Evidence Export

An investigation export contains:

- Schema/export version and generation time.
- Resolved window, timezone, granularity, filters, population, and SLO thresholds.
- Metric definitions, aggregation version, pricing meaning/version, and provenance.
- Sample counts, exclusions, source status, truncation, persistence, and collection coverage.
- Request identifiers and selected routing evidence permitted by authorization.
- Observational-versus-controlled designation and known comparability limits.

Payloads and provider response bodies are excluded by default. Export must be sufficient to rerun the same metadata query, not merely preserve a screenshot.

## External Evidence Applied

- Langfuse's current dashboard implementation documents widget-scoped state, independent loading, URL time/filter state, shared query caching, a concurrency budget, cancellation, terminal slot release, a 60-second no-byte watchdog, and bounded backend execution. These inform panel isolation and query budgets, not product adoption.
- OpenTelemetry GenAI server-inference conventions are Development status and define request duration, TTFT, and time-per-output-token conventions. They do not establish that Gateway exports those metrics.
- vLLM documents end-to-end, queue, inference, prefill, decode, TTFT, inter-token, and TPOT metric families and warns that histogram buckets multiply series. Phase visibility must follow actual instrumentation and bounded cardinality.
- arXiv:2612.28002 (2026-12-17) found a workload-specific case where minimum energy/token occurred under overload while SLOs were missed. It motivates SLO-qualified efficiency, not a universal energy threshold.
- arXiv:2612.16457 (2026-12-10), arXiv:2612.10091 (2026-12-06), and arXiv:2611.25091 (2026-11-18) use joint SLO attainment or goodput in their evaluated serving settings. Their numeric results are not Gateway targets.

Sources:

- https://github.com/open-telemetry/semantic-conventions-genai/blob/main/docs/gen-ai/server-inference.md
- https://github.com/vllm-project/vllm/blob/main/docs/usage/metrics.md
- https://github.com/langfuse/langfuse/blob/main/web/src/features/dashboard/README.md
- https://github.com/langfuse/langfuse
- https://github.com/BerriAI/litellm
- https://github.com/Portkey-AI/gateway
- https://arxiv.org/abs/2612.28002
- https://arxiv.org/abs/2612.16457
- https://arxiv.org/abs/2612.10091
- https://arxiv.org/abs/2611.25091

## Acceptance Criteria

1. False success/stream filters return only the requested value; all tri-state combinations have API tests backed by controlled PostgreSQL fixtures that run in the standard isolated integration-test job, not only an opt-in production-DSN smoke test.
2. Empty Compare overlap returns no comparison buckets and no unrestricted rows, including the case where overlap buckets are nonempty for one group and empty across all groups; controlled fixtures cover both cases in the standard isolated integration-test job.
3. Every panel distinguishes loading, refreshing, stale, failed, partial, empty, and current states; query failure cannot silently display zero.
4. Drill-down reproduces the source window, population, and supported filters in Explorer.
5. Recorded and current-price-estimated costs are never unlabeled or summed together; unknown-cost legacy rows are counted and excluded from recorded totals without backfill.
6. Every percentile and SLO view includes population, sample count, and exclusions; unconfigured SLO attainment reports `not_configured`.
7. Unsupported queue/phase values display `not_collected`, not zero.
8. Route receipt, fallback, final model, and request/trace identity are visible where persisted and authorized.
9. Live replay requires confirmation, reports transformations and side effects, and links original/new request IDs.
10. Timezone, minute-bucket anomaly placement, capped hardware samples, and partial report failures have regression tests.
11. Export can reproduce the investigation metadata and records completeness limits.
12. Existing Insights, admin authorization, persistence, replay, and full Go/UI test suites pass; no production deployment is implied by this design.

## Delivery Boundaries for the Later Plan

The implementation plan should order work by dependency, not by page count. Each numbered stage must produce an independently testable, reviewable increment; stages may ship in separate approved changes, but the overall design is not complete until its full operator workflow is deployed and production-verified:

1. Semantic and safety defects with regression tests.
2. Shared response metadata and panel freshness/coverage.
3. Shared investigation state and Explorer evidence exposure.
4. SLO/routing/capacity investigation views and reproducible export.
5. Measured performance work and optional upstream instrumentation only where needed.

The builder chooses concrete component decomposition, API versioning compatible with existing clients, exact SQL/index changes supported by query plans, and test fixtures. The builder does not choose different metric meanings, silently weaken evidence requirements, or broaden replay privileges.

## Open Operational Validation

These questions need production evidence but do not block the design:

- Actual PostgreSQL/browser timezone configuration and observed bucket shifts.
- Current persistence drop/watermark and hardware collection failure rates.
- Detector false-positive frequency and worker health.
- Query plans and latency under representative retention volume.
- Which local/cloud engines expose trustworthy queue/prefill/decode measurements.
- Provider cached-token billing semantics for savings calculations.

No production secret, payload, or uncontrolled replay is required to collect this validation evidence.
