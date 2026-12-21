---
doc_id: fusion-gateway/guide
product: fusion-gateway
class: core
entry: service
doc_type: guide
title: { zh: "集群令牌环境变量绑定实施计划", en: "Cluster Token Environment Binding Implementation Plan" }
audience: engineer
status: draft
version: 0.9.20
updated: 2026-12-20
owner: "@dahai"
source_of_truth:
    - docs/superpowers/plans/2026-12-20-cluster-token-env.md
---

# Cluster Token Environment Binding Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Support `FUSION_CLUSTER_TOKEN` for `cluster.master.shared_token` without YAML secret storage.

**Architecture:** Reuse `bindSecretEnv`, which is shared by initial load and reload. Add focused load/reload regression tests.

**Tech Stack:** Go, Viper, Go tests.

**Spec:** `docs/superpowers/specs/2026-12-20-cluster-token-env-design.md`

## Global Constraints

CPU-only tests. No GPU/model activity. English code and logs. No `fusion-multi-nodes` edits. Preserve existing configuration fallback.

## Review Focus

An unset environment variable must preserve the existing YAML token. An empty YAML token must accept a fixture environment token on load and reload.

---

### Task 1: Bind the cluster token environment variable

**Files:**
- Modify: `internal/config/config.go`
- Create: `internal/config/cluster_token_env_test.go`

**Interfaces:**
- Consumes: `Load(path string)`, `Reload(path string)`, `Config.Cluster.Master.SharedToken`.
- Produces: no public API change.

- [ ] **Step 1: Write failing tests**

Create tests using existing config test helpers or a minimal valid config fixture. `TestClusterMasterSharedTokenEnvLoad` asserts that `FUSION_CLUSTER_TOKEN=cluster-token-fixture` overrides an empty YAML token. `TestClusterMasterSharedTokenEnvReload` asserts the same through `Reload`. `TestClusterMasterSharedTokenFileFallback` asserts an unset environment preserves the YAML token.

- [ ] **Step 2: Verify RED**

Run: `go test ./internal/config -run ClusterMasterSharedToken -count=1`
Expected: load/reload environment assertions fail; file fallback passes.

- [ ] **Step 3: Add the minimal binding**

Add `v.BindEnv("cluster.master.shared_token", "FUSION_CLUSTER_TOKEN")` to `bindSecretEnv`.

- [ ] **Step 4: Verify GREEN**

Run: `go test ./internal/config -run ClusterMasterSharedToken -count=1`
Expected: PASS.

- [ ] **Step 5: Run complete verification**

Run: `go test ./... -count=1` and `go vet ./...`.
Expected: exit 0 for both.

- [ ] **Step 6: Commit**

```bash
git add internal/config/config.go internal/config/cluster_token_env_test.go docs/superpowers/specs/2026-12-20-cluster-token-env-design.md docs/superpowers/plans/2026-12-20-cluster-token-env.md
git commit -m "fix: bind cluster token environment variable"
```
