---
doc_id: fusion-gateway/guide
product: fusion-gateway
class: core
entry: service
doc_type: guide
title: { zh: "多节点 Master Chat 委托实施计划", en: "Multi-Node Master Chat Delegation Implementation Plan" }
audience: engineer
status: draft
version: 0.9.257
updated: 2026-12-18
owner: "@dahai"
source_of_truth:
    - docs/superpowers/plans/2026-12-17-master-chat-delegation.md
---

# Multi-Node Master Chat Delegation Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Route default Master-mode cluster chat through fusion-multi-nodes Master with one scheduler, one generation attempt, complete contract-v1 field forwarding, correct DTOs, model inventory, and OpenAI-compatible streaming.

**Architecture:** Add a dedicated single-attempt Master chat provider and a discovery interface that exposes it. In default Master mode the router selects the cluster backend without selecting a concrete node; the server obtains the Master provider directly. Standalone cluster selection, explicit local-strategy opt-out, embeddings, rerank, and legacy completions retain their existing paths.

**Tech Stack:** Go, `net/http`, `httptest`, existing adapter SSE parser, existing router and server interfaces.

**Spec:** `docs/superpowers/specs/2026-12-17-master-chat-delegation-design.md`

**Tracking:** Gateway #868 and #119. Upstream fusion-multi-nodes #179 and #180 were fixed by merged PRs #181 and #182 and verified at v0.20.27.

## Global Constraints

- No GPU use, model loading, model downloads, or live inference while performance testing is active.
- Only CPU-only Go tests, HTTP fixtures, compile checks, vet, and race tests are permitted.
- The user authorized `fusion-multi-nodes` changes on 2026-12-18. Upstream #179/#180 are closed by merged PRs #181/#182; no duplicate implementation is needed. Any new upstream defect requires reproduction and an isolated TDD fix.
- Default delegation applies only to `cluster.mode=master` with `ignore_strategy=false`.
- One generation attempt per request: no Master-pool failover and no `RetryChat` for `ClusterBackend`.
- Typed request mapping prevents silent loss of v1 fields; Master rejects unknown fields with HTTP 422.
- Preserve standalone, explicit opt-out, embedding, rerank, and legacy completion behavior.
- English-only code comments, logs, tests, documentation, commits, issues, and PR content.
- Tests and PR completion do not establish production completion. Real-model verification is deferred until GPU contention is cleared.

## Review Focus

- Unsupported fields hidden in non-nil empty containers must not trigger false rejection; tests distinguish absent, empty, and populated values.
- Nil `temperature`, `max_tokens`, and `top_p` must remain omitted rather than becoming Master defaults encoded as zero; provider mapping tests pin this.
- Cancellation during a blocked SSE read must close the body and release Master in-flight accounting; streaming tests cover cancellation and backpressure.
- An HTTP error or malformed stream must never select a second Master or trigger gateway retry; two-Master and server tests count requests.
- Draining nodes and empty producer summaries must not be treated as healthy capacity or fabricated load metrics; producer-shaped DTO tests pin zero values and drain filtering.

---

### Task 1: Producer-shaped DTO compatibility

**Files:**
- Modify: `internal/cluster/master_client.go`
- Modify: `internal/cluster/discovery.go`
- Modify: `internal/cluster/master_strategy_test.go`
- Modify: `internal/cluster/master_pool_test.go` where fixtures require matching interfaces

**Interfaces:**
- Produces: `MasterNodeInfo` fields for `node_id`, `hostname`, `ip_address`, `port`, `status`, `role`, `total_memory_gb`, `available_memory_gb`, `cpu_cores`, `gpu_cores`, `device_model`, `uma_size_gb`, `active_tasks`, `max_tasks`, `score`, `last_heartbeat`, `draining`, `supervisor_available`, `drivers`, `resident`.
- Produces: `MasterRoutingSummary` fields for `strategy`, `node_count`, `avg_score`, `min_score`, `max_score`, `avg_uma_used`, `avg_cpu_percent`, `avg_queue_len`, `avg_net_rtt_ms`.
- Produces: node conversion that builds `Node.Address` from `ip_address` and `port`, maps available memory/load from real fields, and excludes `draining` nodes from healthy selection.

