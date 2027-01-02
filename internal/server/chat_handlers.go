package server

import (
    "cmp"
    "context"
    "encoding/json"
    "errors"
    "fmt"
    "io"
    "log/slog"
    "net/http"
    "sort"
    "strings"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/adapter"
    "github.com/fusion-gateway/fusion-gateway/internal/cache"
    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/cluster"
    "github.com/fusion-gateway/fusion-gateway/internal/cost"
    "github.com/fusion-gateway/fusion-gateway/internal/middleware"
    "github.com/fusion-gateway/fusion-gateway/internal/observability"
    "github.com/fusion-gateway/fusion-gateway/internal/router"
    "github.com/fusion-gateway/fusion-gateway/internal/taskpolicy"
    "github.com/fusion-gateway/fusion-gateway/internal/tokenizer"
)

// clampMaxTokens (#528) caps a client-supplied max_tokens at the configured
// server.max_output_tokens ceiling before the request is proxied, so behavior
// stays consistent regardless of backend. A ceiling of 0 (default) or less
// disables the clamp; nil and non-positive values pass through untouched.
func (s *Server) clampMaxTokens(v *int, path string) {
    if v == nil || *v <= 0 {
        return
    }
    ceiling := s.cfg.Config.Server.MaxOutputTokens
    if ceiling <= 0 || *v <= ceiling {
        return
    }
    slog.Info("clamping max_tokens to configured ceiling", "path", path, "requested", *v, "ceiling", ceiling)
    *v = ceiling
}

// masterChatAllowedFields (#868): top-level fields the cluster master chat
// contract accepts (ChatCompletionsProxyRequest + agent ALLOWED_EXTRA_KEYS
// sampling keys). Anything else the master would 422 — reject it here, never
// silently drop it.
var masterChatAllowedFields = map[string]bool{
    "model":            true,
    "messages":         true,
    "temperature":      true,
    "max_tokens":       true,
    "stream":           true,
    "stream_options":   true,
    "stop":             true,
    "top_p":            true,
    "top_k":            true,
    "repeat_penalty":   true,
    "seed":             true,
    "tools":            true,
    "tool_choice":      true,
    "response_format":  true,
    "grammar":          true,
    "grammar_backend":  true,
    "adapters":         true,
    "n":                true,
}

// multiChoiceRequested (#931): true when the client asked for more than one
// completion choice. Multi-choice responses are shaped by `n` itself, so
// they must never be served from or stored into either cache — the cache
// keys carry no `n` component and would replay an n=4 body to an n=1 caller
// (and vice versa).
func multiChoiceRequested(req *adapter.ChatRequest) bool {
    return req != nil && req.N != nil && *req.N > 1
}

// unsupportedChatFields returns the top-level request-body keys that the
// cluster master chat contract does not accept, in sorted order.
func unsupportedChatFields(body []byte) []string {
    var keys map[string]json.RawMessage
    if err := json.Unmarshal(body, &keys); err != nil {
        return nil
    }
    var unknown []string
    for k := range keys {
        if !masterChatAllowedFields[k] {
            unknown = append(unknown, k)
        }
    }
    sort.Strings(unknown)
    return unknown
}

