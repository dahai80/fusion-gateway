package insights

import (
	"context"
	"fmt"
	"log/slog"
	"time"
)

func (s *Service) WindowMetadata(ctx context.Context, fromStr, toStr, scope, dimension string, returned int, kind string) (ResponseMeta, error) {
	from, to, err := windowBounds(fromStr, toStr)
	if err != nil {
		return ResponseMeta{}, err
	}
	population := PopulationGeneration
	if scopeLabel(scope) == "all" {
		population = PopulationAllRequests
	}
	where := ""
	groupBy := ""
	switch kind {
	case "errors":
		where = " AND NOT is_success"
		groupBy = " GROUP BY endpoint, status_code, coalesce(error_message, '')"
	case "spend":
		groupBy = " GROUP BY coalesce(api_key_name, '')"
	case "summary":
		column, ok := summaryColumn(dimension)
		if !ok {
			return ResponseMeta{}, fmt.Errorf("unknown group_by dimension %q", dimension)
		}
		groupBy = " GROUP BY " + column
	default:
		return ResponseMeta{}, fmt.Errorf("unknown window metadata kind %q", kind)
	}
	var rows int64
	var earliest, latest *time.Time
	query := `SELECT count(*), min(bucket), max(bucket) FROM (SELECT min(ts) AS bucket FROM fg_request_logs WHERE ts >= $1 AND ts < $2` + scopeClause(scope) + where + groupBy + `) groups`
	if err := s.pool.QueryRow(ctx, query, from, to).Scan(&rows, &earliest, &latest); err != nil {
		slog.Error("window metadata query failed", "kind", kind, "error", err)
		return ResponseMeta{}, err
	}
	meta := s.responseMeta(investigationFor(from, to, "UTC", "", population, InvestigationFilters{}), rows, earliest, latest, latest, sourceStatuses(rows))
	meta.Coverage.ReturnedRows = int64(returned)
	meta.Coverage.TotalRows = &rows
	meta.Coverage.Truncated = int64(returned) < rows
	return meta, nil
}
