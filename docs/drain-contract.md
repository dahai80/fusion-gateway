---
doc_id: fusion-gateway/guide
product: fusion-gateway
class: core
entry: service
doc_type: guide
title: { zh: "优雅关停 drain 契约", en: "Gateway drain contract" }
audience: engineer
status: draft
version: 0.9.228
updated: 2026-12-08
owner: "@dahai"
source_of_truth:
  - docs/drain-contract.md
---

# Gateway drain contract (#798)

Authoritative answer for `fusion-cli up` / `fusion doctor` (fusion-cli v0.5.0)
and any external orchestrator: how graceful shutdown is triggered, what
happens after the trigger, and how to observe it. Facts below are pinned to
code as of v0.9.227.

## 1. Trigger: supervisor-mediated signal ONLY

The drain is triggered exclusively by **POSIX signals**: `SIGTERM` or
`SIGINT` (`cmd/gateway/main.go`, `signal.Notify(quit, SIGINT, SIGTERM)`).

- There is **no HTTP endpoint** that starts a drain. Do not look for one,
  do not add one to the CLI.
- The intended path for orchestrated shutdown is **fusion-supervisor**:
  `fusion-sv stop fusion-gateway` / `fusion-sv restart` send the signal to
  the managed process. The CLI stays fully out of gateway internals — send
  signals only via the supervisor (preferred), or directly to the gateway
  PID when the supervisor is not in the loop.
- On launchd-managed hosts, `launchctl bootout` also lands as SIGTERM
  (supervisor #107 D1).

## 2. Behavior after trigger (F7 shutdown order)

Sequence in `cmd/gateway/main.go` after the signal arrives:

1. `srv.SetDraining()` — flips the drain flag FIRST, before anything else.
2. `srv.Shutdown(ctx)` — stops accepting new connections; waits for
   in-flight requests to finish. The window is `server.graceful_shutdown_timeout`
   (seconds, config knob), falling back to **30s** when unset or <= 0
   (`defaultShutdownDrainTimeout`).
3. Only after the HTTP drain: local inference backend stop (`autoStopLocal`,
   gated by #141 auto-start ownership), then cluster discovery stop.
   Dependents drain before the upstream they depend on.
4. Drain timeout is **degraded, not fatal** (#208): if in-flight requests
   exceed the window, the gateway logs which handlers were still active
   (`LogActiveRequests`), runs the remaining cleanup, and exits 0.
   One slow request must never turn a restart into a crash-loop.

MCP and SSE/WS pump listeners drain BEFORE the main HTTP listener
(F7 ordering: in-flight outbound calls finish while the main drain still
flushes client responses).

## 3. Observability: poll /readyz, do not sleep

The moment the signal is received, `/healthz` and `/readyz` answer
**503** with `{"status":"draining"}` (`internal/server/drain.go`, #449).
`/livez` deliberately stays 200 — the process is alive and finishing work.

CLI recipe for `fusion up` reverse-order shutdown:

    while readyz == 503 {"status":"draining"} and pid alive: sleep small
    wait for process exit (supervisor reports stopped)

i.e. wait for `/readyz` to flip to 503 (drain started), then wait for the
process/supervisor to report exit. No fixed sleeps.

Blue-green restarts (#776, `FUSION_GW_HANDOVER=1`) are supervisor-driven:
the replacement boots while the old process still drains behind
SO_REUSEPORT; the same /readyz observation applies to the old process.

## Acceptance

This section is the citable contract for the fusion-cli design
(`architecture/fusion-cli-up-doctor-bench-plan-1208.md`): trigger =
supervisor-mediated SIGTERM only; post-trigger behavior = stop-accept,
drain in-flight, clean exit with a bounded window; observation =
/readyz 503 {"status":"draining"}.
