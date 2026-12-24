package main

import (
	"testing"

	"github.com/fusion-gateway/fusion-gateway/internal/persist/pg"
	"github.com/stretchr/testify/require"
)

func TestPersistenceStatsAdapterCopiesSinkCounters(t *testing.T) {
	adapter := sinkPersistenceStats{readStats: func() (int64, int64, int64) {
		return 9, 7, 2
	}}
	first := adapter.SnapshotPersistence()
	require.Equal(t, int64(9), first.Enqueued)
	require.Equal(t, int64(7), first.Written)
	require.Equal(t, int64(2), first.Dropped)
}

func TestPersistenceStatsAdapterWithoutSinkIsUnavailable(t *testing.T) {
	var missing *pg.Sink
	adapter := newSinkPersistenceStats(missing)
	require.Zero(t, adapter.SnapshotPersistence())
}
