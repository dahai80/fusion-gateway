import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter, Route, Routes, useLocation } from "react-router-dom";
import { beforeEach, describe, expect, it, vi } from "vitest";
import client from "../../api/client";
import type { AxiosRequestConfig } from "axios";
import Latency from "./Latency";

vi.mock("../../api/client", () => ({
    default: { get: vi.fn(), post: vi.fn() },
}));

vi.mock("recharts", () => ({
    ResponsiveContainer: ({ children }: { children: React.ReactNode }) => <div>{children}</div>,
    ComposedChart: ({ children }: { children: React.ReactNode }) => <div>{children}</div>,
    CartesianGrid: () => null,
    XAxis: () => null,
    YAxis: () => null,
    Tooltip: () => null,
    Legend: () => null,
    Line: () => null,
    Bar: () => null,
    ReferenceLine: ({ x, label }: { x: string; label?: { value?: string } }) => <output aria-label="anomaly marker">{x}:{label?.value}</output>,
}));

function LocationView() {
    const location = useLocation();
    return <output aria-label="location">{location.search}</output>;
}

const windowURL = (model: string) => `/admin/insights/latency?from=2026-12-21T00%3A00%3A00Z&to=2026-12-21T00%3A02%3A00Z&timezone=UTC&granularity=minute&model=${model}`;
const latencyBody = (model: string) => ({
    granularity: "minute", series: [{ bucket: "2026-12-21T00:00:00Z", requests: 1 }, { bucket: "2026-12-21T00:01:00Z", requests: 1 }],
    meta: { population: model, metrics: {}, investigation: { population: "generation" }, sources: model === "old" ? [{ name: "old", status: "partial" }] : [], coverage: { latest_persisted_at: null, limitations: [] } },
});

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
                            coverage: { latest_persisted_at: null, limitations: [] },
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
        expect(vi.mocked(client.get).mock.calls.filter(([path]) => path === "/insights/latency")).toHaveLength(1);
    });

    it("places an occurrence inside its server-granularity bucket", async () => {
        vi.mocked(client.get).mockImplementation((path) => {
            if (path === "/insights/latency") return Promise.resolve({ data: latencyBody("qwen") });
            if (path === "/anomalies") return Promise.resolve({ data: { anomalies: [{ id: 7, ts: "2026-12-21T00:01:30Z", detected_at: "2026-12-21T00:06:00Z", kind: "ttft_shift", severity: "high" }], meta: { sources: [] } } });
            return Promise.reject(new Error("unexpected path"));
        });
        render(<MemoryRouter initialEntries={[windowURL("qwen")]}><Latency /></MemoryRouter>);
        await waitFor(() => expect(screen.getAllByLabelText("anomaly marker")).toHaveLength(1));
        expect(screen.getByLabelText("anomaly marker")).toHaveTextContent("2026-12-21T00:01:00Z:ttft_shift");
        expect(screen.queryByLabelText("anomaly marker")?.textContent).not.toContain("2026-12-21T00:00:00Z");
        expect(screen.queryByLabelText("anomaly marker")?.textContent).not.toContain("00:06:00");
        expect(screen.getByText("Time to First Token (ms)")).toBeInTheDocument();
    });

    it("places an hourly UTC anomaly without invalid evidence timestamps", async () => {
        vi.mocked(client.get).mockImplementation((path) => {
            if (path === "/insights/latency") return Promise.resolve({
                data: { ...latencyBody("qwen"), granularity: "hour", series: [{ bucket: "2026-12-21T00:00:00Z", requests: 1 }] },
            });
            if (path === "/anomalies") return Promise.resolve({ data: { anomalies: [{ id: 8, ts: "2026-12-21T00:01:30Z", detected_at: "2026-12-21T00:06:00Z", kind: "latency_spike", severity: "warning" }], meta: { sources: [] } } });
            return Promise.reject(new Error("unexpected path"));
        });
        render(<MemoryRouter initialEntries={["/admin/insights/latency?from=2026-12-21T00%3A00%3A00Z&to=2026-12-21T01%3A00%3A00Z&timezone=UTC&granularity=hour"]}><Latency /></MemoryRouter>);
        expect(await screen.findByLabelText("anomaly marker")).toHaveTextContent("2026-12-21T00:00:00Z:latency_spike");
        expect(screen.getByRole("link", { name: "Inspect anomaly 8" })).toHaveAttribute("href", expect.stringContaining("from=2026-12-21T00%3A00%3A00.000Z"));
        expect(screen.getByText("Latency (TTFT / TPOT)")).toBeInTheDocument();
    });

    it("retains latency evidence and labels independent anomaly failure", async () => {
        vi.mocked(client.get).mockImplementation((path) => {
            if (path === "/insights/latency") return Promise.resolve({ data: latencyBody("qwen") });
            return Promise.reject(new Error("anomaly source unavailable"));
        });
        render(<MemoryRouter initialEntries={[windowURL("qwen")]}><Latency /></MemoryRouter>);
        expect(await screen.findByText("Anomaly source failed")).toBeInTheDocument();
        expect(screen.getAllByText("Partial").length).toBeGreaterThan(0);
        expect(screen.getByText("Time to First Token (ms)")).toBeInTheDocument();
    });

    it("keeps URL data and markers on the newer investigation during out-of-order resolution", async () => {
        const pending = new Map<string, (value: { data: unknown }) => void>();
        vi.mocked(client.get).mockImplementation((path, options?: AxiosRequestConfig) => {
            if (path === "/anomalies") return Promise.resolve({ data: { anomalies: [{ id: 9, ts: "2026-12-21T00:01:30Z", detected_at: "2026-12-21T00:06:00Z", kind: "new", severity: "high" }], meta: { sources: [] } } });
            return new Promise((resolve) => pending.set(options?.params?.model || "", resolve));
        });
        const view = render(<MemoryRouter initialEntries={[windowURL("old")]}><Routes><Route path="*" element={<><Latency /><LocationView /></>} /></Routes></MemoryRouter>);
        fireEvent.change(screen.getByLabelText("Model"), { target: { value: "new" } });
        expect(screen.getByLabelText("location")).toHaveTextContent("model=new");
        pending.get("new")?.({ data: latencyBody("new") });
        await waitFor(() => expect(screen.getByLabelText("anomaly marker")).toHaveTextContent("00:01:00Z:new"));
        pending.get("old")?.({ data: latencyBody("old") });
        await waitFor(() => expect(screen.getByLabelText("location")).toHaveTextContent("model=new"));
        expect(screen.queryByText("Missing sources: old")).not.toBeInTheDocument();
        expect(screen.getByLabelText("anomaly marker")).toHaveTextContent("00:01:00Z:new");
        expect(vi.mocked(client.get).mock.calls.filter(([path]) => path === "/insights/latency").length).toBe(2);
        expect(screen.queryByText("Missing sources: old")).not.toBeInTheDocument();
        expect(screen.getByLabelText("anomaly marker")).toHaveTextContent("00:01:00Z:new");
        expect(vi.mocked(client.get).mock.calls.filter(([path]) => path === "/insights/latency").length).toBe(2);
        view.unmount();
    });
});
