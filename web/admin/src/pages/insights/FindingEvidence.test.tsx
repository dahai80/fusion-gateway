import { render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { describe, expect, it } from "vitest";
import FindingEvidence from "./FindingEvidence";
import { parseInvestigationURL } from "./investigation";

const base = {
    from: "2026-12-01T00:00:00Z",
    to: "2026-12-08T00:00:00Z",
    timezone: "UTC",
    population: "generation" as const,
    denominator: 100,
    sample_count: 96,
    excluded_count: 4,
    independent_periods: 2,
    limitations: ["hour_scope_not_applied_to_explorer"],
    query_assumptions: ["two UTC days required"],
};

describe("FindingEvidence", () => {
    it("renders evidence bounds, samples, recurrence and supported Explorer filters", () => {
        render(<MemoryRouter><FindingEvidence evidence={base} scope={{ backend: "local", model: "qwen", hour: 3 }} investigation={parseInvestigationURL("?from=2026-12-20T00%3A00%3A00Z&to=2026-12-21T00%3A00%3A00Z")} /></MemoryRouter>);
        expect(screen.getByText(/96 samples \/ 100 eligible, 4 excluded/)).toBeInTheDocument();
        expect(screen.getByText("Recurring across 2 periods")).toBeInTheDocument();
        expect(screen.getByText(/hour_scope_not_applied_to_explorer/)).toBeInTheDocument();
        const href = screen.getByRole("link", { name: "View in Explorer" }).getAttribute("href") || "";
        const params = new URLSearchParams(href.split("?")[1]);
        expect(params.get("from")).toBe(base.from);
        expect(params.get("to")).toBe(base.to);
        expect(params.get("backend")).toBe("local");
        expect(params.get("model")).toBe("qwen");
        expect(params.has("hour")).toBe(false);
    });

    it("labels single-period evidence as not recurring", () => {
        render(<MemoryRouter><FindingEvidence evidence={{ ...base, independent_periods: 1 }} scope={{ backend: "local" }} investigation={parseInvestigationURL("")} /></MemoryRouter>);
        expect(screen.getByText("Not recurring")).toBeInTheDocument();
    });
});
