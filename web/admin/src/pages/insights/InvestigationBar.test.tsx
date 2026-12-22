import { render, screen, fireEvent } from "@testing-library/react";
import { MemoryRouter, Route, Routes, useLocation } from "react-router-dom";
import { describe, expect, it } from "vitest";

import InvestigationBar from "./InvestigationBar";
import { investigationQueryParams, investigationSearchQuery, parseInvestigationURL, viewInvestigationParams } from "./investigation";

function LocationView() {
    const location = useLocation();
    return <output aria-label="location">{location.pathname}{location.search}</output>;
}

function renderBar(url: string) {
    return render(<MemoryRouter initialEntries={[url]}>
        <Routes>
            <Route path="*" element={<><InvestigationBar /><LocationView /></>} />
        </Routes>
    </MemoryRouter>);
}

const sourceURL = "/admin/insights/latency?from=2026-12-01T00%3A00%3A00Z&to=2026-12-01T01%3A00%3A00Z&timezone=America%2FNew_York&granularity=minute&population=streaming_generation&backend=mlx-a&model=qwen&is_stream=true";

describe("InvestigationBar", () => {
    it("preserves every supported source parameter on Explorer drill-down", () => {
        renderBar(sourceURL);
        expect(screen.getByDisplayValue("America/New_York")).toBeInTheDocument();
        expect(screen.getByDisplayValue("minute")).toBeInTheDocument();
        expect(screen.getByText("Streaming generation")).toBeInTheDocument();
        fireEvent.click(screen.getByRole("link", { name: "Explorer" }));
        const location = screen.getByLabelText("location").textContent || "";
        const [pathname, search] = location.split("?");
        expect(pathname).toBe("/admin/insights/explorer");
        const source = new URLSearchParams(sourceURL.split("?")[1]);
        const target = new URLSearchParams(search);
        for (const [key, value] of source) expect(target.get(key)).toBe(value);
    });

    it("clears only the selected filter and preserves the absolute window", () => {
        renderBar(sourceURL);
        fireEvent.change(screen.getByLabelText("Backend"), { target: { value: "" } });
        const params = new URLSearchParams((screen.getByLabelText("location").textContent || "").split("?")[1]);
        expect(params.has("backend")).toBe(false);
        expect(params.get("from")).toBe("2026-12-01T00:00:00Z");
        expect(params.get("to")).toBe("2026-12-01T01:00:00Z");
        expect(params.get("model")).toBe("qwen");
    });

    it("passes every supported filter to analytical GET requests", () => {
        const state = parseInvestigationURL(sourceURL.split("?")[1]);
        expect(investigationQueryParams(state)).toMatchObject({
            from: state.from, to: state.to, timezone: "America/New_York", granularity: "minute",
            population: "streaming_generation", backend: "mlx-a", model: "qwen", aggregation_version: "v1",
        });
    });

    it("retains view population and exposes unsupported shared filters", () => {
        const state = parseInvestigationURL(sourceURL.split("?")[1]);
        const params = viewInvestigationParams(state, "latency");
        expect(params).toMatchObject({ population: "generation", backend: "mlx-a", model: "qwen", timezone: "America/New_York" });
        expect(params.unsupported_filters).toBe("is_stream");
    });

    it("keeps unsupported filter semantics when navigating back from Explorer", () => {
        renderBar("/admin/insights/explorer?is_stream=false");
        fireEvent.click(screen.getByRole("link", { name: "Latency" }));
        expect(screen.getByText(/unsupported on analytical views: is_stream/i)).toBeInTheDocument();
        expect(viewInvestigationParams(parseInvestigationURL(screen.getByLabelText("location").textContent?.split("?")[1] || ""), "latency")).not.toHaveProperty("is_stream");
        expect(viewInvestigationParams(parseInvestigationURL(screen.getByLabelText("location").textContent?.split("?")[1] || ""), "latency").unsupported_filters).toBe("is_stream");
    });

    it("shows unsupported filters instead of implying that the active view applies them", () => {
        render(
            <MemoryRouter initialEntries={["/admin/insights/latency?is_stream=true&is_success=false"]}>
                <InvestigationBar />
            </MemoryRouter>,
        );
        expect(screen.getByText(/unsupported on analytical views: is_stream, is_success/i)).toBeInTheDocument();
    });

    it("marks the exact Capacity heatmap window and keeps request filters explicit", () => {
        const state = parseInvestigationURL("?from=2026-12-01T00%3A00%3A00Z&to=2026-12-08T00%3A00%3A00Z&timezone=America%2FNew_York&population=streaming_generation&backend=mlx-a");
        expect(viewInvestigationParams(state, "capacityHeatmap")).toMatchObject({
            from: "2026-12-01T00:00:00Z", to: "2026-12-08T00:00:00Z", timezone: "America/New_York",
            granularity: "hour", population: "generation", backend: "mlx-a",
        });
    });

    it("resolves a legacy period once and keeps it stable across pagination", () => {
        const now = new Date("2026-12-21T12:00:00Z");
        const state = parseInvestigationURL("?period=24h", now);
        expect(state.from).toBe("2026-12-20T12:00:00.000Z");
        expect(state.to).toBe("2026-12-21T12:00:00.000Z");
        expect(investigationSearchQuery(state, 1)).toMatchObject({ from: state.from, to: state.to, offset: 0 });
        expect(investigationSearchQuery(state, 3)).toMatchObject({ from: state.from, to: state.to, offset: 100 });
    });
});
