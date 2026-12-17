package router

import (
    "context"
    "encoding/json"
    "errors"
    "fmt"
    "log/slog"
    "strconv"
    "strings"
    "time"

    "github.com/redis/go-redis/v9"
)

type fairDispatchCandidate struct {
    Arrival uint64
    Tenant string
    Weight float64
    PromptTokens int64
}

type fairDispatchResult struct {
    Arrival uint64
    Tenant string
    Weight float64
    PromptTokens int64
    ID string
}

type fairRedisWaiterRecord struct {
    ID string `json:"id"`
    Tenant string `json:"tenant"`
    Weight float64 `json:"weight"`
    Prompt int64 `json:"prompt"`
    Deadline int64 `json:"deadline"`
    Arrival uint64 `json:"arrival"`
    LastSeen int64 `json:"last_seen"`
}

var fairRedisSelectScript = redis.NewScript(`
local states = redis.call('HGETALL', KEYS[1])
local by_id = {}
for i = 1, #states, 2 do
    by_id[states[i]] = tonumber(states[i + 1])
end
local best = nil
local best_value = nil
for i = 1, #ARGV, 2 do
    local id = ARGV[i]
    local weight = tonumber(ARGV[i + 1])
    local tokens = by_id[id] or 0
    local normalized = tokens / weight
    if best == nil or normalized < best_value or (normalized == best_value and id < best) then
        best = id
        best_value = normalized
    end
end
return best or ''
`)

var fairRedisLiftScript = redis.NewScript(`
local states = redis.call('HGETALL', KEYS[1])
local by_id = {}
for i = 1, #states, 2 do
    by_id[states[i]] = tonumber(states[i + 1])
end
local minimum = nil
for i = 1, #ARGV, 2 do
    local id = ARGV[i]
    local weight = tonumber(ARGV[i + 1])
    local tokens = by_id[id] or 0
    local normalized = tokens / weight
    if minimum == nil or normalized < minimum then
        minimum = normalized
    end
    redis.call('HSET', KEYS[2], id, weight)
end
if minimum == nil or minimum <= 0 then
    return 0
end
for i = 1, #states, 2 do
    local id = states[i]
    local tokens = tonumber(states[i + 1])
    local weight = tonumber(redis.call('HGET', KEYS[2], id) or '1')
    local remaining = tokens - math.floor(minimum * weight)
    if remaining < 0 then
        remaining = 0
    end
    redis.call('HSET', KEYS[1], id, remaining)
end
return 1
`)

var fairRedisChargeScript = redis.NewScript(`
local exists = redis.call('HEXISTS', KEYS[1], KEYS[2])
local count = redis.call('HLEN', KEYS[1])
if exists == 0 and count >= tonumber(ARGV[3]) then
    return redis.error_reply('fair tenant state capacity reached')
end
redis.call('HSET', KEYS[3], KEYS[2], ARGV[2])
local total = redis.call('HINCRBY', KEYS[1], KEYS[2], ARGV[1])
return total
`)

var fairRedisDispatchScript = redis.NewScript(`
local states = redis.call('HGETALL', KEYS[1])
local by_id = {}
for i = 1, #states, 2 do
    by_id[states[i]] = tonumber(states[i + 1])
end
local candidates = {}
local candidate_count = (#ARGV - 1) / 4
for i = 1, candidate_count * 4, 4 do
    local arrival = tonumber(ARGV[i])
    local id = ARGV[i + 1]
    local weight = tonumber(ARGV[i + 2])
    if candidates[id] == nil then
        candidates[id] = {arrival = arrival, weight = weight, prompt = tonumber(ARGV[i + 3])}
    end
end
local best = nil
local best_value = nil
for id, candidate in pairs(candidates) do
    local normalized = (by_id[id] or 0) / candidate.weight
    if best == nil or normalized < best_value or (normalized == best_value and (candidate.arrival < candidates[best].arrival or (candidate.arrival == candidates[best].arrival and id < best))) then
        best = id
        best_value = normalized
    end
end
if best == nil then
    return redis.error_reply('fair dispatch candidate missing')
end
local exists = redis.call('HEXISTS', KEYS[1], best)
if exists == 0 and redis.call('HLEN', KEYS[1]) >= tonumber(ARGV[#ARGV]) then
    return redis.error_reply('fair tenant state capacity reached')
end
local selected = candidates[best]
redis.call('HSET', KEYS[2], best, selected.weight)
redis.call('HINCRBY', KEYS[1], best, selected.prompt)
return {tostring(selected.arrival), best, tostring(selected.weight), tostring(selected.prompt)}
`)