func (s *Server) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
    if r.Method != http.MethodPost {
        http.Error(w, `{"error":{"message":"Method not allowed","type":"invalid_request"}}`, http.StatusMethodNotAllowed)
        return
    }

    maxBodySize := int64(s.cfg.Config.Server.MaxRequestBodySize)
    if maxBodySize <= 0 {
        maxBodySize = 5 << 20 // default 5MB
    }
    body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodySize))
    if err != nil {
        http.Error(w, `{"error":{"message":"Failed to read request","type":"invalid_request"}}`, http.StatusBadRequest)
        return
    }
    defer r.Body.Close()

    var req adapter.ChatRequest
    wire := adapter.FusionMLXChatRequest{ChatRequest: &req}
    if err := json.Unmarshal(body, &wire); err != nil {
        slog.Error("invalid json in chat request", "error", err)
        http.Error(w, `{"error":{"message":"Invalid JSON","type":"invalid_request"}}`, http.StatusBadRequest)
        return
    }
    // #528: cap an oversized client max_tokens before routing/budget math.
    s.clampMaxTokens(req.MaxTokens, "/v1/chat/completions")

    ctx := adapter.WithFusionHeaders(r.Context(), r)
    if wire.KVBranch != nil {
        // #995: a cached or coalesced response cannot apply a lifecycle update.
        req.LocalKVBranch = wire.KVBranch
        ctx = withExactCacheBypass(ctx)
        w.Header().Set("X-Cache", "BYPASS")
        if strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Cache")), "only-if-cached") {
            w.Header().Set("Content-Type", "application/json")
            w.WriteHeader(http.StatusGatewayTimeout)
            fmt.Fprint(w, `{"error":{"type":"cache_miss","code":"kv_branch_uncacheable","message":"only-if-cached cannot update KV branch state"}}`)
            return
        }
        slog.Debug("bypassing response caches for local KV branch hint")
    }

    // Issue #28: empty model would be passed through to fusion-mlx and 404.
    // Backfill from routing.default_model, or auto-discover the first loaded
    // local model when no default is configured. Shell sessions resolve the
    // tenant policy chain first (issue #14 companion): the global routing
    // default is invisible to the tenant allowlist and would 403 on the gate
    // below even though the tenant has a perfectly good default model.
    if strings.TrimSpace(req.Model) == "" {
        resolved := ""
        if claims := shellClaimsFrom(r.Context()); claims.Sub != "" && s.modelPolicies != nil {
            tenant := claims.TenantID
            if tenant == "" {
                tenant = "local"
            }
            // Fail-closed: a tenant without an explicit allowlist has no
            // allowable model, so do not backfill one the policy gate below
            // would have to reject anyway.
            if len(s.modelPolicies.Policy(tenant).UserAllowlist) > 0 {
                resolved = s.modelPolicies.Resolve(tenant, claims.Sub, "", s.modelPolicyFallback(), s.modelPolicyIsLocal).Model
            }
        }
        var err error
        if resolved == "" {
            resolved, err = s.resolveDefaultModel(ctx)
            if err != nil {
                if errors.Is(err, errDefaultModelUnavailable) {
                    writeDefaultModelUnavailable(w, r, err)
                    return
                }
                slog.Warn("default model resolution failed", "error", err)
            }
        }
        if resolved != "" {
            slog.Info("backfilling empty model", "model", resolved)
            req.Model = resolved
        }
    }

    // §13.2/§13.4: model identity resolution — expand models.aliases and
    // strip "backend/model" qualified prefixes BEFORE allowlist/routing so
    // the engine and the upstream both see the bare id. The original form
    // is stamped into the request log (ModelMapped).
    roleDefinition := config.RoleConfig{}
    roleAlias := req.Model
    isRole := strings.HasPrefix(roleAlias, "role:")
    modelSnapshot := s.snapshot()
    var modelIdent config.ResolvedModel
    if isRole {
        var roleErr error
        modelIdent, roleErr = s.resolveRole(ctx, req.Model)
        if roleErr != nil {
            writeRoleResolutionError(w, roleErr)
            return
        }
        if snap := s.snapshot(); snap != nil {
            roleDefinition = snap.Config.Roles[req.Model]
        }
        if entry := middleware.GetRequestLog(ctx); entry != nil {
            entry.Role = req.Model
            entry.RolePrimary = roleDefinition.Primary
            entry.FinalModel = modelIdent.Qualified()
            entry.FallbackUsed = modelIdent.Qualified() != roleDefinition.Primary
        }
    } else {
        slog.Warn("direct model name is deprecated; migrate to role aliases", "model", req.Model)
        modelIdent = resolveModelAt(modelSnapshot, req.Model)
    }
    if modelIdent.Bare != req.Model || isRole {
        req.Model = modelIdent.Bare
        stampModelIdentity(r, modelIdent)
    }

    if !isRole && !s.prepareLocalPin(w, r, &req, modelIdent.Backend, modelSnapshot.Config.Backends[modelIdent.Backend]) {
        return
    }
    if req.LocalPin != "" {
        ctx = withExactCacheBypass(ctx)
    }

    // #330: language-aware routing — rewrite to a loaded model declaring the
    // X-Fusion-Language hint when the requested model does not. No-op without
    // the header; falls back to the requested model when no candidate exists.
    req.Model = s.rewriteForLanguage(r, req.Model)

    // #185: BNUP mode — when enabled, a model alias starting with "bnup-"
    // triggers two auto-attachments: (1) model remapped to bnup_model (the
    // merged Qwen2.5-32B-BNUP-Final weights), (2) grammar bnup_grammar
    // ("bnup-socratic") auto-set so fusion-mlx constrains output via GBNF.
    // If the BNUP model is not loaded in fusion-mlx, the router's existing
    // model-availability check (P4) falls back to default/cloud — no crash.
    // Backward compatible: bnup_mode=false (default) skips this entirely.
    s.applyBnupMode(&req, false)

    if !middleware.CheckModelAllowlist(r, req.Model) {
        slog.Warn("model not allowed for this key", "model", req.Model)
        http.Error(w, `{"error":{"message":"Model not allowed for this API key","type":"auth_error"}}`, http.StatusForbidden)
        return
    }

    // #511: shell sessions carry no API key, so CheckModelAllowlist above
    // never restricts them — without this gate any shell user could call
    // chat with an arbitrary model regardless of the tenant allowlist the
    // model picker shows. Enforce the same tenant policy the picker renders.
    // Same "local" fallback as handleShellModelPolicy, so both read one key.
    if claims := shellClaimsFrom(r.Context()); claims.Sub != "" {
        tenant := claims.TenantID
        if tenant == "" {
            tenant = "local"
        }
        if !s.modelPolicyAllowsModel(tenant, req.Model) {
            msg := "Model not allowed by the tenant model policy"
            // #599: the "no policy at all" message only when neither the
            // tenant NOR the global default ("" namespace) is configured —
            // a tenant falling back to a configured global policy is a
            // normal deny, not a misconfiguration.
            tenantConfigured := s.modelPolicies != nil && (s.modelPolicies.HasPolicy(tenant) || s.modelPolicies.HasPolicy(""))
            if !tenantConfigured {
                msg = "AI chat is not enabled for this account: no model policy is configured for its tenant. Contact the administrator."
            }
            slog.Warn("model not allowed by tenant model policy", "model", req.Model, "tenant", tenant, "user", claims.Sub)
            http.Error(w, `{"error":{"message":"`+msg+`","type":"auth_error"}}`, http.StatusForbidden)
            return
        }
    }

    textContent := extractTextContent(req.Messages)

    // #752: stamp the traffic-shape features once at request start — prompt
    // identity (sha256), length bucket, request params, session anchor,
    // prefix overlap vs the session's previous prompt.
    maxTokens, temperature, toolsCount := 0, 0.0, 0
    if req.MaxTokens != nil {
        maxTokens = *req.MaxTokens
    }
    if req.Temperature != nil {
        temperature = *req.Temperature
    }
    if tools, ok := req.Tools.([]any); ok {
        toolsCount = len(tools)
    }
    s.stampTrafficFeatures(ctx, r, textContent, maxTokens, temperature, req.Stream, toolsCount)

    // PII scanning (N4: shared gate — /v1/chat/completions, /v1/completions,
    // /v1/messages all call scanPIIOrDeny so a deny policy is enforced on
    // every inference path, not just this one).
    if s.scanPIIOrDeny(w, textContent, req.Model, "/v1/chat/completions") {
        return
    }

    inputTokens, err := s.tokEngine.CountTokens(ctx, textContent)
    if err != nil {
        slog.Error("token counting failed", "error", err)
        inputTokens = len(textContent) / 4
    }

    // #586: shell sessions carry no API key so the /v1 rate-limit middleware
    // skips them (#216) — without this gate a shell user (and every web app
    // mounted in the shell) drives unlimited inference. Enforce the
    // web_shell.rate_limit caps (RPM/TPM/daily tokens) per shell user +
    // tenant; 429 rate_limit_error / 402 insufficient_quota, same error
    // vocabulary the key plane surfaces. Read the snapshot so hot-reloaded
    // caps apply on the next request.
    if shellClaimsFrom(ctx).Sub != "" {
        if !s.enforceShellRateLimit(w, r, s.cfg, inputTokens) {
            return
        }
        // #779 phase 1: bound the per-response output for shell users — the
        // daily ledger meters output post-response (#780) but cannot bound a
        // completion already in flight, and max_tokens clamping via #528 only
        // applies when the client supplied a value.
        s.clampShellMaxTokens(ctx, &req)
    }

    budget := s.tokEngine.EstimateBudget(inputTokens, req.MaxTokens, req.Model, req.Tools != nil, req.Stream)
    ctx = tokenizer.WithTokenBudget(ctx, budget)
    ctx = harnessWithStart(ctx, time.Now())
    if !s.preLLMHarness(ctx, w, r, &req, budget) {
        return
    }

    // RC3: reject oversized requests before the cloud call instead of letting the
    // cloud model 400 (ContextWindowExceededError) and masking it as a 502.
    if s.enforceModelContextLimit(w, r, req.Model, budget) {
        return
    }

    // #120 multimodal guard: an image_url content block is invisible to the
    // router's text-only signal (extractTextContent only keeps string Content,
    // so RouteRequest.Text drops image parts), so without this guard a
    // multimodal payload is routed to a text-only model (local text model or a
    // text-only cloud model like glm5.2) and rejected upstream with 400
    // multimodal_not_supported -> gateway 502 (same class the /v1/messages
    // guard in anthropic_messages.go prevents). Local-first when a vision model
    // is loaded; cloud VLM fallback (#120, e.g. fusion-browser Visual Grounding
    // where local fusion-mlx has no VLM) when configured; clear 400 otherwise.
    multimodalDecision := s.multimodalRouteDecision(&req)
    // V2.2.1: trusted task-policy binding — parse/trust/no_llm gate BEFORE
    // any provider selection; nil = ordinary chat (no header) unless the
    // binding was rejected (response already written).
    var taskBinding *taskpolicy.Binding
    if r.Header.Get(taskpolicy.HeaderTaskPolicy) != "" {
        taskBinding = taskPolicyPreAdmit(w, r, ctx)
        if taskBinding == nil {
            return
        }
    }
    var decision *router.RouteDecision
    if multimodalDecision != nil {
        decision = multimodalDecision
    } else {
        routeReq := &router.RouteRequest{
            Model:        req.Model,
            Text:         textContent,
            Stream:       req.Stream,
            SpaceID:      adapter.SpaceIDFromContext(ctx),
            HarnessState: harnessStateFromReq(r),
            TierHint:     tierHintFromReq(r),
            Role:         canaryRoleHeader(r.Header.Get("X-Agent-Role")),
            Workload:     workloadFromReq(r),
        }
        routeReq.EscalationFailures, routeReq.LastErrorCode, routeReq.LastErrorClass = escalationFromReq(r)
        routeReq.DeadlineMS = deadlineFromReq(r)
        routeReq.RequestClass = requestClassFromReq(r)
        routeReq.PrefixHash = prefixHashForText(routeReq.Text)
        // #822: task-budget gate (soft header / hard action) before routing.
        if !s.taskBudgetAdmit(ctx, w, routeReq) {
            return
        }
        decision = s.router.Decide(ctx, routeReq)
        stampRouteReason(ctx, decision)
        s.emitEscalationEvent(ctx, decision)
    }

    // §13.2: a qualified model id pins the backend deterministically
    // (engine reason preserved; cloud_models guard still outranks cloud pins).
    decision = s.applyChatModelLock(ctx, modelIdent, decision, req.LocalPin)
    stampRouteReceipt(ctx, w, decision)

    // V2.2.1: verify the actual route after selection, before any provider
    // traffic; pre-charge the daily token quota (retries/fallbacks/subtasks/
    // summaries all count); then pin no_cache onto the context so every
    // cache site (exact/semantic/warm-prefix) treats this as uncachable.
    if taskBinding != nil {
        if !taskPolicyRouteCheck(w, taskBinding, *decision) {
            return
        }
        if !s.taskPolicyChargeQuota(w, *taskBinding, int64(budget.TotalBudget)) {
            return
        }
        ctx = withTaskPolicyNoCache(ctx, *taskBinding)
    }

    // #199/#20: laya-guard 403 short-circuit. /v1/chat/completions previously
    // skipped decision.Rejected (only /v1/messages checked it), leaving the
    // primary chat API path unprotected — jailbreak/PII/harm prompts reached
    // fusion-mlx. Mirror the /v1/messages check (anthropic_messages.go).
    if decision.Rejected {
        slog.Info("chat request blocked by route rejection", "model", req.Model, "reason", decision.Reason, "detail", decision.RejectDetail)
        writeRouteRejection(w, decision)
        return
    }

    // #301 overflow cooldown: an overflow armed a cooldown window after a
    // local failure — skip the known-bad local path NOW instead of paying its
    // timeout latency again only to overflow on the error path. Placed before
    // checkBackendAccess so the access check runs against the actual target
    // (cloud). Cooldown 0 / never-armed = no-op, hybrid behavior unchanged.
    if decision.Backend == router.LocalBackend && req.LocalPin == "" {
        ov := s.overflowConfig(ctx)
        if ov.Enabled && ov.Cooldown > 0 && s.overflow.cooldownActive(time.Now()) {
            // #389: a multimodal request carries the LOCAL vision model id at
            // this point (entry guard rewrite). The plain cooldown divert
            // pointed it at the text-only cloud_default → upstream 400 → 502.
            // Retarget to the configured cloud VLM when present; without one
            // the cooldown is an optimization the multimodal path cannot use —
            // keep the local decision.
            mmDivert, mmOK := s.multimodalDivertDecision(&req)
            if !mmOK {
                slog.Info("overflow cooldown active but multimodal request has no cloud VLM, keeping local decision",
                    "model", req.Model, "cooldown", ov.Cooldown.String())
            } else if !router.PrivacyCloudAllowed(ctx, config.GetSnapshot()) {
                // #906: a local_only / tainted pin excludes cloud from the
                // allowed set — the cooldown optimization must not lift the
                // request out of it (#800: privacy checks re-execute on every
                // late backend switch). Keep the local decision; if local
                // fails the error-path A4 check rejects retryably.
                slog.Info("overflow cooldown active but privacy pin excludes cloud, keeping local decision",
                    "model", req.Model, "cooldown", ov.Cooldown.String())
            } else if !router.ModelAllowedByCloudList(req.Model, s.cfg.Config.Routing.CloudModels) {
                // #2144: re-check the cloud_models allowlist before the
                // cooldown pre-divert switches to cloud — the primary decision
                // forced local precisely because this model missed the
                // allowlist (P0.15); the cooldown optimization must not lift
                // the pin (same re-check pattern as the #906 privacy branch).
                slog.Info("overflow cooldown active but model missed the cloud_models allowlist, keeping local decision",
                    "model", req.Model, "cooldown", ov.Cooldown.String())
            } else if mmDivert != nil {
                decision = mmDivert
                slog.Info("overflow cooldown active, multimodal request diverted to cloud VLM",
                    "model", req.Model, "cloud_target", mmDivert.CloudTarget, "cooldown", ov.Cooldown.String())
            } else {
                decision = &router.RouteDecision{
                    Backend:     router.CloudBackend,
                    Reason:      "overflow_cooldown",
                    CloudTarget: s.snapshot().Config.Routing.Fallback.CloudDefault,
                }
                slog.Info("overflow cooldown active, routing straight to cloud",
                    "model", req.Model, "cooldown", ov.Cooldown.String())
            }
        }
    }

    observability.RecordRouteDecision(string(decision.Backend), decision.Reason)

    backendForAccess := string(decision.Backend)
    if isRole {
        backendForAccess = modelIdent.Backend
    }
    if !s.checkBackendAccess(w, r, backendForAccess) {
        return
    }

    slog.Info("route decision",
        "model", req.Model,
        "backend", string(decision.Backend),
        "reason", decision.Reason,
        "input_tokens", budget.InputTokens,
        "total_budget", budget.TotalBudget,
        "gen_ai.request.model", req.Model,
        "gen_ai.system", observability.GenAISystemForBackend(string(decision.Backend)),
    )

    // #120: multimodal request but no local vision model and no cloud VLM
    // configured — reject with a clear 400 instead of forwarding to a
    // text-only model that rejects with 400 -> gateway 502.
    if multimodalUnconfigured(decision) {
        slog.Warn("chat multimodal request rejected: no routing.multimodal.local_model loaded and no cloud_backend/cloud_model configured", "model", req.Model)
        http.Error(w, `{"error":{"message":"multimodal requests require routing.multimodal.local_model (loaded) or routing.multimodal.cloud_backend + cloud_model to be configured; no vision model is available","type":"invalid_request"}}`, http.StatusBadRequest)
        return
    }

    var provider adapter.Provider
    switch decision.Backend {
    case router.LocalBackend:
        p, ok := s.localChatProvider(req.LocalPin, modelSnapshot.Config.Backends[modelIdent.Backend])
        if !ok {
            warnLocalBackendUnavailable(r, req.Model)
            http.Error(w, localBackendUnavailableBody(), http.StatusServiceUnavailable)
            return
        }
        provider = p
        // intent:code hot-swap: the routing engine detected a coding intent
        // and selected a LoRA adapter to mount on fusion-mlx. Inject it into
        // the per-request "adapters" field so fusion-mlx hot-loads the derived
        // engine (FUSION_LORA_INPLACE_SWAP=1 = ms-scale, no base reload).
        if decision.Adapter != "" {
            req.Adapters = decision.Adapter
            slog.Info("lora adapter hot-swap on local backend",
                "adapter", decision.Adapter,
                "model", req.Model,
                "reason", decision.Reason,
            )
        }
        // #834/#843: carry the selected canary revision for both variants.
        // Stable controls report the revision they compare against but leave
        // req.Adapters empty so fusion-mlx keeps the base model mounted.
        if decision.CanaryGroup != "" {
            ctx = canaryDecisionContext(ctx, decision)
        } else if decision.Adapter != "" {
            if variant, ok := strings.CutPrefix(decision.Reason, "canary_"); ok {
                ctx = adapter.WithCanarySelection(ctx, decision.Adapter, variant)
            }
        }

    case router.ClusterBackend:
        // #868: master chat delegation — with default cluster.mode=master the
        // master's /v1/chat/completions owns model-aware node selection and
        // per-tenant quota; the gateway must not pre-select a node (double
        // scheduling) and must not silently drop fields the master contract
        // rejects (extra="forbid" → 422 upstream). Reject them here instead.
        if s.cfg.Config.Cluster.MasterChatDelegation() {
            if unknown := unsupportedChatFields(body); len(unknown) > 0 {
                slog.Warn("rejecting chat fields unsupported by the master contract",
                    "model", req.Model, "fields", strings.Join(unknown, ","))
                writeTypedGatewayError(w, http.StatusBadRequest, "unsupported_chat_fields",
                    "chat request fields not supported by cluster master contract: "+strings.Join(unknown, ", "))
                return
            }
            slog.Info("forwarding chat to cluster master (master owns node selection)",
                "model", req.Model, "reason", decision.Reason)
            provider = adapter.NewMasterChatProvider(s.cfg.Config.Cluster.MasterChatAddress(), s.cfg.Config.Cluster.Master.SharedToken)
            break
        }
        if s.clusterDiscovery == nil || decision.NodeID == "" {
            slog.Warn("cluster backend selected but no discovery or nodeID, falling back to cloud",
                "node_id", decision.NodeID,
            )
            provider = s.resolveCloudProvider(decision, &req, w)
            if provider == nil {
                return
            }
        } else {
            node, ok := s.clusterDiscovery.GetNode(decision.NodeID)
            if !ok {
                slog.Warn("cluster node not found, falling back to cloud",
                    "node_id", decision.NodeID,
                )
                provider = s.resolveCloudProvider(decision, &req, w)
                if provider == nil {
                    return
                }
            } else {
                slog.Info("routing to cluster node",
                    "node_id", node.ID,
                    "node_addr", node.Address,
                    "strategy", decision.Reason,
                )
                provider = cluster.NewClusterNodeProvider(node, s.cfg.Config.Routing, s.cfg.Config.Cluster.Master.SharedToken)
            }
        }

    default:
        provider = s.resolveCloudProvider(decision, &req, w)
        if provider == nil {
            return
        }
    }

    var structuredSchema []byte
    if isJSONSchemaRequest(req.ResponseFormat) {
        ctx = withExactCacheBypass(ctx)
        w.Header().Set("X-Cache", "BYPASS")
        structuredFormat, schemaText, structuredErr := normalizeStructuredRequest(req.ResponseFormat, capabilityForModel(s.snapshot().Config, modelIdent), req.Messages)
        if structuredErr != nil {
            slog.Warn("structured request rejected", "model", modelIdent.Qualified(), "error", structuredErr)
            writeTypedGatewayError(w, http.StatusBadRequest, "invalid_structured_schema", structuredErr.Error())
            return
        }
        req.ResponseFormat = structuredFormat
        req.Messages = appendStructuredInstruction(req.Messages, []byte(schemaText), false)
        structuredSchema = []byte(schemaText)
        if req.LocalPin == "" {
            ctx = withStructuredRepairResolver(ctx, s.structuredRepairResolver, modelIdent.Qualified())
        }
        if req.Stream {
            slog.Warn("structured streaming rejected before provider dispatch", "model", modelIdent.Qualified())
            writeTypedGatewayError(w, http.StatusBadRequest, "structured_stream_unsupported", "json_schema streaming requires a validated buffered response; retry with stream=false")
            return
        }
    }

    if isRole {
        w.Header().Set("X-Gateway-Model", modelIdent.Qualified())
        provider = newRoleProvider(s, roleAlias, modelIdent, provider, decision, w)
    }

    if spaceID := adapter.SpaceIDFromContext(ctx); spaceID != "" && req.LocalPin == "" {
        s.router.RecordAffinity(spaceID, provider.Name())
    }

    // #770: stamp model/route info on the request-log entry as soon as the
    // route + provider are resolved — BEFORE any late early-exit (slot queue,
    // stream cap, client cancel mid-stream, write_failed). Mirrors the
    // /v1/messages early stamp (anthropic_messages.go): the chat plane only
    // stamped deep inside the stream/non-stream handlers, so every exit
    // before those stamps left model/backend blank on the request log and
    // the derived correlation row.
    if logEntry := middleware.GetRequestLog(ctx); logEntry != nil {
        logEntry.Model = req.Model
        logEntry.ChannelName = cmp.Or(req.LocalPin, provider.Name())
        logEntry.ChannelType = string(decision.Backend)
    }

    // #102 ADR-001 sub-task 3: opt-in local wait-queue. Engaged ONLY in
    // mode=local + queue_enabled — LocalQueue() returns nil otherwise, so the
    // default hybrid path is untouched. Gate BEFORE forwarding so the slot is
    // held for the whole inference; 429 on queue_timeout keeps the local box
    // from being overrun when cloud is off. Engine stays pure (no blocking).
    if decision.Backend == router.LocalBackend {
        // #847: when fair dispatch is enabled it is THE single local wait
        // layer — the request enqueues once at the fair-dispatch point and its
        // max_concurrent (or the shared Redis active count) is the local
        // concurrency bound. Waiting in the fair queue while ALSO holding a
        // #102/#159 slot lease would hold a second local-slot lease while
        // waiting and hide remote candidates behind local slots. The tier
        // wait is skipped here; RPM/TPM/KV admission upstream is untouched.
        if !s.router.LocalFairDispatchEnforced() {
            // #159: derive the 3-tier admission class. The bound tenant's Tier tag
            // wins (a tenant flagged "heavy" is admitted at heavy priority); else
            // a coarse heuristic from the request (streaming + a large-model hint
            // => heavy, embeddings/light chat => light, default general). The
            // tier only matters when the opt-in TierQueue is configured; the
            // single-tier slotQueue ignores it.
            tier := router.TierForRequest(coarseIntent{stream: req.Stream, model: req.Model}, tenantTierFromContext(ctx))
            if release, err := s.acquireLocalSlot(ctx, tier); err != nil {
                slog.Warn("local slot queue rejected request", "reason", err.Error(), "model", req.Model)
                writeQueue429(w, err)
                return
            } else {
                defer release()
            }
        }
        lease, err := s.acquireFairDispatch(ctx, fairPromptTokens(ctx))
        if err != nil {
            slog.Warn("fair local dispatch rejected request", "reason", err.Error(), "model", req.Model)
            writeQueue429(w, err)
            return
        }
        if lease != nil {
            defer lease.Release()
            ctx = withFairDispatch(ctx, lease)
        }
    }

    // #102 ADR-001 sub-task 4: register the in-flight task so the
    // /v1/agent/tasks/{id}/cancel endpoint can propagate cancellation to this
    // forward's ctx. task-id = X-Request-ID (middleware-injected). Wrap ctx
    // with WithCancel so registry.Cancel() signals the stream goroutine; the
    // slot is released by the existing defer above, NOT here (no double-
    // release). Release the registry entry on return (idempotent vs Cancel).
    if taskID := taskIDFromContext(ctx); taskID != "" {
        streamCtx, cancel := context.WithCancel(ctx)
        // B12: bind the enqueuing auth-key name so the cancel endpoint can
        // refuse a cross-tenant cancel. Empty when no principal (auth off).
        owner := ""
        if kc := middleware.GetAuthKeyConfig(ctx); kc != nil {
            owner = kc.Name
        }
        s.taskRegistry.Register(taskID, owner, cancel)
        defer s.taskRegistry.Release(taskID)
        ctx = streamCtx
    }

    start := time.Now()
    tenant := "anonymous"
    if kc := middleware.GetAuthKeyConfig(r.Context()); kc != nil && kc.Name != "" {
        tenant = kc.Name
    }

    // #423: propagate the no-store opt-out to the non-stream handler (which
    // has no *http.Request of its own).
    if optsOutOfSemanticCache(r) {
        ctx = withSemanticCacheOptOut(ctx)
    }

    // #608 rollout tap: decide once per request; on allow, mirror the
    // response bytes through a capped capture writer. Tenant for the record
    // prefers the real gateway tenant (key→team binding, identity lease),
    // falling back to the auth-key name, then shell session claims, then
    // "anonymous". /v1/completions converts to a chat request and re-uses
    // this handler, so one tap point covers both routes.
    var tapCap *rolloutTapCapture
    if s.rolloutTap != nil && s.rolloutTap.Enabled() {
        tapTenant := adapter.TenantFromContext(r.Context())
        if tapTenant == "" {
            if claims := shellClaimsFrom(r.Context()); claims.TenantID != "" {
                tapTenant = claims.TenantID
            }
        }
        if tapTenant == "" {
            tapTenant = tenant
        }
        var keyOverride *bool
        if kc := middleware.GetAuthKeyConfig(r.Context()); kc != nil {
            keyOverride = kc.RolloutTap
        }
        if s.rolloutTap.Allows(tapTenant, keyOverride) {
            tapCap = newRolloutTapCapture(w, s.cfg.Config.RolloutTap.CaptureMaxBytes, tapTenant)
            w = tapCap
        }
    }

    if req.Stream {
        // R10 (audit): global concurrent-stream cap. Reject with 429 when the
        // pool is full so a request burst cannot exhaust goroutines/FDs against
        // cloud fan-out (the local path is already hard-capped by max_concurrent
        // slots; this is the cloud-side backstop).
        ok, releaseSlot := s.acquireStreamSlot()
        if !ok {
            slog.Warn("stream chat rejected, concurrent stream cap reached",
                "model", req.Model, "max", s.cfg.Config.Routing.Stream.MaxConcurrentStreams)
            w.Header().Set("Content-Type", "application/json")
            w.Header().Set("Retry-After", "2")
            w.WriteHeader(http.StatusTooManyRequests)
            fmt.Fprintf(w, `{"error":{"message":"concurrent stream limit reached, retry shortly","type":"rate_limit_error"}}`)
            return
        }
        defer releaseSlot()
        // R9 (audit): per-request duration ceiling. The stream HTTP client uses
        // Timeout:0 (R3); without this, a cloud backend configured Timeout:0
        // could stall the handler + client conn indefinitely. 600s default sits
        // above the 180s idle watchdog so it only catches true stalls.
        streamCtx, cancelDeadline := s.streamDeadline(ctx)
        defer cancelDeadline()
        s.handleStreamChat(streamCtx, w, provider, &req, decision, budget, start)
    } else {
        // #734: propagate the bench bypass contract (X-Cache: bypass) to the
        // exact-key cache alongside the #423 semantic opt-out.
        if optsOutOfSemanticCache(r) {
            ctx = withSemanticCacheOptOut(ctx)
        }
        if requestsExactCacheBypass(r) {
            ctx = withExactCacheBypass(ctx)
        }
        if len(structuredSchema) > 0 {
            s.handleNonStreamChat(ctx, w, provider, &req, decision, budget, start, tenant, structuredSchema)
        } else {
            s.handleNonStreamChat(ctx, w, provider, &req, decision, budget, start, tenant)
        }
    }
    if tapCap != nil {
        s.emitRolloutTapRecord(&req, tapCap, start, adoptRolloutHeaderID(r.Header))
    }
}

