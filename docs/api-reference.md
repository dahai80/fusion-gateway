---
doc_id: fusion-gateway/api-reference
product: fusion-gateway
class: core
entry: service
doc_type: api-reference
title: { zh: "fusion-gateway API 参考", en: "fusion-gateway API reference" }
audience: engineer
status: draft
version: 0.9.20
updated: 2026-12-16
owner: "@dahai"
source_of_truth:
  - README.md
  - internal/server/server.go
  - internal/middleware/auth.go
---

# fusion-gateway API 参考（API Reference）

Base URL `http://127.0.0.1:11432`。鉴权：`Authorization: Bearer <key>` 或 `x-api-key` 头；`/healthz` `/readyz` `/livez` `/health` 公开。限流 429 带 `Retry-After` 与 `X-RateLimit-Remaining`。

## 推理端点

| 端点 | 说明 |
|---|---|
| `POST /v1/chat/completions` | OpenAI 兼容对话（SSE 流式支持） |
| `POST /v1/completions` | OpenAI 兼容补全 |
| `POST /v1/embeddings` / `POST /v1/rerank` | 向量与重排 |
| `POST /v1/messages` | Anthropic 原生格式（自动转换） |
| `POST /v1/responses` | OpenAI Responses API（Codex 兼容；翻译到 chat 管线，#957） |
| `POST /v1/solve-stream` | K-12 BNUP SSE |
| `WS /v1/realtime` | 实时语音/流会话 |
| `POST /v1/images/generations` / `audio/transcriptions` / `audio/speech` / `moderations` | 多模态与审核 |
| `/v1/batches*` | 批处理 |

### 可信任务调用（FP-002）

`POST /v1/chat/completions`、`POST /v1/messages` 和 `POST /v1/responses` 接受 `X-Fusion-Task-Identity: task.identity.v1`。调用方需受信且认证主体必须绑定组织；请求头不能指定组织。缺失或无效的必需标识返回 `400 invalid_input`，不可信的任务声明在模型分发前返回 `403 denied`。普通非任务请求保持兼容。请求头、旧别名、用量去重和迁移约束见[任务身份与用量结算契约](task-settlement.md)。

## 模型与运维

