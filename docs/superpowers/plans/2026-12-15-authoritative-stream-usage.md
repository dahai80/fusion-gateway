---
doc_id: fusion-gateway/guide
product: fusion-gateway
class: core
entry: service
doc_type: guide
title: { zh: "权威流式用量实施计划", en: "Authoritative Stream Usage Implementation Plan" }
audience: engineer
status: draft
version: 0.9.245
updated: 2026-12-15
owner: "@dahai"
source_of_truth:
  - docs/superpowers/plans/2026-12-15-authoritative-stream-usage.md
---
# Authoritative Stream Usage Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox syntax for tracking.

**Goal:** Emit at most one authoritative OpenAI SSE usage frame before `[DONE]`, including on replay.

**Architecture:** Plain and resumable handlers use a shared per-stream terminal usage accumulator; the replay buffer is finalized after terminal frames are appended. The known-compatible MLX request gets `include_usage=true` only on an upstream copy, without changing downstream policy.

**Tech Stack:** Go, `net/http`, existing OpenAI adapters and replay buffer, GitHub Actions.

**Spec:** [Authoritative OpenAI Stream Usage Hotfix](../specs/2026-12-15-authoritative-stream-usage-design.md).

## Global Constraints

Keep OpenAI SSE framing. Preserve legacy `[DONE]` and native Anthropic semantics; do not add public frame types or retries. Do not fill absent fields from the admission budget or token estimates. `routing.stream.terminator_usage=false` suppresses the usage-only frame unless the caller asks for it. Do not force the option on other providers whose capability is unverified. Gateway #844 stays open for durable settlement, reconciliation with fusion-mlx #1985, and Cowork integration.

## Review Focus

- Real raw MLX final frame: preserve unmodeled cache/reasoning and vendor fields without emitting a synthetic second frame.
- Finish reason followed by usage and then bare EOF: OpenAI wire path must not treat EOF as explicit `[DONE]`.
- Cumulative usage: consume internal usage-only snapshots and never sum them into the terminal frame; conflicting terminal candidates are inconclusive.
- Kill switch: explicit caller intent wins; do not mutate the request or add automatic usage options to unverified providers.
- Replay client disconnect: terminal usage and `[DONE]` must be readable by a replay waiter before it observes finalization.

---

### Task 1: Correct live and replay usage

**Files:** Modify `internal/server/chat_handlers.go`, `internal/server/stream_resume.go`, `internal/server/stream_terminator_844_test.go`, `internal/adapter/openai_compatible.go`, `internal/adapter/provider.go`, `internal/config/config.go`, `README.md`, `config.example.yaml`; create `internal/server/stream_usage.go`.

**Interfaces:** `streamTerminalUsage.observe(chunk adapter.StreamChunk) bool` consumes usage-only chunks and keeps at most one validated post-finish candidate. `streamTerminalUsage.frame(clean bool) []byte` returns nil without a verified candidate. `streamChatWithUsage(ctx context.Context, provider adapter.Provider, req *adapter.ChatRequest, enabled, local bool) (<-chan adapter.StreamChunk, error)` dispatches with usage enabled on a request copy for typed MLX and the configured local `fusion-mlx` provider. The upstream sentinel carries `UsageUnreliable` if decoding skipped a malformed frame.

- [ ] **Write regression tests.** `Test844_TerminatorAuthoritative` feeds a raw successful finish, final raw `30/3/33` usage and explicit sentinel; assert one usage frame, preserved raw details, and one `[DONE]`. `Test844_TerminatorIncomplete` asserts zero usage for no usage, bare EOF, and conflicting candidates. `Test844_TerminatorKillSwitch` tests upstream usage with feature off and both caller options. `Test844_TerminatorUpstreamRequest` checks the MLX copy and an unchanged unverified provider. `Test844_TerminatorReplayAfterDisconnect` asserts exactly one usage and `[DONE]` buffered before finalization.
- [ ] **Verify red.** Run `go test ./internal/server -run '^Test844_' -count=1`; expect duplicate/wrong-count and incomplete/replay assertions to fail against v0.9.245.
- [ ] **Implement.** Use `streamTerminalUsage` in each forwarding loop. A wire OpenAI usage candidate is a usage-only chunk after a successful finish; require explicit upstream `[DONE]`, nonnegative explicit prompt/completion/total and consistent sum. Never synthesize usage after EOF, cancellation or watchdog. Keep non-usage chunks verbatim and native/bridged Anthropic semantics intact. Preserve existing nonterminal telemetry and do not use it as exact usage. Request usage on the MLX copy at both dispatch sites. Recognize upstream `[DONE]` in both resume loops; append local usage and one `[DONE]` before `MarkFinalized`, regardless of live-client write status. Add metadata-only logs for unavailable or ambiguous expected terminal usage.
- [ ] **Verify green and document.** Run `go test ./internal/server -run 'Test844_|Resume|Anthropic' -count=1`, `go build ./...`, `go vet ./...`, and `bash scripts/check_bare_goroutines.sh`; all pass. Update documented behavior from always synthesized to authoritative when available.
- [ ] **Review, commit and release.** Review the implementation before opening a non-closing PR linked to #844. After CI and merge, use the next free patch tag. Verify three-platform assets, deployed version and health across all three nodes, and compare a real local-only gateway stream to MLX on the same loaded model with the flag enabled. Record evidence on #844 without closing the broader contract.
