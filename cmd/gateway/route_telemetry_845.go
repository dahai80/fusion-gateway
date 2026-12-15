package main

import (
    "context"
    "log/slog"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/adapter"
    "github.com/fusion-gateway/fusion-gateway/internal/hardware"
)

func wireRouteModelReload(provider func() *adapter.FusionMLXProvider, collector *hardware.Collector) {
    if provider == nil || collector == nil {
        return
    }
    collector.SetRouteTransitionHandler(func(ctx context.Context, event string) {
        if event != "model_reload" {
            return
        }
        current := provider()
        if current == nil {
            slog.Warn("mlx model reload ignored because local provider is unavailable")
            return
        }
        refreshCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
        defer cancel()
        if current.RefreshModelSet(refreshCtx) {
            slog.Info("mlx model reload refreshed provider model set")
        } else {
            slog.Warn("mlx model reload model-set refresh failed; retaining previous registry")
        }
    })
}