// coarseIntent is a lightweight #159 admission heuristic when no semantic
// Intent is carried on the RouteDecision. It maps request shape to a tier
// label string understood by router.TierForRequest: streaming + a large-model
// name hint => heavy_model, else lightweight. Real semantic intent (D4
// classifier) is not threaded onto RouteDecision, so this is a coarse proxy
// — the tenant Tier tag is the primary signal and usually set when #159 is
// enabled.
type coarseIntent struct {
    stream bool
    model  string
}

func (c coarseIntent) String() string {
    if c.stream && isHeavyModelHint(c.model) {
        return "heavy_model"
    }
    return "lightweight"
}

// isHeavyModelHint returns true for model ids that suggest a long/heavy
// generation (large param count or known heavy family). Conservative: only
// flags obvious heavy models so the default path stays "general".
func isHeavyModelHint(model string) bool {
    switch {
    case strings.Contains(model, "70b"),
        strings.Contains(model, "72b"),
        strings.Contains(model, "405b"),
        strings.Contains(model, "diffusion"),
        strings.Contains(model, "dall"):
        return true
    }
    return false
}

// tenantTierFromContext reads the bound tenant's Tier tag from the auth
// Principal (#159). Empty when no team is bound or the team has no tier set.
func tenantTierFromContext(ctx context.Context) string {
    p := middleware.PrincipalFromContext(ctx)
    if p == nil || p.Team == nil {
        return ""
    }
    return p.Team.Tier
}

// acquireLocalSlot gates a local-backend forward on the opt-in wait-queue
// (#102 ADR-001 sub-task 3, extended by #159 3-tier priority). Returns a
// release closure the caller MUST defer. When both queues are disabled
// (hybrid/cloud, or mode=local without queue_enabled) it returns a no-op
// release + nil error immediately — zero behavior change. On timeout returns
// ErrQueueTimeout / ErrTierQueueTimeout (caller writes 429).
//
// #159: prefers the 3-tier TierQueue when configured (tiered admission by
// heavy/general/light), falling back to the single-tier slotQueue otherwise.
// tier is the admission class derived from the request intent + tenant tag.
func (s *Server) acquireLocalSlot(ctx context.Context, tier router.Tier) (func(), error) {
    if tq := s.router.LocalTierQueue(); tq != nil {
        return tq.Acquire(ctx, tier)
    }
    q := s.router.LocalQueue()
    if q == nil {
        return func() {}, nil
    }
    return q.Acquire(ctx, s.router.QueueTimeout())
}

// writeQueue429 emits the rate-limit error for a queue timeout. Mirrors the
// OpenAI error envelope shape used by the rest of /v1/chat/completions.
func writeQueue429(w http.ResponseWriter, err error) {
    w.Header().Set("Content-Type", "application/json")
    w.Header().Set("Retry-After", "5")
    w.WriteHeader(http.StatusTooManyRequests)
    fmt.Fprintf(w, `{"error":{"message":"local inference queue full: %s","type":"rate_limit_error"}}`, err.Error())
}

func (s *Server) resolveCloudProvider(decision *router.RouteDecision, req *adapter.ChatRequest, w http.ResponseWriter) adapter.Provider {
    cloudBackend := ""
    // Distinguish an EXPLICIT cloud target (models.supply entry or token-tier
    // routing set decision.CloudTarget) from the cloud_default fallback value.
    // The strategy balancer must only rebalance the fallback path: when the
    // explicit target happens to equal cloud_default, the old equality check
    // let the strategy randomly re-route the request to a different backend
    // (observed on the linux compat rig: supply glm-5 -> glm-cloud silently
    // rerouted to a mock backend because glm-cloud was also cloud_default).
    explicitTarget := decision != nil && decision.CloudTarget != ""
    if explicitTarget {
        cloudBackend = decision.CloudTarget
        slog.Info("using explicit cloud target", "cloud_target", cloudBackend)
    }
    snap := s.snapshot()
    cloudDefault := snap.Config.Routing.Fallback.CloudDefault
    if cloudBackend == "" {
        cloudBackend = cloudDefault
    }
    if cloudBackend == "" {
        cloudBackend = "openai"
    }

    var provider adapter.Provider
    if s.cloudStrategy == nil || explicitTarget || cloudDefault == "" {
        provider, _ = s.pool.Get(cloudBackend)
    } else {
        // Validate the default against the same pool snapshot used to select
        // candidates; reload must not remove it between those reads.
        providers := s.pool.SnapshotProviders()
        provider = providers[cloudBackend]
        if provider != nil {
            availableBackends := make([]string, 0, len(providers))
            for name, p := range providers {
                if p.Name() != "fusion-mlx" {
                    availableBackends = append(availableBackends, name)
                }
            }
            if len(availableBackends) > 1 {
                if selected := s.cloudStrategy.Select(availableBackends); selected != "" {
                    slog.Info("cloud strategy selected backend", "strategy", snap.Config.CloudRouting.Strategy, "backend", selected)
                    cloudBackend = selected
                    provider = providers[selected]
                }
            }
        }
    }
    if provider == nil {
        key := "routing.fallback.cloud_default"
        if explicitTarget && decision.Reason != "overflow_cooldown" {
            key = "cloud_target"
        }
        slog.Error("cloud backend not available", "key", key, "backend", cloudBackend)
        if w != nil {
            http.Error(w, `{"error":{"message":"Cloud backend not available","type":"server_error"}}`, http.StatusServiceUnavailable)
        }
        return nil
    }

    if req != nil {
        originalModel := req.Model
        if req.RouteHealthModel == "" {
            req.RouteHealthModel = originalModel
        }
        req.Model = s.applyCloudModelMapping(req.Model, cloudBackend)
        // #363 F5: a local-only model name reaching a cloud backend unmapped
        // (no routing.fallback.model_mapping entry) cannot be served — the
        // cloud responds with an error/empty stream and the request is wasted
        // money. Warn loudly so the operator adds the mapping. Deterministic
        // signal: the model is resident in fusion-mlx's model set (keyed by
        // the /v1/models id, e.g. mlx-community--Qwen3.5-4B-MLX-4bit).
        if req.Model == originalModel {
            if mlx := s.pool.GetFusionMLX(); mlx != nil {
                if modelSet := mlx.ModelSet(); modelSet[originalModel] {
                    slog.Warn("local model name routed to cloud unmapped, cloud backend cannot serve it",
                        "model", originalModel, "cloud_backend", cloudBackend,
                        "fix", "add routing.fallback.model_mapping entry")
                }
            }
        }
    }

    return provider
}

// applyCloudModelMapping maps a client-supplied model name to the cloud
// backend's actual model id via routing.fallback.model_mapping. This is what
// lets SDK model aliases (e.g. claude code's claude-opus-4-7) reach a backend
// that only serves a different model id (e.g. glm5.2 via LiteLLM). Returns the
// input unchanged when mapping is disabled or no entry matches. s.cfg is
// swapped on hot-reload via RebuildMiddlewareChain (main.go OnReload), so newly
// added aliases take effect after /admin/config/reload (which calls
// config.Reload) — see issue #57.
func (s *Server) applyCloudModelMapping(model, cloudBackend string) string {
    if model == "" {
        return model
    }
    if !s.cfg.Config.Routing.Fallback.Enabled || s.cfg.Config.Routing.Fallback.ModelMapping == nil {
        return model
    }
    mapped, ok := s.cfg.Config.Routing.Fallback.ModelMapping[model]
    if !ok || strings.TrimSpace(mapped) == "" {
        return model
    }
    slog.Info("model mapped for cloud routing",
        "local_model", model,
        "cloud_model", mapped,
        "cloud_backend", cloudBackend,
        "config_version", s.cfg.Version,
    )
    return mapped
}

// applyBnupMode implements #185 BNUP routing: when routing.bnup_mode is true
// and the request model starts with "bnup-", it remaps the model to the
// configured bnup_model (default Qwen2.5-32B-BNUP-Final) and auto-attaches
// the bnup_grammar (default "bnup-socratic") for GBNF-constrained generation.
// If the request already carries a grammar field (#184 passthrough), the
// client-supplied value wins. When the BNUP model is not loaded in the local
// fusion-mlx instance (e.g. before fusion-trainer #58 merges the weights),
// the request falls back to routing.default_model so the caller still gets a
// response instead of a 404. No-op when bnup_mode is false (default).
//
// #203: force=true bypasses the bnup_mode gate — used by /v1/solve-stream
// (dedicated K-12 endpoint) so BNUP semantics work out of the box without
// flipping the global default. When forced and the model is not already a
// "bnup-" alias, it is set to "bnup-socratic" before the remap.
func (s *Server) applyBnupMode(req *adapter.ChatRequest, force bool) {
    if !force {
        if !s.cfg.Config.Routing.BnupMode {
            return
        }
        if !strings.HasPrefix(req.Model, "bnup-") {
            return
        }
    } else {
        if !strings.HasPrefix(req.Model, "bnup-") {
            req.Model = "bnup-socratic"
        }
    }
    originalModel := req.Model
    target := strings.TrimSpace(s.cfg.Config.Routing.BnupModel)
    if target == "" {
        target = originalModel
    }

    // Fallback: if the BNUP model is not loaded locally, use the default
    // model so the request still gets served (no 404 crash). The grammar is
    // still attached — fusion-mlx will apply it to whatever model serves.
    if mlx := s.pool.GetFusionMLX(); mlx != nil {
        if modelSet := mlx.ModelSet(); modelSet != nil {
            if !modelSet[target] {
                if fallback := strings.TrimSpace(s.cfg.Config.Routing.DefaultModel); fallback != "" {
                    slog.Warn("bnup model not loaded, falling back to default",
                        "bnup_model", target,
                        "default_model", fallback,
                        "alias", originalModel,
                    )
                    req.Model = fallback
                } else {
                    req.Model = target
                }
            } else {
                req.Model = target
            }
        } else {
            req.Model = target
        }
    } else {
        req.Model = target
    }

    if req.Grammar == "" {
        if g := strings.TrimSpace(s.cfg.Config.Routing.BnupGrammar); g != "" {
            req.Grammar = g
        }
    }
    slog.Info("bnup mode applied",
        "alias", originalModel,
        "model", req.Model,
        "grammar", req.Grammar,
        "config_version", s.cfg.Version,
    )
}

