import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import ExplorerPayloadStatus from "./ExplorerPayloadStatus";

beforeEach(() => vi.restoreAllMocks());

describe("ExplorerPayloadStatus", () => {
    it("distinguishes empty payload, failed payload, authorization denial, and empty chunks", async () => {
        const retry = vi.fn();
        const { rerender } = render(<ExplorerPayloadStatus payload={{ status: "fulfilled", body: "" }} chunks={{ status: "fulfilled", rows: [] }} onRetryPayload={retry} />);
        expect(screen.getByText("Not captured")).toBeInTheDocument();
        expect(screen.getByText("Not collected")).toBeInTheDocument();
        rerender(<ExplorerPayloadStatus payload={{ status: "rejected", error: "Request failed with status code 500" }} chunks={{ status: "rejected", error: "chunks failed" }} onRetryPayload={retry} />);
        expect(screen.getByText("Payload unavailable")).toBeInTheDocument();
        expect(screen.getByText("Chunk timing unavailable")).toBeInTheDocument();
        fireEvent.click(screen.getByRole("button", { name: "Retry payload" }));
        await waitFor(() => expect(retry).toHaveBeenCalledOnce());
        rerender(<ExplorerPayloadStatus payload={{ status: "rejected", error: "Request failed with status code 403" }} chunks={{ status: "fulfilled", rows: [] }} onRetryPayload={retry} />);
        expect(screen.getByText("Not authorized")).toBeInTheDocument();
        expect(screen.queryByText("Not captured")).not.toBeInTheDocument();
    });
});
