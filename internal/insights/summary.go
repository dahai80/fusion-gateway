// Summary group-by (P2, #564): Portkey-style any-dimension aggregation over
// the request window — requests / errors / success rate / tokens / priced
// cost / duration p95 grouped by one whitelisted column. Dimensions are
// hard-whitelisted: caller input never reaches the SQL splice unguarded.
package insights

import (
	"context"
	"fmt"
	"sort"
)

// summaryColumns maps the public dimension name to the physical column.
// Anything not in this map is rejected by summaryColumn.
var summaryColumns = map[string]string{
	"model":        "model",
	"backend":      "backend",
	"endpoint":     "endpoint",
	"api_key_name": "api_key_name",
	"scenario":     "scenario",
}

// summaryColumn resolves and guards the group-by dimension. An empty
// dimension defaults to model (dashboard default view); unknown names are
// rejected — never interpolated.
func summaryColumn(dimension string) (string, bool) {
	if dimension == "" {
		return "model", true
	}
	col, ok := summaryColumns[dimension]
	return col, ok
}

// SummaryRow is one group's window aggregation (cost priced at read time).
type SummaryRow struct {
	Name                 string               `json:"name"`
	Requests             int64                `json:"requests"`
	Errors               int64                `json:"errors"`
	SuccessRate          float64              `json:"success_rate"`
	InputTokens          int64                `json:"input_tokens"`
	OutputTokens         int64                `json:"output_tokens"`
	TotalTokens          int64                `json:"total_tokens"`
	RecordedCost         RecordedCostSummary  `json:"recorded_cost"`
	CurrentPriceEstimate CurrentPriceEstimate `json:"current_price_estimate"`
	DurationP95Ms        float64              `json:"duration_p95_ms"`
}

