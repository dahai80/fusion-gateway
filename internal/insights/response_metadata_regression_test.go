package insights

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestEmptyResponseMetadataDoesNotFabricateSamples(t *testing.T) {
	service := &Service{}
	from := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	meta := service.responseMeta(investigationFor(from, from.Add(time.Hour), "UTC", "hour", PopulationGeneration, InvestigationFilters{}), 0, nil, nil, nil, sourceStatuses(0))
	require.Nil(t, meta.Coverage.LatestSampleAt)
	require.Equal(t, "empty", meta.Sources[0].Status)
	require.NotNil(t, meta.Sources[0].LastSuccessAt)
}
