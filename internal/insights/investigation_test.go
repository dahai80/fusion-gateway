package insights

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestParseInvestigationRejectsAmbiguousAndOversizedInput(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	valid := Investigation{Window: InvestigationWindow{
		From: "2026-12-20T12:00:00Z", To: "2026-12-21T12:00:00Z",
		Timezone: "UTC", Granularity: "hour",
	}, Population: PopulationGeneration, AggregationVersion: "v1"}
	cases := map[string]func(Investigation) Investigation{
		"malformed from": func(in Investigation) Investigation {
			in.Window.From = "2026-12-20 12:00:00"
			return in
		},
		"empty to": func(in Investigation) Investigation {
			in.Window.To = ""
			return in
		},
		"reverse window": func(in Investigation) Investigation {
			in.Window.To = in.Window.From
			return in
		},
		"oversized window": func(in Investigation) Investigation {
			in.Window.From = "2026-11-19T11:59:59Z"
			return in
		},
		"unknown timezone": func(in Investigation) Investigation {
			in.Window.Timezone = "Mars/Olympus"
			return in
		},
		"invalid population": func(in Investigation) Investigation {
			in.Population = "everything"
			return in
		},
		"invalid granularity": func(in Investigation) Investigation {
			in.Window.Granularity = "week"
			return in
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := ParseInvestigation(mutate(valid), now)
			require.Error(t, err)
		})
	}
	parsed, err := ParseInvestigation(valid, now)
	require.NoError(t, err)
	require.Equal(t, "2026-12-20T12:00:00Z", parsed.Window.From)
	require.Empty(t, parsed.Window.Period)

	offset := valid
	offset.Window.Timezone = "-08:00"
	parsed, err = ParseInvestigation(offset, now)
	require.NoError(t, err)
	require.Equal(t, "-08:00", parsed.Window.Timezone)
}

func TestParseInvestigationRejectsPeriodWithExplicitBounds(t *testing.T) {
	_, err := ParseInvestigation(Investigation{Window: InvestigationWindow{
		Period: "24h", From: "2026-12-20T12:00:00Z", To: "2026-12-21T12:00:00Z",
	}}, time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC))
	require.Error(t, err)
}

func TestParseInvestigationRelativePresetResolvesOnce(t *testing.T) {
	raw := Investigation{Window: InvestigationWindow{
		Period: "24h", Timezone: "UTC", Granularity: "hour",
	}, Population: PopulationGeneration}
	first, err := ParseInvestigation(raw, time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	require.Equal(t, "2026-12-20T12:00:00Z", first.Window.From)
	require.Equal(t, "2026-12-21T12:00:00Z", first.Window.To)
	require.Empty(t, first.Window.Period)
	second, err := ParseInvestigation(first, time.Date(2026, 12, 21, 13, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	require.Equal(t, first, second)
}
