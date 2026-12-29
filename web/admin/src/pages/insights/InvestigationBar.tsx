import { useState } from "react";
import { Alert, Button, Card, Col, Input, Row, Select, Space, Typography } from "antd";
import { Download, RotateCcw } from "lucide-react";
import { Link, useLocation, useNavigate } from "react-router-dom";
import type { Granularity, InvestigationState, Population } from "./contracts";
import { downloadInvestigationExport, type ExportResult } from "./export";
import { investigationURL, parseInvestigationURL } from "./investigation";
import { nextBucketStart } from "./time";
import { useInvestigationState } from "./useInvestigationState";

export type InvestigationRoute = "/admin/" | "/admin/insights/explorer" | "/admin/insights/latency" | "/admin/insights/compare" | "/admin/insights/capacity" | "/admin/insights/anomalies" | "/admin/insights/optimize" | "/admin/insights/slo";

export type DrilldownTarget = {
    route: InvestigationRoute;
    state: InvestigationState;
    evidenceLabel: string;
};

export const BucketDurationMS: Record<Granularity, number> = {
    minute: 60 * 1000,
    hour: 60 * 60 * 1000,
    day: 24 * 60 * 60 * 1000,
};

const populationLabels: Record<Population, string> = {
    all_requests: "All requests",
    generation: "Generation",
    streaming_generation: "Streaming generation",
    generation_with_ttft: "Generation with TTFT",
};

const routes: { route: InvestigationRoute; label: string }[] = [
    { route: "/admin/", label: "Dashboard" },
    { route: "/admin/insights/explorer", label: "Explorer" },
    { route: "/admin/insights/latency", label: "Latency" },
    { route: "/admin/insights/compare", label: "Compare" },
    { route: "/admin/insights/capacity", label: "Capacity" },
    { route: "/admin/insights/anomalies", label: "Anomalies" },
    { route: "/admin/insights/optimize", label: "Optimize" },
    { route: "/admin/insights/slo", label: "SLO" },
];

export function DrilldownLink({ route, state, evidenceLabel }: DrilldownTarget) {
    return <Link to={{ pathname: route, search: `?${investigationURL(state)}` }}>{evidenceLabel}</Link>;
}

export function latencyDrilldown(state: InvestigationState, bucket: {
    bucket: string;
    backend?: string;
    backend_type?: string;
    model?: string;
    endpoint?: string;
}): DrilldownTarget {
    const from = new Date(bucket.bucket);
    const next = nextBucketStart(bucket.bucket, state.granularity, state.timezone);
    return {
        route: "/admin/insights/explorer",
        evidenceLabel: "Inspect bucket requests",
        state: {
            ...state,
            from: from.toISOString(),
            to: new Date(next).toISOString(),
            backend: bucket.backend || state.backend,
            backend_type: bucket.backend_type || state.backend_type,
            model: bucket.model || state.model,
            endpoint: bucket.endpoint || state.endpoint,
        },
    };
}

export function capacityRequestDrilldown(state: InvestigationState): DrilldownTarget {
    const supported = parseInvestigationURL(`?${investigationURL(state)}`);
    return { route: "/admin/insights/explorer", state: supported, evidenceLabel: "Inspect request evidence" };
}

