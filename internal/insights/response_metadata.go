package insights

import (
	"fmt"
	"time"
)

func (s *Service) responseMeta(investigation Investigation, returned int64, earliest, latest, watermark *time.Time, sources []SourceStatus) ResponseMeta {
	now := time.Now().UTC()
	for index := range sources {
		if sources[index].LastSuccessAt == nil && sourceQueryCompleted(sources[index].Status) {
			sources[index].LastSuccessAt = &now
		}
	}
	var persistence *PersistenceSnapshot
	if snapshot, available := s.SnapshotPersistence(); available {
		persistence = &snapshot
	}
	return ResponseMeta{
		GeneratedAt: now, Investigation: investigation, Sources: sources,
		Coverage: BuildCoverage(returned, returned, false, earliest, latest, watermark, persistence, nil, nil),
		Metrics:  map[string]MetricMeta{},
	}
}

func sourceQueryCompleted(status string) bool {
	switch status {
	case "current", "empty", "partial":
		return true
	default:
		return false
	}
}

func investigationFor(from, to time.Time, timezone, granularity string, population Population, filters InvestigationFilters) Investigation {
	return Investigation{
		Window:     InvestigationWindow{From: from.Format(time.RFC3339), To: to.Format(time.RFC3339), Timezone: timezone, Granularity: granularity},
		Population: population, Filters: filters, AggregationVersion: "v1",
	}
}

func sourceStatuses(requestRows int64, hardwareRows ...int64) []SourceStatus {
	status := "current"
	if requestRows == 0 {
		status = "empty"
	}
	sources := []SourceStatus{{Name: "request_logs", Status: status}}
	if len(hardwareRows) > 0 {
		hardwareStatus := "current"
		if hardwareRows[0] == 0 {
			hardwareStatus = "unavailable"
		}
		message := ""
		if hardwareStatus == "unavailable" {
			message = "no hardware samples in this window"
		}
		sources = append(sources, SourceStatus{Name: "hardware", Status: hardwareStatus, Message: message})
	}
	return sources
}

func eventSourceStatuses(rows int64) []SourceStatus {
	return []SourceStatus{sourceStatus("gateway_events", rows)}
}

func hardwareSourceStatuses(rows int64) []SourceStatus {
	return []SourceStatus{sourceStatus("hardware", rows)}
}

func sourceStatus(name string, rows int64) SourceStatus {
	status := "current"
	message := ""
	if rows == 0 {
		status = "empty"
		message = fmt.Sprintf("no %s rows in this window", name)
	}
	return SourceStatus{Name: name, Status: status, Message: message}
}
