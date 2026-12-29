package insights

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestBuildCoverageLabelsProcessLifetimeCounters(t *testing.T) {
	earliest := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	latest := earliest.Add(2 * time.Hour)
	watermark := latest.Add(time.Minute)
	total := int64(18)
	coverage := BuildCoverage(10, total, true, &earliest, &latest, &watermark,
		&PersistenceSnapshot{Enqueued: 12, Written: 10, Dropped: 2}, nil, nil)
	require.Equal(t, int64(10), coverage.ReturnedRows)
	require.Equal(t, &total, coverage.TotalRows)
	require.True(t, coverage.Truncated)
	require.Equal(t, &earliest, coverage.EarliestSampleAt)
	require.Equal(t, &latest, coverage.LatestSampleAt)
	require.Equal(t, &watermark, coverage.LatestPersistedAt)
	require.Equal(t, int64(12), *coverage.PersistenceEnqueued)
	require.Equal(t, int64(10), *coverage.PersistenceWritten)
	require.Equal(t, int64(2), *coverage.PersistenceDropped)
	require.Equal(t, []string{"process_lifetime_not_historical_window_coverage"}, coverage.Limitations)
}

func TestSourceHealthRecordsPartialFailure(t *testing.T) {
	var health SourceHealth
	first := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	health.RecordSuccess(first)
	health.RecordSuccess(first.Add(time.Minute))
	health.RecordFailure(first.Add(2*time.Minute), errors.New("collector failed"))
	snapshot := health.Snapshot()
	require.NotNil(t, snapshot.LastSuccessAt)
	require.Equal(t, int64(2), snapshot.CompletedIntervals)
	require.Equal(t, int64(1), snapshot.FailedIntervals)
	require.Equal(t, "collector failed", snapshot.LastError)
	health.RecordSuccess(first.Add(3 * time.Minute))
	snapshot = health.Snapshot()
	require.Empty(t, snapshot.LastError)
	require.Equal(t, int64(3), snapshot.CompletedIntervals)
	require.Equal(t, int64(1), snapshot.FailedIntervals)
}

func TestSnapshotPersistenceWithoutProviderIsUnavailable(t *testing.T) {
	service := &Service{}
	snapshot, ok := service.SnapshotPersistence()
	require.False(t, ok)
	require.Equal(t, PersistenceSnapshot{}, snapshot)
	service.SetPersistenceStats(nil)
	_, ok = service.SnapshotPersistence()
	require.False(t, ok)
}
