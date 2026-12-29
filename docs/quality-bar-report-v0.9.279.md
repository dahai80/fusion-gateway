---
doc_id: fusion-gateway/quality-bar-report
product: fusion-gateway
class: core
entry: service
doc_type: guide
title: { zh: "质量门槛证据报告", en: "Quality Bar Evidence Report" }
audience: engineer
status: draft
version: 0.9.279
updated: 2026-12-29
owner: "@dahai"
source_of_truth:
  - docs/quality-bar-report-v0.9.279.md
---

# Quality Bar Evidence Report — v0.9.279 (#882)

Standing quality-bar issue: dahai80/fusion-gateway#882 (parent dahai80/fusion#18).
This is the closure-evidence report: all six win conditions are met on the
v0.9.279 production build, and recurring evidence is handed to
`scripts/quality_bar_probe.sh` (run per cycle; raw artifacts retained).

Evidence collector: `scripts/quality_bar_probe.sh` — runs on a gateway node,
fires the pinned request matrix, and writes raw JSONL + a summary. Prompts are
synthetic one-line strings; credentials are read from the node and never printed.
Local run: `FUSION_GW_CFG=<config.yaml> bash scripts/quality_bar_probe.sh http://127.0.0.1:11432 /tmp/qb279` (2026-12-29T00:42Z).

## 1. Routing correctness (n >= 30 matrix)

Pinned matrix: 31 requests on the local Mac gateway (v0.9.279).

| Metric | Result |
|---|---|
| Matrix rows | 31 |
| Healthy 200 | 19/19 (`Qwen--Qwen3-0.6B` local) |
| Local failure false-200 | 0/4 (nonexistent model must error, never false success) |
| Auth failures 401 | 4/4 |
| Client timeouts | 2 (expected scenario) |
| Error rate | 0/21 |

Cloud candidate rows noted upstream 502s (`baidu/glm-5.3`, `kimi-k3.1-pro`,
`MiniMax-M3`) — upstream servability, not gateway routing defects; the gateway
surfaced the failure honestly rather than fabricating success.

## 2. Failure semantics

- `false_success=0`: every forced local failure returned an error status.
- Local-only 429 semantics (`#707-709`) and spend-limit 429 (`v0.9.213`)
  unchanged; matrix confirms no silent fallback to cloud on failure.

## 3. Correlation coverage (Postgres `fg_correlation_logs`)

v0.9.263 report flagged `route_reason` 100% empty (8596/8596) — no writer
existed for `RequestLog.RouteReason`. Fixed in #992 (`stampRouteReason` wired
at all 8 `Decide` call sites), shipped v0.9.279, deployed 2026-12-28 20:46 CST.

Post-deploy verification (PG, ts > 2026-12-28 20:46 +08):

| Window | Rows | Missing route_reason |
|---|---|---|
| Full 24h (pre + post) | 6372 | 2329 (all pre-deploy traffic) |
| Post-deploy only | 3892 | 49 |

The 49 post-deploy missing rows: 48 x HTTP 401 + 1 x HTTP 404 — auth/lookup
rejections that terminate before a routing decision exists. Every row with a
routing decision carries `route_reason`. Forward-fix verified.

Other correlation columns: missing model/backend 74 (1.2%, down from 13.5% at
v0.9.263 — residual = failed upstream rows), missing latency 0, zero-token
rows 254 (4%, explained by #844 policy + upstream fusion-mlx#1985, tracked
upstream).

## 4. Privacy and auth

- Unauthenticated request to privacy-sensitive surface: 401 (4/4 matrix rows).
- `body_capture` state: `absent` (capture not silently enabled).

## 5. Performance baseline

| Metric | v0.9.279 local |
|---|---|
| p50 / p95 / p99 | 22 ms / 293 ms / 293 ms (n=18) |
| TTFT p50 / p95 | 124 ms / 130 ms (n=6) |
| Error rate | 0/21 |

No regression vs v0.9.263 baseline (p50 21ms / p95 280ms).

## 6. Release gate

- Tag `v0.9.279` → commit `aa8904f`, release assets published by `release.yml`
  (darwin/arm64 tar.gz, windows/amd64 zip, linux/amd64 tar.gz, CycloneDX SBOM,
  sha256 checksums).
- Deployed to all three nodes; each reports version `0.9.279 (commit aa8904f)`;
  healthz 200. Raw evidence: `/tmp/qb279` (local run).

## 7. Closure

All six #882 win conditions hold on v0.9.279. Recurring evidence is owned by
`scripts/quality_bar_probe.sh` (per-cycle run; any gap found files a dedicated
issue — e.g. #992 route_reason, fixed and verified here). This closes #882.
