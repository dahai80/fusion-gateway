---
doc_id: fusion-gateway/plan
product: fusion-gateway
class: core
entry: service
doc_type: guide
title: { zh: "可信 Gateway 数据分析实施计划", en: "Trustworthy Gateway Analytics Implementation Plan" }
audience: engineer
status: draft
version: 0.1.0
updated: 2026-12-21
owner: "@dahai"
source_of_truth:
    - docs/superpowers/specs/2026-12-21-trustworthy-analytics-design.md
---

# Trustworthy Gateway Analytics Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Make Fusion Gateway analytics trustworthy and reproducible, then connect existing PostgreSQL evidence into one safe operator investigation workflow.

**Architecture:** Keep React, Go Insights APIs, and PostgreSQL. Introduce shared investigation, metric, cost, coverage, and panel-state contracts; fix semantic defects with isolated PostgreSQL fixtures; expose existing routing evidence and explicit SLO configuration without new analytics infrastructure or implicit telemetry.

**Tech Stack:** Go 1.26.3 / toolchain 1.26.12, pgx/v5, PostgreSQL, React 18, TypeScript 5, Vite 5, Ant Design 5, Recharts, Axios, Vitest, Testing Library, jsdom, Playwright.

**Spec:** `docs/superpowers/specs/2026-12-21-trustworthy-analytics-design.md`

## Global Constraints

- Execute in a new isolated worktree after plan approval. Do not alter `.worktrees/906-local-only-cloud-overflow`, the live dirty working tree, or existing untracked files.
- This plan authorizes no implementation by itself. Implementation, merge, push/integration, and deployment require the separate approvals stated by the product owner.
- Stay on React/Go/PostgreSQL. Do not add ClickHouse, Langfuse, LiteLLM, Portkey, a general tracing system, or new per-attempt instrumentation.
- Keep `llmEndpointFilter` endpoint membership byte-for-byte:
  ```go
  const llmEndpointFilter = ` AND (endpoint IN ('/v1/chat/completions', '/v1/completions', '/v1/embeddings', '/v1/messages', '/v1/rerank')` +
      ` OR endpoint LIKE '/v1/images/%' OR endpoint LIKE '/v1/audio/%')`
  ```
- SLO thresholds are opt-in only. No TTFT, TPOT, or duration default exists. No thresholds means `status: "not_configured"`, never 0%, 100%, healthy, or breached.
- Keep the Insights pool at four connections, `statement_timeout = 10s`, 31-day maximum window, and existing Search/Export caps. Add indexes only from measured query plans, not as part of semantic tasks.
- Missing measurements are null with explicit provenance; they are not zero. Preserve actual measured zero.
- Recorded settlement cost and current-price estimates are separate fields and separate views. Unknown recorded cost remains unknown; do not backfill historical costs.
- Compare is observational. A group is the exact tuple `(backend, backend_type, model)` in both overlap selection and aggregation.
- `rescued` requires persisted request rows with `fallback_used = true AND is_success = true`. Diversion-event counts remain separate.
- Use absolute RFC3339 bounds and offset-aware bucket timestamps. Never use a fixed offset string to fake a named timezone.
- Do not put payloads, provider responses, credentials, prompt text, or secret-bearing route metadata in URLs, logs, export metadata, or metric labels.
- Replay remains an authorized live action. Preserve the 4 MiB cap, credential-field stripping, audit trail, and non-stream transformation disclosure. Do not create a replay during read-only tests or against production.
- Use English for code comments, logs, errors, tests, commits, issues, PRs, README, and implementation artifacts. UI text remains consistent with the existing bilingual admin shell.
- Match existing four-space-multiple indentation. Do not reformat unrelated code or normalize whole files. No docstrings; include useful English logging for failures and worker health.
- Existing UI must rebuild with `npm ci && npm run build`; copy the generated `web/admin/dist/` into `internal/admin/ui/dist/` before final Go verification.
- Standard verification is `go vet ./...`, `scripts/check_bare_goroutines.sh`, `go build ./...`, `go test ./... -count=1`, `go test ./... -count=1 -race`, `npm test -- --run`, and `npm run build`.
- Clean temporary database clusters and test data while preserving final test logs. Stop only processes started by the implementation work.
- Production deployment and production verification remain a separate gate. A completed task or passing test suite is not overall product completion.

## File Structure

### New shared Go contracts and test infrastructure

- `internal/insights/investigation.go`: absolute window parsing, timezone/granularity validation, named populations, shared filters, shared response metadata, and coverage types.
- `internal/insights/cost.go`: recorded-cost aggregates, unknown-cost counts, and explicitly labeled current-price estimates.
- `internal/insights/slo.go`: explicit SLO configuration mapping, enabled-metric selection, and attainment response types.
- `internal/insights/source.go`: persistence snapshot, latest-persisted watermark query, detector/report health, and source-status aggregation.
- `internal/insights/pgtest_test.go`: test-only isolated PostgreSQL cluster/database harness and schema provisioning. Test code only; no production PostgreSQL driver dependency.
- `internal/config/config.go`: additive `insights.slo` configuration and validation, matching existing config ownership.
- `scripts/test-postgres-isolated.sh`: discovers `initdb`/`postgres` via `FUSION_GW_TEST_PG_BIN`, `pg_config --bindir`, then `PATH`; starts a loopback-only temporary cluster; sets `FUSION_GW_TEST_POSTGRES_DSN`; runs the requested Go tests; traps shutdown/removal. Never reads `FUSION_GW_PG_DSN`.

### Analytics services and handlers

- Modify `internal/insights/search.go`: tri-state predicates, nullable metric values, shared metadata, and expanded Explorer evidence.
- Modify `internal/insights/compare.go`: correct overlap, identical group identity, sample counts, exclusions, and bounded filtered breaker evidence.
- Modify `internal/insights/overview.go`, `latency.go`, `clarity.go`, `summary.go`, `timeline.go`, `events.go`, `anomalies.go`, `findings.go`, `reports.go`: shared populations, timestamps, cost semantics, coverage, worker health, and partial-result contracts.
- Create `internal/insights/slo_query.go`: joint per-request SLO attainment SQL and explicit population/sample/exclusion accounting.
- Replace the legacy export implementation in `internal/insights/export.go` with an investigation query plus streaming JSONL envelope and nullable fields.
- Modify `internal/insights/service.go`: retain the bounded pool; accept additive SLO/health dependencies; use a clock where health/window tests need determinism.
- Modify `internal/persist/pg/sink.go`: expose a thread-safe snapshot of existing process-lifetime counters, explicitly labeled non-historical.
- Modify `internal/admin/insights_handlers.go`: typed query DTOs, 400 for validation, 504 for deadline/statement timeout, 500/503 for actual service failures, and shared response envelopes.
- Modify `internal/admin/replay.go`: stored-endpoint validation, confirmed replay DTO, correlation headers, response correlation, and coherent deadline metadata.
- Modify `cmd/gateway/main.go` and the narrow hot-reload block: wire explicit SLO configuration and health snapshots without enabling persistence or analytics by default.

### Frontend investigation and UI

- Create `web/admin/src/pages/insights/investigation.ts`: serializable URL state, one-time relative-window resolution, supported-filter mapping, and Explorer links.
- Create `web/admin/src/pages/insights/time.ts`: IANA-timezone conversion and bucket/anomaly placement using `Intl.DateTimeFormat`.
- Create `web/admin/src/pages/insights/panelState.ts`: independent request lifecycle reducer with request identity and stale-response rejection.
- Create `web/admin/src/pages/insights/contracts.ts`: shared TypeScript API contracts, nullable values, source states, metric/cost provenance, SLO, and export types.
- Create `web/admin/src/pages/insights/InvestigationBar.tsx`: shared time/timezone/granularity/population controls, drill-down, and export actions.
- Create `web/admin/src/pages/insights/PanelBoundary.tsx`: visible loading/refreshing/current/stale/failed/partial/empty status and retry.
- Create `web/admin/src/pages/insights/useInsightsQuery.ts`: cancellation, bounded request ownership, and independent successful/failed source handling.
- Modify `Dashboard.tsx`, `Latency.tsx`, `Compare.tsx`, `Explorer.tsx`, `Capacity.tsx`, `Anomalies.tsx`, `Optimize.tsx`, `Reports.tsx`, `shared.tsx`, `api/client.ts`, and `App.tsx`: consume shared contracts, preserve URL state, expose evidence, and make replay/export consequential and explicit.
- Add focused Vitest files beside pure utilities and page-level tests under `web/admin/src/pages/insights/__tests__/`.
- Add `web/admin/vitest.config.ts` and `web/admin/src/test/setup.ts`; pin `vitest@2.1.9`, `jsdom@25.0.1`, `@testing-library/react@16.1.0`, `@testing-library/user-event@14.5.2`, and `@testing-library/jest-dom@6.6.3`. Use one lockfile update and `npm ci` thereafter.

### CI and documentation

- Modify `.github/workflows/ci.yml`: include `web/admin/**`, embedded UI assets, PostgreSQL scripts, and frontend lockfiles in change detection; add frontend build/test and isolated PostgreSQL jobs on macOS.
- Update `README.md` in English and `README_CN.md` in Chinese with investigation semantics, explicit SLO configuration, isolated test command, replay warning, and export behavior.
- Keep implementation/review evidence under the execution worktree's `.superpowers/sdd/2026-12-21-trustworthy-analytics/` workspace; do not commit scratch data.

## Review Focus

1. An empty or zero-row result after a timeout must not look healthy. **Task 8** tests a late rejection after older data and **Task 12** tests error-to-HTTP mapping.
2. A measured zero, null timing, unknown cost, and `not_collected` phase must remain distinct through Go JSON, TypeScript rendering, and export. **Tasks 2, 5, 6, 9, and 12** assert each representation.
3. A daylight-saving transition in a named timezone must not shift or duplicate local bucket labels incorrectly. **Task 5** tests spring-forward/fall-back conversion; offset-only mode remains an exact elapsed-time fallback.
4. A capped hardware/export result must disclose what is missing, and a mid-stream export failure must not become a success trailer. **Tasks 10 and 12** test truncation and terminal stream behavior.
5. A replay may continue upstream after a browser disconnect. **Task 11** tests confirmation, server deadline ownership, correlation, and a UI timeout message that does not claim generation stopped.

## Shared Contracts

These signatures bind later tasks. Additive fields may extend them; names and meanings may not drift.

```go
type Population string
const (
    PopulationAllRequests Population = "all_requests"
    PopulationGeneration Population = "generation"
    PopulationStreamingGeneration Population = "streaming_generation"
    PopulationGenerationWithTTFT Population = "generation_with_ttft"
)

type MetricProvenance string
const (
    ProvenanceMeasured MetricProvenance = "measured"
    ProvenanceDerived MetricProvenance = "derived"
    ProvenanceEstimated MetricProvenance = "estimated"
    ProvenanceNotCollected MetricProvenance = "not_collected"
)

type InvestigationWindow struct {
    From string `json:"from"`
    To string `json:"to"`
    Timezone string `json:"timezone"`
    Granularity string `json:"granularity"`
    Period string `json:"period,omitempty"` // input-only relative preset; cleared after resolution
}

type InvestigationFilters struct {
    ProjectID string `json:"project_id,omitempty"`
    Backend string `json:"backend,omitempty"`
    BackendType string `json:"backend_type,omitempty"`
    Model string `json:"model,omitempty"`
    Endpoint string `json:"endpoint,omitempty"`
    IsStream *bool `json:"is_stream,omitempty"`
    IsSuccess *bool `json:"is_success,omitempty"`
    Scenario string `json:"scenario,omitempty"`
}

type Investigation struct {
    Window InvestigationWindow `json:"window"`
    Population Population `json:"population"`
    Filters InvestigationFilters `json:"filters"`
    AggregationVersion string `json:"aggregation_version"`
}

type SourceStatus struct {
    Name string `json:"name"`
    Status string `json:"status"` // current, empty, partial, failed, unavailable, not_configured
    LastSuccessAt *time.Time `json:"last_success_at"`
    Message string `json:"message,omitempty"`
}

type Coverage struct {
    ReturnedRows int64 `json:"returned_rows"`
    TotalRows *int64 `json:"total_rows"`
    Truncated bool `json:"truncated"`
    EarliestSampleAt *time.Time `json:"earliest_sample_at"`
    LatestSampleAt *time.Time `json:"latest_sample_at"`
    LatestPersistedAt *time.Time `json:"latest_persisted_at"`
    PersistenceEnqueued *int64 `json:"persistence_enqueued"`
    PersistenceWritten *int64 `json:"persistence_written"`
    PersistenceDropped *int64 `json:"persistence_dropped"`
    CollectionErrorIntervals int64 `json:"collection_error_intervals"`
    Limitations []string `json:"limitations"`
}

type MetricMeta struct {
    Unit string `json:"unit"`
    Denominator int64 `json:"denominator"`
    SampleCount int64 `json:"sample_count"`
    ExcludedCount int64 `json:"excluded_count"`
    Provenance MetricProvenance `json:"provenance"`
}

type RecordedCostSummary struct {
    Total *float64 `json:"total"`
    KnownRows int64 `json:"known_rows"`
    UnknownRows int64 `json:"unknown_rows"`
    RequestDenominator int64 `json:"request_denominator"`
    Provenance MetricProvenance `json:"provenance"` // measured
}

type CurrentPriceEstimate struct {
    Total *float64 `json:"total"`
    PricingSnapshot string `json:"pricing_snapshot"`
    MatchedRows int64 `json:"matched_rows"`
    UnmatchedRows int64 `json:"unmatched_rows"`
    MissingTokenRows int64 `json:"missing_token_rows"`
    Provenance MetricProvenance `json:"provenance"` // estimated
}

type ResponseMeta struct {
    GeneratedAt time.Time `json:"generated_at"`
    Investigation Investigation `json:"investigation"`
    Sources []SourceStatus `json:"sources"`
    Coverage Coverage `json:"coverage"`
    Metrics map[string]MetricMeta `json:"metrics"`
}

type SearchQuery struct {
    From string `json:"from"`
    To string `json:"to"`
    Timezone string `json:"timezone,omitempty"`
    Granularity string `json:"granularity,omitempty"`
    Population Population `json:"population,omitempty"`
    Q string `json:"q,omitempty"`
    RequestID string `json:"request_id,omitempty"`
    TraceID string `json:"trace_id,omitempty"`
    CorrelationID string `json:"correlation_id,omitempty"`
    SessionID string `json:"session_id,omitempty"`
    Endpoint string `json:"endpoint,omitempty"`
    RouteReason string `json:"route_reason,omitempty"`
    FallbackUsed *bool `json:"fallback_used,omitempty"`
    Backend string `json:"backend,omitempty"`
    BackendType string `json:"backend_type,omitempty"`
    Model string `json:"model,omitempty"`
    FinalModel string `json:"final_model,omitempty"`
    ProjectID string `json:"project_id,omitempty"`
    APIKeyName string `json:"api_key_name,omitempty"`
    Scenario string `json:"scenario,omitempty"`
    Role string `json:"role,omitempty"`
    StatusCode int `json:"status_code,omitempty"`
    IsStream *bool `json:"is_stream,omitempty"`
    IsSuccess *bool `json:"is_success,omitempty"`
    MinDurationMS float64 `json:"min_duration_ms,omitempty"`
    Limit int `json:"limit,omitempty"`
    Offset int `json:"offset,omitempty"`
}
```

