import { Button, Card, Typography, Tooltip, Alert, Tag } from "antd";
import { useLocation } from "react-router-dom";
import {
    ComposedChart,
    Line,
    XAxis,
    YAxis,
    CartesianGrid,
    Tooltip as RTooltip,
    Legend,
    ResponsiveContainer,
} from "recharts";
import InvestigationBar, { DrilldownLink, capacityRequestDrilldown } from "./InvestigationBar";
import { viewInvestigationParams } from "./investigation";
import { useInvestigationState } from "./useInvestigationState";
import type { ResponseMeta, TimeInterval } from "./contracts";
import { absoluteDayStart, bucketKey, nextBucketStart } from "./time";
import PanelBoundary from "./PanelBoundary";
import useInsightsQuery from "./useInsightsQuery";

const { Title } = Typography;

interface LatencyBucket {
    bucket: string;
    requests: number;
}

interface LatencyResponse {
    series: LatencyBucket[];
    meta: ResponseMeta;
}

interface HWSample {
    ts: string;
    sys_mem_ratio: number;
    mlx_mem_ratio: number;
    swap_page_rate: number;
    gpu_util: number;
    loaded_models: number;
    collection_error: boolean;
}

interface HWResponse {
    samples: HWSample[];
    collection_errors: TimeInterval[];
    meta: ResponseMeta;
}

const HOURS = 24;

const heatColor = (v: number, max: number): string => {
    if (max <= 0 || v <= 0) return "#f0f0f0";
    const t = Math.min(1, Math.sqrt(v / max));
    const alpha = 0.15 + 0.85 * t;
    return `rgba(59, 76, 222, ${alpha.toFixed(2)})`;
};

const heatmapCellKey = (timestamp: string, timezone: string): string => {
    const key = bucketKey(timestamp, timezone, "hour");
    return `${key.slice(0, 10)}T${key.slice(11, 13)}`;
};

export const heatmapCounts = (buckets: LatencyBucket[], timezone = "UTC"): Map<string, number> => {
    const counts = new Map<string, number>();
    for (const bucket of buckets) {
        const key = heatmapCellKey(bucket.bucket, timezone);
        counts.set(key, (counts.get(key) || 0) + bucket.requests);
    }
    return counts;
};

export const heatmapDays = (investigationFrom: string, investigationTo: string, timezone = "UTC"): string[] => {
    const days: string[] = [];
    let day = absoluteDayStart(investigationFrom, timezone);
    const end = new Date(investigationTo).getTime();
    while (new Date(day).getTime() < end) {
        days.push(bucketKey(day, timezone, "day"));
        day = nextBucketStart(day, "day", timezone);
    }
    return days;
};

