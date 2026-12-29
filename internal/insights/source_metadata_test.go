package insights

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSourceStatusesExposeMissingHardwareAndEmptyRequestLogs(t *testing.T) {
	sources := sourceStatuses(5, 0)
	require.Len(t, sources, 2)
	require.Equal(t, "current", sources[0].Status)
	require.Equal(t, "unavailable", sources[1].Status)
	require.Equal(t, "hardware", sources[1].Name)

	sources = sourceStatuses(0, 4)
	require.Equal(t, "empty", sources[0].Status)
	require.Equal(t, "current", sources[1].Status)
	require.Empty(t, sources[1].Message)
}
