package adapter

import (
    "fmt"
    "sort"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
)

// CatalogEntries builds the provider catalog: the vendorDefaults half
// (config.VendorCatalogEntries — pinned base URLs, honest discovery
// classification) united with every factory-registered backend type. A
// registered type without a vendor default is synthesized: empty default
// URL (deployment-specific), no remote discovery (the generic synthesized
// entry cannot promise a /models probe), EditableBaseURL true.
// Lives here because config cannot import adapter (import cycle).
func CatalogEntries() []config.BackendCatalogEntry {
    entries := (&config.Config{}).VendorCatalogEntries()
    seen := map[string]bool{}
    for _, e := range entries {
        seen[e.Type] = true
    }
    registered := RegisteredProviderTypes()
    sort.Strings(registered)
    for _, t := range registered {
        if seen[t] {
            // Mark the vendor entry registered.
            for i := range entries {
                if entries[i].Type == t {
                    entries[i].Registered = true
                    break
                }
            }
            continue
        }
        entries = append(entries, config.BackendCatalogEntry{
            Type:            t,
            Purpose:         "inference",
            DefaultBaseURL:  "",
            Discovery:       discoveryForFactoryType(t),
            EditableBaseURL: true,
            Registered:      true,
        })
    }
    sort.Slice(entries, func(i, j int) bool { return entries[i].Type < entries[j].Type })
    return entries
}

// discoveryForFactoryType classifies registry-only factory types by how their
// ListModels actually behaves. Only openai-compatible probes the live upstream
// GET {base_url}/models against the configured base_url; every other shim
// (anthropic, azure-openai, deepseek, ...) returns a fixed in-process catalog,
// which is a preset, not upstream discovery — classified None until preset
// discovery gets its own strategy.
func discoveryForFactoryType(typ string) config.DiscoveryStrategy {
    if typ == "openai-compatible" {
        return config.DiscoveryOpenAIModels
    }
    return config.DiscoveryNone
}

// CatalogEntry resolves one catalog row by type (operation-task plan Task 2
// consumes this for by-name resolution). Unknown types get an error.
func CatalogEntry(typ string) (config.BackendCatalogEntry, error) {
    for _, e := range CatalogEntries() {
        if e.Type == typ {
            return e, nil
        }
    }
    return config.BackendCatalogEntry{}, fmt.Errorf("unknown provider type %q", typ)
}
