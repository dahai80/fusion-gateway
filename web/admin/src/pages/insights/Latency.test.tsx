import { render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { beforeEach, describe, expect, it, vi } from "vitest";
import client from "../../api/client";
import Latency from "./Latency";

vi.mock("../../api/client", () => ({
    default: { get: vi.fn(), post: vi.fn() },
}));

describe("Latency", () => {
    beforeEach(() => {
        vi.mocked(client.get).mockImplementation((path: string) => {
            if (path === "/anomalies") return Promise.resolve({ data: { anomalies: [] } });
            if (path === "/insights/latency") {
                return Promise.resolve({
                    data: {
                        from: "2026-12-21T00:00:00Z", to: "2026-12-21T01:00:00Z", granularity: "hour", series: [],
                        meta: {
                            population: "generation", aggregation_version: "v1",
                            metrics: { duration_p95_ms: { population: "generation" } },
                            investigation: { population: "generation" },
                        },
                    },
                });
            }
            return Promise.reject(new Error("unexpected path " + path));
        });
    });

    it("resolves the default window once instead of refetching on every render", async () => {
        render(<MemoryRouter initialEntries={["/admin/insights/latency"]}><Latency /></MemoryRouter>);
        await waitFor(() => expect(screen.getByText("Generation latency evidence")).toBeInTheDocument());
        await waitFor(() => expect(vi.mocked(client.get).mock.calls.filter(([path]) => path === "/insights/latency").length).toBeGreaterThan(0));
        const latencyCalls = vi.mocked(client.get).mock.calls.filter(([path]) => path === "/insights/latency");
        expect(latencyCalls).toHaveLength(1);
    });
});
