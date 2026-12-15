---
doc_id: fusion-gateway/guide
product: fusion-gateway
class: core
entry: service
doc_type: guide
title: { zh: "OpenAI 流式用量修复设计", en: "Authoritative OpenAI Stream Usage Hotfix" }
audience: engineer
status: draft
version: 0.9.245
updated: 2026-12-15
owner: "@dahai"
source_of_truth:
  - docs/superpowers/specs/2026-12-15-authoritative-stream-usage-design.md
---
# Authoritative OpenAI Stream Usage Hotfix

## Problem

Gateway v0.9.245 emits both upstream usage and a synthesized usage frame. A real local-only Qwen3-0.6B-4bit-fused stream produced upstream prompt/completion/total counts of `30/3/33`, then gateway counts of `10/3/13`. A last-frame consumer undercounts. The same synthesized frame can appear on an incomplete stream.

## Approach

Keep OpenAI SSE framing. Buffer the upstream usage-only frame until upstream clean termination; emit it at most once immediately before `[DONE]`. Preserve the provider's payload and details, including cache and reasoning fields when provided. Do not fill absent fields from the admission budget or token estimates. Timeout, cancellation, malformed or missing usage, and incomplete upstream termination do not produce an exact usage frame. Preserve legacy `[DONE]` and native Anthropic semantics; do not add public frame types or retries.

For the known-compatible MLX path, request upstream usage on a copy of the request when the gateway feature is enabled or the caller requests it. Keep downstream policy separate: `routing.stream.terminator_usage=false` suppresses the usage-only frame unless the caller asks for it. Do not force the option on other providers whose capability is unverified. Resumable streams append usage and `[DONE]` before finalizing the replay buffer, even after the original client leaves.

## Alternatives

- Disable the feature: fails to remove the duplicate for callers explicitly requesting usage.
- Change wire schema or implement the durable attempt ledger first: unnecessary for correcting incorrect counts and changes the client contract. Gateway #844 stays open for durable settlement, reconciliation with fusion-mlx #1985, and Cowork integration.

## Exit criteria

Regression tests cover the live duplicate shape, usage-disabled clients, provider fields, interrupted streams, and replay after disconnect. The released patch must be enabled and healthy on local macOS, tx-sh and fusion-vps, with a real loaded-model local-only SSE comparison proving one matching terminal frame. Do not claim the ledger, all-provider coverage, or the accounting SLO from this hotfix.