```go
type ReplayRequest struct {
    ConfirmLive bool `json:"confirm_live"`
    ClientTimeoutMS int `json:"client_timeout_ms,omitempty"`
}

type ReplayResponse struct {
    ReplayID string `json:"replay_id"`
    OriginalRequestID string `json:"original_request_id"`
    NewRequestID string `json:"new_request_id,omitempty"`
    Endpoint string `json:"endpoint"`
    Status int `json:"status"`
    Outcome string `json:"outcome"`
    StartedAt time.Time `json:"started_at"`
    FinishedAt time.Time `json:"finished_at"`
    Transformations []string `json:"transformations"`
    EffectiveTimeoutMS int `json:"effective_timeout_ms"`
    Response json.RawMessage `json:"response,omitempty"`
}
```

```ts
type PanelStatus = "loading" | "refreshing" | "current" | "stale" | "failed" | "partial" | "empty";
type QueryKey = string;
type PanelState<T> = {
    status: PanelStatus;
    data: T | null;
    displayedKey: QueryKey | null;
    requestedKey: QueryKey | null;
    requestID: number;
    lastSuccessAt: string | null;
    missingSources: string[];
    error: string | null;
};
function startQuery<T>(state: PanelState<T>, key: QueryKey): PanelState<T>;
function succeedQuery<T>(state: PanelState<T>, key: QueryKey, requestID: number, data: T, at: string): PanelState<T>;
function failQuery<T>(state: PanelState<T>, key: QueryKey, requestID: number, error: string): PanelState<T>;
```

Rules:

- `generated_at` is server time. `last_success_at` is the last successful source completion, not the browser's current time.
- `MetricMeta.SampleCount` counts rows contributing a non-null measurement; `Denominator` is the named population after declared filters; `ExcludedCount` is denominator minus eligible metric observations.
- `Period` accepts only `24h`, `7d`, or `30d`; when non-empty, `from` and `to` must be empty and `ParseInvestigation` resolves both once using its `now` argument, then clears `Period`. Explicit absolute bounds and `Period` together are rejected. The UI performs the equivalent one-time resolution before serializing shareable absolute URLs.
- Implement `populationFilter(population Population) (string, error)` and `filterSQL(investigation Investigation) (string, []any, error)` in `investigation.go`. `all_requests` adds no membership predicate; `generation` is exactly `llmEndpointFilter`; `streaming_generation` adds `is_stream`; `generation_with_ttft` adds `ttft_ms IS NOT NULL AND ttft_ms > 0`. The helper binds one `*bool` value per tri-state filter so nil/true/false are distinct everywhere. Search, Compare, latency, SLO, anomaly-linked Explorer cohorts, findings, and export consume this helper instead of independently selecting membership.
- A `null` metric is absent. `ProvenanceNotCollected` explains an unavailable phase. Measured zero remains numeric zero with `measured` provenance.
- `Coverage.Persistence*` counters are process-lifetime since process start and always carry `Limitations: ["process_lifetime_not_historical_window_coverage"]` when present.
- Series APIs return server-selected `granularity` and offset-aware bucket timestamps. Display timezone affects bucketing/labels, not the stored instant.
- Version the replacement export as `version: "fusion.gateway.investigation-export.v1"` and content type `application/x-ndjson`. The first NDJSON record is metadata and the terminal record is complete or failed; payload bodies remain excluded.

```go
type TimeInterval struct {
    From time.Time `json:"from"`
    To time.Time `json:"to"`
}
```

Every commit step uses a multi-line message ending exactly with `Co-Authored-By: Kimi <noreply@anthropic.com>`. Any pull-request description ends exactly with `🤖 Generated with [Kimi](https://www.kimi.com)`. Stage only the exact files changed by that task. If a command names an optional file that the task did not change, stage its actual replacement instead of broadening the path list.

### Task 1: Shared Go Contracts and Standard Isolated PostgreSQL Harness

**Files:**
- Create: `internal/insights/investigation.go`
- Create: `internal/insights/cost.go`
- Create: `internal/insights/pgtest_test.go`
- Create: `scripts/test-postgres-isolated.sh`
- Modify: `internal/insights/sql_integration_test.go`
- Test: `internal/insights/pgtest_test.go`, `internal/insights/sql_integration_test.go`

**Interfaces:**
- Consumes: existing `config.PersistenceConfig`, idempotent schema provisioning in `internal/persist/pg`, and the four-connection Insights pool.
- Produces: the shared Go types in **Shared Contracts** (without their later query logic) and `newIsolatedInsightsDB(t *testing.T) (context.Context, *pgxpool.Pool, *Service)`; every isolated SQL test uses its own database. The shell entry point is `scripts/test-postgres-isolated.sh [go test arguments...]` and exports only `FUSION_GW_TEST_POSTGRES_DSN`.

- [ ] **Step 1: Write the failing harness tests**

```go
func TestIsolatedPostgresHarness_IndependentDatabases(t *testing.T) {
    ctx, first, _ := newIsolatedInsightsDB(t)
    _, second, _ := newIsolatedInsightsDB(t)
    var marker int
    require.NoError(t, first.QueryRow(ctx, "SELECT count(*) FROM fg_request_logs").Scan(&marker))
    _, err := first.Exec(ctx, "INSERT INTO fg_request_logs (ts, id, request_id, endpoint, model, backend, status_code, is_success, is_stream) VALUES (now(), '00000000-0000-0000-0000-000000000001', 'isolation-a', '/v1/chat/completions', 'm', 'b', 200, true, false)")
    require.NoError(t, err)
    require.NoError(t, second.QueryRow(ctx, "SELECT count(*) FROM fg_request_logs").Scan(&marker))
    require.Zero(t, marker)
}

func TestIsolatedPostgresScript_DoesNotReadProductionDSN(t *testing.T) {
    script, err := os.ReadFile("../../scripts/test-postgres-isolated.sh")
    require.NoError(t, err)
    require.NotContains(t, string(script), "FUSION_GW_PG_DSN")
    require.Contains(t, string(script), "FUSION_GW_TEST_POSTGRES_DSN")
    require.Contains(t, string(script), "listen_addresses = '127.0.0.1'")
}
```

- [ ] **Step 2: Run RED**

Run: `go test ./internal/insights -run 'TestIsolatedPostgres' -count=1`
Expected: FAIL because `newIsolatedInsightsDB` and the script do not exist.

- [ ] **Step 3: Implement the harness and shell entry point**

Discover binaries in the specified order. The shell creates an `initdb` cluster in a temporary directory, chooses an unused loopback port without reserving it long-term, disables non-loopback listening, uses trust authentication only on that temporary server, and exports its administrative DSN. The Go helper connects only to `FUSION_GW_TEST_POSTGRES_DSN`, creates and drops one randomly named database per test, provisions the production schema, and registers cleanup before returning. The script traps EXIT/INT/TERM, preserves logs under `.superpowers/sdd/2026-12-21-trustworthy-analytics/postgres/`, and neither reads, validates, exports, nor interpolates the production `FUSION_GW_PG_DSN`; its literal absence from the script is the test contract. Add the shared type declarations and JSON tags exactly as specified above; implement no analytics queries yet.

- [ ] **Step 4: Run GREEN and negative control**

Run: `scripts/test-postgres-isolated.sh go test ./internal/insights -run 'TestIsolatedPostgres' -count=1`
Expected: PASS; temporary data directory is removed and final log remains. Unset `FUSION_GW_TEST_POSTGRES_DSN`, then run `go test ./internal/insights -run '^TestIsolatedPostgresHarness_IndependentDatabases$' -count=1`; expected SKIP with `isolated PostgreSQL not configured`, never a production connection.

- [ ] **Step 5: Commit**

```bash
git add internal/insights/investigation.go internal/insights/cost.go internal/insights/pgtest_test.go internal/insights/sql_integration_test.go scripts/test-postgres-isolated.sh
git commit -m "test: add isolated PostgreSQL analytics harness" -m "Co-Authored-By: Kimi <noreply@anthropic.com>"
```

### Task 2: Search Tri-State Filtering and Nullable Metrics

**Files:**
- Modify: `internal/insights/search.go`
- Modify: `internal/insights/search_test.go` (create if absent)
- Modify: `internal/insights/sql_integration_test.go`

**Interfaces:**
- Consumes: Task 1 `newIsolatedInsightsDB`.
- Produces: `SearchRow.Cost`, `DurationMS`, `TTFTMS`, `TPotMS`, and `TokensPerSec` as `*float64`; `SearchRow.CostState` as `recorded` or `unknown`; all evidence fields and exact predicates declared in `SearchQuery`, including `RouteReason` and `FallbackUsed *bool`; unchanged `Search(ctx, SearchQuery) (*SearchResponse, error)` signature.

- [ ] **Step 1: Write failing tri-state and null fixtures**

Seed four rows in one window: `(is_stream,is_success)=(false,false)`, `(false,true)`, `(true,false)`, `(true,true)`. Give the false/false row `cost=NULL`, `duration_ms=NULL`, `ttft_ms=NULL`, `tpot_ms=NULL`, `tokens_per_sec=NULL`; give another row actual numeric zero where nullable schema permits it. Add table-driven `TestSQL_SearchTriStateFilters` for nil/false/true on both booleans independently and all nine combinations, asserting every returned row matches the requested values and `Total` equals the expected count. Add exact-equality cases for request/trace/correlation/session IDs, final model, backend type, route reason, role, scenario, project, and `fallback_used`; near matches and prefixes return no rows.

Add `TestSQL_SearchPreservesUnknownAndMeasuredZero`:

```go
require.Nil(t, response.Rows[unknownIndex].Cost)
require.Equal(t, "unknown", response.Rows[unknownIndex].CostState)
require.Nil(t, response.Rows[unknownIndex].DurationMS)
require.NotNil(t, response.Rows[zeroIndex].Cost)
require.Zero(t, *response.Rows[zeroIndex].Cost)
require.Equal(t, "recorded", response.Rows[zeroIndex].CostState)
```

- [ ] **Step 2: Run RED with isolated PostgreSQL**

Run: `scripts/test-postgres-isolated.sh go test ./internal/insights -run 'TestSQL_Search(TriStateFilters|PreservesUnknownAndMeasuredZero)' -count=1`
Expected: FAIL: explicit false returns all rows; null fields scan or render as zero under the old representation.

- [ ] **Step 3: Implement one shared filtered query path**

Bind `*bool` directly as nullable SQL arguments and use `($n::boolean IS NULL OR is_stream = $n)` and the equivalent success/fallback predicates. Implement exact equality for every scalar evidence field in `SearchQuery`; keep free-text `Q` separate and never turn identifier input into a prefix/wildcard query. Keep the no-filter fast path only if it calls the same row scanner and preserves nulls. Replace numeric coalescing with nullable scans; retain token-count semantics separately. Add JSON tests proving `null` versus `0` and the exact `cost_state` values.

- [ ] **Step 4: Run GREEN**

Run: `scripts/test-postgres-isolated.sh go test ./internal/insights -run 'TestSQL_Search|TestSearch' -count=1`
Expected: PASS. Task 5 adds the corresponding TypeScript null/zero rendering test after installing the pinned runner.

- [ ] **Step 5: Commit**

```bash
git add internal/insights/search.go internal/insights/search_test.go internal/insights/sql_integration_test.go
git commit -m "fix: preserve Explorer filters and missing metrics" -m "Co-Authored-By: Kimi <noreply@anthropic.com>"
```

### Task 3: Compare Empty Overlap and Comparable Populations

**Files:**
- Modify: `internal/insights/compare.go`
- Create: `internal/insights/compare_regression_test.go`
- Modify: `internal/insights/sql_integration_test.go`

**Interfaces:**
- Consumes: Task 1 harness and shared `PopulationGenerationWithTTFT`.
- Produces: `CompareRow` nullable percentile pointers plus `TTFTSamples`, `TPOTSamples`, `ThroughputSamples`, `RecordedCost RecordedCostSummary`; `CompareResponse.SharedBuckets []time.Time`, `ExcludedRows int64`, `ComparabilityLimits []string`, and `Meta ResponseMeta`.

- [ ] **Step 1: Write failing overlap fixtures**

`TestSQL_CompareEmptyOverlapReturnsNoRows` seeds backend/type/model groups `local/apple/m1` and `cloud/vendor/m2` in disjoint hours. Call `Compare(..., overlap=true)`; assert `Rows` and `SharedBuckets` are non-nil empty slices and `BreakerTrips` is empty for this tagged fixture. `TestSQL_CompareSingleGroupOverlapStillAggregates` seeds only one group and asserts its one shared bucket remains, proving the empty case is not a blanket no-op.

Add `TestSQL_CompareOverlapGroupIdentityIncludesBackendType`: same backend/model with two backend types must require both tuples in each shared bucket. Add `TestSQL_CompareComparabilityEvidence`: seed unequal input/output-token ranges, requests counts, TTFT sample counts, and concurrency across two groups; assert group sample sizes, token ranges, shared-bucket coverage, exclusions, and concurrency differences are returned as explicit comparability limitations rather than causal provider claims.

- [ ] **Step 2: Write failing metric/cost fixture**

