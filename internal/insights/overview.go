// #421: persistent Dashboard aggregate — one windowed rollup over
// fg_request_logs plus gateway-cache deltas from fg_cache_stats. Serves
// /admin/api/insights/overview.
package insights

import (
	"context"
	"fmt"
	"sort"
	"time"
)

// OverviewTotals is the headline KPI block of the Dashboard.
type OverviewTotals struct {
	Requests             int64                `json:"requests"`
	Successes            int64                `json:"successes"`
	Errors               int64                `json:"errors"`
	SuccessRate          float64              `json:"success_rate"`
	InputTokens          int64                `json:"input_tokens"`
	OutputTokens         int64                `json:"output_tokens"`
	CachedTokens         int64                `json:"cached_tokens"`
	TotalTokens          int64                `json:"total_tokens"`
	RecordedCost         RecordedCostSummary  `json:"recorded_cost"`
	CurrentPriceEstimate CurrentPriceEstimate `json:"current_price_estimate"`
	LocalSavings         float64              `json:"local_savings"`
	// CacheSavings (#564 P2): cached input tokens priced at the model's
	// input rate — the spend avoided by prompt-cache hits. Priced models
	// only; unpriced models contribute 0 (no stored equivalent).
	CacheSavings float64 `json:"cache_savings"`
}

// OverviewLatency carries the window's duration/TTFT percentiles (ms).
// Rows without a measured value are excluded per metric.
type OverviewLatency struct {
	DurationP50 *float64 `json:"duration_p50_ms"`
	DurationP95 *float64 `json:"duration_p95_ms"`
	DurationP99 *float64 `json:"duration_p99_ms"`
	TTFTP50     *float64 `json:"ttft_p50_ms"`
	TTFTP95     *float64 `json:"ttft_p95_ms"`
	TTFTP99     *float64 `json:"ttft_p99_ms"`
}

// OverviewCache is one gateway cache's per-window hit/miss delta. The stored
// counters are cumulative and reset to zero on every gateway restart, so the
// window activity is the SUM of adjacent-sample increments: each run segment
// between restarts contributes its own growth (a wrap — cur < prev — counts
// the new run's value from zero). Only the sub-interval before the first
// sample is lost.
type OverviewCache struct {
	Cache   string  `json:"cache"`
	Hits    int64   `json:"hits"`
	Misses  int64   `json:"misses"`
	HitRate float64 `json:"hit_rate"`
	Size    int64   `json:"size"`
	Samples int64   `json:"samples"`
}

// OverviewModel is a top-N aggregation row (models / backends).
type OverviewModel struct {
	Name                 string               `json:"name"`
	Requests             int64                `json:"requests"`
	TotalTokens          int64                `json:"total_tokens"`
	RecordedCost         RecordedCostSummary  `json:"recorded_cost"`
	CurrentPriceEstimate CurrentPriceEstimate `json:"current_price_estimate"`
}

// OverviewBucket is one daily/hourly series point of the trend chart.
type OverviewBucket struct {
	Bucket       string `json:"bucket"`
	Requests     int64  `json:"requests"`
	Errors       int64  `json:"errors"`
	InputTokens  int64  `json:"input_tokens"`
	OutputTokens int64  `json:"output_tokens"`
	CachedTokens int64  `json:"cached_tokens"`
}

// OverviewResponse is the /admin/api/insights/overview payload.
type OverviewResponse struct {
	From          string           `json:"from"`
	To            string           `json:"to"`
	Granularity   string           `json:"granularity"`
	Scope         string           `json:"scope"`
	Totals        OverviewTotals   `json:"totals"`
	Latency       OverviewLatency  `json:"latency"`
	GatewayCaches []OverviewCache  `json:"gateway_caches"`
	TopModels     []OverviewModel  `json:"top_models"`
	TopBackends   []OverviewModel  `json:"top_backends"`
	Series        []OverviewBucket `json:"series"`
	Meta          ResponseMeta     `json:"meta"`
}

