import type { Granularity, InvestigationState, Population } from "./contracts";

const populations = new Set<Population>(["all_requests", "generation", "streaming_generation", "generation_with_ttft"]);
const granularities = new Set<Granularity>(["minute", "hour", "day"]);
const filterKeys = ["project_id", "backend", "backend_type", "model", "endpoint", "scenario"] as const;
const periods: Record<string, number> = { "24h": 24 * 60 * 60 * 1000, "7d": 7 * 24 * 60 * 60 * 1000, "30d": 30 * 24 * 60 * 60 * 1000 };

function absoluteTime(raw: string | null, fallback: string): string {
    if (!raw) return fallback;
    const parsed = new Date(raw);
    return Number.isNaN(parsed.getTime()) ? fallback : raw;
}

function timezoneName(raw: string | null): string {
    const timezone = raw || "UTC";
    if (/^[+-]\d{2}:\d{2}$/.test(timezone)) return timezone;
    try {
        new Intl.DateTimeFormat("en-US", { timeZone: timezone }).format();
        return timezone;
    } catch {
        return "UTC";
    }
}

function optionalBoolean(raw: string | null): boolean | null {
    return raw === "true" ? true : raw === "false" ? false : null;
}

export function parseInvestigationURL(search: string, now = new Date()): InvestigationState {
    const params = new URLSearchParams(search);
    const to = absoluteTime(params.get("to"), now.toISOString());
    const defaultFrom = new Date(new Date(to).getTime() - periods["24h"]).toISOString();
    let from = absoluteTime(params.get("from"), defaultFrom);
    const period = params.get("period");
    if (period && period in periods) {
        from = new Date(now.getTime() - periods[period]).toISOString();
    }
    const population = params.get("population") as Population;
    const granularity = params.get("granularity") as Granularity;
    const state: InvestigationState = {
        from,
        to: period && period in periods ? now.toISOString() : to,
        timezone: timezoneName(params.get("timezone")),
        granularity: granularities.has(granularity) ? granularity : "hour",
        population: populations.has(population) ? population : "all_requests",
        project_id: "",
        backend: "",
        backend_type: "",
        model: "",
        endpoint: "",
        is_stream: optionalBoolean(params.get("is_stream")),
        is_success: optionalBoolean(params.get("is_success")),
        scenario: "",
        aggregation_version: "v1",
    };
    for (const key of filterKeys) state[key] = params.get(key) || "";
    return state;
}

export function investigationQueryParams(state: InvestigationState): Record<string, unknown> {
    const query: Record<string, unknown> = {
        from: state.from,
        to: state.to,
        timezone: state.timezone,
        granularity: state.granularity,
        population: state.population,
        aggregation_version: state.aggregation_version,
    };
    for (const key of filterKeys) {
        if (state[key]) query[key] = state[key];
    }
    if (state.is_stream !== null) query.is_stream = state.is_stream;
    if (state.is_success !== null) query.is_success = state.is_success;
    return query;
}

export type InvestigationView = "latency" | "capacityHeatmap";

const viewPopulations: Record<InvestigationView, Population> = {
    latency: "generation",
    capacityHeatmap: "generation",
};

export function viewInvestigationParams(state: InvestigationState, view: InvestigationView): Record<string, unknown> {
    const query = investigationQueryParams(state);
    query.population = viewPopulations[view];
    if (view === "capacityHeatmap") {
        query.timezone = "UTC";
        query.granularity = "hour";
    }
    const unsupported: string[] = [];
    for (const key of ["is_stream", "is_success"] as const) {
        if (state[key] !== null) {
            delete query[key];
            unsupported.push(key);
        }
    }
    if (unsupported.length > 0) query.unsupported_filters = unsupported.join(",");
    return query;
}

export function investigationSearchQuery(state: InvestigationState, page: number): Record<string, unknown> {
    const query: Record<string, unknown> = {
        ...investigationQueryParams(state),
        limit: 50,
        offset: Math.max(0, page - 1) * 50,
    };
    return query;
}

export function investigationURL(state: InvestigationState): string {
    const params = new URLSearchParams({
        from: state.from,
        to: state.to,
        timezone: state.timezone,
        granularity: state.granularity,
        population: state.population,
        aggregation_version: state.aggregation_version,
    });
    for (const key of filterKeys) {
        if (state[key]) params.set(key, state[key]);
    }
    if (state.is_stream !== null) params.set("is_stream", String(state.is_stream));
    if (state.is_success !== null) params.set("is_success", String(state.is_success));
    return params.toString();
}
