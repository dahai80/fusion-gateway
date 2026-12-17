---
doc_id: fusion-gateway/guide
product: fusion-gateway
class: core
entry: service
doc_type: guide
title: { zh: "令牌公平调度实施计划", en: "Token-Fair Local Dispatch Implementation Plan" }
audience: engineer
status: draft
version: 0.9.248
updated: 2026-12-16
owner: "@dahai"
source_of_truth:
  - docs/superpowers/plans/2026-12-16-token-fair-dispatch.md
---
# Token-Fair Local Dispatch Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:executing-plans. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Add bounded, work-conserving weighted token-fair ordering to admitted local work, with shared replica accounting and an auditable shadow-to-enforced rollout.

**Architecture:** Reuse existing RPM/TPM/concurrency/KV admission, then enqueue local work once at the fair-dispatch point; do not hold a second local-slot lease while waiting. One Redis Lua-owned queue per fairness group holds globally ordered bounded waiters, active leases and shared capacity, and atomically selects/charges the winning request. The in-memory ledger is the single-process/shadow counterpart. Shadow observes a separate virtual-service ledger without mutating enforced debt. Enforced mode fails closed when shared queue state is unavailable.

**Tech Stack:** Go, existing Redis client/miniredis, Prometheus, existing server/router tests.

**Spec:** GitHub issue dahai80/fusion-gateway#847, current acceptance contract.

## Global Constraints

- Keep existing RPM/TPM, concurrency and KV admission; no second limiter.
- Never charge `max_tokens`; never sum cumulative output samples.
- Stable tenant identity prevents key churn from clearing debt.
- Queue and tenant state must stay bounded; idle capacity remains work-conserving.
- Enforced mode is never silently downgraded to shadow or per-replica accounting.
- Preserve the #844 single-authoritative-usage contract; incomplete usage remains visible.
- This gateway scheduler does not claim VTC continuous-batch fairness bounds.

## Review Focus

- Timeout versus dispatch commit: no leaked or double-released slots; covered by queue race tests.
- Monotonic cumulative output: regression and duplicate samples charge zero; covered by ledger tests.
- Replica spread: independent queues expose remote candidates and one shared active-capacity limit; atomic selection alone is insufficient.
- Reload/shadow fallback: stale ledger failures are visible and enforced stays fail-closed; covered by acquisition tests.
- Identity churn: stable team IDs preserve debt across rotated API keys; TTL expires only inactive zero-debt state.
- Idle lifecycle: production idle lifting/TTL runs and stops before Redis client closure; covered by engine worker tests.

---

### Task 1: Token Accounting and Weighted Selection

**Files:**
- Create: `internal/router/fair_queue.go`
- Create: `internal/router/fair_queue_test.go`

- [ ] Write failing tests for weighted normalized service, cumulative deltas, idle-return lifting, work conservation and bounded identity state.
- [ ] Run `go -C /private/tmp/fg-all-fixes test ./internal/router/ -run TestFair -count=1` and verify missing-feature failure.
- [ ] Implement the minimum deterministic ledger and queue primitives.
- [ ] Re-run router tests with the race detector.

### Task 2: Real Queue and Usage Wiring

**Files:**
- Modify: `internal/config/config.go`
- Modify: `internal/router/engine.go`
- Modify: `internal/server/chat_handlers.go`
- Modify: `internal/server/anthropic_messages.go`
- Create: `internal/server/fair_dispatch.go`
- Test: corresponding config/router/server tests.

- [ ] Write failing acquisition, cap/deadline, shadow/enforced, reload and cumulative-usage tests.
- [ ] Verify RED on the new tests.
- [ ] Add `routing.fair_queue` configuration and wire leases at existing local slot acquisition. Settle partial/terminal usage without changing #844 frames.
- [ ] Verify all modified-package tests with race detection.

### Task 3: Shared Replica State and Observability

**Files:**
- Create: `internal/router/fair_redis.go`
- Create: `internal/router/fair_redis_test.go`
- Modify: `internal/observability/metrics.go`
- Modify: `cmd/gateway/main.go` only if reload ownership requires it.

- [ ] Write failing two-replica miniredis tests and enforced-unavailable tests.
- [ ] Verify RED.
- [ ] Implement atomic shared queue ownership, globally ordered waiter records, shared active capacity and explicit local/shared health; add shadow-divergence metrics and audited fallback.
- [ ] Verify package tests with race detection.

### Task 4: Measured Rollout and Release Integration

**Files:**
- Create: `scripts/fair_queue_replay.go` or the repo-conventional equivalent.
- Modify: `docs/config-reference.md`, `docs/architecture.md`, `CHANGELOG.md`.

- [ ] Replay mixed-cost noisy-neighbor and two-backlogged-tenant workloads; preregister measured tolerance before enforced run.
- [ ] Run real Apple Silicon MLX shadow measurement without restarting the user's gateway process; use a separate owned test process/port.
- [ ] Run repo build, vet, bare-goroutine gate, full race suite and CI.
- [ ] Deploy shadow, inspect divergence, then enable enforced on an approved non-local production node and measure. Do not claim production completion if this gate is not reached.
- [ ] Merge verified changes and publish the next patch only after re-checking open issues and tags.

## Open Evidence Gates

- MLX #1985 partial usage contract remains upstream; gateway must account only samples actually supplied and mark incomplete settlement.
- Production config/credential changes are not implied by implementation; enforced rollout requires an approved production change.
- Local gateway process PID 64070 must remain untouched.