export default function InvestigationBar() {
    const location = useLocation();
    const navigate = useNavigate();
    const state = useInvestigationState(location.search);
    const [exporting, setExporting] = useState(false);
    const [exportResult, setExportResult] = useState<ExportResult | null>(null);
    const unsupported = (["is_stream", "is_success"] as const).filter((key) => state[key] !== null);
    const update = (changes: Partial<InvestigationState>) => {
        const next = { ...state, ...changes };
        navigate({ pathname: location.pathname, search: `?${investigationURL(next)}` });
    };
    const reset = () => {
        const now = new Date();
        const fresh = parseInvestigationURL("?period=24h", now);
        navigate({ pathname: location.pathname, search: `?${investigationURL(fresh)}` });
    };
    const exportNDJSON = async () => {
        setExporting(true);
        setExportResult(null);
        try {
            setExportResult(await downloadInvestigationExport(state));
        } catch (error) {
            console.error("Investigation export failed", error);
            setExportResult({ status: "Failed", notice: "Export incomplete", error: "Download or response parsing failed" });
        } finally {
            setExporting(false);
        }
    };

    return <Card size="small" style={{ marginBottom: 16 }}>
        <Space direction="vertical" size={12} style={{ width: "100%" }}>
            <Space wrap>
                {routes.map((item) => <DrilldownLink key={item.route} route={item.route} state={state} evidenceLabel={item.label} />)}
            </Space>
            <Row gutter={[12, 12]} align="middle">
                <Col><Input aria-label="From" value={state.from} onChange={(event) => update({ from: event.target.value })} style={{ width: 230 }} /></Col>
                <Col><Input aria-label="To" value={state.to} onChange={(event) => update({ to: event.target.value })} style={{ width: 230 }} /></Col>
                <Col><Input aria-label="Timezone" value={state.timezone} onChange={(event) => update({ timezone: event.target.value })} style={{ width: 180 }} /></Col>
                <Col><Input aria-label="Granularity" value={state.granularity} onChange={(event) => update({ granularity: event.target.value as Granularity })} style={{ width: 110 }} /></Col>
                <Col><Select aria-label="Population" value={state.population} onChange={(population) => update({ population })} style={{ width: 200 }} options={Object.entries(populationLabels).map(([value, label]) => ({ value, label }))} /></Col>
                <Col><Button aria-label="Reset" icon={<RotateCcw size={14} />} onClick={reset}>Reset</Button></Col>
                <Col><Button icon={<Download size={14} />} loading={exporting} onClick={exportNDJSON}>Export NDJSON</Button></Col>
            </Row>
            <Row gutter={[12, 12]}>
                <Col><Input aria-label="Backend" placeholder="Backend" value={state.backend} onChange={(event) => update({ backend: event.target.value })} /></Col>
                <Col><Input aria-label="Backend type" placeholder="Backend type" value={state.backend_type} onChange={(event) => update({ backend_type: event.target.value })} /></Col>
                <Col><Input aria-label="Model" placeholder="Model" value={state.model} onChange={(event) => update({ model: event.target.value })} /></Col>
                <Col><Input aria-label="Endpoint" placeholder="Endpoint" value={state.endpoint} onChange={(event) => update({ endpoint: event.target.value })} /></Col>
                <Col><Input aria-label="Project" placeholder="Project" value={state.project_id} onChange={(event) => update({ project_id: event.target.value })} /></Col>
                <Col><Input aria-label="Scenario" placeholder="Scenario" value={state.scenario} onChange={(event) => update({ scenario: event.target.value })} /></Col>
                <Col><Select aria-label="Stream" value={state.is_stream === null ? "all" : String(state.is_stream)} onChange={(value) => update({ is_stream: value === "all" ? null : value === "true" })} style={{ width: 130 }} options={[{ value: "all", label: "All streams" }, { value: "true", label: "Stream true" }, { value: "false", label: "Stream false" }]} /></Col>
                <Col><Select aria-label="Success" value={state.is_success === null ? "all" : String(state.is_success)} onChange={(value) => update({ is_success: value === "all" ? null : value === "true" })} style={{ width: 130 }} options={[{ value: "all", label: "All results" }, { value: "true", label: "Success true" }, { value: "false", label: "Success false" }]} /></Col>
            </Row>
            <Typography.Text type="secondary">{populationLabels[state.population]}; exact request, trace, correlation, session, API key, status, and duration filters are Explorer-only.</Typography.Text>
            {unsupported.length > 0 && <Typography.Text type="warning">Unsupported on analytical views: {unsupported.join(", ")}; these filters apply only in Explorer.</Typography.Text>}
            {exportResult && <Alert type={exportResult.status === "Complete" ? "success" : "error"} showIcon message={exportResult.notice} description={exportResult.error} />}
        </Space>
    </Card>;
}
