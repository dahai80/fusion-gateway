import { cleanup, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import useInsightsQuery from "./useInsightsQuery";
import client from "../../api/client";

vi.mock("../../api/client", () => ({ default: { get: vi.fn() } }));

function QueryPanel({ path, select }: { path: string; select?: (body: Record<string, unknown>) => number[] }) {
    const { state, meta } = useInsightsQuery<number[]>({ path, params: {}, key: path, select });
    return <div><span>{path}</span><span>{state.status}</span><span>{state.data?.join(",") || "no data"}</span><span>{state.error || "no error"}</span><span>{meta?.generated_at || "no generated_at"}</span></div>;
}

beforeEach(() => vi.resetAllMocks());
afterEach(cleanup);

describe("useInsightsQuery independent source lifecycle", () => {
    it("commits a successful sibling when another request rejects", async () => {
        vi.mocked(client.get).mockImplementation((path) => {
            if (path === "/insights/fail") return Promise.reject(new Error("source failed"));
            return Promise.resolve({ data: { meta: { sources: [{ name: "request_logs", status: "current", last_success_at: "2026-12-21T00:00:00Z" }] }, values: [42] } });
        });
        render(<><QueryPanel path="/insights/good" select={(body) => body.values as number[]} /><QueryPanel path="/insights/fail" /></>);
        await waitFor(() => expect(screen.getByText("42")).toBeInTheDocument());
        expect(screen.getByText("source failed")).toBeInTheDocument();
        expect(screen.getByText("/insights/fail")).toBeInTheDocument();
        expect(screen.getAllByText("failed")).toHaveLength(1);
        expect(screen.getAllByText("current")).toHaveLength(1);
    });

    it("uses updated filter parameters without remounting the hook", async () => {
        vi.mocked(client.get).mockResolvedValue({ data: { series: [] } });
        function FilteredQuery({ model }: { model: string }) {
            const params = { model };
            useInsightsQuery({ path: "/insights/latency", params, key: model, select: (body) => body.series as number[] });
            return null;
        }
        const { rerender } = render(<FilteredQuery model="one" />);
        await waitFor(() => expect(client.get).toHaveBeenCalledWith("/insights/latency", expect.objectContaining({ params: { model: "one" } })));
        rerender(<FilteredQuery model="two" />);
        await waitFor(() => expect(client.get).toHaveBeenCalledWith("/insights/latency", expect.objectContaining({ params: { model: "two" } })));
    });

    it("ignores stale response metadata as well as stale data", async () => {
        let resolveOld: ((response: { data: Record<string, unknown> }) => void) | undefined;
        vi.mocked(client.get).mockImplementation((_path, options) => {
            const params = options?.params as { model: string };
            if (params.model === "old") {
                return new Promise((resolve) => { resolveOld = resolve; });
            }
            return Promise.resolve({ data: { meta: { generated_at: "2026-12-21T02:00:00Z" }, values: [2] } });
        });
        function FilteredQuery({ model }: { model: string }) {
            const { state, meta } = useInsightsQuery<number[]>({
                path: "/insights/latency", params: { model }, key: model,
                select: (body) => body.values as number[],
            });
            return <div><span>{state.data?.join(",") || "no data"}</span><span>{meta?.generated_at || "no generated_at"}</span></div>;
        }
        const { rerender } = render(<FilteredQuery model="old" />);
        rerender(<FilteredQuery model="new" />);
        await waitFor(() => expect(screen.getByText("2")).toBeInTheDocument());
        resolveOld?.({ data: { meta: { generated_at: "2026-12-21T01:00:00Z" }, values: [1] } });
        await waitFor(() => expect(screen.getByText("2")).toBeInTheDocument());
        expect(screen.queryByText("2026-12-21T01:00:00Z")).not.toBeInTheDocument();
        expect(screen.getByText("2026-12-21T02:00:00Z")).toBeInTheDocument();
    });
});
