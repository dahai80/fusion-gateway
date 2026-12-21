// Error + spend aggregations (#564): PG replaces the deprecated in-memory
// error ring, and per-key spend gives the operator the money view. Both are
// read-time aggregates over fg_request_logs — no migrations, endpoint-scoped
// like Overview (llm default, all for the raw audit view).
package insights

import (
	"context"
	"fmt"
	"sort"
	"time"
)

// ErrorRow is one endpoint × status × message group of failures.
type ErrorRow struct {
	Endpoint     string `json:"endpoint"`
	StatusCode   int    `json:"status_code"`
	ErrorMessage string `json:"error_message"`
	Count        int64  `json:"count"`
	LastSeen     string `json:"last_seen"`
}

// SpendRow is one API key's window spend (priced at read time).
type SpendRow struct {
	KeyName              string               `json:"key_name"`
	Requests             int64                `json:"requests"`
	Errors               int64                `json:"errors"`
	SuccessRate          float64              `json:"success_rate"`
	InputTokens          int64                `json:"input_tokens"`
	OutputTokens         int64                `json:"output_tokens"`
	TotalTokens          int64                `json:"total_tokens"`
	RecordedCost         RecordedCostSummary  `json:"recorded_cost"`
	CurrentPriceEstimate CurrentPriceEstimate `json:"current_price_estimate"`
}

// ErrorBreakdown groups failed requests by endpoint, status code, and
// message over the window (top `limit`, count desc). error_message may be
// empty (timeouts without a message) — grouped as "".
func (s *Service) ErrorBreakdown(ctx context.Context, fromStr, toStr, scope string, limit int) ([]ErrorRow, error) {
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	from, to, err := windowBounds(fromStr, toStr)
	if err != nil {
		return nil, fmt.Errorf("error breakdown window: %w", err)
	}
	rows, err := s.pool.Query(ctx, `
        SELECT endpoint, status_code, coalesce(error_message, ''), count(*), max(ts)
        FROM fg_request_logs
        WHERE NOT is_success AND ts >= $1 AND ts < $2`+scopeClause(scope)+`
        GROUP BY 1, 2, 3
        ORDER BY 4 DESC
        LIMIT $3`, from, to, limit)
	if err != nil {
		return nil, fmt.Errorf("error breakdown query: %w", err)
	}
	defer rows.Close()
	out := []ErrorRow{}
	for rows.Next() {
		var r ErrorRow
		var lastSeen time.Time
		if err := rows.Scan(&r.Endpoint, &r.StatusCode, &r.ErrorMessage, &r.Count, &lastSeen); err != nil {
			return nil, fmt.Errorf("error breakdown scan: %w", err)
		}
		r.LastSeen = lastSeen.UTC().Format(time.RFC3339Nano)
		out = append(out, r)
	}
	return out, rows.Err()
}

// SpendByKey aggregates per api_key_name over the window. Recorded settlement
// cost and current-price estimates remain separate; sorting uses estimates.
func (s *Service) SpendByKey(ctx context.Context, fromStr, toStr, scope string, limit int) ([]SpendRow, error) {
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	from, to, err := windowBounds(fromStr, toStr)
	if err != nil {
		return nil, fmt.Errorf("spend window: %w", err)
	}
	rows, err := s.pool.Query(ctx, `
        SELECT coalesce(api_key_name, '') AS key_name, model, count(*),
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
		return nil, fmt.Errorf("spend query: %w", err)
	}
	defer rows.Close()
	table := s.pricingTable()
	byKey := map[string]*SpendRow{}
	var order []string
	for rows.Next() {
		var key, model string
		var reqs, errs, inTok, outTok, totTok int64
		var storedCost *float64
		var knownCostRows, unknownCostRows int64
		var pricedInputTokens, pricedOutputTokens *int64
		var missingTokens bool
		if err := rows.Scan(&key, &model, &reqs, &errs, &inTok, &outTok, &totTok, &storedCost,
			&knownCostRows, &unknownCostRows, &pricedInputTokens, &pricedOutputTokens, &missingTokens); err != nil {
			return nil, fmt.Errorf("spend scan: %w", err)
		}
		r, ok := byKey[key]
		if !ok {
			r = &SpendRow{KeyName: key, RecordedCost: newRecordedCostSummary(), CurrentPriceEstimate: newCurrentPriceEstimate(table)}
			byKey[key] = r
			order = append(order, key)
		}
		r.Requests += reqs
		r.Errors += errs
		r.InputTokens += inTok
		r.OutputTokens += outTok
		r.TotalTokens += totTok
		r.RecordedCost.add(storedCost, knownCostRows, unknownCostRows)
		if missingTokens {
			r.CurrentPriceEstimate.MissingTokenRows += reqs
			if _, matched := priceFor(table, model); !matched {
				r.CurrentPriceEstimate.UnmatchedRows += reqs
			}
		} else {
			r.CurrentPriceEstimate.add(table, model, pricedInputTokens, pricedOutputTokens, reqs)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]SpendRow, 0, len(order))
	for _, k := range order {
		r := byKey[k]
		if r.Requests > 0 {
			r.SuccessRate = float64(r.Requests-r.Errors) / float64(r.Requests)
		}
		out = append(out, *r)
	}
	sort.Slice(out, func(i, j int) bool {
		return optionalTotal(out[i].CurrentPriceEstimate.Total) > optionalTotal(out[j].CurrentPriceEstimate.Total)
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}
