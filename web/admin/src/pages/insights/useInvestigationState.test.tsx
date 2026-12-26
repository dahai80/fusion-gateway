import { renderHook } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import { useInvestigationState } from "./useInvestigationState";

describe("useInvestigationState", () => {
    it("returns the same state object across rerenders with an unchanged search", () => {
        const { result, rerender } = renderHook(({ search }) => useInvestigationState(search), {
            initialProps: { search: "" },
        });
        const first = result.current;
        rerender({ search: "" });
        expect(result.current).toBe(first);
    });

    it("re-resolves the window when the search changes", () => {
        const { result, rerender } = renderHook(({ search }) => useInvestigationState(search), {
            initialProps: { search: "" },
        });
        const first = result.current;
        rerender({ search: "?from=2026-12-01T00%3A00%3A00Z&to=2026-12-01T01%3A00%3A00Z" });
        expect(result.current).not.toBe(first);
        expect(result.current.from).toBe("2026-12-01T00:00:00Z");
        expect(result.current.to).toBe("2026-12-01T01:00:00Z");
    });
});