var fairRedisAcquireScript = redis.NewScript(`
local request_id = ARGV[1]
local tenant = ARGV[2]
local weight = tonumber(ARGV[3])
local prompt = tonumber(ARGV[4])
local timeout_ms = tonumber(ARGV[5])
local max_queue = tonumber(ARGV[6])
local max_tenant_queue = tonumber(ARGV[7])
local max_concurrent = tonumber(ARGV[8])
local max_tenants = tonumber(ARGV[9])
local now = redis.call('TIME')
local now_ms = math.floor(now[1] * 1000 + now[2] / 1000)
if redis.call('HEXISTS', KEYS[3], request_id) == 1 or redis.call('HEXISTS', KEYS[6], request_id) == 1 then
    return {'error', 'fair request id already exists', ''}
end
local active_count = redis.call('HLEN', KEYS[3])
local queued = redis.call('ZCARD', KEYS[1])
if active_count < max_concurrent and queued == 0 then
    if prompt > 0 and redis.call('HEXISTS', KEYS[4], tenant) == 0 and redis.call('HLEN', KEYS[4]) >= max_tenants then
        return {'error', 'fair tenant state capacity reached', ''}
    end
    redis.call('HSET', KEYS[5], tenant, weight)
    if prompt > 0 then
        redis.call('HINCRBY', KEYS[4], tenant, prompt)
    end
    local record = cjson.encode({tenant=tenant, last_seen=now_ms})
    redis.call('HSET', KEYS[3], request_id, record)
    return {'active', request_id, tenant}
end
if queued >= max_queue then
    return {'error', 'fair queue global capacity reached', ''}
end
local tenant_queued = 0
local records = redis.call('HVALS', KEYS[6])
for _, record in ipairs(records) do
    local decoded = cjson.decode(record)
    if decoded.tenant == tenant then
        tenant_queued = tenant_queued + 1
    end
end
if tenant_queued >= max_tenant_queue then
    return {'error', 'fair queue tenant capacity reached', ''}
end
local arrival = redis.call('INCR', KEYS[7])
local record = cjson.encode({id=request_id, tenant=tenant, weight=weight, prompt=prompt, deadline=now_ms+timeout_ms, arrival=arrival, last_seen=now_ms})
redis.call('ZADD', KEYS[1], arrival, request_id)
redis.call('HSET', KEYS[6], request_id, record)
return {'queued', tostring(arrival), tenant}
`)