- [ ] **Step 1: Write failing producer-shaped JSON tests**

Replace synthetic node/summary payloads with literal JSON matching Master `_node_to_resp` and `LoadRouter.get_cluster_load_summary`. Assert decoded addresses, memory, active-task load, summary metrics, real strategy names, and that `online + draining=true` is not healthy. Include the empty summary `{"node_count":0,"avg_score":0}`.

- [ ] **Step 2: Verify RED**

Run: `go test ./internal/cluster -run 'TestMaster.*Producer|TestDiscovery.*Draining' -count=1`
Expected: failures showing missing fields, zero values, or a draining node treated as healthy.

- [ ] **Step 3: Implement minimal DTO and conversion changes**

Update only Master DTO tags/types, node conversion, summary mapping, and drain health logic. Keep existing standalone selector algorithms unchanged. Update old fixtures to producer JSON rather than serializing the consumer DTO.

- [ ] **Step 4: Verify GREEN and package regressions**

Run: `go test ./internal/cluster -count=1`
Expected: PASS; no synthetic-contract failures remain.

- [ ] **Step 5: Commit checkpoint**

```bash
git add internal/cluster/master_client.go internal/cluster/discovery.go internal/cluster/master_strategy_test.go internal/cluster/master_pool_test.go
git commit -m "fix: align cluster DTOs with Master responses"
```

### Task 2: Single-attempt Master provider

**Files:**
- Create: `internal/cluster/master_provider.go`
- Create: `internal/cluster/master_provider_test.go`
- Modify: `internal/cluster/master_pool.go`
- Modify: `internal/adapter/openai_compatible.go` only if a shared exported SSE helper is necessary; otherwise implement a cluster-local parser using identical semantics

**Interfaces:**
- Produces: `type MasterChatProvider struct` implementing `adapter.Provider` chat and streaming methods.
- Produces: a constructor accepting one selected `MasterAPI` endpoint/client, shared token, and routing timeouts; unsupported `Provider` operations return explicit unsupported-capability errors.
- Produces: `func (p *masterPool) ChatProvider() (adapter.Provider, func(), error)` or equivalent single-selection lease; release is idempotent and stream release occurs only after body completion.
- Consumes: `adapter.ChatRequest`, `adapter.ChatResponse`, and `adapter.StreamChunk`.

- [ ] **Step 1: Write failing request-contract tests**

Use `httptest.Server` to assert `POST /v1/chat/completions`, bearer authentication, native messages, and JSON mapping for `model`, `messages`, `temperature`, `max_tokens`, `stream`, `extra.top_p`, populated `tools`, `tool_choice`, `stop`, `response_format`, `grammar`, `grammar_backend`, `adapters`, and supported `stream_options`. Assert nil numeric fields and absent or empty optional containers are omitted. Keep an HTTP 422 fixture proving that Master rejects unknown request fields rather than silently discarding them.

- [ ] **Step 2: Verify RED**

Run: `go test ./internal/cluster -run 'TestMasterProvider.*Request' -count=1`
Expected: compile failure for the missing provider, then behavioral failures after the minimal scaffold exists; no production implementation before the failing test.

- [ ] **Step 3: Implement request validation and mapping**

Define a Master-specific outbound DTO with pointer numeric fields and `omitempty`. Map only the supported typed contract-v1 fields, omitting nil numbers and empty optional containers. Preserve Master validation errors, including HTTP 422 for unknown fields.

- [ ] **Step 4: Verify request-contract GREEN**

Run: `go test ./internal/cluster -run 'TestMasterProvider.*Request' -count=1`
Expected: PASS for every supported typed field, including absent, empty, and populated optional values.

- [ ] **Step 5: Write failing response, SSE, and cancellation tests**

Assert non-stream JSON preserves native message content and usage. SSE fixtures assert `Raw`, token/content deltas, usage, `[DONE]`, blocked-channel backpressure, malformed data errors, cancellation while reading, and response body closure. Assert HTTP 429/502 and decode failures return errors.

- [ ] **Step 6: Verify RED**

Run: `go test ./internal/cluster -run 'TestMasterProvider.*(Response|Stream|Cancel)' -count=1`
Expected: failures for unimplemented response/stream behavior.

