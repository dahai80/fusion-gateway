package insights

import (
    "bytes"
    "fmt"
    "testing"
    "time"

    "github.com/stretchr/testify/require"
)

// Regression for PR #928 review finding: the highest-first ReplaceAll loop
// corrupted two-digit shifts ($8 -> $10, then the $1 pass rewrote $10 -> $30;
// $9 -> $11 -> $31). The single-pass regex must keep them intact.
func TestRenumberFilterPlaceholdersKeepsDoubleDigitShifts(t *testing.T) {
    filter := " AND backend = $1 AND model = $8 AND scenario = $9 AND endpoint = $10"
    shifted := renumberFilterPlaceholders(filter, 2)
    require.Equal(t, " AND backend = $3 AND model = $10 AND scenario = $11 AND endpoint = $12", shifted)
}

// Regression: joint attainment compared against the minimum configured target
// only, letting a joint result report "met" while a stricter per-metric
// objective failed. Joint is met only when every sampled metric meets its own
// target too. Seeded population: ttft attains 3/4 (75%), tpot 4/5 (80%),
// joint 2/4 (50%). Targets: ttft 50, tpot 90. Old logic: joint 50 >= min
// target 50 -> "met" despite tpot 80 < 90. New logic: "not_met".
func TestSLOJointMetRequiresEverySampledMetricTarget(t *testing.T) {
    ctx, pool, service := newIsolatedInsightsDB(t)
    seedSLORows(t, pool)
    service.SetSLOConfig(SLOConfig{
        TTFT: &SLOThreshold{TargetMS: 500, AttainmentPct: sloFloat(50), Streaming: sloBool(true)},
        TPOT: &SLOThreshold{TargetMS: 20, AttainmentPct: sloFloat(90), Streaming: sloBool(true)},
    })
    response, err := service.SLO(ctx, sloInvestigation())
    require.NoError(t, err)
    require.NotNil(t, response.Attainment.JointAttainmentPct)
    require.InDelta(t, 50, *response.Attainment.JointAttainmentPct, 0.0001)
    require.Equal(t, "met", response.Attainment.Metrics["ttft"].Status)
    require.Equal(t, "not_met", response.Attainment.Metrics["tpot"].Status)
    require.Equal(t, "not_met", response.Attainment.Status)
    require.Contains(t, response.Meta.Coverage.Limitations, "joint_met_requires_every_sampled_metric_target")
}

// Regression: window metadata computed max(min(ts) per group) as `latest`,
// i.e. the newest group's earliest row instead of the newest matching sample.
// Two failing groups plus one success row: the global newest sample inside the
// error population is the second row of group A at t+30m, not group B's first
// row at t+10m.
func TestSQL_WindowMetadataBoundsAreRowBoundsNotGroupMins(t *testing.T) {
    ctx, pool, service := newIsolatedInsightsDB(t)
    base := time.Date(2026, 12, 22, 1, 0, 0, 0, time.UTC)
    rows := []struct {
        offset  time.Duration
        success bool
        message string
    }{
        {0 * time.Minute, false, "group-a"},
        {30 * time.Minute, false, "group-a"},
        {10 * time.Minute, false, "group-b"},
        {20 * time.Minute, true, ""},
    }
    for index, row := range rows {
        _, err := pool.Exec(ctx, `INSERT INTO fg_request_logs (ts, id, request_id, endpoint, request_type, backend, backend_type, model, status_code, is_success, is_stream, input_tokens, output_tokens, error_message) VALUES ($1, $2, $3, '/v1/chat/completions', 'chat', 'mlx-local', 'local', 'test-model', 200, $4, false, 10, 20, $5)`,
            base.Add(row.offset), fmt.Sprintf("00000000-0000-0000-0000-00000000200%d", index), "winmeta-"+row.message, row.success, row.message)
        require.NoError(t, err)
    }
    from := base.Format(time.RFC3339)
    to := base.Add(time.Hour).Format(time.RFC3339)
    meta, err := service.WindowMetadata(ctx, from, to, "all", "backend", 2, "errors")
    require.NoError(t, err)
    require.NotNil(t, meta.Coverage.LatestSampleAt)
    require.True(t, base.Add(30*time.Minute).Equal(*meta.Coverage.LatestSampleAt))
    require.NotNil(t, meta.Coverage.EarliestSampleAt)
    require.True(t, base.Equal(*meta.Coverage.EarliestSampleAt))
}

