// #752 R3 read side: speculative-decode telemetry visibility — the latest
// fg_hw_samples rows carrying dspark_serve_/inkling2_serve_ series, so
// local-spec effectiveness is observable next to cloud costs.
package insights

import (
    "context"
    "encoding/json"
    "fmt"
    "time"
)

// SpecSample is one fg_hw_samples row that carried spec-decode metrics.
type SpecSample struct {
    TS          time.Time          `json:"ts"`
    SpecMetrics map[string]float64 `json:"spec_metrics"`
}

// SpecSamples returns up to limit (default 60, cap 720 = 6h at 30s cadence)
// newest samples with non-null spec_metrics, newest first.
func (s *Service) SpecSamples(ctx context.Context, limit int) ([]SpecSample, error) {
    if limit <= 0 {
        limit = 60
    }
    if limit > 720 {
        limit = 720
    }
    rows, err := s.pool.Query(ctx, `
        SELECT ts, spec_metrics
        FROM fg_hw_samples
        WHERE spec_metrics IS NOT NULL
        ORDER BY ts DESC
        LIMIT $1`, limit)
    if err != nil {
        return nil, fmt.Errorf("spec samples query: %w", err)
    }
    defer rows.Close()
    out := []SpecSample{}
    for rows.Next() {
        var sm SpecSample
        var raw []byte
        if err := rows.Scan(&sm.TS, &raw); err != nil {
            return nil, fmt.Errorf("spec samples scan: %w", err)
        }
        if err := json.Unmarshal(raw, &sm.SpecMetrics); err != nil {
            return nil, fmt.Errorf("spec samples unmarshal: %w", err)
        }
        out = append(out, sm)
    }
    return out, rows.Err()
}