`TestSQL_CompareMetricSamplesAndUnknownCost` asserts a positive-TTFT row with null TPOT contributes to TTFT but not TPOT samples, an unknown-cost row increments `UnknownRows` and does not change `RecordedCost.Total`, and null percentiles remain null when sample count is zero.

- [ ] **Step 3: Run RED**

Run: `scripts/test-postgres-isolated.sh go test ./internal/insights -run 'TestSQL_Compare' -count=1`
Expected: FAIL: empty overlap falls through to unrestricted rows; old fields cannot represent sample/cost distinctions.

- [ ] **Step 4: Implement three-valued bucket restriction**

Pass a `restrictBuckets bool` separately from `keepBuckets`. When overlap is requested and no buckets match, return the typed empty response before aggregation. Generate overlap `HAVING` and aggregate `GROUP BY` from the same tuple `(backend, backend_type, model)`. Apply `llmEndpointFilter`, positive-TTFT eligibility, project and token filters consistently; count parent generation rows minus eligible rows as exclusions. Scope breaker evidence to the same window, project/token filter where event fields support it, returned backend groups, and shared buckets; otherwise return explicit `ComparabilityLimits` instead of unrelated trips.

- [ ] **Step 5: Run GREEN**

Run: `scripts/test-postgres-isolated.sh go test ./internal/insights -run 'TestSQL_Compare|TestCompare' -count=1`
Expected: PASS, including existing Compare tests updated to nullable values.

- [ ] **Step 6: Commit**

```bash
git add internal/insights/compare.go internal/insights/compare_regression_test.go internal/insights/sql_integration_test.go
git commit -m "fix: make Compare overlap and evidence explicit" -m "Co-Authored-By: Kimi <noreply@anthropic.com>"
```

### Task 4: Recorded Cost, Estimates, and Linked Rescue Outcomes

**Files:**
- Modify: `internal/insights/cost.go`, `pricing.go`, `overview.go`, `clarity.go`, `summary.go`, `reports.go`
- Create: `internal/insights/cost_test.go`, `internal/insights/rescued_regression_test.go`
- Modify: `internal/insights/overview_test.go`, `clarity_test.go`, `reports_test.go`

**Interfaces:**
- Consumes: shared `RecordedCostSummary`, `CurrentPriceEstimate`, and `MetricMeta`.
- Produces: `PricingIdentity() string` derived by SHA-256 over canonical sorted prefix/rate entries; `RecordedCost` and `CurrentPriceEstimate` fields on Overview, Spend, Summary, Compare, and report aggregates; `RescuedCounts.RescuedRequests`, with breaker/overflow counts retained as diversion events.

- [ ] **Step 1: Write failing pricing identity and aggregate tests**

`TestPricingIdentityStableAndRateSensitive` constructs maps in different insertion orders, asserts equal SHA-256 identities, then changes one rate and asserts a different identity. `TestCurrentPriceEstimateUnmatchedIsUnknown` asserts unmatched models increment `UnmatchedRows` and never add stored cost to the estimate. `TestRecordedCostExcludesUnknownWithoutBackfill` seeds costs `NULL`, `0`, and `1.25`; assert `KnownRows=2`, `UnknownRows=1`, `RequestDenominator=3`, and `Total=1.25`.

`TestSQL_RescuedRequiresSuccessfulFallback` seeds one successful fallback row, one failed fallback row, one successful non-fallback row, and two diversion events. Assert `RescuedRequests=1`, diversion counts remain two, and the successful fallback request ID appears in the drill-down query cohort.

- [ ] **Step 2: Run RED**

Run: `scripts/test-postgres-isolated.sh go test ./internal/insights -run 'Test(PricingIdentity|CurrentPriceEstimate|RecordedCost|SQL_Rescued)' -count=1`
Expected: FAIL because current estimates fall back to stored cost and rescued totals count events.

- [ ] **Step 3: Implement separate cost channels and rescue SQL**

Aggregate `sum(cost) FILTER (WHERE cost IS NOT NULL)`, `count(cost)`, `count(*) FILTER (WHERE cost IS NULL)`, and the request denominator. Estimate only priced rows with required token observations; expose unmatched/missing-token counts. Replace legacy unlabeled `Cost` fields in the affected responses; update report text to name both meanings and their coverage. Compute rescued requests with `WHERE fallback_used AND is_success`, never infer success from events. Preserve diversion counts separately.

- [ ] **Step 4: Run GREEN and pricing-reload regression**

Run: `scripts/test-postgres-isolated.sh go test ./internal/insights -run 'Test(SQL_(Overview|Spend|Summary|Rescued)|Pricing|CurrentPrice|RecordedCost|Report)' -count=1`
Expected: PASS. The recorded-cost assertion remains identical after `SetPricing` swaps snapshots; only estimate fields and identity change.

- [ ] **Step 5: Commit**

```bash
git add internal/insights/cost.go internal/insights/pricing.go internal/insights/overview.go internal/insights/clarity.go internal/insights/summary.go internal/insights/reports.go internal/insights/cost_test.go internal/insights/rescued_regression_test.go internal/insights/overview_test.go internal/insights/clarity_test.go internal/insights/reports_test.go
git commit -m "fix: separate analytics cost and rescue semantics" -m "Co-Authored-By: Kimi <noreply@anthropic.com>"
```

### Task 5: Absolute Investigation Windows, Timezones, and Frontend Test Runner

**Files:**
- Modify: `internal/insights/investigation.go`, `service.go`, `latency.go`, `overview.go`, `timeline.go`, `clarity.go`
- Create: `internal/insights/investigation_test.go`, `internal/insights/time_sql_test.go`
- Modify: `web/admin/package.json`, `web/admin/package-lock.json`
- Create: `web/admin/vitest.config.ts`, `web/admin/src/test/setup.ts`, `web/admin/src/pages/insights/contracts.ts`, `web/admin/src/pages/insights/investigation.ts`, `web/admin/src/pages/insights/time.ts`
- Create: `web/admin/src/pages/insights/investigation.test.ts`, `web/admin/src/pages/insights/time.test.ts`, `web/admin/src/pages/insights/__tests__/ExplorerMetrics.test.tsx`
- Modify: `web/admin/src/pages/insights/shared.tsx`

**Interfaces:**
- Consumes: `Investigation`, `InvestigationWindow`, `InvestigationFilters`, and `Population` from Task 1.
- Produces: `ParseInvestigation(raw Investigation, now time.Time) (Investigation, error)`, `BucketDurationMS(granularity: string): number`, `BucketKey(timestamp: string, timezone: string, granularity: string): string`, `AnomalyBucketKey(occurrence: string, bucketStart: string, granularity: string, timezone: string): string`, `ParseInvestigationURL(search: string, now?: Date): InvestigationState`, `InvestigationURL(state: InvestigationState): string`, and the pinned Vitest commands.

- [ ] **Step 1: Write failing Go window/timezone tests**

`TestParseInvestigationRejectsAmbiguousAndOversizedInput` covers malformed RFC3339, `to<=from`, more than 31 days, unknown IANA timezone, invalid population, and invalid granularity. `TestParseInvestigationRelativePresetResolvesOnce` supplies a fixed `now`, calls twice with different `now`, and requires explicit bounds to remain unchanged.

`TestSQL_BucketPreservesInstantAcrossNamedTimezone` uses PostgreSQL `SET TIME ZONE 'UTC'`, one request at `2026-03-08T09:30:00Z`, and `America/Los_Angeles` hourly buckets; assert the returned bucket parses to the expected local bucket and carries a valid offset. `TestErrorLastSeenHasRealOffset` asserts parsing the timestamp reproduces the stored instant instead of accepting a fabricated `Z`.

- [ ] **Step 2: Run Go RED**

Run: `scripts/test-postgres-isolated.sh go test ./internal/insights -run 'Test(ParseInvestigation|SQL_Bucket|ErrorLastSeen)' -count=1`
Expected: FAIL because timezone validation/bucketing and offset-aware scan formatting do not exist.

- [ ] **Step 3: Implement Go parsing and bucket helper**

Validate timezone using `time.LoadLocation`; pass it as a bound PostgreSQL parameter to `date_trunc($granularity, ts AT TIME ZONE $timezone) AT TIME ZONE $timezone` and scan `timestamptz`, formatting RFC3339Nano. Keep offset-only inputs as exact-offset mode without claiming an IANA location. Replace error `to_char` with `max(ts)` scanned into `time.Time`. Preserve endpoint membership and server granularity values.

- [ ] **Step 4: Pin the frontend runner and write failing pure-function tests**

Add script `"test": "vitest"` and the exact devDependencies from File Structure; generate the lockfile once, then use `npm ci`. Define the shared TypeScript investigation, nullable metric, provenance, panel, and export response contracts in `contracts.ts`; later tasks extend that file rather than duplicating wire types. Tests:

```ts
it("keeps an absolute investigation fixed across pagination", () => {
    const first = parseInvestigationURL("period=24h", new Date("2026-12-21T12:00:00Z"));
    const second = parseInvestigationURL(investigationURL(first), new Date("2026-12-21T13:00:00Z"));
    expect(second.from).toBe("2026-12-20T12:00:00.000Z");
    expect(second.to).toBe("2026-12-21T12:00:00.000Z");
    expect(second).toEqual(first);
});

it("places anomalies by occurrence and actual minute bucket", () => {
    expect(bucketDurationMS("minute")).toBe(60_000);
    expect(anomalyBucketKey("2026-12-21T01:02:03Z", "2026-12-21T01:05:00Z", "minute", "UTC"))
        .toBe("2026-12-21T01:00:00.000Z");
});

it("handles both DST directions without UTC/local mixing", () => {
    expect(bucketKey("2026-03-08T09:30:00Z", "America/Los_Angeles", "hour")).toContain("T01:00:00");
    expect(bucketKey("2026-11-01T08:30:00Z", "America/Los_Angeles", "hour")).toContain("T01:00:00");
    expect(bucketKey("2026-12-21T13:30:00Z", "UTC", "hour")).toBe("2026-12-21T13");
});

it("renders unknown and measured zero distinctly", () => {
    expect(formatNullableMetric(null, "unknown", 4)).toBe("Unknown");
    expect(formatNullableMetric(0, "recorded", 4)).toBe("0.0000");
});
```

- [ ] **Step 5: Run frontend RED**

Run: `cd web/admin && npm ci && npm test -- --run src/pages/insights/investigation.test.ts src/pages/insights/time.test.ts src/pages/insights/__tests__/ExplorerMetrics.test.tsx`
Expected: FAIL because URL/DST/anomaly helpers and null/zero formatter do not exist.

- [ ] **Step 6: Implement frontend utilities and verify Go/frontend GREEN**

Use `URLSearchParams`, an allowlisted state schema, `Intl.DateTimeFormat(..., { timeZone }).formatToParts`, and an explicit conversion routine that distinguishes the repeated DST hour by the source instant. Export `formatNullableMetric(value, state, digits)` for Explorer; assert `Unknown` for null/unknown and `0.0000` for numeric zero. Replace `windowFor` consumers with resolved absolute state; do not delete the old helper until all callers migrate.

Run: `scripts/test-postgres-isolated.sh go test ./internal/insights -run 'Test(ParseInvestigation|SQL_Bucket|ErrorLastSeen|SQL_Latency|SQL_Overview)' -count=1`
Expected: PASS.

Run: `cd web/admin && npm test -- --run src/pages/insights/investigation.test.ts src/pages/insights/time.test.ts src/pages/insights/__tests__/ExplorerMetrics.test.tsx`
Expected: PASS.

- [ ] **Step 7: Commit**

```bash
git add internal/insights/investigation.go internal/insights/service.go internal/insights/latency.go internal/insights/overview.go internal/insights/timeline.go internal/insights/clarity.go internal/insights/investigation_test.go internal/insights/time_sql_test.go web/admin/package.json web/admin/package-lock.json web/admin/vitest.config.ts web/admin/src/test/setup.ts web/admin/src/pages/insights/contracts.ts web/admin/src/pages/insights/investigation.ts web/admin/src/pages/insights/time.ts web/admin/src/pages/insights/investigation.test.ts web/admin/src/pages/insights/time.test.ts web/admin/src/pages/insights/__tests__/ExplorerMetrics.test.tsx web/admin/src/pages/insights/shared.tsx
git commit -m "feat: establish reproducible investigation time contracts" -m "Co-Authored-By: Kimi <noreply@anthropic.com>"
```

---

### Task 6: Shared Response Metadata and Independent Panel Lifecycle

**Files:**
- Modify: `cmd/gateway/main.go`
- Modify: `internal/insights/service.go`
- Create: `internal/insights/source.go`
- Create: `internal/insights/source_test.go`
- Modify: `internal/insights/{overview,latency,timeline,clarity,summary,events}.go`
- Modify: `internal/insights/sql_integration_test.go` with latency percentile metadata assertions
- Modify: `internal/admin/insights_handlers.go`
- Create: `web/admin/src/pages/insights/panelState.ts`
- Create: `web/admin/src/pages/insights/panelState.test.ts`
- Create: `web/admin/src/pages/insights/PanelBoundary.tsx`
- Create: `web/admin/src/pages/insights/useInsightsQuery.ts`
- Modify: `web/admin/src/pages/insights/{Dashboard,Latency,Capacity}.tsx`
- Create: `web/admin/src/pages/insights/PanelBoundary.test.tsx`
- Modify: `web/admin/src/App.tsx`
- Modify: `web/admin/src/components/AppLayout.tsx`

**Interfaces:**
- Consumes: `Population`, `ResponseMeta`, `Coverage`, `MetricMeta`, `SourceStatus`, and `ParseInvestigation` from Tasks 1 and 5; `PanelState` from Shared Contracts.
- Produces:
  ```go
  type PersistenceSnapshot struct {
      Enqueued int64 `json:"enqueued"`
      Written int64 `json:"written"`
      Dropped int64 `json:"dropped"`
  }
  type PersistenceStats interface { SnapshotPersistence() PersistenceSnapshot }
  func (s *Service) SetPersistenceStats(provider PersistenceStats)
  func (s *Service) SnapshotPersistence() (PersistenceSnapshot, bool)
  func BuildCoverage(returned, total int64, truncated bool, earliest, latest, watermark *time.Time, persistence *PersistenceSnapshot, collectionErrors []TimeInterval, limitations []string) Coverage
  type SourceHealth struct {
      LastAttemptAt time.Time `json:"last_attempt_at"`
      LastSuccessAt *time.Time `json:"last_success_at"`
      LastErrorAt *time.Time `json:"last_error_at,omitempty"`
      LastError string `json:"last_error,omitempty"`
      CompletedIntervals int64 `json:"completed_intervals"`
      FailedIntervals int64 `json:"failed_intervals"`
  }
  ```
  `SourceHealth` state is process-lifetime and protected by a mutex. `SnapshotPersistence` must not expose credentials, body content, or connection strings. Every read response gains `meta ResponseMeta`, generated after its final source result is known. `PanelBoundary<T>` renders `PanelState<T>` and preserves visible old data only with `stale` or `refreshing` labeling; it never interprets an empty successful data set as failure.