func (s *Server) handleStreamChat(ctx context.Context, w http.ResponseWriter, provider adapter.Provider, req *adapter.ChatRequest, decision *router.RouteDecision, budget tokenizer.TokenBudget, start time.Time) {
    if !s.admitLocalPin(w, req) {
        return
    }
    // InitRequestLog reads the stream flag from the URL query only; OpenAI
    // clients put it in the JSON body. The stream handler is authoritative.
    if logEntry := middleware.GetRequestLog(ctx); logEntry != nil {
        logEntry.IsStream = true
    }
    // #116 resumable streams: when resume is enabled AND the route decision
    // picked the local backend, take the resumable path (decoupled pump +
    // rolling buffer + per-event id). Cloud/cluster/first-party paths are NOT
    // resumable (upstream has no cursor protocol) and fall through to the plain
    // forward loop below. The resumable handler owns its own watchdog/slot/
    // metrics, so it returns without reaching the plain path.
    if s.streamBuffers != nil && decision.Backend == router.LocalBackend && taskIDFromContext(ctx) != "" {
        s.handleStreamChatResumable(ctx, w, provider, req, decision, budget, start)
        return
    }
    // F4: wdCtx is a child of the request ctx so the idle watchdog can cancel
    // ONLY the child to unblock an upstream body.Read (stalled stream, issue
    // #69) while the parent ctx stays clean — ctx.Err()==nil after a watchdog
    // trip distinguishes it from a real client cancel (which cancels parent).
    // StreamChat receives wdCtx so the upstream goroutine honors the cancel.
    wdCtx, wdCancel := context.WithCancel(ctx)
    defer wdCancel()
    streamCfg := s.snapshot().Config.Routing.Stream
    _, isBridge := w.(*anthropicSSEBridge)
    wantUsage := isBridge || streamCfg.TerminatorUsageEnabled() || (req.StreamOptions != nil && req.StreamOptions.IncludeUsage)
    ch, err := streamChatWithUsage(wdCtx, provider, req, wantUsage, decision.Backend == router.LocalBackend)
    if err != nil {
        // #363 F4: if the PARENT request ctx is already dead, the client is
        // gone (CC abort / disconnect) — the establish error is a cancel
        // symptom, not a provider failure. Do not RecordFailure (pollutes the
        // breaker for a healthy backend) and do not overflow to cloud (spends
        // money for work nobody is waiting on). Mirrors the parent-ctx check
        // in anthropic_messages.go nonStreamClientCanceled; checked before the
        // slot-full divert for the same reason.
        if ctx.Err() != nil {
            slog.Info("stream chat establish aborted by client disconnect, skipping failure record and overflow",
                "provider", provider.Name(), "model", req.Model, "error", err, "ctx_err", ctx.Err())
            s.recordCanaryTerminal(decision, req, false, ctx.Err(), "incomplete")
            // #568: the aborted request may have been the half-open probe —
            // release the slot or recovery starves until the window expires.
            if decision.Backend == router.LocalBackend {
                s.router.ReleaseProbe(string(chatBreaker(req, decision)))
            }
            s.emitHarnessPost(ctx, provider.Name(), req.Model, budget.InputTokens, 0, true, "client_canceled")
            return
        }
        // RR4: ErrLocalSlotFull is an expected diversion (local hard cap
        // reached), not a backend failure. Resolve a cloud provider, map the
        // model, and recurse into this same stream handler so the client gets
        // a real cloud SSE stream instead of a 502. No breaker failure record
        // (would trip local + cascade) and no ERROR log (normal load-shed).
        if errors.Is(err, adapter.ErrLocalSlotFull) && decision.Backend == router.LocalBackend {
            if req.LocalPin != "" {
                s.router.ReleaseProbe(string(chatBreaker(req, decision)))
                s.stampRouteInfo(ctx, req, decision, req.LocalPin)
                s.emitHarnessPost(ctx, req.LocalPin, req.Model, budget.InputTokens, 0, false, "upstream_error")
                writeTypedGatewayError(w, http.StatusServiceUnavailable, "local_slot_full", "pinned local backend is busy")
                return
            }
            slog.Info("RR4 local slot full, diverting stream chat to cloud",
                "model", req.Model, "reason", "max_concurrent reached")
            // #568: diverted probe neither succeeds nor fails — release the slot.
            s.router.ReleaseProbe(string(chatBreaker(req, decision)))
            // #389: a multimodal request must not divert to the text-only
            // cloud_default — the local VLM id would be rejected upstream
            // (400 → 502). No cloud VLM configured → clear 503 instead.
            mmDivert, mmOK := s.multimodalDivertDecision(req)
            if !mmOK {
                slog.Warn("RR4 local slot full but multimodal request has no cloud VLM, refusing text-only cloud divert",
                    "model", req.Model,
                    "hint", "configure routing.multimodal.cloud_backend + cloud_model or raise routing.local_priority.max_concurrent")
                // #568: request never reaches local — release the probe slot.
                s.router.ReleaseProbe(string(chatBreaker(req, decision)))
                s.stampRouteInfo(ctx, req, decision, provider.Name())
                s.emitHarnessPost(ctx, provider.Name(), req.Model, budget.InputTokens, 0, false, "upstream_error")
                http.Error(w, `{"error":{"message":"local slot cap reached and the multimodal request cannot be diverted to the text-only cloud default (routing.fallback.cloud_default); configure routing.multimodal.cloud_backend + cloud_model or raise routing.local_priority.max_concurrent","type":"server_error"}}`, http.StatusServiceUnavailable)
                return
            }
            cloudDecision := &router.RouteDecision{Backend: router.CloudBackend, Reason: "rr4_slot_full_redirect"}
            if mmDivert != nil {
                cloudDecision = mmDivert
            }
            cloudProvider := s.resolveCloudProvider(cloudDecision, req, nil)
            if cloudProvider != nil {
                s.handleStreamChat(ctx, w, cloudProvider, req, cloudDecision, budget, start)
                return
            }
            slog.Error("RR4 stream cloud diversion failed: no cloud provider available", "model", req.Model)
            s.stampRouteInfo(ctx, req, decision, provider.Name())
            s.emitHarnessPost(ctx, provider.Name(), req.Model, budget.InputTokens, 0, false, "upstream_error")
            writeChatFailedError(ctx, w, "Stream chat failed", err)
            return
        }
        s.recordCanaryTerminal(decision, req, true, err, "")
        slog.Error("stream chat failed", "provider", provider.Name(), "error", err)
        observability.RecordRequest(string(decision.Backend), req.Model, "error")
        s.recordOutcome(chatBreaker(req, decision), decision.NodeID, false)
        // #301: stream-establish error on local/cluster → cloud overflow,
        // mirroring the non-stream A4 path (only establish errors — once
        // bytes flowed to the client a mid-stream failure cannot be retried
        // transparently). Cost is an input-only estimate: output tokens are
        // unknown before the cloud stream runs, so the ceiling counts
        // conservatively (over-counts when cloud also fails, never
        // under-counts). Fail-closed / ceiling-reached → the local error
        // surfaces, same policy as non-stream.
        if decision.Backend == router.LocalBackend && req.LocalPin == "" {
            ov := s.overflowConfig(ctx)
            now := time.Now()
            if !ov.Enabled {
                slog.Warn("cloud overflow disabled (fail-closed), surfacing local stream error",
                    "backend", decision.Backend, "model", req.Model, "error", err)
            } else if s.overflow.ceilingBlocked(now, ov.CostCeiling) {
                slog.Error("cloud overflow refused: daily cost ceiling reached (stream)",
                    "ceiling_usd", ov.CostCeiling, "model", req.Model, "local_error", err)
                s.recordCloudOverflowEvent("ceiling_reached", string(decision.Backend), "", req.Model, 0)
                s.stampRouteInfo(ctx, req, decision, provider.Name())
                http.Error(w, `{"error":{"message":"cloud overflow daily cost ceiling reached (routing.fallback.overflow.cost_ceiling) and the local backend also failed","type":"server_error"}}`, http.StatusServiceUnavailable)
                s.emitHarnessPost(ctx, provider.Name(), req.Model, budget.InputTokens, 0, false, "upstream_error")
                return
            } else {
                // #389: multimodal + no cloud VLM configured → diverting would
                // send the local VLM id to the text-only cloud_default; the
                // local error surfaces instead (same policy as fail-closed).
                mmDivert, mmOK := s.multimodalDivertDecision(req)
                if !mmOK {
                    slog.Warn("cloud overflow refused for multimodal request: no cloud VLM configured (fail-closed), surfacing local stream error",
                        "backend", decision.Backend, "model", req.Model, "error", err,
                        "hint", "configure routing.multimodal.cloud_backend + cloud_model")
                } else if !router.PrivacyCloudAllowed(ctx, config.GetSnapshot()) {
                    // #906: same privacy re-check as the non-stream A4 path —
                    // a local_only / tainted pin never leaves the allowed set,
                    // even when the local stream-establish failed.
                    slog.Warn("privacy pin excludes cloud, refusing stream overflow (fail-closed)",
                        "backend", decision.Backend, "model", req.Model, "local_error", err)
                    s.recordCloudOverflowEvent("privacy_blocked", string(decision.Backend), "", req.Model, 0)
                    s.stampRouteInfo(ctx, req, decision, provider.Name())
                    w.Header().Set("Content-Type", "application/json")
                    w.Header().Set("Retry-After", "5")
                    w.WriteHeader(http.StatusTooManyRequests)
                    fmt.Fprintf(w, `{"error":{"message":"privacy constraints exclude cloud backends and the local backend failed, retry shortly","type":"rate_limit_error"}}`)
                    s.emitHarnessPost(ctx, provider.Name(), req.Model, budget.InputTokens, 0, false, "privacy_rejected")
                    return
                } else if !router.ModelAllowedByCloudList(req.Model, s.cfg.Config.Routing.CloudModels) {
                    // #2144: re-check the cloud_models allowlist before the
                    // stream-establish overflow dispatches to cloud — the
                    // initial decision forced local on an allowlist miss
                    // (P0.15); a local failure must not lift the pin
                    // (fail-closed, same shape as the #906 privacy re-check
                    // and the non-stream A4 check).
                    slog.Warn("cloud_models allowlist excludes model, refusing stream overflow (fail-closed)",
                        "backend", decision.Backend, "model", req.Model, "local_error", err)
                    s.recordCloudOverflowEvent("allowlist_blocked", string(decision.Backend), "", req.Model, 0)
                    s.stampRouteInfo(ctx, req, decision, provider.Name())
                    w.Header().Set("Content-Type", "application/json")
                    w.Header().Set("Retry-After", "5")
                    w.WriteHeader(http.StatusServiceUnavailable)
                    fmt.Fprintf(w, `{"error":{"message":"model is pinned to the local backend (routing.cloud_models) and the local backend failed; cloud overflow refused","type":"server_error"}}`)
                    s.emitHarnessPost(ctx, provider.Name(), req.Model, budget.InputTokens, 0, false, "allowlist_rejected")
                    return
                } else {
                    cloudDecision := &router.RouteDecision{Backend: router.CloudBackend, Reason: "overflow_stream"}
                    if mmDivert != nil {
                        cloudDecision = mmDivert
                    }
                    cloudProvider := s.resolveCloudProvider(cloudDecision, req, nil)
                    if cloudProvider != nil {
                        overflowReason := "local_failure"
                        if decision.Backend == router.ClusterBackend {
                            overflowReason = "cluster_failure"
                        }
                        costDelta := cost.CalculateCost(req.Model, budget.InputTokens, 0)
                        s.overflow.chargeOverflow(now, costDelta)
                        s.overflow.armCooldown(now, ov.Cooldown)
                        s.recordCloudOverflowEvent(overflowReason, string(decision.Backend), cloudProvider.Name(), req.Model, costDelta)
                        w.Header().Set("X-Fusion-Routed", "cloud")
                        s.handleStreamChat(ctx, w, cloudProvider, req, cloudDecision, budget, start)
                        return
                    }
                    slog.Error("stream overflow failed: no cloud provider available", "model", req.Model)
                }
            }
        }
        // Stream failure previously left the log entry blank (model/backend/
        // error_message all empty) — the non-stream path stamps at its error
        // exit, the stream path did not.
        s.stampRouteInfo(ctx, req, decision, provider.Name())
        s.emitHarnessPost(ctx, provider.Name(), req.Model, budget.InputTokens, 0, false, "upstream_error")
        writeChatFailedError(ctx, w, "Stream chat failed", err)
        return
    }

    w.Header().Set("Content-Type", "text/event-stream")
    w.Header().Set("Cache-Control", "no-cache")
    w.Header().Set("Connection", "keep-alive")
    w.Header().Set("X-Route-Decision", fmt.Sprintf("%s:%s", decision.Backend, decision.Reason))
    w.Header().Set("X-Token-Budget", fmt.Sprintf("%d", budget.TotalBudget))
    w.Header().Set("X-Fusion-Degraded", "false")

    flusher, canFlush := w.(http.Flusher)
    var outputTokens, reportedPromptTokens int
    // #421: max upstream prompt-cache hit tokens seen in any usage chunk —
    // providers report cached_tokens cumulatively per chunk, so max (not sum).
    var cachedTokens int
    var lastChunkID string
    var terminalUsage streamTerminalUsage
    // #915: local MLX delivers authoritative usage inline on the finish chunk.
    terminalUsage.allowInlineFinal = isInlineFinalUsageProvider(provider, decision.Backend == router.LocalBackend)
    upstreamDone := false

    // F4 fix: idle watchdog + keepalive + timing summary, mirroring
    // handleStreamAnthropicMessages (issue #69/#81). The prior plain
    // `for chunk := range ch` blocked on body.Read forever when an upstream
    // stalled without closing the connection — the same mid-stream stall class
    // issue #69 fixed for /v1/messages but left absent on the OpenAI-compat
    // path, which carries the larger share of traffic (local + multi-cloud).
    // wdCtx is a child of the request ctx: the idle watchdog cancels only the
    // child to unblock body.Read, while the parent ctx distinguishes a real
    // client cancel (suppress terminal) from a watchdog trip (end honestly).
    // OpenAI-compat SSE has no native ping event, so keepalive emits an SSE
    // comment line (`: keepalive\n\n`) the client ignores but that keeps bytes
    // flowing so a slow-but-live upstream is not timed out.
    streamStart := time.Now()
    // Plan §5.2: per-stream TTFT/TPOT capture (request start = handler
    // start, so queue/route time counts toward TTFT). G10: also collect
    // per-chunk records when capture.stream_chunks is on (default off).
    pcfg := config.GetSnapshot().Config.Persistence
    timing := newStreamTiming(start, pcfg.Enabled && pcfg.Capture.StreamChunks)
    var firstChunkAt time.Time
    var lastChunkAt time.Time
    chunkCount := 0
    endReason := "ch_closed_no_done"
    // R8 (audit): track whether the stream emitted a terminal chunk. OpenAI-wire
    // streams signal completion via Choices[].FinishReason non-nil on the last
    // chunk. If the upstream channel closes WITHOUT that sentinel (and no
    // watchdog trip / client cancel), the response was truncated mid-generation
    // — the audit found this fell into the success branch, recording success +
    // nudging the breaker toward healthy, so a repeatedly-dying local stayed in
    // rotation. sawFinishReason lets the terminal block distinguish "closed
    // clean" from "closed incomplete".
    sawFinishReason := false

    writeChunk := func(chunk adapter.StreamChunk) bool {
        if !isBridge {
            chunk = withoutInlineStreamUsage(chunk)
        }
        // E1 (audit): when the provider carried the verbatim upstream bytes
        // (Raw), emit them directly — skipping the per-frame json.Marshal the
        // audit found burning ~1-2 cores of pure serialization at ~50
        // concurrent long streams. Fall back to marshal for chunks built
        // in-process (synthetic usage chunk, converted Anthropic chunks)
        // where Raw is nil. The emitted bytes are semantically identical for
        // OpenAI-wire providers; raw is actually more faithful (preserves
        // unknown upstream fields) — the audit's "non-invasive forwarding"
        // principle.
        data := chunk.Raw
        if len(data) == 0 {
            var err error
            data, err = json.Marshal(chunk)
            if err != nil {
                slog.Error("marshal stream chunk failed", "error", err)
                return true
            }
        }
        if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
            slog.Warn("stream chat client write failed", "provider", provider.Name(), "error", err)
            return false
        }
        if canFlush {
            flusher.Flush()
        }
        return true
    }

    if streamCfg.KeepaliveInterval <= 0 {
        // Backward-compat: no keepalive/watchdog configured, pure blocking
        // forward loop (original behavior, plus the F2 client-cancel check).
        for chunk := range ch {
            select {
            case <-ctx.Done():
                slog.Info("stream chat cancelled by client", "provider", provider.Name(), "error", ctx.Err())
                if canceller, ok := provider.(interface{ Cancel(string) }); ok {
                    canceller.Cancel(lastChunkID)
                }
                endReason = "client_canceled"
                goto streamDone
            default:
            }
            // #363 F3: explicit [DONE] sentinel forwarded by parseSSEStream —
            // a terminal marker. Do not forward (the handler appends its own
            // [DONE] after the usage chunk) and do not count as a chunk.
            if string(chunk.Raw) == "[DONE]" {
                sawFinishReason = true
                upstreamDone = true
                terminalUsage.ambiguous = terminalUsage.ambiguous || chunk.UsageUnreliable
                goto streamDone
            }
            if chunk.Usage != nil {
                outputTokens = max(outputTokens, chunk.Usage.CompletionTokens)
                reportedPromptTokens = max(reportedPromptTokens, chunk.Usage.PromptTokens)
            }
            if c := chunk.Usage.CachedTokenCount(); c > cachedTokens {
                cachedTokens = c
            }
            if !isBridge && terminalUsage.observe(chunk) {
                continue
            }
            if !sawFinishReason {
                for _, c := range chunk.Choices {
                    if c.FinishReason != nil {
                        sawFinishReason = true
                        break
                    }
                }
            }
            lastChunkID = chunk.ID
            chunkCount++
            chunkNow := time.Now()
            lastChunkAt = chunkNow
            timing.observe(chunkNow, len(chunk.Raw))
            if firstChunkAt.IsZero() {
                firstChunkAt = lastChunkAt
                // #763: the first forwarded chunk proves the backend is
                // generating — close a half-open probe now instead of at
                // stream completion, so a minutes-long generation cannot
                // starve recovery.
                s.router.ProbeFirstByte(string(chatBreaker(req, decision)))
            }
            if !writeChunk(chunk) {
                endReason = "write_failed"
                goto streamDone
            }
        }
    } else {
        ticker := time.NewTicker(streamCfg.KeepaliveInterval)
        defer ticker.Stop()
        lastUpstreamAt := time.Now()
        watchdogTripped := false
        done := false
        for !done {
            select {
            case chunk, ok := <-ch:
                if !ok {
                    done = true
                    break
                }
                lastUpstreamAt = time.Now()
                // #363 F3: explicit [DONE] sentinel from parseSSEStream —
                // terminal marker, not forwarded or counted (see above).
                if string(chunk.Raw) == "[DONE]" {
                    sawFinishReason = true
                    upstreamDone = true
                    terminalUsage.ambiguous = terminalUsage.ambiguous || chunk.UsageUnreliable
                    goto streamDone
                }
                if chunk.Usage != nil {
                    outputTokens = max(outputTokens, chunk.Usage.CompletionTokens)
                    reportedPromptTokens = max(reportedPromptTokens, chunk.Usage.PromptTokens)
                }
                if c := chunk.Usage.CachedTokenCount(); c > cachedTokens {
                    cachedTokens = c
                }
                if !isBridge && terminalUsage.observe(chunk) {
                    continue
                }
                if !sawFinishReason {
                    for _, c := range chunk.Choices {
                        if c.FinishReason != nil {
                            sawFinishReason = true
                            break
                        }
                    }
                }
                lastChunkID = chunk.ID
                chunkCount++
                lastChunkAt = time.Now()
                timing.observe(lastChunkAt, len(chunk.Raw))
                if firstChunkAt.IsZero() {
                    firstChunkAt = lastChunkAt
                }
                if !writeChunk(chunk) {
                    endReason = "write_failed"
                    done = true
                }
            case <-ticker.C:
                if !watchdogTripped && time.Since(lastUpstreamAt) >= streamCfg.IdleTimeout {
                    slog.Warn("stream chat idle watchdog tripped, cancelling upstream",
                        "provider", provider.Name(), "model", req.Model,
                        "idle", time.Since(lastUpstreamAt), "threshold", streamCfg.IdleTimeout)
                    watchdogTripped = true
                    endReason = "watchdog_tripped"
                    wdCancel()
                    done = true
                } else if !watchdogTripped {
                    // SSE comment keepalive keeps bytes flowing (#69/#81), but
                    // #259: an Anthropic downstream (the OpenAI→Anthropic SSE
                    // bridge) and Claude Code parse only real SSE events — the
                    // TTFB timer never resets on comments, so CC cancels the
                    // stream mid-prefill. Emit an Anthropic-native ping event
                    // for that surface — same contract as the aggregate loop
                    // (anthropic_messages.go). OpenAI-wire clients keep the
                    // comment (they ignore both).
                    keepalive := ": keepalive\n\n"
                    if _, isBridge := w.(*anthropicSSEBridge); isBridge {
                        keepalive = "event: ping\ndata: {\"type\":\"ping\"}\n\n"
                    }
                    if _, err := fmt.Fprint(w, keepalive); err != nil {
                        slog.Warn("stream chat keepalive write failed", "provider", provider.Name(), "error", err)
                        endReason = "write_failed"
                        done = true
                    } else if canFlush {
                        flusher.Flush()
                    }
                }
            case <-ctx.Done():
                slog.Info("stream chat cancelled by client", "provider", provider.Name(), "error", ctx.Err())
                if canceller, ok := provider.(interface{ Cancel(string) }); ok {
                    canceller.Cancel(lastChunkID)
                }
                endReason = "client_canceled"
                done = true
            }
        }
    }

