package insights

import (
	"context"
	"fmt"
	"log/slog"
	"time"
)

type CompareRow struct {
	Backend              string               `json:"backend"`
	BackendType          string               `json:"backend_type"`
	Model                string               `json:"model"`
	Requests             int64                `json:"requests"`
	SuccessRate          float64              `json:"success_rate"`
	TTFTP50MS            *float64             `json:"ttft_p50_ms"`
	TTFTP95MS            *float64             `json:"ttft_p95_ms"`
	TPOTP50MS            *float64             `json:"tpot_p50_ms"`
	TPOTP95MS            *float64             `json:"tpot_p95_ms"`
	TokensPerSec         *float64             `json:"avg_tokens_per_sec"`
	TTFTSamples          int64                `json:"ttft_samples"`
	TPOTSamples          int64                `json:"tpot_samples"`
	ThroughputSamples    int64                `json:"throughput_samples"`
	AvgInputTok          float64              `json:"avg_input_tokens"`
	AvgOutputTok         float64              `json:"avg_output_tokens"`
	InputTokenMin        int64                `json:"input_token_min"`
	InputTokenMax        int64                `json:"input_token_max"`
	OutputTokenMin       int64                `json:"output_token_min"`
	OutputTokenMax       int64                `json:"output_token_max"`
	RecordedCost         RecordedCostSummary  `json:"recorded_cost"`
	CurrentPriceEstimate CurrentPriceEstimate `json:"current_price_estimate"`
}

type BreakerTripCount struct {
	Backend string `json:"backend"`
	Reason  string `json:"reason"`
	Count   int64  `json:"count"`
}

type CompareResponse struct {
	From                string             `json:"from"`
	To                  string             `json:"to"`
	Overlap             bool               `json:"overlap"`
	Rows                []CompareRow       `json:"rows"`
	BreakerTrips        []BreakerTripCount `json:"breaker_trips"`
	SharedBuckets       []time.Time        `json:"shared_buckets"`
	ExcludedRows        int64              `json:"excluded_rows"`
	ComparabilityLimits []string           `json:"comparability_limits"`
	Meta                ResponseMeta       `json:"meta"`
}

type compareAggregateResult struct {
	rows         []CompareRow
	excludedRows int64
}