- [ ] **Step 1: Write failing source and coverage unit tests**

In `internal/insights/source_test.go`, test `TestBuildCoverageLabelsProcessLifetimeCounters`: a snapshot `{Enqueued: 12, Written: 10, Dropped: 2}` must retain all counts and include exactly `process_lifetime_not_historical_window_coverage`; returned/total rows and earliest/latest/watermark must remain distinct. Test `TestSourceHealthRecordsPartialFailure`: two completed intervals plus one failed interval leaves `LastSuccessAt` non-nil, `FailedIntervals == 1`, and a non-empty `LastError`; a later success clears `LastError` but not historical counters. Test `TestSnapshotPersistenceWithoutProviderIsUnavailable` returns `ok == false` and a zero snapshot rather than a fabricated healthy value.

Add isolated `TestSQL_LatencyPercentilePopulationSamplesAndExclusions`: seed the named generation population with five duration observations, one null duration, and one non-generation row. Assert every duration/TTFT/TPOT percentile entry in `Meta.Metrics` names the correct population, denominator, non-null sample count, and exclusions; the non-generation row is outside the denominator, null timing is excluded rather than zero, and an empty eligible sample set leaves the percentile null with explicit provenance. Add the corresponding UI assertion to `PanelBoundary.test.tsx` that percentile cards render population/sample/exclusion evidence and never display null as `0 ms`.

- [ ] **Step 2: Run source tests to verify RED**

Run: `scripts/test-postgres-isolated.sh go test ./internal/insights -run 'Test(BuildCoverage|SourceHealth|SnapshotPersistence|SQL_LatencyPercentile)' -count=1`
Expected: FAIL because the new types, methods, and percentile metadata are undefined.

- [ ] **Step 3: Implement source snapshots and coverage builders**

Add the exact interfaces above. Wire a testable adapter in `cmd/gateway/main.go` that calls the existing `(*pg.Sink).Stats() (enqueued, written, dropped int64)` and returns `PersistenceSnapshot`; it must not import `persist/pg` into `insights`. Keep `SetPersistenceStats(nil)` valid. Mark `SourceStatus` `partial` whenever any requested source failed, `unavailable` when its backing store is unavailable, `empty` for a successful zero-row result, and `current` only after a complete successful result. Do not use detector health or queue counters to claim exact request-log coverage. Populate every duration/TTFT/TPOT percentile `MetricMeta` with its population, denominator, non-null samples, and exclusions; null timing stays null and non-generation rows remain outside generation denominators.

- [ ] **Step 4: Run source tests to verify GREEN**

Run: `scripts/test-postgres-isolated.sh go test ./internal/insights -run 'Test(BuildCoverage|SourceHealth|SnapshotPersistence|SQL_LatencyPercentile)' -count=1`
Expected: PASS.

- [ ] **Step 5: Write failing frontend lifecycle tests**

In `panelState.test.ts`, use initial `{status: "loading", data: null, displayedKey: null, requestedKey: null, requestID: 0, lastSuccessAt: null, missingSources: [], error: null}` and prove these transitions:

- `startQuery(state, "b")` preserves data for key `a`, sets `requestedKey = "b"`, increments `requestID`, and returns `refreshing` when `a` data exists but `loading` otherwise.
- A result for key `a` with the current request ID succeeds; a later result with a smaller request ID is ignored byte-for-byte, including `lastSuccessAt`.
- Failure on `b` after `a` succeeded yields `stale`, retains `a` data, retains `displayedKey = "a"`, and records the error.
- Failure with no prior data yields `failed`; success with `data = []` yields `empty`; success with `missingSources = ["hardware"]` yields `partial`.
- `current` requires displayed and requested keys to match and no missing sources or error.

Add `PanelBoundary.test.tsx`: old `"42 ms"` remains visible alongside `"Stale"` after rejection; initial rejection renders `"Failed"` and no zero-valued metric; a successful empty result renders `"No data for this population and window"`; `partial` names the missing source and never changes a null metric to `0`.

- [ ] **Step 6: Run frontend lifecycle tests to verify RED**

Run: `cd web/admin && npm test -- --run src/pages/insights/panelState.test.ts src/pages/insights/PanelBoundary.test.tsx`
Expected: FAIL because the reducer and boundary component do not exist.

- [ ] **Step 7: Implement the reducer, source integration, and panel boundary**

Implement the exact Shared Contracts reducer. Add `last_success_at` from the server response and `generated_at` separately; do not substitute browser receipt time. Migrate Dashboard, Latency, Capacity, and Overview to independent source calls: successful siblings commit immediately even if another call rejects. Every panel owns its own reducer; no shared `Promise.all` may suppress a successful source. Add refresh with `AbortController`, but use request ID as the authoritative stale-response guard.

For existing Overview/Latency/Summary/Clarity/Timeline APIs, wrap current payload fields without removing them, add `meta`, and preserve all public field names unless a task explicitly replaces a numeric nullable field. `overviewPerModel` and `overviewTopN` must consume the Task 4 recorded/estimated separation. Convert existing offset-losing bucket formatting to the Task 5 helper. In `clarity.go`, replace string-appended `Z` with `max(ts)` scanned as `time.Time` and formatted with `UTC().Format(time.RFC3339Nano)`.

- [ ] **Step 8: Run backend and frontend lifecycle tests to verify GREEN**

Run:
```bash
scripts/test-postgres-isolated.sh go test ./internal/insights ./internal/admin -count=1
cd web/admin && npm test -- --run src/pages/insights
```
Expected: PASS. Existing Go API tests updated for additive `meta` must not weaken their original assertions.

- [ ] **Step 9: Commit**

```bash
git add cmd/gateway/main.go internal/insights/service.go internal/insights/source.go internal/insights/source_test.go internal/insights/overview.go internal/insights/latency.go internal/insights/timeline.go internal/insights/clarity.go internal/insights/summary.go internal/insights/events.go internal/insights/sql_integration_test.go internal/admin/insights_handlers.go web/admin/src/pages/insights/panelState.ts web/admin/src/pages/insights/panelState.test.ts web/admin/src/pages/insights/PanelBoundary.tsx web/admin/src/pages/insights/useInsightsQuery.ts web/admin/src/pages/insights/PanelBoundary.test.tsx web/admin/src/pages/insights/Dashboard.tsx web/admin/src/pages/insights/Latency.tsx web/admin/src/pages/insights/Capacity.tsx web/admin/src/App.tsx web/admin/src/components/AppLayout.tsx
git commit -m "feat: expose source freshness and independent panel states" -m "Co-Authored-By: Kimi <noreply@anthropic.com>"
```

---

### Task 7: Unified Investigation URL and Cross-Panel Drill-Down

**Files:**
- Create: `web/admin/src/pages/insights/InvestigationBar.tsx`
- Modify: `web/admin/src/pages/insights/investigation.ts`
- Create: `web/admin/src/pages/insights/InvestigationBar.test.tsx`
- Create: `tests/e2e/investigation.spec.js` with this task's unified-window/filter E2E case
- Modify: `web/admin/src/pages/insights/{Explorer,Latency,Compare,Capacity,Dashboard,Anomalies,Optimize}.tsx`
- Modify: `web/admin/src/App.tsx`
- Modify: `web/admin/src/components/AppLayout.tsx`
- Modify: `internal/admin/insights_handlers.go`
- Modify: `internal/admin/insights_handlers_test.go`
- Modify: `internal/insights/search.go`
- Create: `web/admin/src/pages/insights/drilldown.test.tsx`

**Interfaces:**
- Consumes: `InvestigationState`, `ParseInvestigationURL`, `InvestigationURL`, `ParseInvestigation`, expanded `SearchQuery`, and panel reducers from Tasks 1, 2, 5, and 6.
- Produces:
  ```ts
  type InvestigationRoute = "/admin/" | "/admin/insights/explorer" | "/admin/insights/latency" | "/admin/insights/compare" | "/admin/insights/capacity" | "/admin/insights/anomalies" | "/admin/insights/optimize";
  type DrilldownTarget = {
      route: InvestigationRoute;
      state: InvestigationState;
      evidenceLabel: string;
  };
  function DrilldownLink(target: DrilldownTarget): JSX.Element;
  ```
  The URL stores absolute `from`, `to`, `timezone`, `granularity`, `population`, and supported filters. `InvestigationBar` owns only the current route's state; navigation replaces the complete URL rather than merging stale query parameters.

- [ ] **Step 1: Write failing URL navigation and API translation tests**

In `InvestigationBar.test.tsx`, initialize MemoryRouter at:
`/admin/insights/latency?from=2026-12-01T00%3A00%3A00Z&to=2026-12-01T01%3A00%3A00Z&timezone=America%2FNew_York&granularity=minute&population=streaming_generation&backend=mlx-a&model=qwen`.
Assert the displayed timezone is `America/New_York`, granularity is `minute`, and population is `Streaming generation`. Click the Explorer drill-down and assert the new pathname plus every original parameter is preserved. Change backend to `""`; assert only `backend` is removed, not the absolute window. Load a legacy `period=24h` URL with `now = 2026-12-21T12:00:00Z`; assert it resolves once to `2026-12-20T12:00:00Z` through `2026-12-21T12:00:00Z` and subsequent pagination does not move it.

In `drilldown.test.tsx`, a Latency point click must pass `backend`, `backend_type`, `model`, `endpoint`, the clicked bucket start, and the next bucket boundary using `BucketDurationMS`. A Compare group link must preserve all three tuple fields. A Capacity hardware link must retain hardware coverage in the source view but must not send hardware filters to request-log Search.

In `internal/admin/insights_handlers_test.go`, table-drive valid `timezone`, `population`, tri-state booleans, and absolute windows; assert the outgoing `SearchQuery` exactly matches the URL/body. Invalid timezone, population, `from >= to`, window over 31 days, or an unsupported filter on the selected population returns 400 and performs no database query.

- [ ] **Step 2: Run navigation and translation tests to verify RED**

Run:
```bash
go test ./internal/admin -run 'TestInsightsInvestigation' -count=1
cd web/admin && npm test -- --run src/pages/insights/InvestigationBar.test.tsx src/pages/insights/drilldown.test.tsx
```
Expected: FAIL because the common bar, drill-down helper, and complete translation do not exist.

- [ ] **Step 3: Implement shared investigation controls and links**

Use existing Ant Design controls, `lucide-react` icons where icons are needed, and the current dark-mode-compatible styling. Add the common bar to the named routes without a visual redesign. Add an explicit `Reset` action that returns to the product default 24-hour window resolved at click time. Preserve exact request/trace/correlation/session IDs only in Explorer; views that cannot support a filter must reject or visibly mark it unsupported, never silently discard it.

Replace remaining `windowFor` calls on migrated panels with `ParseInvestigationURL`. Use one serialized state per query key. Drill-down links must not include API keys, prompt bodies, responses, replay responses, or authorization headers.

- [ ] **Step 4: Run navigation and translation tests to verify GREEN**

Run the Step 2 commands plus `npm run build`.
Expected: all tests PASS and Vite build exits 0.

- [ ] **Step 5: Add the unified-window/filter live E2E spec**

In `tests/e2e/investigation.spec.js`, add a `test.describe("unified investigation")` case that logs into the disposable gateway, changes an absolute UTC window and `is_stream=false`, verifies only false-stream Explorer rows remain, then opens Latency and verifies the URL/window/population survive. Fixtures include both `is_stream=false` and `true`. Skip this spec when `FG_BASE` and `FG_CONFIG` are absent; the Task 13 harness executes it later against real product code. No fake passing assertion or local browser mock substitutes for the live E2E gate.

- [ ] **Step 6: Commit**

```bash
git add internal/admin/insights_handlers.go internal/admin/insights_handlers_test.go internal/insights/search.go web/admin/src/pages/insights/InvestigationBar.tsx web/admin/src/pages/insights/investigation.ts web/admin/src/pages/insights/InvestigationBar.test.tsx web/admin/src/pages/insights/Explorer.tsx web/admin/src/pages/insights/Latency.tsx web/admin/src/pages/insights/Compare.tsx web/admin/src/pages/insights/Capacity.tsx web/admin/src/pages/insights/Dashboard.tsx web/admin/src/pages/insights/Anomalies.tsx web/admin/src/pages/insights/Optimize.tsx web/admin/src/App.tsx web/admin/src/components/AppLayout.tsx web/admin/src/pages/insights/drilldown.test.tsx tests/e2e/investigation.spec.js
git commit -m "feat: unify investigation navigation and drill-down state" -m "Co-Authored-By: Kimi <noreply@anthropic.com>"
```

---

### Task 8: Explorer Route Evidence and Correct Anomaly Investigation

**Files:**
- Modify: `internal/insights/{search,anomalies,detector,findings,rules}.go`
- Create: `internal/insights/anomalies_investigation_test.go`
- Modify: `internal/insights/findings_test.go`, `internal/insights/rules_test.go`, `internal/insights/search_route_test.go`, `internal/insights/sql_integration_test.go`
- Modify: `internal/admin/insights_handlers.go`
- Create: `web/admin/src/pages/insights/RouteEvidence.tsx`
- Create: `web/admin/src/pages/insights/RouteEvidence.test.tsx`
- Create: `web/admin/src/pages/insights/ExplorerPayloadStatus.test.tsx`
- Create: `web/admin/src/pages/insights/FindingEvidence.test.tsx`
- Modify: `web/admin/src/pages/insights/{Explorer,Latency,Optimize}.tsx`
- Create: `web/admin/src/pages/insights/Latency.test.tsx`
- Create: `web/admin/src/pages/insights/Explorer.test.tsx`

