import { useState, useCallback, useEffect, useReducer, useRef } from "react";
import { Card, Typography, Input, Row, Col, Table, Tag, Button, Form, Modal, Tooltip, Select, Alert } from "antd";
import { useSearchParams, useLocation } from "react-router-dom";
import client from "../../api/client";
import { isUnavailable, UnavailableAlert } from "./shared";
import InvestigationBar from "./InvestigationBar";
import { investigationSearchQuery, investigationURL } from "./investigation";
import { useInvestigationState } from "./useInvestigationState";
import { failQuery, initialPanelState, startQuery, succeedQuery } from "./panelState";
import RouteEvidence, { type RouteEvidenceRow } from "./RouteEvidence";
import ExplorerPayloadStatus, { type ChunkEvidence, type PayloadEvidence } from "./ExplorerPayloadStatus";

const { Title } = Typography;

type SearchRow = RouteEvidenceRow & {
    id: string;
    ts: string;
    request_id: string;
    api_key_name?: string;
    project_id?: string;
    endpoint: string;
    is_stream: boolean;
    model: string;
    model_mapped?: string;
    backend: string;
    route_reason?: string;
    status_code: number;
    is_success: boolean;
    error_message?: string;
    input_tokens: number;
    output_tokens: number;
    total_tokens: number;
    cost: number | null;
    duration_ms: number | null;
    ttft_ms: number | null;
    tpot_ms: number | null;
    chunk_count: number;
    tokens_per_sec: number | null;
    client_ip?: string;
    user_agent?: string;
    contains_pii?: boolean;
};

const evidenceKeys = ["trace_id", "correlation_id", "session_id", "route_reason", "final_model", "role"] as const;
interface PayloadResponse {
    id: string;
    ts: string;
    req_body?: unknown;
    resp_body?: unknown;
    req_raw?: string;
    resp_raw?: string;
    req_truncated: boolean;
    resp_truncated: boolean;
}

interface ChunkRow {
    seq: number;
    ts: string;
    delta_ms: number;
    bytes: number;
}

interface ExpandedDetail {
    payload: PayloadEvidence;
    chunks: ChunkEvidence;
}

interface ReplayResult {
    replay_id: string;
    original_request_id: string;
    new_request_id?: string;
    endpoint: string;
    status: number;
    outcome: string;
    transformations: string[];
    effective_timeout_ms: number;
    response?: unknown;
}

interface ReplayError {
    error: string;
}

const PAGE_SIZE = 50;

const bodyToText = (p: PayloadResponse) => {
    const parts: string[] = [];
    const reqText = p.req_raw && p.req_raw.length > 0
        ? p.req_raw
        : p.req_body ? JSON.stringify(p.req_body, null, 2) : "";
    const respText = p.resp_raw && p.resp_raw.length > 0
        ? p.resp_raw
        : p.resp_body ? JSON.stringify(p.resp_body, null, 2) : "";
    if (reqText) parts.push("── request ──\n" + reqText + (p.req_truncated ? "\n(truncated)" : ""));
    if (respText) parts.push("── response ──\n" + respText + (p.resp_truncated ? "\n(truncated)" : ""));
    return parts.join("\n\n");
};

const errorText = (reason: unknown) => reason instanceof Error ? reason.message : String(reason || "Request failed");
const nullable = (value: number | null, suffix = "", digits = 0) => value === null || value === undefined ? "Unknown" : `${value.toFixed(digits)}${suffix}`;

