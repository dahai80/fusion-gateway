package server

import (
    "context"
    "errors"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/middleware"
    "github.com/fusion-gateway/fusion-gateway/internal/observability"
    "github.com/fusion-gateway/fusion-gateway/internal/router"
    "github.com/fusion-gateway/fusion-gateway/internal/tokenizer"
)

type fairDispatchContextKey struct{}

type fairDispatch interface {
    ObserveOutput(int)
    Close(bool)
}

func withFairDispatch(ctx context.Context, lease *router.FairLease) context.Context {
    if lease == nil {
        return ctx
    }
    return context.WithValue(ctx, fairDispatchContextKey{}, lease)
}

func observeFairOutput(ctx context.Context, tokens int) {
    if lease, ok := ctx.Value(fairDispatchContextKey{}).(fairDispatch); ok {
        lease.ObserveOutput(tokens)
    }
}

func settleFairOutput(ctx context.Context, complete bool) {
    if lease, ok := ctx.Value(fairDispatchContextKey{}).(fairDispatch); ok {
        lease.Close(complete)
    }
}

func streamUsageComplete(sawFinishReason bool, endReason string) bool {
    return sawFinishReason && (endReason == "done" || endReason == "ch_closed_no_done")
}

func (s *Server) acquireFairDispatch(ctx context.Context, promptTokens int) (*router.FairLease, error) {
    queue := s.router.LocalFairQueue()
    if queue == nil {
        return nil, nil
    }
    tenant := fairTenantIdentity(ctx)
    weight := fairTenantWeight(ctx, s.cfg.Config.Routing.FairQueue)
    lease, err := queue.Acquire(ctx, tenant, weight, promptTokens)
    if err != nil {
        recordFairDispatchRejection(err)
    }
    return lease, err
}

// recordFairDispatchRejection classifies a fair dispatch rejection into its
// bounded reason class and counts it (#847 observability).
func recordFairDispatchRejection(err error) {
    reason := "accounting_unavailable"
    switch {
    case errors.Is(err, router.ErrFairQueueFull):
        reason = "queue_full"
    case errors.Is(err, router.ErrFairTenantQueueFull):
        reason = "tenant_queue_full"
    case errors.Is(err, router.ErrFairQueueTimeout):
        reason = "timeout"
    case errors.Is(err, router.ErrFairAccountingUnavailable):
        reason = "accounting_unavailable"
    }
    observability.RecordFairDispatchRejection(reason)
}

func fairPromptTokens(ctx context.Context) int {
    if budget, ok := tokenizer.BudgetFromContext(ctx); ok {
        return budget.InputTokens
    }
    return 0
}

func fairTenantIdentity(ctx context.Context) string {
    principal := middleware.PrincipalFromContext(ctx)
    if principal == nil {
        return "anonymous"
    }
    if principal.Team != nil && principal.Team.ID != "" {
        return principal.Team.ID
    }
    if principal.KeyConfig != nil && principal.KeyConfig.TeamID != "" {
        return principal.KeyConfig.TeamID
    }
    return principal.Subject()
}

func fairTenantWeight(ctx context.Context, cfg config.FairQueueConfig) float64 {
    tenant := fairTenantIdentity(ctx)
    if weight := cfg.Weights[tenant]; weight > 0 {
        return weight
    }
    return 1
}