// Regression: the events feed is unbounded newest-first with a row cap. When
// the cap is hit the total is unknown and coverage must say so instead of
// reporting returned==total as complete.
func TestEventsResponseMarksCapTruncation(t *testing.T) {
    ctx, pool, service := newIsolatedInsightsDB(t)
    base := time.Date(2026, 12, 22, 2, 0, 0, 0, time.UTC)
    for index := 0; index < 3; index++ {
        _, err := pool.Exec(ctx, `INSERT INTO fg_gateway_events (ts, level, event) VALUES ($1, 'info', 'cap-test')`, base.Add(time.Duration(index)*time.Minute))
        require.NoError(t, err)
    }
    truncated, err := service.EventsResponse(ctx, "", "cap-test", 2)
    require.NoError(t, err)
    require.Len(t, truncated.Events, 2)
    require.True(t, truncated.Meta.Coverage.Truncated)
    require.Contains(t, truncated.Meta.Coverage.Limitations, "newest_first_cap_total_unknown")

    complete, err := service.EventsResponse(ctx, "", "cap-test", 10)
    require.NoError(t, err)
    require.Len(t, complete.Events, 3)
    require.False(t, complete.Meta.Coverage.Truncated)
}

// Regression: export metadata must not echo a client-supplied aggregation
// version (false reproducibility claims); the server stamps its own.
func TestExportInvestigationAggregationVersionIsServerSide(t *testing.T) {
    ctx, pool, service := newIsolatedInsightsDB(t)
    _, err := pool.Exec(ctx, `INSERT INTO fg_request_logs (ts,id,request_id,endpoint,request_type,model,backend,backend_type,status_code,is_success,is_stream,duration_ms) VALUES ('2026-12-01T00:10:00Z','00000000-0000-0000-0000-000000000021','agg-version','/v1/chat/completions','chat','qwen','local-a','local',200,true,false,100)`)
    require.NoError(t, err)
    request := validExportRequest()
    request.Investigation.AggregationVersion = "client.claims.v9"
    var output bytes.Buffer
    require.NoError(t, service.ExportInvestigation(ctx, &output, request))
    records := decodeInvestigationExport(t, output.Bytes())
    require.Equal(t, "v1", records[0]["aggregation_version"])
    coverage := records[0]["coverage"].(map[string]any)
    limitations, ok := coverage["limitations"].([]any)
    require.True(t, ok)
    found := false
    for _, limitation := range limitations {
        if limitation == "metadata_returned_rows_is_expected_count_terminal_rows_written_is_actual" {
            found = true
        }
    }
    require.True(t, found)
}

// Regression: with all eight filters set the shifted placeholders reach $10,
// which the old strings.ReplaceAll pass corrupted ($8 -> $10 -> $30), making
// the export query fail. The single-pass renumber keeps the query servable.
func TestExportInvestigationAllEightFilters(t *testing.T) {
    ctx, pool, service := newIsolatedInsightsDB(t)
    _, err := pool.Exec(ctx, `INSERT INTO fg_request_logs (ts,id,request_id,endpoint,request_type,model,backend,backend_type,status_code,is_success,is_stream,duration_ms,project_id,scenario) VALUES ('2026-12-01T00:10:00Z','00000000-0000-0000-0000-000000000031','all-filters','/v1/chat/completions','chat','qwen','local-a','local',200,true,true,100,'proj-1','scen-1')`)
    require.NoError(t, err)
    request := validExportRequest()
    stream := true
    success := true
    request.Investigation.Filters = InvestigationFilters{
        ProjectID: "proj-1", Backend: "local-a", BackendType: "local", Model: "qwen",
        Endpoint: "/v1/chat/completions", IsStream: &stream, IsSuccess: &success, Scenario: "scen-1",
    }
    var output bytes.Buffer
    require.NoError(t, service.ExportInvestigation(ctx, &output, request))
    records := decodeInvestigationExport(t, output.Bytes())
    require.Len(t, records, 3)
    row := records[1]["row"].(map[string]any)
    require.Equal(t, "all-filters", row["request_id"])
}