streamDone:
    promptTokens := taskStreamPromptTokens(ctx, budget.InputTokens, reportedPromptTokens)
    settlementBackend := taskSettlementProvider(ctx, string(decision.Backend), provider.Name())
    ctx = deferIncompleteTaskSettlement(ctx, ctx.Err() == nil && (upstreamDone || streamUsageComplete(sawFinishReason, endReason)))
    if ctx.Err() != nil || endReason == "write_failed" {
        s.recordCanaryTerminal(decision, req, false, nil, "")
    } else if endReason == "watchdog_tripped" {
        s.recordCanaryTerminal(decision, req, true, context.DeadlineExceeded, "watchdog_tripped")
    } else if !sawFinishReason && endReason == "ch_closed_no_done" {
        s.recordCanaryTerminal(decision, req, true, errors.New("upstream closed without terminal marker"), "incomplete")
    } else {
        s.recordCanaryTerminal(decision, req, true, nil, "")
    }
    if endReason == "ch_closed_no_done" && sawFinishReason {
        endReason = "done"
    }
    observeFairOutput(ctx, outputTokens)
    settleFairOutput(ctx, streamUsageComplete(sawFinishReason, endReason))
    // #363 F3: the channel closed. A stream that completed with a finish_reason
    // chunk (or an explicit [DONE] sentinel from parseSSEStream) is a clean
    // end — label it "done" so summaries no longer show the misleading
    // "ch_closed_no_done" for healthy streams (617 log lines conflated clean
    // completion with truncation). Only a close with neither sentinel keeps
    // "ch_closed_no_done" and is relabeled "incomplete" below.
    // F4 timing summary (mirrors /v1/messages #81): one INFO per stream so a
    // "response stopped arriving" recurrence is diagnosable as upstream stall
    // (watchdog_tripped / long last_chunk_idle) vs client cancel (H-A vs H-B).
    func() {
        dur := time.Since(streamStart)
        firstTTFB := time.Duration(0)
        if !firstChunkAt.IsZero() {
            firstTTFB = firstChunkAt.Sub(streamStart)
        }
        lastIdle := time.Duration(0)
        if !lastChunkAt.IsZero() {
            lastIdle = time.Since(lastChunkAt)
        }
        slog.Info("stream chat summary",
            "model", req.Model,
            "backend", string(decision.Backend),
            "provider", provider.Name(),
            "duration", dur,
            "chunks", chunkCount,
            "first_event_ttfb", firstTTFB,
            "last_event_idle", lastIdle,
            "end_reason", endReason,
            "gen_ai.request.model", req.Model,
            "gen_ai.system", observability.GenAISystemForBackend(string(decision.Backend)),
            "gen_ai.response.finish_reasons", []string{endReason})
    }()

    // Plan §5.2: stamp TTFT/TPOT/chunk signals BEFORE the cancel/write_failed
    // early return below — a client cancel still has a meaningful TTFT and the
    // partial generation's TPOT, and losing them would make the latency report
    // blind to exactly the streams users abandon.
    if logEntry := middleware.GetRequestLog(ctx); logEntry != nil {
        stampTimingMetrics(logEntry, timing, outputTokens, float64(time.Since(start))/float64(time.Millisecond))
        s.recordRoleLatency(config.ResolvedModel{Backend: provider.Name(), Bare: req.Model}, logEntry.TTFT)
    }
    observability.RecordLatencyMetrics(string(decision.Backend), req.Model,
        timing.ttftMS()/1000, timing.tpotMS()/1000)

    // F4: terminal handling by exit reason. client_canceled (ctx.Err()!=nil on
    // the PARENT ctx) or write_failed means the client is gone — do NOT write a
    // terminal the client won't read and do NOT record success (mirrors the
    // /v1/messages cancel suppression, issue #46; broken pipe, issue #79).
    // watchdog_tripped means the upstream stalled: fall through to write [DONE]
    // so the client finalizes a short-but-complete response it can retry, but
    // record a stall + RecordFailure below so a repeatedly-dead local trips its
    // breaker. clean completion falls through to usage + [DONE] + success.
    if ctx.Err() != nil || endReason == "write_failed" {
        errorClass := endReason
        if ctx.Err() != nil {
            errorClass = "client_canceled"
        }
        // GW-003: the committed SSE status stays 200 — the terminal outcome
        // is the only channel that records the real end state for the
        // request log / correlation / identity planes.
        if logEntry := middleware.GetRequestLog(ctx); logEntry != nil {
            logEntry.TerminalOutcome = errorClass
        }
        // GW-002: the client is gone but the upstream work happened — meter
        // the observed usage (exact when a usage frame arrived, estimated
        // from observed deltas otherwise) so partial generation still counts
        // against quotas, task budgets, and prepaid wallets. Same sink as the
        // clean path; the request log keeps the real exit reason.
        if logEntry := middleware.GetRequestLog(ctx); logEntry != nil {
            logEntry.Model = req.Model
            logEntry.OutputTokens = outputTokens
            logEntry.TotalTokens = promptTokens + outputTokens
        }
        s.recordLLMOutcome(ctx, settlementBackend, req.Model, promptTokens, outputTokens, true, errorClass)
        // #568: client gone mid-stream — no Record* will pair with the probe
        // reservation taken at dispatch; release it so recovery is not starved.
        if decision.Backend == router.LocalBackend {
            s.router.ReleaseProbe(string(chatBreaker(req, decision)))
        }
        return
    }

    if wantUsage && !isBridge {
        if data := terminalUsage.frame(upstreamDone && endReason == "done"); len(data) != 0 {
            writeChunk(adapter.StreamChunk{Raw: data})
        }
    }

    fmt.Fprintf(w, "data: [DONE]\n\n")
    if canFlush {
        flusher.Flush()
    }

    duration := time.Since(start).Seconds()
    // F4: record by exit reason. watchdog_tripped is a stall, not a success —
    // RecordFailure nudges the breaker so a dead local trips; the metric status
    // reflects the real outcome rather than masking every exit as "success".
    // R8 (audit): a channel that closed WITHOUT a terminal FinishReason (and no
    // watchdog trip / client cancel) was truncated mid-generation by the
    // upstream — not a clean completion. Recording it as success left the
    // breaker blind to a repeatedly-dying backend (it looked healthy). Split
    // the else branch: clean completion (sawFinishReason) → success; closed
    // without a terminal marker → incomplete → RecordFailure so the breaker
    // sees the truncation. watchdog_tripped / client_canceled / write_failed
    // keep their own branches above.
    if endReason == "watchdog_tripped" {
        observability.RecordRequest(string(decision.Backend), req.Model, "stall")
        s.recordOutcome(chatBreaker(req, decision), decision.NodeID, false)
    } else if !sawFinishReason && endReason == "ch_closed_no_done" {
        // Upstream closed the channel without ever emitting a terminal chunk.
        endReason = "incomplete"
        slog.Warn("stream chat closed without finish_reason, recording incomplete",
            "provider", provider.Name(), "model", req.Model, "chunks", chunkCount)
        observability.RecordRequest(string(decision.Backend), req.Model, "incomplete")
        s.recordOutcome(chatBreaker(req, decision), decision.NodeID, false)
        // #844: durably record the partial attempt with zero billable usage
        // and mark the context so the follow-up recordAndCharge cannot
        // settle estimated truncation as exact usage. The journal record
        // stays incomplete until an authoritative reconciliation replaces
        // its usage (upstream blocker: fusion-mlx#1985 exact aborted usage).
        s.commitIncompleteAttempt(ctx, settlementBackend, req.Model, budget.InputTokens, outputTokens, "incomplete")
        ctx = context.WithValue(ctx, attemptJournalIncompleteKey{}, true)
    } else {
        observability.RecordRequest(string(decision.Backend), req.Model, "success")
        s.recordOutcome(chatBreaker(req, decision), decision.NodeID, true)
    }
    observability.RecordDuration(string(decision.Backend), req.Model, duration)
    observability.RecordTokens("input", string(decision.Backend), budget.InputTokens)
    observability.RecordGenAITokens(observability.GenAISystemForBackend(string(decision.Backend)), req.Model, "input", budget.InputTokens)

    // Update request log with model/channel/token details
    if logEntry := middleware.GetRequestLog(ctx); logEntry != nil {
        logEntry.Model = req.Model
        logEntry.ChannelName = cmp.Or(req.LocalPin, provider.Name())
        logEntry.ChannelType = string(decision.Backend)
        logEntry.InputTokens = promptTokens
        logEntry.OutputTokens = outputTokens
        logEntry.TotalTokens = promptTokens + outputTokens
        logEntry.CachedTokens = cachedTokens
        // GW-003: watchdog stalls and upstream truncations reach this block
        // with HTTP 200 committed — stamp the outcome so finalize marks the
        // row as a failure. "done" stays empty (clean success).
        if endReason != "done" {
            logEntry.TerminalOutcome = endReason
        }
    }

    // Latency tracking for stream
    if s.latencyTracker != nil {
        s.latencyTracker.Record(provider.Name(), time.Duration(duration*float64(time.Second)))
    }

    // Cost tracking for stream (#159: record + charge quota in one sink)
    errorClass := endReason
    if errorClass == "done" {
        errorClass = ""
    }
    s.recordLLMOutcome(ctx, settlementBackend, req.Model, promptTokens, outputTokens, false, errorClass)
    // #805 stage 2: feed the warm-prefix table from the stream's cache hits.
    s.recordWarmPrefix(ctx, req.Model, cachedTokens)
}

