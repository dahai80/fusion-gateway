package insights

import (
	"context"
	"fmt"
	"time"
)

type LatencyBucket struct {
	Bucket          string   `json:"bucket"`
	Requests        int64    `json:"requests"`
	TTFTP50MS       *float64 `json:"ttft_p50_ms"`
	TTFTP95MS       *float64 `json:"ttft_p95_ms"`
	TTFTP99MS       *float64 `json:"ttft_p99_ms"`
	TPOTP50MS       *float64 `json:"tpot_p50_ms"`
	TPOTP95MS       *float64 `json:"tpot_p95_ms"`
	TPOTP99MS       *float64 `json:"tpot_p99_ms"`
	P50MS           *float64 `json:"p50_ms"`
	P95MS           *float64 `json:"p95_ms"`
	P99MS           *float64 `json:"p99_ms"`
	AvgDuration     *float64 `json:"avg_duration_ms"`
	ErrorCount      int64    `json:"error_count"`
	DurationSamples int64    `json:"duration_samples"`
	TTFTSamples     int64    `json:"ttft_samples"`
	TPOTSamples     int64    `json:"tpot_samples"`
}

type LatencyResponse struct {
	From        string          `json:"from"`
	To          string          `json:"to"`
	Granularity string          `json:"granularity"`
	Backend     string          `json:"backend,omitempty"`
	Model       string          `json:"model,omitempty"`
	ProjectID   string          `json:"project_id,omitempty"`
	Series      []LatencyBucket `json:"series"`
	Meta        ResponseMeta    `json:"meta"`
}

