package router

import (
    "fmt"
    "sync"
    "testing"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
)

func Test857_RouteHealthReplacesOppositeOutcome(t *testing.T) {
    strategy := NewCloudStrategy(config.CloudRoutingConfig{}, nil)
    strategy.RecordRouteOutcome("cloud-a", "flash", true)
    if !strategy.RecentRouteSuccess("cloud-a", "flash", time.Minute) {
        t.Fatal("successful route must be recent")
    }
    strategy.RecordRouteOutcome("cloud-a", "flash", false)
    if strategy.RecentRouteSuccess("cloud-a", "flash", time.Minute) || !strategy.RecentRouteFailure("cloud-a", "flash", time.Minute) {
        t.Fatal("failure must replace prior success for the same route")
    }
    if strategy.RecentRouteSuccess("cloud-a", "other-model", time.Minute) {
        t.Fatal("route health must not leak across models")
    }
}

func Test857_RouteHealthCacheStaysBoundedAndRefreshesExistingRoute(t *testing.T) {
    strategy := NewCloudStrategy(config.CloudRoutingConfig{}, nil)
    for index := 0; index < 4096; index++ {
        strategy.RecordRouteOutcome("cloud-a", fmt.Sprintf("model-%d", index), true)
    }
    strategy.RecordRouteOutcome("cloud-a", "model-0", false)
    if !strategy.RecentRouteFailure("cloud-a", "model-0", time.Minute) {
        t.Fatal("full cache must still refresh an existing route")
    }
    strategy.mu.RLock()
    entries := len(strategy.routeSuccess) + len(strategy.routeFailure)
    strategy.mu.RUnlock()
    if entries > 4096 {
        t.Fatalf("route health cache exceeded bound: %d", entries)
    }
}

func Test857_RouteHealthConcurrentReadWrite(t *testing.T) {
    strategy := NewCloudStrategy(config.CloudRoutingConfig{}, nil)
    var workers sync.WaitGroup
    for index := 0; index < 16; index++ {
        workers.Add(1)
        go func() {
            defer workers.Done()
            for iteration := 0; iteration < 100; iteration++ {
                strategy.RecordRouteOutcome("cloud-a", "flash", iteration%2 == 0)
                strategy.RecentRouteSuccess("cloud-a", "flash", time.Minute)
                strategy.RecentRouteFailure("cloud-a", "flash", time.Minute)
            }
        }()
    }
    workers.Wait()
}