func (s *Server) handleNonStreamChat(ctx context.Context, w http.ResponseWriter, provider adapter.Provider, req *adapter.ChatRequest, decision *router.RouteDecision, budget tokenizer.TokenBudget, start time.Time, tenantName string, structuredSchema ...[]byte) {
    if !s.admitLocalPin(w, req) {
        return
    }
    // #734: X-Cache: bypass (bench hygiene, fusion-bench #47) — neither the
    // exact-key cache nor the semantic cache may read or store for this
    // request. Leaving cacheKey empty disables every store site below; the
    // response echoes the bypass so the caller can verify the contract.
    bypass := exactCacheBypassed(ctx)
    if bypass {
        w.Header().Set("X-Cache", "BYPASS")
    }
    // Cache lookup. #843: canary identity (role/adapter/group/generation)
    // participates in the exact cache key and disables the semantic cache —
    // a canary generation's response must never serve stable traffic through
    // any cache or coalescer path, and vice versa.
    canaryIdentity := canaryCacheIdentity(decision)
    multiChoice := multiChoiceRequested(req)
    if multiChoice {
        slog.Info("forwarding multi-choice request without caching", "model", req.Model, "n", *req.N)
    }
    cacheProvider, cacheModel := provider.Name(), req.Model
    semanticModel, taskCacheScope := req.Model, ""
    if task := taskContextFromCtx(ctx); task.versioned {
        // V1 cache entries must have known provider provenance. Do not reuse
        // legacy cache entries, or usage produced by another provider or org.
        taskCacheScope = cache.ComputeCacheKey(cacheModel, nil, nil, nil, nil,
            "settlement", "task-v1", "org", task.OrganizationID, "provider", cacheProvider)
        semanticModel = taskCacheScope
    }
    var cacheKey string
    if s.cache != nil && !bypass && !multiChoice && len(structuredSchema) == 0 && s.cacheModelCacheable(req.Model) {
        // Plain decisions keep the pre-#843 key byte-identical (external
        // key computation must still hit); canary decisions extend it.
        if canaryIdentity != "" {
            cacheKey = cache.ComputeCacheKey(req.Model, req.Messages, req.Temperature, req.MaxTokens, req.TopP,
                "tenant", tenantName, "tools", req.Tools, "tool_choice", req.ToolChoice, "stop", req.Stop,
                "canary", canaryIdentity)
        } else {
            cacheKey = cache.ComputeCacheKey(req.Model, req.Messages, req.Temperature, req.MaxTokens, req.TopP,
                "tenant", tenantName, "tools", req.Tools, "tool_choice", req.ToolChoice, "stop", req.Stop)
        }
        if taskCacheScope != "" {
            cacheKey = taskCacheScope + ":" + cacheKey
        }
        if cached, ok := s.cache.Get(cacheKey); ok {
            slog.Debug("cache hit for non-stream chat", "model", req.Model)
            // #log-model: stamp route info even on cache hits — the request
            // did use this model, so the log must show it (was blank "-").
            s.stampRouteInfo(ctx, req, decision, provider.Name())
            // #log-tokens: stamp the cached response's usage counts too
            // (were 0/0/0 on every cache hit).
            stampCachedUsage(ctx, cached)
            // Plan §5.2: stamp TTFT so a cache-hit row is not a timing blank —
            // the histogram is SKIPPED though: a cache hit is not generation
            // latency and would skew the TTFT distribution.
            if logEntry := middleware.GetRequestLog(ctx); logEntry != nil {
                stampTimingMetrics(logEntry, nil, logEntry.OutputTokens,
                    float64(time.Since(start))/float64(time.Millisecond))
            }
            s.meterCachedServed(ctx, cached, taskSettlementProvider(ctx, string(decision.Backend), cacheProvider), cacheModel)
            w.Header().Set("Content-Type", "application/json")
            w.Header().Set("X-Cache", "HIT")
            w.Header().Set("X-Route-Decision", fmt.Sprintf("%s:%s", decision.Backend, decision.Reason))
            w.Header().Set("X-Token-Budget", fmt.Sprintf("%d", budget.TotalBudget))
            // #847: a cache hit consumes no engine work — settle the fair
            // lease with zero output charge (cached usage was already
            // accounted on the original request).
            settleFairOutput(ctx, true)
            _, _ = w.Write(cached)
            return
        }
    }

    // #400: semantic cache — a near-identical prompt (cosine similarity ≥
    // semantic_cache.similarity_threshold) serves the stored response without
    // hitting the engine. Runs after the exact-key cache (free) and before the
    // upstream fetch (one embedding round trip on the miss path, deduped by
    // the cache's embed cache). Skipped for tool-calling and multimodal
    // requests: a semantically-similar prompt must not surface a stored
    // tool_calls payload or an answer to a different image. Streaming is not
    // semantically cached (each stream is unique).
    // #423: the similarity runs on the USER payload embedding only; the
    // system prompt is hash-matched exactly as a precondition. X-Cache:
    // no-store / Cache-Control: no-store bypasses the semantic cache for
    // both Search and Store.
    // #1817: an explicit temperature > 0 demands stochastic sampling —
    // serving a stored response (or storing this one for later replay)
    // silently collapses replica variance to 1. Skip Search AND Store for
    // such requests. Nil-temperature requests keep the cache so the
    // default-path dedup behavior is unchanged.
    semanticSkip := semanticCacheOptedOut(ctx) ||
        bypass || // #734/V2.2.1: task-policy no_cache or bench bypass forbids semantic read+store too
        (req.Temperature != nil && *req.Temperature > 0) ||
        canaryIdentity != "" || // #843: canary generations are not semantically cacheable
        multiChoice || // #931: multi-choice responses are not semantically cacheable
        len(structuredSchema) > 0 ||
        !s.cacheModelCacheable(req.Model) // #829: per-model cache allowlist
    semanticKey := semanticCacheKey{}
    if !semanticSkip {
        semanticKey = s.semanticCachePrompt(req)
    } else {
        slog.Debug("semantic cache bypassed: opted-out or explicit temperature > 0", "model", req.Model)
    }
    if semanticKey.Payload != "" {
        if cached, ok := s.semanticCache.Search(semanticKey.Payload, semanticKey.SystemHash, semanticModel); ok {
            slog.Info("semantic cache hit", "model", req.Model)
            s.stampRouteInfo(ctx, req, decision, provider.Name())
            stampCachedUsage(ctx, cached)
            if logEntry := middleware.GetRequestLog(ctx); logEntry != nil {
                stampTimingMetrics(logEntry, nil, logEntry.OutputTokens,
                    float64(time.Since(start))/float64(time.Millisecond))
            }
            s.meterCachedServed(ctx, cached, taskSettlementProvider(ctx, string(decision.Backend), cacheProvider), cacheModel)
            w.Header().Set("Content-Type", "application/json")
            w.Header().Set("X-Semantic-Cache", "HIT")
            w.Header().Set("X-Route-Decision", fmt.Sprintf("%s:%s", decision.Backend, decision.Reason))
            w.Header().Set("X-Token-Budget", fmt.Sprintf("%d", budget.TotalBudget))
            // #847: semantic cache hit consumes no engine work — settle the
            // fair lease with zero output charge.
            settleFairOutput(ctx, true)
            _, _ = w.Write(cached)
            return
        }
    }

    // Retry wrapper
    chatFn := func(ctx context.Context, r *adapter.ChatRequest) (*adapter.ChatResponse, error) {
        return provider.Chat(ctx, r)
    }
    // #208: local generation is non-idempotent and expensive — retrying a
    // header-timeout re-sends the entire prompt and re-triggers the full
    // prefill+decode, guaranteeing the same timeout while doubling engine
    // load. Local calls fail fast instead: ErrLocalSlotFull diverts to the
    // A4 cloud fallback below, and genuine upstream faults surface to the
    // client immediately. Cloud keeps the retry wrapper (headers arrive
    // before the first token; a cloud header timeout IS a transient fault).
    // #868: master-delegated cluster chat is non-idempotent generation with a
    // single upstream attempt — no RetryChat replay and no master-pool
    // failover may re-send the prompt.
    masterDelegated := decision.Backend == router.ClusterBackend && s.cfg.Config.Cluster.MasterChatDelegation()
    if decision.Backend != router.LocalBackend && !masterDelegated && len(structuredSchema) == 0 {
        chatFn = middleware.RetryChat(s.cfg.Config.Routing.Retry, chatFn)
    }
    if len(structuredSchema) > 0 {
        ctx = withStructuredAttemptBudget(ctx)
        chatFn = func(ctx context.Context, request *adapter.ChatRequest) (*adapter.ChatResponse, error) {
            return executeStructuredChat(ctx, request, provider.Chat, structuredSchema[0])
        }
    }

    // R2: coalesce the upstream fetch per cache key so N concurrent same-key
    // misses don't stampede upstream (N× cost/limit). The leader runs chatFn
    // and publishes the response to the cache; concurrent waiters block until
    // the leader returns, then re-check the cache below. On leader failure
    // (err != nil) the cache stays unpopulated, so waiters fall through to
    // the error/A4-fallback path independently — the stampede target is the
    // SUCCESS path, which is now coalesced. Streaming is NOT coalesced (each
    // stream is unique); non-stream only.
    led := false
    _, canFailOver := provider.(*roleFailoverProvider)
    if s.fetchCoalescer != nil && cacheKey != "" && !(taskCacheScope != "" && canFailOver) {
        led = s.fetchCoalescer.Do(cacheKey, func() {
            r, e := chatFn(ctx, req)
            if e != nil {
                return
            }
            // The leader returns through the cache re-check below, bypassing
            // the ordinary terminal recorder. Its upstream generation is the
            // only independent evidence; cache-served waiters record nothing.
            s.recordCanaryTerminal(decision, req, true, nil, "")
            // #510: an empty-content response is never published to either
            // cache — the leader still serves it to its own caller, but the
            // coalesced waiters re-check the cache, miss, and fetch fresh.
            if !cacheWorthyChatResponse(r) {
                slog.Info("skipping cache store: empty-content response", "model", req.Model)
                return
            }
            if s.cache != nil && cacheKey != "" {
                if respData, marshalErr := json.Marshal(r); marshalErr == nil {
                    s.cache.Set(cacheKey, respData)
                }
            }
            // #400: the leader ALSO publishes to the semantic cache here —
            // the coalesced-hit serve path below returns before the final
            // Cache store section, so without this the semantic cache never
            // fills while the exact cache + coalescer are active (the default
            // config). embeddingFor dedupes the second embed of the same
            // prompt (the Search above already cached it).
            if s.semanticCache != nil && semanticKey.Payload != "" {
                if respData, marshalErr := json.Marshal(r); marshalErr == nil {
                    s.semanticCache.Store(semanticKey.Payload, semanticKey.SystemHash, semanticModel, respData)
                }
            }
        })
        // Leader published (or failed): re-check cache. HIT means the leader
        // (or this caller, if it WAS the leader) populated it — serve it.
        if cached, ok := s.cache.Get(cacheKey); ok {
            // #737: a caller that LED the coalesced fetch generated the
            // response upstream and is only re-reading its own publish —
            // labeling it HIT over-counted cache hits by one per cold key
            // (and made the first post-bypass request look like a
            // bypass-contract violation). Leaders are labeled MISS; genuine
            // waiters keep HIT.
            slog.Debug("cache hit after coalesced fetch", "model", req.Model)
            // #log-model: stamp route info on the coalesced-hit path too.
            s.stampRouteInfo(ctx, req, decision, provider.Name())
            // #log-tokens: stamp usage counts on the coalesced hit as well.
            stampCachedUsage(ctx, cached)
            // Plan §5.2: the R2 leader ALSO lands here (it published the
            // response inside Do, then re-checks the cache) — so without this
            // stamp EVERY coalesced non-stream request recorded TTFT=0. The
            // live P2 smoke caught it. Histogram stays generation-only.
            if logEntry := middleware.GetRequestLog(ctx); logEntry != nil {
                stampTimingMetrics(logEntry, nil, logEntry.OutputTokens,
                    float64(time.Since(start))/float64(time.Millisecond))
            }
            settledModel := req.Model
            if taskCacheScope != "" {
                settledModel = cacheModel
            }
            s.meterCachedServed(ctx, cached, taskSettlementProvider(ctx, string(decision.Backend), cacheProvider), settledModel)
            w.Header().Set("Content-Type", "application/json")
            // #737: coalescer LEADER = fresh upstream generation, label MISS
            // (was HIT — over-counted cache hits per cold key); waiter = HIT.
            if led {
                w.Header().Set("X-Cache", "MISS")
            } else {
                w.Header().Set("X-Cache", "HIT")
            }
            w.Header().Set("X-Route-Decision", fmt.Sprintf("%s:%s", decision.Backend, decision.Reason))
            w.Header().Set("X-Token-Budget", fmt.Sprintf("%d", budget.TotalBudget))
            // #847: coalesced cache hit consumes no engine work — settle the
            // fair lease with zero output charge.
            settleFairOutput(ctx, true)
            _, _ = w.Write(cached)
            return
        }
        // Still miss → leader failed. Run the fetch directly for THIS caller
        // so the error/A4-fallback path runs (observability, breaker, cloud
        // fallback). Concurrent failed waiters each run their own fetch here
        // — acceptable: failure is the rare path, not the stampede target.
    }

    resp, err := chatFn(ctx, req)
    if err != nil {
        // #577: caller-side timeout/cancel is not a backend fault. The client
        // ctx dying (deadline or disconnect) cancels the in-flight upstream
        // call; recording it as a RecordFailure lets N caller timeouts trip
        // the breaker on a healthy local backend and 503 every other seat
        // behind it (pipeline round 36). Mirror of the stream-establish #363
        // guard: no Record*, no cloud overflow (work nobody is waiting on),
        // and release the probe slot if this request was the half-open probe.
        if ctx.Err() != nil {
            slog.Info("chat aborted by client cancel/deadline, skipping breaker failure record and overflow",
                "provider", provider.Name(), "model", req.Model, "error", err, "ctx_err", ctx.Err())
            s.recordCanaryTerminal(decision, req, false, ctx.Err(), "incomplete")
            if decision.Backend == router.LocalBackend {
                s.router.ReleaseProbe(string(chatBreaker(req, decision)))
            }
            s.emitHarnessPost(ctx, provider.Name(), req.Model, budget.InputTokens, 0, true, "client_canceled")
            return
        }
        // RR4: ErrLocalSlotFull from the adapter is an expected diversion
        // (local hard cap reached), NOT a backend failure. Skip the breaker
        // failure record + ERROR log that the generic failure path applies,
        // and fall through to the A4 cloud fallback below. Recording it as a
        // failure would trip the local breaker and cascade; logging ERROR
        // would poison observability with a normal load-shed event.
        slotFull := errors.Is(err, adapter.ErrLocalSlotFull) && decision.Backend == router.LocalBackend
        failErr := err
        if !slotFull {
            slog.Error("chat failed", "provider", provider.Name(), "error", err)
            observability.RecordRequest(string(decision.Backend), req.Model, "error")
            s.recordOutcome(chatBreaker(req, decision), decision.NodeID, false)
        } else {
            slog.Info("RR4 local slot full", "local_pin", req.LocalPin,
                "model", req.Model, "reason", "max_concurrent reached")
            // #568: diverted probe neither succeeds nor fails — release the slot.
            s.router.ReleaseProbe(string(chatBreaker(req, decision)))
        }

        // A4 fix / #301: runtime backend switch fallback — if local fails, try
        // cloud with the same API shape. Policy comes from
        // routing.fallback.overflow: enabled=false is fail-closed (local error
        // surfaces, no cloud call); cost_ceiling caps the daily overflow spend
        // with an explicit error instead of a silent fallback to the broken
        // local backend; every overflow lands in fg_gateway_events.
        if decision.Backend == router.LocalBackend && req.LocalPin == "" && len(structuredSchema) == 0 {
            if !slotFull {
                s.recordCanaryTerminal(decision, req, true, err, "")
            }
            ov := s.overflowConfig(ctx)
            now := time.Now()
            if !ov.Enabled {
                slog.Warn("cloud overflow disabled (fail-closed), surfacing local error",
                    "backend", decision.Backend, "model", req.Model, "error", err)
            } else if s.overflow.ceilingBlocked(now, ov.CostCeiling) {
                slog.Error("cloud overflow refused: daily cost ceiling reached",
                    "ceiling_usd", ov.CostCeiling, "model", req.Model,
                    "local_error", err)
                s.recordCloudOverflowEvent("ceiling_reached", string(decision.Backend), "", req.Model, 0)
                s.stampRouteInfo(ctx, req, decision, provider.Name())
                http.Error(w, `{"error":{"message":"cloud overflow daily cost ceiling reached (routing.fallback.overflow.cost_ceiling) and the local backend also failed","type":"server_error"}}`, http.StatusServiceUnavailable)
                s.emitHarnessPost(ctx, provider.Name(), req.Model, budget.InputTokens, 0, false, "upstream_error")
                return
            } else {
                // #389: multimodal + no cloud VLM configured → same fail-closed
                // policy as the disabled-overflow path; an allowed divert must
                // retarget req.Model to the cloud VLM id, not the text default.
                mmDivert, mmOK := s.multimodalDivertDecision(req)
                if !mmOK {
                    slog.Warn("multimodal request cannot overflow to text-only cloud default (no cloud VLM configured), surfacing local error",
                        "backend", decision.Backend, "model", req.Model, "error", err,
                        "hint", "configure routing.multimodal.cloud_backend + cloud_model")
                } else if !router.PrivacyCloudAllowed(ctx, config.GetSnapshot()) {
                    // #906: re-check the #800 privacy allowed set before the
                    // A4 local-failure fallback dispatches to cloud — the
                    // initial decision was local, so enforcePrivacy never ran
                    // on a cloud candidate and a local_only / tainted pin
                    // would otherwise leak the request to public cloud.
                    slog.Warn("privacy pin excludes cloud, refusing A4 overflow (fail-closed)",
                        "backend", decision.Backend, "model", req.Model, "local_error", err)
                    s.recordCloudOverflowEvent("privacy_blocked", string(decision.Backend), "", req.Model, 0)
                    s.stampRouteInfo(ctx, req, decision, provider.Name())
                    w.Header().Set("Content-Type", "application/json")
                    w.Header().Set("Retry-After", "5")
                    w.WriteHeader(http.StatusTooManyRequests)
                    fmt.Fprintf(w, `{"error":{"message":"privacy constraints exclude cloud backends and the local backend failed, retry shortly","type":"rate_limit_error"}}`)
                    s.emitHarnessPost(ctx, provider.Name(), req.Model, budget.InputTokens, 0, false, "privacy_rejected")
                    return
                } else if !router.ModelAllowedByCloudList(req.Model, s.cfg.Config.Routing.CloudModels) {
                    // #2144: the initial route decision pinned this model local
                    // via the routing.cloud_models allowlist
                    // (cloud_models_allowlist_miss). The A4 overflow must honor
                    // the same predicate — a transient local failure must not
                    // silently divert a pinned-local model to cloud (observed:
                    // eval traffic served by the cloud default with no usage
                    // frames, poisoning downstream token accounting). Fail
                    // closed like the disabled-overflow path.
                    slog.Warn("cloud_models allowlist excludes model, refusing A4 overflow (fail-closed)",
                        "backend", decision.Backend, "model", req.Model, "local_error", err)
                    s.recordCloudOverflowEvent("allowlist_blocked", string(decision.Backend), "", req.Model, 0)
                    s.stampRouteInfo(ctx, req, decision, provider.Name())
                    w.Header().Set("Content-Type", "application/json")
                    w.Header().Set("Retry-After", "5")
                    w.WriteHeader(http.StatusServiceUnavailable)
                    fmt.Fprintf(w, `{"error":{"message":"model is pinned to the local backend (routing.cloud_models) and the local backend failed; cloud overflow refused","type":"server_error"}}`)
                    s.emitHarnessPost(ctx, provider.Name(), req.Model, budget.InputTokens, 0, false, "allowlist_rejected")
                    return
                } else {
                    fallbackProvider := s.resolveCloudProvider(mmDivert, req, nil)
                    if fallbackProvider != nil {
                        slog.Info("A4 fallback: switching to cloud after local/cluster failure",
                            "original_backend", string(decision.Backend),
                            "fallback_provider", fallbackProvider.Name(),
                        )
                        fallbackResp, fallbackErr := fallbackProvider.Chat(ctx, req)
                        if fallbackErr == nil {
                            duration := time.Since(start)
                            observability.RecordRequest("cloud", req.Model, "success")
                            observability.RecordDuration("cloud", req.Model, duration.Seconds())
                            observability.RecordTokens("input", "cloud", budget.InputTokens)
                            observability.RecordGenAITokens(observability.GenAISystemForBackend("cloud"), req.Model, "input", budget.InputTokens)
                            if fallbackResp.Usage.CompletionTokens > 0 {
                                observability.RecordTokens("output", "cloud", fallbackResp.Usage.CompletionTokens)
                                observability.RecordGenAITokens(observability.GenAISystemForBackend("cloud"), req.Model, "output", fallbackResp.Usage.CompletionTokens)
                            }
                            s.router.RecordSuccess("cloud")

                            // #301: account + audit the overflow. Cost uses base
                            // pricing (markup is a billing concern, not a policy
                            // one), charged after the response succeeded so the
                            // crossing request completes — the ceiling stops the
                            // NEXT overflow, never an in-flight response.
                            overflowReason := "local_failure"
                            if slotFull {
                                overflowReason = "local_slot_full"
                            } else if decision.Backend == router.ClusterBackend {
                                overflowReason = "cluster_failure"
                            }
                            costDelta := cost.CalculateCost(req.Model, budget.InputTokens, fallbackResp.Usage.CompletionTokens)
                            s.overflow.chargeOverflow(now, costDelta)
                            s.overflow.armCooldown(now, ov.Cooldown)
                            s.recordCloudOverflowEvent(overflowReason, string(decision.Backend), fallbackProvider.Name(), req.Model, costDelta)

                            if logEntry := middleware.GetRequestLog(ctx); logEntry != nil {
                                logEntry.Model = req.Model
                                logEntry.ChannelName = fallbackProvider.Name()
                                logEntry.ChannelType = "cloud"
                                logEntry.InputTokens = budget.InputTokens
                                logEntry.OutputTokens = fallbackResp.Usage.CompletionTokens
                                logEntry.TotalTokens = budget.InputTokens + fallbackResp.Usage.CompletionTokens
                                logEntry.CachedTokens = fallbackResp.Usage.CachedTokenCount()
                                // Plan §5.2: the fallback generation is the one the
                                // client experienced — stamp its TTFT (full wait).
                                stampTimingMetrics(logEntry, nil, fallbackResp.Usage.CompletionTokens,
                                    float64(duration)/float64(time.Millisecond))
                            }
                            observability.RecordLatencyMetrics("cloud", req.Model, duration.Seconds(), 0)
                            if s.latencyTracker != nil {
                                s.latencyTracker.Record(fallbackProvider.Name(), duration)
                            }
                            s.meterChatResponse(ctx, taskSettlementProvider(ctx, "cloud", fallbackProvider.Name()), req.Model, budget.InputTokens, fallbackResp)
                            if s.cache != nil && cacheKey != "" && taskCacheScope == "" && cacheWorthyChatResponse(fallbackResp) {
                                if respData, marshalErr := json.Marshal(fallbackResp); marshalErr == nil {
                                    s.cache.Set(cacheKey, respData)
                                }
                            }
                            w.Header().Set("Content-Type", "application/json")
                            w.Header().Set("X-Route-Decision", fmt.Sprintf("cloud:fallback_from_%s", decision.Backend))
                            // #301: machine-readable routed=cloud marker for
                            // callers and audit (issue requirement 1).
                            w.Header().Set("X-Fusion-Routed", "cloud")
                            w.Header().Set("X-Token-Budget", fmt.Sprintf("%d", budget.TotalBudget))
                            if s.cache != nil && !exactCacheBypassed(ctx) {
                                w.Header().Set("X-Cache", "MISS")
                            }
                            // #847: the fallback generation is cloud work — its
                            // output tokens must not be charged to the original
                            // local fair lease. Settle the local lease here with
                            // no output charge; cloud usage is accounted in the
                            // cloud metrics above.
                            settleFairOutput(ctx, true)
                            _ = json.NewEncoder(w).Encode(fallbackResp)
                            return
                        }
                        slog.Error("A4 fallback: cloud also failed", "error", fallbackErr)
                        failErr = fallbackErr
                    }
                }
            }
        }

        // #log-model: stamp route info on the failure path too — a 502 log
        // must still show which model/backend was attempted (was blank "-").
        s.stampRouteInfo(ctx, req, decision, provider.Name())
        var structuredErr *StructuredOutputError
        if errors.As(err, &structuredErr) {
            w.Header().Set("Content-Type", "application/json")
            w.WriteHeader(http.StatusUnprocessableEntity)
            _ = json.NewEncoder(w).Encode(map[string]any{
                "error": "schema_validation_failed",
                "type": "structured_output_invalid",
                "code": "schema_validation_failed",
                "raw": structuredErr.Raw,
            })
            return
        }
        if errors.Is(err, errRoleCandidatesExhausted) {
            writeRoleResolutionError(w, err)
            return
        }
        abort := ctx.Err() != nil
        errorClass := "upstream_error"
        if abort {
            errorClass = "client_canceled"
        }
        s.emitHarnessPost(ctx, provider.Name(), req.Model, budget.InputTokens, 0, abort, errorClass)
        if slotFull && req.LocalPin != "" {
            writeTypedGatewayError(w, http.StatusServiceUnavailable, "local_slot_full", "pinned local backend is busy")
            return
        }
        writeChatFailedError(ctx, w, "Chat failed", failErr)
        return
    }

    duration := time.Since(start)
    observability.RecordRequest(string(decision.Backend), req.Model, "success")
    observability.RecordDuration(string(decision.Backend), req.Model, duration.Seconds())
    observability.RecordTokens("input", string(decision.Backend), budget.InputTokens)
    if resp.Usage.CompletionTokens > 0 {
        observability.RecordTokens("output", string(decision.Backend), resp.Usage.CompletionTokens)
        observability.RecordGenAITokens(observability.GenAISystemForBackend(string(decision.Backend)), req.Model, "output", resp.Usage.CompletionTokens)
    }
    observability.RecordGenAITokens(observability.GenAISystemForBackend(string(decision.Backend)), req.Model, "input", budget.InputTokens)
    s.recordOutcome(chatBreaker(req, decision), decision.NodeID, true)
    s.recordCanaryTerminal(decision, req, true, nil, "")
    s.recordRoleLatency(config.ResolvedModel{Backend: provider.Name(), Bare: req.Model}, float64(duration)/float64(time.Millisecond))

    // Update request log with model/channel/token details
    if logEntry := middleware.GetRequestLog(ctx); logEntry != nil {
        logEntry.Model = req.Model
        logEntry.ChannelName = cmp.Or(req.LocalPin, provider.Name())
        logEntry.ChannelType = string(decision.Backend)
        logEntry.InputTokens = budget.InputTokens
        logEntry.OutputTokens = resp.Usage.CompletionTokens
        logEntry.TotalTokens = budget.InputTokens + resp.Usage.CompletionTokens
        logEntry.CachedTokens = resp.Usage.CachedTokenCount()
        // Plan §5.2 non-stream: the whole wait IS the first token; TPOT has no
        // meaning without a chunk stream, so only TTFT lands.
        stampTimingMetrics(logEntry, nil, resp.Usage.CompletionTokens, float64(duration)/float64(time.Millisecond))
    }
    // #805 stage 2: feed the warm-prefix table from the response cache hits.
    s.recordWarmPrefix(ctx, req.Model, resp.Usage.CachedTokenCount())
    observability.RecordLatencyMetrics(string(decision.Backend), req.Model, duration.Seconds(), 0)

    // Latency tracking
    if s.latencyTracker != nil {
        s.latencyTracker.Record(provider.Name(), duration)
    }

    // Cost tracking (#159: record + charge quota in one sink)
    observeFairOutput(ctx, resp.Usage.CompletionTokens)
    settleFairOutput(ctx, true)
    effectiveProvider := provider.Name()
    settledModel := req.Model
    if taskCacheScope != "" && effectiveProvider == cacheProvider {
        settledModel = cacheModel
    }
    s.meterChatResponse(ctx, taskSettlementProvider(ctx, string(decision.Backend), effectiveProvider), settledModel, budget.InputTokens, resp)

    // Cache store. #400: the successful response also lands in the semantic
    // cache keyed by prompt embedding (miss path already embedded the prompt;
    // the cache's embed cache dedupes the second lookup). #510: empty-content
    // responses are never stored in either cache.
    if (taskCacheScope == "" || effectiveProvider == cacheProvider) && cacheWorthyChatResponse(resp) {
        respData, marshalErr := json.Marshal(resp)
        if s.cache != nil && cacheKey != "" && marshalErr == nil {
            s.cache.Set(cacheKey, respData)
        }
        if s.semanticCache != nil && semanticKey.Payload != "" && marshalErr == nil {
            s.semanticCache.Store(semanticKey.Payload, semanticKey.SystemHash, semanticModel, respData)
        }
    }

    w.Header().Set("Content-Type", "application/json")
    w.Header().Set("X-Route-Decision", fmt.Sprintf("%s:%s", decision.Backend, decision.Reason))
    w.Header().Set("X-Token-Budget", fmt.Sprintf("%d", budget.TotalBudget))
    if s.cache != nil && !exactCacheBypassed(ctx) {
        w.Header().Set("X-Cache", "MISS")
    }
    _ = json.NewEncoder(w).Encode(resp)
}