func (s *Service) compareAggregate(ctx context.Context, from, to time.Time,
	projectID string, inputMin, inputMax int, keepBuckets []time.Time, restrictBuckets bool) (*compareAggregateResult, error) {
	investigation := Investigation{Population: PopulationGenerationWithTTFT,
		Filters: InvestigationFilters{ProjectID: projectID}}
	shared, sharedArgs, err := filterSQL(investigation)
	if err != nil {
		return nil, err
	}
	args := append([]any{}, sharedArgs...)
	where := fmt.Sprintf("ts >= $%d AND ts < $%d%s", len(args)+1, len(args)+2, shared)
	args = append(args, from, to)
	addRange := func(expression string, value int, lower bool) {
		if value <= 0 {
			return
		}
		operator := "<="
		if lower {
			operator = ">="
		}
		args = append(args, value)
		where += fmt.Sprintf(" AND %s %s $%d", expression, operator, len(args))
	}
	addRange("input_tokens", inputMin, true)
	addRange("input_tokens", inputMax, false)
	if restrictBuckets {
		args = append(args, keepBuckets)
		where += fmt.Sprintf(" AND date_trunc('hour', ts AT TIME ZONE 'UTC') AT TIME ZONE 'UTC' = ANY($%d::timestamptz[])", len(args))
	}
	parentInvestigation := Investigation{Population: PopulationGeneration,
		Filters: InvestigationFilters{ProjectID: projectID}}
	parentShared, parentSharedArgs, err := filterSQL(parentInvestigation)
	if err != nil {
		return nil, err
	}
	parentArgs := append([]any{}, parentSharedArgs...)
	parentWhere := fmt.Sprintf("ts >= $%d AND ts < $%d%s", len(parentArgs)+1, len(parentArgs)+2, parentShared)
	parentArgs = append(parentArgs, from, to)
	if inputMin > 0 {
		parentArgs = append(parentArgs, inputMin)
		parentWhere += fmt.Sprintf(" AND input_tokens >= $%d", len(parentArgs))
	}
	if inputMax > 0 {
		parentArgs = append(parentArgs, inputMax)
		parentWhere += fmt.Sprintf(" AND input_tokens <= $%d", len(parentArgs))
	}
	if restrictBuckets {
		parentArgs = append(parentArgs, keepBuckets)
		parentWhere += fmt.Sprintf(" AND date_trunc('hour', ts AT TIME ZONE 'UTC') AT TIME ZONE 'UTC' = ANY($%d::timestamptz[])", len(parentArgs))
	}
	parentCount, eligibleCount, err := s.compareCounts(ctx, parentWhere, parentArgs, where, args)
	if err != nil {
		return nil, err
	}
	query := `
        SELECT backend, COALESCE(backend_type, '') AS backend_type, model, count(*) AS requests,
            COALESCE(avg((is_success)::int) * 100, 0),
            percentile_cont(0.5) WITHIN GROUP (ORDER BY ttft_ms) FILTER (WHERE ttft_ms > 0),
            percentile_cont(0.95) WITHIN GROUP (ORDER BY ttft_ms) FILTER (WHERE ttft_ms > 0),
            percentile_cont(0.5) WITHIN GROUP (ORDER BY tpot_ms) FILTER (WHERE tpot_ms > 0),
            percentile_cont(0.95) WITHIN GROUP (ORDER BY tpot_ms) FILTER (WHERE tpot_ms > 0),
            avg(tokens_per_sec) FILTER (WHERE tokens_per_sec > 0),
            count(ttft_ms) FILTER (WHERE ttft_ms > 0),
            count(tpot_ms) FILTER (WHERE tpot_ms > 0),
            count(tokens_per_sec) FILTER (WHERE tokens_per_sec > 0),
            COALESCE(avg(input_tokens), 0), COALESCE(avg(output_tokens), 0),
            COALESCE(sum(input_tokens) FILTER (WHERE input_tokens IS NOT NULL AND output_tokens IS NOT NULL), 0),
            COALESCE(sum(output_tokens) FILTER (WHERE input_tokens IS NOT NULL AND output_tokens IS NOT NULL), 0),
            count(*) FILTER (WHERE input_tokens IS NULL OR output_tokens IS NULL),
            min(input_tokens), max(input_tokens), min(output_tokens), max(output_tokens),
            sum(cost) FILTER (WHERE cost IS NOT NULL),
            count(cost), count(*) - count(cost)
        FROM fg_request_logs WHERE ` + where + `
        GROUP BY backend, backend_type, model
        ORDER BY requests DESC`
	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := &compareAggregateResult{rows: []CompareRow{}, excludedRows: parentCount - eligibleCount}
	table := s.pricingTable()
	for rows.Next() {
		var row CompareRow
		var knownCost *float64
		var inputTokens, outputTokens int64
		var missingTokenRows int64
		if err := rows.Scan(&row.Backend, &row.BackendType, &row.Model, &row.Requests,
			&row.SuccessRate, &row.TTFTP50MS, &row.TTFTP95MS, &row.TPOTP50MS, &row.TPOTP95MS,
			&row.TokensPerSec, &row.TTFTSamples, &row.TPOTSamples, &row.ThroughputSamples,
			&row.AvgInputTok, &row.AvgOutputTok, &inputTokens, &outputTokens, &missingTokenRows,
			&row.InputTokenMin, &row.InputTokenMax,
			&row.OutputTokenMin, &row.OutputTokenMax, &knownCost, &row.RecordedCost.KnownRows,
			&row.RecordedCost.UnknownRows); err != nil {
			return nil, err
		}
		row.RecordedCost.Total = knownCost
		row.RecordedCost.RequestDenominator = row.Requests
		row.RecordedCost.Provenance = ProvenanceMeasured
		if row.RecordedCost.KnownRows == 0 {
			row.RecordedCost.Provenance = ProvenanceNotCollected
		}
		row.CurrentPriceEstimate = newCurrentPriceEstimate(table)
		completeTokenRows := row.Requests - missingTokenRows
		if completeTokenRows > 0 {
			row.CurrentPriceEstimate.add(table, row.Model, &inputTokens, &outputTokens, completeTokenRows)
		} else {
			if _, ok := priceFor(table, row.Model); !ok {
				row.CurrentPriceEstimate.UnmatchedRows = completeTokenRows
			}
		}
		row.CurrentPriceEstimate.MissingTokenRows += missingTokenRows
		if missingTokenRows > 0 {
			if _, ok := priceFor(table, row.Model); !ok {
				row.CurrentPriceEstimate.UnmatchedRows += missingTokenRows
			}
		}
		result.rows = append(result.rows, row)
	}
	return result, rows.Err()
}

