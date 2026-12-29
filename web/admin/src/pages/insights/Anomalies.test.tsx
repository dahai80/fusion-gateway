import { render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { beforeEach, describe, expect, it, vi } from "vitest";
import type { AxiosRequestConfig } from "axios";
import Anomalies from "./Anomalies";
import client from "../../api/client";

vi.mock("../../api/client", () => ({ default: { get: vi.fn(), post: vi.fn() } }));
vi.mock("recharts", () => ({
    ResponsiveContainer: ({ children }: { children: React.ReactNode }) => <div>{children}</div>,
    ComposedChart: ({ children }: { children: React.ReactNode }) => <div>{children}</div>,
    Bar: () => null,
    Line: () => null,
    XAxis: () => null,
    YAxis: () => null,
    CartesianGrid: () => null,
    Tooltip: () => null,
    Legend: () => null,
}));

beforeEach(() => {
    vi.resetAllMocks();
    vi.mocked(client.get).mockImplementation((path) => {
        if (path === "/insights/timeline") return Promise.resolve({ data: { series: [] } });
        return Promise.resolve({ data: { anomalies: [], total: 0 } });
    });
});

describe("Anomalies investigation coherence", () => {
    it("queries the occurrence table with the selected window and supported backend", async () => {
        render(<MemoryRouter initialEntries={["/admin/insights/anomalies?from=2026-12-01T00%3A00%3A00Z&to=2026-12-01T01%3A00%3A00Z&timezone=America%2FLos_Angeles&backend=mlx-a&model=qwen&is_success=false"]}><Anomalies /></MemoryRouter>);
        await waitFor(() => expect(client.get).toHaveBeenCalledWith("/anomalies", expect.anything()));
        const options = vi.mocked(client.get).mock.calls.find(([path]) => path === "/anomalies")?.[1] as AxiosRequestConfig;
        expect(options.params).toMatchObject({
            from: "2026-12-01T00:00:00Z",
            to: "2026-12-01T01:00:00Z",
            timezone: "America/Los_Angeles",
            backend: "mlx-a",
        });
        expect(options.params).not.toHaveProperty("model");
        expect(options.params).not.toHaveProperty("is_success");
        expect(options.params.unsupported_filters).toContain("model");
        expect(options.params.unsupported_filters).toContain("is_success");
        expect(await screen.findByText(/model, is_success are not supported by Anomalies/)).toBeInTheDocument();
    });
});
