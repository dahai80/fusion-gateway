---
doc_id: fusion-gateway/plan
product: fusion-gateway
class: core
entry: service
doc_type: guide
title: { zh: "Provider 目录与发现实施计划", en: "Provider Catalog Implementation Plan" }
audience: engineer
status: stable
version: 0.1.0
updated: 2026-12-23
owner: "@dahai"
source_of_truth:
    - docs/superpowers/plans/2026-12-23-provider-catalog.md
---

# Provider Catalog Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]` syntax for tracking).

**Goal:** Turn the existing `vendorDefaults` preset table into a full provider catalog (discovery strategy, editable-base-URL policy) and expose model auto-discovery plus a per-backend verify lifecycle through the admin API and Settings UI.

**Architecture:** Extend `internal/config/models_config.go`'s `vendorDefault` with `Discovery` and `EditableBaseURL` fields (no new table — one catalog source of truth). Three new admin endpoints under the existing `/admin/api/config/backends` family: catalog listing, model discovery, and verification — all built on the existing `adapter.Provider` interface (`ListModels`/`HealthCheck`), not new HTTP clients. Settings.tsx consumes them for a catalog-driven type select, a "discover models" fill action, and a verify badge.

**Tech Stack:** Go (stdlib testing, `httptest` fakes), React/TypeScript/Ant Design + Vitest.

**Spec:** `insight/2026-12-23-1panel-architecture-analysis.md` §2.3 (1Panel `agent/app/provider/catalog.go` model: APIType/Purpose/Route/Discovery/AuthMode/EditableBaseURL + VerifyModel lifecycle), adapted to fusion-gateway's existing backend config model.

## Global Constraints

- Code comments, log lines, API fields, commits English-only (global hard constraint)
- 4-space-multiple indentation, no docstrings, logging on all new code paths
- One catalog source of truth: extend `vendorDefaults`; do NOT create a parallel catalog table (Rule 7)
- Reuse `adapter.Provider.ListModels` / `HealthCheck`; do not add a second HTTP probing path
- API keys never returned unmasked (follow `maskAPIKey` + `applyMaskedString` precedents, `internal/admin/handler.go:1703,1818`)
- Backend mutations keep the existing write path: YAML mutate → `validateAndWriteYAML` → `config.Reload` under `h.configMutex` (no config writes are introduced by this plan; discovery/verify are read-only)
- New admin routes registered in `internal/admin/handler.go` next to the existing backend routes (lines ~114-115)
- Verification results are NOT persisted in this iteration — stateless endpoint, UI holds the last result (YAGNI; persistence deferred)
- Tests: table-driven stdlib Go tests; frontend Vitest with existing jsdom patterns; admin handler tests build fixtures with `t.TempDir()` + YAML literal (`internal/admin/config_handlers_test.go:235-237` precedent)

## Review Focus