**Interfaces:**
- Consumes: expanded `SearchQuery` and `SearchRow` from Tasks 1–2; `ParseInvestigation` and anomaly bucket helpers from Task 5; independent panels from Task 6.
- Produces:
  ```go
  type AnomalyQuery struct {
      Investigation Investigation `json:"investigation"`
      Status string `json:"status,omitempty"`
      Kind string `json:"kind,omitempty"`
      Backend string `json:"backend,omitempty"`
      Limit int `json:"limit,omitempty"`
  }
  type AnomalyResponse struct {
      Anomalies []Anomaly `json:"anomalies"`
      Total int `json:"total"`
      Meta ResponseMeta `json:"meta"`
  }
  func (s *Service) AnomaliesForInvestigation(ctx context.Context, query AnomalyQuery) (*AnomalyResponse, error)
  func (s *Service) DetectorHealth() SourceHealth
  ```
  `SearchRow` adds nullable `TraceID`, `CorrelationID`, `SessionID`, `RouteReason`, `RouteReceipt`, `BackendType`, `FinalModel`, `Role`, `Scenario`, and `FallbackUsed` fields using the persisted names; it also exposes `ReplayID` and `ReplayOriginalRequestID`, populated by Task 11's persisted replay-origin fields. It consumes the exact `RouteReason` and `FallbackUsed *bool` query fields declared in Shared Contracts and implemented in Task 2. Existing `Anomalies` remains as a compatibility wrapper with its prior defaults.

  ```go
  type RequestEvidence struct {
      OriginalRequestID string
      Endpoint string
  }
  func (s *Service) ReplayEvidence(ctx context.Context, id string) (RequestEvidence, []byte, error)
  ```

  `ReplayEvidence` returns the persisted request ID, stored endpoint, and captured request body by internal row ID. It never infers endpoint from body shape and never returns response bodies to replay. Empty captured content remains a conflict; a missing endpoint is a validation conflict, not permission to select `/v1/chat/completions`.

Add `FindingEvidence {QueryAssumptions []string; From, To time.Time; Timezone string; Population Population; Denominator, SampleCount, ExcludedCount int64; IndependentPeriods int; Limitations []string}` as typed `json:"evidence"`. `Findings(ctx, status, rule string, limit int)` remains the compatibility wrapper; `FindingsForInvestigation(ctx, investigation Investigation, status, rule string, limit int) (*FindingResponse, error)` uses generation time for finding recency and exposes the stored evidence window separately. `FindingResponse` contains `Findings []Finding`, `Total int`, and `Meta ResponseMeta`. Do not change Apply/Dismiss transactionality in this task.

- [ ] **Step 1: Write failing route-evidence and occurrence-window tests**

In isolated PostgreSQL tests, insert one request with `request_id = "req-route-1"`, `trace_id = "trace-route-1"`, `correlation_id = "corr-route-1"`, `route_reason = "policy"`, non-empty route receipt JSON, `backend_type = "local_mlx"`, `final_model = "qwen-final"`, `fallback_used = true`, and stored role/scenario values. Assert each field survives Search unchanged and that prompt/response bodies are not selected. Search by exact trace ID and exact correlation ID must each return only that row; prefix input must not behave as an exact match.

Seed anomalies at occurrence `2026-12-01T00:01:30Z`, detected at `00:06:00Z`, and another occurrence at `00:02:00Z`. Query the one-minute window `00:01:00Z` through `00:02:00Z` and assert only the first row is returned even though its detection time lies outside the window. Limit 500 remains enforced; `total` is returned rows, while `Coverage.TotalRows` reports the unpaginated matching count.

Add `TestDetectorHealthDoesNotBecomeNoAnomalies`: after a simulated detector interval error, `DetectorHealth().LastError` is non-empty and the `anomaly_detector` entry in `AnomalyResponse.Meta.Sources` has `Status == "partial"` or `"failed"`, not `"current"`. Existing successful stored rows may still render with that warning.

Add `TestMigrateToCloudRequiresIndependentDays`: one UTC day with 100 requests, six errors produces no finding; the same hour failing at 6% on two distinct UTC days with at least 20 requests each produces one finding with `IndependentPeriods=2`, exact evidence bounds, sample/exclusion counts, and an Explorer link containing both the day/hour limitation and backend filter. Below 20 requests on either day yields none. `TestPreloadModelRequiresMinimumPerModelSamplesAndAlternative`: use the same fixed seven-day absolute evidence window and require exactly 20 requests per model within that window. Three model names with 19, 1, and 0 requests respectively do not produce a hot-set finding even when their combined count exceeds 20; three models with at least 20 requests each and satisfying the existing memory-headroom gate do. Its evidence must expose missing comparable latency/routing alternatives as a limitation rather than claim a measured migration win. `TestFindingEvidenceDrilldown` preserves a fixed seven-day absolute window, supported model/backend filters, population, and all unsupported scope constraints as visible limitations.

- [ ] **Step 2: Run backend evidence tests to verify RED**

Run: `scripts/test-postgres-isolated.sh go test ./internal/insights -run 'Test(SearchRouteEvidence|AnomalyInvestigation|DetectorHealth|MigrateToCloud|PreloadModel|FindingEvidence)' -count=1`
Expected: FAIL because the fields, query type, health snapshot, and recurrence/evidence gates are missing.

- [ ] **Step 3: Implement persisted evidence and anomaly occurrence filtering**

Select only authorized persisted fields from `fg_request_logs`. Use exact indexed ID equality when available; do not add wildcard search over identifiers. Add occurrence predicates `ts >= from AND ts < to`, retain optional status/kind/backend filters, and return typed response metadata. Record detector interval success/failure in `SourceHealth`; keep worker behavior fail-visible in logs and do not convert worker errors into an empty successful anomaly response. Detectors consume completed buckets and completed baselines only: exclude the current incomplete bucket and disclose incomplete source intervals. For migration recurrence, aggregate by `date_trunc('day', ts AT TIME ZONE 'UTC')` plus hour and require at least two qualifying distinct days. Every persisted finding includes typed evidence and a bounded Explorer state; unsupported hour/prompt-hash scope is rendered as an explicit limitation. For hot-set evidence, require at least 20 requests per candidate model and preserve existing memory-headroom requirements. Both migration and hot-set evidence disclose the missing comparable controlled latency/routing alternative; no measured migration or preload performance win is claimed. Migrate the existing `json.RawMessage` evidence readers through one typed decode helper; legacy JSON evidence without the new fields decodes as unknown/empty evidence with explicit `legacy_evidence` limitations rather than zero samples. Keep existing Apply behavior unchanged and visibly labeled as a privileged live configuration change.

- [ ] **Step 4: Run backend evidence tests to verify GREEN**

Run the Step 2 command.
Expected: PASS.

- [ ] **Step 5: Write failing Explorer and Latency interaction tests**

`RouteEvidence.test.tsx` must assert original request ID, trace ID, correlation ID, session ID, requested/mapped/final model, route reason/receipt, backend/backend type, role/scenario, and fallback badge are rendered; absent optional IDs show `Not recorded`, not an empty link. No prompt or response text is present in the evidence header. Add `ExplorerPayloadStatus.test.tsx`: fulfilled empty payload renders `Not captured`; rejected payload request renders `Payload unavailable` with retry; existing admin authorization denial renders `Not authorized` without silently substituting empty content; empty chunk rows remain `Not collected`, distinct from a chunk request failure. Add `FindingEvidence.test.tsx`: exact evidence window/population/samples/exclusions and limitations render; clicking Explorer preserves every supported filter; a single-period fixture shows `Not recurring`; Apply is labeled `Live configuration change`.

`Latency.test.tsx` mocks separate latency and anomaly requests. Given minute buckets `00:00:00Z`, `00:01:00Z`, and occurrence `00:01:30Z` detected at `00:06:00Z`, assert one marker on the `00:01:00Z` point. Assert zero anomaly rows renders no marker but retains the latency chart. Rejected anomaly fetch renders `"Anomaly source failed"` and leaves the successful latency data `partial`, not `current` and not blank. Two rapid investigation changes resolve the newer request first and older request second; final URL, data, and marker must all belong to the newer key. This is the required late-rejection/stale-response regression for Review Focus item 1.

`Explorer.test.tsx` asserts route evidence opens from a row, exact trace/correlation filters populate the URL, every new SearchQuery evidence filter has a visible control and exact request translation, null cost/timing stays unavailable, and measured zero renders `0.0000` or `0 ms` as appropriate. A search error after successful rows keeps those rows visibly stale and never replaces them with an unrestricted request.

- [ ] **Step 6: Run Explorer and Latency tests to verify RED**

Run: `cd web/admin && npm test -- --run src/pages/insights/RouteEvidence.test.tsx src/pages/insights/ExplorerPayloadStatus.test.tsx src/pages/insights/FindingEvidence.test.tsx src/pages/insights/Latency.test.tsx src/pages/insights/Explorer.test.tsx`
Expected: FAIL because evidence display and corrected anomaly wiring are missing.

- [ ] **Step 7: Implement evidence display and anomaly overlays**

Add route evidence to the existing Explorer detail drawer. Pass the complete investigation window to anomaly requests and plot `anomaly.ts`, never `detected_at`. Use `AnomalyBucketKey` and the server-returned granularity; do not derive minute/hour/day interval constants inside the component. Link an anomaly to Explorer with its occurrence-bucket window and supported backend/model filters. Render finding evidence and limitations in `Optimize.tsx`, including recurrence status and an Explorer link built only from supported filters. Keep anomaly and metric source errors independent and labeled.

- [ ] **Step 8: Run full evidence tests to verify GREEN**

Run:
```bash
scripts/test-postgres-isolated.sh go test ./internal/insights ./internal/admin -count=1
cd web/admin && npm test -- --run src/pages/insights && npm run build
```
Expected: PASS and build exit 0.

- [ ] **Step 9: Commit**

```bash
git add internal/insights/search.go internal/insights/anomalies.go internal/insights/detector.go internal/insights/findings.go internal/insights/rules.go internal/insights/anomalies_investigation_test.go internal/insights/findings_test.go internal/insights/rules_test.go internal/insights/search_route_test.go internal/insights/sql_integration_test.go internal/admin/insights_handlers.go web/admin/src/pages/insights/RouteEvidence.tsx web/admin/src/pages/insights/RouteEvidence.test.tsx web/admin/src/pages/insights/ExplorerPayloadStatus.test.tsx web/admin/src/pages/insights/FindingEvidence.test.tsx web/admin/src/pages/insights/Explorer.tsx web/admin/src/pages/insights/Latency.tsx web/admin/src/pages/insights/Optimize.tsx web/admin/src/pages/insights/Latency.test.tsx web/admin/src/pages/insights/Explorer.test.tsx
git commit -m "feat: connect route evidence and occurrence-based anomalies" -m "Co-Authored-By: Kimi <noreply@anthropic.com>"
```

---

### Task 9: Explicit SLO Configuration and Joint Attainment

**Files:**
- Modify: `internal/config/config.go`
- Create: `internal/config/config_slo_test.go`
- Create: `internal/insights/slo.go`
- Create: `internal/insights/slo_query.go`
- Create: `internal/insights/slo_test.go`
- Modify: `internal/insights/service.go`
- Modify: `cmd/gateway/main.go`
- Modify: `internal/admin/{handler,insights_handlers}.go`
- Create: `web/admin/src/pages/insights/SLO.tsx`
- Create: `web/admin/src/pages/insights/SLO.test.tsx`
- Modify: `web/admin/src/App.tsx`
- Modify: `docs/insights-investigation.md`

**Interfaces:**
- Consumes: `Investigation`, `Population`, nullable metrics, `MetricMeta`, `ResponseMeta`, and the exact `llmEndpointFilter` from earlier tasks.
- Produces:
  ```go
  type SLOConfig struct {
      TTFT *SLOThreshold `mapstructure:"ttft" json:"ttft,omitempty"`
      TPOT *SLOThreshold `mapstructure:"tpot" json:"tpot,omitempty"`
      EndToEnd *SLOThreshold `mapstructure:"end_to_end" json:"end_to_end,omitempty"`
  }
  type SLOThreshold struct {
      TargetMS float64 `mapstructure:"target_ms" json:"target_ms"`
      AttainmentPct *float64 `mapstructure:"attainment_pct" json:"attainment_pct"`
      Streaming *bool `mapstructure:"streaming" json:"streaming,omitempty"`
  }
  type SLOMetricAttainment struct {
      TargetMS float64 `json:"target_ms"`
      TargetAttainmentPct float64 `json:"target_attainment_pct"`
      ObservedAttainmentPct *float64 `json:"observed_attainment_pct,omitempty"`
      AttainingSamples int64 `json:"attaining_samples"`
      Status string `json:"status"` // met, not_met, no_eligible_samples
      Metric MetricMeta `json:"metric"`
  }
  type SLOAttainment struct {
      Status string `json:"status"`
      JointAttainmentPct *float64 `json:"joint_attainment_pct,omitempty"`
      AttainingRequests int64 `json:"attaining_requests"`
      EligibleRequests int64 `json:"eligible_requests"`
      Population Population `json:"population"`
      TargetAttainmentPct *float64 `json:"target_attainment_pct,omitempty"`
      Metrics map[string]SLOMetricAttainment `json:"metrics"`
  }
  type SLOResponse struct {
      Attainment SLOAttainment `json:"attainment"`
      Meta ResponseMeta `json:"meta"`
  }
  func (s *Service) SetSLOConfig(cfg SLOConfig)
  func (s *Service) SLO(ctx context.Context, raw Investigation) (*SLOResponse, error)
  ```
  Add `Insights InsightsConfig mapstructure:"insights"` to `config.Config`; `InsightsConfig` contains only `SLO SLOConfig mapstructure:"slo"` for this stage. Endpoint: `POST /admin/api/insights/slo` with an `Investigation` body. Thresholds are durations in milliseconds; every enabled threshold requires non-nil `attainment_pct` in `[0,100]`. Joint target is the minimum configured attainment target. Each `SLOMetricAttainment` reports its own target, observed attainment, attaining samples, sample/exclusion metadata, and status: `met` only with samples and observed attainment meeting its target, `not_met` with samples below its target, and `no_eligible_samples` with nil attainment and zero samples. `SLOAttainment.Status` is `met` only when eligible samples exist and observed joint attainment meets the joint target, `not_met` otherwise; `no_eligible_samples` and `not_configured` remain distinct and are neither met nor breached. Omitted configuration means `not_configured`, never a zero-millisecond threshold. All enabled thresholds must resolve to the same stream population: an explicitly false `streaming` on any enabled threshold conflicts with true on another, and an omitted value on one conflicts with an explicit value on another. Reject these combinations; do not mix streaming and non-streaming rows. A single `streaming:false` configuration selects successful generation requests with `is_stream = false`; `streaming:true` selects `streaming_generation`.

