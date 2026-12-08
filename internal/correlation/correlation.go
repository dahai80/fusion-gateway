// Package correlation (#755, flywheel correlation layer per fusion#17)
// records transport-side LLM request metadata keyed by a correlation id so
// downstream mining jobs (fusion-bench weekly distiller) can join gateway
// rows with editor-surface outcome labels.
//
// Privacy contract: Record is metadata-only by construction. No prompt or
// completion body field exists in this schema (TestRecord_NoBodyFields
// enforces the JSON surface); content retention stays on the separately
// gated capture plane. Nothing here needs scrubbing before export — the
// redaction pipeline is structural.
package correlation

import (
    "sort"
    "strings"
    "sync"
    "time"

    "github.com/google/uuid"
)

// HeaderName is the client-supplied correlation id header. Honored verbatim
// when present; a gateway uuid is minted otherwise.
const HeaderName = "X-Fusion-Correlation-Id"

// Record is one request's transport-side metadata. CorrelationID is
// client-supplied or gateway-minted; one id may span retries/multi-turn
// calls, so GetByID can return several records.
type Record struct {
    CorrelationID string    `json:"correlation_id"`
    Timestamp     time.Time `json:"timestamp"`
    Model         string    `json:"model"`
    Backend       string    `json:"backend"`
    RouteReason   string    `json:"route_reason"`
    RequestType   string    `json:"request_type"`
    // Tenant is the gateway-authoritative API key name (same tenant identity
    // the usage aggregation uses). "anonymous" when unauthenticated.
    Tenant     string `json:"tenant"`
    StatusCode int    `json:"status_code"`
    Success    bool   `json:"success"`

    LatencyMS float64 `json:"latency_ms"`
    TTFTMS    float64 `json:"ttft_ms,omitempty"`

    InputTokens  int `json:"input_tokens"`
    OutputTokens int `json:"output_tokens"`
    TotalTokens  int `json:"total_tokens"`
    CachedTokens int `json:"cached_tokens,omitempty"`

    // TraceID carries the business trace id (X-Fusion-Trace) when present —
    // joins correlation rows with the existing trace query plane.
    TraceID string `json:"trace_id,omitempty"`

    // Task context (#790): optional work-item attribution accepted only from
    // trusted upstream callers (master key or correlation.trusted_task_keys).
    // Empty WorkItemID = the request lands in the unattributed bucket — never
    // guessed via prompt hash or text similarity (plan §2).
    WorkItemID     string `json:"work_item_id,omitempty"`
    AttemptID      string `json:"attempt_id,omitempty"`
    Arm            string `json:"arm,omitempty"`
    IdempotencyKey string `json:"idempotency_key,omitempty"`

    // RouteReceipt (RFC-012 2b, gateway#800): marshaled routing receipt —
    // decision + rejected-candidate reasons, decision latency (pre-dispatch,
    // excludes model TTFT) and the pricing version. Metadata only by
    // construction; the receipt type has no content-bearing field.
    RouteReceipt string `json:"route_receipt,omitempty"`
}

// AggregateRow is one (day, model, tenant) rollup for the admin read API.
type AggregateRow struct {
    Day          string  `json:"day"`
    Model        string  `json:"model"`
    Tenant       string  `json:"tenant"`
    RequestCount int64   `json:"request_count"`
    InputTokens  int64   `json:"input_tokens"`
    OutputTokens int64   `json:"output_tokens"`
    TotalTokens  int64   `json:"total_tokens"`
    CachedTokens int64   `json:"cached_tokens"`
    AvgLatencyMS float64 `json:"avg_latency_ms"`
    ErrorCount   int64   `json:"error_count"`
    // #790: attribution split for the ≥99%-with-disclosed-denominator
    // reporting rule — UnattributedCount = requests whose rows carry no
    // work_item_id (they are countable, never dropped).
    AttributedCount   int64 `json:"attributed_count"`
    UnattributedCount int64 `json:"unattributed_count"`
}

// Store is the correlation record sink + read API. Implementations: Memory
// (bounded ring, no-PG fallback) and the PG-backed store in internal/persist/pg.
type Store interface {
    Append(rec Record) error
    GetByID(id string, limit int) ([]Record, error)
    // Recent returns newest-first rows within the window for the mining job.
    Recent(window time.Duration, limit int) ([]Record, error)
    Aggregate(from, to time.Time) ([]AggregateRow, error)
    // Purge deletes rows older than the cutoff, returning the deleted count.
    Purge(before time.Time) (int64, error)
    Close()
}

// ResolveID returns the client correlation id when the header carries one,
// otherwise mints a gateway uuid. Whitespace-only headers count as absent.
func ResolveID(headerValue string) string {
    id := strings.TrimSpace(headerValue)
    if id != "" {
        return id
    }
    return uuid.NewString()
}

