import { useState } from "react";
import { Alert, Button, Switch, Typography, Tooltip } from "antd";
import { useLocation } from "react-router-dom";
import {
    ComposedChart, Line, Bar, XAxis, YAxis, CartesianGrid,
    Tooltip as RTooltip, Legend, ResponsiveContainer, ReferenceLine,
} from "recharts";
import type { ResponseMeta } from "./contracts";
import PanelBoundary from "./PanelBoundary";
import useInsightsQuery from "./useInsightsQuery";
import InvestigationBar, { DrilldownLink, latencyDrilldown } from "./InvestigationBar";
import { investigationURL, parseInvestigationURL, viewInvestigationParams } from "./investigation";
import { useInvestigationState } from "./useInvestigationState";
import { anomalyBucketKey, bucketDurationMS } from "./time";
import { Link } from "react-router-dom";

const { Title } = Typography;

interface LatencyBucket {
    bucket: string;
    requests: number;
    ttft_p50_ms: number | null;
    ttft_p95_ms: number | null;
    ttft_p99_ms: number | null;
    tpot_p50_ms: number | null;
    tpot_p95_ms: number | null;
    tpot_p99_ms: number | null;
    p50_ms: number | null;
    p95_ms: number | null;
    p99_ms: number | null;
    avg_duration_ms: number | null;
    error_count: number;
}

interface LatencyResponse {
    from: string;
    to: string;
    granularity: string;
    series: LatencyBucket[];
    meta: ResponseMeta;
}

interface AnomalyMark {
    id: number;
    ts: string;
    backend?: string;
    model?: string;
    kind: string;
    severity: string;
}

