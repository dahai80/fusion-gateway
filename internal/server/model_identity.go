package server

import (
    "context"
    "log/slog"
    "net/http"
    "strings"

    "github.com/fusion-gateway/fusion-gateway/internal/adapter"
    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/middleware"
    "github.com/fusion-gateway/fusion-gateway/internal/router"
)

// resolveModelIdentity expands models.aliases and "backend/model"
// qualified ids against the current config snapshot (plan §13.2/§13.4).
// Returns the resolution; callers rewrite their request model to Bare and
// stamp the original qualified/alias form into the request log for
// traceability. No-op (Bare == input, Backend == "") when the client sent
// a plain bare model with no alias entry.
func (s *Server) resolveModelIdentity(raw string) config.ResolvedModel {
    return resolveModelAt(s.snapshot(), raw)
}

func resolveModelAt(snap *config.ConfigSnapshot, raw string) config.ResolvedModel {
    res := config.ResolveModel(raw, snap.Config.Backends, snap.Config.Models)
    if len(res.AliasHops) > 0 {
        slog.Info("model alias resolved",
            "requested", res.Requested,
            "resolved", res.Bare,
            "hops", strings.Join(res.AliasHops, ","),
            "config_version", snap.Version,
        )
    }
    if res.Backend != "" {
        slog.Info("qualified model id resolved",
            "requested", res.Requested,
            "bare", res.Bare,
            "backend", res.Backend,
        )
    }
    return res
}

// stampModelIdentity records the client-facing model form on the request
// log entry: entry.Model keeps the bare id the engine/upstream saw (set by
// the existing handler paths), ModelMapped carries the original qualified
// or alias form when it differs (plan §13.2 — reports aggregate on the
// bare name and disambiguate on ModelMapped/ChannelName).
func stampModelIdentity(r *http.Request, res config.ResolvedModel) {
    if res.Requested == res.Bare {
        return
    }
    entry := middleware.GetRequestLog(r.Context())
    if entry == nil {
        return
    }
    entry.ModelMapped = res.Requested
}

// Bind only configured keys. An absent pool entry must not turn a local pin
// into a cloud pin or a default-engine request during a reload.
func (s *Server) prepareLocalPin(w http.ResponseWriter, r *http.Request, req *adapter.ChatRequest, name string, backend config.BackendConfig) bool {
    if name == "" || !adapter.IsLocalBackend(backend) {
        return true
    }
    if name != "fusion-mlx" && !s.checkBackendAccess(w, r, name) {
        return false
    }
    req.LocalPin = name
    if strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Cache")), "only-if-cached") {
        writeTypedGatewayError(w, http.StatusGatewayTimeout, "cache_miss", "a local backend pin requires a fresh upstream response")
        return false
    }
    // Set only on the admitted path: the 504 cache_miss rejection above must
    // not advertise BYPASS.
    w.Header().Set("X-Cache", "BYPASS")
    return true
}

func (s *Server) localChatProvider(pin string, backend config.BackendConfig) (adapter.Provider, bool) {
    if pin == "" {
        return s.pool.Get("fusion-mlx")
    }
    return s.pool.GetLocalChat(pin, backend)
}

func chatBreaker(req *adapter.ChatRequest, decision *router.RouteDecision) router.Backend {
    if req.LocalPin != "" && req.LocalPin != "fusion-mlx" {
        return router.Backend("local:" + req.LocalPin)
    }
    return decision.Backend
}

func (s *Server) admitLocalPin(w http.ResponseWriter, req *adapter.ChatRequest) bool {
    if req.LocalPin == "" || req.LocalPin == "fusion-mlx" {
        return true
    }
    if s.router.AdmitLocalPin(req.LocalPin, s.snapshot().Config.Routing.CircuitBreaker) {
        return true
    }
    writeTypedGatewayError(w, http.StatusServiceUnavailable, "local_pin_unavailable", "pinned local backend breaker open")
    return false
}

func (s *Server) applyChatModelLock(ctx context.Context, res config.ResolvedModel, decision *router.RouteDecision, pin string) *router.RouteDecision {
    if pin == "" {
        return s.applyQualifiedModelLock(ctx, res, decision)
    }
    if decision.Rejected {
        return decision
    }
    // Never undo a breaker, admission or policy diversion to satisfy a pin.
    if decision.Backend != router.LocalBackend || s.router.CircuitBreakerState(string(router.LocalBackend)) == router.StateOpen {
        slog.Warn("qualified local route unavailable", "backend", pin, "reason", decision.Reason)
        return &router.RouteDecision{
            Backend: router.LocalBackend, Reason: "qualified_local_unavailable",
            Rejected: true, RejectStatus: http.StatusServiceUnavailable,
            RejectDetail: `{"error":{"type":"server_error","message":"pinned local route unavailable"}}`,
        }
    }
    if pin != "fusion-mlx" {
        // A secondary engine cannot prove recovery of the default engine.
        s.router.ReleaseProbe(string(router.LocalBackend))
    }
    decision.Reason = "qualified_lock:" + decision.Reason
    return decision
}

