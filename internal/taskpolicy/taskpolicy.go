// Package taskpolicy implements the V2.2.1 execution-gateway trusted
// task-policy binding on the gateway side: a commercial run's inference
// requests carry a server-resolved binding (never client-asserted) that
// constrains model scope, allowed backends, daily token quota, and forces
// real no-cache behavior — not a metadata label.
//
// Trust model: the binding arrives via the X-Fusion-Task-Policy header but
// is honored only from callers the correlation plane already trusts (master
// key or correlation.trusted_task_keys — the same trust decision as the
// #790 task-context plane). A binding from an untrusted caller is a forged
// policy attempt and fails closed; a request without a binding is ordinary
// chat and follows the normal routing path.
package taskpolicy

import (
    "encoding/json"
    "errors"
    "fmt"
    "strings"
    "sync"

    "github.com/fusion-gateway/fusion-gateway/internal/router"
)

// Task-policy model-scope vocabulary — auto-business contract v2.2.1.
// Source of truth: fusion-console docs/auto-business-v2.2/access-policy.md;
// mirrored in fusion-console internal/server/businesspilot.go
// (approvedMaterialScopes). Upstream bindings (factory-ai dispatch /
// cowork execution.start) carry the same vocabulary — settlement context:
// dahai80/factory-ai docs/migration/platform-settlement.md (P7). Any
// vocabulary change MUST land as one coordinated contract change across
// all three repos: update the pinned contractScopes list and its contract
// test here in the same commit, never silently.
//
// Pinned contract version: v2.2.1 (2026-12-26).
const (
    ScopeAuto       = "auto"
    ScopeNoLLM      = "no_llm"
    ScopeLocalFirst = "local_first"
    ScopeCloudFirst = "cloud_first"
    ScopeLocalOnly  = "local_only"
    ScopeCloudOnly  = "cloud_only"
    ScopeExplicit   = "explicit"
)

var knownScopes = map[string]bool{
    ScopeAuto: true, ScopeNoLLM: true, ScopeLocalFirst: true,
    ScopeCloudFirst: true, ScopeLocalOnly: true, ScopeCloudOnly: true,
    ScopeExplicit: true,
}

// contractScopes pins the exact scope vocabulary this build enforces.
// TestContractScopeVocabularyPinned fails if knownScopes and this list
// ever diverge, so a vocabulary edit cannot land silently.
var contractScopes = []string{
    ScopeAuto, ScopeNoLLM, ScopeLocalFirst, ScopeCloudFirst,
    ScopeLocalOnly, ScopeCloudOnly, ScopeExplicit,
}

// HeaderTaskPolicy carries the JSON binding on inference requests.
const HeaderTaskPolicy = "X-Fusion-Task-Policy"

// Binding is the trusted task policy resolved upstream (factory-ai
// dispatch / cowork execution.start, contract v2.2.1 — see the scope
// vocabulary block above) and enforced here. no_cache is mandatory: a
// commercial run must never be served from, or written into, any cache.
type Binding struct {
    TenantID        string   `json:"tenant_id"`
    RunID           string   `json:"run_id"`
    PolicyVersion   string   `json:"policy_version"`
    ModelScope      string   `json:"model_scope"`
    AllowedBackends []string `json:"allowed_backends,omitempty"`
    MaxDailyTokens  int64    `json:"max_daily_tokens"`
    NoCache         bool     `json:"no_cache"`
}

// Validate fails closed on anything missing, unknown, or ambiguous.
func (b Binding) Validate() error {
    if b.TenantID == "" {
        return errors.New("task policy rejected: tenant_id is required — an unknown task policy never defaults to chat permissions")
    }
    if b.RunID == "" {
        return errors.New("task policy rejected: run_id is required — the binding must name the correlated commercial run")
    }
    if b.PolicyVersion == "" {
        return errors.New("task policy rejected: policy_version is required — the binding must be traceable to a resolved policy")
    }
    if !knownScopes[b.ModelScope] {
        return fmt.Errorf("task policy rejected: unknown model_scope %q (allowed: auto, no_llm, local_first, cloud_first, local_only, cloud_only, explicit)", b.ModelScope)
    }
    if !b.NoCache {
        return errors.New("task policy rejected: no_cache is mandatory — a commercial binding always forbids cache reads and writes; silence is not consent")
    }
    return nil
}

// CheckRoute verifies a routing decision against the binding. It reasons
// about backend identity only — a loopback-looking URL on a cloud decision
// never makes the route local.
func CheckRoute(b Binding, backend router.Backend, cloudTarget string) error {
    if b.ModelScope == ScopeNoLLM {
        return fmt.Errorf("task policy rejected: model_scope no_llm returns before provider selection — backend %q must never be reached", backend)
    }
    switch b.ModelScope {
    case ScopeLocalOnly:
        if backend != router.LocalBackend {
            return fmt.Errorf("task policy rejected: model_scope local_only forbids %q fallback (cloud target %q) — only the local backend is reachable", backend, cloudTarget)
        }
    case ScopeCloudOnly:
        if backend != router.CloudBackend {
            return fmt.Errorf("task policy rejected: model_scope cloud_only forbids backend %q — only the cloud backend is reachable", backend)
        }
    case ScopeExplicit:
        for _, allowed := range b.AllowedBackends {
            if allowed == string(backend) {
                return nil
            }
        }
        return fmt.Errorf("task policy rejected: backend %q is not in allowed_backends %v — an explicit route falls back only to explicitly allowed targets", backend, b.AllowedBackends)
    }
    // auto / local_first / cloud_first: preference is the router's job;
    // every backend is reachable.
    return nil
}

// ParseHeader decodes the X-Fusion-Task-Policy payload and validates it.
// Garbage or incomplete policies fail closed.
func ParseHeader(raw string) (Binding, error) {
    var b Binding
    if err := json.Unmarshal([]byte(raw), &b); err != nil {
        return Binding{}, fmt.Errorf("task policy rejected: header is not a valid binding: %v", err)
    }
    if err := b.Validate(); err != nil {
        return Binding{}, err
    }
    return b, nil
}

// DailyQuota counts charged tokens per (tenant, run) binding per day.
// Subtasks, retries, fallbacks, and summaries all charge the same binding —
// the quota is per commercial run, not per request.
type DailyQuota struct {
    mu      sync.Mutex
    buckets map[string]int64
}

func NewDailyQuota() *DailyQuota {
    return &DailyQuota{buckets: make(map[string]int64)}
}

func quotaKey(b Binding, day string) string {
    return strings.Join([]string{b.TenantID, b.RunID, day}, "\x1f")
}

// Charge adds tokens to the binding's daily bucket and fails closed once
// MaxDailyTokens is exhausted. MaxDailyTokens == 0 means unlimited.
func (q *DailyQuota) Charge(b Binding, day string, tokens int64) error {
    if b.MaxDailyTokens <= 0 {
        return nil
    }
    q.mu.Lock()
    defer q.mu.Unlock()
    key := quotaKey(b, day)
    spent := q.buckets[key] + tokens
    if spent > b.MaxDailyTokens {
        return fmt.Errorf("task policy rejected: max_daily_tokens exhausted for run %q (spent %d, limit %d) — retries, fallbacks, subtasks, and summaries all count against the same quota", b.RunID, spent, b.MaxDailyTokens)
    }
    q.buckets[key] = spent
    return nil
}

// Spent reports the charged total (test/operator visibility only).
func (q *DailyQuota) Spent(b Binding, day string) int64 {
    q.mu.Lock()
    defer q.mu.Unlock()
    return q.buckets[quotaKey(b, day)]
}