var fairRedisReleaseScript = redis.NewScript(`
local request_id = ARGV[1]
local max_concurrent = tonumber(ARGV[2])
local max_tenants = tonumber(ARGV[3])
local now = redis.call('TIME')
local now_ms = math.floor(now[1] * 1000 + now[2] / 1000)
if request_id ~= '' then
    redis.call('HDEL', KEYS[3], request_id)
end
local waiters = redis.call('HGETALL', KEYS[6])
local live = {}
local tenant_count = {}
for i = 1, #waiters, 2 do
    local id = waiters[i]
    local decoded = cjson.decode(waiters[i + 1])
    if decoded.deadline > now_ms then
        local entry = {id=id, arrival=tonumber(decoded.arrival), record=decoded}
        table.insert(live, entry)
        tenant_count[decoded.tenant] = (tenant_count[decoded.tenant] or 0) + 1
    else
        redis.call('HDEL', KEYS[6], id)
        redis.call('ZREM', KEYS[1], id)
    end
end
table.sort(live, function(a, b) return a.arrival < b.arrival end)
local dispatched = {}
local active_count = redis.call('HLEN', KEYS[3])
local idle_candidates = {}
while active_count < max_concurrent and #live > 0 do
    local best_index = nil
    local best_value = nil
    for index, entry in ipairs(live) do
        local decoded = entry.record
        local weight = tonumber(decoded.weight)
        local debt = tonumber(redis.call('HGET', KEYS[4], decoded.tenant) or '0')
        local normalized = debt / weight
        if best_index == nil or normalized < best_value or (normalized == best_value and entry.arrival < live[best_index].arrival) then
            best_index = index
            best_value = normalized
        end
    end
    local entry = table.remove(live, best_index)
    local decoded = entry.record
    local tenant = decoded.tenant
    if tonumber(decoded.prompt) > 0 and redis.call('HEXISTS', KEYS[4], tenant) == 0 and redis.call('HLEN', KEYS[4]) >= max_tenants then
        redis.call('HDEL', KEYS[6], entry.id)
        redis.call('ZREM', KEYS[1], entry.id)
    else
        redis.call('HSET', KEYS[5], tenant, decoded.weight)
        if tonumber(decoded.prompt) > 0 then
            redis.call('HINCRBY', KEYS[4], tenant, decoded.prompt)
        end
        local active_record = cjson.encode({tenant=tenant, last_seen=now_ms})
        redis.call('HSET', KEYS[3], entry.id, active_record)
        redis.call('HDEL', KEYS[6], entry.id)
        redis.call('ZREM', KEYS[1], entry.id)
        active_count = active_count + 1
        tenant_count[tenant] = tenant_count[tenant] - 1
        table.insert(dispatched, {entry.id, tostring(entry.arrival), tenant, tostring(decoded.weight), tostring(decoded.prompt)})
    end
end
for tenant, count in pairs(tenant_count) do
    if count > 0 then
        local record = live[1]
        for _, entry in ipairs(live) do
            if entry.record.tenant == tenant then
                record = entry
                break
            end
        end
        if record ~= nil then
            table.insert(idle_candidates, tenant)
            table.insert(idle_candidates, tostring(record.record.weight))
        end
    end
end
local minimum = nil
for i = 1, #idle_candidates, 2 do
    local tenant = idle_candidates[i]
    local weight = tonumber(idle_candidates[i + 1])
    local debt = tonumber(redis.call('HGET', KEYS[4], tenant) or '0')
    local normalized = debt / weight
    if minimum == nil or normalized < minimum then
        minimum = normalized
    end
end
if minimum ~= nil and minimum < 0 then
    local debts = redis.call('HGETALL', KEYS[4])
    for i = 1, #debts, 2 do
        local tenant = debts[i]
        local weight = tonumber(redis.call('HGET', KEYS[5], tenant) or '1')
        redis.call('HSET', KEYS[4], tenant, tonumber(debts[i + 1]) - math.floor(minimum * weight))
    end
end
return dispatched
`)

var fairRedisCancelScript = redis.NewScript(`
local request_id = ARGV[1]
local record = redis.call('HGET', KEYS[1], request_id)
if not record then
    return 0
end
redis.call('HDEL', KEYS[1], request_id)
redis.call('ZREM', KEYS[2], request_id)
return 1
`)

var fairRedisClaimScript = redis.NewScript(`
local request_id = ARGV[1]
if redis.call('HEXISTS', KEYS[1], request_id) == 1 then
    return 1
end
return 0
`)

var fairRedisExpireScript = redis.NewScript(`
local now = redis.call('TIME')
local now_ms = math.floor(now[1] * 1000 + now[2] / 1000)
local waiters = redis.call('HGETALL', KEYS[2])
local expired = 0
for i = 1, #waiters, 2 do
    local id = waiters[i]
    local decoded = cjson.decode(waiters[i + 1])
    if decoded.deadline <= now_ms then
        redis.call('HDEL', KEYS[2], id)
        redis.call('ZREM', KEYS[1], id)
        expired = expired + 1
    end
end
local active_tenants = {}
local active = redis.call('HVALS', KEYS[5])
for _, record in ipairs(active) do
    local decoded = cjson.decode(record)
    active_tenants[decoded.tenant] = true
end
local queued_tenants = {}
local remaining = redis.call('HVALS', KEYS[2])
for _, record in ipairs(remaining) do
    local decoded = cjson.decode(record)
    queued_tenants[decoded.tenant] = true
end
-- No per-tick debt forgiveness for competing tenants (#864): subtracting the
-- minimum normalized debt every maintenance tick collapses the deficit signal
-- that weighted fair selection depends on, pinning the current winner at ~0
-- and starving low-weight tenants under sustained backlog. Active and queued
-- tenants keep their accumulated debt; pure deficit comparison drives dispatch
-- order. Dormant tenants (neither active nor queued) still decay toward zero
-- so stale debt does not penalize a tenant that returns after idling.
local minimum = nil
for tenant, _ in pairs(active_tenants) do
    local weight = tonumber(redis.call('HGET', KEYS[6], tenant) or '1')
    local debt = tonumber(redis.call('HGET', KEYS[4], tenant) or '0')
    local normalized = debt / weight
    if minimum == nil or normalized < minimum then
        minimum = normalized
    end
end
for tenant, _ in pairs(queued_tenants) do
    local weight = tonumber(redis.call('HGET', KEYS[6], tenant) or '1')
    local debt = tonumber(redis.call('HGET', KEYS[4], tenant) or '0')
    local normalized = debt / weight
    if minimum == nil or normalized < minimum then
        minimum = normalized
    end
end
if minimum ~= nil and minimum > 0 then
    local debts = redis.call('HGETALL', KEYS[4])
    for i = 1, #debts, 2 do
        local tenant = debts[i]
        if not active_tenants[tenant] and not queued_tenants[tenant] then
            local weight = tonumber(redis.call('HGET', KEYS[6], tenant) or '1')
            local remaining_debt = tonumber(debts[i + 1]) - math.floor(minimum * weight)
            if remaining_debt < 0 then
                remaining_debt = 0
            end
            redis.call('HSET', KEYS[4], tenant, remaining_debt)
        end
    end
end
local debts = redis.call('HGETALL', KEYS[4])
for i = 1, #debts, 2 do
    local tenant = debts[i]
    if tonumber(debts[i + 1]) <= 0 and not active_tenants[tenant] and not queued_tenants[tenant] then
        redis.call('HDEL', KEYS[4], tenant)
        redis.call('HDEL', KEYS[6], tenant)
    end
end
return expired
`)

