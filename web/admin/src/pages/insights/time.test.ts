import { describe, expect, it } from "vitest";
import { anomalyBucketKey, bucketDurationMS, bucketKey } from "./time";

describe("bucket time", () => {
    it("places anomalies by occurrence and actual minute bucket", () => {
        expect(bucketDurationMS("minute")).toBe(60_000);
        expect(anomalyBucketKey("2026-12-21T01:02:03Z", "2026-12-21T01:05:00Z", "minute", "UTC"))
            .toBe("2026-12-21T01:02:00.000Z");
        expect(anomalyBucketKey("2026-12-21T00:01:30Z", "", "minute", "UTC"))
            .toBe("2026-12-21T00:01:00.000Z");
    });

    it("handles both DST directions without UTC/local mixing", () => {
        expect(bucketKey("2026-03-08T09:30:00Z", "America/Los_Angeles", "hour")).toContain("T01:00:00");
        expect(bucketKey("2026-11-01T08:30:00Z", "America/Los_Angeles", "hour")).toContain("T01:00:00");
        expect(bucketKey("2026-12-21T13:30:00Z", "UTC", "hour")).toBe("2026-12-21T13");
    });

    it("distinguishes repeated local hours by source instant", () => {
        expect(bucketKey("2026-11-01T08:30:00Z", "America/Los_Angeles", "hour"))
            .not.toBe(bucketKey("2026-11-01T09:30:00Z", "America/Los_Angeles", "hour"));
    });
});
