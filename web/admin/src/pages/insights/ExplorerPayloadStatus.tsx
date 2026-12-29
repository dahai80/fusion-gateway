import { Alert, Button, Card, Table, Typography } from "antd";

export interface PayloadEvidence {
    status: "loading" | "fulfilled" | "rejected";
    body?: string;
    error?: string;
}

export interface ChunkEvidence {
    status: "loading" | "fulfilled" | "rejected";
    rows?: { seq: number; ts: string; delta_ms: number; bytes: number }[];
    error?: string;
}

const isAuthorizationError = (error?: string) => /status code (401|403)/.test(error || "");

export default function ExplorerPayloadStatus({ payload, chunks, onRetryPayload }: { payload: PayloadEvidence; chunks: ChunkEvidence; onRetryPayload: () => void }) {
    const payloadContent = payload.status === "loading" ? "Loading payload…" : payload.status === "rejected" ? (
        <Alert type={isAuthorizationError(payload.error) ? "warning" : "error"} message={isAuthorizationError(payload.error) ? "Not authorized" : "Payload unavailable"} description={payload.error} action={<Button size="small" onClick={onRetryPayload}>Retry payload</Button>} />
    ) : payload.body ? <pre style={{ maxHeight: 400, overflow: "auto", fontSize: 12 }}>{payload.body}</pre> : <Typography.Text type="secondary">Not captured</Typography.Text>;
    const chunkContent = chunks.status === "loading" ? "Loading chunk timing…" : chunks.status === "rejected" ? <Alert type="error" message="Chunk timing unavailable" description={chunks.error} /> : !chunks.rows?.length ? <Typography.Text type="secondary">Not collected</Typography.Text> : <Table size="small" dataSource={chunks.rows} rowKey="seq" pagination={false} scroll={{ y: 240 }} columns={[
        { title: "Seq", dataIndex: "seq", width: 70 },
        { title: "Time", dataIndex: "ts", render: (value: string) => value.replace("T", " ").slice(11, 23) },
        { title: "Delta (ms)", dataIndex: "delta_ms", render: (value: number) => value.toFixed(1) },
        { title: "Bytes", dataIndex: "bytes", render: (value: number) => value.toLocaleString() },
    ]} />;
    return <div>{payloadContent}<Card type="inner" title="Stream chunk timing" size="small" style={{ marginTop: 8 }}>{chunkContent}</Card></div>;
}
