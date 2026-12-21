import { useState } from "react";
import { Button, Switch, Typography, Tooltip } from "antd";
import { useLocation } from "react-router-dom";
import {
    ComposedChart, Line, Bar, XAxis, YAxis, CartesianGrid,
    Tooltip as RTooltip, Legend, ResponsiveContainer, ReferenceLine,
} from "recharts";
import type { ResponseMeta } from "./contracts";
import PanelBoundary from "./PanelBoundary";
import useInsightsQuery from "./useInsightsQuery";
import InvestigationBar, { DrilldownLink, latencyDrilldown } from "./InvestigationBar";
import { viewInvestigationParams } from "./investigation";
import { useInvestigationState } from "./useInvestigationState";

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
        path: "/anomalies", params: { limit: 200 }, key: "latency-anomalies",
        select: (body) => ((body.anomalies || []) as { id: number; detected_at: string; kind: string; severity: string }[]).map((a) => ({ id: a.id, ts: a.detected_at, kind: a.kind, severity: a.severity })),
    });
    const data = state.data;
    const series = data?.series || [];
    const anomalies = anomalyQuery.state.data || [];
    const stepMS = (data?.granularity === "day" ? 24 : data?.granularity === "minute" ? 1 / 60 : 1) * 3600 * 1000;
    const anomalyLines = showAnomalies ? anomalies.map((a) => {
        const at = new Date(a.ts).getTime();
        const hit = series.find((b) => {
            const start = new Date(b.bucket).getTime();
            return at >= start && at < start + stepMS;
        });
        return hit ? { x: hit.bucket, kind: a.kind, severity: a.severity, id: a.id } : null;
    }).filter(Boolean) as { x: string; kind: string; severity: string; id: number }[] : [];

    return (
        <div>
            <div style={{ display: "flex", justifyContent: "space-between", marginBottom: 16, gap: 8 }}>
                <Title level={4} style={{ margin: 0 }}>Latency (TTFT / TPOT)</Title>
                <Tooltip title="Overlay detected anomalies on the latency timeline"><span style={{ display: "inline-flex", alignItems: "center", gap: 6 }}>anomalies <Switch size="small" checked={showAnomalies} onChange={setShowAnomalies} /></span></Tooltip>
            </div>
            <InvestigationBar />
            <PanelBoundary state={{ ...state, status: data && series.length === 0 && (state.status === "current" || state.status === "partial") ? "empty" : state.status }} meta={meta} metric="duration_p95_ms" title="Generation latency evidence">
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
                    <PanelBoundary state={state} meta={meta} metric="ttft_p95_ms" title="Time to First Token (ms)">
                        {() => <ResponsiveContainer width="100%" height={320}><ComposedChart data={series}>
                            <CartesianGrid strokeDasharray="3 3" /><XAxis dataKey="bucket" /><YAxis yAxisId="left" unit="ms" /><YAxis yAxisId="right" orientation="right" /><RTooltip /><Legend />
                            <Bar yAxisId="right" dataKey="requests" name="generation requests" fill="CHART.primary" fillOpacity={0.15} />
                            <Line yAxisId="left" type="monotone" dataKey="ttft_p50_ms" name="TTFT p50" stroke="CHART.primary" strokeWidth={2} dot={false} connectNulls={false} />
                            <Line yAxisId="left" type="monotone" dataKey="ttft_p95_ms" name="TTFT p95" stroke="CHART.danger" strokeWidth={2} dot={false} connectNulls={false} />
                            <Line yAxisId="left" type="monotone" dataKey="ttft_p99_ms" name="TTFT p99" stroke="CHART.violet" strokeWidth={1.5} strokeDasharray="6 3" dot={false} connectNulls={false} />
                            {anomalyLines.map((a) => <ReferenceLine key={`ttft-${a.id}`} yAxisId="left" x={a.x} stroke={a.severity === "high" ? "CHART.danger" : "CHART.warning"} strokeDasharray="2 4" label={{ value: a.kind, position: "insideTopLeft", fontSize: 10 }} />)}
                        </ComposedChart></ResponsiveContainer>}
                    </PanelBoundary>
                    <PanelBoundary state={state} meta={meta} metric="tpot_p95_ms" title="Time Per Output Token (ms/token)">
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
