---
doc_id: fusion-gateway/task-settlement
product: fusion-gateway
class: core
entry: service
doc_type: api-reference
title: { zh: "任务身份与用量结算", en: "Task identity and usage settlement" }
audience: engineer
status: draft
version: 1.0.0
updated: 2026-12-31
owner: "@dahai"
source_of_truth:
  - internal/taskidentity/identity.go
  - internal/server/task_context.go
  - internal/cost/tracker.go
---
# Task identity and usage settlement (FP-002)

## HTTP task identity

`POST /v1/chat/completions`, `POST /v1/messages`, and `POST /v1/responses` accept `X-Fusion-Task-Identity: task.identity.v1`. The bearer or API key must be the actual Gateway master credential or an authenticated key named in `correlation.trusted_task_keys`. A v1 call also requires an authenticated team binding. Gateway derives `organization_id` from that binding, which can come from Identity; a request header cannot set it. These correlation IDs do not grant access.

| Field | Header | Required |
|---|---|---|
| `task_id` | `X-Fusion-Task-Id` | Yes |
| `work_item_id` | `X-Fusion-Work-Item-Id` (legacy `X-Fusion-Work-Item`) | Yes |
| `attempt_id` | `X-Fusion-Attempt-Id` | Yes |
| `idempotency_key` | `X-Fusion-Idempotency-Key` | Yes; stable per logical model-call settlement, not per job |
| `workspace_id` | `X-Fusion-Workspace-Id` | When known |
| `project_id` | `X-Fusion-Project-Id` | When known |
| `agent_id` | `X-Fusion-Agent-Id` | When known; identifies the executing agent version, not its display name |
| `session_id` | `X-Fusion-Session-Id` | When known; never inferred from the work item |
| `trace_id` | `X-Fusion-Trace-Id` (legacy `X-Fusion-Trace`) | When known |
| `request_id` | `X-Request-ID` | The Gateway generates a request ID if the caller omits it |

Synthetic request headers (besides the authenticated credential):

```http
X-Fusion-Task-Identity: task.identity.v1
X-Fusion-Task-Id: task-27
X-Fusion-Work-Item-Id: work-6
X-Fusion-Attempt-Id: attempt-4
X-Fusion-Idempotency-Key: model-call-2
X-Fusion-Session-Id: session-8
X-Fusion-Trace-Id: trace-23
```

A trusted legacy caller can continue sending `X-Fusion-Work-Item` with optional `X-Fusion-Attempt-Id`, `X-Fusion-Idempotency-Key`, `X-Fusion-Arm`, `X-Fusion-Agent` and `X-Fusion-Brain-Mode`. The latter two remain legacy labels. A blank, repeated, conflicting, or malformed identity header or an unknown version is rejected (`400 invalid_input`). Untrusted declarations are rejected before dispatch (`403 denied`) rather than silently becoming unattributed inference. Requests carrying only ordinary project, session or trace metadata do not declare task execution. The task policy header, where supported, remains a separate control.

## Settlement and replay

Gateway attaches `task.identity.v1` as `task` in internal cost records with `schema: usage.settlement.v1`. The current Harness Unix socket has no authenticated producer ingress. Gateway sends only legacy `pre_llm` and `post_llm` payloads on that socket, with unchanged `trace_context` and without `schema` or `task_identity`. Harness treats those events as legacy/unverified even when Gateway internally settled a v1 request.

For an accepted v1 settlement, the legacy socket's `post_llm.request_id` is a stable `gw-task-v1:` delivery key derived from the authenticated organization, task, work item, and idempotency key. Organizations can reuse the same `X-Request-ID` without merging their socket deliveries. Legacy and ordinary `post_llm` IDs starting with `gw-task-v1:` or `gw-legacy:` are escaped by prepending `gw-legacy:`; other legacy delivery IDs are unchanged. Neither mapping changes the public HTTP request ID, internal task identity, or `pre_llm.request_id`, and neither authenticates the legacy payload or its labels.

The future authenticated `post_llm` envelope adds top-level `schema: usage.settlement.v1` and `task_identity` with `schema: task.identity.v1`. Its nested `request_id` must match the outer request ID, not the translated legacy delivery key. The [synthetic fixture](../internal/server/testdata/task-settlement-v1.json) includes the provider, model, and normalized usage (`prompt_total` includes cached prompt tokens). The fixture is never sent on the socket. Authenticated Gateway-to-Harness ingress and live verification are required before enabling versioned writes.

The scope is `(organization_id, task_id, work_item_id, idempotency_key)`; a teamless legacy key uses its authenticated key namespace, not a fabricated organization. The fingerprint includes metered token splits, provider backend, model, and task attribution, excluding the per-delivery request ID. Exact replay publishes no additional usage. A conflicting replay is rejected from settlement, quarantined, and logged; neither outcome adds a task-budget settlement or a Harness usage event. Native non-streaming Messages aggregates that end without an upstream `message_stop` return `502` for v1 and do not settle the call, so a completed retry can settle it. Legacy aggregate responses are unchanged. The logical key is not a request replay cache and is not a way to retrieve an earlier response. Issue a new logical key for a new model call.

Task budgets keep v1 organization/task/work-item balances separate from legacy work-item balances in memory and in the durable journal. Existing legacy journal keys stay unchanged. New compaction snapshots use a reserved attempt ID unique to each task, retaining the existing settle record format so an older reader can replay the totals. Settlement deduplication is process-local and bounded to 100,000 admitted keys. Existing keys still deduplicate at capacity; new keys are accounted without deduplication and generate a warning. This contract does not make cross-process or restart settlement guarantees. Reconciliation is follow-up scope (FP-026).