type fairRedisWaiter struct {
    ID string
    Arrival uint64
    Tenant string
}

type fairRedisLedger struct {
    client redis.UniversalClient
    key string
    maxTenants int
    identity *fairMemoryLedger
    shadow *fairMemoryLedger
}

func newFairRedisLedger(client redis.UniversalClient, key string, maxTenants int) *fairRedisLedger {
    if maxTenants <= 0 {
        maxTenants = 4096
    }
    ledger := &fairRedisLedger{client: client, key: key + ":tokens", maxTenants: maxTenants, identity: newFairMemoryLedger(), shadow: newFairMemoryLedger()}
    ledger.identity.maxTenants = maxTenants
    slog.Info("shared fair dispatch ledger constructed", "key", key, "max_tenants", maxTenants)
    return ledger
}

func (l *fairRedisLedger) prefix() string {
    return strings.TrimSuffix(l.key, ":tokens")
}

func (l *fairRedisLedger) keys() []string {
    prefix := l.prefix()
    return []string{prefix + ":queue", prefix + ":tenant_queue", prefix + ":active", l.key, l.key + ":weights", prefix + ":waiters", prefix + ":arrival"}
}

func (l *fairRedisLedger) canonicalFairTenant(id string) string {
    return l.identity.canonicalFairTenant(id)
}

func (l *fairRedisLedger) selectFairTenant(ctx context.Context, candidates []fairTenant) (string, error) {
    if len(candidates) == 0 {
        return "", nil
    }
    args := make([]interface{}, 0, len(candidates)*2)
    for _, candidate := range candidates {
        weight := candidate.Weight
        if weight <= 0 {
            weight = 1
        }
        args = append(args, l.canonicalFairTenant(candidate.ID), weight)
    }
    selected, err := fairRedisSelectScript.Run(ctx, l.client, []string{l.key}, args...).Text()
    if err != nil {
        return "", fmt.Errorf("shared fair selection: %w", err)
    }
    if selected == "" {
        return "", ErrFairAccountingUnavailable
    }
    return selected, nil
}

func (l *fairRedisLedger) chargeFairTokens(ctx context.Context, id string, tokens int64, weight float64) error {
    if tokens < 0 {
        return nil
    }
    if weight <= 0 {
        weight = 1
    }
    canonical := l.canonicalFairTenant(id)
    _, err := fairRedisChargeScript.Run(ctx, l.client, []string{l.key, canonical, l.key + ":weights"}, tokens, weight, l.maxTenants).Int64()
    if err != nil {
        return fmt.Errorf("shared fair token charge: %w", err)
    }
    return nil
}

func (l *fairRedisLedger) liftFairIdle(ctx context.Context, candidates []fairTenant) error {
    if len(candidates) == 0 {
        return nil
    }
    args := make([]interface{}, 0, len(candidates)*2)
    for _, candidate := range candidates {
        weight := candidate.Weight
        if weight <= 0 {
            weight = 1
        }
        canonical := l.canonicalFairTenant(candidate.ID)
        args = append(args, canonical, weight)
    }
    if _, err := fairRedisLiftScript.Run(ctx, l.client, []string{l.key, l.key + ":weights"}, args...).Result(); err != nil {
        return fmt.Errorf("shared fair idle return: %w", err)
    }
    return nil
}

