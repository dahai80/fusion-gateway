package server

import (
    "context"
    "errors"
    "fmt"
    "log/slog"
    "net/http"
    "sort"
    "strings"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
)

var errDefaultModelUnavailable = errors.New("no recently healthy default model route")

func writeDefaultModelUnavailable(w http.ResponseWriter, r *http.Request, err error) {
    slog.Warn("default model resolution rejected", "path", r.URL.Path, "error", err)
    w.Header().Set("Content-Type", "application/json")
    w.WriteHeader(http.StatusServiceUnavailable)
    fmt.Fprint(w, `{"error":{"message":"No configured default-model route is recently healthy; retry after a route succeeds","type":"server_error","code":"default_model_unavailable"}}`)
}

func (s *Server) backfillDefaultModel(ctx context.Context, model *string) error {
    if strings.TrimSpace(*model) != "" {
        return nil
    }
    resolved, err := s.resolveDefaultModel(ctx)
    if err != nil {
        return err
    }
    if resolved != "" {
        slog.Info("backfilling empty model", "model", resolved)
        *model = resolved
    }
    return nil
}

func (s *Server) resolveHealthyDefaultAlias(configured string) (string, error) {
    snap := s.snapshot()
    providers := s.pool.SnapshotProviders()
    backends := make(map[string]config.BackendConfig, len(providers))
    for name := range providers {
        backends[name] = config.BackendConfig{}
    }
    for name, backend := range snap.Config.Backends {
        backends[name] = backend
    }
    // Default model selection must recognize aliases that name a backend which
    // is intentionally absent from the current pool, while preserving unknown
    // vendor namespaces as bare model IDs.
    for alias, target := range snap.Config.Models.Aliases {
        if resolved := config.ResolveModel(alias, backends, snap.Config.Models); resolved.Backend != "" {
            continue
        }
        if idx := strings.Index(target, "/"); idx > 0 && idx < len(target)-1 {
            backends[target[:idx]] = config.BackendConfig{}
        }
    }
    resolved := resolveDefaultTarget(configured, snap.Config.Models, backends)
    defaultBackend := resolved.Backend
    if defaultBackend == "" {
        if supply := snap.Config.Models.Supply[resolved.Bare]; len(supply) > 0 {
            defaultBackend = supply[0]
        }
    }
    if s.cloudStrategy == nil {
        return configured, nil
    }
    supply := snap.Config.Models.Supply[resolved.Bare]
    if len(supply) == 0 {
        supply = []string{defaultBackend}
    }
    aliases := make(map[string][]string, len(supply))
    for alias := range snap.Config.Models.Aliases {
        candidate := resolveDefaultTarget(alias, snap.Config.Models, backends)
        if candidate.Bare == resolved.Bare && candidate.Backend != "" {
            aliases[candidate.Backend] = append(aliases[candidate.Backend], alias)
        }
    }
    for backend := range aliases {
        sort.Strings(aliases[backend])
    }
    for _, backend := range supply {
        candidates := aliases[backend]
        if s.pool.IsLocalProvider(backend) {
            continue
        }
        if _, available := providers[backend]; !available {
            continue
        }
        if s.cloudStrategy.RecentRouteSuccess(backend, resolved.Bare, recentRouteSuccessWindow) {
            if backend == defaultBackend {
                return configured, nil
            }
            selected := backend + "/" + resolved.Bare
            if len(candidates) > 0 {
                selected = candidates[0]
            }
            slog.Info("healthy default model selected", "configured", configured, "selected", selected, "backend", backend, "model", resolved.Bare)
            return selected, nil
        }
    }
    if defaultBackend != "" {
        if _, available := providers[defaultBackend]; available && !s.cloudStrategy.RecentRouteFailure(defaultBackend, resolved.Bare, recentRouteSuccessWindow) {
            return configured, nil
        }
    }
    anyFailed := false
    for _, backend := range supply {
        if s.pool.IsLocalProvider(backend) {
            continue
        }
        if _, available := providers[backend]; !available {
            continue
        }
        if !s.cloudStrategy.RecentRouteFailure(backend, resolved.Bare, recentRouteSuccessWindow) {
            slog.Debug("preserving default model without recent route evidence", "configured", configured)
            return configured, nil
        }
        anyFailed = true
    }
    if anyFailed {
        return "", fmt.Errorf("%w: %s", errDefaultModelUnavailable, fmt.Sprintf("default model %q and all configured aliases for %q failed recently", configured, resolved.Bare))
    }
    return configured, nil
}

func resolveDefaultTarget(raw string, models config.ModelsConfig, backends map[string]config.BackendConfig) config.ResolvedModel {
    return config.ResolveModel(raw, backends, models)
}