export default function Capacity() {
    const location = useLocation();
    const investigationState = useInvestigationState(location.search);
    const latencyParams = viewInvestigationParams(investigationState, "capacityHeatmap");
    const hardwareParams = { from: investigationState.from, to: investigationState.to, timezone: investigationState.timezone, granularity: "hour", aggregation_version: investigationState.aggregation_version, limit: 10000 };
    const latencyQuery = useInsightsQuery<LatencyResponse>({
        path: "/insights/latency",
        params: latencyParams,
        key: JSON.stringify(latencyParams),
    });
    const hardwareQuery = useInsightsQuery<HWResponse>({
        path: "/insights/hw-samples",
        params: hardwareParams,
        key: JSON.stringify(hardwareParams),
    });
    const buckets = latencyQuery.state.data?.series || [];
    const counts = heatmapCounts(buckets, investigationState.timezone);
    const days = heatmapDays(investigationState.from, investigationState.to, investigationState.timezone);
    const heatmapTitle = `Request Volume Heatmap (24h × ${days.length}d)`;
    const maxCell = Math.max(0, ...Array.from(counts.values()));
    const hwData = (hardwareQuery.state.data?.samples || []).map((sample) => ({
        ...sample,
        time: sample.ts.replace("T", " ").slice(5, 16),
        sys_mem_pct: Math.round(sample.sys_mem_ratio * 1000) / 10,
        mlx_mem_pct: Math.round(sample.mlx_mem_ratio * 1000) / 10,
        gpu_util_pct: Math.round(sample.gpu_util * 1000) / 10,
    }));
    const hardwareResponse = hardwareQuery.state.data;
    const hardwareCoverage = hardwareResponse?.meta.coverage;
    const hardwareTotal = hardwareCoverage?.total_rows ?? hardwareResponse?.samples.length ?? 0;
    const hardwareReturned = hardwareCoverage?.returned_rows ?? hardwareResponse?.samples.length ?? 0;
    const hardwareErrors = hardwareResponse?.collection_errors || [];

    return (
        <div>
            <div style={{ display: "flex", justifyContent: "space-between", marginBottom: 16 }}>
                <Title level={4} style={{ margin: 0 }}>Capacity</Title>
                <Button onClick={() => { latencyQuery.refresh(); hardwareQuery.refresh(); }}>Refresh</Button>
            </div>
            <InvestigationBar />
            <Typography.Text type="secondary">Hourly generation buckets over the selected {days.length} calendar days use {investigationState.timezone}. Repeated daylight-saving hours are aggregated. Hardware samples use the exact shared window and are not request-filtered.</Typography.Text>
            <div style={{ margin: "12px 0" }}><DrilldownLink {...capacityRequestDrilldown(investigationState)} /></div>
            <PanelBoundary state={latencyQuery.state} meta={latencyQuery.meta} title={heatmapTitle}>
                {() => (
                    <Card title={heatmapTitle} style={{ marginBottom: 24 }}>
                        <div style={{ overflowX: "auto" }}>
                            <table style={{ borderCollapse: "collapse", fontSize: 11 }}>
                                <thead>
                                    <tr>
                                        <th style={{ padding: "2px 8px", textAlign: "right" }}>day ({investigationState.timezone})</th>
                                        {Array.from({ length: HOURS }, (_, hour) => (
                                            <th key={hour} style={{ padding: 2, fontWeight: hour % 6 === 0 ? 600 : 400 }}>{hour}</th>
                                        ))}
                                    </tr>
                                </thead>
                                <tbody>
                                    {days.map((day) => (
                                        <tr key={day}>
                                            <td style={{ padding: "2px 8px", whiteSpace: "nowrap" }}>{day.slice(5)}</td>
                                            {Array.from({ length: HOURS }, (_, hour) => {
                                                const value = counts.get(`${day}T${hour}`) || 0;
                                                return (
                                                    <td key={hour} style={{ padding: 1 }}>
                                                        <Tooltip title={`${day} ${String(hour).padStart(2, "0")}:00 ${investigationState.timezone} — ${value} requests`}>
                                                            <div style={{ width: 18, height: 18, borderRadius: 3, background: heatColor(value, maxCell) }} />
                                                        </Tooltip>
                                                    </td>
                                                );
                                            })}
                                        </tr>
                                    ))}
                                </tbody>
                            </table>
                        </div>
                    </Card>
                )}
            </PanelBoundary>
            <PanelBoundary state={hardwareQuery.state} meta={hardwareQuery.meta} title="Hardware Capacity evidence">
                {() => (
                    <Card title="Hardware Capacity (memory / GPU / loaded models)">
                        {hardwareQuery.state.error && <Alert type="error" showIcon message="Hardware refresh failed; previous evidence is retained" description={hardwareQuery.state.error} style={{ marginBottom: 12 }} />}
                        <div style={{ display: "flex", gap: 8, alignItems: "center", flexWrap: "wrap", marginBottom: 12 }}>
                            <Tag>{hardwareReturned} of {hardwareTotal} samples</Tag>
                            {hardwareCoverage?.truncated && <Tag color="warning">Truncated</Tag>}
                            <Typography.Text type="secondary">Collection gaps: {hardwareCoverage?.collection_error_intervals ?? hardwareErrors.length}</Typography.Text>
                        </div>
                        {hardwareErrors.length > 0 && (
                            <Alert
                                type="warning"
                                showIcon
                                message={`Known collection gaps: ${hardwareErrors.map((interval) => `${interval.from} to ${interval.to}`).join(", ")}`}
                                style={{ marginBottom: 12 }}
                            />
                        )}
                        {(hardwareCoverage?.limitations || []).map((limitation) => <Typography.Paragraph key={limitation} type="secondary">{limitation}</Typography.Paragraph>)}
                        {hardwareReturned === 0 && hardwareTotal === 0 ? (
                            <Alert type="info" showIcon message="No hardware samples" description="No hardware samples were persisted in this window." />
                        ) : (
                        <ResponsiveContainer width="100%" height={340}>
                            <ComposedChart data={hwData}>
                                <CartesianGrid strokeDasharray="3 3" />
                                <XAxis dataKey="time" minTickGap={60} />
                                <YAxis yAxisId="left" unit="%" domain={[0, 100]} />
                                <YAxis yAxisId="right" orientation="right" allowDecimals={false} />
                                <RTooltip />
                                <Legend />
                                <Line yAxisId="left" type="monotone" dataKey="sys_mem_pct" name="system mem %" stroke="CHART.primary" strokeWidth={1.5} dot={false} />
                                <Line yAxisId="left" type="monotone" dataKey="mlx_mem_pct" name="MLX mem %" stroke="CHART.violet" strokeWidth={1.5} dot={false} />
                                <Line yAxisId="left" type="monotone" dataKey="gpu_util_pct" name="GPU util %" stroke="CHART.success" strokeWidth={1.5} dot={false} />
                                <Line yAxisId="right" type="stepAfter" dataKey="loaded_models" name="loaded models" stroke="CHART.warning" strokeWidth={1.5} dot={false} />
                            </ComposedChart>
                        </ResponsiveContainer>
                        )}
                    </Card>
                )}
            </PanelBoundary>
        </div>
    );
}