- [ ] **Step 1: Write failing configuration and attainment tests**

In `internal/config/config_slo_test.go`, load an otherwise valid config without `insights.slo`; assert every threshold pointer is nil. Reject negative or NaN `target_ms`, `attainment_pct < 0`, `attainment_pct > 100`, and `target_ms == 0` when a threshold object is present. Accept exactly `ttft.target_ms = 500`, `attainment_pct = 95`, and `streaming = true`; accept independent TPOT/end-to-end entries. Hot reload must replace the full SLO snapshot so a removed threshold does not remain active.

In isolated `slo_test.go`, seed six `/v1/chat/completions` successes with `(is_stream,ttft_ms,tpot_ms,duration_ms)`:

| request | stream | TTFT | TPOT | duration |
|---|---:|---:|---:|---:|
| a | true | 100 | 10 | 1000 |
| b | true | 600 | 10 | 1000 |
| c | true | 100 | 30 | 1000 |
| d | true | 100 | 10 | 2500 |
| e | true | NULL | 10 | 1000 |
| f | false | 50 | 5 | 500 |

Configure TTFT target 500, TPOT target 20, end-to-end target 2000, each at 95%, streaming true. For `streaming_generation`, the denominator is five requests (`a`–`e`); `f` is outside it. Assert joint eligible requests `4` (`a`–`d`), joint attaining `1` (`a`), joint attainment `25.0`, joint target `95.0`, status `not_met`, and one excluded request (`e`, missing TTFT). Assert per-metric attaining samples and observed percentages exactly:

| metric | denominator | sample_count | excluded_count | attaining samples | observed % | status |
|---|---:|---:|---:|---:|---:|---|
| ttft | 5 | 4 | 1 | 3 (`a`,`c`,`d`) | 75.0 | not_met |
| tpot | 5 | 5 | 0 | 4 (`a`,`b`,`d`,`e`) | 80.0 | not_met |
| end_to_end | 5 | 5 | 0 | 4 (`a`,`b`,`c`,`e`) | 80.0 | not_met |

Every metric has `TargetAttainmentPct=95.0`.

No null is passing or zero. In a separate service/configuration fixture, disable TPOT and raise TTFT target to 700 while keeping end-to-end target 2000; assert eligible `5`, attaining `3` (`a`,`b`,`c`), and attainment `60.0`. Assert `streaming:true` plus `streaming:false`, and omitted plus explicit stream settings, are rejected before query execution. No configured thresholds returns `Status == "not_configured"`, nil attainment, zero samples, and an `slo` entry in `Meta.Sources` whose `Status == "not_configured"`. A zero eligible population yields `SLOAttainment.Status == "no_eligible_samples"`, every enabled `SLOMetricAttainment.Status == "no_eligible_samples"`, nil joint and per-metric observed attainment, plus an explicit `no_eligible_samples` limitation, not 100%.

Add a non-generation `/health` row and assert the exact generation filter excludes it. Add an unconfigured queue-wait metric assertion: provenance `not_collected`, nil value, denominator present, and limitation `queue_timing_not_persisted`.

- [ ] **Step 2: Run configuration and SLO tests to verify RED**

Run:
```bash
go test ./internal/config -run 'TestInsightsSLO' -count=1
scripts/test-postgres-isolated.sh go test ./internal/insights -run 'TestSLO' -count=1
```
Expected: FAIL because SLO configuration, endpoint service, and attainment calculations are absent.

- [ ] **Step 3: Implement validation and joint SQL attainment**

Validate configuration at load/reload before publishing a snapshot. Store an immutable copy behind the service's existing synchronization pattern. Use parameterized SQL with `ttft_ms IS NOT NULL`, `tpot_ms IS NOT NULL`, and `duration_ms IS NOT NULL` independently; joint eligibility requires every enabled measurement on the same request. Joint success is `bool_and` across all enabled target comparisons, never multiplication of separate attainment percentages. Return measured zero where appropriate and null for undefined attainment. Add source and coverage metadata using Task 6.

- [ ] **Step 4: Run configuration and SLO tests to verify GREEN**

Run the Step 2 commands.
Expected: PASS.

- [ ] **Step 5: Write failing SLO UI tests**

`SLO.test.tsx` must assert unconfigured response renders `"SLO not configured"` and no gauge, green health indicator, `0%`, or `100%`. With the fixture response above, render `25.0% joint attainment`, `1 of 4 eligible requests`, all three target values, `streaming_generation`, exclusions, and sample counts. Null queue timing renders `"Not collected"`. A backend filter drill-down preserves SLO configuration server-side while adding only investigation filters to the URL. Partial/failed SLO source states use Task 6 labels and never convert to breach/healthy.

- [ ] **Step 6: Run SLO UI tests to verify RED**

Run: `cd web/admin && npm test -- --run src/pages/insights/SLO.test.tsx`
Expected: FAIL because the SLO page does not exist.

- [ ] **Step 7: Implement the explicit-only SLO view**

Add the SLO panel to the existing Insights navigation. Display configured thresholds read from response metadata, never hard-coded defaults. Use each `SLOMetricAttainment.Metric` for samples/exclusions and its observed attainment/status fields for metric cards. Show that joint attainment is observational for the selected filtered population. Add a configuration-file example in `docs/insights-investigation.md` with no thresholds enabled by default; do not add a UI config writer in this stage.

- [ ] **Step 8: Run SLO tests and build to verify GREEN**

Run:
```bash
go test ./internal/config -run 'TestInsightsSLO' -count=1
scripts/test-postgres-isolated.sh go test ./internal/insights ./internal/admin -run 'Test(SLO|InsightsSLO)' -count=1
cd web/admin && npm test -- --run src/pages/insights/SLO.test.tsx && npm run build
```
Expected: PASS, including isolated SQL attainment tests, and build exit 0.

- [ ] **Step 9: Commit**

```bash
git add internal/config/config.go internal/config/config_slo_test.go internal/insights/slo.go internal/insights/slo_query.go internal/insights/slo_test.go internal/insights/service.go cmd/gateway/main.go internal/admin/handler.go internal/admin/insights_handlers.go web/admin/src/pages/insights/SLO.tsx web/admin/src/pages/insights/SLO.test.tsx web/admin/src/App.tsx docs/insights-investigation.md
git commit -m "feat: add explicit SLO attainment with population evidence" -m "Co-Authored-By: Kimi <noreply@anthropic.com>"
```

---

### Task 10: Hardware Coverage and Partial Reports

**Files:**
- Modify: `internal/insights/events.go`
- Modify: `internal/insights/reports.go`
- Modify: `internal/persist/pg/copy.go`
- Create: `internal/insights/coverage_integration_test.go`
- Modify: `internal/insights/reports_test.go`
- Create: `web/admin/src/pages/insights/Capacity.test.tsx`
- Create: `web/admin/src/pages/insights/Reports.test.tsx`
- Modify: `web/admin/src/pages/insights/{Capacity,Reports}.tsx`

**Interfaces:**
- Consumes: absolute investigation windows, `Coverage`, `SourceStatus`, independent panel state, and timezone bucket helpers.
- Produces:
  ```go
  type HWSamplesResponse struct {
      Samples []HWSampleRow `json:"samples"`
      Total int `json:"total"`
      Meta ResponseMeta `json:"meta"`
  }
  func (s *Service) HWSamplesForInvestigation(ctx context.Context, raw Investigation, limit int) (*HWSamplesResponse, error)
  type ReportSection struct {
      Name string `json:"name"`
      Status string `json:"status"`
      Error string `json:"error,omitempty"`
  }
  ```
  `Report` adds `Status string`, `Sections []ReportSection`, `Coverage Coverage`, and `Meta ResponseMeta`; `content_md` remains the rendered report. Persist report status/sections/coverage as additive `fg_reports` columns with idempotent `ADD COLUMN IF NOT EXISTS`, not a migration that rewrites old rows.

- [ ] **Step 1: Write failing capped-hardware and report-partial tests**

In isolated PostgreSQL, insert hardware samples at `00:00`, `00:01`, `00:02`, `00:03`, with `collection_error = true` at `00:02`. Request limit `2`; assert exactly two samples, `Coverage.ReturnedRows == 2`, `TotalRows == 4`, `Truncated == true`, earliest/latest reflect returned samples, and a limitation says the returned series is the oldest capped prefix. Assert the collection-error interval is represented even when that row is outside the returned prefix. A zero-row successful query yields source `empty`, `Truncated == false`, and no error. Query errors yield source `failed` and never a `current` zero-row response.

For reports, introduce a test-only section executor interface around the existing section queries. Make totals succeed with 10 requests and worst-models fail with `statement timeout`; assert `GenerateReport` persists a report, marks overall status `partial`, names `worst_models` failed, and renders `"Unavailable: worst models"` rather than `0` or a worst-model table. Totals remain `10`. If the totals/current-window section fails, its headline values are null/unavailable and the report remains partial; do not render success rate or P95 as zero. A complete run has every section `current` and overall status `current`. A failure before any usable report data or during persistence returns an error and no fabricated complete row.

Add `reportWindow` DST tests for `America/New_York`: the daily window containing 2026-03-08 is 23 hours and the one containing 2026-11-01 is 25 hours; both use local midnights converted to offset-aware RFC3339 instants.

- [ ] **Step 2: Run hardware and report tests to verify RED**

Run:
```bash
scripts/test-postgres-isolated.sh go test ./internal/insights -run 'Test(HardwareCoverage|ReportPartial)' -count=1
go test ./internal/insights -run 'TestReportWindowDST' -count=1
```
Expected: FAIL because coverage, report section status, and DST assertions are missing.

- [ ] **Step 3: Implement coverage queries and explicit report partials**

Use a separate bounded count/min/max query for the full hardware window and retain the existing 10,000 cap and 10-second timeout. Return collection errors separately from returned chart samples so truncation cannot erase known gaps. Keep oldest-first order but disclose it in metadata.

Refactor report section execution only enough to record status per existing section. Replace zero-coalesced report metrics with nullable internal values and explicit unavailable text. Preserve idempotent `(period, range_start)` behavior. Write report file copies best-effort as today and include partial status in logs without including prompt or response data.

- [ ] **Step 4: Run hardware and report tests to verify GREEN**

Run the Step 2 commands.
Expected: PASS.

- [ ] **Step 5: Write failing Capacity and Reports UI tests**

In `Capacity.test.tsx`, use latency buckets with explicit `-04:00` offsets and browser timezone UTC; assert heatmap day/hour comes from `BucketKey` in the selected investigation timezone, with no `toISOString().slice`/local-hour mixing. Hardware rejection while latency succeeds leaves heatmap current and hardware failed; the reverse leaves hardware current and heatmap failed. Truncated response displays `"2 of 4 samples"` and `"Truncated"`; collection gaps are named. Empty successful samples show `No hardware samples`, not failure.

In `Reports.test.tsx`, partial report displays overall `Partial`, failed section name, and unavailable section text while preserving successful values. Report detail rejection shows failure and never replaces a previous detail with empty content.

- [ ] **Step 6: Run Capacity and Reports tests to verify RED**

Run: `cd web/admin && npm test -- --run src/pages/insights/Capacity.test.tsx src/pages/insights/Reports.test.tsx`
Expected: FAIL because coverage and partial-report rendering are absent.

- [ ] **Step 7: Implement hardware/report UI states and timezone-safe heatmap**

Split Capacity requests into independent panel reducers. Build heatmap cells only from offset-aware server buckets and the selected timezone. Add returned/total/truncation and collection-gap labels using shared metadata. Reports list/detail render the new status and section evidence without claiming partial values are healthy.

- [ ] **Step 8: Run coverage tests and build to verify GREEN**

Run:
```bash
scripts/test-postgres-isolated.sh go test ./internal/insights ./internal/admin -count=1
cd web/admin && npm test -- --run src/pages/insights && npm run build
```
Expected: PASS and build exit 0.

- [ ] **Step 9: Commit**

```bash
git add internal/insights/events.go internal/insights/reports.go internal/persist/pg/copy.go internal/insights/coverage_integration_test.go internal/insights/reports_test.go web/admin/src/pages/insights/Capacity.test.tsx web/admin/src/pages/insights/Reports.test.tsx web/admin/src/pages/insights/Capacity.tsx web/admin/src/pages/insights/Reports.tsx
git commit -m "feat: expose hardware gaps and partial report evidence" -m "Co-Authored-By: Kimi <noreply@anthropic.com>"
```

---

### Task 11: Confirmed Live Replay with Original/New Correlation

**Files:**
- Modify: `internal/admin/replay.go`
- Create: `internal/admin/replay_test.go`
- Modify: `internal/server/server.go`
- Modify: `internal/server/replay_correlation_test.go` (create if absent)
- Modify: `internal/store/store.go`
- Modify: `internal/persist/pg/copy.go`
- Modify: `internal/persist/pg/copy_test.go`
- Modify: `internal/insights/search.go`
- Modify: `internal/insights/search_route_test.go`
- Modify: `web/admin/src/api/client.ts`
- Modify: `web/admin/src/pages/insights/Explorer.tsx`
- Create: `web/admin/src/pages/insights/Replay.test.tsx`
- Modify: `tests/e2e/investigation.spec.js` with this task's confirmed-replay E2E case