func (s *Service) compareCounts(ctx context.Context, parentWhere string, parentArgs []any,
	eligibleWhere string, eligibleArgs []any) (int64, int64, error) {
	var parentCount, eligibleCount int64
	if err := s.pool.QueryRow(ctx, "SELECT count(*) FROM fg_request_logs WHERE "+parentWhere,
		parentArgs...).Scan(&parentCount); err != nil {
		return 0, 0, err
	}
	if err := s.pool.QueryRow(ctx, "SELECT count(*) FROM fg_request_logs WHERE "+eligibleWhere,
		eligibleArgs...).Scan(&eligibleCount); err != nil {
		return 0, 0, err
	}
	return parentCount, eligibleCount, nil
}

func (s *Service) compareOverlapBuckets(ctx context.Context, from, to time.Time,
	projectID string, inputMin, inputMax int) ([]time.Time, error) {
	investigation := Investigation{Population: PopulationGenerationWithTTFT,
		Filters: InvestigationFilters{ProjectID: projectID}}
	shared, args, err := filterSQL(investigation)
	if err != nil {
		return nil, err
	}
	where := fmt.Sprintf("ts >= $%d AND ts < $%d%s", len(args)+1, len(args)+2, shared)
	args = append(args, from, to)
	if inputMin > 0 {
		args = append(args, inputMin)
		where += fmt.Sprintf(" AND input_tokens >= $%d", len(args))
	}
	if inputMax > 0 {
		args = append(args, inputMax)
		where += fmt.Sprintf(" AND input_tokens <= $%d", len(args))
	}
	rows, err := s.pool.Query(ctx, `
        SELECT bucket FROM (
            SELECT date_trunc('hour', ts AT TIME ZONE 'UTC') AT TIME ZONE 'UTC' AS bucket,
                count(DISTINCT (backend, backend_type, model)) AS groups
            FROM fg_request_logs WHERE `+where+`
            GROUP BY 1
        ) buckets, (
            SELECT count(DISTINCT (backend, backend_type, model)) AS groups
            FROM fg_request_logs WHERE `+where+`
        ) total
        WHERE buckets.groups = total.groups AND total.groups > 0
        ORDER BY bucket`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	buckets := []time.Time{}
	for rows.Next() {
		var bucket time.Time
		if err := rows.Scan(&bucket); err != nil {
			return nil, err
		}
		buckets = append(buckets, bucket)
	}
	return buckets, rows.Err()
}

func (s *Service) compareBreakerTrips(ctx context.Context, from, to time.Time,
	projectID string, inputMin, inputMax int, rows []CompareRow, sharedBuckets []time.Time, restrictBuckets bool) ([]BreakerTripCount, []string, error) {
	if len(rows) == 0 {
		return []BreakerTripCount{}, []string{}, nil
	}
	args := []any{from, to}
	where := "ts >= $1 AND ts < $2 AND event = 'breaker_tripped'"
	backends := make([]string, 0, len(rows))
	for _, row := range rows {
		backends = append(backends, row.Backend)
	}
	args = append(args, backends)
	where += fmt.Sprintf(" AND COALESCE(detail->>'backend', '') = ANY($%d)", len(args))
	limits := []string{"Observational comparison; concurrency is not recorded per request, so latency deltas do not establish provider-caused improvements."}
	if projectID != "" {
		limits = append(limits, "Gateway breaker events have no persisted project_id; project-filtered breaker evidence is not available.")
		return []BreakerTripCount{}, limits, nil
	}
	if inputMin > 0 || inputMax > 0 {
		limits = append(limits, "Gateway breaker events have no persisted token workload; token-filtered breaker evidence is not available.")
		return []BreakerTripCount{}, limits, nil
	}
	if restrictBuckets {
		args = append(args, sharedBuckets)
		where += fmt.Sprintf(" AND date_trunc('hour', ts AT TIME ZONE 'UTC') AT TIME ZONE 'UTC' = ANY($%d::timestamptz[])", len(args))
	}
	eventRows, err := s.pool.Query(ctx, `
        SELECT COALESCE(detail->>'backend', '') AS backend,
            COALESCE(detail->>'reason', '') AS reason, count(*) AS count
        FROM fg_gateway_events WHERE `+where+`
        GROUP BY 1, 2 ORDER BY count DESC`, args...)
	if err != nil {
		return nil, nil, err
	}
	defer eventRows.Close()
	out := []BreakerTripCount{}
	for eventRows.Next() {
		var event BreakerTripCount
		if err := eventRows.Scan(&event.Backend, &event.Reason, &event.Count); err != nil {
			return nil, nil, err
		}
		out = append(out, event)
	}
	return out, limits, eventRows.Err()
}

func (s *Service) Compare(ctx context.Context, fromStr, toStr, projectID string,
	inputMin, inputMax int, overlap bool) (*CompareResponse, error) {
	from, to, err := windowBounds(fromStr, toStr)
	if err != nil {
		return nil, err
	}
	responseFrom := from.Format(time.RFC3339)
	responseTo := to.Format(time.RFC3339)
	generatedAt := time.Now().UTC()
	response := &CompareResponse{From: responseFrom, To: responseTo,
		Overlap: overlap, Rows: []CompareRow{}, BreakerTrips: []BreakerTripCount{},
		SharedBuckets: []time.Time{}, ComparabilityLimits: []string{},
		Meta: ResponseMeta{GeneratedAt: generatedAt, Sources: []SourceStatus{{Name: "postgresql", Status: "current", LastSuccessAt: &generatedAt}},
			Investigation: Investigation{Window: InvestigationWindow{From: responseFrom, To: responseTo,
				Timezone: "UTC", Granularity: "hour"}, Population: PopulationGenerationWithTTFT,
				AggregationVersion: "compare.v2"}, Metrics: map[string]MetricMeta{}}}
	keep := []time.Time{}
	if overlap {
		keep, err = s.compareOverlapBuckets(ctx, from, to, projectID, inputMin, inputMax)
		if err != nil {
			return nil, err
		}
		response.SharedBuckets = keep
		if len(keep) == 0 {
			response.Meta.Coverage.Limitations = []string{"No hourly bucket contains every compared backend, backend type, and model tuple."}
			return response, nil
		}
	}
	result, err := s.compareAggregate(ctx, from, to, projectID, inputMin, inputMax, keep, overlap)
	if err != nil {
		return nil, err
	}
	response.Rows = result.rows
	response.ExcludedRows = result.excludedRows
	response.BreakerTrips, response.ComparabilityLimits, err = s.compareBreakerTrips(ctx, from, to, projectID,
		inputMin, inputMax, result.rows, keep, overlap)
	if err != nil {
		return nil, err
	}
	response.Meta.Coverage.ReturnedRows = int64(len(result.rows))
	response.Meta.Coverage.Limitations = append([]string{}, response.ComparabilityLimits...)
	var totalRows int64
	for _, row := range result.rows {
		totalRows += row.Requests
	}
	response.Meta.Coverage.TotalRows = &totalRows
	slog.Debug("Compare aggregation completed", "from", from, "to", to, "overlap", overlap,
		"shared_buckets", len(keep), "groups", len(result.rows), "excluded_rows", result.excludedRows)
	return response, nil
}