func (s *Service) Latency(ctx context.Context, fromStr, toStr, gran, backend, model, projectID string, timezones ...string) (*LatencyResponse, error) {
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
	investigation := Investigation{
		Window:             InvestigationWindow{From: from.Format(time.RFC3339), To: to.Format(time.RFC3339), Timezone: timezone, Granularity: unit},
		Population:         PopulationGeneration,
		Filters:            InvestigationFilters{Backend: backend, Model: model, ProjectID: projectID},
		AggregationVersion: "v1",
	}
	filter, err := populationFilter(PopulationGeneration)
	if err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `
        SELECT (date_trunc($1, ts AT TIME ZONE $7) AT TIME ZONE $7) AS bucket,
               count(*) AS requests,
               percentile_cont(0.5) WITHIN GROUP (ORDER BY ttft_ms) FILTER (WHERE is_stream AND ttft_ms IS NOT NULL AND ttft_ms > 0),
               percentile_cont(0.95) WITHIN GROUP (ORDER BY ttft_ms) FILTER (WHERE is_stream AND ttft_ms IS NOT NULL AND ttft_ms > 0),
               percentile_cont(0.99) WITHIN GROUP (ORDER BY ttft_ms) FILTER (WHERE is_stream AND ttft_ms IS NOT NULL AND ttft_ms > 0),
               percentile_cont(0.5) WITHIN GROUP (ORDER BY tpot_ms) FILTER (WHERE tpot_ms IS NOT NULL AND tpot_ms > 0),
               percentile_cont(0.95) WITHIN GROUP (ORDER BY tpot_ms) FILTER (WHERE tpot_ms IS NOT NULL AND tpot_ms > 0),
               percentile_cont(0.99) WITHIN GROUP (ORDER BY tpot_ms) FILTER (WHERE tpot_ms IS NOT NULL AND tpot_ms > 0),
               percentile_cont(0.5) WITHIN GROUP (ORDER BY duration_ms) FILTER (WHERE duration_ms IS NOT NULL AND duration_ms > 0),
               percentile_cont(0.95) WITHIN GROUP (ORDER BY duration_ms) FILTER (WHERE duration_ms IS NOT NULL AND duration_ms > 0),
               percentile_cont(0.99) WITHIN GROUP (ORDER BY duration_ms) FILTER (WHERE duration_ms IS NOT NULL AND duration_ms > 0),
               avg(duration_ms) FILTER (WHERE duration_ms IS NOT NULL AND duration_ms > 0),
               count(*) FILTER (WHERE NOT is_success),
               count(duration_ms) FILTER (WHERE duration_ms IS NOT NULL AND duration_ms > 0),
               count(ttft_ms) FILTER (WHERE is_stream AND ttft_ms IS NOT NULL AND ttft_ms > 0),
               count(tpot_ms) FILTER (WHERE tpot_ms IS NOT NULL AND tpot_ms > 0)
        FROM fg_request_logs
        WHERE ts >= $2 AND ts < $3`+filter+`
          AND ($4 = '' OR backend = $4)
          AND ($5 = '' OR model = $5)
          AND ($6 = '' OR project_id = $6)
        GROUP BY 1
        ORDER BY 1`, unit, from, to, backend, model, projectID, timezone)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	resp := &LatencyResponse{
		From: from.Format(time.RFC3339), To: to.Format(time.RFC3339),
		Granularity: unit, Backend: backend, Model: model, ProjectID: projectID,
		Series: []LatencyBucket{},
	}
	for rows.Next() {
		var b LatencyBucket
		var bucket time.Time
		if err := rows.Scan(&bucket, &b.Requests, &b.TTFTP50MS, &b.TTFTP95MS,
			&b.TTFTP99MS, &b.TPOTP50MS, &b.TPOTP95MS, &b.TPOTP99MS,
			&b.P50MS, &b.P95MS, &b.P99MS,
			&b.AvgDuration, &b.ErrorCount, &b.DurationSamples, &b.TTFTSamples, &b.TPOTSamples); err != nil {
			return nil, err
		}
		b.Bucket, err = bucketTimestamp(bucket, timezone)
		if err != nil {
			return nil, err
		}
		resp.Series = append(resp.Series, b)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var denominator int64
	var durationSamples, ttftSamples, tpotSamples int64
	for _, bucket := range resp.Series {
		denominator += bucket.Requests
		durationSamples += bucket.DurationSamples
		ttftSamples += bucket.TTFTSamples
		tpotSamples += bucket.TPOTSamples
	}
	var earliestSample, latestSample, watermark *time.Time
	row := s.pool.QueryRow(ctx, `SELECT min(ts), max(ts), max(ts) FROM fg_request_logs WHERE ts >= $1 AND ts < $2`+filter+`
		AND ($3 = '' OR backend = $3) AND ($4 = '' OR model = $4) AND ($5 = '' OR project_id = $5)`,
		from, to, backend, model, projectID)
	if err := row.Scan(&earliestSample, &latestSample, &watermark); err != nil {
		return nil, err
	}
	var persistence *PersistenceSnapshot
	if snapshot, available := s.SnapshotPersistence(); available {
		persistence = &snapshot
	}
	coverage := BuildCoverage(denominator, denominator, false, earliestSample, latestSample, watermark, persistence, nil, nil)
	metrics := map[string]MetricMeta{}
	for _, name := range []string{"duration_p50_ms", "duration_p95_ms", "duration_p99_ms"} {
		metrics[name] = latencyMetric(PopulationGeneration, "ms", denominator, durationSamples)
	}
	for _, name := range []string{"ttft_p50_ms", "ttft_p95_ms", "ttft_p99_ms"} {
		metrics[name] = latencyMetric(PopulationStreamingGeneration, "ms", ttftSamples, ttftSamples)
	}
	for _, name := range []string{"tpot_p50_ms", "tpot_p95_ms", "tpot_p99_ms"} {
		metrics[name] = latencyMetric(PopulationGeneration, "ms/token", denominator, tpotSamples)
	}
	status := "current"
	message := ""
	if denominator == 0 {
		status = "empty"
	}
	var lastSuccessAt *time.Time
	now := time.Now().UTC()
	lastSuccessAt = &now
	resp.Meta = ResponseMeta{
		GeneratedAt: now, Investigation: investigation,
		Sources:  []SourceStatus{{Name: "request_logs", Status: status, LastSuccessAt: lastSuccessAt, Message: message}},
		Coverage: coverage, Metrics: metrics,
	}
	return resp, nil
}

func latencyMetric(population Population, unit string, denominator, samples int64) MetricMeta {
	provenance := ProvenanceMeasured
	if samples == 0 {
		provenance = ProvenanceNotCollected
	}
	return MetricMeta{
		Unit: unit, Population: string(population), Denominator: denominator,
		SampleCount: samples, ExcludedCount: denominator - samples, Provenance: provenance,
	}
}