- A backend whose type has `Discovery: none` (e.g. deepseek's stubbed `ListModels`) must return an explicit "discovery unsupported" response — never an empty models list presented as discovered data; pinned in Task 3
- Discovery/verify against a user-entered base URL is SSRF surface: endpoints must only target configured backends (by name), never accept a URL parameter; pinned in Task 3/4
- A masked `api_key` (`****last4`) echoed back through config round-trips must not be sent upstream as a literal during verify; pinned in Task 4
- Discovery must respect the existing 3s-local/1s-cloud time budgets (`internal/server/models.go:29-37`) rather than hanging the admin UI; pinned in Task 3
- UI must disclose provenance: models filled from discovery vs typed by hand are visually distinct; pinned in Task 5

---

### Task 1: Catalog metadata in config

**Files:**
- Modify: `internal/config/models_config.go:128` (`vendorDefault` struct + entries)
- Modify: `internal/config/config.go` (exported accessor near `RegisteredProviderTypes` consumers)
- Test: `internal/config/models_config_test.go`

**Interfaces:**
- Consumes: existing `vendorDefaults` map, `RegisteredProviderTypes()` (`internal/adapter/register.go:111`)
- Produces:
  - `type DiscoveryStrategy string` with constants `DiscoveryOpenAIModels` (probe `GET {base_url}/models`), `DiscoveryNone` (no remote discovery; provider's `ListModels` is a preset/stub)
  - `vendorDefault` gains fields: `Discovery DiscoveryStrategy`, `EditableBaseURL bool`, `Purpose string` (`"inference"`, `"inference+embeddings"`, free-form English)
  - `func (c *Config) CatalogEntries() []BackendCatalogEntry` where `type BackendCatalogEntry struct { Type, Purpose string; DefaultBaseURL string; Discovery DiscoveryStrategy; EditableBaseURL bool; Registered bool }` — union of `vendorDefaults` with `adapter.RegisteredProviderTypes()`; entries registered in the factory but absent from `vendorDefaults` get `DiscoveryNone`, empty default URL, `EditableBaseURL: true`

- [ ] **Step 1: Write failing tests** in `models_config_test.go`: `TestCatalogEntriesIncludesVendorAndRegistered` (every key of `vendorDefaults` and of `adapter.RegisteredProviderTypes()` appears exactly once in `CatalogEntries()`), `TestCatalogEntryFieldsForKnownVendor` (`deepseek` → DefaultBaseURL matches `vendorDefaults`, `DiscoveryOpenAIModels` after Task 1 sets it, `EditableBaseURL: false`), `TestCatalogEntrySynthesizedForRegistryOnly` (a factory-registered type without vendorDefault entry → `DiscoveryNone`, `EditableBaseURL: true`, `Registered: true`)

- [ ] **Step 2: Run tests to verify they fail**

Run: `go -C /Users/dahai/fusion/fusion-gateway test ./internal/config -run TestCatalog -count=1`
Expected: FAIL — fields/accessor undefined

- [ ] **Step 3: Implement.** Set `Discovery` per vendor honestly: cloud vendors with a real HTTP model list keep `DiscoveryOpenAIModels`; vendors whose adapter `ListModels` is a hardcoded stub (verified: `deepseek.go:26-49`) get `DiscoveryNone`. `EditableBaseURL: false` only where `vendorDefaults` already pins the URL and `normalizeBackends` would overwrite it.

- [ ] **Step 4: Run tests to verify they pass**

Run: `go -C /Users/dahai/fusion/fusion-gateway test ./internal/config -count=1`
Expected: PASS (full config package, not just new tests)

- [ ] **Step 5: Commit**

```bash
git add internal/config/models_config.go internal/config/config.go internal/config/models_config_test.go
git commit -m "feat: add discovery metadata to backend provider catalog"
```

---

### Task 2: Catalog admin endpoint

**Files:**
- Modify: `internal/admin/handler.go` (route next to `:114-115`; handler near `handleBackendsConfig:1715`)
- Test: `internal/admin/config_handlers_test.go`

**Interfaces:**
- Consumes: `Config.CatalogEntries()`
- Produces: `GET /admin/api/config/backends/catalog` → `200 {"catalog":[{"type","purpose","default_base_url","discovery","editable_base_url","registered"}]}` (no auth change — sits under existing admin middleware)

- [ ] **Step 1: Write failing test** `TestCatalogEndpointListsEntries` (fixture config dir per house pattern; GET → 200; JSON decodes; contains `fusion-mlx` with `discovery:"openai-models"` and a `registered:true` entry absent from vendorDefaults; keys sorted by type for deterministic output)

- [ ] **Step 2: Run test to verify it fails**

Run: `go -C /Users/dahai/fusion/fusion-gateway test ./internal/admin -run TestCatalogEndpoint -count=1`
Expected: FAIL — route returns 404

- [ ] **Step 3: Implement handler** (thin: `c.Config.CatalogEntries()` → JSON). Log the request at debug with entry count.

- [ ] **Step 4: Run test to verify it passes**

Run: `go -C /Users/dahai/fusion/fusion-gateway test ./internal/admin -run TestCatalogEndpoint -count=1`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add internal/admin/handler.go internal/admin/config_handlers_test.go
git commit -m "feat: expose backend provider catalog endpoint"
```

---

### Task 3: Model discovery endpoint

**Files:**
- Modify: `internal/admin/handler.go` (route `POST /admin/api/config/backends/{name}/discover-models`)
- Test: `internal/admin/config_handlers_test.go`

**Interfaces:**
- Consumes: adapter registry (`LookupProviderFactory`), provider `ListModels(ctx)`, existing per-provider time budgets pattern (`internal/server/models.go:29-37`)
- Produces: response `{"discovered": bool, "unsupported": bool, "models": [{"id": string}], "source": "upstream"|"provider-preset", "error": string?}` — `unsupported:true` + empty models when the type's catalog `Discovery` is `DiscoveryNone`; `error` set with empty models on upstream failure (never fabricated data); applies the same 3s local / 1s cloud budget by backend classification as `models.go`

- [ ] **Step 1: Write failing tests**: `TestDiscoverModelsOpenAIUpstream` (fixture backend pointing at an `httptest.NewServer` serving canned `{"data":[{"id":"m1"},{"id":"m2"}]}` → discovered true, source "upstream", 2 models), `TestDiscoverModelsUnsupportedType` (backend `type: deepseek` → unsupported true, empty models, no upstream call), `TestDiscoverModelsUnknownBackend` (name not in config → 404), `TestDiscoverModelsUpstreamError` (httptest server returning 500 → discovered false, error message set, empty models)

- [ ] **Step 2: Run tests to verify they fail**

Run: `go -C /Users/dahai/fusion/fusion-gateway test ./internal/admin -run TestDiscoverModels -count=1`
Expected: FAIL — route 404

- [ ] **Step 3: Implement.** Handler resolves the backend **by name from config only** (no URL parameter — SSRF guard), constructs the provider through the factory, calls `ListModels` with the budgeted context, logs at info (`backend`, `count`, `elapsed`).

- [ ] **Step 4: Run tests to verify they pass**

Run: `go -C /Users/dahai/fusion/fusion-gateway test ./internal/admin -count=1`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add internal/admin/handler.go internal/admin/config_handlers_test.go
git commit -m "feat: add model discovery endpoint for configured backends"
```

---

### Task 4: Verify endpoint

**Files:**
- Modify: `internal/admin/handler.go` (route `POST /admin/api/config/backends/{name}/verify`)
- Test: `internal/admin/config_handlers_test.go`

**Interfaces:**
- Consumes: provider `HealthCheck(ctx)` + `ListModels(ctx)`; `adapter/pool.go:172-191` patterns
- Produces: response `{"healthy": bool, "model_count": int, "checked_at": RFC3339, "error": string?}` — stateless; `checked_at` is server time of this check (same freshness semantics as insights source health: only real completed operations get a timestamp). Masked-key guard: if the stored `APIKey` matches the mask pattern (`^(\*{4}).{0,4}$`), the verify call uses the same resolution path as startup (`api_key_env` env lookup) — never sends the literal masked string upstream.

- [ ] **Step 1: Write failing tests**: `TestVerifyHealthyBackend` (httptest backend serving `/models` 200 → healthy true, model_count 2, checked_at parses as RFC3339), `TestVerifyUnhealthyBackend` (500 → healthy false, error set), `TestVerifyMaskedKeyResolvesFromEnv` (fixture backend with `api_key: "****abcd"` + `api_key_env: TEST_VERIFY_KEY` set in `t.Setenv` → upstream receives the env value, asserted via httptest header capture; never `****abcd`), `TestVerifyUnknownBackend` (404)

- [ ] **Step 2: Run tests to verify they fail**

Run: `go -C /Users/dahai/fusion/fusion-gateway test ./internal/admin -run TestVerify -count=1`
Expected: FAIL — route 404

- [ ] **Step 3: Implement** on the same resolve-by-name + factory path as Task 3. `HealthCheck` first; on success call `ListModels` for the count. Log info with backend, healthy, elapsed.

- [ ] **Step 4: Run tests to verify they pass**

Run: `go -C /Users/dahai/fusion/fusion-gateway test ./internal/admin -count=1`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add internal/admin/handler.go internal/admin/config_handlers_test.go
git commit -m "feat: add backend verify endpoint with masked-key guard"
```

---

### Task 5: Settings UI — catalog select, discover, verify

**Files:**
- Modify: `web/admin/src/pages/Settings.tsx` (backend form: type select options from catalog; "Discover models" button on the models field; verify button + status badge on each backend row)
- Create: `web/admin/src/pages/insights/api/backends.ts` only if a shared fetch helper is warranted by existing patterns — otherwise keep fetch calls local to Settings.tsx matching its current style (`Settings.tsx:129,198,221` use direct fetches)
- Test: `web/admin/src/pages/Settings.test.tsx` (create if absent; follow `web/admin/src/pages/insights/*.test.tsx` patterns)

**Interfaces:**
- Consumes: Tasks 2-4 endpoints
- Produces: type select renders catalog entries with `purpose` as option subtitle; types with `discovery:"none"` show "model discovery unavailable for this provider" hint instead of a discover button; discovered models fill the models field tagged as discovered (antd `Tag` with distinct color + tooltip "discovered from upstream"); verify button shows `healthy`/`model_count`/`checked_at` badge, error state renders the API `error` verbatim

- [ ] **Step 1: Write failing tests**: `TestSettingsCatalogSelectShowsPurpose` (mock catalog fetch → open type select → option subtitles render), `TestSettingsDiscoverFillsModelsAsDiscovered` (mock discovery endpoint → click → models field gains tagged entries), `TestSettingsDiscoverHiddenForUnsupported` (type with `discovery:"none"` → no discover button, hint shown), `TestSettingsVerifyShowsResult` (mock verify → healthy badge with model count; error case renders API error text). Use the same Ant Design/jsdom interaction style as `web/admin/src/pages/insights/Compare.test.tsx`

- [ ] **Step 2: Run tests to verify they fail**

Run: `npm --prefix /Users/dahai/fusion/fusion-gateway/web/admin test -- --run Settings`
Expected: FAIL — UI elements missing

- [ ] **Step 3: Implement.** Minimal changes to Settings.tsx only; keep its existing fetch/error-state style; dark-mode-compatible tokens per project UI guardrails (no saturated pure colors; use existing theme tokens).

- [ ] **Step 4: Run tests to verify they pass** and full frontend suite stays green

Run: `npm --prefix /Users/dahai/fusion/fusion-gateway/web/admin test -- --run`
Expected: PASS (whole suite; note the established two-worker Vitest bound)

- [ ] **Step 5: Commit**

```bash
git add web/admin/src/pages/Settings.tsx web/admin/src/pages/Settings.test.tsx
git commit -m "feat: catalog-driven backend form with discovery and verify"
```

---

### Task 6: Embedded UI rebuild + docs

**Files:**
- Modify: `internal/admin/ui/dist` (production build output — rebuild, commit refreshed assets)
- Modify: `README.md` (short English section: catalog endpoint, discover/verify endpoints, UI behavior; `README_CN.md` mirrors in Chinese)

- [ ] **Step 1: Rebuild embedded UI**

Run: `npm --prefix /Users/dahai/fusion/fusion-gateway/web/admin run build && go -C /Users/dahai/fusion/fusion-gateway test ./internal/admin/ui -count=1`
Expected: build succeeds; embedded-asset tests pass (CI verifies `git diff --exit-code -- internal/admin/ui/dist`, so assets must be committed)

- [ ] **Step 2: Full local gate**

Run: `go -C /Users/dahai/fusion/fusion-gateway vet ./... && go -C /Users/dahai/fusion/fusion-gateway test ./... -count=1`
Expected: PASS

- [ ] **Step 3: Commit**

```bash
git add internal/admin/ui/dist README.md README_CN.md
git commit -m "docs: document provider catalog and discovery endpoints"
```

---

## Deferred (not in this plan)

- Ollama provider type + `/api/tags` discovery strategy (no adapter exists; new provider type is separate scope)
- Persistent verification history / scheduled re-verification (stateless first iteration; add a `backend_verify` table only if a consumer needs history)
- `AuthMode` field: current adapters already own their auth header construction; a catalog field would duplicate that decision without a consumer
