import { act, fireEvent, render, screen, within } from "@testing-library/react";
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
    id: "11111111-1111-1111-1111-111111111111", ts: "2026-12-21T00:01:00Z", request_id: "req-original",
    endpoint: "/v1/completions", is_stream: true, model: "qwen", backend: "mlx-a", backend_type: "local_mlx",
    status_code: 200, is_success: true, input_tokens: 1, output_tokens: 2, total_tokens: 3, cost: 0,
    cost_state: "recorded", duration_ms: 0, ttft_ms: null, tpot_ms: null, chunk_count: 0,
    tokens_per_sec: 0, fallback_used: false,
};

const completed = {
    replay_id: "replay-0123456789abcdef0123456789abcdef", original_request_id: "req-original",
    new_request_id: "replay-0123456789abcdef0123456789abcdef", endpoint: "/v1/completions",
    status: 200, outcome: "completed", started_at: "2026-12-22T00:00:00Z",
    finished_at: "2026-12-22T00:00:01Z", transformations: ["stream_forced_false", "credentials_stripped"],
    effective_timeout_ms: 300000, response: { choices: [] },
};

function dialogWithTitle(title: string) {
    const heading = screen.getByText(title);
    const dialog = heading.closest('[role="dialog"]');
    if (!dialog) throw new Error(`Dialog not found for ${title}`);
    return dialog as HTMLElement;
}

async function renderExplorer() {
    render(<MemoryRouter initialEntries={["/admin/insights/explorer"]}><Explorer /><LocationView /></MemoryRouter>);
    await act(async () => {});
    return screen.getByRole("button", { name: "Replay" });
}

describe("confirmed live replay", { timeout: 30000 }, () => {
    beforeEach(() => {
        vi.clearAllMocks();
        vi.mocked(client.post).mockImplementation((path) => {
            if (path === "/insights/logs/search") return Promise.resolve({ data: { rows: [row], total: 1 } });
            return Promise.resolve({ data: completed });
        });
    });

    it("requires explicit confirmation and discloses live side effects before dispatch", async () => {
        const replay = await renderExplorer();
        fireEvent.click(replay);
        const dialog = dialogWithTitle("Confirm live replay");
        expect(screen.getByText(/new live inference request/i)).toBeInTheDocument();
        expect(screen.getByText(/may incur cost and upstream side effects/i)).toBeInTheDocument();
        expect(screen.getByText(/forces non-streaming/i)).toBeInTheDocument();
        expect(screen.getByText(/strips credential-shaped fields/i)).toBeInTheDocument();
        expect(screen.getByText(/may continue after browser disconnect/i)).toBeInTheDocument();
        expect(vi.mocked(client.post)).toHaveBeenCalledTimes(1);
        expect(vi.mocked(client.post)).toHaveBeenCalledWith("/insights/logs/search", expect.any(Object));
        fireEvent.click(within(dialog).getByRole("button", { name: "Cancel" }));
        expect(screen.queryByRole("dialog", { name: /confirm live replay/i })).not.toBeInTheDocument();
        expect(vi.mocked(client.post)).toHaveBeenCalledTimes(1);
    });

    it("sends confirmation with an aligned replay-only timeout and exact evidence drilldown", async () => {
        const replay = await renderExplorer();
        fireEvent.click(replay);
        fireEvent.click(screen.getByRole("button", { name: /confirm replay/i }));
        await act(async () => {});
        expect(vi.mocked(client.post)).toHaveBeenCalledWith(
            `/insights/logs/${row.id}/replay`,
            { confirm_live: true, client_timeout_ms: 300000 },
            { timeout: 305000 },
        );
        const result = dialogWithTitle("Replay evidence");
        expect(within(result).getByText("req-original")).toBeInTheDocument();
        expect(within(result).getByRole("button", { name: completed.new_request_id })).toBeInTheDocument();
        expect(within(result).getByText("/v1/completions")).toBeInTheDocument();
        expect(within(result).getByText("completed")).toBeInTheDocument();
        expect(within(result).getByText("stream_forced_false")).toBeInTheDocument();
        expect(within(result).getByText("credentials_stripped")).toBeInTheDocument();
        expect(within(result).getByText("stream=false")).toBeInTheDocument();
        expect(within(result).getByText("credential-shaped fields removed")).toBeInTheDocument();
        expect(result).toHaveTextContent("Effective timeout: 300000 ms");
        fireEvent.click(within(result).getByRole("button", { name: completed.new_request_id }));
        await act(async () => {});
        expect(screen.getByLabelText("location")).toHaveTextContent(`request_id=${completed.new_request_id}`);
        expect(vi.mocked(client.post)).toHaveBeenCalledWith("/insights/logs/search", expect.objectContaining({ request_id: completed.new_request_id }));
    });

    it.each(["client_disconnected", "correlation_failed"])("shows %s as an uncertain warning", async (outcome) => {
        vi.mocked(client.post).mockImplementation((path) => {
            if (path === "/insights/logs/search") return Promise.resolve({ data: { rows: [row], total: 1 } });
            return Promise.resolve({ data: { ...completed, outcome, status: 0 } });
        });
        const replay = await renderExplorer();
        fireEvent.click(replay);
        fireEvent.click(screen.getByRole("button", { name: /confirm replay/i }));
        await act(async () => {});
        const result = dialogWithTitle("Replay evidence");
        expect(within(result).getByRole("alert")).toHaveClass("ant-alert-warning");
        expect(within(result).getByText(outcome)).toBeInTheDocument();
        expect(within(result).queryByText("Replay succeeded")).not.toBeInTheDocument();
    });
});
