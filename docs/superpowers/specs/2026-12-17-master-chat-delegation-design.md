---
doc_id: fusion-gateway/guide
product: fusion-gateway
class: core
entry: service
doc_type: guide
title: { zh: "多节点 Master Chat 委托设计", en: "Multi-Node Master Chat Delegation Design" }
audience: engineer
status: draft
version: 0.9.257
updated: 2026-12-18
owner: "@dahai"
source_of_truth:
    - docs/superpowers/specs/2026-12-17-master-chat-delegation-design.md
---

# Multi-Node Master chat delegation design

Date: 2026-12-17

## Intent

Make `cluster.mode=master` with `ignore_strategy=false` use fusion-multi-nodes Master as the sole chat node selector. Preserve standalone cluster behavior and the explicit local-strategy opt-out.

## Evidence and problem

- Master implements `POST /v1/chat/completions` and calls `select_nodes(ParallelMode.DATA, count=1)`.
- Gateway currently selected a concrete node before constructing `ClusterNodeProvider`.
- Gateway node and routing-summary DTOs do not match Master responses.
- Real strategies (`balanced`, `vram_first`, `locality_first`, `low_latency`) fall through to least-connections.
- fusion-multi-nodes v0.20.27 implements model-aware Master selection and chat contract v1; older Master versions expose a narrower chat request contract.
- Local and Master generation is non-idempotent. A failed generation must not be replayed to another Master or a cloud provider.
- Preserve authenticated tenant and trace headers. Per-tenant Master quota enforcement requires upstream `security.trusted_identity_headers=true`; its default-off state is not a completed production rollout.

## Approaches

1. Correct the DTOs and emulate Master scoring in Gateway. Rejected: creates a second, non-equivalent scheduler and still bypasses the Master chat proxy.
2. Replace only the selected node URL with a Master URL. Rejected: performs two selections and attributes admission and breakers to the wrong node.
3. Delegate chat routing to Master in default Master mode. Selected: one scheduling boundary, standalone mode unchanged, explicit opt-out retained.

## Design

- Add a Master-specific provider for `POST /v1/chat/completions`.
- In default Master mode, the router returns a cluster decision without selecting a concrete node. The server constructs the Master provider directly.
- The Master pool selects one Master for each generation. It never retries another Master after a connection, HTTP, decode, or stream error. Its in-flight count covers the complete stream body lifetime.
- Exclude `ClusterBackend` from `RetryChat` and cloud overflow, matching the existing local non-idempotency rule. Local overflow remains unchanged.
- Parse the real node fields (`ip_address`, `port`, `total_memory_gb`, `available_memory_gb`, `active_tasks`, `draining`) and routing-summary fields (`node_count`, `avg_score`, and related load metrics). Draining nodes are not healthy.
- Keep direct node chat, embeddings, rerank, and legacy completions outside this delegation path. No Master support is claimed for those APIs.
- Preserve authenticated tenant and trace headers, replacing client-supplied tenant values. Per-tenant Master quota enforcement requires upstream `security.trusted_identity_headers=true`; its default-off state is not a completed production rollout.
- In delegation mode, aggregate Master `/v1/models` with an idempotent pool query. Use the bare model `id` for chat requests and `cluster-master` as source metadata, not an unregistered backend pin. Prefer Master attribution during duplicate-id merging so a listed model does not acquire a different provider's request pin. Direct-node opt-out and `routing.mode=local` do not query Master inventory.

## Request contract

Target fusion-multi-nodes v0.20.27 chat contract v1. Map `model`, `messages`, `temperature`, `max_tokens`, `stream`, `extra.top_p`, `tools`, `tool_choice`, `stop`, `response_format`, `grammar`, `grammar_backend`, `adapters`, and `stream_options.include_usage`. Preserve omitted numeric fields and empty optional containers as omitted rather than sending zero or empty values.

Master uses a strict request DTO and rejects unknown fields with HTTP 422. Gateway forwards only the typed fields above; its typed sampling `extra` currently contains only `top_p`, even though Agent accepts additional sampling keys. The v1 response carries `X-Fusion-Chat-Contract: v1`.

## Streaming and errors

Use the existing OpenAI SSE parser so `Raw`, usage, `[DONE]`, backpressure, cancellation, and body-close semantics match other OpenAI-compatible providers. Non-stream responses retain the native message payload. HTTP errors remain errors and never trigger a second generation.

## Upstream compatibility

fusion-multi-nodes #179 and #180 are closed by merged PRs #181 and #182. v0.20.27 supplies model-aware selection, chat contract v1, OpenAI-envelope model inventory, and trusted-tenant quota enforcement. The user authorized separate fusion-multi-nodes work on 2026-12-18; no duplicate implementation is needed. New upstream defects require reproduction and an isolated CPU-only TDD fix. Production quota rollout remains incomplete until its upstream security setting is enabled and verified.

## Verification

- Producer-shaped JSON fixtures prove DTO and draining behavior.
- HTTP fixtures prove v1 request mapping, bearer auth, omitted defaults, unknown-field 422 propagation, non-stream responses, SSE, cancellation, and error propagation.
- Master inventory tests prove envelope decoding, idempotent failover without a generation lease, bare-id request round trip, duplicate attribution, direct-node opt-out, and local-mode isolation.
- Two-Master fixtures prove one generation attempt and stream-lifetime in-flight accounting.
- Router/server tests prove no concrete-node selection and no `RetryChat` or cloud-overflow replay in default Master mode.
- A CPU-only cross-repository fixture runs the real Go provider, real Master HTTP server, real Agent ASGI application, and fake inference backend. It verifies v1 fields at the backend boundary, model inventory, trusted-tenant 403, unknown-field 422, quota 429, stream usage and `[DONE]`, and tenant-slot release. It does not load a model.
- Run focused, full, and race Go suites. A real model integration run is required before production claims; PR/test success alone is not production completion.
