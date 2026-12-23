import { render, screen } from "@testing-library/react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { MemoryRouter } from "react-router-dom";
import SLO from "./SLO";
import client from "../../api/client";
import type { SLOResponse } from "./contracts";

vi.mock("../../api/client", () => ({ default: { get: vi.fn(), post: vi.fn() } }));

function response(configured: boolean, source = "current"): SLOResponse {
    const metric = (samples: number, excluded: number, denominator = 5) => ({
        unit: "ms" as const, population: "streaming_generation" as const,
        denominator, sample_count: samples, excluded_count: excluded, provenance: "measured" as const,
    });
    return {
        attainment: {
            status: configured ? "not_met" : "not_configured",
            joint_attainment_pct: configured ? 25 : null,
            attaining_requests: configured ? 1 : 0,
            eligible_requests: configured ? 4 : 0,
            population: "streaming_generation",
            target_attainment_pct: configured ? 95 : null,
            metrics: configured ? {
                ttft: { target_ms: 500, target_attainment_pct: 95, observed_attainment_pct: 75, attaining_samples: 3, status: "not_met", metric: metric(4, 1) },
                tpot: { target_ms: 20, target_attainment_pct: 95, observed_attainment_pct: 80, attaining_samples: 4, status: "not_met", metric: metric(5, 0) },
                end_to_end: { target_ms: 2000, target_attainment_pct: 95, observed_attainment_pct: 80, attaining_samples: 4, status: "not_met", metric: metric(5, 0) },
                queue_wait: { target_ms: 0, target_attainment_pct: 0, observed_attainment_pct: null, attaining_samples: 0, status: "no_eligible_samples", metric: { ...metric(0, 0, 0), provenance: "not_collected" } },
            } : {},
        },
        meta: {
            generated_at: "2026-12-21T01:00:00Z",
            investigation: { window: { from: "2026-12-21T00:00:00Z", to: "2026-12-21T01:00:00Z", timezone: "UTC", granularity: "hour" }, population: "streaming_generation", filters: {}, aggregation_version: "v1" },
            sources: [{ name: "slo", status: configured ? source : "not_configured", last_success_at: null }],
            coverage: { returned_rows: 5, total_rows: 5, truncated: false, earliest_sample_at: null, latest_sample_at: null, latest_persisted_at: null, persistence_enqueued: null, persistence_written: null, persistence_dropped: null, collection_error_intervals: 0, limitations: configured ? ["queue_timing_not_persisted"] : [] },
            metrics: {},
        },
    };
}

beforeEach(() => {
    vi.resetAllMocks();
});

describe("SLO evidence", () => {
    it("keeps unconfigured attainment out of health and numeric states", async () => {
        vi.mocked(client.post).mockResolvedValue({ data: response(false) });
        render(<MemoryRouter initialEntries={["/admin/insights/slo"]}><SLO /></MemoryRouter>);
        expect(await screen.findByText("SLO not configured")).toBeInTheDocument();
        expect(screen.queryByRole("meter")).not.toBeInTheDocument();
        expect(screen.queryByText(/healthy|breached/i)).not.toBeInTheDocument();
        expect(screen.queryByText("0%")).not.toBeInTheDocument();
        expect(screen.queryByText("100%")).not.toBeInTheDocument();
    });

    it("shows joint and per-metric population evidence", async () => {
        vi.mocked(client.post).mockResolvedValue({ data: response(true) });
        render(<MemoryRouter initialEntries={["/admin/insights/slo"]}><SLO /></MemoryRouter>);
        expect(await screen.findByText("25.0% joint attainment")).toBeInTheDocument();
        expect(screen.getByText("1 of 4 eligible requests")).toBeInTheDocument();
        expect(screen.getByText("TTFT: 500 ms target; 4 samples; 1 excluded")).toBeInTheDocument();
        expect(screen.getByText("TPOT: 20 ms target; 5 samples; 0 excluded")).toBeInTheDocument();
        expect(screen.getByText("End-to-end: 2000 ms target; 5 samples; 0 excluded")).toBeInTheDocument();
        expect(screen.getAllByText(/streaming_generation/).length).toBeGreaterThan(0);
        expect(screen.getByText("Queue timing: Not collected")).toBeInTheDocument();
    });

    it("sends only investigation filters in the POST body and retains them in drill-down URLs", async () => {
        vi.mocked(client.post).mockResolvedValue({ data: response(true) });
        render(<MemoryRouter initialEntries={["/admin/insights/slo?from=2026-12-21T00%3A00%3A00Z&to=2026-12-21T01%3A00%3A00Z&model=qwen"]}><SLO /></MemoryRouter>);
        await screen.findByText("25.0% joint attainment");
        const [path, body] = vi.mocked(client.post).mock.calls[0];
        expect(path).toBe("/insights/slo");
        expect(body).toMatchObject({ window: { from: "2026-12-21T00:00:00Z", to: "2026-12-21T01:00:00Z" }, filters: { model: "qwen" } });
        expect(JSON.stringify(body)).not.toContain("target_ms");
        const link = screen.getByRole("link", { name: "Inspect request evidence" });
        expect(link.getAttribute("href")).toContain("model=qwen");
        expect(link.getAttribute("href")).not.toContain("target_ms");
    });

    it("labels failed sources without converting them to a breach", async () => {
        vi.mocked(client.post).mockResolvedValue({ data: response(true, "failed") });
        render(<MemoryRouter initialEntries={["/admin/insights/slo"]}><SLO /></MemoryRouter>);
        expect(await screen.findByText("Missing sources: slo")).toBeInTheDocument();
        expect(screen.getByText("25.0% joint attainment")).toBeInTheDocument();
        expect(screen.queryByText(/breached/i)).not.toBeInTheDocument();
    });
});
