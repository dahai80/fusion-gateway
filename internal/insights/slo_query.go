package insights

import (
	"context"
	"fmt"
	"strings"
	"time"
)

type sloAggregate struct {
	denominator    int64
	metrics        []MetricMeta
	attaining      []int64
	eligible       int64
	attainingJoint int64
	earliest       *time.Time
	latest         *time.Time
}

func (s *Service) querySLO(ctx context.Context, investigation Investigation, enabled []sloMetricDefinition) (sloAggregate, error) {
	streaming := false
	for _, metric := range enabled {
		if metric.threshold != nil {
			streaming = *metric.threshold.Streaming
			break
		}
	}
	investigation.Filters.IsStream = &streaming
	success := true
	investigation.Filters.IsSuccess = &success
	filters, args, err := filterSQL(investigation)
	if err != nil {
		return sloAggregate{}, err
	}
	from, _ := time.Parse(time.RFC3339, investigation.Window.From)
	to, _ := time.Parse(time.RFC3339, investigation.Window.To)
	fromPosition := len(args) + 1
	toPosition := fromPosition + 1
	args = append(args, from, to)
	predicates := make([]string, 0, len(enabled))
	comparisons := make([]string, 0, len(enabled))
	for _, metric := range enabled {
		if metric.threshold != nil {
			predicates = append(predicates, metric.column+" IS NOT NULL")
			args = append(args, metric.threshold.TargetMS)
			comparisons = append(comparisons, fmt.Sprintf("%s <= $%d", metric.column, len(args)))
		}
	}
	eligible := strings.Join(predicates, " AND ")
	joint := strings.Join(comparisons, " AND ")
	var result sloAggregate
	scans := []any{&result.denominator, &result.earliest, &result.latest}
	query := `SELECT count(*), min(ts), max(ts)`
	for _, metric := range enabled {
		if metric.threshold == nil {
			continue
		}
		var samples, attaining int64
		scans = append(scans, &samples, &attaining)
		result.metrics = append(result.metrics, MetricMeta{Unit: "ms", Population: string(investigation.Population), Provenance: ProvenanceMeasured})
		result.attaining = append(result.attaining, 0)
		args = append(args, metric.threshold.TargetMS)
		query += fmt.Sprintf(", count(%s), count(*) FILTER (WHERE %s IS NOT NULL AND %s <= $%d)", metric.column, metric.column, metric.column, len(args))
	}
	scans = append(scans, &result.eligible, &result.attainingJoint)
	query += fmt.Sprintf(", count(*) FILTER (WHERE %s), count(*) FILTER (WHERE %s AND %s) FROM fg_request_logs WHERE ts >= $%d AND ts < $%d%s", eligible, eligible, joint, fromPosition, toPosition, filters)
	if err := s.pool.QueryRow(ctx, query, args...).Scan(scans...); err != nil {
		return sloAggregate{}, err
	}
	for index := range result.metrics {
		metricSamples := *(scans[3+index*2].(*int64))
		result.metrics[index].Denominator = result.denominator
		result.metrics[index].SampleCount = metricSamples
		result.metrics[index].ExcludedCount = result.denominator - metricSamples
		result.attaining[index] = *(scans[4+index*2].(*int64))
	}
	return result, nil
}