- [ ] **Step 7: Implement response and SSE behavior**

Use a streaming HTTP client with no total timeout and preserve response-header timeout. Add cancellation-triggered body close and context-aware channel sends matching `openai_compatible.go`. Never replay after errors.

- [ ] **Step 8: Write failing single-attempt pool tests**

Configure two Masters. Make the selected Master fail at connection, HTTP status, non-stream decode, and mid-stream. Assert exactly one total generation request and no request to the other Master. Hold a stream open and assert in-flight remains one until the body finishes or is cancelled; double release must not make it negative.

- [ ] **Step 9: Verify RED, implement single-attempt lease, verify GREEN**

Run before implementation: `go test ./internal/cluster -run 'TestMasterPool.*(SingleAttempt|StreamLease)' -count=1`
Implement selection and lease release without using `MasterAPI.run` failover. Run the same command plus `go test ./internal/cluster -count=1`; expected PASS.

- [ ] **Step 10: Commit checkpoint**

```bash
git add internal/cluster/master_provider.go internal/cluster/master_provider_test.go internal/cluster/master_pool.go internal/adapter/openai_compatible.go
git commit -m "feat: add single-attempt Master chat provider"
```

### Task 3: Router delegation without node preselection

**Files:**
- Locate and modify the existing `ClusterSelector` implementation/adapter file
- Modify: `internal/router/engine.go`
- Modify: `internal/cluster/discovery.go`
- Modify: relevant router test files and test doubles

**Interfaces:**
- Produces: `ClusterSelector.MasterDelegated() bool` or `DelegatesChatToMaster() bool`, true only for Master mode with `ignore_strategy=false` and an available Master endpoint.
- Produces: default Master decision `{Backend: ClusterBackend, NodeID: ""}` without calling `SelectNodeByModel`.
- Preserves: standalone and explicit local-strategy decisions with concrete `NodeID` values.

- [ ] **Step 1: Write failing router tests**

Use a selector spy that fails the test if `SelectNodeByModel` is called. Assert default Master mode returns `ClusterBackend` with empty `NodeID`; assert standalone and opt-out still call the existing selector. Cover no available Master, existing breaker behavior, and model-gated routing without bypassing unrelated local/cloud policy.

- [ ] **Step 2: Verify RED**

Run: `go test ./internal/router -run 'Test.*MasterDelegat' -count=1`
Expected: current code calls `SelectNodeByModel` and returns a concrete node or no route.

- [ ] **Step 3: Implement the narrow delegation branch**

Add the interface capability and an early default-Master branch in `tryClusterLocked`. Do not change `tryLocalClusterHALocked`, standalone selection, embedding selection, or fallback scoring beyond what is required to represent an empty NodeID.

- [ ] **Step 4: Verify router and cluster GREEN**

Run: `go test ./internal/router ./internal/cluster -count=1`
Expected: PASS, including all existing routing tests.

- [ ] **Step 5: Commit checkpoint**

```bash
git add internal/router internal/cluster
git commit -m "fix: delegate Master-mode chat without node preselection"
```

### Task 4: Server wiring and non-idempotent retry exclusion

**Files:**
- Modify: `internal/server/server.go`
- Modify: `internal/server/chat_handlers.go`
- Modify: `internal/server/server_test.go` and focused chat-handler tests

**Interfaces:**
- Consumes: Task 2 single-attempt Master provider/lease and Task 3 empty-NodeID delegation decision.
- Produces: discovery access to a Master chat provider without requiring `GetNode`.
- Produces: `ClusterBackend` excluded from `middleware.RetryChat` for both Master-delegated and direct cluster generation.
- Preserves: direct-node provider construction for concrete `NodeID` decisions.

- [ ] **Step 1: Write failing server delegation tests**

Replace or strengthen `TestChatCompletions_ClusterNodeFoundProvider` so it asserts status and upstream request count/body. Add a default Master test where concrete-node lookup fails if called; assert only Master `/v1/chat/completions` receives the request. Add standalone coverage proving concrete-node behavior remains.

- [ ] **Step 2: Verify RED**

