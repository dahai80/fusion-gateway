package insights

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func hardwareInvestigation(from, to time.Time) Investigation {
	return Investigation{
		Window: InvestigationWindow{
			From: from.Format(time.RFC3339), To: to.Format(time.RFC3339),
			Timezone: "America/New_York", Granularity: "hour",
		},
		Population: PopulationAllRequests, AggregationVersion: "v1",
	}
}

func TestHardwareCoverage_CappedPrefixRetainsCollectionGaps(t *testing.T) {
	ctx, pool, svc := newIsolatedInsightsDB(t)
	from := time.Date(2026, 3, 8, 0, 0, 0, 0, time.UTC)
	for minute := 0; minute < 4; minute++ {
		_, err := pool.Exec(ctx,
			`INSERT INTO fg_hw_samples (ts, sys_mem_ratio, mlx_mem_ratio, swap_page_rate, gpu_util, loaded_models, collection_error)
             VALUES ($1, 0.5, 0.4, 0, 0.2, 1, $2)`, from.Add(time.Duration(minute)*time.Minute), minute == 2)
		require.NoError(t, err)
	}
	response, err := svc.HWSamplesForInvestigation(ctx, hardwareInvestigation(from, from.Add(4*time.Minute)), 2)
	require.NoError(t, err)
	require.Len(t, response.Samples, 2)
	require.Equal(t, from, response.Samples[0].TS)
	require.Equal(t, from.Add(time.Minute), response.Samples[1].TS)
	require.Equal(t, int64(2), response.Meta.Coverage.ReturnedRows)
	require.NotNil(t, response.Meta.Coverage.TotalRows)
	require.Equal(t, int64(4), *response.Meta.Coverage.TotalRows)
	require.True(t, response.Meta.Coverage.Truncated)
	require.Equal(t, from, *response.Meta.Coverage.EarliestSampleAt)
	require.Equal(t, from.Add(time.Minute), *response.Meta.Coverage.LatestSampleAt)
	require.Contains(t, response.Meta.Coverage.Limitations, "hardware samples are the oldest capped prefix; later samples are omitted")
	require.Equal(t, int64(1), response.Meta.Coverage.CollectionErrorIntervals)
	require.Len(t, response.CollectionErrors, 1)
	require.Equal(t, from.Add(2*time.Minute), response.CollectionErrors[0].From)
	require.Equal(t, "current", response.Meta.Sources[0].Status)
}

func TestHardwareCoverage_EmptySuccess(t *testing.T) {
	ctx, _, svc := newIsolatedInsightsDB(t)
	from := time.Date(2026, 3, 8, 0, 0, 0, 0, time.UTC)
	response, err := svc.HWSamplesForInvestigation(ctx, hardwareInvestigation(from, from.Add(time.Minute)), 2)
	require.NoError(t, err)
	require.Empty(t, response.Samples)
	require.Equal(t, "empty", response.Meta.Sources[0].Status)
	require.False(t, response.Meta.Coverage.Truncated)
	require.Equal(t, int64(0), *response.Meta.Coverage.TotalRows)
	require.Empty(t, response.CollectionErrors)
}

func TestHardwareCoverage_QueryFailureIsNotEmptyCurrent(t *testing.T) {
	ctx, pool, svc := newIsolatedInsightsDB(t)
	from := time.Date(2026, 3, 8, 0, 0, 0, 0, time.UTC)
	_, err := pool.Exec(ctx, "DROP TABLE fg_hw_samples")
	require.NoError(t, err)
	response, err := svc.HWSamplesForInvestigation(ctx, hardwareInvestigation(from, from.Add(time.Minute)), 2)
	require.Error(t, err)
	require.NotNil(t, response)
	require.Equal(t, "failed", response.Meta.Sources[0].Status)
	require.NotEqual(t, "current", response.Meta.Sources[0].Status)
}

type failingReportSections struct {
	svc        *Service
	failTotals bool
}

func (f *failingReportSections) fetchTotals(ctx context.Context, from, to time.Time) (totalsRow, error) {
	if f.failTotals {
		return totalsRow{}, errors.New("statement timeout")
	}
	return f.svc.fetchTotals(ctx, from, to)
}

func (f *failingReportSections) fetchWorstModels(ctx context.Context, from, to time.Time) ([]worstModelRow, error) {
	return nil, errors.New("statement timeout")
}

func seedReportRequests(t *testing.T, ctx context.Context, svc *Service, from time.Time, count int) {
	t.Helper()
	for index := 0; index < count; index++ {
		_, err := svc.pool.Exec(ctx,
			`INSERT INTO fg_request_logs (ts, id, request_id, endpoint, request_type, model, backend, backend_type, status_code, is_success, is_stream, ttft_ms)
             VALUES ($1, gen_random_uuid(), $2, '/v1/chat/completions', 'chat', 'test-model', 'local', 'local', 200, true, false, 100)`,
			from.Add(time.Duration(index)*time.Minute), fmt.Sprintf("report-request-%d", index))
		require.NoError(t, err)
	}
}

