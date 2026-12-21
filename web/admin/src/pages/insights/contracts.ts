export type Population =
    | "all_requests"
    | "generation"
    | "streaming_generation"
    | "generation_with_ttft";

export type Granularity = "minute" | "hour" | "day";
export type MetricProvenance = "measured" | "derived" | "estimated" | "not_collected";
export type PanelState = "loading" | "refreshing" | "current" | "stale" | "failed" | "partial" | "empty";
export type ExportState = "complete" | "failed";

export interface InvestigationState {
    from: string;
    to: string;
    timezone: string;
    granularity: Granularity;
    population: Population;
    project_id: string;
    backend: string;
    backend_type: string;
    model: string;
    endpoint: string;
    is_stream: boolean | null;
    is_success: boolean | null;
    scenario: string;
    aggregation_version: string;
}

export interface NullableMetric<T> {
    value: T | null;
    provenance: MetricProvenance;
}

export interface SourceStatus {
    name: string;
    status: string;
    last_success_at: string | null;
    message?: string;
}

export interface Coverage {
    returned_rows: number;
    total_rows: number | null;
    truncated: boolean;
    earliest_sample_at: string | null;
    latest_sample_at: string | null;
    latest_persisted_at: string | null;
    persistence_enqueued: number | null;
    persistence_written: number | null;
    persistence_dropped: number | null;
    collection_error_intervals: number;
    limitations: string[];
}

export interface MetricMeta {
    unit: string;
    population: Population;
    denominator: number;
    sample_count: number;
    excluded_count: number;
    provenance: MetricProvenance;
}

export interface ResponseMeta {
    generated_at: string;
    investigation: {
        window: {
            from: string;
            to: string;
            timezone: string;
            granularity: Granularity;
            period?: string;
        };
        population: Population;
        filters: Omit<InvestigationState, "from" | "to" | "timezone" | "granularity" | "population" | "aggregation_version">;
        aggregation_version: string;
    };
    sources: SourceStatus[];
    coverage: Coverage;
    metrics: Record<string, MetricMeta>;
}

export interface ExportMetadata {
    version: "fusion.gateway.investigation-export.v1";
    type: "metadata" | "row" | "complete" | "failed";
    meta?: ResponseMeta;
    state?: ExportState;
    error?: string;
}
