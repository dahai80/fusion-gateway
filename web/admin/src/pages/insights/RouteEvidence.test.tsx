import { render, screen } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import RouteEvidence from "./RouteEvidence";

const row = {
    request_id: "req-route-1",
    trace_id: "trace-route-1",
    correlation_id: "corr-route-1",
    session_id: "session-route-1",
    model: "qwen-requested",
    model_mapped: "qwen-mapped",
    final_model: "qwen-final",
    route_reason: "policy",
    route_receipt: "{\"decision\":\"local\"}",
    backend: "mlx-a",
    backend_type: "local_mlx",
    role: "operator",
    scenario: "test",
    fallback_used: true,
};

describe("RouteEvidence", () => {
    it("renders persisted routing evidence without request bodies", () => {
        render(<RouteEvidence row={row} />);
        expect(screen.getByText("req-route-1")).toBeInTheDocument();
        expect(screen.getByText("trace-route-1")).toBeInTheDocument();
        expect(screen.getByText("corr-route-1")).toBeInTheDocument();
        expect(screen.getByText("session-route-1")).toBeInTheDocument();
        expect(screen.getByText("qwen-requested")).toBeInTheDocument();
        expect(screen.getByText("qwen-mapped")).toBeInTheDocument();
        expect(screen.getByText("qwen-final")).toBeInTheDocument();
        expect(screen.getByText("policy")).toBeInTheDocument();
        expect(screen.getByText("local_mlx")).toBeInTheDocument();
        expect(screen.getByText("operator")).toBeInTheDocument();
        expect(screen.getByText("Fallback used")).toBeInTheDocument();
        expect(screen.queryByText(/request body|response body/i)).not.toBeInTheDocument();
    });

    it("shows absent optional identifiers as Not recorded", () => {
        render(<RouteEvidence row={{ ...row, trace_id: "", correlation_id: "", session_id: "" }} />);
        expect(screen.getAllByText("Not recorded")).toHaveLength(3);
        expect(screen.queryByRole("link")).not.toBeInTheDocument();
    });
});
