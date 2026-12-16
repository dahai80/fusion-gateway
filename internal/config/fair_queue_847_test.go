package config

import (
    "strings"
    "testing"
)

func TestValidateFairQueueEnforcedRequiresSharedRedis(t *testing.T) {
    cfg := DefaultConfig()
    cfg.Routing.FairQueue.Enabled = true
    cfg.Routing.FairQueue.Mode = "enforced"
    err := validate(&cfg)
    if err == nil || !strings.Contains(err.Error(), "fair_queue.redis.addr") {
        t.Fatalf("enforced fair queue without Redis error = %v, want fair_queue.redis.addr", err)
    }
}

func TestValidateFairQueueRejectsBlankRedisAddressAndKeyPrefix(t *testing.T) {
    cfg := DefaultConfig()
    cfg.Routing.FairQueue.Enabled = true
    cfg.Routing.FairQueue.Mode = "enforced"
    cfg.Routing.FairQueue.Redis.Addr = "   "
    cfg.Routing.FairQueue.KeyPrefix = "\t"
    err := validate(&cfg)
    if err == nil || !strings.Contains(err.Error(), "fair_queue.redis.addr") {
        t.Fatalf("blank Redis address error = %v, want fair_queue.redis.addr", err)
    }
    cfg.Routing.FairQueue.Redis.Addr = "127.0.0.1:6379"
    err = validate(&cfg)
    if err == nil || !strings.Contains(err.Error(), "fair_queue.key_prefix") {
        t.Fatalf("blank Redis key prefix error = %v, want fair_queue.key_prefix", err)
    }
}

func TestValidateFairQueueShadowDoesNotRequireRedis(t *testing.T) {
    cfg := DefaultConfig()
    cfg.Routing.FairQueue.Enabled = true
    cfg.Routing.FairQueue.Mode = "shadow"
    if err := validate(&cfg); err != nil {
        t.Fatalf("valid shadow fair queue rejected: %v", err)
    }
}
