// #421: persistent (PG-backed) Dashboard — KPI totals, cache hit rates,
// latency percentiles, top models/backends and the request/token trend.
// Reads /admin/api/insights/overview; survives restarts (unlike the removed
// in-memory legacy Dashboard).
import { useState } from "react";
import { Button, Card, Select, Typography, Row, Col, Alert, Statistic, Table, theme } from "antd";
import {
    ComposedChart,
    Line,
    Bar,
    XAxis,
    YAxis,
    CartesianGrid,
    Tooltip as RTooltip,
    Legend,
    ResponsiveContainer,
} from "recharts";
import {
    CheckCircleOutlined,
    CloseCircleOutlined,
    ThunderboltOutlined,
    DollarOutlined,
    ClockCircleOutlined,
    DatabaseOutlined,
} from "@ant-design/icons";
import { useLocation } from "react-router-dom";
import type { ResponseMeta } from "./contracts";
import PanelBoundary from "./PanelBoundary";
import useInsightsQuery from "./useInsightsQuery";
import InvestigationBar from "./InvestigationBar";
import { useInvestigationState } from "./useInvestigationState";
import {
    estimatedCostMetric, millisecondMetric, optionalTotal, recordedCostMetric,
    type CurrentPriceEstimate, type RecordedCost,
} from "./metrics";

const { Title } = Typography;

interface OverviewTotals {
    requests: number;
    successes: number;
    errors: number;
    success_rate: number;
    input_tokens: number;
    output_tokens: number;
    cached_tokens: number;
    total_tokens: number;
    recorded_cost: RecordedCost;
    current_price_estimate: CurrentPriceEstimate;
    local_savings: number;
    cache_savings: number;
}

interface OverviewLatency {
    duration_p50_ms: number | null;
    duration_p95_ms: number | null;
    duration_p99_ms: number | null;
    ttft_p50_ms: number | null;
    ttft_p95_ms: number | null;
    ttft_p99_ms: number | null;
}

interface OverviewCache {
    cache: string;
    hits: number;
    misses: number;
    hit_rate: number;
    size: number;
    samples: number;
}

interface OverviewModel {
    name: string;
    requests: number;
    total_tokens: number;
    recorded_cost: RecordedCost;
    current_price_estimate: CurrentPriceEstimate;
}

interface OverviewBucket {
    bucket: string;
    requests: number;
    errors: number;
    input_tokens: number;
    output_tokens: number;
    cached_tokens: number;
}

interface OverviewResponse {
    from: string;
    to: string;
    granularity: string;
    scope: string;
    totals: OverviewTotals;
    latency: OverviewLatency;
    gateway_caches: OverviewCache[] | null;
    top_models: OverviewModel[] | null;
    top_backends: OverviewModel[] | null;
    series: OverviewBucket[] | null;
    meta: ResponseMeta;
}

// #564: per-key spend row (priced at read time from pricing.model_pricing).
interface SpendRow {
    key_name: string;
    requests: number;
    errors: number;
    success_rate: number;
    input_tokens: number;
    output_tokens: number;
    total_tokens: number;
    recorded_cost: RecordedCost;
    current_price_estimate: CurrentPriceEstimate;
}

// #564: PG error aggregation row (endpoint × status × message).
interface ErrorRow {
    endpoint: string;
    status_code: number;
    error_message: string;
    count: number;
    last_seen: string;
}

// #564 P2: any-dimension summary row + rescued counters.
interface SummaryRow {
    name: string;
    requests: number;
    errors: number;
    success_rate: number;
    input_tokens: number;
    output_tokens: number;
    total_tokens: number;
    recorded_cost: RecordedCost;
    current_price_estimate: CurrentPriceEstimate;
    duration_p95_ms: number | null;
}

interface RescuedCounts {
    breaker_trips: number;
    cloud_overflows: number;
    total: number;
}

// #564: auto granularity — minute buckets for the 1h preset, hour for a day,
// day beyond (keeps the trend chart at a readable bucket count).
const granularityFor = (hours: number) => (hours <= 1 ? "minute" : hours <= 24 ? "hour" : "day");

