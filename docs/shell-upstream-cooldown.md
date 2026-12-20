---
doc_id: fusion-gateway/design
product: fusion-gateway
class: core
entry: service
doc_type: design
title: { zh: "Shell 上游冷却（离群剔除）", en: "Shell upstream cooldown (outlier ejection)" }
audience: engineer
status: approved
version: 1.0
updated: 2026-12-20
owner: "@dahai"
source_of_truth:
  - docs/shell-upstream-cooldown.md
---

# Shell upstream cooldown (outlier ejection) — #896

## Problem

The shell proxy (`/shell/<id>/`) forwards to each module's declared upstream on
every request. A module whose process died, whose port changed, or whose
upstream returns persistent 5xx keeps taxing every request: full dial attempt,
transport timeout (up to the transport's dial/header budget), then a 502/503.
The health poller marks the module unreachable in the menu, but the proxy
plane keeps paying the failure cost on every navigation and API call.

Envoy answers this with outlier detection; LiteLLM with a per-deployment
`cooldown_time`. This design adds the single-node analog for the shell proxy
plane: after N consecutive failures of one class, eject the upstream for a
cooldown window and fail fast instead of dialing.

## Scope and non-goals

- **In scope**: the shell proxy plane only (`internal/shell/proxy.go`
  upstreams — dynamic registrations, static `web_shell.modules` entries, and
  ext-endpoint overrides). The main inference routing engine keeps its own
  per-backend `gobreaker` circuit breakers; nothing there changes.
- **Non-goal**: cluster-wide ejection sharing, half-open probes, adaptive
  thresholds. Single node, deterministic counters only.
- The health poller is deliberately NOT the recovery signal: ejection expires
  by wall clock only, keeping the behavior deterministic. The poller keeps
  recording registry health independently.

## Config

```yaml
web_shell:
  upstream_cooldown:
    enabled: true           # default false — opt-in, existing behavior unchanged
    failure_threshold: 3    # consecutive failures of one class before ejection
    cooldown_seconds: 60    # ejection window
```

Defaults when `enabled: true` and a value is unset: `failure_threshold: 3`,
`cooldown_seconds: 60`. `failure_threshold: 1` means the first failure cools
the upstream. Validation clamps both to positive values when enabled.

## Failure classes

| Class        | Detected at        | Signal                                                   |
|--------------|--------------------|----------------------------------------------------------|
| connect_fail | ReverseProxy ErrorHandler | transport error before a response status exists   |
| timeout      | ReverseProxy ErrorHandler | `os.IsTimeout(err)` / `errors.Is(err, context.DeadlineExceeded)` with no status |
| server_error | ReverseProxy ModifyResponse | upstream responded with status >= 500         |

A streak counts consecutive failures of the same class for the same upstream
URL. Any response with status < 500 that reached the client resets the
upstream's counters (the process is alive and answering). A different failure
class starts a new streak — per-class streaks keep a flapping upstream from
being ejected by a mixed failure pattern it does not deterministically own.

## Ejection semantics

- Keyed by upstream URL, not module id: the ext-endpoint override (#256) can
  route one module to two upstreams, and one dying upstream must not cool the
  other.
- On the threshold-th consecutive same-class failure: `ejectedUntil = now +
  cooldown_seconds`, WARN `shell proxy upstream ejected` with module, class,
  streak, window.
- While ejected: requests short-circuit to a structured 503 envelope
  (`backend_cooldown`, retryable=true) before any dial. The envelope carries
  the remaining cooldown seconds so clients can back off deterministically.
- After expiry the next request dials normally; the first success resets all
  counters and logs INFO `shell proxy upstream recovered`. A failure during
  the post-expiry request counts toward a fresh streak.
- All state lives in one mutex-guarded map set on the Proxy (same pattern as
  `SetRevokedChecker`); the proxy's hot path takes it once per request.

## Testing

Failure-class classification (unit, synthetic errors), streak
threshold/reclass behavior, ejection short-circuit (no dial observed),
post-expiry recovery log, counter reset on success — table-driven in
`internal/shell/cooldown_test.go` against httptest upstreams, mirroring the
existing proxy test style.