func (s *Server) handleCompletions(w http.ResponseWriter, r *http.Request) {
    if r.Method != http.MethodPost {
        http.Error(w, `{"error":{"message":"Method not allowed","type":"invalid_request"}}`, http.StatusMethodNotAllowed)
        return
    }

    // Legacy /v1/completions: convert to chat format and re-use chat handler
    var legacyReq struct {
        Model       string   `json:"model"`
        Prompt      string   `json:"prompt"`
        Temperature *float64 `json:"temperature,omitempty"`
        MaxTokens   *int     `json:"max_tokens,omitempty"`
        Stream      bool     `json:"stream"`
        Stop        []string `json:"stop,omitempty"`
        TopP        *float64 `json:"top_p,omitempty"`
    }
    if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxLegacyBodySize)).Decode(&legacyReq); err != nil {
        http.Error(w, `{"error":{"message":"Invalid JSON","type":"invalid_request"}}`, http.StatusBadRequest)
        return
    }
    // #528: same ceiling as the chat path — the legacy shape funnels into it.
    s.clampMaxTokens(legacyReq.MaxTokens, "/v1/completions")

    slog.Info("legacy completions request, converting to chat format", "model", legacyReq.Model)

    // Convert prompt to single user message
    chatReq := adapter.ChatRequest{
        Model: legacyReq.Model,
        Messages: []adapter.ChatMessage{
            {Role: "user", Content: legacyReq.Prompt},
        },
        Temperature: legacyReq.Temperature,
        MaxTokens:   legacyReq.MaxTokens,
        Stream:      legacyReq.Stream,
        Stop:        legacyReq.Stop,
        TopP:        legacyReq.TopP,
    }

    // §13.2/§13.4: alias/qualified-id resolution (mirror /v1/chat/completions).
    modelSnapshot := s.snapshot()
    modelIdent := resolveModelAt(modelSnapshot, chatReq.Model)
    if modelIdent.Bare != chatReq.Model {
        chatReq.Model = modelIdent.Bare
        stampModelIdentity(r, modelIdent)
    }

    // #330: language-aware routing (mirror /v1/chat/completions).
    chatReq.Model = s.rewriteForLanguage(r, chatReq.Model)

    // Re-encode and forward to chat completions handler via internal call
    ctx := adapter.WithFusionHeaders(r.Context(), r)

    if !s.prepareLocalPin(w, r, &chatReq, modelIdent.Backend, modelSnapshot.Config.Backends[modelIdent.Backend]) {
        return
    }
    if chatReq.LocalPin != "" {
        ctx = withExactCacheBypass(ctx)
    }

    if !middleware.CheckModelAllowlist(r, chatReq.Model) {
        slog.Warn("model not allowed for this key", "model", chatReq.Model)
        http.Error(w, `{"error":{"message":"Model not allowed for this API key","type":"auth_error"}}`, http.StatusForbidden)
        return
    }

    textContent := legacyReq.Prompt

    // N4: PII scanning on the legacy /v1/completions path (previously
    // bypassed — only /v1/chat/completions scanned). Deny gate identical.
    if s.scanPIIOrDeny(w, textContent, chatReq.Model, "/v1/completions") {
        return
    }

    inputTokens, err := s.tokEngine.CountTokens(ctx, textContent)
    if err != nil {
        slog.Error("token counting failed", "error", err)
        inputTokens = len(textContent) / 4
    }

    budget := s.tokEngine.EstimateBudget(inputTokens, chatReq.MaxTokens, chatReq.Model, chatReq.Tools != nil, chatReq.Stream)
    ctx = tokenizer.WithTokenBudget(ctx, budget)
    ctx = harnessWithStart(ctx, time.Now())
    if !s.preLLMHarness(ctx, w, r, &chatReq, budget) {
        return
    }

    // RC3: reject oversized requests before the cloud call instead of letting the
    // cloud model 400 (ContextWindowExceededError) and masking it as a 502.
    if s.enforceModelContextLimit(w, r, chatReq.Model, budget) {
        return
    }

    routeReq := &router.RouteRequest{
        Model:        chatReq.Model,
        Text:         textContent,
        Stream:       chatReq.Stream,
        Role:         canaryRoleHeader(r.Header.Get("X-Agent-Role")),
        HarnessState: harnessStateFromReq(r),
        TierHint:     tierHintFromReq(r),
        Workload:     workloadFromReq(r),
    }
    routeReq.EscalationFailures, routeReq.LastErrorCode, routeReq.LastErrorClass = escalationFromReq(r)
    routeReq.DeadlineMS = deadlineFromReq(r)
    routeReq.RequestClass = requestClassFromReq(r)
    routeReq.PrefixHash = prefixHashForText(routeReq.Text)
    decision := s.router.Decide(ctx, routeReq)
    stampRouteReason(ctx, decision)
    s.emitEscalationEvent(ctx, decision)

    // §13.2: qualified model pin (mirror /v1/chat/completions).
    decision = s.applyChatModelLock(ctx, modelIdent, decision, chatReq.LocalPin)
    stampRouteReceipt(ctx, w, decision)

    // #199/#20: laya-guard 403 short-circuit (mirror /v1/chat/completions +
    // /v1/messages). /v1/completions previously skipped decision.Rejected.
    if decision.Rejected {
        slog.Info("completions request blocked by route rejection", "model", chatReq.Model, "reason", decision.Reason, "detail", decision.RejectDetail)
        writeRouteRejection(w, decision)
        return
    }

    observability.RecordRouteDecision(string(decision.Backend), decision.Reason)

    if !s.checkBackendAccess(w, r, string(decision.Backend)) {
        return
    }

    slog.Info("route decision (completions)",
        "model", chatReq.Model,
        "backend", string(decision.Backend),
        "reason", decision.Reason,
        "input_tokens", budget.InputTokens,
        "gen_ai.request.model", chatReq.Model,
        "gen_ai.system", observability.GenAISystemForBackend(string(decision.Backend)),
    )

    var provider adapter.Provider
    switch decision.Backend {
    case router.LocalBackend:
        p, ok := s.localChatProvider(chatReq.LocalPin, modelSnapshot.Config.Backends[modelIdent.Backend])
        if !ok {
            warnLocalBackendUnavailable(r, chatReq.Model)
            http.Error(w, localBackendUnavailableBody(), http.StatusServiceUnavailable)
            return
        }
        provider = p
        if decision.Adapter != "" {
            chatReq.Adapters = decision.Adapter
        }
        if decision.CanaryGroup != "" {
            ctx = canaryDecisionContext(ctx, decision)
        } else if decision.Adapter != "" {
            if variant, ok := strings.CutPrefix(decision.Reason, "canary_"); ok {
                ctx = adapter.WithCanarySelection(ctx, decision.Adapter, variant)
            }
        }
    default:
        provider = s.resolveCloudProvider(decision, &chatReq, w)
        if provider == nil {
            return
        }
    }

    start := time.Now()

    tenant := "anonymous"
    if kc := middleware.GetAuthKeyConfig(r.Context()); kc != nil && kc.Name != "" {
        tenant = kc.Name
    }
    // #847: legacy /v1/completions must pass the same fair local dispatch gate
    // as /v1/chat/completions — otherwise admitted work bypasses weighted
    // accounting and queue caps entirely on this surface.
    if decision.Backend == router.LocalBackend {
        lease, err := s.acquireFairDispatch(ctx, fairPromptTokens(ctx))
        if err != nil {
            slog.Warn("fair local dispatch rejected legacy completion", "reason", err.Error(), "model", chatReq.Model)
            writeQueue429(w, err)
            return
        }
        if lease != nil {
            defer lease.Release()
            ctx = withFairDispatch(ctx, lease)
        }
    }
    // GW-006: legacy /v1/completions must register the in-flight task like
    // /v1/chat/completions so the cancel endpoint reaches this forward's ctx
    // (slot release stays with the existing defers — no double-release).
    if taskID := taskIDFromContext(ctx); taskID != "" {
        taskCtx, cancel := context.WithCancel(ctx)
        taskOwner := ""
        if kc := middleware.GetAuthKeyConfig(ctx); kc != nil {
            taskOwner = kc.Name
        }
        s.taskRegistry.Register(taskID, taskOwner, cancel)
        defer s.taskRegistry.Release(taskID)
        ctx = taskCtx
    }
    if chatReq.Stream {
        // GW-006: parity with /v1/chat/completions stream dispatch — the
        // global concurrent-stream cap (R10) and the per-request duration
        // ceiling (R9) previously did not apply on the legacy surface.
        ok, releaseSlot := s.acquireStreamSlot()
        if !ok {
            w.Header().Set("Content-Type", "application/json")
            w.Header().Set("Retry-After", "2")
            w.WriteHeader(http.StatusTooManyRequests)
            fmt.Fprintf(w, `{"error":{"message":"concurrent stream limit reached, retry shortly","type":"rate_limit_error"}}`)
            return
        }
        defer releaseSlot()
        streamCtx, cancelDeadline := s.streamDeadline(ctx)
        defer cancelDeadline()
        s.handleStreamChat(streamCtx, w, provider, &chatReq, decision, budget, start)
    } else {
        // #423: propagate the no-store opt-out to the non-stream handler.
        if optsOutOfSemanticCache(r) {
            ctx = withSemanticCacheOptOut(ctx)
        }
        // #734: propagate the bench bypass contract to the exact cache.
        if requestsExactCacheBypass(r) {
            ctx = withExactCacheBypass(ctx)
        }
        s.handleNonStreamChat(ctx, w, provider, &chatReq, decision, budget, start, tenant)
    }
}

