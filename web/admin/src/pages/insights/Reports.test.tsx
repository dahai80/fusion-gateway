import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import Reports from "./Reports";
import client from "../../api/client";

vi.mock("../../api/client", () => ({ default: { get: vi.fn(), post: vi.fn() } }));

const partialReport = {
    id: 7,
    period: "daily",
    range_start: "2026-12-20T00:00:00Z",
    range_end: "2026-12-21T00:00:00Z",
    created_at: "2026-12-21T08:00:00Z",
    content_bytes: 120,
    content_md: "# Daily report\n\nUnavailable: worst models\n\nRequests: **10**",
    status: "partial",
    sections: [{ name: "worst_models", status: "failed", error: "statement timeout" }],
    coverage: { returned_rows: 10, total_rows: 10, limitations: ["report section unavailable: worst_models"] },
};

describe("Reports partial evidence", () => {
    beforeEach(() => {
        vi.resetAllMocks();
        vi.mocked(client.get).mockImplementation((path) => {
            if (path === "/reports") return Promise.resolve({ data: { reports: [partialReport] } });
            if (path === "/reports/7") return Promise.resolve({ data: partialReport });
            return Promise.reject(new Error("unexpected request"));
        });
    });

    it("renders partial status, failed section, unavailable evidence, and successful values", async () => {
        render(<Reports />);
        expect(await screen.findByText("Partial")).toBeInTheDocument();
        fireEvent.click(screen.getByRole("button", { name: "View" }));
        expect(await screen.findByText(/Unavailable: worst models/)).toBeInTheDocument();
        expect(screen.getByText(/Requests: \*\*10\*\*/)).toBeInTheDocument();
        expect(screen.getByText("worst_models")).toBeInTheDocument();
    });

    it("keeps previous detail visible when a later detail request fails", async () => {
        const currentReport = { ...partialReport, id: 8, status: "current", sections: [], content_md: "# Current report" };
        vi.mocked(client.get).mockImplementation((path) => {
            if (path === "/reports") return Promise.resolve({ data: { reports: [partialReport, currentReport] } });
            if (path === "/reports/7") return Promise.resolve({ data: partialReport });
            if (path === "/reports/8") return Promise.reject(new Error("detail failed"));
            return Promise.reject(new Error("unexpected request"));
        });
        render(<Reports />);
        const views = await screen.findAllByRole("button", { name: "View" });
        fireEvent.click(views[0]);
        expect(await screen.findByText(/Unavailable: worst models/)).toBeInTheDocument();
        fireEvent.click(screen.getAllByRole("button", { name: "View" })[1]);
        await waitFor(() => expect(vi.mocked(client.get)).toHaveBeenCalledWith("/reports/8"));
        expect(screen.getByText(/Unavailable: worst models/)).toBeInTheDocument();
        expect(await screen.findByText("detail failed")).toBeInTheDocument();
    }, 15000);
});