**Interfaces:**
- Consumes: `ReplayRequest`/`ReplayResponse` from Shared Contracts, stored endpoint from Task 8, and existing loopback replay/auth path. Use request-local metadata or a dedicated `ReplayMiddleware` registration before the ordinary capture/finalize chain; do not import `internal/admin` into `internal/server`.
- Produces:
  ```go
  type ReplayExecutor interface {
      Do(req *http.Request) (*http.Response, error)
  }
  func executeReplay(ctx context.Context, executor ReplayExecutor, original RequestEvidence, body []byte, req ReplayRequest, newRequestID string, now func() time.Time) (*ReplayResponse, error)
  func replayNormalizeForEndpoint(body []byte, endpoint string) (normalized []byte, transformations []string, err error)
  ```
  `RequestEvidence` contains only the original request ID and stored endpoint needed by replay, using the Task 8 type. `executeReplay` owns the request context, timeout, correlation, body read, and outcome classification; the handler supplies the browser context and audited HTTP response. `POST` body uses `ReplayRequest`; `confirm_live` must be exactly true. Allowed endpoints are `/v1/chat/completions`, `/v1/completions`, and `/v1/embeddings`; all others return 422 before execution. New request ID is generated with `crypto/rand` as 16 random bytes hex encoded with prefix `replay-`. Response `X-Request-ID` must equal that generated ID; disagreement returns `outcome = "correlation_failed"` and no success claim.

- [ ] **Step 1: Write failing replay safety and correlation tests**

Use a recording fake `ReplayExecutor`; no real inference or network call. Table tests must prove:

- Empty body, `{}`, and `confirm_live:false` return 400 and executor call count zero.
- Unsupported stored endpoint `/v1/images/generations` returns 422 and zero calls even if body contains `messages`.
- Stored `/v1/completions` with body containing `prompt` remains `/v1/completions`; body shape cannot override it.
- Input with `"stream":true`, `api_key`, `authorization`, and `password` produces `stream:false`, removes every credential-shaped field, and returns transformations containing exactly `stream_forced_false` and `credentials_stripped` once each.
- Generated outbound `X-Request-ID` is the returned `new_request_id`, differs from `original_request_id`, and matches response header. Original ID appears in `X-Fusion-Replay-Original-Request-ID`; this correlation header is metadata, not a secret.
- `TestReplayCorrelationPersistsBothDirections` sends the replay through the real request/capture chain and asserts the new `fg_request_logs` row has `replay_original_request_id=original` and `replay_id=new`. Search of the original row shows the linked new ID and the new row shows the linked original ID without requiring `correlation.enabled`. Older rows show `Not linked`; a pending/new request still awaiting persistence shows `pending`, never a false failure.
- Client timeout above 300000 ms is capped at 300000; timeout `1` is rejected; omitted uses 300000. Returned `effective_timeout_ms` equals the actual `http.Client.Timeout` and context deadline bound.
- Browser context cancellation before executor dispatch prevents dispatch. For the blocked-executor case, cancel the browser context while `Do` is in flight, then release a valid response with the correct correlation header. `executeReplay` returns a non-nil `ReplayResponse` with `outcome = "client_disconnected"`, the response status, new request ID, and nil Go error; it omits the response body. The handler still writes this result when its writer is usable, and audit/log text says upstream work may have continued. An executor/transport error caused solely by context cancellation returns the same outcome with `status = 0`, `new_request_id`, and nil Go error, because upstream completion is unknowable. Any different executor error returns a Go error and the normal upstream-failure HTTP mapping; never claim rollback or cancellation.
- Non-2xx response preserves status and `outcome = "upstream_error"`; malformed success JSON returns `outcome = "invalid_upstream_response"`; read at most `replayMaxBody + 1` bytes and return `outcome = "response_too_large"` with no body when the length exceeds 4 MiB. Exactly 4 MiB remains accepted if valid JSON.
- Success returns original/new IDs, endpoint, status, transformations, start/finish timestamps, timeout, and bounded response. Audit detail contains original/new IDs, outcome, endpoint, and actor but never request/response bodies or master key.

- [ ] **Step 2: Run replay safety tests to verify RED**

Run: `scripts/test-postgres-isolated.sh go test ./internal/admin ./internal/server ./internal/persist/pg ./internal/insights -run 'TestReplay' -count=1`
Expected: FAIL because confirmation, stored endpoint validation, persisted bidirectional correlation, and outcome semantics are absent.

- [ ] **Step 3: Implement bounded replay execution and correlation**

Keep replay live through the same gateway chain and master-key handling; never log the key. Replace body-shape endpoint inference with `ReplayEvidence` and its stored-endpoint allowlist. Use `http.NewRequestWithContext` for cooperative cancellation and retain the 300-second overall cap. Generate the new ID before dispatch and set both request/correlation headers. Add nullable `replay_original_request_id text` and `replay_id text` to `fg_request_logs` with idempotent `ADD COLUMN IF NOT EXISTS`, COPY columns, and a composite `(replay_original_request_id, ts)` index. `RequestLog` receives both fields; request-local replay metadata stamps the new row independently of the opt-in correlation subsystem. Search resolves original-to-new and new-to-original links by exact request ID plus the same bounded time window. Keep IDs out of metric labels and payloads. The fake executor must wait on `req.Context().Done()` before releasing its scripted response, making cancellation observable without a real network call. On browser disconnect, record the correlation ID and uncertain upstream outcome; do not launch a bare goroutine or background retry. Preserve strict admin authorization and body caps.

- [ ] **Step 4: Run replay safety tests to verify GREEN**

Run: `scripts/test-postgres-isolated.sh go test ./internal/admin ./internal/server ./internal/persist/pg ./internal/insights -run 'TestReplay' -count=1`
Expected: PASS.

- [ ] **Step 5: Write failing replay UI tests**

`Replay.test.tsx` asserts clicking Replay opens a confirmation modal before any POST. Modal text states that a new live inference request will execute, may incur cost and upstream side effects, forces non-streaming, strips credential-shaped fields, and may continue after browser disconnect. Cancel produces zero POSTs. Confirm sends `{confirm_live:true, client_timeout_ms:300000}` and then displays original/new request IDs, endpoint, outcome, transformations, and effective timeout. Clicking the new ID opens Explorer filtered by exact new request ID. Client timeout uses `max(30000, effective_timeout_ms + 5000)` for replay only; ordinary API calls remain 30 seconds. `client_disconnected` and `correlation_failed` display warnings, never success.

- [ ] **Step 6: Run replay UI tests to verify RED**

Run: `cd web/admin && npm test -- --run src/pages/insights/Replay.test.tsx`
Expected: FAIL because immediate unconfirmed replay is still wired.

- [ ] **Step 7: Implement confirmation, correlation display, and aligned client deadline**

Add the existing Ant Design modal/result components and exact request contract. Use per-request Axios timeout for replay without changing the global 30-second default. Do not display response bodies in shared URLs or audit metadata; the existing authorized detail view may display the bounded replay response locally.

- [ ] **Step 8: Run replay tests and build to verify GREEN**

Run:
```bash
scripts/test-postgres-isolated.sh go test ./internal/admin ./internal/server ./internal/persist/pg ./internal/insights -count=1
cd web/admin && npm test -- --run src/pages/insights/Replay.test.tsx && npm run build
```
Expected: PASS and build exit 0.

- [ ] **Step 9: Add the confirmed-replay live E2E spec and commit**

Add a `test.describe("confirmed replay")` case to `tests/e2e/investigation.spec.js`: clicking Replay must not dispatch inference before `confirm_live:true`; confirming against the fake loopback upstream returns original/new request IDs, strips credential-shaped fields, and discloses live/non-stream behavior. Skip when `FG_BASE` and `FG_CONFIG` are absent; Task 13 runs the real test later. The harness never targets a real provider.

```bash
git add internal/admin/replay.go internal/admin/replay_test.go internal/server/server.go internal/server/replay_correlation_test.go internal/store/store.go internal/persist/pg/copy.go internal/persist/pg/copy_test.go internal/insights/search.go internal/insights/search_route_test.go web/admin/src/api/client.ts web/admin/src/pages/insights/Explorer.tsx web/admin/src/pages/insights/Replay.test.tsx tests/e2e/investigation.spec.js
git commit -m "feat: make live replay confirmed and correlated" -m "Co-Authored-By: Kimi <noreply@anthropic.com>"
```

---

### Task 12: HTTP Error Semantics and Reproducible NDJSON Export

**Files:**
- Modify: `internal/insights/export.go`
- Create: `internal/insights/export_test.go`
- Modify: `internal/admin/insights_handlers.go`
- Create: `internal/admin/errors.go`
- Create: `internal/admin/errors_test.go`
- Modify: `cmd/gateway/main.go`
- Modify: `web/admin/src/pages/insights/InvestigationBar.tsx`
- Modify: `tests/e2e/investigation.spec.js` with this task's export E2E assertions
- Create: `web/admin/src/pages/insights/export.test.ts`

**Interfaces:**
- Consumes: `Investigation`, `SearchQuery`, nullable metrics, recorded/estimated cost separation, response metadata, and SLO config.
- Produces:
  ```go
  const ExportVersion = "fusion.gateway.investigation-export.v1"
  type ExportRequest struct {
      Investigation Investigation `json:"investigation"`
      Filters InvestigationFilters `json:"filters"`
      Limit int `json:"limit,omitempty"`
  }
  type ExportMetadata struct {
      RecordType string `json:"record_type"`
      Version string `json:"version"`
      GeneratedAt time.Time `json:"generated_at"`
      GatewayVersion string `json:"gateway_version"`
      GatewayCommit string `json:"gateway_commit"`
      AggregationVersion string `json:"aggregation_version"`
      Investigation Investigation `json:"investigation"`
      SLO SLOConfig `json:"slo"`
      Sources []SourceStatus `json:"sources"`
      Coverage Coverage `json:"coverage"`
      Metrics map[string]MetricMeta `json:"metrics"`
      RecordedCost RecordedCostSummary `json:"recorded_cost"`
      CurrentPriceEstimate CurrentPriceEstimate `json:"current_price_estimate"`
      ComparisonMode string `json:"comparison_mode"` // observational or controlled
      ComparabilityLimits []string `json:"comparability_limits,omitempty"`
  }
  type ExportTerminal struct {
      RecordType string `json:"record_type"`
      Outcome string `json:"outcome"`
      RowsWritten int64 `json:"rows_written"`
      Error string `json:"error,omitempty"`
  }
  type RowQuery interface {
      Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
  }
  func ExportInvestigation(ctx context.Context, db RowQuery, w io.Writer, req ExportRequest, metadata ExportMetadata, limit int) error
  func (s *Service) SetBuildInfo(version, commit string)
  func (s *Service) ExportInvestigation(ctx context.Context, w io.Writer, req ExportRequest) error
  func WriteInsightsError(w http.ResponseWriter, err error)
  ```
  `ExportInvestigation` is pure streaming orchestration over injected `RowQuery`; `Service.ExportInvestigation` supplies the pool, count/query orchestration, SLO snapshot, and build metadata. Wire `SetBuildInfo` once in `cmd/gateway/main.go` from the existing version and commit variables; empty development values are literal `"dev"` and `"unknown"`, not fabricated revisions. `ExportRow` uses `*float64` for cost/duration/TTFT/TPOT/temperature/prefix overlap and nullable optional numeric fields. NDJSON records are `metadata`, `row`, then `terminal`. Terminal outcome is `complete` or `failed`. `limit` defaults to 10,000 and caps at 100,000; absolute windows cap at 31 days.

  New route: `POST /admin/api/insights/export` with `ExportRequest` body and `application/x-ndjson` response. Legacy `GET /admin/api/insights/export` resolves `window_hours` once against server time and delegates to the same exporter with an explicit compatibility limitation; it must not keep the old null-coercing implementation. The request body limit is 64 KiB. Metadata and all rows exclude request/response bodies.

- [ ] **Step 1: Write failing export stream and HTTP mapping tests**

Unit-test `ExportInvestigation` with a scripted `RowQuery`, not a database:

- Metadata is first, version and aggregation version exact, absolute investigation/filter/SLO/source/coverage values round-trip, pricing snapshot and recorded/estimated coverage are explicit, and `comparison_mode:"observational"` with comparability limits survives unless a separate controlled experiment supplied metadata. No credentials or bodies appear.
- Two rows with cost `NULL`, cost `0`, duration `NULL`, and TTFT `0` preserve null versus numeric zero in JSON.
- Row ordering is `ts ASC, id ASC`; query predicates use exact absolute bounds and supported filters. `LIMIT` is requested cap plus one so truncation is detected.
- With `limit=2` and three matches, the scripted `COUNT(*)` returns exactly `3`; write metadata, exactly two rows, and terminal `complete`, `rows_written:2`. Metadata coverage says `returned_rows:2`, `total_rows:3`, `truncated:true`, and limitation `row_cap_oldest_matching_rows`. Do not claim the full data set was exported.
- Row scan error after one row writes terminal `failed`, `rows_written:1`, and returns the error. Query error before rows writes metadata plus terminal `failed`. Writer failure returns immediately without pretending a terminal record was delivered. Context cancellation produces terminal `failed` when the writer remains usable.
- No matching rows writes metadata and terminal `complete`, zero rows, source `empty`; no zero-valued synthetic row.

`WriteInsightsError` table tests map validation/`windowBounds` errors to 400, `pgx.ErrNoRows` to 404 where a single resource was requested, unavailable/nil persistence to 503, `context.DeadlineExceeded` and PostgreSQL SQLSTATE `57014` to 504, other query/scan failures to 500, and context cancellation without a fabricated success. Responses use a stable English error code plus safe message; database DSNs, SQL parameters, secrets, and payloads are logged nowhere in the response.

Add handler tests for Overview, Search, anomalies, hardware, SLO, and export setup: validation is 400, statement timeout 504, unavailable 503, unexpected DB error 500. Once export headers/metadata are committed, later failures use terminal `failed` rather than attempting a second HTTP status.

- [ ] **Step 2: Run export and error-mapping tests to verify RED**

Run: `go test ./internal/insights ./internal/admin -run 'Test(ExportInvestigation|WriteInsightsError|InsightsHTTP)' -count=1`
Expected: FAIL because versioned stream records and typed error mapping do not exist.

- [ ] **Step 3: Implement the export stream and typed HTTP failures**

Use PostgreSQL `COUNT(*)` and min/max coverage in one bounded aggregate query before writing headers or metadata. Then run the ordered row query with `LIMIT limit+1`; only the extra row sets `Truncated` when the exact count is unavailable, while the normal path uses exact `COUNT(*)`. A count/query failure before the first write returns a Go error so the handler can apply the typed HTTP status. Once metadata is written, row/scan/context failures produce terminal `failed`. Commit `Content-Type`, attachment filename, and metadata only after count and row-query creation succeed. Preserve stored cost separately from current-price estimates in metadata; export rows contain recorded cost only and never read-time-repriced cost. Reuse Task 2 predicates and exact population membership. No prompt/response bodies, API keys, authorization headers, or DSNs are exported.