func (l *fairRedisLedger) dispatchFairTenant(ctx context.Context, candidates []fairDispatchCandidate) (fairDispatchResult, error) {
    if len(candidates) == 0 {
        return fairDispatchResult{}, ErrFairAccountingUnavailable
    }
    args := make([]interface{}, 0, len(candidates)*4+1)
    for _, candidate := range candidates {
        weight := candidate.Weight
        if weight <= 0 {
            weight = 1
        }
        prompt := candidate.PromptTokens
        if prompt < 0 {
            prompt = 0
        }
        args = append(args, strconv.FormatUint(candidate.Arrival, 10), l.canonicalFairTenant(candidate.Tenant), strconv.FormatFloat(weight, 'g', -1, 64), prompt)
    }
    args = append(args, l.maxTenants)
    raw, err := fairRedisDispatchScript.Run(ctx, l.client, []string{l.key, l.key + ":weights"}, args...).StringSlice()
    if err != nil {
        return fairDispatchResult{}, fmt.Errorf("shared fair atomic dispatch: %w", err)
    }
    if len(raw) != 4 {
        return fairDispatchResult{}, fmt.Errorf("%w: malformed dispatch result", ErrFairAccountingUnavailable)
    }
    arrival, err := strconv.ParseUint(raw[0], 10, 64)
    if err != nil {
        return fairDispatchResult{}, fmt.Errorf("%w: invalid dispatch arrival", ErrFairAccountingUnavailable)
    }
    weight, err := strconv.ParseFloat(raw[2], 64)
    if err != nil {
        return fairDispatchResult{}, fmt.Errorf("%w: invalid dispatch weight", ErrFairAccountingUnavailable)
    }
    prompt, err := strconv.ParseInt(raw[3], 10, 64)
    if err != nil {
        return fairDispatchResult{}, fmt.Errorf("%w: invalid dispatch prompt", ErrFairAccountingUnavailable)
    }
    return fairDispatchResult{Arrival: arrival, Tenant: raw[1], Weight: weight, PromptTokens: prompt}, nil
}

func (l *fairRedisLedger) fairAccountingHealth(ctx context.Context) error {
    if err := l.client.Ping(ctx).Err(); err != nil {
        return fmt.Errorf("%w: %v", ErrFairAccountingUnavailable, err)
    }
    return nil
}

func (l *fairRedisLedger) tokens(id string) int64 {
    value, err := l.client.HGet(context.Background(), l.key, l.canonicalFairTenant(id)).Result()
    if errors.Is(err, redis.Nil) {
        return 0
    }
    if err != nil {
        slog.Error("shared fair token read failed", "error", err, "key", l.key, "tenant", l.canonicalFairTenant(id))
        return 0
    }
    tokens, err := strconv.ParseInt(value, 10, 64)
    if err != nil {
        slog.Error("shared fair token value invalid", "error", err)
        return 0
    }
    return tokens
}

func (l *fairRedisLedger) Close() error {
    if closer, ok := l.client.(interface{ Close() error }); ok {
        return closer.Close()
    }
    return nil
}

func (l *fairRedisLedger) acquire(ctx context.Context, tenant string, weight float64, prompt int64, options fairQueueOptions) (fairRedisWaiter, bool, error) {
    if weight <= 0 {
        weight = 1
    }
    if prompt < 0 {
        prompt = 0
    }
    requestID := newFairRequestID()
    raw, err := fairRedisAcquireScript.Run(ctx, l.client, l.keys(), requestID, tenant, weight, prompt, options.QueueTimeout.Milliseconds(), options.MaxQueue, options.MaxPerTenant, options.MaxConcurrent, l.maxTenants).StringSlice()
    if err != nil {
        return fairRedisWaiter{}, false, fmt.Errorf("%w: %v", ErrFairAccountingUnavailable, err)
    }
    if len(raw) < 2 {
        return fairRedisWaiter{}, false, ErrFairAccountingUnavailable
    }
    switch raw[0] {
    case "active":
        return fairRedisWaiter{ID: requestID, Tenant: tenant}, true, nil
    case "queued":
        arrival, parseErr := strconv.ParseUint(raw[1], 10, 64)
        if parseErr != nil {
            return fairRedisWaiter{}, false, fmt.Errorf("%w: invalid arrival", ErrFairAccountingUnavailable)
        }
        return fairRedisWaiter{ID: requestID, Arrival: arrival, Tenant: tenant}, false, nil
    case "error":
        if strings.Contains(raw[1], "global") {
            return fairRedisWaiter{}, false, ErrFairQueueFull
        }
        if strings.Contains(raw[1], "tenant capacity") {
            return fairRedisWaiter{}, false, ErrFairTenantQueueFull
        }
        return fairRedisWaiter{}, false, fmt.Errorf("%w: %s", ErrFairAccountingUnavailable, raw[1])
    default:
        return fairRedisWaiter{}, false, ErrFairAccountingUnavailable
    }
}

