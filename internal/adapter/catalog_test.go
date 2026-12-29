package adapter

import (
    "testing"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
)

// Provider catalog union (operation-task plan Task 1): vendorDefaults entries
// plus every factory-registered type, each exactly once.

func TestCatalogEntriesIncludesVendorAndRegistered(t *testing.T) {
    entries := CatalogEntries()
    seen := map[string]int{}
    for _, e := range entries {
        seen[e.Type]++
    }
    // vendorDefaults is unexported in config; pin the vendor list here.
    for _, vendor := range []string{
        "anthropic", "openai", "deepseek", "dashscope", "baichuan", "moonshot",
        "minimax", "hunyuan", "qianfan", "zhipu", "glm", "lingyiwanwu",
        "siliconflow", "openrouter",
    } {
        if seen[vendor] != 1 {
            t.Errorf("vendor %q must appear exactly once, got %d", vendor, seen[vendor])
        }
    }
    for _, typ := range RegisteredProviderTypes() {
        if seen[typ] != 1 {
            t.Errorf("registered type %q must appear exactly once, got %d", typ, seen[typ])
        }
    }
}

func TestCatalogEntryRegisteredFlagForKnownVendor(t *testing.T) {
    entries := CatalogEntries()
    var deepseek *config.BackendCatalogEntry
    for i := range entries {
        if entries[i].Type == "deepseek" {
            deepseek = &entries[i]
            break
        }
    }
    if deepseek == nil {
        t.Fatal("deepseek entry missing")
    }
    if !deepseek.Registered {
        t.Error("deepseek has a factory — Registered must be true")
    }
    if deepseek.Discovery != config.DiscoveryNone {
        t.Errorf("deepseek Discovery = %q, want %q (ListModels is a preset stub)", deepseek.Discovery, config.DiscoveryNone)
    }
}

func TestCatalogEntrySynthesizedForRegistryOnly(t *testing.T) {
    entries := CatalogEntries()
    var bedrock *config.BackendCatalogEntry
    for i := range entries {
        if entries[i].Type == "bedrock" {
            bedrock = &entries[i]
            break
        }
    }
    if bedrock == nil {
        t.Fatal("bedrock entry missing (factory-registered, no vendorDefault)")
    }
    if bedrock.Discovery != config.DiscoveryNone {
        t.Errorf("synthesized entry Discovery = %q, want %q", bedrock.Discovery, config.DiscoveryNone)
    }
    if !bedrock.EditableBaseURL {
        t.Error("synthesized entry must allow editing the base URL (deployment-specific)")
    }
    if !bedrock.Registered {
        t.Error("bedrock has a factory — Registered must be true")
    }
    if bedrock.DefaultBaseURL != "" {
        t.Errorf("synthesized entry DefaultBaseURL = %q, want empty", bedrock.DefaultBaseURL)
    }
}

func TestCatalogEntryVolcengineIsLiveDiscovery(t *testing.T) {
    entry, err := CatalogEntry("volcengine")
    if err != nil {
        t.Fatalf("volcengine not in catalog: %v", err)
    }
    if entry.Discovery != config.DiscoveryOpenAIModels {
        t.Fatalf("volcengine discovery = %q, want %q (its ListModels probes the live upstream)", entry.Discovery, config.DiscoveryOpenAIModels)
    }
}
