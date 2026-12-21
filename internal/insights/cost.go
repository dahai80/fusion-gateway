package insights

type RecordedCostSummary struct {
	Total              *float64         `json:"total"`
	KnownRows          int64            `json:"known_rows"`
	UnknownRows        int64            `json:"unknown_rows"`
	RequestDenominator int64            `json:"request_denominator"`
	Provenance         MetricProvenance `json:"provenance"`
}

type CurrentPriceEstimate struct {
	Total            *float64         `json:"total"`
	PricingSnapshot  string           `json:"pricing_snapshot"`
	MatchedRows      int64            `json:"matched_rows"`
	UnmatchedRows    int64            `json:"unmatched_rows"`
	MissingTokenRows int64            `json:"missing_token_rows"`
	Provenance       MetricProvenance `json:"provenance"`
}
