import { render, screen, waitFor, within } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { beforeEach, describe, expect, it, vi } from "vitest";
import Dashboard from "./Dashboard";
import client from "../../api/client";

vi.mock("../../api/client", () => ({ default: { get: vi.fn() } }));

const emptyOverview = {
    totals: {
        requests: 0, successes: 0, errors: 0, success_rate: 0,
        input_tokens: 0, output_tokens: 0, cached_tokens: 0, total_tokens: 0,
        recorded_cost: { total: null }, current_price_estimate: { total: null },
        local_savings: 0, cache_savings: 0,
    },
    latency: {
        duration_p50_ms: null, duration_p95_ms: null, duration_p99_ms: null,
        ttft_p50_ms: null, ttft_p95_ms: null, ttft_p99_ms: null,
    },
    gateway_caches: [], top_models: [], top_backends: [], series: [],
};

beforeEach(() => {
    vi.resetAllMocks();
    vi.mocked(client.get).mockImplementation((path) => {
        if (path === "/insights/errors") return Promise.reject(new Error("error source failed"));
        if (path === "/insights/overview") return Promise.resolve({ data: emptyOverview });
        if (path === "/insights/rescued") return Promise.resolve({ data: { breaker_trips: 0, cloud_overflows: 0, total: 0 } });
        return Promise.resolve({ data: { spend: [], summary: [] } });
    });
});

describe("Dashboard source contracts", () => {
    it("keeps successful overview data when an independent source rejects", async () => {
        render(<MemoryRouter initialEntries={["/admin/"]}><Dashboard /></MemoryRouter>);
        await waitFor(() => expect(screen.getByText("Total Tokens")).toBeInTheDocument());
        expect(screen.getByText("error source failed")).toBeInTheDocument();
        expect(screen.queryByText(/Insights data is not available/)).not.toBeInTheDocument();
    });

    it("sends the selected named timezone to Overview", async () => {
        render(<MemoryRouter initialEntries={["/admin/?timezone=America%2FLos_Angeles&granularity=day"]}><Dashboard /></MemoryRouter>);
        await waitFor(() => expect(client.get).toHaveBeenCalledWith("/insights/overview", expect.anything()));
        const options = vi.mocked(client.get).mock.calls.find(([path]) => path === "/insights/overview")?.[1];
        expect(options?.params).toMatchObject({ timezone: "America/Los_Angeles", granularity: "day" });
    });

    it("does not turn uncollected percentiles into zero milliseconds", async () => {
        render(<MemoryRouter initialEntries={["/admin/"]}><Dashboard /></MemoryRouter>);
        await waitFor(() => expect(screen.getByText("Duration p95")).toBeInTheDocument());
        const latencyCards = [
            screen.getByText("Duration p95").closest(".ant-card"),
            screen.getByText("TTFT p95").closest(".ant-card"),
        ];
        for (const card of latencyCards) {
            expect(card).not.toBeNull();
            expect(within(card as HTMLElement).queryByText("0")).not.toBeInTheDocument();
            expect(within(card as HTMLElement).getAllByText("Unknown").length).toBeGreaterThan(0);
        }
        expect(document.body.textContent).not.toContain("0 ms");
    });

    it("labels recorded settlement and current-price estimates separately", async () => {
        vi.mocked(client.get).mockImplementation((path) => {
            if (path === "/insights/overview") return Promise.resolve({ data: {
                ...emptyOverview,
                totals: {
                    ...emptyOverview.totals,
                    recorded_cost: { total: 12.5, known_rows: 1, unknown_rows: 0 },
                    current_price_estimate: { total: 20.25, matched_rows: 1 },
                },
            } });
            return Promise.resolve({ data: { spend: [], summary: [] } });
        });
        render(<MemoryRouter initialEntries={["/admin/"]}><Dashboard /></MemoryRouter>);
        await waitFor(() => expect(screen.getByText("Recorded settlement cost (USD)")).toBeInTheDocument());
        expect(screen.getByText("Current-price estimate (USD)")).toBeInTheDocument();
        expect(document.body.textContent).toContain("12.5000");
        expect(document.body.textContent).toContain("20.2500");
    });
});