Introduce sentinel validation/unavailable errors or a small typed error wrapper and use `errors.Is`/`errors.As`, `pgconn.PgError.Code`, and context errors. Update all Insights read handlers to the common mapper. Do not broadly refactor unrelated admin endpoints.

- [ ] **Step 4: Run export and error-mapping tests to verify GREEN**

Run: `go test ./internal/insights ./internal/admin -count=1`
Expected: PASS.

- [ ] **Step 5: Add the isolated PostgreSQL export test and verify RED**

Seed two rows matching and one outside the absolute window, with unknown and measured-zero costs. Add `TestExportInvestigationPostgres`, which calls the real service export into a buffer and decodes NDJSON. Assert first/last record types, exact rows, null/zero preservation, investigation/filter/SLO metadata, aggregation version, and truncation false. Repeat with limit one and assert one oldest row plus truncation true. Run `scripts/test-postgres-isolated.sh go test ./internal/insights -run 'TestExportInvestigationPostgres' -count=1` before implementing the real service adapter; expected FAIL because `Service.ExportInvestigation` is absent. The scripted `RowQuery` implementation from Step 3 does not satisfy this real-pool test.

- [ ] **Step 6: Implement the real-pool export adapter and verify GREEN**

Implement `Service.ExportInvestigation` as the thin adapter that resolves the investigation, executes the bounded count/query orchestration, snapshots SLO/build/pricing metadata, and delegates to the already-tested `ExportInvestigation` streaming function. Wire `SetBuildInfo` in `cmd/gateway/main.go`. Rerun the Step 5 command; expected PASS with no changes to row semantics.

- [ ] **Step 7: Write and run frontend export tests RED then GREEN**

`export.test.ts` asserts a `POST /admin/api/insights/export` body contains the same absolute investigation and supported filters as the current view and no response bodies/secrets. A terminal `failed` stream shows `"Export incomplete"` and disables a `"Complete"` label; terminal `complete` with `truncated:true` shows row-cap limitation. Run `cd web/admin && npm test -- --run src/pages/insights/export.test.ts` before implementation (FAIL), implement NDJSON download parsing with bounded memory for the accepted cap, then rerun (PASS).

- [ ] **Step 8: Run combined backend/frontend verification**

Run:
```bash
scripts/test-postgres-isolated.sh go test ./internal/insights ./internal/admin -count=1
cd web/admin && npm test -- --run src/pages/insights && npm run build
```
Expected: PASS and build exit 0.

- [ ] **Step 9: Add export E2E assertions and commit**

Extend the Task 7 live investigation spec to inspect the real `POST /admin/api/insights/export` request metadata and terminal record, asserting absolute bounds, supported filters, recorded/estimated pricing identity, and `comparison_mode:"observational"` without bodies or credentials. Hardware/report coverage is asserted through API/UI panel labels, not fabricated GPU samples. It remains skipped until the Task 13 disposable harness supplies `FG_BASE` and `FG_CONFIG`.

```bash
git add internal/insights/export.go internal/insights/export_test.go internal/admin/insights_handlers.go internal/admin/errors.go internal/admin/errors_test.go cmd/gateway/main.go web/admin/src/pages/insights/InvestigationBar.tsx web/admin/src/pages/insights/export.test.ts tests/e2e/investigation.spec.js
git commit -m "feat: export reproducible investigations with honest failures" -m "Co-Authored-By: Kimi <noreply@anthropic.com>"
```

---

### Task 13: Standard CI, Embedded UI, Isolated Live E2E, and Release Evidence

**Files:**
- Modify: `.github/workflows/ci.yml`
- Create: `tests/e2e/infrastructure.spec.js`
- Modify: `tests/e2e/investigation.spec.js` only if fixture wiring requires a narrow correction
- Modify: `tests/e2e/global-setup.js`
- Modify: `tests/e2e/global-teardown.js`
- Create: `scripts/test-insights-e2e.sh`
- Create: `internal/admin/ui/investigation_embed_test.go`
- Create: `internal/insights/performance_test.go`
- Modify: `docs/insights-investigation.md`
- Modify: `README.md`
- Modify: `README_CN.md`
- Modify: `web/admin/package.json`, `web/admin/package-lock.json`, `web/admin/vite.config.ts` only if verification requires a final lockfile/configuration correction
- Generated: `internal/admin/ui/dist/**` from `web/admin/dist/**`

**Interfaces:**
- Consumes: all Tasks 1-12; `scripts/test-postgres-isolated.sh`, `POST /admin/api/insights/export`, `ReplayRequest`, `SLOConfig`, and the embedded UI `ui.Handler()`.
- Produces:
  - CI jobs `frontend` and `insights-postgres`, both gated by an expanded `code` path filter; `build-test` keeps the existing Darwin hardware build.
  - `scripts/test-insights-e2e.sh`: starts a disposable loopback gateway and its own test database, sets `FG_BASE` and `FG_CONFIG` to those temporary paths, runs Playwright, stops only its child, and preserves final logs/traces while removing other temporary data.
  - `TestInvestigationEmbeddedAssets`: reads `web/admin/dist/manifest.json`, resolves its `index.html` script/style references, and asserts byte equality with `internal/admin/ui/dist/**`; `ui.Handler()` also returns the current index and every referenced asset with status 200.
  - `TestInsightsQueryPlansPostgres`: an opt-in representative-scale, bounded isolated-PostgreSQL `EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON)` fixture for Search, Compare, latency, SLO, and export, with measured row counts/plans retained in `docs/insights-investigation.md`. No universal latency target is inferred from synthetic results.

- [ ] **Step 1: Build frontend and add failing embedded-asset test**

Build the current frontend before comparing generated assets. `TestInvestigationEmbeddedAssets` hashes each manifest/index-referenced file in both trees and fails on any missing, extra hashed asset, or byte mismatch. It tests generated artifacts, not hand-maintained file names. Run:
```bash
cd web/admin && npm ci && npm run build && cd ../..
go test ./internal/admin/ui -run TestInvestigationEmbeddedAssets -count=1
```
Expected: after adding only the test, FAIL on source/embedded asset mismatch before the generated copy in Step 6. Do not copy assets before observing the mismatch.

- [ ] **Step 2: Scaffold and smoke-test the disposable harness before live behavioral verification**

Implement `scripts/test-insights-e2e.sh` plus Playwright global setup/teardown and one infrastructure-only smoke test that fetches the disposable gateway health endpoint and fake-upstream fixture marker. Create an isolated PostgreSQL database, load the persisted schema, seed deterministic request/anomaly rows, and start a loopback fake upstream. Build a test gateway binary with `go build -o <harness-temp>/gateway ./cmd/gateway` and execute that binary directly with a scrubbed environment containing only required runtime variables; never invoke unmodified `start.sh`, which sources repository `.env`.

Generate a temporary minimal config with `admin.enabled:true`, persistence enabled for the temporary DSN, a reserved loopback port, unique random admin/JWT/master secrets, and temporary runtime/data paths. Do not copy repository `config.yaml` or reuse a live listener. Pass `FUSION_GW_PG_DSN`, `FUSION_GW_CONFIG`, and `FUSION_GW_HEALTH_URL` only to the child; Playwright receives only `FG_BASE`, `FG_CONFIG`, and non-secret test-login material through its controlled harness channel. Global setup/teardown must verify `FG_CONFIG` is inside the harness temporary directory and is not repository config.

The script records PIDs and refuses to stop a foreign listener. Its trap stops only its child gateway/fake upstream, drops only the test database, preserves `test-results` and gateway logs, and removes transient credentials/config/process data. Run `scripts/test-insights-e2e.sh`; Expected: infrastructure smoke test PASS, proving behavioral failures cannot be mistaken for missing-server errors. No production DSN, external inference, deployment, or production replay is permitted.

- [ ] **Step 3: Run the already-authored behavioral E2E specs against the working harness**

Run `scripts/test-insights-e2e.sh` to execute the unified-window/filter spec authored in Task 7, confirmed-replay spec authored in Task 11, and export assertions authored in Task 12. Expected: all behavioral tests PASS against the completed product changes and the infrastructure smoke test also passes. Focused unit and integration tests supplied the RED/GREEN cycles; this live run adds system-level verification, with Step 4 proving the assertions are not vacuous. Record the full output, temporary base URL, and configuration ownership.

- [ ] **Step 4: Prove the live E2E assertions are not vacuous**

Without changing product code, create an uncommitted test-only control patch that intentionally reverses one disposable-harness fixture expectation (for example, require the known true-stream row when the spec filters `is_stream=false`). Run only the affected spec; expected FAIL on the product assertion, with health/setup still passing. Revert only the exact test-only assertion edit and rerun the complete E2E suite; expected PASS. Preserve both outputs as mutation-control evidence. Never revert or overwrite product files to manufacture a failure.

- [ ] **Step 5: Add standard CI jobs**

Extend `code` to include `web/admin/**`, `tests/e2e/**`, `internal/admin/ui/dist/**`, `docs/insights-investigation.md`, and the isolated-test scripts. Add a pinned Node setup with `npm ci` from `web/admin/package-lock.json`, then:
```bash
(cd web/admin && npm test -- --run && npm run build)
go test ./internal/admin/ui -run TestInvestigationEmbeddedAssets -count=1
```
The asset comparison must run after copying `web/admin/dist` to `internal/admin/ui/dist` in that job; do not let CI mutate the source checkout silently—copy first, then `git diff --exit-code -- internal/admin/ui/dist`.

Add `insights-postgres` with a PostgreSQL binary provisioned by the runner, then:
```bash
scripts/test-postgres-isolated.sh go test ./internal/insights ./internal/admin ./internal/persist/pg -count=1
```
This is a required CI job, not a production-DSN opt-in. Keep live Playwright out of shared production CI unless the disposable harness above is the only target.

- [ ] **Step 6: Build, synchronize, and verify embedded UI**

First inspect `web/admin/dist` and `internal/admin/ui/dist`, and confirm the latter is entirely generated output with no hand-maintained file. Synchronize only that generated directory from a fresh empty staging directory, then atomically rename it into place after the staging copy succeeds; this removes stale hashed assets without touching unrelated source. The CI job uses the same generated-directory-only synchronization before its diff check.

Run:
```bash
cd web/admin && npm ci && npm test -- --run && npm run build
cd ../..
go test ./internal/admin/ui -run 'Test(InvestigationEmbeddedAssets|Handler)' -count=1
```
Expected: tests PASS after synchronization, the embedded index/assets match the new source build, and no extra generated bundle remains. Review the generated diff; do not hand-edit bundled files or delete any non-generated directory.

- [ ] **Step 7: Document the investigation contracts and measured limits**

Update `docs/insights-investigation.md`, `README.md`, and `README_CN.md` with the absolute-window URL schema, population definitions, explicit-only SLO configuration and attainment target semantics, recorded versus estimated cost, panel/source states, route evidence, anomaly occurrence time, hardware truncation/partial reports, replay side effects/correlation, NDJSON metadata/terminal records, and the exact isolated PostgreSQL/Vitest/E2E commands. Replace the old read-time pricing description and the legacy export-only documentation; document that legacy `window_hours` export keeps its existing 30-day compatibility cap while new absolute investigations cap at 31 days.

Run `TestInsightsQueryPlansPostgres` under the isolated harness with a documented synthetic representative row count and record Go/PostgreSQL versions, plans, and timings. If a query exceeds its bounded budget, add a measured follow-up before changing indexes or adopting an external analytics platform. If upstream phase timings are absent, retain `not_collected`; do not infer queue/phase values from duration.

- [ ] **Step 8: Run the complete final verification suite**

Run from the isolated worktree:
```bash
gofmt -l internal/insights internal/admin internal/config internal/server internal/store internal/persist/pg cmd/gateway
go vet ./...
bash scripts/check_bare_goroutines.sh
go build ./...
go test ./... -count=1
go test ./... -count=1 -race
scripts/test-postgres-isolated.sh go test ./internal/insights ./internal/admin ./internal/persist/pg -count=1
cd web/admin && npm ci && npm test -- --run && npm run build
cd ../.. && scripts/test-insights-e2e.sh
git diff --check
git status --short
```
Expected: `gofmt -l` prints no files in touched packages; every command exits 0; generated `internal/admin/ui/dist` is committed; temporary databases/processes are removed; only final logs/reports remain. Fix every failure, including pre-existing formatting or unrelated failing tests encountered in touched verification, and record the test that exposed it. No stage/task completion is a deployment or production-validation claim.

- [ ] **Step 9: Commit**

```bash
git add .github/workflows/ci.yml scripts/test-insights-e2e.sh tests/e2e/infrastructure.spec.js tests/e2e/global-setup.js tests/e2e/global-teardown.js internal/admin/ui/investigation_embed_test.go internal/admin/ui/dist internal/insights/performance_test.go docs/insights-investigation.md README.md README_CN.md
```

Before committing, run `git status --short --untracked-files=all` and `git diff --cached --check`; inspect the staged file list and ensure no Playwright reports, traces, videos, temporary configs, credentials, databases, backups, or logs are staged. Add `tests/e2e/investigation.spec.js`, `web/admin/package.json`, `web/admin/package-lock.json`, or `web/admin/vite.config.ts` individually only if this task actually changed them. Stage only intended generated assets under `internal/admin/ui/dist`. Keep final logs/reports outside the commit unless the repository already designates a safe artifact location.

```bash
git commit -m "test: gate trustworthy analytics with isolated end-to-end verification" -m "Co-Authored-By: Kimi <noreply@anthropic.com>"
```

---

## Final Review Gate

A fresh whole-branch reviewer must verify the approved spec, every task diff, all `Ruling:` entries, and the five Review Focus cases before integration. Deliver the review package, full test outputs, UI embedded-asset result, isolated E2E logs, and measured query-plan evidence. Request separate approval for merge and deployment. Production completion requires enabled production behavior plus production verification of real timezone configuration, persistence drops/watermark, collection failures, detector health, representative-retention query plans, upstream timing availability, and billing semantics; none is implied by this plan.
