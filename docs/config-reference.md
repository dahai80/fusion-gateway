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
| `hardware` | 采集间隔 2s、mlx_metrics.url；`mlx_metrics.api_key` 需带 fusion-mlx management scope（仅推理 key 会在 /metrics 上持续 401，gateway 侧已按 #984 节流为每 60s 一条并附 suppressed 计数） |
| `tokenizer` / `observability` / `cors` | 分词、Prometheus + OTel、跨域 |
| `hot_reload` | 热更新开关与防抖 |
| `cluster` / `realtime` / `admin` | 集群、实时、admin（jwt_secret 必填） |
| `store` | memory\|redis，data_dir 磁盘持久化 |
| `usage_alerts` / `mcp` / `browser` / `web_shell` / `service_routes` / `auth_portal` / `try_quota` | 用量告警、MCP、浏览器调度、web-shell、服务路由、认证门户、试用配额 |
| `try_quota`（#999 扩展） | 访客计量：`guest_secret`（HMAC 共享密钥，空=访客面关闭）+ `guest_budget`（`anon:<uuid>` 子预算，0=回落 daily_token_budget）+ `sub_budgets`（静态 per-sub 预算映射）。解析顺序：admin override > `sub_budgets` > 访客预算 > 全局默认。合同详见 docs/try-quota-funnel.md |
| `factory_ai` | #949 factory-ai 回环控制面上游：`base_url`（仅允许 127.0.0.1/::1/localhost，validate 拒绝远程地址）+ `timeout`；设置后网关挂载 `/factory-ai/*`（JSON-RPC POST 与 stage REST 透传，标准认证中间件 + body 上限），未设置不注册任何路由 |
| `accounting` | #844 精确用量结算日志（`attempt_journal.enabled`，默认关）：结算先 fsync JSONL 再发布到成本台账，崩溃后重启重放 pending 记录；无终止帧的流记零计费 partial，等待权威对账（上游阻塞：fusion-mlx#1985） |
| `shm` | #953 fusion-shm 锚点（默认关）：`enabled` + `socket_path` + `lease_ttl_ms`（默认 3000）。开启后网关创建匿名 POSIX shm 槽位环（video 32×8MB + audio 128×64KB）并通过 UDS SCM_RIGHTS 分发 fd 给本地 worker（Rust core / Python 绑定经 handed-out fd attach）；连接 EOF 自动回收该 worker 的 reader bits |
| `governor` | #952 MemoryGovernor 四档滞回（默认关）：`enabled` + `sample_interval_ms`（500）。L1/L2/L3 内存线 0.72/0.82/0.90、swap 触发（L2 绝对量 2GB / L3 速率 256MB/s）、降档 15s 防抖；进入 L2/L3 时可选 `unload_models_l2` / `unload_models_l3`（调用本地 fusion-mlx admin unload）；tier 发布在 `/metrics` `fusion_gateway_governor_memory_tier` |
| `interrupt` | #951 双层中断分类器（默认关）：`enabled` + `recorder_dir`（按会话 JSONL 录制，可选）。开启后挂载 `POST /gateway/v1/interrupt/classify`（L0 信心/TTS 回声过滤 → L1 规则链 → 仲裁去重 → #946 eventbus epoch 栅栏）；关闭时端点 404 |

## Shell adaptive concurrency (`web_shell.adaptive_concurrency`, #908)

Per-upstream Gradient2 adaptive concurrency for the shell upstream proxy. Default off.

```yaml
web_shell:
    adaptive_concurrency:
        enabled: true
        floor: 4
        ceiling: 32
```

- `enabled` (default `false`): when on, each upstream host gets an independent limit that grows when latency is at/below the recent minimum and shrinks multiplicatively on queueing/latency spikes.
- `floor` (default `1`): minimum in-flight cap per upstream.
- `ceiling` (default `64`): maximum in-flight cap per upstream.
- Exceeding the current limit returns `429` with `Retry-After` instead of queuing inside the gateway, so shell clients can retry against another upstream.

## Privacy-blocked cloud overflow (#906)

When privacy policy pins a request to local-only (`local_only` from an authenticated caller, or taint from a trusted caller), every late local→cloud switch — overflow cooldown pre-divert, non-stream local-failure overflow, stream-establish overflow — re-checks `router.PrivacyCloudAllowed` before dialing cloud. Blocked switches return `429` with `Retry-After: 5` and emit a `cloud_overflow` event with `reason: privacy_blocked`. Cloud is never dialed in this case; requests queue locally per established semantics.

