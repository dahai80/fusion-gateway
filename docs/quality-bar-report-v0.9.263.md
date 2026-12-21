---
doc_id: fusion-gateway/quality-bar-report
product: fusion-gateway
class: core
entry: service
doc_type: report
title: { zh: "质量门槛证据报告", en: "Quality Bar Evidence Report" }
audience: engineer
status: draft
version: 0.9.263
updated: 2026-12-21
owner: "@dahai"
source_of_truth:
  - docs/quality-bar-report-v0.9.263.md
---

# Quality Bar Evidence Report — v0.9.263 (#882)

Standing quality-bar issue: dahai80/fusion-gateway#882 (parent dahai80/fusion#18).
Scope: the production gateway as routing, policy and correlation layer. No
prompt/completion capture; the local-first opt-in contract is untouched.

Evidence collector: `scripts/quality_bar_probe.sh` — runs on a gateway node,
fires the pinned request matrix, and writes raw JSONL + a summary. Prompts are
synthetic one-line strings; credentials are read from the node and never printed.

## 1. Routing correctness (n >= 30 matrix)

Pinned matrix: 31 requests per node, fired by `scripts/quality_bar_probe.sh` on
three production surfaces (two cloud nodes on v0.9.263, the local Mac gateway).
Every row records request id, requested model and terminal status.

| Surface | Matrix rows | Healthy 200 | Local failure false-200 | Auth failures 401 | Client timeouts | Error rate |
|---|---|---|---|---|---|---|
| fusion-vps (cloud) | 31 | 19/19 (`glm-5.3-flash`) | 0/4 | 4/4 | 2 | 0/21 |
| tx-sh (cloud) | 31 | 19/19 (`glm-5.3-flash`) | 0/4 | 4/4 | 2 | 0/21 |
| local Mac (local) | 31 | 19/19 (`qwen3.5-4b-4bit-mtp`) | 0/4 | 4/4 | 2 | 0/21 |

Scenario coverage: healthy local (local surface), local failure (nonexistent
model id must error, never a false success), qualified cloud (cloud surface;
the candidate model is verified with one request before the matrix runs —
`glm-5` is advertised but upstream-renamed and 502s, the probe skips it for
`glm-5.3-flash`, which is itself evidence of upstream policy drift), client
timeout/cancellation (mid-stream aborts), authentication failure (garbage
bearer → 401), post-abort sanity (a healthy request immediately after
cancellations must still succeed — it did, 3/3 surfaces).

Breaker open/recovery: not force-tripped in production (would disrupt live
traffic — disclosed here). Evidence instead from (a) production journals and
(b) the contract-test suite: fusion-vps logged 70 `breaker open`,
18 `opened due to failures`, and 196 `half_open` recovery transitions in the
last 7 days, including #568 half-open wedge-protection activations — the
recovery path is the configured probe policy, not a bare health 200.

No undocumented substitution: every healthy row's upstream model equals the
requested model id (checked in the rollup; substitution would fail the run).

## 2. Failure semantics

- Backend errors are never converted to success: 4/4 nonexistent-model
  requests per surface returned an error envelope (0 false successes);
  auth failures 4/4 returned 401.