export default function Explorer() {
    const [state, dispatch] = useReducer((current: ReturnType<typeof initialPanelState<SearchRow[]>>, action: { type: "start" | "success" | "fail"; key: string; requestID: number; rows?: SearchRow[]; error?: string }) => {
        if (action.type === "start") return startQuery(current, action.key);
        if (action.type === "success") return succeedQuery(current, action.key, action.rows || [], action.requestID, new Date().toISOString(), []);
        return failQuery(current, action.requestID, action.error || "Search failed");
    }, undefined, () => initialPanelState<SearchRow[]>());
    const requestCounter = useRef(0);
    const [unavailable, setUnavailable] = useState(false);
    const [total, setTotal] = useState(0);
    const [page, setPage] = useState(1);
    const [expanded, setExpanded] = useState<Record<string, ExpandedDetail>>({});
    const [replayBusy, setReplayBusy] = useState<string | null>(null);
    const [replayResult, setReplayResult] = useState<ReplayResult | null>(null);
    const [replayError, setReplayError] = useState<ReplayError | null>(null);
    const [replayCandidate, setReplayCandidate] = useState<SearchRow | null>(null);
    const [searchParams, setSearchParams] = useSearchParams();
    const location = useLocation();
    const [form] = Form.useForm();
    const investigation = useInvestigationState(location.search);
    const evidenceQuery = Object.fromEntries([...searchParams.entries()].filter(([key]) => [...evidenceKeys, "request_id", "fallback_used", "q", "api_key_name", "status_code", "min_duration_ms"].includes(key)));
    const serializedInvestigation = JSON.stringify({ investigation, evidenceQuery });
    const rows = state.data || [];
    const loading = state.status === "loading" || state.status === "refreshing";

    const runSearch = useCallback(async (pageNum = 1) => {
        requestCounter.current += 1;
        const requestID = requestCounter.current;
        dispatch({ type: "start", key: serializedInvestigation, requestID });
        const v = form.getFieldsValue();
        const fallback = searchParams.get("fallback_used");
        const body = {
            ...investigationSearchQuery(investigation, pageNum),
            q: v.q || searchParams.get("q") || "",
            api_key_name: v.api_key_name || searchParams.get("api_key_name") || "",
            status_code: v.status_code || 0,
            min_duration_ms: v.min_duration_ms || 0,
            request_id: v.request_id || searchParams.get("request_id") || "",
            trace_id: v.trace_id || searchParams.get("trace_id") || "",
            correlation_id: v.correlation_id || searchParams.get("correlation_id") || "",
            session_id: v.session_id || searchParams.get("session_id") || "",
            route_reason: v.route_reason || searchParams.get("route_reason") || "",
            final_model: v.final_model || searchParams.get("final_model") || "",
            role: v.role || searchParams.get("role") || "",
            ...(fallback === "true" || fallback === "false" ? { fallback_used: fallback === "true" } : {}),
        };
        try {
            const res = await client.post("/insights/logs/search", body);
            dispatch({ type: "success", key: serializedInvestigation, requestID, rows: res.data.rows || [] });
            setTotal(res.data.total || 0);
            setPage(pageNum);
            setUnavailable(false);
            setExpanded({});
        } catch (err) {
            setUnavailable(isUnavailable(err));
            dispatch({ type: "fail", key: serializedInvestigation, requestID, error: errorText(err) });
        }
    }, [form, investigation, searchParams, serializedInvestigation]);

    useEffect(() => {
        const values: Record<string, unknown> = {
            q: searchParams.get("q") || "", api_key_name: searchParams.get("api_key_name") || "",
            status_code: Number(searchParams.get("status_code")) || 0, min_duration_ms: Number(searchParams.get("min_duration_ms")) || 0,
            request_id: searchParams.get("request_id") || "", fallback_used: searchParams.get("fallback_used") || "all",
        };
        for (const key of evidenceKeys) values[key] = searchParams.get(key) || "";
        form.setFieldsValue(values);
        runSearch(1);
        // eslint-disable-next-line react-hooks/exhaustive-deps
    }, [serializedInvestigation]);

    const updateEvidence = (key: string, value: string | null) => {
        const next = new URLSearchParams(investigationURL(investigation));
        for (const [name, current] of searchParams) if (!["from", "to", "timezone", "granularity", "population", "aggregation_version", "project_id", "backend", "backend_type", "model", "endpoint", "scenario", "is_stream", "is_success"].includes(name)) next.set(name, current);
        if (value) next.set(key, value); else next.delete(key);
        setSearchParams(next, { replace: true });
    };

    const loadDetail = async (record: SearchRow) => {
        setExpanded((prev) => ({ ...prev, [record.id]: { payload: { status: "loading" }, chunks: { status: "loading" } } }));
        const [payloadRes, chunksRes] = await Promise.allSettled([client.get(`/insights/logs/${record.id}/payload`), client.get(`/insights/logs/${record.id}/chunks`)]);
        const payload: PayloadEvidence = payloadRes.status === "fulfilled" ? { status: "fulfilled", body: bodyToText(payloadRes.value.data) } : { status: "rejected", error: errorText(payloadRes.reason) };
        const chunks: ChunkEvidence = chunksRes.status === "fulfilled" ? { status: "fulfilled", rows: (chunksRes.value.data.chunks || []) as ChunkRow[] } : { status: "rejected", error: errorText(chunksRes.reason) };
        setExpanded((prev) => ({ ...prev, [record.id]: { payload, chunks } }));
    };

    const retryPayload = async (record: SearchRow) => {
        setExpanded((prev) => ({ ...prev, [record.id]: { ...prev[record.id], payload: { status: "loading" } } }));
        try {
            const response = await client.get(`/insights/logs/${record.id}/payload`);
            setExpanded((prev) => ({ ...prev, [record.id]: { ...prev[record.id], payload: { status: "fulfilled", body: bodyToText(response.data) } } }));
        } catch (error) {
            setExpanded((prev) => ({ ...prev, [record.id]: { ...prev[record.id], payload: { status: "rejected", error: errorText(error) } } }));
        }
    };

    const expandRow = async (record: SearchRow) => {
        if (expanded[record.id] !== undefined) return;
        await loadDetail(record);
    };

    const replayRow = async () => {
        if (!replayCandidate) return;
        const record = replayCandidate;
        const effectiveTimeoutMS = 300000;
        setReplayCandidate(null);
        setReplayBusy(record.id);
        setReplayError(null);
        try {
            const res = await client.post(
                `/insights/logs/${record.id}/replay`,
                { confirm_live: true, client_timeout_ms: effectiveTimeoutMS },
                { timeout: Math.max(30000, effectiveTimeoutMS + 5000) },
            );
            setReplayResult(res.data as ReplayResult);
        } catch (err) {
            const detail = (err as { response?: { data?: { error?: string } } })?.response?.data?.error || "Replay request failed; the upstream request may still have been dispatched.";
            setReplayError({ error: detail });
        } finally {
            setReplayBusy(null);
        }
    };

    if (unavailable) return <UnavailableAlert />;

    return (
        <div>
            <Title level={4} style={{ marginBottom: 16 }}>Log Explorer</Title>
            <InvestigationBar />
            <Card style={{ marginBottom: 16 }}>
                <Form
                    form={form}
                    layout="vertical"
                    onFinish={() => runSearch(1)}
                >
                    <Row gutter={12}>
                        <Col span={4}>
                            <Form.Item name="q" label="Search">
                                <Input placeholder="model / error / request id" allowClear />
                            </Form.Item>
                        </Col>
                        <Col span={3}>
                            <Form.Item name="api_key_name" label="API Key">
                                <Input allowClear />
                            </Form.Item>
                        </Col>
                        <Col span={2}>
                            <Form.Item name="status_code" label="Status">
                                <Input type="number" placeholder="e.g. 500" />
                            </Form.Item>
                        </Col>
                        <Col span={2}>
                            <Form.Item name="min_duration_ms" label="Min ms">
                                <Input type="number" />
                            </Form.Item>
                        </Col>
                        <Col span={4}><Form.Item name="request_id" label="Request ID"><Input onChange={(event) => updateEvidence("request_id", event.target.value)} allowClear /></Form.Item></Col>
                        <Col span={4}><Form.Item name="trace_id" label="Trace ID"><Input onChange={(event) => updateEvidence("trace_id", event.target.value)} allowClear /></Form.Item></Col>
                        <Col span={4}><Form.Item name="correlation_id" label="Correlation ID"><Input onChange={(event) => updateEvidence("correlation_id", event.target.value)} allowClear /></Form.Item></Col>
                        <Col span={4}><Form.Item name="session_id" label="Session ID"><Input onChange={(event) => updateEvidence("session_id", event.target.value)} allowClear /></Form.Item></Col>
                    </Row>
                    <Row gutter={12}>
                        <Col span={4}><Form.Item name="route_reason" label="Route reason"><Input onChange={(event) => updateEvidence("route_reason", event.target.value)} allowClear /></Form.Item></Col>
                        <Col span={4}><Form.Item name="final_model" label="Final model"><Input onChange={(event) => updateEvidence("final_model", event.target.value)} allowClear /></Form.Item></Col>
                        <Col span={4}><Form.Item name="role" label="Role"><Input onChange={(event) => updateEvidence("role", event.target.value)} allowClear /></Form.Item></Col>
                        <Col span={4}><Form.Item name="fallback_used" label="Fallback"><Select onChange={(value) => updateEvidence("fallback_used", value === "all" ? null : value)} options={[{ value: "all", label: "All fallback states" }, { value: "true", label: "Fallback true" }, { value: "false", label: "Fallback false" }]} /></Form.Item></Col>
                        <Col span={4} style={{ display: "flex", alignItems: "flex-end", paddingBottom: 24 }}>
                            <Button type="primary" htmlType="submit" loading={loading}>
                                Search
                            </Button>
                        </Col>
                    </Row>
                </Form>
            </Card>
            <Card title={state.status === "stale" ? <Tag color="warning">Stale</Tag> : state.status === "refreshing" ? <Tag>Refreshing</Tag> : undefined}>
                {state.error && rows.length > 0 && <Alert type="warning" message="Search failed; retained stale rows" description={state.error} style={{ marginBottom: 12 }} />}
                <Table
                    dataSource={rows}
                    rowKey="id"
                    loading={loading}
                    size="small"
                    pagination={{
                        current: page,
                        pageSize: PAGE_SIZE,
                        total,
                        showSizeChanger: false,
                        onChange: (p) => runSearch(p),
                    }}
                    expandable={{
                        expandedRowRender: (record) => {
                            const detail = expanded[record.id] || { payload: { status: "loading" as const }, chunks: { status: "loading" as const } };
                            return <div><RouteEvidence row={record} /><ExplorerPayloadStatus payload={detail.payload} chunks={detail.chunks} onRetryPayload={() => retryPayload(record)} /></div>;
                        },
                        onExpand: (_expanded, record) => expandRow(record),
                    }}
                    columns={[
                        { title: "Time", dataIndex: "ts", width: 200, render: (v: string) => v.replace("T", " ").replace(/Z$/, "") },
                        { title: "Endpoint", dataIndex: "endpoint", width: 160, ellipsis: true },
                        { title: "Model", dataIndex: "model", ellipsis: true, render: (v: string, r: SearchRow) => r.model_mapped ? <span title={`mapped: ${r.model_mapped}`}>{v}</span> : v },
                        { title: "Backend", dataIndex: "backend", width: 110 },
                        {
                            title: "Status",
                            dataIndex: "status_code",
                            width: 80,
                            render: (v: number, r: SearchRow) => (
                                <Tag color={r.is_success ? "green" : "red"}>{v}</Tag>
                            ),
                        },
                        { title: "Stream", dataIndex: "is_stream", width: 70, render: (v: boolean) => (v ? "sse" : "json") },
                        { title: "In", dataIndex: "input_tokens", width: 80, render: (v: number) => v.toLocaleString() },
                        { title: "Out", dataIndex: "output_tokens", width: 80, render: (v: number) => v.toLocaleString() },
                        { title: "TTFT", dataIndex: "ttft_ms", width: 80, render: (v: number | null) => nullable(v, " ms") },
                        { title: "TPOT", dataIndex: "tpot_ms", width: 80, render: (v: number | null) => nullable(v, " ms", 1) },
                        { title: "Dur", dataIndex: "duration_ms", width: 80, render: (v: number | null) => nullable(v, " ms") },
                        { title: "Cost", dataIndex: "cost", width: 80, render: (v: number | null) => nullable(v, "", 4) },
                        { title: "Key", dataIndex: "api_key_name", ellipsis: true },
                        {
                            title: "PII",
                            dataIndex: "contains_pii",
                            width: 60,
                            render: (v?: boolean) => (v ? <Tag color="orange">PII</Tag> : "-"),
                        },
                        {
                            title: "",
                            key: "replay",
                            width: 80,
                            render: (_v: unknown, r: SearchRow) => (
                                <Tooltip title="Re-send the stored request body through the full gateway chain (stream forced off)">
                                    <Button
                                        type="link"
                                        size="small"
                                        loading={replayBusy === r.id}
                                        onClick={() => setReplayCandidate(r)}
                                    >
                                        Replay
                                    </Button>
                                </Tooltip>
                            ),
                        },
                    ]}
                />
            </Card>
            <Modal
                open={!!replayCandidate}
                title="Confirm live replay"
                okText="Confirm replay"
                confirmLoading={!!replayBusy}
                onOk={replayRow}
                onCancel={() => setReplayCandidate(null)}
            >
                <Alert
                    type="warning"
                    showIcon
                    message="This creates a new live inference request"
                    description="It may incur cost and upstream side effects. The gateway forces non-streaming and strips credential-shaped fields. Upstream processing may continue after browser disconnect."
                />
                <p>Original request: <code>{replayCandidate?.request_id}</code></p>
                <p>Endpoint: <code>{replayCandidate?.endpoint}</code></p>
            </Modal>
            <Modal
                open={!!replayResult}
                title="Replay evidence"
                footer={null}
                onCancel={() => setReplayResult(null)}
                width={720}
            >
                {replayResult && (
                    <>
                        <Alert
                            type={replayResult.outcome === "completed" ? "success" : "warning"}
                            showIcon
                            message={replayResult.outcome === "completed" ? "Replay completed" : "Replay outcome needs investigation"}
                            description={replayResult.outcome}
                        />
                        <p>Original request ID: <code>{replayResult.original_request_id}</code></p>
                        <p>
                            New request ID:{" "}
                            {replayResult.new_request_id ? (
                                <Button
                                    type="link"
                                    onClick={() => {
                                        updateEvidence("request_id", replayResult.new_request_id || null);
                                        setReplayResult(null);
                                    }}
                                >
                                    {replayResult.new_request_id}
                                </Button>
                            ) : "-"}
                        </p>
                        <p>Endpoint: <code>{replayResult.endpoint}</code></p>
                        <p>Status: <Tag>{replayResult.status || "unknown"}</Tag></p>
                        <p>Transformations: {replayResult.transformations.map((item) => <Tag key={item}>{item}</Tag>)}</p>
                        <p>Effective request: <Tag>stream=false</Tag> <Tag>credential-shaped fields removed</Tag></p>
                        <p>Effective timeout: {replayResult.effective_timeout_ms} ms</p>
                        <pre style={{ maxHeight: 420, overflow: "auto", fontSize: 12 }}>
                            {JSON.stringify(replayResult.response, null, 2)}
                        </pre>
                    </>
                )}
            </Modal>
            <Modal
                open={!!replayError} title="Replay dispatch failed" footer={null} onCancel={() => setReplayError(null)}>
                <Alert type="warning" showIcon message="Outcome is uncertain" description={replayError?.error} />
            </Modal>
        </div>
    );
}