func (l *fairRedisLedger) claim(ctx context.Context, waiter fairRedisWaiter) error {
    result, err := fairRedisClaimScript.Run(ctx, l.client, []string{l.prefix() + ":active"}, waiter.ID).Int()
    if err != nil {
        return fmt.Errorf("%w: %v", ErrFairAccountingUnavailable, err)
    }
    if result != 1 {
        return errFairWaiterNotReady
    }
    return nil
}

func (l *fairRedisLedger) release(ctx context.Context, requestID string, maxConcurrent int) ([]fairRedisWaiter, error) {
    raw, err := fairRedisReleaseScript.Run(ctx, l.client, l.keys(), requestID, maxConcurrent, l.maxTenants).Result()
    if err != nil {
        return nil, fmt.Errorf("%w: %v", ErrFairAccountingUnavailable, err)
    }
    entries, ok := raw.([]any)
    if !ok {
        return nil, fmt.Errorf("%w: malformed release result", ErrFairAccountingUnavailable)
    }
    result := make([]fairRedisWaiter, 0, len(entries))
    for _, item := range entries {
        values, ok := item.([]any)
        if !ok || len(values) != 5 {
            return nil, fmt.Errorf("%w: malformed release entry", ErrFairAccountingUnavailable)
        }
        id, _ := values[0].(string)
        arrivalText, _ := values[1].(string)
        tenant, _ := values[2].(string)
        arrival, parseErr := strconv.ParseUint(arrivalText, 10, 64)
        if parseErr != nil {
            return nil, fmt.Errorf("%w: invalid release arrival", ErrFairAccountingUnavailable)
        }
        result = append(result, fairRedisWaiter{ID: id, Arrival: arrival, Tenant: tenant})
    }
    return result, nil
}

func (l *fairRedisLedger) cancel(ctx context.Context, waiter fairRedisWaiter) (bool, error) {
    result, err := fairRedisCancelScript.Run(ctx, l.client, []string{l.prefix() + ":waiters", l.prefix() + ":queue"}, waiter.ID).Int()
    if err != nil {
        return false, fmt.Errorf("%w: %v", ErrFairAccountingUnavailable, err)
    }
    return result == 1, nil
}

func (l *fairRedisLedger) waiters(ctx context.Context) (int, error) {
    count, err := l.client.ZCard(ctx, l.prefix()+":queue").Result()
    return int(count), err
}

func (l *fairRedisLedger) occupied(ctx context.Context) (int, error) {
    count, err := l.client.HLen(ctx, l.prefix()+":active").Result()
    return int(count), err
}

func (l *fairRedisLedger) expire(ctx context.Context, _ time.Duration) error {
    if _, err := fairRedisExpireScript.Run(ctx, l.client, []string{l.prefix() + ":queue", l.prefix() + ":waiters", l.prefix() + ":tenant_queue", l.key, l.prefix() + ":active", l.key + ":weights"}).Result(); err != nil {
        return fmt.Errorf("shared fair expiry: %w", err)
    }
    return nil
}

func (l *fairRedisLedger) expireIdle(ctx context.Context, ttl time.Duration) error {
    return l.expire(ctx, ttl)
}

func (l *fairRedisLedger) waiterRecord(ctx context.Context, requestID string) (*fairRedisWaiterRecord, error) {
    value, err := l.client.HGet(ctx, l.prefix()+":waiters", requestID).Result()
    if err != nil {
        return nil, err
    }
    var record fairRedisWaiterRecord
    if err := json.Unmarshal([]byte(value), &record); err != nil {
        return nil, err
    }
    return &record, nil
}
