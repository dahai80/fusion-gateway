package config

import (
    "os"
    "path/filepath"
    "strings"
    "time"
)

type HarnessConfig struct {
    Enabled      bool          `mapstructure:"enabled"`
    SocketPath   string        `mapstructure:"socket_path"`
    WALDir       string        `mapstructure:"wal_dir"`
    Timeout      time.Duration `mapstructure:"timeout"`
    CacheEntries int           `mapstructure:"cache_entries"`
    MaxQueue     int           `mapstructure:"max_queue"`
    MaxRecords   int           `mapstructure:"max_records"`
    MaxBytes     int64         `mapstructure:"max_bytes"`
    BatchSize    int           `mapstructure:"batch_size"`
    MaxRetries   int           `mapstructure:"max_retries"`
    RetryBackoff time.Duration `mapstructure:"retry_backoff"`
    WriteTimeout time.Duration `mapstructure:"write_timeout"`
}

func ValidateHarness(cfg *Config) error {
    harness := &cfg.Routing.Harness
    if !harness.Enabled {
        return nil
    }
    home, err := os.UserHomeDir()
    if err != nil {
        return err
    }
    fusionHome := os.Getenv("FUSION_HOME")
    if fusionHome == "" {
        fusionHome = filepath.Join(home, ".fusion")
    }
    if harness.SocketPath == "" {
        harness.SocketPath = filepath.Join(fusionHome, "run", "harness.sock")
    }
    if harness.Timeout <= 0 || harness.Timeout > 50*time.Millisecond {
        harness.Timeout = 50 * time.Millisecond
    }
    if harness.WALDir == "" {
        harness.WALDir = filepath.Join(home, ".fusion-gateway", "harness-wal")
    }
    if strings.HasPrefix(harness.SocketPath, "~/") {
        harness.SocketPath = filepath.Join(home, strings.TrimPrefix(harness.SocketPath, "~/"))
    }
    if strings.HasPrefix(harness.WALDir, "~/") {
        harness.WALDir = filepath.Join(home, strings.TrimPrefix(harness.WALDir, "~/"))
    }
    if harness.CacheEntries <= 0 {
        harness.CacheEntries = 1024
    }
    if harness.MaxQueue <= 0 {
        harness.MaxQueue = 1024
    }
    if harness.MaxRecords <= 0 {
        harness.MaxRecords = 4096
    }
    if harness.MaxBytes <= 0 {
        harness.MaxBytes = 64 << 20
    }
    if harness.BatchSize <= 0 {
        harness.BatchSize = 32
    }
    if harness.MaxRetries <= 0 {
        harness.MaxRetries = 8
    }
    if harness.RetryBackoff <= 0 {
        harness.RetryBackoff = 250 * time.Millisecond
    }
    if harness.WriteTimeout <= 0 {
        harness.WriteTimeout = 300 * time.Millisecond
    }
    return nil
}
