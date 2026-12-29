---
doc_id: fusion-gateway/try-quota-funnel
product: fusion-gateway
class: core
entry: service
doc_type: guide
title: { zh: "试用配额与视频工作室漏斗", en: "Try-Quota and the Video Studio Funnel" }
audience: engineer
status: draft
version: 0.9.281
updated: 2026-12-29
owner: "@dahai"
source_of_truth:
  - docs/try-quota-funnel.md
---

# Try-Quota and the Video Studio Funnel (#999)

The fusion-site video studios (teaching = code2video pipeline, marketing =
cinetic logic) submit generation jobs from anonymous visitors. Token metering
lives in the gateway try-quota gate (#514) — the site never keeps a second
ledger. This document is the contract for the funnel tiers: anonymous guest →
registered user → top-up packs purchased via fusion-commerce.

## 1. Guest metering mode

A trusted server-side caller (the fusion-site proxy) holds the shared HMAC
secret (`try_quota.guest_secret`) and signs each guest request:

```
X-Fusion-Guest-Key: anon:<uuid>
X-Fusion-Guest-Sig: hex(HMAC-SHA256(secret, key))
```

Rules (fail closed):

- The key must be exactly `anon:<uuid>` (canonical 8-4-4-4-12 hex) — guest
  subs can never collide with identity or key-plane subs.
- The signature is constant-time compared against HMAC-SHA256 over the exact
  key bytes. Any mismatch, a missing signature, or a foreign key shape is a
  401 — a present-but-invalid guest credential never falls through.
- `try_quota.guest_secret` empty = the guest plane is off; guest headers are
  rejected like any other anonymous call.
- Valid guest credentials meter under the `anon:<uuid>` sub with the
  `try_quota.guest_budget` daily budget (0 = fall back to
  `daily_token_budget`).
- A request carrying both an identity token and guest headers meters under
  the identity sub (the token wins).

## 2. Per-sub budget resolution

Effective daily budget per sub, highest precedence first:

1. **Admin override** — `POST /admin/api/try-quota/budget`
   (`{"sub": "...", "daily_budget": N}`, `N <= 0` clears). Persisted in the
   usage snapshot.
2. **Static map** — `try_quota.sub_budgets` (`{sub: budget}`), hot-reloaded
   like the rest of `try_quota`.
3. **Guest budget** — `try_quota.guest_budget` for `anon:` subs only.
4. **Global default** — `try_quota.daily_token_budget`.

Soft-limit alerting, window reset (daily/weekly/monthly) and the 429 shape
are unchanged; every tier sees the same gate.

## 3. Balance query API (site-side balance UI)

```
GET /admin/api/try-quota/quota?sub=<sub>          [admin role]
→ 200 {"sub": "...", "used_in_window": N, "window": "daily",
       "budget": N, "remaining": N}
```

- Unknown subs report zero usage (a valid new user), never 404.
- `remaining` clamps at 0.
- Missing `sub` → 400; no meter at boot → 503; non-GET → 405.
- The site's server-side proxy calls this with its admin credential — the
  browser never talks to the gateway directly.

## 4. Top-up contract (fusion-commerce)

After a successful order, fusion-commerce raises the sub's effective budget
by writing the admin override with the **new effective total**:

```
POST /admin/api/try-quota/budget
{"sub": "<identity sub>", "daily_budget": <free_budget + purchased_tokens>}
```

- `daily_budget` is the effective total (free + purchased), not a delta —
  the gateway holds one number per sub, not an additive ledger. Commerce
  owns the purchase ledger; the gateway stores only the resolved cap.
- The override survives restarts via `try_quota.state_path`.
- For PAT users (token_economy plane, #779/#633) the wallet balance path
  already applies; this contract is for identity-sub users on the
  try-quota plane.
- Commerce never meters tokens itself (explicit non-goal: one ledger).