## Empty-model default health (#857)

For an empty request model only, `routing.default_model` is resolved against `models.aliases` and `models.supply`. A cloud sibling with a successful content/tool-call response and accepted terminal finish in the last 15 minutes outranks an unverified configured default. Recent evidence is in-memory and expires; no evidence preserves the configured default. An arbitrary unverified sibling is never selected, and a cloud default never switches to a local provider. If every available eligible sibling recently failed, resolution returns HTTP 503 with error code `default_model_unavailable`. Explicit model selections remain fail-visible and never use this fallback.

`routing.fallback.model_mapping` changes only the upstream wire model. Route-health identity retains the resolved canonical model, including native Anthropic and OpenAI-compatible `/v1/messages` paths. Empty responses, `length`/`max_tokens` truncation, stream errors, and canceled contexts do not count as healthy completion.

## No-local-provider cloud-breaker behavior (#857)

When a cloud circuit breaker is open, the router may fall back to the local `fusion-mlx` provider **only if that provider is actually wired and ready**. Nodes without a `fusion-mlx` backend (pure cloud-only Linux nodes) never fall back to a nonexistent local provider: the cloud decision is preserved and the request fails visibly with the upstream cloud error. `pool.GetFusionMLX()` returning nil marks the local provider as unavailable; `router.SetLocalProviderAvailable(false)` is wired at startup and on every hot reload.

## Token-fair local dispatch (`routing.fair_queue`, #847)

Bounded, work-conserving **weighted token-fair ordering for admitted local work**. It sits after the existing RPM/TPM/concurrency/KV admission — it orders work that already passed admission; it never replaces those limiters.

- **Charge model**: actual prompt tokens charged at dispatch; incremental actual output tokens charged from cumulative engine samples (`max(0, sample - previous)`). `max_tokens` is never charged as consumed work; cumulative samples are never summed.
- **Selection**: min normalized debt (`actual tokens / tenant weight`) with arrival tie-break. Idle return lifts counters weight-normalized; new/expired identities cannot reset debt through churn — positive debt is never TTL-expired, only inactive zero-debt state is reaped (`identity_ttl`).
- **Work conservation**: dispatch happens whenever admissible work and safe local capacity exist; no batching windows.
- **Bounds**: `max_queue` global FIFO, `max_per_tenant` FIFO, `max_tenants` bounded tenant state. Over-cap → HTTP 429 with `Retry-After`; waiter past `queue_timeout` → 429.
- **Shadow mode** (default): observes a separate virtual-service ledger and logs/meters where the fair pick would reorder FCFS (`fusion_gateway_fair_shadow_divergence_total`); admission behavior unchanged. `max_concurrent` defaults to 8 (same as `routing.local_priority.max_concurrent`).
- **Enforced mode**: requires shared Redis (`redis.addr` + `key_prefix`); queue caps, waiter deadlines, and virtual-service counters are shared across gateway replicas — spreading one tenant across replicas cannot multiply its fair share. Accounting failures are fail-closed (visible 429 `accounting_unavailable`, never a silent FCFS downgrade). When fair dispatch is enabled it is the single local wait layer — the #159 tier slot wait is skipped for local backend to avoid double-hold.
- **Metrics** (bounded labels): `fusion_gateway_fair_dispatch_rejections_total{reason=queue_full|tenant_queue_full|timeout|accounting_unavailable}`, `fusion_gateway_fair_shadow_divergence_total`, `fusion_gateway_fair_queue_waiters{mode}`, `fusion_gateway_fair_queue_occupied{mode}`.
- **Non-claim**: gateway-only dispatch ordering cannot provide VTC's per-decode continuous-batch fairness bound.
- **Known limitation**: an active lease whose client process crashes without releasing holds its Redis slot until gateway restart; active-lease heartbeating is deferred.

Surfaces gated: `/v1/chat/completions`, legacy `/v1/completions`, `/v1/messages` (native + bridged). Cloud-fallback output is never charged to the original local lease; cache hits settle with zero output charge.

## Role aliases and model capabilities (#858/#859)

`roles` and `model_capabilities` are raw-YAML namespaces loaded and validated at startup and on hot reload. Role candidates use qualified model IDs; `mlx-community/...` role/helper candidates bind deterministically to the lexicographically first configured `fusion-mlx` backend. `roles.<role>.overrides` is keyed by authenticated tenant ID, never client-supplied identity headers. Constraints include `requires_json_schema`, `supports_image_input`, `max_tokens`, `context_window`, and `web_grounding`.

