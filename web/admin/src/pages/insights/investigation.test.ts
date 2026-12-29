import { describe, expect, it } from "vitest";
import { investigationURL, parseInvestigationURL } from "./investigation";

describe("investigation URL", () => {
    it("keeps an absolute investigation fixed across pagination", () => {
        const first = parseInvestigationURL("period=24h", new Date("2026-12-21T12:00:00Z"));
        const second = parseInvestigationURL(investigationURL(first), new Date("2026-12-21T13:00:00Z"));
        expect(second.from).toBe("2026-12-20T12:00:00.000Z");
        expect(second.to).toBe("2026-12-21T12:00:00.000Z");
        expect(second).toEqual(first);
    });

    it("preserves false filters and rejects unsupported state", () => {
        const state = parseInvestigationURL("period=24h&is_stream=false&is_success=false&population=invalid");
        expect(state.is_stream).toBe(false);
        expect(state.is_success).toBe(false);
        expect(state.population).toBe("all_requests");
        expect(investigationURL(state)).toContain("is_stream=false");
        expect(investigationURL(state)).toContain("is_success=false");
    });
});
