package config

// #832 tests: routing_events.* validation contract.

import "testing"

func Test832_ValidateRoutingEvents(t *testing.T) {
    cfg := &Config{}
    if err := ValidateRoutingEvents(cfg); err != nil {
        t.Fatalf("disabled emitter must pass validation, got %v", err)
    }
    cfg = &Config{RoutingEvents: RoutingEventsConfig{Enabled: true}}
    if err := ValidateRoutingEvents(cfg); err == nil {
        t.Fatal("enabled without socket_path must fail")
    }
    cfg = &Config{RoutingEvents: RoutingEventsConfig{Enabled: true, SocketPath: "/tmp/fusion-event.sock"}}
    if err := ValidateRoutingEvents(cfg); err != nil {
        t.Fatalf("valid config must pass, got %v", err)
    }
    if cfg.RoutingEvents.MaxQueue != 512 {
        t.Fatalf("default max_queue must repair to 512, got %d", cfg.RoutingEvents.MaxQueue)
    }
}
