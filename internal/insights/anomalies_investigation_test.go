package insights

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func anomalyInvestigation(from, to time.Time) Investigation {
	return Investigation{
		Window: InvestigationWindow{
			From: from.Format(time.RFC3339), To: to.Format(time.RFC3339),
			Timezone: "UTC", Granularity: "minute",
		},
		Population:         PopulationAllRequests,
		AggregationVersion: "v1",
	}
}

func TestAnomalyInvestigationUsesOccurrenceNotDetection(t *testing.T) {
	ctx, pool, service := newIsolatedInsightsDB(t)
	occurrence := time.Date(2026, 12, 1, 0, 1, 30, 0, time.UTC)
	detected := time.Date(2026, 12, 1, 0, 6, 0, 0, time.UTC)
	_, err := pool.Exec(ctx, `
        INSERT INTO fg_anomalies (ts, detected_at, kind, backend, severity, evidence)
        VALUES ($1, $2, 'error_spike', 'mlx-a', 'high', '{}'),
               ($3, $2, 'traffic', 'mlx-a', 'medium', '{}')`,
		occurrence, detected, occurrence.Add(30*time.Second))
	require.NoError(t, err)
	query := AnomalyQuery{Investigation: anomalyInvestigation(
		time.Date(2026, 12, 1, 0, 1, 0, 0, time.UTC),
		time.Date(2026, 12, 1, 0, 2, 0, 0, time.UTC))}
	response, err := service.AnomaliesForInvestigation(ctx, query)
	require.NoError(t, err)
	require.Equal(t, 1, response.Total)
	require.Len(t, response.Anomalies, 1)
	require.Equal(t, "error_spike", response.Anomalies[0].Kind)
	require.NotNil(t, response.Meta.Coverage.TotalRows)
	require.Equal(t, int64(1), *response.Meta.Coverage.TotalRows)
	require.Equal(t, int64(1), response.Meta.Coverage.ReturnedRows)
	require.Contains(t, response.Meta.Coverage.Limitations, "detector_evaluates_completed_buckets_only")
	require.Contains(t, response.Meta.Coverage.Limitations, "current_incomplete_detector_intervals_excluded")

	query.Limit = 500
	response, err = service.AnomaliesForInvestigation(ctx, query)
	require.NoError(t, err)
	require.Equal(t, 1, response.Total)
}

func TestAnomalyInvestigationRejectsInvalidWindow(t *testing.T) {
	ctx, _, service := newIsolatedInsightsDB(t)
	query := AnomalyQuery{}
	_, err := service.AnomaliesForInvestigation(ctx, query)
	require.Error(t, err, "absolute bounds are required for an investigation query")
}

func TestDetectorHealthDoesNotBecomeNoAnomalies(t *testing.T) {
	_, _, service := newIsolatedInsightsDB(t)
	detector := &Detector{svc: service}
	service.detectorHealth = &detector.health
	detector.health.RecordFailure(time.Now().UTC(), errors.New("simulated detector interval error"))
	require.NotEmpty(t, service.DetectorHealth().LastError)
	health := service.DetectorHealth()
	status := detectorSourceStatus(&health)
	require.Contains(t, []string{"partial", "failed"}, status.Status)
	require.NotEqual(t, "current", status.Status)
	require.Equal(t, "anomaly_detector", status.Name)
}
