import { describe, expect, it } from "vitest";
import { initialPanelState, startQuery, succeedQuery, failQuery } from "./panelState";

const initial = {
    status: "loading" as const,
    data: null,
    displayedKey: null,
    requestedKey: null,
    requestID: 0,
    lastSuccessAt: null,
    missingSources: [],
    error: null,
};

describe("panel lifecycle", () => {
    it("retains old data during refresh", () => {
        const started = startQuery(initial, "a");
        const success = succeedQuery(started, "a", [42], started.requestID, "2026-12-21T12:00:00Z", []);
        const refreshing = startQuery(success, "b");
        expect(refreshing.status).toBe("refreshing");
        expect(refreshing.data).toEqual([42]);
        expect(refreshing.displayedKey).toBe("a");
        expect(refreshing.requestedKey).toBe("b");
        expect(refreshing.requestID).toBe(started.requestID + 1);
        expect(startQuery(initial, "a").status).toBe("loading");
    });

    it("ignores stale results byte-for-byte", () => {
        const started = startQuery(initial, "a");
        const success = succeedQuery(started, "a", [42], started.requestID, "2026-12-21T12:00:00Z", []);
        const stale = succeedQuery(success, "a", [99], started.requestID - 1, "2026-12-21T13:00:00Z", []);
        expect(stale).toEqual(success);
    });

    it("marks failed refresh stale and retains displayed key", () => {
        const started = startQuery(initial, "a");
        const success = succeedQuery(started, "a", [42], started.requestID, "2026-12-21T12:00:00Z", []);
        const refreshing = startQuery(success, "b");
        const failed = failQuery(refreshing, refreshing.requestID, "network failed");
        expect(failed.status).toBe("stale");
        expect(failed.data).toEqual([42]);
        expect(failed.displayedKey).toBe("a");
        expect(failed.error).toBe("network failed");
        expect(failQuery(started, started.requestID, "network failed").status).toBe("failed");
    });

    it("keeps source degradation visible when the response has no rows", () => {
        const started = startQuery(initial, "a");
        const result = succeedQuery(started, "a", [], started.requestID, "now", ["hardware"]);
        expect(result.status).toBe("partial");
        expect(result.missingSources).toEqual(["hardware"]);
    });

    it("distinguishes empty partial and current", () => {
        const started = startQuery(initial, "a");
        expect(succeedQuery(started, "a", [], started.requestID, "now", []).status).toBe("empty");
        expect(succeedQuery(started, "a", [42], started.requestID, "now", ["hardware"]).status).toBe("partial");
        const current = succeedQuery(started, "a", [42], started.requestID, "now", []);
        expect(current.status).toBe("current");
        expect(current.lastSuccessAt).toBe("now");
        expect(initialPanelState()).toEqual(initial);
    });
});
