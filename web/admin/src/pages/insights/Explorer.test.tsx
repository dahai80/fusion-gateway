import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { MemoryRouter, useLocation } from "react-router-dom";
import { beforeEach, describe, expect, it, vi } from "vitest";
import client from "../../api/client";
import Explorer from "./Explorer";

vi.mock("../../api/client", () => ({ default: { get: vi.fn(), post: vi.fn() } }));

function LocationView() {
    const location = useLocation();
    return <output aria-label="location">{location.search}</output>;
}

const row = {
    id: "11111111-1111-1111-1111-111111111111", ts: "2026-12-21T00:01:00Z", request_id: "req-route-1",
    trace_id: "trace-route-1", correlation_id: "corr-route-1", endpoint: "/v1/chat/completions", is_stream: false,
    model: "qwen", backend: "mlx-a", backend_type: "local_mlx", status_code: 200, is_success: true,
    input_tokens: 1, output_tokens: 2, total_tokens: 3, cost: 0, cost_state: "recorded", duration_ms: 0,
    ttft_ms: null, tpot_ms: null, chunk_count: 0, tokens_per_sec: 0, fallback_used: false,
};

describe("Explorer", () => {
    beforeEach(() => vi.clearAllMocks());

    it("opens persisted route evidence and preserves measured zeros and null timing", async () => {
        vi.mocked(client.post).mockResolvedValue({ data: { rows: [row], total: 1 } });
        vi.mocked(client.get).mockImplementation((path) => {
            if (path.endsWith("/payload")) return Promise.resolve({ data: {} });
            return Promise.resolve({ data: { chunks: [] } });
        });
        render(<MemoryRouter initialEntries={["/admin/insights/explorer"]}><Explorer /></MemoryRouter>);
        await screen.findByText("0.0000");
        expect(screen.getByText("0 ms")).toBeInTheDocument();
        expect(screen.getAllByText("Unknown").length).toBeGreaterThan(0);
        const table = screen.getByRole("table");
        fireEvent.click(within(table).getAllByRole("button", { name: /expand row/i })[0]);
        await screen.findByText("Route evidence");
        expect(screen.getByText("req-route-1")).toBeInTheDocument();
        expect(screen.getByText("trace-route-1")).toBeInTheDocument();
    });

    it("translates exact evidence filters into the URL and search request", async () => {
        vi.mocked(client.post).mockResolvedValue({ data: { rows: [], total: 0 } });
        render(<MemoryRouter initialEntries={["/admin/insights/explorer?trace_id=trace-route-1&correlation_id=corr-route-1&session_id=session-1&route_reason=policy&fallback_used=false&final_model=qwen-final&role=operator"]}><Explorer /><LocationView /></MemoryRouter>);
        expect(await screen.findByDisplayValue("trace-route-1")).toBeInTheDocument();
        await waitFor(() => expect(vi.mocked(client.post)).toHaveBeenCalledWith("/insights/logs/search", expect.objectContaining({
            trace_id: "trace-route-1", correlation_id: "corr-route-1", session_id: "session-1", route_reason: "policy", fallback_used: false,
            final_model: "qwen-final", role: "operator", from: expect.any(String), to: expect.any(String),
        })));
        fireEvent.change(screen.getByLabelText("Trace ID"), { target: { value: "trace-next" } });
        await waitFor(() => expect(screen.getByLabelText("location")).toHaveTextContent("trace_id=trace-next"));
        expect(screen.getByLabelText("location")).toHaveTextContent("correlation_id=corr-route-1");
        expect(screen.getByLabelText("location")).toHaveTextContent("fallback_used=false");
    });

    it("retains stale rows when the next search fails", async () => {
        vi.mocked(client.post).mockResolvedValueOnce({ data: { rows: [row], total: 1 } }).mockRejectedValueOnce(new Error("search failed"));
        render(<MemoryRouter initialEntries={["/admin/insights/explorer"]}><Explorer /></MemoryRouter>);
        await screen.findByText("0.0000");
        fireEvent.submit(screen.getByLabelText("Search").closest("form")!);
        await screen.findByText("Stale");
        expect(screen.getByText("0.0000")).toBeInTheDocument();
        expect(vi.mocked(client.post)).toHaveBeenCalledTimes(2);
    });
});
