import { useState, useEffect, useCallback } from "react";
import { Card, Typography, Select, Input, Table, Tag, Button, Popconfirm, message } from "antd";
import { useLocation } from "react-router-dom";
import client from "../../api/client";
import { isUnavailable, UnavailableAlert } from "./shared";
import InvestigationBar, { DrilldownLink } from "./InvestigationBar";
import { useInvestigationState } from "./useInvestigationState";

const { Title } = Typography;

interface Finding {
    id: number;
    generated_at: string;
    rule: string;
    scope: Record<string, unknown>;
    evidence: Record<string, unknown>;
    action: Record<string, unknown>;
    status: string;
    applied_at?: string;
    applied_config?: string;
}

export default function Optimize() {
    const [messageApi, messageCtx] = message.useMessage();
    const [loading, setLoading] = useState(true);
    const [unavailable, setUnavailable] = useState(false);
    const [rows, setRows] = useState<Finding[]>([]);
    const [status, setStatus] = useState("new");
    const [rule, setRule] = useState("");
    const location = useLocation();
    const investigation = useInvestigationState(location.search);

    const fetchFindings = useCallback(async () => {
        setLoading(true);
        const params: Record<string, unknown> = {};
        if (status) params.status = status;
        if (rule) params.rule = rule;
        try {
            const res = await client.get("/optimization/findings", { params });
            setRows(res.data.findings || []);
            setUnavailable(false);
        } catch (err) {
            setUnavailable(isUnavailable(err));
        } finally {
            setLoading(false);
        }
    }, [status, rule]);

    useEffect(() => {
        fetchFindings();
    }, [fetchFindings]);

    const applyFinding = async (f: Finding) => {
        try {
            await client.post(`/optimization/findings/${f.id}/apply`);
            messageApi.success(`Finding #${f.id} applied — models.supply updated`);
            fetchFindings();
        } catch (err) {
            const detail = (err as { response?: { data?: { error?: string } } })?.response?.data?.error || "apply failed";
            messageApi.error(detail);
        }
    };

    const dismissFinding = async (f: Finding) => {
        try {
            await client.post(`/optimization/findings/${f.id}/dismiss`);
            messageApi.success(`Finding #${f.id} dismissed`);
            fetchFindings();
        } catch {
            messageApi.error("dismiss failed");
        }
    };

    if (unavailable) return <UnavailableAlert />;

    return (
        <div>
            <div style={{ display: "flex", justifyContent: "space-between", marginBottom: 16 }}>
                <Title level={4} style={{ margin: 0 }}>Optimization Findings</Title>
                <div style={{ display: "flex", gap: 8 }}>
                    <Input
                        placeholder="rule"
                        value={rule}
                        onChange={(e) => setRule(e.target.value)}
                        style={{ width: 180 }}
                        allowClear
                    />
                    <Select
                        value={status}
                        onChange={setStatus}
                        style={{ width: 140 }}
                        options={[
                            { label: "New", value: "new" },
                            { label: "Applied", value: "applied" },
                            { label: "Dismissed", value: "dismissed" },
                            { label: "All", value: "" },
                        ]}
                    />
                </div>
            </div>
            <InvestigationBar />
            <Typography.Text type="secondary" style={{ display: "block", marginBottom: 16 }}>
                Evidence links open Explorer with the finding's backend/model scope. Other finding filters (rule, status) are view-specific and do not propagate.
            </Typography.Text>
            <Card>
                <Table
                    dataSource={rows}
                    rowKey="id"
                    loading={loading}
                    pagination={{ pageSize: 20, showSizeChanger: false }}
                    columns={[
                        { title: "ID", dataIndex: "id", width: 60 },
                        { title: "Generated", dataIndex: "generated_at", width: 180, render: (v: string) => v.replace("T", " ").slice(0, 19) },
                        {
                            title: "Rule",
                            dataIndex: "rule",
                            width: 220,
                            render: (v: string) => (
                                <Tag color={v === "MIGRATE_TO_LOCAL" ? "green" : "blue"}>{v}</Tag>
                            ),
                        },
                        {
                            title: "Scope",
                            dataIndex: "scope",
                            render: (v: Finding["scope"]) => <code style={{ fontSize: 12 }}>{JSON.stringify(v)}</code>,
                        },
                        {
                            title: "Evidence",
                            dataIndex: "evidence",
                            render: (v: Finding["evidence"], f: Finding) => {
                                const model = typeof f.scope?.model === "string" ? f.scope.model : "";
                                const backend = typeof f.scope?.backend === "string" ? f.scope.backend : "";
                                // AC18: jump to the Explorer pre-filtered to the
                                // finding's scope so the evidence rows are one
                                // click away, preserving the shared absolute window.
                                return (
                                    <>
                                        <code style={{ fontSize: 12 }}>{JSON.stringify(v)}</code>
                                        {(model || backend) && (
                                            <div style={{ marginTop: 4 }}>
                                                <DrilldownLink
                                                    route="/admin/insights/explorer"
                                                    state={{ ...investigation, model: model || investigation.model, backend: backend || investigation.backend }}
                                                    evidenceLabel="View in Explorer"
                                                />
                                            </div>
                                        )}
                                    </>
                                );
                            },
                        },
                        {
                            title: "Status",
                            dataIndex: "status",
                            width: 100,
                            render: (v: string) => (
                                <Tag color={v === "applied" ? "green" : v === "dismissed" ? "default" : "orange"}>{v}</Tag>
                            ),
                        },
                        {
                            title: "Actions",
                            width: 200,
                            render: (_v: unknown, f: Finding) =>
                                f.status !== "new" ? (
                                    f.applied_at ? <span style={{ fontSize: 12 }}>applied {f.applied_at.slice(0, 10)}</span> : "-"
                                ) : (
                                    <>
                                        {f.rule === "MIGRATE_TO_LOCAL" && (
                                            <Popconfirm
                                                title="Prepend fusion-mlx to this model's models.supply?"
                                                description="Existing entries stay as fallback. Takes effect immediately."
                                                onConfirm={() => applyFinding(f)}
                                            >
                                                <Button type="link" size="small">Apply</Button>
                                            </Popconfirm>
                                        )}
                                        <Popconfirm title="Dismiss this finding?" onConfirm={() => dismissFinding(f)}>
                                            <Button type="link" size="small" danger>Dismiss</Button>
                                        </Popconfirm>
                                    </>
                                ),
                        },
                    ]}
                />
            </Card>
            {messageCtx}
        </div>
    );
}