Run: `go test ./internal/server -run 'TestChatCompletions_.*Cluster|TestChatCompletions_.*Master' -count=1`
Expected: current server requires `GetNode(decision.NodeID)` and cannot construct the Master provider.

- [ ] **Step 3: Implement provider selection and stream lease cleanup**

Extend the existing server discovery interface minimally. For empty NodeID obtain the Master provider; for concrete NodeID keep `NewClusterNodeProvider`. Ensure non-stream release runs after completion and stream release runs after the stream is fully consumed or cancelled.

- [ ] **Step 4: Write failing retry regression tests**

Configure retry count greater than one and a Master/Cluster upstream that fails after receiving one request. Assert exactly one upstream generation attempt for non-stream chat and stream establishment. Keep a cloud retry control test proving cloud behavior is unchanged.

- [ ] **Step 5: Verify RED, implement retry exclusion, verify server GREEN**

Run before implementation: `go test ./internal/server -run 'Test.*Cluster.*Retry' -count=1`
Change the retry condition to cloud backends only, preserving structured-schema behavior. Then run `go test ./internal/server -count=1`; expected PASS.

- [ ] **Step 6: Commit checkpoint**

```bash
git add internal/server
git commit -m "fix: wire Master chat without generation replay"
```

### Task 5: Documentation and CPU-only verification

**Files:**
- Modify: `README.md` and/or existing cluster configuration documentation only where behavior/config claims change
- Modify: `config.example.yaml` if the existing Master example is misleading for the supported path
- Modify: `docs/superpowers/specs/2026-12-17-master-chat-delegation-design.md` only to record implementation deviations, if any
- Keep this plan with the branch

- [ ] **Step 1: Add documentation assertions as review checks**

Document default delegation versus `ignore_strategy=true`, supported contract-v1 fields, Master-side HTTP 422 behavior for unknown fields, no replay semantics, model inventory, and the resolved upstream changes in #179/#180. Do not claim Master delegation for embeddings, rerank, or legacy completions. Tenant quota rollout remains incomplete until `security.trusted_identity_headers=true` is enabled and verified upstream.

- [ ] **Step 2: Run focused CPU-only tests**

Run: `go test ./internal/cluster ./internal/router ./internal/server ./internal/adapter -count=1`
Expected: PASS with no model or GPU service access.

- [ ] **Step 3: Run full CPU-only verification**

Run: `go test ./... -count=1` and `go vet ./...`
Expected: all packages PASS and vet exits zero. Investigate and fix every failure, including unrelated failures.

- [ ] **Step 4: Run race verification**

Run: `go test -race ./... -count=1`
Expected: PASS with no race reports. This remains CPU-only and must not start model integration fixtures.

- [ ] **Step 5: Inspect the final diff and repository state**

Run: `git diff --check origin/main...HEAD`, `git status --short`, and review changed files.
Expected: no whitespace errors, no process data, no credentials, no sibling changes, and no accidental generated artifacts.

- [ ] **Step 6: Commit documentation and verification checkpoint**

```bash
git add README.md config.example.yaml docs/superpowers
git commit -m "docs: define supported Master chat delegation contract"
```

- [ ] **Step 7: Push and create PR after code review**

Create an English PR linking #868 and #119, listing test evidence and explicitly stating: CPU-only verification; real-model and production verification deferred; upstream #179/#180 were fixed by merged PRs #181/#182 and verified at v0.20.27. Check CI and investigate every failure. Do not merge or deploy during GPU performance testing.

## Deferred Production Gate

After performance testing finishes and GPU use is explicitly cleared:

1. Start an isolated integration environment without disturbing the performance environment.
2. Load a real model through fusion-mlx; use `https://hf-mirror.com` if a download is required.
3. Verify non-stream and SSE requests traverse Gateway, Master, Agent, and fusion-mlx exactly once.
4. Verify contract-v1 fields reach the inference boundary, unknown fields return Master HTTP 422, and errors do not replay generation.
5. Enable and verify `security.trusted_identity_headers=true`, authenticated tenant identity, quota limits, and tenant-slot release across the real deployment.
6. Capture logs, clean process data, and retain only final evidence and logs.
7. Deploy through the normal release process and verify the running production configuration. Only then report production completion.