`model_capabilities` declares per-model `supports_json_schema`, `supports_json_object`, `supports_grammar`, `structured_output_backend` (`openai`, `xgrammar`, `outlines`, `gbnf`, or `prompt_only`), `repair_model`, and role-constraint metadata. Advertise grammar backends only after backend verification. An optional source-model `repair_model` selects the centralized helper used after invalid prompt-only output; it must resolve to another configured model without cycles. Role selection and helper repair preserve API-key allowlists, backend access, shell tenant policy, privacy, PII, and token-budget enforcement. Invalid or unknown roles/backends fail validation visibly.

Structured output uses at most two provider attempts across retry, helper repair, and role failover. Structured streaming is rejected before dispatch. See README “Role aliases and structured output” for example configuration and response contracts.

## Durable task budget (`routing.task_budget.durable`, #950)

Fail-closed, restart-safe enforcement for `routing.task_budget` (#822). Off by default; `durable: true` switches admission from the in-memory check-then-charge ledger to a fsynced reservation journal (`<store.data_dir>/budget_journal.jsonl`, override `journal_path`).

- **Reservation at admit**: each trusted attempt fsyncs a `reserve` record BEFORE forwarding — estimated input tokens + the larger of predicted output and `reservation_tokens` (default 4096). The fsynced reserve itself is the concurrency barrier: concurrent attempts of one `X-Fusion-Work-Item` cannot all pass the ceiling check (exactly-one-admitted; no overspend).
- **Rejection**: a reservation crossing the ceiling applies `hard_action` — `reject_402` releases the reservation and answers `402 task_budget_exceeded` before any upstream call; `fallback_local` keeps the reservation and forces local; `warn_only` keeps it.
- **Settlement**: after the billed response the reservation is replaced by actual usage (`settle` record, idempotent per `X-Fusion-Attempt-Id` — retries without a new attempt id never double-count). Use `X-Fusion-Attempt-Id` on retries for exact idempotency; without it each request reserves under its own request id.
- **Incomplete attempts never settle**: an upstream attempt that ended without a terminal chunk (the #844 incomplete path) keeps its reservation held until reconciliation — over-count, never under-count.
- **Restart safety**: settled spend and open reservations survive restart/crash via journal replay; expired reservations (crashed in-flight attempts) are released lazily after `reservation_ttl_seconds` (default 3600) with a logged reconciliation event. The journal compacts at `journal_max_bytes` (default 16 MiB).
- **Fail-closed on journal loss**: when durable mode is on but the journal cannot be opened or written, admission answers `503 budget_journal_unavailable` — nothing is forwarded unaccounted.
- **Cost reservation**: `reservation_cost_per_1k_usd` (default 0) reserves cost alongside tokens; 0 means the cost ceiling is enforced at settle time only.
- Lifecycle matches `accounting.attempt_journal`: the journal opens once at startup; flipping `durable` via hot-reload does not open a journal mid-run.

## fusion-shm anchor (`shm`, #953)

Opt-in Go anchor for the in-repo `fusion-shm/` Rust crate (slot-arena ring buffer for local media workers). Off by default — zero behavior change.

- `shm.enabled: true` creates an anonymous POSIX shm arena at startup (`shm_open` + ftruncate + mmap + immediate `shm_unlink`; the kernel reclaims once every distributed fd closes) with two pools: video 32×8 MB, audio 128×64 KB.
- `shm.socket_path` (required when enabled) serves a Unix stream socket; a worker connects, sends a 16-byte hello `{ring, worker_id}`, and receives a 64-byte config payload plus the arena fd as `SCM_RIGHTS` ancillary data.
- `shm.lease_ttl_ms` (default 3000) bounds slot leases; expired reader-less slots are seized with a generation bump (seqlock interception).
- Connection EOF reclaims the worker's reader bits from every descriptor (fail-safe against crashed workers).
- Validation: `enabled` requires `socket_path` and `lease_ttl_ms > 0`. Lifecycle matches `accounting.attempt_journal`: the arena opens once at startup; flipping `enabled` via hot-reload does not create an arena mid-run.

## MemoryGovernor (`governor`, #952)

Four-tier memory-pressure state machine (osagent-optim-1226 §6.3). Off by default — zero behavior change.

- Samples every `sample_interval_ms` (default 500): used/total memory ratio, swap footprint + page rate, engine memory-pressure gauges, plus the darwin kernel pressure level (`kern.memorystatus_vm_pressure_level`).
- Tier lines: L1 `memory_ratio_l1` 0.72, L2 0.82 (or swap ≥ `swap_used_bytes_l2` 2GB, or engine pressure ≥ critical), L3 0.90 (or swap rate ≥ `swap_rate_bytes_l3` 256MB/s, or kernel pressure 4).
- Hysteresis: upgrade needs 2 consecutive ticks above the line; any L3 trigger fires immediately. Downgrade requires the lower tier to hold for `downgrade_debounce_ms` (default 15000); a different candidate restarts the streak.
- On entering L2/L3 the governor unloads `unload_models_l2` / `unload_models_l3` from the local fusion-mlx engine via its admin API (opt-in — empty list = observe only).
- Surface: `/metrics` gauge `fusion_gateway_governor_memory_tier` (0–3) + a log line per transition. The fusion-event bus kind for tier transitions is a cross-repo follow-up (fusion-event owns the kind registry).

## LAN GPU Offload (`governor.lan_gpu`, #952)

Tier-aware divert of offloadable workloads to a LAN Ubuntu GPU node. Off by default — zero behavior change.

- Requirements: a `backends:` entry (e.g. `lan-gpu`, type `openai_compatible`, `base_url` pointing at the node) and `governor.lan_gpu.backend_name` naming it. Validation rejects a `backend_name` missing from `backends`.
- Clients tag chat requests with `X-Fusion-Workload: grounding|planner|tts|asr`. Unknown values route unsteered; `asr` is never diverted.
- Divert rules: tier ≥ L2 diverts `planner`/`tts`; tier ≥ L3 diverts `grounding`. Only when the circuit breaker is closed (or half-open canary).
- Breaker (`internal/governor/lan.go`): probes `metrics_url` every `probe_interval_ms` (default 2s) for `num_queue_reqs` and `kv_cache_usage`; unhealthy = fetch error, `num_queue_reqs > max_queue_reqs` (default 6), or `kv_cache_usage > max_kv_cache_usage` (default 0.94). 3 consecutive unhealthy observations open the circuit for `open_cooldown_ms` (default 15s), doubling on each re-open up to `max_backoff_ms` (default 180s). After cooldown the breaker goes half-open: canary traffic is admitted for `canary_ms` (default 30s) and 2 consecutive healthy observations close it; any failure re-opens with doubled backoff.
- Privacy: the lan_gpu backend rides the Cloud side of the #800 allowed set — excluded under `local_only`/tainted pins, allowed otherwise.
- Surface: log lines per breaker transition (`lan_gpu breaker …`); divert decisions carry reason `governor_lan_offload_l2` / `governor_lan_offload_l3`.
## Interrupt classifier (`interrupt`, #951)

Dual-layer voice-interrupt classifier. Off by default — endpoint 404s.

- Pipeline per `POST /gateway/v1/interrupt/classify`: L0 (interim confidence floor + TTS-echo window drop) → L1 rule chain (negation guardrails > isolated hard-stop final-only > confirm agreement/dismiss > speculative interim hard-stop > long-ambiguous escalate) → shared dedup arbiter (fingerprint window 600ms, hard-abort latch, STEER downgrade, APPEND upsert) → #946 eventbus `Session.Interrupt` with epoch fence.
- `recorder_dir` (optional): per-session JSONL decision recording directory, handed to `eventbus.OpenRecorder` when sessions register.
- When disabled the endpoint answers 404 and nothing is classified.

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
- `routing.telemetry` 默认关闭，配置变更需重启。启用后要求 `hardware.mlx_metrics.url` 使用 loopback 地址，按端口读取 `/tmp/fusion-mlx-route-snapshot-<port>.bin` 和 `/tmp/fusion-mlx-route-events-<port>.sock`。`stale_ms` 默认 250；每次路由决策都重验快照时效，过期、无效或缺失时使用已采集的 HTTP 遥测，不在决策热路径同步等待 HTTP。后台采集与 UDS 转换事件负责真实 `/metrics` 回退，不伪造未发布字段。
- `start.sh` 启动及蓝绿 handover 前用 `--check-config` 严格只读预检活动配置：重复键等错误直接显示键名和行号并 exit 78，不恢复、不隔离、不刷新 `config.yaml.lastgood`。正常服务启动及热重载才从 last-good 恢复损坏文件，并将其隔离为 `config.yaml.corrupt-<timestamp>`。
- 容器部署用 `config.container.yaml`（auth 关、0.0.0.0），生产切勿原样上公网。