const hoursFor = (from: string, to: string) => Math.max(1, (new Date(to).getTime() - new Date(from).getTime()) / 3600_000);

const fmtTokens = (n: number) => {
    if (n >= 1_000_000_000) return `${(n / 1_000_000_000).toFixed(2)}B`;
    if (n >= 1_000_000) return `${(n / 1_000_000).toFixed(2)}M`;
    if (n >= 1_000) return `${(n / 1_000).toFixed(1)}K`;
    return `${n}`;
};

// Upstream prompt-cache hit rate: cached input tokens over all input tokens.
const promptCacheRate = (t: OverviewTotals | undefined) =>
    t && t.input_tokens > 0 ? t.cached_tokens / t.input_tokens : 0;

export default function Dashboard() {
    const { token } = theme.useToken();
    const [groupBy, setGroupBy] = useState("model");
    const location = useLocation();
    const investigation = useInvestigationState(location.search);
    const win = { from: investigation.from, to: investigation.to };
    const granularity = investigation.granularity || granularityFor(hoursFor(investigation.from, investigation.to));
    const overviewQuery = useInsightsQuery<OverviewResponse>({
        path: "/insights/overview", params: { ...win, granularity, timezone: investigation.timezone }, key: `overview-${win.from}-${win.to}-${granularity}-${investigation.timezone}`,
    });
    const spendQuery = useInsightsQuery<SpendRow[]>({
        path: "/insights/spend", params: { ...win, limit: 10 }, key: `spend-${win.from}-${win.to}`,
        select: (body) => (body.spend || []) as SpendRow[],
    });
    const errorsQuery = useInsightsQuery<ErrorRow[]>({
        path: "/insights/errors", params: { ...win, limit: 10 }, key: `errors-${win.from}-${win.to}`,
        select: (body) => (body.errors || []) as ErrorRow[],
    });
    const summaryQuery = useInsightsQuery<SummaryRow[]>({
        path: "/insights/summary", params: { ...win, group_by: groupBy, limit: 10 }, key: `summary-${win.from}-${win.to}-${groupBy}`,
        select: (body) => (body.summary || []) as SummaryRow[],
    });
    const rescuedQuery = useInsightsQuery<RescuedCounts>({
        path: "/insights/rescued", params: win, key: `rescued-${win.from}-${win.to}`,
    });
    const data = overviewQuery.state.data;
    const totals = data?.totals;
    const latency = data?.latency;
    const series = data?.series || [];
    const caches = data?.gateway_caches || [];
    const rescued = rescuedQuery.state.data;
    const topColumns = [
        { title: "Name", dataIndex: "name", key: "name", ellipsis: true },
        { title: "Requests", dataIndex: "requests", key: "requests", sorter: (a: OverviewModel, b: OverviewModel) => a.requests - b.requests, render: (v: number) => v.toLocaleString() },
        { title: "Tokens", dataIndex: "total_tokens", key: "total_tokens", render: (v: number) => fmtTokens(v) },
        { title: "Recorded cost", dataIndex: "recorded_cost", key: "recorded_cost", render: recordedCostMetric },
        { title: "Current-price estimate", dataIndex: "current_price_estimate", key: "current_price_estimate", render: estimatedCostMetric },
    ];
    const spendColumns = [
        { title: "API Key", dataIndex: "key_name", key: "key_name", ellipsis: true, render: (v: string) => v || "(no key)" },
        { title: "Requests", dataIndex: "requests", key: "requests", render: (v: number) => v.toLocaleString() },
        { title: "Errors", dataIndex: "errors", key: "errors", render: (v: number) => v.toLocaleString() },
        { title: "Success", dataIndex: "success_rate", key: "success_rate", render: (v: number) => `${(v * 100).toFixed(1)}%` },
        { title: "Tokens", dataIndex: "total_tokens", key: "total_tokens", render: (v: number) => fmtTokens(v) },
        { title: "Recorded cost", dataIndex: "recorded_cost", key: "recorded_cost", sorter: (a: SpendRow, b: SpendRow) => optionalTotal(a.recorded_cost) - optionalTotal(b.recorded_cost), render: recordedCostMetric },
        { title: "Current-price estimate", dataIndex: "current_price_estimate", key: "current_price_estimate", render: estimatedCostMetric },
    ];
    const errorColumns = [
        { title: "Endpoint", dataIndex: "endpoint", key: "endpoint", ellipsis: true },
        { title: "Status", dataIndex: "status_code", key: "status_code", width: 70 },
        { title: "Message", dataIndex: "error_message", key: "error_message", ellipsis: true, render: (v: string) => v || "(no message)" },
        { title: "Count", dataIndex: "count", key: "count", sorter: (a: ErrorRow, b: ErrorRow) => a.count - b.count, render: (v: number) => v.toLocaleString() },
        { title: "Last Seen", dataIndex: "last_seen", key: "last_seen", ellipsis: true },
    ];
    const summaryColumns = [
        { title: "Name", dataIndex: "name", key: "name", ellipsis: true, render: (v: string) => v || "(none)" },
        { title: "Requests", dataIndex: "requests", key: "requests", sorter: (a: SummaryRow, b: SummaryRow) => a.requests - b.requests, render: (v: number) => v.toLocaleString() },
        { title: "Errors", dataIndex: "errors", key: "errors", render: (v: number) => v.toLocaleString() },
        { title: "Success", dataIndex: "success_rate", key: "success_rate", render: (v: number) => `${(v * 100).toFixed(1)}%` },
        { title: "Tokens", dataIndex: "total_tokens", key: "total_tokens", render: (v: number) => fmtTokens(v) },
        { title: "Recorded cost", dataIndex: "recorded_cost", key: "recorded_cost", sorter: (a: SummaryRow, b: SummaryRow) => optionalTotal(a.recorded_cost) - optionalTotal(b.recorded_cost), render: recordedCostMetric },
        { title: "Current-price estimate", dataIndex: "current_price_estimate", key: "current_price_estimate", render: estimatedCostMetric },
        { title: "p95", dataIndex: "duration_p95_ms", key: "duration_p95_ms", render: millisecondMetric },
    ];

    return (
        <div>
            <div style={{ display: "flex", justifyContent: "space-between", marginBottom: 16, gap: 8 }}>
                <Title level={4} style={{ margin: 0 }}>Dashboard</Title>
                <Button onClick={() => {
                    overviewQuery.refresh();
                    spendQuery.refresh();
                    errorsQuery.refresh();
                    summaryQuery.refresh();
                    rescuedQuery.refresh();
                }}>Refresh</Button>
            </div>
            <InvestigationBar />
            <Typography.Text type="secondary" style={{ display: "block", marginBottom: 16 }}>
                Dashboard aggregates use the exact shared window. Request-level filters are Explorer-only; gateway cache counters and rescued events are not request-filtered.
            </Typography.Text>
            {rescuedQuery.state.error && <Alert type="error" showIcon message={rescuedQuery.state.error} style={{ marginBottom: 16 }} />}
            <PanelBoundary state={overviewQuery.state} meta={overviewQuery.meta} metric="duration_p95_ms" title="Overview evidence">
                {() => (
                    <>
                    <Row gutter={[16, 16]} style={{ marginBottom: 24 }}>
                        <Col xs={12} md={6} xl={4}>
                            <Card size="small">
                                <Statistic title="Requests" value={(totals?.requests || 0).toLocaleString()} prefix={<ThunderboltOutlined />} />
                                <div style={{ marginTop: 8, fontSize: 13 }}>
                                    <span style={{ color: token.colorSuccess }}><CheckCircleOutlined /> {totals?.successes || 0}</span>
                                    {"  "}
                                    <span style={{ color: token.colorError }}><CloseCircleOutlined /> {totals?.errors || 0}</span>
                                    {"  "}
                                    <span>success {((totals?.success_rate || 0) * 100).toFixed(1)}%</span>
                                </div>
                            </Card>
                        </Col>
                        <Col xs={12} md={6} xl={4}>
                            <Card size="small">
                                <Statistic title="Total Tokens" value={fmtTokens(totals?.total_tokens || 0)} />
                                <div style={{ marginTop: 8, fontSize: 13 }}>
                                    <span>in {fmtTokens(totals?.input_tokens || 0)}</span>
                                    {"  "}
                                    <span>out {fmtTokens(totals?.output_tokens || 0)}</span>
                                    {"  "}
                                    <span>cached {fmtTokens(totals?.cached_tokens || 0)}</span>
                                </div>
                            </Card>
                        </Col>
                        <Col xs={12} md={6} xl={4}>
                            <Card size="small">
                                <Statistic title="Prompt Cache Hit" value={((promptCacheRate(totals) * 100).toFixed(1))} suffix="%" prefix={<DatabaseOutlined />} />
                                <div style={{ marginTop: 8, fontSize: 13 }}>
                                    {caches.map((c) => (
                                        <div key={c.cache}>
                                            {c.cache}: {(c.hit_rate * 100).toFixed(1)}% ({c.hits.toLocaleString()}/{(c.hits + c.misses).toLocaleString()})
                                        </div>
                                    ))}
                                    {caches.length === 0 ? <span>no gateway cache samples</span> : null}
                                </div>
                            </Card>
                        </Col>
                        <Col xs={12} md={6} xl={4}>
                            <Card size="small">
                                <Statistic title="Recorded settlement cost (USD)" value={recordedCostMetric(totals?.recorded_cost)} prefix={<DollarOutlined />} />
                                <Typography.Text type="secondary">
                                    <span>Current-price estimate (USD)</span> {estimatedCostMetric(totals?.current_price_estimate)}
                                </Typography.Text>
                                <div style={{ marginTop: 8, fontSize: 13 }}>
                                    <span>local savings ${(totals?.local_savings || 0).toFixed(4)}</span>
                                    {"  "}
                                    <span>cache savings ${(totals?.cache_savings || 0).toFixed(4)}</span>
                                </div>
                            </Card>
                        </Col>
                        <Col xs={12} md={6} xl={4}>
                            <Card size="small">
                                <Statistic title="Duration p95" value={millisecondMetric(latency?.duration_p95_ms)} prefix={<ClockCircleOutlined />} />
                                <div style={{ marginTop: 8, fontSize: 13 }}>
                                    <span>p50 {millisecondMetric(latency?.duration_p50_ms)}</span>
                                    {"  "}
                                    <span>p99 {millisecondMetric(latency?.duration_p99_ms)}</span>
                                </div>
                            </Card>
                        </Col>
                        <Col xs={12} md={6} xl={4}>
                            <Card size="small">
                                <Statistic title="TTFT p95" value={millisecondMetric(latency?.ttft_p95_ms)} prefix={<ClockCircleOutlined />} />
                                <div style={{ marginTop: 8, fontSize: 13 }}>
                                    <span>p50 {millisecondMetric(latency?.ttft_p50_ms)}</span>
                                    {"  "}
                                    <span>p99 {millisecondMetric(latency?.ttft_p99_ms)}</span>
                                </div>
                            </Card>
                        </Col>
                        <Col xs={12} md={6} xl={4}>
                            <Card size="small">
                                <Statistic title="Rescued by Gateway" value={rescued?.total || 0} prefix={<ThunderboltOutlined />} />
                                <div style={{ marginTop: 8, fontSize: 13 }}>
                                    <span>breaker trips {rescued?.breaker_trips || 0}</span>
                                    {"  "}
                                    <span>overflow cooldowns {rescued?.cloud_overflows || 0}</span>
                                </div>
                            </Card>
                        </Col>
                    </Row>
                    <Card title="Requests & Tokens Trend" style={{ marginBottom: 24 }}>
                        {series.length === 0 ? (
                            <Alert type="info" showIcon message="No traffic in this window." />
                        ) : (
                            <ResponsiveContainer width="100%" height={320}>
                                <ComposedChart data={series}>
                                    <CartesianGrid strokeDasharray="3 3" />
                                    <XAxis dataKey="bucket" />
                                    <YAxis yAxisId="left" />
                                    <YAxis yAxisId="right" orientation="right" />
                                    <RTooltip />
                                    <Legend />
                                    <Bar yAxisId="right" dataKey="requests" name="requests" fill="CHART.primary" fillOpacity={0.15} />
                                    <Bar yAxisId="right" dataKey="errors" name="errors" fill="CHART.warning" fillOpacity={0.2} />
                                    <Line yAxisId="left" type="monotone" dataKey="input_tokens" name="input tokens" stroke="CHART.primary" strokeWidth={2} dot={false} />
                                    <Line yAxisId="left" type="monotone" dataKey="output_tokens" name="output tokens" stroke="CHART.success" strokeWidth={2} dot={false} />
                                    <Line yAxisId="left" type="monotone" dataKey="cached_tokens" name="cached tokens" stroke="CHART.violet" strokeWidth={1.5} strokeDasharray="6 3" dot={false} />
                                </ComposedChart>
                            </ResponsiveContainer>
                        )}
                    </Card>
                    <Row gutter={[16, 16]} style={{ marginBottom: 24 }}>
                        <Col xs={24} xl={12}>
                            <Card title="Top Models" size="small">
                                <Table size="small" rowKey="name" pagination={false} columns={topColumns} dataSource={data?.top_models || []} />
                            </Card>
                        </Col>
                        <Col xs={24} xl={12}>
                            <Card title="Top Backends" size="small">
                                <Table size="small" rowKey="name" pagination={false} columns={topColumns} dataSource={data?.top_backends || []} />
                            </Card>
                        </Col>
                    </Row>
                </>
                )}
            </PanelBoundary>
            <PanelBoundary state={summaryQuery.state} meta={summaryQuery.meta} title="Summary evidence">
                {(summary) => (
                    <Card
                        title="Summary"
                        size="small"
                        style={{ marginBottom: 24 }}
                        extra={
                            <Select
                                value={groupBy}
                                onChange={setGroupBy}
                                size="small"
                                style={{ width: 140 }}
                                options={[
                                    { label: "by Model", value: "model" },
                                    { label: "by Backend", value: "backend" },
                                    { label: "by Endpoint", value: "endpoint" },
                                    { label: "by API Key", value: "api_key_name" },
                                    { label: "by Scenario", value: "scenario" },
                                ]}
                            />
                        }
                    >
                        <Table size="small" rowKey="name" pagination={false} columns={summaryColumns} dataSource={summary} />
                    </Card>
                )}
            </PanelBoundary>
            <Row gutter={[16, 16]}>
                <Col xs={24} xl={12}>
                    <PanelBoundary state={spendQuery.state} meta={spendQuery.meta} title="Spend by API Key evidence">
                        {(spend) => (
                            <Card title="Spend by API Key" size="small" style={{ marginBottom: 24 }} extra={<Typography.Text type="secondary">LLM traffic</Typography.Text>}>
                                <Table size="small" rowKey="key_name" pagination={false} columns={spendColumns} dataSource={spend} />
                            </Card>
                        )}
                    </PanelBoundary>
                </Col>
                <Col xs={24} xl={12}>
                    <PanelBoundary state={errorsQuery.state} meta={errorsQuery.meta} title="Error evidence">
                        {(errors) => (
                            <Card title="Errors" size="small" style={{ marginBottom: 24 }} extra={<Typography.Text type="secondary">LLM traffic</Typography.Text>}>
                                <Table size="small" rowKey={(r: ErrorRow) => `${r.endpoint}|${r.status_code}|${r.error_message}`} pagination={false} columns={errorColumns} dataSource={errors} />
                            </Card>
                        )}
                    </PanelBoundary>
                </Col>
            </Row>
        </div>
    );
}