// applyQualifiedModelLock pins the routing decision to the backend named
// in a qualified model id (plan §13.2). Deterministic: the engine's chain
// result is overridden (engine reason preserved in the log), EXCEPT the
// cloud_models allowlist still outranks the pin — a pinned cloud backend
// for an allowlist-pinned-local model keeps the engine's local decision
// (AC17: the guard is a safety rail, not a suggestion). A pinned backend
// missing from the pool is a hard 503-style rejection rather than a
// silent divert to another provider.
func (s *Server) applyQualifiedModelLock(ctx context.Context, res config.ResolvedModel, decision *router.RouteDecision) *router.RouteDecision {
    if decision == nil || res.Backend == "" {
        return decision
    }

    if s.pool.IsLocalProvider(res.Backend) {
        // Local pin: the handler's LocalBackend case resolves the local
        // provider, so delegate to the standard local decision shape.
        if decision.Backend == router.LocalBackend {
            // Engine already chose local; keep it but make the pin visible.
            decision.Reason = "qualified_lock:" + decision.Reason
            return decision
        }
        slog.Info("qualified model lock overrides engine decision to local",
            "qualified", res.Qualified(),
            "engine_backend", string(decision.Backend),
            "engine_reason", decision.Reason,
        )
        return &router.RouteDecision{
            Backend: router.LocalBackend,
            Reason:  "qualified_lock:" + decision.Reason,
        }
    }

    // Cloud pin. The cloud_models allowlist (P0.15) outranks the pin:
    // allowlist-pinned-local models stay local even when qualified to a
    // cloud backend (AC17).
    if !router.ModelAllowedByCloudList(res.Bare, s.cfg.Config.Routing.CloudModels) {
        slog.Warn("qualified model lock to cloud blocked by cloud_models allowlist, keeping engine decision",
            "qualified", res.Qualified(),
            "engine_backend", string(decision.Backend),
        )
        return decision
    }

    // #800: the privacy pin (X-Fusion-Privacy: local_only / a trusted
    // X-Fusion-Data-Taint) permanently excludes the public cloud — it
    // outranks the pin, same as the allowlist above. Keep the engine's
    // decision; the receipt already records the exclusion.
    if !router.PrivacyCloudAllowed(ctx, config.GetSnapshot()) {
        slog.Warn("qualified model lock to cloud blocked by privacy pin, keeping engine decision",
            "qualified", res.Qualified(),
            "engine_backend", string(decision.Backend),
        )
        return decision
    }

    // Pool membership check: a qualified id naming a backend that is not
    // built (unknown name, disabled) must fail loudly, not divert.
    if _, ok := s.pool.Get(res.Backend); !ok {
        slog.Error("qualified model lock targets unknown/disabled backend, rejecting",
            "qualified", res.Qualified(),
            "known_backends", len(s.pool.ListProviders()),
        )
        return &router.RouteDecision{
            Backend:  router.CloudBackend,
            Reason:   "qualified_lock_unknown_backend",
            Rejected: true,
            RejectDetail: `{"error":{"message":"qualified model references a backend that is not configured or enabled","type":"invalid_request"}}`,
        }
    }

    if decision.Backend == router.CloudBackend && decision.CloudTarget == res.Backend {
        decision.Reason = "qualified_lock:" + decision.Reason
        return decision
    }
    slog.Info("qualified model lock overrides engine decision to cloud backend",
        "qualified", res.Qualified(),
        "engine_backend", string(decision.Backend),
        "engine_reason", decision.Reason,
    )
    return &router.RouteDecision{
        Backend:     router.CloudBackend,
        Reason:      "qualified_lock:" + decision.Reason,
        CloudTarget: res.Backend,
    }
}

// rejectUnsupportedLocalPin fails closed (#1001) when a qualified model
// resolves to a native local backend other than the canonical fusion-mlx
// engine. Chat surfaces honor such pins (prepareLocalPin); the messages,
// embeddings and rerank surfaces do not yet, and silently dispatching them
// to the default engine was the bug — they reject explicitly instead.
func (s *Server) rejectUnsupportedLocalPin(w http.ResponseWriter, res config.ResolvedModel) bool {
    if res.Backend == "" || !s.pool.IsLocalProvider(res.Backend) {
        return true
    }
    if name, _ := s.pool.FusionMLXName(); res.Backend == name {
        return true
    }
    slog.Info("qualified local pin unsupported on this surface, rejecting", "qualified", res.Qualified(), "backend", res.Backend)
    writeTypedGatewayError(w, http.StatusBadRequest, "unsupported_local_pin", "qualified local pin is only honored on chat surfaces; use the bare model or the fusion-mlx backend")
    return false
}
