import { render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { beforeEach, describe, expect, it, vi } from "vitest";
import type { AxiosRequestConfig } from "axios";
import Compare from "./Compare";
import client from "../../api/client";

vi.mock("../../api/client", () => ({ default: { get: vi.fn() } }));
vi.mock("recharts", () => ({
    ResponsiveContainer: ({ children }: { children: React.ReactNode }) => <div>{children}</div>,
    BarChart: ({ children }: { children: React.ReactNode }) => <div>{children}</div>,
    Bar: () => null,
    XAxis: () => null,
    YAxis: () => null,
    CartesianGrid: () => null,
    Tooltip: () => null,
}));

const row = (backend: string, p95: number | null) => ({
    backend,
    backend_type: "local",
    model: "qwen",
    requests: 2,
    success_rate: 100,
    ttft_p50_ms: p95,
    ttft_p95_ms: p95,
    tpot_p50_ms: null,
    tpot_p95_ms: null,
    avg_tokens_per_sec: null,
    ttft_samples: p95 === null ? 0 : 2,
    tpot_samples: 0,
    throughput_samples: 0,
    avg_input_tokens: 10,
    avg_output_tokens: 20,
    recorded_cost: { total: null, known_rows: 0, unknown_rows: 2 },
    current_price_estimate: { total: 1.25, matched_rows: 2 },
});

beforeEach(() => {
    vi.resetAllMocks();
    vi.mocked(client.get).mockResolvedValue({ data: {
        rows: [row("slow", null), row("fast", 100)],
        breaker_trips: [],
    } });
});

describe("Compare evidence contracts", () => {
    it("renders null metrics and separate cost provenance without fabricated values", async () => {
        render(<MemoryRouter initialEntries={["/admin/insights/compare"]}><Compare /></MemoryRouter>);
        expect(await screen.findByText("Recorded cost")).toBeInTheDocument();
        expect(screen.getByText("Current-price estimate")).toBeInTheDocument();
        expect(screen.getAllByText("Unknown").length).toBeGreaterThanOrEqual(5);
        expect(screen.getAllByText("1.2500")).toHaveLength(2);
        expect(screen.getAllByText("baseline")).toHaveLength(1);
        expect(screen.queryByText("0.0×")).not.toBeInTheDocument();
    });

    it("sends only supported query parameters and discloses ignored investigation filters", async () => {
        render(<MemoryRouter initialEntries={["/admin/insights/compare?model=qwen&backend=mlx-a&is_success=false&project_id=project-a"]}><Compare /></MemoryRouter>);
        await waitFor(() => expect(client.get).toHaveBeenCalled());
        const options = vi.mocked(client.get).mock.calls[0][1] as AxiosRequestConfig;
        expect(options.params).toMatchObject({ project_id: "project-a" });
        expect(options.params).not.toHaveProperty("model");
        expect(options.params).not.toHaveProperty("backend");
        expect(options.params).not.toHaveProperty("is_success");
        expect(options.params).not.toHaveProperty("timezone");
        expect(options.params).not.toHaveProperty("granularity");
        expect(options.params).not.toHaveProperty("population");
        expect(options.params).toMatchObject({ unsupported_filters: expect.stringContaining("model") });
        expect(await screen.findByText(/backend, model, is_success are not supported by Compare/)).toBeInTheDocument();
    });
});