// writeChatFailedError writes the OpenAI-path chat failure response with the
// upstream error detail surfaced (issue #91). Previously a generic "Chat
// failed" / "Stream chat failed" hid the upstream cause — e.g. a cloud 400
// "Invalid model name" left the client unable to self-diagnose a wrong model
// name. The /v1/messages path already surfaces upstream detail via
// writeMessagesError (#40); this mirrors that for /v1/chat/completions. The
// message is JSON-escaped via json.Marshal and capped so a large upstream
// body does not flood the client response. No API key material appears in
// upstream error strings (verified), so surfacing is safe.
// stampCachedUsage parses the cached response body and stamps its token
// counts onto the request-log entry (#log-tokens follow-up): a cache-hit log
// previously showed 0/0/0 even though the served response carries real usage.
// Best-effort — a malformed cache body just leaves zeros.
func stampCachedUsage(ctx context.Context, cached []byte) {
    logEntry := middleware.GetRequestLog(ctx)
    if logEntry == nil {
        return
    }
    var resp adapter.ChatResponse
    if err := json.Unmarshal(cached, &resp); err != nil {
        return
    }
    logEntry.InputTokens = resp.Usage.PromptTokens
    logEntry.OutputTokens = resp.Usage.CompletionTokens
    logEntry.TotalTokens = resp.Usage.TotalTokens
    logEntry.CachedTokens = resp.Usage.CachedTokenCount()
}

// meterCachedServed charges a non-stream response served from a cache path
// (#639): the fetch tail's recordAndCharge is unreachable on the three
// early-return cache-serve paths (exact hit, semantic hit, coalesced
// re-check), and the coalescer is always wired — so with the default cache
// config EVERY non-stream request recorded zero usage in the cost tracker.
// Usage comes from the cached body (the same counts stampCachedUsage lands
// on the log entry). Serving a response is billable regardless of whether
// it was freshly generated, so the quota charge applies on hits too —
// matching the stream path, which never serves from cache.
func (s *Server) meterCachedServed(ctx context.Context, cached []byte, backend, model string) {
    if len(cached) == 0 {
        return
    }
    var resp adapter.ChatResponse
    if err := json.Unmarshal(cached, &resp); err != nil {
        return
    }
    s.meterChatResponse(ctx, backend, model, resp.Usage.PromptTokens, &resp)
}

func (s *Server) meterChatResponse(ctx context.Context, backend, model string, promptTokens int, resp *adapter.ChatResponse) {
    if taskContextFromCtx(ctx).versioned {
        promptTokens = resp.Usage.PromptTokens
        model = cmp.Or(resp.Model, model)
        if entry := middleware.GetRequestLog(ctx); entry != nil {
            entry.InputTokens = promptTokens
            entry.TotalTokens = promptTokens + resp.Usage.CompletionTokens
        }
    }
    s.recordLLMAndCharge(ctx, backend, model, promptTokens, resp.Usage.CompletionTokens)
}

// cacheWorthyChatResponse reports whether a successful response carries
// usable content worth persisting. #510: thinking-only cloud models that
// exhaust max_tokens before any visible output return an empty content
// field — caching that poisons both the exact cache (instant empty reply on
// repeat for the full TTL) and the semantic cache (poisons near-duplicate
// prompts). Empty responses still pass through to the client; they are just
// never stored. Tool-call-only responses (empty text + tool_calls) stay
// cacheable — the tool_calls are the payload.
func cacheWorthyChatResponse(resp *adapter.ChatResponse) bool {
    if resp == nil || len(resp.Choices) == 0 {
        return false
    }
    // #829: a non-stop finish reason means the payload is not a complete
    // generation — "length" (max_tokens truncation, the #510 poison shape's
    // sibling) or a vendor anomaly marker. Caching a truncated body pins
    // every identical retry to it for the full TTL. "tool_calls" is a
    // complete generation (the OpenAI convention for tool-call turns) and
    // stays cacheable; empty finish_reason (older providers that never set
    // it) keeps the legacy behavior.
    if fr := resp.Choices[0].FinishReason; fr != "" && fr != "stop" && fr != "tool_calls" {
        return false
    }
    switch msg := resp.Choices[0].Message.(type) {
    case map[string]interface{}:
        if tc, present := msg["tool_calls"]; present && tc != nil {
            return true
        }
        if content, ok := msg["content"].(string); ok {
            return content != ""
        }
    case map[string]string:
        if content, ok := msg["content"]; ok {
            return content != ""
        }
    }
    return true
}

// cacheModelCacheable (#829): the per-model chat-cache allowlist.
// cache.chat_models empty (default) = every model cacheable — byte-identical
// legacy. Non-empty: exact / "*" / trailing-"*" match (same convention as
// routing.cloud_models, router.ModelAllowedByCloudList). A non-cacheable
// model skips exact-cache lookup/store, the semantic cache, and the
// coalescer publish entirely — identical retries always fetch fresh, so a
// vendor that returns contract-violating payloads can never pin them.
func (s *Server) cacheModelCacheable(model string) bool {
    patterns := s.cfg.Config.Cache.ChatModels
    if len(patterns) == 0 {
        return true
    }
    return router.ModelAllowedByCloudList(model, patterns)
}

// stampRouteInfo records route context (model, channel, backend) on the
// request-log entry. Called from EVERY exit path of the chat handlers —
// success, cache hit, and failure — so the admin dashboard shows the model
// even when the request never reaches a provider (cache hit) or fails
// (502 "Chat failed"). Previously only the success paths stamped the entry,
// leaving cache-hit and error logs with a blank model (-).
func (s *Server) stampRouteInfo(ctx context.Context, req *adapter.ChatRequest, decision *router.RouteDecision, providerName string) {
    logEntry := middleware.GetRequestLog(ctx)
    if logEntry == nil {
        return
    }
    logEntry.Model = req.Model
    logEntry.ChannelName = cmp.Or(req.LocalPin, providerName)
    logEntry.ChannelType = string(decision.Backend)
}

// The ctx-stamped ErrorMessage is the only producer of fg_request_logs
// error_message — without it the insights error-storm detector (which
// filters error_message <> '') sees nothing and never fires.
func writeChatFailedError(ctx context.Context, w http.ResponseWriter, prefix string, err error) {
    detail := ""
    if err != nil {
        detail = err.Error()
        if len(detail) > 512 {
            detail = detail[:512]
        }
    }
    if logEntry := middleware.GetRequestLog(ctx); logEntry != nil && detail != "" {
        logEntry.ErrorMessage = detail
    }
    status := http.StatusBadGateway
    errType := "server_error"
    // RC3: an upstream context-window-exceeded error is a client fault (oversized
    // prompt), not a server fault. Surface it as 400 so the client shrinks the
    // prompt instead of the gateway masking it as a 502 (11x in the logs).
    if isContextLengthError(err) {
        status = http.StatusBadRequest
        errType = "context_length_exceeded"
    }
    body, _ := json.Marshal(struct {
        Error struct {
            Message string `json:"message"`
            Type    string `json:"type"`
        } `json:"error"`
    }{
        Error: struct {
            Message string `json:"message"`
            Type    string `json:"type"`
        }{
            Message: prefix + ": " + detail,
            Type:    errType,
        },
    })
    http.Error(w, string(body), status)
}

func extractTextContent(messages []adapter.ChatMessage) string {
    var sb string
    for _, msg := range messages {
        if str, ok := msg.Content.(string); ok {
            sb += str + " "
        }
    }
    return sb
}

// scanPIIOrDeny runs PII detection over the request text and, when the
// configured action is "deny", writes a 400 + returns true so the caller
// short-circuits. Returns false (no response written) when PII is clean or
// action is log/mask (forward proceeds). endpoint labels the route in the
// deny log so /v1/chat/completions, /v1/completions, and /v1/messages are
// distinguishable in observability.
//
// N4 (audit NICE): PII scanning was wired ONLY in handleChatCompletions —
// /v1/completions (legacy prompt) and /v1/messages (Anthropic, the path
// Claude Code uses) bypassed the scan entirely. A deny policy enforced on
// chat was silently skipped on the other two inference paths. This helper
// closes that gap by giving every inference handler the same gate.
func (s *Server) scanPIIOrDeny(w http.ResponseWriter, textContent, model, endpoint string) bool {
    // G4: the guardrail chain, when configured, replaces the legacy
    // single-point PII scan (same deny/400 contract, ordered links). Fields
    // are rebuilt under cfgMu on reload — read them under RLock so the
    // pointer swap is race-free.
    s.cfgMu.RLock()
    chain := s.guardrailChain
    pii := s.piiMiddleware
    s.cfgMu.RUnlock()
    if chain != nil && chain.Len() > 0 {
        deny, detected := chain.ScanText(textContent)
        if deny {
            slog.Warn("request denied by guardrail chain",
                "types", detected,
                "model", model,
                "endpoint", endpoint,
            )
            http.Error(w, fmt.Sprintf(`{"error":{"message":"Request contains PII (%s)","type":"pii_error"}}`, strings.Join(detected, ",")), http.StatusBadRequest)
            return true
        }
        return false
    }
    if pii == nil {
        return false
    }
    deny, detected := pii.ScanText(textContent)
    if deny {
        slog.Warn("request denied: PII detected",
            "types", detected,
            "model", model,
            "endpoint", endpoint,
        )
        http.Error(w, fmt.Sprintf(`{"error":{"message":"Request contains PII (%s)","type":"pii_error"}}`, strings.Join(detected, ",")), http.StatusBadRequest)
        return true
    }
    return false
}

// chatRequestHasImage reports whether any /v1/chat/completions message carries
// an OpenAI multimodal content block. The OpenAI shape is Content as a []any of
// typed blocks: {"type":"text","text":...}, {"type":"image_url","image_url":...},
// {"type":"input_audio",...}. A plain-string Content (text-only) returns false.
// This mirrors anthropicRequestHasImage for the /v1/messages path so the
// router's text-only signal is not left blind to a multimodal payload (#120).
func chatRequestHasImage(req *adapter.ChatRequest) bool {
    if req == nil {
        return false
    }
    for _, msg := range req.Messages {
        blocks, ok := msg.Content.([]any)
        if !ok {
            continue
        }
        for _, b := range blocks {
            obj, ok := b.(map[string]any)
            if !ok {
                continue
            }
            switch obj["type"] {
            case "image_url", "input_audio", "input_audio_delta":
                return true
            }
        }
    }
    return false
}

