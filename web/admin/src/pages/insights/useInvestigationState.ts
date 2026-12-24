import { useMemo } from "react";
import { parseInvestigationURL } from "./investigation";

export function useInvestigationState(search: string) {
    return useMemo(() => parseInvestigationURL(search), [search]);
}
