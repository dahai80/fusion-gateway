import { describe, expect, it } from "vitest";
import { absoluteDayStart, anomalyBucketKey, bucketDurationMS, bucketKey, nextBucketStart } from "./time";

describe("bucket time", () => {
    it("places anomalies by occurrence and actual minute bucket", () => {
        expect(bucketDurationMS("minute")).toBe(60_000);
        expect(anomalyBucketKey("2026-12-21T01:02:03Z", "2026-12-21T01:05:00Z", "minute", "UTC"))
            .toBe("2026-12-21T01:02:00.000Z");
        expect(anomalyBucketKey("2026-12-21T00:01:30Z", "", "minute", "UTC"))
            .toBe("2026-12-21T00:01:00.000Z");
    });

    it("handles both DST directions without UTC/local mixing", () => {
        expect(bucketKey("2026-03-08T09:30:00Z", "America/Los_Angeles", "hour")).toBe("2026-03-08T01:00:00-08:00");
        expect(bucketKey("2026-11-01T08:30:00Z", "America/Los_Angeles", "hour")).toBe("2026-11-01T01:00:00-07:00");
        expect(bucketKey("2026-12-21T13:30:00Z", "UTC", "hour")).toBe("2026-12-21T13");
    });

    it("distinguishes repeated local hours by source instant", () => {
        expect(bucketKey("2026-11-01T08:30:00Z", "America/Los_Angeles", "hour"))
            .not.toBe(bucketKey("2026-11-01T09:30:00Z", "America/Los_Angeles", "hour"));
    });

    it("preserves absolute named-zone minute and day identity", () => {
        expect(anomalyBucketKey("2026-03-08T09:30:45Z", "", "minute", "America/Los_Angeles")).toBe("2026-03-08T01:30:00-08:00");
        expect(anomalyBucketKey("2026-03-08T09:30:45Z", "", "day", "America/Los_Angeles")).toBe("2026-03-08T00:00:00-08:00");
        expect(anomalyBucketKey("2026-11-01T09:30:45Z", "", "day", "America/Los_Angeles")).toBe("2026-11-01T00:00:00-07:00");
    });

    it("uses real calendar boundaries for named-zone days", () => {
        expect(nextBucketStart("2026-03-08T00:00:00-08:00", "day", "America/Los_Angeles")).toBe("2026-03-09T00:00:00-07:00");
        expect(nextBucketStart("2026-11-01T00:00:00-07:00", "day", "America/Los_Angeles")).toBe("2026-11-02T00:00:00-08:00");
    });

    it("resolves absolute day starts without treating display labels as instants", () => {
        expect(absoluteDayStart("2026-12-21T13:30:00Z", "UTC")).toBe("2026-12-21T00:00:00.000Z");
        expect(absoluteDayStart("2026-12-21T00:00:00Z", "-08:00")).toBe("2026-12-20T08:00:00.000Z");
        expect(absoluteDayStart("2026-12-21T00:00:00Z", "+05:30")).toBe("2026-12-20T18:30:00.000Z");
        expect(absoluteDayStart("2026-03-08T08:00:00Z", "America/Los_Angeles")).toBe("2026-03-08T00:00:00-08:00");
        expect(absoluteDayStart("2026-11-01T07:00:00Z", "America/Los_Angeles")).toBe("2026-11-01T00:00:00-07:00");
    });
});
