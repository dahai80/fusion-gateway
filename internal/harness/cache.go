package harness

import (
    "cmp"
    "fmt"
    "time"
)

type reservation struct {
    tokens int64
}

func budgetKey(req PreLLMRequest) string {
    if tc := req.TaskIdentity; tc != nil {
        return fmt.Sprintf("task:%q/%q/%q", req.TenantID, tc.TaskID, tc.WorkItemID)
    }
    scope := "tenant:" + req.TenantID + ":"
    if req.SessionID != "" {
        return scope + "session:" + req.SessionID
    }
    if req.GraphID != "" {
        return scope + "graph:" + req.GraphID
    }
    return ""
}

func (g *Gate) reserveLocked(req PreLLMRequest) (*budgetBucket, bool, error) {
    key := budgetKey(req)
    if key == "" {
        return nil, false, nil
    }
    bucket := g.buckets[key]
    if bucket == nil {
        return nil, false, nil
    }
    bucket.refreshed = time.Now()
    if bucket.limit > 0 && bucket.spent+bucket.reserved+req.BudgetTokens > bucket.limit {
        return bucket, false, &BudgetDeniedError{Code: "L3_GLOBAL_BUDGET_EXHAUSTED", Reason: "local token bucket exhausted", SpentTokens: bucket.spent + bucket.reserved, LimitTokens: bucket.limit}
    }
    bucket.reserved += req.BudgetTokens
    if delivery := cmp.Or(req.LocalReservationID, req.RequestID); delivery != "" {
        if bucket.reservations == nil {
            bucket.reservations = make(map[string]reservation)
        }
        bucket.reservations[delivery] = reservation{tokens: req.BudgetTokens}
    }
    return bucket, true, nil
}

func (g *Gate) cacheDecisionLocked(req PreLLMRequest, decision PreLLMDecision) {
    key := budgetKey(req)
    if key == "" {
        return
    }
    bucket := g.buckets[key]
    if bucket == nil {
        if len(g.buckets) >= g.cacheEntries {
            var oldestKey string
            var oldest time.Time
            for candidateKey, candidate := range g.buckets {
                if oldestKey == "" || candidate.refreshed.Before(oldest) {
                    oldestKey = candidateKey
                    oldest = candidate.refreshed
                }
            }
            delete(g.buckets, oldestKey)
        }
        bucket = &budgetBucket{key: key, limit: g.localBudget}
        g.buckets[key] = bucket
    }
    current := int64(0)
    delivery := cmp.Or(req.LocalReservationID, req.RequestID)
    if delivery != "" {
        current = bucket.reservations[delivery].tokens
        delete(bucket.reservations, delivery)
    } else {
        current = req.BudgetTokens
    }
    if decision.LimitTokens > 0 {
        bucket.limit = decision.LimitTokens
    }
    bucket.reserved = max(bucket.reserved-current, 0)
    if req.BudgetTokens > 0 {
        bucket.reserved += req.BudgetTokens
        if delivery != "" {
            if bucket.reservations == nil {
                bucket.reservations = make(map[string]reservation)
            }
            bucket.reservations[delivery] = reservation{tokens: req.BudgetTokens}
        }
    }
    bucket.refreshed = time.Now()
}

func (g *Gate) releaseReservation(req PreLLMRequest) {
    g.mu.Lock()
    defer g.mu.Unlock()
    bucket := g.buckets[budgetKey(req)]
    if bucket == nil {
        return
    }
    tokens := req.BudgetTokens
    if delivery := cmp.Or(req.LocalReservationID, req.RequestID); delivery != "" {
        item, ok := bucket.reservations[delivery]
        if !ok {
            return
        }
        tokens = item.tokens
        delete(bucket.reservations, delivery)
    }
    bucket.reserved = max(bucket.reserved-tokens, 0)
}

func (g *Gate) RecordUsage(usage Usage) {
    g.mu.Lock()
    defer g.mu.Unlock()
    bucket := g.buckets[budgetKey(PreLLMRequest{TenantID: usage.TenantID, SessionID: usage.SessionID, TaskIdentity: usage.TaskIdentity})]
    if bucket == nil {
        return
    }
    reserved := int64(0)
    delivery := cmp.Or(usage.LocalReservationID, usage.RequestID)
    if item, ok := bucket.reservations[delivery]; ok {
        reserved = item.tokens
        delete(bucket.reservations, delivery)
        bucket.reserved -= reserved
    } else if delivery == "" && bucket.reserved > 0 {
        reserved = bucket.reserved
        bucket.reserved = 0
        bucket.reservations = nil
    }
    if reserved < 0 {
        reserved = 0
    }
    bucket.localSpent += usage.MeteredTokens
    if bucket.spent == 0 {
        bucket.spent += usage.MeteredTokens
    } else {
        bucket.spent = max(bucket.spent, bucket.localSpent)
    }
    bucket.refreshed = time.Now()
}

func (g *Gate) CacheLen() int {
    g.mu.Lock()
    defer g.mu.Unlock()
    return len(g.buckets)
}
