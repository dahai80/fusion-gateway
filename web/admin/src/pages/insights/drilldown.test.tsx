import { render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { describe, expect, it } from "vitest";
import { DrilldownLink, latencyDrilldown, capacityRequestDrilldown, BucketDurationMS } from "./InvestigationBar";
import { investigationSearchQuery, parseInvestigationURL } from "./investigation";
import type { InvestigationState } from "./contracts";

const state = parseInvestigationURL("?from=2026-12-01T00:00:00Z&to=2026-12-01T01:00:00Z&timezone=UTC&granularity=minute&population=streaming_generation&backend=mlx-a&model=qwen");

describe("cross-panel drill-down", () => {
    it("uses the clicked latency bucket and its next boundary", () => {
        const target = latencyDrilldown(state, {
            bucket: "2026-12-01T00:15:00Z", backend: "mlx-b", backend_type: "local", model: "qwen3", endpoint: "/v1/chat/completions",
        });
        expect(target.state).toMatchObject({
            from: "2026-12-01T00:15:00.000Z", to: new Date(new Date("2026-12-01T00:15:00Z").getTime() + BucketDurationMS.minute).toISOString(),
            backend: "mlx-b", backend_type: "local", model: "qwen3", endpoint: "/v1/chat/completions", population: "streaming_generation",
        });
    });

    it("uses 23-hour and 25-hour named-zone day boundaries", () => {
        const spring = latencyDrilldown({ ...state, granularity: "day", timezone: "America/Los_Angeles" }, { bucket: "2026-03-08T00:00:00-08:00" });
        expect(spring.state.from).toBe("2026-03-08T08:00:00.000Z");
        expect(spring.state.to).toBe("2026-03-09T07:00:00.000Z");
        const fall = latencyDrilldown({ ...state, granularity: "day", timezone: "America/Los_Angeles" }, { bucket: "2026-11-01T00:00:00-07:00" });
        expect(fall.state.from).toBe("2026-11-01T07:00:00.000Z");
        expect(fall.state.to).toBe("2026-11-02T08:00:00.000Z");
    });

    it("preserves the complete Compare tuple", () => {        render(<MemoryRouter><DrilldownLink route="/admin/insights/explorer" evidenceLabel="Inspect group" state={{ ...state, backend: "cloud-a", backend_type: "cloud", model: "qwen" }} /></MemoryRouter>);
        const params = new URLSearchParams(screen.getByRole("link", { name: "Inspect group" }).getAttribute("href")?.split("?")[1]);
        expect(params.get("backend")).toBe("cloud-a");
        expect(params.get("backend_type")).toBe("cloud");
        expect(params.get("model")).toBe("qwen");
    });

    it("keeps hardware coverage source-only and strips unsupported hardware filters", () => {
        const hardwareState = { ...state, loaded_models: 4, gpu_util: 90 } as InvestigationState;
        const target = capacityRequestDrilldown(hardwareState);
        const search = investigationSearchQuery(target.state, 1);
        expect(target.state).not.toHaveProperty("loaded_models");
        expect(target.state).not.toHaveProperty("gpu_util");
        expect(search).not.toHaveProperty("loaded_models");
        expect(search).not.toHaveProperty("gpu_util");
        expect(target.state.from).toBe(state.from);
        expect(target.state.to).toBe(state.to);
    });
});
