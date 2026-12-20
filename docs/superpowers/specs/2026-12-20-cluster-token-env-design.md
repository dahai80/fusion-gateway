---
doc_id: fusion-gateway/guide
product: fusion-gateway
class: core
entry: service
doc_type: guide
title: { zh: "集群令牌环境变量绑定设计", en: "Cluster Token Environment Binding" }
audience: engineer
status: draft
version: 0.9.20
updated: 2026-12-20
owner: "@dahai"
source_of_truth:
    - docs/superpowers/specs/2026-12-20-cluster-token-env-design.md
---

# Cluster Token Environment Binding

Issue: #904.

## Intent

Allow authenticated Gateway-to-Master delegation without storing the cluster shared token in YAML.

## Approaches

- Use the existing `bindSecretEnv` pattern for `cluster.master.shared_token` and `FUSION_CLUSTER_TOKEN`. This matches other deployment secrets and fusion-multi-node's token source. Selected.
- Rely on `AutomaticEnv` or place the token in YAML. Rejected: nested-key behavior is unsupported here, and the secret must remain outside YAML.
- Add a new secret loader or file reference. Rejected as unnecessary for one existing secret.

## Design

Bind `FUSION_CLUSTER_TOKEN` on initial configuration load and reload. Preserve the file value when the environment variable is absent. Tests use only a non-secret fixture token. No routing or default configuration changes. Document the operator-facing override in the README environment table and beside `shared_token` in the example configuration.

## Constraints

No GPU activity. No `fusion-multi-nodes` edits. Production deployment follows review and merge; do not claim activation while Gateway remains standalone.
