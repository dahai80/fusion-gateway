package harness

import (
    "context"
    "log/slog"
    "reflect"
    "sync"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
)

type Manager struct {
    mu      sync.RWMutex
    cfg     config.HarnessConfig
    gate    *Gate
    spool   *Spool
    initErr error
}

func NewManager() *Manager {
    return &Manager{}
}

func (m *Manager) Configure(cfg config.HarnessConfig) error {
    m.mu.Lock()
    if reflect.DeepEqual(m.cfg, cfg) {
        m.mu.Unlock()
        return nil
    }
    var gate *Gate
    var spool *Spool
    var err error
    oldGate, oldSpool := m.gate, m.spool
    if cfg.Enabled && oldSpool != nil && oldSpool.cfg.Dir == cfg.WALDir {
        oldSpool.Close()
        oldSpool = nil
        m.spool = nil
    }
    if cfg.Enabled {
        spool, err = NewSpool(SpoolConfig{
            SocketPath: cfg.SocketPath, Dir: cfg.WALDir, MaxQueue: cfg.MaxQueue,
            MaxRecords: cfg.MaxRecords, MaxBytes: cfg.MaxBytes, BatchSize: cfg.BatchSize,
            MaxRetries: cfg.MaxRetries, RetryBackoff: cfg.RetryBackoff, WriteTimeout: cfg.WriteTimeout,
        })
        if err == nil {
            gate = NewGate(GateConfig{SocketPath: cfg.SocketPath, Timeout: cfg.Timeout, CacheEntries: cfg.CacheEntries})
            spool.Start(context.Background())
        }
    }
    m.cfg = cfg
    m.gate, m.spool, m.initErr = gate, spool, err
    m.mu.Unlock()
    if oldSpool != nil {
        oldSpool.Close()
    }
    if oldGate != nil {
        _ = oldGate.Close()
    }
    if err != nil {
        slog.Error("harness hooks initialization failed", "error", err)
        return err
    }
    if cfg.Enabled {
        slog.Info("harness hooks enabled", "socket_path", cfg.SocketPath, "wal_dir", cfg.WALDir, "max_queue", cfg.MaxQueue, "max_records", cfg.MaxRecords, "max_bytes", cfg.MaxBytes)
    } else {
        slog.Info("harness hooks disabled")
    }
    return nil
}

func (m *Manager) PreLLM(ctx context.Context, req PreLLMRequest) (PreLLMDecision, error) {
    m.mu.RLock()
    defer m.mu.RUnlock()
    if !m.cfg.Enabled {
        return PreLLMDecision{Proceed: true}, nil
    }
    if m.initErr != nil || m.gate == nil {
        if req.HighRisk {
            return PreLLMDecision{}, ErrFailClosed
        }
        return PreLLMDecision{Proceed: true}, nil
    }
    return m.gate.Check(ctx, req)
}

func (m *Manager) PostLLM(event PostLLMEvent) bool {
    m.mu.RLock()
    defer m.mu.RUnlock()
    if !m.cfg.Enabled || m.spool == nil {
        return false
    }
    return m.spool.Enqueue(event)
}

func (m *Manager) RecordUsage(usage Usage) {
    m.mu.RLock()
    defer m.mu.RUnlock()
    if m.gate != nil {
        m.gate.RecordUsage(usage)
    }
}

func (m *Manager) Close() {
    m.mu.Lock()
    gate, spool := m.gate, m.spool
    m.gate, m.spool = nil, nil
    m.cfg = config.HarnessConfig{}
    m.mu.Unlock()
    if spool != nil {
        spool.Close()
    }
    if gate != nil {
        _ = gate.Close()
    }
}
