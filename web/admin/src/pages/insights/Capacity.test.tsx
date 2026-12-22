import { render, screen, waitFor } from "@testing-library/react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { MemoryRouter } from "react-router-dom";
import Capacity, { heatmapCounts, heatmapDays } from "./Capacity";
import client from "../../api/client";

vi.mock("../../api/client", () => ({ default: { get: vi.fn() } }));
vi.mock("recharts", async (importOriginal) => {
    const actual = await importOriginal<typeof import("recharts")>();
    return { ...actual, ResponsiveContainer: ({ children }: { children: React.ReactNode }) => <div>{children}</div> };
});

beforeEach(() => {
    vi.resetAllMocks();
    vi.mocked(client.get).mockImplementation((path) => {
        if (path === "/insights/hw-samples") return Promise.reject(new Error("hardware failed"));
        return Promise.resolve({ data: { series: [{ bucket: "2026-12-21T01:00:00Z", requests: 7 }] } });
    });
});

describe("Capacity independent source lifecycle", () => {
    it("keeps request-volume evidence when hardware collection rejects", async () => {
        render(<MemoryRouter initialEntries={["/admin/insights/capacity?from=2026-12-21T00%3A00%3A00Z&to=2026-12-21T02%3A00%3A00Z"]}><Capacity /></MemoryRouter>);
        await waitFor(() => expect(screen.getByText("Request Volume Heatmap (24h × 1d)")).toBeInTheDocument());
        expect(screen.getByText("hardware failed")).toBeInTheDocument();
        expect(screen.queryByText(/Insights data is not available/)).not.toBeInTheDocument();
    });

    it("resolves a default window once instead of refetching on every render", async () => {
        render(<MemoryRouter initialEntries={["/admin/insights/capacity"]}><Capacity /></MemoryRouter>);
        await waitFor(() => expect(screen.getByText("hardware failed")).toBeInTheDocument());
        expect(vi.mocked(client.get).mock.calls.filter(([path]) => path === "/insights/latency")).toHaveLength(1);
        expect(vi.mocked(client.get).mock.calls.filter(([path]) => path === "/insights/hw-samples")).toHaveLength(1);
    });

    it("uses a selected IANA timezone for heatmap day and hour keys", () => {
        const counts = heatmapCounts([{ bucket: "2026-12-21T01:00:00Z", requests: 7 }], "Asia/Shanghai");
        expect(counts.get("2026-12-21T09")).toBe(7);
        expect(counts.size).toBe(1);
    });

    it("uses a selected fixed-offset timezone for heatmap day and hour keys", () => {
        const counts = heatmapCounts([{ bucket: "2026-12-20T16:00:00Z", requests: 7 }], "-08:00");
        expect(counts.get("2026-12-20T08")).toBe(7);
        expect(heatmapDays("2026-12-21T00:00:00Z", "2026-12-21T01:00:00Z", "-08:00")).toEqual(["2026-12-20"]);
        expect(heatmapDays("2026-12-21T00:00:00Z", "2026-12-21T08:30:00Z", "-08:00")).toEqual(["2026-12-20", "2026-12-21"]);
    });

    it("uses actual calendar days for a selected DST window", () => {
        expect(heatmapDays("2026-03-08T08:00:00Z", "2026-03-10T07:00:00Z", "America/Los_Angeles")).toEqual([
            "2026-03-08T00:00:00-08:00", "2026-03-09T00:00:00-07:00",
        ]);
        expect(heatmapDays("2026-11-01T07:00:00Z", "2026-11-03T08:00:00Z", "America/Los_Angeles")).toEqual([
            "2026-11-01T00:00:00-07:00", "2026-11-02T00:00:00-08:00",
        ]);
    });

    it("aggregates repeated DST hours instead of overwriting evidence", () => {
        const counts = heatmapCounts([
            { bucket: "2026-11-01T08:00:00Z", requests: 7 },
            { bucket: "2026-11-01T09:00:00Z", requests: 5 },
        ], "America/Los_Angeles");
        expect(counts.get("2026-11-01T01")).toBe(12);
        expect(counts.size).toBe(1);
    });

    it("renders hardware truncation and collection gaps beyond the returned samples", async () => {
        vi.mocked(client.get).mockImplementation((path) => {
            if (path === "/insights/hw-samples") {
                return Promise.resolve({ data: {
                    samples: [
                        { ts: "2026-12-21T00:00:00Z", sys_mem_ratio: 0.5, mlx_mem_ratio: 0.4, swap_page_rate: 0, gpu_util: 0.2, loaded_models: 1, collection_error: false },
                        { ts: "2026-12-21T00:01:00Z", sys_mem_ratio: 0.5, mlx_mem_ratio: 0.4, swap_page_rate: 0, gpu_util: 0.2, loaded_models: 1, collection_error: false },
                    ],
                    collection_errors: [{ from: "2026-12-21T00:02:00Z", to: "2026-12-21T00:02:01Z" }],
                    meta: { coverage: { returned_rows: 2, total_rows: 4, truncated: true, collection_error_intervals: 1, limitations: [] } },
                } });
            }
            return Promise.resolve({ data: { series: [{ bucket: "2026-12-21T01:00:00Z", requests: 7 }] } });
        });
        render(<MemoryRouter initialEntries={["/admin/insights/capacity?from=2026-12-21T00%3A00%3A00Z&to=2026-12-21T02%3A00%3A00Z"]}><Capacity /></MemoryRouter>);
        expect(await screen.findByText("2 of 4 samples")).toBeInTheDocument();
        expect(screen.getByText("Truncated")).toBeInTheDocument();
        expect(screen.getByText(/Collection gaps: 1/)).toBeInTheDocument();
    });

    it("shows no hardware samples only for empty successful responses", async () => {
        vi.mocked(client.get).mockImplementation((path) => {
            if (path === "/insights/hw-samples") {
                return Promise.resolve({ data: { samples: [], collection_errors: [], meta: { sources: [{ name: "hardware", status: "empty" }], coverage: { returned_rows: 0, total_rows: 0 } } } });
            }
            return Promise.resolve({ data: { series: [] } });
        });
        render(<MemoryRouter initialEntries={["/admin/insights/capacity?from=2026-12-21T00%3A00%3A00Z&to=2026-12-21T02%3A00%3A00Z"]}><Capacity /></MemoryRouter>);
        expect(await screen.findByText("No hardware samples")).toBeInTheDocument();
    });

    it("keeps hardware evidence when request volume rejects", async () => {
        vi.mocked(client.get).mockImplementation((path) => {
            if (path === "/insights/hw-samples") {
                return Promise.resolve({ data: { samples: [{ ts: "2026-12-21T00:00:00Z", sys_mem_ratio: 0.5, mlx_mem_ratio: 0.4, swap_page_rate: 0, gpu_util: 0.2, loaded_models: 1, collection_error: false }], collection_errors: [], meta: { coverage: { returned_rows: 1, total_rows: 1 } } } });
            }
            return Promise.reject(new Error("latency failed"));
        });
        render(<MemoryRouter initialEntries={["/admin/insights/capacity?from=2026-12-21T00%3A00%3A00Z&to=2026-12-21T02%3A00%3A00Z"]}><Capacity /></MemoryRouter>);
        expect(await screen.findByText("1 of 1 samples")).toBeInTheDocument();
        expect(screen.getByText("latency failed")).toBeInTheDocument();
    });

    it("uses the resolved investigation bounds instead of a fixed seven-day grid", () => {
        expect(heatmapDays("2026-12-02T00:00:00Z", "2026-12-08T00:00:00Z")).toEqual([
            "2026-12-02", "2026-12-03", "2026-12-04", "2026-12-05", "2026-12-06", "2026-12-07",
        ]);
    });
});
