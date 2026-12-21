import { cleanup, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { MemoryRouter } from "react-router-dom";
import Capacity, { heatmapCounts, heatmapDays } from "./Capacity";
import client from "../../api/client";

vi.mock("../../api/client", () => ({ default: { get: vi.fn() } }));

beforeEach(() => {
    vi.resetAllMocks();
    vi.mocked(client.get).mockImplementation((path) => {
        if (path === "/insights/hw-samples") return Promise.reject(new Error("hardware failed"));
        return Promise.resolve({ data: { series: [{ bucket: "2026-12-21T01:00:00Z", requests: 7 }] } });
    });
});
afterEach(cleanup);

describe("Capacity independent source lifecycle", () => {
    it("keeps request-volume evidence when hardware collection rejects", async () => {
        render(<MemoryRouter initialEntries={["/admin/insights/capacity?from=2026-12-21T00%3A00%3A00Z&to=2026-12-21T02%3A00%3A00Z"]}><Capacity /></MemoryRouter>);
        await waitFor(() => expect(screen.getByText("Request Volume Heatmap (24h × 7d)")).toBeInTheDocument());
        expect(screen.getByText("hardware failed")).toBeInTheDocument();
        expect(screen.queryByText(/Insights data is not available/)).not.toBeInTheDocument();
    });

    it("resolves a default window once instead of refetching on every render", async () => {
        render(<MemoryRouter initialEntries={["/admin/insights/capacity"]}><Capacity /></MemoryRouter>);
        await waitFor(() => expect(screen.getByText("hardware failed")).toBeInTheDocument());
        expect(vi.mocked(client.get).mock.calls.filter(([path]) => path === "/insights/latency")).toHaveLength(1);
        expect(vi.mocked(client.get).mock.calls.filter(([path]) => path === "/insights/hw-samples")).toHaveLength(1);
    });

    it("uses one UTC clock for heatmap day and hour keys", () => {
        const counts = heatmapCounts([{ bucket: "2026-12-21T01:00:00Z", requests: 7 }]);
        expect(counts.get("2026-12-21T1")).toBe(7);
        expect(counts.size).toBe(1);
    });

    it("uses the resolved investigation end instead of wall-clock time for an empty response", () => {
        expect(heatmapDays([], "2026-12-08T00:00:00Z")).toEqual([
            "2026-12-02", "2026-12-03", "2026-12-04", "2026-12-05", "2026-12-06", "2026-12-07", "2026-12-08",
        ]);
    });
});