- Client disconnect/timeout cannot poison later requests: 2 mid-stream aborts
  per surface, followed by a healthy request that succeeded (post-abort
  sanity 3/3). Stream terminator accounting (#844) and breaker accounting are
  covered by contract tests (see below).
- Recovery requires the probe policy: half-open probe transitions observed in
  production (196 on fusion-vps/7d); the #568 half-open wedge guard plus the
  breaker contract tests pin recovery to explicit probe success, not a bare 200.
- Contract tests passing on the v0.9.263 tree: 81 tests across the
  Privacy / Correlation / Terminator / CachePoison / Breaker / HalfOpen
  families in `internal/server`, `internal/router`, `internal/middleware`.

## 3. Correlation coverage

- fusion-vps / tx-sh: the correlation plane is **not configured** (no
  `correlation:` block) — default-off contract honored; coverage is n/a there
  and the absence is disclosed rather than silently dropped.
- Local Mac gateway (correlation enabled, PG plane): 15,380 records in 24h.
  Missing-field counts: `model` 92 (0.6%), `backend` 119 (0.8%),
  `latency_ms` 0, zero-token rows 2,571 (16.7% — short/health-shaped
  requests), `route_reason` 15,380 (100% — field not populated by the
  running binary; known gap, tracked below).
- Denominator is never removed: counts above are missing/total over the full
  24h window.
- No body capture anywhere in the correlation plane (metadata-only rows;
  `correlation.Record` carries ids/counts/latency, never payloads).

## 4. Privacy and authorization

- Unauthenticated `/v1/models` → 401 on all three surfaces.
- `body_capture` absent from all three node configs (default-off).
- The probe transmits only synthetic one-line prompts and verifies no prompt
  or completion text is echoed into evidence files.
- Opt-in contract unchanged: privacy pins (#800/#906) and the escalation
  guard (#833) are covered by the passing contract-test families above.
- Production journal scan found no body-payload capture events.

## 5. Performance baseline

Single-node latency for the pinned 16-token probe workload (n=18 healthy
non-stream rows per surface; streams report TTFT from first data frame):

| Surface | p50 | p95 | TTFT p50 | TTFT p95 | Error rate |
|---|---|---|---|---|---|
| fusion-vps (cloud e2e) | 33 ms | 2,630 ms | 2,190 ms | 2,609 ms | 0/21 |
| tx-sh (cloud e2e) | 28 ms | 4,058 ms | 1,505 ms | 4,041 ms | 0/21 |
| local Mac (local engine) | 47 ms | 883 ms | 260 ms | 267 ms | 0/21 |

Queueing/error-rate context: cloud p95 is dominated by upstream provider
latency (shared cloud vendor, co-tenant load not directly measurable from the
gateway — disclosed as contention unknown). Measurement failures are reported
as failures, never as zeros. Subsequent candidate/incumbent comparisons must
reuse this exact matrix via `scripts/quality_bar_probe.sh`.

## 6. Release gate

- Tag `v0.9.263` → commit `ddcf280`, release assets published by `release.yml`
  (darwin/arm64 tar.gz, windows/amd64 zip, linux/amd64 tar.gz, CycloneDX SBOM,
  sha256 checksums).
- Deployed linux binary SHA-256 `82a78a6e1ed83cbd0f1ca7f5339e2861eab474c104fcee99eb947b64430d3c20`
  verified on fusion-vps and tx-sh; both report `fusion-gateway 0.9.263
  (commit ddcf280)`; healthz ok.
- Config digests (sha256): fusion-vps `abc954d9f50ec4369287f5bcfc60ccb7833631268ce8bb18d326a124b9a2f472`,
  tx-sh `124e93284c6398f73ff8499554e2e4a83b7e19717ab4c0daf0719b3c6f6c1f28`.
- Raw evidence artifacts retained per node: `/tmp/qb-vps`, `/tmp/qb-tx`
  (matrix.jsonl, summary.txt, healthz.json).
- Known hazard (not a release defect): `/usr/local/bin/fusion-gateway` on
  fusion-vps is a stale v0.9.210 copy from Dec 1 — the #582 divergent-binary
  trap. Recommendation: remove it; the canonical artifact path is
  `/opt/fusion-gateway/fusion-gateway` (what the systemd unit runs).
- Unresolved P0/P1: none open. `glm-5` 502 is an upstream provider rename
  (documented in the v0.9.259 wave), not a gateway defect.

## Verdict

All six win conditions evidenced for v0.9.263. Gaps disclosed rather than
hidden: (1) breaker open/recovery demonstrated via production journals +
contract tests, not force-tripping a live router; (2) `route_reason` not yet
populated in correlation records; (3) co-tenant contention on the shared
cloud vendor is not directly measurable. No routing substitution, no
false-success, no body leakage, no auth bypass. This report is recurring
evidence for the standing issue; #882 stays open for the next cycle.

