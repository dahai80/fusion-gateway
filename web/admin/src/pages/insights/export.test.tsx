import { beforeEach, describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import client from "../../api/client";
import { parseInvestigationURL } from "./investigation";
import { downloadInvestigationExport } from "./export";
import InvestigationBar from "./InvestigationBar";

vi.mock("../../api/client", () => ({ default: { post: vi.fn() } }));

const state = parseInvestigationURL("?from=2026-12-01T00%3A00%3A00Z&to=2026-12-01T01%3A00%3A00Z&timezone=America%2FNew_York&granularity=hour&population=streaming_generation&project_id=project-a&backend=mlx-a&backend_type=local&model=qwen&endpoint=%2Fv1%2Fchat%2Fcompletions&scenario=production&is_stream=true&is_success=true");

function response(lines: unknown[]) {
    const encoded = new TextEncoder().encode(lines.map((line) => `${JSON.stringify(line)}\n`).join(""));
    return { data: new ReadableStream({ start(controller) { controller.enqueue(encoded); controller.close(); } }) };
}

describe("investigation export", () => {
    beforeEach(() => {
        vi.clearAllMocks();
        vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(() => {});
        vi.stubGlobal("URL", Object.assign(URL, { createObjectURL: vi.fn(() => "blob:export"), revokeObjectURL: vi.fn() }));
    });

    it("posts the exact absolute investigation and supported filters without payload fields", async () => {
        vi.mocked(client.post).mockResolvedValue(response([
            { record_type: "metadata", version: "fusion.gateway.investigation-export.v1", investigation: { window: { from: state.from, to: state.to } }, coverage: { truncated: false, limitations: [] } },
            { record_type: "terminal", outcome: "complete", rows_written: 0 },
        ]));
        const result = await downloadInvestigationExport(state);
        expect(result.status).toBe("Complete");
        expect(client.post).toHaveBeenCalledWith("/insights/export", {
            investigation: {
                window: { from: state.from, to: state.to, timezone: state.timezone, granularity: state.granularity },
                population: state.population,
                filters: {
                    project_id: "project-a", backend: "mlx-a", backend_type: "local", model: "qwen",
                    endpoint: "/v1/chat/completions", scenario: "production", is_stream: true, is_success: true,
                },
                aggregation_version: state.aggregation_version,
            },
            filters: {},
            limit: 10000,
        }, { responseType: "stream", timeout: 0 });
        const body = vi.mocked(client.post).mock.calls[0][1] as Record<string, unknown>;
        expect(JSON.stringify(body)).not.toMatch(/req_body|resp_body|password|authorization|api_key/);
    });

    it("reports a failed terminal record and never labels the export complete", async () => {
        vi.mocked(client.post).mockResolvedValue(response([
            { record_type: "metadata", coverage: { truncated: false, limitations: [] } },
            { record_type: "row", id: "one" },
            { record_type: "terminal", outcome: "failed", rows_written: 1, error: "export stream failed; file is incomplete" },
        ]));
        const result = await downloadInvestigationExport(state);
        expect(result.notice).toBe("Export incomplete");
        expect(result.status).not.toBe("Complete");
        expect(result.error).toBe("export stream failed; file is incomplete");
    });

    it("shows the exact row-cap limitation for a complete truncated export", async () => {
        vi.mocked(client.post).mockResolvedValue(response([
            { record_type: "metadata", coverage: { truncated: true, returned_rows: 1, total_rows: 2, limitations: ["row_cap_oldest_matching_rows"] } },
            { record_type: "terminal", outcome: "complete", rows_written: 1 },
        ]));
        const result = await downloadInvestigationExport(state);
        expect(result.status).toBe("Complete");
        expect(result.notice).toContain("row_cap_oldest_matching_rows");
        expect(result.notice).toContain("1 of 2");
    });

    it("shows terminal failure from the shared investigation bar", async () => {
        vi.mocked(client.post).mockResolvedValue(response([
            { record_type: "metadata", coverage: {} },
            { record_type: "terminal", outcome: "failed", rows_written: 0 },
        ]));
        render(<MemoryRouter future={{ v7_startTransition: true, v7_relativeSplatPath: true }} initialEntries={["/admin/insights/explorer"]}><InvestigationBar /></MemoryRouter>);
        fireEvent.click(screen.getByRole("button", { name: "Export NDJSON" }));
        expect(await screen.findByText("Export incomplete")).toBeInTheDocument();
        expect(screen.queryByText("Complete", { exact: true })).not.toBeInTheDocument();
    });

    it("rejects a stream with no terminal record instead of claiming success", async () => {
        vi.mocked(client.post).mockResolvedValue(response([{ record_type: "metadata", coverage: {} }]));
        const result = await downloadInvestigationExport(state);
        expect(result.notice).toBe("Export incomplete");
        expect(result.status).not.toBe("Complete");
    });
});
