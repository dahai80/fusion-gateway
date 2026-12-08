---
doc_id: fusion-gateway/guide
product: fusion-gateway
class: core
entry: service
doc_type: guide
title: { zh: "混合路由 5 分钟演示", en: "Hybrid routing demo in 5 minutes" }
audience: developer
status: draft
version: 0.9.228
updated: 2026-12-08
owner: "@dahai"
source_of_truth:
  - docs/hybrid-routing-demo.md
---

# Hybrid routing demo (issue #802)

A paste-ready two-config demo for the developer entry path
(fusion-mlx#1929 Path B): watch the gateway send a short task to the local
fusion-mlx backend and a long task to a cloud backend. Log lines below are
excerpted from a live v0.9.228 gateway, not from memory.

## 1. Demo config (hybrid)

Minimal `config.yaml` with one local backend and one cloud backend:

    server:
        port: 11432

    auth:
        enabled: false
        passthrough: true

    backends:
        fusion-mlx:
            type: openai
            base_url: http://127.0.0.1:11434
            enabled: true
        glm-cloud:
            type: anthropic
            base_url: https://<your-cloud-endpoint>
            api_key: ${CLOUD_API_KEY}
            enabled: true

    routing:
        mode: hybrid
        token_threshold: 8000

    cloud_models:
        - glm-5

`routing.mode: hybrid` keeps every rule of the decision chain active;
`token_threshold: 8000` is the default the repo ships with. The gateway
auto-starts fusion-mlx on :11434 (`server.auto_start` in the full
config.yaml).

## 2. Two requests, two backends

Short task (a few hundred tokens of budget) — the router keeps it on the
loaded local model:

    curl -s http://127.0.0.1:11432/v1/chat/completions \
      -H "Content-Type: application/json" \
      -d '{"model":"<a-model-loaded-in-fusion-mlx>","messages":[{"role":"user","content":"Summarize: MLX is Apples array framework."}],"max_tokens":32}'

    time=2026-12-08T16:54:13.987+08:00 level=INFO msg="route decision" model=qwen3.5-4b-4bit backend=local reason=local_exclusive_model input_tokens=10 total_budget=42

Long task (max_tokens pushes the predicted total over the threshold) — the
router diverts to the cloud backend:

    curl -s http://127.0.0.1:11432/v1/chat/completions \
      -H "Content-Type: application/json" \
      -d '{"model":"glm-5","messages":[{"role":"user","content":"Write a long essay about the history of Apple Silicon."}],"max_tokens":12000}'

    time=2026-12-06T23:01:15.742+08:00 level=INFO msg="route decision" model=glm-5 backend=cloud reason=token_budget_exceeded input_tokens=10443 total_budget=14539

Both lines come from `msg="route decision"` in the gateway log
(`logs/gateway.stdout.log` under the install dir). The same excerpt appears
per request — the gateway logs one decision line per chat call.

## 3. Local-only variant

Change one line — `mode: local` pins every request to fusion-mlx, so a
short task completes with the network dropped (unplug / block egress and
rerun the short request; it still answers):

    routing:
        mode: local

`mode: cloud` is the mirror image (everything to the cloud backend).
Cloud-only models under `mode: local` return an explicit error instead of
silently egressing.

## 4. What the router considers

Within `hybrid`, the decision chain evaluates in priority order: loaded
local model for the requested id (`local_exclusive_model`), cloud-allowlist
pin, circuit-breaker state, session affinity, memory-pressure ceilings
(`routing.local_priority.max_system_memory_ratio`,
`max_mlx_memory_ratio`, `swap_page_rate_threshold`), the token budget
(`input + max_tokens` vs `routing.token_threshold`), the predicted
output/input ratio (`routing.output_input_ratio_threshold`), and
concurrency. Full rows: [Configuration reference](README.md#configuration)
(`routing.*` keys) and the chain walk in `internal/router/engine.go`
(`decideLocked`). Every decision also carries a metadata-only routing
receipt on the `X-Fusion-Route-Receipt` response header (gateway#800).

## Verified

All log lines in this doc were captured from a live v0.9.228 gateway on
2026-12-08 (local decision) and 2026-12-06 (cloud decision); do not edit
them from memory — re-run the two requests and re-excerpt.
