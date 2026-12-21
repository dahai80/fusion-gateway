import { cleanup, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import Capacity, { heatmapCounts } from "./Capacity";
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
        render(<Capacity />);
        await waitFor(() => expect(screen.getByText("Request Volume Heatmap (24h × 7d)")).toBeInTheDocument());
        expect(screen.getByText("hardware failed")).toBeInTheDocument();
        expect(screen.queryByText(/Insights data is not available/)).not.toBeInTheDocument();
    });

    it("uses one UTC clock for heatmap day and hour keys", () => {
        const counts = heatmapCounts([{ bucket: "2026-12-21T01:00:00Z", requests: 7 }]);
        expect(counts.get("2026-12-21T1")).toBe(7);
        expect(counts.size).toBe(1);
    });
});
