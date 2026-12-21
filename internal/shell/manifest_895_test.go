package shell

import (
    "strings"
    "testing"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
)

// #895: per-manifest generation observability — an xDS NACK analog. Each
// accepted registration bumps a per-id accepted-generation counter; a
// rejected registration records the would-be generation and the rejection
// detail, observable back by the submitter through the list payload.

func TestRegistry_AcceptedGenerationCountsUpserts(t *testing.T) {
    r := NewRegistry(nil, nil, 30*time.Second)
    if err := r.Upsert(validManifest("fusion-gen")); err != nil {
        t.Fatalf("upsert 1: %v", err)
    }
    if err := r.Upsert(validManifest("fusion-gen")); err != nil {
        t.Fatalf("upsert 2: %v", err)
    }
    views := r.List()
    if len(views) != 1 {
        t.Fatalf("want 1 view, got %d", len(views))
    }
    if views[0].LastAcceptedGeneration != 2 {
        t.Fatalf("want last_accepted_generation=2, got %d", views[0].LastAcceptedGeneration)
    }
    if views[0].LastRejectedGeneration != 0 {
        t.Fatalf("want last_rejected_generation=0, got %d", views[0].LastRejectedGeneration)
    }
    if views[0].LastRejectionDetail != "" {
        t.Fatalf("want empty last_rejection_detail, got %q", views[0].LastRejectionDetail)
    }
}

func TestRegistry_RejectionRecordsWouldBeGenerationAndDetail(t *testing.T) {
    r := NewRegistry(nil, nil, 30*time.Second)
    if err := r.Upsert(validManifest("fusion-gen")); err != nil {
        t.Fatalf("upsert: %v", err)
    }
    bad := validManifest("fusion-gen")
    bad.Category = "not-a-category"
    err := r.Upsert(bad)
    if err == nil {
        t.Fatal("expected rejection for invalid category")
    }
    views := r.List()
    if len(views) != 1 {
        t.Fatalf("want 1 view, got %d", len(views))
    }
    if views[0].LastAcceptedGeneration != 1 {
        t.Fatalf("want last_accepted_generation=1, got %d", views[0].LastAcceptedGeneration)
    }
    if views[0].LastRejectedGeneration != 2 {
        t.Fatalf("want last_rejected_generation=2, got %d", views[0].LastRejectedGeneration)
    }
    if views[0].LastRejectionDetail == "" {
        t.Fatal("want non-empty last_rejection_detail")
    }
    // Recovery: the next accepted upsert keeps both counters, and the detail
    // continues to describe the last rejection (xDS keeps last-good + NACK).
    if err := r.Upsert(validManifest("fusion-gen")); err != nil {
        t.Fatalf("re-upsert after rejection: %v", err)
    }
    views = r.List()
    if views[0].LastAcceptedGeneration != 2 {
        t.Fatalf("want last_accepted_generation=2 after recovery, got %d", views[0].LastAcceptedGeneration)
    }
    if views[0].LastRejectedGeneration != 2 {
        t.Fatalf("want last_rejected_generation=2 preserved, got %d", views[0].LastRejectedGeneration)
    }
}

func TestRegistry_RejectionWithoutIDNotTracked(t *testing.T) {
    r := NewRegistry(nil, nil, 30*time.Second)
    m := validManifest("")
    if err := r.Upsert(m); err == nil {
        t.Fatal("expected rejection for empty id")
    }
    // Nothing to attach the rejection to; the registry must not panic and
    // must simply carry no entries.
    if views := r.List(); len(views) != 0 {
        t.Fatalf("want 0 views, got %d", len(views))
    }
}

// #895 part 2: warming status. A dynamic registration with a declared
// health endpoint and a fresh heartbeat but zero completed health probes
// surfaces as warming (empty -> warming -> healthy ordering).

func TestRegistry_WarmingUntilFirstHealthyProbe(t *testing.T) {
    r := NewRegistry(nil, nil, 30*time.Second)
    m := validManifest("fusion-warm")
    m.Health = "http://127.0.0.1:1/healthz"
    if err := r.Upsert(m); err != nil {
        t.Fatalf("upsert: %v", err)
    }
    views := r.List()
    if views[0].Status != StatusWarming {
        t.Fatalf("want warming before first healthy probe, got %q", views[0].Status)
    }
    if views[0].Unreachable {
        t.Fatal("warming must not surface as unreachable")
    }
    r.RecordHealth("fusion-warm", true)
    views = r.List()
    if views[0].Status != StatusOnline {
        t.Fatalf("want online after healthy probe, got %q", views[0].Status)
    }
    // A failed probe is a completed probe: the #885 truthfulness contract
    // surfaces the fresh failure as unreachable, not the unverified warming.
    r.RecordHealth("fusion-warm", false)
    views = r.List()
    if views[0].Status != StatusUnreachable {
        t.Fatalf("want unreachable after failed probe, got %q", views[0].Status)
    }
}

func TestRegistry_NoHealthEndpointNeverWarming(t *testing.T) {
    r := NewRegistry(nil, nil, 30*time.Second)
    m := validManifest("fusion-nohealth")
    if m.Health != "" {
        t.Fatalf("helper must produce no health endpoint, got %q", m.Health)
    }
    if err := r.Upsert(m); err != nil {
        t.Fatalf("upsert: %v", err)
    }
    views := r.List()
    if views[0].Status != StatusOnline {
        t.Fatalf("want online for fresh registration without health endpoint, got %q", views[0].Status)
    }
}

func TestRegistry_StaticFallbackNeverWarming(t *testing.T) {
    staticM := validManifest("fusion-static")
    staticM.Health = "http://127.0.0.1:1/healthz"
    r := NewRegistry([]config.ShellManifest{staticM}, nil, 30*time.Second)
    views := r.List()
    if len(views) != 1 {
        t.Fatalf("want 1 view, got %d", len(views))
    }
    if views[0].Status != StatusOffline {
        t.Fatalf("want offline for never-registered static entry, got %q", views[0].Status)
    }
    if strings.EqualFold(string(views[0].Status), string(StatusWarming)) {
        t.Fatal("static fallback must never surface warming")
    }
}
