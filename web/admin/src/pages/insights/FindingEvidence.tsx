import { Card, Descriptions, Space, Tag, Typography } from "antd";
import { Link } from "react-router-dom";
import type { InvestigationState } from "./contracts";

export interface FindingEvidenceData {
    from: string;
    to: string;
    timezone: string;
    population: string;
    denominator: number;
    sample_count: number;
    excluded_count: number;
    independent_periods: number;
    limitations: string[];
}

export default function FindingEvidence({ investigation, evidence, scope }: { investigation: InvestigationState; evidence: FindingEvidenceData; scope: { backend?: string; model?: string; hour?: number } }) {
    const target = new URLSearchParams({ from: evidence.from, to: evidence.to, timezone: evidence.timezone, population: evidence.population, granularity: investigation.granularity, aggregation_version: investigation.aggregation_version });
    if (scope.backend) target.set("backend", scope.backend);
    if (scope.model) target.set("model", scope.model);
    return <Card size="small" title="Finding evidence">
        <Descriptions size="small" column={3} bordered>
            <Descriptions.Item label="Evidence window" span={3}>{evidence.from} to {evidence.to} ({evidence.timezone})</Descriptions.Item>
            <Descriptions.Item label="Population">{evidence.population}</Descriptions.Item>
            <Descriptions.Item label="Samples">{evidence.sample_count} samples / {evidence.denominator} eligible, {evidence.excluded_count} excluded</Descriptions.Item>
            <Descriptions.Item label="Recurrence">{evidence.independent_periods > 1 ? `Recurring across ${evidence.independent_periods} periods` : "Not recurring"}</Descriptions.Item>
        </Descriptions>
        <Space direction="vertical" style={{ marginTop: 12, width: "100%" }}>
            <Typography.Text type="secondary">Only Explorer-supported filters are included; unsupported scope remains a visible limitation.</Typography.Text>
            <Link to={`/admin/insights/explorer?${target.toString()}`}>View in Explorer</Link>
            {evidence.limitations.map((limitation) => <Tag key={limitation}>{limitation}</Tag>)}
        </Space>
    </Card>;
}
