// P3b stage 2 (plan §15.5): fg_anomalies read + lifecycle mutations. All
// admin-only; ack/mute audit through the gateway event recorder.
package insights

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"
)

// AnomalyQuery scopes the anomaly list to an investigation window. ts is the
// occurrence bucket, never detected_at: detection lags the bucket by design.
type AnomalyQuery struct {
	Investigation Investigation `json:"investigation"`
	Status        string        `json:"status,omitempty"`
	Kind          string        `json:"kind,omitempty"`
	Backend       string        `json:"backend,omitempty"`
	Limit         int           `json:"limit,omitempty"`
}

// AnomalyResponse carries typed source/coverage metadata so a degraded
// detector can never masquerade as an empty successful result.
type AnomalyResponse struct {
	Anomalies []Anomaly    `json:"anomalies"`
	Total     int          `json:"total"`
	Meta      ResponseMeta `json:"meta"`
}

func detectorSourceStatus(health SourceHealth) SourceStatus {
	snapshot := health.Snapshot()
	status := "current"
	if snapshot.LastError != "" {
		status = "partial"
		if snapshot.LastSuccessAt == nil {
			status = "failed"
		}
	}
	return SourceStatus{
		Name: "anomaly_detector", Status: status,
		LastSuccessAt: snapshot.LastSuccessAt, Message: snapshot.LastError,
	}
}

