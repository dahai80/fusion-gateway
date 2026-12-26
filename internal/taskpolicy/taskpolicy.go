// Package taskpolicy implements the V2.2.1 execution-gateway trusted
// task-policy binding: a commercial run's inference request may carry a
// X-Fusion-Task-Policy header binding that constrains which backends the
// request may reach, whether any caching may observe it, and how many
// tokens it may spend per day. The gateway honors the binding only from
// trusted callers; the server layer (internal/server/task_policy.go)
// enforces it fail-closed at three points: before provider selection,
// after route selection, and at every cache site.
package taskpolicy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sync"
)

// HeaderTaskPolicy carries the binding JSON on inference requests.
const HeaderTaskPolicy = "X-Fusion-Task-Policy"

// Model scopes.
const (
	// ScopeNoLLM admits no provider traffic at all.
	ScopeNoLLM = "no_llm"
	// ScopeLocalOnly restricts the run to the local backend.
	ScopeLocalOnly = "local_only"
	// ScopeExplicit restricts the run to the backends named in
	// AllowedBackends ("local", "cloud", or an exact cloud target).
	ScopeExplicit = "explicit"
)

// Binding is the decoded X-Fusion-Task-Policy header.
type Binding struct {
	TenantID        string   `json:"tenant_id"`
	RunID           string   `json:"run_id"`
	PolicyVersion   string   `json:"policy_version"`
	ModelScope      string   `json:"model_scope"`
	AllowedBackends []string `json:"allowed_backends"`
	MaxDailyTokens  int64    `json:"max_daily_tokens"`
	NoCache         bool     `json:"no_cache"`
}

// ParseHeader decodes and validates a binding. Unknown fields, empty
// identity fields, and unknown scopes fail closed: a self-asserted or
// malformed policy is never partially honored.
func ParseHeader(raw string) (Binding, error) {
	var b Binding
	dec := json.NewDecoder(bytes.NewReader([]byte(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&b); err != nil {
		return b, fmt.Errorf("invalid task policy binding: %w", err)
	}
	if b.TenantID == "" || b.RunID == "" {
		return b, fmt.Errorf("task policy binding requires tenant_id and run_id")
	}
	if b.PolicyVersion == "" {
		return b, fmt.Errorf("task policy binding requires policy_version")
	}
	switch b.ModelScope {
	case ScopeNoLLM, ScopeLocalOnly, ScopeExplicit:
	default:
		return b, fmt.Errorf("task policy binding has unknown model_scope %q", b.ModelScope)
	}
	return b, nil
}

// CheckRoute verifies a resolved routing decision against the binding.
// It runs AFTER provider selection and BEFORE any provider traffic, so a
// local_only run can never fall back to a cloud target mid-request. The
// backend is generic over ~string so callers can pass typed backends
// (e.g. router.Backend) without this package importing the router.
func CheckRoute[B ~string](b Binding, backend B, cloudTarget string) error {
	switch b.ModelScope {
	case ScopeNoLLM:
		return fmt.Errorf("model_scope no_llm admits no provider traffic")
	case ScopeLocalOnly:
		if backend != "local" {
			return fmt.Errorf("model_scope local_only forbids backend %q", backend)
		}
	case ScopeExplicit:
		if !routeAllowed(b.AllowedBackends, string(backend), cloudTarget) {
			return fmt.Errorf("model_scope explicit forbids backend %q (allowed_backends %v)", backend, b.AllowedBackends)
		}
	}
	return nil
}

func routeAllowed(allowed []string, backend, cloudTarget string) bool {
	for _, a := range allowed {
		if a == backend {
			return true
		}
		// A cloud decision may name its concrete target (e.g. "fusion-mlx").
		if backend == "cloud" && cloudTarget != "" && a == cloudTarget {
			return true
		}
	}
	return false
}

// DailyQuota is a process-wide ledger of pre-charged tokens per
// (tenant, run, UTC day). Subtasks, retries, fallbacks, and summaries
// all charge the same binding, so an exhausted run is exhausted for the
// whole day regardless of which path the tokens came from.
type DailyQuota struct {
	mu   sync.Mutex
	used map[string]int64
}

// NewDailyQuota returns an empty ledger.
func NewDailyQuota() *DailyQuota {
	return &DailyQuota{used: make(map[string]int64)}
}

// Charge pre-charges estimated tokens against the binding's daily limit.
// It returns an error naming max_daily_tokens when the run is exhausted.
// Entries from earlier days are dropped on each charge.
func (q *DailyQuota) Charge(b Binding, day string, tokens int64) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	for k := range q.used {
		if keyDay(k) != day {
			delete(q.used, k)
		}
	}
	key := b.TenantID + "/" + b.RunID + "/" + day
	if q.used[key]+tokens > b.MaxDailyTokens {
		return fmt.Errorf("daily quota exhausted: max_daily_tokens %d exceeded for run %q", b.MaxDailyTokens, b.RunID)
	}
	q.used[key] += tokens
	return nil
}

func keyDay(key string) string {
	for i := len(key) - 1; i >= 0; i-- {
		if key[i] == '/' {
			return key[i+1:]
		}
	}
	return key
}
