import { Card, Descriptions, Tag, Typography } from "antd";

export interface RouteEvidenceRow {
    request_id: string;
    trace_id?: string;
    correlation_id?: string;
    session_id?: string;
    model: string;
    model_mapped?: string;
    final_model?: string;
    route_reason?: string;
    route_receipt?: string;
    backend: string;
    backend_type?: string;
    role?: string;
    scenario?: string;
    fallback_used?: boolean;
    replay_id?: string;
    replay_original_request_id?: string;
}

const recorded = (value?: string) => value || "Not recorded";

export default function RouteEvidence({ row }: { row: RouteEvidenceRow }) {
    return <Card type="inner" title="Route evidence" size="small" style={{ marginBottom: 8 }}>
        <Descriptions size="small" column={3} bordered>
            <Descriptions.Item label="Original request ID">{recorded(row.request_id)}</Descriptions.Item>
            <Descriptions.Item label="Trace ID">{recorded(row.trace_id)}</Descriptions.Item>
            <Descriptions.Item label="Correlation ID">{recorded(row.correlation_id)}</Descriptions.Item>
            <Descriptions.Item label="Session ID">{recorded(row.session_id)}</Descriptions.Item>
            <Descriptions.Item label="Requested model">{recorded(row.model)}</Descriptions.Item>
            <Descriptions.Item label="Mapped model">{recorded(row.model_mapped)}</Descriptions.Item>
            <Descriptions.Item label="Final model">{recorded(row.final_model)}</Descriptions.Item>
            <Descriptions.Item label="Route reason">{recorded(row.route_reason)}</Descriptions.Item>
            <Descriptions.Item label="Route receipt"><Typography.Text code>{recorded(row.route_receipt)}</Typography.Text></Descriptions.Item>
            <Descriptions.Item label="Backend">{recorded(row.backend)}</Descriptions.Item>
            <Descriptions.Item label="Backend type">{recorded(row.backend_type)}</Descriptions.Item>
            <Descriptions.Item label="Role">{recorded(row.role)}</Descriptions.Item>
            <Descriptions.Item label="Scenario">{recorded(row.scenario)}</Descriptions.Item>
            <Descriptions.Item label="Routing">{row.fallback_used ? <Tag color="warning">Fallback used</Tag> : "No fallback"}</Descriptions.Item>
            {row.replay_id && <Descriptions.Item label="Replay ID">{row.replay_id}</Descriptions.Item>}
            {row.replay_original_request_id && <Descriptions.Item label="Replay source">{row.replay_original_request_id}</Descriptions.Item>}
        </Descriptions>
    </Card>;
}
