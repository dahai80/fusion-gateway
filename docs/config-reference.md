---
doc_id: fusion-gateway/config-reference
product: fusion-gateway
class: core
entry: service
doc_type: config-reference
title: { zh: "fusion-gateway 配置参考", en: "fusion-gateway configuration reference" }
audience: engineer
status: draft
version: 0.9.20
updated: 2026-12-16
owner: "@dahai"
source_of_truth:
  - config.example.yaml
  - README.md
  - start.sh
---

# fusion-gateway 配置参考（Configuration Reference）

主配置 `config.yaml`（启动参数 `--config` 指定）；完整字段与注释见 `config.example.yaml`（42K 全量参考）。密钥放 `.env`（git-ignored），viper 支持环境变量覆盖。热更新：`hot_reload.enabled: true`（fsnotify，500ms 防抖），配置版本化快照。

## 顶层键（config.example.yaml 顺序）

| 键 | 说明 |
|---|---|
| `server` | host/port（默认 :11432）、fusion-mlx auto_start、graceful_shutdown_timeout 30s、enable_pprof、persistence（PostgreSQL，需 `FUSION_GW_PG_DSN`） |
| `encryption` | at-rest AES-256 主密钥（`FG_ENCRYPTION_MASTER_KEY`） |
| `auth` | master_key、api_keys、accept_backend_keys（默认关） |
| `identity` | fusion-identity 控制面（默认关） |
| `routing` | mode local\|cloud\|hybrid、token_threshold 8000、local_priority 内存配比、熔断/限流/重试/fallback 与 overflow（cost_ceiling + cooldown） |
| `cache` | LRU/Redis 响应缓存 |
| `pii` | PII 处理 |
| `cloud_routing` | 云端策略：latency\|cost\|weight\|least-busy\|round-robin |
| `backends` | 逐供应商：base_url/api_key[_env]/timeout（本地默认 300s，云端 30s）；fusion-mlx 需 api_key + `negotiation.route_header: X-Fusion-Route` |
| `hardware` | 采集间隔 2s、mlx_metrics.url |
| `tokenizer` / `observability` / `cors` | 分词、Prometheus + OTel、跨域 |
| `hot_reload` | 热更新开关与防抖 |
| `cluster` / `realtime` / `admin` | 集群、实时、admin（jwt_secret 必填） |
| `store` | memory\|redis，data_dir 磁盘持久化 |
| `usage_alerts` / `mcp` / `browser` / `web_shell` / `service_routes` / `auth_portal` / `try_quota` | 用量告警、MCP、浏览器调度、web-shell、服务路由、认证门户、试用配额 |

## Empty-model default health (#857)

For an empty request model only, `routing.default_model` is resolved against `models.aliases` and `models.supply`. A cloud sibling with a successful content/tool-call response and accepted terminal finish in the last 15 minutes outranks an unverified configured default. Recent evidence is in-memory and expires; no evidence preserves the configured default. An arbitrary unverified sibling is never selected, and a cloud default never switches to a local provider. If every available eligible sibling recently failed, resolution returns HTTP 503 with error code `default_model_unavailable`. Explicit model selections remain fail-visible and never use this fallback.

`routing.fallback.model_mapping` changes only the upstream wire model. Route-health identity retains the resolved canonical model, including native Anthropic and OpenAI-compatible `/v1/messages` paths. Empty responses, `length`/`max_tokens` truncation, stream errors, and canceled contexts do not count as healthy completion.

## No-local-provider cloud-breaker behavior (#857)

When a cloud circuit breaker is open, the router may fall back to the local `fusion-mlx` provider **only if that provider is actually wired and ready**. Nodes without a `fusion-mlx` backend (pure cloud-only Linux nodes) never fall back to a nonexistent local provider: the cloud decision is preserved and the request fails visibly with the upstream cloud error. `pool.GetFusionMLX()` returning nil marks the local provider as unavailable; `router.SetLocalProviderAvailable(false)` is wired at startup and on every hot reload.

## Role aliases and model capabilities (#858/#859)

`roles` and `model_capabilities` are raw-YAML namespaces loaded and validated at startup and on hot reload. Role candidates use qualified model IDs; `mlx-community/...` role/helper candidates bind deterministically to the lexicographically first configured `fusion-mlx` backend. `roles.<role>.overrides` is keyed by authenticated tenant ID, never client-supplied identity headers. Constraints include `requires_json_schema`, `supports_image_input`, `max_tokens`, `context_window`, and `web_grounding`.

`model_capabilities` declares per-model `supports_json_schema`, `supports_json_object`, `supports_grammar`, `structured_output_backend` (`openai`, `xgrammar`, `outlines`, `gbnf`, or `prompt_only`), `repair_model`, and role-constraint metadata. Advertise grammar backends only after backend verification. An optional source-model `repair_model` selects the centralized helper used after invalid prompt-only output; it must resolve to another configured model without cycles. Role selection and helper repair preserve API-key allowlists, backend access, shell tenant policy, privacy, PII, and token-budget enforcement. Invalid or unknown roles/backends fail validation visibly.

Structured output uses at most two provider attempts across retry, helper repair, and role failover. Structured streaming is rejected before dispatch. See README “Role aliases and structured output” for example configuration and response contracts.

## 环境变量覆盖

| 变量 | 说明 |
|---|---|
| `FUSION_GATEWAY_PORT` | 端口覆盖 |
| `FUSION_MLX_URL` | fusion-mlx 地址覆盖 |
| `FG_MASTER_KEY` | master key |
| `FG_ENCRYPTION_MASTER_KEY` | at-rest 加密主密钥 |
| `FG_ADMIN_JWT_SECRET` | admin JWT 密钥 |
| `FUSION_GW_PG_DSN` | `persistence.enabled: true` 时必填，缺失拒绝启动 |

## 约束与注意事项

- config.Load 启动即拒绝占位密钥（`fg-*`、`*-change-me`、`your-*-key`）。
- `persistence.enabled` 翻转经热更新无效，必须重启。
- `start.sh` 启动及蓝绿 handover 前用 `--check-config` 严格只读预检活动配置：重复键等错误直接显示键名和行号并 exit 78，不恢复、不隔离、不刷新 `config.yaml.lastgood`。正常服务启动及热重载才从 last-good 恢复损坏文件，并将其隔离为 `config.yaml.corrupt-<timestamp>`。
- 容器部署用 `config.container.yaml`（auth 关、0.0.0.0），生产切勿原样上公网。