// Overview aggregates the window in five targeted queries (totals+latency,
// cache deltas, per-model, top backends, series) — same map-merge economy
// as Timeline, no mega-JOIN. The scope parameter filters the request-log
// aggregates: "llm" (default) excludes non-LLM traffic, "all" keeps every
// row. Gateway-cache deltas are counters, not request rows — never scoped.
func (s *Service) Overview(ctx context.Context, fromStr, toStr, gran, scope string, timezones ...string) (*OverviewResponse, error) {
	from, to, err := windowBounds(fromStr, toStr)
	if err != nil {
		return nil, err
	}
	unit, err := granularity(gran)
	if err != nil {
		return nil, err
	}
	timezone := "UTC"
	if len(timezones) > 1 {
		return nil, fmt.Errorf("at most one timezone is supported")
	}
	if len(timezones) == 1 && timezones[0] != "" {
		timezone = timezones[0]
	}
	if _, err := bucketLocation(timezone); err != nil {
		return nil, err
	}
	resp := &OverviewResponse{
		From:        from.Format(time.RFC3339),
		To:          to.Format(time.RFC3339),
		Granularity: unit,
		Scope:       scopeLabel(scope),
	}
	scoped := scopeClause(scope)

	// Totals and latency percentiles share one pass. Recorded settlement cost
	// and current-price estimates are aggregated separately per model.
	row := s.pool.QueryRow(ctx, `
        SELECT count(*),
               count(*) FILTER (WHERE is_success),
               count(*) FILTER (WHERE NOT is_success),
               coalesce(sum(input_tokens), 0),
               coalesce(sum(output_tokens), 0),
               coalesce(sum(cached_tokens), 0),
               coalesce(sum(total_tokens), 0),
               coalesce(sum(local_savings), 0),
               percentile_cont(0.5) WITHIN GROUP (ORDER BY duration_ms) FILTER (WHERE duration_ms > 0),
               percentile_cont(0.95) WITHIN GROUP (ORDER BY duration_ms) FILTER (WHERE duration_ms > 0),
               percentile_cont(0.99) WITHIN GROUP (ORDER BY duration_ms) FILTER (WHERE duration_ms > 0),
               percentile_cont(0.5) WITHIN GROUP (ORDER BY ttft_ms) FILTER (WHERE ttft_ms > 0),
               percentile_cont(0.95) WITHIN GROUP (ORDER BY ttft_ms) FILTER (WHERE ttft_ms > 0),
               percentile_cont(0.99) WITHIN GROUP (ORDER BY ttft_ms) FILTER (WHERE ttft_ms > 0)
        FROM fg_request_logs
        WHERE ts >= $1 AND ts < $2`+scoped, from, to)
	if err := row.Scan(&resp.Totals.Requests, &resp.Totals.Successes, &resp.Totals.Errors,
		&resp.Totals.InputTokens, &resp.Totals.OutputTokens, &resp.Totals.CachedTokens,
		&resp.Totals.TotalTokens, &resp.Totals.LocalSavings,
		&resp.Latency.DurationP50, &resp.Latency.DurationP95, &resp.Latency.DurationP99,
		&resp.Latency.TTFTP50, &resp.Latency.TTFTP95, &resp.Latency.TTFTP99); err != nil {
		return nil, err
	}
	if resp.Totals.Requests > 0 {
		resp.Totals.SuccessRate = float64(resp.Totals.Successes) / float64(resp.Totals.Requests)
	}

	// Gateway cache deltas (#421/#427): SUM of adjacent-sample increments with
	// wrap detection. The stored counters are cumulative but reset to zero on
	// every gateway restart, so a first-vs-last subtraction discards the whole
	// pre-restart segment when a restart lands inside the window (and shows 0
	// for both caches right after one). lag() walks consecutive samples per
	// cache: normal growth contributes cur-prev; a wrap (cur < prev, i.e. a
	// restart between samples) contributes the new run's value; the first row
	// has no baseline and contributes 0 (sub-30s pre-window activity is lost,
	// same as before).
	rows, err := s.pool.Query(ctx, `
        WITH s AS (
            SELECT cache, hits, misses, size,
                   lag(hits)   OVER (PARTITION BY cache ORDER BY ts) AS prev_hits,
                   lag(misses) OVER (PARTITION BY cache ORDER BY ts) AS prev_misses
            FROM fg_cache_stats
            WHERE ts >= $1 AND ts < $2
        )
        SELECT cache,
               coalesce(sum(CASE WHEN prev_hits IS NULL THEN 0
                                 WHEN hits >= prev_hits THEN hits - prev_hits
                                 ELSE hits END), 0),
               coalesce(sum(CASE WHEN prev_misses IS NULL THEN 0
                                 WHEN misses >= prev_misses THEN misses - prev_misses
                                 ELSE misses END), 0),
               max(size),
               count(*)
        FROM s
        GROUP BY cache`, from, to)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var c OverviewCache
		if err := rows.Scan(&c.Cache, &c.Hits, &c.Misses, &c.Size, &c.Samples); err != nil {
			rows.Close()
			return nil, err
		}
		if c.Hits+c.Misses > 0 {
			c.HitRate = float64(c.Hits) / float64(c.Hits+c.Misses)
		}
		resp.GatewayCaches = append(resp.GatewayCaches, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.Slice(resp.GatewayCaches, func(i, j int) bool { return resp.GatewayCaches[i].Cache < resp.GatewayCaches[j].Cache })

	// Per-model rollup: prices cost (read-time pricing #564), sums into the
	// totals, and seeds the top-models table — one group-by instead of three.
	resp.TopModels, err = s.overviewPerModel(ctx, from, to, scoped, &resp.Totals)
	if err != nil {
		return nil, err
	}
	resp.TopBackends, err = s.overviewTopN(ctx, from, to, scoped, `backend`)
	if err != nil {
		return nil, err
	}

	// Trend series.
	const bucketFmt = `date_trunc($1, ts AT TIME ZONE $4) AT TIME ZONE $4`
	rows, err = s.pool.Query(ctx, `
        SELECT `+bucketFmt+`, count(*),
               count(*) FILTER (WHERE NOT is_success),
               coalesce(sum(input_tokens), 0),
               coalesce(sum(output_tokens), 0),
               coalesce(sum(cached_tokens), 0)
        FROM fg_request_logs
        WHERE ts >= $2 AND ts < $3`+scoped+`
        GROUP BY 1`, unit, from, to, timezone)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var b OverviewBucket
		var bucket time.Time
		if err := rows.Scan(&bucket, &b.Requests, &b.Errors,
			&b.InputTokens, &b.OutputTokens, &b.CachedTokens); err != nil {
			rows.Close()
			return nil, err
		}
		b.Bucket, err = bucketTimestamp(bucket, timezone)
		if err != nil {
			rows.Close()
			return nil, err
		}
		resp.Series = append(resp.Series, b)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.Slice(resp.Series, func(i, j int) bool { return resp.Series[i].Bucket < resp.Series[j].Bucket })
	population := PopulationGeneration
	if scopeLabel(scope) == "all" {
		population = PopulationAllRequests
	}
	var earliest, latest *time.Time
	if err := s.pool.QueryRow(ctx, `SELECT min(ts), max(ts) FROM fg_request_logs WHERE ts >= $1 AND ts < $2`+scoped, from, to).Scan(&earliest, &latest); err != nil {
		return nil, err
	}
	resp.Meta = s.responseMeta(investigationFor(from, to, timezone, unit, population, InvestigationFilters{}), resp.Totals.Requests, earliest, latest, latest, sourceStatuses(resp.Totals.Requests))
	return resp, nil
}

// overviewPerModel aggregates recorded settlement cost and current-price
// estimates independently, then returns the top 10 by request volume.
func (s *Service) overviewPerModel(ctx context.Context, from, to time.Time, scoped string, totals *OverviewTotals) ([]OverviewModel, error) {
	rows, err := s.pool.Query(ctx, `
        SELECT model, count(*),
               coalesce(sum(input_tokens), 0),
               coalesce(sum(output_tokens), 0),
               coalesce(sum(cached_tokens), 0),
               coalesce(sum(total_tokens), 0),
               sum(cost) FILTER (WHERE cost IS NOT NULL),
               count(cost),
               count(*) FILTER (WHERE cost IS NULL),
               sum(input_tokens) FILTER (WHERE input_tokens IS NOT NULL AND output_tokens IS NOT NULL),
               sum(output_tokens) FILTER (WHERE input_tokens IS NOT NULL AND output_tokens IS NOT NULL),
               (input_tokens IS NULL OR output_tokens IS NULL) AS missing_tokens
        FROM fg_request_logs
        WHERE ts >= $1 AND ts < $2`+scoped+`
        GROUP BY 1, 12`, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	table := s.pricingTable()
	totals.CurrentPriceEstimate = newCurrentPriceEstimate(table)
	var out []OverviewModel
	byModel := map[string]*OverviewModel{}
	for rows.Next() {
		var name string
		var requests, totalTokens, knownCostRows, unknownCostRows int64
		var inTok, outTok, cachedTok float64
		var storedCost *float64
		var pricedInputTokens, pricedOutputTokens *int64
		var missingTokens bool
		if err := rows.Scan(&name, &requests, &inTok, &outTok, &cachedTok, &totalTokens, &storedCost,
			&knownCostRows, &unknownCostRows, &pricedInputTokens, &pricedOutputTokens, &missingTokens); err != nil {
			return nil, err
		}
		m := byModel[name]
		if m == nil {
			m = &OverviewModel{Name: name, RecordedCost: newRecordedCostSummary(), CurrentPriceEstimate: newCurrentPriceEstimate(table)}
			byModel[name] = m
		}
		m.Requests += requests
		m.TotalTokens += totalTokens
		m.RecordedCost.add(storedCost, knownCostRows, unknownCostRows)
		if missingTokens {
			m.CurrentPriceEstimate.MissingTokenRows += requests
			if _, matched := priceFor(table, name); !matched {
				m.CurrentPriceEstimate.UnmatchedRows += requests
			}
		} else {
			m.CurrentPriceEstimate.add(table, name, pricedInputTokens, pricedOutputTokens, requests)
		}
		// #564 P2: cached input tokens avoided at the model's input rate.
		if p, ok := priceFor(table, name); ok && cachedTok > 0 {
			totals.CacheSavings += cachedTok / 1e6 * p.InputPerMTok
		}
	}
	for _, m := range byModel {
		out = append(out, *m)
		totals.RecordedCost.merge(m.RecordedCost)
		totals.CurrentPriceEstimate.merge(m.CurrentPriceEstimate)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Requests > out[j].Requests })
	if len(out) > 10 {
		out = out[:10]
	}
	return out, nil
}

// overviewTopN ranks models or backends by request volume, top 10.
func (s *Service) overviewTopN(ctx context.Context, from, to time.Time, scoped, col string) ([]OverviewModel, error) {
	rows, err := s.pool.Query(ctx, `
        SELECT `+col+`, count(*), coalesce(sum(total_tokens), 0),
               sum(cost) FILTER (WHERE cost IS NOT NULL), count(cost),
               count(*) FILTER (WHERE cost IS NULL)
        FROM fg_request_logs
        WHERE ts >= $1 AND ts < $2`+scoped+`
        GROUP BY 1
        ORDER BY count(*) DESC
        LIMIT 10`, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []OverviewModel{}
	table := s.pricingTable()
	for rows.Next() {
		var m OverviewModel
		var storedCost *float64
		var knownCostRows, unknownCostRows int64
		if err := rows.Scan(&m.Name, &m.Requests, &m.TotalTokens, &storedCost, &knownCostRows, &unknownCostRows); err != nil {
			return nil, err
		}
		m.RecordedCost = newRecordedCostSummary()
		m.RecordedCost.add(storedCost, knownCostRows, unknownCostRows)
		m.CurrentPriceEstimate = newCurrentPriceEstimate(table)
		out = append(out, m)
	}
	return out, rows.Err()
}
