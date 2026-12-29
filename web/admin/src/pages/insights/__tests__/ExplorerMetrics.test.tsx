import { render, screen } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import { formatNullableMetric } from "../shared";

describe("Explorer metric formatting", () => {
    it("renders unknown and measured zero distinctly", () => {
        expect(formatNullableMetric(null, "unknown", 4)).toBe("Unknown");
        expect(formatNullableMetric(0, "recorded", 4)).toBe("0.0000");
        render(<span data-testid="unknown">{formatNullableMetric(null, "unknown", 4)}</span>);
        expect(screen.getByTestId("unknown")).toHaveTextContent("Unknown");
    });
});
