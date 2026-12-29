package insights

import (
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"strconv"
)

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

func PricingIdentity(table map[string]ModelPrice) string {
	prefixes := make([]string, 0, len(table))
	for prefix := range table {
		prefixes = append(prefixes, prefix)
	}
	sort.Strings(prefixes)
	hash := sha256.New()
	for _, prefix := range prefixes {
		price := table[prefix]
		hash.Write([]byte(strconv.Quote(prefix)))
		hash.Write([]byte{0})
		hash.Write([]byte(strconv.FormatFloat(price.InputPerMTok, 'g', -1, 64)))
		hash.Write([]byte{0})
		hash.Write([]byte(strconv.FormatFloat(price.OutputPerMTok, 'g', -1, 64)))
		hash.Write([]byte{0xff})
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func newRecordedCostSummary() RecordedCostSummary {
	return RecordedCostSummary{Provenance: ProvenanceNotCollected}
}

func (summary *RecordedCostSummary) add(total *float64, knownRows, unknownRows int64) {
	summary.KnownRows += knownRows
	summary.UnknownRows += unknownRows
	summary.RequestDenominator += knownRows + unknownRows
	if total != nil {
		value := *total
		if summary.Total == nil {
			summary.Total = &value
		} else {
			*summary.Total += value
		}
	}
	if summary.KnownRows > 0 {
		summary.Provenance = ProvenanceMeasured
	}
}

func (summary *RecordedCostSummary) merge(other RecordedCostSummary) {
	summary.add(other.Total, other.KnownRows, other.UnknownRows)
}

func newCurrentPriceEstimate(table map[string]ModelPrice) CurrentPriceEstimate {
	return CurrentPriceEstimate{
		PricingSnapshot: PricingIdentity(table),
		Provenance:      ProvenanceNotCollected,
	}
}

func (estimate *CurrentPriceEstimate) add(table map[string]ModelPrice, model string, inputTokens, outputTokens *int64, requests int64) {
	price, matched := priceFor(table, model)
	if !matched {
		estimate.UnmatchedRows += requests
		return
	}
	if inputTokens == nil || outputTokens == nil {
		estimate.MissingTokenRows += requests
		return
	}
	total := float64(*inputTokens)/1e6*price.InputPerMTok + float64(*outputTokens)/1e6*price.OutputPerMTok
	if estimate.Total == nil {
		estimate.Total = &total
	} else {
		*estimate.Total += total
	}
	estimate.MatchedRows += requests
	estimate.Provenance = ProvenanceEstimated
}

func optionalTotal(total *float64) float64 {
	if total == nil {
		return 0
	}
	return *total
}

func (estimate *CurrentPriceEstimate) merge(other CurrentPriceEstimate) {
	estimate.MatchedRows += other.MatchedRows
	estimate.UnmatchedRows += other.UnmatchedRows
	estimate.MissingTokenRows += other.MissingTokenRows
	if other.Total != nil {
		value := *other.Total
		if estimate.Total == nil {
			estimate.Total = &value
		} else {
			*estimate.Total += value
		}
	}
	if estimate.MatchedRows > 0 {
		estimate.Provenance = ProvenanceEstimated
	}
}
