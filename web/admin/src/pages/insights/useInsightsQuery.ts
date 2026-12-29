import { useCallback, useEffect, useRef, useState } from "react";
import client from "../../api/client";
import type { ResponseMeta } from "./contracts";
import { failQuery, initialPanelState, startQuery, succeedQuery, type PanelState } from "./panelState";

interface QueryOptions<T> {
    path: string;
    params?: Record<string, unknown>;
    body?: Record<string, unknown>;
    method?: "GET" | "POST";
    key: string;
    select?: (body: Record<string, unknown>) => T;
}

export default function useInsightsQuery<T>({ path, params, body, method = "GET", key, select }: QueryOptions<T>) {
    const [state, setState] = useState<PanelState<T>>(() => initialPanelState<T>());
    const [meta, setMeta] = useState<ResponseMeta | undefined>();
    const [reload, setReload] = useState(0);
    const stateRef = useRef(state);
    const selectRef = useRef(select);
    const requestCounter = useRef(0);
    stateRef.current = state;
    selectRef.current = select;

    const refresh = useCallback(() => setReload((value) => value + 1), []);
    useEffect(() => {
        const controller = new AbortController();
        requestCounter.current += 1;
        const requestID = requestCounter.current;
        setState((current) => startQuery(current, key));
        const request = method === "POST"
            ? client.post(path, body, { signal: controller.signal })
            : client.get(path, { params, signal: controller.signal });
        request.then((response) => {
            const body = response.data as Record<string, unknown>;
            const bodyMeta = body.meta as ResponseMeta | undefined;
            const sourceMeta = Array.isArray(body.sources) ? body as unknown as ResponseMeta : bodyMeta;
            const lastSuccessAt = sourceMeta?.sources?.find((source) => source.last_success_at)?.last_success_at || null;
            const missingSources = (sourceMeta?.sources || []).filter((source) => source.status === "partial" || source.status === "unavailable" || source.status === "failed").map((source) => source.name);
            const data = selectRef.current ? selectRef.current(body) : body as unknown as T;
            setState((current) => {
                if (current.requestID !== requestID) return current;
                setMeta(sourceMeta);
                return succeedQuery(current, key, data, requestID, lastSuccessAt, missingSources);
            });
        }).catch((error: unknown) => {
            const aborted = typeof error === "object" && error !== null && "code" in error && error.code === "ERR_CANCELED";
            if (!aborted) {
                const message = error instanceof Error ? error.message : "Source request failed";
                setState((current) => failQuery(current, requestID, message));
            }
        });
        return () => controller.abort();
    }, [path, key, reload, method, body]);

    return { state, meta, refresh };
}
