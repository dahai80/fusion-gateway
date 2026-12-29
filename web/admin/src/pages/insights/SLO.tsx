import { useMemo } from "react";
import { Alert, Card, Col, Progress, Row, Space, Typography } from "antd";
import { useLocation } from "react-router-dom";
import InvestigationBar, { DrilldownLink } from "./InvestigationBar";
import PanelBoundary from "./PanelBoundary";
import type { SLOResponse } from "./contracts";
import { useInvestigationState } from "./useInvestigationState";
import useInsightsQuery from "./useInsightsQuery";

const { Text, Title } = Typography;

export default function SLO() {
    const location = useLocation();
    const investigation = useInvestigationState(location.search);
    const body = useMemo(() => ({
        window: {
            from: investigation.from,
            to: investigation.to,
            timezone: investigation.timezone,
            granularity: investigation.granularity,
        },
        filters: {
            project_id: investigation.project_id,
            backend: investigation.backend,
            backend_type: investigation.backend_type,
            model: investigation.model,
            endpoint: investigation.endpoint,
            scenario: investigation.scenario,
        },
        aggregation_version: investigation.aggregation_version,
    }), [investigation]);
    const { state, meta } = useInsightsQuery<SLOResponse>({
        path: "/insights/slo",
        method: "POST",
        body,
        key: location.search,
    });
    return (
        <div>
            <Title level={4}>SLO attainment</Title>
            <InvestigationBar />
            <PanelBoundary state={state} meta={meta}>
                {(response) => {
                    const attainment = response.attainment;
                    if (attainment.status === "not_configured") {
                        return (
                            <Space direction="vertical" size={16}>
                                <Alert type="info" showIcon message="SLO not configured" description="Set explicit targets in the gateway configuration. No default attainment or health state is inferred." />
                                <Text type="secondary">Queue timing: Not collected</Text>
                            </Space>
                        );
                    }
                    return (
                        <Space direction="vertical" size={16} style={{ width: "100%" }}>
                            <Alert type="info" showIcon message="Observational attainment for this filtered population; not an alert or uptime guarantee." />
                            <Row gutter={[16, 16]} align="middle">
                                <Col>
                                    {attainment.joint_attainment_pct === null ? (
                                        <Text>No eligible samples</Text>
                                    ) : (
                                        <Progress type="dashboard" percent={attainment.joint_attainment_pct} format={(value) => `${Number(value).toFixed(1)}% joint attainment`} />
                                    )}
                                </Col>
                                <Col>
                                    <Text strong>{attainment.attaining_requests} of {attainment.eligible_requests} eligible requests</Text>
                                    <br />
                                    <Text type="secondary">Population: {attainment.population}</Text>
                                    <br />
                                    <Text type="secondary">Joint target: {attainment.target_attainment_pct?.toFixed(1)}%; every enabled measurement must meet its target on the same request.</Text>
                                </Col>
                            </Row>
                            <Row gutter={[16, 16]}>
                                {(["ttft", "tpot", "end_to_end"] as const).map((key) => {
                                    const metric = attainment.metrics[key];
                                    if (!metric) return null;
                                    const label = key === "ttft" ? "TTFT" : key === "tpot" ? "TPOT" : "End-to-end";
                                    return (
                                        <Col key={key} xs={24} md={8}>
                                            <Card size="small" title={label}>
                                                <Text>{label}: {metric.target_ms} ms target; {metric.metric.sample_count} samples; {metric.metric.excluded_count} excluded</Text>
                                                <br />
                                                <Text type="secondary">Observed: {metric.observed_attainment_pct === null ? "No eligible samples" : `${metric.observed_attainment_pct.toFixed(1)}%`}; {metric.attaining_samples} attaining; target {metric.target_attainment_pct}%</Text>
                                                <br />
                                                <Text type="secondary">{metric.metric.population}; {metric.metric.provenance}; {metric.status}</Text>
                                            </Card>
                                        </Col>
                                    );
                                })}
                            </Row>
                            <Text type="secondary">Queue timing: Not collected</Text>
                            <DrilldownLink route="/admin/insights/explorer" state={{ ...investigation, population: attainment.population }} evidenceLabel="Inspect request evidence" />
                        </Space>
                    );
                }}
            </PanelBoundary>
        </div>
    );
}