func reportSectionNamed(sections []ReportSection, name string) ReportSection {
	for _, section := range sections {
		if section.Name == name {
			return section
		}
	}
	return ReportSection{}
}

func TestReportPartial_PersistsUnavailableWorstModels(t *testing.T) {
	ctx, _, svc := newIsolatedInsightsDB(t)
	start, _, _ := reportWindow("daily", time.Now())
	seedReportRequests(t, ctx, svc, start.Add(time.Hour), 10)
	svc.reportExecutor = &failingReportSections{svc: svc}
	report, err := svc.GenerateReport(ctx, "daily")
	require.NoError(t, err)
	require.Equal(t, "partial", report.Status)
	require.Equal(t, "failed", reportSectionNamed(report.Sections, "worst_models").Status)
	require.Contains(t, reportSectionNamed(report.Sections, "worst_models").Error, "statement timeout")
	require.Contains(t, report.ContentMD, "Unavailable: worst models")
	require.Contains(t, report.ContentMD, "Requests: **10**")
	require.NotContains(t, report.ContentMD, "Worst models by TTFT P95")
	stored, err := svc.ReportByID(ctx, report.ID)
	require.NoError(t, err)
	require.Equal(t, "partial", stored.Status)
	require.Equal(t, report.Sections, stored.Sections)
	require.NotNil(t, stored.Meta.Coverage.TotalRows)
}

type currentTotalsFailure struct {
	svc *Service
}

func (f *currentTotalsFailure) fetchTotals(ctx context.Context, from, to time.Time) (totalsRow, error) {
	return totalsRow{}, errors.New("statement timeout")
}

func (f *currentTotalsFailure) fetchWorstModels(ctx context.Context, from, to time.Time) ([]worstModelRow, error) {
	return f.svc.fetchWorstModels(ctx, from, to)
}

func TestReportPartial_CurrentTotalsAreUnavailable(t *testing.T) {
	ctx, _, svc := newIsolatedInsightsDB(t)
	svc.reportExecutor = &currentTotalsFailure{svc: svc}
	report, err := svc.GenerateReport(ctx, "daily")
	require.NoError(t, err)
	require.Equal(t, "partial", report.Status)
	require.Equal(t, "failed", reportSectionNamed(report.Sections, "current_totals").Status)
	require.Contains(t, report.ContentMD, "Unavailable: current totals")
	require.NotContains(t, report.ContentMD, "Success rate: **0.00%**")
	require.NotContains(t, report.ContentMD, "Global TTFT P95: **0 ms**")
}

func TestReportPartial_AllUsableSectionsFailReturnsError(t *testing.T) {
	ctx, _, svc := newIsolatedInsightsDB(t)
	svc.reportExecutor = &currentTotalsFailure{svc: svc}
	_, err := svc.pool.Exec(ctx, "DROP TABLE fg_request_logs, fg_anomalies, fg_optimization_findings")
	require.NoError(t, err)
	report, err := svc.GenerateReport(ctx, "daily")
	require.Error(t, err)
	require.Nil(t, report)
	var count int
	start, _, _ := reportWindow("daily", time.Now())
	require.NoError(t, svc.pool.QueryRow(ctx, "SELECT count(*) FROM fg_reports WHERE period = 'daily' AND range_start = $1", start).Scan(&count))
	require.Zero(t, count)
}

func TestReportWindowDST(t *testing.T) {
	location, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)
	for _, test := range []struct {
		name      string
		now       time.Time
		hours     time.Duration
		wantStart string
		wantEnd   string
	}{
		{name: "spring forward", now: time.Date(2026, 3, 9, 8, 0, 0, 0, location), hours: 23 * time.Hour, wantStart: "2026-03-08T00:00:00-05:00", wantEnd: "2026-03-09T00:00:00-04:00"},
		{name: "fall back", now: time.Date(2026, 11, 2, 8, 0, 0, 0, location), hours: 25 * time.Hour, wantStart: "2026-11-01T00:00:00-04:00", wantEnd: "2026-11-02T00:00:00-05:00"},
	} {
		t.Run(test.name, func(t *testing.T) {
			start, end, _ := reportWindow("daily", test.now)
			require.Equal(t, test.hours, end.Sub(start))
			require.Equal(t, test.wantStart, start.Format(time.RFC3339))
			require.Equal(t, test.wantEnd, end.Format(time.RFC3339))
			require.Equal(t, 0, start.Hour())
			require.Equal(t, 0, end.Hour())
			require.False(t, strings.HasSuffix(start.Format(time.RFC3339), "Z"))
		})
	}
}
