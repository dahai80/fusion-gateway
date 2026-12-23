import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import { MemoryRouter, Route, Routes, useLocation } from "react-router-dom";
import AppLayout from "./AppLayout";

vi.mock("../api/client", () => ({ default: { post: vi.fn() } }));
vi.mock("../i18n", () => ({ useLocale: () => ({ t: (key: string) => ({ "menu.insights.explorer": "Explorer", "app.title": "Admin Console" })[key] ?? key }) }));

function CurrentLocation() {
    const location = useLocation();
    return <output data-testid="location">{`${location.pathname}${location.search}`}</output>;
}

describe("investigation navigation", () => {
    it("preserves the selected window and filters when leaving SLO", async () => {
        const search = "?from=2026-12-21T00%3A00%3A00Z&to=2026-12-21T01%3A00%3A00Z&timezone=America%2FLos_Angeles&model=qwen";
        render(
            <MemoryRouter initialEntries={[`/admin/insights/slo${search}`]}>
                <Routes>
                    <Route path="/admin/" element={<AppLayout />}>
                        <Route path="insights/slo" element={<CurrentLocation />} />
                        <Route path="insights/explorer" element={<CurrentLocation />} />
                    </Route>
                </Routes>
            </MemoryRouter>,
        );
        fireEvent.click(screen.getByText("menu.insights"));
        fireEvent.click(await screen.findByText("Explorer"));
        await waitFor(() => expect(screen.getByTestId("location")).toHaveTextContent(`/admin/insights/explorer${search}`));
    });
});
