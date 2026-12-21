package insights

import (
	"fmt"
	"log/slog"
	"time"
)

type Population string

const (
	PopulationAllRequests         Population = "all_requests"
	PopulationGeneration          Population = "generation"
	PopulationStreamingGeneration Population = "streaming_generation"
	PopulationGenerationWithTTFT  Population = "generation_with_ttft"
)

type MetricProvenance string

const (
	ProvenanceMeasured     MetricProvenance = "measured"
	ProvenanceDerived      MetricProvenance = "derived"
	ProvenanceEstimated    MetricProvenance = "estimated"
	ProvenanceNotCollected MetricProvenance = "not_collected"
)

type InvestigationWindow struct {
	From        string `json:"from"`
	To          string `json:"to"`
	Timezone    string `json:"timezone"`
	Granularity string `json:"granularity"`
	Period      string `json:"period,omitempty"`
}

type InvestigationFilters struct {
	ProjectID   string `json:"project_id,omitempty"`
	Backend     string `json:"backend,omitempty"`
	BackendType string `json:"backend_type,omitempty"`
	Model       string `json:"model,omitempty"`
	Endpoint    string `json:"endpoint,omitempty"`
	IsStream    *bool  `json:"is_stream,omitempty"`
	IsSuccess   *bool  `json:"is_success,omitempty"`
	Scenario    string `json:"scenario,omitempty"`
}

type Investigation struct {
	Window             InvestigationWindow  `json:"window"`
	Population         Population           `json:"population"`
	Filters            InvestigationFilters `json:"filters"`
	AggregationVersion string               `json:"aggregation_version"`
}

type SourceStatus struct {
	Name          string     `json:"name"`
	Status        string     `json:"status"`
	LastSuccessAt *time.Time `json:"last_success_at"`
	Message       string     `json:"message,omitempty"`
}

type Coverage struct {
	ReturnedRows             int64      `json:"returned_rows"`
	TotalRows                *int64     `json:"total_rows"`
	Truncated                bool       `json:"truncated"`
	EarliestSampleAt         *time.Time `json:"earliest_sample_at"`
	LatestSampleAt           *time.Time `json:"latest_sample_at"`
	LatestPersistedAt        *time.Time `json:"latest_persisted_at"`
	PersistenceEnqueued      *int64     `json:"persistence_enqueued"`
	PersistenceWritten       *int64     `json:"persistence_written"`
	PersistenceDropped       *int64     `json:"persistence_dropped"`
	CollectionErrorIntervals int64      `json:"collection_error_intervals"`
	Limitations              []string   `json:"limitations"`
}

type MetricMeta struct {
	Unit          string           `json:"unit"`
	Denominator   int64            `json:"denominator"`
	SampleCount   int64            `json:"sample_count"`
	ExcludedCount int64            `json:"excluded_count"`
	Provenance    MetricProvenance `json:"provenance"`
}

type ResponseMeta struct {
	GeneratedAt   time.Time             `json:"generated_at"`
	Investigation Investigation         `json:"investigation"`
	Sources       []SourceStatus        `json:"sources"`
	Coverage      Coverage              `json:"coverage"`
	Metrics       map[string]MetricMeta `json:"metrics"`
}

type TimeInterval struct {
	From time.Time `json:"from"`
	To   time.Time `json:"to"`
}

func populationFilter(population Population) (string, error) {
	switch population {
	case "", PopulationAllRequests:
		return "", nil
	case PopulationGeneration:
		return llmEndpointFilter, nil
	case PopulationStreamingGeneration:
		return llmEndpointFilter + " AND is_stream", nil
	case PopulationGenerationWithTTFT:
		return llmEndpointFilter + " AND ttft_ms IS NOT NULL AND ttft_ms > 0", nil
	default:
		slog.Warn("invalid investigation population", "population", population)
		return "", fmt.Errorf("invalid population %q", population)
	}
}

func filterSQL(investigation Investigation) (string, []any, error) {
	clause, err := populationFilter(investigation.Population)
	if err != nil {
		return "", nil, err
	}
	args := make([]any, 0, 8)
	add := func(expression string, value any) {
		args = append(args, value)
		clause += fmt.Sprintf(" AND %s = $%d", expression, len(args))
	}
	filters := investigation.Filters
	if filters.ProjectID != "" {
		add("project_id", filters.ProjectID)
	}
	if filters.Backend != "" {
		add("backend", filters.Backend)
	}
	if filters.BackendType != "" {
		add("backend_type", filters.BackendType)
	}
	if filters.Model != "" {
		add("model", filters.Model)
	}
	if filters.Endpoint != "" {
		add("endpoint", filters.Endpoint)
	}
	if filters.Scenario != "" {
		add("scenario", filters.Scenario)
	}
	if filters.IsStream != nil {
		add("is_stream", *filters.IsStream)
	}
	if filters.IsSuccess != nil {
		add("is_success", *filters.IsSuccess)
	}
	return clause, args, nil
}
