import type { ReactNode } from "react";
import { Alert, Card, Spin, Tag, Typography } from "antd";
import type { PanelState } from "./panelState";
import type { ResponseMeta } from "./contracts";

interface PanelBoundaryProps<T> {
    state: PanelState<T>;
    children: (data: T) => ReactNode;
    meta?: ResponseMeta;
    metric?: string;
    title?: string;
}

export default function PanelBoundary<T>({ state, children, meta, metric, title }: PanelBoundaryProps<T>) {
    const stale = state.status === "stale" || state.status === "refreshing";
    const failedWithoutData = state.status === "failed" && state.data === null;
    const empty = state.status === "empty" || (state.status === "partial" && state.data !== null && ((Array.isArray(state.data) && state.data.length === 0)));
    const metricMeta = metric ? meta?.metrics[metric] : undefined;
    return (
        <Card
            title={title}
            extra={stale ? <Tag color="warning">{state.status === "stale" ? "Stale" : "Refreshing"}</Tag> : state.status === "partial" ? <Tag color="warning">Partial</Tag> : undefined}
        >
            {failedWithoutData ? (
                <Alert type="error" showIcon message="Failed" description={state.error || "Source request failed"} />
            ) : empty ? (
                <>
                    {state.missingSources.length > 0 && <Alert type="warning" showIcon message={`Missing sources: ${state.missingSources.join(", ")}`} style={{ marginBottom: 12 }} />}
                    <Alert type="info" showIcon message="No data for this population and window" />
                </>
            ) : (
                <>
                    {state.missingSources.length > 0 && <Alert type="warning" showIcon message={`Missing sources: ${state.missingSources.join(", ")}`} style={{ marginBottom: 12 }} />}
                    {metricMeta && (
                        <Typography.Text type="secondary" style={{ display: "block", marginBottom: 12 }}>
                            {metricMeta.population || meta?.investigation.population || "Unknown population"}: {metricMeta.sample_count} samples / {metricMeta.denominator} eligible, {metricMeta.excluded_count} excluded; {metricMeta.provenance}
                        </Typography.Text>
                    )}
                    {state.status === "loading" && state.data === null ? <div style={{ textAlign: "center", padding: 40 }}><Spin /></div> : state.data !== null ? children(state.data) : null}
                </>
            )}
        </Card>
    );
}
