export type PanelStatus = "loading" | "refreshing" | "current" | "stale" | "failed" | "partial" | "empty";

export interface PanelState<T> {
    status: PanelStatus;
    data: T | null;
    displayedKey: string | null;
    requestedKey: string | null;
    requestID: number;
    lastSuccessAt: string | null;
    missingSources: string[];
    error: string | null;
}

export function initialPanelState<T>(): PanelState<T> {
    return { status: "loading", data: null, displayedKey: null, requestedKey: null, requestID: 0, lastSuccessAt: null, missingSources: [], error: null };
}

export function startQuery<T>(state: PanelState<T>, key: string): PanelState<T> {
    return { ...state, status: state.data === null ? "loading" : "refreshing", requestedKey: key, requestID: state.requestID + 1, error: null, missingSources: [] };
}

export function succeedQuery<T>(state: PanelState<T>, key: string, data: T, requestID: number, lastSuccessAt: string | null, missingSources: string[]): PanelState<T> {
    if (requestID !== state.requestID) return state;
    const empty = Array.isArray(data) ? data.length === 0 : data === null || data === undefined;
    const status: PanelStatus = empty ? "empty" : missingSources.length > 0 ? "partial" : key === state.requestedKey ? "current" : "stale";
    return { ...state, status, data, displayedKey: key, requestedKey: key, lastSuccessAt, missingSources: [...missingSources], error: null };
}

export function failQuery<T>(state: PanelState<T>, requestID: number, error: string): PanelState<T> {
    if (requestID !== state.requestID) return state;
    return { ...state, status: state.data === null ? "failed" : "stale", error };
}
