import { render, screen } from "@testing-library/react";
import { describe, expect, it } from "vitest";

import PanelBoundary from "./PanelBoundary";
import { initialPanelState, startQuery, succeedQuery, failQuery } from "./panelState";
import type { ResponseMeta } from "./contracts";
import type { PanelState } from "./panelState";

const meta: ResponseMeta = {
    generated_at: "2026-12-21T12:00:00Z",
    investigation: {
        window: { from: "2026-12-20T12:00:00Z", to: "2026-12-21T12:00:00Z", timezone: "UTC", granularity: "hour" },
        population: "generation",
        filters: { project_id: "", backend: "", backend_type: "", model: "", endpoint: "", is_stream: null, is_success: null, scenario: "" },
        aggregation_version: "v1",
    },
    sources: [{ name: "request_logs", status: "partial", last_success_at: "2026-12-21T12:00:00Z", message: "hardware unavailable" }],
    coverage: { returned_rows: 1, total_rows: 1, truncated: false, earliest_sample_at: null, latest_sample_at: null, latest_persisted_at: null, persistence_enqueued: null, persistence_written: null, persistence_dropped: null, collection_error_intervals: 0, limitations: [] },
    metrics: { ttft_p50_ms: { unit: "ms", population: "generation_with_ttft", denominator: 6, sample_count: 5, excluded_count: 1, provenance: "measured" } },
};

function stateWithData<T>(data: T[] | null, key = "a") {
    const started = startQuery(initialPanelState<T[]>(), key);
    return succeedQuery(started, key, data, started.requestID, "2026-12-21T12:00:00Z", []);
}

describe("PanelBoundary", () => {
    it("keeps old metric visible with stale label", () => {
        const current = stateWithData<number>([42]);
        const started = startQuery(current, "b");
        const stale = failQuery(started, started.requestID, "request failed");
        if (stale.data === null) throw new Error("stale panel must retain previous data");
        const staleWithData: PanelState<number[]> & { data: number[] } = { ...stale, data: stale.data };
        render(<PanelBoundary state={staleWithData}>{(data) => <span>{data[0]} ms</span>}</PanelBoundary>);
        expect(screen.getByText("42 ms")).toBeInTheDocument();
        expect(screen.getByText("Stale")).toBeInTheDocument();
    });

    it("shows failure without fabricating zero", () => {
        const started = startQuery(initialPanelState<number[]>(), "a");
        const failed = failQuery(started, started.requestID, "request failed");
        render(<PanelBoundary state={failed}>{(data) => <span>{data[0]} ms</span>}</PanelBoundary>);
        expect(screen.getByText("Failed")).toBeInTheDocument();
        expect(screen.queryByText("0 ms")).not.toBeInTheDocument();
    });

    it("distinguishes successful empty data", () => {
        render(<PanelBoundary state={stateWithData([])}>{() => <span>42 ms</span>}</PanelBoundary>);
        expect(screen.getByText("No data for this population and window")).toBeInTheDocument();
        expect(screen.queryByText("42 ms")).not.toBeInTheDocument();
    });

    it("shows no-data and missing-source evidence together", () => {
        const state = { ...stateWithData([]), status: "partial" as const, missingSources: ["hardware"] };
        render(<PanelBoundary state={state}>{() => null}</PanelBoundary>);
        expect(screen.getByText("No data for this population and window")).toBeInTheDocument();
        expect(screen.getByText("Missing sources: hardware")).toBeInTheDocument();
        expect(screen.getByText("Partial")).toBeInTheDocument();
    });

    it("renders partial evidence and unknown null percentiles", () => {
        const state = stateWithData([{ value: null }]);
        const partial = { ...state, status: "partial" as const, missingSources: ["hardware"] };
        render(<PanelBoundary state={partial} meta={meta} metric="ttft_p50_ms">{(data) => <span>{data[0].value === null ? "Unknown" : `${data[0].value} ms`}</span>}</PanelBoundary>);
        expect(screen.getByText("Unknown")).toBeInTheDocument();
        expect(screen.queryByText("0 ms")).not.toBeInTheDocument();
        expect(screen.getByText(/hardware/)).toBeInTheDocument();
        expect(screen.getByText(/generation_with_ttft/)).toBeInTheDocument();
        expect(screen.getByText(/5 samples/)).toBeInTheDocument();
        expect(screen.getByText(/1 excluded/)).toBeInTheDocument();
    });
});
