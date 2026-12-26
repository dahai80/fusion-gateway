export interface RecordedCost {
    total: number | null;
    known_rows?: number;
    unknown_rows?: number;
}

export interface CurrentPriceEstimate {
    total: number | null;
    matched_rows?: number;
    unmatched_rows?: number;
    missing_token_rows?: number;
}

export const metricOrUnknown = (value: number | null | undefined, digits = 0): string =>
    value === null || value === undefined ? "Unknown" : value.toFixed(digits);

export const millisecondMetric = (value: number | null | undefined): string =>
    value === null || value === undefined ? "Unknown" : `${Math.round(value)} ms`;

export const recordedCostMetric = (value: RecordedCost | null | undefined): string =>
    value?.total === null || value?.total === undefined ? "Unknown" : value.total.toFixed(4);

export const estimatedCostMetric = (value: CurrentPriceEstimate | null | undefined): string =>
    value?.total === null || value?.total === undefined ? "Unknown" : value.total.toFixed(4);

export const optionalTotal = (value: { total: number | null } | null | undefined): number =>
    value?.total ?? 0;