export default function Latency() {
    const [showAnomalies, setShowAnomalies] = useState(true);
    const location = useLocation();
    const investigationState = useInvestigationState(location.search);
    const params = viewInvestigationParams(investigationState, "latency");
    const key = JSON.stringify(params);
    const { state, meta, refresh } = useInsightsQuery<LatencyResponse>({ path: "/insights/latency", params, key });
    const anomalyQuery = useInsightsQuery<AnomalyMark[]>({
        path: "/anomalies", params: { ...viewInvestigationParams(investigationState, "latency"), limit: 200 }, key,
        select: (body) => ((body.anomalies || []) as AnomalyMark[]),
    });
    const data = state.data;
    const series = data?.series || [];
    const anomalies = anomalyQuery.state.data || [];
    const anomalyLines = showAnomalies ? anomalies.map((a) => {
        const bucketStart = anomalyBucketKey(a.ts, "", data?.granularity || "hour", investigationState.timezone);
        const bucket = series.find((candidate) => new Date(candidate.bucket).getTime() === new Date(bucketStart).getTime());
        return bucket ? { x: bucket.bucket, kind: a.kind, severity: a.severity, id: a.id } : null;
    }).filter(Boolean) as { x: string; kind: string; severity: string; id: number }[] : [];
    const combinedState = { ...state, status: state.data && (anomalyQuery.state.status === "failed" || anomalyQuery.state.status === "stale") ? "partial" as const : state.status };
    const anomalyFailure = anomalyQuery.state.status === "failed" || anomalyQuery.state.status === "stale";
    const anomalyEvidenceState = (anomaly: AnomalyMark) => {
        const from = anomalyBucketKey(anomaly.ts, "", data?.granularity || "hour", investigationState.timezone);
        const base = parseInvestigationURL(`?${investigationURL({ ...investigationState, from, backend: anomaly.backend || investigationState.backend, model: anomaly.model || investigationState.model })}`);
        return { ...base, from, to: new Date(new Date(from).getTime() + bucketDurationMS(data?.granularity || "hour")).toISOString() };
    };

    return (
        <div>
            <div style={{ display: "flex", justifyContent: "space-between", marginBottom: 16, gap: 8 }}>
                <Title level={4} style={{ margin: 0 }}>Latency (TTFT / TPOT)</Title>
                <Tooltip title="Overlay detected anomalies on the latency timeline"><span style={{ display: "inline-flex", alignItems: "center", gap: 6 }}>anomalies <Switch size="small" checked={showAnomalies} onChange={setShowAnomalies} /></span></Tooltip>
            </div>
            <InvestigationBar />
            {anomalyFailure && <Alert type="warning" message="Anomaly source failed" description={anomalyQuery.state.error || "Anomaly evidence is unavailable; latency evidence remains visible."} style={{ marginBottom: 12 }} />}
            <PanelBoundary state={{ ...combinedState, status: data && series.length === 0 && (combinedState.status === "current" || combinedState.status === "partial") ? "empty" : combinedState.status }} meta={meta} metric="duration_p95_ms" title="Generation latency evidence">
                {(response) => (
                    <>
                        {response.meta.coverage.latest_persisted_at && <Typography.Text type="secondary">Persisted through {response.meta.coverage.latest_persisted_at}</Typography.Text>}
                        <div style={{ display: "flex", flexWrap: "wrap", gap: 8, margin: "12px 0" }}>
                            {response.series.map((bucket) => <DrilldownLink key={bucket.bucket} {...latencyDrilldown(investigationState, bucket)} />)}
                        </div>
                        <ResponsiveContainer width="100%" height={320}><ComposedChart data={response.series}>
                            <CartesianGrid strokeDasharray="3 3" /><XAxis dataKey="bucket" /><YAxis unit="ms" /><RTooltip /><Legend />
                            <Line type="monotone" dataKey="p50_ms" name="Duration p50" stroke="CHART.primary" dot={false} connectNulls={false} />
                            <Line type="monotone" dataKey="p95_ms" name="Duration p95" stroke="CHART.danger" dot={false} connectNulls={false} />
                            <Line type="monotone" dataKey="p99_ms" name="Duration p99" stroke="CHART.violet" dot={false} connectNulls={false} />
                        </ComposedChart></ResponsiveContainer>
                    </>
                )}
            </PanelBoundary>
            {data && series.length > 0 && (
                <>
                    <PanelBoundary state={combinedState} meta={meta} metric="ttft_p95_ms" title="Time to First Token (ms)">
                        {() => <ResponsiveContainer width="100%" height={320}><ComposedChart data={series}>
                            <CartesianGrid strokeDasharray="3 3" /><XAxis dataKey="bucket" /><YAxis yAxisId="left" unit="ms" /><YAxis yAxisId="right" orientation="right" /><RTooltip /><Legend />
                            <Bar yAxisId="right" dataKey="requests" name="generation requests" fill="CHART.primary" fillOpacity={0.15} />
                            <Line yAxisId="left" type="monotone" dataKey="ttft_p50_ms" name="TTFT p50" stroke="CHART.primary" strokeWidth={2} dot={false} connectNulls={false} />
                            <Line yAxisId="left" type="monotone" dataKey="ttft_p95_ms" name="TTFT p95" stroke="CHART.danger" strokeWidth={2} dot={false} connectNulls={false} />
                            <Line yAxisId="left" type="monotone" dataKey="ttft_p99_ms" name="TTFT p99" stroke="CHART.violet" strokeWidth={1.5} strokeDasharray="6 3" dot={false} connectNulls={false} />
                            {anomalyLines.map((a) => <ReferenceLine key={`ttft-${a.id}`} yAxisId="left" x={a.x} stroke={a.severity === "high" ? "CHART.danger" : "CHART.warning"} strokeDasharray="2 4" label={{ value: a.kind, position: "insideTopLeft", fontSize: 10 }} />)}
                            {anomalies.map((a) => <Link key={`evidence-${a.id}`} to={{ pathname: "/admin/insights/explorer", search: `?${investigationURL(anomalyEvidenceState(a))}` }}>Inspect anomaly {a.id}</Link>)}
                        </ComposedChart></ResponsiveContainer>}
                    </PanelBoundary>
                    <PanelBoundary state={combinedState} meta={meta} metric="tpot_p95_ms" title="Time Per Output Token (ms/token)">
                        {() => <ResponsiveContainer width="100%" height={320}><ComposedChart data={series}>
                            <CartesianGrid strokeDasharray="3 3" /><XAxis dataKey="bucket" /><YAxis yAxisId="left" unit="ms" /><YAxis yAxisId="right" orientation="right" /><RTooltip /><Legend />
                            <Bar yAxisId="right" dataKey="error_count" name="errors" fill="CHART.warning" fillOpacity={0.2} />
                            <Line yAxisId="left" type="monotone" dataKey="tpot_p50_ms" name="TPOT p50" stroke="CHART.success" strokeWidth={2} dot={false} connectNulls={false} />
                            <Line yAxisId="left" type="monotone" dataKey="tpot_p95_ms" name="TPOT p95" stroke="CHART.warning" strokeWidth={2} dot={false} connectNulls={false} />
                            <Line yAxisId="left" type="monotone" dataKey="tpot_p99_ms" name="TPOT p99" stroke="CHART.violet" strokeWidth={1.5} strokeDasharray="6 3" dot={false} connectNulls={false} />
                        </ComposedChart></ResponsiveContainer>}
                    </PanelBoundary>
                </>
            )}
            <Button type="default" onClick={refresh} style={{ marginTop: 16 }}>Refresh</Button>
        </div>
    );
}
