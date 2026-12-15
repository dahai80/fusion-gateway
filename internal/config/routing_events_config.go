package config

// routing_events.* namespace (#832): opt-in structured routing-decision
// emission to the fusion-event UDS bus. Repair-in-place validation, same
// contract as the other namespaces.

import (
    "fmt"
)

// ValidateRoutingEvents repairs degenerate tuning values in place and
// fails loudly on an enabled emitter without a socket path.
func ValidateRoutingEvents(cfg *Config) error {
    if !cfg.RoutingEvents.Enabled {
        return nil
    }
    if cfg.RoutingEvents.SocketPath == "" {
        return fmt.Errorf("routing_events.enabled=true requires routing_events.socket_path (fusion-event UDS socket)")
    }
    if cfg.RoutingEvents.MaxQueue <= 0 {
        cfg.RoutingEvents.MaxQueue = 512
    }
    return nil
}