// Memory is the bounded in-memory fallback (no PG DSN configured). Newest
// reads scan the ring; capacity overflow evicts oldest.
type Memory struct {
    mu       sync.Mutex
    cap      int
    ring     []Record
    byID     map[string][]int
    nextSeq  int
}

// NewMemory builds a ring store with the given capacity.
func NewMemory(capacity int) *Memory {
    if capacity <= 0 {
        capacity = 10000
    }
    return &Memory{cap: capacity, byID: make(map[string][]int)}
}

func (m *Memory) Append(rec Record) error {
    m.mu.Lock()
    defer m.mu.Unlock()
    if len(m.ring) >= m.cap {
        drop := m.ring[0]
        m.ring = m.ring[1:]
        ids := m.byID[drop.CorrelationID]
        if len(ids) > 0 {
            rest := ids[1:]
            if len(rest) == 0 {
                delete(m.byID, drop.CorrelationID)
            } else {
                m.byID[drop.CorrelationID] = rest
            }
        }
    }
    m.ring = append(m.ring, rec)
    m.byID[rec.CorrelationID] = append(m.byID[rec.CorrelationID], len(m.ring)-1)
    m.nextSeq++
    return nil
}

func (m *Memory) GetByID(id string, limit int) ([]Record, error) {
    m.mu.Lock()
    defer m.mu.Unlock()
    idxs := m.byID[id]
    if limit > 0 && len(idxs) > limit {
        idxs = idxs[len(idxs)-limit:]
    }
    out := make([]Record, 0, len(idxs))
    for _, i := range idxs {
        out = append(out, m.ring[i])
    }
    return out, nil
}

func (m *Memory) Recent(window time.Duration, limit int) ([]Record, error) {
    m.mu.Lock()
    defer m.mu.Unlock()
    cutoff := time.Now().Add(-window)
    out := make([]Record, 0, len(m.ring))
    for _, rec := range m.ring {
        if !rec.Timestamp.Before(cutoff) {
            out = append(out, rec)
        }
    }
    if limit > 0 && len(out) > limit {
        out = out[len(out)-limit:]
    }
    return out, nil
}

func (m *Memory) Aggregate(from, to time.Time) ([]AggregateRow, error) {
    m.mu.Lock()
    defer m.mu.Unlock()
    type key struct {
        day, model, tenant string
    }
    agg := make(map[key]*AggregateRow)
    for _, rec := range m.ring {
        if rec.Timestamp.Before(from) || rec.Timestamp.After(to) {
            continue
        }
        k := key{rec.Timestamp.Format("2006-01-02"), rec.Model, rec.Tenant}
        row := agg[k]
        if row == nil {
            row = &AggregateRow{Day: k.day, Model: k.model, Tenant: k.tenant}
            agg[k] = row
        }
        row.RequestCount++
        if rec.WorkItemID != "" {
            row.AttributedCount++
        } else {
            row.UnattributedCount++
        }
        row.InputTokens += int64(rec.InputTokens)
        row.OutputTokens += int64(rec.OutputTokens)
        row.TotalTokens += int64(rec.TotalTokens)
        row.CachedTokens += int64(rec.CachedTokens)
        row.AvgLatencyMS += rec.LatencyMS
        if !rec.Success {
            row.ErrorCount++
        }
    }
    out := make([]AggregateRow, 0, len(agg))
    for _, row := range agg {
        if row.RequestCount > 0 {
            row.AvgLatencyMS /= float64(row.RequestCount)
        }
        out = append(out, *row)
    }
    sortAggregates(out)
    return out, nil
}

func (m *Memory) Purge(before time.Time) (int64, error) {
    m.mu.Lock()
    defer m.mu.Unlock()
    kept := m.ring[:0:0]
    var removed int64
    for _, rec := range m.ring {
        if rec.Timestamp.Before(before) {
            removed++
            continue
        }
        kept = append(kept, rec)
    }
    if removed == 0 {
        return 0, nil
    }
    m.ring = kept
    m.byID = make(map[string][]int, len(m.byID))
    for i, rec := range m.ring {
        m.byID[rec.CorrelationID] = append(m.byID[rec.CorrelationID], i)
    }
    return removed, nil
}

func (m *Memory) Close() {}

// sortAggregates orders rows by day/model/tenant for stable API output.
func sortAggregates(rows []AggregateRow) {
    sort.Slice(rows, func(i, j int) bool {
        if rows[i].Day != rows[j].Day {
            return rows[i].Day < rows[j].Day
        }
        if rows[i].Model != rows[j].Model {
            return rows[i].Model < rows[j].Model
        }
        return rows[i].Tenant < rows[j].Tenant
    })
}