// Summary aggregates the window grouped by one whitelisted dimension,
// cost-desc. The query groups by (dimension, model) so the pricing pass can
// price each group's model mix; the p95 window function is computed per
// dimension before the outer group-by. LLM-scoped like Overview.
func (s *Service) Summary(ctx context.Context, fromStr, toStr, dimension, scope string, limit int) ([]SummaryRow, error) {
	col, ok := summaryColumn(dimension)
	if !ok {
		return nil, fmt.Errorf("unknown group_by dimension %q (allowed: model, backend, endpoint, api_key_name, scenario)", dimension)
	}
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	from, to, err := windowBounds(fromStr, toStr)
	if err != nil {
		return nil, fmt.Errorf("summary window: %w", err)
	}
	rows, err := s.pool.Query(ctx, `
        SELECT `+col+`, model, count(*),
               count(*) FILTER (WHERE NOT is_success),
               coalesce(sum(input_tokens), 0),
               coalesce(sum(output_tokens), 0),
               coalesce(sum(total_tokens), 0),
               sum(cost) FILTER (WHERE cost IS NOT NULL),
               count(cost),
               count(*) FILTER (WHERE cost IS NULL),
               sum(input_tokens) FILTER (WHERE input_tokens IS NOT NULL AND output_tokens IS NOT NULL),
               sum(output_tokens) FILTER (WHERE input_tokens IS NOT NULL AND output_tokens IS NOT NULL),
               (input_tokens IS NULL OR output_tokens IS NULL) AS missing_tokens
        FROM fg_request_logs
        WHERE ts >= $1 AND ts < $2`+scopeClause(scope)+`
        GROUP BY 1, 2, 13`, from, to)
	if err != nil {
		return nil, fmt.Errorf("summary query: %w", err)
	}
	defer rows.Close()
	table := s.pricingTable()
	// p95 per dimension in its own aggregate (percentile_cont is an
	// ordered-set aggregate — no window form, so it cannot ride the
	// (dimension, model) group-by).
	p95Rows, err := s.pool.Query(ctx, `
        SELECT `+col+`, coalesce(percentile_cont(0.95) WITHIN GROUP (ORDER BY duration_ms) FILTER (WHERE duration_ms > 0), 0)
        FROM fg_request_logs
        WHERE ts >= $1 AND ts < $2`+scopeClause(scope)+`
        GROUP BY 1`, from, to)
	if err != nil {
		return nil, fmt.Errorf("summary p95 query: %w", err)
	}
	defer p95Rows.Close()
	p95By := map[string]float64{}
	for p95Rows.Next() {
		var name string
		var p95 float64
		if err := p95Rows.Scan(&name, &p95); err != nil {
			return nil, fmt.Errorf("summary p95 scan: %w", err)
		}
		p95By[name] = p95
	}
	if err := p95Rows.Err(); err != nil {
		return nil, err
	}
	type acc struct {
		row      SummaryRow
		recorded RecordedCostSummary
		estimate CurrentPriceEstimate
	}
	byName := map[string]*acc{}
	var order []string
	for rows.Next() {
		var name, model string
		var reqs, errs, inTok, outTok, totTok int64
		var stored *float64
		var knownCostRows, unknownCostRows int64
		var pricedInputTokens, pricedOutputTokens *int64
		var missingTokens bool
		if err := rows.Scan(&name, &model, &reqs, &errs, &inTok, &outTok, &totTok, &stored,
			&knownCostRows, &unknownCostRows, &pricedInputTokens, &pricedOutputTokens, &missingTokens); err != nil {
			return nil, fmt.Errorf("summary scan: %w", err)
		}
		a, ok := byName[name]
		if !ok {
			a = &acc{recorded: newRecordedCostSummary(), estimate: newCurrentPriceEstimate(table)}
			byName[name] = a
			order = append(order, name)
		}
		a.row.Name = name
		a.row.Requests += reqs
		a.row.Errors += errs
		a.row.InputTokens += inTok
		a.row.OutputTokens += outTok
		a.row.TotalTokens += totTok
		a.row.DurationP95Ms = p95By[name]
		a.recorded.add(stored, knownCostRows, unknownCostRows)
		if missingTokens {
			a.estimate.MissingTokenRows += reqs
			if _, matched := priceFor(table, model); !matched {
				a.estimate.UnmatchedRows += reqs
			}
		} else {
			a.estimate.add(table, model, pricedInputTokens, pricedOutputTokens, reqs)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]SummaryRow, 0, len(order))
	for _, name := range order {
		a := byName[name]
		a.row.RecordedCost = a.recorded
		a.row.CurrentPriceEstimate = a.estimate
		if a.row.Requests > 0 {
			a.row.SuccessRate = float64(a.row.Requests-a.row.Errors) / float64(a.row.Requests)
		}
		out = append(out, a.row)
	}
	sort.Slice(out, func(i, j int) bool {
		return optionalTotal(out[i].CurrentPriceEstimate.Total) > optionalTotal(out[j].CurrentPriceEstimate.Total)
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// RescuedCounts counts gateway strategy interventions in the window
// (Portkey's "rescued by gateway" tile): breaker trips that diverted to
// cloud and cloud-overflow cooldowns. Events come from fg_gateway_events.
type RescuedCounts struct {
	RescuedRequests int64 `json:"rescued_requests"`
	BreakerTrips    int64 `json:"breaker_trips"`
	CloudOverflows  int64 `json:"cloud_overflows"`
	Total           int64 `json:"total"`
}

// Rescued tallies breaker_tripped + cloud_overflow events over the window.
func (s *Service) Rescued(ctx context.Context, fromStr, toStr string) (*RescuedCounts, error) {
	from, to, err := windowBounds(fromStr, toStr)
	if err != nil {
		return nil, fmt.Errorf("rescued window: %w", err)
	}
	rows, err := s.pool.Query(ctx, `
        SELECT event, count(*)
        FROM fg_gateway_events
        WHERE event IN ('breaker_tripped', 'cloud_overflow')
          AND ts >= $1 AND ts < $2
        GROUP BY 1`, from, to)
	if err != nil {
		return nil, fmt.Errorf("rescued query: %w", err)
	}
	defer rows.Close()
	out := &RescuedCounts{}
	if err := s.pool.QueryRow(ctx, `
        SELECT count(*)
        FROM fg_request_logs
        WHERE fallback_used AND is_success AND ts >= $1 AND ts < $2`, from, to).Scan(&out.RescuedRequests); err != nil {
		return nil, fmt.Errorf("rescued request query: %w", err)
	}
	for rows.Next() {
		var event string
		var n int64
		if err := rows.Scan(&event, &n); err != nil {
			return nil, fmt.Errorf("rescued scan: %w", err)
		}
		switch event {
		case "breaker_tripped":
			out.BreakerTrips = n
		case "cloud_overflow":
			out.CloudOverflows = n
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out.Total = out.BreakerTrips + out.CloudOverflows
	return out, nil
}
