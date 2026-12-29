package insights

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSQL_EventsAndHardwareMetadataNameTheirActualSources(t *testing.T) {
	ctx, pool, service := newIsolatedInsightsDB(t)
	at := time.Date(2020, 1, 2, 1, 2, 3, 0, time.UTC)
	_, err := pool.Exec(ctx, `INSERT INTO fg_gateway_events (ts, level, event) VALUES ($1, 'info', 'started')`, at)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO fg_hw_samples (ts, sys_mem_ratio, mlx_mem_ratio, swap_page_rate, gpu_util, loaded_models, collection_error) VALUES ($1, 0.5, 0.25, 0, 0.75, 1, false)`, at)
	require.NoError(t, err)

	events, err := service.EventsResponse(ctx, "", "", 10)
	require.NoError(t, err)
	require.Equal(t, "gateway_events", events.Meta.Sources[0].Name)
	require.Equal(t, "current", events.Meta.Sources[0].Status)
	require.NotEqual(t, time.Time{}, events.Meta.Investigation.Window)
	require.NotContains(t, events.Meta.Investigation.Window.From, "0001-01-01")
	windowFrom, err := time.Parse(time.RFC3339, events.Meta.Investigation.Window.From)
	require.NoError(t, err)
	windowTo, err := time.Parse(time.RFC3339, events.Meta.Investigation.Window.To)
	require.NoError(t, err)
	require.WithinDuration(t, windowTo, windowFrom, 24*time.Hour)
	require.True(t, !windowFrom.After(at) && !windowTo.Before(at))
	require.True(t, events.Meta.Coverage.LatestSampleAt.Equal(at))

	hardware, err := service.HWSamplesResponse(ctx, at.Add(-time.Minute).Format(time.RFC3339), at.Add(time.Minute).Format(time.RFC3339), 10)
	require.NoError(t, err)
	require.Equal(t, "hardware", hardware.Meta.Sources[0].Name)
	require.Equal(t, "current", hardware.Meta.Sources[0].Status)
	require.Empty(t, hardware.Meta.Sources[0].Message)
	require.Equal(t, int64(1), hardware.Meta.Coverage.ReturnedRows)
}
