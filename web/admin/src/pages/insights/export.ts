import client from "../../api/client";
import type { InvestigationState } from "./contracts";

export interface ExportResult {
    status: "Complete" | "Failed";
    notice: string;
    error?: string;
}

type ExportRecord = {
    record_type?: string;
    outcome?: string;
    rows_written?: number;
    error?: string;
    coverage?: {
        truncated?: boolean;
        returned_rows?: number;
        total_rows?: number;
        limitations?: string[];
    };
};

export function investigationExportRequest(state: InvestigationState) {
    const filters = {
        project_id: state.project_id,
        backend: state.backend,
        backend_type: state.backend_type,
        model: state.model,
        endpoint: state.endpoint,
        scenario: state.scenario,
        is_stream: state.is_stream,
        is_success: state.is_success,
    };
    return {
        investigation: {
            window: {
                from: state.from,
                to: state.to,
                timezone: state.timezone,
                granularity: state.granularity,
            },
            population: state.population,
            filters,
            aggregation_version: state.aggregation_version,
        },
        filters: {},
        limit: 10000,
    };
}

function saveBlob(blob: Blob) {
    const url = URL.createObjectURL(blob);
    const anchor = document.createElement("a");
    anchor.href = url;
    anchor.download = "fusion-investigation-export.ndjson";
    document.body.appendChild(anchor);
    anchor.click();
    anchor.remove();
    URL.revokeObjectURL(url);
}

async function readExport(stream: ReadableStream<Uint8Array>) {
    const reader = stream.getReader();
    const decoder = new TextDecoder();
    let buffered = "";
    let metadata: ExportRecord | undefined;
    let terminal: ExportRecord | undefined;
    const chunks: Uint8Array[] = [];
    const consume = (line: string) => {
        if (!line.trim()) return;
        const record = JSON.parse(line) as ExportRecord;
        if (record.record_type === "metadata") metadata = record;
        if (record.record_type === "terminal") terminal = record;
    };
    try {
        while (true) {
            const { done, value } = await reader.read();
            if (value) chunks.push(value);
            buffered += decoder.decode(value, { stream: !done });
            const lines = buffered.split("\n");
            buffered = lines.pop() || "";
            lines.forEach(consume);
            if (done) break;
        }
    } finally {
        reader.releaseLock();
    }
    consume(buffered);
    return { metadata, terminal, blob: new Blob(chunks as BlobPart[], { type: "application/x-ndjson" }) };
}

export async function downloadInvestigationExport(state: InvestigationState): Promise<ExportResult> {
    const response = await client.post("/insights/export", investigationExportRequest(state), { responseType: "stream", timeout: 0 });
    if (!(response.data instanceof ReadableStream)) throw new Error("Export requires a streaming response");
    const { metadata, terminal, blob } = await readExport(response.data);
    saveBlob(blob);
    if (!terminal || terminal.outcome !== "complete") {
        return { status: "Failed", notice: "Export incomplete", error: terminal?.error || "terminal record missing" };
    }
    if (metadata?.coverage?.truncated) {
        const coverage = metadata.coverage;
        return {
            status: "Complete",
            notice: `Complete with row_cap_oldest_matching_rows: exported ${coverage.returned_rows ?? terminal.rows_written ?? 0} of ${coverage.total_rows ?? "unknown"} matching rows`,
        };
    }
    return { status: "Complete", notice: "Complete" };
}