// AnomaliesForInvestigation filters by occurrence time inside the exact
// absolute window. total counts returned rows; Coverage.TotalRows is the
// unpaginated match count so pagination cannot fake full coverage.
func (s *Service) AnomaliesForInvestigation(ctx context.Context, query AnomalyQuery) (*AnomalyResponse, error) {
	investigation, err := ParseInvestigation(query.Investigation, time.Now())
	if err != nil {
		return nil, err
	}
	limit := query.Limit
	if limit <= 0 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}
	args := []any{investigation.Window.From, investigation.Window.To}
	where := " WHERE ts >= $1 AND ts < $2"
	addExact := func(column, value string) {
		if value == "" {
			return
		}
		args = append(args, value)
		where += fmt.Sprintf(" AND %s = $%d", column, len(args))
	}
	addExact("status", query.Status)
	addExact("kind", query.Kind)
	addExact("backend", query.Backend)
	if investigation.Filters.Backend != "" {
		addExact("backend", investigation.Filters.Backend)
	}
	var total int64
	if err := s.pool.QueryRow(ctx, "SELECT count(*) FROM fg_anomalies"+where, args...).Scan(&total); err != nil {
		slog.Error("anomaly investigation count failed", "error", err)
		return nil, err
	}
	args = append(args, limit)
	rows, err := s.pool.Query(ctx,
		`SELECT id, ts, detected_at, kind, backend, model, severity,
                evidence, status, acked_by, muted_until
         FROM fg_anomalies`+where+
			fmt.Sprintf(" ORDER BY ts DESC, id DESC LIMIT $%d", len(args)), args...)
	if err != nil {
		return nil, fmt.Errorf("anomalies investigation query: %w", err)
	}
	defer rows.Close()
	out := []Anomaly{}
	var earliest, latest *time.Time
	for rows.Next() {
		var a Anomaly
		if err := rows.Scan(&a.ID, &a.TS, &a.DetectedAt, &a.Kind, &a.Backend,
			&a.Model, &a.Severity, &a.Evidence, &a.Status, &a.AckedBy,
			&a.MutedUntil); err != nil {
			return nil, fmt.Errorf("anomalies scan: %w", err)
		}
		out = append(out, a)
		if earliest == nil || a.TS.Before(*earliest) {
			earliest = timePointer(a.TS)
		}
		if latest == nil || a.TS.After(*latest) {
			latest = timePointer(a.TS)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	limitations := []string{"occurrence_bucket_window_not_detection_time", "detector_evaluates_completed_buckets_only", "current_incomplete_detector_intervals_excluded"}
	health := s.DetectorHealth()
	if health.LastError != "" {
		limitations = append(limitations, "detector_interval_failed_stored_rows_may_be_incomplete")
	}
	return &AnomalyResponse{
		Anomalies: out,
		Total:     len(out),
		Meta: ResponseMeta{
			GeneratedAt:   time.Now().UTC(),
			Investigation: investigation,
			Sources:       []SourceStatus{detectorSourceStatus(health)},
			Coverage: BuildCoverage(int64(len(out)), total, int64(len(out)) < total,
				earliest, latest, nil, nil, nil, limitations),
			Metrics: map[string]MetricMeta{},
		},
	}, nil
}

// Anomaly is one fg_anomalies row.
type Anomaly struct {
	ID         int64           `json:"id"`
	TS         time.Time       `json:"ts"`
	DetectedAt time.Time       `json:"detected_at"`
	Kind       string          `json:"kind"`
	Backend    *string         `json:"backend"`
	Model      *string         `json:"model"`
	Severity   string          `json:"severity"`
	Evidence   json.RawMessage `json:"evidence"`
	Status     string          `json:"status"`
	AckedBy    *string         `json:"acked_by"`
	MutedUntil *time.Time      `json:"muted_until"`
}

// Anomalies lists detections, newest first. status/kind/backend are
// exact-match optional filters; limit defaults to 100, caps at 500.
func (s *Service) Anomalies(ctx context.Context, status, kind, backend string, limit int) ([]Anomaly, error) {
	if limit <= 0 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}
	where := ""
	args := []any{}
	if status != "" {
		args = append(args, status)
		where += fmt.Sprintf(" status = $%d AND", len(args))
	}
	if kind != "" {
		args = append(args, kind)
		where += fmt.Sprintf(" kind = $%d AND", len(args))
	}
	if backend != "" {
		args = append(args, backend)
		where += fmt.Sprintf(" backend = $%d AND", len(args))
	}
	if where != "" {
		where = " WHERE" + where
		where = where[:len(where)-4]
	}
	args = append(args, limit)
	q := `SELECT id, ts, detected_at, kind, backend, model, severity,
                 evidence, status, acked_by, muted_until
          FROM fg_anomalies` + where +
		fmt.Sprintf(" ORDER BY ts DESC, id DESC LIMIT $%d", len(args))
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("anomalies query: %w", err)
	}
	defer rows.Close()
	out := []Anomaly{}
	for rows.Next() {
		var a Anomaly
		if err := rows.Scan(&a.ID, &a.TS, &a.DetectedAt, &a.Kind, &a.Backend,
			&a.Model, &a.Severity, &a.Evidence, &a.Status, &a.AckedBy,
			&a.MutedUntil); err != nil {
			return nil, fmt.Errorf("anomalies scan: %w", err)
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// AckAnomaly marks an anomaly handled by `by`. No-op transition when already
// acked; muted/resolved rows are left alone (un-muting via ack would silently
// re-arm a detector the operator suppressed).
func (s *Service) AckAnomaly(ctx context.Context, id int64, by string) (*Anomaly, error) {
	var a Anomaly
	err := s.pool.QueryRow(ctx,
		`UPDATE fg_anomalies
         SET status = 'acked', acked_by = $2
         WHERE id = $1 AND status IN ('open', 'acked')
         RETURNING id, ts, detected_at, kind, backend, model, severity,
                   evidence, status, acked_by, muted_until`,
		id, by).Scan(&a.ID, &a.TS, &a.DetectedAt, &a.Kind, &a.Backend,
		&a.Model, &a.Severity, &a.Evidence, &a.Status, &a.AckedBy, &a.MutedUntil)
	if err != nil {
		return nil, fmt.Errorf("ack anomaly: %w", err)
	}
	return &a, nil
}

// MuteAnomaly suppresses re-detection of the same signature until `until`
// (plan §15.5 屏蔽 N 天). The detector checks muted_until before inserting.
func (s *Service) MuteAnomaly(ctx context.Context, id int64, until time.Time) (*Anomaly, error) {
	var a Anomaly
	err := s.pool.QueryRow(ctx,
		`UPDATE fg_anomalies
         SET status = 'muted', muted_until = $2
         WHERE id = $1 AND status IN ('open', 'acked')
         RETURNING id, ts, detected_at, kind, backend, model, severity,
                   evidence, status, acked_by, muted_until`,
		id, until).Scan(&a.ID, &a.TS, &a.DetectedAt, &a.Kind, &a.Backend,
		&a.Model, &a.Severity, &a.Evidence, &a.Status, &a.AckedBy, &a.MutedUntil)
	if err != nil {
		return nil, fmt.Errorf("mute anomaly: %w", err)
	}
	return &a, nil
}