| 端点 | 鉴权 | 说明 |
|---|---|---|
| `GET /v1/models` | key | fan-out 本地供应商（单源 3s 超时） |
| `GET /v1/models/{model}/capabilities` | key | Read-only per-model structured-output metadata; model/backend access policy applies (#859) |
| `POST /v1/models/{id}/load` / `unload` | key | 经 model-hub serve 装卸 |
| `POST /v1/admin/models/{name}/load` | admin | 直连 MLX 加载 |
| `GET /v1/hardware` / `GET /stats` / `GET /v1/cost` | key | 硬件/MLX 统计/成本 |
| `GET /v1/usage/report` | key | 逐调用用量台账（`?key=&since=&until=&offset=&limit=`，自带窗口汇总与 /v1/cost 对账）；/v1/cost 与本端点均按最小权限收敛：非特权 key 只能读自己（`?key=<其它 key>` 403），master key 可读任意 key |
| `GET /admin/api/billing/summary` | admin | #633 计费资费概览：牌价、预付套餐目录、各 key 令牌余额、账单额 vs 实际成本毛利视图 |
| `POST /admin/api/billing/topup` | admin | #633 给 key 充值预付令牌余额（`{"key","tokens","order_ref"}`）；未知 key 拒绝 400（防隐形信用）；identity 订单面上线前为手工执行器 |
| `GET /api/fusion_cli_profile`（别名 `/api/claude_cli_profile`） | key | #973 fusion-code OAuth profile：按 key 绑定的 team 返回 `account`/`organization` 形状；`account_uuid` 透传，缺省派生稳定伪 UUID；email 等网关无事实来源的字段不造值 |
| `GET /v1/recommend` / `v1/analyze[-batch]` / `v1/migration-level` / `v1/convert` / `v1/quantize*` / `v1/benchmarks` | key | 模型工具面 |
| `GET /metrics` | **master_key** | Prometheus |
| `POST /admin/gc` / `POST /admin/config/reload` | admin JWT | 运维动作 |
| `GET /debug/pprof/*` | master_key + `server.enable_pprof` | 性能剖析 |

> master_key 生效值来源优先级：env `FG_MASTER_KEY` / `FUSION_ADMIN_KEY` > config.yaml `auth.master_key`（env 存在时覆盖文件值，boot 日志 `auth.master_key resolved` 行带非秘密指纹可核对；被拒请求的日志会带 presented_fingerprint 供比对）。

## 管理面

| 端点组 | 说明 |
|---|---|
| `/admin/api/login` / `logout` / `sso` | admin JWT 会话 |
| `/admin/api/config/backends[/{name}]` | 后端供应商 CRUD（热生效） |
| `/admin/api/config/models` | #709 模型路由只读视图：`models.supply` 优先级、`models.aliases`、`routing.cloud_models` 白名单、各 key 的 `allowed_models`/`allowed_backends`、合并模型目录（含来源标注）、`config_mutation_lock` 状态；写操作仅 405，key 白名单编辑走 `/admin/api/config/auth`（PUT 响应带 `warnings` 非阻断校验） |
| `/admin/teams*` / `orgs*` / `api/try-quota/*` / `api/reports/governance` | 团队/组织/配额/治理报表 |
| `GET /admin/api/try-quota/quota?sub=` (#999) | 余额查询：`{sub, used_in_window, window, budget, remaining}`；未知 sub 报零用量（合法新用户），缺 sub 400，无计量器 503。fusion-commerce 充值合同（`POST /admin/api/try-quota/budget` 写 free+purchased 总额）见 docs/try-quota-funnel.md |
| `/admin/api/fine-tune/*` | MLX 微调代理 |
| `/api/v1/keys`（+ `/ext-runner`、rotate） | key CRUD（master 门禁；用户 key 为 `fk-` 前缀，带 module×action scope） |
| `/gateway/v1/connector/*`、`connection*`、`oauth2/authorize|callback` | 连接器与 OAuth2 |
| `/mcp/v1/tools` / `call` / `stats` / `health` | MCP 工具面 |
| `/api/v1/shell/*`、`ANY /shell/{module_id}/` | web-shell 会话/manifest/审计与模块代理（`web_shell.enabled`） |
| `ANY /api/v1/` | model-hub 反向代理（模块权限校验） |
| `POST /webhooks/model-hub` | HMAC-SHA256（`X-Webhook-Signature`），非 API-key 鉴权 |

## 约定

- `POST /v1/responses` (#957): deterministic translation onto the Chat Completions pipeline — attribution (`X-Fusion-Work-Item` / `X-Fusion-Attempt-Id`), task budget, DLP, allowlist and request logging apply identically. Supported request surface: `input` as string or item array (`message` / `function_call` / `function_call_output`; `reasoning` items are dropped), `instructions`, `stream`, `store:false` (stateless — `previous_response_id` returns 400), `max_output_tokens`, function tools + `tool_choice`, `text.format` → `response_format`. Streaming emits the Responses event protocol (`response.created`, `output_item.added/done`, `output_text.delta/done`, `function_call_arguments.delta/done`, `response.completed` with usage); gateway errors (402/429/403/…) pass through byte-for-byte in chat error shape.

- Role requests return `X-Gateway-Model` containing the final qualified model; unknown roles return HTTP 400 `unknown_role`, exhausted candidates return HTTP 503 `role_candidates_exhausted` (#858).
- Native JSON Schema requests are forwarded unchanged. JSON-object-only and prompt-only models receive schema instructions and gateway Draft 2020-12 validation. After invalid output, at most two provider attempts are allowed across retry, optional helper repair, and role failover. Final failure is HTTP 422 `{error:"schema_validation_failed", raw:"..."}` (#859).
- Structured streaming returns HTTP 400 `structured_stream_unsupported` before upstream dispatch; no success bytes are emitted. Structured requests bypass caches and generic cloud fallback.
- 路由协商头 `X-Fusion-Route` 为网关内部决策头，客户端不得发送（见 README #29）。
- 云端重试 max_retries 2；本地生成失败快速返回，不重试。
- 溢出上云触发日成本上限时返回显式 503，detail 指明 ceiling。
- 错误形状遵循 OpenAI 兼容惯例；详细字段以 `/v1/` 实现与 README 端点表为准。
