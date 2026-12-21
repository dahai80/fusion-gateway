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

<!-- FILL:matrix -->

## 2. Failure semantics

<!-- FILL:failure -->

## 3. Correlation coverage

<!-- FILL:correlation -->

## 4. Privacy and authorization

<!-- FILL:privacy -->

## 5. Performance baseline

<!-- FILL:perf -->

## 6. Release gate

<!-- FILL:gate -->

## Verdict

<!-- FILL:verdict -->
